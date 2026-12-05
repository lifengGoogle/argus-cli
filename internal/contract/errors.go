package contract

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed errors.json
var errorsJSON []byte

// ErrorsFile 是 errors.json 的载体结构（§3.4 硬约束 1 的事实源）。
type ErrorsFile struct {
	SchemaVersion string          `json:"schema_version"`
	Exits         map[string]string `json:"exits"` // exit_code(字符串) -> class
	Codes         []ErrorDef      `json:"codes"`
}

// ErrorDef 是单个错误码定义。
type ErrorDef struct {
	Code       string `json:"code"`
	Class      string `json:"class"`
	ExitCode   int    `json:"exit_code"`
	HTTPStatus *int   `json:"http_status"` // CLI 本地错误无 HTTP 语义，为 null
	Message    string `json:"message"`
}

var (
	errorIndex  map[string]ErrorDef
	exitByClass map[string]int
)

func init() {
	var f ErrorsFile
	if err := json.Unmarshal(errorsJSON, &f); err != nil {
		panic(fmt.Sprintf("contract: errors.json 解析失败: %v", err))
	}
	errorIndex = make(map[string]ErrorDef, len(f.Codes))
	exitByClass = make(map[string]int, len(f.Exits))
	for exitStr, class := range f.Exits {
		var exit int
		if _, err := fmt.Sscanf(exitStr, "%d", &exit); err != nil {
			panic(fmt.Sprintf("contract: errors.json exits 键 %q 非数字", exitStr))
		}
		if prev, dup := exitByClass[class]; dup && prev != exit {
			panic(fmt.Sprintf("contract: class %q 同时映射到 exit %d 与 %d，违反 1:1 绑定", class, prev, exit))
		}
		exitByClass[class] = exit
	}
	for _, d := range f.Codes {
		if _, dup := errorIndex[d.Code]; dup {
			panic(fmt.Sprintf("contract: 错误码 %q 重复定义", d.Code))
		}
		want, ok := exitByClass[d.Class]
		if !ok || want != d.ExitCode {
			panic(fmt.Sprintf("contract: 错误码 %q 的 class=%q exit=%d 与 exits 表不一致", d.Code, d.Class, d.ExitCode))
		}
		errorIndex[d.Code] = d
	}
}

// ErrorDefOf 返回错误码定义。
func ErrorDefOf(code string) (ErrorDef, bool) {
	d, ok := errorIndex[code]
	return d, ok
}

// AllErrorDefs 返回全部错误码定义（供 contract-check 与文档校验使用）。
func AllErrorDefs() []ErrorDef {
	out := make([]ErrorDef, 0, len(errorIndex))
	for _, d := range errorIndex {
		out = append(out, d)
	}
	return out
}

// ExitForClass 返回 class 对应的退出码（ADR-4：class 与 exit_code 1:1）。
func ExitForClass(class string) (int, bool) {
	e, ok := exitByClass[class]
	return e, ok
}

// NewError 按错误码构造 ErrorBody（§4.3 编码规约：禁止绕过本函数裸拼错误）。
// 消息取 errors.json 默认值，可用 With* 链式覆盖。
func NewError(code string) *ErrorBody {
	d, ok := errorIndex[code]
	if !ok {
		panic("contract: 未定义的错误码 " + code)
	}
	return &ErrorBody{Code: d.Code, Class: d.Class, ExitCode: d.ExitCode, Message: d.Message}
}

// WithMessage 覆盖默认消息（面向人的简述，禁止出现 CLI flag 形式）。
func (e *ErrorBody) WithMessage(m string) *ErrorBody { e.Message = m; return e }

// WithRetryAfterMS 设置重试等待毫秒数（仅 exit 6 场景）。
func (e *ErrorBody) WithRetryAfterMS(ms int) *ErrorBody { e.RetryAfterMS = &ms; return e }

// WithFieldErrors 附加结构化字段约束（供 CLI 渲染 hint）。
func (e *ErrorBody) WithFieldErrors(fe []FieldErr) *ErrorBody { e.Errors = fe; return e }
