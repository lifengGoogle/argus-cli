# Argus —— 企业 IT 系统 Agent CLI 访问层（设备日志只读查询）

> **Argus** — Governed CLI access layer for AI agents on legacy IT systems.
> 命名取自希腊神话百眼巨人：全程可见、永不阖眼的受治理访问。
> （一期历史文档中的旧名 `devicelog` / `access-gateway` / `log-executor` 已分别更名为 `argus-cli` / `argus-gateway` / `argus-executor`。）

在 Agent（WorkBuddy）与存量 IT 系统之间建立**受治理的 CLI 访问层**：Agent 面对的是带约束的受治理命令而非原生 Shell，每次调用做四元组判定（Agent 身份、委托用户、目标工具、调用参数），只读先行、结构性防崩溃、全量审计可追溯、零后端凭据扩散。

- 当前版本：`v0.1.0`（契约 `contract_version=1`）；二进制版本号经 `-ldflags` 编译期注入，`argus-cli version` 自报
- 首个落地场景：设备日志服务器只读查询（`argus.query`）+ WorkBuddy CLI Connector
- 文档导航：需求/设计 `DESIGN.md` → 评审 `DESIGN-REVIEW.md` → 实施方案 `IMPLEMENTATION-PLAN.md` → 验收报告 `ACCEPTANCE-REPORT.md` → 运维手册 `deploy/RUNBOOK.md` → CLI 开发历程 `CLI-DEVLOG.md` → Agent 提示词：调用 `connector/AGENT-PROMPT.md` / 安装 `connector/AGENT-INSTALL.md`

## 架构总览

```text
+------------------------------------------------------------------+
| Agent 运行环境（不可信调用侧，零后端凭据）                          |
|   argus-cli CLI —— env/Keychain 凭据，mTLS + 短 TTL Token         |
+---------------------------------|--------------------------------+
              [边界 1: HTTPS + mTLS + 短TTL Token + 委托用户 JWT]
                                  v
+------------------------------------------------------------------+
| argus-gateway ×2（无状态，SIGHUP 热重载）                         |
|   AuthN → AuthZ粗(同构) → L3拦截 → 契约校验 → AuthZ细(交集+时间窗)  |
|   → 限流/并发/熔断 → mTLS 转发 → 脱敏 → 哈希链审计(fail-closed)     |
+---------------------------------|--------------------------------+
              [边界 2: 内网 mTLS，仅放行 CN=argus-gateway]
                                  v
+------------------------------------------------------------------+
| argus-executor（日志服务器侧，不改存储）                              |
|   cgroups v2 硬隔离(CPU≤15%/内存256M/IO idle) + 有界 Worker Pool   |
|   5 段行契约解析 / 字节预算前置拒绝 / 游标续读 / safepath 查表      |
+------------------------------------------------------------------+
```

三道信任边界、九类退出码（`internal/contract/errors.json`，`class↔exit` 1:1）与响应信封（`schema_version="1"`）是三端共享的冻结契约，变更须走 CR 并同步 CLI / 网关 / executor / Connector 四处（`make contract-check` 强制校验）。

## 安装与升级

