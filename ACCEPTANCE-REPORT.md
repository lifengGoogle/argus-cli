# 设备日志只读查询 CLI —— 验证与验收测试报告

- **验证时间**：2026-12-04 09:06 CST（独立复验：2026-12-04 16:00 CST，补充发现见第 7 节；GAP 修复复验：2026-12-04 16:05 CST，见第 7 节状态列）
- **验证版本**：`v0.1.0`（契约 `contract_version=1`，信封 `schema_version="1"`）
- **验证环境**：macOS arm64（Apple M5），Go `1.27.4`，`openssl` 真实签发 mTLS
- **上游口径**：`IMPLEMENTATION-PLAN.md` v1.0（AC-01 ~ AC-18 + §5.1~5.4 + §6.3 SLO）

---

## 1. 验证总览

| 检查维度 | 执行命令 | 实测结果 | 状态 |
|---|---|---|---|
| **三端二进制构建** | `make build` | `bin/argus-cli`、`bin/argus-gateway`、`bin/argus-executor` 全部构建通过 | ✅ 通过 |
| **契约一致性（L2）** | `make contract-check` | `errors.json`（9 exit / 35 code）、6 个 golden 信封、`SKILL.md` 35 码 1:1 校验、依赖方向全过 | ✅ 通过 |
| **架构与代码规约** | `make lint` | `go vet`、禁 `contract→internal`、禁 `internal/**` 调 `os.Exit(`、禁 `executor` 引 `regexp`、禁 `cli` 非 `render` 包 `fmt.Print` 全过 | ✅ 通过 |
| **全量自动化测试** | `go test -v -count=1 -cover ./...` | **16 个测试包、75 项测试用例（含子用例），75 通过 / 0 失败**（含 GAP-02 修复新增的 `TestHelpAndVersion_SelfDescribeEntries`） | ✅ 通过 |
| **并发竞态检测** | `go test -race -count=1 ./...` | 16 个测试包零数据竞争（data race） | ✅ 通过 |
| **网关附加延迟 SLO** | `TestSLO_GatewayOverheadP99Under50ms` | 含同步 fsync 审计 + 脱敏：P50 = **3.96~7.79ms**，P99 = **8.64~15.89ms**（三次实测，目标 ≤ 50ms） | ✅ 达标 |
| **文本扫描性能** | `go test -bench=. -benchmem ./internal/executor/adapter/textlog/...` | 顺序扫描吞吐 **479.08 MB/s**；字节预算前置拒绝 **0.021ms**（21µs） | ✅ 达标 |
| **Linux 实机专项** | `systemd-cgtop` / `strace` / 1GB `big.log` | 本机为 macOS，相关内核态/实机压测项待目标 Linux 机补测（见第 6 节） | ⏳ 待实机补测 |

---

## 2. 验收矩阵（AC-01 ~ AC-18 逐条判定）

