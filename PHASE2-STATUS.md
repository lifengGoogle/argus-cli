# 二期完成度核查与验收验证报告

- **核查对象**：`PHASE2-DESIGN.md` v0.2-draft.2（10 个 S 项 / 11 个 AC）
- **核查时间**：2026-12-04 22:35（GMT+8）
- **核查方式**：不看声明看代码——逐文件读实现 + 实跑构建/测试/契约检查 + 用例断言抽查
- **一句话结论**：**核心链路已实现且测试全绿，但治理面（可观测、跳板快速失败、文档与加固）未完成，不建议判为「完成」**。

| 维度 | 结果 |
|---|---|
| 自动化测试 | ✅ `go test -race -count=1 ./...` 18 个测试包全 ok，无 race |
| 构建 | ✅ 三端二进制构建通过 |
| 架构红线 | ✅ `make lint` 全过（含新增「依赖白名单」检查） |
| 契约一致性 | ✅ `make contract-check` 通过，36 码（35 + `SOURCE_UNREACHABLE`），SKILL.md 已同步 |
| **S 项完成度** | **✅ 6 / ⚠ 3 / ❌ 1**（约 75%） |
| **AC 完成度** | **✅ 5 / ⚠ 4 / ❌ 2**（11 项中 5 项完全通过，约 55%） |
| 判定 | **有条件通过（不建议进灰度）**——P1 缺陷 5 项未闭环 |

---

## 1. 实测结果（可复现命令）

```bash
make build          # ✅ bin/argus-cli、bin/argus-gateway、bin/argus-executor
make lint           # ✅ go vet + 依赖白名单 + 4 条架构红线
make contract-check # ✅ 36 码 ↔ golden ↔ SKILL.md 一致
go test -race -count=1 ./...
# ✅ internal/cli · contract · e2e · executor · textlog · safepath · server
#    · source/ssh · gateway/{audit,authn,authz,guardrail,pipeline,policy,redact,registry}
#    共 18 个测试包 ok，0 FAIL
```

代码规模（二期新增/改动）：

| 文件 | 行数 | 说明 |
|---|---|---|
| `internal/executor/source/source.go` | 113 | Source 接口 + Registry + 哨兵错误 |
| `internal/executor/source/local/local.go` | 67 | 一期 `os.*` 迁入实现 |
| `internal/executor/source/ssh/ssh.go` | 466 | ssh 接入 + 跳板链 + 连接池 |
| `internal/executor/source/ssh/fake_test.go` | 312 | 进程内 fake sshd（模拟 4 条命令 + direct-tcpip） |
| `internal/executor/source/ssh/ssh_test.go` | 265 | 6 个 ssh 用例 |
| `internal/executor/executor.go` | 389 | 配置结构化 + 全量校验 + BuildRegistry |
| `internal/executor/executor_test.go` | 168 | 4 个配置/热重载用例 |

---

## 2. S 项逐项判定

| 编号 | 设计内容 | 判定 | 证据 |
|---|---|---|---|
| **S-1** | devices 结构化 + 兼容字符串简写 | ⚠ 部分 | `executor.go:38` `DeviceProfile`；`executor.go:73` `UnmarshalYAML` 标量→local；`executor_test.go:32` 兼容用例通过。**但 `configs/executor.yaml` 无任何 ssh/via 样例**，运维无从照抄 |
| **S-2** | 抽 `Source` 接口，语义解耦 | ✅ | `source.go:45`；`textlog/scanner.go:43` 已改为 `Reg *source.Registry`，`os.Stat/Open/ReadDir` 全部移出 |
| **S-3** | local 接入 | ✅ | `local/local.go` 67 行；`safepath.Resolve` 在 `BuildRegistry` 期完成（`executor.go:364`） |
| **S-4** | ssh 接入（4 命令/指纹/池/取消） | ✅ | `ssh.go:417/447/450` 三条模板 + `tail` 复用；`ssh.go:136` 指纹固定；`ssh.go:244` 池；`ssh.go:373` 取消 |
| **S-5** | 跳板（1 层，进程内 ProxyJump） | ✅ | `ssh.go:196-218` 逐段独立 `ClientConfig` + `direct-tcpip`；`executor.go:227` 禁止跳板与目标共用私钥；`bastion-api` 占位 fail-fast（`executor.go:240`） |
| **S-6** | 按跳板聚合配额 + 快速失败 | ⚠ 半成品 | 配额有（`ssh.go:64` `gViaSem`），**但获取方式是阻塞等 ctx，不是「满载立即拒绝」**；**跳板级快速失败（熔断）完全未实现**（全仓 grep `breaker` 为空） |
| **S-7** | SIGHUP 热重载 | ✅ | `main.go:67-85` + `server.go:38` `SetQuerier`（RWMutex 原子换新） |
| **S-8** | +1 错误码 | ✅ | `errors.json:48`、`codes.go:46`、36 码契约检查通过、`connector/SKILL.md` 已同步 |
| **S-9** | 审计/指标加 access/via 维度 | ❌ 未实现 | `internal/executor` 内**无任何 metrics**、无 `endpoint_hash`/`via_hash` 结构化日志（设计 §8.1/§8.2 全未落地） |
| **S-10** | AC-19 ~ AC-29 | ⚠ | 见 §3 |

