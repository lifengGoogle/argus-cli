# 更新日志（Changelog）

所有显著变更记录于此。格式参照 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
版本遵循语义化版本；契约（`internal/contract/`）变更须同步四处并在 `make contract-check` 中回归。

## [Unreleased] - 二期（日志源接入方式可配置，进行中）

依据 `PHASE2-DESIGN.md` v0.3（ADR-13~20）实施；进度见 `PHASE2-STATUS.md`。

### Changed（变更）

- **项目更名 Argus**：Go module `agent-cli-access` → `argus`；三端二进制 `devicelog` / `access-gateway` / `log-executor` → **`argus-cli` / `argus-gateway` / `argus-executor`**；工具 ID `devicelog.query` / `devicelog.health` → `argus.query` / `argus.health`；Connector ID `enterprise-devicelog` → `enterprise-argus`；Keychain 服务名同步更名为 `enterprise-argus-cli`（**升级后需重新执行 `auth login`**）。一期历史文档（DESIGN / DESIGN-REVIEW / IMPLEMENTATION-PLAN / ACCEPTANCE-REPORT）保留旧名，作为当时交付的记录。

### Added（已落地）

- **S-2/S-3 Source 抽象**：`internal/executor/source`（`Stat/List/Open(offset)` 只搬字节，哨兵错误）；local 实现迁移，一期行为零变化（AC-19）。
- **S-1 配置结构化（ADR-14）**：`devices` 支持 access profile（local/ssh），字符串简写兼容；§4.3 启动期全量校验（字符集白名单、root/path 越界、私钥 0600、指纹必填禁 TOFU、`max_conns` 之和 ≤ workers、跳板独立密钥）；未知枚举 fail-fast。
- **S-4/S-5 ssh 接入（ADR-15/18）**：4 条固定命令模板 + 单引号包裹 + `LC_ALL=C stat`；指纹固定（目标机与跳板逐段独立）；进程内 ProxyJump（跳板不落目标机私钥）；连接池（按链路特征复用、坏连接剔除、60s 惰性回收）；ctx 取消传播。
- **S-6 治理（ADR-19）**：设备/跳板双层配额**满载立即拒绝**（`ErrBusy` → `CONCURRENCY_LIMITED`，配额随流生命周期持有）；跳板级快速失败（连续 3 次连接失败 → 30s 直拒，认证/指纹不计入）。
- **S-7 热重载（ADR-17）**：executor `SIGHUP` 全量校验换新；旧 Registry 15s draining 后主动 Close。
- **S-8 契约增量（ADR-16）**：`errors.json` 35→**36 码**（`SOURCE_UNREACHABLE`，retryable），四处同步 + `contract-check`。
- **S-9 最小可观测（§8）**：`/metrics`（`executor_source_errors_total{access,reason}`、`executor_via_breaker_state`、`executor_via_conns`）+ `endpoint_hash`/`via_hash` 结构化事件日志（拓扑不落明文，AC-27）。
- 游标代际校验（§6.1：size+mtime 指纹，`trust_remote_mtime=false` 时 mtime 不参与）。
- 预算前置语义修订（AC-24）：单文件超总预算 → **probe 之前**直接拒绝（零全量读取）。
- 测试基建：进程内 fake SSH（4 条模板真实执行 + direct-tcpip 白名单转发 + 延迟注入）；AC-20 对拍 / AC-21（12 payload）/ AC-22/23/24/25/28 用例；AC-27 拓扑不泄露 / AC-29 熔断快速拒绝新增断言。

### Pending（待完成）

- `bastion-api` 堡垒机适配器（ADR-20）：待厂商协议文档（Q-5a），配置层 fail-fast 占位。
- 真实 openssh / 真实跳板联调（P3-1）；Linux 实机 `strace`/`systemd-cgtop` 采样。
- AC-26 的 SIGHUP 进程级集成测试（当前为 Load/SetQuerier 层断言）。

## [0.2.2] - 2026-12-05

### Fixed（修复）

- **Release 产物下载增加 `api.github.com` octet-stream 回退**：`argus-cli update` 与 `install.sh` 先走 `browser_download_url`（github.com 下载 CDN），失败自动回退 API 资产端点——受限网络下 `github.com` 与 `api.github.com` 可达性常常不同（本机实测：CDN 持续超时期间 API 端点全程可用）；内网镜像经 `ARGUS_UPDATE_API_BASE` 同构回退。
- `install.sh` 修复目标目录不存在时被误判不可写的问题（先 `mkdir -p` 再检查可写）。

## [0.2.1] - 2026-12-05

### Fixed（修复）

- brew 安装识别补 **Caskroom** 路径：`homebrew_casks` 安装的真实布局为 `/opt/homebrew/Caskroom/...`，此前仅认 `/Cellar/` 会漏判 brew 托管，导致 `argus-cli update` 误走 tarball 替换路径破坏 brew 管理（exit 1 + `brew upgrade` 提示的托管拒绝现为可靠行为）。

## [0.2.0] - 2026-12-05

### Added（新增）

