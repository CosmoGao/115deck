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
