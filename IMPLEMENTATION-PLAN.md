# 设备日志只读查询 CLI —— 实施方案 v1.0

- **上游文档**：`DESIGN.md` v0.1、`DESIGN-REVIEW.md`（第二轮评审，10 P0 / 44 P1）
- **本文定位**：把评审结论转成可排期、可交付、可验收的工程执行方案。**只写"怎么做"和"怎么判定做完了"，不重复设计论证。**
- **交付形态**：Go 单仓三二进制（`argus-cli` / `argus-gateway` / `argus-executor`）+ Connector 发布包
- **首发范围**：`argus.query` 单工具、L1 只读、单日志服务器

---

## 0. 一页纸总览

| 维度 | 内容 |
|---|---|
| **建设目标** | Agent 经 WorkBuddy Connector 以零后端凭据方式只读查询已授权设备日志，全程可审计、可追溯、不可越权 |
| **不做什么（v1.0 明确排除）** | L2/L3 写操作、审批流、多日志服务器、ES/Loki 适配器、MCP 协议、Web 管理界面、分布式限流 |
| **工程主线** | **契约先行**：M0 冻结四份契约（CLI 对外 / 网关 API / executor 内部 / 错误码），此后并行开发三端 |
| **规模粗估** | 32 人日（不含安全评审与灰度观察期），关键路径 M0→M2→M3→M5 |
| **交付节奏** | M0 契约冻结 → M1/M2 并行 → M3 网关 → M4 加固 → M5 验收 → M6 灰度 |
| **验收口径** | 18 条可执行验收项（AC-01~AC-18），每条给出命令、判定标准、证据留档方式 |
| **最大风险** | 日志规模与格式未实测（阻塞参数定标）、CMDB 授权数据缺失（阻塞推广） |

---

## 1. 开工前置条件（M0 之前必须关闭，否则阻塞）

这些不是"以后再说"的事项，是决定实现路径的输入。缺任何一项，对应模块无法定稿。

| 编号 | 前置项 | 为什么阻塞 | 责任方 | 关闭标准 |
|---|---|---|---|---|
| **PRE-1** | **日志形态与切分方式实测** | 样本 `日志/l.log` 是单文件无日期，评审已指出"按文件名日期裁剪"在真实形态下可能失效。是单文件追加还是 logrotate 按天切分，决定适配器是"首末行探测"还是"文件名裁剪+二分" | 运维 | 提供目标服务器 `ls -l /var/log/devices/` 与 7 天文件清单 |
| **PRE-2** | **日志规模实测** | `max_scan_bytes` / `max_time_range_hours` / `timeout_ms` 三者必须由实测数据反推，否则护栏组合自相矛盾（评审 A6） | 运维 | 单设备日增量、单行长度 P50/P99、日行数，连续 7 天 |
| **PRE-3** | **CMDB 授权数据源确认** | 决定 `group→devices` 是静态配置还是同步产物（评审 A4），影响 policy 模块接口 | IT 资产 | 明确数据源（API / 导出文件）、更新频率、字段格式 |
| **PRE-4** | **IdP JWT 能力确认** | 是否可直接下发 `device_scopes` 声明，决定 §3.1 的"过渡降级"是否启用 | IAM | 提供一份真实 JWT 样例（脱敏）+ JWKS 地址 |
| **PRE-5** | **私有 CA 与证书签发流程** | mTLS 是边界 2 的唯一凭据，证书签发/轮换无流程则无法部署 | 安全 | CA 签发通道可用，证书有效期与轮换责任人明确 |
| **PRE-6** | **日志服务器内核与 cgroups 版本** | `cgroups v2` 与 `IOSchedulingClass=idle` 需要内核支持，决定 §5.1 是否可落地 | 运维 | `uname -r` + `stat -fc %T /sys/fs/cgroup` 输出 |
| **PRE-7** | **Agent 分发通道** | 评审 A8 指出的"第一公里"：二进制如何到 Agent 主机、配置如何下发 | 平台 | 包仓库地址 + 安装脚本 + 配置模板 |

> **执行要求**：PRE-1/2/6 由运维在 M0 第一周内提供，PRE-3/4/5 由对应方在 M0 结束前提供。**PRE-1/2 未关闭，M2 不得启动。**

---

## 2. 架构定稿

### 2.1 修订后的组件拓扑

与 `DESIGN.md` §1.1 相比，只改三处（均为评审 P0 的直接后果）：

```text
+------------------------------------------------------------------+
| Agent 运行环境（不可信）                                            |
|  argus-cli CLI  ── mTLS(客户端证书) + Bearer(短TTL) ──┐            |
|  · invoke 通用入口（新增，P0-1）                       │            |
|  · 凭据：env / Keychain（禁止明文长期 token，P0-3）     │            |
+───────────────────────────────────────────────────────|──────────+
                          [边界 1: HTTPS + mTLS + 短TTL Token + User JWT]
                                                        v
+------------------------------------------------------------------+
| argus-gateway ×2（无状态）                                        |
|  AuthN → AuthZ粗 → 契约校验 → AuthZ细 → 防护 → 转发 → 脱敏 → 审计   |
|                              （顺序按 P0-6 调整）                  │
|  · limits 随请求下发 ─────────────────────────────────────────────┤
+───────────────────────────────────────────────────────|──────────+
                          [边界 2: 内网 mTLS，仅放行网关证书]
                                                        v
+------------------------------------------------------------------+
| argus-executor（日志服务器，不改存储）                                 |
|  · POST /internal/v1/execute（新增，P0-2）                         |
|  · 文本适配器：解析契约 + 字节预算 + 游标 + 映射表查表（P0-7/8）      |
|  · cgroups v2 硬隔离 + 有界 Worker Pool                            |
+------------------------------------------------------------------+
```

**三处关键改动**

1. **CLI 增加 mTLS 客户端证书**，与 Bearer Token 联合校验（P0-3）。凭据不再"仅字符串"，重放失效。
2. **网关向 executor 下发 `limits`**（P0-2）。executor 不读 `tools.yaml`，配置单一事实源。
3. **管线顺序调整**（P0-6）。授权粗判前置于参数校验，未注册/无权工具同构响应。

### 2.2 架构决策记录（ADR）

每一条对应一个评审阻断项，作为后续开发与验收的依据。

