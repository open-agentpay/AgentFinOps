package hitl

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

// Service implements the ap_approval_request lifecycle: creation, listing,
// human decision (approve/reject), lazy TTL expiry, and single-use
// consumption at Capture time.
type Service interface {
	CreateApproval(ctx context.Context, input *CreateApprovalInput) (*ApprovalRequest, error)
	GetApproval(ctx context.Context, tenantID, approvalID string) (*ApprovalRequest, error)

	// GetApprovalByID looks up an approval by ID alone, with NO tenant check.
	// Only safe to call after the caller has independently verified
	// authenticity of the request (e.g. a webhook callback whose signature
	// has already been verified) — it exists solely to let such a caller
	// discover which tenant an approval_id belongs to before using the
	// normal tenant-scoped methods.
	GetApprovalByID(ctx context.Context, approvalID string) (*ApprovalRequest, error)
	ListApprovals(ctx context.Context, tenantID string, status ApprovalStatus, limit, offset int) ([]*ApprovalRequest, int, error)

	Approve(ctx context.Context, tenantID, approvalID, decidedBy string) (*ApprovalRequest, error)
	Reject(ctx context.Context, tenantID, approvalID, decidedBy, reason string) (*ApprovalRequest, error)

	// ConsumeApproval atomically marks an approved request as consumed,
	// provided the replaying request's (projectID, agentID, amountBaseUnits)
	// still matches what was originally approved (security invariant #1 in
	// the design spec: an approval is bound to its five-tuple context).
	// Returns ErrApprovalNotPending-family errors for any mismatch; callers
	// MUST treat a non-nil error as "do not release funds".
	ConsumeApproval(ctx context.Context, tenantID, approvalID, projectID, agentID string, amountBaseUnits int64) error
}

// checkBindingAndFreshness applies the status/expiry/five-tuple checks shared
// by both the policy-evaluation read path and the Capture-time consume path.
func checkBindingAndFreshness(a *ApprovalRequest, projectID, agentID string, amountBaseUnits int64, now int64) error {
	switch a.Status {
	case ApprovalStatusConsumed:
		return ErrApprovalAlreadyConsumed
	case ApprovalStatusRejected:
		return ErrApprovalNotPending
	case ApprovalStatusExpired:
		return ErrApprovalExpired
	case ApprovalStatusPending:
		return ErrApprovalNotPending
	}
	if a.ExpiresAt > 0 && now > a.ExpiresAt {
		return ErrApprovalExpired
	}
	if projectID != "" && a.ProjectID != projectID {
		return ErrApprovalBindingMismatch
	}
	if agentID != "" && a.AgentID != agentID {
		return ErrApprovalBindingMismatch
	}
	if amountBaseUnits > 0 && a.AmountBaseUnits != amountBaseUnits {
		return ErrApprovalBindingMismatch
	}
	return nil
}

// ----------------------------------------------------------------------------
// In-Memory Implementation
// ----------------------------------------------------------------------------

type MemoryService struct {
	mu         sync.Mutex
	approvals  map[string]*ApprovalRequest // key: approval_id
	nonces     map[string]bool             // key: tenant_id + "|" + nonce
}

func NewMemoryService() *MemoryService {
	return &MemoryService{
		approvals: make(map[string]*ApprovalRequest),
		nonces:    make(map[string]bool),
	}
}

func (s *MemoryService) CreateApproval(_ context.Context, input *CreateApprovalInput) (*ApprovalRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := input.ApprovalID
	if id == "" {
		id = GenerateApprovalID()
	}
	nonce := GenerateNonce()
	nonceKey := input.TenantID + "|" + nonce
	for s.nonces[nonceKey] {
		nonce = GenerateNonce()
		nonceKey = input.TenantID + "|" + nonce
	}
	s.nonces[nonceKey] = true

	timeout := input.TimeoutSeconds
	if timeout <= 0 {
		timeout = defaultApprovalTimeoutSeconds
	}

	asset := input.Asset
	if asset == "" {
		asset = "CNY"
	}

	now := time.Now().Unix()
	a := &ApprovalRequest{
		ApprovalID:      id,
		TenantID:        input.TenantID,
		DepartmentID:    input.DepartmentID,
		ProjectID:       input.ProjectID,
		AgentID:         input.AgentID,
		IntentID:        input.IntentID,
		AmountBaseUnits: input.AmountBaseUnits,
		Asset:           asset,
		Status:          ApprovalStatusPending,
		TriggerReason:   input.TriggerReason,
		Nonce:           nonce,
		ExpiresAt:       now + int64(timeout),
		CreatedAt:       now,
		UpdatedAt:       now,
		Metadata:        input.Metadata,
	}
	s.approvals[id] = a

	cp := *a
	return &cp, nil
}

