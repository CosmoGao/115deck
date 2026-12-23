package authweb

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newGrantService(t *testing.T) *Service {
	t.Helper()
	svc, _ := newTestAuthService(t, true)
	_, err := svc.db.ExecContext(t.Context(), `INSERT INTO accounts (id, name, created_at, updated_at)
		VALUES ('demo', '示例账号', ?, ?)`, formatTimestamp(svc.now()), formatTimestamp(svc.now()))
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestFileOpsScopeMatrix(t *testing.T) {
	svc := newGrantService(t)
	ctx := t.Context()
	// 同时验证根目录和 uint64 最大值在签发与读回时均保持原值。
	grant := &FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"0", "10", "18446744073709551615"}}
	for _, tc := range []struct {
		scope   Scope
		grant   *FileOpsGrant
		actions string
	}{
		{ScopeRead, nil, ""},
		{ScopeOperate, nil, ""},
		{ScopeCloudOrganize, grant, `["mkdir","rename","move","move_and_rename"]`},
		{ScopeCloudRecycle, grant, `["recycle","revert"]`},
	} {
		t.Run(string(tc.scope), func(t *testing.T) {
			view, raw, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "demo", Scopes: []Scope{tc.scope}, FileOpsGrant: tc.grant})
			if err != nil {
				t.Fatal(err)
			}
			p, err := svc.ValidateAPIKey(ctx, raw)
			if err != nil || !reflect.DeepEqual(p.FileOpsGrant, tc.grant) || !reflect.DeepEqual(view.FileOpsGrant, tc.grant) {
				t.Fatalf("绑定不符合预期，鉴权错误 %v", err)
			}
			for _, target := range []Scope{ScopeRead, ScopeOperate, ScopeCloudOrganize, ScopeCloudRecycle, "admin", "*"} {
				if p.HasScope(target) != (target == ScopeRead || target == tc.scope) {
					t.Errorf("权限 %q 判断有误", target)
				}
			}
			var actions string
			err = svc.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT allowed_actions_json FROM api_key_fileops_grants WHERE api_key_id = ?), '')`, view.ID).Scan(&actions)
			if err != nil || actions != tc.actions {
				t.Fatalf("动作 %q，错误 %v", actions, err)
			}
		})
	}
}

func TestLegacyAPIKeysWithoutFileOpsGrant(t *testing.T) {
	svc := newGrantService(t)
	ctx := t.Context()
	// 直接写入升级前格式的密钥，绕过新版签发逻辑。
	for _, scopes := range []string{`["read"]`, `["read","operate"]`} {
		raw, prefix, err := generateAPIKeyMaterial()
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.db.ExecContext(ctx, `INSERT INTO api_keys (id,name,key_prefix,key_hash,scopes_json,created_at)
			VALUES (?, 'legacy', ?, ?, ?, ?)`, prefix, prefix, hashToken(raw), scopes, formatTimestamp(svc.now()))
		if err != nil {
			t.Fatal(err)
		}
		p, err := svc.ValidateAPIKey(ctx, raw)
		if err != nil || !p.HasScope(ScopeRead) || p.HasScope(ScopeOperate) != strings.Contains(scopes, "operate") ||
			p.HasAnyScope(ScopeCloudOrganize, ScopeCloudRecycle) || p.FileOpsGrant != nil {
			t.Fatalf("存量权限 %s 发生变化，错误 %v", scopes, err)
		}
		view, err := svc.GetAPIKey(ctx, prefix)
		if err != nil || !view.Active || view.FileOpsGrant != nil {
			t.Fatalf("存量密钥元数据异常，错误 %v", err)
		}
	}
}

func TestFileOpsGrantInputAndRollback(t *testing.T) {
	svc := newGrantService(t)
	ctx := t.Context()
	valid := &FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"12"}}
	for _, tc := range []struct {
		scope Scope
		grant *FileOpsGrant
	}{
		{ScopeRead, valid},
		{ScopeOperate, valid},
		{ScopeCloudOrganize, nil},
		{ScopeCloudRecycle, nil},
		{ScopeCloudRecycle, &FileOpsGrant{AccountID: "demo"}},
		{ScopeCloudOrganize, &FileOpsGrant{AllowedRootCIDs: []string{"12"}}},
		{ScopeCloudOrganize, &FileOpsGrant{AccountID: "missing", AllowedRootCIDs: []string{"12"}}},
	} {
		_, raw, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "demo", Scopes: []Scope{tc.scope}, FileOpsGrant: tc.grant})
		if !errors.Is(err, ErrInvalidInput) || raw != "" {
			t.Errorf("无效绑定 %s %+v，错误 %v", tc.scope, tc.grant, err)
		}
	}
	input := CreateAPIKeyInput{Name: "demo", Scopes: []Scope{ScopeCloudRecycle}, FileOpsGrant: valid}
	for _, bad := range []string{"", " ", " 1", "1\t", "-1", "+1", "1.2", "1x", "１２", "*", "00", "012", "18446744073709551616"} {
		input.FileOpsGrant.AllowedRootCIDs = []string{"12", bad}
		if _, raw, err := svc.CreateAPIKey(ctx, input); !errors.Is(err, ErrInvalidInput) || raw != "" {
			t.Errorf("非法目录 %q，错误 %v", bad, err)
		}
	}
	roots := make([]string, 51)
	for i := range roots {
		roots[i] = strconv.Itoa(i)
	}
	input.FileOpsGrant.AllowedRootCIDs = roots
	if _, _, err := svc.CreateAPIKey(ctx, input); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("超出目录上限，错误 %v", err)
	}

	// 最后一步审计失败也必须回滚两张表，且不返回密钥。
	input.FileOpsGrant.AllowedRootCIDs = roots[:50]
	if _, err := svc.db.ExecContext(ctx, `CREATE TRIGGER reject_audit BEFORE INSERT ON audit_events
		BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := svc.CreateAPIKey(ctx, input); err == nil || !strings.Contains(err.Error(), "audit unavailable") || raw != "" {
		t.Fatalf("审计故障注入失败，错误 %v", err)
	}
	var n int
	err := svc.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM api_keys) + (SELECT count(*) FROM api_key_fileops_grants)
		+ (SELECT count(*) FROM audit_events WHERE event_type = 'api_key.created')`).Scan(&n)
	if err != nil || n != 0 {
		t.Fatalf("签发失败后残留 %d 条记录，错误 %v", n, err)
	}
}

func TestFileOpsGrantLifecycle(t *testing.T) {
	svc := newGrantService(t)
	ctx := t.Context()
	var input CreateAPIKeyInput
	if err := json.Unmarshal([]byte(`{"name":"demo","scopes":["cloud_recycle","cloud_organize"],
		"fileops_grant":{"account_id":"demo","allowed_root_cids":["32","12","32"]}}`), &input); err != nil {
		t.Fatal(err)
	}
	want := &FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"12", "32"}}
	view, raw, err := svc.CreateAPIKey(ctx, input)
	if err != nil || !reflect.DeepEqual(view.FileOpsGrant, want) || input.FileOpsGrant.AllowedRootCIDs[0] != "32" {
		t.Fatalf("签发或目录归一化失败，错误 %v", err)
	}
	p, err := svc.ValidateAPIKey(ctx, raw)
	if err != nil || !reflect.DeepEqual(p.FileOpsGrant, want) ||
		!slices.Equal(p.EffectiveScopes(), []Scope{ScopeRead, ScopeCloudOrganize, ScopeCloudRecycle}) {
		t.Fatalf("双权限鉴权失败，错误 %v", err)
	}
	// 写入与取出请求上下文均不可共享授权对象或其切片。
	bound := WithPrincipal(ctx, p)
	p.FileOpsGrant.AccountID = "other"
	p.FileOpsGrant.AllowedRootCIDs[0] = "0"
	for range 2 {
		got, ok := PrincipalFromContext(bound)
		if !ok || !reflect.DeepEqual(got.FileOpsGrant, want) {
			t.Fatal("上下文授权被外部修改")
		}
		got.FileOpsGrant.AllowedRootCIDs[0] = "0"
		got.FileOpsGrant.AccountID = "other"
	}

	got, err := svc.GetAPIKey(ctx, view.ID)
	if err != nil || !got.Active || !reflect.DeepEqual(got.FileOpsGrant, want) || got.LastUsedAt == nil {
		t.Fatalf("密钥详情异常，错误 %v", err)
	}
	list, err := svc.ListAPIKeys(ctx)
	if err != nil || len(list) != 1 || !reflect.DeepEqual(list[0], got) {
		t.Fatalf("密钥列表异常，错误 %v", err)
	}
	data, err := json.Marshal(list)
	if err != nil || !strings.Contains(string(data), `"fileops_grant":{"account_id":"demo","allowed_root_cids":["12","32"]}`) {
		t.Fatalf("列表未返回绑定元数据，错误 %v", err)
	}
	revoked, err := svc.RevokeAPIKey(ctx, view.ID)
	if err != nil || revoked.Active || !reflect.DeepEqual(revoked.FileOpsGrant, want) {
		t.Fatalf("吊销结果异常，错误 %v", err)
	}
	if _, err := svc.ValidateAPIKey(ctx, raw); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("吊销后鉴权错误 %v", err)
	}
	if err := svc.DeleteAPIKey(ctx, view.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := svc.db.QueryRowContext(ctx, `SELECT count(*) FROM api_key_fileops_grants`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("级联清理失败，剩余 %d 条，错误 %v", n, err)
	}
	var audit string
	err = svc.db.QueryRowContext(ctx, `SELECT count(*), group_concat(summary || details_json)
		FROM audit_events WHERE category = 'security' AND details_json LIKE ?`, "%"+view.ID+"%").Scan(&n, &audit)
	if err != nil || n != 3 {
		t.Fatalf("审计事件数 %d，错误 %v", n, err)
	}
	for _, secret := range []string{raw, hashToken(raw), "key_hash"} {
		if strings.Contains(audit, secret) || strings.Contains(string(data), secret) {
			t.Fatal("审计或视图泄露密钥材料")
		}
	}
}

func TestUpdateAPIKeyPermissions(t *testing.T) {
	svc := newGrantService(t)
	ctx := t.Context()
	expires := svc.now().Add(time.Hour)
	view, raw, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "demo", ExpiresAt: &expires})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.db.ExecContext(ctx, `INSERT INTO accounts (id, name, created_at, updated_at)
		VALUES ('other', '其他账号', ?, ?)`, formatTimestamp(svc.now()), formatTimestamp(svc.now())); err != nil {
		t.Fatal(err)
	}
	first := &FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"12", "32"}}
	second := &FileOpsGrant{AccountID: "other", AllowedRootCIDs: []string{"42"}}
	for _, tc := range []struct {
		input APIKeyPermissions
		want  []Scope
		grant *FileOpsGrant
	}{
		{APIKeyPermissions{[]Scope{" OPERATE ", ScopeOperate}, nil}, []Scope{ScopeRead, ScopeOperate}, nil},
		{APIKeyPermissions{[]Scope{ScopeCloudOrganize}, &FileOpsGrant{"demo", []string{"32", "12", "32"}}}, []Scope{ScopeRead, ScopeCloudOrganize}, first},
		{APIKeyPermissions{[]Scope{ScopeCloudOrganize}, second}, []Scope{ScopeRead, ScopeCloudOrganize}, second},
		{APIKeyPermissions{[]Scope{ScopeCloudRecycle}, second}, []Scope{ScopeRead, ScopeCloudRecycle}, second},
		{APIKeyPermissions{[]Scope{ScopeRead}, nil}, []Scope{ScopeRead}, nil},
		{APIKeyPermissions{[]Scope{ScopeRead}, nil}, []Scope{ScopeRead}, nil}, // 重复保存不重复审计
	} {
		before, err := svc.GetAPIKey(ctx, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		got, err := svc.UpdateAPIKeyPermissions(ctx, view.ID, tc.input)
		before.Scopes, before.FileOpsGrant = tc.want, tc.grant
		if err != nil || !reflect.DeepEqual(got, before) {
			t.Fatalf("修改后的元数据不符，got=%+v want=%+v err=%v", got, before, err)
		}
		p, err := svc.ValidateAPIKey(ctx, raw)
		if err != nil || p.APIKeyID != view.ID || !slices.Equal(p.EffectiveScopes(), tc.want) || !reflect.DeepEqual(p.FileOpsGrant, tc.grant) {
			t.Fatalf("原密钥未获得预期权限 %v，错误 %v", tc.want, err)
		}
	}
	var grants, changes int
	var audit string
	err = svc.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM api_key_fileops_grants), count(*),
		group_concat(summary || details_json) FROM audit_events WHERE category = 'security' AND event_type = 'api_key.permissions_updated'`).
		Scan(&grants, &changes, &audit)
	if err != nil || grants != 0 || changes != 5 || !strings.Contains(audit, view.ID) ||
		!strings.Contains(audit, `"fileops_grant_changed":true`) || strings.Contains(audit, raw) || strings.Contains(audit, hashToken(raw)) {
		t.Fatalf("目录绑定清理或审计异常，剩余绑定 %d，事件 %d，错误 %v", grants, changes, err)
	}
	svc.now = func() time.Time { return expires }
	if _, err := svc.UpdateAPIKeyPermissions(ctx, view.ID, APIKeyPermissions{Scopes: []Scope{ScopeOperate}}); !errors.Is(err, ErrAPIKeyInactive) {
		t.Fatalf("不应修改过期密钥，错误 %v", err)
	}
}

