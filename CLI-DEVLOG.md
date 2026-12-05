# Argus CLI（`argus-cli`）—— 从需求到实现的开发历程记录

- **对象**：`argus-cli`（一期旧名 `devicelog`）——Agent 侧受治理 CLI
- **时间跨度**：2026-12-03（需求分析）→ 2026-12-04（一期交付 + 验收 + 二期切片 + 更名）
- **文档性质**：开发历程复盘，供后续组件（gateway / executor / 新工具）开发参照

---

## 1. 全景流程图（实际走过的路径）

```text
 需求分析 v0.1 ──> 系统设计 v0.1 ──> 设计评审（10 P0 / 44 P1）──> 实施方案 v1.0（M0~M6，32 人日）
 12-03                                                    │
                                                          ▼
                              ┌── M0 契约冻结（CLI 是第一受益人：envelope/errors.json/参数校验器）
                              ├── M2 executor ──┐
                              ├── M3 网关 ──────┼── 三端并行（契约即接口）
                              └── M1 CLI ───────┘
                                                          │
                              GAP-01/02 独立复核修复（help 自描述入口）
                                                          │
                              M4/M5/M6：安全回归 + 真 mTLS + 混沌 + SLO + deploy 产物
                                                          │
                              验收报告（AC-01~18）→ 独立复验 → 自我验证（13 项核查）
                                                          │
                              二期：需求/设计拍板 → 编码切片 → 独立核查报告 → 修复闭环
                                                          │
                              项目更名 Argus（全量：module/二进制/工具 ID/文档）
```

## 2. 需求阶段（12-03）

| 步骤 | 产出 | 对 CLI 的直接约束 |
|---|---|---|
| 需求分析 v0.1 | 背景与目标 / 范围 / FR-1~FR-7 / NFR / MoSCoW | **FR-3**：非交互、结构化 JSON、退出码有语义（0/2/3/4…）；**FR-7**：CLI Connector（cli.json + SKILL.md）；**FR-1.2**：Agent 权限 = 委托用户 ∩ Agent 授权 |
| 系统设计 v0.1 | `DESIGN.md`：三组件拓扑 / 拦截管线 / 契约 | §4 定义 CLI 命令集、退出码表、响应信封 v1 |
| 设计评审 | `DESIGN-REVIEW.md`（10 P0 / 44 P1） | **P0-1**：新增 `invoke <tool> --arg k=v` 通用入口（新工具零改 CLI）；**P0-3**：凭据 = mTLS 证书 + 短 TTL Token，**禁止明文文件**；**P0-4**：错误码 class ↔ exit 1:1 |
| 实施方案 v1.0 | `IMPLEMENTATION-PLAN.md`（M0~M6 / AC 矩阵 / 编码规约） | **T1.1~T1.6**（5 人日）+ §4.3 规约：退出码单点、stdout 仅 render、消息禁 `--flag` 形式 |

## 3. 契约先行：CLI 的"地基"先于 CLI 本身（M0，12-04）

实施方案的核心策略是**契约先行**——CLI 不是从 main.go 开始写的，而是从三端共享的契约包开始：

```text
internal/contract/            ← CLI 与网关、executor 共用，禁止反向依赖
├── envelope.go    信封 v2（schema_version="1"，Data/Error 互斥，Items 永不为 null）
├── errors.json    错误码唯一事实源（9 exit / 36 code，class↔exit 1:1）
├── codes.go       36 个错误码常量
├── validate.go    params_schema 通用校验器（CLI 预校验与网关权威校验【同一实现】，避免双写）
├── execute.go     executor 内部 API
└── tool.go        工具契约 + ToolView（含 limits，支撑 ADR-12 预校验缓存）
```

**关键决策（ADR-4）**：`errors.json` 是唯一事实源，`init()` 时强校验 class↔exit 1:1，`make contract-check` 强制校验 36 码 ↔ golden ↔ SKILL.md 三方一致。CLI 的退出码不是 `os.Exit(1)` 拍脑袋，而是 `contract.ExitForClass(env.Error.Class)` 单点映射。

## 4. M1 实现：CLI 本体（12-04，与 M2/M3 三线并行）

| 任务 | 产出文件 | 要点 |
|---|---|---|
| T1.1 命令分发 + 退出码单点 | `internal/cli/root.go` | `Run(argv) int` 是唯一入口；`internal/**` 禁 `os.Exit(`（lint 强制）；退出码只经返回值由 `cmd/argus-cli/main.go` 单点退出 |
| T1.2 凭据层 | `internal/cli/credential/` | 解析优先级 **env（Headless）→ OS Keychain**（macOS `security` / Linux `secret-tool`，零 CGo）；`config.json` 0600 且权限过宽拒读；**无 `credentials.json`，无 Keychain 直接报错不降级**（ADR-3，AC-13） |
| T1.3 传输层 | `internal/cli/transport/` | mTLS + 12s 兜底超时（略大于网关 10s，优先拿服务端结构化超时）；**仅 exit 6 按 `retry_after_ms` 退避重试 ≤1 次**；`Idempotency-Key` 在重试循环外生成一次（FR-5.4） |
| T1.5 渲染层 | `internal/cli/render/` | **stdout 唯一写入口**；非 pretty 恒单行紧凑 JSON（AC-15）；lint 禁止 cli 包其他文件 `fmt.Print` |
| T1.4 invoke/query + 预校验 | `internal/cli/cmd_invoke.go` `cmd_query.go` `cache.go` | `invoke` 通用入口（ADR-1）+ `query` 语法糖（`--since/--min-level/--cursor`）；`tools --json` 缓存 TTL 10min（ADR-12），本地预校验失败**零网络请求**直返 exit 2 |
| T1.6 auth 命令组 | `internal/cli/cmd_auth.go` | `login/status/refresh/logout`；`auth status` 永不输出明文 token；headless 下 `login` 幂等 no-op |
| Connector 包 | `connector/` | `connector-meta.json` / `cli.json` / `SKILL.md`（与 errors.json 36 码 1:1，contract-check 强制）/ `icon.svg` |

