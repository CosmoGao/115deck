package module

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

type stubModule struct {
	meta ModuleMeta
}

func (s stubModule) Meta() ModuleMeta { return s.meta }

func (s stubModule) RegisterRoutes(r chi.Router) {
	r.Get("/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(s.meta.ID))
	})
}

func TestRegistryRegisterCapabilitiesAndRoutes(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(stubModule{meta: ModuleMeta{
		ID:                   "sync",
		Name:                 "Sync",
		Version:              "0.1.0",
		Enabled:              true,
		ProvidedCapabilities: []Capability{CapUpload},
	}}); err != nil {
		t.Fatalf("Register sync failed: %v", err)
	}
	if err := reg.Register(stubModule{meta: ModuleMeta{
		ID:      "sync",
		Name:    "Duplicate",
		Version: "0.1.0",
		Enabled: true,
	}}); err == nil {
		t.Fatalf("expected duplicate module registration error")
	}
	if err := reg.Register(stubModule{meta: ModuleMeta{
		ID:                   "disabled",
		Name:                 "Disabled",
		Version:              "0.1.0",
		Enabled:              false,
		ProvidedCapabilities: []Capability{CapOfflineTask},
	}}); err != nil {
		t.Fatalf("Register disabled module failed: %v", err)
	}

	caps := reg.EnabledCapabilities()
	if len(caps) != 1 || caps[0] != CapUpload {
		t.Fatalf("unexpected enabled capabilities: %+v", caps)
	}

	r := chi.NewRouter()
	reg.MountRoutes(r)

	req := httptest.NewRequest(http.MethodGet, "/modules/sync/ping", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "sync" {
		t.Fatalf("expected 200 'sync', got %d %q", rec.Code, rec.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodGet, "/modules/disabled/ping", nil)
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("expected disabled module route to return 404, got %d", rec2.Code)
	}
}

func TestCapInsightsRegistrationAndEnabledCapabilities(t *testing.T) {
	if CapInsights != "insights" {
		t.Fatalf("expected CapInsights == 'insights', got %q", CapInsights)
	}
	reg := NewRegistry()
	if err := reg.Register(stubModule{meta: ModuleMeta{
		ID:                   "insights",
		Name:                 "盘库与治理",
		Version:              "0.2.0",
		Enabled:              true,
		ProvidedCapabilities: []Capability{CapInsights, CapExportDir},
	}}); err != nil {
		t.Fatalf("Register insights failed: %v", err)
	}
	caps := reg.EnabledCapabilities()
	if len(caps) != 2 || caps[0] != CapExportDir || caps[1] != CapInsights {
		t.Fatalf("expected sorted [export_dir insights], got %+v", caps)
	}
}

func TestCloudFileOpsRequiresEnabledModule(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		reg := NewRegistry()
		if err := reg.Register(stubModule{meta: ModuleMeta{ID: "fileops", Enabled: enabled, ProvidedCapabilities: []Capability{CapCloudFileOps}}}); err != nil {
			t.Fatal(err)
		}
		caps := reg.EnabledCapabilities()
		if enabled && (len(caps) != 1 || caps[0] != "cloud_fileops") || !enabled && len(caps) != 0 {
			t.Errorf("enabled=%v caps=%v", enabled, caps)
		}
	}
}
