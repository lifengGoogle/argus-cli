package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const validTools = `
tools:
  - name: "argus.query"
    version: "1.0"
    risk_level: "L1"
    backend:
      system: "device-log-srv-01"
      executor_endpoint: "https://10.20.1.15:9443/internal/v1/execute"
      required_backend_perm: "argus-cli:read"
    limits:
      timeout_ms: 10000
      max_time_range_hours: 24
      max_limit: 1000
      default_limit: 100
      max_scan_bytes: 536870912
      max_lines: 2000000
      max_parse_error_ratio: 0.10
    params_schema:
      device:
        type: "string_set"
        required: true
        max_items: 10
        pattern: "^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$"
      limit: { type: "int", required: false, min: 1, max: 1000, default: "100" }
    redaction_profile: "default-log"
`

// TestLoadTools_Valid 加载合法配置并验证查询与默认值归一。
func TestLoadTools_Valid(t *testing.T) {
	r, err := LoadTools(writeTemp(t, validTools))
	if err != nil {
		t.Fatalf("合法配置加载失败: %v", err)
	}
	tl, ok := r.Lookup("argus.query")
	if !ok {
		t.Fatal("Lookup 失败")
	}
	if tl.EffectiveRisk() != "L1" {
		t.Errorf("risk_level = %q", tl.EffectiveRisk())
	}
	if !tl.IsEnabled() {
		t.Error("缺省 enabled 应视为 true")
	}
}

// TestLoadTools_MissingRiskIsL3 FR-4.3：未声明风险级别 → 默认 L3。
func TestLoadTools_MissingRiskIsL3(t *testing.T) {
	r, err := LoadTools(writeTemp(t, validTools))
	if err != nil {
		t.Fatal(err)
	}
	r.Tools[0].RiskLevel = ""
	if got := r.Tools[0].EffectiveRisk(); got != "L3" {
		t.Errorf("空 risk_level 应为 L3，实际 %q", got)
	}
}

// TestLoadTools_InvalidFails 校验失败且错误可定位（T0.4 DoD）。
func TestLoadTools_InvalidFails(t *testing.T) {
	cases := []struct{ name, yaml, wantErr string }{
		{"bad-endpoint", strings.Replace(validTools, "https://10.20", "http://10.20", 1), "https"},
		{"bad-limit", strings.Replace(validTools, "default_limit: 100", "default_limit: 2000", 1), "default_limit"},
		{"bad-pattern", strings.Replace(validTools, "^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$", "[unclosed", 1), "pattern"},
		{"bad-ratio", strings.Replace(validTools, "max_parse_error_ratio: 0.10", "max_parse_error_ratio: 1.5", 1), "max_parse_error_ratio"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadTools(writeTemp(t, c.yaml))
			if err == nil {
				t.Fatal("非法配置应当加载失败")
			}
			if !strings.Contains(err.Error(), c.wantErr) || !strings.Contains(err.Error(), "tools.yaml:") {
				t.Errorf("错误信息应包含 %q 且带 tools.yaml 行定位，实际: %v", c.wantErr, err)
			}
		})
	}
}

// TestLoadTools_RepoConfigs 仓库自带配置必须始终可加载（防配置腐化）。
func TestLoadTools_RepoConfigs(t *testing.T) {
	r, err := LoadTools("../../../configs/tools.yaml")
	if err != nil {
		t.Fatalf("configs/tools.yaml 加载失败: %v", err)
	}
	if _, ok := r.Lookup("argus.query"); !ok {
		t.Error("argus.query 缺失")
	}
}

// TestLoadGatewayConfig_ValidAndInvalid gateway.yaml 加载校验。
func TestLoadGatewayConfig_ValidAndInvalid(t *testing.T) {
	g, err := LoadGatewayConfig("../../../configs/gateway.yaml")
	if err != nil {
		t.Fatalf("configs/gateway.yaml 加载失败: %v", err)
	}
	if g.MaxInflightPerInstance > g.MaxInflightTotal {
		t.Error("per-instance 并发不得超过总量")
	}
	bad := `
gateway:
  contract_version: 1
  instances: 2
  max_inflight_total: 4
  max_inflight_per_instance: 8
  timeout_ms: 10000
  timeout_reserve_ms: 100
  audit:
    fail_closed: true
    disk_watermark_warn: 0.80
    disk_watermark_reject: 0.95
    hash_anchor_interval_sec: 60
`
	if _, err := LoadGatewayConfig(writeTemp(t, bad)); err == nil {
		t.Error("per-instance > total 应校验失败")
	}
}
