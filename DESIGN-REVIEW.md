# 《企业 IT 系统 Agent CLI 访问层 —— 系统设计文档》评审报告（第二轮）

- **评审对象**：`DESIGN.md` v0.1（550 行，状态：待评审）
- **评审范围**：整体架构、命令与参数设计、查询语法、错误处理、输出格式
- **辅助材料**：`日志/l.log`（64 行样本，含 5 个级别、4 台设备、多类敏感字段）
- **评审方法**：逐节交叉比对（章节之间是否自洽）→ 与样本数据比对（设计是否落在真实数据上）→ 与承诺比对（"零过度设计""零改动代码"是否成立）
- **说明**：正文引用的 FR-x.y / UC-x 来自需求文档，该文档不在本仓内，涉及需求的判断按文档自述推断，已逐条标注。

---

## 0. 结论摘要

### 0.1 总体判断

方向正确、护栏密度高、实现细节（`limit+1` 精确截断、协作取消、拒绝正则与动态 SQL）达到了可以直接开工的水准。**但当前版本不能进入编码阶段**：存在 10 处阻断级缺陷，其中 3 处属于"设计承诺与设计内容互相否证"，不是补充说明能解决的，必须改结构。

三条主线问题：

1. **"配置驱动"只对网关成立，对 CLI 不成立。** 文档承诺"新增工具仅改 `tools.yaml`"（§1.3、§8.2 验收项），但 CLI 命令是编译期写死的 `argus-cli query`。新增第二个工具时，验收标准无法通过。
2. **契约层缺失。** 网关↔执行代理只有两个 Header，没有请求/响应/错误映射；日志行解析规则从未定义；`error.code` 全表不存在。三个组件无法并行开发，也无法写契约测试。
3. **错误分类把"动作相反"的场景塞进同一个码。** 401（重新登录即可）与 403（找管理员也没用）都是 exit 4；L3 与"工具名写错"都是 `needs_human_confirmation`。Agent 拿到码后必然走错恢复路径。

### 0.2 问题分级

| 级别 | 数量 | 含义 |
|---|---:|---|
| **P0 阻断** | 10 | 会导致实现返工、结果错误或安全承诺失效，编码前必须解决 |
| **P1 重要** | 44 | 影响可用性、一致性、可运维性，建议 v0.1 内解决（架构 8 / 命令参数 16 / 错误处理 8 / 输出格式 12） |
| **P2 优化** | 12 | 细节瑕疵与措辞不一致，可排期 |

### 0.3 值得保留的设计（不要在修订中丢掉）

- 三道信任边界 + "CLI 零后端凭据"的方向正确，边界 1 明确要求网关独立重验，这是整个方案成立的前提。
- 拒绝正则 / Shell / 动态 SQL，关键词退化为 `bytes.Contains`，SQL 退化为单条 Prepared Statement —— 注入面收得很干净，这是本文档最有价值的部分。
- `limit+1` 精确截断 + 每 1000 行检查 `ctx.Done()`：细节到位，比多数同类设计扎实。
- 语义化退出码 + `error.class` 的思路正确，问题只在粒度（见 P0-4）。
- 第 9 节"刻意简化清单"罕见地诚实，建议保留并**扩展到 CLI 与契约层**。

---

## 1. 阻断级问题（P0，编码前必须关闭）

### P0-1 「配置驱动」承诺被硬编码子命令否证

| | |
|---|---|
| **位置** | §1.3（`tools.yaml` 注释"新增工具仅改此文件"）、§8.2 验收项"可维护性"、§4.1 命令表 |
| **冲突** | §8.2 要求"新增 `argus.health` 仅改 yaml + 热加载，零改动核心代码"；但 §4.1 的 CLI 只有 `version/auth/tools/query` 四个写死的子命令。新增工具后，Agent 没有任何入口能调用它。 |

**影响**：端到端验收（§8.2 第一行"通过 Connector 发现工具并调用"）在第二个工具上必然失败。"零改动"只对网关成立，对 CLI 与 SKILL.md 都不成立，而验收是端到端判定的。

**建议**

1. 增加通用入口，与工具名解耦：

   ```bash
   argus-cli invoke <tool_name> --arg key=value [--arg key=value ...] [--json]
   # 例：argus-cli invoke argus.health --arg device=dev-east-01
   ```

   所有 `--arg` 以字符串传入，由 CLI 按 `tools --json` 返回的 `params_schema` 做类型转换与校验。

2. `query` 降级为 `invoke argus.query` 的语法糖（体验优化，非能力来源），并在文档中明示"糖可以没有，能力必须在 `invoke` 上"。

3. `tools --json` 必须返回完整 `params_schema`（`type/required/enum/min/max/pattern/description`），CLI 用它做本地预校验 + 动态生成 `--help`。这同时解决 P1-A3（规则四处硬编码）。

4. §8.2 验收项改写为："新增工具仅改 `tools.yaml` + `policies.yaml` 并热加载；网关零重启；CLI 通过 `invoke` 立即可用；`query` 类糖按需增量添加，不计入验收。"

---

### P0-2 网关↔执行代理协议未定义，且 `backend.endpoint` 语义与拓扑冲突

| | |
|---|---|
| **位置** | §1.1 拓扑、§2.1 Step 5（仅两个 Header）、§3.3 `backend.endpoint: https://10.20.1.15:9443/internal/v1/query`、§5.2 |
| **冲突** | §1.1 与 §1.2 规定必须经 `argus-executor`（mTLS）；§5.2 描述 executor 用 `LogReader` 读本地文件。但 `backend.endpoint` 指向 `/internal/v1/query` —— 这个路径读起来像"日志服务器自身的业务查询 API"，而不是 executor 的执行端点。到底是"网关调 executor"还是"网关调日志服务器 API"，文档给了两个答案。 |

**影响**

- 请求体、响应体、错误码映射全部缺失 → 两个团队无法并行开发，无法写契约测试，联调阶段必然返工。
- 若实现者按 `backend.endpoint` 字面实现，会绕过 executor 的 cgroups 隔离、Worker Pool、零正则约束 —— §5.1 与 §5.2 的全部护栏失效。

**建议**

1. 定义 executor 内部契约（见附录 C），端点改为 `POST /internal/v1/execute`，语义是"执行一次已注册工具的调用"，不是"查询日志"。
2. 拆分配置字段，消除歧义：

   ```yaml
   backend:
     system: "device-log-srv-01"        # 仅用于审计与指标标签，不含地址语义
     executor_endpoint: "https://10.20.1.15:9443/internal/v1/execute"
     required_backend_perm: "argus-cli:read"
   ```

3. 关键：`limits`（`timeout_ms` / `max_scan_bytes` / `limit`）由**网关随请求下发**给 executor，executor 不读 `tools.yaml`。否则两份配置必然漂移，出现"网关放行 1000 条、代理只给 500 条"的静默截断。
4. 补一张 executor 错误码 → 网关退出码的映射表（附录 C 末尾）。

---

### P0-3 「不可信调用侧」持有长期 Bearer 凭据，且无绑定机制

| | |
|---|---|
| **位置** | §1.1（"不可信调用侧"）、§3.1（agent_token"高熵随机 Bearer Token，网关仅存 SHA-256 哈希，支持双密钥无感轮换"）、§7.4（CLI 本地 Keychain / `0600` 文件） |
| **问题** | 文档把 CLI 宿主明确定义为不可信，却把**长期有效的高价值凭据**放在上面，且网关只校验 bearer 字符串本身 —— 没有 mTLS 绑定、没有 DPoP、没有 IP 约束、没有 TTL。攻击者一旦读取 Keychain 或环境变量，即可在任意机器上离线重放，双密钥轮换只能"事后止血"，无法阻止冒用。 |

