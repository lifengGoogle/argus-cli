# Argus CLI 分发与升级方案 · 大纲（v0.1-draft，待评审）

> 目标：用户能用 `brew`（或其他一条命令）装好 `argus-cli`，并且**能升级到新版本**——而不是重新走一遍手工安装。
> 本文只是**大纲**：给出章节骨架、每章要解决的核心问题、以及需要你拍板的决策点。确认结构后再展开成正式设计文档（`DISTRIBUTION-DESIGN.md`）。

---

## 0. 结论摘要（先看这三句）

1. **分发对象只有 `argus-cli`**。`argus-gateway` / `argus-executor` 由运维部署，不能进 brew tap（否则等于把服务端塞进开发者机器）。
2. **版本号目前是写死的常量**（`internal/contract/version.go:6`），且仓库**无 tag、无 CI、无 Release、无 goreleaser**——所以「能安装」和「能升级」的前提是先补**版本注入 + 发布流水线**，brew 只是最后一层皮。
3. **升级以「后台自动更新」为主，但必须按安装方式分流**：tarball 渠道的 CLI 启动时异步自检、验签、原子替换、下次启动生效；**brew 装的绝不自己改二进制**（会与 brew 的 Cellar 记录打架），只提示 `brew upgrade`。四个已定决策见第 11 章。

---

## 1. 目标与非目标

### 1.1 可度量目标（建议作为验收口径）
- 新机器安装：**1 条命令、≤2 分钟、无需 Go 工具链**（brew 路径）。
- 版本可查且机器可读：`argus-cli version --json` 能区分「装的是哪个版本、怎么装的、是否最新」。
- 升级：**不重装、不丢凭据、不改环境变量**，`auth status` 升级后仍为 authenticated。
- 可回滚：升级失败或新版本不兼容，**原二进制不受损**，一条命令退回 N-1。
- 离线可用：内网/无 GitHub 环境有完整替代路径（离线包 + 校验值）。

### 1.2 非目标（明确排除，避免范围蔓延）
- 不做 GUI 安装器 / pkg / dmg。
- 不做 gateway/executor 的 brew 分发（它们是 systemd 服务，走 RUNBOOK）。
- 不做自动灰度推送（只做 channel 标记 + 手动指定），也**不做静默降级**（只升不降）。
- 不把 `curl | sh` 作为**首选**安装方式（仅作降级路径，且必须校验签名）。
- 不做 Windows 安装器（Q-4 暂定不含，产物矩阵只覆盖 darwin/linux）。

---

## 2. 现状事实与缺口（代码核查，非推测）

| 编号 | 事实 | 位置 | 对方案的影响 |
|---|---|---|---|
| F-1 | 版本是编译期常量 `CLIVersion = "0.1.0"`，三端共用 | `internal/contract/version.go:6` | 发版必须改代码再提交；`git tag` 与二进制内版本无关联 |
| F-2 | 构建无 `-ldflags -X`，`Makefile` 只有裸 `go build` | `Makefile:6-9` | 无法在不改源码的情况下产出 `0.2.0` |
| F-3 | `go install ...@latest` 路径**无法注入 ldflags** | `connector/AGENT-INSTALL.md:31` | 必须回退读 `debug.ReadBuildInfo()` 的 module version，否则该渠道永远显示 `0.1.0` |
| F-4 | 仓库无 tag、无 `.github/`、无 goreleaser、无 checksums | `git tag` 空 / 无 `.github` | 「Releases」渠道目前是空的，`AGENT-INSTALL.md:49` 方式 C 必然 404 |
| F-5 | `connector/cli.json` 的 install 指向不存在的内网域名 `internal-pkg.corp.local` | `connector/cli.json:9-12` | 安装入口与实际渠道不一致，Agent 会照着错地址装 |
| F-6 | 版本输出只有 3 字段（version / contract_version / min_supported_contract） | `internal/cli/root.go:180-188` | 无法判断「是否最新」「装法」，升级提示缺数据源 |
| F-7 | 契约版本 `contract_version=1` 冻结，`min_supported_contract=1` | `internal/contract/version.go:10-12` | **发布号必须与契约号解耦**，不能拿契约号当版本 |
| F-8 | 已有 `exit 7 / CONTRACT_VERSION_UNSUPPORTED` 语义 | `DESIGN-REVIEW.md:317` | 升级闸门可复用现有错误码，不必新增 |
| F-9 | 安装文档把「clone + make build」当备选 | `connector/AGENT-INSTALL.md:38-47` | 与 brew 目标冲突，需统一渠道优先级（否则用户被教成源码构建党） |

