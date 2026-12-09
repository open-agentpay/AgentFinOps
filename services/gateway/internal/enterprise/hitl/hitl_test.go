package hitl

import (
	"context"
	"testing"

	"github.com/open-agentpay/agent-core-sdk/gateway/agent"
)

func newTestEnforcer(t *testing.T) (*Enforcer, Service, *MemoryPolicyProvider) {
	t.Helper()
	svc := NewMemoryService()
	policies := NewMemoryPolicyProvider()
	enf := NewEnforcer(nil, svc, policies)
	return enf, svc, policies
}

func testAgentIdentity() *agent.AgentIdentity {
	return &agent.AgentIdentity{
		AgentID:   "agent_1",
		TenantID:  "ten_test",
		ProjectID: "proj_1",
		Status:    agent.AgentStatusActive,
	}
}

// Case 1: amount within the auto-release threshold -> allowed immediately,
// no approval request is created.
func TestEnforcer_SmallAmount_AutoRelease(t *testing.T) {
	ctx := context.Background()
	enf, svc, policies := newTestEnforcer(t)
	_ = policies.SetPolicy(ctx, "ten_test", "", "", HITLPolicy{
		Enabled:              true,
		ThresholdBaseUnits:   1_000_000,
		SingleTxCapBaseUnits: 50_000_000,
	})

	dec := enf.EvaluatePolicy(ctx, &agent.PolicyRequest{Agent: testAgentIdentity(), AmountBase: 500_000})
	if !dec.Allowed {
		t.Fatalf("expected auto-release allow, got rejection: %s - %s", dec.ReasonCode, dec.Reason)
	}

	_, total, _ := svc.ListApprovals(ctx, "ten_test", "", 10, 0)
	if total != 0 {
		t.Fatalf("expected no approval request created for small amount, got %d", total)
	}
}

// Case 2: amount above the single-tx hard cap -> rejected immediately, no
// amount of human approval can override this tier.
func TestEnforcer_AboveSingleTxCap_HardBlock(t *testing.T) {
	ctx := context.Background()
	enf, _, policies := newTestEnforcer(t)
	_ = policies.SetPolicy(ctx, "ten_test", "", "", HITLPolicy{
		Enabled:              true,
		ThresholdBaseUnits:   1_000_000,
		SingleTxCapBaseUnits: 50_000_000,
	})

	dec := enf.EvaluatePolicy(ctx, &agent.PolicyRequest{Agent: testAgentIdentity(), AmountBase: 60_000_000})
	if dec.Allowed || dec.ReasonCode != CodeSingleTxCapExceeded {
		t.Fatalf("expected %s, got allowed=%v code=%s", CodeSingleTxCapExceeded, dec.Allowed, dec.ReasonCode)
	}
}

// Case 3: mid-tier amount with no approval_id presented -> 402-equivalent
// suspend: rejected with ERR_HITL_APPROVAL_REQUIRED and a freshly-created
// pending approval request.
func TestEnforcer_MidAmount_NoApproval_SuspendsAndCreatesRequest(t *testing.T) {
	ctx := context.Background()
	enf, svc, policies := newTestEnforcer(t)
	_ = policies.SetPolicy(ctx, "ten_test", "", "", HITLPolicy{
		Enabled:              true,
		ThresholdBaseUnits:   1_000_000,
		SingleTxCapBaseUnits: 50_000_000,
	})

	dec := enf.EvaluatePolicy(ctx, &agent.PolicyRequest{Agent: testAgentIdentity(), AmountBase: 10_000_000})
	if dec.Allowed || dec.ReasonCode != CodeHITLApprovalRequired {
		t.Fatalf("expected %s, got allowed=%v code=%s", CodeHITLApprovalRequired, dec.Allowed, dec.ReasonCode)
	}
	approvalID, _ := dec.Extra["approval_id"].(string)
	if approvalID == "" {
		t.Fatalf("expected approval_id in decision Extra, got none")
	}

	approval, err := svc.GetApproval(ctx, "ten_test", approvalID)
	if err != nil {
		t.Fatalf("expected created approval to be retrievable: %v", err)
	}
	if approval.Status != ApprovalStatusPending {
		t.Fatalf("expected status pending, got %s", approval.Status)
	}
}