**影响**：边界 1 的安全不变量（"CLI 视为不可信前端"）在凭据层面被自我推翻。这是全文档最严重的架构级问题。

**建议**（按成本递增，v0.1 至少做第 1 条）

1. **凭据绑定**：`agent_token` 短 TTL（建议 ≤ 24h）+ 与客户端证书联合校验（mTLS 双向，网关校验证书指纹与 token 声明的 `cnf` 一致），或采用 DPoP（RFC 9449）让 CLI 每次请求用私钥签名。
2. **禁止长期凭据落盘**：`~/.config/argus-cli/credentials.json`（§7.4 降级路径）**不得**存放 `agent_token`，只允许存 `gateway_url` 与短期 refresh token。若坚持"安全零妥协"，直接删除该降级路径，headless 只走环境变量 —— 当前写法等于给了一个"明文长期凭据"的合规后门。
3. **明确 TTL 与刷新责任**：`auth status --json` 必须返回 `expires_at`；SKILL.md 增加"剩余 < 5min 先 `auth refresh`"。
4. 若采用第 1 条，`§3.1` 的"网关仅存 SHA-256 哈希"需补充"哈希不足以防重放，需绑定"的说明，避免读者误以为哈希即安全。

---

### P0-4 错误分类把动作相反的场景合并，且 `class` 与退出码非同构

| | |
|---|---|
| **位置** | §4.2 表、§2.1 Step 2、§5.4.3、§7.3 |
| **缺陷** | 五个独立问题叠在一个码上 |

**(a) 401 与 403 同为 exit 4。** 凭据过期的正确动作是"重新登录/刷新"（可自动恢复）；越权的正确动作是"停止并告知用户找管理员"（不可恢复）。文档统一标 `non_retryable`，SKILL.md 统一要求"停止重试，向用户报告权限不足" —— 结果是**token 过期 15 分钟后的第一次调用，Agent 就会去骚扰用户**，而它本可以自己刷新。

**(b) `class` 与 `exit_code` 不是 1:1。** §4.2 明确写 exit 4 对应 `non_retryable` **或** `needs_human_confirmation`。两个字段表达不同粒度，Agent 该信哪个没定义。SKILL.md 按退出码分支，`class` 实际未被使用 —— 冗余字段必然导致实现分歧。

**(c) L3 返回 `needs_human_confirmation`，但本期无审批流。** 用户"批准"了也没有通道，Agent 会陷入"请用户审批 → 用户同意 → 仍然 403"的死循环。

**(d) 未注册工具也走 L3 分支。** §2.1 Step 2 写"未注册或未声明 risk_level → 默认归 L3 → 403 needs_human_confirmation"。工具名拼错却被告知"需要审批"，Agent 会去申请审批而不是改参数。

**(e) 无 `error.code` 全表。** 全文只出现 `TIME_RANGE_EXCEEDED` 一个 code，其余（`device_not_authorized` 等）散落在散文里且大小写风格不一。Agent 无法枚举处理，CI 无法校验文档与实现一致。

**建议**

采用附录 A 的 9 码表，并确立一条原则：**退出码 = Agent 应采取的动作类别，`error.code` = 具体原因，`error.class` 与退出码 1:1 绑定（同义字段，仅为可读性保留）**。具体：

- 401 独立为 `exit 4 / reauth_required`，允许"刷新后重试一次"。
- 403 独立为 `exit 5 / forbidden`，禁止重试。
- L3 与未注册工具统一 `exit 7 / not_found` 族：未注册 → `TOOL_NOT_FOUND`；已注册但本期不启用 → `TOOL_DISABLED`（message 明写"本期仅支持只读查询"）。`needs_human_confirmation` 仅作枚举预留，本期不返回。
- 把 `error.code` 全表落到 `internal/contract/errors.json`，由 CI 校验三处一致：代码、本文档附录、`SKILL.md`。

---

### P0-5 结果顺序、截断方向、分页游标三者全部缺失

| | |
|---|---|
| **位置** | §5.2 形态 A"流式顺序读"、形态 B"`ORDER BY ts DESC`"、§4.3 示例 `count:1000, limit:1000, truncated:true`、§4.1 无 `--order` 参数 |
| **问题** | 四种缺陷连锁 |

**(a) 两种后端返回顺序相反。** 形态 A 顺序读文件 → 时间升序；形态 B `ORDER BY ts DESC` → 时间降序。同一查询在两种后端上结果集顺序不同，Agent 的"取最新 N 条"逻辑不可移植。而文档说"本期只实现 1 种形态"，意味着顺序取决于部署环境，是隐性行为差异。

**(b) `truncated` 不说"更多数据在哪一侧"。** 升序截断 = 更新的被丢弃（下一步应往后查）；降序截断 = 更早的被丢弃（下一步应往前查）。两者对 Agent 的后续动作**完全相反**。现在 Agent 只能猜，猜错的直接后果是重复查询同一窗口 → 撞 `qps: 5` → exit 6 → 再重试 → 熔断。

**(c) 无分页游标。** 样本 `l.log` 的时间戳精确到毫秒，同一毫秒存在多条日志（`10:15:22.104`、`10:15:23.008`…密集区间）。仅用时间边界翻页必然重复或漏读。

**(d) `meta.count` 语义不明。** 示例中 `count: 1000` 与 `limit: 1000` 相等，无法判断它是"返回条数"还是"命中总数"。若实现者理解为命中总数，截断场景下就会返回一个编造的数字。

**建议**

```json
"meta": {
  "count": 1000,                    // 明确：本次返回条数
  "limit": 1000,
  "order": "asc",                   // 回显实际顺序，取 "asc" | "desc"
  "truncated": true,
  "truncated_side": "tail",         // "tail"=更新的被丢弃（往后查）；"head"=更早的被丢弃
  "next_cursor": "eyJ0cyI6...",     // opaque，仅 truncated=true 时有值，内含 (ts, line_no)
  "scanned_lines": 1500000,
  "parse_errors": 3
}
```

- 默认 `order=asc`（与文件物理顺序一致，最省 IO），`--order desc` 可选；形态 B 天然支持双向。
- 新增 `--cursor <token>`，与 `--start` 互斥；游标内含 `(ts, line_no)` 复合键，彻底消除同毫秒重复。
- `truncated_side` 必须由 executor 依据实际中断位置计算，不能由网关推测。

---

### P0-6 参数校验先于授权，泄露工具存在性与参数边界

| | |
|---|---|
| **位置** | §2.1 管线顺序：Step 2 契约校验（400）→ Step 3 授权（403）；§3.2"彻底隐藏无权工具" |
| **冲突** | 列表接口隐藏无权工具，但 invoke 链路的判定顺序允许已认证的低权 Agent 通过 `400` 与 `403` 的差异枚举：哪些工具已注册、参数边界是多少（24h？1000？）。 |

**影响**：与 §3.2 的安全目标直接矛盾。虽然危害等级不高（需先有合法 agent_token），但既然承诺了"彻底隐藏"，实现就该一致。

**建议**：调整管线顺序为

```text
1. AuthN（401）
2. AuthZ-粗粒度：该 agent 是否被授予此 tool（未授予 → 403 FORBIDDEN）
3. 契约与参数校验（400）
4. AuthZ-细粒度：device / 时间窗 / 设备组（403 FORBIDDEN）
5. 稳定性防护（429 / 503）
```

