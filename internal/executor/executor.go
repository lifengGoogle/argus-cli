// Package executor 是日志服务器侧受控执行代理（边界 3）。
// 二期（S-1/ADR-14）：devices 从「单值路径查表」升级为「接入端点 access profile」，
// 兼容一期字符串简写；access 枚举 fail-fast，不降级（未知枚举 = 启动失败）。
package executor

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lifengGoogle/argus-cli/internal/executor/safepath"
	"github.com/lifengGoogle/argus-cli/internal/executor/source"
	"github.com/lifengGoogle/argus-cli/internal/executor/source/local"
	"github.com/lifengGoogle/argus-cli/internal/executor/source/ssh"
)

// DefaultMaxLineBytes 是单行长度上限（超出按 1 条格式错误计，AC-11）。
const DefaultMaxLineBytes = 1 << 20

// Config 是 executor.yaml 载体。
type Config struct {
	Listen       string                  `yaml:"listen"`
	BaseDir      string                  `yaml:"base_dir"`
	Devices      map[string]DeviceProfile `yaml:"devices"`
	Workers      int                     `yaml:"workers"`
	MaxLineBytes int64                   `yaml:"max_line_bytes"`
	TLSCert      string                  `yaml:"tls_cert"`
	TLSKey       string                  `yaml:"tls_key"`
	TLSCA        string                  `yaml:"tls_client_ca"`
	ClientCN     string                  `yaml:"tls_client_cn"`
}

// DeviceProfile 是单设备接入端点（ADR-14）。字符串简写 = local（兼容一期）。
type DeviceProfile struct {
	Access string `yaml:"access"` // local | ssh（构建期校验；db/http 未实现 → 拒绝启动）

	// local: 相对 base_dir；ssh: 相对 root（两种接入共用 path 键，ADR-14）
	Path string `yaml:"path"`

	// ssh
	Host             string `yaml:"host"`
	Port             int    `yaml:"port"`
	User             string `yaml:"user"`
	Root             string `yaml:"root"` // 远端允许根（绝对路径）
	IdentityFile     string `yaml:"identity_file"`
	HostKeySHA256    string `yaml:"host_key_sha256"`
	ConnectTimeoutMS int    `yaml:"connect_timeout_ms"`
	MaxConns         int    `yaml:"max_conns"`
	TrustRemoteMtime *bool  `yaml:"trust_remote_mtime,omitempty"`

	Via *ViaProfile `yaml:"via,omitempty"` // 1 层跳板（硬上限）
}

// ViaProfile 是 1 层跳板/堡垒机描述（ADR-18/ADR-20）。
type ViaProfile struct {
	Mode          string `yaml:"mode"` // direct（默认）| bastion-api（待 Q-5a，fail-fast）
	Host          string `yaml:"host"`
	Port          int    `yaml:"port"`
	User          string `yaml:"user"`
	IdentityFile  string `yaml:"identity_file"`
	HostKeySHA256 string `yaml:"host_key_sha256"`
	MaxConns      int    `yaml:"max_conns"`
	APIEndpoint   string `yaml:"api_endpoint"` // bastion-api
	TokenFile     string `yaml:"token_file"`   // bastion-api
	Target        string `yaml:"target"`       // bastion-api 直取目标
}

// UnmarshalYAML 兼容一期字符串简写（S-1/AC-19）。
func (p *DeviceProfile) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		p.Access = source.AccessLocal
		p.Path = node.Value
		return nil
	}
	type raw DeviceProfile
	var r raw
	if err := node.Decode(&r); err != nil {
		return err
	}
	*p = DeviceProfile(r)
	return nil
}

