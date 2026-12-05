package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectInstallMethod(t *testing.T) {
	home := t.TempDir()
	cellar := filepath.Join(home, "opt", "homebrew", "Cellar", "argus-cli", "0.1.0", "bin")
	if err := os.MkdirAll(cellar, 0o755); err != nil {
		t.Fatal(err)
	}
	cellarBin := filepath.Join(cellar, "argus-cli")
	if err := os.WriteFile(cellarBin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	// cask 安装的真实布局是 Caskroom 而非 Cellar
	caskroom := filepath.Join(home, "opt", "homebrew", "Caskroom", "argus-cli", "0.2.0")
	if err := os.MkdirAll(caskroom, 0o755); err != nil {
		t.Fatal(err)
	}
	caskBin := filepath.Join(caskroom, "argus-cli")
	if err := os.WriteFile(caskBin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	// brew 的 /opt/homebrew/bin 软链：解析后应落在 Cellar
	linkDir := filepath.Join(home, "opt", "homebrew", "bin")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(linkDir, "argus-cli")
	if err := os.Symlink(cellarBin, link); err != nil {
		t.Fatal(err)
	}
	goBin := filepath.Join(home, "go", "bin")
	if err := os.MkdirAll(goBin, 0o755); err != nil {
		t.Fatal(err)
	}
	goBinFile := filepath.Join(goBin, "argus-cli")
	if err := os.WriteFile(goBinFile, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	gpBin := filepath.Join(home, "gopath", "bin")
	if err := os.MkdirAll(gpBin, 0o755); err != nil {
		t.Fatal(err)
	}
	gpFile := filepath.Join(gpBin, "argus-cli")
	if err := os.WriteFile(gpFile, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(t.TempDir(), "argus-cli")
	if err := os.WriteFile(plain, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		path, gobin, gopath, want string
	}{
		{link, "", "", InstallBrew},                                   // 软链解析进 Cellar → brew
		{cellarBin, "", "", InstallBrew},                              // 直连 Cellar → brew
		{caskBin, "", "", InstallBrew},                                // Caskroom（cask 布局）→ brew
		{goBinFile, "", "", InstallGoInstall},                         // $HOME/go/bin → go-install
		{gpFile, "", filepath.Join(home, "gopath"), InstallGoInstall}, // GOPATH/bin → go-install
		{plain, filepath.Dir(plain), "", InstallGoInstall},            // GOBIN 命中 → go-install
		{plain, "", "", InstallTarball},                               // 普通目录 → tarball
	}
	for _, c := range cases {
		if got := DetectInstallMethod(c.path, home, c.gobin, c.gopath); got != c.want {
			t.Errorf("Detect(%q)=%q 期望 %q", c.path, got, c.want)
		}
	}
}

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.0", "0.2.0", -1},
		{"0.2.0", "0.2.0", 0},
		{"0.2.1", "0.2.0", 1},
		{"v0.1.0", "0.2.0", -1},
		{"0.2.0-rc.1", "0.2.0", -1},
		{"dev", "0.0.1", -1},   // 占位值恒小于正式版本
		{"1.0", "0.9.9", 1},    // 段数不足按 0 补齐
		{"", "0.0.1", -1},
	}
	for _, c := range cases {
		if got := CompareVersion(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q,%q)=%d 期望 %d", c.a, c.b, got, c.want)
		}
	}
}

// makeTgz 构造只含 name 一个文件的 tar.gz 产物。
func makeTgz(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// serveRelease 起一个同构 GitHub Release API 假更新源；fn 自定义产物内容，返回服务地址。
func serveRelease(t *testing.T, assetName string, assetBody []byte, includeChecksums bool, extraMux func(r *http.ServeMux)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	assets := []map[string]any{{"id": 42, "name": assetName, "browser_download_url": ""}}
	checksums := ""
	if includeChecksums {
		checksums = hexSum(assetBody) + "  " + assetName + "\n"
		assets = append(assets, map[string]any{"id": 43, "name": "checksums.txt", "browser_download_url": ""})
	}
	srv := httptest.NewServer(mux)
	meta := map[string]any{"tag_name": "v0.2.0"}
	for _, a := range assets {
		a["browser_download_url"] = srv.URL + "/dl/" + a["name"].(string)
	}
	meta["assets"] = assets
	bin, _ := json.Marshal(meta)
	mux.HandleFunc("/repos/lifengGoogle/argus-cli/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bin)
	})
	mux.HandleFunc("/dl/"+assetName, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(assetBody)
	})
	mux.HandleFunc("/dl/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(checksums))
	})
	// API octet-stream 资产端点（fetchAssetBytes 回退路径）
	mux.HandleFunc("/repos/lifengGoogle/argus-cli/releases/assets/42", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/octet-stream" {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		_, _ = w.Write(assetBody)
	})
	mux.HandleFunc("/repos/lifengGoogle/argus-cli/releases/assets/43", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/octet-stream" {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		_, _ = w.Write([]byte(checksums))
	})
	if extraMux != nil {
		extraMux(mux)
	}
	t.Cleanup(srv.Close)
	return srv
}

