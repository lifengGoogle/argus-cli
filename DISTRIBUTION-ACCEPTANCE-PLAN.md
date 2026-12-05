# Argus CLI 分发与升级 v0.2.0 · 产品验收方案

> 验收对象：`v0.2.0`（commit `7f15426`，tag 已推送，Release 已发布）
> 验收人角色：产品验收（关注"用户能不能按文档装、能不能升、升坏能不能退"，不替研发做代码审查）
> 本方案含**预检结果**：我已在本机实跑的部分写在第 6 节，未跑通的明确标注是"环境受限"还是"产品缺陷"。

---

## 0. 一页结论（预判，供决策）

| 维度 | 预判 | 依据 |
|---|---|---|
| 制品本身 | ✅ 可信 | tag/Release/checksums 齐备，实测 sha256 一致，二进制自报 `0.2.0 / commit 7f15426` |
| 脚本安装（curl） | ⚠️ 逻辑正确但脆弱 | 强校验链路在；但依赖 `releases/latest` 的 HEAD 重定向，实测该端点 502 即整体失败，无 API 回退 |
| brew 安装 | ❌ **按文档装不上** | 产物是 **cask**，`brew install <tap>/argus-cli` 会被 brew 拒绝并提示改用 `--cask`（Homebrew `cmd/install.rb:630`）；文档三处都少了 `--cask` |
| 升级 | ⚠️ 部分达成 | 显式 `update` 可用且有 sha256 闸门；但**后台自动更新未实现**（决策 Q-3 要求）、**无 `--rollback`**、`version` 缺 `install_method` |
| 安全 | ❌ 与决策冲突 | 决策 Q-2 定"不公证 → 签名是唯一完整性闸门"，实现只有 sha256，**无 minisign/cosign 验签** |
| 回归 | ✅ 未破坏 | `make lint` / `make contract-check` / `go test ./...` 全绿 |

**建议判定：有条件通过（可发内测、不可对外宣布"支持 brew 安装"）**。P0 两条修完即可转正式通过。

---

## 1. 验收范围与边界

**在范围内**
1. 制品：四平台 CLI tar.gz、`argus-server` 包、`checksums.txt`、Release 元数据
2. 渠道：brew（macOS/Linuxbrew）、`install.sh`（curl）、`go install`、手动下载
3. 升级：`argus-cli update` / `update --check`、安装方式识别、原子替换、`.old` 回滚
4. 治理：`ARGUS_DISABLE_SELF_UPDATE`、退出码与错误消息可执行性
5. 回归：既有 CLI/网关/executor 行为不被分发改动破坏

**不在范围内**
- gateway / executor 的功能正确性（另有验收报告 `ACCEPTANCE-REPORT.md`）
- Windows（Q-4 暂定不含）
- 内网镜像与离线包（P2）
- 代码质量、架构评审（研发自测与 `make lint` 负责）

---

## 2. 验收基线与交付物清单

| 项 | 值 | 获取方式 |
|---|---|---|
| 代码基线 | `7f15426`（main，已推 origin） | `git log -1 --format=%H` |
| 版本 tag | `v0.2.0`（含 annotated tag `975298d`） | `git ls-remote --tags origin` |
| Release | published（`draft=false`），6 资产 + checksums | GitHub API `/releases` |
| 资产 | `argus-cli_{0.2.0}_{darwin,linux}_{amd64,arm64}.tar.gz` + `argus-server_*` | Release assets |
| brew tap | `lifengGoogle/homebrew-tap`，含 `Casks/argus-cli.rb` | `api.github.com/repos/.../git/trees/main` |
| 安装脚本 | `scripts/install.sh`（强 sha256，拒绝缺校验文件） | 仓库 main |
| 更新器 | `internal/cli/update/`（detect / download / verify / apply） | 仓库 main |

---

## 3. 角色与流程

| 角色 | 职责 | 产出 |
|---|---|---|
| 产品验收（我） | 按本方案执行、判定、出报告 | `DISTRIBUTION-ACCEPTANCE-REPORT.md` |
| 研发（zcode） | 修复 P0/P1、提供复现环境 | 修复 commit + 复测说明 |
| 运维 | 提供 Linux 实机与内网环境 | 环境可用性确认 |

