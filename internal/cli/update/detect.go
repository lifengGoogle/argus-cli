// Package update 实现 argus-cli 的自更新（分发升级链路）：
// 感知安装方式 → 查 GitHub Release → 下载 + sha256 校验 → 原子替换（保留 .old 回滚）。
// 规约：只用标准库（依赖白名单，8.3）；brew / go install 托管安装拒绝自替换，给出对应升级命令。
package update

import (
	"path/filepath"
	"strings"
)

// 安装方式标记（version 输出的 install_method 字段同源）。
const (
	InstallBrew      = "brew"
	InstallGoInstall = "go-install"
	InstallTarball   = "tarball"
	InstallUnknown   = "unknown"
)

// DetectInstallMethod 按二进制真实路径特征判定安装方式：
// - brew：解析软链后落在 Homebrew Cellar（formula）或 Caskroom（cask，argus-cli 走此形态）；
// - go-install：位于 GOBIN / GOPATH/bin / $HOME/go/bin；
// - 其余按 tarball / unknown 处理，均允许自替换。
func DetectInstallMethod(exePath, home, gobin, gopath string) string {
	real := normalizePath(exePath)
	candidates := make([]string, 0, 4)
	candidates = append(candidates, real)
	if raw := normalizePath(exePath); raw != real {
		candidates = append(candidates, raw)
	}
	for _, p := range candidates {
		if isBrewCellar(p) {
			return InstallBrew
		}
	}
	for _, p := range candidates {
		if isGoBin(p, normalizePath(home), normalizePath(gobin), normalizePath(gopath)) {
			return InstallGoInstall
		}
	}
	return InstallTarball
}

// normalizePath 解析软链并统一为斜杠路径；路径不存在时解析其目录部分再拼回文件名
// （如待安装目标路径），均失败则原样返回。
func normalizePath(p string) string {
	if p == "" {
		return ""
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.ToSlash(r)
	}
	dir := filepath.Dir(p)
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.ToSlash(filepath.Join(r, filepath.Base(p)))
	}
	return filepath.ToSlash(p)
}

func isBrewCellar(path string) bool {
	// Cellar=formula 布局；Caskroom=cask 布局（argus-cli 经 homebrew_casks 安装的真实路径）
	return strings.Contains(path, "/Cellar/") ||
		strings.Contains(path, "/Caskroom/") ||
		strings.Contains(path, "/homebrew/Cellar/")
}

func isGoBin(path, home, gobin, gopath string) bool {
	candidates := []string{}
	if gobin != "" {
		candidates = append(candidates, gobin)
	}
	if gopath != "" {
		candidates = append(candidates, gopath+"/bin")
	}
	if home != "" {
		candidates = append(candidates, home+"/go/bin")
	}
	for _, dir := range candidates {
		if strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}
