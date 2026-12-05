// Package safepath 实现 device → 日志路径解析（ADR-8 / P0-8）。
// 铁律：查映射表，禁止任何形式的用户输入路径拼接；解析结果必须落在 base_dir 内。
package safepath

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Resolve 查映射表返回设备日志路径。任何失败都返回 DEVICE_NOT_FOUND 语义错误，
// 不区分"不存在"与"越界"，避免泄露路径结构。
func Resolve(devices map[string]string, baseDir, device string) (string, error) {
	rel, ok := devices[device]
	if !ok {
		return "", fmt.Errorf("device not found")
	}
	if !ValidDeviceName(device) {
		return "", fmt.Errorf("device not found")
	}
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("device not found")
	}
	full := filepath.Join(baseAbs, rel) // rel 来自配置映射表，非用户输入
	fullAbs, err := filepath.Abs(full)
	if err != nil {
		return "", fmt.Errorf("device not found")
	}
	if !contained(fullAbs, baseAbs) {
		return "", fmt.Errorf("device not found")
	}
	return fullAbs, nil
}

// contained 判断 p 是否严格位于 base 内（含相等）。
func contained(p, base string) bool {
	if p == base {
		return true
	}
	return strings.HasPrefix(p, base+string(filepath.Separator))
}

// ValidDeviceName 是 contract.DeviceNamePattern 的手工实现（ADR-8 + §4.3 禁 regexp）。
// 规则：仅小写字母/数字/连字符，长度 1..63，不以连字符开头或结尾。
func ValidDeviceName(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	if s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
		default:
			return false
		}
	}
	return true
}
