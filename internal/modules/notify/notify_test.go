package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/risk"
)

func setupNotifyTest(t *testing.T) (*db.DB, *crypto.Vault, *events.MemoryBus, *Service) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(dir, "115deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("LoadOrGenerateMasterKey: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	bus := events.NewMemoryBus()
	fixedNow := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)

	svc := NewService(ServiceConfig{
		DB:       database,
		Vault:    vault,
		EventBus: bus,
		Clock:    func() time.Time { return fixedNow },
	})
	return database, vault, bus, svc
}

func TestFeishuSigningRedactionAndEncryptedStorage(t *testing.T) {
	database, _, bus, svc := setupNotifyTest(t)
	ctx := context.Background()

	var (
		mu       sync.Mutex
		received []map[string]any
		rawBody  string
	)
	secret := "feishu-sign-secret-xyz"
	feishuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(b, &payload)
		mu.Lock()
		received = append(received, payload)
		rawBody = string(b)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer feishuSrv.Close()

	// 创建飞书渠道并确认数据库中配置以密文落盘。
	ch, err := svc.CreateChannel(ctx, CreateChannelInput{
		Name:        "Ops Feishu",
		ChannelType: ChannelFeishu,
		WebhookURL:  feishuSrv.URL + "/open-apis/bot/v2/hook/secret-hook-token-9988",
		Secret:      secret,
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	if !ch.HasSecret || strings.Contains(ch.WebhookURLMasked, "secret-hook-token") {
		t.Fatalf("expected masked webhook URL and HasSecret=true, got %+v", ch)
	}

	var storedCipher string
	if err := database.QueryRowContext(ctx, `SELECT encrypted_config FROM notification_channels WHERE id = ?`, ch.ID).Scan(&storedCipher); err != nil {
		t.Fatalf("query encrypted_config: %v", err)
	}
	if !strings.HasPrefix(storedCipher, crypto.CiphertextPrefix) || strings.Contains(storedCipher, secret) || strings.Contains(storedCipher, "secret-hook-token") {
		t.Fatalf("expected AES-256-GCM ciphertext in DB, got %q", storedCipher)
	}

	// 启动事件总线监听，模拟含敏感字样的认证过期事件，断言脱敏与飞书加签正确。
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	svc.Start(subCtx)

	bus.Publish(events.Event{
		Type: auth.EventAuthExpired,
		Payload: auth.AlertPayload{
			AccountID: "acc-1",
			AuthType:  auth.AuthTypeOpenAPI,
			Reason:    "failed with Bearer at_super_secret_123 app_id=100999888 path=/sources/private/a.mkv UID=100_A1_1; CID=cid_secret_val; SEID=seid_secret_val",
		},
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(received)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("expected 1 feishu notification, got %d", len(received))
	}

	got := received[0]
	tsStr, _ := got["timestamp"].(string)
	signStr, _ := got["sign"].(string)
	tsVal, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		t.Fatalf("invalid feishu timestamp %q: %v", tsStr, err)
	}
	expectedSign := GenerateFeishuSign(secret, tsVal)
	if signStr != expectedSign {
		t.Fatalf("feishu HMAC-SHA256 signature mismatch: got %q, want %q", signStr, expectedSign)
	}

	for _, leaked := range []string{"at_super_secret_123", "100999888", "/sources/private/a.mkv", "100_A1_1", "cid_secret_val", "seid_secret_val", secret} {
		if strings.Contains(rawBody, leaked) {
			t.Fatalf("sensitive literal %q leaked into feishu payload: %s", leaked, rawBody)
		}
	}
}

func TestGenericWebhookCustomHeadersAndRiskEvent(t *testing.T) {
	_, _, bus, svc := setupNotifyTest(t)
	ctx := context.Background()

	var (
		mu         sync.Mutex
		gotHeader  string
		gotSig     string
		gotPayload map[string]any
	)
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		gotHeader = r.Header.Get("X-Custom-Token")
		gotSig = r.Header.Get("X-115Deck-Signature")
		gotPayload = m
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	_, err := svc.CreateChannel(ctx, CreateChannelInput{
		Name:          "Generic Alert",
		ChannelType:   ChannelWebhook,
		WebhookURL:    whSrv.URL + "/hook",
		Secret:        "wh-secret",
		CustomHeaders: map[string]string{"X-Custom-Token": "my-header-val"},
		Events:        []string{EventRiskCircuit},
	})
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	svc.Start(subCtx)

	until := time.Date(2026, 12, 17, 8, 5, 0, 0, time.UTC)
	bus.Publish(events.Event{
		Type: risk.EventCircuitOpened,
		Payload: risk.AccountState{
			AccountID:   "acc-risk",
			Paused:      true,
			PausedUntil: &until,
			TripCount:   2,
			Trigger:     risk.TriggerRateLimit,
			Reason:      "http 429 rate limited",
		},
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := gotPayload != nil
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPayload == nil {
		t.Fatal("timed out waiting for generic webhook alert")
	}
	if gotHeader != "my-header-val" {
		t.Fatalf("expected custom header my-header-val, got %q", gotHeader)
	}
	if !strings.HasPrefix(gotSig, "sha256=") {
		t.Fatalf("expected sha256 webhook signature header, got %q", gotSig)
	}
	if gotPayload["event_type"] != EventRiskCircuit {
		t.Fatalf("unexpected event_type: %+v", gotPayload)
	}
}

func TestInsightsPatrolEventsRedactedForFeishuAndWebhook(t *testing.T) {
	_, _, bus, svc := setupNotifyTest(t)
	ctx := context.Background()

	// 1. 验证 NormalizeEvents 放行 insights_patrol 且去重、拒绝非法事件。
	norm, err := NormalizeEvents([]string{" insights_patrol ", EventInsightsPatrol, EventSyncFailed})
	if err != nil {
		t.Fatalf("NormalizeEvents failed: %v", err)
	}
	if len(norm) != 2 || norm[0] != EventInsightsPatrol || norm[1] != EventSyncFailed {
		t.Fatalf("unexpected normalized events: %+v", norm)
	}
	if _, err := NormalizeEvents([]string{"unknown_event"}); err == nil {
		t.Fatalf("expected error for unknown event type")
	}

	var (
		mu             sync.Mutex
		feishuBodies   []string
		webhookBodies  []string
		webhookStructs []map[string]any
	)

	feishuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		feishuBodies = append(feishuBodies, string(b))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer feishuSrv.Close()

	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		webhookBodies = append(webhookBodies, string(b))
		webhookStructs = append(webhookStructs, m)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	feishuSecret := "feishu-patrol-secret-abc"
	webhookSecret := "webhook-patrol-secret-xyz"

	if _, err := svc.CreateChannel(ctx, CreateChannelInput{
		Name:        "Feishu Patrol",
		ChannelType: ChannelFeishu,
		WebhookURL:  feishuSrv.URL + "/open-apis/bot/v2/hook/patrol-hook-1",
		Secret:      feishuSecret,
		Events:      []string{EventInsightsPatrol},
	}); err != nil {
		t.Fatalf("CreateChannel feishu: %v", err)
	}
	if _, err := svc.CreateChannel(ctx, CreateChannelInput{
		Name:        "Webhook Patrol",
		ChannelType: ChannelWebhook,
		WebhookURL:  whSrv.URL + "/patrol-hook",
		Secret:      webhookSecret,
		Events:      []string{EventInsightsPatrol},
	}); err != nil {
		t.Fatalf("CreateChannel webhook: %v", err)
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	svc.Start(subCtx)

	// 2. 发布盘库巡检完成事件（附带模拟误入的敏感宿主机路径、隐私文件名与凭据，验证白名单过滤与脱敏）。
	bus.Publish(events.Event{
		Type: BusEventInsightsPatrolCompleted,
		Payload: map[string]any{
			"schedule_id":        "patrol-weekly",
			"schedule_name":      "每周全盘盘库巡检",
			"run_id":             "prun-100",
			"account_id":         "acc-patrol-1",
			"status":             "completed",
			"total_files":        int64(12500),
			"reclaimable_bytes":  int64(2 * 1024 * 1024 * 1024), // 2.00 GiB
			"duplicate_groups":   int64(18),
			"local_only_count":   int64(42),
			"conflict_count":     int64(3),
			"naming_issue_count": int64(7),
			"local_root":         "/sources/private-nas/family-vault",
			"file_name":          "private-family-tax-2026.pdf",
			"rel_path":           "finance/private-family-tax-2026.pdf",
			"cookie":             "UID=900_A1_1; CID=cid_patrol_leak; SEID=seid_patrol_leak",
		},
	})

	// 3. 发布盘库巡检失败事件（在 error_message 中混入宿主机路径、隐私文件名、Bearer Token 与 AppID）。
	bus.Publish(events.Event{
		Type: BusEventInsightsPatrolFailed,
		Payload: map[string]any{
			"schedule_id":        "patrol-weekly",
			"schedule_name":      "每周全盘盘库巡检",
			"run_id":             "prun-101",
			"account_id":         "acc-patrol-1",
			"status":             "failed",
			"total_files":        int64(400),
			"reclaimable_bytes":  int64(512 * 1024 * 1024),
			"duplicate_groups":   int64(2),
			"local_only_count":   int64(5),
			"conflict_count":     int64(0),
			"naming_issue_count": int64(1),
			"local_root":         "/sources/private-nas/family-vault",
			"file_name":          "secret-passport-scan.jpg",
			"error_message":      "scan error at /sources/private-nas/family-vault/secret-passport-scan.jpg with Bearer tok_patrol_secret_999 app_id=555666777 UID=900_A1_1; CID=cid_patrol_leak; SEID=seid_patrol_leak",
		},
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(feishuBodies) >= 2 && len(webhookBodies) >= 2
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(feishuBodies) != 2 || len(webhookBodies) != 2 {
		t.Fatalf("expected 2 feishu and 2 webhook notifications, got feishu=%d webhook=%d", len(feishuBodies), len(webhookBodies))
	}

	// 校验两渠道均收到完整脱敏统计指标。
	for idx, body := range feishuBodies {
		for _, want := range []string{"每周全盘盘库巡检", "acc-patrol-1", "duplicate_groups", "reclaimable_bytes", "reclaimable_human", "local_only_count", "conflict_count", "naming_issue_count"} {
			if !strings.Contains(body, want) {
				t.Fatalf("feishu payload[%d] missing expected metric %q: %s", idx, want, body)
			}
		}
	}
	if !strings.Contains(feishuBodies[0], "2.00 GiB") || !strings.Contains(feishuBodies[0], "12500") {
		t.Fatalf("feishu completed payload missing formatted reclaimable capacity or total_files: %s", feishuBodies[0])
	}

	for idx, m := range webhookStructs {
		if m["event_type"] != EventInsightsPatrol || m["account_id"] != "acc-patrol-1" {
			t.Fatalf("webhook payload[%d] unexpected metadata: %+v", idx, m)
		}
		details, _ := m["details"].(map[string]any)
		if details["schedule_name"] != "每周全盘盘库巡检" || details["reclaimable_human"] == "" {
			t.Fatalf("webhook payload[%d] missing expected summary details: %+v", idx, details)
		}
	}
	if webhookStructs[0]["severity"] != "warning" {
		t.Fatalf("expected completed patrol with conflicts/naming issues to have warning severity, got %v", webhookStructs[0]["severity"])
	}
	if webhookStructs[1]["severity"] != "error" {
		t.Fatalf("expected failed patrol to have error severity, got %v", webhookStructs[1]["severity"])
	}

	// 严格断言：飞书与通用 Webhook 均绝不泄露任何宿主机路径、隐私文件名、Token、Cookie、AppID 或加签 Secret！
	forbidden := []string{
		"/sources/private-nas/family-vault",
		"private-family-tax-2026.pdf",
		"secret-passport-scan.jpg",
		"tok_patrol_secret_999",
		"555666777",
		"900_A1_1",
		"cid_patrol_leak",
		"seid_patrol_leak",
		feishuSecret,
		webhookSecret,
	}
	allBodies := append(append([]string{}, feishuBodies...), webhookBodies...)
	for i, body := range allBodies {
		for _, leaked := range forbidden {
			if strings.Contains(body, leaked) {
				t.Fatalf("sensitive literal %q leaked into notification body[%d]: %s", leaked, i, body)
			}
		}
	}

	// 4. 验证强类型 InsightsPatrolEventPayload 且无冲突/命名异常时 severity 为 info。
	alert, ok := svc.eventToAlert(events.Event{
		Type: BusEventInsightsPatrolCompleted,
		Payload: InsightsPatrolEventPayload{
			ScheduleID:       "patrol-clean",
			ScheduleName:     "每日盘库巡检",
			RunID:            "prun-200",
			AccountID:        "acc-clean",
			TotalFiles:       320,
			ReclaimableBytes: 0,
			DuplicateGroups:  0,
			LocalOnlyCount:   0,
			ConflictCount:    0,
			NamingIssueCount: 0,
		},
	})
	if !ok || alert.EventType != EventInsightsPatrol || alert.Severity != "info" || alert.AccountID != "acc-clean" {
		t.Fatalf("unexpected typed patrol alert: ok=%v alert=%+v", ok, alert)
	}
}

func TestDownloadAndOfflineTaskEventsRedactedForFeishuAndWebhook(t *testing.T) {
	_, _, bus, svc := setupNotifyTest(t)
	ctx := context.Background()

	// 1. 验证 NormalizeEvents 放行 download_task 与 offline_task 并去重。
	norm, err := NormalizeEvents([]string{" download_task ", EventOfflineTask, EventDownloadTask})
	if err != nil {
		t.Fatalf("NormalizeEvents failed: %v", err)
	}
	if len(norm) != 2 || norm[0] != EventDownloadTask || norm[1] != EventOfflineTask {
		t.Fatalf("unexpected normalized events: %+v", norm)
	}

	var (
		mu             sync.Mutex
		feishuBodies   []string
		webhookBodies  []string
		webhookStructs []map[string]any
	)
	feishuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		feishuBodies = append(feishuBodies, string(b))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
	}))
	defer feishuSrv.Close()

	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		webhookBodies = append(webhookBodies, string(b))
		webhookStructs = append(webhookStructs, m)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	feishuSecret := "feishu-v03-secret-111"
	webhookSecret := "webhook-v03-secret-222"

	if _, err := svc.CreateChannel(ctx, CreateChannelInput{
		Name:        "Feishu Tasks",
		ChannelType: ChannelFeishu,
		WebhookURL:  feishuSrv.URL + "/open-apis/bot/v2/hook/v03-hook",
		Secret:      feishuSecret,
		Events:      []string{EventDownloadTask, EventOfflineTask},
	}); err != nil {
		t.Fatalf("CreateChannel feishu: %v", err)
	}
	if _, err := svc.CreateChannel(ctx, CreateChannelInput{
		Name:        "Webhook Tasks",
		ChannelType: ChannelWebhook,
		WebhookURL:  whSrv.URL + "/tasks-hook",
		Secret:      webhookSecret,
		Events:      []string{EventDownloadTask, EventOfflineTask},
	}); err != nil {
		t.Fatalf("CreateChannel webhook: %v", err)
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	svc.Start(subCtx)

	// 2. 发布下载完成（含冲突）与下载失败（混入宿主机路径、隐私文件名、签名直链、Cookie、API Key）事件。
	bus.Publish(events.Event{
		Type: BusEventDownloadTaskCompleted,
		Payload: map[string]any{
			"task_id":          "dl-100",
			"task_name":        "云端独有补全批次",
			"account_id":       "acc-v03-1",
			"status":           "completed_with_issues",
			"total_files":      int64(10),
			"completed_files":  int64(8),
			"skipped_files":    int64(1),
			"conflict_files":   int64(1),
			"failed_files":     int64(0),
			"downloaded_bytes": int64(512 * 1024 * 1024),
			"download_dir":     "/downloads/family-vault",
			"file_name":        "private-wedding-2026.mkv",
			"download_url":     "https://cdn115.example.com/down/private-wedding-2026.mkv?t=1789000000&s=cdn_secret_sig",
			"api_key":          "dk_live_SuperSecretApiKey_001",
		},
	})
	bus.Publish(events.Event{
		Type: BusEventDownloadTaskFailed,
		Payload: map[string]any{
			"task_id":          "dl-101",
			"task_name":        "单文件补全下载",
			"account_id":       "acc-v03-1",
			"status":           "failed",
			"total_files":      int64(1),
			"completed_files":  int64(0),
			"failed_files":     int64(1),
			"downloaded_bytes": int64(1024),
			"file_name":        "secret-contract.pdf",
			"error_message":    "write /downloads/family-vault/secret-contract.pdf failed using dk_live_LeakKey_999 from https://cdn115.example.com/dl/secret-contract.pdf?t=1789000000&sig=signed_val_abc UID=100_A1_1; CID=cid_v03; SEID=seid_v03",
		},
	})

	// 3. 发布离线任务完成与失败事件（混入私有 tracker passkey 与隐私文件名）。
	bus.Publish(events.Event{
		Type: BusEventOfflineTaskCompleted,
		Payload: OfflineTaskEventPayload{
			TaskID:          "off-200",
			AccountID:       "acc-v03-1",
			Status:          "completed",
			URLScheme:       "magnet",
			ProgressPercent: 100,
			SizeBytes:       1024 * 1024 * 1024,
			CompletedCount:  1,
		},
	})
	bus.Publish(events.Event{
		Type: BusEventOfflineTaskFailed,
		Payload: map[string]any{
			"task_id":          "off-201",
			"account_id":       "acc-v03-1",
			"status":           "failed",
			"url_scheme":       "https",
			"progress_percent": 15.5,
			"remote_name":      "private-medical-record.zip",
			"source_url":       "https://tracker.example.com/dl/private-medical-record.zip?passkey=pt_secret_pass_888",
			"error_message":    "fetch https://tracker.example.com/dl/private-medical-record.zip?passkey=pt_secret_pass_888 failed with dk_live_OfflineLeak_777",
		},
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(feishuBodies) >= 4 && len(webhookBodies) >= 4
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(feishuBodies) != 4 || len(webhookBodies) != 4 {
		t.Fatalf("expected 4 feishu and 4 webhook notifications, got feishu=%d webhook=%d", len(feishuBodies), len(webhookBodies))
	}

	// 验证事件类型与严重度分级。
	if webhookStructs[0]["event_type"] != EventDownloadTask || webhookStructs[0]["severity"] != "warning" {
		t.Fatalf("expected download completed_with_issues warning, got %+v", webhookStructs[0])
	}
	if webhookStructs[1]["event_type"] != EventDownloadTask || webhookStructs[1]["severity"] != "error" {
		t.Fatalf("expected download failed error, got %+v", webhookStructs[1])
	}
	if webhookStructs[2]["event_type"] != EventOfflineTask || webhookStructs[2]["severity"] != "info" {
		t.Fatalf("expected offline completed info, got %+v", webhookStructs[2])
	}
	if webhookStructs[3]["event_type"] != EventOfflineTask || webhookStructs[3]["severity"] != "error" {
		t.Fatalf("expected offline failed error, got %+v", webhookStructs[3])
	}

	// 严格断言：全量通知载体绝不泄露任何宿主机路径、隐私文件名、直链签名、passkey、Cookie、API Key 或加签密钥。
	forbidden := []string{
		"/downloads/family-vault",
		"private-wedding-2026.mkv",
		"cdn_secret_sig",
		"SuperSecretApiKey_001",
		"secret-contract.pdf",
		"LeakKey_999",
		"signed_val_abc",
		"cid_v03",
		"seid_v03",
		"private-medical-record.zip",
		"pt_secret_pass_888",
		"OfflineLeak_777",
		feishuSecret,
		webhookSecret,
	}
	allBodies := append(append([]string{}, feishuBodies...), webhookBodies...)
	for i, body := range allBodies {
		for _, leaked := range forbidden {
			if strings.Contains(body, leaked) {
				t.Fatalf("sensitive literal %q leaked into v0.3 notification body[%d]: %s", leaked, i, body)
			}
		}
	}

	// 验证强类型 DownloadTaskEventPayload 无冲突/失败时 severity == info。
	cleanAlert, ok := svc.eventToAlert(events.Event{
		Type: BusEventDownloadTaskCompleted,
		Payload: DownloadTaskEventPayload{
			TaskID:          "dl-clean",
			TaskName:        "纯净补全批次",
			AccountID:       "acc-clean",
			TotalFiles:      3,
			CompletedFiles:  3,
			DownloadedBytes: 4096,
		},
	})
	if !ok || cleanAlert.EventType != EventDownloadTask || cleanAlert.Severity != "info" {
		t.Fatalf("unexpected clean typed download alert: ok=%v alert=%+v", ok, cleanAlert)
	}
}

func TestFileOpsAggregateOnly(t *testing.T) {
	norm, err := NormalizeEvents([]string{" fileops ", EventFileOps})
	if err != nil || len(norm) != 1 || norm[0] != "fileops" {
		t.Fatal(norm, err)
	}
	svc := NewService(ServiceConfig{})
	for _, event := range []string{"fileops.plan_completed", "fileops.plan_failed", "fileops.item_reverted"} {
		alert, ok := svc.eventToAlert(events.Event{Type: event, Payload: map[string]any{
			"total_items": 9, "succeeded_count": 5, "skipped_count": 2, "failed_count": 1, "needs_manual_count": 1, "reverted_count": 1,
			"planned_mkdir_count": "hidden", "plan_digest": "hidden", "error_message": "hidden", "account_id": "hidden",
			"file_name": "hidden.mkv", "host_path": "hidden/demo", "items": []string{"hidden"},
		}})
		if !ok || alert.EventType != EventFileOps || (alert.Severity == "error") != (event == BusEventFileOpsPlanFailed) || len(alert.Details) != 7 || alert.Details["succeeded_count"] != int64(5) {
			t.Fatalf("%s: %+v", event, alert)
		}
		// 验证绕过总线直接追加的内容也不会进入任一渠道。
		alert.Details["extra"] = "hidden"
		alert.Details["planned_mkdir_count"] = map[string]any{"hidden": 1}
		alert.AccountID, alert.Message = "hidden", "hidden"
		webhook, err := BuildWebhookPayload(alert, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		feishu, err := BuildFeishuPayload(alert, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{string(webhook), string(feishu)} {
			if strings.Contains(body, "hidden") || !strings.Contains(body, "成功 5") || !strings.Contains(body, alert.Title) {
				t.Errorf("%s: %s", event, body)
			}
		}
	}
	if _, ok := svc.eventToAlert(events.Event{Type: "fileops.plan_updated"}); ok {
		t.Error("progress must not trigger notifications")
	}
}