// expireIfStale lazily transitions a pending approval to expired once past
// its TTL. Must be called with s.mu held.
func (s *MemoryService) expireIfStale(a *ApprovalRequest) {
	if a.Status == ApprovalStatusPending && time.Now().Unix() > a.ExpiresAt {
		a.Status = ApprovalStatusExpired
		a.UpdatedAt = time.Now().Unix()
	}
}

func (s *MemoryService) GetApproval(_ context.Context, tenantID, approvalID string) (*ApprovalRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	a, ok := s.approvals[approvalID]
	if !ok {
		return nil, ErrApprovalNotFound
	}
	if a.TenantID != tenantID {
		return nil, ErrApprovalTenantMismatch
	}
	s.expireIfStale(a)
	cp := *a
	return &cp, nil
}

func (s *MemoryService) GetApprovalByID(_ context.Context, approvalID string) (*ApprovalRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	a, ok := s.approvals[approvalID]
	if !ok {
		return nil, ErrApprovalNotFound
	}
	s.expireIfStale(a)
	cp := *a
	return &cp, nil
}

func (s *MemoryService) ListApprovals(_ context.Context, tenantID string, status ApprovalStatus, limit, offset int) ([]*ApprovalRequest, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	matched := make([]*ApprovalRequest, 0)
	for _, a := range s.approvals {
		if a.TenantID != tenantID {
			continue
		}
		s.expireIfStale(a)
		if status != "" && a.Status != status {
			continue
		}
		cp := *a
		matched = append(matched, &cp)
	}
	total := len(matched)

	if offset >= total {
		return []*ApprovalRequest{}, total, nil
	}
	end := offset + limit
	if limit <= 0 || end > total {
		end = total
	}
	return matched[offset:end], total, nil
}

func (s *MemoryService) Approve(_ context.Context, tenantID, approvalID, decidedBy string) (*ApprovalRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	a, ok := s.approvals[approvalID]
	if !ok {
		return nil, ErrApprovalNotFound
	}
	if a.TenantID != tenantID {
		return nil, ErrApprovalTenantMismatch
	}
	s.expireIfStale(a)
	if a.Status != ApprovalStatusPending {
		if a.Status == ApprovalStatusExpired {
			return nil, ErrApprovalExpired
		}
		return nil, ErrApprovalAlreadyDecided
	}

	now := time.Now().Unix()
	a.Status = ApprovalStatusApproved
	a.DecidedBy = &decidedBy
	a.DecidedAt = &now
	a.UpdatedAt = now

	cp := *a
	return &cp, nil
}

func (s *MemoryService) Reject(_ context.Context, tenantID, approvalID, decidedBy, reason string) (*ApprovalRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	a, ok := s.approvals[approvalID]
	if !ok {
		return nil, ErrApprovalNotFound
	}
	if a.TenantID != tenantID {
		return nil, ErrApprovalTenantMismatch
	}
	s.expireIfStale(a)
	if a.Status != ApprovalStatusPending {
		if a.Status == ApprovalStatusExpired {
			return nil, ErrApprovalExpired
		}
		return nil, ErrApprovalAlreadyDecided
	}

	now := time.Now().Unix()
	a.Status = ApprovalStatusRejected
	a.DecidedBy = &decidedBy
	a.DecidedAt = &now
	a.RejectionReason = &reason
	a.UpdatedAt = now

	cp := *a
	return &cp, nil
}

