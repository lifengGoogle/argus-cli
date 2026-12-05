// Package credential 实现 CLI 凭据管理（T1.2 / ADR-3 / AC-13）：
// 解析优先级：环境变量（Headless）→ OS Keychain（macOS security / Linux secret-tool）。
// 硬红线：严禁将 agent_token 或 user_token 降级写入任何明文文件（credentials.json 不存在）。
// ~/.config/argus-cli/config.json（0600）仅存放非敏感配置（gateway_url 与证书路径）。
package credential

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	EnvGatewayURL  = "ARGUS_GATEWAY_URL"
	EnvAgentToken  = "ARGUS_AGENT_TOKEN"
	EnvUserToken   = "ARGUS_USER_TOKEN"
	EnvClientCert  = "ARGUS_CLIENT_CERT"
	EnvClientKey   = "ARGUS_CLIENT_KEY"
	EnvCAFile      = "ARGUS_CA_FILE"
	EnvInsecure    = "ARGUS_INSECURE"
	EnvConfigDir   = "ARGUS_CONFIG_DIR"

	keyringService   = "enterprise-argus-cli"
	keyAgentToken    = "agent_token"
	keyUserToken     = "user_token"
	keyRefreshToken  = "refresh_token"
)

var (
	ErrNotFound         = errors.New("凭据未找到")
	ErrKeyringUnavail   = errors.New("系统密钥链不可用（已按安全策略禁止降级明文文件）")
	ErrConfigBadPerm    = errors.New("本地配置文件权限过宽，必须为 0600")
)

// Keyring 抽象系统密钥链（生产用 OS 原生命令，零 CGo；单测注入内存替身）。
type Keyring interface {
	Get(service, account string) (string, error)
	Set(service, account, secret string) error
	Delete(service, account string) error
}

// Config 是 config.json 载体，严禁包含任何令牌字段。
type Config struct {
	GatewayURL    string `json:"gateway_url"`
	ClientCert    string `json:"client_cert,omitempty"`
	ClientKey     string `json:"client_key,omitempty"`
	CAFile        string `json:"ca_file,omitempty"`
	AllowInsecure bool   `json:"allow_insecure,omitempty"`
}

// Resolved 是供传输层使用的已解析凭据。
type Resolved struct {
	GatewayURL    string
	AgentToken    string
	UserToken     string
	ClientCert    string
	ClientKey     string
	CAFile        string
	AllowInsecure bool
	Mode          string // "headless" | "keychain" | "mixed"
	AgentSource   string // "env" | "keychain" | "none"
	UserSource    string // "env" | "keychain" | "none"
}

// Store 封装配置目录与密钥链。
type Store struct {
	ConfigDir string
	Ring      Keyring
	Getenv    func(string) string
}

// DefaultStore 返回默认存储（~/.config/argus-cli + OS 原生密钥链）。
func DefaultStore() *Store {
	dir := os.Getenv(EnvConfigDir)
	if dir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, ".config", "argus-cli")
		}
	}
	return &Store{ConfigDir: dir, Ring: osKeyring{}, Getenv: os.Getenv}
}

func (s *Store) getenv(k string) string {
	if s.Getenv != nil {
		return s.Getenv(k)
	}
	return os.Getenv(k)
}

func (s *Store) configPath() string { return filepath.Join(s.ConfigDir, "config.json") }

// CachePath 返回 tools 缓存文件路径（仅存工具 schema，不含敏感凭据）。
func (s *Store) CachePath() string { return filepath.Join(s.ConfigDir, "tools-cache.json") }

// LoadConfig 读取非敏感 config.json；若文件存在且权限宽于 0600 则拒绝读取。
func (s *Store) LoadConfig() (*Config, error) {
	p := s.configPath()
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, ErrConfigBadPerm
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("config.json 解析失败: %w", err)
	}
	return &c, nil
}

// SaveConfig 仅保存非敏感连接配置（0600）。
func (s *Store) SaveConfig(c *Config) error {
	if err := os.MkdirAll(s.ConfigDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.configPath(), b, 0o600)
}

// IsHeadless 报告当前是否由环境变量完整提供了认证凭据。
func (s *Store) IsHeadless() bool {
	return s.getenv(EnvAgentToken) != "" && s.getenv(EnvUserToken) != ""
}

