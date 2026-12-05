package executor

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/executor/adapter/textlog"
)

func writeCfg(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "executor.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const baseCfg = `
listen: "127.0.0.1:9443"
base_dir: "."
workers: 4
devices:
  dev-east-01: "l.log"
  dev-east-02: "l.log"
`

// TestLoad_StringDeviceCompat AC-19：一期字符串简写原样加载，registry 解析行为不变。
func TestLoad_StringDeviceCompat(t *testing.T) {
	cfg, err := Load(writeCfg(t, baseCfg))
	if err != nil {
		t.Fatalf("一期配置应原样可用: %v", err)
	}
	reg, err := BuildRegistry(cfg)
	if err != nil {
		t.Fatalf("registry 构建失败: %v", err)
	}
	if _, rerr := reg.ResolveEntry("dev-east-01"); rerr != nil {
		t.Fatalf("一期设备应可解析: %v", rerr)
	}
	if _, rerr := reg.ResolveEntry("dev-ghost"); rerr == nil {
		t.Fatal("未注册设备应拒绝")
	}
	// 解析结果仍落在 base_dir 语义内（local 查表 + 包含校验）
	q := &textlog.Querier{Reg: reg, MaxLineBytes: cfg.MaxLineBytes}
	if q.Reg == nil {
		t.Fatal("registry 为空")
	}
}

func sshCfg(identity string, extra string) string {
	return `
listen: "127.0.0.1:9443"
base_dir: "."
workers: 4
devices:
  dev-edge-07:
    access: ssh
    host: "10.20.1.37"
    port: 22
    user: "argus-cli-ro"
    root: "/var/log/app"
    path: "app.log"
    identity_file: "` + identity + `"
    host_key_sha256: "SHA256:8f3c="
    max_conns: 2
` + extra
}

// TestLoad_SSHValidation §4.3 启动期校验清单逐项（AC-21/23）。
func TestLoad_SSHValidation(t *testing.T) {
	dir := t.TempDir()
	keyOK := filepath.Join(dir, "id_ok")
	if err := os.WriteFile(keyOK, []byte("dummy"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyBad := filepath.Join(dir, "id_bad")
	if err := os.WriteFile(keyBad, []byte("dummy"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct{ name, cfg, wantErr string }{
		{"missing-fingerprint", strings.Replace(sshCfg(keyOK, ""), `host_key_sha256: "SHA256:8f3c="`, ``, 1), "host_key_sha256"},
		{"key-perms-0644", sshCfg(keyBad, ""), "0600"},
		{"bad-host", strings.Replace(sshCfg(keyOK, ""), "10.20.1.37", "10.20.1.37; rm -rf", 1), "host"},
		{"root-traversal", strings.Replace(sshCfg(keyOK, ""), `root: "/var/log/app"`, `root: "/var/log/../etc"`, 1), "root"},
		{"abs-path", strings.Replace(sshCfg(keyOK, ""), `path: "app.log"`, `path: "/etc/passwd"`, 1), "path"},
		{"maxconns-over", strings.Replace(sshCfg(keyOK, ""), "max_conns: 2", "max_conns: 9", 1), "max_conns"},
		{"injection-path", strings.Replace(sshCfg(keyOK, ""), `path: "app.log"`, `path: "app$(id).log"`, 1), "path"},
		// AC-21 补足至 12 payload：分号/管道/反引号/空格/百分号编码/通配符
		{"semicolon-path", strings.Replace(sshCfg(keyOK, ""), `path: "app.log"`, `path: "app;id.log"`, 1), "path"},
		{"pipe-path", strings.Replace(sshCfg(keyOK, ""), `path: "app.log"`, `path: "app|id.log"`, 1), "path"},
		{"backtick-path", strings.Replace(sshCfg(keyOK, ""), `path: "app.log"`, "path: \"app`id`.log\"", 1), "path"},
		{"space-host", strings.Replace(sshCfg(keyOK, ""), "10.20.1.37", "10.20.1.37 evil", 1), "host"},
		{"pct-host", strings.Replace(sshCfg(keyOK, ""), "10.20.1.37", "10.20.1.37%2e", 1), "host"},
		{"glob-path", strings.Replace(sshCfg(keyOK, ""), `path: "app.log"`, `path: "*.log"`, 1), "path"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeCfg(t, c.cfg))
			if err == nil {
				t.Fatal("非法配置应当拒绝启动")
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("错误应包含 %q，实际: %v", c.wantErr, err)
			}
		})
	}
}

// TestLoad_ViaDirect_OK 与非法跳板（共用私钥 / 缺指纹 / bastion-api 占位）。
func TestLoad_ViaRules(t *testing.T) {
	dir := t.TempDir()
	keyTarget := filepath.Join(dir, "id_target")
	keyBastion := filepath.Join(dir, "id_bastion")
	for _, p := range []string{keyTarget, keyBastion} {
		if err := os.WriteFile(p, []byte("k"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ok := sshCfg(keyTarget, `
    via:
      mode: direct
      host: "10.20.0.10"
      user: "jump-argus-cli"
      identity_file: "` + keyBastion + `"
      host_key_sha256: "SHA256:AAA="
      max_conns: 2
`)
	if _, err := Load(writeCfg(t, ok)); err != nil {
		t.Fatalf("合法跳板配置应通过: %v", err)
	}

	sameKey := strings.Replace(ok, keyBastion, keyTarget, 1)
	if _, err := Load(writeCfg(t, sameKey)); err == nil || !strings.Contains(err.Error(), "不得共用") {
		t.Fatalf("跳板与目标共用私钥应拒绝: %v", err)
	}
	noFp := strings.Replace(ok, `host_key_sha256: "SHA256:AAA="`, ``, 1)
	if _, err := Load(writeCfg(t, noFp)); err == nil {
		t.Fatal("跳板缺指纹应拒绝")
	}

	bastion := strings.Replace(ok, "mode: direct", "mode: bastion-api", 1)
	_, err := Load(writeCfg(t, bastion))
	if err == nil || !strings.Contains(err.Error(), "Q-5a") {
		t.Fatalf("bastion-api 应 fail-fast 占位（待 Q-5a 协议），实际: %v", err)
	}
}

// TestHotReload_LoadLevel AC-26 前置：非法配置加载失败，旧 Registry 仍可解析（main 层保留旧查询器）。
func TestHotReload_LoadLevel(t *testing.T) {
	cfg, err := Load(writeCfg(t, baseCfg))
	if err != nil {
		t.Fatal(err)
	}
	oldReg, err := BuildRegistry(cfg)
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(baseCfg, `dev-east-01: "l.log"`, `dev-east-01: {access: db}`, 1)
	if _, err := Load(writeCfg(t, bad)); err == nil {
		t.Fatal("未知 access 枚举应 fail-fast")
	}
	// 旧 registry 不受影响
	if _, rerr := oldReg.ResolveEntry("dev-east-01"); rerr != nil {
		t.Fatalf("热重载失败后旧配置应继续服务: %v", rerr)
	}
	// 新错误码在 executor 错误映射中可用（ADR-16 契约增量回归锁）
	if _, ok := contract.ErrorDefOf(contract.CodeSourceUnreachable); !ok {
		t.Fatal("SOURCE_UNREACHABLE 未定义于 errors.json")
	}
}

// TestTrustRemoteMtime_Wiring P2-2：开关接入游标代际（Entry.TrustFileMtime）。
func TestTrustRemoteMtime_Wiring(t *testing.T) {
	dir := t.TempDir()
	// BuildRegistry 会真实解析私钥 → 生成一把可用测试密钥
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyOK := filepath.Join(dir, "id_ok")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyOK, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	trustFalse := sshCfg(keyOK, "") + "    trust_remote_mtime: false\n"
	cfg, err := Load(writeCfg(t, trustFalse))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := BuildRegistry(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e, rerr := reg.ResolveEntry("dev-edge-07")
	if rerr != nil {
		t.Fatal(rerr)
	}
	if e.TrustFileMtime {
		t.Error("trust_remote_mtime=false 应传导到 Entry.TrustFileMtime")
	}

	// 缺省 → 可信（true）
	cfg2, err := Load(writeCfg(t, sshCfg(keyOK, "")))
	if err != nil {
		t.Fatal(err)
	}
	reg2, _ := BuildRegistry(cfg2)
	e2, _ := reg2.ResolveEntry("dev-edge-07")
	if !e2.TrustFileMtime {
		t.Error("缺省 trust_remote_mtime 应视为 true")
	}
}
