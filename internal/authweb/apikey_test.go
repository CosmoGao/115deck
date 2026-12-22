package authweb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

func TestNormalizeAndParseScopes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		in      []Scope
		want    []Scope
		wantErr bool
	}{
		{name: "nil defaults to read", in: nil, want: []Scope{ScopeRead}},
		{name: "empty defaults to read", in: []Scope{}, want: []Scope{ScopeRead}},
		{name: "explicit read", in: []Scope{ScopeRead}, want: []Scope{ScopeRead}},
		{name: "duplicate read", in: []Scope{ScopeRead, ScopeRead}, want: []Scope{ScopeRead}},
		{name: "operate implies read", in: []Scope{ScopeOperate}, want: []Scope{ScopeRead, ScopeOperate}},
		{name: "operate before read ordered", in: []Scope{ScopeOperate, ScopeRead}, want: []Scope{ScopeRead, ScopeOperate}},
		{name: "case and spaces normalized", in: []Scope{" READ ", "Operate"}, want: []Scope{ScopeRead, ScopeOperate}},
		{name: "organize only", in: []Scope{ScopeCloudOrganize}, want: []Scope{ScopeRead, ScopeCloudOrganize}},
		{name: "recycle only", in: []Scope{ScopeCloudRecycle}, want: []Scope{ScopeRead, ScopeCloudRecycle}},
		{name: "all ordered", in: []Scope{" CLOUD_RECYCLE ", ScopeCloudOrganize, ScopeOperate, ScopeCloudRecycle}, want: []Scope{ScopeRead, ScopeOperate, ScopeCloudOrganize, ScopeCloudRecycle}},
		{name: "reject delete", in: []Scope{ScopeCloudRecycle, "delete"}, wantErr: true},
		{name: "reject cloud wildcard", in: []Scope{"cloud_*"}, wantErr: true},
		{name: "reject empty element", in: []Scope{""}, wantErr: true},
		{name: "reject admin", in: []Scope{"admin"}, wantErr: true},
		{name: "reject write", in: []Scope{"write"}, wantErr: true},
		{name: "reject wildcard", in: []Scope{"*"}, wantErr: true},
		{name: "reject mixed invalid", in: []Scope{ScopeRead, "admin"}, wantErr: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeScopes(tc.in)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidScope) {
					t.Fatalf("NormalizeScopes(%v) err = %v, want ErrInvalidScope", tc.in, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeScopes(%v) unexpected err: %v", tc.in, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("NormalizeScopes(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}

	parsed, err := ParseScopes([]string{"operate"})
	if err != nil || !reflect.DeepEqual(parsed, []Scope{ScopeRead, ScopeOperate}) {
		t.Fatalf("ParseScopes([operate]) = (%v, %v), want ([read operate], nil)", parsed, err)
	}
	if _, err := ParseScopes([]string{"*"}); !errors.Is(err, ErrInvalidScope) {
		t.Fatalf("ParseScopes([*]) err = %v, want ErrInvalidScope", err)
	}
}

func TestPrincipalPermissionsAndContextIsolation(t *testing.T) {
	t.Parallel()

	adminUser := User{ID: "u-admin", Username: "admin"}
	sessPrincipal := SessionPrincipal(adminUser)
	if !sessPrincipal.IsAdminSession() {
		t.Fatalf("expected session principal to be admin session")
	}
	if !sessPrincipal.HasScope(ScopeRead) || !sessPrincipal.HasScope(ScopeOperate) {
		t.Fatalf("expected admin session to have read and operate scopes")
	}
	if sessPrincipal.HasScope(Scope("admin")) || sessPrincipal.HasScope(Scope("*")) {
		t.Fatalf("expected admin session to reject unknown scopes")
	}
	if !sessPrincipal.HasScope(ScopeCloudOrganize) || !sessPrincipal.HasScope(ScopeCloudRecycle) {
		t.Fatal("管理员会话应通过两项云端权限检查")
	}
	if !reflect.DeepEqual(sessPrincipal.EffectiveScopes(), []Scope{ScopeRead, ScopeOperate}) {
		t.Fatalf("unexpected admin effective scopes: %v", sessPrincipal.EffectiveScopes())
	}

	// Kind=session 但 User==nil 时必须返回 false。
	nilUserSession := Principal{Kind: AuthKindSession}
	if nilUserSession.IsAdminSession() || nilUserSession.HasScope(ScopeRead) {
		t.Fatalf("expected session principal with nil User to fail closed")
	}

	// API Key 即便错误携带 User 字段也绝不可判定为 Admin Session。
	readKeyPrincipal := Principal{
		Kind:       AuthKindAPIKey,
		User:       &adminUser,
		APIKeyID:   "k1",
		APIKeyName: "reader",
		KeyPrefix:  "dk_live_12345678",
		Scopes:     []Scope{ScopeRead},
	}
	if readKeyPrincipal.IsAdminSession() {
		t.Fatalf("API key principal must never be admin session")
	}
	if !readKeyPrincipal.HasScope(ScopeRead) || readKeyPrincipal.HasScope(ScopeOperate) {
		t.Fatalf("read key scopes mismatch")
	}

	// 上下文隔离：Session 同时兼容 PrincipalFromContext 与 UserFromContext；
	// API Key 覆盖上游 ctx 时 UserFromContext 必须返回 false。
	sessCtx := WithPrincipal(context.Background(), sessPrincipal)
	gotP, ok := PrincipalFromContext(sessCtx)
	if !ok || !gotP.IsAdminSession() || gotP.User.Username != "admin" {
		t.Fatalf("PrincipalFromContext(sessCtx) = (%+v, %v)", gotP, ok)
	}
	gotU, ok := UserFromContext(sessCtx)
	if !ok || gotU.ID != "u-admin" {
		t.Fatalf("UserFromContext(sessCtx) = (%+v, %v)", gotU, ok)
	}

	// 即使基于已含 User 的父上下文叠加 API Key Principal，UserFromContext 仍必须返回 false。
	apiCtx := WithPrincipal(sessCtx, Principal{
		Kind:       AuthKindAPIKey,
		APIKeyID:   "k1",
		APIKeyName: "reader",
		KeyPrefix:  "dk_live_12345678",
		Scopes:     []Scope{ScopeRead},
	})
	if _, ok := UserFromContext(apiCtx); ok {
		t.Fatalf("UserFromContext must return false for API key principal")
	}
	gotKeyP, ok := PrincipalFromContext(apiCtx)
	if !ok || gotKeyP.Kind != AuthKindAPIKey || gotKeyP.APIKeyID != "k1" {
		t.Fatalf("PrincipalFromContext(apiCtx) = (%+v, %v)", gotKeyP, ok)
	}
}

func TestAPIKeyLifecycle(t *testing.T) {
	svc, _ := newTestAuthService(t, true)
	ctx := context.Background()

	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return base }

	// 空列表返回非 nil 空切片。
	initialList, err := svc.ListAPIKeys(ctx)
	if err != nil {
		t.Fatalf("ListAPIKeys empty failed: %v", err)
	}
	if initialList == nil || len(initialList) != 0 {
		t.Fatalf("expected non-nil empty list, got %#v", initialList)
	}

	// 1. 创建默认权限（read）API Key，并支持合法 80 字符 Unicode 名称。
	maxName := strings.Repeat("检", MaxAPIKeyNameLen)
	maxNameView, _, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: maxName})
	if err != nil {
		t.Fatalf("CreateAPIKey max rune name failed: %v", err)
	}
	if err := svc.DeleteAPIKey(ctx, maxNameView.ID); err != nil {
		t.Fatalf("cleanup max rune key failed: %v", err)
	}

	readView, readRaw, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{
		Name: "  家庭 NAS 只读巡检密钥  ",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey default read failed: %v", err)
	}
	if readView.Name != "家庭 NAS 只读巡检密钥" {
		t.Fatalf("expected trimmed name, got %q", readView.Name)
	}
	if !strings.HasPrefix(readRaw, APIKeyPrefix) {
		t.Fatalf("expected raw key prefix %q, got %q", APIKeyPrefix, readRaw)
	}
	// dk_live_ (8) + base64.RawURLEncoding(32 bytes = 43 chars) = 51
	if len(readRaw) != len(APIKeyPrefix)+43 {
		t.Fatalf("unexpected raw key length %d (%q)", len(readRaw), readRaw)
	}
	if readView.KeyPrefix != readRaw[:APIKeyDisplayPrefixLen] {
		t.Fatalf("expected key_prefix %q, got %q", readRaw[:APIKeyDisplayPrefixLen], readView.KeyPrefix)
	}
	if !reflect.DeepEqual(readView.Scopes, []Scope{ScopeRead}) {
		t.Fatalf("expected default scopes [read], got %v", readView.Scopes)
	}
	if !readView.Active || readView.ExpiresAt != nil || readView.RevokedAt != nil || readView.LastUsedAt != nil {
		t.Fatalf("unexpected created key view: %+v", readView)
	}

	// 2. 验证数据库仅存 SHA-256 哈希，绝不存明文；审计日志也不包含明文或哈希。
	sum := sha256.Sum256([]byte(readRaw))
	wantHash := hex.EncodeToString(sum[:])
	var storedHash, storedPrefix string
	if err := svc.db.QueryRowContext(ctx, `SELECT key_hash, key_prefix FROM api_keys WHERE id = ?`, readView.ID).Scan(&storedHash, &storedPrefix); err != nil {
		t.Fatalf("query stored api_keys row: %v", err)
	}
	if storedHash != wantHash {
		t.Fatalf("stored key_hash = %q, want %q", storedHash, wantHash)
	}
	if storedPrefix != readView.KeyPrefix {
		t.Fatalf("stored key_prefix = %q, want %q", storedPrefix, readView.KeyPrefix)
	}

	var auditCount int
	var auditSummary, auditDetails string
	if err := svc.db.QueryRowContext(ctx, `
		SELECT COUNT(1), COALESCE(MAX(summary), ''), COALESCE(MAX(details_json), '')
		FROM audit_events
		WHERE category = 'security' AND event_type = 'api_key.created' AND details_json LIKE ?
	`, "%"+readView.ID+"%").Scan(&auditCount, &auditSummary, &auditDetails); err != nil {
		t.Fatalf("query api_key.created audit: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("expected 1 api_key.created audit row, got %d", auditCount)
	}
	if strings.Contains(auditSummary, readRaw) || strings.Contains(auditDetails, readRaw) ||
		strings.Contains(auditSummary, wantHash) || strings.Contains(auditDetails, wantHash) {
		t.Fatalf("audit event leaked secret key or hash: summary=%q details=%q", auditSummary, auditDetails)
	}

	// 3. 验证视图 JSON 序列化绝不泄露 key_hash 或明文。
	viewJSON, err := json.Marshal(readView)
	if err != nil {
		t.Fatalf("marshal APIKeyView: %v", err)
	}
	if strings.Contains(string(viewJSON), readRaw) || strings.Contains(string(viewJSON), wantHash) || strings.Contains(string(viewJSON), "key_hash") {
		t.Fatalf("APIKeyView JSON leaked sensitive field: %s", string(viewJSON))
	}

	// 4. 创建显式 operate + expires_in_days 的 API Key。
	svc.now = func() time.Time { return base.Add(1 * time.Second) }
	days := 7
	opView, opRaw, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{
		Name:          "cli-operator",
		Scopes:        []Scope{ScopeOperate},
		ExpiresInDays: &days,
	})
	if err != nil {
		t.Fatalf("CreateAPIKey operate failed: %v", err)
	}
	if !reflect.DeepEqual(opView.Scopes, []Scope{ScopeRead, ScopeOperate}) {
		t.Fatalf("expected normalized [read operate], got %v", opView.Scopes)
	}
	if opView.ExpiresAt == nil || !opView.ExpiresAt.Equal(base.Add(1*time.Second+7*24*time.Hour)) {
		t.Fatalf("unexpected expires_at: %v", opView.ExpiresAt)
	}

	// 5. 创建校验：拒绝非法 Scope、非法名称、非法过期时间。
	past := base.Add(-1 * time.Minute)
	equalNow := base.Add(1 * time.Second)
	zeroDays := 0
	tooManyDays := MaxAPIKeyExpiresDays + 1
	validDays := 3
	future := base.Add(24 * time.Hour)

	invalidInputs := []struct {
		name    string
		input   CreateAPIKeyInput
		wantErr error
	}{
		{name: "empty name", input: CreateAPIKeyInput{Name: "   "}, wantErr: ErrInvalidInput},
		{name: "too long name", input: CreateAPIKeyInput{Name: strings.Repeat("a", MaxAPIKeyNameLen+1)}, wantErr: ErrInvalidInput},
		{name: "control char name", input: CreateAPIKeyInput{Name: "bad\nname"}, wantErr: ErrInvalidInput},
		{name: "admin scope", input: CreateAPIKeyInput{Name: "k", Scopes: []Scope{"admin"}}, wantErr: ErrInvalidScope},
		{name: "write scope", input: CreateAPIKeyInput{Name: "k", Scopes: []Scope{"write"}}, wantErr: ErrInvalidScope},
		{name: "wildcard scope", input: CreateAPIKeyInput{Name: "k", Scopes: []Scope{"*"}}, wantErr: ErrInvalidScope},
		{name: "past expires_at", input: CreateAPIKeyInput{Name: "k", ExpiresAt: &past}, wantErr: ErrInvalidInput},
		{name: "equal now expires_at", input: CreateAPIKeyInput{Name: "k", ExpiresAt: &equalNow}, wantErr: ErrInvalidInput},
		{name: "zero expires_in_days", input: CreateAPIKeyInput{Name: "k", ExpiresInDays: &zeroDays}, wantErr: ErrInvalidInput},
		{name: "too large expires_in_days", input: CreateAPIKeyInput{Name: "k", ExpiresInDays: &tooManyDays}, wantErr: ErrInvalidInput},
		{name: "both expiry fields", input: CreateAPIKeyInput{Name: "k", ExpiresAt: &future, ExpiresInDays: &validDays}, wantErr: ErrInvalidInput},
	}
	for _, tc := range invalidInputs {
		if _, _, err := svc.CreateAPIKey(ctx, tc.input); !errors.Is(err, tc.wantErr) {
			t.Fatalf("CreateAPIKey(%s) err = %v, want %v", tc.name, err, tc.wantErr)
		}
	}

	// 6. ValidateAPIKey 成功并更新 last_used_at。
	usedAt := base.Add(2 * time.Minute)
	svc.now = func() time.Time { return usedAt }
	p, err := svc.ValidateAPIKey(ctx, readRaw)
	if err != nil {
		t.Fatalf("ValidateAPIKey(readRaw) failed: %v", err)
	}
	if p.Kind != AuthKindAPIKey || p.User != nil || p.APIKeyID != readView.ID || p.APIKeyName != readView.Name || p.KeyPrefix != readView.KeyPrefix {
		t.Fatalf("unexpected validated principal: %+v", p)
	}
	if !p.HasScope(ScopeRead) || p.HasScope(ScopeOperate) {
		t.Fatalf("unexpected validated principal scopes: %v", p.Scopes)
	}

	fetchedRead, err := svc.GetAPIKey(ctx, readView.ID)
	if err != nil {
		t.Fatalf("GetAPIKey failed: %v", err)
	}
	if fetchedRead.LastUsedAt == nil || !fetchedRead.LastUsedAt.Equal(usedAt) {
		t.Fatalf("expected last_used_at = %v, got %v", usedAt, fetchedRead.LastUsedAt)
	}

	// 无效前缀、空值、不存在密钥统一返回 ErrUnauthorized。
	for _, bad := range []string{"", "   ", "bad_prefix_1234567890", APIKeyPrefix, readRaw + "x", readRaw + " "} {
		if _, err := svc.ValidateAPIKey(ctx, bad); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("ValidateAPIKey(%q) err = %v, want ErrUnauthorized", bad, err)
		}
	}

	// 7. 到期自动拒绝且 List/Get 反映 active=false。
	svc.now = func() time.Time { return *opView.ExpiresAt }
	if _, err := svc.ValidateAPIKey(ctx, opRaw); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected expired key (now == expires_at) to return ErrUnauthorized, got %v", err)
	}
	fetchedExpired, err := svc.GetAPIKey(ctx, opView.ID)
	if err != nil {
		t.Fatalf("GetAPIKey expired failed: %v", err)
	}
	if fetchedExpired.Active {
		t.Fatalf("expected expired key active=false")
	}

	// 8. 吊销立即生效且幂等，并写入 api_key.revoked 审计记录。
	revokeAt := base.Add(3 * time.Minute)
	svc.now = func() time.Time { return revokeAt }
	revokedView, err := svc.RevokeAPIKey(ctx, readView.ID)
	if err != nil {
		t.Fatalf("RevokeAPIKey failed: %v", err)
	}
	if revokedView.Active || revokedView.RevokedAt == nil || !revokedView.RevokedAt.Equal(revokeAt) {
		t.Fatalf("unexpected revoked view: %+v", revokedView)
	}
	if _, err := svc.ValidateAPIKey(ctx, readRaw); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected revoked key to be rejected immediately, got %v", err)
	}
	// 再次吊销保持幂等，不覆盖 revoked_at 也不重复写审计事件。
	svc.now = func() time.Time { return revokeAt.Add(10 * time.Minute) }
	revokedAgain, err := svc.RevokeAPIKey(ctx, readView.ID)
	if err != nil {
		t.Fatalf("second RevokeAPIKey failed: %v", err)
	}
	if revokedAgain.RevokedAt == nil || !revokedAgain.RevokedAt.Equal(revokeAt) {
		t.Fatalf("idempotent RevokeAPIKey altered revoked_at: got %v, want %v", revokedAgain.RevokedAt, revokeAt)
	}
	var revokedAudits int
	if err := svc.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_events WHERE category = 'security' AND event_type = 'api_key.revoked'`).Scan(&revokedAudits); err != nil {
		t.Fatalf("query revoked audits: %v", err)
	}
	if revokedAudits != 1 {
		t.Fatalf("expected strictly 1 api_key.revoked audit, got %d", revokedAudits)
	}
	if _, err := svc.RevokeAPIKey(ctx, "non-existent"); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("RevokeAPIKey unknown err = %v, want ErrAPIKeyNotFound", err)
	}

	// 9. ListAPIKeys 返回全部 2 条记录（按 created_at DESC 排序）。
	listed, err := svc.ListAPIKeys(ctx)
	if err != nil {
		t.Fatalf("ListAPIKeys failed: %v", err)
	}
	if len(listed) != 2 || listed[0].ID != opView.ID || listed[1].ID != readView.ID {
		t.Fatalf("unexpected ListAPIKeys result: %+v", listed)
	}

	// 10. DeleteAPIKey 永久删除并写入审计事件；再次查询/删除返回 ErrAPIKeyNotFound。
	if err := svc.DeleteAPIKey(ctx, readView.ID); err != nil {
		t.Fatalf("DeleteAPIKey failed: %v", err)
	}
	if _, err := svc.GetAPIKey(ctx, readView.ID); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("GetAPIKey after delete err = %v, want ErrAPIKeyNotFound", err)
	}
	if err := svc.DeleteAPIKey(ctx, readView.ID); !errors.Is(err, ErrAPIKeyNotFound) {
		t.Fatalf("second DeleteAPIKey err = %v, want ErrAPIKeyNotFound", err)
	}
	if _, err := svc.ValidateAPIKey(ctx, readRaw); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ValidateAPIKey after delete err = %v, want ErrUnauthorized", err)
	}
	var deletedAudits int
	if err := svc.db.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM audit_events
		WHERE category = 'security' AND event_type = 'api_key.deleted' AND details_json LIKE ?
	`, "%"+readView.ID+"%").Scan(&deletedAudits); err != nil {
		t.Fatalf("query deleted audits: %v", err)
	}
	if deletedAudits != 1 {
		t.Fatalf("expected 1 api_key.deleted audit, got %d", deletedAudits)
	}
}