并且：**未注册工具与无权工具对外返回同构响应**（同 HTTP 状态、同 `error.code`、同 message 模板），必要时加固定延迟以消除时序差异。设备级 403 也应与"设备不存在"同构，避免用 403/404 探测设备清单。

---

### P0-7 日志行解析契约完全缺失，且 `level` 用全文匹配会产生假阳性

| | |
|---|---|
| **位置** | §5.2 形态 A"按行扫描 + `bytes.Contains` 关键词"、§3.3 `level` 枚举、§4.3 输出示例 |
| **问题** | 这是 executor 的核心实现，但文档从未定义解析规则。四个具体缺口 |

**(a) 行格式未定义。** 从样本 `l.log` 可反推为 `ts LEVEL device source message...`（第 3 字段设备、第 4 字段来源、其余为 message），但文档没有任何一处写出这个结构。分隔符是单空格还是任意空白？message 含空格如何界定？多个连续空格如何折叠？

**(b) `level` 过滤若用整行 contains，会误匹配。** 若实现者照抄"关键词用 `bytes.Contains`"的思路处理 `level`，则 message 中出现 "ERROR" 字样的 INFO 行会被当成 ERROR 返回。必须在解析后的字段上做等值比较。

**(c) `keyword` 的作用域未定义。** 若对整行匹配，`--keyword dev-east-01` 会命中该设备的每一行（因为设备名就在行首），返回全量结果 —— 用户以为在搜内容，实际在按设备过滤。必须明确作用域。

**(d) 非法行与超长行无处理策略。** `bufio.Scanner` 默认单 token 上限 64KB（`MaxScanTokenSize`），真实日志里的 base64 块、堆栈、JSON payload 经常超限，一旦触发 `ErrTooLong`，整个查询直接失败。文档"每 1000 行检查 `ctx.Done()`"也挡不住"单行 1GB 无换行"的场景。

**建议**

1. 在 §5.2 增补**正式解析契约**：

   ```text
   行格式（固定 5 段，单空格分隔，允许 message 内含空格）：
     <RFC3339 带时区> <LEVEL> <device> <source> <message 剩余全部>
   - LEVEL ∈ {DEBUG, INFO, WARN, ERROR, FATAL}，字段级等值比较，禁止全文匹配
   - 时间归一化到 UTC 比较；输出保留原始 offset（与日志一致，便于人工核对）
   - 非法行：跳过，stats.parse_errors++，不影响整体查询
   - 连续 1000 行非法 或 parse_errors > scanned_lines*10%：中止并返回 LOG_FORMAT_UNSUPPORTED
     （防止格式错配导致"空结果"，被误判为"无异常"）
   - 超长行：改用 bufio.Reader + 单行上限 1MB，超限截断该行并计入 parse_errors
   ```

2. `keyword` 默认作用域 = `message`，新增 `--keyword-scope message|line` 显式放开到整行。
3. `--source` 作为独立过滤参数（样本中 `source` 是高频维度：`eth0-driver`、`bgp-daemon`、`power-ctl`），当前只能输出不能查询，属于能力缺口。
4. 输出示例与样本对齐：§4.3 示例写 `"message": "link flap detected, operator phone=138****5678"`，而样本实际是 `link flap detected, interface=eth0 operator phone=13812345678` —— 示例丢掉了 `interface=eth0`。示例不来自真实数据，会让实现者误判 message 边界。

---

### P0-8 `device` 白名单正则放行路径穿越字符

| | |
|---|---|
| **位置** | §3.3 `device: { pattern: "^[a-zA-Z0-9._-]{1,64}$" }`；§5.2"设备名映射白名单目录，校验绝对路径在 base_dir 内" |
| **问题** | 字符类含 `.`，因此 `..`（长度 2）、`...`、`.-` 全部合法。§5.2 的二次路径校验是有效的纵深防御，但**第一道白名单本身不该放行这些值** —— 一旦某处实现用了 `filepath.Join(base, device)` 而漏掉校验（或校验写错），`device=..` 直接越出 base_dir。另外正则允许大写，而 `policies.yaml` 中设备名全为小写，大小写语义未定义（`DEV-EAST-01` 是 400 还是 403？） |

**建议**

```yaml
device:
  type: "string"
  required: true
  pattern: "^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$"   # 禁点、禁首尾连字符、强制小写、≤64
```

配套三条：

1. CLI 侧同样校验并做 `lowercase` 归一化（P1-B10）。
2. §5.2 明确"device → 文件路径必须**查映射表**，禁止字符串拼接"，把路径校验从"事后验证"降级为"结构上不可能"。
3. 文档补一句大小写策略，避免 400/403 语义分歧。

---

### P0-9 双实例部署下，审计哈希链与 `seq` 不可验证；`fail-closed` 与"降级不阻塞"自相矛盾

| | |
|---|---|
| **位置** | §6.2"单实例串行追加写入"、§8.1"≥ 2 台无状态实例"、§6.2 `audit_fail_closed`、§8.1"审计文件保留 7 天缓冲，不阻塞查询" |
| **问题** | 三处 |

**(a) 哈希链在多实例下失效。** 两实例各自从 `seq=1` 开始、各自维护 `prev_hash` 链。汇聚到 SIEM 后：`seq` 冲突（两条 `seq=10482`）、两条链互相交叉、`audit-verify` 无法判断"是否漏了一条"（因为两条链各自内部自洽）。而 §8.2 验收项要求"人为改 1 字节即校验失败"—— 在多实例下，删掉**整条记录**反而无法检出，这是 FR-6.3 的核心主张被削弱。

**(b) `fail-closed` 与"不阻塞"冲突。** §6.2 说审计盘满即拒绝放行业务；§8.1 说采集异常时"本地审计继续落盘，保留 7 天缓冲，不阻塞查询"。两者叠加的真实语义是：缓冲写满那一刻全站不可用（P1 级事故），但文档没有给容量水位、告警阈值与容量估算公式，运维无法预判。

**(c) 防篡改强度被高估。** 哈希链只能检出"改而不重算"。对本地文件有写权限的攻击者可以整链重算。§8.2 的"改 1 字节即失败"成立，但不能推导出"防篡改"。

**建议**

1. 审计事件增加 `instance_id`（部署注入，如 `gw-01`），`seq` 改为 `(instance_id, seq)` 复合；哈希链按实例独立，链首固定为 `sha256(instance_id || boot_id)`。
2. `audit-verify` 接受"实例清单 + 时间范围"，逐实例验链 + 校验实例集合完整性（期望 N 个实例，实际 N 个，缺失即失败）。这才是"能检出删除"。
3. 定期把每实例 head hash 外发到只读介质 / SIEM（如每分钟一次），把"本地可重算"降级为"外部锚点不可重算"。
4. 引入 `audit_disk_watermark`：80% 告警、95% 拒绝新请求但允许在途请求落盘；并给出容量估算：`QPS峰值 × 平均事件字节 × 留存天数 × 安全系数 2`。
5. 文件权限 `0640` → `0600`（同组可读在网关与其它服务同组时就是泄露面）。

---

### P0-10 网关并发上限与代理 Worker 数容量错配，会自触发熔断

