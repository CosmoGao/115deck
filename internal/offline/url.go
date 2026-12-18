package offline

import (
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/redact"
)

// ParseURLs 校验并规范化批量离线下载链接（支持 1..MaxBatchURLs 条），
// 发现空行、超长、非法协议或格式错误时返回清晰的逐条脱敏校验错误（严禁在错误中回显原始敏感链接）。
func ParseURLs(rawURLs []string) ([]ParsedURL, error) {
	if len(rawURLs) == 0 {
		return nil, &ValidationError{Message: "at least one offline url is required"}
	}
	if len(rawURLs) > MaxBatchURLs {
		return nil, &ValidationError{
			Message: fmt.Sprintf("too many urls: maximum %d per submission", MaxBatchURLs),
		}
	}

	parsed := make([]ParsedURL, 0, len(rawURLs))
	var itemErrs []URLValidationError
	for i, raw := range rawURLs {
		p, err := ParseURL(raw)
		if err != nil {
			itemErrs = append(itemErrs, URLValidationError{
				Index:   i,
				Message: err.Error(),
			})
			continue
		}
		parsed = append(parsed, p)
	}
	if len(itemErrs) > 0 {
		return nil, &ValidationError{
			Message: "one or more offline urls are invalid",
			Items:   itemErrs,
		}
	}
	return parsed, nil
}

// ParseURL 校验单条离线下载链接、提取可选 info_hash、计算原链接 SHA-256 并生成严格脱敏摘要。
// 仅放行 magnet:、ed2k://、http://、https://、ftp://、thunder:// 六种合法协议。
func ParseURL(raw string) (ParsedURL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParsedURL{}, errors.New("url must not be empty")
	}
	if len(trimmed) > MaxURLLength {
		return ParsedURL{}, fmt.Errorf("url exceeds maximum length of %d bytes", MaxURLLength)
	}
	if containsControlChars(trimmed) {
		return ParsedURL{}, errors.New("url must not contain control characters or newlines")
	}

	colonIdx := strings.IndexByte(trimmed, ':')
	if colonIdx <= 0 {
		return ParsedURL{}, errors.New("url is missing protocol scheme")
	}
	scheme := strings.ToLower(trimmed[:colonIdx])

	switch scheme {
	case "magnet":
		return parseMagnetURL(trimmed)
	case "http", "https", "ftp":
		return parseStandardNetworkURL(trimmed, scheme)
	case "ed2k":
		return parseED2KURL(trimmed)
	case "thunder":
		return parseThunderURL(trimmed)
	default:
		return ParsedURL{}, fmt.Errorf("unsupported url scheme %q; allowed schemes: magnet, ed2k, http, https, ftp, thunder", sanitizeSchemeLabel(scheme))
	}
}

// MaskSourceURL 对任意外部来源链接（含上游远端列表返回的 url 字段）执行兜底严格脱敏，
// 绝不透出查询参数 token、私有 tracker passkey、Basic Auth 凭据或隐私文件名。
func MaskSourceURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if p, err := ParseURL(trimmed); err == nil {
		return p.MaskedURL
	}

	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "magnet:"):
		if hash := extractMagnetInfoHashLoose(trimmed); hash != "" {
			if len(hash) == 64 {
				return "magnet:?xt=urn:btmh:1220" + hash
			}
			return "magnet:?xt=urn:btih:" + hash
		}
		return "magnet:?[REDACTED]"
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "ftp://"):
		return redact.MaskURL(trimmed)
	case strings.HasPrefix(lower, "ed2k://"):
		return "ed2k://[REDACTED]"
	case strings.HasPrefix(lower, "thunder://"):
		return "thunder://[REDACTED]"
	default:
		return "[REDACTED_URL]"
	}
}

