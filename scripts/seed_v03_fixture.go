//go:build ignore

// 从仓库根目录运行，沿用历史夹具的账号、加密凭据、同步和盘库数据。
// --serve 仅供一次性测试容器使用，正式镜像不包含本程序。
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
)

func main() {
	serve := flag.Bool("serve", false, "仅在回环地址模拟双通道上游")
	data := flag.String("data-dir", "", "空的夹具目录")
	flag.String("host-source-dir", "", "传给历史夹具的样例目录")
	flag.Parse()
	if *serve {
		server := &http.Server{Addr: "127.0.0.1:443", Handler: &drive{}, ReadHeaderTimeout: 5 * time.Second}
		log.Fatal(server.ListenAndServeTLS("/fixture/cert.pem", "/fixture/key.pem"))
	}
	if *data == "" {
		log.Fatal("需要 --data-dir")
	}
	if err := seed(*data); err != nil {
		log.Fatal(err)
	}
}

func seed(dir string) error {
	cmd := exec.Command("go", append([]string{"run", "scripts/seed_v02_fixture.go"}, os.Args[1:]...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	d, err := db.Open(context.Background(), filepath.Join(dir, "115deck.db"))
	if err != nil {
		return err
	}
	defer d.Close()
	migration, err := os.ReadFile("internal/db/migrations/003_v03_tasks.sql")
	if err != nil {
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(string(migration)); err != nil {
		return err
	}
	if _, err = tx.Exec(`
INSERT INTO schema_migrations VALUES (3,'003_v03_tasks.sql','2026-06-03T00:00:00Z');
INSERT INTO download_tasks (id,account_id,name,source_type,status,total_files,completed_files,total_bytes,downloaded_bytes,
 channel_used,created_at,started_at,finished_at,updated_at)
 SELECT 'dl-v03',account_id,name,'file','completed',1,1,size,size,'openapi',cached_at,cached_at,cached_at,cached_at
 FROM remote_tree_cache WHERE file_id='rf-v01-match';
INSERT INTO download_items (id,task_id,account_id,remote_file_id,remote_pick_code,file_name,rel_path,expected_size,
 expected_sha1,downloaded_bytes,verified_sha1,final_rel_path,status,created_at,updated_at,completed_at)
 SELECT 'item-v03','dl-v03',account_id,file_id,pick_code,name,name,size,sha1,size,sha1,name,'completed',cached_at,cached_at,cached_at
 FROM remote_tree_cache WHERE file_id='rf-v01-match';
INSERT INTO offline_tasks (id,account_id,source_url_masked,source_url_hash,url_scheme,status,progress_percent,
 channel_used,notify_sent,submitted_at,completed_at,updated_at)
 SELECT 'offline-v03',account_id,'https://example.com/…',?,'https','completed',100,'openapi',1,created_at,finished_at,updated_at
 FROM download_tasks;`, fmt.Sprintf("%x", sha256.Sum256([]byte("https://example.com/demo")))); err != nil {
		return err
	}

	// 按旧版格式直接写入哈希，不调用依赖 004 授权表的新版签发逻辑。
	keys := map[string]string{}
	for _, scope := range []string{"read", "operate"} {
		var raw [32]byte
		if _, err = rand.Read(raw[:]); err != nil {
			return err
		}
		key := "dk_live_" + base64.RawURLEncoding.EncodeToString(raw[:])
		keys[scope] = key
		scopes := `["read"]`
		if scope == "operate" {
			scopes = `["read","operate"]`
		}
		if _, err = tx.Exec(`INSERT INTO api_keys(id,name,key_prefix,key_hash,scopes_json,created_at)
 VALUES(?,?,?,?,?,'2026-06-03T00:00:00Z')`, "key-"+scope, scope, key[:16], fmt.Sprintf("%x", sha256.Sum256([]byte(key))), scopes); err != nil {
			return err
		}
	}
	var version int
	if err = tx.QueryRow("SELECT max(version) FROM schema_migrations").Scan(&version); err != nil || version != 3 {
		return fmt.Errorf("schema_version 应为 3，实际为 %d (%v)", version, err)
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	var busy, pages, flushed int
	if err = d.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &pages, &flushed); err != nil || busy != 0 {
		return fmt.Errorf("WAL checkpoint 失败 (busy=%d, err=%v)", busy, err)
	}
	// 明文仅保存在临时目录的同级文件，绝不拷入 /data。
	f, err := os.OpenFile(filepath.Clean(dir)+".keys", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(keys)
}

type object = map[string]any

type entry struct {
	Parent, Name string
	Dir          bool
	Size         int
	SHA1         string
}

// 同一棵树同时用于按 ID 核对、列目录、写入和独立的状态断言。
// 记录尝试次数（包括失败项），防止最终文件位置掩盖重复写入。
type drive struct {
	mu                   sync.Mutex
	channel              string
	files                map[string]*entry
	bin                  *entry
	deleted              int64
	locked               bool
	failRename           bool
	requests, unexpected int
	writes               []string
}

func (d *drive) reset(channel string) {
	d.channel = channel
	d.bin = nil
	d.files = map[string]*entry{
		"10": {Parent: "0", Name: "demo_show", Dir: true},
		"11": {Parent: "10", Name: "raw", Dir: true},
		"12": {Parent: "10", Name: "extras", Dir: true},
		"90": {Parent: "0", Name: "outside", Dir: true},
	}
	add := func(id, parent, name string) {
		sum := strings.Repeat("AB", 20)
		if id == "2002" || id == "2003" {
			sum = ""
		}
		d.files[id] = &entry{Parent: parent, Name: name, Size: 128, SHA1: sum}
	}
	for i, name := range []string{"ep01_cutA.mkv", "ep01_cutB.mkv", "ep01_cutA.srt", "poster.jpg", "tvshow.nfo"} {
		add(fmt.Sprint(1001+i), "11", name)
	}
	for i, name := range []string{"hash.mkv", "size.mkv", "plain.mkv", "source.mkv", "two-step.mkv", "recover.mkv", "limit.mkv"} {
		add(fmt.Sprint(2001+i), "12", name)
	}
	add("9001", "90", "outside.mkv")
	d.writes = []string{}
	d.locked, d.failRename = false, true
}

// 测试控制请求不计入业务流量。unexpected 跨通道累计。
func (d *drive) control(action string) bool {
	switch action {
	case "openapi", "cookie":
		d.reset(action)
	case "drift":
		d.files["2001"].SHA1 = strings.Repeat("CD", 20)
		d.files["2002"].Size++
		d.files["3001"] = &entry{Parent: "12", Name: "occupied.mkv", Size: 42}
	case "lock", "unlock":
		d.locked = action == "lock"
	default:
		return false
	}
	return true
}

func (d *drive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.Method + " " + r.URL.Path {
	case "GET /audit":
		send(d.unexpected)
		return
	case "GET /requests":
		send(d.requests)
		return
	case "GET /fixture":
		send(object{"files": d.files, "writes": d.writes, "requests": d.requests, "unexpected": d.unexpected})
		return
	case "POST /fixture":
		if d.control(r.FormValue("action")) {
			send(true)
			return
		}
	}
	d.requests++
	cookie := d.channel == "cookie"
	valid := r.Host == "proapi.115.com" && d.channel == "openapi" && r.Header.Get("Authorization") == "Bearer at-v01-fixture"
	if cookie {
		uid, err := r.Cookie("UID")
		valid = r.Host == "webapi.115.com" && err == nil && uid.Value == "10086_A1_1"
	}
	openAPIPath := strings.HasPrefix(r.URL.Path, "/open/")
	if valid && openAPIPath == (d.channel == "openapi") {
		if r.Method == "GET" {
			if resp := d.read(r, cookie); resp != nil {
				send(resp)
				return
			}
		}
		if r.Method == "POST" && r.ParseForm() == nil {
			if resp, status := d.write(r); status != 0 {
				w.WriteHeader(status)
				send(resp)
				return
			}
		}
	}
	d.unexpected++
	http.Error(w, "unexpected fixture request", http.StatusBadRequest)
}

func (d *drive) read(r *http.Request, cookie bool) object {
	q := r.URL.Query()
	switch r.URL.Path {
	case "/open/folder/get_info", "/files/get_info", "/category/get":
		id := q.Get("file_id")
		if r.URL.Path == "/category/get" {
			id = q.Get("cid")
		}
		f := d.files[id]
		if f == nil || f.Dir && r.URL.Path == "/files/get_info" {
			return object{"state": true, "data": []object{}}
		}
		path := []object{{"cid": "0", "name": "root"}}
		for p := f.Parent; p != "0"; p = d.files[p].Parent {
			path = append(path, object{"cid": p, "name": d.files[p].Name})
		}
		slices.Reverse(path[1:])
		if cookie && f.Dir {
			return object{"state": true, "cid": id, "pid": f.Parent, "file_name": f.Name, "path": path}
		}
		info := object{"file_id": id, "file_name": f.Name, "file_size": f.Size, "paths": path, "file_category": 1}
		if f.Dir {
			info["file_category"] = 0
		}
		if f.SHA1 != "" {
			info["sha1"] = f.SHA1
		}
		return object{"state": true, "data": info}
	case "/open/ufile/files", "/files":
		rows := []object{}
		for id, f := range d.files {
			if f.Parent != q.Get("cid") {
				continue
			}
			var row object
			if cookie {
				row = object{"fid": id, "cid": f.Parent, "n": f.Name, "s": f.Size, "sha": f.SHA1}
				if f.Dir {
					row = object{"cid": id, "pid": f.Parent, "n": f.Name}
				}
			} else {
				row = object{"fid": id, "pid": f.Parent, "fn": f.Name, "fs": f.Size, "fc": "1", "sha1": f.SHA1}
				if f.Dir {
					row["fc"] = "0"
				}
			}
			rows = append(rows, row)
		}
		return object{"state": true, "count": len(rows), "data": rows}
	case "/open/rb/list", "/rb":
		rows := []object{}
		if f := d.bin; f != nil {
			rows = append(rows, object{"id": "8001", "cid": f.Parent, "file_name": f.Name, "file_size": f.Size, "sha1": f.SHA1, "dtime": d.deleted})
		}
		pass := 0
		if d.locked {
			pass = 1
		}
		return object{"state": true, "rb_pass": pass, "count": len(rows), "data": rows}
	}
	return nil
}

func (d *drive) write(r *http.Request) (object, int) {
	form := r.PostForm
	ok := object{"state": true, "data": object{}}
	record := func(action, id string) { d.writes = append(d.writes, action+":"+id) }
	switch r.URL.Path {
	case "/open/folder/add", "/files/add":
		name := form.Get("file_name")
		if d.channel == "cookie" {
			name = form.Get("cname")
		}
		if form.Get("pid") != "10" || name != "Season 01" || d.files["13"] != nil {
			return nil, 0
		}
		record("mkdir", "13")
		d.files["13"] = &entry{Parent: "10", Name: name, Dir: true}
		if d.channel == "cookie" {
			return object{"state": true, "cid": "13", "cname": name}, 200
		}
		ok["data"] = object{"file_id": "13", "file_name": name}
	case "/open/ufile/move", "/files/move":
		id, to := form.Get("file_ids"), form.Get("to_cid")
		if d.channel == "cookie" {
			id, to = form.Get("fid[0]"), form.Get("pid")
		}
		if d.files[id] == nil || d.files[id].Dir || d.files[to] == nil || !d.files[to].Dir || len(form) != 2 {
			return nil, 0
		}
		record("move", id)
		d.files[id].Parent = to
	case "/open/ufile/update", "/files/batch_rename":
		id, name := form.Get("file_id"), form.Get("file_name")
		if d.channel == "cookie" {
			if len(form) != 1 {
				return nil, 0
			}
			for k := range form {
				id = strings.TrimSuffix(strings.TrimPrefix(k, "files_new_name["), "]")
				name = form.Get(k)
			}
		}
		if d.files[id] == nil || d.files[id].Dir || name == "" {
			return nil, 0
		}
		record("rename", id)
		if id == "2005" && d.failRename {
			d.failRename = false
			return object{"state": false}, 503
		}
		if id == "2007" {
			return object{"state": false}, 429
		}
		d.files[id].Name = name
	case "/open/ufile/delete", "/rb/delete":
		id, parent := form.Get("file_ids"), form.Get("parent_id")
		if d.channel == "cookie" {
			id, parent = form.Get("fid[0]"), form.Get("pid")
		}
		if id != "2006" || parent != "12" || d.locked || d.bin != nil || len(form) != 2 {
			return nil, 0
		}
		record("recycle", id)
		d.bin, d.deleted = d.files[id], time.Now().Unix()
		delete(d.files, id)
		if d.channel == "cookie" {
			return object{"state": true, "rid": "8001"}, 200
		}
		ok["data"] = object{"tid": "8001"}
	case "/open/rb/revert", "/rb/revert":
		id := form.Get("tid")
		if d.channel == "cookie" {
			id = form.Get("rid[0]")
		}
		if id != "8001" || d.bin == nil || d.locked || len(form) != 1 {
			return nil, 0
		}
		record("revert", id)
		d.files["2006"], d.bin = d.bin, nil
		if d.channel == "cookie" {
			return object{"state": true}, 200
		}
		ok["data"] = object{id: object{"state": true, "errno": 0}}
	default:
		return nil, 0
	}
	return ok, 200
}
