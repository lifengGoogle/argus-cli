# 企业 IT 系统 Agent CLI 访问层 —— 系统设计文档

- **版本**：v0.1（对应需求分析初稿 v0.1）
- **状态**：待评审
- **首个落地场景**：设备日志服务器只读查询（`argus.query`）+ WorkBuddy CLI Connector 接入
- **设计原则**：**安全护栏零妥协，基础设施零过度设计**（单一静态二进制、无多余中间件、声明式配置驱动、所有简化显式标注天花板与演进路径）

---

## 1. 总体架构与信任边界

### 1.1 组件拓扑

整套系统由 **3 个轻量组件**组成，采用 Go 单仓（Monorepo）构建，共享同一套协议与契约结构体，无独立数据库、消息队列或策略服务集群依赖。

```text
+-----------------------------------------------------------------------+
|  WorkBuddy / Agent 运行环境（不可信调用侧，零后端凭据）                    |
|  +---------------------------+     +-------------------------------+  |
|  | WorkBuddy CLI Connector   | --> | argus-cli CLI (本地单二进制)   |  |
|  | connector-meta / cli.json |     | - 非交互参数解析 & 结构化输出   |  |
|  | SKILL.md / icon           |     | - 本地凭据管理 (Keyring/0600) |  |
|  +---------------------------+     +---------------+---------------+  |
+----------------------------------------------------|------------------+
                         [信任边界 1: HTTPS + Agent Token + User JWT]
                                                     v
+-----------------------------------------------------------------------+
|  受治理访问网关 argus-gateway（双实例 + 内网现有 LB，无状态）           |
|  +-------------+  +---------------+  +-------------+  +------------+  |
|  | 认证与验签   |->| 四元组策略引擎 |->| 契约校验     |->| 限流/熔断  |  |
|  | Agent+User  |  | 工具/设备/时间 |  | 白名单/上限  |  | 超时预算   |  |
|  +-------------+  +---------------+  +-------------+  +-----+------+  |
|         |                 |                 |               |         |
|         v                 v                 v               v         |
|  [审计引擎: Append-only JSONL + SHA-256 哈希链]  [出口脱敏]  [/metrics]|
+-------------------------------------------------------------|---------+
                         [信任边界 2: 内网 mTLS (仅放行网关客户端证书)]
                                                              v
+-----------------------------------------------------------------------+
|  设备日志服务器（存量系统，不改存储结构）                                 |
|  +-----------------------------------------------------------------+  |
|  | 受控执行代理 argus-executor                                        |  |
|  | - 低权限只读系统账号 (argus-cli-ro, /sbin/nologin)               |  |
|  | - systemd cgroups v2 硬隔离 (CPU<=15%, Mem<=256M, IO idle)       |  |
|  | - 有界 Worker Pool (固定并发槽位, 满载快速拒绝)                   |  |
|  | - 仅执行安全只读适配器 (零 Shell / 零正则 / 零任意 SQL)           |  |
|  +-----------------------------------------------------------------+  |
|                                   | (只读句柄 / 只读视图 / 只读 API)    |
|                                   v                                   |
|                       [日志文本文件 / DB / 日志系统]                    |
+-----------------------------------------------------------------------+
```

### 1.2 三道信任边界

| 边界 | 跨越路径 | 安全不变量 |
|---|---|---|
| **边界 1** | Agent CLI → Gateway | CLI 视为不可信前端；网关必须独立重验身份、授权、参数白名单与上限；后端日志服务器地址与凭据绝不下发至 CLI。 |
| **边界 2** | Gateway → Executor | 强制双向 mTLS；Executor 校验客户端证书 CN/SAN 与网关源 IP 白名单，拒绝任何非网关直连。 |
| **边界 3** | Executor → 日志存储 | OS 级低权限只读账号 + cgroups 硬资源上限；禁止执行任意命令、正则与动态 SQL；超时强制回收文件句柄/连接。 |

### 1.3 推荐单仓目录结构

```text
argus/
├── cmd/
│   ├── argus-cli/          # Agent 侧 CLI 二进制入口
│   ├── argus-gateway/     # 受治理访问网关入口
│   └── argus-executor/       # 日志服务器侧执行代理入口
├── internal/
│   ├── contract/           # 共享协议结构体、退出码、错误分类、工具契约 Schema
│   ├── gateway/            # 认证、四元组授权、限流/熔断、脱敏、审计、路由
│   ├── executor/           # mTLS Server、Worker Pool、日志源只读适配器
│   └── cli/                # 参数解析、凭据存储、HTTP 客户端、JSON 渲染
├── configs/
│   ├── tools.yaml          # 声明式工具契约注册表（新增工具仅改此文件）
│   ├── policies.yaml       # 四元组授权策略（Agent / 用户 / 设备 / 时间窗）
│   └── redaction.yaml      # 响应脱敏规则
└── connector/              # WorkBuddy CLI Connector 发布包
    ├── connector-meta.json
    ├── cli.json
    ├── SKILL.md
    └── icon.svg
```

