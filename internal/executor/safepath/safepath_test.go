package safepath

import (
	"path/filepath"
	"testing"
)

// TestResolve_TraversalPayloads AC-08：12 个穿越 payload 全拒（§5.3）。
func TestResolve_TraversalPayloads(t *testing.T) {
	devices := map[string]string{"dev-east-01": "devices/dev-east-01.log"}
	base := t.TempDir()
	payloads := []string{
		"..", "../", "../../etc/passwd", "...", ".-", "a/../../b", "%2e%2e",
		"dev-east-01/../dev-east-02", "DEV-EAST-01", "dev.east.01", "dev-east-01 ", " dev-east-01",
	}
	for _, p := range payloads {
		if _, err := Resolve(devices, base, p); err == nil {
			t.Errorf("payload %q 应被拒绝", p)
		}
	}
}

// TestResolve_ValidDevice 合法设备解析且强制落在 base_dir 内。
func TestResolve_ValidDevice(t *testing.T) {
	base := t.TempDir()
	devices := map[string]string{
		"dev-east-01": "l.log",
		"dev-tamper":  "../../etc/passwd", // 配置被篡改/配错也必须被拦
	}
	p, err := Resolve(devices, base, "dev-east-01")
	if err != nil {
		t.Fatalf("合法设备解析失败: %v", err)
	}
	if !contained(p, filepath.Clean(base)) {
		t.Errorf("解析路径 %s 不在 base 内", p)
	}
	if p != filepath.Join(filepath.Clean(base), "l.log") {
		t.Errorf("路径拼接错误: %s", p)
	}
	if _, err := Resolve(devices, base, "dev-tamper"); err == nil {
		t.Error("映射值越出 base_dir 必须拒绝（防配置错误/篡改）")
	}
	if _, err := Resolve(devices, base, "unknown-dev"); err == nil {
		t.Error("未注册设备必须拒绝")
	}
}

func TestValidDeviceName(t *testing.T) {
	valid := []string{"a", "dev-east-01", "dev-core-01", "0log"}
	for _, s := range valid {
		if !ValidDeviceName(s) {
			t.Errorf("%q 应合法", s)
		}
	}
	invalid := []string{"", "-a", "a-", "A", "a.b", "a/b", "a b", string(make([]byte, 64))}
	for _, s := range invalid {
		if ValidDeviceName(s) {
			t.Errorf("%q 应非法", s)
		}
	}
}