| 编号 | 验收项 | 对应自动化用例 / 位置 | 实测结果 | 结论 |
|---|---|---|---|---|
| **AC-01** | 新增工具零改 CLI | `internal/e2e/e2e_test.go` `TestE2E_CoreAcceptance`（第 4 段） | 仅修改 `tools.yaml` + `policies.yaml` 加入 `argus.health` 并调用 `Reload()`，真 `argus-cli invoke argus.health` 直接返回 `exit 0` | ✅ 通过 |
| **AC-02** | 契约一致性 | `internal/contract/contract_test.go` `TestErrorsJSON` / `TestGoldenFiles` / `TestSkillMD_ErrorCodesMatchErrorsJSON` | 35 个错误码、`class↔exit` 1:1、6 份 golden 信封与 `connector/SKILL.md` 完全一致 | ✅ 通过 |
| **AC-03** | 401 与 403 分离 | `internal/e2e/e2e_test.go` `TestE2E_CoreAcceptance`（第 3 段）；`internal/gateway/pipeline/pipeline_test.go` `TestAuthN_Failures` / `TestAuthZ_DeviceIntersection` | 过期 JWT → `401 / exit 4 / TOKEN_EXPIRED`；未授权设备 `dev-core-01` → `403 / exit 5 / DEVICE_NOT_AUTHORIZED` 且 `errors[]` 含 `device` 字段（注：`auth refresh` 远程 OIDC 刷新待 PRE-4 实机接入，当前按契约返回 `exit 4 REFRESH_NOT_AVAILABLE`） | ✅ 通过（refresh 端点待 PRE-4） |
| **AC-04** | 截断方向与续查 | `internal/executor/adapter/textlog/textlog_test.go` `TestSameMS_CursorPagination` / `TestDescOrder_TruncatedHead`；`internal/e2e/e2e_test.go` `TestE2E_CursorPaginationAndZeroRetryTimeout` | `asc` 截断标 `truncated_side=tail` 并返回 `next_cursor`，`desc` 标 `truncated_side=head`；真 CLI 连续 `--cursor` 翻页合并去重无重无漏 | ✅ 通过 |
| **AC-05** | 同毫秒翻页 | `TestSameMS_CursorPagination` + `TestE2E_CursorPaginationAndZeroRetryTimeout` | `same_ms.log`（同毫秒 50 条）`--limit 20` 翻 3 页，合并恰好 50 条、`line_no` 全局唯一无重复无遗漏 | ✅ 通过 |
| **AC-06** | 工具存在性不泄露 | `internal/gateway/pipeline/pipeline_test.go` `TestUniformDeny_UnregisteredVsUnauthorized` | 未注册工具 `argus-cli.nonexistent` 与已注册无权工具 `argus-cli.secret` 返回完全一致的 HTTP `404` / `TOOL_NOT_FOUND` / `message`，实测耗时差 `< 5ms` | ✅ 通过 |
| **AC-07** | 解析与级别语义 | `internal/executor/adapter/textlog/textlog_test.go` `TestTrapLog_LevelAndKeywordScope` | `trap.log`：`--level ERROR` 仅命中 2 条字段级 `ERROR`（不含 `FATAL`，不含正文含 `"ERROR"` 的 `INFO`）；`--min-level ERROR` 正确命中 `FATAL`；`keyword` 默认作用域 `message` 不误匹配设备名 | ✅ 通过 |
| **AC-08** | 路径穿越防护 | `internal/executor/safepath/safepath_test.go` `TestResolve_TraversalPayloads`；`internal/e2e/security_chaos_test.go` `TestSecurity_AllPayloads` | 12 个穿越 payload（含 `..`、`../../etc/passwd`、`%2e%2e`、大写、点号、首尾空格）经真 CLI → 网关 → executor 全拒；配置篡改越界同样被拦（Linux `strace` 复核待实机补测） | ✅ 通过（`strace` 待实机） |
| **AC-09** | 多实例审计链 | `internal/gateway/audit/audit_test.go` `TestMultiInstanceChain_VerifyDetectDeleteAndTamper`；`TestChaos_ConcurrencyBreakerIsolationAndFailover` | 双实例 `gw-1`/`gw-2` 各写 100 条独立链，联合 `audit.Verify` 通过；删除中间 1 行检出序号断裂；篡改 1 字节检出哈希失效 | ✅ 通过 |
| **AC-10** | 并发容量与熔断隔离 | `internal/e2e/security_chaos_test.go` `TestChaos_ConcurrencyBreakerIsolationAndFailover`（第 1 段） | 8 并发打 2 网关（代理 4 worker），超并发返回 503 限流码，**零 500**，压测全程熔断保持 `Closed`、`/readyz` 保持 200 | ✅ 通过 |
| **AC-11** | 超长行 | `internal/executor/adapter/textlog/textlog_test.go` `TestLongLine` | `longline.log`（含 2MB 单行）：`exit 0`，`parse_errors=1`，前后正常行完整返回 | ✅ 通过 |
| **AC-12** | 空结果与格式错配区分 | `internal/executor/adapter/textlog/textlog_test.go` `TestMalformedAndNoMatch` | `no_match.log` → `ok=true`、`items=[]`、`parse_errors=0`；`malformed.log`（33% 坏行 > 10%）→ `exit 7 / LOG_FORMAT_UNSUPPORTED` | ✅ 通过 |
| **AC-13** | 凭据零扩散 | `internal/cli/credential/credential_test.go` `TestSaveConfig_NoTokenOnDisk` / `TestSaveTokens_NoPlaintextFallback`；`TestE2E_CoreAcceptance`（第 7 段） | `auth status` 与磁盘配置目录均不含明文 `agent_token` / `user_token` / 后端凭据；无 `credentials.json`；配置权限放宽至 `0644` 拒绝读取 | ✅ 通过 |
| **AC-14** | 超时零重试 | `internal/cli/transport/transport_test.go` `TestInvoke_NoRetryOnTimeoutOrForbidden` / `TestInvoke_ClientTimeoutMapsToExit3`；`TestE2E_CursorPaginationAndZeroRetryTimeout` | 注入超预算延迟 → CLI 返回 `exit 3`，executor 侧实测仅收到 **1 次请求**（0 次重试） | ✅ 通过 |
| **AC-15** | 输出确定性 | `internal/cli/cli_test.go` `TestUnknownFlag_Exit2ValidJSONNoStderr`；`TestE2E_CoreAcceptance`（第 8 段） | 连续成功与失败调用，`stdout` 恒为单行合法 JSON，`stderr` 为空 | ✅ 通过 |
| **AC-16** | 字节预算前置拒绝 | `internal/executor/adapter/textlog/textlog_test.go` `TestByteBudget_PreReject`；`BenchmarkByteBudgetPreReject`；`TestE2E_CoreAcceptance`（第 6 段） | 超预算请求在扫描前直接返回 `exit 2 / QUERY_TOO_BROAD`（不出现超时 `exit 3`），基准实测耗时 `21µs`（1GB `big.log` 实机验证待补测） | ✅ 通过（1GB 待实机） |
| **AC-17** | 护栏单一事实源 | `internal/cli/cli_test.go` `TestLocalPreValidation_ZeroNetworkCall`；`TestE2E_CoreAcceptance`（第 5 段） | `tools.yaml` 缩小 `max_limit=500` 并热重载后，不重启 CLI 传 `--limit 800` 被网关拒绝 `exit 2`；CLI 刷新缓存后本地零网络请求即拒 `exit 2` | ✅ 通过 |
| **AC-18** | 单实例故障 | `internal/e2e/security_chaos_test.go` `TestChaos_ConcurrencyBreakerIsolationAndFailover`（第 2 段） | 关闭 `gw-01` 后流量切至 `gw-02`，连续请求全部 `200`、零 5xx；下游崩溃触发熔断后 `/readyz` 准确返回 `503` | ✅ 通过 |

