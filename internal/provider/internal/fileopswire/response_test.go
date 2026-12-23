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
		if _, err := response(t, body).WriteResult("1", "", provider.ChannelOpenAPI, "revertRecycle", nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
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
		if _, err := response(t, body).WriteResult("7", "12", provider.ChannelCookie, "recycle", nil); !errors.Is(err, provider.ErrRecycleWarning) {
			t.Errorf("%s: %v", body, err)
		}
	}
	item := response(t, `{"state":true,"warn":false,"data":{"warning":0,"7":{"state":true,"warn_code":"0","rid":"55"}}}`)
	if rid, err := item.WriteResult("7", "12", provider.ChannelCookie, "recycle", nil); rid != "55" || err != nil {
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

func TestDetailPathSelection(t *testing.T) {
	const detail = `"file_id":7,"file_category":1,"file_name":"demo","size_byte":1,"parent_id":12`
	const path = `[{"cid":0,"pid":0},{"cid":12,"pid":0,"p_cid":99}]`
	for _, fields := range []string{
		`"paths":` + path + `,"path":[{"cid":9}]}`,
		`"paths":null,"path":` + path + `}`,
		`"paths":[ ],"path":null},"path":` + path + `,"paths":[{"cid":9}]`,
		`"paths":null,"path":[]},"path":[],"paths":` + path,
	} {
		o := response(t, `{"data":{`+detail+`,`+fields+`}`)
		f, err := o.FileInfo(provider.ChannelOpenAPI, "7", false, nil)
		if err != nil || len(f.Ancestors) != 2 || f.Ancestors[0].CID != "0" || f.Ancestors[1].CID != "12" {
			t.Errorf("%s: %+v %v", fields, f, err)
		}
	}
	for _, invalid := range []string{`""`, `0`, `{}`, `[null]`, `[{"cid":0},{"cid":12,"pid":9}]`,
		`[{"cid":0},{"cid":12},{"cid":7,"pid":9}]`} {
		o := response(t, `{"data":{`+detail+`,"paths":`+invalid+`},"path":`+path+`}`)
		if _, err := o.FileInfo(provider.ChannelCookie, "7", false, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("非法路径被跳过 %s: %v", invalid, err)
		}
	}
}

func TestCategoryAncestors(t *testing.T) {
	info := &provider.FileInfo{FileID: "7", ParentCID: "12", Name: "demo", PickCode: "sample", SHA1: "ABC"}
	const paths = `"paths":[{"file_id":0},{"category_id":12,"parent_id":"0","p_cid":77}]`
	for _, body := range []string{
		`{"file_category":1,"file_name":"demo","size":"12.3 MB",` + paths + `}`,
		`{"data":[{"fc":"1","cid":"12","pc":"sample",` + paths + `}]}`,
		`{"data":{"sha":"abc","pid":12,"paths":null},` + paths + `}`,
		`{"file_id":7,"data":{"paths":[],"path":[{"id":0},{"fid":12}]}}`,
		`{"paths":[{"cid":0},{"id":12},{"fid":7,"pid":12}]}`,
	} {
		chain, err := response(t, body).CategoryAncestors(info, nil)
		if err != nil || len(chain) != 2 || chain[0].CID != "0" || chain[1].CID != "12" {
			t.Errorf("%s: %+v %v", body, chain, err)
		}
	}
	for _, fields := range []string{
		`"file_id":7,"fid":8`, `"file_name":"demo","n":"other"`, `"category_name":null`,
		`"file_category":1,"fc":0`, `"pick_code":"sample","pc":"other"`, `"sha1":"abc","sha":"def"`,
		`"cid":11`, `"parent_id":null`, `"parent_cid":13`, `"pid":"012"`,
	} {
		o := response(t, `{"name":"demo","data":{`+fields+`,`+paths+`}}`)
		if _, err := o.CategoryAncestors(info, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("未拒绝冲突 %s: %v", fields, err)
		}
	}
	for _, body := range []string{
		`{` + paths + `}`, `{"cid":12,"fc":1,` + paths + `}`, `{"file_id":8,"data":{"fid":7,` + paths + `}}`,
		`{"name":"other"}`, `{"fid":7,"paths":[{"cid":12}]}`, `{"fid":7,"paths":[{"cid":0}]}`,
		`{"fid":7,"paths":[{"cid":7}]}`, `{"fid":7,"paths":[{"cid":0},{"cid":7},{"cid":12}]}`,
	} {
		if _, err := response(t, body).CategoryAncestors(info, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("无效印证 %s: %v", body, err)
		}
	}
	for _, body := range []string{`{}`, `{"data":[]}`, `{"data":null}`, `{"data":{}}`} {
		if _, err := response(t, body).CategoryAncestors(info, nil); !errors.Is(err, provider.ErrNotFound) {
			t.Errorf("%s: %v", body, err)
		}
	}
	for _, body := range []string{`{"state":true}`, `{"fid":7,"paths":[]}`, `{"fc":1,"paths":null}`} {
		if chain, err := response(t, body).CategoryAncestors(info, nil); err != nil || chain != nil {
			t.Errorf("%s: %v %v", body, chain, err)
		}
	}
	dir := &provider.FileInfo{FileID: "7", IsDir: true, Name: "demo", ParentCID: "12"}
	for _, fields := range []string{`"cid":7`, `"category_id":7`, `"category_name":"demo","sha1":"","pc":""`} {
		if chain, err := response(t, `{"fc":0,"pid":12,`+fields+`,`+paths+`}`).CategoryAncestors(dir, nil); err != nil || len(chain) != 2 {
			t.Errorf("%s: %v %v", fields, chain, err)
		}
	}
	for _, fields := range []string{`"cid":12`, `"category_id":0`, `"fc":1`} {
		if _, err := response(t, `{"name":"demo",`+fields+`,`+paths+`}`).CategoryAncestors(dir, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("%s: %v", fields, err)
		}
	}
}

func TestDirPathAncestors(t *testing.T) {
	body := `{"cid":12,"path":null,"paths":[{"cid":0,"pid":"0"},{"cid":10,"parent_cid":0},{"cid":12,"pid":10,"parent_id":10,"p_cid":88}]}`
	chain, err := response(t, body).DirPathAncestors("7", "12", nil)
	if err != nil || len(chain) != 3 || chain[1].CID != "10" {
		t.Fatal(chain, err)
	}
	for _, body := range []string{
		`{"cid":0}`, `{"cid":12,"category_id":0}`, `{"cid":null}`, `{"path":{}}`,
		`{"path":[{"cid":0,"pid":1},{"cid":12}]}`, `{"path":[{"cid":12}]}`,
		`{"path":[{"cid":0},{"cid":11}]}`, `{"path":[{"cid":0},{"cid":7},{"cid":12}]}`,
		`{"path":[{"cid":0},{"cid":12},{"cid":7}]}`, `{"path":[{"cid":0},{"cid":12},{"cid":12}]}`,
		`{"path":[{"cid":0},{"cid":10},{"cid":12,"pid":0}]}`, `{"path":[{"cid":0},{"cid":12,"pid":0,"parent_cid":9}]}`,
		`{"path":[{"cid":0},{"cid":12,"id":10}]}`, `{"path":[{"cid":0},{"cid":12,"pid":null}]}`,
		`{"path":[{"cid":0},{"cid":"01"},{"cid":12}]}`, `{"path":[{"cid":1},{"cid":0},{"cid":12}]}`,
	} {
		if _, err := response(t, body).DirPathAncestors("7", "12", nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestReceiptWriteAndBinConflicts(t *testing.T) {
	for _, body := range []string{
		`{"state":true,"errno":"","data":"","warning":1}`,
		`{"state":true,"errno":"","data":{"7":{"state":true,"warn":1}}}`,
	} {
		if _, err := response(t, body).WriteResult("7", "12", provider.ChannelCookie, "recycle", nil); !errors.Is(err, provider.ErrRecycleWarning) {
			t.Fatal(err)
		}
	}
	for _, body := range []string{
		`{"state":true,"rid":"BAD"}`,
		`{"state":true,"data":{"8":{"rid":"55"}}}`,
		`{"state":true,"rid":"55","data":{"7":{"rid":"56"}}}`,
		`{"state":true,"errno":"","data":{"fid":"8"}}`,
		`{"state":true,"data":{"unknown":{"rid":"55"}}}`,
		`{"state":true,"data":[null]}`,
	} {
		if _, err := response(t, body).WriteResult("7", "12", provider.ChannelCookie, "recycle", nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Fatal(body, err)
		}
	}
	for _, body := range []string{
		`{"state":true,"rb_pass":0,"data":[]}`,
		`{"state":true,"rb_pass":0,"count":0,"offset":2,"data":[]}`,
		`{"state":true,"rb_pass":0,"count":1,"data":[{"id":1,"tid":2,"file_size":0}]}`,
		`{"state":true,"rb_pass":0,"count":1,"data":[{"id":1,"cid":2,"parent_id":3,"file_size":0}]}`,
		`{"state":true,"rb_pass":0,"count":1,"data":[{"id":1,"file_size":0,"sha1":"A","sha":"B"}]}`,
	} {
		if _, err := response(t, body).RecycleBin(provider.ChannelCookie, Page(0, 1), nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
			t.Fatal(body, err)
		}
	}
}

func TestReceiptBinSingleSource(t *testing.T) {
	const row = `{"id":9,"file_name":"same","n":"same","file_size":"0","size":0,"s":0}`
	for _, channel := range []provider.ChannelType{provider.ChannelOpenAPI, provider.ChannelCookie} {
		for _, payload := range []string{`"list":[` + row + `]`, `"data":{"0":` + row + `}`, `"data":{"list":[` + row + `]}`} {
			body := `{"state":true,"rb_pass":0,"count":1,` + payload + `}`
			bin, err := response(t, body).RecycleBin(channel, Page(0, 1), nil)
			if err != nil || len(bin.Entries) != 1 || bin.Entries[0].Name != "same" || bin.Entries[0].Size != 0 {
				t.Fatal(payload, bin, err)
			}
		}
		for _, payload := range []string{
			`"data":[` + row + `],"list":[]`,
			`"data":{"list":[` + row + `],"data":[]}`,
			`"data":{"0":` + row + `,"list":[` + row + `]}`,
			`"0":` + row + `,"data":[` + row + `]`,
			`"items":[` + row + `],"data":[` + row + `]`,
			`"has_more":true,"list":[` + row + `]`,
			`"data":[{"id":9,"file_size":1,"s":"2"}]`,
			`"data":[{"id":9,"file_size":0,"size":null}]`,
			`"data":[{"id":9,"file_size":0,"name":"a","n":"b"}]`,
			`"data":[{"id":9,"file_size":0,"name":"a","name":"b"}]`,
			`"data":[{"id":9,"file_size":0,"file_name":{},"name":"a"}]`,
		} {
			body := `{"state":true,"rb_pass":0,"count":1,` + payload + `}`
			if bin, err := response(t, body).RecycleBin(channel, Page(0, 1), nil); bin != nil || !errors.Is(err, provider.ErrInvalidFileResponse) {
				t.Fatal(payload, bin, err)
			}
		}
	}
}

func TestReceiptWriteIdentity(t *testing.T) {
	for _, channel := range []provider.ChannelType{provider.ChannelOpenAPI, provider.ChannelCookie} {
		ok := response(t, `{"state":true,"parent_id":"12","data":{"pid":12,"7":{"fid":7,"cid":12,"tid":9}}}`)
		if rid, err := ok.WriteResult("7", "12", channel, "recycle", nil); err != nil || rid != "9" {
			t.Fatal(rid, err)
		}
		for _, body := range []string{
			`{"state":true,"parent_id":10,"data":{"tid":9}}`,
			`{"state":true,"data":[{"parent_cid":12,"pid":13,"rid":9}]}`,
			`{"state":true,"data":{"7":{"cid":null,"rid":9}}}`,
			`{"state":true,"data":{"state":true,"data":{"warning":1}}}`,
			`{"state":true,"data":{"7":{"state":true,"items":[{"fid":8}]}}}`,
			`{"state":true,"7":{"rid":9},"data":{"rid":9}}`,
		} {
			if rid, err := response(t, body).WriteResult("7", "12", channel, "recycle", nil); rid != "" || !errors.Is(err, provider.ErrInvalidFileResponse) {
				t.Fatal(body, rid, err)
			}
		}
	}
}

func TestReceiptDirectoryIdentity(t *testing.T) {
	const dir = `"file_category":0,"file_name":"dir","parent_id":3,"path":[{"cid":0},{"cid":3}]`
	for _, ch := range []provider.ChannelType{provider.ChannelCookie, provider.ChannelOpenAPI} {
		for _, ids := range []string{`"file_id":"7"`, `"cid":7`, `"fid":7,"file_id":7,"cid":"7","category_id":7,"id":"7"`} {
			body := `{"state":true,"cid":7,"data":{` + dir + `,` + ids + `}}`
			info, err := response(t, body).FileInfo(ch, "7", false, nil)
			if err != nil || !info.IsDir || info.FileID != "7" || info.ParentCID != "3" {
				t.Fatal(ch, ids, info, err)
			}
		}
		for _, ids := range []string{
			`"file_id":7,"cid":8`, `"cid":7,"category_id":8`, `"file_id":7,"fid":9`,
			`"fid":7,"id":8`, `"cid":7,"file_id":0`, `"file_id":7,"category_id":null`, `"file_id":7,"fc":1`,
		} {
			body := `{"state":true,"data":[{` + dir + `,` + ids + `}]}`
			if _, err := response(t, body).FileInfo(ch, "7", false, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
				t.Fatal(ch, ids, err)
			}
		}
		for _, outer := range []string{`"cid":8`, `"id":8`, `"fid":null`, `"pid":7`} {
			body := `{` + outer + `,"data":{` + dir + `,"file_id":7}}`
			if _, err := response(t, body).FileInfo(ch, "7", false, nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
				t.Fatal(ch, outer, err)
			}
		}
	}
}

func TestReceiptBinEntryEvidence(t *testing.T) {
	const prefix = `{"state":true,"count":1,"rb_pass":0,"data":{"0":{"id":"8","cid":3,"file_size":5,`
	for _, ch := range []provider.ChannelType{provider.ChannelCookie, provider.ChannelOpenAPI} {
		for _, fields := range []string{`"fid":7`, `"file_id":"7"`, `"file_id":7,"fid":"7","rb_pass":false`} {
			bin, err := response(t, prefix+fields+`}}}`).RecycleBin(ch, Page(0, 1), nil)
			if err != nil || bin.PasswordLocked || len(bin.Entries) != 1 || bin.Entries[0].ID != "8" || bin.Entries[0].SourceFileID != "7" {
				t.Fatal(ch, fields, bin, err)
			}
		}
		for _, fields := range []string{
			`"file_id":"7","fid":6`, `"fid":null`, `"fid":0`, `"file_id":""`, `"file_id":"07"`,
			`"file_id":[7]`, `"file_ids":"7,8"`, `"rb_pass":null`, `"rb_pass":"unknown"`, `"rb_pass":2`,
			`"data":{"rb_pass":1}`, `"data":{"fid":7}`,
		} {
			if bin, err := response(t, prefix+fields+`}}}`).RecycleBin(ch, Page(0, 1), nil); bin != nil || !errors.Is(err, provider.ErrInvalidFileResponse) {
				t.Fatal(ch, fields, bin, err)
			}
		}
		// 单项解锁不能证明列表可查，另一条记录的锁定也不能被候选覆盖。
		for _, body := range []string{
			`{"state":true,"count":1,"data":[{"id":8,"file_size":5,"rb_pass":0}]}`,
			`{"state":true,"count":1,"rb_pass":0,"fid":7,"list":[{"id":8,"file_size":5}]}`,
		} {
			if _, err := response(t, body).RecycleBin(ch, Page(0, 1), nil); !errors.Is(err, provider.ErrInvalidFileResponse) {
				t.Fatal(ch, body, err)
			}
		}
		body := `{"state":true,"data":{"rb_pass":"0","count":2,"list":[{"id":8,"file_size":5,"rb_pass":0},{"id":9,"file_size":0,"rb_pass":"1"}]}}`
		bin, err := response(t, body).RecycleBin(ch, Page(0, 2), nil)
		if err != nil || !bin.PasswordLocked || len(bin.Entries) != 0 {
			t.Fatal(ch, bin, err)
		}
	}
}