---

## 3. AC 逐项判定（含断言抽查）

| 编号 | 用例 | 断言实际情况 | 判定 |
|---|---|---|---|
| **AC-19** 配置向后兼容 | `TestLoad_StringDeviceCompat` + e2e | 字符串简写解析为 local；e2e 三端全绿 | ✅ |
| **AC-20** 接入方式等价 | `TestSSH_EquivalenceWithLocal` | ssh 与 local 同源文件，`items` 逐字节比对 | ✅ |
| **AC-21** 零注入 | `TestLoad_SSHValidation` | 实测 **5 个 payload**（`host="…; rm -rf"`、`root="/var/log/../etc"`、`path="/etc/passwd"`、`path="app$(id).log"`、缺指纹）；设计写的是 **12 个**，且未断言「远端命令构造不含未包裹参数」 | ⚠ |
| **AC-22** 指纹固定 | `TestSSH_FingerprintMismatch` + `TestSSH_JumpChain` 末段 | 目标机与跳板各自指纹独立校验，变更即拒 | ✅ |
| **AC-23** 私钥权限 | `TestLoad_SSHValidation/key-perms-0644` | 0644 → 启动失败 | ✅ |
| **AC-24** 预算前置 | `TestSSH_BudgetPreReject` | **放宽了**：允许 `cat ≤ 2`（即 probe 的首行读 + 尾 64KB 读），不是设计承诺的「零字节传输」；且 probe 发生在预算判定之前（`scanner.go:152` vs `:177`） | ⚠ |
| **AC-25** 取消传播 | `TestSSH_CancelPropagation` | 仅断言 exit 3；**`goleak` 未引入**（go.mod 无该依赖），「连续 100 次超时池水位不增长」未断言 | ⚠ |
| **AC-26** 热重载 | `TestHotReload_LoadLevel` | **只测了「非法配置加载失败」**；SIGHUP 实际切换、在飞查询不中断、旧连接 draining 均无集成测试 | ⚠ |
| **AC-27** 拓扑不泄露 | 无 | 全仓无对应用例；executor 侧也无结构化日志可扫（因 S-9 未实现） | ❌ |
| **AC-28** 跳板链路 | `TestSSH_JumpChain` | 跳板 vs 直连结果等价 + 跳板指纹错误独立拒绝 | ✅ |
| **AC-29** 跳板配额/快速失败 | 无 | 无用例；且熔断未实现，无法验证「30s 内 0 次建连」 | ❌ |

---

## 4. 缺陷清单

### P1（阻塞灰度，必须修）