---

## 2. 核心调用链路与时序

### 2.1 正常查询与异常路径统一管线

网关对每次 `POST /v1/tools/{tool}/invoke` 按严格顺序执行以下拦截链（任一步骤失败立即短路、分类错误并写入审计）：

```text
请求进入
  │
  ├─ 1. 认证层 (AuthN)
  │     校验 Agent Token + 委托用户 JWT 签名/有效期
  │     失败 → HTTP 401, exit_code=4, class=non_retryable → [记录拒绝审计]
  │
  ├─ 2. 契约与风险分级层 (Contract & Risk Gate)
  │     查找工具注册表；未注册或未显式声明 risk_level → 默认归 L3
  │     若 risk_level == L3（本期未接入审批流）→ HTTP 403, exit_code=4, class=needs_human_confirmation → [记录拒绝审计]
  │     若 risk_level == L2 → 强校验 Idempotency-Key（本期预留）
  │     严格白名单解析参数 + 强校验业务护栏（时间<=24h, limit<=1000, 禁正则/SQL）
  │     失败 → HTTP 400, exit_code=2, class=non_retryable → [记录拒绝审计]
  │
  ├─ 3. 四元组授权层 (AuthZ)
  │     计算 Effective = UserPerm(user) ∩ AgentPolicy(agent, tool, device, now)
  │     默认拒绝；交集不包含目标 device 或不在允许时间窗
  │     失败 → HTTP 403, exit_code=4, class=non_retryable → [记录拒绝审计]
  │
  ├─ 4. 稳定性防护层 (Guardrails)
  │     4a. Agent 维度限流（令牌桶）& 并发信号量 → 超限 HTTP 429, exit_code=5, class=retryable → [记录拒绝审计]
  │     4b. 下游维度熔断器检查（Open 拒绝 / Half-Open 限额探测）→ HTTP 503, exit_code=5, class=retryable → [记录拒绝审计]
  │     4c. 绑定总超时预算 context.WithTimeout(10s)
  │
  ├─ 5. 执行代理调用 (mTLS Forward)
  │     携带 X-Trace-ID 与剩余超时 X-Timeout-Ms（扣减网关耗时）转发至 argus-executor
  │     超时 → 立刻 cancel 上下游连接，严禁重试 → HTTP 504, exit_code=3, class=non_retryable → [记录审计]
  │     下游 5xx/连接失败 → 计入熔断统计 → HTTP 502/503, exit_code=5, class=retryable → [记录审计]
  │
  └─ 6. 出口处理与审计 (Redaction & Audit)
        按 redaction.yaml 脱敏敏感字段 → 写入防篡改审计日志 → 返回 HTTP 200, exit_code=0
```

> **关键约束**：网关在 Step 5 面对任何查询超时或不确定结果时**绝不自动重试**（满足 UC-4、FR-5.3 与验收标准 3）。

---

## 3. 身份认证与四元组授权（FR-1 / FR-2）

### 3.1 身份模型

1. **Agent 实例身份（`agent_id`）**：
   - 每个 Agent 实例在网关预注册唯一 `agent_id`（如 `wb-ops-agent-01`）及独立凭据（高熵随机 Bearer Token，网关仅存 SHA-256 哈希，支持双密钥无感轮换）。
   - Header：`Authorization: Bearer <agent_token>`。
2. **委托用户身份（`delegated_user`）**：
   - 严禁信任裸 `X-User-Id` 请求头，防止 Agent 被提示注入后冒充管理员。
   - Header：`X-Delegated-User-Token: <signed_jwt>`，由企业 IdP/SSO 或 WorkBuddy 身份服务签发短期 JWT（建议 TTL ≤ 15min），网关通过配置好的 JWKS/公钥验签并提取 `sub`（工号/账号）与 `groups`/`device_scopes`。
   - **过渡降级**：若 IAM 尚未直接下发设备作用域声明，网关支持基于本地只读快照文件/定时拉取企业 CMDB 映射 `user_id -> allowed_device_groups`，但用户身份本身仍必须验签。