| ADR | 决策 | 对应评审 | 影响面 |
|---|---|---|---|
| **ADR-1** | 新增 `argus-cli invoke <tool> --arg k=v` 通用入口；`query` 降级为语法糖 | P0-1 | CLI 命令层、`tools --json` schema |
| **ADR-2** | executor 端点定为 `POST /internal/v1/execute`；`limits` 由网关下发；拆 `backend.system` 与 `backend.executor_endpoint` | P0-2 | 配置 schema、网关转发、executor 服务端 |
| **ADR-3** | 凭据 = mTLS 客户端证书 + 短 TTL Token（≤24h）联合校验；**删除 `credentials.json` 存 agent_token 的降级路径** | P0-3 | CLI 凭据层、网关 AuthN、分发流程 |
| **ADR-4** | 错误码 9 类，`error.class` 与 `exit_code` **1:1 绑定**；`errors.json` 为唯一事实源，CI 校验四处一致 | P0-4 | contract 包、CLI、网关、文档、SKILL.md |
| **ADR-5** | 结果默认 `order=asc`；`meta` 增加 `truncated_side` / `next_cursor`；游标为 `(file_id, byte_offset, ts, line_no)` 复合键 | P0-5 | executor 适配器、网关透传、CLI 参数 |
| **ADR-6** | 管线顺序：AuthN → AuthZ粗 → 契约 → AuthZ细 → 防护；未注册与无权工具**同构响应** | P0-6 | 网关 pipeline、错误码 |
| **ADR-7** | 日志行解析契约固定 5 段；`level` 字段级等值匹配；`keyword` 默认作用域 `message`；超长行/非法行按策略处理 | P0-7 | executor 适配器、查询语义 |
| **ADR-8** | `device` 正则收紧为 `^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$`；device→路径**查映射表，禁止拼接** | P0-8 | 配置 schema、safepath 模块 |
| **ADR-9** | 审计事件增加 `instance_id`，`seq` 改复合键；链按实例独立；head hash 定期外发；磁盘水位双阈值 | P0-9 | 审计模块、`audit-verify`、部署 |
| **ADR-10** | 拆 `max_inflight_total` / `max_inflight_per_instance`；**代理满载 503 与超时 504 不计入熔断** | P0-10 | 限流模块、熔断模块、指标 |
| **ADR-11** | 用 `max_scan_bytes` 做**前置拒绝**（`exit 2 / QUERY_TOO_BROAD`），替代"靠超时兜底" | A6 | executor 适配器、错误码、SKILL.md |
| **ADR-12** | 护栏参数单一事实源 = `tools.yaml`；CLI 通过 `tools --json` 拉取并缓存（TTL 10min） | A3 | CLI 校验层、网关 registry |

### 2.3 代码结构（M0 产出骨架）

```text
argus/
├── cmd/
│   ├── argus-cli/main.go            # CLI 入口（薄，仅装配）
│   ├── argus-gateway/main.go
│   └── argus-executor/main.go
├── internal/
│   ├── contract/                    # 三端共享，禁止反向依赖
│   │   ├── envelope.go              # 信封 v2 结构体
│   │   ├── errors.go                # 由 errors.json 生成
│   │   ├── errors.json              # 错误码唯一事实源（embed）
│   │   ├── tool.go                  # 工具契约结构体
│   │   └── version.go               # 契约版本常量
│   ├── cli/
│   │   ├── root.go                  # 命令分发、全局 flag、退出码映射
│   │   ├── cmd_invoke.go            # ADR-1 通用入口
│   │   ├── cmd_query.go             # 语法糖，转 invoke
│   │   ├── cmd_auth.go              # login/status/refresh/logout
│   │   ├── cmd_tools.go
│   │   ├── cmd_version.go
│   │   ├── credential/              # env → keyring（无 file 降级，ADR-3）
│   │   ├── transport/               # mTLS client、超时、重试策略
│   │   └── render/                  # compact / pretty，流式编码
│   ├── gateway/
│   │   ├── pipeline/                # 有序中间件链（ADR-6）
│   │   ├── registry/                # tools.yaml 加载 + 热重载
│   │   ├── policy/                  # policies.yaml、交集计算、时间窗
│   │   ├── guardrail/               # 令牌桶、信号量、三态熔断
│   │   ├── redact/                  # redaction.yaml
│   │   ├── audit/                   # 链、写盘、水位、verify 子命令
│   │   ├── metrics/
│   │   └── admin/                   # /healthz /readyz /metrics
│   └── executor/
│       ├── server/                  # mTLS、Worker Pool、取消传播
│       ├── adapter/                 # LogReader 接口
│       ├── adapter/textlog/         # 解析器、扫描器、游标、字节预算
│       └── safepath/                # 映射表 + base_dir 校验
├── configs/
│   ├── tools.yaml
│   ├── policies.yaml
│   └── redaction.yaml
├── connector/
│   ├── connector-meta.json
│   ├── cli.json
│   ├── SKILL.md
│   └── icon.svg
├── testdata/
│   ├── logs/                        # 见 §5.2 夹具清单
│   └── golden/                      # 信封 golden 文件
└── Makefile                         # build / test / contract-check / e2e / bench
```

**依赖方向硬约束**（`make lint` 检查）：`cmd/* → internal/*`；`internal/{cli,gateway,executor} → contract`；`contract` 不依赖任何 internal 包。

---

## 3. 契约定稿（M0 核心产出）

四份契约是并行开发的前提。**M0 未冻结，M1/M2/M3 不得启动。**

### 3.1 契约一：CLI 对外契约

#### 命令集

| 命令 | 说明 | 备注 |
|---|---|---|
| `argus-cli version --json` | `{version, contract_version, min_supported_contract}` | 供 `cli.json` 探针 |
| `argus-cli auth login [--gateway URL]` | 交互登录（mTLS 证书 + OIDC device flow） | headless 下幂等 no-op |
| `argus-cli auth status --json` | `{authenticated, mode, agent_id, user, expires_at, gateway, devices}` | 绝不输出明文 token |
| `argus-cli auth refresh` | 刷新 user token（评审 B2） | 无 refresh token 时 exit 4 |
| `argus-cli auth logout` | 清除 Keychain + 证书缓存 | |
| `argus-cli tools --json` | 工具列表 + `params_schema` + 可查 group/设备 | 能力发现唯一入口 |
| **`argus-cli invoke <tool> --arg k=v`** | **通用调用（ADR-1）** | 新增 |
| `argus-cli query --device ...` | `invoke argus.query` 的糖 | 降级为糖 |

#### 全局与查询 flag