---

## 3. 全量自动化测试用例清单（74/74 通过）

### L1 单元测试与 L2 契约测试

| 包路径 | 语句覆盖率 | 耗时 | 已通过用例列表 |
|---|---:|---:|---|
| `internal/contract` | 71.3% | 0.33s | `TestErrorsJSON`、`TestGoldenFiles`（6 个 golden 子用例：`success`/`invalid_argument`/`timeout`/`forbidden`/`retryable`/`not_found`）、`TestNewErrorMapping`、`TestDirection`、`TestSkillMD_ErrorCodesMatchErrorsJSON`、`TestValidateParams_OK`、`TestValidateParams_Rejections`（7 子用例：`missing-device`/`unknown-param`/`bad-pattern`/`limit-over`/`bad-enum`/`bad-time`/`too-many-devices`）、`ExampleEnvelope_marshal` |
| `internal/cli` | 49.9% | 0.35s | `TestHelpAndVersion_SelfDescribeEntries`（GAP-02：`help`/`--help`/`-h`/`--version`/`query --help` 五入口 exit 0 单行 JSON）、`TestUnknownFlag_Exit2ValidJSONNoStderr`、`TestHeadlessAuthLogin_IdempotentNoop`、`TestDryRun_SinceSugar`、`TestLocalPreValidation_ZeroNetworkCall` |
| `internal/cli/credential` | 33.0% | 0.36s | `TestResolve_EnvPrecedence`、`TestSaveConfig_NoTokenOnDisk`、`TestSaveTokens_NoPlaintextFallback` |
| `internal/cli/transport` | 44.7% | 0.66s | `TestInvoke_RetryOnlyExit6AndMaxOnce`、`TestInvoke_NoRetryOnTimeoutOrForbidden`（3 子用例：`timeout`/`forbidden`/`invalid`）、`TestInvoke_ClientTimeoutMapsToExit3` |
| `internal/executor/safepath` | 85.2% | 0.32s | `TestResolve_TraversalPayloads`、`TestResolve_ValidDevice`、`TestValidDeviceName` |
| `internal/executor/adapter/textlog` | 77.3% | 0.34s | `TestTrapLog_LevelAndKeywordScope`、`TestSameMS_CursorPagination`、`TestLongLine`、`TestMalformedAndNoMatch`、`TestTimezoneNorm`、`TestByteBudget_PreReject`、`TestProbe_SkipsOutOfWindowFiles`、`TestDescOrder_TruncatedHead`、`TestCancel_Propagates` |
| `internal/executor/server` | 52.2% | 0.35s | `TestExecute_SuccessAndErrors`、`TestWorkerPool_OverloadedReturns503`、`TestWorkerPool_ReleasesSlots` |
| `internal/gateway/registry` | 75.3% | 0.65s | `TestLoadTools_Valid`、`TestLoadTools_MissingRiskIsL3`、`TestLoadTools_InvalidFails`（4 子用例：`bad-endpoint`/`bad-limit`/`bad-pattern`/`bad-ratio`）、`TestLoadTools_RepoConfigs`、`TestLoadGatewayConfig_ValidAndInvalid` |
| `internal/gateway/policy` | 76.5% | 0.68s | `TestLoad_Valid`、`TestLoad_Invalid`（6 子用例：`allow-default`/`unknown-group`/`bad-device`/`bad-weekday`/`bad-time`/`bad-tz`）、`TestLoad_RepoConfig` |
| `internal/gateway/redact` | 86.1% | 0.54s | `TestLoadProfile_RepoConfig`（5 类敏感字段脱敏）、`TestLoadProfile_InvalidRegex`、`TestLoadProfile_MissingProfile`、`TestRedact_LongInputSkipped` |
| `internal/gateway/authn` | 67.1% | 0.39s | `TestRS256_AndJWKSCache`、`TestAgentStore_SuspendedAndInvalid` |
| `internal/gateway/authz` | 75.0% | 0.33s | `TestIntersection`、`TestUserDevices_GroupAndSnapshot`、`TestInWindow` |
| `internal/gateway/guardrail` | 85.3% | 1.01s | `TestBreaker_AllEightTransitions`（熔断 8 条状态转移）、`TestBucket_RateLimited`、`TestSemaphore` |
| `internal/gateway/audit` | 55.0% | 1.43s | `TestMultiInstanceChain_VerifyDetectDeleteAndTamper`、`TestWatermark_FailClosed` |
| `internal/gateway/pipeline` | 64.6% | 1.28s | `TestSLO_GatewayOverheadP99Under50ms`、`TestE2E_SuccessAndRedaction`、`TestOrder_AuthZBeforeContract`、`TestUniformDeny_UnregisteredVsUnauthorized`、`TestAuthN_Failures`、`TestAuthZ_DeviceIntersection`、`TestContractValidation_Path`、`TestRateLimit`、`TestCircuitBreaker_NotCountingNeutral`、`TestExecutorErrorMappingTable`、`TestHotReload_InvalidKeepsOld`、`TestReadyz_AllCircuitsOpenReturns503`、`TestFailClosed_AuditUnavailable`、`TestConcurrency_GlobalSemaphore` |