3. **网关到执行代理（mTLS）**：
   - 内部私有 CA 签发网关客户端证书（`CN=argus-gateway`）与执行代理服务端证书（`SAN=IP:<log_host_ip>`）。
   - 执行代理启动参数强制启用 `tls.RequireAndVerifyClientCert`，并白名单校验客户端证书 CN 与源 IP。

### 3.2 四元组判定与交集计算

每次调用的判定输入为四元组 `Q = (agent_id, delegated_user, tool, params)`：

```text
1. Agent 授权检查：
   查找 policies.yaml 中匹配 (agent_id, tool) 且 current_time ∈ time_windows 的规则，
   汇总得到 AgentAllowedDevices（未命中则为空集）。
2. 用户权限检查：
   获取 delegated_user 有权访问的设备集合 UserAllowedDevices（未查到则为空集）。
3. 权限上限交集（FR-1.2）：
   EffectiveDevices = UserAllowedDevices ∩ AgentAllowedDevices
4. 资源级判定：
   目标参数 params.device 必须属于 EffectiveDevices；否则返回 Deny(reason="device_not_authorized")。
```

**工具列表裁剪（FR-2.1）**：
- `GET /v1/tools` 同样验证 `agent_id` 与 `delegated_user`。
- 仅返回满足 `EffectiveDevices ≠ ∅` 且当前处于允许时间窗的工具定义子集，并附上该用户在该工具下可查询的设备范围摘要（可选脱敏展示），彻底隐藏无权工具。

### 3.3 声明式配置 Schema（新增工具无需改核心代码）

#### 工具注册表 `configs/tools.yaml`（FR-3.3 / FR-4）

```yaml
tools:
  - name: "argus.query"
    version: "1.0"
    description: "按设备、时间窗口和日志级别只读查询设备日志"
    risk_level: "L1"            # L1 | L2 | L3；省略或非法值在加载/执行时强制视为 L3
    idempotent: true
    require_idempotency_key: false  # L2 强制 true
    backend:
      system: "device-log-srv-01"
      endpoint: "https://10.20.1.15:9443/internal/v1/query"
      required_backend_perm: "argus-cli:read"
    limits:
      timeout_ms: 10000         # 单次总超时硬上限 10s
      max_time_range_hours: 24  # 时间跨度硬上限 24h
      max_limit: 1000           # 返回行数硬上限 1000
      default_limit: 100
    params_schema:              # 严格参数白名单，未声明字段一律拒绝
      device: { type: "string", required: true, pattern: "^[a-zA-Z0-9._-]{1,64}$" }
      start:  { type: "rfc3339", required: true }
      end:    { type: "rfc3339", required: true }
      level:  { type: "enum", required: false, values: ["DEBUG", "INFO", "WARN", "ERROR", "FATAL"] }
      keyword:{ type: "plain_text", required: false, max_len: 128 } # 仅纯文本子串，禁止正则
      limit:  { type: "int", required: false, min: 1, max: 1000 }
    redaction_profile: "default-log"
```

#### 授权策略 `configs/policies.yaml`（FR-2.3）

```yaml
default_decision: "deny"

device_groups:
  edge-east: ["dev-east-01", "dev-east-02", "dev-east-03"]
  core-prod: ["dev-core-01"]

agent_policies:
  - agent_id: "wb-ops-agent-01"
    rate_limit:
      qps: 5
      burst: 10
      max_concurrency: 3
    grants:
      - tool: "argus.query"
        device_groups: ["edge-east"]
        time_windows:
          - weekdays: ["Mon", "Tue", "Wed", "Thu", "Fri"]
            start: "00:00"
            end: "23:59"
            timezone: "Asia/Shanghai"
            valid_until: "2027-01-01T00:00:00+08:00"
```

> 配置变更通过 `SIGHUP` 热加载，加载前执行全量 Schema 校验，校验失败保留旧配置并告警，绝不产生空策略放行。

---

## 4. CLI 契约、接口协议与错误处理（FR-3 / FR-5.3）

### 4.1 CLI 命令契约（非交互）

二进制名：`argus-cli`

| 命令 | 说明 |
|---|---|
| `argus-cli version --json` | 输出 CLI 版本与兼容契约版本（供 `cli.json` 健康检查） |
| `argus-cli auth login --gateway <url>` | 配置网关地址与本地凭据（支持 `--token-file` / 环境变量实现 Headless） |
| `argus-cli auth status --json` | 检查当前认证状态与有效身份（**绝不输出明文 Token**） |
| `argus-cli auth logout` | 清理本地保存的凭据 |
| `argus-cli tools --json` | 列出当前 `(Agent, User)` 有权调用的工具列表 |
| `argus-cli query --device <id> --start <RFC3339> --end <RFC3339> [--level <L>] [--keyword <text>] [--limit <N>]` | 查询设备日志，始终向 `stdout` 输出单行/格式化 JSON |