// HashRawURL 计算规范修剪后的原始链接 SHA-256 十六进制摘要（供去重与远端对账，不泄露原文）。
func HashRawURL(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

// NormalizeInfoHash 将 40 位十六进制、32 位 Base32（BTIH）或 64 位十六进制（BTMH）摘要规范化为小写十六进制。
// 若不是标准哈希格式但为非空字符串，则仅去空白转小写以兼容上游自定义任务标识。
func NormalizeInfoHash(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) == 40 && isHexString(s) {
		return strings.ToLower(s)
	}
	if len(s) == 32 && isBase32String(s) {
		if decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(s)); err == nil && len(decoded) == 20 {
			return hex.EncodeToString(decoded)
		}
	}
	if len(s) == 64 && isHexString(s) {
		return strings.ToLower(s)
	}
	return strings.ToLower(s)
}

func parseMagnetURL(raw string) (ParsedURL, error) {
	if !strings.HasPrefix(strings.ToLower(raw), "magnet:?") {
		return ParsedURL{}, errors.New("magnet url must start with 'magnet:?'")
	}
	queryPart := raw[len("magnet:?"):]
	if strings.TrimSpace(queryPart) == "" {
		return ParsedURL{}, errors.New("magnet url query must not be empty")
	}
	vals, err := url.ParseQuery(queryPart)
	if err != nil {
		return ParsedURL{}, errors.New("magnet url contains invalid query encoding")
	}
	xts := vals["xt"]
	if len(xts) == 0 {
		return ParsedURL{}, errors.New("magnet url is missing required 'xt' parameter")
	}

	var (
		btihHash  string
		btmhHash  string
		otherURN  string
		hasAnyURN bool
	)
	for _, xt := range xts {
		xt = strings.TrimSpace(xt)
		if xt == "" {
			continue
		}
		lowerXT := strings.ToLower(xt)
		switch {
		case strings.HasPrefix(lowerXT, "urn:btih:"):
			hashPart := strings.TrimSpace(xt[len("urn:btih:"):])
			norm, ok := parseBTIH(hashPart)
			if !ok {
				return ParsedURL{}, errors.New("magnet url contains invalid urn:btih hash (expected 40-char hex or 32-char base32)")
			}
			if btihHash == "" {
				btihHash = norm
			}
			hasAnyURN = true
		case strings.HasPrefix(lowerXT, "urn:btmh:1220"):
			hashPart := strings.TrimSpace(xt[len("urn:btmh:1220"):])
			if len(hashPart) != 64 || !isHexString(hashPart) {
				return ParsedURL{}, errors.New("magnet url contains invalid urn:btmh hash")
			}
			if btmhHash == "" {
				btmhHash = strings.ToLower(hashPart)
			}
			hasAnyURN = true
		case strings.HasPrefix(lowerXT, "urn:"):
			if !isSafeURN(xt) {
				return ParsedURL{}, errors.New("magnet url contains invalid xt URN")
			}
			if otherURN == "" {
				otherURN = strings.ToLower(xt)
			}
			hasAnyURN = true
		default:
			return ParsedURL{}, errors.New("magnet url xt parameter must start with 'urn:'")
		}
	}
	if !hasAnyURN {
		return ParsedURL{}, errors.New("magnet url has no valid xt parameter")
	}

	// 脱敏策略：仅保留 scheme 与非敏感 xt 摘要，彻底剥离私有 tracker（tr/passkey/token）与显示文件名（dn）。
	infoHash := btihHash
	masked := ""
	switch {
	case btihHash != "":
		masked = "magnet:?xt=urn:btih:" + btihHash
	case btmhHash != "":
		infoHash = btmhHash
		masked = "magnet:?xt=urn:btmh:1220" + btmhHash
	default:
		masked = "magnet:?xt=" + otherURN
	}

	return ParsedURL{
		RawURL:    raw,
		Scheme:    "magnet",
		MaskedURL: masked,
		Hash:      HashRawURL(raw),
		InfoHash:  infoHash,
	}, nil
}