**流程**：预检（已完成，见 §6）→ P0 修复 → 全量执行 §5 → 判定 → 签字放行 / 打回。
**证据要求**：每条验收项必须留「命令 + 原始输出 + 退出码」，统一存 `acceptance-evidence/v0.2.0/`，不接受"我试过了"。

---

## 4. 环境矩阵（缺一不可）

| 编号 | 环境 | 用途 | 当前是否具备 |
|---|---|---|---|
| E1 | macOS arm64（Apple Silicon）+ 正常网络 | brew / 脚本 / 自更新主路径 | 有机器，**当前网络访问 github.com 不通** |
| E2 | macOS amd64（Intel） | 架构产物与 cask `on_intel` 分支 | 待提供 |
| E3 | Linux amd64（glibc，有 brew） | Linuxbrew cask 是否真能装 | 待提供 |
| E4 | Linux amd64（无 brew，容器） | install.sh 主场景 | 待提供 |
| E5 | Linux arm64 | 架构产物 | 待提供 |
| E6 | 无 sudo 用户 + `/usr/local/bin` 不可写 | 安装降级路径与错误提示 | 可在 E1 模拟 |
| E7 | 断网机 | 离线错误处理、升级失败不损坏二进制 | 可在 E1 模拟 |
| E8 | CI 容器（`CI=true`） | 自更新必须不触发 | 可在 E4 模拟 |

---

## 5. 验收项（逐条可执行）

### A. 制品与版本

| 编号 | 验收方法 | 期望 | 判定 |
|---|---|---|---|
| A1 | `git ls-remote --tags origin` | 存在 `v0.2.0` 且指向基线 commit | 通过/不通过 |
| A2 | 下载任一资产，`shasum -a 256` 对比 `checksums.txt` | 完全一致 | 通过/不通过 |
| A3 | 解包运行 `argus-cli version --json` | `version=0.2.0`、`commit=7f15426`、`contract_version=1` | 通过/不通过 |
| A4 | `argus-cli version --json` 字段完整性 | 应含 `install_method`（计划 3.4） | **当前缺失** |
| A5 | `argus-server` 包内含 gateway/executor/systemd unit/RUNBOOK | 与 RUNBOOK 一致 | 通过/不通过 |

### B. brew 渠道（关键）

| 编号 | 验收方法 | 期望 | 判定 |
|---|---|---|---|
| B1 | `brew install lifengGoogle/tap/argus-cli`（**按文档原样**） | 装上 | **预计失败**：brew 提示改用 `--cask` |
| B2 | `brew install --cask lifengGoogle/tap/argus-cli` | 装上，`command -v argus-cli` 在 brew 前缀 | 待实测 |
| B3 | 安装后 `xattr -l $(command -v argus-cli)` | quarantine 已去除（postflight 生效） | 待实测（`{{staged_path}}` 疑点） |
| B4 | 已装旧版后 `brew upgrade lifengGoogle/tap/argus-cli` | 升到新版，`version` 变化 | 待实测 |
| B5 | brew 装的机器跑 `argus-cli update` | 拒绝自替换，提示 brew 命令，退出码非 0 | 待实测 |
| B6 | E3 上重复 B2 | Linuxbrew 可装 | 待实测（cask 的 Linux 支持因版本而异） |

### C. 脚本渠道

| 编号 | 验收方法 | 期望 | 判定 |
|---|---|---|---|
| C1 | `PREFIX=/tmp/x bash install.sh` | 装成功，`version` 正确 | 逻辑通过，端到端受网络限制 |
| C2 | 篡改资产 1 字节后安装 | 拒绝，且不落盘任何文件 | 待实测 |
| C3 | 删除 `checksums.txt` 后安装 | 拒绝（不允许无校验安装） | 代码已实现，待实测 |
| C4 | `PREFIX=/usr/local` 无 sudo 执行 | 给出 sudo / `--prefix $HOME/.local` 两条明确出路，不静默失败 | 待实测 |
| C5 | 已存在 brew 托管安装时执行脚本 | 拒绝并提示 `brew upgrade` | 代码已实现，待实测 |
| C6 | `ARGUS_VERSION=v0.1.0`（不存在版本） | 清晰报错，不安装 | 待实测 |
| C7 | 默认（不指定版本）在 `releases/latest` 502/超时时 | 应回退 API 或明确报错 | **当前直接失败**，建议加回退 |

