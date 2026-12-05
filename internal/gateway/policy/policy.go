// Package policy 加载并校验 policies.yaml（四元组授权，FR-2）。
// 交集计算与时间窗判定在 M3/T3.3 实现，本包 M0 只做加载与校验。
package policy

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lifengGoogle/argus-cli/internal/contract"
)

var deviceRe = regexp.MustCompile(contract.DeviceNamePattern)

// Policies 是 policies.yaml 的载体。
type Policies struct {
	DefaultDecision string                  `yaml:"default_decision"`
	DeviceGroups    map[string][]string     `yaml:"device_groups"`
	AgentPolicies   []AgentPolicy           `yaml:"agent_policies"`
}

// AgentPolicy 是单个 Agent 实例的策略。
type AgentPolicy struct {
	AgentID   string    `yaml:"agent_id"`
	RateLimit RateLimit `yaml:"rate_limit"`
	Grants    []Grant   `yaml:"grants"`
}

// RateLimit 按 Agent 身份的限流与并发上限（FR-5.2）。
type RateLimit struct {
	QPS            int `yaml:"qps"`
	Burst          int `yaml:"burst"`
	MaxConcurrency int `yaml:"max_concurrency"`
}

// Grant 是对某工具的授权项。
type Grant struct {
	Tool         string       `yaml:"tool"`
	DeviceGroups []string     `yaml:"device_groups"`
	TimeWindows  []TimeWindow `yaml:"time_windows"`
}

// TimeWindow 是允许调用的时间窗。
type TimeWindow struct {
	Weekdays   []string `yaml:"weekdays"` // Mon..Sun
	Start      string   `yaml:"start"`    // HH:MM
	End        string   `yaml:"end"`      // HH:MM
	Timezone   string   `yaml:"timezone"`
	ValidUntil string   `yaml:"valid_until,omitempty"` // RFC3339
}

var validWeekdays = map[string]bool{
	"Mon": true, "Tue": true, "Wed": true, "Thu": true,
	"Fri": true, "Sat": true, "Sun": true,
}

// Load 读取并全量校验 policies.yaml。
func Load(path string) (*Policies, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var p Policies
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("%s: YAML 解析失败: %w", path, err)
	}

	var errs []error
	fail := func(format string, a ...any) {
		errs = append(errs, fmt.Errorf("policies.yaml: "+format, a...))
	}

	if p.DefaultDecision != "deny" {
		fail("default_decision 必须为 deny（默认拒绝），实际 %q", p.DefaultDecision)
	}
	if len(p.DeviceGroups) == 0 {
		fail("device_groups 不能为空")
	}
	for gname, devices := range p.DeviceGroups {
		if len(devices) == 0 {
			fail("device_groups.%s 不能为空组", gname)
		}
		for _, d := range devices {
			if !deviceRe.MatchString(d) {
				fail("device_groups.%s: 设备名 %q 不符合 %s", gname, d, contract.DeviceNamePattern)
			}
		}
	}
	if len(p.AgentPolicies) == 0 {
		fail("agent_policies 不能为空")
	}
	seenAgent := map[string]bool{}
	for _, ap := range p.AgentPolicies {
		if ap.AgentID == "" {
			fail("agent_id 不能为空")
			continue
		}
		if seenAgent[ap.AgentID] {
			fail("agent_id %q 重复定义", ap.AgentID)
		}
		seenAgent[ap.AgentID] = true
		if ap.RateLimit.QPS < 1 || ap.RateLimit.Burst < 1 || ap.RateLimit.MaxConcurrency < 1 {
			fail("agent %q: rate_limit 各项必须 >= 1", ap.AgentID)
		}
		if len(ap.Grants) == 0 {
			fail("agent %q: grants 不能为空", ap.AgentID)
		}
		for gi, g := range ap.Grants {
			if g.Tool == "" {
				fail("agent %q: grants[%d].tool 不能为空", ap.AgentID, gi)
			}
			if len(g.DeviceGroups) == 0 {
				fail("agent %q: grants[%d].device_groups 不能为空", ap.AgentID, gi)
			}
			for _, dg := range g.DeviceGroups {
				if _, ok := p.DeviceGroups[dg]; !ok {
					fail("agent %q: grants[%d] 引用了未定义的设备组 %q", ap.AgentID, gi, dg)
				}
			}
			if len(g.TimeWindows) == 0 {
				fail("agent %q: grants[%d].time_windows 不能为空", ap.AgentID, gi)
			}
			for wi, w := range g.TimeWindows {
				if err := validateWindow(w); err != nil {
					fail("agent %q: grants[%d].time_windows[%d]: %v", ap.AgentID, gi, wi, err)
				}
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &p, nil
}

func validateWindow(w TimeWindow) error {
	if len(w.Weekdays) == 0 {
		return fmt.Errorf("weekdays 不能为空")
	}
	for _, d := range w.Weekdays {
		if !validWeekdays[d] {
			return fmt.Errorf("非法星期 %q（允许 Mon..Sun）", d)
		}
	}
	if _, err := parseHM(w.Start); err != nil {
		return fmt.Errorf("start: %v", err)
	}
	if _, err := parseHM(w.End); err != nil {
		return fmt.Errorf("end: %v", err)
	}
	if _, err := time.LoadLocation(w.Timezone); err != nil {
		return fmt.Errorf("timezone %q 不可加载: %v", w.Timezone, err)
	}
	if w.ValidUntil != "" {
		if _, err := time.Parse(time.RFC3339, w.ValidUntil); err != nil {
			return fmt.Errorf("valid_until 不是 RFC3339: %v", err)
		}
	}
	return nil
}

func parseHM(s string) (int, error) {
	var h, m int
	if _, err := fmt.Sscanf(s, "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("%q 不是 HH:MM", s)
	}
	return h*60 + m, nil
}