**强制非交互规则**：
- 任何命令均不等待 `stdin` 交互确认；缺参直接返回退出码 `2` 与结构化错误 JSON。
- 所有业务与错误输出均写入 `stdout` 的统一 JSON 信封，`stderr` 仅用于极少数本地致命启动错误（如二进制损坏）。

### 4.2 语义化退出码与错误分类（FR-3.2 / FR-5.3）

| 退出码 | HTTP 状态码 | 含义 | 错误分类 (`error.class`) | Agent 处理建议 |
|---:|---:|---|---|---|
| `0` | `200` | 成功 | - | 正常解析 `data`，检查 `meta.truncated` |
| `2` | `400` | 参数非法（缺参、未知字段、跨度 >24h、limit >1000、非法关键词） | `non_retryable` | 读取 `error.hint` 修正参数后再发起新请求 |
| `3` | `504` | 查询超过 10s 超时预算 | `non_retryable` | **禁止原样重试**；缩小时间窗口或加 `level` 条件 |
| `4` | `401 / 403` | 认证失败、越权设备/工具、不在时间窗、或 L3 需审批 | `non_retryable` 或 `needs_human_confirmation` | 停止重试，向用户说明权限或审批要求 |
| `5` | `429 / 502 / 503` | 触发限流、并发满载、熔断开启或上游短暂不可用 | `retryable` | 仅在 `retry_after_ms` 后有限退避重试（建议 ≤ 1 次） |

### 4.3 结构化响应信封（JSON Schema）

#### 成功响应（退出码 `0`）

```json
{
  "ok": true,
  "trace_id": "tr_01JXYZ9A2B3C4D5E6F",
  "tool": "argus.query",
  "data": {
    "device": "dev-east-01",
    "items": [
      {
        "timestamp": "2026-12-03T10:15:22.104+08:00",
        "level": "ERROR",
        "source": "eth0-driver",
        "message": "link flap detected, operator phone=138****5678"
      }
    ]
  },
  "meta": {
    "count": 1000,
    "limit": 1000,
    "truncated": true,
    "redacted_fields": 1,
    "latency_ms": 142
  }
}
```

#### 错误响应（退出码 `2 / 3 / 4 / 5`）

```json
{
  "ok": false,
  "trace_id": "tr_01JXYZ9A2B3C4D5E6G",
  "tool": "argus.query",
  "error": {
    "code": "TIME_RANGE_EXCEEDED",
    "class": "non_retryable",
    "message": "查询时间跨度 48h 超过允许上限 24h",
    "hint": "请将 --start 与 --end 跨度缩小至 24 小时以内",
    "retry_after_ms": null
  }
}
```

### 4.4 敏感字段脱敏（FR-3.5）

在网关出口对返回日志的 `message`（及扩展字段）统一应用固定顺序的编译期脱敏规则，脱敏配置在 `configs/redaction.yaml`：
- 中国大陆手机号 → `138****5678`
- 身份证号 → `110101********1234`
- 常见凭据模式（`password=`、`token=`、`secret=`、`Authorization: Bearer ...`、`AKIA...`）→ `[REDACTED]`
- 命中替换时递增 `meta.redacted_fields`，便于审计与调用方感知。

---

## 5. 执行隔离、防崩溃与写操作预留（FR-4 / FR-5）

### 5.1 日志服务器侧物理与资源隔离（FR-5.1 & 稳定性 ≤ 20%）

不依赖应用层“自觉限速”，直接由操作系统内核托底：

1. **专用只读账号**：创建 `argus-cli-ro` 系统用户（`--shell /usr/sbin/nologin`），仅赋予目标日志目录的组只读权限（`chmod 750` / POSIX ACL `r-x` 目录 + `r--` 文件）。
2. **systemd + cgroups v2 资源硬上限**：
   ```ini
   [Service]
   User=argus-cli-ro
   Group=argus-cli-ro
   NoNewPrivileges=true
   ProtectSystem=strict
   ProtectHome=true
   ReadOnlyPaths=/var/log/devices
   CPUQuota=15%
   MemoryMax=256M
   IOWeight=10
   Nice=19
   IOSchedulingClass=idle
   LimitNOFILE=1024
   ```
   即便代理出现未知 Bug，OS 内核也将 Agent 查询对日志服务器的 CPU 额外消耗硬锁在 ≤ 15%、IO 优先级最低，保障人类运维与日志写入主进程不受影响。
