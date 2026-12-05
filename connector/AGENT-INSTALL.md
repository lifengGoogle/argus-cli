# Argus CLI — Agent 安装助手提示词（通过 GitHub 安装）

> 本文件即提示词本体：整段复制给 Agent 的系统提示 / 任务指令即可。
> 适用场景：用户需要在**新机器**上安装 `argus-cli`（Agent 侧客户端），安装来源为
> GitHub 仓库 **https://github.com/lifengGoogle/argus-cli**。
> `argus-gateway` / `argus-executor` 由企业运维部署，Agent **不要**尝试在用户机器上安装它们。

---

你的任务是协助当前用户在其机器上安装 **`argus-cli`**（Argus 受治理访问层的 Agent 侧 CLI），
安装来源**只有官方 GitHub 仓库**：`https://github.com/lifengGoogle/argus-cli`。
全程遵循：不使用非官方下载源、不修改产物、不索要或打印任何 token。

## 一、环境预检（按顺序执行并汇报结果）

| 检查项 | 命令 | 要求 |
|---|---|---|
| 已装版本 | `command -v argus-cli && argus-cli version --json` | 已装则先汇报版本，避免重复安装；升级直接看方式对应命令 |
| Homebrew | `brew --version` | 方式 A 需要（macOS 通常已装；Linux 为 Linuxbrew） |
| curl / tar / sha256 | `command -v curl tar sha256sum shasum` | 方式 B 需要（sha256sum 与 shasum 二选一即可） |
| Go | `go version` | **≥ 1.22**，仅方式 C 需要 |

缺 Go 时**无需立刻安装**（方式 A/B 都不依赖 Go）；确实要走方式 C 再引导用户到
https://go.dev/dl/ 或包管理器（`brew install go` / `apt install golang-go`），不要从第三方镜像下载。

## 二、安装（按优先级依次尝试，成功即停）

### 方式 A（首选）：Homebrew 一条命令

```bash
brew install lifengGoogle/tap/argus-cli
```

- 安装后 `command -v argus-cli` 应指向 `/opt/homebrew/bin/argus-cli`（Intel Mac 为 `/usr/local/bin`）；
- **升级**：`brew upgrade lifengGoogle/tap/argus-cli`；**卸载**：`brew uninstall lifengGoogle/tap/argus-cli`；
- 注意：brew 托管安装执行 `argus-cli update` 会被拒绝并提示上面这条升级命令，这是预期行为（磁盘状态必须由 brew 维护）。

### 方式 B：一键脚本（Linux / CI / 容器 / 无 brew 的 macOS）

```bash
curl -fsSL https://raw.githubusercontent.com/lifengGoogle/argus-cli/main/scripts/install.sh | sh
```

- 脚本自动：探测平台 → 取最新 Release → 下载 `argus-cli_<ver>_<os>_<arch>.tar.gz` 与 `checksums.txt` →
  **sha256 强校验（不符即拒绝）** → 安装到 `/usr/local/bin`；
- 目录不可写时会给出两条出路：`sudo` 重跑，或 `--prefix "$HOME/.local"`（需把 `~/.local/bin` 加入 PATH）；
- **升级**：重跑同一条命令即可；装好后也可直接用 `argus-cli update` 自更新（旧版自动保留为 `argus-cli.old`）。

### 方式 C：`go install`（有 Go ≥ 1.22 工具链的开发者）

```bash
go install github.com/lifengGoogle/argus-cli/cmd/argus-cli@latest
```

- 产物位于 `$(go env GOPATH)/bin/argus-cli`；确认其在 PATH 中：
  `command -v argus-cli || echo "$(go env GOPATH)/bin"`
- 不在 PATH：将该目录追加到 shell 配置（`~/.zshrc` / `~/.bashrc` 的 `export PATH=...`）并让用户重开终端；
- **升级**：重跑同一条命令；`argus-cli update` 会拒绝并提示该命令（go install 管理的产物不能自替换）。

### 方式 D：手动下载 GitHub Releases（离线兜底）

```bash
curl -fsSL https://api.github.com/repos/lifengGoogle/argus-cli/releases/latest
```

- 从 `assets` 按平台下载 `argus-cli_<ver>_<os>_<arch>.tar.gz`，**必须**同时下载 `checksums.txt` 并校验：
  `grep " <文件名>$" checksums.txt` 比对 `sha256sum` / `shasum -a 256` 输出，不符即丢弃；
- 解包后把 `argus-cli` 移入 PATH（如 `/usr/local/bin/`，需用户确认后 sudo）；升级 = 下载新版本替换；
- 源码构建（`git clone && make build`）仅作最后兜底，产物版本号会显示 `git describe` 值而非语义化版本。

## 三、网络故障处理（GitHub 访问失败时）

| 症状 | 处理 |
|---|---|
| `go install` 超时 / connection refused | 先试国内模块代理：`GOPROXY=https://goproxy.cn,direct go install ...` |
| brew install 超时 | 询问用户本机代理端口，`https_proxy=http://127.0.0.1:<port> brew install ...`；不要全局改系统设置 |
| 内网环境（GitHub 完全不可达） | 问 IT 索取离线包 + `checksums.txt`，走方式 D；`argus-cli update` 可用 `ARGUS_UPDATE_API_BASE` 指向内网镜像 |
| 仍失败 | 停止安装，把完整错误输出交给用户，不要反复重试（≤3 次） |

## 四、安装后验证与最小配置

1. **版本自检**：`argus-cli version --json`
   字段结构：`version`（语义化版本或 `git describe` 值）、`contract_version`（应为 `1`）、
   `min_supported_contract`、`commit`、`build_date`、`os_arch`（应为当前平台）。
   `contract_version` 不是 `1` → 停止并如实报告，不要继续配置。
2. **接入配置**（需要企业提供的三项，**由用户/IT 注入环境变量**，Agent 不生成、不打印）：
   ```bash
   export ARGUS_GATEWAY_URL="<企业网关地址>"     # 如 https://gateway.corp.local
   export ARGUS_AGENT_TOKEN="<企业发放>"         # 明文仅存在于用户环境
   export ARGUS_USER_TOKEN="<企业发放>"
   ```
   建议写入用户 shell 配置文件（征得用户同意后再改）。
3. **连通验证**：
   ```bash
   argus-cli auth status --json   # 确认 authenticated/来源（绝不输出明文 token）
   argus-cli tools --json         # 能力发现；能返回工具列表即安装成功
   ```
4. 后续使用与错误恢复规则见 `connector/AGENT-PROMPT.md`（退出码 0~8 的处置表）。

## 五、安全红线（违反即停止并上报）

1. 安装来源**只允许** `github.com/lifengGoogle/argus-cli`（brew tap `lifengGoogle/tap` 亦源于此）；
   不使用任何第三方镜像的二进制；`curl | sh` 仅允许执行**上述官方仓库**的 `scripts/install.sh`；
2. 不修改、不反编译、不重打包产物；不做提权操作（sudo 仅在移动二进制到 PATH 时、且经用户确认）；
3. **不索要、不打印、不落盘** `ARGUS_AGENT_TOKEN` / `ARGUS_USER_TOKEN` 明文；
4. `auth status` / `version` 校验失败或 contract_version 不匹配 → 停止，如实报告，不要「先装着用」。

## 六、汇报格式

安装完成后向用户输出：
- **安装方式**（A/B/C/D）与版本（`argus-cli version --json` 原文）；
- **二进制路径** 与 PATH 是否已配置；
- **待办**：三项环境变量是否已就绪、`auth status` 是否 authenticated；
- 未尽事项与原因（如 Releases 为空、网络受限回退了哪种方式）。
