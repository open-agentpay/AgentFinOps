package channels

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"
)

// WeComConfig holds the group-robot webhook credentials for 企业微信
// (WeCom). Like Feishu, this targets the group custom-robot integration
// (webhook key in the URL, no outbound signing required by WeCom) rather
// than a full self-built corp app.
//
// Token/EncodingAESKey are the values configured on the WeCom app's
// "接收消息" callback page, required to verify msg_signature on inbound
// card-action callbacks.
type WeComConfig struct {
	WebhookURL      string
	CallbackToken   string
	EncodingAESKey  string // reserved for full AES payload decryption; signature-only verification does not need this today
	HTTPClient      *http.Client
}

type WeComSender struct {
	cfg    WeComConfig
	client *http.Client
}

func NewWeComSender(cfg WeComConfig) *WeComSender {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &WeComSender{cfg: cfg, client: client}
}

func (w *WeComSender) Name() string { return "wecom" }

// SendApprovalCard posts a WeCom "template_card" group-robot message. The
// button `key` field carries approval_id + decision, which WeCom echoes back
// in the template_card_event callback.
func (w *WeComSender) SendApprovalCard(ctx context.Context, card *Card) (string, error) {
	if w.cfg.WebhookURL == "" {
		return "", errors.New("wecom webhook url is not configured")
	}

	payload := map[string]interface{}{
		"msgtype": "template_card",
		"template_card": map[string]interface{}{
			"card_type": "text_notice",
			"main_title": map[string]interface{}{
				"title": "AgentPay 人工审批请求",
				"desc":  card.TriggerReason,
			},
			"horizontal_content_list": []interface{}{
				map[string]interface{}{"keyname": "Agent", "value": card.AgentName},
				map[string]interface{}{"keyname": "所属项目", "value": card.ProjectName},
				map[string]interface{}{"keyname": "金额", "value": card.AmountDisplay},
			},
			"card_action": map[string]interface{}{"type": 1, "url": ""},
			"button_selection": map[string]interface{}{
				"question_key": "agentpay_hitl_decision",
				"option_list": []interface{}{
					map[string]interface{}{"id": encodeButtonKey(card.ApprovalID, DecisionApprove), "text": "批准放行"},
					map[string]interface{}{"id": encodeButtonKey(card.ApprovalID, DecisionReject), "text": "驳回"},
				},
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := w.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("wecom webhook request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	var result struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	_ = json.Unmarshal(respBytes, &result)

	if resp.StatusCode != http.StatusOK || result.ErrCode != 0 {
		slog.Error("wecom card send rejected",
			slog.String("approval_id", card.ApprovalID),
			slog.Int("http_status", resp.StatusCode),
			slog.Int("errcode", result.ErrCode),
			slog.String("errmsg", result.ErrMsg),
		)
		return "", fmt.Errorf("wecom webhook returned errcode=%d errmsg=%s", result.ErrCode, result.ErrMsg)
	}

	slog.Info("wecom approval card sent", slog.String("approval_id", card.ApprovalID))
	// WeCom group-robot responses do not return a durable message ID; the
	// approval_id itself is sufficient to correlate the later callback.
	return "", nil
}

// VerifyCallback validates msg_signature per WeCom's callback verification
// scheme: sha1(sorted[token, timestamp, nonce, body_or_echostr]), then
// decodes the button key embedded at send time to recover approval_id and
// decision.
//
// NOTE: when the WeCom app has message encryption enabled, `body` here is
// the raw (still-encrypted) callback payload and requires AES-CBC decryption
// with EncodingAESKey before the embedded button key can be read. This
// implementation currently assumes plaintext mode; wire in full
// WXBizMsgCrypt-style decryption before enabling encryption on the WeCom
// app side.
func (w *WeComSender) VerifyCallback(_ context.Context, header http.Header, body []byte) (*CallbackAction, error) {
	if w.cfg.CallbackToken == "" {
		return nil, errors.New("wecom callback token not configured, refusing to trust unverified callback")
	}

	timestamp := header.Get("timestamp")
	nonce := header.Get("nonce")
	signature := header.Get("msg_signature")
	if timestamp == "" || nonce == "" || signature == "" {
		return nil, errors.New("missing wecom signature parameters")
	}

	parts := []string{w.cfg.CallbackToken, timestamp, nonce, string(body)}
	sort.Strings(parts)
	expected := sha1Hex(strings.Join(parts, ""))
	if expected != signature {
		return nil, errors.New("wecom callback signature mismatch")
	}

	var envelope struct {
		FromUserName string `json:"FromUserName"`
		EventKey     string `json:"EventKey"` // carries the encoded button key
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("failed to parse wecom callback payload: %w", err)
	}

	approvalID, decision, err := decodeButtonKey(envelope.EventKey)
	if err != nil {
		return nil, err
	}

	return &CallbackAction{
		ApprovalID: approvalID,
		Decision:   decision,
		DecidedBy:  envelope.FromUserName,
	}, nil
}

// encodeButtonKey/decodeButtonKey round-trip approval_id+decision through
// a platform button "key"/"id" field that only accepts an opaque string
// (unlike Feishu's structured `value`, WeCom's template_card button id is a
// flat string).
func encodeButtonKey(approvalID, decision string) string {
	return "agentpay:" + approvalID + ":" + decision
}

func decodeButtonKey(key string) (approvalID, decision string, err error) {
	const prefix = "agentpay:"
	if !strings.HasPrefix(key, prefix) {
		return "", "", fmt.Errorf("unrecognized wecom button key: %s", key)
	}
	rest := strings.TrimPrefix(key, prefix)
	idx := strings.LastIndex(rest, ":")
	if idx < 0 {
		return "", "", fmt.Errorf("malformed wecom button key: %s", key)
	}
	return rest[:idx], rest[idx+1:], nil
}

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return fmt.Sprintf("%x", sum)
}

var _ Channel = (*WeComSender)(nil)