| | |
|---|---|
| **位置** | §5.3"为每个下游系统维护全局并发上限兜底（默认与代理 max_workers 对齐）"、§5.1 `max_workers = 4`（排队长度 0）、§9"多实例按 总配额/实例数 分配"、§8.1 ≥2 实例 |
| **问题** | "全局上限"到底是集群总并发还是单实例并发，文档没写。若按字面对齐到 4 且是**每实例**，则 2 实例峰值并发 8 > 代理容量 4 → 一半请求收 503。更糟的是 §5.3 把 503 计入下游失败统计 → 触发熔断 → 连本来能成功的请求也被快速失败。这是一个**正反馈雪崩**，而它由配置语义不清直接导致。 |

**建议**

1. 配置改名并显式区分，禁止"自动均分"的隐式假设：

   ```yaml
   gateway:
     max_inflight_total: 4          # 集群总并发，必须 <= 代理 max_workers
     max_inflight_per_instance: 2   # 部署时显式给出，或启动时由配置项指定实例数
   ```

2. **把"代理满载 503"排除出熔断失败统计**。它是容量信号，不是故障信号；计入熔断会让过载升级为不可用。
3. §5.3 的熔断触发条件"连续失败 ≥5 次，**或** 30s 失败率 ≥50%（样本 ≥10）"需写明是 OR；同时建议**超时（504）单独计数**，不要与 5xx 混算 —— 见 P1-F6。

---

## 2. 整体架构

### 2.1 架构层问题

| 编号 | 问题 | 建议 |
|---|---|---|
| **A1** | **"零过度设计"的自我定位与实际内容不符。** 单个只读查询场景引入了：3 个二进制、私有 CA、双向 mTLS、三态熔断、令牌桶、哈希链审计、SIGHUP 热加载、双实例 LB。§9 的简化清单只承认了 6 项，实际预付成本更多。 | 不要求删减（部分可能由 FR 强制），但建议把 §9 扩成两列：**v0.1 必需** / **为未来多工具预付**。预付项标注"若需求非强制可延后"，例如三态熔断可先退化为"连续失败计数 + 直接 503"，哈希链可先退化为普通 JSONL + SIEM。**前提**：需回查需求文档确认 FR-5.5 / FR-6.3 是否为硬性要求（该文档不在仓内，本报告无法判定）。 |
| **A2** | **版本兼容矩阵缺失。** CLI / gateway / executor 三方独立发版，契约版本如何协商、旧 CLI 遇新网关如何表现，均未定义。`version --json` 说输出"兼容契约版本"，但没有消费方。 | 请求头加 `X-Contract-Version`；网关对不兼容版本返回 `exit 7 / CONTRACT_VERSION_UNSUPPORTED`（message 提示升级 CLI）；`version --json` 输出 `{version, contract_version, min_supported_contract}`。 |
| **A3** | **护栏参数四处硬编码。** `24h / 1000` 同时出现在 `tools.yaml`、§2.1 Step 2 正文、§7.3 SKILL.md、CLI 实现（隐含）。任一处变更即漂移。 | 单一事实源 = `tools.yaml`；CLI 通过 `tools --json` 拉取 constraints 并缓存（TTL 10min + 版本号），本地校验为 best-effort，权威判定始终在网关。SKILL.md 改为引用"由 `tools --json` 返回的约束"，不写死数字。 |
| **A4** | **设备映射双源。** `policies.yaml` 内联 `device_groups`（group→devices）硬编码设备清单，同时 §3.1 又说从 CMDB 同步 `user→groups`。CMDB 新增设备后需手改 policies，两套映射必然漂移。 | `group→devices` 也由 CMDB 同步产物提供，`policies.yaml` 只引用 group 名；明确同步失败行为（沿用上次快照 + 告警，快照超过 N 小时则 fail-closed）。 |
| **A5** | **executor 侧无审计。** 边界 2 声称"拒绝任何非网关直连"，但若代理不留痕，无法证明"某次读取确实发生过"或"网关发了 100 次、代理只收到 99 次"。 | executor 落最小审计（`trace_id, tool, device, time_range, scanned_lines, latency`），与网关 `trace_id` 对齐，支持双向对账。不需要哈希链，普通 JSONL 即可。 |
| **A6** | **无容量模型，护栏组合无法验证。** `max_time_range_hours: 24` + `timeout_ms: 10000` + `limit: 1000` 这组数字是否自洽，取决于日志规模，而文档没给任何规模假设。粗算：10s 内顺序读 + 字节匹配，热缓存约 200–500MB/s，冷读受 `IOSchedulingClass=idle` 压制后可能仅 50–100MB/s，即 10s 约能扫 0.5–5GB。若单设备日增 2GB，24h 窗口冷读就已触顶；若日志集中存储日增百 GB 级，24h 窗口在物理上不可能。 | 补"容量假设表"（单设备日增量、单行平均长度、目标 P99），据此反推参数。**更关键的结构性建议**：把"时间上限"改为**扫描量上限** `max_scan_bytes`，超限时返回 `exit 2 / QUERY_TOO_BROAD`（可修正）而不是 `exit 3 / 超时`（不可重试）。前者 Agent 能自己收窄窗口重试，后者只能放弃 —— 对可用性影响是数量级的差别。 |
| **A7** | **无 readiness 探针。** §8.1 只有 `/healthz`（探活）。下游全挂或配置加载失败时 `/healthz` 仍 200，LB 不摘除，所有请求 503。 | 拆 `/healthz`（liveness）与 `/readyz`（readiness：配置已加载、审计可写、下游熔断未全开）。LB 用 `/readyz`。 |
| **A8** | **"第一公里"缺失。** Agent 如何获得 gateway URL、agent_token、user_token、以及设备授权申请流程，全部未定义。§7.4 只说"env 或 login"，企业内首次分发/签发/授权申请没有闭环。 | 补一节"接入与分发"：配置下发方式（MDM/包内嵌/环境变量模板）、token 签发责任方、设备授权申请入口。这是落地时第一个卡住的地方。 |

---

## 3. 命令与参数设计

### 3.1 命令集问题

| 编号 | 问题 | 建议 |
|---|---|---|
| **B1** | 无通用 `invoke` 入口（见 P0-1）。 | 增加 `argus-cli invoke <tool> --arg k=v`。 |
| **B2** | **无 `auth refresh`，而 User JWT TTL ≤ 15min。** 长任务跑到第 16 分钟必然 401；headless 模式下 CLI 无 refresh token，无法自救。这是命令集的实质缺口。 | 新增 `auth refresh`；`auth status --json` 返回 `expires_at`；headless 明确"token 生命周期由调用方负责"，SKILL.md 写明"长任务需在 12min 内重新注入 token"。 |
| **B3** | **`auth login` 在 headless 下行为未定义。** Connector 按 `cli.json` 调 `loginCommand`，CLI 若尝试打开浏览器/Keychain 会挂起或报错，集成必踩。 | 检测到 env 已提供全部凭据时，`auth login` 幂等 no-op：`exit 0` + `{ok:true, mode:"headless"}`，绝不交互。 |
| **B4** | **`cli.json` 的 `loginCommand` 无 `--gateway` 参数**，与 §4.1 表格中 `--gateway <url>` 必填冲突。 | `cli.json` 增加 `gateway` 字段供 Connector 注入，或 `loginCommand` 改为 `["argus-cli","auth","login","--gateway","${ARGUS_GATEWAY_URL}"]`。 |
| **B5** | **`--device` 单值，无设备组。** 多设备排查需 N 次调用，撞 `qps: 5` 与 24h 上限；而 policies 的核心抽象恰是 `device_groups`，命令层却无法表达。 | `--device` 可重复（上限 10）+ `--device-group <name>`（网关展开并逐设备鉴权）。多设备部分未授权时**整体拒绝**（避免"部分成功"歧义），error 里列出被拒设备。 |
| **B6** | **`tools --json` 不返回可查设备/组名，能力发现闭环断裂。** §3.2 说"附上可查询的设备范围摘要（**可选**脱敏展示）"——若脱敏到看不见名字，Agent 就无法构造 `--device`，只能猜。 | 必须返回可用 group 名与设备名（这是授权内的信息，不属敏感）。"可选"改"必须"。 |
| **B7** | **缺 `--trace-id`、`--dry-run`、`--timeout`。** `--dry-run`（只校验参数不执行）对 Agent 自检参数极有价值，成本极低。 | 至少加 `--trace-id`（串联调用方链路）与 `--dry-run`。 |
| **B8** | **`--verbose` 在 §8.2 验收里出现，但 §4.1 命令表没有。** 文档内部不一致。 | 要么删除该引用，要么定义：`--verbose` 输出到 stderr，仅人类调试，**禁止**输出凭据，SKILL.md 明确"Agent 不应使用"。 |
| **B9** | **`--help` 输出格式未定义**（人类文本 or JSON）。Agent 可能调用它。 | 定义 `--help` 为人读文本（stderr），`--help --json` 为机器读（stdout，含 params_schema）。 |

