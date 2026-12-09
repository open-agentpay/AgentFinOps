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
	"net/url"
	"strings"
	"time"
)

// DingTalkConfig holds the custom-robot webhook credentials for 钉钉
// (DingTalk). Mirrors the Feishu/WeCom group-robot pattern: a webhook URL
// plus a signing secret for outbound sends, and a separate verification
// mechanism for inbound interactive-card callbacks.
type DingTalkConfig struct {
	WebhookURL     string
	SigningSecret  string // robot 安全设置 "加签" secret, used for outbound sends
	CallbackSecret string // used to verify the inbound card callback signature
	HTTPClient     *http.Client
}

type DingTalkSender struct {
	cfg    DingTalkConfig
	client *http.Client
}

func NewDingTalkSender(cfg DingTalkConfig) *DingTalkSender {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &DingTalkSender{cfg: cfg, client: client}
}

func (d *DingTalkSender) Name() string { return "dingtalk" }

// SendApprovalCard posts a DingTalk interactive "ActionCard" message. Each
// button URL embeds approval_id and decision as query parameters, which
// DingTalk's interactive-card callback (or a dedicated callback endpoint
// behind the button URL itself) surfaces back to the gateway.
func (d *DingTalkSender) SendApprovalCard(ctx context.Context, card *Card) (string, error) {
	if d.cfg.WebhookURL == "" {
		return "", errors.New("dingtalk webhook url is not configured")
	}

	webhookURL := d.cfg.WebhookURL
	if d.cfg.SigningSecret != "" {
		ts := time.Now().UnixMilli()
		sign, err := dingTalkSign(ts, d.cfg.SigningSecret)
		if err != nil {
			return "", fmt.Errorf("failed to sign dingtalk webhook request: %w", err)
		}
		sep := "?"
		if strings.Contains(webhookURL, "?") {
			sep = "&"
		}
		webhookURL = fmt.Sprintf("%s%stimestamp=%d&sign=%s", webhookURL, sep, ts, url.QueryEscape(sign))
	}

	markdown := fmt.Sprintf(
		"### AgentPay 人工审批请求\n\n- **Agent**: %s\n- **所属项目**: %s\n- **金额**: %s\n- **触发原因**: %s",
		card.AgentName, card.ProjectName, card.AmountDisplay, card.TriggerReason,
	)

	payload := map[string]interface{}{
		"msgtype": "actionCard",
		"actionCard": map[string]interface{}{
			"title": "AgentPay 人工审批请求",
			"text":  markdown,
			"btnOrientation": "1",
			"btns": []interface{}{
				map[string]interface{}{
					"title":     "批准放行",
					"actionURL": fmt.Sprintf("dtmsg://dingtalkclient/page/link?approval_id=%s&decision=%s", card.ApprovalID, DecisionApprove),
				},
				map[string]interface{}{
					"title":     "驳回",
					"actionURL": fmt.Sprintf("dtmsg://dingtalkclient/page/link?approval_id=%s&decision=%s", card.ApprovalID, DecisionReject),
				},
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("dingtalk webhook request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	var result struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	_ = json.Unmarshal(respBytes, &result)

	if resp.StatusCode != http.StatusOK || result.ErrCode != 0 {
		slog.Error("dingtalk card send rejected",
			slog.String("approval_id", card.ApprovalID),
			slog.Int("http_status", resp.StatusCode),
			slog.Int("errcode", result.ErrCode),
			slog.String("errmsg", result.ErrMsg),
		)
		return "", fmt.Errorf("dingtalk webhook returned errcode=%d errmsg=%s", result.ErrCode, result.ErrMsg)
	}

	slog.Info("dingtalk approval card sent", slog.String("approval_id", card.ApprovalID))
	return "", nil
}

// VerifyCallback validates the inbound DingTalk callback signature (the
// same HMAC-SHA256(secret, timestamp+"\n"+secret) scheme used for outbound
// signing, applied here to the headers DingTalk's outgoing-robot /
// interactive-card callback attaches) and extracts approval_id/decision from
// the query parameters embedded in the action URL at send time.
//
// NOTE: verify the exact callback header names against DingTalk's current
// interactive-card callback docs before go-live — DingTalk has more than one
// callback mechanism (outgoing robot vs. card callback vs. stream mode) with
// slightly different envelopes.
func (d *DingTalkSender) VerifyCallback(_ context.Context, header http.Header, body []byte) (*CallbackAction, error) {
	if d.cfg.CallbackSecret == "" {
		return nil, errors.New("dingtalk callback secret not configured, refusing to trust unverified callback")
	}

	timestamp := header.Get("timestamp")
	signature := header.Get("sign")
	if timestamp == "" || signature == "" {
		return nil, errors.New("missing dingtalk signature headers")
	}

	if ts, err := parseUnixSeconds(timestamp); err == nil {
		// DingTalk timestamps are milliseconds; normalize before the window check.
		tsSec := ts / 1000
		if diff := time.Now().Unix() - tsSec; diff > 300 || diff < -300 {
			return nil, errors.New("dingtalk callback timestamp outside acceptable window")
		}
	}

	expected, err := dingTalkSign(mustParseInt64(timestamp), d.cfg.CallbackSecret)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return nil, errors.New("dingtalk callback signature mismatch")
	}

	var envelope struct {
		Text struct {
			Content string `json:"content"`
		} `json:"text"`
		SenderStaffID string `json:"senderStaffId"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("failed to parse dingtalk callback payload: %w", err)
	}

	approvalID, decision, err := parseActionQuery(envelope.Text.Content)
	if err != nil {
		return nil, err
	}

	return &CallbackAction{
		ApprovalID: approvalID,
		Decision:   decision,
		DecidedBy:  envelope.SenderStaffID,
	}, nil
}

// dingTalkSign implements DingTalk's custom-robot signing scheme:
// stringToSign = timestamp + "\n" + secret, HMAC-SHA256(key=secret,
// message=stringToSign), base64-encoded.
func dingTalkSign(timestampMillis int64, secret string) (string, error) {
	stringToSign := fmt.Sprintf("%d\n%s", timestampMillis, secret)
	h := hmac.New(sha256.New, []byte(secret))
	if _, err := h.Write([]byte(stringToSign)); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

func parseActionQuery(raw string) (approvalID, decision string, err error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("failed to parse dingtalk action content as URL: %w", err)
	}
	q := u.Query()
	approvalID = q.Get("approval_id")
	decision = q.Get("decision")
	if approvalID == "" {
		return "", "", errors.New("dingtalk callback missing approval_id query parameter")
	}
	return approvalID, decision, nil
}

func mustParseInt64(s string) int64 {
	v, _ := parseUnixSeconds(s)
	return v
}

var _ Channel = (*DingTalkSender)(nil)