---

## 3. 版本模型（核心章之一）

- **3.1 三层版本分离**：`release version`（语义化，如 `0.2.0`）/ `contract_version`（冻结的 1）/ `schema_version`（"1"）。只允许第一层随发版变化。
- **3.2 版本单一事实源**：`git tag vX.Y.Z` → CI 注入 ldflags → 运行时可读；本地 `make build` 无 tag 时显示 `0.0.0-dev+<commit>`（**禁止**显示成 `0.1.0` 骗人）。
- **3.3 `go install` 渠道的版本来源**：`debug.ReadBuildInfo()` → `Main.Version`（`v0.2.0` 或 `v0.0.0-2026xxxx-<hash>`），并标注 `install_method=go-install`。
- **3.4 输出契约扩展**：`version --json` 增加 `commit / build_date / os_arch / install_method / channel`（**只增不改**，保持向后兼容；同步 `connector/cli.json` 的 minVersion 语义）。
- **3.5 兼容矩阵**：CLI 新 + 网关旧（应正常工作，因为契约号不变）；CLI 旧 + 网关新（网关返回 exit 7，message 里给出**可复制的升级命令**）。此章要产出矩阵表格，而不是口头承诺。

---

## 4. 分发渠道矩阵（按「受众 × 平台」而非按工具罗列）

- **4.1 渠道清单与优先级**（每个渠道必须写清：受众、安装命令、产物形态、校验方式、升级命令、失败回退）
  - A. `brew` tap —— 主推，macOS / Linuxbrew 开发者（**唯一由包管理器托管升级的渠道**）
  - B. GitHub Releases 预编译 tarball —— 通用兜底 / 离线包来源（**后台自动更新的目标渠道**）
  - C. `go install` —— 有 Go 的开发者（保留，但降为次选，版本靠 buildinfo）
  - D. `install.sh`（带 sha256 + 签名校验）—— CI/容器/批量装机
  - E. 企业内网镜像（对象存储 + 同构目录）—— **已定降为 P2**（用户可直连 GitHub，Q-6）
  - F.（可选）apt/yum 仓库 —— Linux 服务器批量场景，P2
- **4.2 brew 方案细化**
  - tap 仓库形态：`lifengGoogle/homebrew-argus`（独立 tap，与主仓解耦，避免主仓体积与 tag 污染）
  - formula 形态二选一：**预编译二进制 formula**（快、无 Go 依赖，需 checksums）vs **源码构建 formula**（`depends_on "go"`，慢但零二进制供应链风险）→ **推荐预编译**
  - 只装 `argus-cli`：`brew install lifengGoogle/argus/argus-cli`；不提供 gateway/executor 的 formula
  - `brew upgrade` 与后台自更新的**互斥规则**（见 6.2）：brew 装的必须只走 brew
- **4.3 tap 可见性（已定：公开）**：Q-1 已拍板仓库公开 → 主仓 `lifengGoogle/argus-cli` 公开、tap 仓 `lifengGoogle/homebrew-argus` 公开、Release 资产公开。由此确定三件事：
  - brew 无需任何 git 凭据，`brew install lifengGoogle/argus/argus-cli` 对匿名用户可用；
  - CI 用 `HOMEBREW_TAP_GITHUB_TOKEN`（细粒度 PAT，仅 tap 仓 contents:write）推送 formula，不共享主仓权限；
  - 产物对外可见 → 发版前必须确认二进制内**不含内网域名、测试凭据、内部路径**（建议发布流水线加一条字符串扫描闸门，例如 `internal-pkg.corp.local`、`*.corp.local`、私钥片段）；敏感内容一律走配置而非编译期常量。
- **4.4 平台矩阵**：darwin-arm64 / darwin-amd64 / linux-amd64 / linux-arm64（Q-4 暂定不含 Windows）。

