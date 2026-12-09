package hitl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentfinops/agentfinops-gateway/internal/enterprise/hitl/channels"
)

// fakeChannel is a minimal channels.Channel used only to exercise
// WebhookHandler's routing and domain-error-mapping logic without pulling in
// any real platform's signing/crypto scheme.
type fakeChannel struct {
	name       string
	nextAction *channels.CallbackAction
	verifyErr  error
}

func (f *fakeChannel) Name() string { return f.name }

func (f *fakeChannel) SendApprovalCard(_ context.Context, _ *channels.Card) (string, error) {
	return "fake_msg_id", nil
}

func (f *fakeChannel) VerifyCallback(_ context.Context, _ http.Header, _ []byte) (*channels.CallbackAction, error) {
	if f.verifyErr != nil {
		return nil, f.verifyErr
	}
	return f.nextAction, nil
}

var _ channels.Channel = (*fakeChannel)(nil)

func TestWebhookHandler_ApproveFlow_EndToEnd(t *testing.T) {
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

	registry := channels.NewRegistry()
	registry.Register(&fakeChannel{
		name: "feishu",
		nextAction: &channels.CallbackAction{
			ApprovalID: approval.ApprovalID,
			Decision:   channels.DecisionApprove,
			DecidedBy:  "ou_manager_01",
		},
	})

	handler := NewWebhookHandler(svc, registry)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/approvals/feishu", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}

	got, err := svc.GetApproval(ctx, "ten_test", approval.ApprovalID)
	if err != nil {
		t.Fatalf("get approval failed: %v", err)
	}
	if got.Status != ApprovalStatusApproved {
		t.Fatalf("expected status approved after webhook callback, got %s", got.Status)
	}
	if got.DecidedBy == nil || *got.DecidedBy != "ou_manager_01" {
		t.Fatalf("expected decided_by to be set from callback action, got %v", got.DecidedBy)
	}
}

func TestWebhookHandler_SignatureVerificationFailed_RejectsWithoutMutating(t *testing.T) {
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

	registry := channels.NewRegistry()
	registry.Register(&fakeChannel{
		name:      "feishu",
		verifyErr: errHMACMismatch,
	})

	handler := NewWebhookHandler(svc, registry)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/approvals/feishu", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for signature failure, got %d: %s", rec.Code, rec.Body.String())
	}

	got, err := svc.GetApproval(ctx, "ten_test", approval.ApprovalID)
	if err != nil {
		t.Fatalf("get approval failed: %v", err)
	}
	if got.Status != ApprovalStatusPending {
		t.Fatalf("expected approval to remain pending after a failed-verification callback, got %s", got.Status)
	}
}

func TestService_GetApprovalByID_BypassesTenantCheck(t *testing.T) {
	ctx := context.Background()
	svc := NewMemoryService()

	approval, err := svc.CreateApproval(ctx, &CreateApprovalInput{
		TenantID:        "ten_test",
		ProjectID:       "proj_1",
		AgentID:         "agent_1",
		AmountBaseUnits: 10_000_000,
	})
	if err != nil {
		t.Fatalf("create approval failed: %v", err)
	}

	got, err := svc.GetApprovalByID(ctx, approval.ApprovalID)
	if err != nil {
		t.Fatalf("GetApprovalByID failed: %v", err)
	}
	if got.TenantID != "ten_test" {
		t.Fatalf("expected resolved tenant_id ten_test, got %s", got.TenantID)
	}
}

var errHMACMismatch = &verificationError{"signature mismatch"}

type verificationError struct{ msg string }

func (e *verificationError) Error() string { return e.msg }
