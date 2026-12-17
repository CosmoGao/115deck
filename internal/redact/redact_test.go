package redact

import (
	"strings"
	"testing"
)

func TestTextRedactsSecretsAndPaths(t *testing.T) {
	raw := "auth failed: UID=12345_A1_1; CID=cid_mock_value_01; SEID=seid_mock_value_02; " +
		"Bearer tok_secret_999 access_token=at123 refresh_token=rt456 app_id=100123456 " +
		"path=/sources/family/video.mkv webhook=https://open.feishu.cn/open-apis/bot/v2/hook/abc123456789?sign=xyz"

	got := Text(raw)

	forbidden := []string{
		"12345_A1_1",
		"cid_mock_value_01",
		"seid_mock_value_02",
		"tok_secret_999",
		"at123",
		"rt456",
		"100123456",
		"/sources/family/video.mkv",
		"abc123456789",
		"sign=xyz",
	}
	for _, needle := range forbidden {
		if strings.Contains(got, needle) {
			t.Fatalf("expected %q to be redacted from %q", needle, got)
		}
	}
	if !strings.Contains(got, "https://open.feishu.cn/open-apis/bot/v2/hook/***6789?[REDACTED]") {
		t.Fatalf("unexpected masked URL in %q", got)
	}
}