### 3.2 参数设计问题

| 编号 | 问题 | 建议 |
|---|---|---|
| **B10** | **大小写语义未定义。** 正则允许大写，policies 全小写。 | 统一 lowercase 归一化，CLI 侧执行，文档写明。 |
| **B11** | **时间参数不友好。** `--start`/`--end` 均必填且只收 RFC3339，无法表达"最近 1 小时"这种最高频诉求。 | 加糖：`--since 1h` / `--until now` / `--last 30m`，CLI 本地换算为绝对时间后上行（网关契约保持只收绝对时间，稳定性不受影响）。 |
| **B12** | **`--level` 单选，且语义是"精确匹配"而非"及以上"。** 样本中存在 `FATAL`（第 54 行 `10:19:02.115 dual psu failure`）。SKILL.md 第 3 条建议"超时时加上 `--level ERROR` 缩小范围"——**这会漏掉最严重的 FATAL 行**，与排障目的正好相反。这是文档内部的具体冲突。 | `--level` 改多选（`WARN,ERROR`，语义 OR）；新增 `--min-level`（阈值语义，`--min-level WARN` = WARN+ERROR+FATAL）；**修正 SKILL.md**：超时缓解建议改为 `--min-level WARN` 或 `--level ERROR,FATAL`。 |
| **B13** | **无 `--exclude`。** 排除心跳类噪音（样本中 `heartbeat ok` 出现 3 次）是排障高频需求，现在只能靠人工二次过滤，浪费 `limit` 配额。 | 新增 `--exclude <text>`（可重复，语义 NOT AND，纯文本子串，与 `--keyword` 同约束）。 |
| **B14** | **`--keyword` 仅单关键词 AND。** 组合查询需多次调用。 | `--keyword` 可重复，语义 AND（与 `--level` 的 OR 区分，文档需明确这张语义表）。 |
| **B15** | **`default_limit` 双源。** `limits.default_limit: 100` 与 `params_schema.limit` 无 default，加载器合并规则未定义。 | 明确优先级：`params_schema` 优先，`limits` 作为硬边界。 |
| **B16** | **参数总量已达可用性临界点。** 若把上述建议全加，`query` 将有 15+ 个 flag。 | 分两批：v0.1 核心 8 个（device/start/end/level/keyword/limit/order/cursor），其余标 P1 增量；并在 SKILL.md 给"3 个最常用组合"示例，降低 Agent 的选择成本。 |

---

## 4. 查询语法

### 4.1 核心判断

**文档实际上没有"查询语法"，只有 6 个扁平 flag。** 这本身不是错误 —— 在"零正则、零注入"的约束下，扁平 flag 是最安全的选择，且比自研 DSL 更容易校验。问题在于：**表达力缺口既没有声明，也没有给出天花板**，导致 §9 的"刻意简化清单"在查询层是空白。

### 4.2 表达力缺口（对照真实排障需求）

以样本 `l.log` 为参照，运维最常见的四类诉求：

| 诉求 | 样本证据 | 当前能否表达 |
|---|---|---|
| 只看某来源模块（`eth0-driver` 抖动排查） | `eth0-driver` 出现 11 次，是最密集的来源 | 否（`source` 只输出不可查） |
| 排除心跳/巡检噪音 | `heartbeat ok`、`scheduled diagnostics` 类周期性日志 | 否（无 `--exclude`） |
| WARN 与 ERROR 一起看 | `09:11` 起链路抖动区间 WARN/ERROR 交替 | 需 2 次调用（`--level` 单选） |
| 关键词只在 message 内匹配 | `--keyword dev-east-01` 会命中该设备每一行 | 否（作用域未定义） |

**结论**：不引入 DSL，仅补 3 个正交参数（`--source`、`--exclude`、`--keyword-scope`）+ `--level` 多选，即可覆盖上表 4 项中的 4 项。这符合"零过度设计"，应作为 v0.1 方案。

### 4.3 若确需表达式语法（建议放到 v0.2，且必须受限）

若后续出现"WARN 或 ERROR 且 source 为 X 且不含 Y"这类复合需求，建议引入**受限表达式**而非通用 DSL：

```text
--filter 'level in (WARN,ERROR) AND source=eth0-driver AND NOT message contains heartbeat'

允许：AND / NOT、= / != / contains / in、字段白名单(source,level,device,message)、
      字符串字面量（单引号，禁止转义序列）
禁止：OR、括号、嵌套、正则、函数、数值比较、字段间比较
```

- 用 ≤200 行手写 tokenizer + recursive descent 产出 AST，白名单校验后**映射到 executor 的查询 IR**，绝不下发原始字符串。
- 在文档中显式写明"不支持 OR 与括号是刻意天花板"，并给出升级触发条件（复合查询占比 > 20%）。
- 评估过但**不建议**的方案：透传类 Lucene 语法（正则面太大）、引入 CEL（表达能力过剩，校验成本高）。

### 4.4 必须补齐的语义定义（无论是否上 DSL）

| 项 | 当前状态 | 建议 |
|---|---|---|
| 时间区间开闭 | 未定义 | `[start, end)` 半开。理由：游标推进不重复；`end` 可默认 `now` |
| `level` 与 `keyword` 组合 | 未定义 | AND（需在文档写出，避免实现分歧） |
| `level` 语义 | 未定义 | 精确匹配；阈值语义走 `--min-level`（见 B12） |
| `keyword` 大小写 | 未定义 | ASCII 不敏感（`bytes.ToLower` 仅作用于 ASCII 字节），非 ASCII 精确匹配；文档写明这一限制 |
| `keyword` 作用域 | 未定义 | 默认 `message`（见 P0-7） |
| 空结果 vs 截断 vs 解析失败 | 三者混在 `items: []` 里 | 必须可区分：`count=0 & parse_errors=0` = 真无数据；`count=0 & parse_errors>0` = 格式错配；`truncated=true` = 有更多 |
| 数据新鲜度 | 未定义 | 加 `meta.data_freshness_ts`（该设备最新一条日志时间）。**否则查"最近 5 分钟"因采集延迟返回空，Agent 会误判"无异常"** —— 这是最危险的语义陷阱 |

---

## 5. 错误处理