**退出码终表**（ADR-4，`argus-cli` 实际行为）：

| exit | class | Agent 动作 |
|---:|---|---|
| 0 | ok | 读 `meta.truncated_side` 决定续查 |
| 1 | local_error | 修环境，不重试 |
| 2 | invalid_argument | 按 `error.errors[]` 修正参数 |
| 3 | timeout | **禁原样重试**，缩范围 |
| 4 | reauth_required | `auth refresh` 后可重试 1 次 |
| 5 | forbidden | 停止，告知用户 |
| 6 | retryable | CLI 已内置退避重试 1 次，仍失败即停 |
| 7 | not_found | 核对 `tools --json` |
| 8 | needs_approval | 走审批（二期预留） |

## 5. 验收与迭代闭环（12-04）

1. **真三端 E2E**（`internal/e2e/`）：真 `argus-cli` 二进制 × 真网关 × 真 TLS executor，覆盖 AC-01/03/04/05/13/14/15/16/17；
2. **独立复核**发现 **GAP-02**（CLI 无 `help/--help/-h/--version`）→ 当日修复：`runHelp` 固定 JSON + 五入口断言（exit 0、单行 JSON、stderr 空，不破坏 AC-15）；
3. **自我验证**（13 项核查）+ **验收报告**（`ACCEPTANCE-REPORT.md`，一期 74 用例）；
4. **使用教程**输出（含 Headless JWT 签发、护栏体验用例）。

## 6. 二期演进（同期）

- **ADR-12 落地**：`tools --json` 返回 `limits` → CLI 本地预校验可拦截 `limit`/时间跨度，护栏变更（网关 SIGHUP）经缓存刷新后本地立即生效（AC-17）；
- **`auth refresh`**：按契约返回 `exit 4 REFRESH_NOT_AVAILABLE`（待 PRE-4 IAM 实机）；
- **二期 ssh 接入**对 CLI **零改动**（`invoke` 通用入口 + `SOURCE_UNREACHABLE` 新码由 SKILL/契约同步）；
- **项目更名 Argus**：module `agent-cli-access`→`argus`，二进制 `devicelog`→`argus-cli`，工具 ID `devicelog.query`→`argus.query`，Keychain 服务名同步（需重新 login）。

## 7. CLI 安全与质量红线（全程由 lint/contract-check/测试强制）

| 红线 | 强制手段 |
|---|---|
| 退出码只在 `cmd/main` 单点 `os.Exit` | `make lint` grep |
| stdout 只经 `render` 包，恒单行 JSON | `make lint` grep + AC-15 测试 |
| 错误必须 `contract.NewError`，class↔exit 1:1 | `contract-check` |
| 面向 Agent 的消息禁止 `--flag` 形式 | contract 测试 |
| 凭据零明文落盘（无 `credentials.json`） | `TestSaveConfig_NoTokenOnDisk`（扫描配置目录） |
| 传输层仅 exit 6 重试 ≤1 次、超时/4xx 零重试 | `TestInvoke_NoRetryOnTimeoutOrForbidden`、`TestInvoke_RetryOnlyExit6AndMaxOnce` |

## 8. 踩坑记录（真实发生并修复）

| # | 坑 | 修复 |
|---|---|---|
| 1 | Go RE2 无 lookbehind，脱敏正则编译失败 | 改边界捕获组写法（`(?<!\d)` → `(^|[^0-9])`） |
| 2 | `splitCSV` 对 `--device` 做 `TrimSpace`，把 `" dev-east-01"` 洗白放行 | 移除 trim，交契约层直接 exit 2（AC-08） |
| 3 | `--version` 帮助测试断言过宽（版本探针无 `ok` 字段） | 按输出结构分分支断言 |
| 4 | `make lint` grep 误伤注释与方向检查测试自身 | 收窄为 `os\.Exit(`、排除 `_test.go` |
| 5 | zsh 不做单词拆分，`for f in $FILES` 整串传给 sed，改名脚本空跑 | 改 `xargs` 管道 |
| 6 | Go 未安装且 ghcr.io 直连失败 | brew 走清华镜像安装 Go 1.27.4 |

## 9. 方法论沉淀（可复制到下一个组件）

1. **契约先行，三端并行**：CLI/gateway/executor 各自按冻结契约开发，联调前互不阻塞；
2. **唯一事实源 + 自动校验**：errors.json / tools.yaml 改一处，`make contract-check` 保证四处一致；
3. **验收即用例**：每条 AC 在 IMPLEMENTATION-PLAN 里就绑定「执行命令 + 判定标准」，验收报告只是跑出来的结果；
4. **独立复核机制**：自我报告之外，引入"不看声明看代码"的独立核查（如 `PHASE2-STATUS.md` 模式），一期 GAP、二期 P1×5 均由此发现；
5. **红线进 lint**：架构规约不靠 code review 自觉，进 Makefile 机器检查；
6. **放宽要回写设计**：实现与设计的偏差（如 AC-24「零字节」→「零全量读」）必须回写设计文档，保持文档与代码同源。