// Load 读取并全量校验 executor.yaml（启动期校验清单 = PHASE2-DESIGN §4.3）。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: YAML 解析失败: %w", path, err)
	}
	var errs []error
	fail := func(format string, a ...any) {
		errs = append(errs, fmt.Errorf("executor.yaml: "+format, a...))
	}
	if c.Listen == "" {
		fail("listen 不能为空")
	}
	if c.BaseDir == "" {
		fail("base_dir 不能为空")
	}
	if len(c.Devices) == 0 {
		fail("devices 不能为空")
	}
	if c.Workers < 1 {
		c.Workers = 4 // 默认有界并发池
	}
	if c.MaxLineBytes <= 0 {
		c.MaxLineBytes = DefaultMaxLineBytes
	}
	if (c.TLSCert == "") != (c.TLSKey == "") {
		fail("tls_cert 与 tls_key 必须同时提供")
	}
	if c.TLSCert != "" && c.TLSCA == "" {
		fail("启用 mTLS 时 tls_client_ca 必填（仅放行网关证书）")
	}
	if c.TLSCert != "" && c.ClientCN == "" {
		fail("启用 mTLS 时 tls_client_cn 必填")
	}

	// ---- devices：逐设备校验（§4.3 清单）----
	totalConns := 0
	for dev, p := range c.Devices {
		if !safepath.ValidDeviceName(dev) {
			fail("devices.%q 设备名非法", dev)
			continue
		}
		switch p.Access {
		case source.AccessLocal:
			validateLocal(&errs, fail, &c, dev, p)
		case source.AccessSSH:
			totalConns += validateSSH(&errs, fail, dev, p, c.Workers)
		default:
			// §4.2：未知枚举 fail-fast 不降级（静默降级会变成「查询成功但结果为空」的隐形故障）
			fail("devices.%q: access %q 不受支持（仅 local | ssh；db/http 为接口预留）", dev, p.Access)
		}
	}
	if totalConns > c.Workers {
		fail("所有设备 max_conns 之和（%d）不得超过 workers（%d），否则池内排队", totalConns, c.Workers)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &c, nil
}

func validateLocal(errs *[]error, fail func(string, ...any), c *Config, dev string, p DeviceProfile) {
	if p.Path == "" {
		fail("devices.%q: path 不能为空", dev)
		return
	}
	if _, rerr := safepath.Resolve(c.DevicesAsStrings(), c.BaseDir, dev); rerr != nil {
		fail("devices.%q 解析越出 base_dir: %v", dev, rerr)
	}
}

func validateSSH(errs *[]error, fail func(string, ...any), dev string, p DeviceProfile, workers int) int {
	conns := 1
	if p.Host == "" || !validHostCharset(p.Host) || len(p.Host) > 253 {
		fail("devices.%q: host 非空且仅允许 [A-Za-z0-9.:-]，长度 ≤ 253", dev)
	}
	if p.Port == 0 {
		p.Port = 22
	}
	if p.Port < 1 || p.Port > 65535 {
		fail("devices.%q: port 必须 1..65535", dev)
	}
	if !validUserCharset(p.User) {
		fail("devices.%q: user 仅允许 [a-z_][a-z0-9_-]{0,31}（防 -oProxyCommand 形态）", dev)
	}
	if !validRemotePath(p.Root) || !strings.HasPrefix(p.Root, "/") {
		fail("devices.%q: root 必须是绝对路径且仅含 [A-Za-z0-9._/-]，无 .. 段", dev)
	}
	if !validRemotePath(p.Path) || strings.HasPrefix(p.Path, "/") {
		fail("devices.%q: path 必须是相对 root 的路径且仅含 [A-Za-z0-9._/-]", dev)
	}
	merged := p.Root + "/" + p.Path
	if !validRemotePath(merged) {
		fail("devices.%q: root+path 合并后越界", dev)
	}
	if p.IdentityFile == "" {
		fail("devices.%q: identity_file 必填", dev)
	} else if err := checkIdentityFile(p.IdentityFile); err != nil {
		fail("devices.%q: %v", dev, err)
	}
	if p.HostKeySHA256 == "" {
		// 二期不做 TOFU：指纹必须显式录入（R-6）；known_hosts 形态留待 Q-2 SSH CA 结论
		fail("devices.%q: host_key_sha256 必填（禁止 StrictHostKeyChecking=no）", dev)
	}
	if p.MaxConns == 0 {
		p.MaxConns = 1
	}
	if p.MaxConns < 1 || p.MaxConns > workers {
		fail("devices.%q: max_conns 必须 1..workers(%d)", dev, workers)
	}
	conns = p.MaxConns

	if p.Via == nil {
		return conns
	}
	v := p.Via
	if len(v.Mode) == 0 {
		v.Mode = "direct"
	}
	switch v.Mode {
	case "direct":
		if v.Host == "" || !validHostCharset(v.Host) || len(v.Host) > 253 {
			fail("devices.%q: via.host 非法", dev)
		}
		if v.Port == 0 {
			v.Port = 22
		}
		if !validUserCharset(v.User) {
			fail("devices.%q: via.user 非法", dev)
		}
		if v.IdentityFile == "" {
			fail("devices.%q: via.identity_file 必填", dev)
		} else if err := checkIdentityFile(v.IdentityFile); err != nil {
			fail("devices.%q: via %v", dev, err)
		}
		if v.IdentityFile != "" && v.IdentityFile == p.IdentityFile {
			// §4.3：跳板与目标机禁止共用同一把私钥
			fail("devices.%q: 跳板与目标机不得共用 identity_file", dev)
		}
		if v.HostKeySHA256 == "" {
			fail("devices.%q: 跳板 host_key_sha256 必填（跳板同样是 MITM 入口）", dev)
		}
		if v.MaxConns == 0 {
			v.MaxConns = 4
		}
		if v.MaxConns < 1 || v.MaxConns > workers {
			fail("devices.%q: via.max_conns 必须 1..workers(%d)", dev, workers)
		}
	case "bastion-api":
		// ADR-20 / Q-5a：堡垒机协议后期提供——配置层 fail-fast 占位，绝不静默降级
		fail("devices.%q: via.mode=bastion-api 待堡垒机协议（Q-5a）提供后启用，当前拒绝启动", dev)
	default:
		fail("devices.%q: via.mode 仅支持 direct | bastion-api", dev)
	}
	return conns
}