func TestUpdateAPIKeyPermissionsRollback(t *testing.T) {
	svc := newGrantService(t)
	ctx := t.Context()
	grant := &FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"12"}}
	before, _, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{Name: "demo", Scopes: []Scope{ScopeCloudOrganize}, FileOpsGrant: grant})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []APIKeyPermissions{
		{}, {Scopes: []Scope{}}, {Scopes: []Scope{"admin"}}, {Scopes: []Scope{ScopeCloudRecycle}},
		{[]Scope{ScopeOperate}, grant},
		{[]Scope{ScopeCloudOrganize}, &FileOpsGrant{"demo", []string{"01"}}},
		{[]Scope{ScopeCloudRecycle}, &FileOpsGrant{"missing", []string{"12"}}},
	} {
		if _, err := svc.UpdateAPIKeyPermissions(ctx, before.ID, in); !errors.Is(err, ErrInvalidInput) && !errors.Is(err, ErrInvalidScope) {
			t.Fatalf("未拒绝非法授权 %+v，错误 %v", in, err)
		}
	}
	if _, err := svc.db.ExecContext(ctx, `CREATE TRIGGER reject_change BEFORE INSERT ON audit_events
		BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateAPIKeyPermissions(ctx, before.ID, APIKeyPermissions{Scopes: []Scope{ScopeRead}}); err == nil || !strings.Contains(err.Error(), "audit unavailable") {
		t.Fatalf("审计故障注入失败，错误 %v", err)
	}
	if got, err := svc.GetAPIKey(ctx, before.ID); err != nil || !reflect.DeepEqual(got, before) {
		t.Fatalf("失败后权限或目录绑定发生变化，错误 %v", err)
	}
}

func TestFileOpsGrantCorruption(t *testing.T) {
	for name, stmt := range map[string]string{
		"missing grant":   "DELETE FROM api_key_fileops_grants",
		"deleted account": "DELETE FROM accounts",
		"empty":           `UPDATE api_key_fileops_grants SET allowed_root_cids_json='[]'`,
		"null":            `UPDATE api_key_fileops_grants SET allowed_root_cids_json='null'`,
		"broken json":     `UPDATE api_key_fileops_grants SET allowed_root_cids_json='['`,
		"invalid CID":     `UPDATE api_key_fileops_grants SET allowed_root_cids_json='["12","-1"]'`,
		"padded root":     `UPDATE api_key_fileops_grants SET allowed_root_cids_json='["00"]'`,
		"leading zero":    `UPDATE api_key_fileops_grants SET allowed_root_cids_json='["12","012"]'`,
		"CID overflow":    `UPDATE api_key_fileops_grants SET allowed_root_cids_json='["12","18446744073709551616"]'`,
		"wrong type":      `UPDATE api_key_fileops_grants SET allowed_root_cids_json='[12]'`,
		"wrong actions":   `UPDATE api_key_fileops_grants SET allowed_actions_json='["recycle","revert"]'`,
		"extra scope":     `UPDATE api_keys SET scopes_json='["cloud_organize","cloud_recycle"]'`,
	} {
		t.Run(name, func(t *testing.T) {
			svc := newGrantService(t)
			ctx := t.Context()
			view, raw, err := svc.CreateAPIKey(ctx, CreateAPIKeyInput{
				Name: "demo", Scopes: []Scope{ScopeCloudOrganize},
				FileOpsGrant: &FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"12"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.db.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ValidateAPIKey(ctx, raw); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("失效绑定应拒绝鉴权，错误 %v", err)
			}
			got, err := svc.GetAPIKey(ctx, view.ID)
			if err != nil || got.Active || got.LastUsedAt != nil || got.FileOpsGrant != nil {
				t.Fatalf("失效密钥状态异常，错误 %v", err)
			}
			if _, err := svc.UpdateAPIKeyPermissions(ctx, view.ID, APIKeyPermissions{Scopes: []Scope{ScopeRead}}); !errors.Is(err, ErrAPIKeyInactive) {
				t.Fatalf("失效绑定不得通过修改权限重新激活，错误 %v", err)
			}
			if _, err := svc.RevokeAPIKey(ctx, view.ID); err != nil {
				t.Fatalf("失效密钥应仍可吊销，错误 %v", err)
			}
		})
	}
}

func TestRequireAnyCloudScope(t *testing.T) {
	svc := newGrantService(t)
	grant := &FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"12"}}
	cloud := []Scope{ScopeCloudOrganize, ScopeCloudRecycle}
	allow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	handler := svc.RequireAnyScope(cloud...)(allow)
	for _, tc := range []struct {
		name string
		p    Principal
		want int
	}{
		{"anonymous", Principal{}, 401},
		{"admin", SessionPrincipal(User{ID: "admin"}), 204},
		{"operate", Principal{Kind: AuthKindAPIKey, Scopes: []Scope{ScopeRead, ScopeOperate}}, 403},
		{"missing grant", Principal{Kind: AuthKindAPIKey, Scopes: cloud}, 403},
		{"missing roots", Principal{Kind: AuthKindAPIKey, Scopes: cloud, FileOpsGrant: &FileOpsGrant{AccountID: "demo"}}, 403},
		{"missing account", Principal{Kind: AuthKindAPIKey, Scopes: cloud, FileOpsGrant: &FileOpsGrant{AllowedRootCIDs: []string{"12"}}}, 403},
		{"organize", Principal{Kind: AuthKindAPIKey, Scopes: []Scope{ScopeCloudOrganize}, FileOpsGrant: grant}, 204},
		{"recycle", Principal{Kind: AuthKindAPIKey, Scopes: []Scope{ScopeCloudRecycle}, FileOpsGrant: grant}, 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			if tc.p.Kind != "" {
				req = req.WithContext(WithPrincipal(req.Context(), tc.p))
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want || (tc.want == 403 && !strings.Contains(rec.Body.String(), `"insufficient_scope"`)) {
				t.Fatalf("状态码 %d，响应 %s", rec.Code, rec.Body.String())
			}
			if tc.p.HasAnyScope() || tc.p.HasAnyScope("*", "admin") {
				t.Fatal("空权限或非法权限不应放行")
			}
		})
	}
}