```text
全局：--json(兼容别名) --pretty --trace-id --timeout --verbose(stderr,人用) --dry-run
query 核心（v1.0 必交付）：
  --device <id>        可重复，≤10
  --start / --end      RFC3339 带时区
  --level <L[,L]>      多选，OR，精确匹配
  --keyword <text>     可重复，AND，作用域=message
  --limit <N>          ≤1000
  --order asc|desc     默认 asc
  --cursor <token>     与 --start 互斥
query 增量（v1.0 交付，优先级次于核心）：
  --since <1h|30m>  --last <dur>   相对时间糖（CLI 本地换算）
  --device-group <name>
  --min-level <L>                  阈值语义（WARN 及以上）
  --source <name>                  可重复
  --exclude <text>                 可重复，NOT AND
  --keyword-scope message|line
  --include-raw                    需额外权限，默认关闭
```

#### 退出码（ADR-4，与 `errors.json` 强一致）

| exit | class | 含义 | Agent 动作 | 重试 |
|---:|---|---|---|---|
| 0 | `ok` | 成功 | 读 `meta.truncated_side` 决定续查 | — |
| 1 | `local_error` | 本地环境问题（网络/TLS/配置权限/Keyring/IO） | 修环境或报告用户 | 否 |
| 2 | `invalid_argument` | 参数非法、`QUERY_TOO_BROAD` | 按 `error.errors[]` 修正 | 否 |
| 3 | `timeout` | 网关 10s / CLI 12s / 下游取消 | 缩范围，禁原样重试 | 否 |
| 4 | `reauth_required` | token 过期/无效/吊销 | `auth refresh` 后**可重试 1 次** | 刷新后是 |
| 5 | `forbidden` | 设备/工具未授权、超时间窗 | 停止，告知用户找管理员 | 否 |
| 6 | `retryable` | 429/502/503（限流/熔断/满载） | 按 `retry_after_ms` 退避，≤1 次 | 是 |
| 7 | `not_found` | 工具未注册/禁用、设备不存在、格式不支持、契约版本不兼容 | 核对名称与版本 | 否 |
| 8 | `needs_approval` | L3 审批（**v1.0 保留不启用**） | — | — |

### 3.2 契约二：网关 HTTP API

```http
# 调用
POST /v1/tools/{tool}:invoke
Authorization: Bearer <agent_token>
X-Delegated-User-Token: <jwt>
X-Trace-ID: tr_<ulid>
X-Contract-Version: 1
Idempotency-Key: <uuidv7>          # 可选，L1 仅透传记审计
Content-Type: application/json

# 能力发现
GET  /v1/tools                     # 同上三个身份 Header

# 运维
GET  /v1/healthz                   # liveness：进程存活
GET  /v1/readyz                    # readiness：配置已加载 + 审计可写 + 下游未全熔断
GET  /metrics                      # 仅内网运维网段
```

**注意**：路径用 `{tool}:invoke` 而非 `{tool}/invoke`，避免工具名中的 `.` 被网关/CDN 规范化（评审 F11）。

### 3.3 契约三：executor 内部 API（ADR-2）

```http
POST /internal/v1/execute
# mTLS: 客户端证书 CN=argus-gateway，服务端 SAN=IP:<log_host_ip>
X-Trace-ID: tr_<ulid>
X-Timeout-Ms: 9900
Content-Type: application/json
```

请求体：

```json
{
  "trace_id": "tr_01JXYZ",
  "tool": "argus.query",
  "params": {
    "device": ["dev-east-01"],
    "start": "2026-12-03T00:00:00+08:00",
    "end": "2026-12-03T12:00:00+08:00",
    "level": ["ERROR", "FATAL"],
    "keyword": ["link"],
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

成功响应：

```json
{
  "items": [
    { "ts": "...", "level": "ERROR", "device": "dev-east-01",
      "source": "eth0-driver", "message": "...", "line_no": 12345 }
  ],
  "stats": {
    "scanned_lines": 1500000,
    "scanned_bytes": 412000000,
    "parse_errors": 3,
    "truncated_side": "tail",
    "next_cursor": "eyJmIjoibC5sb2ciLCJvIjo0MTIwMDAwMDAsInQiOiIuLi4iLCJsIjoxMjM0NX0"
  },
  "data_freshness_ts": "2026-12-03T12:00:00.003+08:00"
}
```

错误映射表（网关侧实现，必须逐条写单测）：

| executor 返回 | 网关 exit | 计入熔断 |
|---|---:|---|
| `400 QUERY_TOO_BROAD` | 2 | 否 |
| `400 PARAM_INVALID` | 2 | 否 |
| `404 DEVICE_NOT_FOUND` / `LOG_SOURCE_UNAVAILABLE` | 7 | 否 |
| `409 LOG_FORMAT_UNSUPPORTED` | 7 | 否 |
| `408` / `504` / `CANCELLED` | 3 | **否**（ADR-10） |
| `429` / `503 CONCURRENCY_LIMITED` | 6 | **否**（ADR-10） |
| `500` / 连接失败 | 6 | 是 |

### 3.4 契约四：响应信封 v2

```go
// internal/contract/envelope.go
type Envelope struct {
    SchemaVersion string     `json:"schema_version"` // 固定 "1"
    OK            bool       `json:"ok"`
    TraceID       string     `json:"trace_id"`
    Tool          string     `json:"tool"`
    Data          *QueryData `json:"data"`   // 与 Error 互斥，未用时为 null
    Meta          *Meta      `json:"meta"`
    Error         *ErrorBody `json:"error"`
}

type QueryData struct {
    Device []string `json:"device"`          // 多设备时为数组
    Items  []Item   `json:"items"`           // 空结果时为 []，绝不为 null
}

type Item struct {
    TS      string `json:"ts"`               // 统一 +08:00
    Level   string `json:"level"`
    Device  string `json:"device"`
    Source  string `json:"source"`
    Message string `json:"message"`
    LineNo  int64  `json:"line_no"`
    Raw     string `json:"raw,omitempty"`    // 仅 --include-raw
    Encoding string `json:"message_encoding,omitempty"` // "base64" 时表示非 UTF-8 回退
}

type Meta struct {
    Count           int       `json:"count"`            // = len(Items)，明确语义
    Limit           int       `json:"limit"`
    Order           string    `json:"order"`            // asc | desc
    Truncated       bool      `json:"truncated"`
    TruncatedSide   string    `json:"truncated_side"`   // tail | head | ""
    NextCursor      string    `json:"next_cursor"`
    ScannedLines    int64     `json:"scanned_lines"`
    ScannedBytes    int64     `json:"scanned_bytes"`
    ParseErrors     int       `json:"parse_errors"`
    DataFreshnessTS string    `json:"data_freshness_ts"`
    Redaction       Redaction `json:"redaction"`
    LatencyMS       int       `json:"latency_ms"`
    UpstreamMS      int       `json:"upstream_ms"`
    GatewayMS       int       `json:"gateway_ms"`
}

