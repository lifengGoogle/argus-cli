// Package cli 是 argus-cli CLI 的命令分发与退出码单点出口（T1.1~T1.6）。
// 规约：
// - internal/** 禁止 os.Exit，退出码仅由 Run 返回、cmd/argus-cli/main.go 单点退出；
// - stdout 写入严格收口到 render 包，保证单行紧凑 JSON（AC-15）。
package cli

import (
	"context"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/cli/credential"
	"github.com/lifengGoogle/argus-cli/internal/cli/render"
	"github.com/lifengGoogle/argus-cli/internal/cli/transport"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// globalOpts 是所有子命令共享的全局选项（§3.1）。
type globalOpts struct {
	jsonMode bool
	pretty   bool
	traceID  string
	timeout  time.Duration
	verbose  bool
	dryRun   bool
	help     bool
	version  bool
}

// App 持有 CLI 的可替换 IO 与存储依赖（便于单测与 E2E）。
type App struct {
	Stdout     io.Writer
	Stderr     io.Writer
	Store      *credential.Store
	Now        func() time.Time
	UpdateExe  string              // 自更新目标二进制路径覆盖（默认 os.Executable，测试注入）
	Getenv     func(string) string // 环境变量读取覆盖（默认 os.Getenv，测试注入）
	HTTPClient *http.Client        // 自更新 HTTP 客户端覆盖（测试注入）
}

// DefaultApp 返回生产 CLI 实例。
func DefaultApp() *App {
	return &App{
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Store:  credential.DefaultStore(),
		Now:    time.Now,
	}
}

// Run 是 cmd/argus-cli 的唯一入口。
func Run(argv []string) int {
	return DefaultApp().Run(argv)
}

// Run 解析全局选项与子命令并返回进程退出码（ADR-4）。
func (a *App) Run(argv []string) int {
	g, rest, errMsg := peelGlobalFlags(argv)
	if errMsg != "" {
		return a.emitFail(g, "", "", contract.NewError(contract.CodeParamInvalid).WithMessage(errMsg))
	}
	if g.traceID == "" {
		g.traceID = transport.GenTraceID()
	}
	// GAP-02：自描述入口。help / --help / -h / --version 恒 exit 0 且单行合法 JSON（AC-15 同样约束）
	if g.help {
		return a.runHelp(g)
	}
	if g.version && (len(rest) == 0 || rest[0] != "version") {
		return a.runVersion(g, nil)
	}
	if len(rest) == 0 {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamMissing).WithMessage("缺少子命令，输入 help 查看可用子命令"))
	}
	switch rest[0] {
	case "version":
		return a.runVersion(g, rest[1:])
	case "help":
		return a.runHelp(g)
	case "auth":
		return a.runAuth(g, rest[1:])
	case "tools":
		return a.runTools(g, rest[1:])
	case "invoke":
		return a.runInvoke(g, rest[1:])
	case "query":
		return a.runQuery(g, rest[1:])
	case "update":
		return a.runUpdate(g, rest[1:])
	default:
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamInvalid).WithMessage("未知子命令："+rest[0]+"，输入 help 查看可用子命令"))
	}
}

// peelGlobalFlags 从任意位置剥离全局 flag，避免因放置于子命令前后引发解析失败。
func peelGlobalFlags(argv []string) (globalOpts, []string, string) {
	var g globalOpts
	out := make([]string, 0, len(argv))
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			out = append(out, argv[i:]...)
			break
		}
		switch {
		case arg == "--json":
			g.jsonMode = true
		case arg == "--pretty":
			g.pretty = true
		case arg == "--verbose":
			g.verbose = true
		case arg == "--dry-run":
			g.dryRun = true
		case arg == "--help", arg == "-h":
			g.help = true
		case arg == "--version":
			g.version = true
		case arg == "--trace-id":
			if i+1 >= len(argv) {
				return g, nil, "trace_id 参数缺少取值"
			}
			i++
			g.traceID = argv[i]
		case strings.HasPrefix(arg, "--trace-id="):
			g.traceID = strings.TrimPrefix(arg, "--trace-id=")
		case arg == "--timeout":
			if i+1 >= len(argv) {
				return g, nil, "timeout 参数缺少取值"
			}
			i++
			d, err := parseTimeout(argv[i])
			if err != nil {
				return g, nil, "timeout 取值非法"
			}
			g.timeout = d
		case strings.HasPrefix(arg, "--timeout="):
			d, err := parseTimeout(strings.TrimPrefix(arg, "--timeout="))
			if err != nil {
				return g, nil, "timeout 取值非法"
			}
			g.timeout = d
		default:
			out = append(out, arg)
		}
	}
	return g, out, ""
}

func parseTimeout(s string) (time.Duration, error) {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d, nil
	}
	if sec, err := strconv.Atoi(s); err == nil && sec > 0 {
		return time.Duration(sec) * time.Second, nil
	}
	return 0, strconv.ErrSyntax
}

func (a *App) verboseWriter(g globalOpts) io.Writer {
	if g.verbose {
		return a.Stderr
	}
	return nil
}

