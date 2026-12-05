#!/usr/bin/env bash
# Argus CLI 一键安装脚本（curl 渠道，主要面向无 Homebrew 的 Linux / CI / 容器）：
#   curl -fsSL https://raw.githubusercontent.com/lifengGoogle/argus-cli/main/scripts/install.sh | bash
# 或分步执行：
#   bash install.sh [--prefix /usr/local]
# 行为：探测平台 → 取最新 Release → 下载 tar.gz + checksums.txt → sha256 强校验 → 解包安装。
# 环境变量：PREFIX（安装前缀，默认 /usr/local）、ARGUS_VERSION（指定版本，默认最新）。
set -euo pipefail

REPO="lifengGoogle/argus-cli"
PREFIX="${PREFIX:-/usr/local}"
WANT_VERSION="${ARGUS_VERSION:-}"

say() { printf '%s\n' "$*" >&2; }
die() { say "install.sh: $*"; exit 1; }

# ---- 参数：--prefix DIR ----
while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) [ $# -ge 2 ] || die "--prefix 需要一个目录参数"; PREFIX="$2"; shift 2 ;;
    --prefix=*) PREFIX="${1#--prefix=}"; shift ;;
    -h|--help) sed -n '2,8p' "$0"; exit 0 ;;
    *) die "未知参数：$1（仅支持 --prefix DIR）" ;;
  esac
done

# ---- 平台探测 ----
case "$(uname -s)" in
  Darwin) OS="darwin" ;;
  Linux) OS="linux" ;;
  *) die "暂不支持的平台：$(uname -s)（仅 darwin/linux；Windows 请手动下载 Release 产物）" ;;
esac
case "$(uname -m)" in
  arm64|aarch64) ARCH="arm64" ;;
  x86_64|amd64) ARCH="amd64" ;;
  *) die "暂不支持的架构：$(uname -m)" ;;
esac

need() { command -v "$1" >/dev/null 2>&1 || die "缺少依赖命令：$1"; }
need curl; need tar
command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 \
  || die "缺少依赖命令：sha256sum 或 shasum（二选一即可）"

# ---- 解析最新版本 tag（跟随 releases/latest 重定向）----
if [ -z "$WANT_VERSION" ]; then
  say "==> 查询最新版本 ..."
  LOCATION="$(curl -fsSIL -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")" \
    || die "无法访问 GitHub Releases（内网环境请设置 ARGUS_VERSION 并走镜像下载）"
  TAG="${LOCATION##*/}"
  case "$TAG" in v*) ;; *) die "解析最新版本失败：$LOCATION" ;; esac
else
  TAG="$WANT_VERSION"
  case "$TAG" in v*) ;; *) TAG="v${TAG}" ;; esac
fi
VERSION="${TAG#v}"
say "==> 目标版本：${TAG}（${OS}/${ARCH}）"

# ---- 下载产物与校验文件 ----
BASE="https://github.com/${REPO}/releases/download/${TAG}"
ASSET="argus-cli_${VERSION}_${OS}_${ARCH}.tar.gz"
TMPDIR_DL="$(mktemp -d /tmp/argus-install.XXXXXX)"
trap 'rm -rf "$TMPDIR_DL"' EXIT

say "==> 下载 ${ASSET} ..."
curl -fsSL -o "$TMPDIR_DL/$ASSET" "${BASE}/${ASSET}" || die "下载产物失败：${BASE}/${ASSET}"
curl -fsSL -o "$TMPDIR_DL/checksums.txt" "${BASE}/checksums.txt" || die "下载 checksums.txt 失败（无校验文件拒绝安装）"

# ---- sha256 强校验（缺失/不符一律拒绝，8.1）----
EXPECTED="$(grep " ${ASSET}\$" "$TMPDIR_DL/checksums.txt" | awk '{print $1}')"
[ -n "$EXPECTED" ] || die "checksums.txt 中缺少 ${ASSET} 的校验值，拒绝安装"
if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "$TMPDIR_DL/$ASSET" | awk '{print $1}')"
else
  ACTUAL="$(shasum -a 256 "$TMPDIR_DL/$ASSET" | awk '{print $1}')"
fi
[ "$ACTUAL" = "$EXPECTED" ] || die "sha256 校验失败（期望 ${EXPECTED}，实际 ${ACTUAL}），产物可能被篡改，已放弃安装"
say "==> sha256 校验通过"

# ---- 解包 ----
tar -xzf "$TMPDIR_DL/$ASSET" -C "$TMPDIR_DL"
[ -f "$TMPDIR_DL/argus-cli" ] || die "产物包内未找到 argus-cli 二进制"

# ---- 安装（brew 托管冲突检测）----
DEST_BIN="${PREFIX}/bin"
if [ -e "${DEST_BIN}/argus-cli" ]; then
  case "$(readlink -f "${DEST_BIN}/argus-cli" 2>/dev/null || echo "${DEST_BIN}/argus-cli")" in
    */Cellar/*) die "检测到 Homebrew 托管安装，请改用: brew upgrade lifengGoogle/tap/argus-cli" ;;
  esac
fi
if [ ! -w "$DEST_BIN" ] && [ "$(id -u)" != "0" ]; then
  say "==> 目录 ${DEST_BIN} 不可写。两种选择："
  say "    1) sudo 重跑本脚本；"
  say "    2) 指定用户目录前缀重跑：--prefix \"\$HOME/.local\"（注意把 \$HOME/.local/bin 加入 PATH）"
  die "安装目录不可写"
fi
mkdir -p "$DEST_BIN"
mv "$TMPDIR_DL/argus-cli" "${DEST_BIN}/argus-cli"
chmod 0755 "${DEST_BIN}/argus-cli"

say "==> 安装完成：${DEST_BIN}/argus-cli"
"${DEST_BIN}/argus-cli" --version || true
case ":${PATH}:" in
  *":${DEST_BIN}:"*) ;;
  *) say "提示：${DEST_BIN} 不在 PATH 中，请将其加入 PATH 后使用 argus-cli" ;;
esac
say "后续升级：重跑本脚本，或 brew 安装用户直接 brew upgrade lifengGoogle/tap/argus-cli"
