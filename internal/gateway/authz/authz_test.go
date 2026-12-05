package authz

import (
	"testing"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/gateway/policy"
)

func testGroups() map[string][]string {
	return map[string][]string{
		"edge-east": {"dev-east-01", "dev-east-02"},
		"core-prod": {"dev-core-01"},
	}
}

// TestIntersection FR-1.2：权限上限 = 用户 ∩ Agent。
func TestIntersection(t *testing.T) {
	agentAllowed := map[string]bool{"dev-east-01": true, "dev-core-01": true} // Agent 授权含 dev-core-01
	userAllowed := map[string]bool{"dev-east-01": true, "dev-east-02": true} // 用户无 dev-core-01

	if d, why := DenyDevice(agentAllowed, userAllowed, []string{"dev-east-01"}); d != "" {
		t.Errorf("交集内设备应放行: %s %s", d, why)
	}
	if d, _ := DenyDevice(agentAllowed, userAllowed, []string{"dev-core-01"}); d != "dev-core-01" {
		t.Error("用户无权的设备必须拒绝")
	}
	if d, _ := DenyDevice(agentAllowed, userAllowed, []string{"dev-ghost"}); d != "dev-ghost" {
		t.Error("Agent 无权的设备必须拒绝")
	}
}

func TestUserDevices_GroupAndSnapshot(t *testing.T) {
	snapshot := map[string][]string{"zhangsan": {"edge-east", "dev-core-01"}}
	got := UserDevices([]string{"zhangsan"}, snapshot, testGroups())
	if !got["dev-east-01"] || !got["dev-east-02"] || !got["dev-core-01"] {
		t.Errorf("快照解析错误: %+v", got)
	}
	// JWT 直接带组声明
	got2 := UserDevices([]string{"edge-east"}, nil, testGroups())
	if !got2["dev-east-01"] || got2["dev-core-01"] {
		t.Errorf("JWT 组声明解析错误: %+v", got2)
	}
}

// TestInWindow 时间窗判定全部在窗口声明的时区内完成。
func TestInWindow(t *testing.T) {
	windows := []policy.TimeWindow{{
		Weekdays: []string{"Mon", "Fri"},
		Start:    "09:00",
		End:      "18:00",
		Timezone: "Asia/Shanghai",
	}}
	// 2026-12-04 是周五
	fri10 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC) // 北京 18:00 整 → 边界含
	if !InWindow(windows, fri10) {
		t.Error("周五北京 18:00 应命中（含端点）")
	}
	fri19 := time.Date(2026, 12, 4, 11, 1, 0, 0, time.UTC) // 北京 19:01
	if InWindow(windows, fri19) {
		t.Error("窗外应拒绝")
	}
	sat10 := time.Date(2026, 12, 5, 2, 0, 0, 0, time.UTC) // 周六北京 10:00
	if InWindow(windows, sat10) {
		t.Error("周六应拒绝")
	}
	// valid_until 过期
	expired := []policy.TimeWindow{{Weekdays: []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"},
		Start: "00:00", End: "23:59", Timezone: "UTC", ValidUntil: "2026-01-01T00:00:00Z"}}
	if InWindow(expired, time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)) {
		t.Error("valid_until 过期应拒绝")
	}
}
