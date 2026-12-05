---
name: enterprise-argus
description: 通过受治理 CLI 访问网关只读查询已授权设备日志，严格遵循四元组鉴权、参数护栏与零后端凭据原则。
---

# 设备日志只读查询 CLI (`argus-cli`)

## 1. 标准调用顺序

1. **发现可用工具与授权设备**（首次会话必调）：
   ```bash
   argus-cli tools --json
   ```
2. **排查告警/故障优先用 `--min-level WARN`（包含 `WARN`/`ERROR`/`FATAL`，避免只用 `--level ERROR` 漏掉 `FATAL`）**：
   ```bash
   argus-cli query --device dev-east-01 --since 1h --min-level WARN --limit 200
   ```
3. **通用调用入口（网关新增工具无需升级 CLI）**：
   ```bash
   argus-cli invoke <tool> --arg key=value [--arg key2=value2]
   ```

## 2. 核心参数与硬性护栏

- `--device <id>`：必填，可重复（≤ 10），仅允许小写字母/数字/连字符。
- `--start` / `--end`：RFC3339 带时区（如 `2026-12-03T10:00:00+08:00`），跨度 **≤ 24h**；可用 `--since 1h` 代替。
- `--level <L>` vs `--min-level <L>`：
  - `--level ERROR` 是**字段级精确匹配**（不含 `FATAL`，不匹配正文含 ERROR 的 `INFO` 行）；
  - `--min-level WARN` 是**阈值语义**（命中 `WARN`、`ERROR`、`FATAL`）；两者互斥。
- `--keyword <text>`：纯文本子串（AND，默认仅匹配 `message`，**禁止正则与 SQL**）；`--keyword-scope line` 可匹配整行。
- `--exclude <text>`：排除纯文本（NOT AND）；`--source <name>`：按组件过滤。
- `--limit <N>`：硬上限 **1000**（默认 100）。
- `--order asc|desc`：默认 `asc`（时间正序）。
- `--cursor <token>`：续读游标，与 `--start`/`--end`/`--since` 互斥（仅单设备）。
- 全局辅助：`--pretty`、`--dry-run`、`--trace-id <id>`、`--timeout <dur>`、`--verbose`（诊断走 stderr）。

## 3. 结果截断与翻页判读

`stdout` 恒为单行结构化 JSON 信封（`schema_version: "1"`）：
- `meta.truncated == true` 时必须检查 `meta.truncated_side`：
  - `"tail"`（`order=asc` 尾部还有更新日志）：把 `meta.next_cursor` 传给 `--cursor` 继续翻页；
  - `"head"`（`order=desc` 头部还有更早日志）：如需完整时间线请改用 `order=asc` 或缩小时间窗。
- 翻页示例：
  ```bash
  argus-cli query --device dev-east-01 --cursor "<meta.next_cursor>" --limit 200
  ```
- 若 `data.items` 为空且 `ok == true`、`meta.parse_errors == 0`，说明窗口内确实无命中（并非日志格式错误）。

## 4. 退出码与恢复策略（与 `errors.json` 1:1 绑定）

| exit | class | 错误码集合 | Agent 必须执行的动作 |
|---:|---|---|---|
| `0` | `ok` | — | 正常解析 `data.items`，按第 3 节处理截断 |
| `1` | `local_error` | `NETWORK_UNREACHABLE`、`TLS_HANDSHAKE_FAILED`、`CREDENTIAL_NOT_FOUND`、`CREDENTIAL_STORE_ERROR`、`CLI_CONFIG_INVALID` | 本地网络/证书/凭据配置故障，停止重试并报告用户 |
| `2` | `invalid_argument` | `PARAM_MISSING`、`PARAM_INVALID`、`PARAM_UNKNOWN`、`PARAM_OUT_OF_RANGE`、`TIME_RANGE_EXCEEDED`、`QUERY_TOO_BROAD`、`PARAM_CONFLICT` | 读取 `error.errors[]` 缩小时间窗口或修正参数后再发新请求（**不得原样重试**） |
| `3` | `timeout` | `QUERY_TIMEOUT`、`DOWNSTREAM_CANCELLED` | **严禁原样重试**；缩小时间跨度或增加 `--min-level`/`--source` 条件 |
| `4` | `reauth_required` | `TOKEN_EXPIRED`、`TOKEN_INVALID`、`TOKEN_REVOKED`、`USER_CONTEXT_MISSING`、`REFRESH_NOT_AVAILABLE` | 短期令牌过期（建议在 12 分钟内完成单轮排查）；尝试 `argus-cli auth refresh` 后重试最多 1 次，若 `REFRESH_NOT_AVAILABLE` 则通知用户重新登录 |
| `5` | `forbidden` | `DEVICE_NOT_AUTHORIZED`、`TOOL_NOT_AUTHORIZED`、`TIME_WINDOW_DENIED`、`AGENT_SUSPENDED` | 立即停止，向用户说明越权/时间窗受限原因 |
| `6` | `retryable` | `RATE_LIMITED`、`CONCURRENCY_LIMITED`、`CIRCUIT_OPEN`、`UPSTREAM_UNAVAILABLE`、`EXECUTOR_OVERLOADED`、`SOURCE_UNREACHABLE` | 等待 `error.retry_after_ms` 后最多重试 1 次（CLI 内置已自动重试 1 次，若仍返回 exit 6 请停止重试并汇报） |
| `7` | `not_found` | `TOOL_NOT_FOUND`、`TOOL_DISABLED`、`DEVICE_NOT_FOUND`、`LOG_SOURCE_UNAVAILABLE`、`LOG_FORMAT_UNSUPPORTED`、`CONTRACT_VERSION_UNSUPPORTED` | 核对 `argus-cli tools --json` 输出的工具名/设备名与 CLI 版本，或报告日志格式异常 |
| `8` | `needs_approval` | `APPROVAL_REQUIRED` | 高风险操作需人工审批（当前仅开放 L1 只读） |

## 5. 凭据与安全红线

- 严禁尝试读取或索要日志服务器密码、SSH 密钥或数据库凭据。
- `argus-cli auth status --json` 仅展示身份与来源，绝不打印明文 Token。
- Headless 环境直接注入 `ARGUS_GATEWAY_URL`、`ARGUS_AGENT_TOKEN`、`ARGUS_USER_TOKEN`；`argus-cli auth login` 在 Headless 下为幂等空操作。