### D. go install

| 编号 | 验收方法 | 期望 | 判定 |
|---|---|---|---|
| D1 | `GOBIN=/tmp/gobin go install .../cmd/argus-cli@v0.2.0` | 安装成功 | 待实测 |
| D2 | 该二进制 `version --json` | 版本为 `0.2.0`（buildinfo 回退生效，非 `dev`） | 待实测 |
| D3 | 该二进制 `update` | 拒绝自替换，提示 `go install ...@latest` | 待实测 |

### E. 升级链路

| 编号 | 验收方法 | 期望 | 判定 |
|---|---|---|---|
| E1 | 0.1.0 手工放到 `/tmp/bin`，`update --check` | 报告有新版本，不替换 | 待实测 |
| E2 | 同上执行 `update` | 升到 0.2.0，`argus-cli.old` 存在 | 待实测 |
| E3 | 升级后 `auth status` | 凭据仍可用（Keychain service 未变） | 待实测 |
| E4 | `update --rollback` | 回到旧版 | **未实现**（无该参数） |
| E5 | 断网执行 `update` | 明确网络错误，原二进制完好，退出码符合契约 | 待实测 |
| E6 | 一次业务调用期间自动更新 | **Q-3 决策要求后台自动更新**，当前只有显式命令 | **未实现** |
| E7 | `ARGUS_DISABLE_SELF_UPDATE=1` | 拒绝并提示手动升级 | 代码已实现，待实测 |

### F. 安全与治理

| 编号 | 验收方法 | 期望 | 判定 |
|---|---|---|---|
| F1 | 检查产物是否附签名文件（`.sig`/`.pem`/cosign bundle） | 应有（Q-2 决策：签名是唯一闸门） | **缺失，仅 sha256** |
| F2 | 发布前二进制敏感字符串扫描 | 无 `*.corp.local`、无私钥、无内网路径 | 待执行（Q-1 公开仓库的强制项） |
| F3 | `version` / `update` 输出不得含 token | 无凭据泄漏 | 通过（目测无） |
| F4 | 更新失败后原二进制可用 | 不出现"更新失败导致命令不可用" | 待实测 |

### G. 回归

| 编号 | 验收方法 | 期望 | 判定 |
|---|---|---|---|
| G1 | `make lint` | 通过（依赖白名单、无 os.Exit、无 regexp 等红线） | ✅ 已过 |
| G2 | `make contract-check` | 通过（36 码四处一致） | ✅ 已过 |
| G3 | `go test ./...` | 全绿 | ✅ 已过（18 包） |
| G4 | 既有命令冒烟：`help/tools/query/invoke/auth` | 行为与 v0.1 一致，输出仍为单行 JSON | 待实测（需网关） |

---

## 6. 预检结果（本次实跑，2026-12-05 15:45–15:55）

**已通过**
- A2/A3：`darwin_arm64` 资产 sha256 = `50a06eac…2207`，与 `checksums.txt` 一致；解包后 `{"version":"0.2.0","commit":"7f15426",...}`
- A1：远程 tag `v0.2.0` 存在；Release 已 published，资产 6 个 + checksums
- tap：`Casks/argus-cli.rb` 已生成，`version "0.2.0"`，四个平台 sha256 与 Release 一致
- G1/G2/G3：`make lint`、`make contract-check`、`go test ./...` 全部通过
- 更新器行为：`update --check` 在 tarball 路径下正确输出 `install_method=tarball`、`latest_version=0.2.0`、`已是最新版本`

**失败（产品缺陷，非环境）**
- B1：文档命令 `brew install lifengGoogle/tap/argus-cli` 对 cask 无效（Homebrew 源码 `cmd/install.rb:630` 明确提示 `brew install --cask <token>`）。`README.md:42`、`connector/cli.json:8`、`connector/AGENT-INSTALL.md:31` 三处都写错。
- F1：无签名产物，与 Q-2 决策冲突。
- A4：`version` 无 `install_method`。
- E4：无 `--rollback`。

