// Package config loads the aihelpme daemon configuration: the YAML file
// (AIHELPME_CONFIG or the XDG default) layered with AIHELPME_* environment
// overrides, the unix socket location, and the dotenv credential lookup
// shared by the inference client and the protection probe.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// Config is the daemon's call configuration, loaded from config.yaml at
// startup. The cli never touches it: only aihelpmed talks to the model API.
type Config struct {
	WorkspaceID  string
	Model        string
	SystemPrompt string
	CallTimeout  time.Duration
	QuotaDB      string
	Stream       bool
	AutoModel    bool
	AutoFreeTier bool
}

const configExample = `workspace_id: <百炼 workspace id>
model: deepseek-v4-flash-0731
call_timeout: 10m              # 可选，默认 10m
system_prompt: <回答风格提示词，可留空>
quota_db: <quota 工具的 sqlite 路径，可选，启用 /model 接口与自动切换>
stream: false                  # 可选，true 时提问改为流式输出（重启生效）
auto_model: true               # 可选，额度耗尽自动切换可用模型，默认 true
auto_freetier: true            # 可选，新模型自动开启用完即停，默认 true`

// ConfigPath returns the config file location: $AIHELPME_CONFIG when set,
// otherwise $XDG_CONFIG_HOME/aihelpme/config.yaml (usually
// ~/.config/aihelpme/config.yaml).
func ConfigPath() string {
	if p := os.Getenv("AIHELPME_CONFIG"); p != "" {
		return p
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "aihelpme", "config.yaml")
}

// LoadConfig reads and validates config.yaml. viper layers the sources in
// fixed precedence — defaults, then the file, then AIHELPME_* environment
// variables (AIHELPME_MODEL, AIHELPME_STREAM, AIHELPME_CALL_TIMEOUT, ...),
// so a deployment can override single fields without editing the file.
// Loading stays a startup snapshot: the runtime-switchable model and system
// prompt live in the daemon, and file changes apply on restart. A missing
// or malformed file fails with the path and a minimal example; empty
// workspace_id or model fails with the missing field names.
func LoadConfig() (*Config, error) {
	path := ConfigPath()
	v := viper.New()
	v.SetConfigFile(path)
	v.SetEnvPrefix("AIHELPME")
	v.AutomaticEnv() // AIHELPME_<KEY> overrides the same-named key; unset falls back to the file value
	v.SetDefault("stream", false)
	v.SetDefault("auto_model", true)
	v.SetDefault("auto_freetier", true)
	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("读取配置 %s 失败：%w\n配置需要如下内容：\n%s", path, err, configExample)
	}
	cfg := &Config{
		WorkspaceID:  strings.TrimSpace(v.GetString("workspace_id")),
		Model:        strings.TrimSpace(v.GetString("model")),
		SystemPrompt: strings.TrimSpace(v.GetString("system_prompt")),
		QuotaDB:      strings.TrimSpace(v.GetString("quota_db")),
		Stream:       v.GetBool("stream"),
		AutoModel:    v.GetBool("auto_model"),
		AutoFreeTier: v.GetBool("auto_freetier"),
	}
	// GetDuration 对非法值会静默回 0（等于悄悄去掉超时），这里显式解析保住报错
	t := strings.TrimSpace(v.GetString("call_timeout"))
	if t == "" {
		t = "10m"
	}
	d, err := time.ParseDuration(t)
	if err != nil {
		return nil, fmt.Errorf("配置项 call_timeout 无效（%q）：%w", t, err)
	}
	cfg.CallTimeout = d
	var missing []string
	if cfg.WorkspaceID == "" {
		missing = append(missing, "workspace_id")
	}
	if cfg.Model == "" {
		missing = append(missing, "model")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("配置缺少必填项 %s（%s）", strings.Join(missing, "、"), path)
	}
	return cfg, nil
}

// SocketPath returns the unix socket the daemon listens on:
// $XDG_RUNTIME_DIR/aihelpme.sock, falling back to a per-user file in the
// system temp dir. The runtime location is per-boot and per-user, matching
// the in-memory lifetime of the daemon.
func SocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "aihelpme.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("aihelpme-%d.sock", os.Getuid()))
}

// LookupCredential returns one credential value with fixed precedence: the
// process environment first, then the dotenv-style file at path (KEY=value
// lines, # comments, optional quotes — the same layout systemd's
// EnvironmentFile accepts, so one file serves both readers). An empty
// result means neither source carries the key.
func LookupCredential(key, path string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	v := viper.New()
	v.SetConfigFile(path)
	v.SetConfigType("env")
	if err := v.ReadInConfig(); err != nil {
		return ""
	}
	return strings.TrimSpace(v.GetString(key))
}