// Resolve 按 env → Keychain 顺序解析完整连接与认证信息；存在 env 时不触碰 Keychain。
func (s *Store) Resolve() (*Resolved, error) {
	cfg, err := s.LoadConfig()
	if err != nil {
		return nil, err
	}
	r := &Resolved{
		GatewayURL:    firstNonEmpty(s.getenv(EnvGatewayURL), cfg.GatewayURL),
		ClientCert:    firstNonEmpty(s.getenv(EnvClientCert), cfg.ClientCert),
		ClientKey:     firstNonEmpty(s.getenv(EnvClientKey), cfg.ClientKey),
		CAFile:        firstNonEmpty(s.getenv(EnvCAFile), cfg.CAFile),
		AllowInsecure: cfg.AllowInsecure || s.getenv(EnvInsecure) == "1" || strings.EqualFold(s.getenv(EnvInsecure), "true"),
		AgentSource:   "none",
		UserSource:    "none",
	}
	if tok := s.getenv(EnvAgentToken); tok != "" {
		r.AgentToken = tok
		r.AgentSource = "env"
	} else if s.Ring != nil {
		if tok, kerr := s.Ring.Get(keyringService, keyAgentToken); kerr == nil && tok != "" {
			r.AgentToken = tok
			r.AgentSource = "keychain"
		}
	}
	if tok := s.getenv(EnvUserToken); tok != "" {
		r.UserToken = tok
		r.UserSource = "env"
	} else if s.Ring != nil {
		if tok, kerr := s.Ring.Get(keyringService, keyUserToken); kerr == nil && tok != "" {
			r.UserToken = tok
			r.UserSource = "keychain"
		}
	}
	switch {
	case r.AgentSource == "env" && r.UserSource == "env":
		r.Mode = "headless"
	case r.AgentSource == "keychain" && r.UserSource == "keychain":
		r.Mode = "keychain"
	case r.AgentSource != "none" || r.UserSource != "none":
		r.Mode = "mixed"
	default:
		r.Mode = "unauthenticated"
	}
	return r, nil
}

// SaveTokens 将令牌存入 OS Keychain（严禁落明文文件，ADR-3）。
func (s *Store) SaveTokens(agentToken, userToken string) error {
	if s.Ring == nil {
		return ErrKeyringUnavail
	}
	if agentToken != "" {
		if err := s.Ring.Set(keyringService, keyAgentToken, agentToken); err != nil {
			return fmt.Errorf("%w: %v", ErrKeyringUnavail, err)
		}
	}
	if userToken != "" {
		if err := s.Ring.Set(keyringService, keyUserToken, userToken); err != nil {
			return fmt.Errorf("%w: %v", ErrKeyringUnavail, err)
		}
	}
	return nil
}

// Clear 清除 Keychain 条目与本地缓存文件（auth logout）。
func (s *Store) Clear() error {
	if s.Ring != nil {
		_ = s.Ring.Delete(keyringService, keyAgentToken)
		_ = s.Ring.Delete(keyringService, keyUserToken)
		_ = s.Ring.Delete(keyringService, keyRefreshToken)
	}
	_ = os.Remove(s.CachePath())
	_ = os.Remove(s.configPath())
	return nil
}

// InspectJWTClaims 仅做本地展示用解码（不验签，供 auth status 展示 user 与 expires_at，绝不输出明文 token）。
func InspectJWTClaims(jwt string) (sub string, expiresAt string) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return "", ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return "", ""
	}
	sub, _ = claims["sub"].(string)
	if exp, ok := claims["exp"].(float64); ok && exp > 0 {
		expiresAt = time.Unix(int64(exp), 0).Format(time.RFC3339)
	}
	return sub, expiresAt
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// osKeyring 通过操作系统原生工具访问密钥链（ponytail: 零 CGo、零三方依赖）。
type osKeyring struct{}

func (osKeyring) Get(service, account string) (string, error) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("security", "find-generic-password", "-s", service, "-a", account, "-w").Output()
		if err != nil {
			return "", ErrNotFound
		}
		return strings.TrimRight(string(out), "\r\n"), nil
	case "linux":
		out, err := exec.Command("secret-tool", "lookup", "service", service, "account", account).Output()
		if err != nil {
			return "", ErrNotFound
		}
		return strings.TrimRight(string(out), "\r\n"), nil
	default:
		return "", ErrKeyringUnavail
	}
}

func (osKeyring) Set(service, account, secret string) error {
	switch runtime.GOOS {
	case "darwin":
		// -U 更新已存在条目；注意避免把密码传进命令行参数暴露给 ps，走 stdin（-i 交互或先删后写，macOS security 无直接 -w stdin，用 -w 时仅限交互 login）
		// ponytail: 生产可换 go-keyring 直接调 Security.framework API，避免短时 argv 可见
		cmd := exec.Command("security", "add-generic-password", "-U", "-s", service, "-a", account, "-w", secret)
		return cmd.Run()
	case "linux":
		cmd := exec.Command("secret-tool", "store", "--label", service+"/"+account, "service", service, "account", account)
		cmd.Stdin = bytes.NewBufferString(secret)
		return cmd.Run()
	default:
		return ErrKeyringUnavail
	}
}

func (osKeyring) Delete(service, account string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("security", "delete-generic-password", "-s", service, "-a", account).Run()
	case "linux":
		return exec.Command("secret-tool", "clear", "service", service, "account", account).Run()
	default:
		return ErrKeyringUnavail
	}
}
