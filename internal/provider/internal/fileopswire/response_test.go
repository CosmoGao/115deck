package fileopswire

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/CosmoGao/115deck/internal/provider"
)

func response(t *testing.T, body string) Object {
	t.Helper()
	var o Object
	if err := json.Unmarshal([]byte(body), &o); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestRejectAmbiguousDetails(t *testing.T) {
	for _, body := range []string{
		`{"data":[{"file_id":1},{"file_id":2}]}`,
		`{"data":{"file_id":2,"file_category":1,"file_name":"demo","size_byte":1,"parent_id":0}}`,
		`{"data":{"file_id":1,"file_category":1,"file_name":"demo","parent_id":0}}`,
		`{"data":{"file_id":1,"file_category":1,"file_name":"demo","size_byte":1,"parent_id":2,"paths":[{"cid":0}]}}`,
		`{"data":{"file_id":1,"file_category":1,"file_name":"demo","size_byte":1,"parent_id":2,"paths":[{"cid":0},{"cid":2},{"cid":2}]}}`,
	} {
		if _, err := response(t, body).FileInfo(provider.ChannelOpenAPI, "1", false, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestRecycleBinFailClosed(t *testing.T) {
	page := Page(0, 1)
	for _, body := range []string{
		`{"state":true,"data":[]}`,
		`{"state":true,"rb_pass":"unknown","data":[]}`,
		`{"state":true,"data":{"state":false,"rb_pass":0,"list":[]}}`,
		`{"state":true,"data":{"state":true,"errcode":"123","rb_pass":0,"list":[]}}`,
		`{"state":true,"data":{"state":null,"rb_pass":0,"list":[]}}`,
		`{"state":true,"data":{"rb_pass":0,"count":1,"list":[]}}`,
		`{"state":true,"data":{"rb_pass":0,"list":[{"id":"1,2","file_size":2}]}}`,
		`{"rb_pass":0,"count":0}`,
	} {
		if _, err := response(t, body).RecycleBin(provider.ChannelOpenAPI, page, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("%s: %v", body, err)
		}
	}
	bin, err := response(t, `{"state":true,"rb_pass":1,"data":{"rb_pass":0,"list":[]}}`).RecycleBin(provider.ChannelOpenAPI, page, nil)
	if err != nil || !bin.PasswordLocked {
		t.Fatal(bin, err)
	}
	bin, err = response(t, `{"state":true,"data":{"rb_pass":"0","count":"0","list":[]}}`).RecycleBin(provider.ChannelOpenAPI, page, nil)
	if err != nil || bin.PasswordLocked || bin.Total != 0 || bin.HasMore {
		t.Fatal(bin, err)
	}
	for _, body := range []string{
		`{"state":true,"data":null}`,
		`{"state":true,"data":[]}`,
		`{"state":true,"data":{"1":true}}`,
		`{"state":true,"data":{"1":{"state":null}}}`,
		`{"state":true,"data":{"state":false,"1":{"state":true}}}`,
		`{"state":true,"data":{"1":{"state":true},"2":{"state":true}}}`,
		`{"state":true,"data":{"2":{"state":true}}}`,
		`{"state":true,"data":{"1":{}}}`,
		`{"state":true,"data":{"1":{"state":true,"errno":"bad"}}}`,
	} {
		if _, err := response(t, body).WriteResult("1", provider.ChannelOpenAPI, "revertRecycle", nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestFileParentAliases(t *testing.T) {
	for _, body := range []string{
		`{"file_id":7,"pid":12,"parent_id":13,"file_name":"demo","file_size":1}`,
		`{"file_id":7,"cid":12,"parent_cid":13,"file_name":"demo","file_size":1}`,
		`{"file_id":7,"cid":12,"parent_id":null,"file_name":"demo","file_size":1}`,
	} {
		if _, err := response(t, body).FileInfo(provider.ChannelCookie, "7", false, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Fatalf("conflicting parent accepted %s: %v", body, err)
		}
	}
	item, err := response(t, `{"file_id":7,"cid":12,"parent_id":"12","pid":12,"file_name":"demo","file_size":1,"path":[{"cid":0},{"cid":12}]}`).FileInfo(provider.ChannelCookie, "7", false, nil)
	if err != nil || item.ParentCID != "12" {
		t.Fatal(item, err)
	}
}

func TestRecycleWarningsAreIndependent(t *testing.T) {
	for _, body := range []string{
		`{"state":true,"warning":true,"data":{"warn":0,"7":{"state":true}}}`,
		`{"state":true,"warn":0,"data":[{"warning":"0","warn_code":2,"7":{"state":true}}]}`,
		`{"state":true,"data":{"warn":0,"7":{"state":true,"warn":false,"warning":"1"}}}`,
		`{"state":true,"data":{"7":{"state":true,"warn_code":null}}}`,
	} {
		if _, err := response(t, body).WriteResult("7", provider.ChannelCookie, "recycle", nil); !errors.Is(err, provider.ErrRecycleWarning) {
			t.Errorf("%s: %v", body, err)
		}
	}
	item := response(t, `{"state":true,"warn":false,"data":{"warning":0,"7":{"state":true,"warn_code":"0","rid":"55"}}}`)
	if rid, err := item.WriteResult("7", provider.ChannelCookie, "recycle", nil); rid != "55" || err != nil {
		t.Fatalf("rid=%s err=%v", rid, err)
	}
}

func TestRecycleBinValidatesEveryLockAndEntry(t *testing.T) {
	page := Page(0, 1)
	for _, body := range []string{
		`{"state":true,"rb_pass":null,"data":{"rb_pass":0,"list":[]}}`,
		`{"state":true,"rb_pass":0,"data":{"rb_pass":2,"list":[]}}`,
		`{"state":true,"rb_pass":1,"data":{"rb_pass":"","list":[]}}`,
		`{"state":true,"rb_pass":0,"data":[{"id":7,"file_size":42,"state":false}]}`,
	} {
		if bin, err := response(t, body).RecycleBin(provider.ChannelCookie, page, nil); bin != nil || !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("%s: %+v %v", body, bin, err)
		}
	}
	bin, err := response(t, `{"state":true,"rb_pass":false,"data":{"rb_pass":"1","list":[]}}`).RecycleBin(provider.ChannelCookie, page, nil)
	if err != nil || !bin.PasswordLocked {
		t.Fatal(bin, err)
	}
}