func (s *MemoryService) ConsumeApproval(_ context.Context, tenantID, approvalID, projectID, agentID string, amountBaseUnits int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	a, ok := s.approvals[approvalID]
	if !ok {
		return ErrApprovalNotFound
	}
	if a.TenantID != tenantID {
		return ErrApprovalTenantMismatch
	}
	s.expireIfStale(a)
	if err := checkBindingAndFreshness(a, projectID, agentID, amountBaseUnits, time.Now().Unix()); err != nil {
		return err
	}

	// Atomic one-time use: flip to consumed under the same lock that
	// performed the check, so a concurrent replay with the same approval_id
	// cannot slip through between check and write.
	now := time.Now().Unix()
	a.Status = ApprovalStatusConsumed
	a.UpdatedAt = now
	return nil
}

// ----------------------------------------------------------------------------
// PostgreSQL Implementation
// ----------------------------------------------------------------------------

type PostgresService struct {
	db *sql.DB
}

func NewPostgresService(db *sql.DB) *PostgresService {
	svc := &PostgresService{db: db}
	_ = svc.InitSchema(context.Background())
	return svc
}

// InitSchema ensures ap_approval_request exists with the exact shape defined
// in infra/postgres/schema.sql. Safe to call even when the department module
// has already created this table (IF NOT EXISTS).
func (p *PostgresService) InitSchema(ctx context.Context) error {
	ddl := `
	CREATE TABLE IF NOT EXISTS ap_approval_request (
		approval_id VARCHAR(64) PRIMARY KEY,
		tenant_id VARCHAR(64) NOT NULL REFERENCES ap_tenant(tenant_id) ON DELETE CASCADE,
		department_id VARCHAR(64) NULL REFERENCES ap_department(department_id) ON DELETE SET NULL,
		project_id VARCHAR(64) NOT NULL REFERENCES ap_project(project_id) ON DELETE CASCADE,
		agent_id VARCHAR(64) NOT NULL REFERENCES ap_agent(agent_id) ON DELETE CASCADE,
		intent_id VARCHAR(64) NULL,
		amount_base_units BIGINT NOT NULL CHECK (amount_base_units > 0),
		asset VARCHAR(16) NOT NULL DEFAULT 'CNY',
		status VARCHAR(32) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'expired', 'consumed')),
		trigger_reason VARCHAR(64) NOT NULL DEFAULT 'threshold_exceeded',
		channel VARCHAR(32) NULL,
		card_msg_id VARCHAR(128) NULL,
		decided_by VARCHAR(64) NULL,
		decided_at TIMESTAMPTZ NULL,
		rejection_reason TEXT NULL,
		nonce VARCHAR(64) NOT NULL,
		expires_at TIMESTAMPTZ NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
		CONSTRAINT uq_approval_nonce UNIQUE (tenant_id, nonce)
	);
	CREATE INDEX IF NOT EXISTS idx_approval_status ON ap_approval_request(tenant_id, status);
	CREATE INDEX IF NOT EXISTS idx_approval_agent ON ap_approval_request(agent_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_approval_department ON ap_approval_request(department_id);

	DO $$
	BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'trg_approval_updated_at') THEN
			CREATE TRIGGER trg_approval_updated_at BEFORE UPDATE ON ap_approval_request
				FOR EACH ROW EXECUTE FUNCTION set_updated_at_timestamp();
		END IF;
	END $$;
	`
	_, err := p.db.ExecContext(ctx, ddl)
	return err
}

