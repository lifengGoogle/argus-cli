package contract

// 工具契约结构体（§3.5 tools.yaml schema）。yaml 标签供网关 registry 加载。

// DeviceNamePattern 是设备名白名单（ADR-8：禁点、禁首尾连字符，杜绝路径分隔）。
const DeviceNamePattern = `^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`

// Tool 是单个受治理工具的注册契约。
type Tool struct {
	Name             string                `yaml:"name" json:"name"`
	Version          string                `yaml:"version" json:"version"`
	Description      string                `yaml:"description,omitempty" json:"description,omitempty"`
	RiskLevel        string                `yaml:"risk_level" json:"risk_level"` // L1|L2|L3，空值按 L3 处理
	Enabled          *bool                 `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Backend          Backend               `yaml:"backend" json:"backend"`
	Limits           Limits                `yaml:"limits" json:"limits"`
	ParamsSchema     map[string]ParamSpec  `yaml:"params_schema" json:"params_schema"`
	RedactionProfile string                `yaml:"redaction_profile" json:"redaction_profile"`
}

// Backend 声明执行落点。ExecutorEndpoint 明确指向 argus-executor，System 仅作审计/指标标签。
type Backend struct {
	System             string `yaml:"system" json:"system"`
	ExecutorEndpoint   string `yaml:"executor_endpoint" json:"executor_endpoint"`
	RequiredBackendPerm string `yaml:"required_backend_perm" json:"required_backend_perm"`
}

// Limits 是护栏参数单一事实源（ADR-12）。
type Limits struct {
	TimeoutMS           int     `yaml:"timeout_ms" json:"timeout_ms"`
	MaxTimeRangeHours   int     `yaml:"max_time_range_hours" json:"max_time_range_hours"`
	MaxLimit            int     `yaml:"max_limit" json:"max_limit"`
	DefaultLimit        int     `yaml:"default_limit" json:"default_limit"`
	MaxScanBytes        int64   `yaml:"max_scan_bytes" json:"max_scan_bytes"`
	MaxLines            int64   `yaml:"max_lines" json:"max_lines"`
	MaxParseErrorRatio  float64 `yaml:"max_parse_error_ratio" json:"max_parse_error_ratio"`
}

// ParamSpec 是单参数的声明式约束。
type ParamSpec struct {
	Type     string   `yaml:"type" json:"type"` // string|string_set|rfc3339|enum|enum_set|plain_text|plain_text_set|int|opaque
	Required bool     `yaml:"required,omitempty" json:"required,omitempty"`
	MaxItems int      `yaml:"max_items,omitempty" json:"max_items,omitempty"`
	MaxLen   int      `yaml:"max_len,omitempty" json:"max_len,omitempty"`
	Min      *int     `yaml:"min,omitempty" json:"min,omitempty"`
	Max      *int     `yaml:"max,omitempty" json:"max,omitempty"`
	Default  string   `yaml:"default,omitempty" json:"default,omitempty"`
	Values   []string `yaml:"values,omitempty" json:"values,omitempty"`
	Pattern  string   `yaml:"pattern,omitempty" json:"pattern,omitempty"`
}

// IsEnabled 返回工具是否启用（缺省视为启用）。
func (t Tool) IsEnabled() bool { return t.Enabled == nil || *t.Enabled }

// EffectiveRisk 返回生效风险级别；未声明或非法值一律降级为 L3（FR-4.3 默认拒绝）。
func (t Tool) EffectiveRisk() string {
	switch t.RiskLevel {
	case "L1", "L2", "L3":
		return t.RiskLevel
	default:
		return "L3"
	}
}

// 合法参数类型集合（registry 加载校验用）。
var validParamTypes = map[string]bool{
	"string": true, "string_set": true, "rfc3339": true,
	"enum": true, "enum_set": true,
	"plain_text": true, "plain_text_set": true,
	"int": true, "opaque": true,
}

// ValidParamType 报告参数类型是否受支持。
func ValidParamType(t string) bool { return validParamTypes[t] }

// ToolView 是 GET /v1/tools 返回的单个可见工具（ADR-12：含 limits 供 CLI 预校验缓存）。
type ToolView struct {
	Name        string               `json:"name"`
	Version     string               `json:"version,omitempty"`
	Description string               `json:"description,omitempty"`
	Limits      Limits               `json:"limits"`
	Params      map[string]ParamSpec `json:"params_schema"`
	Devices     []string             `json:"devices"`
}

// ToolsResponse 是 GET /v1/tools 的响应体。
type ToolsResponse struct {
	SchemaVersion string     `json:"schema_version"`
	OK            bool       `json:"ok"`
	TraceID       string     `json:"trace_id"`
	Tools         []ToolView `json:"tools"`
}
