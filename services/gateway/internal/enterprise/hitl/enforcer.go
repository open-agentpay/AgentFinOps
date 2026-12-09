package hitl

import (
	"context"
	"time"

	"github.com/open-agentpay/agent-core-sdk/gateway/agent"
)

// Standard reason codes for the HITL decision layer. CodeSingleTxCapExceeded
// intentionally matches the bare string already used by the T6.4 demo and
// README (not the ERR_-prefixed convention used elsewhere) for backward
// compatibility with existing client-side error handling.
const (
	CodeSingleTxCapExceeded     = "SINGLE_TX_CAP_EXCEEDED"
	CodeHITLApprovalRequired    = "ERR_HITL_APPROVAL_REQUIRED"
	CodeApprovalNotFoundErr     = "ERR_APPROVAL_NOT_FOUND"
	CodeApprovalNotApproved     = "ERR_APPROVAL_NOT_APPROVED"
	CodeApprovalExpiredErr      = "ERR_APPROVAL_EXPIRED"
	CodeApprovalAlreadyConsumedErr = "ERR_APPROVAL_ALREADY_CONSUMED"
	CodeApprovalBindingMismatchErr = "ERR_APPROVAL_BINDING_MISMATCH"
)

// MetadataApprovalIDKey is the PolicyRequest.Metadata key a caller must set
// to present a previously-approved approval_id on a replay. Wiring the
// X-AgentPay-Approval-Id HTTP header into this metadata key happens at the
// x402 handler layer (agent-core-sdk), tracked as a separate follow-up task;
// until then this enforcer can be exercised directly by passing Metadata.
const MetadataApprovalIDKey = "approval_id"

// Enforcer implements agent.PolicyEvaluator. It wraps an inner evaluator
// (typically the enterprise cascade quota enforcer) and applies the HITL
// three-tier risk decision on top, per docs/plans/2026-11-07-hitl-approval-architecture.md
// section 2.1:
//
//	amount <= threshold                 -> fall through (inner decision stands)
//	threshold < amount <= single_tx_cap -> require a valid, matching, unconsumed approval_id
//	amount > single_tx_cap              -> hard reject (SINGLE_TX_CAP_EXCEEDED)
//
// The inner evaluator always runs FIRST: a quota/rate/kill-switch rejection
// takes priority over and short-circuits the HITL decision, matching how
// quota.CascadeQuotaEnforcer wraps the base agent.Enforcer.
type Enforcer struct {
	inner    agent.PolicyEvaluator // may be nil
	svc      Service
	policies PolicyProvider
}

func NewEnforcer(inner agent.PolicyEvaluator, svc Service, policies PolicyProvider) *Enforcer {
	return &Enforcer{inner: inner, svc: svc, policies: policies}
}

func (e *Enforcer) EvaluatePolicy(ctx context.Context, req *agent.PolicyRequest) agent.PolicyDecision {
	if e.inner != nil {
		decision := e.inner.EvaluatePolicy(ctx, req)
		if !decision.Allowed {
			return decision
		}
	}

	if req == nil || req.Agent == nil {
		return agent.PolicyDecision{Allowed: true, ReasonCode: agent.CodeAllow, Reason: "No agent identity to enforce HITL policy"}
	}

	tenantID := req.Agent.TenantID
	projectID := req.Agent.ProjectID
	agentID := req.Agent.AgentID
	amount := req.AmountBase

	if e.policies == nil || e.svc == nil {
		return agent.PolicyDecision{Allowed: true, ReasonCode: agent.CodeAllow, Reason: "HITL not configured"}
	}

	policy, err := e.policies.GetPolicy(ctx, tenantID, projectID, agentID)
	if err != nil || policy == nil || !policy.Enabled {
		return agent.PolicyDecision{Allowed: true, ReasonCode: agent.CodeAllow, Reason: "HITL disabled for this scope"}
	}

	// Tier 3: hard block, no amount of human approval can override this.
	if policy.SingleTxCapBaseUnits > 0 && amount > policy.SingleTxCapBaseUnits {
		return agent.PolicyDecision{
			Allowed:    false,
			ReasonCode: CodeSingleTxCapExceeded,
			Reason:     "requested amount exceeds the tenant's single-transaction hard cap",
			RuleID:     "rule_hitl_single_tx_cap",
			Extra: map[string]interface{}{
				"amount_base_units":        amount,
				"single_tx_cap_base_units": policy.SingleTxCapBaseUnits,
			},
		}
	}

	// Tier 1: small amount, local auto-release, HITL not involved.
	if policy.ThresholdBaseUnits <= 0 || amount <= policy.ThresholdBaseUnits {
		return agent.PolicyDecision{Allowed: true, ReasonCode: agent.CodeAllow, Reason: "amount within HITL auto-release threshold"}
	}

	// Tier 2: mid-size amount, requires a human-approved approval_id.
	approvalID, _ := req.Metadata[MetadataApprovalIDKey].(string)
	if approvalID == "" {
		input := &CreateApprovalInput{
			TenantID:        tenantID,
			ProjectID:       projectID,
			AgentID:         agentID,
			AmountBaseUnits: amount,
			TriggerReason:   "threshold_exceeded",
			TimeoutSeconds:  policy.ApprovalTimeoutSeconds,
		}
		approval, err := e.svc.CreateApproval(ctx, input)
		if err != nil {
			return agent.PolicyDecision{Allowed: false, ReasonCode: "ERR_HITL_CREATE_FAILED", Reason: err.Error()}
		}
		return agent.PolicyDecision{
			Allowed:    false,
			ReasonCode: CodeHITLApprovalRequired,
			Reason:     "amount exceeds auto-release threshold, awaiting human approval",
			RuleID:     "rule_hitl_approval_required",
			Extra: map[string]interface{}{
				"approval_id": approval.ApprovalID,
				"expires_at":  approval.ExpiresAt,
			},
		}
	}

	approval, err := e.svc.GetApproval(ctx, tenantID, approvalID)
	if err != nil {
		return agent.PolicyDecision{Allowed: false, ReasonCode: CodeApprovalNotFoundErr, Reason: err.Error()}
	}
	if bindingErr := checkBindingAndFreshness(approval, projectID, agentID, amount, time.Now().Unix()); bindingErr != nil {
		return agent.PolicyDecision{Allowed: false, ReasonCode: reasonCodeFor(bindingErr), Reason: bindingErr.Error()}
	}

	return agent.PolicyDecision{
		Allowed:    true,
		ReasonCode: agent.CodeAllow,
		Reason:     "HITL approval verified",
		Extra: map[string]interface{}{
			"approval_id": approval.ApprovalID,
		},
	}
}

func reasonCodeFor(err error) string {
	switch err {
	case ErrApprovalAlreadyConsumed:
		return CodeApprovalAlreadyConsumedErr
	case ErrApprovalExpired:
		return CodeApprovalExpiredErr
	case ErrApprovalBindingMismatch:
		return CodeApprovalBindingMismatchErr
	case ErrApprovalNotPending:
		return CodeApprovalNotApproved
	default:
		return CodeApprovalNotFoundErr
	}
}

var _ agent.PolicyEvaluator = (*Enforcer)(nil)