### 5.1 除 P0-4 外的缺陷

| 编号 | 问题 | 建议 |
|---|---|---|
| **D1** | **退出码缺 `1`，本地错误全无分类。** 网络不可达、DNS 失败、TLS 证书错误、`credentials.json` 权限过宽（§7.4 明确会拒绝读取）、Keyring 不可用、磁盘满 —— 全部没有码，Agent 无法区分"该重试/该改参数/该找用户/该修本地环境"。 | 补 `exit 1 / local_error`，细分 `error.code`：`NETWORK_UNREACHABLE` / `TLS_ERROR` / `CONFIG_PERMISSION_TOO_OPEN` / `KEYRING_UNAVAILABLE` / `LOCAL_IO_ERROR`。 |
| **D2** | **CLI 本地 12s 超时的退出码与信封未定义。** §5.3 只说"12s 兜底"，超时后返回什么没写。 | `exit 3` + `error.code=CLIENT_TIMEOUT`，`trace_id` 保留（CLI 本地生成，见 D4），hint 明写"网关可能仍在执行，勿立即重试"。 |
| **D3** | **`error.hint` 泄漏 CLI 语法。** 示例 hint 是"请将 `--start` 与 `--end` 跨度缩小至 24 小时以内"——网关不该知道 CLI 的 flag 名。这违反"CLI 是薄前端"的分层，且 CLI 改 flag 名就会让网关契约失真。 | 网关返回结构化约束：`{"field":"time_range","constraint":{"max_hours":24},"actual":{"hours":48}}`，由 CLI 渲染成人类可读 hint（可本地化）。 |
| **D4** | **`trace_id` 生成方未定义。** §2.1 Step 5 说网关"携带 X-Trace-ID"，但谁生成没说。若 CLI 本地参数错误（exit 2，未出网），示例信封里的 `trace_id` 从哪来？ | 规定 CLI 每次调用先生成 `trace_id`（ULID），随 `X-Trace-ID` 上行，网关沿用并写审计。这样本地错误也有 trace_id，且全链路可串。 |
| **D5** | **多参数错误只报第一个。** Agent 需多轮往返才能修完。 | `errors` 数组：`[{field, code, constraint}]`，一次返回全部问题。 |
| **D6** | **retryable 不保证给 `retry_after_ms`。** 502 时该字段为 null（示例如此），Agent 无法决策退避时长。 | 所有 retryable 必须给值（缺省 1000ms，熔断给 30000ms）；SKILL.md 明确"最多 1 次 + 指数退避 + 总预算 15s"。 |
| **D7** | **"最多重试 1 次"与熔断 Open 30s 冲突。** 重试 1 次几乎必然还是 503。 | SKILL.md 按 `error.code` 分流：`RATE_LIMITED` → 按 `retry_after_ms` 重试 1 次；`CIRCUIT_OPEN` → 直接放弃并告知用户"服务临时不可用"。 |
| **D8** | **取消传播粒度未说明后果。** §5.2"每 1000 行检查 ctx.Done()"是好的，但没说取消后 executor 是否写部分结果、是否释放句柄、是否计入熔断。 | 明确：取消 → 立即 `Close()` 文件/连接 → 丢弃已收集结果 → 返回 `CANCELLED`（网关侧映射为 exit 3）→ **不计入熔断失败统计**（用户主动取消/超时不是下游故障）。 |

### 5.2 建议的完整错误码表

见**附录 A**。核心变化：`class` 与 `exit_code` 1:1 绑定，Agent 决策依据唯一。

---

## 6. 输出格式

| 编号 | 问题 | 建议 |
|---|---|---|
| **E1** | **无 `schema_version`。** CLI 升级后 Agent 解析可能静默失效。 | 信封顶层加 `"schema_version": "1"`。 |
| **E2** | **`count` 语义不明**（见 P0-5d）。 | 明确 `count` = 返回条数。 |
| **E3** | **`redacted_fields` 计数口径未定义**（字段数？命中次数？条目数？）。 | 改为对象：`"redaction": {"hits": 3, "rules": ["cn_mobile","credential"]}`。既给数量又给规则，便于审计，也让 Agent 判断"结果是否因脱敏而不可用"。 |
| **E4** | **`latency_ms` 口径不明**（网关总耗时 or 下游耗时）。无法与 §6.3 的 `gateway_overhead_ms` / P99≤50ms 验收对齐。 | 拆为 `latency_ms`（总）、`upstream_ms`、`gateway_ms`。 |
| **E5** | **`items[]` 缺字段。** 缺 `device`（多设备时必需）、`line_no`（无法引用单条日志做工单/复核）、`raw`（脱敏后原文不可得，但复核需要）。 | `{ts, level, device, source, message, line_no}`；`raw` 仅在 `--include-raw` 且具备额外权限时返回（默认不带，避免绕过脱敏）。 |
| **E6** | **输出确定性不足。** §4.1 说"单行/格式化 JSON"，但由什么决定没说（TTY 检测？）。Agent 需要确定性单行。 | 默认**单行 compact JSON**（无缩进、字段顺序固定、无尾随空白），`--pretty` 仅供人；**禁止**基于 TTY 自动切换。明确"stdout 有且仅有一行 JSON，不含任何前缀、进度、日志"。 |
| **E7** | **`--json` 语义冗余**（默认就是 JSON）。 | 保留为兼容别名，文档改为"默认 JSON，`--pretty` 美化"。 |
| **E8** | **时间输出格式不统一**（示例 `+08:00`，但跨时区设备无规定）。 | 二者择一并写明：建议输出统一 `+08:00`（与日志一致，便于人工核对），比较时归一化 UTC。 |
| **E9** | **大结果集全量 buffer。** 1000 条 × 长 message 可达数 MB，CLI 先聚合再输出，内存峰值不可控。 | 用 `json.Encoder` 流式直写 stdout；`--limit` 上限由网关强制，CLI 不放大。 |
| **E10** | **非 UTF-8 字节处理未定义。** 日志混入二进制时 JSON 序列化会替换为 U+FFFD，信息丢失且无标记。 | 加 `"message_encoding": "utf-8" | "base64"`，非 UTF-8 时 base64 回退。 |
| **E11** | **成功/错误信封字段集不固定**（`data` / `error` 互斥，未声明 null）。 | 统一为"字段集固定、互斥字段置 null"，便于严格 schema 校验。 |
| **E12** | **`truncated=true` 时仍 exit 0（正确），但 §4.1 禁止 stderr 输出，与 SKILL.md"明确告知用户已截断"的诉求冲突。** | 保留 exit 0 + 仅靠 `meta`（正确）；明确"截断不是错误，Agent 必须读 `meta.truncated_side`"，并在 SKILL.md 给出标准话术。不要在 stderr 输出警告（会破坏"stdout 单行 JSON"的确定性）。 |

---

## 7. 其他问题（P2，排期处理）

