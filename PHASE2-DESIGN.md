# 企业 IT 系统 Agent CLI 访问层 —— 二期设计：日志源接入方式可配置（local / ssh / ssh+跳板）

- **版本**：v0.3-draft（在一期 `v0.1.0` 基线上增量设计；合并 2026-12-04 评审决议）
- **状态**：评审中——编码闸门与决策点已拍板（Q-5/Q-6/Q-7 全部需要支持，见 §5.9 / §11.2 / §14 决议）；bastion-api 适配器待 Q-5a 厂商型号确认后编码
- **上游输入**：`DESIGN.md` v0.1 / `DESIGN-REVIEW.md` / `IMPLEMENTATION-PLAN.md` / `ACCEPTANCE-REPORT.md`
- **一句话目标**：把 `configs/executor.yaml` 里「设备 → 本机路径」的**单值查表**，升级为「设备 → **接入端点（access profile）**」的**声明式配置**；二期落地 `local` 与 `ssh` 两种接入方式，其中 `ssh` 支持**经跳板机（堡垒机）链式接入**，`db` / `http` 复用同一接口预留。
- **核心承诺**：**网关、CLI、信封契约、参数 schema、退出码语义（除 1 个新增码）零变更**。接入方式对调用侧完全不可见。

---

## 1. 二期的范围边界

### 1.1 做什么

| 编号 | 内容 | 对应章节 |
|---|---|---|
| S-1 | `devices` 配置结构化为 access profile，兼容一期字符串简写 | §4 |
| S-2 | 抽出 `Source` 接入接口，`textlog` 查询语义与接入方式解耦 | §3 |
| S-3 | `local` 接入方式（把现有 `os.Stat/os.Open/os.ReadDir` 迁入实现） | §3.3 |
| S-4 | `ssh` 接入方式：免部署只读接入、指纹固定、连接复用、取消传播 | §5 |
| S-5 | `ssh` **经跳板机链式接入**（进程内 ProxyJump 语义，逐段独立固定指纹） | §5.7 |
| S-6 | 按跳板聚合的连接配额 + 跳板级快速失败（防单跳板被打爆/拖死） | §5.8 |
| S-7 | executor `SIGHUP` 热重载接入配置（一期只有网关支持） | §9 |
| S-8 | 新增 1 个错误码 `SOURCE_UNREACHABLE`（可重试语义），其余 SSH 失败复用既有码 | §7 |
| S-9 | 审计/指标增加 `access` 与 `via` 维度，且**不落明文主机地址** | §8 |
| S-10 | 验收 AC-19 ~ AC-29 | §12 |

### 1.2 明确不做（二期排除项）

| 排除项 | 理由 |
|---|---|
| **SSH 密码登录** | 密码无法做到零明文落盘与零交互；只允许公钥 + 指纹固定 |
| **多级跳板（> 1 层）** | 每多一层就多一次握手、多一个故障点、多一份凭据；二期硬上限 1 层跳板，需要两层以上请先做网络治理或走独立 CR |
| **跳板强制 MFA / OTP / 短信二次认证** | 无法在零人工介入下自动化（`BatchMode` 下必失败）；若强制，只能改走堡垒机 API 或长期隧道方案（见 Q-6） |
| **跳板侧命令级审计 / 会话录像** | 端到端加密隧道下跳板只能看到 TCP 流量，看不到命令（见 §6.4）；若合规强制要求，本方案不满足（见 Q-7） |
| **远端安装 helper / agent** | 这正是选 SSH 的动机（免部署）；装了就退化成一期形态，不如直接部署 executor |
| **把 SSH 主机/账号/密钥下发给网关或 CLI** | 违反 P0-3「后端凭据零扩散」；CLI 连 `access` 字段都不该看到 |
| **`db` / `es` / `loki` 适配器实现** | 二期只留接口与配置位；实现需独立 CR（涉及连接池、SQL 白名单、DSL 构造） |
| **写操作 / 多主机聚合排序** | 与一期一致，不做 |
| **远端服务端过滤（grep/awk）** | 会引入正则与用户参数注入面，且破坏「local/ssh 行为逐字节一致」这条验收线 |

---

## 2. 现状缺口（代码事实，非推测）

| 位置 | 现状 | 二期冲突点 |
|---|---|---|
| `internal/executor/executor.go:19` | `Devices map[string]string`，值即相对路径 | 单值装不下 `host/port/user/key/root`，必须结构化 |
| `internal/executor/safepath/safepath.go` | `Resolve()` 保证解析结果落在**本机** `base_dir` 内 | 远端路径下 `filepath.Abs/contained` 无意义，需要「远端 root」的等价约束 |
| `internal/executor/adapter/textlog/scanner.go` | 直接调用 `os.Stat` / `os.Open` / `os.ReadDir`（`deviceFiles`、`probe`、`scanFile`） | 接入方式无法替换，必须抽 `Source` |
| `internal/executor/server/server.go:27` | `New(q *textlog.Querier, workers int)` 强类型耦合 | 需改为接口注入，否则 ssh 无法挂载 |
| `internal/executor/adapter/textlog/cursor.go` | 游标 = `{F: 文件基名, O: 字节偏移, T, L}` | 远端日志轮转后同名新文件会让 `O` 指错代际（一期已存在的弱点，SSH 放大） |
| `cmd/argus-executor/main.go` | 无 signal 处理，配置改动需重启 | 接入端点增删频繁，重启会打断在飞查询 |
| `internal/contract/errors.json` | 35 码，`LOG_SOURCE_UNAVAILABLE` 为 `not_found/exit 7`（**不可重试**） | SSH 主机瞬时不可达属可重试，混用会让 Agent 直接放弃 |

---

## 3. 目标架构：把「接入」抽成字节搬运层

### 3.1 分层结论（ADR-13）

> **接入方式只替换 `io.Reader` 的来源，不替换查询引擎。**

一期所有查询语义（5 段行解析、字段级 level 等值、纯子串 keyword、字节/行预算前置拒绝、`limit+1` 精确截断、游标续读、协作取消）都在 `textlog` 里，且**只依赖「拿到字节流」**这一件事。因此把「怎么拿到字节」抽出去，就能在不碰契约的前提下加任意接入方式。

