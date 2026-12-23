// Package fileopstest 供 REST 和 MCP 端到端测试共用，仅以模拟通道连接真实路由和 SQLite。
package fileopstest

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/module"
	fileopsmod "github.com/CosmoGao/115deck/internal/modules/fileops"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/server"
	"github.com/CosmoGao/115deck/internal/server/fileopsapi"
)

type Env struct {
	*httptest.Server
	Auth     *authweb.Service
	Ops      *fileops.Service
	Accounts *accounts.Manager
	cloud    *cloud
}

func New(t *testing.T, enabled bool) *Env {
	t.Helper()
	return NewWithProvider(t, enabled, nil, FastGuard())
}

// FastGuard 供无需验证实际等待时长的测试使用。
func FastGuard() *risk.Guard {
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 10000, Burst: 10000, Sleep: func(context.Context, time.Duration) error { return nil }})
	return guard
}

// NewWithProvider 使用指定的限流器，允许用指向模拟 HTTP 上游的协议客户端替代内存云盘。
func NewWithProvider(t *testing.T, enabled bool, client provider.CloudProvider, guard *risk.Guard) *Env {
	t.Helper()
	ctx := t.Context()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err = d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = d.ExecContext(ctx, `INSERT INTO accounts(id,name,created_at,updated_at) VALUES ('demo','demo','',''),('other','other','','');
 INSERT INTO auth_credentials(id,account_id,auth_type,encrypted_payload,created_at,updated_at)
 SELECT id,id,'openapi','','','' FROM accounts;
 INSERT INTO compare_runs(id,account_id,local_root,status,started_at,updated_at) VALUES('batch','demo',?,'completed','','');
 INSERT INTO compare_items(id,run_id,category,rel_path,remote_file_id)
 VALUES(7,'batch','moved_or_renamed','preview.mkv','21'),(8,'batch','remote_only','demo.srt','22')`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &cloud{nodes: map[string]provider.FileInfo{
		"10": {FileID: "10", Name: "demo", ParentCID: "0", IsDir: true},
		"11": {FileID: "11", Name: "raw", ParentCID: "10", IsDir: true},
		"12": {FileID: "12", Name: "sorted", ParentCID: "10", IsDir: true},
		"13": {FileID: "13", Name: "outside", ParentCID: "0", IsDir: true},
		"21": {FileID: "21", Name: "demo-cut.mkv", ParentCID: "11", Size: 42},
		"22": {FileID: "22", Name: "demo.srt", ParentCID: "11", Size: 9},
		"23": {FileID: "23", Name: "other.txt", ParentCID: "13", Size: 30},
		"24": {FileID: "24", Name: "token=sample-hidden", ParentCID: "11", Size: 1},
	}}
	if client == nil {
		client = c
	}
	cfg := accounts.ManagerConfig{DB: d, RiskGuard: guard}
	if client.Capabilities().Channel == provider.ChannelCookie {
		if _, err := d.ExecContext(ctx, "UPDATE accounts SET routing_mode='cookie_only'; UPDATE auth_credentials SET auth_type='cookie'"); err != nil {
			t.Fatal(err)
		}
		cfg.CookieProviderFactory = func(string) provider.CloudProvider { return client }
	} else {
		cfg.OpenAPIProviderFactory = func(string) provider.CloudProvider { return client }
	}
	mgr := accounts.NewManager(cfg)
	for _, id := range []string{"demo", "other"} {
		if _, err := mgr.RefreshRouter(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	svc := fileops.NewService(fileops.ServiceConfig{DB: d, Enabled: enabled, Accounts: mgr})
	mod := fileopsmod.NewModule(svc, fileopsapi.ActorFromContext)
	if err = mod.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mod.Stop(context.Background()) })
	reg := module.NewRegistry()
	if err = reg.Register(mod); err != nil {
		t.Fatal(err)
	}
	auth := authweb.NewService(d, true)
	srv := server.New(server.Options{DB: d, Config: config.Config{DataDir: config.DefaultDataDir, EnableCloudFileOps: enabled}, Registry: reg, Accounts: mgr, Auth: auth, RiskGuard: guard})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &Env{ts, auth, svc, mgr, c}
}

func (e *Env) FailNextRename() {
	e.cloud.mu.Lock()
	defer e.cloud.mu.Unlock()
	e.cloud.failRename = true
}

func (e *Env) Writes() int {
	e.cloud.mu.Lock()
	defer e.cloud.mu.Unlock()
	return e.cloud.writes
}

type cloud struct {
	provider.CloudProvider
	mu         sync.Mutex
	nodes      map[string]provider.FileInfo
	removed    provider.FileInfo
	bin        []provider.RecycleBinEntry
	failRename bool
	writes     int
}

func (c *cloud) Capabilities() provider.Capabilities {
	return provider.Capabilities{Channel: provider.ChannelOpenAPI, FileInfo: true, ListDir: true, Mkdir: true, Rename: true, Move: true, Recycle: true, RecycleList: true, RecycleRevert: true}
}

func (c *cloud) GetFileInfo(_ context.Context, id string) (*provider.FileInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.nodes[id]
	if !ok {
		return nil, provider.ErrNotFound
	}
	for cid := f.ParentCID; cid != ""; cid = c.nodes[cid].ParentCID {
		f.Ancestors = append(f.Ancestors, provider.PathAncestor{CID: cid, Name: c.nodes[cid].Name})
	}
	slices.Reverse(f.Ancestors)
	return &f, nil
}

func (c *cloud) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := &provider.DirListing{CID: cid, Offset: offset, Limit: limit}
	for _, f := range c.nodes {
		if f.ParentCID == cid {
			l.Entries = append(l.Entries, provider.DirEntry{FileID: f.FileID, Name: f.Name, ParentCID: cid, IsDir: f.IsDir, Size: f.Size})
		}
	}
	l.Total = int64(len(l.Entries))
	return l, nil
}