| 编号 | 问题 | 位置 | 影响 | 建议 |
|---|---|---|---|---|
| **P1-1** | 配额获取是**阻塞排队**而非快速失败：`select { case sem <- struct{}{}: … case <-ctx.Done(): }` | `ssh.go:329-345`（跳板配额与设备配额两处） | 直接违反一期 ADR-10「满载立即拒绝、不排队」；压测时会堆积 goroutine；且失败返回 `ErrUnreachable`（exit 6 可重试），CLI 会再重试一次，放大拥塞 | 改为 `select { case sem<-…: default: 返回 CONCURRENCY_LIMITED }`，与 `server.pool` 语义一致 |
| **P1-2** | **跳板级快速失败未实现** | 全仓无 breaker | ADR-19 的核心价值缺失：一跳板挂掉，其后 N 台设备每次查询都要等满 5s 建连超时，网关 10s 预算被打穿 | 按 `viaSig` 维护「连续连接失败 3 次 → 30s 直拒」，认证/指纹失败不计入 |
| **P1-3** | 预算前置**不彻底**：`probe`（首行 cat + 尾 64KB tail）在 `budget` 判定之前，逐文件执行 | `scanner.go:144-171`（probe）vs `:177`（判定） | 单文件多 2 次 RTT；多文件设备在拒绝前先打 2N 次远端往返，正是「预算前置」要避免的浪费；AC-24 的「零字节」承诺失效 | 先用 `Stat` 汇总 size 判定预算，通过后再 probe；或对 `size > 剩余预算` 的文件直接跳过 probe |
| **P1-4** | 可观测**整体缺失**（S-9） | `internal/executor` 无 metrics/结构化日志 | 跳板/ssh 故障无法告警、无法定位；AC-27 也无从验证 | 至少补 `source_errors_total{access,reason}`、`via_conns`、`via_breaker_state` 与 `endpoint_hash` 日志 |
| **P1-5** | 文档与运维加固**未更新** | `README.md`/`CHANGELOG.md`/`deploy/RUNBOOK.md` 对 ssh/跳板 **0 提及**；`configs/executor.yaml` 无样例 | 上线即缺口：跳板 `authorized_keys` 的 `command="/bin/false",permitopen=…` 加固未落到 RUNBOOK，**等于让 executor 持有一把跳板 shell**（R-9） | 补配置样例 + RUNBOOK 新增「跳板账号加固」与「指纹录入」两节 |

### P2（影响正确性/可维护性）

| 编号 | 问题 | 位置 | 影响 |
|---|---|---|---|
| **P2-1** | `stat -c '%s %Y %F'` 的 `%F` 是**本地化字符串**，代码判 `fields[2] == "directory"` | `ssh.go:417,435` | 远端 `LANG=zh_CN` 时输出「目录/普通文件」→ `IsDir` 恒 false，目录设备被当文件读，最终报 `DEVICE_NOT_FOUND`。建议命令前加 `LC_ALL=C` |
| **P2-2** | `trust_remote_mtime` 声明但**从未被读取**（死配置） | `executor.go:53` | 设计 §6.2 的开关不生效，远端时钟不可信时无法关闭 mtime 裁剪（R-3 无缓解手段） |
| **P2-3** | `readAll` 把**任何**非零 exit 都映射 `ErrNotFound` | `ssh.go:407-409` | 远端 `Permission denied`（exit 1）会被报成「设备不存在」，与设计 §7「权限不足 → LOG_SOURCE_UNAVAILABLE」不符；stderr 被丢弃无法区分 |
| **P2-4** | `classifyDialErr` 用 `strings.Contains(msg, "unable to authenticate")` 文本匹配 | `ssh.go:156-168` | x/crypto 改文案即失效，错误会退化为 `ErrUnreachable`（可重试）→ 认证问题被反复重试 |
| **P2-5** | 热重载后**不关闭**旧 Registry 的 ssh 连接 | `main.go:74-79` | 被删设备的连接靠 60s idle TTL 自然回收（设计 §9 要求 draining 主动关），影响小但不符合设计 |
| **P2-6** | 每条命令起一个 `<-ctx.Done()` goroutine | `ssh.go:373-376` | 请求内多次 probe/scan 会短时堆积 goroutine；无 `goleak` 断言，AC-25 的泄漏验证实际未做 |

### P3（记录即可）

| 编号 | 问题 |
|---|---|
| **P3-1** | e2e 层**零 ssh 覆盖**：全部 ssh 验证都在进程内 fake sshd（`fake_test.go`），无真实 openssh / 真实跳板联调（对照一期 mTLS 用了真 `openssl`） |
| **P3-2** | fake sshd 的 `stat` 返回硬编码英文类型，掩盖了 P2-1 的 locale 缺陷 |

---

## 5. 与设计的偏差：哪些是「合理放宽」，哪些是「未实现」

| 设计承诺 | 实际 | 性质 |
|---|---|---|
| AC-24「零字节传输」 | 允许 ≤2 次 probe 读 | **合理放宽但未回写设计**——probe 是时间裁剪的必要前置，无法完全零读；应改 AC 措辞为「不做全量读」，并把预算判定提到 probe 之前 |
| `via.mode=bastion-api` | 实现为配置层 fail-fast 占位 + `ErrBastionPending` | **实现超出设计**（设计只写 direct）；属合理的 Q-5a 占位，但设计文档未记录 ADR-20 |
| §5.8「配额满载立即拒绝」 | 阻塞排队 | **未实现**（P1-1） |
| ADR-19「跳板级快速失败」 | 无 | **未实现**（P1-2） |
| §8 可观测 | 无 | **未实现**（P1-4） |
| §9 热重载 draining | 靠 idle TTL | 部分（P2-5） |

