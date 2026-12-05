package contract

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// T3.4：params_schema 通用校验器。CLI 本地预校验与网关契约校验复用同一实现（ADR-12 / 避免双写）。
// 输入为 HTTP/CLI 侧的 map[string]any；返回结构化 FieldErr 列表与归一化参数（应用 default、类型收敛）。

var (
	patternCacheMu sync.Mutex
	patternCache   = map[string]*regexp.Regexp{}
)

func compileCached(pattern string) (*regexp.Regexp, error) {
	patternCacheMu.Lock()
	defer patternCacheMu.Unlock()
	if re, ok := patternCache[pattern]; ok {
		return re, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	patternCache[pattern] = re
	return re, nil
}

// ValidateParams 按工具的 params_schema 校验 raw 参数。
// 返回：字段级错误列表（空 = 通过）与归一化参数（默认值已填、集合类型收敛为 []string/int）。
func ValidateParams(tool *Tool, raw map[string]any) ([]FieldErr, map[string]any) {
	var errs []FieldErr
	norm := map[string]any{}

	add := func(field, code string, constraint, actual map[string]any) {
		errs = append(errs, FieldErr{Field: field, Code: code, Constraint: constraint, Actual: actual})
	}

	for name, spec := range tool.ParamsSchema {
		v, present := raw[name]
		if !present || v == nil {
			if spec.Required {
				add(name, "PARAM_MISSING", map[string]any{"required": true}, nil)
				continue
			}
			if spec.Default != "" {
				norm[name] = coerceDefault(spec)
			}
			continue
		}
		nv, err := validateOne(name, spec, v)
		if err != nil {
			errs = append(errs, *err)
			continue
		}
		norm[name] = nv
	}
	for name := range raw {
		if _, declared := tool.ParamsSchema[name]; !declared {
			add(name, "PARAM_UNKNOWN", map[string]any{"known": keysOf(tool.ParamsSchema)}, map[string]any{"value": raw[name]})
		}
	}
	return errs, norm
}

func coerceDefault(spec ParamSpec) any {
	switch spec.Type {
	case "int":
		var n int
		fmt.Sscanf(spec.Default, "%d", &n)
		return n
	case "string_set", "enum_set", "plain_text_set":
		return []string{spec.Default}
	default:
		return spec.Default
	}
}

func keysOf(m map[string]ParamSpec) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func validateOne(name string, spec ParamSpec, v any) (any, *FieldErr) {
	fieldErr := func(code string, constraint, actual map[string]any) *FieldErr {
		return &FieldErr{Field: name, Code: code, Constraint: constraint, Actual: actual}
	}
	oor := func(constraint map[string]any, actual any) *FieldErr {
		return fieldErr("PARAM_OUT_OF_RANGE", constraint, map[string]any{"value": actual})
	}

	switch spec.Type {
	case "string", "opaque":
		s, ok := v.(string)
		if !ok {
			return nil, fieldErr("PARAM_INVALID", map[string]any{"type": "string"}, map[string]any{"got": typeName(v)})
		}
		if spec.Type == "opaque" && !isPrintableASCII(s) {
			return nil, fieldErr("PARAM_INVALID", map[string]any{"charset": "printable-ascii"}, nil)
		}
		if spec.MaxLen > 0 && len(s) > spec.MaxLen {
			return nil, oor(map[string]any{"max_len": spec.MaxLen}, len(s))
		}
		if spec.Pattern != "" {
			re, err := compileCached(spec.Pattern)
			if err != nil || !re.MatchString(s) {
				return nil, fieldErr("PARAM_INVALID", map[string]any{"pattern": spec.Pattern}, map[string]any{"value": s})
			}
		}
		return s, nil

	case "rfc3339":
		s, ok := v.(string)
		if !ok {
			return nil, fieldErr("PARAM_INVALID", map[string]any{"type": "rfc3339"}, nil)
		}
		if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
			return nil, fieldErr("PARAM_INVALID", map[string]any{"format": "RFC3339"}, map[string]any{"value": s})
		}
		return s, nil

	case "enum":
		s, ok := v.(string)
		if !ok || !contains(spec.Values, s) {
			return nil, fieldErr("PARAM_INVALID", map[string]any{"values": spec.Values}, map[string]any{"value": v})
		}
		return s, nil

	case "int":
		f, ok := v.(float64)
		if !ok || f != float64(int64(f)) {
			return nil, fieldErr("PARAM_INVALID", map[string]any{"type": "integer"}, map[string]any{"got": typeName(v)})
		}
		n := int(f)
		if spec.Min != nil && n < *spec.Min {
			return nil, oor(map[string]any{"min": *spec.Min}, n)
		}
		if spec.Max != nil && n > *spec.Max {
			return nil, oor(map[string]any{"max": *spec.Max}, n)
		}
		return n, nil

	case "string_set", "enum_set", "plain_text_set":
		arr, ok := v.([]any)
		if !ok {
			if ss, isSS := v.([]string); isSS {
				arr = make([]any, len(ss))
				for i, s := range ss {
					arr[i] = s
				}
			} else {
				// 单值宽容为单元素集合（CLI 侧可重复 flag 的便利）
				arr = []any{v}
			}
		}
		if spec.MaxItems > 0 && len(arr) > spec.MaxItems {
			return nil, oor(map[string]any{"max_items": spec.MaxItems}, len(arr))
		}
		out := make([]string, 0, len(arr))
		sub := ParamSpec{Type: setTypeOf(spec.Type), MaxLen: spec.MaxLen, Values: spec.Values, Pattern: spec.Pattern}
		for _, item := range arr {
			sv, serr := validateOne(name, sub, item)
			if serr != nil {
				return nil, serr
			}
			out = append(out, sv.(string))
		}
		return out, nil

	case "plain_text":
		s, ok := v.(string)
		if !ok {
			return nil, fieldErr("PARAM_INVALID", map[string]any{"type": "plain_text"}, nil)
		}
		if strings.ContainsRune(s, 0) {
			return nil, fieldErr("PARAM_INVALID", map[string]any{"charset": "no-nul"}, nil)
		}
		if spec.MaxLen > 0 && len(s) > spec.MaxLen {
			return nil, oor(map[string]any{"max_len": spec.MaxLen}, len(s))
		}
		return s, nil
	}
	return nil, fieldErr("PARAM_INVALID", map[string]any{"unknown_type": spec.Type}, nil)
}

func setTypeOf(setType string) string {
	switch setType {
	case "string_set":
		return "string"
	case "enum_set":
		return "enum"
	case "plain_text_set":
		return "plain_text"
	}
	return "string"
}

func contains(vals []string, s string) bool {
	for _, v := range vals {
		if v == s {
			return true
		}
	}
	return false
}

func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return len(s) > 0
}

func typeName(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}