| 渠道 | 安装 | 升级 |
|---|---|---|
| **Homebrew（macOS / Linuxbrew 首选）** | `brew install lifengGoogle/tap/argus-cli` | `brew upgrade lifengGoogle/tap/argus-cli` |
| 一键脚本（Linux / CI / 容器） | `curl -fsSL https://raw.githubusercontent.com/lifengGoogle/argus-cli/main/scripts/install.sh \| bash` | 重跑脚本 |
| go install（有 Go 工具链） | `go install github.com/lifengGoogle/argus-cli/cmd/argus-cli@latest` | 重跑命令 |
| 手动下载 | [GitHub Releases](https://github.com/lifengGoogle/argus-cli/releases)（含 `checksums.txt`） | 下载新版本替换 |

- `argus-cli update`：自更新命令。感知安装方式——brew / `go install` 托管安装只提示对应升级命令；脚本/手动安装走「下载 + sha256 强校验 + 原子替换（旧版保留为 `.old`）」；`--check` 仅检查。`ARGUS_DISABLE_SELF_UPDATE=1` 可禁用，`ARGUS_UPDATE_API_BASE` 可指向内网镜像。
- 服务端组件（`argus-gateway` / `argus-executor`）不进 brew：每次发版随 Release 附 `argus-server_<ver>_linux_<arch>.tar.gz`（含 systemd unit 与 RUNBOOK），按 `deploy/RUNBOOK.md` 部署。
- 发版流程：`git tag vX.Y.Z && git push --tags`，然后 `GITHUB_TOKEN=... make release`（GoReleaser 自动出四平台产物 + checksums + 更新 Homebrew Cask）；`make release-snapshot` 可本地预演。

## 快速开始

```bash
make build                                  # 编译 bin/argus-cli、bin/argus-gateway、bin/argus-executor
./deploy/gen-mtls-certs.sh /tmp/argus-cli-certs 127.0.0.1   # 本地 mTLS 证书
# 按 configs/executor.yaml、configs/tools.yaml、configs/gateway.yaml 注释填入证书路径与 127.0.0.1
./bin/argus-executor -config configs/executor.yaml            # 终端 1
./bin/argus-gateway -config configs/gateway.yaml           # 终端 2
# 终端 3：注入 ARGUS_GATEWAY_URL / ARGUS_AGENT_TOKEN / ARGUS_USER_TOKEN（Headless）后：
./bin/argus-cli help                        # 自描述帮助（--help / -h / --version 等价入口）
./bin/argus-cli tools --json                # 发现可查工具与设备
./bin/argus-cli query --device dev-east-01 --since 1h --min-level WARN
```

完整分步教程（含开发态 JWT 签发命令、护栏体验用例、退出码速查表）见 `ACCEPTANCE-REPORT.md` 同级的仓库会话记录或 `connector/SKILL.md`（Agent 视角契约）。

## 常用 make 目标

| 目标 | 作用 |
|---|---|
| `make build` | 编译三端二进制到 `bin/` |
| `make test` | 全量测试（`-race`） |
| `make contract-check` | 契约一致性：errors.json ↔ golden ↔ SKILL.md 35 码 1:1 |
| `make lint` | 架构红线：依赖方向 / 禁 `os.Exit` / executor 禁 `regexp` / stdout 单出口 |
| `make e2e` | 真三端二进制端到端验收（含 L5 安全 / L7 混沌 / 真 mTLS） |
| `make bench` | 文本扫描吞吐与字节预算前置拒绝基准 |
| `make fixtures` | 重新生成 `testdata/logs` 测试夹具 |
| `make release-snapshot` | 本地 GoReleaser 快照预演（产物在 `dist/`，不发布） |

## 目录职责

```text
cmd/                 三端入口（argus-cli / argus-gateway / argus-executor，退出码单点 os.Exit）
internal/contract/   三端共享冻结契约：信封、errors.json(35码)、工具 schema、参数校验器、executor API
internal/cli/        CLI：命令分发、凭据(env→Keychain 零明文落盘)、传输(mTLS+有限重试)、render 单行输出
internal/gateway/    网关：管线(ADR-6 顺序固化)、authn/authz、guardrail(限流/熔断)、audit(哈希链)、redact、registry
internal/executor/   执行代理：mTLS server、有界 Worker Pool、textlog 适配器(解析/预算/游标)、safepath
configs/             声明式配置单一事实源：tools / policies / gateway / executor / agents / redaction
connector/           WorkBuddy CLI Connector 发布包（meta / cli.json / SKILL.md / icon）
deploy/              生产部署：systemd(cgroups v2) unit、mTLS 签发脚本、RUNBOOK
testdata/            日志夹具(basic/trap/same_ms/longline/malformed/tz...) 与 golden 信封
scripts/             夹具与 1GB big.log 生成脚本
```

## 安全不变量（代码红线，`make lint` 强制）

- 后端凭据绝不进入 Agent 上下文；CLI 本地仅存网关地址 + 令牌（Keychain / env），`credentials.json` 禁止存在。
- 默认拒绝：未注册/无权工具同构响应（不泄露存在性）；风险等级缺省降级 L3 全拒。
- 日志行匹配零正则（仅字段比较与纯子串）；`device→路径` 查映射表，禁止任何拼接。
- 超时零重试；仅 `exit 6` 按 `retry_after_ms` 退避重试 ≤ 1 次，幂等键全程唯一。
- 审计 fail-closed：审计通道不可用宁可拒绝服务，不留无审计调用；哈希链 + 定时 head hash 外发防篡改。
