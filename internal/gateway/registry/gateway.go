package registry

import (
	"errors"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// GatewayConfig 是网关进程部署参数（configs/gateway.yaml，§3.5）。
type GatewayConfig struct {
	Gateway Gateway `yaml:"gateway"`
}

// Gateway 承载评审 A1/A2/P0-10 的部署参数与 M3 运行配置。
type Gateway struct {
	ContractVersion        int `yaml:"contract_version"`
	Instances              int `yaml:"instances"`
	MaxInflightTotal       int `yaml:"max_inflight_total"`
	MaxInflightPerInstance int `yaml:"max_inflight_per_instance"`
	TimeoutMS              int `yaml:"timeout_ms"`
	TimeoutReserveMS       int `yaml:"timeout_reserve_ms"`
	Audit                  AuditConfig `yaml:"audit"`

	// ---- M3 运行配置 ----
	Listen           string `yaml:"listen"`
	InstanceID       string `yaml:"instance_id"`
	ToolsFile        string `yaml:"tools_file"`
	PoliciesFile     string `yaml:"policies_file"`
	RedactionFile    string `yaml:"redaction_file"`
	AgentsFile       string `yaml:"agents_file"`
	UserDevicesFile  string `yaml:"user_devices_file"`
	AuditDir         string `yaml:"audit_dir"`
	JWT              JWTConfig        `yaml:"jwt"`
	Executor         ExecutorTLS      `yaml:"executor"`
	Breaker          BreakerConfig    `yaml:"breaker"`
}

// JWTConfig 声明用户 JWT 验签方式（三选一：shared_secret / public_key_file / jwks_url）。
type JWTConfig struct {
	SharedSecret  string `yaml:"shared_secret"`
	PublicKeyFile string `yaml:"public_key_file"`
	JWKSURL       string `yaml:"jwks_url"`
}

// ExecutorTLS 是网关到 executor 的 mTLS 客户端配置（边界 2）。
type ExecutorTLS struct {
	CAFile        string `yaml:"ca_file"`
	CertFile      string `yaml:"cert_file"`
	KeyFile       string `yaml:"key_file"`
	AllowInsecure bool   `yaml:"allow_insecure"` // 仅限本地开发；生产必须 false
}

// BreakerConfig 是三态熔断参数。
type BreakerConfig struct {
	FailThreshold int `yaml:"fail_threshold"`
	CooldownMS    int `yaml:"cooldown_ms"`
	MaxProbes     int `yaml:"max_probes"`
}

// AuditConfig 是审计可靠性参数（ADR-9）。
type AuditConfig struct {
	FailClosed           bool    `yaml:"fail_closed"`
	DiskWatermarkWarn    float64 `yaml:"disk_watermark_warn"`
	DiskWatermarkReject  float64 `yaml:"disk_watermark_reject"`
	HashAnchorIntervalSec int    `yaml:"hash_anchor_interval_sec"`
}

// LoadGatewayConfig 读取并校验 gateway.yaml。
func LoadGatewayConfig(path string) (*Gateway, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var c GatewayConfig
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: YAML 解析失败: %w", path, err)
	}
	g := &c.Gateway
	var errs []error
	fail := func(format string, a ...any) {
		errs = append(errs, fmt.Errorf("gateway.yaml: "+format, a...))
	}
	if g.ContractVersion <= 0 {
		fail("contract_version 必须 > 0")
	}
	if g.Instances < 1 {
		fail("instances 必须 >= 1")
	}
	if g.MaxInflightTotal < 1 {
		fail("max_inflight_total 必须 >= 1")
	}
	if g.MaxInflightPerInstance < 1 || g.MaxInflightPerInstance > g.MaxInflightTotal {
		fail("max_inflight_per_instance 必须在 [1, max_inflight_total] 内")
	}
	if g.TimeoutMS <= 0 {
		fail("timeout_ms 必须 > 0")
	}
	if g.TimeoutReserveMS < 0 || g.TimeoutReserveMS >= g.TimeoutMS {
		fail("timeout_reserve_ms 必须在 [0, timeout_ms) 内")
	}
	if g.Audit.DiskWatermarkWarn <= 0 || g.Audit.DiskWatermarkWarn >= 1 {
		fail("audit.disk_watermark_warn 必须在 (0,1) 内")
	}
	if g.Audit.DiskWatermarkReject <= g.Audit.DiskWatermarkWarn || g.Audit.DiskWatermarkReject > 1 {
		fail("audit.disk_watermark_reject 必须在 (warn, 1] 内")
	}
	if g.Audit.HashAnchorIntervalSec <= 0 {
		fail("audit.hash_anchor_interval_sec 必须 > 0")
	}
	if g.Listen == "" {
		fail("listen 不能为空")
	}
	if g.InstanceID == "" {
		fail("instance_id 不能为空")
	}
	if g.ToolsFile == "" || g.PoliciesFile == "" || g.RedactionFile == "" || g.AgentsFile == "" {
		fail("tools_file/policies_file/redaction_file/agents_file 均必填")
	}
	if g.AuditDir == "" {
		fail("audit_dir 不能为空")
	}
	n := 0
	if g.JWT.SharedSecret != "" {
		n++
	}
	if g.JWT.PublicKeyFile != "" {
		n++
	}
	if g.JWT.JWKSURL != "" {
		n++
	}
	if n != 1 {
		fail("jwt 必须且只能配置一种验签方式（shared_secret / public_key_file / jwks_url）")
	}
	if g.Breaker.FailThreshold < 1 || g.Breaker.CooldownMS < 1 || g.Breaker.MaxProbes < 1 {
		fail("breaker.fail_threshold/cooldown_ms/max_probes 必须 >= 1")
	}
	if !g.Executor.AllowInsecure && g.Executor.CAFile == "" {
		fail("executor.ca_file 必填（allow_insecure=false 时）")
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return g, nil
}

// joinErrs 聚合校验错误；无错误返回 nil。
func joinErrs(errs []error) error {
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}
