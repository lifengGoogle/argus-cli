// Package authz 实现四元组授权的细粒度判定（FR-1.2 / FR-2.3 / T3.3）：
// EffectiveDevices = UserAllowedDevices ∩ AgentAllowedDevices，时间窗按工具授权粒度判定。
package authz

import (
	"time"

	"github.com/lifengGoogle/argus-cli/internal/gateway/policy"
)

// UserDevices 把委托用户的设备范围解析为设备集合。
// 来源优先级：JWT device_groups 声明 > 本地快照映射（PRE-4 过渡降级）。
// 声明项既可以是设备组名（展开为组内设备），也可以是具体设备名。
func UserDevices(groups []string, snapshot map[string][]string, knownGroups map[string][]string) map[string]bool {
	out := map[string]bool{}
	for _, g := range groups {
		if devs, ok := knownGroups[g]; ok {
			for _, d := range devs {
				out[d] = true
			}
			continue
		}
		for _, sg := range snapshot[g] {
			if devs, ok := knownGroups[sg]; ok {
				for _, d := range devs {
					out[d] = true
				}
				continue
			}
			out[sg] = true
		}
	}
	return out
}

// AgentDevices 汇总某 Agent 对某工具的全部授权设备（不做时间窗过滤，窗口在 InWindow 逐 grant 判定）。
func AgentDevices(ap *policy.AgentPolicy, tool string, knownGroups map[string][]string) map[string]bool {
	out := map[string]bool{}
	for _, g := range ap.Grants {
		if g.Tool != tool {
			continue
		}
		for _, dg := range g.DeviceGroups {
			for _, d := range knownGroups[dg] {
				out[d] = true
			}
		}
	}
	return out
}

// DenyDevice 报告请求设备是否通过四元组交集判定；返回首个未授权设备与原因。
// 返回 "" 表示通过。
func DenyDevice(agentAllowed, userAllowed map[string]bool, requested []string) (string, string) {
	for _, d := range requested {
		switch {
		case !agentAllowed[d]:
			return d, "DEVICE_NOT_AUTHORIZED"
		case !userAllowed[d]:
			return d, "DEVICE_NOT_AUTHORIZED"
		}
	}
	return "", ""
}

// InWindow 判定当前时间是否落在授权时间窗内（任意一条命中即可）。
// 全部比较在窗口声明的时区内完成（混沌场景：宿主机时区偏移不影响判定，§5.4）。
func InWindow(windows []policy.TimeWindow, now time.Time) bool {
	if len(windows) == 0 {
		return true
	}
	for _, w := range windows {
		loc, err := time.LoadLocation(w.Timezone)
		if err != nil {
			continue // 配置非法按拒绝处理（加载器已拦，此处兜底）
		}
		local := now.In(loc)
		if !weekdayMatch(w.Weekdays, local.Weekday()) {
			continue
		}
		cur := local.Hour()*60 + local.Minute()
		start := hhmm(w.Start)
		end := hhmm(w.End)
		if cur < start || cur > end {
			continue
		}
		if w.ValidUntil != "" {
			vu, err := time.Parse(time.RFC3339, w.ValidUntil)
			if err != nil || now.After(vu) {
				continue
			}
		}
		return true
	}
	return false
}

// ToolWindows 返回某工具授权的完整时间窗集合（无窗 = 恒允许）。
func ToolWindows(ap *policy.AgentPolicy, tool string) []policy.TimeWindow {
	for _, g := range ap.Grants {
		if g.Tool == tool {
			return g.TimeWindows
		}
	}
	return nil
}

func weekdayMatch(allowed []string, d time.Weekday) bool {
	names := map[time.Weekday]string{
		time.Sunday: "Sun", time.Monday: "Mon", time.Tuesday: "Tue", time.Wednesday: "Wed",
		time.Thursday: "Thu", time.Friday: "Fri", time.Saturday: "Sat",
	}
	for _, a := range allowed {
		if a == names[d] {
			return true
		}
	}
	return false
}

func hhmm(s string) int {
	if len(s) != 5 || s[2] != ':' {
		return -1
	}
	h, ok1 := digits(s, 0, 2)
	m, ok2 := digits(s, 3, 5)
	if !ok1 || !ok2 {
		return -1
	}
	return h*60 + m
}

func digits(s string, from, to int) (int, bool) {
	v := 0
	for i := from; i < to; i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		v = v*10 + int(s[i]-'0')
	}
	return v, true
}
