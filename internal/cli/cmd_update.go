package cli

import (
	"context"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/cli/render"
	"github.com/lifengGoogle/argus-cli/internal/cli/update"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// updateDefaultTimeout 是未显式传 --timeout 时的更新网络预算（下载产物 + 校验）。
const updateDefaultTimeout = 60 * time.Second

// runUpdate 处理 argus-cli update [--check]（分发升级链路）：
// 感知安装方式；brew / go install 托管安装拒绝自替换并给出对应升级命令；
// tarball 安装走「下载 + sha256 强校验 + 原子替换（保留 .old）」。输出单行 JSON（AC-15）。
func (a *App) runUpdate(g globalOpts, argv []string) int {
	checkOnly := false
	for _, arg := range argv {
		if arg == "--check" {
			checkOnly = true
			continue
		}
		return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeParamUnknown).
			WithMessage("未知参数："+arg+"，update 仅支持 --check"))
	}

	exe := a.UpdateExe
	if exe == "" {
		p, err := os.Executable()
		if err != nil {
			return a.emitFail(g, g.traceID, "", contract.NewError(contract.CodeCLIConfigInvalid).
				WithMessage("无法定位当前二进制路径: "+err.Error()))
		}
		exe = p
	}
	getenv := a.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	hc := a.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: updateDefaultTimeout}
	}
	timeout := g.timeout
	if timeout <= 0 {
		timeout = updateDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(bgCtx(), timeout)
	defer cancel()

	res, eb := update.Run(ctx, update.Deps{
		ExePath:        exe,
		Getenv:         getenv,
		HTTPClient:     hc,
		GOOS:           runtime.GOOS,
		GOARCH:         runtime.GOARCH,
		CheckOnly:      checkOnly || g.dryRun, // --dry-run 与 --check 同义：只检查不替换
		CurrentVersion: contract.EffectiveVersion(),
	})
	if eb != nil {
		return a.emitFail(g, g.traceID, "", eb)
	}
	out := map[string]any{
		"schema_version":   contract.SchemaVersion,
		"ok":               true,
		"trace_id":         g.traceID,
		"current_version":  res.CurrentVersion,
		"latest_version":   res.LatestVersion,
		"install_method":   res.InstallMethod,
		"update_performed": res.UpdatePerformed,
		"backup_path":      res.BackupPath,
		"message":          res.Message,
	}
	_ = render.WriteJSON(a.Stdout, out, g.pretty)
	return 0
}