func (c *cloud) Mkdir(_ context.Context, cid, name string) (*provider.MkdirResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	c.nodes["31"] = provider.FileInfo{FileID: "31", Name: name, ParentCID: cid, IsDir: true}
	return &provider.MkdirResult{CID: "31", Name: name}, nil
}

func (c *cloud) Rename(_ context.Context, id, name string) (*provider.RenameResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	if c.failRename {
		c.failRename = false
		return nil, errors.New("simulated temporary failure")
	}
	f := c.nodes[id]
	f.Name = name
	c.nodes[id] = f
	return &provider.RenameResult{FileID: id, Name: name}, nil
}

func (c *cloud) Move(_ context.Context, id, cid string) (*provider.MoveResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	f := c.nodes[id]
	f.ParentCID = cid
	c.nodes[id] = f
	return &provider.MoveResult{FileID: id, ParentCID: cid}, nil
}

func (c *cloud) ListRecycleBin(_ context.Context, offset, limit int64) (*provider.RecycleBinListing, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &provider.RecycleBinListing{Entries: slices.Clone(c.bin), Offset: offset, Total: int64(len(c.bin))}, nil
}

func (c *cloud) Recycle(_ context.Context, id, parent string) (*provider.RecycleResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	f := c.nodes[id]
	c.removed = f
	delete(c.nodes, id)
	c.bin = []provider.RecycleBinEntry{{ID: "71", CID: parent, Name: f.Name, Size: f.Size, DeletedAt: time.Now().UTC()}}
	return &provider.RecycleResult{FileID: id, ParentCID: parent, RecycleItemID: "71"}, nil
}

func (c *cloud) RevertRecycleBin(_ context.Context, id string) (*provider.RevertRecycleResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	c.nodes[c.removed.FileID] = c.removed
	c.bin = nil
	return &provider.RevertRecycleResult{RecycleItemID: id}, nil
}
