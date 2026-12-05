package contract

import "fmt"

// 响应信封 v2（IMPLEMENTATION-PLAN §3.4）。
// 硬约束：Data 与 Error 互斥且必居其一；Items 永不为 null（空结果为 []）。

// Envelope 是 CLI stdout 的唯一输出结构。
type Envelope struct {
	SchemaVersion string     `json:"schema_version"` // 固定 "1"
	OK            bool       `json:"ok"`
	TraceID       string     `json:"trace_id"`
	Tool          string     `json:"tool"`
	Data          *QueryData `json:"data"` // 与 Error 互斥
	Meta          *Meta      `json:"meta"`
	Error         *ErrorBody `json:"error"`
}

// QueryData 是成功响应的数据体。
type QueryData struct {
	Device []string `json:"device"` // 多设备时为数组
	Items  []Item   `json:"items"`  // 空结果时为 []，绝不为 null
}

// Item 是单条日志行。
type Item struct {
	TS       string `json:"ts"`      // 统一 +08:00
	Level    string `json:"level"`
	Device   string `json:"device"`
	Source   string `json:"source"`
	Message  string `json:"message"`
	LineNo   int64  `json:"line_no"`
	Raw      string `json:"raw,omitempty"`              // 仅 --include-raw
	Encoding string `json:"message_encoding,omitempty"` // "base64" 表示非 UTF-8 回退
}

// Meta 是成功响应的元信息。
type Meta struct {
	Count           int       `json:"count"` // = len(Items)
	Limit           int       `json:"limit"`
	Order           string    `json:"order"` // asc | desc
	Truncated       bool      `json:"truncated"`
	TruncatedSide   string    `json:"truncated_side"` // tail | head | ""
	NextCursor      string    `json:"next_cursor"`
	ScannedLines    int64     `json:"scanned_lines"`
	ScannedBytes    int64     `json:"scanned_bytes"`
	ParseErrors     int       `json:"parse_errors"`
	DataFreshnessTS string    `json:"data_freshness_ts"`
	Redaction       Redaction `json:"redaction"`
	LatencyMS       int       `json:"latency_ms"`
	UpstreamMS      int       `json:"upstream_ms"`
	GatewayMS       int       `json:"gateway_ms"`
}

// Redaction 描述本次响应的脱敏命中情况。
type Redaction struct {
	Hits  int      `json:"hits"`
	Rules []string `json:"rules"` // 命中的规则名，去重
}

// ErrorBody 是错误响应体（ADR-4：class 与 exit_code 1:1）。
type ErrorBody struct {
	Code         string      `json:"code"`
	Class        string      `json:"class"`
	ExitCode     int         `json:"exit_code"`
	Message      string      `json:"message"`
	Errors       []FieldErr  `json:"errors"`
	RetryAfterMS *int        `json:"retry_after_ms"`
}

// FieldErr 是单字段的结构化约束违反。
type FieldErr struct {
	Field      string         `json:"field"`
	Code       string         `json:"code"`
	Constraint map[string]any `json:"constraint"`
	Actual     map[string]any `json:"actual"`
}

// OKEnvelope 构造成功信封；items 为 nil 时归一为空切片。
func OKEnvelope(traceID, tool string, data *QueryData, meta *Meta) *Envelope {
	if data != nil && data.Items == nil {
		data.Items = []Item{}
	}
	if data != nil && data.Device == nil {
		data.Device = []string{}
	}
	return &Envelope{
		SchemaVersion: SchemaVersion,
		OK:            true,
		TraceID:       traceID,
		Tool:          tool,
		Data:          data,
		Meta:          meta,
	}
}

// FailEnvelope 构造错误信封。
func FailEnvelope(traceID, tool string, errBody *ErrorBody) *Envelope {
	return &Envelope{
		SchemaVersion: SchemaVersion,
		OK:            false,
		TraceID:       traceID,
		Tool:          tool,
		Error:         errBody,
	}
}

// Validate 强制信封不变量（contract-check 与各端出口共用）。
func (e *Envelope) Validate() error {
	if e.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema_version 必须为 %q，实际 %q", SchemaVersion, e.SchemaVersion)
	}
	if e.Data != nil && e.Error != nil {
		return fmt.Errorf("data 与 error 互斥，不允许同时出现")
	}
	if e.OK && e.Data == nil {
		return fmt.Errorf("ok=true 时必须携带 data")
	}
	if !e.OK && e.Error == nil {
		return fmt.Errorf("ok=false 时必须携带 error")
	}
	if e.OK && e.Data != nil && e.Data.Items == nil {
		return fmt.Errorf("items 绝不为 null，空结果必须为 []")
	}
	if e.Error != nil {
		d, ok := ErrorDefOf(e.Error.Code)
		if !ok {
			return fmt.Errorf("未定义的错误码 %q", e.Error.Code)
		}
		if e.Error.Class != d.Class || e.Error.ExitCode != d.ExitCode {
			return fmt.Errorf("错误码 %q 的 class/exit 与 errors.json 不一致", e.Error.Code)
		}
	}
	return nil
}