```text
                 ┌──────────────────────────────────────────┐
  网关（不变） →  │ server  /internal/v1/execute             │
                 └───────────────────┬──────────────────────┘
                                     │ ExecuteRequest（不变）
                 ┌───────────────────▼──────────────────────┐
                 │ textlog.Querier  ← 查询语义唯一实现       │
                 │ 解析/过滤/预算/截断/游标/取消（不改）      │
                 └───────────────────┬──────────────────────┘
                                     │ Source 接口（新增）
              ┌──────────────────────┼──────────────────────┐
      ┌───────▼────────┐   ┌─────────▼─────────┐   ┌────────▼────────┐
      │ localSource    │   │ sshSource         │   │ (预留) db/http  │
      │ os.Open/Stat   │   │ ssh exec + 连接池  │   │ 只读实现         │
      └───────┬────────┘   └─────────┬─────────┘   └─────────────────┘
              │                      │
        本机日志文件          远端日志文件（免部署）
```

> 跳板是 `sshSource` **内部**的一段隧道（§5.7），对 `Source` 接口与 `textlog` 完全透明——所以「支持跳板」没有新增任何接口方法，也没有改动查询语义。

### 3.2 接口定义

```go
// package source —— 新增 internal/executor/source
// 铁律：Source 只搬字节，禁止解析、过滤、正则、截断、预算判定。
// 所有查询语义留在 textlog，保证 local 与 ssh 对同一份日志逐字节等价。

type Ref struct {
    Device string // 设备名（仅用于错误归类与日志，不参与路径构造）
    // 以下字段全部来自配置表，禁止来自请求参数
    Access string // local | ssh
    Path   string // local: 绝对路径；ssh: 远端绝对路径（root 已合并）
}

type FileInfo struct {
    Size    int64
    ModTime time.Time
    IsDir   bool
}

type Source interface {
    Stat(ctx context.Context, ref Ref) (FileInfo, error)
    List(ctx context.Context, ref Ref) ([]Ref, error)      // 目录内 *.log，调用方负责排序
    Open(ctx context.Context, ref Ref, offset int64) (io.ReadCloser, error) // 从 offset 起流式读
    Close() error
}
```

要点：

1. `Open(offset)` 是唯一读入口，游标语义天然统一（`offset=0` 即全量流）。
2. `List` 返回 `Ref` 而非字符串，为后续「目录内多文件 + 不同接入方式混排」留位。
3. `Source` 出错返回**哨兵错误**（`ErrUnreachable` / `ErrAuth` / `ErrHostKeyMismatch` / `ErrNotFound`），由 `textlog` 统一映射到 `contract` 错误码，避免接入层直接产出协议码。
4. 现有 `safepath` 不删除：`localSource` 继续用 `Resolve()` 做「查表 + 落在 base_dir 内」的双重约束。

### 3.3 配置解析与 Ref 构造（唯一路径来源）

```text
device 名（来自请求，白名单字符集）
   → 查 config.devices 映射表（不存在 = DEVICE_NOT_FOUND，不泄露存在性）
   → 得到 AccessProfile（结构体，非拼接字符串）
   → 校验 profile 合法性（启动时已校验，运行期只做 Ref 构造）
   → Ref{Access, Path}
```

**禁止**：`Ref.Path` 的任何一段来自请求参数、环境变量、游标、或网关下发字段。这条与一期 ADR-8「禁止 `filepath.Join(base, userInput)`」同源，二期扩展为「禁止任何形式的路径拼接，包括远端路径」。

---

## 4. 配置 schema（ADR-14）

### 4.1 新格式

```yaml
# configs/executor.yaml（二期）
listen: "127.0.0.1:9443"
base_dir: "."                     # 仅 local 接入使用
workers: 4
max_line_bytes: 1048576

devices:
  # 方式一：字符串简写 = local（一期配置原样可用）
  dev-east-01: "日志/l.log"

  # 方式二：结构化（local 显式写法）
  dev-east-02:
    access: local
    path: "日志/l.log"

  # 方式三：ssh 免部署接入
  dev-edge-07:
    access: ssh
    host: "10.20.1.37"            # IP 或 DNS 名；字符集白名单校验
    port: 22
    user: "argus-cli-ro"
    root: "/var/log/app"          # 远端允许根，必须绝对路径且无 ..
    path: "app.log"               # 相对 root；合并后必须仍在 root 内
    identity_file: "/etc/argus-cli/ssh/id_ed25519_dev-edge-07"
    host_key_sha256: "SHA256:8f3c...="   # 必填，指纹固定
    connect_timeout_ms: 3000
    max_conns: 2
    trust_remote_mtime: true      # 远端时钟可信时启用窗口裁剪
```

> 经跳板的完整写法（`via` 列表）见 §5.7。

### 4.2 兼容策略

| 输入形态 | 解析结果 | 行为 |
|---|---|---|
| `dev: "path"` | `{access: local, path: "path"}` | 与一期完全一致；启动打一条 WARN 建议迁移 |
| `dev: {access: local, path: ...}` | 同上 | 等价，无 WARN |
| `dev: {access: ssh, ...}` | ssh profile | 走 sshSource（直连目标） |
| `dev: {access: ssh, via: [...]}` | ssh profile + 跳板链 | 走 sshSource（先连跳板，再 `direct-tcpip` 拨目标） |
| `dev: {access: db}` | 拒绝启动 | 二期未实现，**fail-fast 不降级**（静默降级会变成「查询成功但结果为空」的隐形故障） |

### 4.3 启动期校验清单（任一失败 → 进程退出，不进入服务状态）

| 校验项 | 规则 | 失败后果 |
|---|---|---|
| `access` | 必须 ∈ {local, ssh} | 退出码 1，明确报出 device 名 |
| `host` | 非空；仅 `[A-Za-z0-9.:-]`；长度 ≤ 253 | 拒绝（防参数注入面） |
| `port` | 1..65535，默认 22 | 拒绝 |
| `user` | 仅 `[a-z_][a-z0-9_-]{0,31}` | 拒绝（防 `-oProxyCommand` 之类形态） |
| `root` | 绝对路径；无 `..` 段；仅 `[A-Za-z0-9._/-]`；不以 `/` 结尾歧义 | 拒绝 |
| `path` | 相对路径；无 `..`；合并后 `contained(root)` | 拒绝 |
| `identity_file` | 存在；权限**严格 0600**；属主 = 运行用户 | 拒绝启动（同 SSH 自身 `Bad permissions` 语义） |
| `host_key_sha256` / `known_hosts` | 至少一项；两者皆空 → 拒绝 | **禁止 `StrictHostKeyChecking=no`** |
| `max_conns` | 1..workers；所有设备 `max_conns` 之和 ≤ workers | 拒绝（否则池内排队，违背「满载快速拒绝」） |
| `via` | 列表长度 ≤ **1**（二期硬上限）；每项字段与目标机同规则校验 | 拒绝（>1 层请走独立 CR） |
| `via[].host_key_sha256` | **必填**，不允许空 | 拒绝（跳板同样是 MITM 入口，不能只固定目标机指纹） |
| `via[].identity_file` | 必须与目标机 `identity_file` **不同文件** | 拒绝（防止一把 key 同时打开跳板与目标机） |
| `via.max_conns` | 1..workers，按跳板聚合（见 §5.8） | 拒绝 |
| `via[].mode` | 必须 ∈ {direct, bastion-api}，缺省 direct（ADR-20） | 拒绝 |
| `via[].mode=bastion-api` | `api_endpoint` 必须 https URL；`token_file` 存在且权限严格 0600；`target` 必填且格式 `host:port` | 拒绝 |
| `trust_remote_mtime` | 布尔，默认 true | 时钟不可信时显式关掉 |

