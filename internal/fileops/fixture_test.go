package fileops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

var admin = ActorAuth{Kind: "session", ActorID: "admin", IsAdmin: true}

const checksum = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

type cloud struct {
	provider.CloudProvider
	caps         provider.Capabilities
	nodes        map[string]provider.FileInfo
	writes       []string
	calls        int
	locked       bool
	probeErr     error
	bin          []provider.RecycleBinEntry
	removed      map[string]provider.FileInfo
	now          time.Time
	fault        func(string) error
	mutate       func(*provider.FileInfo)
	afterRecycle func()
	receipt      string
}

func newCloud(ch provider.ChannelType) *cloud {
	c := &cloud{caps: provider.Capabilities{Channel: ch, FileInfo: true, ListDir: true, Mkdir: true, Move: true, Rename: true, Recycle: true, RecycleList: true, RecycleRevert: true},
		nodes: map[string]provider.FileInfo{}, removed: map[string]provider.FileInfo{}, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	c.add("10", "0", "library", true)
	c.add("11", "10", "raw", true)
	c.add("12", "10", "sorted", true)
	c.add("13", "0", "outside", true)
	for j, name := range []string{"ep01_cutA.mkv", "ep01_cutB.mkv", "ep01_cutA.srt", "poster.jpg", "series.nfo"} {
		c.add(strconv.Itoa(21+j), "11", name, false)
	}
	return c
}

func (c *cloud) add(id, parent, name string, dir bool) {
	f := provider.FileInfo{FileID: id, ParentCID: parent, Name: name, IsDir: dir}
	if !dir {
		f.Size = 42
		f.SHA1 = checksum
		f.ChecksumAvailable = true
	}
	c.nodes[id] = f
}

func (c *cloud) Capabilities() provider.Capabilities { return c.caps }

func (c *cloud) GetFileInfo(_ context.Context, id string) (*provider.FileInfo, error) {
	c.calls++
	f, ok := c.nodes[id]
	if !ok {
		return nil, provider.ErrNotFound
	}
	for cid := f.ParentCID; cid != ""; cid = c.nodes[cid].ParentCID {
		f.Ancestors = append(f.Ancestors, provider.PathAncestor{CID: cid, Name: c.nodes[cid].Name})
	}
	slices.Reverse(f.Ancestors)
	if c.mutate != nil {
		c.mutate(&f)
	}
	return &f, nil
}

func (c *cloud) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	c.calls++
	var all []provider.DirEntry
	for _, f := range c.nodes {
		if f.ParentCID == cid {
			all = append(all, provider.DirEntry{FileID: f.FileID, ParentCID: cid, Name: f.Name, IsDir: f.IsDir})
		}
	}
	slices.SortFunc(all, func(a, b provider.DirEntry) int { return cmp.Compare(a.FileID, b.FileID) })
	n := int64(len(all))
	end := min(n, offset+min(limit, 2))
	return &provider.DirListing{CID: cid, Offset: offset, Total: n, Entries: all[offset:end], HasMore: end < n}, nil
}

func (c *cloud) write(call string) error {
	c.writes = append(c.writes, call)
	if c.fault != nil {
		return c.fault(call)
	}
	return nil
}

func (c *cloud) Mkdir(_ context.Context, cid, name string) (*provider.MkdirResult, error) {
	if err := c.write("mkdir:" + name); err != nil {
		return nil, err
	}
	id := strconv.Itoa(100 + len(c.nodes))
	c.add(id, cid, name, true)
	return &provider.MkdirResult{CID: id, Name: name}, nil
}

func (c *cloud) Rename(_ context.Context, id, name string) (*provider.RenameResult, error) {
	if err := c.write("rename:" + id); err != nil {
		return nil, err
	}
	f := c.nodes[id]
	f.Name = name
	c.nodes[id] = f
	return &provider.RenameResult{FileID: id, Name: name}, nil
}

func (c *cloud) Move(_ context.Context, id, cid string) (*provider.MoveResult, error) {
	if err := c.write("move:" + id); err != nil {
		return nil, err
	}
	f := c.nodes[id]
	f.ParentCID = cid
	c.nodes[id] = f
	return &provider.MoveResult{FileID: id, ParentCID: cid}, nil
}

func (c *cloud) ListRecycleBin(_ context.Context, offset, limit int64) (*provider.RecycleBinListing, error) {
	c.calls++
	if c.probeErr != nil {
		return nil, c.probeErr
	}
	n := int64(len(c.bin))
	end := min(offset+limit, n)
	return &provider.RecycleBinListing{PasswordLocked: c.locked, Entries: c.bin[offset:end], Offset: offset, Total: n, HasMore: end < n}, nil
}

func (c *cloud) Recycle(_ context.Context, id, parent string) (*provider.RecycleResult, error) {
	if err := c.write("recycle:" + id); err != nil {
		return nil, err
	}
	f := c.nodes[id]
	rid := "7" + id
	e := provider.RecycleBinEntry{ID: rid, CID: parent, Size: f.Size, Name: f.Name, SHA1: f.SHA1, DeletedAt: c.now}
	c.bin = append([]provider.RecycleBinEntry{e}, c.bin...)
	c.removed[rid] = f
	delete(c.nodes, id)
	if c.afterRecycle != nil {
		c.afterRecycle()
	}
	return &provider.RecycleResult{FileID: id, ParentCID: parent, RecycleItemID: c.receipt}, nil
}

