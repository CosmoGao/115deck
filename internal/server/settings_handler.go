package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/risk"
)

const (
	globalSettingsKey  = "global_settings"
	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

// GlobalSettings 存储于 app_settings 表的全局风控默认阈值与界面偏好。
type GlobalSettings struct {
	RiskRequestsPerSecond     float64 `json:"risk_requests_per_second"`
	RiskBurst                 int     `json:"risk_burst"`
	DefaultFileIntervalMS     int     `json:"default_file_interval_ms"`
	DefaultJitterMS           int     `json:"default_jitter_ms"`
	SmallFileDensityThreshold int     `json:"small_file_density_threshold"`
	Theme                     string  `json:"theme"` // "light" | "dark" | "system"
}

// DefaultGlobalSettings 返回安全保守的低风控默认阈值。
func DefaultGlobalSettings() GlobalSettings {
	return GlobalSettings{
		RiskRequestsPerSecond:     risk.DefaultRequestsPerSecond,
		RiskBurst:                 risk.DefaultBurst,
		DefaultFileIntervalMS:     int(risk.DefaultFileInterval / time.Millisecond),
		DefaultJitterMS:           int(risk.DefaultFileJitter / time.Millisecond),
		SmallFileDensityThreshold: 500,
		Theme:                     "light",
	}
}

// LoadGlobalSettings 从 app_settings 读取全局配置，缺省字段自动回退默认值。
func LoadGlobalSettings(ctx context.Context, database *db.DB) (GlobalSettings, error) {
	cfg := DefaultGlobalSettings()
	if database == nil {
		return cfg, nil
	}
	var raw string
	err := database.QueryRowContext(ctx, `SELECT value_json FROM app_settings WHERE key = ?`, globalSettingsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("load global settings: %w", err)
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return DefaultGlobalSettings(), nil
	}
	if cfg.RiskRequestsPerSecond <= 0 {
		cfg.RiskRequestsPerSecond = risk.DefaultRequestsPerSecond
	}
	if cfg.RiskBurst <= 0 {
		cfg.RiskBurst = risk.DefaultBurst
	}
	if cfg.SmallFileDensityThreshold <= 0 {
		cfg.SmallFileDensityThreshold = 500
	}
	if cfg.Theme == "" {
		cfg.Theme = "light"
	}
	return cfg, nil
}

// SaveGlobalSettings 持久化全局配置至 app_settings 表。
func SaveGlobalSettings(ctx context.Context, database *db.DB, cfg GlobalSettings) error {
	if database == nil {
		return errors.New("database is not initialized")
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	nowStr := time.Now().UTC().Format(utcTimestampLayout)
	_, err = database.ExecContext(ctx, `
		INSERT INTO app_settings (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value_json = excluded.value_json,
			updated_at = excluded.updated_at`,
		globalSettingsKey, string(encoded), nowStr,
	)
	return err
}

type updateSettingsRequest struct {
	RiskRequestsPerSecond     *float64 `json:"risk_requests_per_second,omitempty"`
	RiskBurst                 *int     `json:"risk_burst,omitempty"`
	DefaultFileIntervalMS     *int     `json:"default_file_interval_ms,omitempty"`
	DefaultJitterMS           *int     `json:"default_jitter_ms,omitempty"`
	SmallFileDensityThreshold *int     `json:"small_file_density_threshold,omitempty"`
	Theme                     *string  `json:"theme,omitempty"`
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := LoadGlobalSettings(r.Context(), s.opts.DB)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to load settings")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": cfg,
		"system": map[string]any{
			"allow_insecure_http": s.opts.Config.AllowInsecureHTTP,
		},
	})
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req updateSettingsRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}
	cfg, err := LoadGlobalSettings(r.Context(), s.opts.DB)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to load current settings")
		return
	}

	if req.RiskRequestsPerSecond != nil {
		if *req.RiskRequestsPerSecond <= 0 || *req.RiskRequestsPerSecond > 20 {
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "risk_requests_per_second must be in (0, 20]")
			return
		}
		cfg.RiskRequestsPerSecond = *req.RiskRequestsPerSecond
	}
	if req.RiskBurst != nil {
		if *req.RiskBurst < 1 || *req.RiskBurst > 50 {
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "risk_burst must be between 1 and 50")
			return
		}
		cfg.RiskBurst = *req.RiskBurst
	}
	if req.DefaultFileIntervalMS != nil {
		if *req.DefaultFileIntervalMS < 0 || *req.DefaultFileIntervalMS > 300000 {
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "default_file_interval_ms must be between 0 and 300000")
			return
		}
		cfg.DefaultFileIntervalMS = *req.DefaultFileIntervalMS
	}
	if req.DefaultJitterMS != nil {
		if *req.DefaultJitterMS < 0 || *req.DefaultJitterMS > 60000 {
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "default_jitter_ms must be between 0 and 60000")
			return
		}
		cfg.DefaultJitterMS = *req.DefaultJitterMS
	}
	if req.SmallFileDensityThreshold != nil {
		if *req.SmallFileDensityThreshold < 10 || *req.SmallFileDensityThreshold > 100000 {
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "small_file_density_threshold must be between 10 and 100000")
			return
		}
		cfg.SmallFileDensityThreshold = *req.SmallFileDensityThreshold
	}
	if req.Theme != nil {
		theme := strings.ToLower(strings.TrimSpace(*req.Theme))
		switch theme {
		case "light", "dark", "system":
			cfg.Theme = theme
		default:
			writeAPIError(w, http.StatusBadRequest, "invalid_input", "theme must be light, dark, or system")
			return
		}
	}

	if err := SaveGlobalSettings(r.Context(), s.opts.DB, cfg); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to save settings")
		return
	}

	// 热更新运行中的全局风控守卫与扫描密度阈值。
	if s.opts.RiskGuard != nil {
		s.opts.RiskGuard.UpdateConfig(
			cfg.RiskRequestsPerSecond,
			cfg.RiskBurst,
			time.Duration(cfg.DefaultFileIntervalMS)*time.Millisecond,
			time.Duration(cfg.DefaultJitterMS)*time.Millisecond,
		)
	}
	if s.opts.OnDensityThreshold != nil {
		s.opts.OnDensityThreshold(cfg.SmallFileDensityThreshold)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"settings": cfg,
		"system": map[string]any{
			"allow_insecure_http": s.opts.Config.AllowInsecureHTTP,
		},
	})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if s.opts.Auth == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "auth_unavailable", "auth service is not configured")
		return
	}
	user, ok := authweb.UserFromContext(r.Context())
	if !ok {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}

	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON request body")
		return
	}

	var keepToken string
	if c, err := r.Cookie(authweb.SessionCookieName); err == nil {
		keepToken = c.Value
	}

	if err := s.opts.Auth.ChangePassword(r.Context(), user.ID, req.CurrentPassword, req.NewPassword, keepToken); err != nil {
		switch {
		case errors.Is(err, authweb.ErrInvalidCredentials):
			writeAPIError(w, http.StatusBadRequest, "invalid_current_password", "current password is incorrect")
		case errors.Is(err, authweb.ErrInvalidInput):
			writeAPIError(w, http.StatusBadRequest, "invalid_input", err.Error())
		default:
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to change password")
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