func parseStandardNetworkURL(raw, scheme string) (ParsedURL, error) {
	prefix := scheme + "://"
	if !strings.HasPrefix(strings.ToLower(raw), prefix) {
		return ParsedURL{}, fmt.Errorf("%s url must start with '%s'", scheme, prefix)
	}
	if strings.ContainsAny(raw, " \t") {
		return ParsedURL{}, fmt.Errorf("%s url must not contain whitespace", scheme)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ParsedURL{}, fmt.Errorf("invalid %s url syntax", scheme)
	}
	if strings.ToLower(u.Scheme) != scheme {
		return ParsedURL{}, fmt.Errorf("invalid %s url scheme", scheme)
	}
	if strings.TrimSpace(u.Host) == "" || strings.TrimSpace(u.Hostname()) == "" || strings.HasSuffix(u.Host, ":") {
		return ParsedURL{}, fmt.Errorf("%s url must include a valid host", scheme)
	}
	if port := u.Port(); port != "" {
		pNum, err := strconv.Atoi(port)
		if err != nil || pNum < 1 || pNum > 65535 {
			return ParsedURL{}, fmt.Errorf("%s url contains invalid port", scheme)
		}
	}

	return ParsedURL{
		RawURL:    raw,
		Scheme:    scheme,
		MaskedURL: redact.MaskURL(raw),
		Hash:      HashRawURL(raw),
	}, nil
}

func parseED2KURL(raw string) (ParsedURL, error) {
	if !strings.HasPrefix(strings.ToLower(raw), "ed2k://") {
		return ParsedURL{}, errors.New("ed2k url must start with 'ed2k://'")
	}
	body := raw[len("ed2k://"):]
	if body == "" {
		return ParsedURL{}, errors.New("ed2k url payload must not be empty")
	}
	if !strings.HasPrefix(strings.ToLower(body), "|file|") {
		return ParsedURL{}, errors.New("ed2k url must be a valid '|file|<name>|<size>|<md4>|/' link")
	}

	parts := strings.Split(body, "|")
	// 合法形式: |file|<name>|<size>|<32-hex-hash>|/ -> ["", "file", name, size, hash, ...]
	if len(parts) < 6 {
		return ParsedURL{}, errors.New("ed2k url is incomplete")
	}
	fileName := strings.TrimSpace(parts[2])
	if fileName == "" {
		return ParsedURL{}, errors.New("ed2k url is missing file name")
	}
	sizeStr := strings.TrimSpace(parts[3])
	sizeVal, err := strconv.ParseInt(sizeStr, 10, 64)
	if err != nil || sizeVal < 0 {
		return ParsedURL{}, errors.New("ed2k url contains invalid file size")
	}
	md4Hash := strings.TrimSpace(parts[4])
	if len(md4Hash) != 32 || !isHexString(md4Hash) {
		return ParsedURL{}, errors.New("ed2k url contains invalid 32-char hex MD4 hash")
	}

	// 脱敏摘要：隐藏文件名、源 IP 与附加哈希段，仅保留大小与前 8 位哈希前缀。
	masked := fmt.Sprintf("ed2k://|file|[REDACTED]|%d|%s***|/", sizeVal, strings.ToLower(md4Hash[:8]))
	return ParsedURL{
		RawURL:    raw,
		Scheme:    "ed2k",
		MaskedURL: masked,
		Hash:      HashRawURL(raw),
	}, nil
}

