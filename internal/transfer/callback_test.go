package transfer

import (
	"encoding/base64"
	"errors"
	"testing"
)

func TestPrepareCallbackHeaders(t *testing.T) {
	rawCB := `{"callbackUrl":"https://callback.example.com/115","callbackBody":"uid=${x:uid}&sha1=${x:sha1}"}`
	rawVar := `{"x:uid":"10001","x:sha1":"AABBCC"}`

	encCB, encVar, err := PrepareCallbackHeaders(rawCB, rawVar)
	if err != nil {
		t.Fatalf("PrepareCallbackHeaders raw JSON failed: %v", err)
	}
	decCB, err := base64.StdEncoding.DecodeString(encCB)
	if err != nil || string(decCB) != rawCB {
		t.Fatalf("decoded callback mismatch: got %q (err=%v), want %q", string(decCB), err, rawCB)
	}
	decVar, err := base64.StdEncoding.DecodeString(encVar)
	if err != nil || string(decVar) != rawVar {
		t.Fatalf("decoded callback_var mismatch: got %q (err=%v), want %q", string(decVar), err, rawVar)
	}

	// 已 Base64 编码的入参应原样透传。
	passCB, passVar, err := PrepareCallbackHeaders(encCB, encVar)
	if err != nil {
		t.Fatalf("PrepareCallbackHeaders base64 passthrough failed: %v", err)
	}
	if passCB != encCB || passVar != encVar {
		t.Fatalf("expected exact base64 passthrough")
	}

	// callbackVar 允许为空。
	onlyCB, emptyVar, err := PrepareCallbackHeaders(rawCB, "")
	if err != nil || onlyCB != encCB || emptyVar != "" {
		t.Fatalf("expected optional callbackVar to succeed: cb=%q var=%q err=%v", onlyCB, emptyVar, err)
	}

	// 缺少 callback 报错。
	if _, _, err := PrepareCallbackHeaders("", rawVar); !errors.Is(err, ErrMissingCallback) {
		t.Fatalf("expected ErrMissingCallback, got %v", err)
	}

	// 非法 JSON / 非法 Base64 报错。
	badInputs := []string{"not-json", "{broken", base64.StdEncoding.EncodeToString([]byte("not-json")), base64.StdEncoding.EncodeToString([]byte("[1,2,3]"))}
	for _, bad := range badInputs {
		if _, _, err := PrepareCallbackHeaders(bad, ""); !errors.Is(err, ErrInvalidCallback) {
			t.Fatalf("PrepareCallbackHeaders(%q): expected ErrInvalidCallback, got %v", bad, err)
		}
	}
}

func TestParseCallbackResponse(t *testing.T) {
	t.Run("nested_string_file_id", func(t *testing.T) {
		body := []byte(`{"state":true,"code":0,"message":"","data":{"file_id":"2938475610293847561","pick_code":"abc123","file_name":"demo.mkv","file_size":1048576,"sha1":"aabbcc"}}`)
		resp, err := ParseCallbackResponse(body)
		if err != nil {
			t.Fatalf("ParseCallbackResponse failed: %v", err)
		}
		if !resp.State || resp.FileID != "2938475610293847561" || resp.PickCode != "abc123" || resp.FileSize != 1048576 || resp.SHA1 != "AABBCC" {
			t.Fatalf("unexpected parsed callback: %+v", resp)
		}
	})

	t.Run("nested_int64_file_id_precision", func(t *testing.T) {
		// 超过 float64 53 位精度的大整数 file_id，必须精确保留全部数字。
		body := []byte(`{"state":true,"data":{"file_id":3029485719283746512,"pick_code":"p999"}}`)
		resp, err := ParseCallbackResponse(body)
		if err != nil {
			t.Fatalf("ParseCallbackResponse int64 failed: %v", err)
		}
		if resp.FileID != "3029485719283746512" {
			t.Fatalf("int64 precision lost: got %q", resp.FileID)
		}
	})

	t.Run("flat_file_id", func(t *testing.T) {
		body := []byte(`{"state":true,"file_id":"fid-flat-01","pick_code":"pk-01"}`)
		resp, err := ParseCallbackResponse(body)
		if err != nil {
			t.Fatalf("ParseCallbackResponse flat failed: %v", err)
		}
		if resp.FileID != "fid-flat-01" || resp.PickCode != "pk-01" {
			t.Fatalf("unexpected flat callback: %+v", resp)
		}
	})

	t.Run("state_false_rejected", func(t *testing.T) {
		body := []byte(`{"state":false,"code":50003,"message":"upload verification failed"}`)
		if _, err := ParseCallbackResponse(body); !errors.Is(err, ErrCallbackFailed) {
			t.Fatalf("expected ErrCallbackFailed, got %v", err)
		}
	})

	invalidCases := []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "whitespace", body: "   "},
		{name: "malformed_json", body: "{invalid"},
		{name: "trailing_garbage", body: `{"state":true,"file_id":"123"} trailing`},
		{name: "null_body", body: "null"},
		{name: "missing_state", body: `{"data":{"file_id":"123"}}`},
		{name: "non_bool_state", body: `{"state":"true","data":{"file_id":"123"}}`},
		{name: "missing_file_id", body: `{"state":true,"data":{}}`},
		{name: "empty_file_id", body: `{"state":true,"data":{"file_id":""}}`},
		{name: "zero_string_file_id", body: `{"state":true,"data":{"file_id":"0"}}`},
		{name: "zero_num_file_id", body: `{"state":true,"data":{"file_id":0}}`},
		{name: "float_file_id", body: `{"state":true,"data":{"file_id":123.45}}`},
	}

	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			if _, err := ParseCallbackResponse([]byte(tc.body)); !errors.Is(err, ErrInvalidCallbackResponse) {
				t.Fatalf("case %s: expected ErrInvalidCallbackResponse, got %v", tc.name, err)
			}
		})
	}
}
