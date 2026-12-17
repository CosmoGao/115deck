package syncmod

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/transfer"
)

// mockOSSServer 模拟阿里云 OSS PutObject / InitiateMultipartUpload / UploadPart / CompleteMultipartUpload 及 115 回调。
type mockOSSServer struct {
	server *httptest.Server

	mu             sync.Mutex
	nextUploadSeq  int
	failOnPartNum  int32
	uploadedParts  []int32
	putCount       int
	completeCount  int
	multipartState map[string]map[int32][]byte
	completedBody  map[string][]byte
}

func newMockOSSServer(t *testing.T) *mockOSSServer {
	t.Helper()
	m := &mockOSSServer{
		multipartState: make(map[string]map[int32][]byte),
		completedBody:  make(map[string][]byte),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockOSSServer) URL() string { return m.server.URL }

func (m *mockOSSServer) SetFailOnPart(partNum int32) {
	m.mu.Lock()
	m.failOnPartNum = partNum
	m.mu.Unlock()
}

func (m *mockOSSServer) ResetRecordedParts() {
	m.mu.Lock()
	m.uploadedParts = nil
	m.mu.Unlock()
}

func (m *mockOSSServer) UploadedParts() []int32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int32(nil), m.uploadedParts...)
}

func (m *mockOSSServer) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	key := strings.TrimPrefix(r.URL.Path, "/")

	// 1. InitiateMultipartUpload: POST /bucket/key?uploads
	if r.Method == http.MethodPost && q.Has("uploads") {
		m.mu.Lock()
		m.nextUploadSeq++
		uid := fmt.Sprintf("mock-upload-%d", m.nextUploadSeq)
		m.multipartState[uid] = make(map[int32][]byte)
		m.mu.Unlock()

		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>mock-bucket</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, key, uid)
		return
	}

	// 2. UploadPart: PUT /bucket/key?partNumber=N&uploadId=ID
	if r.Method == http.MethodPut && q.Get("uploadId") != "" && q.Get("partNumber") != "" {
		uid := q.Get("uploadId")
		pn64, _ := strconv.ParseInt(q.Get("partNumber"), 10, 32)
		pn := int32(pn64)
		body, _ := io.ReadAll(r.Body)

		m.mu.Lock()
		failPart := m.failOnPartNum
		if failPart > 0 && pn == failPart {
			m.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>injected part failure</Message></Error>`))
			return
		}
		parts, ok := m.multipartState[uid]
		if !ok {
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchUpload</Code><Message>upload not found</Message></Error>`))
			return
		}
		parts[pn] = body
		m.uploadedParts = append(m.uploadedParts, pn)
		m.mu.Unlock()

		sum := sha1.Sum(body)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
		return
	}

	// 3. CompleteMultipartUpload: POST /bucket/key?uploadId=ID
	if r.Method == http.MethodPost && q.Get("uploadId") != "" {
		uid := q.Get("uploadId")
		rawXML, _ := io.ReadAll(r.Body)
		var req struct {
			Parts []struct {
				PartNumber int32  `xml:"PartNumber"`
				ETag       string `xml:"ETag"`
			} `xml:"Part"`
		}
		_ = xml.Unmarshal(rawXML, &req)

		m.mu.Lock()
		parts, ok := m.multipartState[uid]
		if !ok {
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchUpload</Code></Error>`))
			return
		}
		sort.Slice(req.Parts, func(i, j int) bool { return req.Parts[i].PartNumber < req.Parts[j].PartNumber })
		var combined bytes.Buffer
		for _, p := range req.Parts {
			combined.Write(parts[p.PartNumber])
		}
		delete(m.multipartState, uid)
		m.completedBody[key] = combined.Bytes()
		m.completeCount++
		m.mu.Unlock()

		// 验证必须携带 x-oss-callback 才允许返回成功回调。
		if r.Header.Get("X-Oss-Callback") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("ETag", `"complete-etag"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"state":true,"code":0,"data":{"file_id":"oss-fid-%d","pick_code":"oss-pc-%d"}}`, m.completeCount, m.completeCount)
		return
	}

	// 4. PutObject: PUT /bucket/key
	if r.Method == http.MethodPut {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Oss-Callback") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.putCount++
		cnt := m.putCount
		m.completedBody[key] = body
		m.mu.Unlock()

		w.Header().Set("ETag", `"put-etag"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"state":true,"code":0,"data":{"file_id":"put-fid-%d","pick_code":"put-pc-%d"}}`, cnt, cnt)
		return
	}

	w.WriteHeader(http.StatusNotImplemented)
}

// mockCloudProvider 实现可控的 115 CloudProvider，用于全链路同步测试。
type mockCloudProvider struct {
	mu              sync.Mutex
	ossEndpoint     string
	nextCID         int
	dirs            map[string][]provider.DirEntry // parentCID -> entries
	initOrder       []string
	initCalls       int
	signCheckFiles  map[string]string // fileName -> "start-end"
	expectedRange   map[string]string // fileName -> expected uppercase SHA-1
	ossFiles        map[string]bool   // fileName -> requires OSS upload instead of rapid hit
	signCheckSeen   map[string]bool
	injectedErr     error
	channel         provider.ChannelType
	resumeCallCount int
}

func newMockCloudProvider(ossEndpoint string) *mockCloudProvider {
	return &mockCloudProvider{
		ossEndpoint:    ossEndpoint,
		nextCID:        100,
		dirs:           map[string][]provider.DirEntry{"0": {}},
		signCheckFiles: make(map[string]string),
		expectedRange:  make(map[string]string),
		ossFiles:       make(map[string]bool),
		signCheckSeen:  make(map[string]bool),
		channel:        provider.ChannelOpenAPI,
	}
}

func (p *mockCloudProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Channel: p.channel, UserInfo: true, ListDir: true, Mkdir: true,
		UploadInit: true, UploadSignCheck: true, UploadOSS: true, UploadResume: true,
	}
}

func (p *mockCloudProvider) UserInfo(_ context.Context) (*provider.UserInfo, error) {
	p.mu.Lock()
	err := p.injectedErr
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &provider.UserInfo{
		UserID: "10001", UserName: "mock-user", SpaceTotal: 1024 * 1024 * 1024, SpaceUsed: 1024, ChannelUsed: p.channel,
	}, nil
}

func (p *mockCloudProvider) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.injectedErr != nil {
		return nil, p.injectedErr
	}
	all := p.dirs[cid]
	if offset >= int64(len(all)) {
		return &provider.DirListing{CID: cid, Entries: []provider.DirEntry{}, Total: int64(len(all)), Offset: offset, Limit: limit, ChannelUsed: p.channel}, nil
	}
	end := offset + limit
	if end > int64(len(all)) {
		end = int64(len(all))
	}
	slice := append([]provider.DirEntry(nil), all[offset:end]...)
	return &provider.DirListing{
		CID:         cid,
		Entries:     slice,
		Total:       int64(len(all)),
		Offset:      offset,
		Limit:       limit,
		HasMore:     end < int64(len(all)),
		ChannelUsed: p.channel,
	}, nil
}

func (p *mockCloudProvider) Mkdir(_ context.Context, parentCID, name string) (*provider.MkdirResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.injectedErr != nil {
		return nil, p.injectedErr
	}
	for _, e := range p.dirs[parentCID] {
		if e.Name == name {
			return nil, provider.ErrNameConflict
		}
	}
	p.nextCID++
	newCID := strconv.Itoa(p.nextCID)
	p.dirs[parentCID] = append(p.dirs[parentCID], provider.DirEntry{
		FileID: newCID, ParentCID: parentCID, Name: name, IsDir: true, UpdatedAt: time.Now().UTC(),
	})
	return &provider.MkdirResult{CID: newCID, Name: name, ChannelUsed: p.channel}, nil
}

func (p *mockCloudProvider) UploadInit(_ context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.injectedErr != nil {
		return nil, p.injectedErr
	}
	p.initCalls++
	if req.SignKey == "" {
		p.initOrder = append(p.initOrder, req.FileName)
	}

	// 二次范围校验模拟（>= 1 MiB 文件）。
	if rngStr, needSign := p.signCheckFiles[req.FileName]; needSign && req.SignVal == "" {
		rng, _ := provider.ParseSignCheckRange(rngStr)
		return &provider.UploadInitResult{
			Status:      provider.StatusNeedSignCheck,
			PickCode:    "pc-sign-" + req.FileName,
			SignKey:     "sk-" + req.FileName,
			SignCheck:   rngStr,
			SignRange:   &rng,
			ChannelUsed: p.channel,
		}, nil
	}
	if req.SignVal != "" {
		if exp, ok := p.expectedRange[req.FileName]; ok && !strings.EqualFold(req.SignVal, exp) {
			return nil, fmt.Errorf("sign_val mismatch for %s: got %s want %s", req.FileName, req.SignVal, exp)
		}
		p.signCheckSeen[req.FileName] = true
	}

	// 秒传未命中 -> 返回 OSS STS 与 Callback 参数。
	if p.ossFiles[req.FileName] {
		cbJSON := `{"callbackUrl":"https://callback.example.com/115","callbackBody":"sha1=` + req.FullSHA1 + `"}`
		cbB64 := base64.StdEncoding.EncodeToString([]byte(cbJSON))
		return &provider.UploadInitResult{
			Status:   provider.StatusNeedOSSUpload,
			PickCode: "pc-oss-" + req.FileName,
			OSS: &provider.OSSUploadParams{
				Bucket:             "mock-bucket",
				ObjectKey:          "obj/" + req.FullSHA1,
				Endpoint:           p.ossEndpoint,
				STSAccessKeyID:     "STS.mockkey",
				STSAccessKeySecret: "mocksecret",
				STSSecurityToken:   "mocktoken",
				STSExpiration:      time.Now().UTC().Add(30 * time.Minute),
				Callback:           cbB64,
				CallbackVar:        base64.StdEncoding.EncodeToString([]byte(`{"x:uid":"10001"}`)),
				PickCode:           "pc-oss-" + req.FileName,
			},
			ChannelUsed: p.channel,
		}, nil
	}

	// 默认秒传命中（0 字节上传）。
	fid := fmt.Sprintf("rapid-%d", p.initCalls)
	p.dirs[req.ParentCID] = append(p.dirs[req.ParentCID], provider.DirEntry{
		FileID: fid, ParentCID: req.ParentCID, Name: req.FileName, IsDir: false,
		Size: req.FileSize, SHA1: req.FullSHA1, PickCode: "pc-" + fid, UpdatedAt: time.Now().UTC(),
	})
	return &provider.UploadInitResult{
		Status:      provider.StatusRapidHit,
		FileID:      fid,
		PickCode:    "pc-" + fid,
		ChannelUsed: p.channel,
	}, nil
}

func (p *mockCloudProvider) UploadResumeToken(_ context.Context, req provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.injectedErr != nil {
		return nil, p.injectedErr
	}
	p.resumeCallCount++
	return &provider.ResumeTokenResult{
		OSS: provider.OSSUploadParams{
			Bucket:             req.Bucket,
			ObjectKey:          req.ObjectKey,
			Endpoint:           p.ossEndpoint,
			STSAccessKeyID:     "STS.refreshed",
			STSAccessKeySecret: "mocksecret2",
			STSSecurityToken:   "mocktoken2",
			STSExpiration:      time.Now().UTC().Add(30 * time.Minute),
			Callback:           req.Callback,
			CallbackVar:        req.CallbackVar,
			PickCode:           req.PickCode,
		},
		ChannelUsed: p.channel,
	}, nil
}

type simpleTestRuntime struct {
	provider  provider.CloudProvider
	guard     *risk.Guard
	authCalls atomic.Int32
}

func (r *simpleTestRuntime) GetProvider(_ context.Context, _ string) (provider.CloudProvider, error) {
	return r.provider, nil
}
func (r *simpleTestRuntime) MarkAuthExpired(_ context.Context, _, _, _ string) error {
	r.authCalls.Add(1)
	return nil
}
func (r *simpleTestRuntime) RiskGuard() *risk.Guard { return r.guard }

func sha1HexUpper(data []byte) string {
	s := sha1.Sum(data)
	return strings.ToUpper(hex.EncodeToString(s[:]))
}

func makeDeterministicBytes(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((i*31 + int(seed)*17) % 251)
	}
	return b
}

func TestE2E_ReadOnly0555ExclusionsNamingLargeFirstConflictIncrementalAndAllUploadPaths(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(tmp, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	_, _ = database.ExecContext(ctx, `INSERT INTO accounts (id, name, status, created_at, updated_at) VALUES ('acc-1', 'Home115', 'active_openapi', ?, ?)`, nowStr, nowStr)

	ossSrv := newMockOSSServer(t)
	cloud := newMockCloudProvider(ossSrv.URL())

	srcRoot := filepath.Join(tmp, "readonly_src")
	if err := os.MkdirAll(filepath.Join(srcRoot, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	// NAS 默认排除垃圾目录与临时文件。
	for _, junkDir := range []string{"@Recycle", "@eaDir", ".@__thumb"} {
		d := filepath.Join(srcRoot, junkDir)
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, "garbage.bin"), []byte("trash"), 0o644)
	}
	for _, junkFile := range []string{".DS_Store", "Thumbs.db", "._meta", "dl.tmp", "part.crdownload", "task.aria2", "q.!qB"} {
		_ = os.WriteFile(filepath.Join(srcRoot, junkFile), []byte("temp"), 0o644)
	}

	// 命名兼容异常文件：前导空格、尾随空格且撞名、控制字符。
	_ = os.WriteFile(filepath.Join(srcRoot, " leading.txt"), []byte("lead"), 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "collide.txt"), []byte("clean"), 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "collide.txt "), []byte("space-collide"), 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "ctrl\x07bad.txt"), []byte("ctrl"), 0o644)

	// 待传业务文件（覆盖不同尺寸验证严格大文件优先、>=1MiB 二次校验秒传、OSS 多分片上传）。
	dataBig1M := makeDeterministicBytes(1024*1024+4096, 1) // 1,052,672 B -> 1st (sign_check + rapid)
	dataOSS := makeDeterministicBytes(350*1024, 2)         // 358,400 B -> 2nd (OSS 3 parts @ 128KiB)
	dataMed := makeDeterministicBytes(10*1024, 3)          // 10,240 B -> 3rd (rapid)
	dataSmall := makeDeterministicBytes(300, 4)            // 300 B -> 4th (rapid)
	dataSame := makeDeterministicBytes(2048, 5)            // 同名同 SHA-1 -> 跳过
	dataConflictLocal := makeDeterministicBytes(4096, 6)   // 同名异 SHA-1 -> 冲突只记不覆盖
	dataConflictRemote := makeDeterministicBytes(4096, 7)

	_ = os.WriteFile(filepath.Join(srcRoot, "big_1m.mkv"), dataBig1M, 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "sub", "oss_350k.bin"), dataOSS, 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "med_10k.bin"), dataMed, 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "small_300b.txt"), dataSmall, 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "same.bin"), dataSame, 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "conflict.bin"), dataConflictLocal, 0o644)

	// 预置远端同名同 SHA-1 与同名异 SHA-1 文件。
	remoteConflictSHA := sha1HexUpper(dataConflictRemote)
	cloud.dirs["0"] = []provider.DirEntry{
		{FileID: "rem-same", ParentCID: "0", Name: "same.bin", IsDir: false, Size: int64(len(dataSame)), SHA1: sha1HexUpper(dataSame), PickCode: "pc-rem-same"},
		{FileID: "rem-conf", ParentCID: "0", Name: "conflict.bin", IsDir: false, Size: int64(len(dataConflictRemote)), SHA1: remoteConflictSHA, PickCode: "pc-rem-conf"},
	}

	// 配置 big_1m.mkv 要求二次范围校验，oss_350k.bin 走 OSS 分片上传。
	signStart, signEnd := int64(524288), int64(655359)
	cloud.signCheckFiles["big_1m.mkv"] = fmt.Sprintf("%d-%d", signStart, signEnd)
	cloud.expectedRange["big_1m.mkv"] = sha1HexUpper(dataBig1M[signStart : signEnd+1])
	cloud.ossFiles["oss_350k.bin"] = true

	// 将整个源目录树锁为 0555 只读目录 + 0444 只读文件（验证全程零写入！）。
	lockReadOnlyTree(t, srcRoot)

	var hashCalls atomic.Int32
	cpStore := transfer.NewSQLiteCheckpointStore(database)
	uploader := transfer.NewOSSUploader(
		transfer.WithCheckpointStore(cpStore),
		transfer.WithPartSizeOverride(128*transfer.KiB),
	)
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100, FileInterval: 0, FileJitter: 0})
	runtime := &simpleTestRuntime{provider: cloud, guard: guard}
	bus := events.NewMemoryBus()

	exec := NewExecutor(ExecutorConfig{
		DB:              database,
		Accounts:        runtime,
		Uploader:        uploader,
		CheckpointStore: cpStore,
		EventBus:        bus,
		HashFileFunc: func(ctx context.Context, filePath string) (transfer.FileHashResult, error) {
			hashCalls.Add(1)
			return transfer.HashFileSinglePass(ctx, filePath)
		},
	})
	sched := NewScheduler(SchedulerConfig{
		DB:              database,
		Executor:        exec,
		CheckpointStore: cpStore,
		EventBus:        bus,
	})

	zeroInt := 0
	jobView, err := sched.CreateJob(ctx, CreateJobInput{
		AccountID:      "acc-1",
		Name:           "ReadOnly Full Test",
		LocalRoot:      srcRoot,
		RemoteCID:      "0",
		Concurrency:    1,
		FileIntervalMS: &zeroInt,
		JitterMS:       &zeroInt,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// 执行同步 #1。
	run1, err := sched.RunJobSync(ctx, jobView.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunJobSync #1: %v", err)
	}
	if run1.Status != RunStatusCompleted {
		t.Fatalf("expected run1 completed, got status=%s err=%q", run1.Status, run1.ErrorMessage)
	}

	// 断言 1：命名预检拦截 3 个异常文件（前导空格、尾随空格撞名、控制字符）。
	if run1.NamingBlockedCount != 3 {
		t.Fatalf("expected 3 naming_blocked files, got %d", run1.NamingBlockedCount)
	}
	// 断言 2：同名异 SHA-1 记 1 个 conflict，远端原文件零覆盖、零删除。
	if run1.ConflictCount != 1 {
		t.Fatalf("expected 1 conflict, got %d", run1.ConflictCount)
	}
	// 断言 3：秒传命中 4 个（big_1m.mkv、med_10k.bin、small_300b.txt、collide.txt），OSS 上传 1 个（oss_350k.bin）。
	if run1.UploadedRapid != 4 || run1.UploadedOSS != 1 {
		t.Fatalf("expected uploaded_rapid=4 uploaded_oss=1, got rapid=%d oss=%d", run1.UploadedRapid, run1.UploadedOSS)
	}
	if run1.BytesUploaded != int64(len(dataOSS)) {
		t.Fatalf("expected bytes_uploaded=%d (rapid uploads 0 bytes), got %d", len(dataOSS), run1.BytesUploaded)
	}
	// 断言 4：>= 1 MiB 文件真实触发并完成了二次区间校验。
	if !cloud.signCheckSeen["big_1m.mkv"] {
		t.Fatal("expected big_1m.mkv to undergo secondary sign_check range verification")
	}
	// 断言 5：大文件优先严格出队顺序（size DESC）：big_1m.mkv (1MiB+) -> oss_350k.bin (350KiB) -> med_10k.bin (10KiB) -> small_300b.txt (300B) -> collide.txt (5B)。
	wantOrder := []string{"big_1m.mkv", "oss_350k.bin", "med_10k.bin", "small_300b.txt", "collide.txt"}
	if strings.Join(cloud.initOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("pending queue did not dequeue strictly largest-first:\ngot:  %v\nwant: %v", cloud.initOrder, wantOrder)
	}
	// 断言 6：同名同 SHA-1 与同名异 SHA-1 均未发起 UploadInit，远端 conflict.bin 仍为原始 SHA-1。
	for _, e := range cloud.dirs["0"] {
		if e.Name == "conflict.bin" && e.SHA1 != remoteConflictSHA {
			t.Fatalf("remote conflict.bin was modified! got sha1=%s want=%s", e.SHA1, remoteConflictSHA)
		}
	}
	// 断言 7：排除目录/临时文件零入库。
	var junkCount int
	_ = database.QueryRowContext(ctx, `SELECT COUNT(1) FROM local_file_index WHERE rel_path LIKE '%@Recycle%' OR rel_path LIKE '%.DS_Store%' OR rel_path LIKE '%.tmp'`).Scan(&junkCount)
	if junkCount != 0 {
		t.Fatalf("expected 0 excluded junk entries in local_file_index, got %d", junkCount)
	}
	// 断言 8：OSS 多分片确实上传了 3 片（128K + 128K + 94K）。
	if gotParts := ossSrv.UploadedParts(); len(gotParts) != 3 {
		t.Fatalf("expected 3 OSS multipart parts uploaded, got %v", gotParts)
	}

	// 执行同步 #2：已同步文件增量跳过，零哈希计算、零网络上传请求！
	hashCalls.Store(0)
	cloud.mu.Lock()
	cloud.initCalls = 0
	cloud.mu.Unlock()

	run2, err := sched.RunJobSync(ctx, jobView.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunJobSync #2: %v", err)
	}
	if run2.Status != RunStatusCompleted {
		t.Fatalf("expected run2 completed, got %+v", run2)
	}
	if got := hashCalls.Load(); got != 0 {
		t.Fatalf("expected 0 hash calls on incremental re-sync, got %d", got)
	}
	if cloud.initCalls != 0 {
		t.Fatalf("expected 0 UploadInit calls on incremental re-sync, got %d", cloud.initCalls)
	}
	if run2.SkippedFiles < 6 {
		t.Fatalf("expected already synced/conflict files to be skipped, got skipped=%d", run2.SkippedFiles)
	}
}

func TestE2E_RestartRecoveryAndMultipartCheckpointResume(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(tmp, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	_, _ = database.ExecContext(ctx, `INSERT INTO accounts (id, name, status, created_at, updated_at) VALUES ('acc-res', 'ResumeAcc', 'active_openapi', ?, ?)`, nowStr, nowStr)

	srcRoot := filepath.Join(tmp, "resume_src")
	_ = os.MkdirAll(srcRoot, 0o755)
	payload := makeDeterministicBytes(350*1024, 9) // 3 parts @ 128 KiB
	_ = os.WriteFile(filepath.Join(srcRoot, "movie_part.mkv"), payload, 0o644)

	ossSrv := newMockOSSServer(t)
	ossSrv.SetFailOnPart(3) // 第一次运行在第 3 片失败，保留前 2 片断点。

	cloud := newMockCloudProvider(ossSrv.URL())
	cloud.ossFiles["movie_part.mkv"] = true

	cpStore := transfer.NewSQLiteCheckpointStore(database)
	uploader := transfer.NewOSSUploader(
		transfer.WithCheckpointStore(cpStore),
		transfer.WithPartSizeOverride(128*transfer.KiB),
	)
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100, FileInterval: 0, FileJitter: 0})
	rt := &simpleTestRuntime{provider: cloud, guard: guard}

	exec1 := NewExecutor(ExecutorConfig{DB: database, Accounts: rt, Uploader: uploader, CheckpointStore: cpStore})
	sched1 := NewScheduler(SchedulerConfig{DB: database, Executor: exec1, CheckpointStore: cpStore})

	zeroInt := 0
	job, err := sched1.CreateJob(ctx, CreateJobInput{
		AccountID:      "acc-res",
		Name:           "ResumeJob",
		LocalRoot:      srcRoot,
		RemoteCID:      "0",
		FileIntervalMS: &zeroInt,
		JitterMS:       &zeroInt,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// Run #1：上传分片 1、2 后在第 3 片失败。
	run1, err := sched1.RunJobSync(ctx, job.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunJobSync #1: %v", err)
	}
	if run1.Status != RunStatusFailed {
		t.Fatalf("expected run1 failed on injected part 3 error, got %+v", run1)
	}
	if got := ossSrv.UploadedParts(); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("expected parts [1,2] uploaded before failure, got %v", got)
	}

	// 模拟进程异常崩溃：把遗留运行批次改回 running、把文件索引标为 uploading（检验重启自愈）。
	_, _ = database.ExecContext(ctx, `UPDATE sync_runs SET status = 'running', finished_at = NULL WHERE id = ?`, run1.ID)
	_, _ = database.ExecContext(ctx, `UPDATE local_file_index SET sync_state = 'uploading' WHERE job_id = ?`, job.ID)

	// 模拟服务重启：构建全新 Scheduler 并执行 Start（触发 RecoverInterruptedRuns）。
	exec2 := NewExecutor(ExecutorConfig{DB: database, Accounts: rt, Uploader: uploader, CheckpointStore: cpStore})
	sched2 := NewScheduler(SchedulerConfig{DB: database, Executor: exec2, CheckpointStore: cpStore})
	recSummary, err := sched2.Start(ctx)
	if err != nil {
		t.Fatalf("sched2.Start: %v", err)
	}
	defer sched2.Stop(context.Background())

	if recSummary.RecoveredRuns != 1 || recSummary.ResetUploading != 1 {
		t.Fatalf("expected RecoveredRuns=1 ResetUploading=1, got %+v", recSummary)
	}

	recoveredRun, err := sched2.GetRun(ctx, run1.ID)
	if err != nil || recoveredRun.Status != RunStatusInterrupted || recoveredRun.FinishedAt == nil {
		t.Fatalf("expected legacy run marked interrupted, got %+v err=%v", recoveredRun, err)
	}

	// 解除第 3 片故障，清空已记录分片列表，执行重启后的续传批次。
	ossSrv.SetFailOnPart(0)
	ossSrv.ResetRecordedParts()

	run2, err := sched2.RunJobSync(ctx, job.ID, TriggerRecovery)
	if err != nil {
		t.Fatalf("RunJobSync #2: %v", err)
	}
	if run2.Status != RunStatusCompleted || run2.UploadedOSS != 1 {
		t.Fatalf("expected resumed run completed with 1 OSS upload, got %+v", run2)
	}
	// 核心断言：仅上传未完成的第 3 片，绝不重复上传第 1、2 片！
	if got := ossSrv.UploadedParts(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("expected ONLY part 3 uploaded on resume, got %v", got)
	}
	// 断点完成后应已自动清理。
	var cpCount int
	_ = database.QueryRowContext(ctx, `SELECT COUNT(1) FROM upload_checkpoints`).Scan(&cpCount)
	if cpCount != 0 {
		t.Fatalf("expected upload_checkpoints cleaned after completion, got %d", cpCount)
	}
}

func TestE2E_RiskCircuitAndAuthExpiredPauseAndSendSignedRedactedAlerts(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(tmp, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(tmp, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	bus := events.NewMemoryBus()

	// 启动 Mock 飞书与通用 Webhook 服务，记录全部收到的告警并校验签名与脱敏。
	var (
		alertMu     sync.Mutex
		feishuCalls []map[string]any
		feishuRaw   []string
		webhookRaw  []string
	)
	const feishuSecret = "test-feishu-hmac-secret"
	feishuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		alertMu.Lock()
		feishuCalls = append(feishuCalls, m)
		feishuRaw = append(feishuRaw, string(b))
		alertMu.Unlock()
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok"}`))
	}))
	defer feishuSrv.Close()

	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		alertMu.Lock()
		webhookRaw = append(webhookRaw, string(b))
		alertMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	bgCtx, cancelBg := context.WithCancel(ctx)
	defer cancelBg()
	notifySvc.Start(bgCtx)

	if _, err := notifySvc.CreateChannel(ctx, notify.CreateChannelInput{
		Name: "Feishu Ops", ChannelType: notify.ChannelFeishu, WebhookURL: feishuSrv.URL + "/hook/feishu-token-secret", Secret: feishuSecret,
	}); err != nil {
		t.Fatalf("CreateChannel feishu: %v", err)
	}
	if _, err := notifySvc.CreateChannel(ctx, notify.CreateChannelInput{
		Name: "Webhook Ops", ChannelType: notify.ChannelWebhook, WebhookURL: whSrv.URL + "/alert",
	}); err != nil {
		t.Fatalf("CreateChannel webhook: %v", err)
	}

	cloud := newMockCloudProvider("http://127.0.0.1:1")
	var accMgr *accounts.Manager
	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 1000,
		Burst:             100,
		FileInterval:      0,
		FileJitter:        0,
		EventBus:          bus,
		OnStateChange: func(st risk.AccountState) {
			if accMgr != nil {
				accMgr.HandleRiskStateChange(st)
			}
		},
	})
	authStore := auth.NewStore(database, vault, tmp)
	accMgr = accounts.NewManager(accounts.ManagerConfig{
		DB:        database,
		Vault:     vault,
		AuthStore: authStore,
		RiskGuard: guard,
		EventBus:  bus,
		OpenAPIProviderFactory: func(accountID string) provider.CloudProvider {
			return cloud
		},
	})

	acc, err := accMgr.CreateAccount(ctx, accounts.CreateAccountInput{
		Name:        "RiskAcc",
		AppID:       "100889977",
		RoutingMode: provider.RoutingOpenAPIOnly,
	})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	// 写入加密 OpenAPI 凭据以便 RefreshRouter 装配 OpenAPI 通道。
	encPayload, _ := vault.EncryptJSON(auth.OpenAPITokenPayload{
		AccessToken: "at_secret_999", RefreshToken: "rt_secret_999", ExpiresAt: time.Now().UTC().Add(time.Hour), TTLSeconds: 3600,
	})
	_, _ = database.ExecContext(ctx, `
		INSERT INTO auth_credentials (id, account_id, auth_type, encrypted_payload, token_version, refresh_status, created_at, updated_at)
		VALUES ('cred-1', ?, 'openapi', ?, 1, 'idle', ?, ?)`,
		acc.ID, encPayload, time.Now().UTC().Format(utcTimestampLayout), time.Now().UTC().Format(utcTimestampLayout))
	_, _ = accMgr.RefreshRouter(ctx, acc.ID)

	srcDir := filepath.Join(tmp, "alert_src")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.WriteFile(filepath.Join(srcDir, "a.bin"), []byte("payload-a"), 0o644)

	exec := NewExecutor(ExecutorConfig{DB: database, Accounts: accMgr, EventBus: bus})
	sched := NewScheduler(SchedulerConfig{DB: database, Executor: exec, EventBus: bus})
	zeroInt := 0
	job, err := sched.CreateJob(ctx, CreateJobInput{
		AccountID: acc.ID, Name: "AlertJob", LocalRoot: srcDir, RemoteCID: "0",
		FileIntervalMS: &zeroInt, JitterMS: &zeroInt,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// 场景 1：上游返回 HTTP 429 限流 -> 触发全局风控熔断 + 暂停同步批次 + 发送脱敏且飞书加签校验通过的告警。
	cloud.injectedErr = &provider.APIError{
		Sentinel:   provider.ErrRateLimited,
		Channel:    provider.ChannelOpenAPI,
		Operation:  "listDir",
		HTTPStatus: http.StatusTooManyRequests,
		Message:    "http 429 rate limited Bearer at_secret_999",
	}
	runRisk, err := sched.RunJobSync(ctx, job.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunJobSync risk: %v", err)
	}
	if runRisk.Status != RunStatusPausedRisk {
		t.Fatalf("expected run status=paused_risk, got %+v", runRisk)
	}

	waitForAlerts(t, &alertMu, func() int { return len(feishuCalls) }, 1)
	waitForAlerts(t, &alertMu, func() int { return len(webhookRaw) }, 1)

	// 人工解除熔断恢复。
	resumedView, err := accMgr.ResumeRisk(ctx, acc.ID)
	if err != nil || resumedView.Risk.Paused {
		t.Fatalf("expected risk circuit resumed, got %+v err=%v", resumedView, err)
	}

	// 场景 2：上游返回认证过期 -> 暂停同步批次 + 账号转 auth_expired + 发送脱敏认证过期告警。
	cloud.injectedErr = &provider.APIError{
		Sentinel:   provider.ErrAuthExpired,
		Channel:    provider.ChannelOpenAPI,
		Operation:  "listDir",
		HTTPStatus: http.StatusUnauthorized,
		Message:    "token expired app_id=100889977",
	}
	runAuth, err := sched.RunJobSync(ctx, job.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunJobSync auth: %v", err)
	}
	if runAuth.Status != RunStatusPaused {
		t.Fatalf("expected run status=paused on auth expired, got %+v", runAuth)
	}
	accAfter, _ := accMgr.GetAccount(ctx, acc.ID)
	if accAfter.Status != provider.StatusAuthExpired {
		t.Fatalf("expected account status=auth_expired, got %s", accAfter.Status)
	}

	waitForAlerts(t, &alertMu, func() int { return len(feishuCalls) }, 2)
	waitForAlerts(t, &alertMu, func() int { return len(webhookRaw) }, 2)

	// 校验两条飞书告警均具备合法 HMAC-SHA256 签名，且零敏感数据泄露。
	alertMu.Lock()
	defer alertMu.Unlock()
	for i, msg := range feishuCalls {
		tsStr, _ := msg["timestamp"].(string)
		signStr, _ := msg["sign"].(string)
		tsVal, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil {
			t.Fatalf("feishu alert #%d invalid timestamp %q", i, tsStr)
		}
		if want := notify.GenerateFeishuSign(feishuSecret, tsVal); signStr != want {
			t.Fatalf("feishu alert #%d sign mismatch: got %q want %q", i, signStr, want)
		}
		raw := feishuRaw[i]
		for _, secretLit := range []string{"at_secret_999", "rt_secret_999", "100889977", srcDir, feishuSecret} {
			if strings.Contains(raw, secretLit) {
				t.Fatalf("feishu alert #%d leaked sensitive literal %q in body: %s", i, secretLit, raw)
			}
		}
	}
}

func TestE2E_STSRefreshHotRateLimitAndPauseCancel(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(tmp, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	_, _ = database.ExecContext(ctx, `INSERT INTO accounts (id, name, status, created_at, updated_at) VALUES ('acc-sts', 'STSAcc', 'active_openapi', ?, ?)`, nowStr, nowStr)

	srcRoot := filepath.Join(tmp, "sts_src")
	_ = os.MkdirAll(srcRoot, 0o755)
	_ = os.WriteFile(filepath.Join(srcRoot, "near_exp.bin"), makeDeterministicBytes(260*1024, 11), 0o644)

	ossSrv := newMockOSSServer(t)
	cloud := newMockCloudProvider(ossSrv.URL())
	cloud.ossFiles["near_exp.bin"] = true

	// 包装 UploadInit 返回一个临近过期的 STS，验证 T4 正确桥接 T2 UploadResumeToken 至 T3 STSRefresher。
	stsCloud := &expiringSTSProvider{mockCloudProvider: cloud}
	cpStore := transfer.NewSQLiteCheckpointStore(database)
	uploader := transfer.NewOSSUploader(
		transfer.WithCheckpointStore(cpStore),
		transfer.WithPartSizeOverride(128*transfer.KiB),
	)
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100, FileInterval: 0, FileJitter: 0})
	rt := &simpleTestRuntime{provider: stsCloud, guard: guard}

	exec := NewExecutor(ExecutorConfig{DB: database, Accounts: rt, Uploader: uploader, CheckpointStore: cpStore})
	sched := NewScheduler(SchedulerConfig{DB: database, Executor: exec, CheckpointStore: cpStore})

	// 校验非法 Cron 表达式会被拒绝。
	if _, err := sched.CreateJob(ctx, CreateJobInput{
		AccountID: "acc-sts", Name: "BadCron", LocalRoot: srcRoot, ScheduleCron: "not-a-cron",
	}); err == nil {
		t.Fatal("expected error for invalid schedule_cron")
	}

	zeroInt := 0
	job, err := sched.CreateJob(ctx, CreateJobInput{
		AccountID: "acc-sts", Name: "STSJob", LocalRoot: srcRoot, RemoteCID: "0",
		ScheduleCron: "*/30 * * * *", RateLimitKBps: 512, FileIntervalMS: &zeroInt, JitterMS: &zeroInt,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// 验证热更新上行限速立即反映到共享 RateLimiter。
	newRate := 2048
	if _, err := sched.UpdateJob(ctx, job.ID, UpdateJobInput{RateLimitKBps: &newRate}); err != nil {
		t.Fatalf("UpdateJob hot rate limit: %v", err)
	}
	if got := sched.ensureRateLimiter(job.ID, 0).LimitKBps(); got != 2048 {
		t.Fatalf("expected hot-updated rate limit 2048 KB/s, got %d", got)
	}

	// 运行同步并断言 UploadResumeToken 被成功调用完成 STS 换签。
	run, err := sched.RunJobSync(ctx, job.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunJobSync: %v", err)
	}
	if run.Status != RunStatusCompleted || run.UploadedOSS != 1 {
		t.Fatalf("expected completed OSS upload with STS refresh, got %+v", run)
	}
	if cloud.resumeCallCount < 1 {
		t.Fatalf("expected UploadResumeToken called via STSRefresher bridge, got %d", cloud.resumeCallCount)
	}

	// 测试 PauseJob：注入阻塞型文件间隔，触发后暂停并确认批次落库为 paused。
	_ = os.WriteFile(filepath.Join(srcRoot, "slow_1.bin"), []byte("1111"), 0o644)
	_ = os.WriteFile(filepath.Join(srcRoot, "slow_2.bin"), []byte("2222"), 0o644)
	longInterval := 30000
	if _, err := sched.UpdateJob(ctx, job.ID, UpdateJobInput{FileIntervalMS: &longInterval}); err != nil {
		t.Fatalf("UpdateJob interval: %v", err)
	}
	runP, err := sched.TriggerJob(ctx, job.ID, TriggerManual)
	if err != nil {
		t.Fatalf("TriggerJob pause test: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := sched.PauseJob(job.ID); err != nil {
		t.Fatalf("PauseJob: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := sched.GetRun(ctx, runP.ID)
		if cur != nil && cur.Status == RunStatusPaused {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	cur, _ := sched.GetRun(ctx, runP.ID)
	t.Fatalf("expected run status=paused after PauseJob, got %+v", cur)
}

type expiringSTSProvider struct {
	*mockCloudProvider
}

func (p *expiringSTSProvider) UploadInit(ctx context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	res, err := p.mockCloudProvider.UploadInit(ctx, req)
	if err == nil && res != nil && res.OSS != nil {
		// 设为 30 秒后过期（小于 OSSUploader 默认 2 分钟提前续签窗口），触发主动换签。
		res.OSS.STSExpiration = time.Now().UTC().Add(30 * time.Second)
	}
	return res, err
}

func TestE2E_CookieOnlyAuthExpiredAttributionAndAlert(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(tmp, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(tmp, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	bus := events.NewMemoryBus()
	var (
		mu          sync.Mutex
		gotPayloads []map[string]any
	)
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		gotPayloads = append(gotPayloads, m)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	bgCtx, cancelBg := context.WithCancel(ctx)
	defer cancelBg()
	notifySvc.Start(bgCtx)
	if _, err := notifySvc.CreateChannel(ctx, notify.CreateChannelInput{
		Name: "CookieAlertHook", ChannelType: notify.ChannelWebhook, WebhookURL: whSrv.URL + "/hook",
	}); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	// 订阅进程内总线验证发出的事件名为 auth.cookie_expired。
	evCh, unsub := bus.Subscribe(bgCtx, 32)
	defer unsub()

	ckCloud := newMockCloudProvider("http://127.0.0.1:1")
	ckCloud.channel = provider.ChannelCookie
	ckCloud.injectedErr = &provider.APIError{
		Sentinel:   provider.ErrAuthExpired,
		Channel:    provider.ChannelCookie,
		Operation:  "listDir",
		HTTPStatus: http.StatusUnauthorized,
		Message:    "cookie session expired",
	}

	authStore := auth.NewStore(database, vault, tmp)
	ckMgr := auth.NewCookieManager(auth.CookieManagerConfig{Store: authStore, EventBus: bus})
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100, FileInterval: 0, FileJitter: 0, EventBus: bus})
	accMgr := accounts.NewManager(accounts.ManagerConfig{
		DB:            database,
		Vault:         vault,
		AuthStore:     authStore,
		CookieManager: ckMgr,
		RiskGuard:     guard,
		EventBus:      bus,
		CookieProviderFactory: func(accountID string) provider.CloudProvider {
			return ckCloud
		},
	})

	acc, err := accMgr.CreateAccount(ctx, accounts.CreateAccountInput{
		Name:        "CookieOnlyAcc",
		RoutingMode: provider.RoutingCookieOnly,
	})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if _, _, err := accMgr.ImportCookie(ctx, acc.ID, "UID=2001_A1_1; CID=cid_ck_only; SEID=seid_ck_only", auth.ChannelAlipayMini); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	srcDir := filepath.Join(tmp, "ck_src")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.WriteFile(filepath.Join(srcDir, "doc.bin"), []byte("hello"), 0o644)

	exec := NewExecutor(ExecutorConfig{DB: database, Accounts: accMgr, EventBus: bus})
	sched := NewScheduler(SchedulerConfig{DB: database, Executor: exec, EventBus: bus})
	zeroInt := 0
	job, err := sched.CreateJob(ctx, CreateJobInput{
		AccountID: acc.ID, Name: "CookieJob", LocalRoot: srcDir, RemoteCID: "0",
		FileIntervalMS: &zeroInt, JitterMS: &zeroInt,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	run, err := sched.RunJobSync(ctx, job.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunJobSync: %v", err)
	}
	if run.Status != RunStatusPaused {
		t.Fatalf("expected paused run on cookie auth expiration, got %+v", run)
	}

	// 断言 1：auth_credentials 中 auth_type='cookie' 被正确标为 expired。
	var cookieRefreshStatus string
	if err := database.QueryRowContext(ctx, `SELECT refresh_status FROM auth_credentials WHERE account_id = ? AND auth_type = 'cookie'`, acc.ID).Scan(&cookieRefreshStatus); err != nil {
		t.Fatalf("query cookie credential: %v", err)
	}
	if cookieRefreshStatus != auth.RefreshStatusExpired {
		t.Fatalf("expected cookie credential refresh_status=expired, got %q", cookieRefreshStatus)
	}

	// 断言 2：事件总线收到 auth.cookie_expired，而非 auth.expired。
	gotCookieEv := false
	deadline := time.After(2 * time.Second)
	for !gotCookieEv {
		select {
		case ev := <-evCh:
			if ev.Type == auth.EventAuthExpired {
				t.Fatalf("expected auth.cookie_expired, but received OpenAPI auth.expired: %+v", ev)
			}
			if ev.Type == auth.EventCookieExpired {
				gotCookieEv = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for auth.cookie_expired event")
		}
	}

	// 断言 3：Webhook 收到 auth_type="cookie" 且标题明确指向独立端 Cookie。
	waitForAlerts(t, &mu, func() int { return len(gotPayloads) }, 1)
	mu.Lock()
	defer mu.Unlock()
	p := gotPayloads[0]
	title, _ := p["title"].(string)
	details, _ := p["details"].(map[string]any)
	if details["auth_type"] != auth.AuthTypeCookie || !strings.Contains(title, "Cookie") {
		t.Fatalf("expected cookie alert attribution, got title=%q details=%+v", title, details)
	}
}

type invalidNameProvider struct {
	*mockCloudProvider
	badNames map[string]bool
}

func (p *invalidNameProvider) UploadInit(ctx context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	p.mu.Lock()
	isBad := p.badNames[req.FileName]
	if isBad {
		p.initCalls++
	}
	p.mu.Unlock()
	if isBad {
		return nil, &provider.APIError{
			Sentinel:  provider.ErrInvalidName,
			Channel:   p.channel,
			Operation: "uploadInit",
			Code:      20022,
			Message:   "invalid filename rejected by upstream",
		}
	}
	return p.mockCloudProvider.UploadInit(ctx, req)
}

func TestE2E_NamingBlockedNoRetryLoopAndNoDuplicateAlerts(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(tmp, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(tmp, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}
	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	_, _ = database.ExecContext(ctx, `INSERT INTO accounts (id, name, status, created_at, updated_at) VALUES ('acc-nb', 'NamingAcc', 'active_openapi', ?, ?)`, nowStr, nowStr)

	bus := events.NewMemoryBus()
	var (
		alertMu     sync.Mutex
		alertBodies []string
	)
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		alertMu.Lock()
		alertBodies = append(alertBodies, string(b))
		alertMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	notifySvc := notify.NewService(notify.ServiceConfig{DB: database, Vault: vault, EventBus: bus})
	bgCtx, cancelBg := context.WithCancel(ctx)
	defer cancelBg()
	notifySvc.Start(bgCtx)
	if _, err := notifySvc.CreateChannel(ctx, notify.CreateChannelInput{
		Name: "NamingHook", ChannelType: notify.ChannelWebhook, WebhookURL: whSrv.URL + "/hook",
	}); err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	srcDir := filepath.Join(tmp, "naming_loop_src")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.WriteFile(filepath.Join(srcDir, " lead_space.txt"), []byte("local-bad"), 0o644)
	_ = os.WriteFile(filepath.Join(srcDir, "upstream_bad.bin"), []byte("upstream-bad"), 0o644)

	baseCloud := newMockCloudProvider("http://127.0.0.1:1")
	cloud := &invalidNameProvider{
		mockCloudProvider: baseCloud,
		badNames:          map[string]bool{"upstream_bad.bin": true},
	}
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100, FileInterval: 0, FileJitter: 0})
	rt := &simpleTestRuntime{provider: cloud, guard: guard}

	exec := NewExecutor(ExecutorConfig{DB: database, Accounts: rt, EventBus: bus})
	sched := NewScheduler(SchedulerConfig{DB: database, Executor: exec, EventBus: bus})
	zeroInt := 0
	job, err := sched.CreateJob(ctx, CreateJobInput{
		AccountID: "acc-nb", Name: "NamingLoopJob", LocalRoot: srcDir, RemoteCID: "0",
		FileIntervalMS: &zeroInt, JitterMS: &zeroInt,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// 第 1 轮：本地拦截 1 个、上游 ErrInvalidName 拦截 1 个，共产生 2 项命名异常并发送 1 次摘要告警。
	run1, err := sched.RunJobSync(ctx, job.ID, TriggerManual)
	if err != nil {
		t.Fatalf("RunJobSync #1: %v", err)
	}
	if run1.Status != RunStatusCompleted || run1.NamingBlockedCount != 2 {
		t.Fatalf("expected run1 completed with naming_blocked_count=2, got %+v", run1)
	}
	if baseCloud.initCalls != 1 {
		t.Fatalf("expected exactly 1 UploadInit call on run1 for upstream_bad.bin, got %d", baseCloud.initCalls)
	}
	waitForAlerts(t, &alertMu, func() int { return len(alertBodies) }, 1)

	// 第 2 轮（本地无任何改动）：两文件均保持 naming_blocked，零上游重试，且绝不重复发送告警！
	baseCloud.mu.Lock()
	baseCloud.initCalls = 0
	baseCloud.mu.Unlock()

	run2, err := sched.RunJobSync(ctx, job.ID, TriggerCron)
	if err != nil {
		t.Fatalf("RunJobSync #2: %v", err)
	}
	if run2.Status != RunStatusCompleted || run2.NamingBlockedCount != 0 {
		t.Fatalf("expected run2 completed with 0 new naming_blocked, got %+v", run2)
	}
	if baseCloud.initCalls != 0 {
		t.Fatalf("expected 0 UploadInit retries on run2 for unchanged upstream naming_blocked file, got %d", baseCloud.initCalls)
	}

	// 短暂等待确认没有额外重复告警发出。
	time.Sleep(150 * time.Millisecond)
	alertMu.Lock()
	gotAlerts := len(alertBodies)
	alertMu.Unlock()
	if gotAlerts != 1 {
		t.Fatalf("expected no duplicate conflict/naming alerts on unchanged re-run, got %d alerts", gotAlerts)
	}

	// 确认 DB 中两条记录仍为 naming_blocked，未丢失状态。
	var blockedCnt int
	_ = database.QueryRowContext(ctx, `SELECT COUNT(1) FROM local_file_index WHERE job_id = ? AND sync_state = 'naming_blocked'`, job.ID).Scan(&blockedCnt)
	if blockedCnt != 2 {
		t.Fatalf("expected 2 persistent naming_blocked rows in DB, got %d", blockedCnt)
	}
}

func waitForAlerts(t *testing.T, mu *sync.Mutex, countFn func() int, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := countFn()
		mu.Unlock()
		if n >= want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	got := countFn()
	mu.Unlock()
	t.Fatalf("timed out waiting for %d alerts, got %d", want, got)
}

func lockReadOnlyTree(t *testing.T, root string) {
	t.Helper()
	var dirs []string
	var files []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		} else {
			files = append(files, p)
		}
		return nil
	})
	for _, f := range files {
		if err := os.Chmod(f, 0o444); err != nil {
			t.Fatalf("chmod file 0444 %s: %v", f, err)
		}
	}
	// 自底向上设目录为 0555。
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], 0o555); err != nil {
			t.Fatalf("chmod dir 0555 %s: %v", dirs[i], err)
		}
	}
	t.Cleanup(func() {
		for _, d := range dirs {
			_ = os.Chmod(d, 0o755)
		}
		for _, f := range files {
			_ = os.Chmod(f, 0o644)
		}
	})
}