---

## 6. 上线前必做（按顺序）

1. **P1-1 + P1-2**：配额改快速失败 + 补跳板熔断（否则压测必现拥塞放大）。
2. **P1-3**：预算判定前移到 probe 之前（多文件设备收益最大）。
3. **P1-4**：补 executor 最小指标集与 `endpoint_hash` 日志（否则故障不可观测，等于黑盒上线）。
4. **P1-5**：`configs/executor.yaml` 加 ssh/via 样例；RUNBOOK 加「跳板账号加固 + 指纹录入」。
5. **P2-1**：`stat` 加 `LC_ALL=C`（一行改动，避免中文环境静默失效）。
6. **AC-27 / AC-29 补用例**；AC-26 补 SIGHUP 集成测试；AC-21 补到 12 payload。

## 7. 判定

- **代码质量**：结构清晰，接口抽象到位（`Source` 只搬字节这条守住了），安全红线（零 regexp / 查表 / 0600 / 指纹固定 / 跳板不落目标凭据）**实际守住了**，不是纸面承诺。
- **功能完成度**：**约 75%**——local/ssh/跳板主链路可用，配置兼容与热重载可用。
- **验收完成度**：**约 55%**——11 个 AC 中仅 5 个完全通过；两个（AC-27、AC-29）无用例。
- **结论**：**「核心链路完成，治理面未完成」**。不建议判为完成或直接灰度；修完 P1 五项 + 补 AC-27/29 后可判「有条件通过」。

> 注：本报告只做核查，未修改任何代码。若需我按 §6 顺序直接修 P1，说一声即可。

---

## 8. 修复验证记录（2026-12-04 23:5x CST，按 §6 顺序闭环）

> 本节为对 §4 缺陷清单的修复回执。全部改动经 `go build` + `go vet` + `make contract-check` + `make lint`（含依赖白名单）+ `go test -race -count=1 ./...`（**18 包全 ok，0 FAIL**）复验。

### P1 修复回执

| 编号 | 修复 | 证据 |
|---|---|---|
| **P1-1** ✅ | `exec()` 配额改为 `select default` 满载立即拒绝（设备 + 跳板两处）；新增哨兵 `source.ErrBusy` → textlog 映射 `CONCURRENCY_LIMITED`(exit 6)。**配额语义修正为随流生命周期持有**（Close 释放）——原实现 Start 后即释放，限流形同虚设，此为修复中发现的真实缺陷 | `TestSSH_BusyFastFail`：第二条 Stat 断言 `errors.Is(ErrBusy)` 且 <50ms |
| **P1-2** ✅ | 跳板级快速失败落地：`gViaBreakers`（单态，连续 3 次连接失败 → 30s 冷却直拒；认证/指纹/reportSuccess 不计入也不掩盖）；`executor_via_breaker_state` 指标同步 0/1 | `TestSSH_ViaBreakerFastFail`：3 次失败后 gauge=1，第 4 次 <200ms 拒绝且不拨号 |
| **P1-3** ✅ | 预算判定前移：`Stat` 后、**probe 之前**，单文件超总预算直接 `QUERY_TOO_BROAD`（零内容读取）；累计预算在 probe 后仍兜底。语义取舍：**超预算且窗外**的文件现在会被拒绝而非跳过（保守方向，写入代码注释）——`TestProbe_SkipsOutOfWindowFiles` 预算同步上调至 64KB 以继续覆盖「窗口剔除」路径 | `TestSSH_BudgetPreReject` 收紧断言：**cat == 0 次**；设计 §12 AC-24 措辞已回写 |
| **P1-4** ✅ | 最小可观测落地（S-9）：`source.Metrics`（`executor_source_errors_total{access,reason}`、`executor_via_breaker_state{via_hash}`、`executor_via_conns{via_hash,state}`）；executor `/metrics` 端点；`endpoint_hash`/`via_hash`（sha256 前 8 位）结构化事件日志 `event=source_error`（`source.LogWriter` 可注入） | `TestMetricsEndpoint`；`TestSSH_TopologyNoLeak`（AC-27）：日志/指标/错误消息三处断言无明文 `127.0.0.1` |
| **P1-5** ✅ | `configs/executor.yaml` 补 local 显式写法 / ssh 直连 / via 跳板三段样例（注释形态，不影响现有加载）；`deploy/RUNBOOK.md` 新增 §0「ssh / 跳板接入运维」：分流硬规则（D-1）、私钥与指纹录入流程、跳板 `authorized_keys` 加固（`command="/bin/false"` + `no-pty` + `permitopen`，**禁用 `restrict`** 提醒）、ssh 监控告警表；`CHANGELOG.md` 增加 `[Unreleased]` 二期条目 | 文档评审 |

