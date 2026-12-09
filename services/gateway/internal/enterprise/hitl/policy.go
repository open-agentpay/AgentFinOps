package hitl

import (
	"context"
	"database/sql"
	"sync"
)

// HITLPolicy configures the three-tier risk decision for a given scope
// (tenant, project, or agent). See design spec section 2.1:
//   amount <= ThresholdBaseUnits                        -> auto-release
//   ThresholdBaseUnits < amount <= SingleTxCapBaseUnits  -> HITL approval
//   amount > SingleTxCapBaseUnits                        -> hard block
type HITLPolicy struct {
	Enabled                bool  `json:"enabled"`
	ThresholdBaseUnits      int64 `json:"threshold_base_units"`
	SingleTxCapBaseUnits    int64 `json:"single_tx_cap_base_units"`
	ApprovalTimeoutSeconds  int   `json:"approval_timeout_seconds"`
}

// defaultHITLPolicy disables HITL unless a tenant/project/agent explicitly
// opts in, so rolling this module out never changes behavior for existing
// tenants that have not configured a policy yet.
var defaultHITLPolicy = HITLPolicy{Enabled: false}

// PolicyProvider resolves the effective HITLPolicy for a request, falling
// back from the most specific scope (agent) to the least specific (tenant).
type PolicyProvider interface {
	GetPolicy(ctx context.Context, tenantID, projectID, agentID string) (*HITLPolicy, error)
	SetPolicy(ctx context.Context, tenantID, projectID, agentID string, policy HITLPolicy) error
}

// ----------------------------------------------------------------------------
// In-Memory Implementation
// ----------------------------------------------------------------------------

type MemoryPolicyProvider struct {
	mu       sync.RWMutex
	policies map[string]HITLPolicy // key: "tenant|project|agent" at the scope it was set
}

func NewMemoryPolicyProvider() *MemoryPolicyProvider {
	return &MemoryPolicyProvider{policies: make(map[string]HITLPolicy)}
}

func policyKey(tenantID, projectID, agentID string) string {
	return tenantID + "|" + projectID + "|" + agentID
}

func (p *MemoryPolicyProvider) SetPolicy(_ context.Context, tenantID, projectID, agentID string, policy HITLPolicy) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.policies[policyKey(tenantID, projectID, agentID)] = policy
	return nil
}

// GetPolicy checks, in order: agent-level, project-level, tenant-level, then
// the safe disabled default.
func (p *MemoryPolicyProvider) GetPolicy(_ context.Context, tenantID, projectID, agentID string) (*HITLPolicy, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if agentID != "" {
		if pol, ok := p.policies[policyKey(tenantID, projectID, agentID)]; ok {
			return &pol, nil
		}
	}
	if projectID != "" {
		if pol, ok := p.policies[policyKey(tenantID, projectID, "")]; ok {
			return &pol, nil
		}
	}
	if pol, ok := p.policies[policyKey(tenantID, "", "")]; ok {
		return &pol, nil
	}
	fallback := defaultHITLPolicy
	return &fallback, nil
}

// ----------------------------------------------------------------------------
// PostgreSQL Implementation
// ----------------------------------------------------------------------------

type PostgresPolicyProvider struct {
	db *sql.DB
}

func NewPostgresPolicyProvider(db *sql.DB) *PostgresPolicyProvider {
	p := &PostgresPolicyProvider{db: db}
	_ = p.InitSchema(context.Background())
	return p
}

// InitSchema ensures the ap_hitl_policy configuration table exists. Safe to
// call repeatedly (idempotent, matches the IF NOT EXISTS pattern used by
// sibling enterprise/* modules).
func (p *PostgresPolicyProvider) InitSchema(ctx context.Context) error {
	ddl := `
	CREATE TABLE IF NOT EXISTS ap_hitl_policy (
		tenant_id VARCHAR(64) NOT NULL,
		project_id VARCHAR(64) NOT NULL DEFAULT '',
		agent_id VARCHAR(64) NOT NULL DEFAULT '',
		enabled BOOLEAN NOT NULL DEFAULT FALSE,
		threshold_base_units BIGINT NOT NULL DEFAULT 0,
		single_tx_cap_base_units BIGINT NOT NULL DEFAULT 0,
		approval_timeout_seconds INT NOT NULL DEFAULT 1800,
		created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (tenant_id, project_id, agent_id)
	);
	`
	_, err := p.db.ExecContext(ctx, ddl)
	return err
}

func (p *PostgresPolicyProvider) SetPolicy(ctx context.Context, tenantID, projectID, agentID string, policy HITLPolicy) error {
	timeout := policy.ApprovalTimeoutSeconds
	if timeout <= 0 {
		timeout = defaultApprovalTimeoutSeconds
	}
	_, err := p.db.ExecContext(ctx, `
		INSERT INTO ap_hitl_policy (tenant_id, project_id, agent_id, enabled, threshold_base_units, single_tx_cap_base_units, approval_timeout_seconds, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, CURRENT_TIMESTAMP)
		ON CONFLICT (tenant_id, project_id, agent_id) DO UPDATE SET
			enabled = EXCLUDED.enabled,
			threshold_base_units = EXCLUDED.threshold_base_units,
			single_tx_cap_base_units = EXCLUDED.single_tx_cap_base_units,
			approval_timeout_seconds = EXCLUDED.approval_timeout_seconds,
			updated_at = CURRENT_TIMESTAMP;
	`, tenantID, projectID, agentID, policy.Enabled, policy.ThresholdBaseUnits, policy.SingleTxCapBaseUnits, timeout)
	return err
}

func (p *PostgresPolicyProvider) GetPolicy(ctx context.Context, tenantID, projectID, agentID string) (*HITLPolicy, error) {
	rows := []struct{ project, agent string }{
		{projectID, agentID},
		{projectID, ""},
		{"", ""},
	}
	for _, r := range rows {
		var pol HITLPolicy
		err := p.db.QueryRowContext(ctx, `
			SELECT enabled, threshold_base_units, single_tx_cap_base_units, approval_timeout_seconds
			FROM ap_hitl_policy
			WHERE tenant_id = $1 AND project_id = $2 AND agent_id = $3;
		`, tenantID, r.project, r.agent).Scan(&pol.Enabled, &pol.ThresholdBaseUnits, &pol.SingleTxCapBaseUnits, &pol.ApprovalTimeoutSeconds)
		if err == nil {
			return &pol, nil
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
	}
	fallback := defaultHITLPolicy
	return &fallback, nil
}

var _ PolicyProvider = (*MemoryPolicyProvider)(nil)
var _ PolicyProvider = (*PostgresPolicyProvider)(nil)
