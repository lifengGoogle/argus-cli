package cli

import (
	"flag"
	"io"

	"github.com/lifengGoogle/argus-cli/internal/cli/render"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

func (a *App) runTools(g globalOpts, argv []string) int {
	fs := flag.NewFlagSet("tools", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	noCache := fs.Bool("no-cache", false, "跳过缓存强制回源")
	if err := fs.Parse(argv); err != nil || fs.NArg() > 0 {
		return a.emitFail(g, g.traceID, "tools.list", contract.NewError(contract.CodeParamInvalid).WithMessage("tools 参数非法"))
	}
	cli, cred, eb := a.resolveClient(g, true)
	if eb != nil {
		return a.emitFail(g, g.traceID, "tools.list", eb)
	}
	if !*noCache {
		if c, ok := a.loadToolsCache(cred.GatewayURL); ok {
			_ = render.WriteJSON(a.Stdout, contract.ToolsResponse{
				SchemaVersion: contract.SchemaVersion,
				OK:            true,
				TraceID:       g.traceID,
				Tools:         c.Tools,
			}, g.pretty)
			return 0
		}
	}
	resp, errEnv := cli.ListTools(bgCtx(), g.traceID)
	if errEnv != nil {
		return a.emitEnvelope(g, errEnv)
	}
	a.saveToolsCache(cred.GatewayURL, resp.Tools)
	_ = render.WriteJSON(a.Stdout, resp, g.pretty)
	return 0
}
