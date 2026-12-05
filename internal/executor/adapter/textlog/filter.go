package textlog

import (
	"strings"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// Filter 是解析后行的匹配条件（字段级等值 + 纯子串，ADR-7）。
type Filter struct {
	Levels  map[string]bool // 等值集合（OR）
	MinRank int             // -1 表示未启用阈值
	Ranks   []int           // MinLevel 启用时的预计算级别集合
	Keyword []string        // AND，纯子串
	Scope   string          // message | line
	Exclude []string        // NOT AND
	Sources map[string]bool
	Start   time.Time
	End     time.Time
}

// NewFilter 从契约参数构造过滤器（executor 侧只做必要校验，网关是权威）。
func NewFilter(p contract.ExecuteParams) (*Filter, error) {
	f := &Filter{Scope: "message", MinRank: -1, Ranks: []int{}}
	if p.KeywordScope != "" {
		if p.KeywordScope != "message" && p.KeywordScope != "line" {
			return nil, errParam("keyword_scope 必须是 message 或 line")
		}
		f.Scope = p.KeywordScope
	}
	if len(p.Level) > 0 && p.MinLevel != "" {
		return nil, errParam("level 与 min_level 不可同时使用")
	}
	if len(p.Level) > 0 {
		f.Levels = map[string]bool{}
		for _, l := range p.Level {
			if _, ok := levels[l]; !ok {
				return nil, errParam("非法日志级别")
			}
			f.Levels[l] = true
		}
	}
	if p.MinLevel != "" {
		r, ok := levels[p.MinLevel]
		if !ok {
			return nil, errParam("非法日志级别")
		}
		f.MinRank = r
	}
	for _, kw := range p.Keyword {
		if kw == "" {
			return nil, errParam("keyword 不能为空串")
		}
	}
	f.Keyword = p.Keyword
	f.Exclude = p.Exclude
	if len(p.Source) > 0 {
		f.Sources = map[string]bool{}
		for _, s := range p.Source {
			f.Sources[s] = true
		}
	}
	var err error
	if p.Start == "" || p.End == "" {
		return nil, errParam("start/end 必填")
	}
	if f.Start, err = time.Parse(time.RFC3339Nano, p.Start); err != nil {
		return nil, errParam("start 不是 RFC3339")
	}
	if f.End, err = time.Parse(time.RFC3339Nano, p.End); err != nil {
		return nil, errParam("end 不是 RFC3339")
	}
	if !f.Start.Before(f.End) {
		return nil, errParam("start 必须早于 end")
	}
	if p.Order != "" && p.Order != "asc" && p.Order != "desc" {
		return nil, errParam("order 必须是 asc 或 desc")
	}
	return f, nil
}

// Match 报告一条原始行是否命中（AC-07 回归锁：level 只看字段，keyword 默认只看 message）。
func (f *Filter) Match(e *Entry, raw string) bool {
	if e.TS.Before(f.Start) || e.TS.After(f.End) {
		return false
	}
	if f.Levels != nil && !f.Levels[e.Level] {
		return false
	}
	if f.MinRank >= 0 && levels[e.Level] < f.MinRank {
		return false
	}
	if f.Sources != nil && !f.Sources[e.Source] {
		return false
	}
	hay := e.Message
	if f.Scope == "line" {
		hay = raw
	}
	for _, kw := range f.Keyword {
		if !strings.Contains(hay, kw) {
			return false
		}
	}
	for _, ex := range f.Exclude {
		if strings.Contains(hay, ex) {
			return false
		}
	}
	return true
}

type paramError struct{ msg string }

func (e *paramError) Error() string { return e.msg }

func errParam(m string) error { return &paramError{m} }

// IsParamError 供 server 层判断是否映射 400 PARAM_INVALID。
func IsParamError(err error) bool {
	_, ok := err.(*paramError)
	return ok
}