func (p *PostgresService) CreateApproval(ctx context.Context, input *CreateApprovalInput) (*ApprovalRequest, error) {
	id := input.ApprovalID
	if id == "" {
		id = GenerateApprovalID()
	}
	nonce := GenerateNonce()
	timeout := input.TimeoutSeconds
	if timeout <= 0 {
		timeout = defaultApprovalTimeoutSeconds
	}
	asset := input.Asset
	if asset == "" {
		asset = "CNY"
	}
	triggerReason := input.TriggerReason
	if triggerReason == "" {
		triggerReason = "threshold_exceeded"
	}

	row := p.db.QueryRowContext(ctx, `
		INSERT INTO ap_approval_request (
			approval_id, tenant_id, department_id, project_id, agent_id, intent_id,
			amount_base_units, asset, status, trigger_reason, nonce, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, $10, CURRENT_TIMESTAMP + ($11 || ' seconds')::interval)
		RETURNING EXTRACT(EPOCH FROM expires_at)::bigint, EXTRACT(EPOCH FROM created_at)::bigint, EXTRACT(EPOCH FROM updated_at)::bigint;
	`, id, input.TenantID, input.DepartmentID, input.ProjectID, input.AgentID, input.IntentID,
		input.AmountBaseUnits, asset, triggerReason, nonce, timeout)

	var expiresAt, createdAt, updatedAt int64
	if err := row.Scan(&expiresAt, &createdAt, &updatedAt); err != nil {
		return nil, err
	}

	return &ApprovalRequest{
		ApprovalID:      id,
		TenantID:        input.TenantID,
		DepartmentID:    input.DepartmentID,
		ProjectID:       input.ProjectID,
		AgentID:         input.AgentID,
		IntentID:        input.IntentID,
		AmountBaseUnits: input.AmountBaseUnits,
		Asset:           asset,
		Status:          ApprovalStatusPending,
		TriggerReason:   triggerReason,
		Nonce:           nonce,
		ExpiresAt:       expiresAt,
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
		Metadata:        input.Metadata,
	}, nil
}