- **分发与升级链路**：三端二进制版本三元组编译期注入（`-ldflags -X`，`go install` 渠道回退 `debug.ReadBuildInfo()`）；GoReleaser v2 发布流水线（`.goreleaser.yaml`：CLI 四平台 `argus-cli_<ver>_<os>_<arch>.tar.gz` + 服务端合并包 `argus-server_<ver>_linux_<arch>.tar.gz`（含 systemd unit / RUNBOOK / mTLS 签发脚本）+ `checksums.txt`，tag 触发自动生成 Homebrew Cask 推送 `lifengGoogle/homebrew-tap`）；`argus-cli update [--check]` 自更新命令（安装方式感知：brew / go install 托管安装拒绝自替换并给出对应升级命令；tarball 安装走「GitHub Release 拉取 + sha256 强校验 + 原子替换，旧版保留 `.old` 回滚」，仅标准库实现零新增依赖；`ARGUS_DISABLE_SELF_UPDATE=1` 禁用、`ARGUS_UPDATE_API_BASE` 内网镜像同构）；`scripts/install.sh` 一键安装脚本（平台探测 → 取最新 Release → sha256 强校验 → 安装 `/usr/local/bin`，支持 `--prefix` / `ARGUS_VERSION`，brew 托管冲突检测）。

## [0.1.0] - 2026-12-04

首个可交付基线：设备日志服务器只读查询 + WorkBuddy CLI Connector（对应 `IMPLEMENTATION-PLAN.md` M0~M6 里程碑全部落地）。

### Added（新增）

- **M0 契约冻结**：三端共享 `internal/contract`（信封 v2 `schema_version="1"`、`errors.json` 9 exit / 35 code 且 `class↔exit` 1:1、工具 schema、参数通用校验器、executor 内部 API）；6 份 golden 信封与 9 类测试夹具（含 `trap.log` / `fatal.log` 回归锁）。
- **M1 CLI**：`argus-cli version / help / auth(login|status|refresh|logout) / tools / invoke / query`；`help` / `--help` / `-h` / `--version` 自描述帮助入口（固定结构 JSON、恒 exit 0）；`env → OS Keychain` 凭据层（零明文落盘、无 `credentials.json`）；mTLS 传输 + 12s 兜底超时 + 仅 `exit 6` 退避重试 ≤1 次且幂等键唯一；`tools --json` 契约缓存（10min）本地预校验；`stdout` 单行紧凑 JSON 确定性输出。
- **M2 executor 文本适配器**：5 段行契约解析（多时区归一化 +08:00、字段级 level 等值 vs `--min-level` 阈值）、字节/行预算前置拒绝（`QUERY_TOO_BROAD`）、游标续读（同毫秒翻页无重无漏）、`safepath` 查表防穿越（12 payload 全拒）、窗口外文件首末行探测零扫描、mTLS 服务端（CN 白名单）+ 有界 Worker Pool 满载立即 503。
- **M3 网关**：拦截管线顺序固化（AuthN → AuthZ粗同构 → L3 默认拦截 → 契约 → AuthZ细交集+时间窗 → 防护 → 转发 → 脱敏 → 审计）；Agent Token 常量时间哈希比对 + 委托用户 JWT（HS256 / RS256 + JWKS 10min 缓存）；令牌桶 + 双层并发信号量 + 三态熔断（504/503/429 不计入，ADR-10）；出口脱敏（5 类规则 + ReDoS 长度前置）；SHA-256 哈希链审计（双实例独立链、磁盘水位双阈值 fail-closed、`audit-verify` 离线校验、head hash 定时外发锚定）；SIGHUP 热重载（非法配置保留旧配置）；`/v1/healthz` `/v1/readyz` `/metrics`。
- **WorkBuddy Connector 发布包**：`connector/connector-meta.json`、`cli.json`（Headless 环境变量约定 + 幂等 no-op login）、`SKILL.md`（与 `errors.json` 35 码 1:1，`make contract-check` 强制）、`icon.svg`。
- **生产部署产物**：`deploy/argus-executor.service`（cgroups v2 硬隔离）、`deploy/argus-gateway.service`（双实例 + ExecReload）、`deploy/gen-mtls-certs.sh`（私有 CA + IP SAN + 客户端 CN）、`deploy/RUNBOOK.md`（部署/热变更/审计巡检/证书轮换/告警处置/回滚）。

### Verified（验收，详见 `ACCEPTANCE-REPORT.md`）

- AC-01 ~ AC-18 全部有自动化用例通过（真三端二进制 E2E + L5 安全回归 + L7 混沌 + `openssl` 真 mTLS 双向握手）。
- SLO 实测：网关全管线附加延迟 P50 ≈ 4~7ms / P99 ≈ 9~14ms（≤ 50ms）；文本扫描吞吐 ≈ 479 MB/s；预算前置拒绝 ≈ 21µs。
- 全量 `go test -race -count=1`（15 包）+ `make contract-check` + `make lint` 全绿。

### Known Limitations（已知边界，依赖 PRE-1~PRE-7 输入）

- `argus-cli auth refresh` 远程 OIDC 刷新端点待企业 IAM（PRE-4）接入，当前按契约返回 `exit 4 REFRESH_NOT_AVAILABLE`。
- 仅实现形态 A（文本日志文件）适配器；DB / 存量日志系统（形态 B/C）仅接口预留。
- L2/L3 写操作、审批流、多 Agent 委托链、MCP 协议、分布式限流为 v1.0 明确排除项。
- Linux 实机专项（`systemd-cgtop` 资源采样 / `strace` 复核 / 1GB `big.log` 压测）待目标机补测。