type Redaction struct {
    Hits  int      `json:"hits"`
    Rules []string `json:"rules"`   // 命中的规则名，去重
}

type ErrorBody struct {
    Code         string      `json:"code"`          // 来自 errors.json
    Class        string      `json:"class"`         // 与 exit_code 1:1
    ExitCode     int         `json:"exit_code"`
    Message      string      `json:"message"`       // 面向人的简述，不含 CLI flag 名
    Errors       []FieldErr  `json:"errors"`        // 结构化约束，供 CLI 渲染 hint
    RetryAfterMS *int        `json:"retry_after_ms"`
}

type FieldErr struct {
    Field      string         `json:"field"`
    Code       string         `json:"code"`
    Constraint map[string]any `json:"constraint"`
    Actual     map[string]any `json:"actual"`
}
```

**硬约束（`make contract-check` 校验）**

1. `errors.json` 中每个 code 的 `class`/`exit_code` 与 §3.1 表完全一致。
2. `DESIGN-REVIEW.md` 附录 A 与 `SKILL.md` 引用的 code 集合 == `errors.json` 键集合。
3. `testdata/golden/*.json` 能被 `Envelope` 反序列化且 `schema_version == "1"`。
4. 任何 `Data != nil` 的信封必须 `Error == nil`，反之亦然。

### 3.5 配置 schema 变更（相对 DESIGN.md）

```yaml
# configs/tools.yaml（关键差异已标注）
tools:
  - name: "argus.query"
    version: "1.0"
    risk_level: "L1"
    enabled: true                      # 新增：本期不启用的工具显式标记，返回 TOOL_DISABLED
    backend:
      system: "device-log-srv-01"      # 改：仅审计/指标标签，无地址语义
      executor_endpoint: "https://10.20.1.15:9443/internal/v1/execute"   # 改：明确指向 executor
      required_backend_perm: "argus-cli:read"
    limits:
      timeout_ms: 10000
      max_time_range_hours: 24
      max_limit: 1000
      default_limit: 100
      max_scan_bytes: 536870912        # 新增（ADR-11）：字节预算，超限 → QUERY_TOO_BROAD
      max_lines: 2000000               # 新增：行数预算
      max_parse_error_ratio: 0.10      # 新增：格式错配熔断
    params_schema:
      device:
        type: "string_set"             # 改：支持多设备
        required: true
        max_items: 10
        pattern: "^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$"   # 改（ADR-8）：禁点、禁首尾连字符
      start: { type: "rfc3339", required: true }
      end:   { type: "rfc3339", required: true }
      level: { type: "enum_set", required: false,
               values: ["DEBUG","INFO","WARN","ERROR","FATAL"] }
      min_level: { type: "enum", required: false,
                   values: ["DEBUG","INFO","WARN","ERROR","FATAL"] }
      keyword: { type: "plain_text_set", required: false, max_items: 5, max_len: 128 }
      keyword_scope: { type: "enum", required: false, values: ["message","line"],
                       default: "message" }
      exclude: { type: "plain_text_set", required: false, max_items: 5, max_len: 128 }
      source:  { type: "string_set", required: false, max_items: 5,
                 pattern: "^[a-z0-9][a-z0-9-]{0,31}$" }
      limit:   { type: "int", required: false, min: 1, max: 1000, default: 100 }
      order:   { type: "enum", required: false, values: ["asc","desc"], default: "asc" }
      cursor:  { type: "opaque", required: false, max_len: 512 }
    redaction_profile: "default-log"

# configs/gateway.yaml（新增文件，承载评审 A1/A2/P0-10 的部署参数）
gateway:
  contract_version: 1
  instances: 2                       # 部署时显式给出，不做"自动均分"假设
  max_inflight_total: 4              # 集群总并发，必须 <= executor.max_workers
  max_inflight_per_instance: 2
  timeout_ms: 10000
  timeout_reserve_ms: 100
  audit:
    fail_closed: true
    disk_watermark_warn: 0.80
    disk_watermark_reject: 0.95
    hash_anchor_interval_sec: 60     # head hash 外发间隔
```

---

## 4. 开发计划

### 4.1 里程碑与任务拆解

规模标注：S ≤ 1 人日，M = 2~3 人日，L = 4~5 人日。人日为粗估，用于排期排序而非承诺。

#### M0 契约冻结（3 人日，阻塞后续全部）

| 任务 | 内容 | 规模 | DoD |
|---|---|---|---|
| T0.1 | `internal/contract` 包：信封 v2、`errors.json` + 代码生成、契约版本常量 | M | `go test ./internal/contract` 绿；golden 反序列化通过 |
| T0.2 | `errors.json` 全量落地（9 exit / 35 code），含 class 与 exit 映射 | S | `make contract-check` 绿（含文档一致性） |
| T0.3 | 目录骨架 + Makefile（`build/test/contract-check/e2e/bench/lint`） | S | `make build` 产出三个二进制（空实现可运行 `version`） |
| T0.4 | 三份配置 schema + 示例文件 + 加载器单测 | M | 非法配置加载即失败且错误信息可定位到行 |
| T0.5 | `testdata/logs` 夹具集（见 §5.2）+ golden 信封 | M | 夹具可被 `go test` 引用；golden 与契约一致 |

> **M0 出口评审**：契约四方（CLI / 网关 / executor / Connector）负责人签字。此后契约变更需走 CR 流程并同步四处。

#### M1 CLI（5 人日，与 M2 并行）

| 任务 | 内容 | 规模 | DoD |
|---|---|---|---|
| T1.1 | 命令分发 + 全局 flag + **退出码映射层**（单一出口，禁止各处 `os.Exit`） | M | 未知 flag → exit 2 + 合法 JSON；无 stderr 噪声 |
| T1.2 | 凭据层：env → Keychain，**无明文文件降级**（ADR-3）；权限校验 | M | `auth status` 正确反映来源；env 存在时不读 Keychain |
| T1.3 | transport：mTLS client、12s 兜底、`X-Trace-ID` 本地生成、重试策略（仅 exit 6 且 ≤1 次） | M | 单测覆盖：超时/证书错误/重试次数上限 |
| T1.4 | `invoke` + `query` 糖；本地预校验基于 `tools --json` 缓存（ADR-12） | L | 缓存过期回源；本地校验失败不发起请求 |
| T1.5 | render：流式 compact JSON（`json.Encoder`）、`--pretty`、stdout 单行保证 | S | 100 次调用 stdout 恒 1 行；无前缀/进度 |
| T1.6 | `auth refresh`、headless 幂等 no-op、`--dry-run`、`--trace-id` | M | headless 下 `auth login` 立即 exit 0 |

#### M2 executor 文本适配器（6 人日，依赖 PRE-1/2）

| 任务 | 内容 | 规模 | DoD |
|---|---|---|---|
| T2.1 | mTLS server + 有界 Worker Pool（满载立即 503，不排队）+ 取消传播 | M | 并发打满 → 503 且槽位及时释放 |
| T2.2 | **解析器**（ADR-7）：固定 5 段、时间归一化、字段级 level 匹配、非法行计数 | L | 对 `basic/fatal/malformed` 夹具全部通过；level 不误匹配 message |
| T2.3 | 扫描器：`bufio.Reader` + 单行 1MB 上限 + 字节预算 + 行数预算 + 游标续读 | L | `longline` 夹具不失败；游标续读无重无漏 |
| T2.4 | `safepath`：device→路径**查表**、base_dir 校验、12 个穿越 payload 全拒 | M | 单测 + 集成测试全拒 |
| T2.5 | 文件级快速跳过：首末行时间戳探测（单文件形态）/ 文件名日期（切分形态） | M | 窗口外文件 0 字节读取（strace 验证） |
| T2.6 | 错误分类输出（`QUERY_TOO_BROAD`/`LOG_FORMAT_UNSUPPORTED` 等） | S | 与 §3.3 映射表一致 |

#### M3 网关（8 人日，依赖 M0；可与 M2 并行开发，联调需 M2）

| 任务 | 内容 | 规模 | DoD |
|---|---|---|---|
| T3.1 | 管线框架 + **顺序固化**（ADR-6）+ 短路与审计钩子 | M | 顺序单测：越权请求不触发参数校验 |
| T3.2 | AuthN：mTLS 校验 + Token 哈希比对 + JWT 验签（JWKS 缓存）+ 同构拒绝 | L | 过期 JWT → exit 4；伪造 → exit 4；耗时差 < 5ms |
| T3.3 | registry + policy：加载、SIGHUP 热重载、全量校验失败保留旧配置、交集计算、时间窗 | L | 非法配置热加载 → 旧配置生效 + 告警 |
| T3.4 | 契约校验：`params_schema` 通用校验器（复用 CLI 同一实现，避免双写） | M | 与 CLI 校验结果一致性测试 |
| T3.5 | guardrail：令牌桶 + 信号量（总/每实例）+ 三态熔断（504/503 不计入） | L | 熔断状态机单测覆盖 8 条转移 |
| T3.6 | 转发：`limits` 下发、剩余超时计算（负数保护）、错误映射 | M | 映射表单测逐条覆盖 |
| T3.7 | 脱敏：规则加载、顺序执行、命中计数、ReDoS 防护（长度前置） | M | golden 回归：样本中 5 类敏感字段全脱敏 |
| T3.8 | 审计：复合 `seq`、实例链、水位双阈值、`audit-verify` 子命令 | L | 双实例链独立验证通过 |
| T3.9 | metrics + `/healthz` + `/readyz` | S | readiness 在下游全熔断时返回 503 |

#### M4 加固（4 人日）

| 任务 | 内容 | 规模 | DoD |
|---|---|---|---|
| T4.1 | 审计链多实例验证 + head hash 外发 | M | 删 1 条即检出（AC-09） |
| T4.2 | 并发容量定标（基于 PRE-2 实测）+ 熔断阈值调参 | M | 8 并发打 2 实例，熔断不打开 |
| T4.3 | 安全测试修复（穿越/注入/ReDoS/凭据扫描） | M | 安全用例全绿 |
| T4.4 | SKILL.md 定稿（含 `truncated_side` 判读、`--min-level` 纠正、`invoke` 用法） | S | 与 `errors.json` 一致 |

#### M5 联调与验收（4 人日）

| 任务 | 内容 | 规模 | DoD |
|---|---|---|---|
| T5.1 | E2E：CLI 二进制 × 真网关 × 真 executor | M | AC-01~AC-18 全绿 |
| T5.2 | 性能：1GB/5GB 夹具 P50/P99、字节预算触发点 | M | 达到 §6.3 SLO |
| T5.3 | 混沌：延迟注入、kill executor、审计盘满、非法热加载、时钟偏移 | M | 全部按预期降级，无静默失败 |
| T5.4 | 验收报告 + 证据归档 | S | 见 §6.4 |

#### M6 灰度上线（2 人日）

| 任务 | 内容 | 规模 | DoD |
|---|---|---|---|
| T6.1 | 部署 2 网关 + 1 executor，证书签发，配置 GitOps | M | `/readyz` 全绿 |
| T6.2 | 灰度：1 agent + 1 用户，观察 3 天 | S | 无 P1 告警，成功率 ≥ 99% |
| T6.3 | 全量放开 + 值班手册 | S | 告警规则生效 |

### 4.2 关键路径与并行度

```text
PRE-1/2 ──┐
          ├─→ M2(6d) ──┐
M0(3d) ───┼─→ M1(5d) ──┼─→ M5(4d) ─→ M6(2d)
          └─→ M3(8d) ──┘        ↑
                    M4(4d) ─────┘
```

- **并行**：M1（CLI）与 M2（executor）与 M3（网关）在 M0 冻结后可三线并行，前提是三人各有契约文档即可开工。
- **关键路径**：`M0 → M2 → M5`。M2 因依赖 PRE-1/2 实测数据，是最大不确定项，应最早启动前置调研。
- **人力假设**：2 名 Go 工程师（1 人主 CLI+网关，1 人主 executor）+ 0.5 名测试。若单人串行，总量不变但周期约翻倍。

### 4.3 编码规约（避免评审中的同类问题复发）

| 规约 | 对应评审项 | 落地方式 |
|---|---|---|
| 所有错误必须经 `contract.NewError(code)` 构造，禁止裸 `fmt.Errorf` 出网关 | P0-4 | `go vet` 自定义分析器 |
| 退出码只在 `cmd/argus-cli` 单点 `os.Exit` | P0-4 | lint 规则：`internal/**` 禁止 import `os` 的 `Exit` |
| 日志行匹配禁止 `regexp`，仅 `bytes.Contains` / 字段比较 | §5.2 原则 | lint 规则：`internal/executor/adapter/**` 禁止 import `regexp` |
| 路径拼接禁止 `filepath.Join(base, userInput)` | P0-8 | lint 规则 + code review checklist |
| 所有面向 Agent 的字符串（message/hint）禁止出现 `--flag` 形式 | D3 | 单测断言：error 序列化后不含 `--` |
| stdout 写入仅限 `render` 包 | E6 | lint 规则 |

---

## 5. 测试方案

### 5.1 分层测试策略

| 层级 | 范围 | 工具 | 覆盖目标 | 执行时机 |
|---|---|---|---|---|
| **L1 单元** | 解析器、游标、校验器、策略交集、时间窗、令牌桶、熔断、脱敏、错误映射 | `go test` table-driven | 行覆盖 ≥ 80%，核心包 ≥ 90% | 每次提交 |
| **L2 契约** | 信封 golden、`errors.json` 一致性、配置 schema | `go test` + `make contract-check` | 100% 契约字段有 golden | 每次提交 + CI |
| **L3 集成** | 网关 + executor（compose），真实夹具日志 | `testcontainers` / compose | 主路径 + 全部错误分支 | 每次 PR |
| **L4 E2E** | 真 `argus-cli` 二进制 × 全链路 | shell + Go test | AC-01~AC-18 | 每日 + 发版前 |
| **L5 安全** | 穿越/注入/ReDoS/越权探测/凭据扫描 | 自建 payload 集 | 全部 payload 被拒 | 每日 + 发版前 |
| **L6 性能** | 1GB/5GB 夹具、并发打满 | `go test -bench` + `k6` | 见 §6.3 | 发版前 |
| **L7 混沌** | 延迟/崩溃/盘满/配置非法/时钟偏移 | 脚本注入 | 全部优雅降级 | 发版前 |

### 5.2 测试夹具清单（M0 产出）

以真实样本 `日志/l.log` 为基线派生，全部纳入 `testdata/logs/`。

| 夹具 | 构造方式 | 用于验证 |
|---|---|---|
| `basic.log` | 原样 64 行 | 主路径、五级别齐全、脱敏 5 类字段 |
| `fatal.log` | 抽取含 FATAL 的片段 | `--level` 精确匹配 vs `--min-level` 阈值语义（AC-07） |
| `same_ms.log` | 合成同毫秒 50 条 | 游标翻页不重不漏（AC-05） |
| `longline.log` | 插入 2MB 单行（base64 块） | 超长行不导致整体失败（AC-11） |
| `malformed.log` | 30% 行格式错误 | `LOG_FORMAT_UNSUPPORTED` 阈值（AC-12） |
| `no_match.log` | 合法但窗口内无命中 | 空结果 ≠ 格式错配（AC-12） |
| `trap.log` | message 内含 "ERROR" 字样的 INFO 行 + 设备名含关键词 | level 误匹配、keyword 作用域（AC-07） |
| `big.log` | 脚本合成 1GB（约 800 万行） | 字节预算、P99、字节预算触发点（AC-16） |
| `tz.log` | 混入 `Z` 与 `-05:00` 时区 | 时间归一化正确性 |

> **夹具纪律**：`trap.log` 与 `fatal.log` 是评审两个具体缺陷的回归锁，**不得删减**。

### 5.3 安全测试用例集

| 类别 | Payload（节选） | 期望 |
|---|---|---|
| 路径穿越 | `..`、`../`、`../../etc/passwd`、`...`、`.-`、`a/../../b`、`%2e%2e` | 全部 exit 2（格式非法）或 exit 7（不存在），无 base_dir 外读取 |
| 注入 | `'; DROP TABLE--`、`${jndi:ldap://}`、`$(id)`、`` `id` ``、`a\x00b` | 作为纯文本处理，不执行、不报错 |
| 正则炸弹 | `(a+)+$`、`a{1000}{1000}` | 不进入正则引擎（仅子串匹配），耗时线性 |
| ReDoS（脱敏层） | 100KB 连续数字串、100KB `Bearer ` 重复 | 脱敏耗时 < 50ms（长度前置生效） |
| 越权探测 | 未注册工具 vs 无权工具；无权设备 vs 不存在设备 | 同 HTTP 状态、同 code、同 message、耗时差 < 5ms（AC-06） |
| 凭据扫描 | 配置目录、`env`、响应体、`--verbose` 输出、进程参数 | 无后端凭据；无明文 agent_token 落盘（AC-13） |
| 超权参数 | `limit=1001`、跨度 25h、11 个 device、`--arg` 注入未知字段 | 全部 exit 2，且 `errors[]` 逐项列出 |

### 5.4 混沌与故障注入清单

| 场景 | 注入方式 | 期望行为 |
|---|---|---|
| executor 延迟 12s | `tc netem` 或代码 sleep | 10s 网关返回 exit 3；**下游仅 1 次请求**（AC-14） |
| executor 进程 kill | `kill -9` | 熔断 30s 内 Open；恢复后 Half-Open 探测成功；全程无 500 |
| 审计盘满 | `fallocate` 占满 | 达 reject 水位后新请求 exit 6；在途请求正常落盘；P1 告警 |
| 配置非法热加载 | 写入坏 yaml 后 SIGHUP | 保留旧配置生效 + 告警，服务不中断 |
| 时钟偏移 | 容器内改时区/时间 | 时间窗判定仍正确（全部归一化 UTC） |
| 网关单实例宕机 | kill 一台 | LB 5s 内摘除，请求无 5xx（AC-18） |

### 5.5 CI 流水线

```text
提交 → lint（含自定义规则） → 单元测试 → 契约一致性检查 → 构建三二进制
     → 集成测试（compose） → 安全用例集 → E2E（main 分支）
     → 性能基线对比（发版分支，超基线 10% 即阻断） → 镜像/产物归档
```

**阻断条件**：lint 失败、单测失败、`contract-check` 失败、安全用例任一失败、性能回退 > 10%。

---

## 6. 验收方案

### 6.1 验收组织

| 角色 | 职责 |
|---|---|
| 开发 | 提供证据（命令输出、metrics 截图、审计片段），执行自测 |
| 测试 | 独立执行 AC 矩阵，不接受"开发口头确认" |
| 安全 | 复核 AC-06/08/09/13 与渗透用例 |
| 运维 | 复核 AC-10/16/18 与部署/回滚流程 |
| 业务方 | 复核 UC-1/UC-3 可用性（能查到该查的、查不到不该查的） |

### 6.2 验收矩阵（AC-01 ~ AC-18）

每条均为**可执行命令 + 客观判定 + 证据留档**，不接受"功能正常"式结论。

| 编号 | 验收项 | 执行方法 | 通过标准 | 对应评审 |
|---|---|---|---|---|
| **AC-01** | 新增工具零改 CLI | 仅在 `tools.yaml` 加 `argus.health`，SIGHUP 热加载，然后 `argus-cli invoke argus.health --arg device=dev-east-01` | exit 0；`git diff --stat` 仅含 2 个 yaml；网关未重启（uptime 连续） | P0-1 |
| **AC-02** | 契约一致性 | `make contract-check` | 通过；故意改 `errors.json` 一个 class 后必须失败 | P0-2/P0-4 |
| **AC-03** | 401 与 403 分离 | ① 用过期 JWT 调用 → ② `auth refresh` → ③ 重试；④ 用未授权设备调用 | ① exit 4 且 `TOKEN_EXPIRED`；③ exit 0；④ exit 5 且 `DEVICE_NOT_AUTHORIZED`，`errors[]` 含 device | P0-4 |
| **AC-04** | 截断方向与续查 | 窗口内 100 条，`--limit 10`，用 `next_cursor` 连续翻页至结束 | 每次 `truncated_side=tail`；合并结果去重后 == 100 条，`line_no` 无重复 | P0-5 |
| **AC-05** | 同毫秒翻页 | `same_ms.log`（同毫秒 50 条），`--limit 20` 翻 3 页 | 合并 50 条，`line_no` 唯一，无遗漏 | P0-5 |
| **AC-06** | 工具存在性不泄露 | 对比"未注册工具"与"已注册但无权工具"的完整响应与耗时 | HTTP 状态相同、`error.code` 相同、message 相同、耗时差 < 5ms | P0-6 |
| **AC-07** | 解析与级别语义 | `--level ERROR` 查 `trap.log`；用 `awk` 独立统计字段级 ERROR 条数 | 返回条数 == awk 统计数；**不含** FATAL 行，**不含** message 内含 "ERROR" 的 INFO 行 | P0-7 / B12 |
| **AC-08** | 路径穿越防护 | 12 个 payload（§5.3）逐个调用；同时 `strace -f -e trace=openat` 抓 executor | 全部 exit 2/7；strace 中无 `base_dir` 之外的 `openat` | P0-8 |
| **AC-09** | 多实例审计链 | 双实例各产生 100 条；① `audit-verify` 全量 ② 删 1 条 ③ 改 1 字节 | ① 通过且两实例 seq 无冲突；② 检出缺失；③ 检出篡改 | P0-9 |
| **AC-10** | 并发容量与熔断隔离 | 8 并发打 2 网关（代理 4 worker）持续 60s | 503 比例符合预期；**熔断状态全程 Closed**（metrics 验证）；无 500 | P0-10 |
| **AC-11** | 超长行 | `longline.log` 正常查询 | exit 0；`parse_errors=1`；其余行正常返回 | P0-7 |
| **AC-12** | 空结果 / 格式错配可区分 | ① `no_match.log` ② `malformed.log` | ① exit 0、`count=0`、`parse_errors=0` ② exit 7、`LOG_FORMAT_UNSUPPORTED` | P0-7 |
| **AC-13** | 凭据零扩散 | 扫描 CLI 配置目录、`env`、响应体、`--verbose`、进程 cmdline、`credentials.json` | 无后端凭据（DB/SSH/日志服务器密码）；`agent_token` 不出现在任何文件；`credentials.json` 不存在或仅含 gateway_url | P0-3 |
| **AC-14** | 超时零重试 | 注入 12s 延迟，抓网关访问日志与 executor 访问日志 | 同一 `trace_id` 在 executor 侧仅 1 条记录；CLI exit 3；耗时 ≈ 10s | §5.3 |
| **AC-15** | 输出确定性 | 连续 100 次成功/失败调用 | 每次 stdout 恰 1 行合法 JSON；stderr 为空；字段顺序固定 | E6 |
| **AC-16** | 字节预算前置拒绝 | 对 `big.log` 请求 24h 全窗口 | exit 2 + `QUERY_TOO_BROAD`，`errors[0].constraint` 含 `max_scan_bytes`；**不出现 exit 3** | A6 / ADR-11 |
| **AC-17** | 护栏单一事实源 | 改 `tools.yaml` 的 `max_limit` 为 500 后 SIGHUP，不重启 CLI，直接查 `--limit 800` | 网关返回 exit 2；CLI 缓存过期（10min）后本地也拒绝 | A3 |
| **AC-18** | 单实例故障 | kill 一台网关，持续压测 | 5s 内 LB 摘除；期间无 5xx（仅少量连接重置）；`/readyz` 正确摘除 | §8.1 |

### 6.3 SLO 与性能验收

| 指标 | 目标 | 测量方式 |
|---|---|---|
| 网关附加延迟 P99 | ≤ 50ms | `gateway_ms` 直方图（排除下游耗时） |
| 查询成功率 | ≥ 99%（排除用户参数错误） | `gateway_requests_total{decision="allow"}` 中 exit 0/3 占比 |
| 端到端 P99（1000 条 / 1 小时窗口） | ≤ 3s | E2E 压测 |
| 日志服务器额外 CPU | ≤ 15%（cgroups 实测） | `systemd-cgtop` 采样 |
| 日志服务器额外负载 | ≤ 20% | `top` 前后对比 |
| 审计写入延迟 P99 | ≤ 5ms | 埋点 |
| 可用性 | ≥ 99.9% | 30 天滚动 |

### 6.4 验收交付物

1. **验收报告**：AC-01~AC-18 逐条结论 + 命令输出 + 时间戳 + 执行人。
2. **证据包**：`evidence/AC-xx/` 目录，含命令、stdout、stderr、metrics 截图、审计片段、strace 输出。
3. **性能报告**：夹具规格、并发模型、P50/P99/P999、资源占用曲线、字节预算触发点。
4. **安全复核单**：payload 集执行结果 + 遗留风险与处置。
5. **运维手册**：部署、证书轮换、配置变更、告警处置、回滚步骤、值班交接。
6. **契约基线**：`errors.json` / `tools.yaml` / `policies.yaml` / 信封 golden 的快照 tag。

---

## 7. 发布与运维

### 7.1 发布策略

| 阶段 | 范围 | 观察期 | 晋级条件 |
|---|---|---|---|
| 内测 | 1 agent + 1 用户 + 3 台设备 | 3 天 | 成功率 ≥ 99%，无 P1 告警，无越权事件 |
| 小范围 | 1 团队（≤10 用户） | 5 天 | 同上 + 无审计断链 + P99 达标 |
| 全量 | 授权范围内全部用户 | — | 业务方确认 |

### 7.2 回滚

| 对象 | 方式 | 前置条件 |
|---|---|---|
| CLI | 版本回退（`cli.json` `minVersion` 允许向下 1 个 minor） | 契约版本未破坏（`X-Contract-Version` 兼容） |
| 网关 | 保留上一版二进制 + 蓝绿切换 | `/readyz` 通过后切流 |
| 配置 | GitOps revert + SIGHUP | 旧配置已通过全量校验 |
| executor | 保留上一版 + systemd 重启 | 无在途长查询（`max_inflight` 归零） |

### 7.3 监控与告警

| 指标 | 告警阈值 | 级别 |
|---|---|---|
| `gateway_requests_total{exit_code!="0"}` 占比 | 5min > 10% | P2 |
| `gateway_overhead_ms` P99 | 5min > 50ms | P2 |
| 越权拒绝率（`exit_code="5"`） | 5min > 20% 单 agent | P1（疑似探测） |
| 超时率（`exit_code="3"`） | 5min > 5% | P1 |
| `circuit_breaker_state` | 任一 = 1（Open） | P1 |
| 审计磁盘使用率 | > 80% / > 95% | P2 / P1 |
| `parse_errors` 比例 | 单查询 > 10% | P2（疑似格式变更） |
| `audit_verify` 定时任务 | 失败 | P1 |

### 7.4 风险登记册

| 编号 | 风险 | 概率 | 影响 | 缓解 |
|---|---|---|---|---|
| R1 | 日志规模超预期，`QUERY_TOO_BROAD` 频发 | 中 | 高 | PRE-2 实测定标；推动 logrotate 按天切分；SKILL.md 引导加 `--source`/`--min-level` |
| R2 | 日志格式不规范，`parse_errors` 高 | 中 | 中 | 上线前 24h 抽样验证；格式错配阈值前置拒绝而非返回空结果 |
| R3 | CMDB 授权数据缺失，用户查不到设备 | 高 | 高 | 上线前批量导入；`tools --json` 明确返回可查范围，避免"查了才知道无权" |
| R4 | JWT 15min 与长任务冲突 | 中 | 中 | `auth refresh` + SKILL.md 12min 约束 + headless 注入约定 |
| R5 | 双实例配置漂移 | 低 | 中 | 配置 `config_hash` 上报 metrics，不一致即告警 |
| R6 | 脱敏误伤正常文本 | 中 | 中 | golden 回归集 + 上线前人工抽样 200 条 |
| R7 | 大窗口查询打开熔断误伤他人 | 中 | 高 | ADR-10：504 不计熔断 + ADR-11 前置拒绝 |
| R8 | 证书轮换窗口导致中断 | 低 | 高 | 双证书并行期 + 轮换演练（纳入 M6） |

---

## 8. 附录

### 8.1 问题 → 决策 → 任务 → 验收 追溯矩阵

| 评审项 | 决策 | 开发任务 | 验收项 |
|---|---|---|---|
| P0-1 配置驱动失效 | ADR-1 | T1.4 | AC-01 |
| P0-2 契约缺失 | ADR-2 | T0.1, T2.6, T3.6 | AC-02 |
| P0-3 凭据模型 | ADR-3 | T1.2, T3.2 | AC-13 |
| P0-4 错误分类 | ADR-4 | T0.2, T1.1, T3.1 | AC-03 |
| P0-5 顺序/截断/游标 | ADR-5 | T1.4, T2.3 | AC-04, AC-05 |
| P0-6 校验顺序泄露 | ADR-6 | T3.1, T3.2 | AC-06 |
| P0-7 解析契约 | ADR-7 | T2.2 | AC-07, AC-11, AC-12 |
| P0-8 device 正则 | ADR-8 | T2.4 | AC-08 |
| P0-9 审计多实例 | ADR-9 | T3.8, T4.1 | AC-09 |
| P0-10 并发容量 | ADR-10 | T3.5, T4.2 | AC-10, AC-18 |
| A3 护栏四处硬编码 | ADR-12 | T1.4, T3.3 | AC-17 |
| A6 无容量模型 | ADR-11 | T2.3, T2.5 | AC-16 |
| B12 `--level` 漏 FATAL | — | T4.4 | AC-07 |
| E6 输出确定性 | — | T1.5 | AC-15 |
| §5.3 零重试 | — | T3.6 | AC-14 |

### 8.2 里程碑检查单（可直接用于周会）

**M0 出口**

- [ ] `errors.json` 35 个 code 全部有 class/exit 映射
- [ ] `make contract-check` 绿（含文档一致性）
- [ ] 信封 golden 覆盖成功 / 每类错误
- [ ] 三份配置 schema + 加载器单测
- [ ] `testdata/logs` 9 个夹具就位
- [ ] 四方契约签字

**M2 出口**

- [ ] `trap.log` / `fatal.log` / `malformed.log` / `longline.log` 全部通过
- [ ] 12 个穿越 payload 全拒
- [ ] 游标续读无重无漏
- [ ] 字节预算触发返回 `QUERY_TOO_BROAD`（非超时）

**M3 出口**

- [ ] 管线顺序单测：越权请求不进入参数校验
- [ ] 未注册/无权工具同构响应（耗时差 < 5ms）
- [ ] 熔断 8 条状态转移全覆盖，504/503 不计入
- [ ] 双实例审计链独立可验证

**M5 出口**

- [ ] AC-01~AC-18 全绿，证据包归档
- [ ] 性能达标（§6.3）
- [ ] 混沌场景全部优雅降级
- [ ] 运维手册 + 回滚演练完成

### 8.3 与 DESIGN.md 的差异清单（供文档同步）

| DESIGN.md 位置 | 变更 |
|---|---|
| §2.1 管线 | 顺序调整为 AuthN → AuthZ粗 → 契约 → AuthZ细 → 防护 |
| §3.3 `tools.yaml` | `backend` 拆分；`params_schema` 改多值/多选；新增 `max_scan_bytes`/`max_lines`/`enabled` |
| §4.1 命令表 | 新增 `invoke`、`auth refresh`；`query` 降级为糖 |
| §4.2 退出码 | 9 类，class 与 exit 1:1 |
| §4.3 信封 | 加 `schema_version`、`truncated_side`、`next_cursor`、`scanned_*`、`data_freshness_ts`、`redaction` 对象 |
| §5.1 cgroups | 删 `IOWeight`（与 idle 冲突），补内存估算 |
| §5.2 形态 | A 标"本期实现"，B/C 标"接口预留未实现"；补解析契约；删 mtime 裁剪 |
| §5.3 熔断 | 504/503 不计入；拆总/每实例并发 |
| §6.2 审计 | 加 `instance_id`、复合 seq、水位双阈值、head hash 外发 |
| §7.2 `cli.json` | `loginCommand` 带 gateway；headless 幂等约定 |
| §7.3 SKILL.md | `--level ERROR` → `--min-level WARN`；补 `truncated_side` 判读 |
| §8.2 验收矩阵 | 并入本文 AC-01~AC-18 |
| 新增 | `configs/gateway.yaml` |