func (c *cloud) RevertRecycleBin(_ context.Context, id string) (*provider.RevertRecycleResult, error) {
	if err := c.write("revert:" + id); err != nil {
		return nil, err
	}
	f := c.removed[id]
	c.nodes[f.FileID] = f
	c.bin = slices.DeleteFunc(c.bin, func(e provider.RecycleBinEntry) bool { return e.ID == id })
	return &provider.RevertRecycleResult{RecycleItemID: id}, nil
}

type fixture struct {
	*Service
	*cloud
	other  *cloud
	router *provider.Router
	guard  *risk.Guard
	t      *testing.T
	policy Policy
}

func (f *fixture) GetRouter(context.Context, string) (*provider.Router, error) { return f.router, nil }

func (f *fixture) InspectRemoteFile(ctx context.Context, account, id string) (*provider.FileInfo, error) {
	return f.router.GetFileInfo(ctx, id)
}

func (f *fixture) RiskGuard() *risk.Guard { return f.guard }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, err error, c ErrorCode) {
	t.Helper()
	if err == nil || Code(err) != c {
		t.Fatalf("预期 %s，得到 %v", c, err)
	}
}

func setup(t *testing.T) *fixture {
	t.Helper()
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	must(t, err)
	t.Cleanup(func() { database.Close() })
	must(t, database.Migrate(t.Context()))
	_, err = database.Exec("INSERT INTO accounts(id,name,created_at,updated_at) VALUES('demo','demo','','')")
	must(t, err)
	f := &fixture{t: t, cloud: newCloud(provider.ChannelOpenAPI), other: newCloud(provider.ChannelCookie)}
	f.guard = risk.NewGuard(risk.Config{RequestsPerSecond: 10000, Burst: 10000, Sleep: func(context.Context, time.Duration) error { return nil }})
	f.router = provider.NewRouter(provider.RouterConfig{AccountID: "demo", OpenAPI: f.cloud, Cookie: f.other, AllowCookieFallback: true, RiskGuard: f.guard})
	f.Service = NewService(ServiceConfig{DB: database, Enabled: true, Accounts: f, EventBus: events.NewMemoryBus(), Clock: func() time.Time { return f.cloud.now }})
	t.Cleanup(func() { f.Stop(context.Background()) })
	must(t, f.Start(t.Context()))
	f.policy = Policy{Enabled: true, AllowedRootCIDs: []string{"10"}, AllowedActions: []string{"move", "move_and_rename", "mkdir", "rename"}, AllowRecycle: true, MaxBatchItems: 20}
	f.update()
	return f
}

func (f *fixture) update() {
	f.t.Helper()
	_, err := f.UpdatePolicy(f.t.Context(), admin, "demo", UpdatePolicyRequest{Policy: f.policy})
	must(f.t, err)
}

func move(id string) ItemInput { return ItemInput{Action: "move", FileID: id, TargetParentCID: "12"} }

func both(id, name string) ItemInput {
	return ItemInput{Action: "move_and_rename", FileID: id, TargetParentCID: "12", TargetName: name}
}

func recycle(id string) ItemInput { return ItemInput{Action: "recycle", FileID: id} }

func rename(id, name string) ItemInput {
	return ItemInput{Action: "rename", FileID: id, TargetName: name}
}

func request(items ...ItemInput) CreatePlanRequest {
	return CreatePlanRequest{AccountID: "demo", Items: items}
}

func (f *fixture) preview(items ...ItemInput) *Plan {
	f.t.Helper()
	n := len(f.writes)
	p, err := f.CreatePlan(f.t.Context(), admin, request(items...))
	must(f.t, err)
	if len(f.writes) != n {
		f.t.Fatal("预览触发了写入")
	}
	return p
}

func confirmation(p *Plan) ExecuteRequest {
	return ExecuteRequest{PlanDigest: p.PlanDigest, IdempotencyKey: "test-" + p.ID, ConfirmRecycle: p.HasRecycle, ExpectedRecycleCount: p.RecycleCount}
}

func (f *fixture) waitPlan(id string) *Plan {
	f.t.Helper()
	f.wg.Wait()
	result, err := f.GetPlan(f.t.Context(), id)
	must(f.t, err)
	if result.Status == "running" {
		f.t.Fatal("执行后仍处于运行态")
	}
	return result
}

func (f *fixture) execute(p *Plan) *Plan {
	f.t.Helper()
	_, err := f.ExecutePlan(f.t.Context(), admin, p.ID, confirmation(p))
	must(f.t, err)
	return f.waitPlan(p.ID)
}

func (f *fixture) retry(p *Plan) *Plan {
	f.t.Helper()
	_, err := f.RetryFailed(f.t.Context(), admin, p.ID, RetryRequest{IdempotencyKey: fmt.Sprint(p.ID, p.Items[0].Attempts)})
	must(f.t, err)
	return f.waitPlan(p.ID)
}

func (f *fixture) checkWrites(expected ...string) {
	f.t.Helper()
	if !slices.Equal(f.writes, expected) || f.other.calls != 0 || len(f.other.writes) != 0 {
		f.t.Fatalf("预期 %v，实际 %v，备用通道 %d/%v", expected, f.writes, f.other.calls, f.other.writes)
	}
}

var transient = errors.New("temporary upstream failure")
