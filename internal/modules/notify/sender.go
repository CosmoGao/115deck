package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/redact"
)

// GenerateFeishuSign 按飞书自定义机器人 v2 规范计算 HMAC-SHA256 签名：
// 以 "<timestamp>\n<secret>" 作为 HMAC 密钥对空消息求摘要并做标准 Base64 编码。
func GenerateFeishuSign(secret string, timestamp int64) string {
	stringToSign := fmt.Sprintf("%d\n%s", timestamp, secret)
	mac := hmac.New(sha256.New, []byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// GenerateWebhookSign 为通用 Webhook 请求体计算 HMAC-SHA256 签名（hex 编码）。
func GenerateWebhookSign(secret string, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// SanitizeAlert 对告警标题、正文与明细字段执行严格脱敏，确保绝不泄露凭据、AppID 或宿主机路径。
func SanitizeAlert(in Alert) Alert {
	// 即使直接调用发送器，也只允许固定标题和计数字段。
	if strings.TrimSpace(in.EventType) == EventFileOps {
		return fileOpsSummary(in.fileOpsEvent, in.Details, in.OccurredAt.UTC())
	}
	out := Alert{
		EventType:  strings.TrimSpace(in.EventType),
		Severity:   strings.TrimSpace(in.Severity),
		Title:      redact.Text(in.Title),
		Message:    redact.Text(in.Message),
		AccountID:  strings.TrimSpace(in.AccountID),
		JobID:      strings.TrimSpace(in.JobID),
		RunID:      strings.TrimSpace(in.RunID),
		OccurredAt: in.OccurredAt.UTC(),
	}
	if out.Severity == "" {
		out.Severity = "info"
	}
	if len(in.Details) > 0 {
		clean := make(map[string]any, len(in.Details))
		for k, v := range in.Details {
			lk := strings.ToLower(strings.TrimSpace(k))
			// 严禁任何敏感字段名进入通知载荷。
			if isSensitiveDetailKey(lk) {
				continue
			}
			switch tv := v.(type) {
			case string:
				clean[k] = redact.Text(tv)
			default:
				clean[k] = tv
			}
		}
		if len(clean) > 0 {
			out.Details = clean
		}
	}
	return out
}

func isSensitiveDetailKey(lk string) bool {
	switch lk {
	case "cookie", "uid", "cid", "seid", "kid",
		"access_token", "refresh_token", "token",
		"api_key", "apikey", "secret_key",
		"app_id", "appid", "client_id", "secret", "password",
		"local_root", "source_path", "host_path", "download_dir", "dest_subdir",
		"webhook_url", "download_url", "source_url", "authorization",
		"file_name", "filename", "rel_path", "file_path", "remote_path", "local_path",
		"part_rel_path", "final_rel_path", "remote_name",
		"plan_digest", "idempotency_key", "execute_idempotency_key", "preview_idempotency_key",
		"pick_code", "recycle_item_id", "before_name", "target_name", "actual_name", "dir_name",
		"before_path_display", "target_rel_path", "preserved_siblings", "recovery_hint":
		return true
	default:
		return strings.Contains(lk, "secret") || strings.Contains(lk, "token") || strings.Contains(lk, "cookie") || strings.Contains(lk, "password") || strings.Contains(lk, "api_key")
	}
}

// BuildFeishuPayload 构造脱敏后的飞书机器人文本消息体（配置 Secret 时附加 timestamp 与 sign）。
func BuildFeishuPayload(alert Alert, secret string, now time.Time) ([]byte, error) {
	safe := SanitizeAlert(alert)
	ts := now.UTC().Unix()

	var lines []string
	lines = append(lines, fmt.Sprintf("[115Deck][%s] %s", strings.ToUpper(safe.Severity), safe.Title))
	if safe.Message != "" {
		lines = append(lines, safe.Message)
	}
	if safe.AccountID != "" {
		lines = append(lines, "账号 ID: "+safe.AccountID)
	}
	if safe.JobID != "" {
		lines = append(lines, "同步任务 ID: "+safe.JobID)
	}
	if safe.RunID != "" {
		lines = append(lines, "执行批次 ID: "+safe.RunID)
	}
	if len(safe.Details) > 0 {
		keys := make([]string, 0, len(safe.Details))
		for k := range safe.Details {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			lines = append(lines, fmt.Sprintf("%s: %v", k, safe.Details[k]))
		}
	}
	lines = append(lines, "时间(UTC): "+now.UTC().Format(time.RFC3339))

	body := map[string]any{
		"msg_type": "text",
		"content": map[string]string{
			"text": strings.Join(lines, "\n"),
		},
	}
	if strings.TrimSpace(secret) != "" {
		body["timestamp"] = strconv.FormatInt(ts, 10)
		body["sign"] = GenerateFeishuSign(secret, ts)
	}
	return json.Marshal(body)
}

// BuildWebhookPayload 构造脱敏后的通用 Webhook JSON 载荷。
func BuildWebhookPayload(alert Alert, now time.Time) ([]byte, error) {
	safe := SanitizeAlert(alert)
	if safe.OccurredAt.IsZero() {
		safe.OccurredAt = now.UTC()
	}
	payload := map[string]any{
		"source":     "115deck",
		"event_type": safe.EventType,
		"severity":   safe.Severity,
		"title":      safe.Title,
		"message":    safe.Message,
		"timestamp":  safe.OccurredAt.UTC().Format(time.RFC3339),
	}
	if safe.AccountID != "" {
		payload["account_id"] = safe.AccountID
	}
	if safe.JobID != "" {
		payload["job_id"] = safe.JobID
	}
	if safe.RunID != "" {
		payload["run_id"] = safe.RunID
	}
	if len(safe.Details) > 0 {
		payload["details"] = safe.Details
	}
	return json.Marshal(payload)
}

func (s *Service) deliverToChannel(ctx context.Context, ch channelRecord, alert Alert) DeliveryResult {
	now := s.now()
	res := DeliveryResult{
		ChannelID:   ch.ID,
		ChannelName: ch.Name,
		ChannelType: ch.ChannelType,
		SentAt:      now,
	}

	var (
		body []byte
		err  error
	)
	switch ch.ChannelType {
	case ChannelFeishu:
		body, err = BuildFeishuPayload(alert, ch.Config.Secret, now)
	case ChannelWebhook:
		body, err = BuildWebhookPayload(alert, now)
	default:
		res.Error = "unsupported channel type"
		return res
	}
	if err != nil {
		res.Error = redact.Text(err.Error())
		return res
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ch.Config.WebhookURL, bytes.NewReader(body))
	if err != nil {
		res.Error = redact.Text(err.Error())
		return res
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "115Deck-Notify/0.1")

	if ch.ChannelType == ChannelWebhook {
		if strings.TrimSpace(ch.Config.Secret) != "" {
			ts := now.UTC().Unix()
			req.Header.Set("X-115Deck-Timestamp", strconv.FormatInt(ts, 10))
			req.Header.Set("X-115Deck-Signature", GenerateWebhookSign(ch.Config.Secret, ts, body))
		}
		for k, v := range ch.Config.CustomHeaders {
			hk := strings.TrimSpace(k)
			if hk == "" || strings.EqualFold(hk, "host") || strings.EqualFold(hk, "content-length") {
				continue
			}
			req.Header.Set(hk, v)
		}
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		res.Error = redact.Text(err.Error())
		return res
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	res.StatusCode = resp.StatusCode

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.Error = fmt.Sprintf("webhook returned HTTP %d", resp.StatusCode)
		return res
	}

	if ch.ChannelType == ChannelFeishu && len(bytes.TrimSpace(respBytes)) > 0 {
		var feishuResp struct {
			Code          int    `json:"code"`
			Msg           string `json:"msg"`
			StatusCode    int    `json:"StatusCode"`
			StatusMessage string `json:"StatusMessage"`
		}
		if err := json.Unmarshal(respBytes, &feishuResp); err == nil {
			if feishuResp.Code != 0 {
				res.Error = fmt.Sprintf("feishu error code %d: %s", feishuResp.Code, redact.Text(feishuResp.Msg))
				return res
			}
			if feishuResp.StatusCode != 0 {
				res.Error = fmt.Sprintf("feishu status %d: %s", feishuResp.StatusCode, redact.Text(feishuResp.StatusMessage))
				return res
			}
		}
	}

	res.OK = true
	return res
}
