package config

import (
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Load defaults failed: %v", err)
	}
	if cfg.DataDir != DefaultDataDir {
		t.Fatalf("expected DataDir %q, got %q", DefaultDataDir, cfg.DataDir)
	}
	if DefaultDownloadDir != "/downloads" {
		t.Fatalf("expected DefaultDownloadDir %q, got %q", "/downloads", DefaultDownloadDir)
	}
	if cfg.DownloadDir != "" {
		t.Fatalf("expected DownloadDir to be empty by default (opt-in), got %q", cfg.DownloadDir)
	}
	if cfg.ListenAddr != DefaultListenAddr {
		t.Fatalf("expected ListenAddr %q, got %q", DefaultListenAddr, cfg.ListenAddr)
	}
	if cfg.AllowInsecureHTTP {
		t.Fatalf("expected AllowInsecureHTTP false by default")
	}
	if cfg.ShutdownTimeout != DefaultShutdownTimeout {
		t.Fatalf("expected ShutdownTimeout %v, got %v", DefaultShutdownTimeout, cfg.ShutdownTimeout)
	}
	if cfg.HealthcheckURL() != "http://127.0.0.1:8115/api/v1/health" {
		t.Fatalf("unexpected HealthcheckURL: %s", cfg.HealthcheckURL())
	}
}

func TestLoadCustomValues(t *testing.T) {
	env := map[string]string{
		"DECK_DATA_DIR":            "/var/lib/115deck",
		"DECK_DOWNLOAD_DIR":        "  /downloads  ",
		"DECK_LISTEN_ADDR":         "0.0.0.0:9115",
		"DECK_ALLOW_INSECURE_HTTP": "true",
		"DECK_ADMIN_USER":          "admin",
		"DECK_ADMIN_PASSWORD":      "strong-password-123",
		"DECK_SHUTDOWN_TIMEOUT":    "30s",
		"DECK_LOG_LEVEL":           "debug",
	}
	cfg, err := Load(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("Load custom failed: %v", err)
	}
	if cfg.DataDir != "/var/lib/115deck" || cfg.DownloadDir != "/downloads" || !cfg.AllowInsecureHTTP || cfg.ShutdownTimeout != 30*time.Second || cfg.LogLevel != "debug" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.HealthcheckURL() != "http://127.0.0.1:9115/api/v1/health" {
		t.Fatalf("unexpected HealthcheckURL: %s", cfg.HealthcheckURL())
	}
}

func TestLoadValidationErrors(t *testing.T) {
	_, err := Load(func(k string) (string, bool) {
		if k == "DECK_ADMIN_USER" {
			return "admin", true
		}
		return "", false
	})
	if err == nil {
		t.Fatalf("expected error when only DECK_ADMIN_USER is set")
	}

	_, err = Load(func(k string) (string, bool) {
		if k == "DECK_ALLOW_INSECURE_HTTP" {
			return "not-a-bool", true
		}
		return "", false
	})
	if err == nil {
		t.Fatalf("expected error for invalid DECK_ALLOW_INSECURE_HTTP")
	}
}

func TestCloudFileOpsOptIn(t *testing.T) {
	for _, tc := range []struct {
		value         string
		want, invalid bool
	}{
		{"", false, false}, {"  ", false, false}, {"true", true, false}, {"false", false, false}, {"maybe", false, true},
	} {
		cfg, err := Load(func(k string) (string, bool) { return tc.value, k == "DECK_ENABLE_CLOUD_FILEOPS" && tc.value != "" })
		if (err != nil) != tc.invalid || cfg.EnableCloudFileOps != tc.want {
			t.Errorf("%q: enabled=%v err=%v", tc.value, cfg.EnableCloudFileOps, err)
		}
	}
}
