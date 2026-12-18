package offline

import (
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func TestParseURL_ValidSchemesAndRedaction(t *testing.T) {
	hexHash := "0123456789abcdef0123456789abcdef01234567"
	rawHashBytes, err := hex.DecodeString(hexHash)
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}
	base32Hash := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rawHashBytes)
	if len(base32Hash) != 32 {
		t.Fatalf("expected 32-char base32 hash, got %d", len(base32Hash))
	}

	thunderInner := "AAhttps://pt.example.com/download/private-archive.tar.gz?passkey=pt_thunder_secret_888&token=tok_999ZZ"
	thunderURL := "thunder://" + base64.StdEncoding.EncodeToString([]byte(thunderInner))

	v2Hash := strings.Repeat("a1", 32) // 64 hex chars

	tests := []struct {
		name           string
		input          string
		wantScheme     string
		wantInfoHash   string
		wantMasked     string
		mustNotContain []string
	}{
		{
			name:         "magnet 40-char uppercase hex with private tracker passkey and dn",
			input:        "magnet:?xt=urn:btih:" + strings.ToUpper(hexHash) + "&dn=Private-Family-Video.mkv&tr=https://tracker.example.com/announce?passkey=pt_secret_pass_123&token=tok_abc",
			wantScheme:   "magnet",
			wantInfoHash: hexHash,
			wantMasked:   "magnet:?xt=urn:btih:" + hexHash,
			mustNotContain: []string{
				"passkey", "pt_secret_pass_123", "tok_abc", "tracker.example.com", "Private-Family-Video.mkv",
			},
		},
		{
			name:         "magnet 32-char base32 normalized to 40-char hex",
			input:        "MAGNET:?xt=urn:btih:" + strings.ToLower(base32Hash) + "&tr=https://pt.example.com/ann?passkey=secret_b32",
			wantScheme:   "magnet",
			wantInfoHash: hexHash,
			wantMasked:   "magnet:?xt=urn:btih:" + hexHash,
			mustNotContain: []string{
				"secret_b32", "pt.example.com", "passkey",
			},
		},
		{
			name:         "magnet v2 btmh",
			input:        "magnet:?xt=urn:btmh:1220" + strings.ToUpper(v2Hash) + "&tr=https://pt.example.com/ann?token=secret_v2",
			wantScheme:   "magnet",
			wantInfoHash: v2Hash,
			wantMasked:   "magnet:?xt=urn:btmh:1220" + v2Hash,
			mustNotContain: []string{
				"secret_v2", "pt.example.com",
			},
		},
		{
			name:         "magnet hybrid v1+v2 prefers btih",
			input:        "magnet:?xt=urn:btmh:1220" + v2Hash + "&xt=urn:btih:" + hexHash + "&dn=hybrid.iso",
			wantScheme:   "magnet",
			wantInfoHash: hexHash,
			wantMasked:   "magnet:?xt=urn:btih:" + hexHash,
			mustNotContain: []string{
				"hybrid.iso",
			},
		},
		{
			name:         "ed2k file link masks private filename and sources",
			input:        "ed2k://|file|Private.Contract.2026.zip|1048576|0123456789ABCDEF0123456789ABCDEF|h=ABCD1234|sources,198.51.100.10:4662|/",
			wantScheme:   "ed2k",
			wantInfoHash: "",
			wantMasked:   "ed2k://|file|[REDACTED]|1048576|01234567***|/",
			mustNotContain: []string{
				"Private.Contract.2026.zip", "198.51.100.10", "ABCD1234",
			},
		},
		{
			name:         "http link with query token",
			input:        "http://cdn.example.com/releases/linux-distro.iso?token=super_secret_token_999&sig=hmac_abc",
			wantScheme:   "http",
			wantInfoHash: "",
			wantMasked:   "http://cdn.example.com/releases/***.iso?[REDACTED]",
			mustNotContain: []string{
				"super_secret_token_999", "hmac_abc", "linux-distro",
			},
		},
		{
			name:         "https link with basic auth, path token and query passkey",
			input:        "https://alice:topsecretpass@files.example.com/dl/secret_path_token_7890?passkey=pk_secret_42#frag_secret",
			wantScheme:   "https",
			wantInfoHash: "",
			wantMasked:   "https://files.example.com/dl/***7890?[REDACTED]",
			mustNotContain: []string{
				"alice", "topsecretpass", "secret_path_token_", "pk_secret_42", "frag_secret",
			},
		},
		{
			name:         "ftp link with credentials and query",
			input:        "ftp://ftpuser:ftppass@mirror.example.com:21/pub/backup-2026.tar.gz?auth=ftp_secret",
			wantScheme:   "ftp",
			wantInfoHash: "",
			wantMasked:   "ftp://mirror.example.com:21/pub/***r.gz?[REDACTED]",
			mustNotContain: []string{
				"ftpuser", "ftppass", "ftp_secret", "backup-2026",
			},
		},
		{
			name:         "thunder link masks encoded url and passkey",
			input:        thunderURL,
			wantScheme:   "thunder",
			wantInfoHash: "",
			wantMasked:   "thunder://QUFodH***",
			mustNotContain: []string{
				"pt.example.com", "private-archive", "pt_thunder_secret_888", "tok_999",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := ParseURL(tc.input)
			if err != nil {
				t.Fatalf("ParseURL(%q) unexpected error: %v", tc.name, err)
			}
			if parsed.Scheme != tc.wantScheme {
				t.Fatalf("scheme = %q, want %q", parsed.Scheme, tc.wantScheme)
			}
			if parsed.InfoHash != tc.wantInfoHash {
				t.Fatalf("info_hash = %q, want %q", parsed.InfoHash, tc.wantInfoHash)
			}
			if parsed.MaskedURL != tc.wantMasked {
				t.Fatalf("masked_url = %q, want %q", parsed.MaskedURL, tc.wantMasked)
			}
			if len(parsed.Hash) != 64 {
				t.Fatalf("expected 64-char sha256 source_url_hash, got %q", parsed.Hash)
			}
			if parsed.Hash != HashRawURL(tc.input) {
				t.Fatalf("hash mismatch: got %q, want %q", parsed.Hash, HashRawURL(tc.input))
			}
			for _, forbidden := range tc.mustNotContain {
				if strings.Contains(parsed.MaskedURL, forbidden) {
					t.Fatalf("masked url %q leaked sensitive substring %q", parsed.MaskedURL, forbidden)
				}
			}
		})
	}
}