// Case 4: full happy path — pending -> approved -> replay with approval_id
// allowed -> Capture succeeds -> RecordSpend consumes -> second replay with
// the same approval_id is rejected (single-use / anti-replay).
func TestEnforcer_FullLifecycle_ApproveThenConsumeThenReplayBlocked(t *testing.T) {
	ctx := context.Background()
	enf, svc, policies := newTestEnforcer(t)
	_ = policies.SetPolicy(ctx, "ten_test", "", "", HITLPolicy{
		Enabled:              true,
		ThresholdBaseUnits:   1_000_000,
		SingleTxCapBaseUnits: 50_000_000,
	})
	recorder := NewRecorder(nil, svc)

	// Step 1: first attempt, no approval_id -> suspended, approval created.
	dec1 := enf.EvaluatePolicy(ctx, &agent.PolicyRequest{Agent: testAgentIdentity(), AmountBase: 10_000_000})
	approvalID := dec1.Extra["approval_id"].(string)

	// Step 2: human approves via Console/webhook.
	if _, err := svc.Approve(ctx, "ten_test", approvalID, "manager_01"); err != nil {
		t.Fatalf("approve failed: %v", err)
	}

	// Step 3: client replays with X-AgentPay-Approval-Id -> allowed.
	req := &agent.PolicyRequest{
		Agent:      testAgentIdentity(),
		AmountBase: 10_000_000,
		Metadata:   map[string]interface{}{MetadataApprovalIDKey: approvalID},
	}
	dec2 := enf.EvaluatePolicy(ctx, req)
	if !dec2.Allowed {
		t.Fatalf("expected replay with approved approval_id to be allowed, got %s - %s", dec2.ReasonCode, dec2.Reason)
	}

	// Step 4: gateway completes Capture, calls RecordSpend -> approval consumed.
	if err := recorder.RecordSpend(ctx, &agent.SpendRecord{
		TenantID:   "ten_test",
		ProjectID:  "proj_1",
		AgentID:    "agent_1",
		AmountBase: 10_000_000,
		Metadata:   map[string]interface{}{MetadataApprovalIDKey: approvalID},
	}); err != nil {
		t.Fatalf("RecordSpend failed to consume approval: %v", err)
	}

	approval, _ := svc.GetApproval(ctx, "ten_test", approvalID)
	if approval.Status != ApprovalStatusConsumed {
		t.Fatalf("expected status consumed, got %s", approval.Status)
	}

	// Step 5: malicious or buggy client replays the SAME approval_id again
	// -> must be rejected (anti-replay / single-use invariant).
	dec3 := enf.EvaluatePolicy(ctx, req)
	if dec3.Allowed || dec3.ReasonCode != CodeApprovalAlreadyConsumedErr {
		t.Fatalf("expected replay of consumed approval to be blocked with %s, got allowed=%v code=%s",
			CodeApprovalAlreadyConsumedErr, dec3.Allowed, dec3.ReasonCode)
	}
}

// Case 5: human rejects -> replay must be blocked, not silently retried.
func TestService_Reject_BlocksSubsequentConsume(t *testing.T) {
	ctx := context.Background()
	svc := NewMemoryService()

	approval, err := svc.CreateApproval(ctx, &CreateApprovalInput{
		TenantID:        "ten_test",
		ProjectID:       "proj_1",
		AgentID:         "agent_1",
		AmountBaseUnits: 10_000_000,
		TriggerReason:   "threshold_exceeded",
	})
	if err != nil {
		t.Fatalf("create approval failed: %v", err)
	}

	if _, err := svc.Reject(ctx, "ten_test", approval.ApprovalID, "manager_01", "budget concerns"); err != nil {
		t.Fatalf("reject failed: %v", err)
	}

	if err := svc.ConsumeApproval(ctx, "ten_test", approval.ApprovalID, "proj_1", "agent_1", 10_000_000); err == nil {
		t.Fatalf("expected consume of a rejected approval to fail, got nil error")
	}
}