3. **独立有界并发池**：`argus-executor` 内置固定容量信号量（默认 `max_workers = 4`，排队长度 = `0`）。槽位满时立刻返回 HTTP `503`（不排队、不积压内存）。

### 5.2 安全只读查询实现（杜绝注入、正则与全盘扫描）

执行代理通过极简的 `LogReader` 接口对接存量日志形态（**本期仅实现目标服务器实际对应的那 1 种形态，不写空壳适配器**）：

| 日志形态 | 安全查询实现与防崩溃硬约束 |
|---|---|
| **形态 A：文本日志文件（默认主设计）** | 1. **防路径穿越**：设备名映射白名单目录，校验解析后的绝对路径必须位于 `base_dir` 内；<br>2. **时间裁剪**：按目录/文件名日期范围（及文件 `mtime`）先跳过明显不在 `[start, end]` 内的文件；<br>3. **流式顺序读 + 禁用正则**：使用固定 64KB 缓冲按行扫描，关键词仅使用纯字节子串匹配 `bytes.Contains`（O(n) 线性时间，绝不调用 `regexp`）；<br>4. **精确截断**：最多收集 `limit + 1` 条；一旦达到 `limit + 1` 条立即停止读文件并返回前 `limit` 条 + `truncated: true`；<br>5. **协作取消**：每扫描 1000 行检查一次 `ctx.Done()`，超时立即关闭文件句柄。 |
| **形态 B：数据库** | 1. 仅使用只读 DB 账号，凭据存代理本机 `0600` 配置文件；<br>2. 仅允许单条静态参数化 SQL（Prepared Statement）：`WHERE device_id = ? AND ts >= ? AND ts <= ? [AND level = ?] [AND instr(msg, ?) > 0] ORDER BY ts DESC LIMIT ?`（传入 `limit + 1`）；<br>3. 严禁拼接 SQL、严禁 `REGEXP`/`RLIKE`；连接池独立（max 4）并强制设置会话级 `statement_timeout` 为剩余预算时间。 |
| **形态 C：存量日志系统（ES/Loki/CH）** | 1. 只读 API Token 仅存于代理本机；<br>2. 由代理代码构造固定 JSON DSL（强制 `range`、`term(device)`、`match_phrase(keyword)`、`size = limit + 1`、`timeout`），绝不透传原始查询串或正则语法。 |

### 5.3 网关限流、并发控制与三态熔断（FR-5.2 / FR-5.5 / FR-5.6）

- **按 Agent 限流与并发控制**：网关内存为每个 `agent_id` 维护独立令牌桶（`qps`, `burst`）和并发信号量（`max_concurrency`）；同时为每个下游系统维护全局并发上限兜底（默认与代理 `max_workers` 对齐）。
- **下游独立三态熔断器**：按 `(downstream_system, tool)` 独立维护状态机：
  - `Closed` → 连续失败/超时 ≥ 5 次，或 30s 滚动窗口内失败率 ≥ 50%（且样本数 ≥ 10）→ 切换 `Open`；
  - `Open` → 持续 30s 直接快速失败（HTTP 503，记录审计，不打向下游）→ 到期切换 `Half-Open`；
  - `Half-Open` → **有界探测**：最多只放行 `probe_limit = 2` 个并发请求；全部成功则恢复 `Closed`，任一失败立刻退回 `Open`。
  - 注意：参数错误（400）与权限拒绝（401/403）属于调用方错误，**不计入下游熔断失败统计**。
- **10s 端到端超时预算**：
  - 网关入口设置 `ctx, cancel := context.WithTimeout(req.Context(), tool.Timeout)`（`argus.query` 为 10s）；
  - 转发代理时在 Header 传递 `X-Timeout-Ms: remainingMs - 100`（预留 100ms 序列化与审计回写窗口）；
  - CLI 客户端设置 12s 兜底超时（略大于服务端 10s，确保优先拿到网关返回的结构化超时 JSON）。

### 5.4 写操作分级与幂等键预留（FR-4 / FR-5.4）

本期只落地 L1 只读，但网关在核心数据结构和拦截管线预留以下确定性护栏，避免后续返工：

