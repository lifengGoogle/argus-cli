package contract

// 契约三：executor 内部 API（IMPLEMENTATION-PLAN §3.3 / ADR-2）。
// 网关是唯一客户端，executor 是唯一服务端；limits 由网关随请求下发，executor 不读 tools.yaml。

// ExecuteParams 是 executor 收到的已校验查询参数。
type ExecuteParams struct {
	Device       []string `json:"device"`            // 1..10 个设备
	Start        string   `json:"start"`             // RFC3339
	End          string   `json:"end"`               // RFC3339
	Level        []string `json:"level,omitempty"`   // 字段级等值匹配（OR）
	MinLevel     string   `json:"min_level,omitempty"` // 阈值语义（WARN 及以上）
	Keyword      []string `json:"keyword,omitempty"` // AND，纯子串
	KeywordScope string   `json:"keyword_scope,omitempty"` // message|line，默认 message
	Exclude      []string `json:"exclude,omitempty"` // NOT AND
	Source       []string `json:"source,omitempty"`  // 等值（OR）
	Limit        int      `json:"limit"`
	Order        string   `json:"order"`   // asc|desc，默认 asc
	Cursor       string   `json:"cursor,omitempty"` // opaque，仅单设备
}

// ExecLimits 是网关下发的护栏（ADR-2：executor 不读 tools.yaml）。
type ExecLimits struct {
	TimeoutMS          int64   `json:"timeout_ms"`
	MaxScanBytes       int64   `json:"max_scan_bytes"`
	MaxLines           int64   `json:"max_lines"`
	Limit              int     `json:"limit"`
	MaxParseErrorRatio float64 `json:"max_parse_error_ratio"`
}

// ExecuteRequest 是 POST /internal/v1/execute 请求体。
type ExecuteRequest struct {
	TraceID        string        `json:"trace_id"`
	Tool           string        `json:"tool"`
	Params         ExecuteParams `json:"params"`
	Limits         ExecLimits    `json:"limits"`
	DeadlineUnixMS int64         `json:"deadline_unix_ms"`
}

// ExecStats 是扫描统计（透传进信封 meta）。
type ExecStats struct {
	ScannedLines  int64  `json:"scanned_lines"`
	ScannedBytes  int64  `json:"scanned_bytes"`
	ParseErrors   int    `json:"parse_errors"`
	TruncatedSide string `json:"truncated_side"` // "" | tail | head
	NextCursor    string `json:"next_cursor,omitempty"`
}

// LogEntry 是 executor 返回的单条日志（网关负责转成信封 Item 并脱敏）。
type LogEntry struct {
	TS     string `json:"ts"` // 归一化 +08:00
	Level  string `json:"level"`
	Device string `json:"device"`
	Source string `json:"source"`
	Message string `json:"message"`
	LineNo  int64  `json:"line_no"`
}

// ExecuteSuccess 是 executor 成功响应体。
type ExecuteSuccess struct {
	Items           []LogEntry `json:"items"` // 空结果为 []，绝不为 null
	Stats           ExecStats  `json:"stats"`
	DataFreshnessTS string     `json:"data_freshness_ts"`
}

// ExecuteError 是 executor 错误响应体。code 取自 errors.json 同名码，由网关按 §3.3 映射表转 exit。
type ExecuteError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// 错误码常量统一在 codes.go 定义（与 errors.json 对齐）。
// executor 线上协议使用的 code：QUERY_TOO_BROAD / PARAM_INVALID / DEVICE_NOT_FOUND /
// LOG_SOURCE_UNAVAILABLE / LOG_FORMAT_UNSUPPORTED；INTERNAL 仅供网关按 500 处理。
const (
	CodeInternal = "INTERNAL"
)