### L4 端到端 / L5 安全 / L7 混沌测试（`internal/e2e`，4.12s）

| 用例名 | 覆盖内容 | 结果 |
|---|---|---|
| `TestE2E_CoreAcceptance` | 真 `bin/argus-cli` × 真 `argus-gateway` × 真 TLS `argus-executor`：`tools` 发现、日志查询与脱敏、AC-03、AC-01 热加载新工具、AC-17 护栏变更、AC-16 字节预算拒、AC-13 凭据零扩散、AC-15 单行确定性输出、端到端 `audit.Verify` | ✅ PASS (1.06s) |
| `TestE2E_CursorPaginationAndZeroRetryTimeout` | AC-05 同毫秒 50 条真 CLI 翻页合并无重无漏 + AC-14 注入延迟触发 `exit 3` 且下游仅 1 次请求 | ✅ PASS (1.45s) |
| `TestSecurity_AllPayloads` | 12 路径穿越 payload + 6 类 SQL/JNDI/命令/正则炸弹注入 + NUL 字节拒绝 + 100KB 脱敏 ReDoS (<50ms) + 4 类超权参数 | ✅ PASS (0.61s) |
| `TestMTLS_RealHandshakeAndRejectWrongCN` | 调用 `deploy/gen-mtls-certs.sh` 实签证书：合法 `CN=argus-gateway` 放行 `200`；无客户端证书 TLS 拒绝；伪造 `CN=rogue-agent` 白名单拒绝 | ✅ PASS (0.33s) |
| `TestChaos_ConcurrencyBreakerIsolationAndFailover` | AC-10（8 并发打 2 网关零 500、熔断保持 Closed）+ AC-18（单实例宕机切换存活实例）+ AC-09（双实例审计链联合校验）+ executor 崩溃熔断开启且 `/readyz` 返回 503 | ✅ PASS (0.31s) |