func TestParseURL_RejectsInvalidAndDangerousInputs(t *testing.T) {
	thunderFileURL := "thunder://" + base64.StdEncoding.EncodeToString([]byte("AAfile:///etc/passwdZZ"))
	thunderJSURL := "thunder://" + base64.StdEncoding.EncodeToString([]byte("AAjavascript:alert(1)ZZ"))

	cases := []struct {
		name  string
		input string
	}{
		{name: "empty", input: ""},
		{name: "whitespace only", input: "   \t  "},
		{name: "exceeds max length", input: "https://example.com/" + strings.Repeat("a", MaxURLLength)},
		{name: "newline injection", input: "https://example.com/a.iso\nhttps://example.com/b.iso"},
		{name: "nul byte", input: "https://example.com/a\x00.iso"},
		{name: "missing scheme", input: "example.com/file.iso"},
		{name: "file scheme", input: "file:///etc/passwd"},
		{name: "file scheme uppercase", input: "FILE:///sources/private.mkv"},
		{name: "javascript scheme", input: "javascript:alert(1)"},
		{name: "data scheme", input: "data:text/plain;base64,SGVsbG8="},
		{name: "smb scheme", input: "smb://server.example.com/share/a.bin"},
		{name: "magnet missing query", input: "magnet:?"},
		{name: "magnet missing xt", input: "magnet:?dn=no-hash.iso&tr=https://example.com/ann"},
		{name: "magnet invalid btih length", input: "magnet:?xt=urn:btih:123456"},
		{name: "magnet invalid btih non-hex", input: "magnet:?xt=urn:btih:" + strings.Repeat("z", 40)},
		{name: "magnet invalid xt prefix", input: "magnet:?xt=http://example.com/a"},
		{name: "http missing host", input: "http:///only-path"},
		{name: "https invalid port", input: "https://example.com:99999/a.iso"},
		{name: "ftp missing host", input: "ftp://"},
		{name: "http contains space", input: "https://example.com/my file.iso"},
		{name: "ed2k malformed", input: "ed2k://invalid-payload"},
		{name: "ed2k invalid md4 hash", input: "ed2k://|file|a.iso|100|not-a-valid-md4|/"},
		{name: "ed2k negative size", input: "ed2k://|file|a.iso|-5|0123456789abcdef0123456789abcdef|/"},
		{name: "thunder too short", input: "thunder://abc"},
		{name: "thunder invalid base64", input: "thunder://!!!not_base64!!!"},
		{name: "thunder missing AA ZZ wrapper", input: "thunder://" + base64.StdEncoding.EncodeToString([]byte("https://example.com/a.iso"))},
		{name: "thunder wrapped file scheme", input: thunderFileURL},
		{name: "thunder wrapped javascript scheme", input: thunderJSURL},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseURL(tc.input); err == nil {
				t.Fatalf("ParseURL(%q) expected error, got nil", tc.name)
			}
		})
	}
}