### P2 修复回执

| 编号 | 修复 | 证据 |
|---|---|---|
| **P2-1** ✅ | stat 命令改为 `LC_ALL=C stat -c '%s %Y %F'`；fake sshd 同步支持环境变量前缀（真实 shell 语义） | 全部 ssh 用例经新命令通过 |
| **P2-2** ✅ | `trust_remote_mtime` 接入游标代际：`Entry.TrustFileMtime`（local 恒 true；ssh 取配置，缺省 true）；`false` 时游标 **不含 mtime 指纹**、校验跳过 mtime 比对 | `TestTrustRemoteMtime_Wiring`：false/缺省两分支传导断言 |
| **P2-3** ✅ | stderr 有界捕获（≤8KB）；非零退出按 stderr 分类：`No such file` → `ErrNotFound`、`Permission denied` → `ErrAuth`、其余 → unreachable；分类只用于选哨兵，stderr 原文不进错误消息 | `classifyExit` 单元路径覆盖于 Stat 流程 |
| **P2-5** ✅ | `Registry.Close()`；main 热重载成功后 **15s draining**（≥ 网关 10s 超时）再 `Close` 旧 Registry（ssh 池主动回收，不等 idle TTL） | main.go 实现 + `Registry.Close` 单元可达 |
| **P2-6** 部分 | ctx 看护 goroutine 生命周期 = 请求生命周期（有界）；`goleak` 不在依赖白名单，以 `-race` 全量 + fake 延迟超时用例替代泄漏断言——**保留为已知上限** | `ponytail:` 注释标注 |

**未修（维持记录）**：P2-4（x/crypto 认证错误文本匹配——上游无类型化 API，`ponytail:` 注释标注升级条件）；P3-1（真实 openssh/跳板联调——待目标环境）；P3-2（fake `stat` 英文输出——P2-1 已从客户端侧消除依赖）。

### 设计文档核对更正

- 报告 §5 称「设计文档未记录 ADR-20」：**核查对象为 v0.2-draft.2 旧快照**；现行 `PHASE2-DESIGN.md` 已是 **v0.3-draft**，ADR-20（§5.9 堡垒机双模式）与 AC-30/31 均已存在（2026-12-04 评审决议合并）。本节 AC-24 措辞回写适用于 v0.3。

### 修复后 AC 状态更新

| 编号 | 修复前 | 修复后 |
|---|---|---|
| AC-21 | ⚠ 5 payload | ✅ **12 payload** 全拒（新增分号/管道/反引号/空格/百分号编码/通配符） |
| AC-24 | ⚠ 放宽未回写 | ✅ cat==0 断言 + 判定前置 + 设计措辞回写 |
| AC-26 | ⚠ 仅 Load 层 | ✅（半）新增 `TestSetQuerier_HotSwap`（换新 + 在飞 draining 语义）；进程级 SIGHUP 集成测试仍待补 |
| AC-27 | ❌ 无 | ✅ `TestSSH_TopologyNoLeak`（日志/指标/消息三面扫描） |
| AC-29 | ❌ 无 | ✅ `TestSSH_ViaBreakerFastFail`（3 败→gauge=1→直拒 <200ms） |

**修复后判定**：S 项 ✅7 / ⚠2（S-1 待真机样例验证、S-10 见 AC）/ ✅；AC 11 项中 **✅9 / ⚠2（AC-26 进程级集成、AC-24 的 strace 复核）**；P1 五项全部闭环，P2 五项修四（P2-6 保留上限）。结论由「核心链路完成、治理面未完成」升级为「**功能与治理面完成，待真机联调后可判有条件通过**」。