func updateDeps(exe, apiBase string) Deps {
	return Deps{
		ExePath:        exe,
		Getenv:         func(k string) string { if k == "ARGUS_UPDATE_API_BASE" { return apiBase }; return "" },
		HTTPClient:     http.DefaultClient,
		GOOS:           "darwin",
		GOARCH:         "arm64",
		CurrentVersion: "0.1.0",
	}
}

func TestUpdate_FullFlow_ReplacesBinaryWithBackup(t *testing.T) {
	tgz := makeTgz(t, "argus-cli", "NEWBIN-v0.2.0")
	srv := serveRelease(t, "argus-cli_0.2.0_darwin_arm64.tar.gz", tgz, true, nil)

	exe := filepath.Join(t.TempDir(), "argus-cli")
	if err := os.WriteFile(exe, []byte("OLDBIN-v0.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, eb := Run(context.Background(), updateDeps(exe, srv.URL))
	if eb != nil {
		t.Fatalf("更新失败: %s", eb.Message)
	}
	if !res.UpdatePerformed || res.LatestVersion != "0.2.0" {
		t.Fatalf("结果不符: %+v", res)
	}
	got, err := os.ReadFile(exe)
	if err != nil || string(got) != "NEWBIN-v0.2.0" {
		t.Fatalf("二进制未替换: %s %v", got, err)
	}
	backup, err := os.ReadFile(exe + ".old")
	if err != nil || string(backup) != "OLDBIN-v0.1.0" {
		t.Fatalf("旧版本备份缺失或内容不符: %v", err)
	}
	// 替换后不应残留临时文件
	if _, err := os.Stat(exe + ".new"); !os.IsNotExist(err) {
		t.Fatalf("临时文件未清理: %v", err)
	}
}

func TestUpdate_BrewManaged_RefusedWithUpgradeCommand(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "Cellar", "argus-cli", "0.1.0", "bin", "argus-cli")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("OLDBIN"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := serveRelease(t, "argus-cli_0.2.0_darwin_arm64.tar.gz", []byte("x"), true, nil)
	_, eb := Run(context.Background(), updateDeps(exe, srv.URL))
	if eb == nil || eb.Code != "CLI_CONFIG_INVALID" || eb.ExitCode != 1 {
		t.Fatalf("brew 场景应 exit 1 / CLI_CONFIG_INVALID: %+v", eb)
	}
	if !strings.Contains(eb.Message, "brew upgrade") {
		t.Fatalf("提示应含可复制的 brew upgrade 命令: %s", eb.Message)
	}
}

func TestUpdate_GoInstallManaged_RefusedWithInstallCommand(t *testing.T) {
	home := t.TempDir()
	goBin := filepath.Join(home, "go", "bin", "argus-cli")
	if err := os.MkdirAll(filepath.Dir(goBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goBin, []byte("OLDBIN"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := serveRelease(t, "argus-cli_0.2.0_darwin_arm64.tar.gz", []byte("x"), true, nil)
	d := updateDeps(goBin, srv.URL)
	d.Getenv = func(k string) string {
		if k == "ARGUS_UPDATE_API_BASE" {
			return srv.URL
		}
		if k == "HOME" {
			return home
		}
		return ""
	}
	_, eb := Run(context.Background(), d)
	if eb == nil || !strings.Contains(eb.Message, "go install github.com/lifengGoogle/argus-cli") {
		t.Fatalf("go install 场景应给出对应命令: %+v", eb)
	}
}

func TestUpdate_DirectDownloadFails_FallsBackToAPIAssetEndpoint(t *testing.T) {
	assetName := "argus-cli_0.2.0_darwin_arm64.tar.gz"
	tgz := makeTgz(t, "argus-cli", "NEWBIN-via-api-fallback")
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	meta := map[string]any{
		"tag_name": "v0.2.0",
		"assets": []map[string]any{
			{"id": int64(42), "name": assetName, "browser_download_url": srv.URL + "/dl/" + assetName},
			{"id": int64(43), "name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
		},
	}
	bin, _ := json.Marshal(meta)
	mux.HandleFunc("/repos/lifengGoogle/argus-cli/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bin)
	})
	// 直连下载端点恒 500，模拟 github.com 下载 CDN 不可达
	mux.HandleFunc("/dl/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	// API octet-stream 端点正常服务
	checksums := hexSum(tgz) + "  " + assetName + "\n"
	mux.HandleFunc("/repos/lifengGoogle/argus-cli/releases/assets/42", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/octet-stream" {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		_, _ = w.Write(tgz)
	})
	mux.HandleFunc("/repos/lifengGoogle/argus-cli/releases/assets/43", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/octet-stream" {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		_, _ = w.Write([]byte(checksums))
	})

	exe := filepath.Join(t.TempDir(), "argus-cli")
	if err := os.WriteFile(exe, []byte("OLDBIN"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, eb := Run(context.Background(), updateDeps(exe, srv.URL))
	if eb != nil {
		t.Fatalf("回退下载应成功: %s", eb.Message)
	}
	if !res.UpdatePerformed {
		t.Fatalf("应完成替换: %+v", res)
	}
	if got, _ := os.ReadFile(exe); string(got) != "NEWBIN-via-api-fallback" {
		t.Fatalf("回退下载的二进制内容不符: %s", got)
	}
}

func TestUpdate_ChecksumMismatch_RejectedAndOriginalIntact(t *testing.T) {
	assetName := "argus-cli_0.2.0_darwin_arm64.tar.gz"
	tgz := makeTgz(t, "argus-cli", "TAMPERED-BODY")
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	meta := map[string]any{
		"tag_name": "v0.2.0",
		"assets": []map[string]string{
			{"name": assetName, "browser_download_url": srv.URL + "/dl/" + assetName},
			{"name": "checksums.txt", "browser_download_url": srv.URL + "/dl/checksums.txt"},
		},
	}
	bin, _ := json.Marshal(meta)
	mux.HandleFunc("/repos/lifengGoogle/argus-cli/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bin)
	})
	mux.HandleFunc("/dl/"+assetName, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tgz)
	})
	mux.HandleFunc("/dl/checksums.txt", func(w http.ResponseWriter, _ *http.Request) {
		// 故意写入错误摘要，模拟产物被篡改
		_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  " + assetName + "\n"))
	})

	exe := filepath.Join(t.TempDir(), "argus-cli")
	if err := os.WriteFile(exe, []byte("OLDBIN"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, eb := Run(context.Background(), updateDeps(exe, srv.URL))
	if eb == nil || !strings.Contains(eb.Message, "sha256 校验失败") {
		t.Fatalf("应因 sha256 不符拒绝: %+v", eb)
	}
	got, rerr := os.ReadFile(exe)
	if rerr != nil || string(got) != "OLDBIN" {
		t.Fatalf("校验失败后原二进制不得被改动: %s %v", got, rerr)
	}
	if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
		t.Fatalf("拒绝更新时不应产生备份文件: %v", err)
	}
}

func TestUpdate_AlreadyLatest_NoReplace(t *testing.T) {
	tgz := makeTgz(t, "argus-cli", "NEW")
	srv := serveRelease(t, "argus-cli_0.2.0_darwin_arm64.tar.gz", tgz, true, nil)
	exe := filepath.Join(t.TempDir(), "argus-cli")
	if err := os.WriteFile(exe, []byte("SAME"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := updateDeps(exe, srv.URL)
	d.CurrentVersion = "0.2.0"
	res, eb := Run(context.Background(), d)
	if eb != nil {
		t.Fatalf("检查失败: %s", eb.Message)
	}
	if res.UpdatePerformed {
		t.Fatalf("同版本不得触发替换: %+v", res)
	}
}

func TestUpdate_CheckOnly_NoReplace(t *testing.T) {
	tgz := makeTgz(t, "argus-cli", "NEW")
	srv := serveRelease(t, "argus-cli_0.2.0_darwin_arm64.tar.gz", tgz, true, nil)
	exe := filepath.Join(t.TempDir(), "argus-cli")
	if err := os.WriteFile(exe, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := updateDeps(exe, srv.URL)
	d.CheckOnly = true
	res, eb := Run(context.Background(), d)
	if eb != nil || res.UpdatePerformed || !strings.Contains(res.Message, "0.2.0") {
		t.Fatalf("--check 只应提示不应替换: %+v %v", res, eb)
	}
	if got, _ := os.ReadFile(exe); string(got) != "OLD" {
		t.Fatalf("--check 不得改动二进制: %s", got)
	}
}

func TestUpdate_MissingPlatformAsset_Rejected(t *testing.T) {
	// 产物名是 linux 平台，darwin 应拒绝
	tgz := makeTgz(t, "argus-cli", "NEW")
	srv := serveRelease(t, "argus-cli_0.2.0_linux_amd64.tar.gz", tgz, true, nil)
	exe := filepath.Join(t.TempDir(), "argus-cli")
	if err := os.WriteFile(exe, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, eb := Run(context.Background(), updateDeps(exe, srv.URL))
	if eb == nil || !strings.Contains(eb.Message, "darwin/arm64") {
		t.Fatalf("缺平台产物应明确报错: %+v", eb)
	}
}