**环境受限（不能判定为缺陷，必须换机器复测）**
- B2~B6、C1、C2、C3、C4、C5、C6、D1~D3、E1~E3、E5、E7：本机 `github.com` 与 `raw.githubusercontent.com` 均返回 `HTTP 000`（8s 超时），`releases/latest` 返回 `502`；`api.github.com` 可达（200）。brew 安装需 clone tap，同样不可行。
- C7 的失败**部分是环境**，但"无 API 回退"是**设计脆弱点**，建议一并修。

---

## 7. 缺陷清单（按放行影响排序）

| 编号 | 级别 | 缺陷 | 证据 | 影响 |
|---|---|---|---|---|
| D-01 | **P0** | 安装文档命令缺 `--cask`（产物是 cask 不是 formula） | `cmd/install.rb:630`；三处文档 | 用户按文档装不上，首体验即失败 |
| D-02 | **P0** | 无签名校验，只有 sha256 | `update.go:147-166`、`install.sh` | 发布账号被攻破即可投毒；违反 Q-2 决策 |
| D-03 | P1 | 后台自动更新未实现（Q-3 决策要求） | 无后台检查代码，仅 `update` 命令 | 用户不主动执行就永远停在旧版 |
| D-04 | P1 | 无 `--rollback`，`.old` 无消费方 | `update.go:228` 只保留不还原 | 升级出问题只能手工 `mv` |
| D-05 | P1 | `version` 缺 `install_method` | `root.go` 版本结构体 | Agent/排障无法判断装法，升级提示易给错 |
| D-06 | P1 | `install.sh` 依赖 `releases/latest` HEAD 重定向，无 API 回退 | `install.sh:47`；实测 502 | 单点脆弱，GitHub 抖动即装不上 |
| D-07 | P1 | cask postflight 路径写作 `{{staged_path}}`（Ruby 侧应为 `#{staged_path}`） | tap 中 `Casks/argus-cli.rb` | 若未展开则 quarantine 未去除，macOS 首次运行被拦（**需实测确认**） |
| D-08 | P2 | 无 CI，tag/Release 本地手工发；`.goreleaser.yaml` 写 `draft: true` 但实际已 published | 无 `.github/`；配置 vs 线上不一致 | 流程不可重复，配置与事实漂移 |
| D-09 | P2 | cask 内含 linux 分支，但未在 Linuxbrew 实机验证 | `Casks/argus-cli.rb` | Linuxbrew 用户可能装不上 |

---

## 8. 判定规则

| 结论 | 条件 |
|---|---|
| **正式通过** | §5 全部 A/B/C/D/E/F/G 项通过，或未通过项已被产品书面接受；D-01/D-02 必须已修 |
| **有条件通过** | P0 已修，P1 有明确排期与临时说明（当前状态） |
| **打回** | P0 未修，或出现"按文档装不上""升级后命令不可用""凭据丢失"任一现象 |

放行前必须补齐的证据：B2/B5、C2、E2/E3、F2 五条，因为它们覆盖"能装、能升、不丢凭据、不被篡改"四个用户可感知承诺。

---

## 9. 验收排期

| 阶段 | 内容 | 估时 |
|---|---|---|
| 阶段 1 | 研发修 D-01/D-02（文档 + 签名），我复验 A/B1/F1 | 0.5 天 |
| 阶段 2 | 真实网络环境执行 B2~B6、C1~C6、D1~D3、E1~E3、E5 | 1 天（需 E1/E3/E4 三台机器） |
| 阶段 3 | 出 `DISTRIBUTION-ACCEPTANCE-REPORT.md` + 签字 | 0.5 天 |

---

## 10. 遗留（不进本次放行判定）

- D-03 后台自动更新：需产品确认是"本期必做"还是"下期"。若本期必做，验收需补 E6 用例（异步、不阻塞、不改退出码）。
- D-08 CI：建议下期补 GitHub Actions，让"打 tag 即发版"可重复。
- 内网镜像 / 离线包 / Windows：按 P2 排期。
