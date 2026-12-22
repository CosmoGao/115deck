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

func TestTextRedactsAPIKeyDownloadPathAndSignedDownloadURL(t *testing.T) {
	raw := `api auth failed for key dk_live_AbCdEf0123456789_-xyz ` +
		`and {"secret_key":"dk_live_SecondKey_98765"} ` +
		`and Authorization: Bearer dk_live_BearerKey_54321 ` +
		`saving to /downloads/private/family-video.mkv ` +
		`from https://cdn115.example.com/down/private-movie-2026.mkv?t=1789000000&u=998877&s=sign_secret_abcdef&k=key_secret_999`

	got := Text(raw)

	forbidden := []string{
		"AbCdEf0123456789_-xyz",
		"SecondKey_98765",
		"BearerKey_54321",
		"/downloads/private/family-video.mkv",
		"private-movie-2026",
		"sign_secret_abcdef",
		"key_secret_999",
		"t=1789000000",
	}
	for _, needle := range forbidden {
		if strings.Contains(got, needle) {
			t.Fatalf("expected %q to be redacted from %q", needle, got)
		}
	}
	if !strings.Contains(got, "dk_live_[REDACTED]") {
		t.Fatalf("expected dk_live_[REDACTED] marker in %q", got)
	}
	if !strings.Contains(got, "Bearer [REDACTED]") {
		t.Fatalf("expected Bearer [REDACTED] marker in %q", got)
	}
	if !strings.Contains(got, "https://cdn115.example.com/down/***.mkv?[REDACTED]") {
		t.Fatalf("expected masked signed download URL in %q", got)
	}
	// 验证幂等：二次脱敏不破坏已脱敏占位符。
	if again := Text(got); again != got {
		t.Fatalf("expected Text to be idempotent: first=%q second=%q", got, again)
	}
}

func TestFileOpsSensitiveFields(t *testing.T) {
	raw := `{"plan_digest":"hidden","target_name":"a \"hidden\" clip","before_name":"hidden","recycle_item_id":7788,"pick_code":"hidden","before_path_display":"hidden/demo","target_rel_path":"demo/hidden","actual_name":"hidden","recovery_hint":"hidden"}` +
		` preview_idempotency_key=hidden execute_idempotency_key=hidden idempotency_key=hidden confirm_token=hidden revert_token='hidden here' file_name="demo hidden.mkv" files_new_name[12]=hidden files_new_name%5b7%5d=hidden+file%26demo.mkv&files_new_name%5B21%5D=hidden`
	got := Text(raw)
	if strings.Contains(got, "hidden") || strings.Contains(got, "7788") || Text(got) != got {
		t.Fatal(got)
	}
}