> 字符集校验全部手写字节循环（`safepath.ValidDeviceName` 同款风格），**不引入 `regexp`**——`make lint` 对 executor 的禁 regexp 红线在二期继续生效，SSH 实现同样受约束。

---

## 5. SSH 接入的安全模型（ADR-15）——二期最核心章节

### 5.1 零注入面：固定命令模板 + 配置表参数

`ssh` 协议本身决定了 exec 请求会被远端登录 shell 解析（OpenSSH 服务端执行 `$SHELL -c "<command>"`），所以「不走 shell」在 SSH 上不可能。二期采用**四重收敛**把注入面压到零：

| 收敛层 | 做法 |
|---|---|
| 1. 命令模板固定 | 只有 4 条硬编码模板，无字符串拼接自由形态（见 §5.2） |
| 2. 参数来源唯一 | 路径 / 端口 / 用户全部来自**已校验的配置表**，永不来自请求、游标、网关字段 |
| 3. 字符集白名单 | 路径只允许 `[A-Za-z0-9._/-]`，天然排除 `; | & $ \` ' " < > * ? ~ { } ( ) ! # \n` |
| 4. 包裹与终止 | 单引号包裹 + `--` 终止符；`tail` 的偏移量为 `ParseInt` 后的十进制整数，非字符串直传 |

### 5.2 远端命令集（只有这 4 条）

| 用途 | 命令模板 | 说明 |
|---|---|---|
| 元信息 | `stat -c '%s %Y %F' -- '<path>'` | 大小 / mtime / 类型；`stat` 不存在时回退 `ls -ln -- '<path>'` |
| 目录枚举 | `ls -1 -- '<dir>'` | 仅取后缀 `.log`；**本地排序**，不信远端 locale 顺序 |
| 全量读 | `cat -- '<path>'` | 流式，`offset=0` 时使用 |
| 续读 / 尾探测 | `tail -c +<N> -- '<path>'` / `tail -c 65536 -- '<path>'` | 游标续读与「首末行探测」复用同一原语 |

**明确不做**：远端 `grep` / `awk` / `sed` / `zgrep`。原因有三：① 会把用户 keyword 送进远端 shell，注入面瞬间爆炸；② 正则出现在远端等于绕过「零正则」红线；③ 会让 local 与 ssh 的结果集因工具版本差异而漂移，破坏 §12 AC-20 的对拍验收。

### 5.3 凭据与主机身份

| 项 | 要求 |
|---|---|
| 认证方式 | **仅公钥**。密码、键盘交互、agent forwarding 全部关闭（`BatchMode=yes`、`IdentitiesOnly=yes`） |
| 私钥存放 | executor 本机 `/etc/argus-cli/ssh/`，0600，属主 = 运行用户；**每台目标机独立密钥**（一台失陷不横向扩散） |
| 跳板凭据 | 跳板密钥**单独一把**，只用于建立 TCP 隧道；**绝不用 agent forwarding 把目标机密钥送到跳板上**——目标机私钥始终只存在 executor 本机（这是相对「在跳板上放 key」的关键优势） |
| 主机指纹 | 必填 `host_key_sha256` 或 `known_hosts`；**指纹变更 = 拒绝 + 安全审计 + 告警，绝不自动接受** |
| 凭据可见性 | 私钥、host、user 不出现在：响应体、错误体、CLI 可见字段、网关审计、executor stderr 明文日志 |
| 远端账号 | 建议 `argus-cli-ro`，`/sbin/nologin` 之外仍需 shell（SSH exec 需要），但目录用 POSIX ACL 只给 `r`，禁止写 |

### 5.4 连接复用与池化

```text
pool key = (via 链指纹, host, port, user, identity_file 指纹, host_key_sha256)
每次查询：取 client → 新建 session/channel（channel 便宜，握手贵）
           → 执行命令 → 关闭 session → client 归还池
空闲 60s / 池满 / 连接报错 → 关闭并从池剔除（避免坏连接被复用）
```

- **池的是「整条链路」**（含跳板），不是单段：跳板连接断开时，挂在它上面的目标连接必须一并剔除，否则会出现「池里有 client 但隧道已死」的假可用状态。

- 握手成本 ~30–150ms（内网），**不复用会让每次查询 P99 直接翻倍**，这是必做项而非优化项。
- `max_conns` 上限与 `workers` 对齐，保证「池内不排队」。
- ctx 取消 → `session.Close()` → `client` 归还（不关闭，除非报错）；用 `goleak` 断言无泄漏。

### 5.5 超时分层

| 层 | 默认 | 作用 |
|---|---|---|
| `connect_timeout_ms` | 3000（直连）/ 5000（含跳板） | TCP + 握手 + 认证；**按跳计算**：每段独立 3s 上限，整链上限 5s，超时 → `SOURCE_UNREACHABLE`（可重试） |
| 单次读 idle | 2000 | 远端卡住（NFS hang / 磁盘故障）时快速失败，不拖满整个预算 |
| 总预算 | 网关下发 `deadline_unix_ms` | 扣减网关已耗时，executor 侧 `context.WithTimeout`；**链式接入下建连预算不得超过剩余总预算**，否则直接放弃建连（不做「预算已不够还去握手」的无谓等待） |

### 5.6 ⚠ 架构代价：边界 3 的 cgroups 硬隔离在 SSH 路径上**失效**

这是一期最重要的安全不变量，二期必须显式承认退化：