1. **工具风险等级枚举**：`L1`（只读）、`L2`（低风险写）、`L3`（高风险写）。加载或执行时若发现缺省或未知等级，**自动降级为 `L3` 并默认拒绝**（FR-4.3）。
2. **幂等键协议位**：请求 Header 预留 `Idempotency-Key`（CLI 侧在构造请求时生成一次 UUIDv7，写入重试循环外部，确保同一次操作不重复生成）。本期 L1 仅透传并记入审计字段；L2 落地时在网关启用强校验（缺失即返回退出码 2）并对接幂等结果缓存表。
3. **L3 审批拦截点**：网关管线中显式保留 `ApprovalGate` 判定位置，本期遇到 `L3` 固定返回 `HTTP 403` + `error.class = "needs_human_confirmation"` + 审计留痕；后续接入企业审批流时，只需实现该钩子展示完整脱敏后参数并等待审批单回执。

---

## 6. 审计与可观测设计（FR-6）

### 6.1 结构化审计事件 Schema（正常 + 拒绝全覆盖）

每次请求（包括认证失败、参数超限、越权、限流、熔断、超时、成功）在结束前均生成一条 JSON 审计记录：

```json
{
  "seq": 10482,
  "timestamp": "2026-12-03T10:15:22.246+08:00",
  "trace_id": "tr_01JXYZ9A2B3C4D5E6F",
  "agent_id": "wb-ops-agent-01",
  "delegated_user": "zhangsan",
  "tool": "argus.query",
  "risk_level": "L1",
  "params_digest": "sha256:9f86d081884c7d659a2feaa0c55ad015...",
  "params_summary": {
    "device": "dev-east-01",
    "time_range_sec": 3600,
    "level": "ERROR",
    "limit": 1000
  },
  "idempotency_key": "",
  "decision": "allow",
  "deny_reason": "",
  "downstream": "device-log-srv-01",
  "http_status": 200,
  "exit_code": 0,
  "error_class": "",
  "row_count": 1000,
  "truncated": true,
  "latency_ms": 142,
  "prev_hash": "sha256:a1b2c3...",
  "event_hash": "sha256:d4e5f6..."
}
```

> **隐私与合规**：原始关键词参数不直接明文落盘（避免将注入载荷或敏感查词写入审计），改存 `params_digest`（规范化 JSON 的 SHA-256）+ 非敏感结构摘要 `params_summary`。

### 6.2 防篡改与留存策略（FR-6.3）

- **链式哈希防篡改**：每条审计事件按顺序计算 `event_hash = SHA256(prev_hash || canonical_json_without_event_hash)`，单实例串行追加写入本地 `0640` JSONL 文件（按天/按大小切分，切分时保留跨文件 `prev_hash` 锚点）。提供独立离线校验命令 `argus-gateway audit-verify <file>` 一键检测删改。
- **审计可靠性**：采用同步缓冲刷盘；若本地审计磁盘满或写入失败，网关按 `audit_fail_closed: true` 拒绝放行业务请求，保证无“静默免审计”通道。
- **留存与检索**：通过企业已有日志采集 Agent（Filebeat/Vector）实时采集到现有日志/SIEM 平台实现检索、导出与合规留存（默认 ≥ 180 天，满足《网络安全法》《数据安全法》《个保法》可追溯要求，不自建存储集群）。

### 6.3 监控拓扑与基线偏离告警（FR-6.4）

网关内置 `/metrics` 端点（仅内网运维网段可访问），暴露 Prometheus 标准指标：
- `gateway_requests_total{agent_id, tool, downstream, decision, error_class, exit_code}`
- `gateway_request_duration_ms_bucket{tool, downstream}`（独立拆出网关自身耗时 `gateway_overhead_ms`，用于验收 P99 ≤ 50ms）
- `gateway_inflight_requests{agent_id, downstream}`
- `gateway_circuit_breaker_state{downstream, tool}`（0=Closed, 1=Open, 2=HalfOpen）

直接复用现有 Prometheus + Grafana 绘制 `agent_id -> tool -> downstream` 调用拓扑，并配置基线偏离告警（如 5 分钟内单 Agent 越权拒绝率 > 20%、超时率突增、熔断开启、网关附加延迟 P99 > 50ms）。

---

## 7. WorkBuddy CLI Connector 集成设计（FR-7）

### 7.1 Connector 包结构

```text
argus-cli-connector/
├── connector-meta.json   # Connector 元数据 (type="cli")
├── cli.json              # 安装、版本探针与认证流程声明
├── SKILL.md              # 面向 Agent 的操作契约与防错指引
└── icon.svg              # 图标资源
```

### 7.2 关键配置文件规范

#### `connector-meta.json`

