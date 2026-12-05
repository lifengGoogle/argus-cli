package cli

import (
	"flag"
	"io"
	"strings"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
)

const defaultQueryTool = "argus.query"

// runQuery 是 invoke argus.query 的语法糖（ADR-1 / §3.1）。
func (a *App) runQuery(g globalOpts, argv []string) int {
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var devices, levels, keywords, excludes, sources multiStr
	start := fs.String("start", "", "起始时间 RFC3339")
	end := fs.String("end", "", "结束时间 RFC3339")
	since := fs.String("since", "", "相对时间范围，如 1h / 30m")
	last := fs.String("last", "", "since 的兼容别名")
	minLevel := fs.String("min-level", "", "最低日志级别阈值")
	kwScope := fs.String("keyword-scope", "", "message|line")
	limit := fs.Int("limit", 0, "最大返回行数")
	order := fs.String("order", "", "asc|desc")
	cursor := fs.String("cursor", "", "续读游标")

	fs.Var(&devices, "device", "目标设备（可重复或逗号分隔）")
	fs.Var(&levels, "level", "日志级别（可重复或逗号分隔）")
	fs.Var(&keywords, "keyword", "纯文本关键词（可重复，AND）")
	fs.Var(&excludes, "exclude", "排除纯文本（可重复，NOT AND）")
	fs.Var(&sources, "source", "日志来源组件（可重复）")

	if err := fs.Parse(argv); err != nil || fs.NArg() > 0 {
		return a.emitFail(g, g.traceID, defaultQueryTool, contract.NewError(contract.CodeParamInvalid).WithMessage("query 参数解析失败"))
	}

	// 相对时间糖：--since / --last 本地换算为 RFC3339（§3.1）
	rel := *since
	if rel == "" {
		rel = *last
	} else if *last != "" {
		return a.emitFail(g, g.traceID, defaultQueryTool, contract.NewError(contract.CodeParamConflict).WithMessage("相对时间参数不可同时指定"))
	}
	if rel != "" {
		if *start != "" || *end != "" || *cursor != "" {
			return a.emitFail(g, g.traceID, defaultQueryTool, contract.NewError(contract.CodeParamConflict).WithMessage("相对时间与绝对起止时间或游标互斥"))
		}
		d, err := time.ParseDuration(rel)
		if err != nil || d <= 0 {
			return a.emitFail(g, g.traceID, defaultQueryTool, contract.NewError(contract.CodeParamInvalid).WithMessage("相对时间格式非法，请使用如 30m 或 1h"))
		}
		now := a.Now().In(time.FixedZone("CST", 8*3600))
		*start = now.Add(-d).Format(time.RFC3339)
		*end = now.Format(time.RFC3339)
	}
	if *cursor != "" && (*start != "" || *end != "") {
		return a.emitFail(g, g.traceID, defaultQueryTool, contract.NewError(contract.CodeParamConflict).WithMessage("游标与起止时间不可同时使用"))
	}
	if len(levels) > 0 && *minLevel != "" {
		return a.emitFail(g, g.traceID, defaultQueryTool, contract.NewError(contract.CodeParamConflict).WithMessage("精确级别与最低级别阈值不可同时使用"))
	}

	params := map[string]any{}
	if ds := splitCSV(devices); len(ds) > 0 {
		params["device"] = toAnySlice(ds)
	}
	if *start != "" {
		params["start"] = *start
	}
	if *end != "" {
		params["end"] = *end
	}
	if ls := splitCSV(levels); len(ls) > 0 {
		params["level"] = toAnySlice(ls)
	}
	if *minLevel != "" {
		params["min_level"] = *minLevel
	}
	if len(keywords) > 0 {
		params["keyword"] = toAnySlice(keywords)
	}
	if *kwScope != "" {
		params["keyword_scope"] = *kwScope
	}
	if len(excludes) > 0 {
		params["exclude"] = toAnySlice(excludes)
	}
	if ss := splitCSV(sources); len(ss) > 0 {
		params["source"] = toAnySlice(ss)
	}
	limitSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "limit" {
			limitSet = true
		}
	})
	if limitSet {
		params["limit"] = float64(*limit)
	}
	if *order != "" {
		params["order"] = *order
	}
	if *cursor != "" {
		params["cursor"] = *cursor
	}
	return a.executeInvoke(g, defaultQueryTool, params, nil)
}

func splitCSV(in []string) []string {
	var out []string
	for _, s := range in {
		for _, part := range strings.Split(s, ",") {
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
