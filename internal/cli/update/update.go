package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// 默认更新源：GitHub Release API。内网镜像经 ARGUS_UPDATE_API_BASE 覆盖（同构响应）。
const DefaultAPIBase = "https://api.github.com"

const repoOwnerRepo = "repos/lifengGoogle/argus-cli/releases/latest"

// maxBinaryBytes 是单二进制解包上限，防止异常产物撑爆内存。
const maxBinaryBytes = 64 << 20

// Release 是 GitHub Release API 的最小解析结构（同构内网镜像沿用同字段）。
type Release struct {
	TagName string         `json:"tag_name"`
	Assets  []ReleaseAsset `json:"assets"`
}

// ReleaseAsset 是 Release 下的一个产物文件。
type ReleaseAsset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// LatestRelease 拉取最新 Release 元数据。
func LatestRelease(ctx context.Context, apiBase string, hc *http.Client) (*Release, error) {
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	url := strings.TrimRight(apiBase, "/") + "/" + repoOwnerRepo
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("更新源返回 HTTP %d", resp.StatusCode)
	}
	var r Release
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&r); err != nil {
		return nil, err
	}
	if r.TagName == "" {
		return nil, fmt.Errorf("更新源响应缺少 tag_name")
	}
	return &r, nil
}

// Version 返回去掉 v 前缀的语义化版本号。
func (r *Release) Version() string { return strings.TrimPrefix(r.TagName, "v") }

// AssetFor 定位当前平台 CLI 产物：argus-cli_<ver>_<os>_<arch>.tar.gz。
func (r *Release) AssetFor(goos, goarch string) (ReleaseAsset, bool) {
	want := fmt.Sprintf("argus-cli_%s_%s_%s.tar.gz", r.Version(), goos, goarch)
	for _, a := range r.Assets {
		if a.Name == want {
			return a, true
		}
	}
	return ReleaseAsset{}, false
}

// ChecksumsAsset 定位 checksums.txt 产物。
func (r *Release) ChecksumsAsset() (ReleaseAsset, bool) {
	for _, a := range r.Assets {
		if a.Name == "checksums.txt" {
			return a, true
		}
	}
	return ReleaseAsset{}, false
}

// CompareVersion 比较两个点分版本号（语义：a<b → -1）。
// 规则：去掉 v 前缀后按数值比较；同基础版本时预发布（-rc.x 等）低于正式版；
// 解析失败按 0 处理，保证 dev 等占位值恒小于任何正式版本。
func CompareVersion(a, b string) int {
	pa, preA := versionParts(a)
	pb, preB := versionParts(b)
	if c := compareParts(pa, pb); c != 0 {
		return c
	}
	switch {
	case preA == preB:
		return 0
	case preA && !preB:
		return -1
	default:
		return 1
	}
}

func versionParts(v string) ([3]int, bool) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	pre := false
	if i := strings.Index(v, "-"); i >= 0 {
		pre = true
		v = v[:i]
	}
	if i := strings.Index(v, "+"); i >= 0 {
		v = v[:i]
	}
	var out [3]int
	for i, p := range strings.SplitN(v, ".", 3) {
		n, _ := strconv.Atoi(strings.TrimSpace(p))
		if i >= len(out) {
			break
		}
		out[i] = n
	}
	return out, pre
}

func compareParts(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// DownloadVerified 下载产物并强制校验 sha256（与 checksums.txt 对应行比对，缺失/不符均拒绝）。
func DownloadVerified(ctx context.Context, hc *http.Client, apiBase string, asset, checksums ReleaseAsset) ([]byte, error) {
	sums, err := fetchAssetBytes(ctx, hc, apiBase, checksums)
	if err != nil {
		return nil, fmt.Errorf("下载 checksums.txt 失败: %w", err)
	}
	want, err := findChecksum(string(sums), asset.Name)
	if err != nil {
		return nil, err
	}
	data, err := fetchAssetBytes(ctx, hc, apiBase, asset)
	if err != nil {
		return nil, fmt.Errorf("下载 %s 失败: %w", asset.Name, err)
	}
	got := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(got[:]), want) {
		return nil, fmt.Errorf("产物 sha256 校验失败（期望 %s，实际 %s），已放弃更新", want, hex.EncodeToString(got[:]))
	}
	return data, nil
}

// findChecksum 在 goreleaser 产物格式的 checksums.txt 中查产物对应摘要。
func findChecksum(content, name string) (string, error) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == name {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("checksums.txt 中缺少 %s 的校验值", name)
}

func httpGet(ctx context.Context, hc *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBinaryBytes))
}

// fetchAssetBytes 下载 Release 产物：先走 browser_download_url（github.com 下载 CDN）；
// 失败时回退 api.github.com 的 octet-stream 资产端点——两者可达性常常不同
// （受限网络下 api.github.com 往往仍通），内网镜像走 ARGUS_UPDATE_API_BASE 同构路径。
func fetchAssetBytes(ctx context.Context, hc *http.Client, apiBase string, asset ReleaseAsset) ([]byte, error) {
	data, directErr := httpGet(ctx, hc, asset.BrowserDownloadURL)
	if directErr == nil {
		return data, nil
	}
	if asset.ID == 0 {
		return nil, directErr
	}
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	apiURL := strings.TrimRight(apiBase, "/") + "/repos/lifengGoogle/argus-cli/releases/assets/" + strconv.FormatInt(asset.ID, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, directErr
	}
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := hc.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, directErr // 回退失败保留原始错误语义
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, maxBinaryBytes))
}