```json
{
  "id": "enterprise-argus",
  "name": "设备日志只读查询",
  "version": "0.1.0",
  "type": "cli",
  "description": "通过受治理访问网关安全只读查询已授权设备的日志",
  "icon": "icon.svg",
  "skill": "SKILL.md",
  "cli": "cli.json"
}
```

#### `cli.json`

```json
{
  "binary": "argus-cli",
  "versionCheck": {
    "command": ["argus-cli", "version", "--json"],
    "minVersion": "0.1.0"
  },
  "install": {
    "darwin": "curl -fsSL https://internal-pkg.corp.local/argus-cli/install.sh | sh",
    "linux": "curl -fsSL https://internal-pkg.corp.local/argus-cli/install.sh | sh"
  },
  "auth": {
    "statusCommand": ["argus-cli", "auth", "status", "--json"],
    "loginCommand": ["argus-cli", "auth", "login"],
    "logoutCommand": ["argus-cli", "auth", "logout"]
  },
  "headless": {
    "env": ["ARGUS_GATEWAY_URL", "ARGUS_AGENT_TOKEN", "ARGUS_USER_TOKEN"]
  }
}
```

### 7.3 `SKILL.md` 核心设计要点

`SKILL.md` 必须简洁、确定、直接服务于 Agent 决策，避免冗长叙述：
1. **能力发现优先**：首次操作前可调用 `argus-cli tools --json` 确认当前可用工具与参数约束。
2. **硬性参数边界**：明确告知 `--start` / `--end` 必须是 RFC3339 且跨度 ≤ 24h、`--limit` ≤ 1000、`--keyword` 仅支持纯文本（禁止传正则或 SQL）。
3. **退出码与恢复策略**：
   - `0`：若 `meta.truncated == true`，明确告知用户结果已截断，必要时分段缩小时间窗再查；
   - `2`：按 `error.hint` 调整参数；
   - `3`：**不要原样重试**，必须缩小时间范围或加上 `--level ERROR`；
   - `4`：停止重试，直接向用户报告权限不足或需审批；
   - `5`：等待 `retry_after_ms` 后最多重试 1 次。
4. **标准调用示例与输出字段说明**（1~2 个精确命令示例）。

### 7.4 CLI 本地凭据管理与 Headless 模式（FR-7.4 / FR-7.5）

- **凭据存储优先级**：
  1. **Headless 环境变量**（仅用于 CI/服务/无头调用）：`ARGUS_AGENT_TOKEN`、`ARGUS_USER_TOKEN`、`ARGUS_GATEWAY_URL`（不落盘）；
  2. **OS Keychain / Keyring**（默认交互端首选：macOS Keychain / Linux Secret Service）；
  3. **降级本地文件**：`~/.config/argus-cli/credentials.json`，强制创建并校验权限 `0600`（若权限过宽则拒绝读取并报错）。
- **绝对不存后端凭据**：CLI 仅持有网关地址 + Agent Token + 短期 User Token，全程零接触日志服务器密码/SSH 密钥/数据库凭据。
- `argus-cli auth logout` 彻底清除 Keyring 条目与本地凭据文件。

---

## 8. 部署、高可用与验收测试矩阵（NFR）

### 8.1 高可用与故障降级（≥ 99.9%）

- **网关层**：部署 ≥ 2 台无状态 `argus-gateway` 实例，前端挂载企业现有内网四层/七层 LB，配置 `/healthz` 健康检查（5s 探测，连续 2 次失败摘除）。单实例故障秒级切换。
- **降级路径**：
  - 采集系统（Filebeat/SIEM）异常：本地审计文件继续落盘并保留 7 天缓冲磁盘空间，不阻塞查询；
  - 网关本地审计磁盘满：触发 `fail-closed` 拒绝新查询并 P1 告警，宁可服务不可用也不允许无审计调用；
  - 日志服务器执行代理异常/过载：网关熔断器 30s 内切 `Open`，保护下游日志服务器免受雪崩。

### 8.2 验收与测试矩阵