func validateLocalPathCharset(p string) bool { return validRemotePath(p) }

func checkIdentityFile(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("identity_file 不可读: %v", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		// §4.3：权限严格 0600（同 SSH 自身 Bad permissions 语义，AC-23）
		return fmt.Errorf("identity_file 权限必须 0600，实际 %v", fi.Mode().Perm())
	}
	return nil
}

// DevicesAsStrings 导出一期兼容视图（safepath 查表用，仅含 local 设备）。
func (c *Config) DevicesAsStrings() map[string]string {
	out := make(map[string]string, len(c.Devices))
	for dev, p := range c.Devices {
		if p.Access == source.AccessLocal {
			out[dev] = p.Path
		}
	}
	return out
}

// sshOptions 把已校验的 DeviceProfile 转为 ssh.Source 接入参数（S-4/S-5）。
func sshOptions(dev string, p DeviceProfile) ssh.Options {
	timeout := time.Duration(p.ConnectTimeoutMS) * time.Millisecond
	o := ssh.Options{
		Device:         dev,
		Host:           p.Host,
		Port:           p.Port,
		User:           p.User,
		IdentityFile:   p.IdentityFile,
		HostKeySHA256:  p.HostKeySHA256,
		ConnectTimeout: timeout,
		MaxConns:       p.MaxConns,
	}
	if p.Via != nil {
		o.Via = &ssh.ViaOptions{
			Host:          p.Via.Host,
			Port:          p.Via.Port,
			User:          p.Via.User,
			IdentityFile:  p.Via.IdentityFile,
			HostKeySHA256: p.Via.HostKeySHA256,
			MaxConns:      p.Via.MaxConns,
		}
	}
	return o
}

// ---- 字符集白名单（手写字节循环，executor 禁 regexp 红线延续）----

func validHostCharset(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

func validUserCharset(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	if !(s[0] >= 'a' && s[0] <= 'z' || s[0] == '_') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

func validRemotePath(s string) bool {
	if s == "" {
		return false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '/', c == '-':
		default:
			return false
		}
	}
	return true
}

// BuildRegistry 依据配置构建 Source 注册表（S-2）：local 共享一个实现；ssh 按连接特征共享 transport。
func BuildRegistry(cfg *Config) (*source.Registry, error) {
	entries := make(map[string]*source.Entry, len(cfg.Devices))
	localSrc := local.New()
	for dev, p := range cfg.Devices {
		switch p.Access {
		case source.AccessLocal:
			abs, err := safepath.Resolve(cfg.DevicesAsStrings(), cfg.BaseDir, dev)
			if err != nil {
				return nil, fmt.Errorf("device %q: %w", dev, err)
			}
			entries[dev] = &source.Entry{
				Src:            localSrc,
				Ref:            source.Ref{Device: dev, Access: source.AccessLocal, Path: abs},
				TrustFileMtime: true, // 本机时钟恒可信
			}
		case source.AccessSSH:
			src, err := ssh.New(sshOptions(dev, p))
			if err != nil {
				return nil, fmt.Errorf("device %q: %w", dev, err)
			}
			entries[dev] = &source.Entry{
				Src: src,
				Ref: source.Ref{
					Device: dev, Access: source.AccessSSH,
					Path: p.Root + "/" + p.Path,
				},
				TrustFileMtime: p.TrustRemoteMtime == nil || *p.TrustRemoteMtime,
			}
		default:
			return nil, fmt.Errorf("device %q: access %q 不受支持", dev, p.Access)
		}
	}
	return source.NewRegistry(entries)
}
