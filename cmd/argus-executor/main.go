// argus-executor：日志服务器侧受控执行代理（二期：local / ssh / ssh+跳板 可配置接入）。
// 用法: argus-executor -config configs/executor.yaml
package main

import (
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/executor"
	"github.com/lifengGoogle/argus-cli/internal/executor/adapter/textlog"
	"github.com/lifengGoogle/argus-cli/internal/executor/server"
	"github.com/lifengGoogle/argus-cli/internal/executor/source"
)

func main() {
	ver := flag.Bool("version", false, "输出版本 JSON")
	cfgPath := flag.String("config", "configs/executor.yaml", "配置文件路径")
	flag.Parse()
	if *ver {
		b, _ := json.Marshal(struct {
			Binary          string `json:"binary"`
			Version         string `json:"version"`
			ContractVersion int    `json:"contract_version"`
			BuildCommit     string `json:"commit"`
			BuildDate       string `json:"build_date"`
		}{"argus-executor", contract.EffectiveVersion(), contract.ContractVersion, contract.BuildCommit, contract.BuildDate})
		fmt.Println(string(b))
		return
	}

	// loadAll 把「配置加载 + Registry 构建 + 查询器组装」收敛为一个可复用入口
	// （启动与 SIGHUP 热重载共用；全量校验失败返回错误，调用方保留旧配置，ADR-17）。
	loadAll := func() (*textlog.Querier, *executor.Config, *source.Registry, error) {
		cfg, err := executor.Load(*cfgPath)
		if err != nil {
			return nil, nil, nil, err
		}
		reg, err := executor.BuildRegistry(cfg)
		if err != nil {
			return nil, nil, nil, err
		}
		q := &textlog.Querier{Reg: reg, MaxLineBytes: cfg.MaxLineBytes}
		return q, cfg, reg, nil
	}

	q, cfg, curReg, err := loadAll()
	if err != nil {
		fmt.Fprintf(os.Stderr, "argus-executor: 启动失败: %v\n", err)
		os.Exit(1)
	}
	srv := server.New(q, cfg.Workers)

	var tlsCfg *tls.Config
	if cfg.TLSCert != "" {
		tlsCfg, err = server.TLSConfig(cfg.TLSCert, cfg.TLSKey, cfg.TLSCA, cfg.ClientCN)
		if err != nil {
			fmt.Fprintf(os.Stderr, "argus-executor: TLS 初始化失败: %v\n", err)
			os.Exit(1)
		}
	} else {
		fmt.Fprintln(os.Stderr, "argus-executor: 警告——未启用 mTLS，仅限本地开发使用")
	}

	// SIGHUP 热重载（ADR-17）：非法配置保留旧配置 + 告警；在飞查询不中断（AC-26）。
	// P2-5：旧 Registry 延迟 15s（> 网关 10s 超时）主动 Close，被删设备的 ssh 池不再等 idle TTL。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for sig := range sigCh {
			if sig == syscall.SIGHUP {
				fmt.Fprintln(os.Stderr, "argus-executor: 收到 SIGHUP，开始热重载接入配置")
				nq, _, nreg, err := loadAll()
				if err != nil {
					fmt.Fprintf(os.Stderr, "argus-executor: 热重载失败，保留旧配置: %v\n", err)
					continue
				}
				srv.SetQuerier(nq)
				old := curReg
				curReg = nreg
				if old != nil {
					go func() {
						time.Sleep(15 * time.Second) // ponytail: draining 窗口固定 15s（≥ 网关超时）
						old.Close()
					}()
				}
				fmt.Fprintf(os.Stderr, "argus-executor: 热重载成功（devices=%d）\n", len(nq.Reg.Devices()))
				continue
			}
			os.Exit(0)
		}
	}()

	fmt.Fprintf(os.Stderr, "argus-executor: 监听 %s，workers=%d，devices=%d\n",
		cfg.Listen, cfg.Workers, len(cfg.Devices))
	if err := srv.ListenAndServe(cfg.Listen, tlsCfg); err != nil {
		fmt.Fprintf(os.Stderr, "argus-executor: 服务退出: %v\n", err)
		os.Exit(1)
	}
}
