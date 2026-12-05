package credential

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type memRing struct {
	m      map[string]string
	getCnt int
}

func (r *memRing) Get(s, a string) (string, error) {
	r.getCnt++
	v, ok := r.m[s+"/"+a]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}
func (r *memRing) Set(s, a, v string) error { r.m[s+"/"+a] = v; return nil }
func (r *memRing) Delete(s, a string) error { delete(r.m, s+"/"+a); return nil }

// TestResolve_EnvPrecedence T1.2 DoD：env 存在时不读 Keychain；无明文 token 落盘（ADR-3 / AC-13）。
func TestResolve_EnvPrecedence(t *testing.T) {
	dir := t.TempDir()
	ring := &memRing{m: map[string]string{
		keyringService + "/" + keyAgentToken: "ring-agent",
		keyringService + "/" + keyUserToken:  "ring-user",
	}}
	env := map[string]string{
		EnvGatewayURL: "https://gw.local",
		EnvAgentToken: "env-agent",
		EnvUserToken:  "env-user",
	}
	s := &Store{ConfigDir: dir, Ring: ring, Getenv: func(k string) string { return env[k] }}
	res, err := s.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != "headless" || res.AgentToken != "env-agent" || res.UserToken != "env-user" {
		t.Fatalf("env 应优先: %+v", res)
	}
	if ring.getCnt != 0 {
		t.Errorf("env 存在时不得读取 Keychain，实际调用 %d 次", ring.getCnt)
	}
}

// TestSaveConfig_NoTokenOnDisk AC-13：配置目录内不出现明文 agent_token，且权限过宽被拒。
func TestSaveConfig_NoTokenOnDisk(t *testing.T) {
	dir := t.TempDir()
	ring := &memRing{m: map[string]string{}}
	s := &Store{ConfigDir: dir, Ring: ring, Getenv: func(string) string { return "" }}

	if err := s.SaveConfig(&Config{GatewayURL: "https://gw.local"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTokens("super-secret-agent-token", "super-secret-user-jwt"); err != nil {
		t.Fatal(err)
	}
	// 扫描配置目录下全部文件，绝不能包含明文 token
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if strings.Contains(string(raw), "super-secret") {
			t.Fatalf("敏感 token 泄露到了磁盘文件 %s", e.Name())
		}
		if e.Name() == "credentials.json" {
			t.Fatal("ADR-3 禁止创建 credentials.json")
		}
	}

	// 放宽权限 → 必须拒绝读取
	_ = os.Chmod(filepath.Join(dir, "config.json"), 0o644)
	if _, err := s.LoadConfig(); err != ErrConfigBadPerm {
		t.Fatalf("0644 配置应返回 ErrConfigBadPerm，实际 %v", err)
	}
}

func TestSaveTokens_NoPlaintextFallback(t *testing.T) {
	s := &Store{ConfigDir: t.TempDir(), Ring: nil, Getenv: func(string) string { return "" }}
	if err := s.SaveTokens("tok", "jwt"); err != ErrKeyringUnavail {
		t.Fatalf("无密钥链时必须报错，严禁降级写明文文件: %v", err)
	}
}
