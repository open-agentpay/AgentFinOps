// Package channels renders AgentPay HITL approval requests as interactive
// IM cards (飞书/企业微信/钉钉) and verifies callback webhooks so an
// approver's tap on "Approve"/"Reject" can be trusted.
//
// Design reference: docs/plans/2026-11-07-hitl-approval-architecture.md
// section 6 (security invariant #4: webhook callbacks must verify each
// platform's timestamp/signature before any approval state is mutated).
package channels

import (
	"context"
	"net/http"
)

// Card is the platform-agnostic content model for a single HITL approval
// notification. Each Sender implementation renders this into its own
// platform-specific card JSON schema.
//
// Security note: every field here is DISPLAY-ONLY context. The authoritative
// amount/project/agent binding lives in hitl.ApprovalRequest and is checked
// again, server-side, at Approve/Reject/Consume time — a card render bug can
// never by itself authorize a payment.
type Card struct {
	ApprovalID      string
	TenantID        string
	AgentName       string
	ProjectName     string
	DepartmentName  string
	AmountDisplay   string // e.g. "¥125.00 CNY" — formatted for humans, never parsed back
	TriggerReason   string
	ExpiresAtUnix   int64
}

// Sender renders and dispatches a Card to its destination IM channel.
type Sender interface {
	// Name returns the channel identifier stored in ap_approval_request.channel
	// ("feishu", "wecom", "dingtalk").
	Name() string

	// SendApprovalCard pushes a new interactive card and returns the
	// platform's message ID (persisted as ap_approval_request.card_msg_id,
	// useful for later updating the card in place once decided).
	SendApprovalCard(ctx context.Context, card *Card) (cardMsgID string, err error)
}

// CallbackAction is what a verified webhook callback resolves to: a human's
// tap on a card button, bound to the approval_id that was embedded in the
// card's button value when it was rendered.
type CallbackAction struct {
	ApprovalID string
	Decision   string // "approve" or "reject"
	DecidedBy  string // the approver's platform-level open_id / userid
	Reason     string // only meaningful when Decision == "reject"
}

const (
	DecisionApprove = "approve"
	DecisionReject  = "reject"
)

// CallbackVerifier authenticates an inbound webhook request before any of
// its content is trusted. Implementations MUST reject on any signature,
// timestamp, or token mismatch — never fail open.
type CallbackVerifier interface {
	VerifyCallback(ctx context.Context, header http.Header, body []byte) (*CallbackAction, error)
}

// Channel groups the two capabilities a fully-wired IM integration needs.
// A Sender-only implementation (no verified callback support yet) is still
// useful for one-way notification and satisfies Sender alone.
type Channel interface {
	Sender
	CallbackVerifier
}

// Registry resolves a channel by name for both outbound sends and inbound
// webhook routing. Safe for concurrent read access once built; registration
// is expected to happen once at gateway startup.
type Registry struct {
	channels map[string]Channel
}

func NewRegistry() *Registry {
	return &Registry{channels: make(map[string]Channel)}
}

func (r *Registry) Register(ch Channel) {
	if ch == nil {
		return
	}
	r.channels[ch.Name()] = ch
}

func (r *Registry) Get(name string) (Channel, bool) {
	ch, ok := r.channels[name]
	return ch, ok
}
