package cookie

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/CosmoGao/115deck/internal/provider"
)

func encodeUTF16LEWithBOM(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	buf := make([]byte, 2+len(u16)*2)
	buf[0] = 0xFF
	buf[1] = 0xFE
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(buf[2+i*2:], v)
	}
	return buf
}

func encodeUTF16BEWithBOM(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	buf := make([]byte, 2+len(u16)*2)
	buf[0] = 0xFE
	buf[1] = 0xFF
	for i, v := range u16 {
		binary.BigEndian.PutUint16(buf[2+i*2:], v)
	}
	return buf
}

func TestClient_StartAndPollExportDir(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/files/export_dir", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "UID=3003_A1_1") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				t.Fatalf("parse form: %v", err)
			}
			switch r.Form.Get("file_ids") {
			case "12345":
				if r.Form.Get("target") != "U_1_999" || r.Form.Get("layer_limit") != "5" {
					t.Fatalf("unexpected export_dir form: %v", r.Form)
				}
				_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"export_id":887766}}`))
			case "top-level":
				_, _ = w.Write([]byte(`{"state":true,"export_id":"exp-top"}`))
			case "empty-id":
				_, _ = w.Write([]byte(`{"state":true,"data":{}}`))
			case "rate-405":
				w.WriteHeader(http.StatusMethodNotAllowed)
			case "rate-429":
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(http.StatusTooManyRequests)
			case "captcha":
				_, _ = w.Write([]byte(`{"state":false,"errno":911,"error":"captcha required"}`))
			case "expired":
				_, _ = w.Write([]byte(`{"state":false,"errno":99,"error":"not login"}`))
			default:
				if r.Form.Get("file_ids") != "0" || r.Form.Get("target") != "U_1_0" {
					t.Fatalf("expected default root/target 0/U_1_0, got %v", r.Form)
				}
				_, _ = w.Write([]byte(`{"state":true,"data":{"export_id":"exp-default"}}`))
			}
			return
		}

		if r.Method == http.MethodGet {
			switch r.URL.Query().Get("export_id") {
			case "pending-arr":
				_, _ = w.Write([]byte(`{"state":true,"code":0,"data":[]}`))
			case "pending-obj":
				_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{}}`))
			case "pending-null":
				_, _ = w.Write([]byte(`{"state":true,"code":0,"data":null}`))
			case "done-1":
				_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"export_id":887766,"file_id":554433,"file_name":"目录树_导出.txt","pick_code":"pc-exp-1"}}`))
			case "poll-429":
				w.WriteHeader(http.StatusTooManyRequests)
			case "poll-expired":
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}

		w.WriteHeader(http.StatusBadRequest)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(Config{
		WebAPIBaseURL: srv.URL,
		CookieSource: staticCookieSource{cs: CookieSet{
			UID: "3003_A1_1", CID: "cid-3", SEID: "seid-3",
		}},
	})

	// 1. 显式参数发起导出（整型 export_id 自动转字符串）
	task, err := client.StartExportDir(context.Background(), provider.ExportDirRequest{
		RootCID:    "12345",
		TargetCID:  "999",
		LayerLimit: 5,
	})
	if err != nil {
		t.Fatalf("StartExportDir failed: %v", err)
	}
	if task.ExportID != "887766" || task.ChannelUsed != provider.ChannelCookie {
		t.Fatalf("unexpected task: %+v", task)
	}

	// 2. 默认根目录与目标目录、顶层 export_id 兼容
	defTask, err := client.StartExportDir(context.Background(), provider.ExportDirRequest{})
	if err != nil || defTask.ExportID != "exp-default" {
		t.Fatalf("default StartExportDir failed: %+v err=%v", defTask, err)
	}
	topTask, err := client.StartExportDir(context.Background(), provider.ExportDirRequest{RootCID: "top-level"})
	if err != nil || topTask.ExportID != "exp-top" {
		t.Fatalf("top-level export_id failed: %+v err=%v", topTask, err)
	}

	// 3. 空 export_id 必须报错
	if _, err := client.StartExportDir(context.Background(), provider.ExportDirRequest{RootCID: "empty-id"}); err == nil {
		t.Fatalf("expected error on empty export_id")
	}

	// 4. 错误码映射严格保留 405/429、911 验证码、99/401 认证失效
	if _, err := client.StartExportDir(context.Background(), provider.ExportDirRequest{RootCID: "rate-405"}); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for 405, got %v", err)
	}
	if _, err := client.StartExportDir(context.Background(), provider.ExportDirRequest{RootCID: "rate-429"}); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for 429, got %v", err)
	}
	if _, err := client.StartExportDir(context.Background(), provider.ExportDirRequest{RootCID: "captcha"}); !errors.Is(err, provider.ErrCaptchaRequired) {
		t.Fatalf("expected ErrCaptchaRequired for 911, got %v", err)
	}
	if _, err := client.StartExportDir(context.Background(), provider.ExportDirRequest{RootCID: "expired"}); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for errno 99, got %v", err)
	}

	// 5. 轮询进行中（data: [] / {} / null）均返回 Completed=false
	for _, eid := range []string{"pending-arr", "pending-obj", "pending-null"} {
		st, err := client.PollExportDir(context.Background(), eid)
		if err != nil {
			t.Fatalf("PollExportDir(%s) failed: %v", eid, err)
		}
		if st.Completed || st.ExportID != eid || st.ChannelUsed != provider.ChannelCookie {
			t.Fatalf("expected incomplete status for %s, got %+v", eid, st)
		}
	}

	// 6. 轮询完成返回 file_id/file_name/pick_code
	done, err := client.PollExportDir(context.Background(), "done-1")
	if err != nil {
		t.Fatalf("PollExportDir(done-1) failed: %v", err)
	}
	if !done.Completed || done.ExportID != "887766" || done.FileID != "554433" || done.FileName != "目录树_导出.txt" || done.PickCode != "pc-exp-1" || done.ChannelUsed != provider.ChannelCookie {
		t.Fatalf("unexpected completed status: %+v", done)
	}

	// 7. 空 exportID 与轮询限流/401
	if _, err := client.PollExportDir(context.Background(), "   "); err == nil {
		t.Fatalf("expected error on empty exportID")
	}
	if _, err := client.PollExportDir(context.Background(), "poll-429"); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on poll 429, got %v", err)
	}
	if _, err := client.PollExportDir(context.Background(), "poll-expired"); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on poll 401, got %v", err)
	}
}

func TestParseExportDirText_EncodingsAndHierarchy(t *testing.T) {
	sample115 := strings.Join([]string{
		"|——影音资料库",
		"|  |——电影",
		"|  |  |——科幻",
		"|  |  |  |——星际穿越 (2014).mkv",
		"|  |  |——纪录片/",
		"|  |——无损音乐.flac",
		"|——归档文档.pdf",
	}, "\r\n")

	want115 := []provider.ExportedTreeNode{
		{Name: "影音资料库", RelPath: "影音资料库", ParentRelPath: "", Depth: 0, IsDir: true},
		{Name: "电影", RelPath: "影音资料库/电影", ParentRelPath: "影音资料库", Depth: 1, IsDir: true},
		{Name: "科幻", RelPath: "影音资料库/电影/科幻", ParentRelPath: "影音资料库/电影", Depth: 2, IsDir: true},
		{Name: "星际穿越 (2014).mkv", RelPath: "影音资料库/电影/科幻/星际穿越 (2014).mkv", ParentRelPath: "影音资料库/电影/科幻", Depth: 3, IsDir: false},
		{Name: "纪录片", RelPath: "影音资料库/电影/纪录片", ParentRelPath: "影音资料库/电影", Depth: 2, IsDir: true},
		{Name: "无损音乐.flac", RelPath: "影音资料库/无损音乐.flac", ParentRelPath: "影音资料库", Depth: 1, IsDir: false},
		{Name: "归档文档.pdf", RelPath: "归档文档.pdf", ParentRelPath: "", Depth: 0, IsDir: false},
	}

	encodingCases := []struct {
		name string
		raw  []byte
	}{
		{"UTF-16LE BOM", encodeUTF16LEWithBOM(sample115)},
		{"UTF-16BE BOM", encodeUTF16BEWithBOM(sample115)},
		{"UTF-8 BOM", append([]byte{0xEF, 0xBB, 0xBF}, []byte(sample115)...)},
		{"UTF-8 No BOM", []byte(sample115)},
	}

	for _, tc := range encodingCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseExportDirText(tc.raw)
			if err != nil {
				t.Fatalf("ParseExportDirText(%s) failed: %v", tc.name, err)
			}
			if len(got) != len(want115) {
				t.Fatalf("len mismatch: got %d (%+v), want %d", len(got), got, len(want115))
			}
			for i := range want115 {
				if got[i] != want115[i] {
					t.Fatalf("node[%d] mismatch:\n got: %+v\nwant: %+v", i, got[i], want115[i])
				}
			}
		})
	}

	// 验证 |- 空格缩进与顶层无标记根目录行
	t.Run("AsciiDashAndUnprefixedRoot", func(t *testing.T) {
		raw := []byte(strings.Join([]string{
			"备份根目录",
			"|- 照片集",
			"  |- 2026年春季",
			"    |- 西湖晨雾.jpg",
			"  |- 说明.txt",
			"|- README.md",
		}, "\n"))
		got, err := ParseExportDirText(raw)
		if err != nil {
			t.Fatalf("ParseExportDirText failed: %v", err)
		}
		want := []provider.ExportedTreeNode{
			{Name: "备份根目录", RelPath: "备份根目录", ParentRelPath: "", Depth: 0, IsDir: true},
			{Name: "照片集", RelPath: "备份根目录/照片集", ParentRelPath: "备份根目录", Depth: 1, IsDir: true},
			{Name: "2026年春季", RelPath: "备份根目录/照片集/2026年春季", ParentRelPath: "备份根目录/照片集", Depth: 2, IsDir: true},
			{Name: "西湖晨雾.jpg", RelPath: "备份根目录/照片集/2026年春季/西湖晨雾.jpg", ParentRelPath: "备份根目录/照片集/2026年春季", Depth: 3, IsDir: false},
			{Name: "说明.txt", RelPath: "备份根目录/照片集/说明.txt", ParentRelPath: "备份根目录/照片集", Depth: 2, IsDir: false},
			{Name: "README.md", RelPath: "备份根目录/README.md", ParentRelPath: "备份根目录", Depth: 1, IsDir: false},
		}
		if len(got) != len(want) {
			t.Fatalf("len mismatch: got %d (%+v), want %d", len(got), got, len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("node[%d] mismatch:\n got: %+v\nwant: %+v", i, got[i], want[i])
			}
		}
	})

	// 验证 |— 单长横线与混合空格缩进（末 sibling 无竖线）
	t.Run("SingleEmDashAndMixedSpaceIndent", func(t *testing.T) {
		raw := []byte("|—目录A\n|  |—a.txt\n|—目录B\n   |—b.txt\n")
		got, err := ParseExportDirText(raw)
		if err != nil {
			t.Fatalf("ParseExportDirText failed: %v", err)
		}
		if len(got) != 4 || got[3].RelPath != "目录B/b.txt" || got[3].ParentRelPath != "目录B" || !got[2].IsDir {
			t.Fatalf("unexpected mixed-indent result: %+v", got)
		}
	})
}

func TestParseExportDirText_BoundarySafetyZeroPanic(t *testing.T) {
	// 空内容与仅 BOM
	for _, raw := range [][]byte{
		nil,
		{},
		{0xFF, 0xFE},
		{0xFE, 0xFF},
		{0xEF, 0xBB, 0xBF},
		[]byte("   \r\n\t\n|——\n|- \n"),
	} {
		nodes, err := ParseExportDirText(raw)
		if err != nil {
			t.Fatalf("unexpected error for empty/bom input %x: %v", raw, err)
		}
		if len(nodes) != 0 {
			t.Fatalf("expected 0 nodes for %x, got %+v", raw, nodes)
		}
	}

	// 截断的奇数长度 UTF-16LE / UTF-16BE 返回明确错误且绝不 panic
	for _, bad := range [][]byte{
		{0xFF, 0xFE, 0x41},
		{0xFE, 0xFF, 0x00, 0x41, 0x00},
	} {
		if _, err := ParseExportDirText(bad); err == nil {
			t.Fatalf("expected error for truncated UTF-16 payload %x", bad)
		}
	}

	// 畸形字节、孤立代理项、超深跳跃缩进均不得 panic
	unpairedSurrogate := []byte{0xFF, 0xFE, 0x00, 0xD8, 0x41, 0x00}
	if nodes, err := ParseExportDirText(unpairedSurrogate); err != nil || len(nodes) != 1 {
		t.Fatalf("unpaired surrogate should decode safely without panic: nodes=%+v err=%v", nodes, err)
	}

	weird := bytes.Join([][]byte{
		{0xFF, 0x00, 0xFE},
		[]byte("|—根"),
		[]byte("                    |—跳跃深层.bin"),
		[]byte("├──普通树节点.txt"),
		[]byte("└──末尾节点.txt"),
	}, []byte("\n"))
	if _, err := ParseExportDirText(weird); err != nil {
		t.Fatalf("weird input should not error/panic: %v", err)
	}
}
