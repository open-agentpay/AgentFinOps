package channels

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// FeishuConfig holds the custom-bot webhook credentials for a 飞书 (Lark)
// group. This targets the group custom-bot integration (机器人 Webhook 地址 +
// 签名校验密钥) rather than a full self-built app, matching the "快速上线,
// 不依赖企业管理员审批应用权限" path the design spec favors for v0.1.
//
// CallbackSecret is the Encrypt Key configured on the Feishu event
// subscription page; it is used to verify X-Lark-Signature on inbound card
// action callbacks. Leave it empty to disable callback verification (sends
// will still work; VerifyCallback will then always return an error).
type FeishuConfig struct {
	WebhookURL     string
	SigningSecret  string // "签名校验" secret for outbound custom-bot messages
	CallbackSecret string // "Encrypt Key" for verifying inbound callbacks
	HTTPClient     *http.Client
}

type FeishuSender struct {
	cfg    FeishuConfig
	client *http.Client
}

func NewFeishuSender(cfg FeishuConfig) *FeishuSender {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &FeishuSender{cfg: cfg, client: client}
}

func (f *FeishuSender) Name() string { return "feishu" }

// SendApprovalCard posts a Feishu interactive card (msg_type=interactive)
// with two action buttons whose `value` payload carries the approval_id and
// intended decision — that value is echoed back verbatim in the card action
// callback, which is how VerifyCallback resolves which approval a tap maps to.
func (f *FeishuSender) SendApprovalCard(ctx context.Context, card *Card) (string, error) {
	if f.cfg.WebhookURL == "" {
		return "", errors.New("feishu webhook url is not configured")
	}

	payload := map[string]interface{}{
		"msg_type": "interactive",
		"card": map[string]interface{}{
			"config": map[string]interface{}{"wide_screen_mode": true},
			"header": map[string]interface{}{
				"title":    map[string]interface{}{"tag": "plain_text", "content": "AgentPay 人工审批请求"},
				"template": "orange",
			},
			"elements": []interface{}{
				map[string]interface{}{
					"tag": "div",
					"fields": []interface{}{
						kvField("Agent", card.AgentName),
						kvField("所属项目", card.ProjectName),
						kvField("金额", card.AmountDisplay),
						kvField("触发原因", card.TriggerReason),
					},
				},
				map[string]interface{}{"tag": "hr"},
				map[string]interface{}{
					"tag": "action",
					"actions": []interface{}{
						actionButton("批准放行", "primary", card.ApprovalID, DecisionApprove),
						actionButton("驳回", "danger", card.ApprovalID, DecisionReject),
					},
				},
			},
		},
	}

	if f.cfg.SigningSecret != "" {
		ts := time.Now().Unix()
		sign, err := feishuSign(ts, f.cfg.SigningSecret)
		if err != nil {
			return "", fmt.Errorf("failed to sign feishu webhook request: %w", err)
		}
		payload["timestamp"] = fmt.Sprintf("%d", ts)
		payload["sign"] = sign
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := f.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("feishu webhook request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	var result struct {
		Code    int    `json:"code"`
		Msg     string `json:"msg"`
		MsgID   string `json:"message_id,omitempty"`
	}
	_ = json.Unmarshal(respBytes, &result)

	if resp.StatusCode != http.StatusOK || result.Code != 0 {
		slog.Error("feishu card send rejected",
			slog.String("approval_id", card.ApprovalID),
			slog.Int("http_status", resp.StatusCode),
			slog.Int("code", result.Code),
			slog.String("msg", result.Msg),
		)
		return "", fmt.Errorf("feishu webhook returned code=%d msg=%s", result.Code, result.Msg)
	}

	slog.Info("feishu approval card sent", slog.String("approval_id", card.ApprovalID))
	return result.MsgID, nil
}

// VerifyCallback validates the X-Lark-Signature header per Feishu's event
// subscription v2 scheme: sha256(timestamp + nonce + encrypt_key + body),
// then extracts the approval_id/decision from the button `value` carried in
// the card action payload.
//
// NOTE: Feishu's exact callback envelope (field names for timestamp/nonce,
// and whether the body is further AES-encrypted) depends on how the event
// subscription is configured on the开发者后台; verify this against the
// current docs before go-live and adjust the envelope struct below if
// field names differ.
func (f *FeishuSender) VerifyCallback(_ context.Context, header http.Header, body []byte) (*CallbackAction, error) {
	if f.cfg.CallbackSecret == "" {
		return nil, errors.New("feishu callback secret not configured, refusing to trust unverified callback")
	}

	timestamp := header.Get("X-Lark-Request-Timestamp")
	nonce := header.Get("X-Lark-Request-Nonce")
	signature := header.Get("X-Lark-Signature")
	if timestamp == "" || nonce == "" || signature == "" {
		return nil, errors.New("missing feishu signature headers")
	}

	// Reject stale callbacks (replay protection at the transport layer, in
	// addition to the approval nonce replay protection at the domain layer).
	if ts, err := parseUnixSeconds(timestamp); err == nil {
		if diff := time.Now().Unix() - ts; diff > 300 || diff < -300 {
			return nil, errors.New("feishu callback timestamp outside acceptable window")
		}
	}

	expected := sha256Hex(timestamp + nonce + f.cfg.CallbackSecret + string(body))
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return nil, errors.New("feishu callback signature mismatch")
	}

	var envelope struct {
		Event struct {
			Operator struct {
				OpenID string `json:"open_id"`
			} `json:"operator"`
			Action struct {
				Value struct {
					ApprovalID string `json:"approval_id"`
					Decision   string `json:"decision"`
				} `json:"value"`
			} `json:"action"`
		} `json:"event"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("failed to parse feishu callback payload: %w", err)
	}
	if envelope.Event.Action.Value.ApprovalID == "" {
		return nil, errors.New("feishu callback missing approval_id in action value")
	}

	return &CallbackAction{
		ApprovalID: envelope.Event.Action.Value.ApprovalID,
		Decision:   envelope.Event.Action.Value.Decision,
		DecidedBy:  envelope.Event.Operator.OpenID,
	}, nil
}

func kvField(label, value string) map[string]interface{} {
	return map[string]interface{}{
		"is_short": true,
		"text":     map[string]interface{}{"tag": "lark_md", "content": fmt.Sprintf("**%s**\n%s", label, value)},
	}
}

func actionButton(text, typ, approvalID, decision string) map[string]interface{} {
	return map[string]interface{}{
		"tag":  "button",
		"text": map[string]interface{}{"tag": "plain_text", "content": text},
		"type": typ,
		"value": map[string]interface{}{
			"approval_id": approvalID,
			"decision":    decision,
		},
	}
}

// feishuSign implements the Feishu custom-bot outbound signing scheme:
// key = timestamp + "\n" + secret, HMAC-SHA256 over an empty message,
// base64-encoded.
func feishuSign(timestamp int64, secret string) (string, error) {
	stringToSign := fmt.Sprintf("%d\n%s", timestamp, secret)
	h := hmac.New(sha256.New, []byte(stringToSign))
	if _, err := h.Write([]byte{}); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum)
}

func parseUnixSeconds(s string) (int64, error) {
	var ts int64
	_, err := fmt.Sscanf(s, "%d", &ts)
	return ts, err
}

var _ Channel = (*FeishuSender)(nil)
