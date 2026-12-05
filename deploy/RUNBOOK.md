# 设备日志只读查询 CLI —— 运维与值班手册（v1.1）

## 0. 二期新增：ssh / 跳板接入运维（local / ssh 并存，分流规则）

> **分流硬规则（D-1 决议）**：核心 / 高写入压力服务器**必须**用 local + executor（cgroups 硬隔离）；
> ssh 接入仅用于「边缘 / 长尾 / 装不了 agent」的设备——远端 `cat` 不受本机 cgroups 约束（R-1 残余风险由运维接受）。

### 0.1 私钥与指纹录入（每台目标机）

```bash
# 1. 为 executor 生成专用密钥（每台目标机独立一把，一台失陷不横向扩散）
ssh-keygen -t ed25519 -f /etc/argus-cli/ssh/id_ed25519_dev-edge-07 -N ""
chmod 600 /etc/argus-cli/ssh/id_ed25519_dev-edge-07
# 2. 公钥下发到目标机 argus-cli-ro 账号（目录 ACL 只读）
# 3. 指纹固定：从目标机抄录，写入 executor.yaml 的 host_key_sha256（绝不首次自动信任，R-6）
ssh-keygen -lf /etc/argus-cli/ssh/target_host_key.pub   # 输出 SHA256:... 粘贴进配置
# 4. 配置校验：私钥权限非 0600 或缺指纹 → executor 拒绝启动（AC-23）
```

### 0.2 跳板账号加固（必做，否则 executor 等于握着一把跳板 shell，R-9）

跳板 `~jump-argus-cli/.ssh/authorized_keys` 前缀（**不能用 `restrict`**——会禁掉 `direct-tcpip`）：

```text
command="/bin/false",no-pty,no-agent-forwarding,no-X11-forwarding,permitopen="10.20.1.51:22" ssh-ed25519 AAAA...
```

- `permitopen` 把可拨目标锁死白名单；跳板密钥即便泄露也换不到全网可达。
- 跳板私钥**必须独立一把**，禁止与目标机共用（配置校验强制，违者拒启）。
- 堡垒机若强制 MFA / 要求命令级审计 → 当前版本不支持（bastion-api 待 Q-5a 协议），该网段暂缓接入。

### 0.3 ssh 接入监控

`argus-executor` 暴露 `/metrics`（监听地址同服务端口）：

| 指标 | 告警建议 |
|---|---|
| `executor_source_errors_total{access="ssh",reason="..."}` | `reason=hostkey` 立即 P1（目标机被替换嫌疑）；`via_*` P1（跳板异常）；`unreachable` 持续 5min P2 |
| `executor_via_breaker_state{via_hash="..."}` = 1 | P1：跳板连续失败已触发快速失败（30s 冷却自动探测恢复），排查跳板存活 |
| `executor_via_conns{via_hash="...",state="busy"}` | 接近 `via.max_conns` 持续 5min → 评估跳板容量（R-8） |

接入故障的结构化日志（journald）：`event=source_error`，含 `device` / `access` / `endpoint_hash` / `via_hash` / `reason`——**只有哈希无明文地址**（AC-27），对照 hashed 拓扑请维护「endpoint_hash ↔ 主机」台账。

---


## 1. 部署检查（PRE-6 / T6.1）

1. **日志服务器（`argus-executor`）**：
   - 确认 cgroups v2：`stat -fc %T /sys/fs/cgroup` 应输出 `cgroup2fs`。
   - 创建只读系统账号：`useradd --system --shell /usr/sbin/nologin --no-create-home argus-cli-ro`，仅对目标日志目录赋 `r-x` / `r--`。
   - 签发并分发 mTLS 证书（`deploy/gen-mtls-certs.sh` 或企业私有 CA），私钥严格 `0600`。
   - 放置 `/etc/argus-cli/executor.yaml`（`devices` 逐一显式映射，禁止目录通配拼接）与 `deploy/argus-executor.service`，执行 `systemctl enable --now argus-executor`。