| 不变量 | local 路径 | ssh 路径 |
|---|---|---|
| CPU ≤ 15% / Mem ≤ 256M（cgroups v2） | ✅ 内核强制 | ❌ **远端 `cat` 不受本机 cgroups 约束** |
| IO 优先级 idle | ✅ | ❌ 无法 `nice`/`ionice`（不走 shell 就无法包裹） |
| 只读账号 | ✅ 本机 | ✅ 远端 ACL（但依赖远端配置正确性） |
| 字节预算前置拒绝 | ✅ | ✅ 先 `stat` 比大小，超预算**不发起读** |
| 并发上限 | ✅ 本机 workers | ✅ `max_conns` |

**缓解措施（按优先级）**：

1. **预算前置**：先 `stat` 拿 size，`size > max_scan_bytes` 直接 `QUERY_TOO_BROAD`，**零字节传输**（AC-24 断言）。
2. **单文件优先**：ssh 接入默认只读单文件，目录枚举按需开启（减少远端 inode 压力）。
3. **并发收敛**：`max_conns` ≤ 2/host，且总和不超 workers。
4. **分流规则（写进 RUNBOOK）**：**核心高写入压力库仍用 local + executor**；ssh 只用于「边缘 / 长尾 / 装不了 agent」的设备。这条是二期部署的硬建议，不是可选项。

### 5.7 跳板机接入（ADR-18）：进程内 ProxyJump，不转调外部 ssh

有些日志服务器处在只能经跳板机到达的网段，必须支持链式接入。

**决策：用 `golang.org/x/crypto/ssh` 在进程内实现，不 `exec` 外部 `ssh -J`。**

| 方案 | 否决/采纳理由 |
|---|---|
| `exec ssh -J` | ① 部署机需装 openssh-client，破坏「单静态二进制」；② 版本差异导致 host key 校验与超时行为不可控；③ 只能靠解析 stderr 判错（触碰「零 regexp」红线且脆弱）；④ 无法精确传播 ctx 取消 |
| 进程内多跳（采纳） | 逐段可控的指纹校验、逐段超时、可复用连接、错误可结构化归类 |

**依赖代价（必须写进评审）**：当前 `go.mod` 只有 `gopkg.in/yaml.v3`，二期将引入 `golang.org/x/crypto`。这是二期唯一新增第三方依赖，需 pin 版本、纳入依赖审计，并在 `make lint` 加一条「仅允许 yaml.v3 + x/crypto」的依赖白名单检查。

**建链方式（与 OpenSSH ProxyJump 语义一致）**：

```text
bastion := ssh.Dial(via.host)                  // 第 1 段：跳板
conn    := bastion.Dial("tcp", target:port)    // direct-tcpip 隧道
client  := ssh.NewClientConn(conn, target, targetCfg)  // 第 2 段：目标机
```

- **逐段独立 `ssh.ClientConfig`**：各自的 host key pin、各自的私钥、各自的 user。**绝不共用同一份配置**——共用就等于让跳板证书冒充目标机。
- **目标机密钥端到端固定**：不因为「已经过跳板」就信任隧道对端，指纹校验仍在目标机这一段独立完成。
- 跳板只提供 TCP 可达性，**跳板上不落任何目标机凭据**。

**配置形态**：

```yaml
  dev-core-11:
    access: ssh
    host: "10.20.1.51"
    user: "argus-cli-ro"
    root: "/var/log/app"
    path: "app.log"
    identity_file: "/etc/argus-cli/ssh/id_ed25519_dev-core-11"
    host_key_sha256: "SHA256:8f3c...="
      via:                                  # 二期上限 1 层
        - mode: direct                      # direct（默认）| bastion-api（ADR-20）
          host: "10.20.0.10"
          port: 22
          user: "jump-argus-cli"
          identity_file: "/etc/argus-cli/ssh/id_ed25519_bastion-a"
          host_key_sha256: "SHA256:AAA...="  # 跳板指纹必填

  # 厂商堡垒机（强制 MFA / 命令审计合规场景）走 bastion-api：
  dev-core-12:
    access: ssh
    host: "10.20.1.52"
    user: "argus-cli-ro"
    root: "/var/log/app"
    path: "app.log"
    identity_file: "/etc/argus-cli/ssh/id_ed25519_dev-core-12"
    host_key_sha256: "SHA256:9d4e...="
    via:
      - mode: bastion-api
        api_endpoint: "https://bastion.corp.local/api/v1"
        token_file: "/etc/argus-cli/bastion/token"   # 0600，人工 MFA 登录后签发/定期续期
        target: "10.20.1.52:22"                      # 可拨白名单由堡垒机侧配置（permitopen 等价）
```

**跳板账号加固（写进 RUNBOOK，否则 executor 等于握着一把跳板 shell）**：

```text
# 跳板 ~jump-argus-cli/.ssh/authorized_keys 前缀
command="/bin/false",no-pty,no-agent-forwarding,no-X11-forwarding,permitopen="10.20.1.51:22" ssh-ed25519 AAAA...
```

- **不能用 `restrict`**：它同时禁用端口转发，会把 `direct-tcpip` 打死——这是本方案最容易踩的坑。
- `permitopen` 把可拨号目标锁死到白名单，跳板密钥即便泄露也换不到全网可达性。
- `command="/bin/false"` 保证该账号拿不到交互 shell，只能做隧道。

**失败归属**：内部 `reason` 增加 `via_unreachable` / `via_auth` / `via_hostkey`，与目标机侧区分（只进内部审计与指标，对外仍同构）。

### 5.8 按跳板聚合的配额与快速失败（ADR-19）

**问题**：一台跳板后面挂 50 台设备，若每台 `max_conns=2`，就是 100 条 SSH 会话压在同一台跳板上；跳板一挂，50 台设备每次查询都要等满建连超时。

| 机制 | 设计 |
|---|---|
| 聚合配额 | `via.max_conns`（默认 4）为**该跳板下所有设备共享**的上限，独立于单设备 `max_conns`；取不到配额 → 立即 `CONCURRENCY_LIMITED`，不排队 |
| 跳板级快速失败 | executor 内存按 `via` 维护连续连接失败计数；连续 3 次 → 30s 内直接返回 `SOURCE_UNREACHABLE`，**不向跳板发起建连** |
| 不参与熔断的失败 | 认证失败、指纹不符**不计入**熔断计数——那是配置/安全问题，必须每次都被看到并审计，不能被「快速失败」掩盖 |
| 复杂度克制 | 单态（关闭/打开）+ 固定 30s 冷却，不做网关那样的三态探测；重启清零 |

---

## 5.9 堡垒机双模式（ADR-20）：direct / bastion-api——评审决议新增章节

