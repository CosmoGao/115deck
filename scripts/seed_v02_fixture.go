//go:build ignore

// 从仓库根目录运行。复用原始 v0.1 夹具，在同一数据库上只执行真实的 002 前向迁移。
// 另可在一次性冒烟容器内提供仅监听回环的模拟上游，不修改服务端配置或生产代码。
package main

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
)

func main() {
	serve := flag.Bool("serve", false, "仅在测试容器内启动回环 HTTPS 模拟上游")
	data := flag.String("data-dir", "", "空的夹具目录")
	// 这些参数与原夹具同名，原样传给 v0.1 生成器。
	flag.String("source-dir", "/sources/sample", "容器内只读源目录")
	flag.String("host-source-dir", "", "宿主机样例目录")
	flag.String("admin-user", "v01admin", "沿用升级前管理员")
	flag.String("admin-pass", "", "覆盖测试管理员密码")
	flag.Parse()
	if *serve {
		log.Fatal(serveFixture())
	}
	if *data == "" {
		log.Fatal("需要 --data-dir")
	}
	if err := seed(*data); err != nil {
		log.Fatal(err)
	}
}

func seed(dir string) error {
	if entries, err := os.ReadDir(dir); err != nil && !os.IsNotExist(err) {
		return err
	} else if len(entries) != 0 {
		return fmt.Errorf("拒绝修改非空目录")
	}
	cmd := exec.Command("go", append([]string{"run", "scripts/seed_v01_fixture.go"}, os.Args[1:]...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	info, err := os.Stat(filepath.Join(dir, ".master.key"))
	if err != nil || info.Mode().Perm() != 0600 {
		return fmt.Errorf("缺少 0600 主密钥")
	}

	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(dir, "115deck.db"))
	if err != nil {
		return err
	}
	defer d.Close()
	sql, err := os.ReadFile("internal/db/migrations/002_insights.sql")
	if err != nil {
		return err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, string(sql)); err != nil {
		return err
	}
	// 关联真实缓存、同步任务与巡检批次。禁用定时触发，避免冒烟依赖执行时钟。
	if _, err := tx.ExecContext(ctx, `
INSERT INTO schema_migrations VALUES (2,'002_insights.sql','2026-06-02T00:00:00Z');
INSERT INTO tree_snapshots (id,account_id,status,dirs_scanned,files_scanned,total_bytes,started_at,finished_at,updated_at)
 SELECT 'snap-v02','acc-v01','completed',sum(is_dir),sum(1-is_dir),sum(size),min(cached_at),max(cached_at),max(cached_at) FROM remote_tree_cache;
UPDATE remote_tree_cache SET snapshot_id='snap-v02',
 rel_path=CASE WHEN parent_cid='0' THEN name ELSE 'Archive/' || name END;
INSERT INTO tree_snapshot_queue (snapshot_id,dir_cid,dir_rel_path,state,updated_at)
 SELECT snapshot_id,file_id,rel_path,'done',cached_at FROM remote_tree_cache WHERE is_dir=1;
INSERT INTO compare_runs (id,account_id,snapshot_id,sync_job_id,local_root,status,local_files_scanned,remote_files_loaded,
 matched_count,matched_bytes,remote_only_count,remote_only_bytes,started_at,finished_at,updated_at)
 SELECT 'cmp-v02',s.account_id,s.id,j.id,j.local_root,'completed',1,s.files_scanned,1,f.size,3,s.total_bytes-f.size,
 s.started_at,s.finished_at,s.updated_at FROM tree_snapshots s JOIN sync_jobs j USING(account_id) JOIN local_file_index f ON f.job_id=j.id;
INSERT INTO compare_items (run_id,category,rel_path,remote_path,local_size,remote_size,local_sha1,remote_sha1,remote_file_id,remote_pick_code)
 SELECT 'cmp-v02',CASE WHEN f.id IS NULL THEN 'remote_only' ELSE 'matched' END,c.rel_path,c.rel_path,
 coalesce(f.size,0),c.size,coalesce(f.full_sha1,''),c.sha1,c.file_id,c.pick_code
 FROM remote_tree_cache c LEFT JOIN local_file_index f ON f.remote_file_id=c.file_id WHERE c.is_dir=0;
INSERT INTO naming_audit_runs (id,source_type,account_id,snapshot_id,status,scanned_entries,issue_count,warning_count,started_at,finished_at,updated_at)
 SELECT 'audit-v02','remote_snapshot',account_id,id,'completed',5,1,1,started_at,finished_at,updated_at FROM tree_snapshots;
INSERT INTO naming_audit_items (run_id,rel_path,name,severity,rule_codes_json,remote_file_id)
 SELECT 'audit-v02',rel_path,name,'warning','["leading_trailing_space"]',file_id FROM remote_tree_cache WHERE id='rtc-v01-badname';
INSERT INTO patrol_schedules (id,account_id,name,enabled,schedule_cron,sync_job_id,local_root,created_at,updated_at)
 SELECT 'patrol-v02',account_id,'Archive audit',0,'0 3 * * 1',id,local_root,created_at,updated_at FROM sync_jobs;
INSERT INTO patrol_runs (id,schedule_id,account_id,status,snapshot_id,compare_run_id,naming_run_id,total_files,total_bytes,
 duplicate_groups,reclaimable_bytes,naming_issue_count,started_at,finished_at,updated_at)
 SELECT 'run-v02','patrol-v02',account_id,'completed',id,'cmp-v02','audit-v02',files_scanned,total_bytes,1,1048576,1,
 started_at,finished_at,updated_at FROM tree_snapshots;`); err != nil {
		return err
	}
	var version int
	if err := tx.QueryRow("SELECT max(version) FROM schema_migrations").Scan(&version); err != nil || version != 2 {
		return fmt.Errorf("schema_version 应为 2，实际为 %d (%v)", version, err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var busy, pages, checkpointed int
	if err := d.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &pages, &checkpointed); err != nil || busy != 0 {
		return fmt.Errorf("WAL checkpoint 失败 (busy=%d, err=%v)", busy, err)
	}
	fmt.Println("[seed-v02] schema_version=2, WAL checkpoint OK")
	return nil
}

// 仅接受预期的 OpenAPI 操作。断点请求必须精确续传。意外操作会使最终审计失败。
func serveFixture() error {
	const data = "hello 115deck\n"
	var mu sync.Mutex
	var tasks []map[string]any
	var unexpected, requests int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /audit":
			fmt.Fprintf(w, "%d", unexpected)
			return
		case "GET /requests":
			fmt.Fprintf(w, "%d", requests)
			return
		}
		// 计入所有业务请求，包括合法的取链和 Range 请求。
		requests++
		var result any
		switch r.Method + " " + r.URL.Path {
		case "POST /open/ufile/downurl":
			pickCode := r.FormValue("pick_code")
			if (pickCode != "pc-v01-match" && pickCode != "pc-no-sha1") || r.Header.Get("Authorization") != "Bearer at-v01-fixture" {
				http.Error(w, "fixture credentials or pick_code mismatch", http.StatusBadRequest)
				return
			}
			entry := map[string]any{"file_id": "1", "pick_code": pickCode, "file_name": "sample.txt",
				"file_size": len(data), "sha1": fmt.Sprintf("%X", sha1.Sum([]byte(data))), "url": "https://proapi.115.com/sample"}
			if pickCode == "pc-no-sha1" {
				delete(entry, "sha1")
			}
			result = entry
		case "GET /sample":
			if r.Header.Get("Range") != "bytes=6-" {
				http.Error(w, "expected resume", http.StatusBadRequest)
				return
			}
			http.ServeContent(w, r, "sample.txt", time.Time{}, strings.NewReader(data))
			return
		case "POST /open/offline/add_task_urls":
			for i, url := range strings.Split(r.FormValue("urls"), "\n") {
				tasks = append(tasks, map[string]any{"url": url, "state": true, "info_hash": fmt.Sprintf("%040x", i+1), "status": 2, "percentDone": 100})
			}
			result = tasks
		case "GET /open/offline/get_task_list":
			result = map[string]any{"page": 1, "page_count": 1, "count": len(tasks), "tasks": tasks}
		default:
			unexpected++
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": result})
	})
	server := &http.Server{Addr: "127.0.0.1:443", Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	return server.ListenAndServeTLS("/fixture/cert.pem", "/fixture/key.pem")
}