2. **网关双实例（`argus-gateway` × 2）**：
   - 两台配置相同，仅 `instance_id` 不同（`gw-01` / `gw-02`）；`max_inflight_per_instance × instances <= executor.workers`。
   - 内网 LB 配置健康探针 `GET /v1/readyz`（每 5s，连续 2 次失败摘除）。
   - 确认 `/metrics` 仅运维网段可达，日志采集 Agent 已接入 `/var/lib/argus-cli/audit/audit-*.jsonl` 与 journald（接收 `audit_head_anchor` 定时锚点）。

## 2. 配置热变更与校验

```bash
# 1. 变更 tools.yaml / policies.yaml / redaction.yaml / agents.yaml 后先做语法与测试核对
systemctl reload argus-gateway   # 发送 SIGHUP；校验失败自动保留旧配置并打 stderr 告警
journalctl -u argus-gateway -n 20 --no-pager
```

## 3. 审计链定时巡检（AC-09）

```bash
# 校验单实例或双实例归档文件（发现删行/改 1 字节/跳号立即非零退出）
/usr/local/bin/argus-gateway audit-verify /var/lib/argus-cli/audit/audit-gw-01.jsonl /var/lib/argus-cli/audit/audit-gw-02.jsonl
```

## 4. 证书轮换（零中断双并行窗口，R8）

1. 到期前 30 天签发新证书（保持相同 `CN=argus-gateway` 与服务端 IP SAN）。
2. 若更换 CA：先将新旧 CA 拼接进同一 `ca.crt` 分别重启 `argus-executor` 与两台 `argus-gateway`（逐台摘流重启），验证 `/v1/readyz` 全部 200。
3. 替换叶证书并逐台重启；全量切换完成后再移除旧 CA。

## 5. 核心告警处置速查（IMPLEMENTATION-PLAN §7.3）

| 告警 | 级别 | 首要排查动作 |
|---|---|---|
| 越权拒绝率（`exit=5`）> 20% | P1 | 查审计 `agent_id` / `delegated_user`；确认是否提示注入探测或 CMDB 权限同步漏配；必要时在 `agents.yaml` 设 `suspended: true` + `SIGHUP` 秒级封禁 |
| 审计盘使用率 > 80% / > 95% | P2/P1 | 检查 Filebeat/Vector 采集积压与归档清理；> 95% 触发 `fail_closed` 属预期保护，扩容或归档历史 JSONL 后自动恢复 |
| `audit-verify` 失败 | P1 | 立即封存原文件、比对 journald 中的 `audit_head_anchor` 定位篡改起点，升级安全事件 |
| `circuit_breaker_state == 1` | P1 | 检查日志服务器 `argus-executor` 存活、mTLS 证书到期与磁盘 I/O；确认恢复后熔断自动半开探测恢复 |
| 超时率（`exit=3`）> 5% | P1 | 查 `QUERY_TOO_BROAD` 与 `max_scan_bytes` 定标是否过松，核对日志服务器是否出现大单文件未 logrotate |
| `gateway_overhead_ms` P99 > 50ms | P2 | 检查审计磁盘 fsync 延迟或 JWKS 远端超时 |
| `parse_errors` 单查 > 10% | P2 | 抽样目标设备原日志确认上游是否变更了日志格式 |

## 6. 回滚步骤

- **配置回滚**：GitOps `git revert` 还原 YAML → `systemctl reload argus-gateway`。
- **网关回滚**：切回上一版二进制（`/usr/local/bin/argus-gateway.prev`），逐台重启并确认 `/v1/readyz` 200 后切流。
- **executor 回滚**：确认无在途查询后切回上一版二进制并 `systemctl restart argus-executor`。
- **CLI 回滚**：`cli.json` 的 `minVersion` 允许向后兼容 1 个 minor（`X-Contract-Version` 未破坏时直接降级分发包）。