**决议输入（2026-12-04）**：Q-5/Q-6/Q-7 三项均「需要支持」——环境同时存在标准 OpenSSH 跳板与厂商堡垒机（强制 MFA），且合规要求堡垒机侧可见命令。纯 `direct-tcpip` 隧道无法同时满足后两项（MFA 下 `BatchMode` 自动化必失败；加密隧道内命令对堡垒机不可见），因此跳板接入按 `via[].mode` 提供两种模式：

| 模式 | 适用场景 | 强制 MFA | 堡垒机侧命令审计 | 实现形态 |
|---|---|---|---|---|
| `direct`（默认） | 标准 OpenSSH 跳板 | 不需要 | ❌ 仅隧道元数据（§6.4 仍然成立） | §5.7 进程内 ProxyJump（不变） |
| `bastion-api` | 厂商堡垒机（强制 MFA / 审计合规网段） | ✅ 人工 MFA 登录签发 API token，运维定期续期 | ✅ 命令经堡垒机审计通道执行并记录 | 堡垒机 REST API 适配器 |

**bastion-api 模式工作流**：

```text
1. 运维人工登录堡垒机（MFA）→ 为 argus-cli 服务账号签发可续期 API token，落盘 0600
2. executor 携 token 调堡垒机 API（二选一，取决于厂商能力，编码前实测）：
   a) 隧道型：申请到目标机:22 的授权隧道（等价 direct-tcpip）→ 后续链路与 §5.7 相同，
      目标机 host key 指纹仍由 executor 独立校验
   b) 审计 exec 型：直接提交远端命令 → 返回 stdout 流
      ⚠ 命令模板仍是 §5.2 的同 4 条固定模板，参数仍全部来自配置表——
        保证 bastion-api 与 direct 对同一日志逐字节等价（AC-20 对拍延伸到 AC-31）
3. token 失效 → reason=via_mfa_expired（不可重试）+ 告警，等待运维续期；不做自动重试
```

- **安全约束**：token 仅存 executor 本机 `0600`；API 账号权限最小化（只读指定日志路径 + 目标白名单）；token 不出现在任何日志/审计/响应；
- **失败归属**：内部 reason 新增 `via_mfa_expired` / `via_api`；对外映射见 §7.1；
- **与 §5.8 的关系**：bastion-api 模式同样受 `via.max_conns` 聚合配额约束；API 限流/瞬断计入跳板级快速失败，token 失效**不计入**（同认证失败原则：必须每次被看到）；
- **天花板**：`ponytail:` 单厂商适配器起步（Q-5a 确认堡垒机型号与 API 文档后实现，预估 ≤ 300 行）；第二个厂商接入时再提炼共性抽象。

---

## 6. 语义等价性与已知差异

| 维度 | local | ssh | 一致性 |
|---|---|---|---|
| 行解析 / level / keyword / exclude | 同一份 `textlog` 代码 | 同一份 `textlog` 代码 | ✅ 逐字节等价（AC-20 对拍） |
| 字节/行预算前置拒绝 | `stat` 本地 | `stat` 远端 | ✅ 语义一致，多 1 次 RTT |
| `limit+1` 精确截断 | ✅ | ✅ | ✅ |
| 游标续读 | 偏移 + 基名 | 偏移 + 基名 | ⚠ 见下 |
| 时间窗口裁剪 | 文件名 + mtime | 文件名 + 远端 mtime | ⚠ 依赖远端时钟 |
| 首末行探测（0 扫描跳过） | 读首行 + 尾 64KB | `tail -c 65536` | ⚠ 每文件 +1 RTT |
| 协作取消 | 关文件句柄 | 关 session | ✅ |
| 链路建立 | 不适用 | 每段独立握手 + 独立指纹校验 | ⚠ 见 §5.7 |
| 端到端延迟 | 本机 µs 级 | +1~2 段 RTT（池化后摊销） | ⚠ 见 §5.7 |
| 带宽路径 | 本机 IO | 全量字节穿跳板 | ⚠ 见 §5.8 |
| 跳板侧命令审计 | — | ❌ 只见加密隧道，看不到命令 | ⚠ 见 §6.4 |

### 6.1 差异一：游标代际校验（顺手修一期弱点）

一期游标 `{F: 基名, O: 偏移}` 无法识别「同名新文件」。SSH 场景下远端 logrotate 更频繁，误读概率上升。二期在**不透明游标**里加两个字段：

```go
type cursor struct {
    F string `json:"f"` // 文件基名
    O int64  `json:"o"` // 字节偏移
    S int64  `json:"s"` // 新增：文件大小（代际指纹之一）
    M int64  `json:"m"` // 新增：mtime unix（代际指纹之二）
    T string `json:"t"`
    L int64  `json:"l"`
}
```

- 游标对外是 `opaque`（base64 JSON），CLI 不解析 → **加字段不破坏契约**，老游标缺 `s/m` 时跳过校验（向后兼容）。
- 不匹配 → `PARAM_INVALID`（"游标已失效，请重新查询"），不新增码。

### 6.2 差异二：远端时钟

`trust_remote_mtime: false` 时**完全跳过 mtime 裁剪**，只用行内时间判定。代价是窗口外文件会多扫一些字节，但由字节预算兜底。RUNBOOK 要求目标机 NTP 同步；漂移 > 5min 的机器建议关掉该项。

### 6.3 差异三：目录枚举的解析面

`ls -1` 输出按行切分，文件名含换行会破。约束：**只接受匹配 `[A-Za-z0-9._-]+\.log` 的条目**，其余条目忽略并计入 `skipped_entries` 指标（不报错、不泄露文件名）。这条规则让「远端文件名」无法成为注入载体。

### 6.4 差异四：跳板侧审计可见性退化（合规相关）

端到端加密隧道下，跳板（堡垒机）只能看到「executor → 目标机:22」的 TCP 流量，**看不到执行的命令、查询参数与返回内容**。因此：

| 审计位置 | 能看到什么 |
|---|---|
| executor 侧（本项目） | 完整：device、access、reason、字节数、耗时 |
| 目标机 sshd | `Accepted publickey` 与进程启动（若开启命令日志则可见命令） |
| **跳板 / 堡垒机** | ❌ 只有 TCP 隧道元数据，无命令级内容 |

若合规要求「堡垒机必须能审计到具体命令或提供会话录像」，本方案**不满足**，须改走 Q-7 的备选路径。这条必须在上线评审时书面确认，不能默认过关。

---

## 7. 契约影响（ADR-16）

