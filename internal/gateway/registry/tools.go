// Package registry 加载并校验 tools.yaml / gateway.yaml（T0.4）。
// 校验失败必须保留旧配置（热重载由 M3/T3.3 在本包外层实现）。
package registry

import (
	"fmt"
	"net/url"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"

	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// Registry 是已校验的工具注册表。
type Registry struct {
	Tools  []contract.Tool
	byName map[string]int
}

// Lookup 按名取工具。
func (r *Registry) Lookup(name string) (contract.Tool, bool) {
	i, ok := r.byName[name]
	if !ok {
		return contract.Tool{}, false
	}
	return r.Tools[i], true
}

// LoadTools 读取并全量校验 tools.yaml。错误信息带行号，可定位（T0.4 DoD）。
func LoadTools(path string) (*Registry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("%s: YAML 解析失败: %w", path, err)
	}
	var tf struct {
		Tools []contract.Tool `yaml:"tools"`
	}
	if err := root.Decode(&tf); err != nil {
		return nil, fmt.Errorf("%s: 结构不合法: %w", path, err)
	}

	lines, err := toolLines(&root)
	if err != nil {
		return nil, err
	}

	var errs []error
	for i := range tf.Tools {
		errs = append(errs, validateTool(&tf.Tools[i], lines[tf.Tools[i].Name])...)
	}
	if err := joinErrs(errs); err != nil {
		return nil, err
	}

	r := &Registry{Tools: tf.Tools, byName: make(map[string]int, len(tf.Tools))}
	for i, t := range tf.Tools {
		r.byName[t.Name] = i
	}
	if len(r.Tools) == 0 {
		return nil, fmt.Errorf("%s: tools 不能为空", path)
	}
	return r, nil
}

// toolLines 建立 工具名 -> yaml 行号 映射，用于校验错误定位。
func toolLines(root *yaml.Node) (map[string]int, error) {
	out := map[string]int{}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil, fmt.Errorf("tools.yaml: 空文档")
	}
	m := root.Content[0]
	if m.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("tools.yaml: 顶层必须是映射")
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == "tools" && m.Content[i+1].Kind == yaml.SequenceNode {
			for _, item := range m.Content[i+1].Content {
				if item.Kind != yaml.MappingNode {
					continue
				}
				for j := 0; j+1 < len(item.Content); j += 2 {
					if item.Content[j].Value == "name" {
						out[item.Content[j+1].Value] = item.Line
					}
				}
			}
		}
	}
	return out, nil
}

func validateTool(t *contract.Tool, line int) []error {
	loc := func() string {
		if line > 0 {
			return fmt.Sprintf("tools.yaml:%d (%s)", line, t.Name)
		}
		return fmt.Sprintf("tools.yaml (%s)", t.Name)
	}
	var errs []error
	fail := func(format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", loc(), fmt.Sprintf(format, a...)))
	}

	if t.Name == "" {
		fail("name 不能为空")
		return errs
	}
	if t.Version == "" {
		fail("version 不能为空")
	}
	if t.EffectiveRisk() != t.RiskLevel {
		// 空值或非法值按 L3 处理（FR-4.3），此处仅记录可见性；仍放行加载。
	}
	if t.Backend.System == "" {
		fail("backend.system 不能为空")
	}
	if u, err := url.Parse(t.Backend.ExecutorEndpoint); err != nil || u.Scheme != "https" || u.Host == "" {
		fail("backend.executor_endpoint 必须是 https URL，实际 %q", t.Backend.ExecutorEndpoint)
	}
	if t.Backend.RequiredBackendPerm == "" {
		fail("backend.required_backend_perm 不能为空")
	}
	l := t.Limits
	if l.TimeoutMS <= 0 {
		fail("limits.timeout_ms 必须 > 0")
	}
	if l.MaxTimeRangeHours <= 0 {
		fail("limits.max_time_range_hours 必须 > 0")
	}
	if l.MaxLimit < 1 {
		fail("limits.max_limit 必须 >= 1")
	}
	if l.DefaultLimit < 1 || l.DefaultLimit > l.MaxLimit {
		fail("limits.default_limit 必须在 [1, max_limit] 内")
	}
	if l.MaxScanBytes <= 0 {
		fail("limits.max_scan_bytes 必须 > 0")
	}
	if l.MaxLines <= 0 {
		fail("limits.max_lines 必须 > 0")
	}
	if l.MaxParseErrorRatio <= 0 || l.MaxParseErrorRatio > 1 {
		fail("limits.max_parse_error_ratio 必须在 (0, 1] 内")
	}
	if len(t.ParamsSchema) == 0 {
		fail("params_schema 不能为空")
	}
	for pname, ps := range t.ParamsSchema {
		if !contract.ValidParamType(ps.Type) {
			fail("params_schema.%s.type %q 不受支持", pname, ps.Type)
		}
		if ps.Min != nil && ps.Max != nil && *ps.Min > *ps.Max {
			fail("params_schema.%s: min 不能大于 max", pname)
		}
		if ps.Pattern != "" {
			if _, err := regexp.Compile(ps.Pattern); err != nil {
				fail("params_schema.%s.pattern 编译失败: %v", pname, err)
			}
		}
		if ps.Type == "enum" || ps.Type == "enum_set" {
			if len(ps.Values) == 0 {
				fail("params_schema.%s: enum 类型必须声明 values", pname)
			}
		}
		if ps.Default != "" && len(ps.Values) > 0 {
			found := false
			for _, v := range ps.Values {
				if v == ps.Default {
					found = true
				}
			}
			if !found {
				fail("params_schema.%s: default %q 不在 values 中", pname, ps.Default)
			}
		}
	}
	if t.RedactionProfile == "" {
		fail("redaction_profile 不能为空")
	}
	return errs
}