// Case 6: TTL expiry — a pending approval past its expires_at must be
// lazily transitioned to expired on read and must never be consumable.
func TestService_TTLExpiry_BlocksApproveAndConsume(t *testing.T) {
	ctx := context.Background()
	svc := NewMemoryService()

	approval, err := svc.CreateApproval(ctx, &CreateApprovalInput{
		TenantID:        "ten_test",
		ProjectID:       "proj_1",
		AgentID:         "agent_1",
		AmountBaseUnits: 10_000_000,
		TriggerReason:   "threshold_exceeded",
		TimeoutSeconds:  1,
	})
	if err != nil {
		t.Fatalf("create approval failed: %v", err)
	}

	// Force the clock forward by rewriting expires_at into the past,
	// simulating TTL elapse without sleeping in the test.
	svc.mu.Lock()
	svc.approvals[approval.ApprovalID].ExpiresAt = 0
	svc.mu.Unlock()

	got, err := svc.GetApproval(ctx, "ten_test", approval.ApprovalID)
	if err != nil {
		t.Fatalf("get approval failed: %v", err)
	}
	if got.Status != ApprovalStatusExpired {
		t.Fatalf("expected lazy expiry to status=expired, got %s", got.Status)
	}

	if _, err := svc.Approve(ctx, "ten_test", approval.ApprovalID, "manager_01"); err != ErrApprovalExpired {
		t.Fatalf("expected ErrApprovalExpired on approve, got %v", err)
	}
}

// Case 7: five-tuple binding — an approval issued for one (project, agent,
// amount) must not be usable to authorize a request with a different
// project, agent, or amount, even if the approval is otherwise valid.
func TestService_ConsumeApproval_BindingMismatchRejected(t *testing.T) {
	ctx := context.Background()
	svc := NewMemoryService()

	approval, err := svc.CreateApproval(ctx, &CreateApprovalInput{
		TenantID:        "ten_test",
		ProjectID:       "proj_1",
		AgentID:         "agent_1",
		AmountBaseUnits: 10_000_000,
		TriggerReason:   "threshold_exceeded",
	})
	if err != nil {
		t.Fatalf("create approval failed: %v", err)
	}
	if _, err := svc.Approve(ctx, "ten_test", approval.ApprovalID, "manager_01"); err != nil {
		t.Fatalf("approve failed: %v", err)
	}

	// Different amount than what was approved -> must be rejected.
	if err := svc.ConsumeApproval(ctx, "ten_test", approval.ApprovalID, "proj_1", "agent_1", 20_000_000); err != ErrApprovalBindingMismatch {
		t.Fatalf("expected ErrApprovalBindingMismatch for amount mismatch, got %v", err)
	}

	// Different agent than what was approved -> must be rejected.
	if err := svc.ConsumeApproval(ctx, "ten_test", approval.ApprovalID, "proj_1", "agent_2", 10_000_000); err != ErrApprovalBindingMismatch {
		t.Fatalf("expected ErrApprovalBindingMismatch for agent mismatch, got %v", err)
	}

	// Correct binding -> must succeed.
	if err := svc.ConsumeApproval(ctx, "ten_test", approval.ApprovalID, "proj_1", "agent_1", 10_000_000); err != nil {
		t.Fatalf("expected matching binding to consume successfully, got %v", err)
	}
}

// Case 8: policy disabled (the safe default) -> HITL never intervenes,
// even for a very large amount.
func TestEnforcer_PolicyDisabled_AlwaysAllows(t *testing.T) {
	ctx := context.Background()
	enf, _, _ := newTestEnforcer(t)
	// No SetPolicy call -> falls back to defaultHITLPolicy{Enabled: false}.

	dec := enf.EvaluatePolicy(ctx, &agent.PolicyRequest{Agent: testAgentIdentity(), AmountBase: 999_000_000})
	if !dec.Allowed {
		t.Fatalf("expected HITL-disabled scope to always allow, got rejection: %s - %s", dec.ReasonCode, dec.Reason)
	}
}