---

## 5. 制品与发布流水线

- **5.1 构建矩阵与产物命名**：`argus-cli_<version>_<os>_<arch>.tar.gz` + `checksums.txt` + 签名文件 + SBOM。
- **5.2 goreleaser 配置要点**：`ldflags -X`（版本/commit/date）、`brews`（自动向 tap 提 PR/直推）、`changelog`（从 CHANGELOG.md 抽取）、`archives` 命名模板、`checksum`、`signs`（cosign keyless 或 minisign）。
- **5.3 CI 触发链**：`push tag v*` → 测试（`make test` / `contract-check` / `lint`）→ 交叉编译 → 签名 → Release → 更新 tap。**任一环失败则不发版**（不产出半成品）。
- **5.4 发版前闸门**：`contract_version` 未变则允许 patch/minor；变了必须走 CR 并同步四处（CLI/网关/executor/Connector），由 `make contract-check` 拦住。
- **5.5 macOS 签名/公证（已定：不公证）**：Q-2 无 Apple Developer 账号 → 不做签名证书与公证。由此必须接受的现实与补偿：
  - brew / `install.sh` 走 `curl` 下载，**不打 quarantine**，终端直接可运行；用户从浏览器手动点 Release 链接下载的会带 quarantine → `install.sh` 内显式 `xattr -d com.apple.quarantine`（并打印说明，不静默）；
  - 没有公证 ⇒ **完整性闸门只剩自建签名**：minisign/cosign 公钥内置到 `install.sh` 与更新器，**无签名或验签失败一律拒装**（见 8.1）；
  - 明确局限：无法用 `spctl` 校验、Apple 无法协助吊销、部分企业 EDR/MDM 可能按"未签名二进制"拦截 → 写进风险表，不假装已解决。
- **5.6 服务端产物**：gateway/executor 与 CLI **同 tag 同版本**（Q-5 已定）出包，但只挂 Release 不进 brew，并在 RUNBOOK 增加「按版本取包」的固定 URL。同 tag 的含义是版本号对齐，**不强制同步部署**。

---

## 6. 升级机制（核心章之二）

- **6.1 四种模式**（对比表：谁触发 / 改不改磁盘 / 适用安装方式 / 失败后果）
  - ① brew 托管：用户跑 `brew upgrade`，CLI 只提示
  - ② **后台自动更新**（已定采用，仅 tarball 渠道）：CLI 自己下载、验签、替换、下次启动生效
  - ③ 显式 `argus-cli upgrade`：前台可交互，能看到进度与错误
  - ④ 仅提示 `version --check`：CI / 只读环境 / 被策略禁用时
- **6.2 分流规则（按 `install_method` 决定，不可绕过）**

  | install_method | 判定依据 | 后台自动更新 | 升级提示命令 |
  |---|---|---|---|
  | brew | 可执行文件路径含 `/Cellar/argus-cli/` 或 `/opt/homebrew/` | **禁止**（改了会与 brew 记录不一致，`brew doctor` 报错、下次 upgrade 覆盖） | `brew upgrade argus-cli` |
  | tarball / install.sh | 路径在 `~/.local/bin`、`/usr/local/bin` 且非 brew 前缀 | **允许**（默认开启） | `argus-cli upgrade` |
  | go-install | 路径等于 `$(go env GOPATH)/bin` 或 buildinfo 带 `go-install` 特征 | 禁止（会被下次 `go install` 覆盖） | `go install ...@latest` |
  | 未知 | 以上都不匹配 | 关闭，仅提示 | `argus-cli doctor` 给出建议 |

