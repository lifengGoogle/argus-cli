package cli

import (
	"encoding/json"
	"flag"
	"io"
	"strconv"
	"strings"

	"github.com/lifengGoogle/argus-cli/internal/cli/credential"
	"github.com/lifengGoogle/argus-cli/internal/cli/render"
	"github.com/lifengGoogle/argus-cli/internal/cli/transport"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// multiStr 支持可重复传入的命令行参数。
type multiStr []string

func (m *multiStr) String() string { return strings.Join(*m, ",") }
func (m *multiStr) Set(v string) error {
	*m = append(*m, v)
	return nil
}

// runInvoke 实现 ADR-1 通用调用入口：argus-cli invoke <tool> [--arg k=v ...] [--args-json '{...}']。
// 新增工具仅改网关 tools.yaml + policies.yaml，零改 CLI 代码（AC-01）。
func (a *App) runInvoke(g globalOpts, argv []string) int {
	if len(argv) == 0 || strings.HasPrefix(argv[0], "-") {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamMissing).WithMessage("缺少目标工具名"))
	}
	toolName := argv[0]
	fs := flag.NewFlagSet("invoke", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var kvs multiStr
	argsJSON := fs.String("args-json", "", "JSON 对象形式参数")
	fs.Var(&kvs, "arg", "键值对参数 k=v（可重复）")
	if err := fs.Parse(argv[1:]); err != nil || fs.NArg() > 0 {
		return a.emitFail(g, g.traceID, toolName, contract.NewError(contract.CodeParamInvalid).WithMessage("invoke 参数格式非法"))
	}

	params := map[string]any{}
	if *argsJSON != "" {
		if err := json.Unmarshal([]byte(*argsJSON), &params); err != nil {
			return a.emitFail(g, g.traceID, toolName, contract.NewError(contract.CodeParamInvalid).WithMessage("args_json 不是合法 JSON 对象"))
		}
	}
	rawKVs := map[string][]string{}
	for _, pair := range kvs {
		eq := strings.IndexByte(pair, '=')
		if eq <= 0 {
			return a.emitFail(g, g.traceID, toolName, contract.NewError(contract.CodeParamInvalid).WithMessage("arg 必须为 key=value 格式"))
		}
		k, v := pair[:eq], pair[eq+1:]
		rawKVs[k] = append(rawKVs[k], v)
	}

	return a.executeInvoke(g, toolName, params, rawKVs)
}

// executeInvoke 是 invoke 与 query 语法糖共享的统一执行入口（预校验缓存 → dry-run → 网关调用）。
func (a *App) executeInvoke(g globalOpts, toolName string, params map[string]any, rawKVs map[string][]string) int {
	var cli *transport.Client
	var cred *credential.Resolved
	if !g.dryRun {
		var eb *contract.ErrorBody
		cli, cred, eb = a.resolveClient(g, true)
		if eb != nil {
			return a.emitFail(g, g.traceID, toolName, eb)
		}
	} else {
		cred, _ = a.Store.Resolve()
	}

	var tv *contract.ToolView
	if cred != nil && cred.GatewayURL != "" {
		if g.dryRun {
			if c, ok := a.loadToolsCache(cred.GatewayURL); ok {
				for i := range c.Tools {
					if c.Tools[i].Name == toolName {
						tv = &c.Tools[i]
						break
					}
				}
			}
		} else {
			tv = a.findCachedTool(cli, cred.GatewayURL, g.traceID, toolName)
		}
	}

	// 按 schema 类型将 --arg k=v 转换为 JSON 原生类型（供 contract.ValidateParams 校验）
	for k, vals := range rawKVs {
		if tv != nil {
			if spec, ok := tv.Params[k]; ok {
				cv, okConv := coerceKV(spec, vals)
				if !okConv {
					return a.emitFail(g, g.traceID, toolName, contract.NewError(contract.CodeParamInvalid).WithFieldErrors([]contract.FieldErr{
						{Field: k, Code: contract.CodeParamInvalid, Constraint: map[string]any{"type": spec.Type}, Actual: map[string]any{"value": vals}},
					}))
				}
				params[k] = cv
				continue
			}
		}
		// schema 未知时（如刚热加载的新工具 AC-01）：同名重复键自动转数组，单值保留字符串
		if len(vals) == 1 {
			params[k] = vals[0]
		} else {
			arr := make([]any, len(vals))
			for i, v := range vals {
				arr[i] = v
			}
			params[k] = arr
		}
	}

	// 本地预校验（ADR-12 / T1.4 DoD）：校验失败不发起网络请求
	if tv != nil {
		if ferrs := localPreValidate(tv, params); len(ferrs) > 0 {
			code := contract.CodeParamInvalid
			if ferrs[0].Code == contract.CodeTimeRangeExceeded {
				code = contract.CodeTimeRangeExceeded
			}
			return a.emitFail(g, g.traceID, toolName, contract.NewError(code).WithFieldErrors(ferrs))
		}
	}

	if g.dryRun {
		_ = render.WriteJSON(a.Stdout, map[string]any{
			"schema_version": contract.SchemaVersion,
			"ok":             true,
			"dry_run":        true,
			"trace_id":       g.traceID,
			"tool":           toolName,
			"params":         params,
		}, g.pretty)
		return 0
	}

	env := cli.Invoke(bgCtx(), g.traceID, toolName, params)
	return a.emitEnvelope(g, env)
}

func coerceKV(spec contract.ParamSpec, vals []string) (any, bool) {
	switch spec.Type {
	case "int":
		n, err := strconv.Atoi(vals[len(vals)-1])
		if err != nil {
			return nil, false
		}
		return float64(n), true // 与 json.Unmarshal 数字类型对齐（contract.ValidateParams 期望 float64）
	case "string_set", "enum_set", "plain_text_set":
		out := make([]any, 0, len(vals))
		for _, v := range vals {
			out = append(out, v)
		}
		return out, true
	default:
		return vals[len(vals)-1], true
	}
}
