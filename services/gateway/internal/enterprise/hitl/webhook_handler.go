package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/agentfinops/agentfinops-gateway/internal/enterprise/hitl/channels"
)

// WebhookHandler routes POST /api/v1/webhooks/approvals/{channel} — the
// public endpoint each IM platform calls back when an approver taps
// "Approve"/"Reject" on a card. Per design spec security invariant #4, every
// request is signature-verified by the channel's own CallbackVerifier BEFORE
// any approval state is read or mutated.
type WebhookHandler struct {
	svc      Service
	registry *channels.Registry
}

func NewWebhookHandler(svc Service, registry *channels.Registry) *WebhookHandler {
	return &WebhookHandler{svc: svc, registry: registry}
}

// ServeHTTP handles the path pattern /api/v1/webhooks/approvals/{channel}.
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// Expected: ["api", "v1", "webhooks", "approvals", channelName]
	if len(parts) < 5 || parts[2] != "webhooks" || parts[3] != "approvals" {
		http.NotFound(w, r)
		return
	}
	channelName := parts[4]

	channel, ok := h.registry.Get(channelName)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "unknown or unconfigured approval channel: "+channelName)
		return
	}

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Error("failed to read hitl webhook body", slog.String("channel", channelName), slog.Any("error", err))
		writeJSONError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	action, err := channel.VerifyCallback(r.Context(), r.Header, bodyBytes)
	if err != nil {
		// Signature/timestamp/token failures are logged at WARN, not ERROR:
		// an attacker probing this endpoint is expected traffic, not a bug.
		slog.Warn("hitl webhook callback verification failed",
			slog.String("channel", channelName),
			slog.Any("error", err),
		)
		writeJSONError(w, http.StatusUnauthorized, "callback verification failed")
		return
	}

	slog.Info("hitl webhook callback verified",
		slog.String("channel", channelName),
		slog.String("approval_id", action.ApprovalID),
		slog.String("decision", action.Decision),
		slog.String("decided_by", action.DecidedBy),
	)

	tenantID := h.resolveTenantID(r.Context(), action.ApprovalID)
	if tenantID == "" {
		writeJSONError(w, http.StatusNotFound, "approval request not found")
		return
	}

	var decideErr error
	switch action.Decision {
	case channels.DecisionApprove:
		_, decideErr = h.svc.Approve(r.Context(), tenantID, action.ApprovalID, action.DecidedBy)
	case channels.DecisionReject:
		_, decideErr = h.svc.Reject(r.Context(), tenantID, action.ApprovalID, action.DecidedBy, action.Reason)
	default:
		writeJSONError(w, http.StatusBadRequest, "unrecognized decision value: "+action.Decision)
		return
	}

	if decideErr != nil {
		h.handleDomainError(w, decideErr)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
}

// resolveTenantID looks up which tenant an approval_id belongs to without
// requiring the webhook payload itself to carry (and thus let a forged
// callback spoof) a tenant_id. Safe to call here only because the caller
// (ServeHTTP) has already verified the callback's signature — see
// Service.GetApprovalByID's doc comment for why this bypass exists and must
// not be exposed on any other code path.
func (h *WebhookHandler) resolveTenantID(ctx context.Context, approvalID string) string {
	approval, err := h.svc.GetApprovalByID(ctx, approvalID)
	if err != nil || approval == nil {
		return ""
	}
	return approval.TenantID
}

func (h *WebhookHandler) handleDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrApprovalNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrApprovalAlreadyDecided), errors.Is(err, ErrApprovalAlreadyConsumed):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrApprovalExpired):
		writeJSONError(w, http.StatusGone, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{"message": msg},
	})
}
