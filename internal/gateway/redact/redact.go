// Package redact 加载并执行响应脱敏规则（FR-3.5 / T3.7 的 M0 子集）。
// 顺序即执行顺序；max_input_len 为 ReDoS 长度前置防线（超长输入跳过脱敏并计数）。
package redact

import (
	"fmt"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

// DefaultMaxInputLen 是未配置时的输入长度上限。
const DefaultMaxInputLen = 65536

type ruleSpec struct {
	Name        string `yaml:"name"`
	Pattern     string `yaml:"pattern"`
	Replacement string `yaml:"replacement"`
}

type redactionFile struct {
	MaxInputLen int                  `yaml:"max_input_len"`
	Profiles    map[string][]ruleSpec `yaml:"profiles"`
}

// Rule 是已编译的脱敏规则。
type Rule struct {
	Name        string
	re          *regexp.Regexp
	Replacement string
}

// Profile 是一个脱敏配置档。
type Profile struct {
	Name        string
	MaxInputLen int
	Rules       []Rule
}

// LoadProfile 从 redaction.yaml 加载指定配置档并在加载期编译全部正则。
func LoadProfile(path, name string) (*Profile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var f redactionFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: YAML 解析失败: %w", path, err)
	}
	specs, ok := f.Profiles[name]
	if !ok {
		return nil, fmt.Errorf("%s: 配置档 %q 不存在", path, name)
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("%s: 配置档 %q 规则为空", path, name)
	}
	maxLen := f.MaxInputLen
	if maxLen <= 0 {
		maxLen = DefaultMaxInputLen
	}
	p := &Profile{Name: name, MaxInputLen: maxLen}
	for _, s := range specs {
		if s.Name == "" || s.Pattern == "" {
			return nil, fmt.Errorf("%s: 规则缺少 name 或 pattern", path)
		}
		re, err := regexp.Compile(s.Pattern)
		if err != nil {
			return nil, fmt.Errorf("%s: 规则 %q 正则编译失败: %v", path, s.Name, err)
		}
		p.Rules = append(p.Rules, Rule{Name: s.Name, re: re, Replacement: s.Replacement})
	}
	return p, nil
}

// Redact 按顺序应用全部规则，返回脱敏后文本、命中次数与去重规则名。
func (p *Profile) Redact(s string) (string, int, []string) {
	if len(s) > p.MaxInputLen {
		// ponytail: 长度前置是 ReDoS 防线的全部；超长直接跳过，M4 若需要改为分段处理
		return s, 0, nil
	}
	hits := 0
	rulesHit := map[string]bool{}
	for _, r := range p.Rules {
		if r.re.MatchString(s) {
			hits += len(r.re.FindAllString(s, -1))
			rulesHit[r.Name] = true
			s = r.re.ReplaceAllString(s, r.Replacement)
		}
	}
	names := make([]string, 0, len(rulesHit))
	for n := range rulesHit {
		names = append(names, n)
	}
	return s, hits, names
}
