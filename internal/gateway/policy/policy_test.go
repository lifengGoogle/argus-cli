package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "policies.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const validPolicies = `
default_decision: "deny"
device_groups:
  edge-east: ["dev-east-01", "dev-east-02"]
agent_policies:
  - agent_id: "wb-ops-agent-01"
    rate_limit: { qps: 5, burst: 10, max_concurrency: 3 }
    grants:
      - tool: "argus.query"
        device_groups: ["edge-east"]
        time_windows:
          - weekdays: ["Mon", "Fri"]
            start: "09:00"
            end: "18:00"
            timezone: "Asia/Shanghai"
            valid_until: "2027-01-01T00:00:00+08:00"
`

func TestLoad_Valid(t *testing.T) {
	p, err := Load(writeTemp(t, validPolicies))
	if err != nil {
		t.Fatalf("合法策略加载失败: %v", err)
	}
	if p.DefaultDecision != "deny" {
		t.Errorf("default_decision = %q", p.DefaultDecision)
	}
}

func TestLoad_Invalid(t *testing.T) {
	cases := []struct{ name, yaml, wantErr string }{
		{"allow-default", strings.Replace(validPolicies, `"deny"`, `"allow"`, 1), "deny"},
		{"unknown-group", strings.Replace(validPolicies, `["edge-east"]`, `["nope"]`, 1), "未定义的设备组"},
		{"bad-device", strings.Replace(validPolicies, `"dev-east-01"`, `"../etc/passwd"`, 1), "不符合"},
		{"bad-weekday", strings.Replace(validPolicies, `"Mon", "Fri"`, `"Monday"`, 1), "非法星期"},
		{"bad-time", strings.Replace(validPolicies, `"09:00"`, `"9点"`, 1), "HH:MM"},
		{"bad-tz", strings.Replace(validPolicies, `Asia/Shanghai`, `Mars/Olympus`, 1), "timezone"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeTemp(t, c.yaml))
			if err == nil {
				t.Fatal("非法策略应当加载失败")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("错误应包含 %q，实际: %v", c.wantErr, err)
			}
		})
	}
}

func TestLoad_RepoConfig(t *testing.T) {
	if _, err := Load("../../../configs/policies.yaml"); err != nil {
		t.Fatalf("configs/policies.yaml 加载失败: %v", err)
	}
}