| 契约面 | 变更 |
|---|---|
| 响应信封 `envelope.go` | **零变更**（`schema_version` 仍为 `"1"`） |
| 参数 schema `tools.yaml` | **零变更**（`device` 仍是设备名字符串，调用侧不知道接入方式） |
| executor 内部 API `contract/execute.go` | **零变更**（limits 仍由网关下发，executor 不读 tools.yaml） |
| CLI / `connector/SKILL.md` | **零变更**（除错误码表新增 1 行） |
| `errors.json` | **+1 码**：`SOURCE_UNREACHABLE`（见下） |

### 7.1 为什么只加 1 个码

```json
{ "code": "SOURCE_UNREACHABLE", "class": "retryable", "exit_code": 6, "http_status": 502,
  "message": "目标设备的日志源暂时不可达，请稍后重试" }
```

| SSH 失败场景 | 映射 | 理由 |
|---|---|---|
| TCP 超时 / 拒绝 / 握手失败 / 连接被重置 | `SOURCE_UNREACHABLE` (6, 可重试) | 瞬时故障，重试可能成功；若复用 `LOG_SOURCE_UNAVAILABLE`(exit 7 不可重试)，Agent 会**直接放弃** |
| 公钥被拒 / 账号锁定 / 权限不足 | `LOG_SOURCE_UNAVAILABLE` (7) | 重试无意义，需运维介入；细节进 `details.reason=auth` |
| 主机指纹不匹配 | `LOG_SOURCE_UNAVAILABLE` (7) + 内部安全审计 | **对外与「源不可用」同构**，防止通过错误差异探测主机身份 |
| 跳板不可达 / 隧道建立失败 | `SOURCE_UNREACHABLE` (6, 可重试) | 与目标机不可达同构，Agent 行为一致 |
| 跳板公钥被拒 / 跳板账号受限 | `LOG_SOURCE_UNAVAILABLE` (7) + `reason=via_auth` | 需运维介入，重试无意义 |
| 跳板指纹不匹配 | `LOG_SOURCE_UNAVAILABLE` (7) + 安全审计 `via_hostkey` | 对外同构；内部必须告警（跳板被替换是重大安全事件） |
| bastion-api：API 不可达 / 限流 | `SOURCE_UNREACHABLE` (6, 可重试) | 堡垒机瞬时故障，与跳板不可达同构 |
| bastion-api：MFA token 过期 / 无效 | `LOG_SOURCE_UNAVAILABLE` (7) + 内部 `reason=via_mfa_expired` + 告警 | 需人工重新认证续期，重试无意义 |
| 远端路径不存在 / 非普通文件 | `DEVICE_NOT_FOUND` (7) | 与 local 语义对齐（不泄露路径结构） |
| 远端格式错配比例超限 | `LOG_FORMAT_UNSUPPORTED` (7) | 复用一期 |

**代价**：码数 35 → 36，需同步 `errors.json` / `codes.go` / `testdata/golden/*` / `connector/SKILL.md` 四处，`make contract-check` 会强制校验。这是刻意付出的成本——错误语义比「少改一个文件」重要。

---

## 8. 可观测与审计

### 8.1 executor 指标（新增，Prometheus 文本格式）

| 指标 | 标签 | 用途 |
|---|---|---|
| `executor_source_up` | `access`, `device` | 接入端点存活 |
| `executor_source_connect_seconds` | `access` | 握手耗时（池未命中率） |
| `executor_source_rtt_seconds` | `access` | 单次远端调用往返 |
| `executor_source_bytes_read_total` | `access`, `device` | 流量与预算余量 |
| `executor_source_errors_total` | `access`, `reason` | `reason` ∈ {unreachable, auth, hostkey, via_unreachable, via_auth, via_hostkey, notfound, io} |
| `executor_ssh_pool_conns` | `state`(idle/busy) | 池水位 |
| `executor_via_conns` | `via_hash`, `state` | 跳板聚合配额水位（§5.8） |
| `executor_via_breaker_state` | `via_hash` | 0=closed / 1=open（跳板级快速失败） |
| `executor_security_events_total` | `kind` | `host_key_mismatch` / `via_host_key_mismatch` / `identity_permission` |

### 8.2 审计字段（网关侧不变，executor 侧新增结构化运行日志）

```json
{"ts":"2026-12-04T16:20:11.482+08:00","level":"warn","event":"source_error",
 "trace_id":"tr_01JXYZ...","device":"dev-edge-07","access":"ssh",
 "endpoint_hash":"a1b2c3d4","reason":"unreachable","elapsed_ms":3012}
```

- `endpoint_hash` = `sha256(host:port)[:8]`：能关联同一台机器，但**不落明文内网 IP**（防日志导出后拓扑扩散）。
- 链式接入时额外记 `via_hash` = `sha256(via.host:port)[:8]`，同样不落明文。
- 私钥路径、user 名一律不入日志。

---

## 9. 配置热重载（ADR-17）

```text
SIGHUP → 解析新配置 → 全量校验 → 通过才生效（非法配置保留旧配置，与网关一致）
       → diff 旧/新 devices：
           新增 device        → 建连（懒建连，首次查询时握手）
           删除 device        → 标记 draining，等在飞查询结束（≤ deadline）后关连接
           profile 变更        → 视为「删除 + 新增」（host/key/root/via 任一变化都不可热改）
           via 变更            → 该跳板下**所有**设备视为「删除 + 新增」（隧道拓扑已变）
```

- 一期 executor 无 signal 处理（`cmd/argus-executor/main.go`），二期补 `signal.Notify(SIGHUP)`。
- 在飞查询不受影响（AC-26 断言）。

---

## 10. 迁移与回滚

### 10.1 灰度路径

1. 配置里保留一期字符串设备 → 启动验证行为零变化（AC-19）。
2. 新增 1 台 ssh 设备，`policies.yaml` 的 `device_groups` 加白名单（**授权仍以 device 名为唯一标识，网关完全不知道它走 ssh**）。
3. 对同一份日志做 local/ssh 双读对拍（AC-20），结果逐字节一致才扩大。
4. 按「边缘 → 长尾 → 非核心」顺序铺开，核心库保持 local。

### 10.2 回滚

改配置 + `SIGHUP` 即可回退到 local，**无需改代码、无需重发二进制**。若 ssh 实现本身有问题，配置里不留任何 ssh 设备即等价于一期的运行形态（`sshSource` 不被实例化）。

---

## 11. 风险与待确认问题

### 11.1 风险表