func TestValidateAPIKeyFailClosedOnTamperedScopes(t *testing.T) {
	svc, _ := newTestAuthService(t, true)
	ctx := context.Background()

	view, rawKey, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "tamper-test"})
	if err != nil {
		t.Fatalf("CreateAPIKey failed: %v", err)
	}

	// 模拟数据库 scopes_json 被非法篡改为宽泛权限时，ValidateAPIKey 必须 fail-closed 拒绝。
	if _, err := svc.db.ExecContext(ctx, `UPDATE api_keys SET scopes_json = '["admin"]' WHERE id = ?`, view.ID); err != nil {
		t.Fatalf("tamper scopes_json: %v", err)
	}
	if _, err := svc.ValidateAPIKey(ctx, rawKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected tampered scopes_json to fail closed with ErrUnauthorized, got %v", err)
	}
}

func TestValidateAPIKeyConcurrentAccess(t *testing.T) {
	svc, _ := newTestAuthService(t, true)
	ctx := context.Background()

	_, rawKey, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{
		Name:   "concurrent-reader",
		Scopes: []Scope{ScopeRead},
	})
	if err != nil {
		t.Fatalf("CreateAPIKey failed: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := svc.ValidateAPIKey(ctx, rawKey)
			if err != nil {
				errCh <- err
				return
			}
			if !p.HasScope(ScopeRead) || p.HasScope(ScopeOperate) {
				errCh <- errors.New("unexpected scopes during concurrent validate")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent ValidateAPIKey failed: %v", err)
	}
}

func TestTieredAuthMiddlewareMatrix(t *testing.T) {
	svc, _ := newTestAuthService(t, true)
	ctx := context.Background()

	base := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return base }

	// 创建管理员并签发有效 Session Cookie。
	admin, err := svc.SetupAdmin(ctx, "admin", "strong-password-123")
	if err != nil {
		t.Fatalf("SetupAdmin failed: %v", err)
	}
	sessToken, sessExp, err := svc.CreateSession(ctx, admin.ID)
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	sessCookie := svc.BuildSessionCookie(sessToken, sessExp)

	// 创建四类 API Key：read、operate、revoked、expired。
	_, readKey, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "read-only"})
	if err != nil {
		t.Fatalf("CreateAPIKey read failed: %v", err)
	}
	_, operateKey, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "operator", Scopes: []Scope{ScopeOperate}})
	if err != nil {
		t.Fatalf("CreateAPIKey operate failed: %v", err)
	}
	revokedView, revokedKey, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "revoked"})
	if err != nil {
		t.Fatalf("CreateAPIKey revoked failed: %v", err)
	}
	if _, err := svc.RevokeAPIKey(ctx, revokedView.ID); err != nil {
		t.Fatalf("RevokeAPIKey failed: %v", err)
	}
	shortExp := base.Add(30 * time.Second)
	_, expiredKey, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "short-lived", ExpiresAt: &shortExp})
	if err != nil {
		t.Fatalf("CreateAPIKey short-lived failed: %v", err)
	}
	// 推进时钟使 short-lived 过期，但 Session 仍有效。
	svc.now = func() time.Time { return base.Add(60 * time.Second) }

	// 组装完整权限矩阵测试路由。
	r := chi.NewRouter()
	svc.MountRoutes(r)

	echoPrincipal := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p, ok := PrincipalFromContext(req.Context())
		u, hasUser := UserFromContext(req.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"has_principal": ok,
			"kind":          p.Kind,
			"is_admin":      p.IsAdminSession(),
			"scopes":        p.EffectiveScopes(),
			"has_user":      hasUser,
			"username":      u.Username,
		})
	})

	// 直接调用未前置 RequireAuth 的权限中间件必须返 401。
	r.With(RequireScope(ScopeRead)).Get("/no-auth-scope", echoPrincipal)
	r.With(RequireAdminSession).Get("/no-auth-admin", echoPrincipal)

	r.Group(func(pr chi.Router) {
		pr.Use(svc.RequireAuth)

		pr.With(svc.RequireScope(ScopeRead)).Get("/tier/read", echoPrincipal)
		pr.With(svc.RequireScope(ScopeOperate)).Post("/tier/operate", echoPrincipal)
		pr.With(svc.RequireAdminSession).Post("/tier/admin", echoPrincipal)

		// 模块方法分发中间件：sync/insights/download/offline 模式（GET/HEAD read，其余 operate）
		pr.Route("/mod/op", func(mr chi.Router) {
			mr.Use(svc.MethodScopeMiddleware(ScopeRead, ScopeOperate))
			mr.Get("/items", echoPrincipal)
			mr.Head("/items", echoPrincipal)
			mr.Post("/items", echoPrincipal)
			mr.Put("/items", echoPrincipal)
			mr.Patch("/items", echoPrincipal)
			mr.Delete("/items", echoPrincipal)
		})

		// 管理员写模块模式（notify：GET/HEAD read，其余要求 Admin Session）
		pr.Route("/mod/notify", func(mr chi.Router) {
			mr.Use(svc.MethodAdminWriteMiddleware(ScopeRead))
			mr.Get("/channels", echoPrincipal)
			mr.Head("/channels", echoPrincipal)
			mr.Post("/channels", echoPrincipal)
			mr.Put("/channels", echoPrincipal)
			mr.Patch("/channels", echoPrincipal)
			mr.Delete("/channels", echoPrincipal)
		})

		// 非法 Scope 门禁与 nil 策略默认 fail-closed 校验。
		pr.With(RequireScope(Scope("admin"))).Get("/tier/invalid-scope", echoPrincipal)
		pr.With(MethodMiddleware(nil, nil)).Get("/tier/nil-mw", echoPrincipal)
	})

	doReq := func(method, path, authHeader string, withCookie bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		if withCookie {
			req.AddCookie(sessCookie)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	assertErrCode := func(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) string {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantStatus, rec.Body.String())
		}
		var body apiErrorBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal error body failed: %v (raw=%s)", err, rec.Body.String())
		}
		if body.Error.Code != wantCode {
			t.Fatalf("error.code = %q, want %q (body=%s)", body.Error.Code, wantCode, rec.Body.String())
		}
		return body.Error.Message
	}

	// 1. 匿名请求一律 401。
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/no-auth-scope"},
		{http.MethodGet, "/no-auth-admin"},
		{http.MethodGet, "/tier/read"},
		{http.MethodPost, "/tier/operate"},
		{http.MethodPost, "/tier/admin"},
		{http.MethodGet, "/mod/op/items"},
		{http.MethodPost, "/mod/op/items"},
		{http.MethodGet, "/mod/notify/channels"},
		{http.MethodPost, "/mod/notify/channels"},
		{http.MethodGet, "/auth/me"},
		{http.MethodPost, "/auth/logout"},
	} {
		rec := doReq(tc.method, tc.path, "", false)
		assertErrCode(t, rec, http.StatusUnauthorized, "unauthorized")
	}

	// 2. 携带无效/过期/已吊销/空 Bearer 头（即便同时携带有效 Admin Session Cookie）必须 401 且绝不回退 Cookie，
	// 且对外报错文案统一泛化以防枚举。
	badBearers := []string{
		"Bearer " + APIKeyPrefix + "not_a_real_key_value_00000000000000000000000",
		"bearer " + revokedKey,
		"BEARER " + expiredKey,
		"Bearer ",
		"Bearer",
		"Bearer not-dk-prefix",
	}
	var baselineMsg string
	for i, hdr := range badBearers {
		rec := doReq(http.MethodGet, "/tier/read", hdr, true)
		msg := assertErrCode(t, rec, http.StatusUnauthorized, "unauthorized")
		if i == 0 {
			baselineMsg = msg
		} else if msg != baselineMsg {
			t.Fatalf("bearer failure message diverged for %q: got %q, want %q", hdr, msg, baselineMsg)
		}
	}

	// 3. read Key 权限矩阵校验（不区分 Bearer 大小写）。
	rec := doReq(http.MethodGet, "/tier/read", "bearer "+readKey, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("read key GET /tier/read = %d, want 200", rec.Code)
	}
	var readResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &readResp); err != nil {
		t.Fatalf("unmarshal read resp: %v", err)
	}
	if readResp["kind"] != string(AuthKindAPIKey) || readResp["is_admin"] != false || readResp["has_user"] != false {
		t.Fatalf("unexpected read key principal response: %+v", readResp)
	}

	assertErrCode(t, doReq(http.MethodPost, "/tier/operate", "Bearer "+readKey, false), http.StatusForbidden, "insufficient_scope")
	assertErrCode(t, doReq(http.MethodPost, "/tier/admin", "Bearer "+readKey, false), http.StatusForbidden, "admin_session_required")
	// 即便同时带有效 Session Cookie，只要带了有效 Bearer read Key，也必须按 API Key 鉴权并拒绝 Admin 接口。
	assertErrCode(t, doReq(http.MethodPost, "/tier/admin", "Bearer "+readKey, true), http.StatusForbidden, "admin_session_required")
	assertErrCode(t, doReq(http.MethodPost, "/auth/logout", "Bearer "+readKey, true), http.StatusForbidden, "admin_session_required")
	assertErrCode(t, doReq(http.MethodGet, "/auth/me", "Bearer "+readKey, false), http.StatusForbidden, "admin_session_required")

	// MethodScopeMiddleware + MethodAdminWriteMiddleware 对 read Key 的全方法验证。
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		if code := doReq(m, "/mod/op/items", "Bearer "+readKey, false).Code; code != http.StatusOK {
			t.Fatalf("read key %s /mod/op/items = %d, want 200", m, code)
		}
		if code := doReq(m, "/mod/notify/channels", "Bearer "+readKey, false).Code; code != http.StatusOK {
			t.Fatalf("read key %s /mod/notify/channels = %d, want 200", m, code)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		assertErrCode(t, doReq(m, "/mod/op/items", "Bearer "+readKey, false), http.StatusForbidden, "insufficient_scope")
		assertErrCode(t, doReq(m, "/mod/notify/channels", "Bearer "+readKey, false), http.StatusForbidden, "admin_session_required")
	}

	// 4. operate Key 权限矩阵校验。
	if code := doReq(http.MethodGet, "/tier/read", "Bearer "+operateKey, false).Code; code != http.StatusOK {
		t.Fatalf("operate key GET /tier/read = %d, want 200", code)
	}
	if code := doReq(http.MethodPost, "/tier/operate", "Bearer "+operateKey, false).Code; code != http.StatusOK {
		t.Fatalf("operate key POST /tier/operate = %d, want 200", code)
	}
	assertErrCode(t, doReq(http.MethodPost, "/tier/admin", "Bearer "+operateKey, false), http.StatusForbidden, "admin_session_required")
	assertErrCode(t, doReq(http.MethodPost, "/auth/logout", "Bearer "+operateKey, false), http.StatusForbidden, "admin_session_required")
	assertErrCode(t, doReq(http.MethodGet, "/auth/me", "Bearer "+operateKey, false), http.StatusForbidden, "admin_session_required")

	for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if code := doReq(m, "/mod/op/items", "Bearer "+operateKey, false).Code; code != http.StatusOK {
			t.Fatalf("operate key %s /mod/op/items = %d, want 200", m, code)
		}
	}
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		if code := doReq(m, "/mod/notify/channels", "Bearer "+operateKey, false).Code; code != http.StatusOK {
			t.Fatalf("operate key %s /mod/notify/channels = %d, want 200", m, code)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		assertErrCode(t, doReq(m, "/mod/notify/channels", "Bearer "+operateKey, false), http.StatusForbidden, "admin_session_required")
	}

	// 5. Admin Session 全三层放行且 UserFromContext 向后兼容；非 Bearer Authorization 头不阻断 Session Cookie。
	for _, tc := range []struct{ method, path, hdr string }{
		{http.MethodGet, "/tier/read", ""},
		{http.MethodPost, "/tier/operate", ""},
		{http.MethodPost, "/tier/admin", ""},
		{http.MethodPost, "/tier/admin", "Basic dXNlcjpwYXNz"},
		{http.MethodGet, "/mod/op/items", ""},
		{http.MethodPost, "/mod/op/items", ""},
		{http.MethodGet, "/mod/notify/channels", ""},
		{http.MethodPost, "/mod/notify/channels", ""},
		{http.MethodDelete, "/mod/notify/channels", ""},
	} {
		rec := doReq(tc.method, tc.path, tc.hdr, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("admin session %s %s (hdr=%q) = %d, want 200: %s", tc.method, tc.path, tc.hdr, rec.Code, rec.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal admin resp: %v", err)
		}
		if resp["kind"] != string(AuthKindSession) || resp["is_admin"] != true || resp["has_user"] != true || resp["username"] != "admin" {
			t.Fatalf("unexpected admin principal response on %s %s: %+v", tc.method, tc.path, resp)
		}
	}

	// 非法 Scope 对所有主体（含 Admin Session）均 fail-closed 返回 403 insufficient_scope；
	// MethodMiddleware(nil, nil) 对 API Key 拒绝（403 admin_session_required）且仅放行 Admin Session。
	assertErrCode(t, doReq(http.MethodGet, "/tier/invalid-scope", "Bearer "+operateKey, false), http.StatusForbidden, "insufficient_scope")
	assertErrCode(t, doReq(http.MethodGet, "/tier/invalid-scope", "", true), http.StatusForbidden, "insufficient_scope")
	assertErrCode(t, doReq(http.MethodGet, "/tier/nil-mw", "Bearer "+operateKey, false), http.StatusForbidden, "admin_session_required")
	if code := doReq(http.MethodGet, "/tier/nil-mw", "", true).Code; code != http.StatusOK {
		t.Fatalf("admin session GET /tier/nil-mw = %d, want 200", code)
	}

	// /auth/me 与 /auth/logout 对 Admin Session 保持 200 正常可用。
	if code := doReq(http.MethodGet, "/auth/me", "", true).Code; code != http.StatusOK {
		t.Fatalf("admin session GET /auth/me = %d, want 200", code)
	}
	if code := doReq(http.MethodPost, "/auth/logout", "", true).Code; code != http.StatusOK {
		t.Fatalf("admin session POST /auth/logout = %d, want 200", code)
	}
}