| 验收维度 | 测试场景 | 预期结果 |
|---|---|---|
| **功能闭环 (UC-1/UC-6)** | WorkBuddy 通过 Connector 发现工具并调用 `argus-cli query` | 退出码 `0`，返回合法 JSON，延迟正常 |
| **参数护栏 (UC-2)** | ① 跨度 25h；② `limit=1001`；③ 传入未知 flag 或超长 keyword | 网关拒绝，HTTP `400` / 退出码 `2` / `non_retryable` / 审计可查 |
| **越权拦截 (UC-3)** | 查未授权设备、伪造/过期 User JWT、越权调用未授权工具 | 100% 拒绝，HTTP `401/403` / 退出码 `4` / 审计记录完整 |
| **超时控制 (UC-4)** | 代理侧注入 12s 人工延迟 | 10s 到达即终止，返回退出码 `3`、`non_retryable`，网关日志确认 **0 次重试**，代理槽位立刻释放 |
| **截断标记 (UC-5)** | 目标窗口有 1500 条日志，请求 `limit=1000` | 返回 1000 条，`meta.truncated=true`，代理实际仅读取至第 1001 条即停 |
| **凭据零扩散** | 检查 CLI 配置文件、环境变量、`--verbose`、响应体与 WorkBuddy 上下文 | 不含日志服务器 IP/密码/DB 凭据/SSH Key |
| **性能与稳定性 (NFR)** | 对日志服务器持续压测（超过 Agent 限流 & 并发上限） | ① 网关自身附加延迟 P99 ≤ 50ms；② 日志服务器额外 CPU/负载 ≤ 20%（cgroups 实测）；③ 超限流量被 429/熔断兜底 |
| **审计可还原 (FR-6)** | 抽取 1 次成功 + 3 次拒绝调用，使用 `trace_id` 检索并运行哈希链校验 | 全部事件完整记录，离线 `audit-verify` 校验通过，人为改 1 字节即校验失败 |
| **可维护性 (NFR)** | 新增第 2 个只读工具（如 `argus.health`） | 仅修改 `tools.yaml` + `policies.yaml` 并热加载，**零改动网关核心代码** |

---

## 9. 刻意简化清单与演进路线（Ponytail Ceiling）

为避免 v0.1 陷入过度工程，以下能力在本期采用最简可行方案，并明确列出上限与升级触发条件：

| 领域 | 本期方案 | 跳过的重方案 | 当前方案天花板 | 触发升级条件 |
|---|---|---|---|---|
| **限流与并发** | 网关进程内存令牌桶 + 信号量（多实例按 `总配额 / 实例数` 分配） | Redis 分布式限流 | 多实例间存在轻微配额倾斜，非绝对精确全局 QPS | 网关实例数 > 3 或需要毫秒级全局精确配额 |
| **策略引擎** | `policies.yaml` 静态声明 + SIGHUP 热重载 | OPA / 自研策略管理后台 | 策略变更依赖 GitOps/配置发布，无 Web 审批界面 | 接入系统 > 5 个或策略变更频次 > 每日多次 |
| **审计存储与检索** | 本地 Append-only JSONL + 哈希链 + 现有采集 Agent | 自建 ES/ClickHouse 审计集群 | 单机本地按文件串行写入，依赖下游采集做聚合查询 | 网关单实例 QPS > 2000 致本地磁盘 IO 成为瓶颈 |
| **熔断器状态** | 网关进程内存三态状态机 | 分布式共享熔断状态 | 各网关实例独立探测，半开探测总量 = `实例数 × 2` | 网关实例数 > 5 且下游无法承受并发探测 |
| **写操作幂等存储** | 仅预留 `Idempotency-Key` 协议字段与审计记录 | 幂等状态库（SQLite/Redis） | 仅支持 L1 只读，尚无法对 L2 写操作去重 | 接入首个 **L2 低风险写** 工具前必须启用 |
| **L3 审批流** | 管线预留 `ApprovalGate`（默认全拒） | 自研审批系统 / 工单对接 | 无法在线放行 L3 工具 | 接入首个 **L3 高风险写** 场景时对接企业已有审批流 |

### 开放问题默认工程决策（对应需求第 10 节）

1. **幂等键落点**：采用**网关兜底 + 后端协同**——L2 起网关负责强制校验 `Idempotency-Key` 并在短窗口（如 24h）做请求级去重缓存，后端接口在可能的情况下做业务主键幂等，互为双保险。
2. **Agent 身份与 IAM 整合**：优先直接验签企业现有 OIDC/SSO JWT 识别委托用户（零重复造账号体系）；设备级授权映射本期允许用定时同步的静态映射文件过渡，后续再切实时 IAM/CMDB API。
3. **MCP vs CLI 协议定位**：本期以 WorkBuddy CLI Connector 为第一交付形态；由于网关本身已是清晰的无状态 HTTP JSON API，未来若需暴露 MCP，仅需新增一层极薄的 `mcp-bridge` 转发至同一网关，不重复实现安全与审计逻辑。
4. **L3 审批归属**：复用企业现有审批通道（企微/飞书/工单平台），网关只做审批状态机与完整参数快照存证，不自研前端审批系统。