func parseThunderURL(raw string) (ParsedURL, error) {
	if !strings.HasPrefix(strings.ToLower(raw), "thunder://") {
		return ParsedURL{}, errors.New("thunder url must start with 'thunder://'")
	}
	payload := strings.TrimSpace(raw[len("thunder://"):])
	if len(payload) < 8 {
		return ParsedURL{}, errors.New("thunder url payload is too short")
	}
	if strings.ContainsAny(payload, " \t") {
		return ParsedURL{}, errors.New("thunder url payload must not contain whitespace")
	}

	decoded, err := decodeThunderBase64(payload)
	if err != nil {
		return ParsedURL{}, errors.New("thunder url payload is not valid base64")
	}
	decodedStr := string(decoded)
	if containsControlChars(decodedStr) {
		return ParsedURL{}, errors.New("thunder decoded target contains invalid control characters")
	}
	if len(decodedStr) < 5 || !strings.HasPrefix(decodedStr, "AA") || !strings.HasSuffix(decodedStr, "ZZ") {
		return ParsedURL{}, errors.New("thunder decoded payload must be wrapped with AA...ZZ")
	}
	inner := strings.TrimSpace(decodedStr[2 : len(decodedStr)-2])
	if inner == "" {
		return ParsedURL{}, errors.New("thunder decoded inner url must not be empty")
	}
	// 防止借 thunder:// 封装非法协议（如 file:// 或 javascript:）。
	colonIdx := strings.IndexByte(inner, ':')
	if colonIdx <= 0 {
		return ParsedURL{}, errors.New("thunder decoded inner url is missing protocol scheme")
	}
	innerScheme := strings.ToLower(inner[:colonIdx])
	switch innerScheme {
	case "http", "https", "ftp":
		if _, err := parseStandardNetworkURL(inner, innerScheme); err != nil {
			return ParsedURL{}, fmt.Errorf("thunder decoded inner url is invalid: %w", err)
		}
	case "magnet":
		if _, err := parseMagnetURL(inner); err != nil {
			return ParsedURL{}, fmt.Errorf("thunder decoded inner url is invalid: %w", err)
		}
	case "ed2k":
		if _, err := parseED2KURL(inner); err != nil {
			return ParsedURL{}, fmt.Errorf("thunder decoded inner url is invalid: %w", err)
		}
	default:
		return ParsedURL{}, fmt.Errorf("thunder decoded inner url uses unsupported scheme %q", sanitizeSchemeLabel(innerScheme))
	}

	// 仅保留前 6 位 Base64 前缀（至多对应 "AAht"/"AAft" 等协议头），绝不暴露目标主机、路径或密钥。
	prefixLen := 6
	if len(payload) < prefixLen {
		prefixLen = len(payload)
	}
	masked := "thunder://" + payload[:prefixLen] + "***"
	return ParsedURL{
		RawURL:    raw,
		Scheme:    "thunder",
		MaskedURL: masked,
		Hash:      HashRawURL(raw),
	}, nil
}

func decodeThunderBase64(payload string) ([]byte, error) {
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if b, err := enc.DecodeString(payload); err == nil && len(b) > 0 {
			return b, nil
		}
	}
	return nil, errors.New("invalid base64")
}

func parseBTIH(raw string) (string, bool) {
	if len(raw) == 40 && isHexString(raw) {
		return strings.ToLower(raw), true
	}
	if len(raw) == 32 && isBase32String(raw) {
		decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(raw))
		if err == nil && len(decoded) == 20 {
			return hex.EncodeToString(decoded), true
		}
	}
	return "", false
}

func extractMagnetInfoHashLoose(raw string) string {
	idx := strings.IndexByte(raw, '?')
	if idx < 0 || idx+1 >= len(raw) {
		return ""
	}
	vals, err := url.ParseQuery(raw[idx+1:])
	if err != nil {
		return ""
	}
	for _, xt := range vals["xt"] {
		lower := strings.ToLower(strings.TrimSpace(xt))
		if strings.HasPrefix(lower, "urn:btih:") {
			if norm, ok := parseBTIH(strings.TrimSpace(xt[len("urn:btih:"):])); ok {
				return norm
			}
		}
		if strings.HasPrefix(lower, "urn:btmh:1220") {
			h := strings.TrimSpace(xt[len("urn:btmh:1220"):])
			if len(h) == 64 && isHexString(h) {
				return strings.ToLower(h)
			}
		}
	}
	return ""
}

func containsControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isBase32String(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '2' && c <= '7')) {
			return false
		}
	}
	return true
}

func isSafeURN(s string) bool {
	if len(s) < 6 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == ':' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func sanitizeSchemeLabel(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 24; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}