| 编号 | 问题 | 建议 |
|---|---|---|
| **F1** | `redaction.yaml` 在 §1.3 列出，但全文无 schema 与示例。 | 补配置样例（规则顺序、优先级、自定义正则、命中计数）。 |
| **F2** | §4.4 称"编译期脱敏规则"，但规则来自 `configs/redaction.yaml`（运行时配置）。**措辞自相矛盾。** | 改为"网关出口按 `redaction.yaml` 在运行时应用，规则集随二进制版本冻结，变更需发版"——二者兼得。 |
| **F3** | 脱敏用正则（手机号、`AKIA...`、Bearer），与 §5.2"零正则"原则并列时未说明风险。对超长 message 存在 ReDoS 面。 | 明确"零正则仅约束日志匹配层"；脱敏正则全部加长度前置判断（如 >8KB 直接跳过复杂规则）与 RE2 语法（Go `regexp` 天然无回溯，需写明这一点以消除疑虑）。 |
| **F4** | `Authorization: Bearer ...` 的匹配边界未定义（到空白 or 行尾）。样本中该字段位于行尾。 | 明确"匹配到空白或行尾，捕获组长度 ≤ 4096"。 |
| **F5** | **脱敏范围与验收标准冲突。** §8.2"凭据零扩散"要求"响应体不含日志服务器 IP"，但日志正文天然含内网 IP（样本中 `peer=10.20.0.10`、`src=10.20.8.45` 等共 16 处）。同时人名（`operator=lisi`）、内网域名（`cfg.corp.local`）未在脱敏规则内。 | 必须澄清验收口径：区分"**系统元数据 IP**（executor 地址、DB 地址）不得出现"与"**日志正文 IP** 按业务需要保留"。否则该验收项无法通过，或被迫过度脱敏导致日志不可用。 |
| **F6** | **熔断把 504 计入失败 → 惩罚无辜用户。** 某用户查 24h 大窗口超时，会把熔断打开，导致其他用户的正常小查询也被快速失败。 | 超时单独计数，按"超时率"而非"失败率"判定；或对 `QUERY_TOO_BROAD` 类请求不计入（配合 A6 的 `max_scan_bytes` 前置拒绝，可基本消除此类超时）。 |
| **F7** | 熔断条件"连续失败 ≥5 **或** 30s 失败率 ≥50%（样本 ≥10）"的 OR/AND 关系表述含糊。 | 明确写为 OR，并给出状态转移表。 |
| **F8** | 形态 B 的 `instr(msg, ?)` 非通用 SQL。PostgreSQL 无 `instr`（应为 `strpos` / `position`）。 | 按实际 DB 方言写明。更重要的是：§5.2 开头说"本期仅实现 1 种形态"，但表格并列详述 A/B/C 三种，读者会误以为三种都要实现。建议 A 标"本期实现"，B/C 标"接口预留，未实现"，并删掉具体 SQL/DSL 细节（避免被当成实现要求）。 |
| **F9** | `mtime` 用于时间裁剪是错误假设。`mtime` 是最后写入时间，不能代表文件内数据时间范围（logrotate `copytruncate` 后尤其失真）。 | 删除 mtime 裁剪，改为"文件名日期 + 首末行时间戳探测"。 |
| **F10** | cgroups 配置冲突：`IOSchedulingClass=idle` 与 `IOWeight=10` 同时设置，idle 类下权重基本无效。`MemoryMax=256M` 无估算。 | 二选一（建议保留 idle，删 IOWeight）；给出内存估算（Go runtime ~20M + 4 并发 × 缓冲 + 1000 条序列化峰值）。 |
| **F11** | URL 中工具名含点（`/v1/tools/argus.query/invoke`）。部分网关/CDN 会规范化路径中的点段。 | 改为 `/v1/tools/argus.query:invoke`，或工具名统一用 `-`（`argus-cli-query`）。 |
| **F12** | 可追溯性弱：正文引用 FR-1.2 / UC-4 等 ID，但需求文档不在仓内，变更影响分析无法做。 | 附"需求 → 设计"映射表，或把需求文档纳入 repo 并用 ID 交叉引用。另：`§9` 的简化清单建议扩展到 CLI 与契约层（当前只覆盖基础设施）。 |

---

## 8. 修改优先级与落地顺序

| 批次 | 内容 | 理由 |
|---|---|---|
| **第 1 批（阻塞编码）** | P0-1（`invoke` 入口）、P0-2（executor 契约）、P0-7（解析契约） | 三者决定代码骨架，晚改等于重写 |
| **第 2 批（阻塞验收）** | P0-4（错误码表）、P0-5（顺序/截断/游标）、P0-6（校验顺序）、P0-8（device 正则） | 决定契约与测试用例，影响 CLI/SKILL.md/验收矩阵三处 |
| **第 3 批（阻塞上线）** | P0-3（凭据绑定）、P0-9（审计多实例）、P0-10（并发容量） | 部署与安全评审必查项 |
| **第 4 批（可用性）** | A3/A6/B2/B4/B5/B6/B12/B13、D1~D8、E1~E6 | 直接影响 Agent 成功率和人工介入率 |
| **第 5 批（打磨）** | P1 其余 + P2 全部 | 可随实现迭代 |

**建议同步修改的文件**（不止 `DESIGN.md`）：

1. `DESIGN.md`：§2.1 管线顺序、§3.3 schema、§4.1~4.4、§5.2、§5.3、§6.2、§7.2~7.4、§8.2、§9。
2. `internal/contract/errors.json`（新增）：错误码单一事实源，CI 校验文档与代码一致。
3. `SKILL.md`：修正 `--level ERROR` 的误导建议（B12）、补 `meta.truncated_side` / `data_freshness_ts` 的判读规则、补 `invoke` 用法。
4. `cli.json`：`loginCommand` 带 gateway、加 `headless` 幂等约定。
5. 验收矩阵 §8.2：新增 4 条 —— ①多实例审计链可验证；②同毫秒翻页不重不漏；③新增工具零改 CLI；④超长行/非法行不导致整体失败。

---

## 附录 A：建议的退出码与错误码全表

**原则**：退出码 = Agent 应采取的动作类别；`error.class` 与退出码 1:1 绑定（同义，仅为可读性保留）；`error.code` 为具体原因。

| 退出码 | class | 触发场景 | HTTP | Agent 动作 | 重试 |
|---:|---|---|---|---|---|
| `0` | `ok` | 成功 | 200 | 解析 `data`；读 `meta.truncated_side` 决定是否继续 | — |
| `1` | `local_error` | CLI 本地环境问题：配置权限过宽、Keyring 不可用、本地 IO、网络不可达、TLS 失败、未捕获异常兜底 | — | 修本地环境；向用户报告具体原因 | 否 |
| `2` | `invalid_argument` | 缺参、未知字段、跨度超限、limit 超限、非法关键词、`QUERY_TOO_BROAD` | 400 | 按 `error.errors[]` 逐项修正后重发 | 否 |
| `3` | `timeout` | 网关 10s 预算耗尽、CLI 12s 兜底、下游取消 | 504 | **禁原样重试**；缩小窗口 / 加过滤条件 / 换 `--min-level` | 否 |
| `4` | `reauth_required` | 401：token 过期/签名不符/已吊销 | 401 | 先 `auth refresh`，失败则重新登录，然后**可重试 1 次** | 是（刷新后） |
| `5` | `forbidden` | 403：设备未授权、工具未授权、不在允许时间窗 | 403 | 停止；告知用户联系管理员申请授权 | 否 |
| `6` | `retryable` | 429 限流 / 503 熔断或代理满载 / 502 上游抖动 | 429/502/503 | 按 `retry_after_ms` 退避，**最多 1 次** | 是 |
| `7` | `not_found` | 工具未注册（`TOOL_NOT_FOUND`）、工具本期禁用（`TOOL_DISABLED`）、设备不存在、日志源不可用、契约版本不兼容 | 404 | 核对名称/版本；不要重试 | 否 |
| `8` | `needs_approval` | L3 审批（**本期保留不启用**） | 403 | — | — |

**`error.code` 建议枚举**（每个 code 唯一映射到一个 exit）：

