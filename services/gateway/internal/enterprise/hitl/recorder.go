package hitl

import (
	"context"

	"github.com/open-agentpay/agent-core-sdk/gateway/agent"
)

// Recorder implements agent.SpendRecorder. It delegates to an inner
// recorder first (e.g. the cascade quota/budget recorder, so project and
// department accumulators are always updated), then — if the captured
// request carried an approval_id — consumes that approval exactly once.
//
// This is the security-critical half of the single-use guarantee described
// in the design spec section 5.2: a PolicyEvaluator pass only ever *checks*
// that an approval is still approved; it is this RecordSpend call, invoked
// by the gateway after the upstream call actually succeeds and funds are
// captured, that performs the one-time flip to "consumed".
type Recorder struct {
	inner agent.SpendRecorder // may be nil
	svc   Service
}

func NewRecorder(inner agent.SpendRecorder, svc Service) *Recorder {
	return &Recorder{inner: inner, svc: svc}
}

func (r *Recorder) RecordSpend(ctx context.Context, record *agent.SpendRecord) error {
	var innerErr error
	if r.inner != nil {
		innerErr = r.inner.RecordSpend(ctx, record)
	}

	if record == nil || r.svc == nil {
		return innerErr
	}

	approvalID, _ := record.Metadata[MetadataApprovalIDKey].(string)
	if approvalID == "" {
		return innerErr
	}

	if consumeErr := r.svc.ConsumeApproval(ctx, record.TenantID, approvalID, record.ProjectID, record.AgentID, record.AmountBase); consumeErr != nil {
		if innerErr != nil {
			return innerErr
		}
		return consumeErr
	}
	return innerErr
}

var _ agent.SpendRecorder = (*Recorder)(nil)