| 编号 | 风险 | 等级 | 缓解 |
|---|---|---|---|
| R-1 | **cgroups 硬隔离失效**，远端 `cat` 可能拖慢目标机 IO | **高** | 预算前置 + `max_conns`≤2 + 分流规则（核心库不用 ssh）；残余风险由运维接受 |
| R-2 | 私钥集中托管成为高价值目标 | **高** | 每 host 独立 key + 0600 + 远端只读 ACL + 源 IP 白名单（远端 `AllowUsers`/防火墙） |
| R-3 | 远端时钟漂移导致窗口裁剪误判（漏数据） | 中 | `trust_remote_mtime` 开关 + NTP 要求 + 漂移告警 |
| R-4 | 日志轮转后游标指错代际 | 中 | §6.1 加 `size+mtime` 代际校验 |
| R-5 | 批量查询被单台不可达主机拖满预算 | 中 | 每设备独立 deadline 切片（预留实现位）+ `connect_timeout` 3s |
| R-6 | 主机指纹首次录入错误（TOFU 陷阱） | 中 | 配置里必须显式填指纹，由运维从目标机 `ssh-keygen -lf` 抄录，**不做首次自动信任** |
| R-7 | 授权归因：跨主机读日志的合规边界 | 中 | 审计记 `device` + `endpoint_hash`，可证明「谁在何时读了哪台」；策略仍走四元组 |
| R-8 | **跳板成为单点与带宽瓶颈**：一跳板挂 N 台设备，全量日志字节穿它 | **高** | `via.max_conns` 聚合配额 + 跳板级快速失败 + 预算前置拒绝；RUNBOOK 要求按跳板规划容量 |
| R-9 | **跳板账号若给到 shell，等于拿到该网段跳板权** | **高** | `command="/bin/false"` + `no-pty` + `permitopen` 白名单 + 源 IP 限制 + 独立账号；配置校验禁止跳板与目标共用私钥 |
| R-10 | **跳板侧命令审计缺失**（只见隧道，不见命令） | **高** | executor 侧审计 + 目标机 sshd 日志；若合规强制会话级审计，本方案不满足（见 §6.4 / Q-7） |
| R-11 | **厂商堡垒机不支持标准 `direct-tcpip`**（只给 Web 终端/自研协议） | **高** | 编码前必须实测穿透（`ssh -J` 或等价 `nc`）；不支持则本方案作废，改走堡垒机 API（独立 CR） |
| R-12 | 跳板 MFA/OTP 强制导致自动化不可行 | **高** | 编码前确认（Q-6）；若强制，需「长期隧道 + 人工续期」或堡垒机 API 方案 |

### 11.2 必须拍板的开放问题（阻塞编码）

| 编号 | 问题 | 影响 |
|---|---|---|
| **Q-1** | 是否接受 §5.6 的 cgroups 退化？若不可接受，则 ssh 只能用于非生产/边缘设备 | 决定 ssh 的适用范围，直接影响 RUNBOOK 与灰度顺序 |
| **Q-2** | 是否已有统一 SSH CA（证书登录）？若有，可去掉 `host_key_sha256` 逐台维护 | 影响配置 schema 与运维成本 |
| **Q-3** | 远端是否允许每台机器一个独立 key（vs 一把共享 key）？ | 影响 R-2 的缓解强度 |
| **Q-4** | 「单设备多文件（目录）」在 ssh 上是否二期必须？ | 若必须，需引入 `ls` 解析与额外 RTT；若否，ssh 先只支持单文件 |
| **Q-5** | 跳板是**标准 OpenSSH** 还是**厂商堡垒机**（齐治 / JumpServer / 行云管家等）？是否支持标准 `direct-tcpip` 端口转发？ | **最关键的可行性闸门**：只支持 Web 终端/自研协议的堡垒机无法承载 ProxyJump，方案需整体改道 |
| **Q-6** | 跳板是否强制二次认证（OTP / 短信 / MFA）？ | 若强制，`BatchMode` 自动化必失败；需「长期隧道 + 人工续期」或堡垒机 API，属方案级变更 |
| **Q-7** | 合规是否要求**堡垒机侧可见命令或会话录像**？ | 若是，端到端加密隧道不满足（§6.4），必须改走堡垒机 API/代理审计路径 |
| **Q-8** | 跳板层数：1 层够吗？是否存在「办公网 → 堡垒机 → 生产区 → 日志机」两级？ | 二期硬上限 1 层；两层需独立 CR（建链、超时、故障归属都要重算） |

> **决议（2026-12-04）**：Q-5 / Q-6 / Q-7 三项均拍板「**都要支持**」——环境同时存在标准 OpenSSH 跳板与厂商堡垒机（含强制 MFA），且合规要求堡垒机侧命令可见。据此新增 **ADR-20 堡垒机双模式**（§5.9）：标准网段走 `direct`（§5.7 原设计不变），强制 MFA 与审计合规网段走 `bastion-api`。
>
> **决议补充（2026-12-04 晚）**：**堡垒机协议（Q-5a）后期提供**——`bastion-api` 适配器排期至二期最后，配置层以 fail-fast 占位（拒绝启动 + 明确报错，绝不静默降级）；`direct` 模式、Source 抽象、配置结构化、热重载等其余二期内容已先行编码并通过测试（AC-19/20/21/22/23/24/25/26/28 核心断言，进程内 fake SSH 端到端）。

---

## 12. 验收草案（AC-19 ~ AC-29）

