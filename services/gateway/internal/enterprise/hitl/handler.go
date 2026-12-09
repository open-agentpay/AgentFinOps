package hitl

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Handler serves the console-facing REST API under
// /api/v1/tenants/{tenantID}/approvals[/{approvalID}[/approve|reject]],
// per design spec section 4.3. Mirrors the URL-parsing and error-mapping
// conventions used by department.Handler.
type Handler struct {
	svc Service
}

func NewHandler(svc Service) *Handler {
	return &Handler{svc: svc}
}

// NewHTTPHandler is an alias for NewHandler for explicit naming, matching
// the department package's convention.
func NewHTTPHandler(svc Service) *Handler {
	return NewHandler(svc)
}

// ServeHTTP handles requests under /api/v1/tenants/{tenantID}/approvals.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Path pattern: /api/v1/tenants/{tenantID}/approvals[/{approvalID}[/approve|reject]]
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// Expected parts: ["api", "v1", "tenants", tenantID, "approvals", ...optional approvalID, ...optional action]
	if len(parts) < 5 || parts[2] != "tenants" || parts[4] != "approvals" {
		http.NotFound(w, r)
		return
	}

	tenantID := parts[3]
	var approvalID, action string
	if len(parts) >= 6 {
		approvalID = parts[5]
	}
	if len(parts) >= 7 {
		action = parts[6]
	}

	w.Header().Set("Content-Type", "application/json")

	switch {
	case approvalID == "" && r.Method == http.MethodGet:
		h.handleList(w, r, tenantID)
	case approvalID != "" && action == "" && r.Method == http.MethodGet:
		h.handleGet(w, r, tenantID, approvalID)
	case approvalID != "" && action == "approve" && r.Method == http.MethodPost:
		h.handleApprove(w, r, tenantID, approvalID)
	case approvalID != "" && action == "reject" && r.Method == http.MethodPost:
		h.handleReject(w, r, tenantID, approvalID)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed for this path")
	}
}

func (h *Handler) handleList(w http.ResponseWriter, r *http.Request, tenantID string) {
	status := ApprovalStatus(r.URL.Query().Get("status"))
	limit := 50
	offset := 0

	approvals, total, err := h.svc.ListApprovals(r.Context(), tenantID, status, limit, offset)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"approvals": approvals,
		"total":     total,
	})
}

func (h *Handler) handleGet(w http.ResponseWriter, r *http.Request, tenantID, approvalID string) {
	approval, err := h.svc.GetApproval(r.Context(), tenantID, approvalID)
	if err != nil {
		h.handleDomainError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"approval": approval})
}

func (h *Handler) handleApprove(w http.ResponseWriter, r *http.Request, tenantID, approvalID string) {
	var body struct {
		DecidedBy string `json:"decided_by"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body) // decided_by is optional for a console-initiated approve

	approval, err := h.svc.Approve(r.Context(), tenantID, approvalID, body.DecidedBy)
	if err != nil {
		h.handleDomainError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"approval": approval})
}

func (h *Handler) handleReject(w http.ResponseWriter, r *http.Request, tenantID, approvalID string) {
	var body struct {
		DecidedBy string `json:"decided_by"`
		Reason    string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	approval, err := h.svc.Reject(r.Context(), tenantID, approvalID, body.DecidedBy, body.Reason)
	if err != nil {
		h.handleDomainError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"approval": approval})
}

func (h *Handler) handleDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrApprovalNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrApprovalTenantMismatch):
		writeJSONError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrApprovalAlreadyDecided), errors.Is(err, ErrApprovalAlreadyConsumed):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrApprovalExpired):
		writeJSONError(w, http.StatusGone, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}
