package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultDataDir         = "/data"
	DefaultDownloadDir     = "/downloads"
	DefaultListenAddr      = ":8115"
	DefaultShutdownTimeout = 15 * time.Second
	DefaultLogLevel        = "info"
)

// Config 保存 115Deck 服务端运行时配置。
type Config struct {
	DataDir            string
	DownloadDir        string
	ListenAddr         string
	MasterKey          string
	AllowInsecureHTTP  bool
	EnableCloudFileOps bool
	AdminUser          string
	AdminPassword      string
	ShutdownTimeout    time.Duration
	LogLevel           string
}

// LoadFromEnv 从环境变量加载并校验配置。
func LoadFromEnv() (Config, error) {
	return Load(os.LookupEnv)
}

// Load 使用指定的环境变量查找函数加载并校验配置，便于单元测试。
func Load(lookup func(string) (string, bool)) (Config, error) {
	cfg := Config{
		DataDir:         DefaultDataDir,
		ListenAddr:      DefaultListenAddr,
		ShutdownTimeout: DefaultShutdownTimeout,
		LogLevel:        DefaultLogLevel,
	}

	if v, ok := lookup("DECK_DATA_DIR"); ok && strings.TrimSpace(v) != "" {
		cfg.DataDir = strings.TrimSpace(v)
	}
	// DECK_DOWNLOAD_DIR 采用显式 opt-in 策略：未配置或仅为空白时保持空字符串，默认禁用下载落盘。
	if v, ok := lookup("DECK_DOWNLOAD_DIR"); ok {
		cfg.DownloadDir = strings.TrimSpace(v)
	}
	if v, ok := lookup("DECK_LISTEN_ADDR"); ok && strings.TrimSpace(v) != "" {
		cfg.ListenAddr = strings.TrimSpace(v)
	}
	if v, ok := lookup("DECK_MASTER_KEY"); ok {
		cfg.MasterKey = strings.TrimSpace(v)
	}
	if v, ok := lookup("DECK_ALLOW_INSECURE_HTTP"); ok && strings.TrimSpace(v) != "" {
		parsed, err := parseBool(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("invalid DECK_ALLOW_INSECURE_HTTP %q: %w", v, err)
		}
		cfg.AllowInsecureHTTP = parsed
	}
	if v, ok := lookup("DECK_ENABLE_CLOUD_FILEOPS"); ok && strings.TrimSpace(v) != "" {
		parsed, err := parseBool(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("invalid DECK_ENABLE_CLOUD_FILEOPS: %w", err)
		}
		cfg.EnableCloudFileOps = parsed
	}
	if v, ok := lookup("DECK_ADMIN_USER"); ok {
		cfg.AdminUser = strings.TrimSpace(v)
	}
	if v, ok := lookup("DECK_ADMIN_PASSWORD"); ok {
		cfg.AdminPassword = v
	}
	if v, ok := lookup("DECK_SHUTDOWN_TIMEOUT"); ok && strings.TrimSpace(v) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("invalid DECK_SHUTDOWN_TIMEOUT %q: must be positive duration", v)
		}
		cfg.ShutdownTimeout = d
	}
	if v, ok := lookup("DECK_LOG_LEVEL"); ok && strings.TrimSpace(v) != "" {
		lvl := strings.ToLower(strings.TrimSpace(v))
		switch lvl {
		case "debug", "info", "warn", "error":
			cfg.LogLevel = lvl
		default:
			return Config{}, fmt.Errorf("invalid DECK_LOG_LEVEL %q: must be debug, info, warn, or error", v)
		}
	}

	if (cfg.AdminUser == "") != (cfg.AdminPassword == "") {
		return Config{}, fmt.Errorf("DECK_ADMIN_USER and DECK_ADMIN_PASSWORD must both be set or both be empty")
	}

	return cfg, nil
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return strconv.ParseBool(v)
	}
}

// DBPath 返回 SQLite 数据库文件路径。
func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "115deck.db")
}

// LockPath 返回进程级文件锁路径。
func (c Config) LockPath() string {
	return filepath.Join(c.DataDir, "115deck.lock")
}

// MasterKeyPath 返回自动生成的主密钥文件路径。
func (c Config) MasterKeyPath() string {
	return filepath.Join(c.DataDir, ".master.key")
}

// AuthStateBackupPath 返回指定账号的应急密文备份文件路径。
func (c Config) AuthStateBackupPath(accountID string) string {
	return filepath.Join(c.DataDir, fmt.Sprintf("auth_state.%s.enc", accountID))
}

// HealthcheckURL 根据 ListenAddr 生成本机健康检查探测地址。
func (c Config) HealthcheckURL() string {
	host, port, err := net.SplitHostPort(c.ListenAddr)
	if err != nil || port == "" {
		return "http://127.0.0.1:8115/api/v1/health"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s/api/v1/health", net.JoinHostPort(host, port))
}