func (a *App) emitEnvelope(g globalOpts, env *contract.Envelope) int {
	_ = render.WriteJSON(a.Stdout, env, g.pretty)
	return exitFor(env)
}

func (a *App) emitFail(g globalOpts, traceID, tool string, eb *contract.ErrorBody) int {
	if traceID == "" {
		traceID = transport.GenTraceID()
	}
	return a.emitEnvelope(g, contract.FailEnvelope(traceID, tool, eb))
}

func (a *App) runVersion(g globalOpts, argv []string) int {
	if len(argv) > 0 {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamUnknown).WithMessage("version 不接受额外参数"))
	}
	// 版本探针结构只增不改（3.4）：commit / build_date / os_arch 为分发升级链路新增字段。
	out := struct {
		Version              string `json:"version"`
		ContractVersion      int    `json:"contract_version"`
		MinSupportedContract int    `json:"min_supported_contract"`
		BuildCommit          string `json:"commit"`
		BuildDate            string `json:"build_date"`
		OSArch               string `json:"os_arch"`
	}{
		Version:              contract.EffectiveVersion(),
		ContractVersion:      contract.ContractVersion,
		MinSupportedContract: contract.MinSupportedContract,
		BuildCommit:          contract.BuildCommit,
		BuildDate:            contract.BuildDate,
		OSArch:               runtime.GOOS + "/" + runtime.GOARCH,
	}
	_ = render.WriteJSON(a.Stdout, out, g.pretty)
	return 0
}

// runHelp 输出固定结构的自描述帮助 JSON（GAP-02）：单行紧凑输出、恒 exit 0、stderr 恒空。
func (a *App) runHelp(g globalOpts) int {
	type cmdHelp struct {
		Command     string `json:"command"`
		Usage       string `json:"usage"`
		Description string `json:"description"`
	}
	out := struct {
		SchemaVersion string    `json:"schema_version"`
		OK            bool      `json:"ok"`
		Binary        string    `json:"binary"`
		Version       string    `json:"version"`
		Commands      []cmdHelp `json:"commands"`
		GlobalFlags   []string  `json:"global_flags"`
		ExitCodes     string    `json:"exit_codes_summary"`
	}{
		SchemaVersion: contract.SchemaVersion,
		OK:            true,
		Binary:        "argus-cli",
		Version:       contract.EffectiveVersion(),
		Commands: []cmdHelp{
			{"version", "argus-cli version [--json|--pretty]", "输出版本与契约版本（探针用）"},
			{"help", "argus-cli help（或全局 --help / -h）", "输出本帮助"},
			{"auth", "argus-cli auth login|status|refresh|logout [--gateway URL] ...", "凭据管理：登录、状态、刷新、登出（凭据仅存系统密钥链，不落明文文件）"},
			{"tools", "argus-cli tools [--json] [--no-cache]", "发现当前身份有权使用的工具、参数约束与可查设备"},
			{"invoke", "argus-cli invoke <tool> [--arg k=v ...] [--args-json '{...}']", "通用工具调用入口（网关新增工具零改 CLI）"},
			{"query", "argus-cli query --device ID --start T --end T [--min-level L] [--keyword TEXT] [--limit N]", "argus.query 的语法糖：按设备与时间窗只读查询日志"},
			{"update", "argus-cli update [--check]", "自更新：检查并升级到最新 Release（brew / go install 托管安装时给出对应升级命令）"},
		},
		GlobalFlags: []string{
			"--json", "--pretty", "--dry-run", "--trace-id <id>", "--timeout <dur>", "--verbose", "--help", "--version",
		},
		ExitCodes: "0 成功；1 本地环境错误；2 参数错误/超出扫描预算；3 超时（禁止原样重试）；4 认证过期；5 越权/时间窗受限；6 限流可退避重试（≤1 次）；7 工具/设备不存在或格式错配；8 需人工审批。完整定义见 errors.json。",
	}
	_ = render.WriteJSON(a.Stdout, out, g.pretty)
	return 0
}

func (a *App) resolveClient(g globalOpts, requireTokens bool) (*transport.Client, *credential.Resolved, *contract.ErrorBody) {
	cred, err := a.Store.Resolve()
	if err != nil {
		if err == credential.ErrConfigBadPerm {
			return nil, nil, contract.NewError(contract.CodeCLIConfigInvalid).WithMessage(err.Error())
		}
		return nil, nil, contract.NewError(contract.CodeCredentialStoreError).WithMessage("读取本地凭据失败")
	}
	if requireTokens && (cred.AgentToken == "" || cred.UserToken == "") {
		return nil, nil, contract.NewError(contract.CodeCredentialNotFound)
	}
	cli, eb := transport.New(cred, g.timeout, a.verboseWriter(g))
	if eb != nil {
		return nil, nil, eb
	}
	return cli, cred, nil
}

// exitFor 是信封错误到进程退出码的唯一映射（ADR-4）。
func exitFor(env *contract.Envelope) int {
	if env.OK {
		return 0
	}
	if env.Error != nil {
		if ec, ok := contract.ExitForClass(env.Error.Class); ok {
			return ec
		}
	}
	return 1
}

func bgCtx() context.Context { return context.Background() }