---

## 4. 性能与 SLO 实测数据（L6）

| 指标 | SLO 目标 | 实测数据 | 测量方式 | 判定 |
|---|---|---|---|---|
| 网关全管线附加延迟 P99（含同步 fsync 审计 + 脱敏） | ≤ 50ms | 三次实测：**8.64ms / 13.98ms / 15.89ms**（含 cover 埋点偏高）；P50 = 3.96~7.79ms | `TestSLO_GatewayOverheadP99Under50ms`（100 次零耗时下游调用） | ✅ 达标 |
| 文本日志流式扫描吞吐 | —（支撑 10s 内完成） | **479.08 MB/s**（10 万行 ~10MB 耗时 21.5ms） | `BenchmarkTextlogScan` | ✅ 达标 |
| 超字节预算前置拒绝延迟（AC-16） | 毫秒级，不扫全盘 | **0.021ms**（21.2µs，仅探首末行） | `BenchmarkByteBudgetPreReject` | ✅ 达标 |
| 脱敏 ReDoS 极端输入（100KB 连续数字 / Bearer 串） | < 50ms | **< 1ms**（超 `max_input_len=64KB` 前置短路） | `TestSecurity_AllPayloads` | ✅ 达标 |
| 日志服务器额外 CPU / 负载 | CPU ≤ 15% / 负载 ≤ 20% | 未在 Linux 实机采集（`deploy/argus-executor.service` 已配置 `CPUQuota=15%`、`MemoryMax=256M`、`IOSchedulingClass=idle`） | 需目标 Linux 机 `systemd-cgtop` 采样 | ⏳ 待实机 |

---

## 5. 验证过程中实际发现并修复的缺陷

所有缺陷均由自动化测试直接捕获并已在当前版本闭环修复：

1. **Go RE2 不支持 lookbehind**：`configs/redaction.yaml` 原手机号/身份证号正则使用 `(?<!\d)` 编译失败 → 改为 RE2 兼容的边界捕获组，5 类敏感字段全部命中。
2. **游标续读行号重计**：`textlog/scanner.go` 翻页 seek 后 `lineNo` 从 0 重计导致翻页行号重复 → 游标携带 `cur.L` 作为起始行号修复（AC-05）。
3. **单设备多文件 ring 覆盖 & desc 顺序未反转**：`scanner.go` 改为跨文件全局 ring（≤ `limit+1`）并补 `descRecs`。
4. **熔断成功分支 nil 解引用**：`pipeline/forward.go` `breakerAction` 在 `ee == nil` 时 panic → 补 `ee == nil` 返回 `-1`（`ReportSuccess`）。
5. **策略时钟与耗时墙钟混用**：`pipeline.go` `reqState.start` 拆分为单调墙钟 `time.Now()` 与策略时间窗时钟 `s.now()`。
6. **设备名首尾空格被静默洗白**：`cli/cmd_query.go` `splitCSV` 原先调用 `strings.TrimSpace` 放行了 `" dev-east-01"` → 移除 trim，由契约校验直接 `exit 2` 拒绝（AC-08）。
7. **证书脚本未绑定变量**：`deploy/gen-mtls-certs.sh` `$OUT_DIR（` 在 `set -u` 下报错 → 改为 `${OUT_DIR}`。

---

## 6. 上线前待目标环境补测清单（非代码缺陷，依赖 PRE-1~PRE-7 输入）

1. **Linux 内核与 cgroups v2 压测**：在目标日志服务器部署 `deploy/argus-executor.service`，执行 `scripts/gen_big_log.sh` 生成 1GB `big.log` 并通过 `systemd-cgtop` 验证 CPU ≤ 15%、总负载 ≤ 20%，同步做 `strace -f -e trace=openat` 确认零 `base_dir` 外文件读取（AC-08 / AC-16）。
2. **企业 IAM / CMDB 对接**：替换 `configs/gateway.yaml` 的开发态 `shared_secret` 为生产 `jwks_url` / `public_key_file`，并按真实 OIDC 端点补齐 `argus-cli auth refresh`。
3. **30 天灰度可用性观察**：按 `IMPLEMENTATION-PLAN.md` §7.1 执行内测（3 天）→ 小范围（5 天）→ 全量。