func scanApproval(scanner interface {
	Scan(dest ...interface{}) error
}) (*ApprovalRequest, error) {
	var a ApprovalRequest
	var decidedAt sql.NullInt64
	var rejectionReason, channel, cardMsgID, decidedBy, intentID, departmentID sql.NullString

	if err := scanner.Scan(
		&a.ApprovalID, &a.TenantID, &departmentID, &a.ProjectID, &a.AgentID, &intentID,
		&a.AmountBaseUnits, &a.Asset, &a.Status, &a.TriggerReason, &channel, &cardMsgID,
		&decidedBy, &decidedAt, &rejectionReason, &a.Nonce,
		&a.ExpiresAt, &a.CreatedAt, &a.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if departmentID.Valid {
		a.DepartmentID = &departmentID.String
	}
	if intentID.Valid {
		a.IntentID = &intentID.String
	}
	if channel.Valid {
		a.Channel = &channel.String
	}
	if cardMsgID.Valid {
		a.CardMsgID = &cardMsgID.String
	}
	if decidedBy.Valid {
		a.DecidedBy = &decidedBy.String
	}
	if decidedAt.Valid {
		a.DecidedAt = &decidedAt.Int64
	}
	if rejectionReason.Valid {
		a.RejectionReason = &rejectionReason.String
	}
	return &a, nil
}

const approvalSelectColumns = `
	approval_id, tenant_id, department_id, project_id, agent_id, intent_id,
	amount_base_units, asset, status, trigger_reason, channel, card_msg_id,
	decided_by, EXTRACT(EPOCH FROM decided_at)::bigint, rejection_reason, nonce,
	EXTRACT(EPOCH FROM expires_at)::bigint, EXTRACT(EPOCH FROM created_at)::bigint, EXTRACT(EPOCH FROM updated_at)::bigint
`

// expireIfStalePostgres transitions a pending-but-past-TTL row to expired in
// the database, then returns the up-to-date row.
func (p *PostgresService) expireIfStalePostgres(ctx context.Context, a *ApprovalRequest) {
	if a.Status == ApprovalStatusPending && time.Now().Unix() > a.ExpiresAt {
		_, _ = p.db.ExecContext(ctx, `UPDATE ap_approval_request SET status = 'expired' WHERE approval_id = $1 AND status = 'pending';`, a.ApprovalID)
		a.Status = ApprovalStatusExpired
	}
}

func (p *PostgresService) GetApproval(ctx context.Context, tenantID, approvalID string) (*ApprovalRequest, error) {
	row := p.db.QueryRowContext(ctx, `SELECT `+approvalSelectColumns+` FROM ap_approval_request WHERE approval_id = $1;`, approvalID)
	a, err := scanApproval(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrApprovalNotFound
	}
	if err != nil {
		return nil, err
	}
	if a.TenantID != tenantID {
		return nil, ErrApprovalTenantMismatch
	}
	p.expireIfStalePostgres(ctx, a)
	return a, nil
}

func (p *PostgresService) GetApprovalByID(ctx context.Context, approvalID string) (*ApprovalRequest, error) {
	row := p.db.QueryRowContext(ctx, `SELECT `+approvalSelectColumns+` FROM ap_approval_request WHERE approval_id = $1;`, approvalID)
	a, err := scanApproval(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrApprovalNotFound
	}
	if err != nil {
		return nil, err
	}
	p.expireIfStalePostgres(ctx, a)
	return a, nil
}

func (p *PostgresService) ListApprovals(ctx context.Context, tenantID string, status ApprovalStatus, limit, offset int) ([]*ApprovalRequest, int, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if status != "" {
		rows, err = p.db.QueryContext(ctx, `
			SELECT `+approvalSelectColumns+` FROM ap_approval_request
			WHERE tenant_id = $1 AND status = $2
			ORDER BY created_at DESC LIMIT $3 OFFSET $4;
		`, tenantID, status, limit, offset)
	} else {
		rows, err = p.db.QueryContext(ctx, `
			SELECT `+approvalSelectColumns+` FROM ap_approval_request
			WHERE tenant_id = $1
			ORDER BY created_at DESC LIMIT $2 OFFSET $3;
		`, tenantID, limit, offset)
	}
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	results := make([]*ApprovalRequest, 0)
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, 0, err
		}
		p.expireIfStalePostgres(ctx, a)
		results = append(results, a)
	}

	var total int
	countRow := p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ap_approval_request WHERE tenant_id = $1;`, tenantID)
	_ = countRow.Scan(&total)

	return results, total, nil
}

func (p *PostgresService) Approve(ctx context.Context, tenantID, approvalID, decidedBy string) (*ApprovalRequest, error) {
	a, err := p.GetApproval(ctx, tenantID, approvalID)
	if err != nil {
		return nil, err
	}
	if a.Status != ApprovalStatusPending {
		if a.Status == ApprovalStatusExpired {
			return nil, ErrApprovalExpired
		}
		return nil, ErrApprovalAlreadyDecided
	}

	res, err := p.db.ExecContext(ctx, `
		UPDATE ap_approval_request SET status = 'approved', decided_by = $1, decided_at = CURRENT_TIMESTAMP
		WHERE approval_id = $2 AND tenant_id = $3 AND status = 'pending';
	`, decidedBy, approvalID, tenantID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrApprovalAlreadyDecided
	}
	return p.GetApproval(ctx, tenantID, approvalID)
}

func (p *PostgresService) Reject(ctx context.Context, tenantID, approvalID, decidedBy, reason string) (*ApprovalRequest, error) {
	a, err := p.GetApproval(ctx, tenantID, approvalID)
	if err != nil {
		return nil, err
	}
	if a.Status != ApprovalStatusPending {
		if a.Status == ApprovalStatusExpired {
			return nil, ErrApprovalExpired
		}
		return nil, ErrApprovalAlreadyDecided
	}

	res, err := p.db.ExecContext(ctx, `
		UPDATE ap_approval_request SET status = 'rejected', decided_by = $1, decided_at = CURRENT_TIMESTAMP, rejection_reason = $2
		WHERE approval_id = $3 AND tenant_id = $4 AND status = 'pending';
	`, decidedBy, reason, approvalID, tenantID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrApprovalAlreadyDecided
	}
	return p.GetApproval(ctx, tenantID, approvalID)
}

// ConsumeApproval performs the check-and-flip atomically in a single
// UPDATE ... WHERE status = 'approved' statement, so two concurrent replays
// racing on the same approval_id can never both succeed (the second UPDATE
// affects zero rows).
func (p *PostgresService) ConsumeApproval(ctx context.Context, tenantID, approvalID, projectID, agentID string, amountBaseUnits int64) error {
	a, err := p.GetApproval(ctx, tenantID, approvalID)
	if err != nil {
		return err
	}
	if err := checkBindingAndFreshness(a, projectID, agentID, amountBaseUnits, time.Now().Unix()); err != nil {
		return err
	}

	res, err := p.db.ExecContext(ctx, `
		UPDATE ap_approval_request SET status = 'consumed'
		WHERE approval_id = $1 AND tenant_id = $2 AND status = 'approved';
	`, approvalID, tenantID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrApprovalAlreadyConsumed
	}
	return nil
}

var _ Service = (*MemoryService)(nil)
var _ Service = (*PostgresService)(nil)