- **6.3 后台自动更新实现要点**
  - **触发时机**：只在一次**真实业务调用成功结束后**异步检查（`query`/`tools`/`invoke`），`help`/`version` 不触发；不阻塞命令、不改退出码、不写 stderr 干扰 Agent 解析
  - **频率与成本**：更新清单缓存 24h（`~/.cache/argus/update.json`），24h 内最多一次网络请求；3s 超时、失败不重试（企业网络下不能变成噪音）
  - **来源**：GitHub Releases API（`/releases/latest`）为主；manifest 结构与内网镜像同构，切换只改一个 base URL（为 P2 留口）
  - **校验链**：`sha256` 必须匹配 `checksums.txt`，且 tarball 必须通过 minisign/cosign 验签（公钥编译进二进制）；任一失败 → 丢弃临时文件、保留原二进制、记一条 `doctor` 可见的事件
  - **替换方式**：下载到同目录临时文件 → `fsync` → `os.Rename` 原子覆盖；旧文件保留为 `argus-cli.old`（只留 1 个）；**不替换正在运行的进程**（macOS/Linux 上 rename 安全，但生效在下次启动）
  - **只读/无权限目录**（如 `/usr/local/bin` 属 root）→ 降级为提示，不尝试提权、不 sudo
  - **CI/容器**：检测 `CI=true`、`ARGUS_DISABLE_SELF_UPDATE=1`、非 TTY 且无 HOME 时不启用
- **6.4 回滚与防抖**：`argus-cli upgrade --rollback` 用 `.old` 还原；回滚后该版本 7 天内不再自动更新（否则会陷入"升上去-回滚-再升"的死循环）；版本只升不降，降级必须显式 `--version X.Y.Z`。
- **6.5 升级前后一致性**：
  - 凭据：Keychain service 名不变则免登录；改名场景（如 CHANGELOG 里的 `enterprise-argus-cli`）必须在升级时检测并提示 `auth login`
  - 配置：`configs/*.yaml` schema 只增字段；新增必填项要给默认值 + 警告
  - **契约闸门（自动更新的硬前提）**：若新版本的 `min_supported_contract` 高于当前 `contract_version`，**拒绝自动升级**并提示手工确认；旧 CLI 连新网关仍走 exit 7 + 升级命令
- **6.6 企业管控开关**：`ARGUS_DISABLE_SELF_UPDATE=1` / 策略文件 / channel 固定（stable|beta）/ 版本钉住 `ARGUS_PIN_VERSION`；网关侧可选下发 `min_cli_version`（新增字段属契约 CR，需评估是否进本期）。

---

## 7. 安装/升级 UX 与 Agent 协作

- **7.1 `argus-cli doctor`**：五检（PATH 可见性 / 版本与渠道 / 凭据来源 / 网关连通 / 契约兼容），单行 JSON 输出，失败给**可复制的一条修复命令**。
- **7.2 错误信息规范**：任何「版本太旧」都必须带升级命令；任何「装法冲突」都必须说明是谁在管这个二进制。
- **7.3 文档四处同步清单**：`README.md` 快速开始 / `connector/AGENT-INSTALL.md`（渠道优先级重排，源码构建降级）/ `connector/cli.json`（install + minVersion + 新字段）/ `CHANGELOG.md`（发版记录格式）。
- **7.4 Agent 侧行为**：安装前先 `version --json` 探测已装版本，避免重复安装；升级后必须复验 `auth status`。

---

## 8. 安全与合规

- **8.1 供应链（不公证后唯一闸门）**：所有产物出 `checksums.txt` + minisign/cosign 签名；`install.sh` 与后台更新器**强制验签**（缺签名文件即拒装/拒升）；构建可重现（`-trimpath`、固定 Go 版本、`-buildvcs` 关闭以免泄漏构建机路径）。
- **8.2 不引入远程代码执行面**：`curl | sh` 仅作降级且必须先验签；自更新在 brew / go-install / CI 场景一律关闭。
- **8.3 依赖白名单扩展**：现有 `make lint` 只白名单 `x/crypto` + `yaml.v3`；引入更新库（如 `minio/selfupdate`）需先改白名单并说明理由——**倾向不引入**，自更新用标准库 + `os.Rename` 手写，签名校验走外部 `minisign`/纯 Go ed25519。
- **8.4 审计**：安装/升级事件记录（版本前后、渠道、时间、验签结果），不采集用户数据。

---

## 9. 验收标准（草案编号 AC-D1~D12）