---

## 7. 独立复验补充发现（2026-12-04 16:00 CST）

> 本节为独立复验补充记录。复验未采信本报告既有结论，而是重跑 `make build`、`make lint`、`go test -race -count=1 ./...`、`make contract-check` 及 `TestSLO_GatewayOverheadP99Under50ms`，确认第 1~5 节数据无虚标：**74 PASS / 0 FAIL / 0 SKIP**、16 个测试包零数据竞争、契约 9 exit / 35 code / 6 份 golden 一致、网关附加延迟 P50 = 3.96ms、P99 = 9.37ms（SLO ≤ 50ms）。
>
> 以下两项为复验中新增发现的**交付与易用性缺口**，均**不在 AC-01 ~ AC-18 验收范围内**，不影响第 2 节的判定结果，但建议在正式交付前闭环。

| 编号 | 缺口 | 现状实测 | 影响 | 建议处理 | 状态 |
|---|---|---|---|---|---|
| **GAP-01** | 缺少 `README.md` / `CHANGELOG.md` | 仓库根目录仅有 `ACCEPTANCE-REPORT.md`、`DESIGN.md`、`DESIGN-REVIEW.md`、`IMPLEMENTATION-PLAN.md`；`deploy/RUNBOOK.md` 只覆盖部署运维，无项目入口说明与版本变更记录 | 新接手者缺少统一入口，版本演进不可追溯 | 补 `README.md`（架构图 + 快速开始 + `make` 目标说明 + 目录职责）与 `CHANGELOG.md`（`v0.1.0` 基线） | ✅ **已闭环（2026-12-04 16:04 CST）**：新增根目录 [README.md](README.md)（架构总览 / 快速开始 / make 目标 / 目录职责 / 安全不变量）与 [CHANGELOG.md](CHANGELOG.md)（v0.1.0 基线：M0~M6 交付、验收结论、已知边界） |
| **GAP-02** | CLI 缺少自描述帮助入口 | `./bin/argus-cli --help`、`-h`、`help`、`--version` 四种写法均返回 `exit 2 / PARAM_INVALID / "未知子命令：xxx"`；`stdout` 为单行合法 JSON、`stderr` 为空（符合 AC-15，但无帮助能力）。正确用法为 `argus-cli version`（实测 `exit 0`，返回 `{"version":"0.1.0","contract_version":1,...}`） | 不影响任何 AC 判定，但用户无法从命令行自发现子命令与参数，只能查文档；`--version` 与业界惯例不一致易误用 | 在 `internal/cli/root.go` 增加 `help` / `--help` / `-h` 分支（输出帮助文本或固定 JSON，`exit 0`），并让 `--version` 与 `version` 等价；新增后需在 `contract-check` 中补 golden 用例，避免破坏 AC-15 输出确定性 | ✅ **已闭环（2026-12-04 16:05 CST）**：`internal/cli/root.go` 新增 `runHelp`（固定结构 JSON：`schema_version` / `commands` 六条用法 / `global_flags` / `exit_codes_summary`）与全局 `--help` / `-h` / `--version` 识别（`--version` 与 `version` 等价；子命令前全局 flag 优先）；新增 `TestHelpAndVersion_SelfDescribeEntries` 断言 5 种入口 exit 0、单行合法 JSON、stderr 为空（AC-15 不破坏）；裸调用/未知子命令错误提示引导至 `help`；`make contract-check` / `make lint` 复验通过，真二进制 `argus-cli help` 与 `argus-cli --version` 冒烟实测正常 |

**复验结论**：代码完成度与 AC-01 ~ AC-18 自动化验收结论维持第 2 节判定（全部通过）。GAP-01 / GAP-02 已于 2026-12-04 16:05 CST 闭环修复并复验（全量测试更新为 **75 通过 / 0 失败**，`internal/cli` 覆盖率 47.1% → 49.9%，SLO 三次实测 P99 均 ≤ 50ms）。整体验收仍为「有条件通过」，剩余关闭条件仅第 6 节 3 项环境补测（依赖 PRE-1~PRE-7 目标环境输入）。