func TestParseURLs_BatchValidationAndNoSecretEcho(t *testing.T) {
	// 空列表拒绝。
	if _, err := ParseURLs(nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty list, got %v", err)
	}

	// 超过 50 条拒绝。
	tooMany := make([]string, MaxBatchURLs+1)
	for i := range tooMany {
		tooMany[i] = "https://example.com/file.iso"
	}
	if _, err := ParseURLs(tooMany); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for >%d urls, got %v", MaxBatchURLs, err)
	}

	// 混合合法与非法条目：逐条返回索引错误且严禁回显原始敏感查询串。
	secretToken := "super_secret_batch_passkey_777"
	_, err := ParseURLs([]string{
		"https://example.com/ok.iso",
		"   ",
		"file:///etc/passwd?secret=" + secretToken,
		"magnet:?xt=urn:btih:short&passkey=" + secretToken,
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput, got %v", err)
	}
	var valErr *ValidationError
	if !errors.As(err, &valErr) {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if len(valErr.Items) != 3 {
		t.Fatalf("expected 3 item errors, got %d: %+v", len(valErr.Items), valErr.Items)
	}
	if valErr.Items[0].Index != 1 || valErr.Items[1].Index != 2 || valErr.Items[2].Index != 3 {
		t.Fatalf("unexpected error indices: %+v", valErr.Items)
	}
	if strings.Contains(valErr.Error(), secretToken) {
		t.Fatalf("validation error leaked secret token: %s", valErr.Error())
	}
	for _, it := range valErr.Items {
		if strings.Contains(it.Message, secretToken) {
			t.Fatalf("item error leaked secret token: %+v", it)
		}
	}
}

func TestMaskSourceURL_FallbackRedaction(t *testing.T) {
	if got := MaskSourceURL(""); got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
	if got := MaskSourceURL("magnet:?dn=secret.mkv&tr=https://pt.example.com/ann?passkey=abc"); strings.Contains(got, "abc") || strings.Contains(got, "secret.mkv") {
		t.Fatalf("fallback magnet redaction leaked secret: %q", got)
	}
	if got := MaskSourceURL("ed2k://partial-malformed-secret.mkv"); got != "ed2k://[REDACTED]" {
		t.Fatalf("unexpected ed2k fallback mask: %q", got)
	}
	if got := MaskSourceURL("thunder://broken_payload_secret"); got != "thunder://[REDACTED]" {
		t.Fatalf("unexpected thunder fallback mask: %q", got)
	}
	if got := MaskSourceURL("custom://secret/path?token=xyz"); got != "[REDACTED_URL]" {
		t.Fatalf("unexpected unknown scheme fallback mask: %q", got)
	}
}