| 编号 | 验收点 |
|---|---|
| AC-D1 | 干净 macOS（无 Go）执行 `brew install lifengGoogle/argus/argus-cli` 成功，`version --json` 版本与 tag 一致 |
| AC-D2 | `go install ...@vX.Y.Z` 后 `version --json` 显示正确版本与 `install_method=go-install` |
| AC-D3 | 打 tag 后 Release 自动产出 4 平台产物 + checksums + 签名，tap formula 自动更新 |
| AC-D4 | brew 安装场景执行 `upgrade` 被拒并提示 `brew upgrade`，退出码非 0 且消息可执行 |
| AC-D5 | tarball 场景 `upgrade` 成功，旧二进制保留为 `.old`，`auth status` 仍 authenticated |
| AC-D6 | 篡改产物（改 1 字节）后安装/升级失败且原文件不变 |
| AC-D7 | 旧 CLI 连新网关返回 exit 7，message 含升级命令 |
| AC-D8 | 完全离线环境用离线包 + checksums 安装成功 |
| AC-D9 | tarball 安装 + 有新版本：一次业务调用结束后**异步**完成下载与替换，**当次调用输出与退出码不受影响**，下次启动 `version` 显示新版本 |
| AC-D10 | brew 安装场景：后台更新逻辑被跳过（无对 Cellar 的写入，日志可见"委托 brew"），24h 内不产生多余网络请求 |
| AC-D11 | 签名缺失/不符：临时文件被删、原二进制完好、`doctor` 报可见错误、24h 内不重试 |
| AC-D12 | `upgrade --rollback` 还原 `.old` 成功；回滚后 7 天内不再自动更新同一版本 |

---

## 10. 实施分期与工作量（粗估）

| 阶段 | 内容 | 估时 |
|---|---|---|
| P0（先能用） | 版本注入（ldflags + buildinfo 回退）、tag 规范（三端同 tag）、goreleaser、Release workflow、install.sh（含 checksums + minisign 验签）、brew tap + formula、二进制敏感字符串扫描闸门 | 4~6 人日 |
| P1（能升） | `version` 字段扩展、安装方式探测、`upgrade` 子命令 + **后台自动更新器**（验签/原子替换/回滚/防抖）、`doctor`、文档四处同步 | 7~10 人日 |
| P2（企业化） | 内网镜像/manifest、离线包、apt/yum（可选）、channel/pin 策略、`min_cli_version` 下发（如需） | 4~6 人日 |

> Q-2 定「不公证」→ 去掉原 P2 的公证项（省约 1 人日）；Q-3 定「后台自动更新」→ P1 从 5~8 升到 7~10（多出更新器、回滚、防抖三块）。

---

## 11. 决策记录与待拍板问题

### 已定

| 编号 | 决策 | 影响 |
|---|---|---|
| Q-1 | **仓库公开**（主仓 + tap + Release 资产均公开） | brew 匿名可用；CI 用细粒度 PAT 推 tap；**发布前必须做二进制敏感字符串扫描**（见 4.3） |
| Q-2 | **不公证**（无 Apple Developer 账号） | 浏览器下载需 `xattr -d`；**签名校验成为唯一完整性闸门**（见 5.5 / 8.1） |
| Q-3 | **允许后台自动更新** | 仅对 tarball 渠道生效；brew/go-install/CI 强制走提示；需补更新器 + 回滚 + 防抖（见 6.2~6.4） |
| Q-5 | **三端同 tag 同版本** | 版本对齐简单；同 tag ≠ 同步部署，RUNBOOK 按版本取包（见 5.6） |
| Q-6 | **用户可直连 GitHub** | 内网镜像降为 P2；P0 只做公开渠道 |

### 待拍板

- **Q-4 平台范围**：是否要 Windows？当前**暂定不含**（产物矩阵只 darwin/linux），若要则加 `windows-amd64` zip 包 + `install.ps1`，约 +1 人日。

---

## 12. 附录（正式文档时补全）

- A. 命令速查：安装 / 升级 / 回滚 / 卸载 / 诊断
- B. 目录与产物结构：tap 仓库树、Release 资产命名
- C. 版本号示例：`0.2.0`、`0.2.0-rc.1`、`0.0.0-dev+5f1b99d`
- D. 与现有文档的引用关系：`DESIGN.md`（契约）、`deploy/RUNBOOK.md`（服务端）、`connector/AGENT-INSTALL.md`（Agent 安装）
