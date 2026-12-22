package redact

import (
	"net/url"
	"regexp"
	"strings"
)

// 文件管理字段还可能以表单或带转义引号的 JSON 形式出现在错误摘要中。
const fileOpsFields = `plan_digest|(?:preview_|execute_)?idempotency_key|(?:confirm|confirmation|fileops|revert|recycle)_token|pick_?code|recycle_item_id|rb_pass|before_sha1|before_name|actual_name|target_name|dir_name|file_name|new_name|parent_name|before_path_display|target_rel_path|rel_dir|recovery_hint|files_new_name(?:\[|%5B)[0-9]+(?:\]|%5D)`

var (
	fileOpsJSONPattern = regexp.MustCompile(`(?i)"(` + fileOpsFields + `)"\s*:\s*(?:"(?:\\.|[^"\\])*"|[0-9]+)`)
	fileOpsKVPattern   = regexp.MustCompile(`(?i)\b(` + fileOpsFields + `)\s*[:=]\s*(?:"(?:\\.|[^"\\])*"|'[^']*'|[^\s;,&"']+)`)
	cookieKVPattern    = regexp.MustCompile(`(?i)\b(UID|CID|SEID|KID)\s*=\s*[^;\s,'"]+`)
	bearerPattern      = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
	apiKeyPattern      = regexp.MustCompile(`dk_live_[A-Za-z0-9_-]+`)
	jsonSecretPattern  = regexp.MustCompile(`(?i)"(access_token|refresh_token|app_id|appid|client_id|secret|password|cookie|authorization|token|webhook_url)"\s*:\s*"[^"]*"`)
	kvSecretPattern    = regexp.MustCompile(`(?i)\b(access_token|refresh_token|app_id|appid|client_id|secret|password|cookie|token)\s*[:=]\s*[^\s;,&"']+`)
	unixPathPattern    = regexp.MustCompile(`(?:^|[\s"'(=:,])(/(?:sources|downloads|data|mnt|share|volume\d*|media|srv|var|tmp|opt|etc|root|home|Users|proc|private)(?:/[^\s"'(),;<>|]+)+)`)
	winPathPattern     = regexp.MustCompile(`(?i)\b[A-Z]:\\(?:[^\s"'(),;<>|]+\\)*[^\s"'(),;<>|]*`)
	webhookURLPattern  = regexp.MustCompile(`https?://[^\s"'<>]+`)
)

// Text 对通知文本、错误摘要与诊断日志执行严格脱敏，移除 Cookie、Token、API Key、AppID、Secret、Webhook/下载直链凭据与宿主机路径。
func Text(input string) string {
	if strings.TrimSpace(input) == "" {
		return ""
	}
	out := fileOpsJSONPattern.ReplaceAllString(input, `"$1":"[REDACTED]"`)
	out = fileOpsKVPattern.ReplaceAllString(out, "$1=[REDACTED]")
	out = cookieKVPattern.ReplaceAllString(out, "$1=[REDACTED]")
	out = bearerPattern.ReplaceAllString(out, "Bearer [REDACTED]")
	out = apiKeyPattern.ReplaceAllString(out, "dk_live_[REDACTED]")
	out = jsonSecretPattern.ReplaceAllString(out, `"$1":"[REDACTED]"`)
	out = kvSecretPattern.ReplaceAllString(out, "$1=[REDACTED]")
	out = webhookURLPattern.ReplaceAllStringFunc(out, func(raw string) string {
		return MaskURL(raw)
	})
	out = unixPathPattern.ReplaceAllStringFunc(out, func(match string) string {
		idx := strings.IndexByte(match, '/')
		if idx < 0 {
			return "[REDACTED_PATH]"
		}
		return match[:idx] + "[REDACTED_PATH]"
	})
	out = winPathPattern.ReplaceAllString(out, "[REDACTED_PATH]")
	return out
}

// MaskURL 对 Webhook 或外部 URL 脱敏：保留协议与主机，隐藏路径末段密钥与全部查询参数。
func MaskURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[REDACTED_URL]"
	}
	pathSegs := strings.Split(strings.Trim(u.Path, "/"), "/")
	maskedPath := ""
	if len(pathSegs) > 0 && pathSegs[0] != "" {
		last := pathSegs[len(pathSegs)-1]
		if len(last) > 4 {
			pathSegs[len(pathSegs)-1] = "***" + last[len(last)-4:]
		} else {
			pathSegs[len(pathSegs)-1] = "***"
		}
		maskedPath = "/" + strings.Join(pathSegs, "/")
	}
	res := u.Scheme + "://" + u.Host + maskedPath
	if u.RawQuery != "" {
		res += "?[REDACTED]"
	}
	return res
}

// SanitizeHostPaths 显式剔除已知的宿主机根目录或敏感字面量，再执行通用脱敏规则。
func SanitizeHostPaths(input string, sensitiveLiterals ...string) string {
	out := input
	for _, lit := range sensitiveLiterals {
		trimmed := strings.TrimSpace(lit)
		if len(trimmed) >= 2 {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		}
	}
	return Text(out)
}