| 编号 | 验收项 | 判定方法 | 关联 |
|---|---|---|---|
| **AC-19** | 配置向后兼容 | 一期 `configs/executor.yaml` 原样启动，9 个夹具查询结果与 `v0.1.0` golden 逐字节一致 | ADR-14 |
| **AC-20** | 接入方式等价 | 同一份日志分别经 local 与 ssh 查询，`items`/`stats`/`next_cursor` 完全一致（9 夹具 × 3 组参数） | ADR-13 |
| **AC-21** | 零注入 | 12 个恶意路径 payload（`; \| $() ' " \n * ..`）在配置层全部被拒；远端命令构造断言不含未包裹参数 | ADR-15 |
| **AC-22** | 指纹固定 | 模拟 hostkey 变更 → 拒绝连接 + `security_events_total{kind="host_key_mismatch"}` +1 + 对外仍为 `LOG_SOURCE_UNAVAILABLE` | ADR-15 |
| **AC-23** | 私钥权限 | `identity_file` 权限 0644 → 启动失败并明确报错 | §4.3 |
| **AC-24** | 预算前置 | 远端文件 size > `max_scan_bytes` → `QUERY_TOO_BROAD`，且**断言全量读取（cat）为 0 次**（探活仅首行+尾 64KB 有界读；判定发生在 probe 之前）。措辞按实现修订：「零字节传输」→「零全量读 + 判定前置」 | §5.6 / P1-3 |
| **AC-25** | 取消传播 | ctx 超时 → session 关闭、连接回池、`goleak` 无泄漏；连续 100 次超时后池水位不增长 | §5.4 |
| **AC-26** | 热重载 | `SIGHUP` 增删 host，在飞查询不中断；非法配置不生效且旧配置继续服务 | ADR-17 |
| **AC-27** | 拓扑不泄露 | 扫描 CLI 响应体、`--verbose`、错误体、网关审计、executor 日志：无明文 host/IP/私钥路径（含跳板地址） | P0-3 |
| **AC-28** | 跳板链路 | 经 1 层跳板查询结果与直连逐字节一致；跳板断开 → `SOURCE_UNREACHABLE`；**两段指纹独立校验**（改跳板指纹不影响目标机判定，反之亦然） | ADR-18 |
| **AC-29** | 跳板配额与快速失败 | 单跳板下 10 台设备并发 → 建连数不超过 `via.max_conns`；跳板连续 3 次连接失败后 30s 内**断言 0 次建连**；认证失败/指纹不符**不**触发熔断 | ADR-19 |
| **AC-30** | bastion-api MFA 流 | token 有效 → 查询成功且命令在堡垒机审计侧可见；token 过期 → `LOG_SOURCE_UNAVAILABLE` + 内部 `reason=via_mfa_expired` + 告警，且不自动重试 | ADR-20 |
| **AC-31** | 双模式等价与隔离 | direct 与 bastion-api 对同一日志查询结果逐字节一致；两模式配置互不影响（热重载单独变更某一模式不干扰另一模式在飞查询） | ADR-20 / AC-20 / AC-26 |

---

## 13. 工作量粗估（人日，不含环境联调）

| 工作项 | 人日 |
|---|---|
| 配置层结构化 + 兼容 + 全量校验 | 2 |
| `Source` 接口抽取 + `textlog` 解耦重构（含回归） | 3 |
| `localSource` 迁移 | 1 |
| `sshSource`（命令模板、指纹、私钥、错误映射） | 4 |
| 跳板链（多跳建链 + 逐段独立指纹/凭据 + 失败归属） | 3 |
| 按跳板聚合配额 + 跳板级快速失败 | 1 |
| 堡垒机 bastion-api 模式适配器（API 建隧道/审计 exec + MFA token 续期流，型号待 Q-5a） | 3 |
| 连接池 + 超时分层 + 取消传播 | 2 |
| `SIGHUP` 热重载 + draining | 1 |
| 新增 1 码的契约四处同步 | 1 |
| 测试：ssh 夹具 + 注入 payload + 对拍 + goleak | 3 |
| 文档（RUNBOOK / README / CHANGELOG） | 1 |
| **合计** | **约 25 人日** |

> 不含：Q-1~Q-8 的运维决策时间、真实远端/跳板联调、堡垒机侧 `authorized_keys` 与 `permitopen` 的运维配置工时，以及 `db`/`es` 适配器。

> 依赖变更：新增 `golang.org/x/crypto`（二期唯一新增第三方依赖），需 pin 版本并加入依赖白名单检查。

---

## 14. 待评审的 4 个决策点

| 编号 | 决策 | 建议 |
|---|---|---|
| **D-1** | 是否接受 ssh 路径放弃 cgroups 硬隔离 | 接受，但用 §5.6 分流规则约束：核心库保持 local |
| **D-2** | 是否新增 `SOURCE_UNREACHABLE`（35→36 码） | 新增。否则可重试故障被标成不可重试，Agent 行为错误 |
| **D-3** | ssh 二期是否支持「目录内多文件」 | 二期先只支持单文件，目录能力留到 Q-4 确认后追加（避免 `ls` 解析面与额外 RTT） |
| **D-4** | 跳板接入是否纳入二期 | 纳入，但**以 Q-5/Q-6/Q-7 三项确认为前提**；若堡垒机不支持 `direct-tcpip` 或强制 MFA，则跳板部分整体退出二期，直连 ssh 仍可交付 |

> **决议（2026-12-04）**：
> - **D-1 ✅** 接受 ssh 路径 cgroups 退化；**local 与 ssh 并存**（核心/高写入压力库 local，边缘/长尾/免部署机器 ssh），分流规则写入 RUNBOOK；
> - **D-2 ✅** 采纳建议：新增 `SOURCE_UNREACHABLE`（35→36 码，四处同步，`make contract-check` 强制）；
> - **D-3 ✅** 采纳建议：二期 ssh 先只支持单文件，目录能力待 Q-4；
> - **D-4 ✅** 跳板纳入二期，且 Q-5/Q-6/Q-7 全部需要支持 → 按 **ADR-20 双模式**实现（direct 立即可编码；bastion-api 待 Q-5a 厂商型号与 API 文档）。

---

## 附录 A：一期不变式在二期的延续性自查

| 一期红线 | 二期是否仍成立 | 说明 |
|---|---|---|
| 退出码只在 `main` 单点 `os.Exit` | ✅ | `sshSource` 只返回哨兵错误 |
| executor 禁 `regexp` | ✅ | 字符集校验手写字节循环；远端零 grep/awk |
| 禁止 `filepath.Join(base, userInput)` | ✅ 扩展 | 禁止任何路径拼接，远端路径同样只查表 |
| 后端凭据零扩散 | ✅ | 私钥/host 不出 executor 本机，不进响应与审计明文；跳板侧不落目标机凭据 |
| 零 Shell / 零任意命令 | ✅ | 跳板只做 `direct-tcpip` 隧道，不执行任何远端命令；目标机仍只有 4 条固定模板 |
| 超时零重试 | ✅ | ssh 不做自动重连重试，重试交 CLI 按 exit 6 决定 |
| 审计 fail-closed | ✅ | 网关审计逻辑未改 |
| 默认拒绝 | ✅ | `access` 未知枚举 fail-fast，不降级 |
| 声明式配置单一事实源 | ✅ | 接入端点全部在 `executor.yaml`，不散落代码 |

## 附录 B：与 `DESIGN.md` §5.2 形态表的对应关系

| 一期形态 | 二期状态 |
|---|---|
| 形态 A：文本日志文件 | 拆为 `local` 与 `ssh` 两个 `Source` 实现，**查询语义共用同一份 `textlog`** |
| 形态 B：数据库 | 接口位 `Source` 已就绪（`Open` 语义需扩展为游标迭代），实现仍待 CR |
| 形态 C：ES/Loki/CH | 同上；`List`/`Open` 可由固定 DSL 分页实现，但需独立设计错误映射 |