```text
exit 1: NETWORK_UNREACHABLE, TLS_ERROR, CONFIG_PERMISSION_TOO_OPEN,
        KEYRING_UNAVAILABLE, LOCAL_IO_ERROR, INTERNAL_CLI_ERROR
exit 2: MISSING_PARAM, UNKNOWN_PARAM, INVALID_FORMAT, TIME_RANGE_EXCEEDED,
        TIME_RANGE_INVALID, LIMIT_EXCEEDED, KEYWORD_TOO_LONG,
        KEYWORD_UNSUPPORTED_CHARSET, QUERY_TOO_BROAD, DEVICE_INVALID_FORMAT
exit 3: GATEWAY_TIMEOUT, CLIENT_TIMEOUT, UPSTREAM_CANCELLED
exit 4: TOKEN_EXPIRED, TOKEN_INVALID, TOKEN_REVOKED
exit 5: DEVICE_NOT_AUTHORIZED, TOOL_NOT_AUTHORIZED, OUTSIDE_TIME_WINDOW
exit 6: RATE_LIMITED, CONCURRENCY_LIMITED, CIRCUIT_OPEN, UPSTREAM_ERROR
exit 7: TOOL_NOT_FOUND, TOOL_DISABLED, DEVICE_NOT_FOUND,
        LOG_SOURCE_UNAVAILABLE, LOG_FORMAT_UNSUPPORTED, CONTRACT_VERSION_UNSUPPORTED
```

---

## 附录 B：建议的响应信封 v2

```json
{
  "schema_version": "1",
  "ok": true,
  "trace_id": "tr_01JXYZ9A2B3C4D5E6F",
  "tool": "argus.query",
  "data": {
    "device": ["dev-east-01"],
    "items": [
      {
        "ts": "2026-12-03T10:15:22.104+08:00",
        "level": "ERROR",
        "device": "dev-east-01",
        "source": "eth0-driver",
        "message": "link flap detected, interface=eth0 operator phone=138****5678",
        "line_no": 12345
      }
    ]
  },
  "meta": {
    "count": 1000,
    "limit": 1000,
    "order": "asc",
    "truncated": true,
    "truncated_side": "tail",
    "next_cursor": "eyJ0cyI6IjIwMjYtMTItMDNUMTA6MTU6MjIuMTA0KzA4OjAwIiwibGluZSI6MTIzNDV9",
    "scanned_lines": 1500000,
    "scanned_bytes": 412000000,
    "parse_errors": 3,
    "data_freshness_ts": "2026-12-03T12:00:00.003+08:00",
    "redaction": { "hits": 1, "rules": ["cn_mobile"] },
    "latency_ms": 142,
    "upstream_ms": 121,
    "gateway_ms": 21
  },
  "error": null
}
```

```json
{
  "schema_version": "1",
  "ok": false,
  "trace_id": "tr_01JXYZ9A2B3C4D5E6G",
  "tool": "argus.query",
  "data": null,
  "meta": null,
  "error": {
    "code": "TIME_RANGE_EXCEEDED",
    "class": "invalid_argument",
    "exit_code": 2,
    "message": "查询时间跨度超过允许上限",
    "errors": [
      { "field": "time_range", "constraint": { "max_hours": 24 }, "actual": { "hours": 48 } }
    ],
    "retry_after_ms": null
  }
}
```

关键变化：字段集固定（`data`/`meta`/`error` 互斥置 null）、`schema_version`、结构化 `errors` 数组替代中文 hint、`meta` 补齐顺序/截断方向/游标/扫描量/新鲜度。

---

## 附录 C：建议的 executor 内部契约

```http
POST /internal/v1/execute
mTLS: 客户端证书 CN=argus-gateway
X-Trace-ID: tr_01JXYZ...
X-Timeout-Ms: 9900
Content-Type: application/json

{
  "trace_id": "tr_01JXYZ...",
  "tool": "argus.query",
  "params": {
    "device": ["dev-east-01"],
    "start": "2026-12-03T00:00:00+08:00",
    "end":   "2026-12-03T12:00:00+08:00",
    "level": ["ERROR", "FATAL"],
    "keyword": "link",
    "keyword_scope": "message",
    "exclude": ["heartbeat"],
    "limit": 1000,
    "order": "asc",
    "cursor": null
  },
  "limits": {
    "timeout_ms": 9900,
    "max_scan_bytes": 536870912,
    "max_lines": 2000000,
    "limit": 1000
  },
  "deadline_unix_ms": 1764730000000
}
```

**关键设计点**：`limits` 由网关下发，executor 不读 `tools.yaml` —— 消除配置漂移（对应 P0-2 建议 3）。

成功响应：

```json
{
  "items": [ { "ts": "...", "level": "ERROR", "device": "...", "source": "...", "message": "...", "line_no": 12345 } ],
  "stats": {
    "scanned_lines": 1500000,
    "scanned_bytes": 412000000,
    "parse_errors": 3,
    "truncated_side": "tail",
    "next_cursor": "eyJ0cyI6..."
  },
  "data_freshness_ts": "2026-12-03T12:00:00.003+08:00"
}
```

失败响应与映射：

| executor 返回 | 网关映射 | 说明 |
|---|---|---|
| `400 QUERY_TOO_BROAD` | `exit 2` | 预估扫描量超 `max_scan_bytes`，**可修正**（收窄窗口） |
| `400 PARAM_INVALID` | `exit 2` | 参数校验失败（理论上网关已拦截，属防御性） |
| `404 DEVICE_NOT_FOUND` / `LOG_SOURCE_UNAVAILABLE` | `exit 7` | 设备不存在或日志源不可读 |
| `409 LOG_FORMAT_UNSUPPORTED` | `exit 7` | 解析失败率过高，格式错配 |
| `408` / `504` / 取消 | `exit 3` | 超时；**不计入熔断** |
| `429` / `503`（代理满载） | `exit 6` | **不计入熔断**（容量信号） |
| `500` / 连接失败 | `exit 6` | **计入熔断** |

---

## 附录 D：建议的 CLI 命令集全表

| 命令 | 说明 | 状态 |
|---|---|---|
| `version --json` | `{version, contract_version, min_supported_contract}` | 现有，补字段 |
| `auth login [--gateway URL] [--token-file F]` | 交互/OIDC 登录；headless 下幂等 no-op | 现有，补 headless 语义 |
| `auth status --json` | `{authenticated, mode, agent_id, user, expires_at, gateway, devices}` | 现有，补 schema |
| `auth refresh` | 刷新 user token | **新增** |
| `auth logout` | 清除 Keyring + 本地文件 | 现有 |
| `tools --json` | 工具列表 + `params_schema` + 可查 group/设备 | 现有，补 schema |
| `invoke <tool> --arg k=v ...` | 通用调用入口 | **新增（P0-1）** |
| `query --device ...` | `invoke argus.query` 的语法糖 | 现有，降级为糖 |

**全局 flag**：`--json`（兼容别名，默认行为）、`--pretty`、`--trace-id`、`--timeout`、`--verbose`（stderr，人用）、`--dry-run`

**`query` 专属（v0.1 核心 8 个）**：`--device`（可重复 ≤10）、`--start`/`--end`（或 `--since`/`--last`）、`--level`（多选）、`--keyword`（可重复）、`--limit`、`--order`、`--cursor`

**`query` 专属（v0.1 增量）**：`--device-group`、`--min-level`、`--source`、`--exclude`、`--keyword-scope`、`--include-raw`
