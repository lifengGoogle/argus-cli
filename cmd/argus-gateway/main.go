// argus-gateway：受治理访问网关（M3）。
// 用法:
//   argus-gateway -config configs/gateway.yaml
//   argus-gateway audit-verify <audit.jsonl> [<more.jsonl>...]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/gateway/audit"
	"github.com/lifengGoogle/argus-cli/internal/gateway/authn"
	"github.com/lifengGoogle/argus-cli/internal/gateway/metrics"
	"github.com/lifengGoogle/argus-cli/internal/gateway/pipeline"
	"github.com/lifengGoogle/argus-cli/internal/gateway/policy"
	"github.com/lifengGoogle/argus-cli/internal/gateway/redact"
	"github.com/lifengGoogle/argus-cli/internal/gateway/registry"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "audit-verify" {
		runAuditVerify(os.Args[2:])
		return
	}

	ver := flag.Bool("version", false, "输出版本 JSON")
	cfgPath := flag.String("config", "configs/gateway.yaml", "配置文件路径")
	flag.Parse()
	if *ver {
		b, _ := json.Marshal(struct {
			Binary          string `json:"binary"`
			Version         string `json:"version"`
			ContractVersion int    `json:"contract_version"`
			BuildCommit     string `json:"commit"`
			BuildDate       string `json:"build_date"`
		}{"argus-gateway", contract.EffectiveVersion(), contract.ContractVersion, contract.BuildCommit, contract.BuildDate})
		fmt.Println(string(b))
		return
	}

	cfgFile, err := registry.LoadGatewayConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "argus-gateway: 配置加载失败: %v\n", err)
		os.Exit(1)
	}
	gw := cfgFile

	tools, err := registry.LoadTools(gw.ToolsFile)
	if err != nil {
		fatal("tools: %v", err)
	}
	pols, err := policy.Load(gw.PoliciesFile)
	if err != nil {
		fatal("policies: %v", err)
	}
	prof, err := redact.LoadProfile(gw.RedactionFile, "default-log")
	if err != nil {
		fatal("redaction: %v", err)
	}
	agents, err := authn.LoadAgents(gw.AgentsFile)
	if err != nil {
		fatal("agents: %v", err)
	}

	auditPath := filepath.Join(gw.AuditDir, fmt.Sprintf("audit-%s.jsonl", gw.InstanceID))
	aw, err := audit.Open(audit.Options{
		InstanceID:      gw.InstanceID,
		Path:            auditPath,
		FailClosed:      gw.Audit.FailClosed,
		WatermarkWarn:   gw.Audit.DiskWatermarkWarn,
		WatermarkReject: gw.Audit.DiskWatermarkReject,
	})
	if err != nil {
		fatal("audit: %v", err)
	}
	defer aw.Close()
	stopAnchor := aw.StartAnchorTicker(
		time.Duration(gw.Audit.HashAnchorIntervalSec)*time.Second,
		func(id string, seq int64, hash string, at time.Time) {
			// 外发到 stderr/journald 供企业日志采集器独立归档，防止本地审计文件被整文件回滚
			fmt.Fprintf(os.Stderr, "{\"type\":\"audit_head_anchor\",\"ts\":%q,\"instance_id\":%q,\"seq\":%d,\"head_hash\":%q}\n",
				at.Format(time.RFC3339), id, seq, hash)
		},
	)
	defer stopAnchor()

	var userSnap map[string][]string
	if gw.UserDevicesFile != "" {
		if b, rerr := os.ReadFile(gw.UserDevicesFile); rerr == nil {
			var f struct {
				Users map[string][]string `yaml:"users"`
			}
			if yaml.Unmarshal(b, &f) == nil {
				userSnap = f.Users
			}
		}
	}

	fwd, err := pipeline.NewForwarder(gw)
	if err != nil {
		fatal("forwarder: %v", err)
	}
	srv, err := pipeline.New(pipeline.Deps{
		Gw:           gw,
		Tools:        tools,
		Policies:     pols,
		Agents:       agents,
		RedactP:      prof,
		UserSnapshot: userSnap,
		Forward:      fwd.Invoke,
	}, aw, metrics.New())
	if err != nil {
		fatal("server: %v", err)
	}

	// SIGHUP 热重载：校验失败保留旧配置 + 告警（T3.3）
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for sig := range sigCh {
			if sig == syscall.SIGHUP {
				fmt.Fprintln(os.Stderr, "argus-gateway: 收到 SIGHUP，开始热重载")
				if err := srv.Reload(); err != nil {
					fmt.Fprintf(os.Stderr, "argus-gateway: 热重载失败，保留旧配置: %v\n", err)
				} else {
					fmt.Fprintln(os.Stderr, "argus-gateway: 热重载成功")
				}
				continue
			}
			_ = srv.Close()
			os.Exit(0)
		}
	}()

	fmt.Fprintf(os.Stderr, "argus-gateway: 监听 %s，实例 %s，审计 %s\n", gw.Listen, gw.InstanceID, auditPath)
	if err := srv.ListenAndServe(gw.Listen); err != nil {
		fatal("listen: %v", err)
	}
}

func runAuditVerify(paths []string) {
	if len(paths) == 0 {
		fmt.Fprintln(os.Stderr, "用法: argus-gateway audit-verify <audit.jsonl> [...]")
		os.Exit(2)
	}
	res, err := audit.Verify(paths...)
	if err != nil {
		fmt.Fprintf(os.Stderr, "audit-verify: 校验失败: %v\n", err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "argus-gateway: "+format+"\n", a...)
	os.Exit(1)
}
