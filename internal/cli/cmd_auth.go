package cli

import (
	"flag"
	"io"

	"github.com/lifengGoogle/argus-cli/internal/cli/credential"
	"github.com/lifengGoogle/argus-cli/internal/cli/render"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

func (a *App) runAuth(g globalOpts, argv []string) int {
	if len(argv) == 0 {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamMissing).WithMessage("缺少 auth 子命令，支持：login / status / refresh / logout"))
	}
	switch argv[0] {
	case "status":
		return a.authStatus(g, argv[1:])
	case "login":
		return a.authLogin(g, argv[1:])
	case "refresh":
		return a.authRefresh(g, argv[1:])
	case "logout":
		return a.authLogout(g, argv[1:])
	default:
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamInvalid).WithMessage("未知 auth 子命令："+argv[0]))
	}
}

// authStatus 输出当前认证状态与凭据来源（绝不输出明文 token，§3.1 / AC-13）。
func (a *App) authStatus(g globalOpts, argv []string) int {
	if len(argv) > 0 {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamUnknown).WithMessage("auth status 不接受额外参数"))
	}
	res, err := a.Store.Resolve()
	if err != nil {
		if err == credential.ErrConfigBadPerm {
			return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeCLIConfigInvalid).WithMessage(err.Error()))
		}
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeCredentialStoreError))
	}
	user, exp := credential.InspectJWTClaims(res.UserToken)
	out := map[string]any{
		"schema_version":    contract.SchemaVersion,
		"ok":                true,
		"authenticated":     res.AgentToken != "" && res.UserToken != "" && res.GatewayURL != "",
		"mode":              res.Mode,
		"agent_source":      res.AgentSource,
		"user_source":       res.UserSource,
		"user":              user,
		"expires_at":        exp,
		"gateway":           res.GatewayURL,
		"mtls_configured":   res.ClientCert != "" && res.ClientKey != "",
	}
	_ = render.WriteJSON(a.Stdout, out, g.pretty)
	return 0
}

// authLogin 配置网关地址并将凭据存入 OS Keychain；Headless 模式幂等 no-op 立即 exit 0（T1.6）。
func (a *App) authLogin(g globalOpts, argv []string) int {
	fs := flag.NewFlagSet("auth login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	gateway := fs.String("gateway", "", "网关地址")
	cert := fs.String("cert", "", "客户端证书路径")
	key := fs.String("key", "", "客户端私钥路径")
	ca := fs.String("ca", "", "网关 CA 路径")
	insecure := fs.Bool("insecure", false, "跳过 TLS 校验（仅开发）")
	agentTok := fs.String("agent-token", "", "Agent Token（写入系统密钥链，不落明文文件）")
	userTok := fs.String("user-token", "", "委托用户 JWT（写入系统密钥链，不落明文文件）")
	if err := fs.Parse(argv); err != nil {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamInvalid).WithMessage("auth login 参数非法"))
	}

	// Headless 幂等 no-op（T1.6 DoD）：环境变量已注入凭据且未传覆盖参数时直接成功
	if a.Store.IsHeadless() && *agentTok == "" && *userTok == "" {
		res, _ := a.Store.Resolve()
		gw := res.GatewayURL
		if *gateway != "" {
			gw = *gateway
		}
		_ = render.WriteJSON(a.Stdout, map[string]any{
			"schema_version": contract.SchemaVersion,
			"ok":             true,
			"mode":           "headless",
			"noop":           true,
			"gateway":        gw,
		}, g.pretty)
		return 0
	}

	cfg, err := a.Store.LoadConfig()
	if err != nil {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeCLIConfigInvalid).WithMessage(err.Error()))
	}
	if *gateway != "" {
		cfg.GatewayURL = *gateway
	}
	if *cert != "" {
		cfg.ClientCert = *cert
	}
	if *key != "" {
		cfg.ClientKey = *key
	}
	if *ca != "" {
		cfg.CAFile = *ca
	}
	if *insecure {
		cfg.AllowInsecure = true
	}
	if cfg.GatewayURL == "" {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamMissing).WithMessage("缺少网关地址配置"))
	}
	if err := a.Store.SaveConfig(cfg); err != nil {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeCredentialStoreError).WithMessage("写入本地配置失败"))
	}
	if *agentTok != "" || *userTok != "" {
		if err := a.Store.SaveTokens(*agentTok, *userTok); err != nil {
			return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeCredentialStoreError).WithMessage(err.Error()))
		}
	}
	_ = render.WriteJSON(a.Stdout, map[string]any{
		"schema_version": contract.SchemaVersion,
		"ok":             true,
		"mode":           "keychain",
		"gateway":        cfg.GatewayURL,
	}, g.pretty)
	return 0
}

// authRefresh 刷新用户短期令牌（§3.1 / B2）；无 refresh_token 时明确返回 REFRESH_NOT_AVAILABLE（exit 4）。
func (a *App) authRefresh(g globalOpts, argv []string) int {
	if len(argv) > 0 {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamUnknown).WithMessage("auth refresh 不接受额外参数"))
	}
	// ponytail: OIDC device flow / refresh endpoint 接入在 PRE-4 IAM 信息就绪后补全；
	// 当前 headless / 短期 token 注入场景按契约明确返回 exit 4 REFRESH_NOT_AVAILABLE
	return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeRefreshNotAvailable))
}

// authLogout 清除本地密钥链条目与配置/工具缓存。
func (a *App) authLogout(g globalOpts, argv []string) int {
	if len(argv) > 0 {
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamUnknown).WithMessage("auth logout 不接受额外参数"))
	}
	_ = a.Store.Clear()
	_ = render.WriteJSON(a.Stdout, map[string]any{
		"schema_version": contract.SchemaVersion,
		"ok":             true,
		"cleared":        true,
	}, g.pretty)
	return 0
}