// ExtractBinary 从 tar.gz 中提取指定二进制（仅接受根目录普通文件，防路径穿越）。
func ExtractBinary(tgz []byte, name string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return nil, fmt.Errorf("产物不是合法 gzip: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("产物 tar 解析失败: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != name || strings.ContainsRune(hdr.Name, '/') || strings.ContainsRune(hdr.Name, '\\') {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxBinaryBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxBinaryBytes {
			return nil, fmt.Errorf("产物二进制超过 %d 字节上限", maxBinaryBytes)
		}
		return data, nil
	}
	return nil, fmt.Errorf("产物包内未找到 %s", name)
}

// ApplyUpdate 原子替换目标二进制：新文件写入同目录临时名 → 保留旧版为 <path>.old → rename。
// 任一步失败都不动原文件（回滚语义：恢复 .old 覆盖回去）。
func ApplyUpdate(exePath string, newBin []byte) (backupPath string, err error) {
	real := exePath
	if r, e := filepath.EvalSymlinks(exePath); e == nil {
		real = r
	}
	dir := filepath.Dir(real)
	tmp := filepath.Join(dir, filepath.Base(real)+".new")
	backup := real + ".old"

	if werr := os.WriteFile(tmp, newBin, 0o755); werr != nil {
		return "", fmt.Errorf("目标目录不可写，无法写入更新文件: %w", werr)
	}
	// 备份旧版：读取失败/写出失败立即清理临时文件并放弃
	old, rerr := os.ReadFile(real)
	if rerr != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("读取当前二进制失败: %w", rerr)
	}
	if werr := os.WriteFile(backup, old, 0o755); werr != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("备份旧版本失败: %w", werr)
	}
	if rerr := os.Rename(tmp, real); rerr != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("替换二进制失败: %w", rerr)
	}
	return backup, nil
}

// Deps 是自更新的可替换依赖（测试注入）。
type Deps struct {
	ExePath        string
	Getenv         func(string) string
	HTTPClient     *http.Client
	GOOS, GOARCH   string
	CheckOnly      bool
	CurrentVersion string
}

// Result 是自更新结果（经 render 单出口输出）。
type Result struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	InstallMethod   string `json:"install_method"`
	UpdatePerformed bool   `json:"update_performed"`
	BackupPath      string `json:"backup_path,omitempty"`
	Message         string `json:"message"`
}

// Run 执行一次「检查 →（按需）更新」；失败返回契约错误体（class→exit 由既有映射完成，不新增退出码）。
func Run(ctx context.Context, d Deps) (*Result, *contract.ErrorBody) {
	getenv := d.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	method := DetectInstallMethod(d.ExePath, getenv("HOME"), getenv("GOBIN"), getenv("GOPATH"))

	// 托管安装拒绝自替换：brew 记录与磁盘必须由 brew 维护，go install 由模块缓存维护
	switch method {
	case InstallBrew:
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).
			WithMessage("检测到 Homebrew 托管安装，请运行: brew upgrade lifengGoogle/tap/argus-cli")
	case InstallGoInstall:
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).
			WithMessage("检测到 go install 安装，请运行: go install github.com/lifengGoogle/argus-cli/cmd/argus-cli@latest")
	}
	if getenv("ARGUS_DISABLE_SELF_UPDATE") == "1" {
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).
			WithMessage("自更新已被 ARGUS_DISABLE_SELF_UPDATE=1 禁用，请手动安装新版本")
	}

	res := &Result{CurrentVersion: d.CurrentVersion, InstallMethod: method}
	rel, err := LatestRelease(ctx, getenv("ARGUS_UPDATE_API_BASE"), d.HTTPClient)
	if err != nil {
		return nil, contract.NewError(contract.CodeNetworkUnreachable).WithMessage("获取最新版本失败: " + err.Error())
	}
	res.LatestVersion = rel.Version()
	if CompareVersion(d.CurrentVersion, res.LatestVersion) >= 0 {
		res.Message = "已是最新版本"
		return res, nil
	}
	if d.CheckOnly {
		res.Message = "有新版本 " + res.LatestVersion + "，运行 argus-cli update 升级"
		return res, nil
	}

	asset, ok := rel.AssetFor(d.GOOS, d.GOARCH)
	if !ok {
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).
			WithMessage("最新 Release 无当前平台产物（" + d.GOOS + "/" + d.GOARCH + "），请到 GitHub Releases 手动下载")
	}
	checksums, ok := rel.ChecksumsAsset()
	if !ok {
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).
			WithMessage("最新 Release 缺少 checksums.txt，拒绝无校验更新")
	}
	tgz, derr := DownloadVerified(ctx, d.HTTPClient, getenv("ARGUS_UPDATE_API_BASE"), asset, checksums)
	if derr != nil {
		return nil, contract.NewError(contract.CodeNetworkUnreachable).WithMessage(derr.Error())
	}
	bin, xerr := ExtractBinary(tgz, "argus-cli")
	if xerr != nil {
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).WithMessage(xerr.Error())
	}
	backup, aerr := ApplyUpdate(d.ExePath, bin)
	if aerr != nil {
		return nil, contract.NewError(contract.CodeCLIConfigInvalid).WithMessage(aerr.Error())
	}
	res.UpdatePerformed = true
	res.BackupPath = backup
	res.Message = "已更新到 " + res.LatestVersion + "（旧版本备份于 " + backup + "），重新运行 argus-cli 生效"
	return res, nil
}
