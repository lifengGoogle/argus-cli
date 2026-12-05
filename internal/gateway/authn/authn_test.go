package authn

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestRS256_AndJWKSCache(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n := base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.PublicKey.E)).Bytes())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{"kid": "k1", "kty": "RSA", "n": n, "e": e}},
		})
	}))
	defer jwksSrv.Close()

	signRS := func(exp time.Time) string {
		h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1"})
		p, _ := json.Marshal(map[string]any{"sub": "alice", "exp": float64(exp.Unix()), "device_groups": []string{"edge-east"}})
		body := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
		sum := sha256.Sum256([]byte(body))
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return body + "." + base64.RawURLEncoding.EncodeToString(sig)
	}

	cfg := &JWTConfig{JWKSURL: jwksSrv.URL, HTTPClient: jwksSrv.Client()}
	tok := signRS(time.Now().Add(10 * time.Minute))
	u, err := VerifyUserJWT(tok, cfg)
	if err != nil || u.UserID != "alice" || len(u.DeviceGroups) != 1 {
		t.Fatalf("RS256 验签失败: u=%+v err=%v", u, err)
	}
	// 第二次调用应命中 10min 内存缓存，不再请求 JWKS
	if _, err := VerifyUserJWT(tok, cfg); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Errorf("JWKS 应仅拉取 1 次，实际 %d", hits.Load())
	}
	// 过期 RS256 应返回 ErrJWTExpired
	if _, err := VerifyUserJWT(signRS(time.Now().Add(-time.Minute)), cfg); err != ErrJWTExpired {
		t.Errorf("期望 ErrJWTExpired，实际 %v", err)
	}
}

func TestAgentStore_SuspendedAndInvalid(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agents.yaml")
	content := "agents:\n" +
		"  - agent_id: a-ok\n    token_sha256: \"" + TokenSHA256("tok-ok") + "\"\n    suspended: false\n" +
		"  - agent_id: a-ban\n    token_sha256: \"" + TokenSHA256("tok-ban") + "\"\n    suspended: true\n"
	_ = os.WriteFile(p, []byte(content), 0o600)

	s, err := LoadAgents(p)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := s.AuthenticateAgent("tok-ok"); err != nil || id.AgentID != "a-ok" {
		t.Fatalf("合法 Agent 认证失败: %+v %v", id, err)
	}
	if _, err := s.AuthenticateAgent("tok-ban"); err != ErrAgentSuspended {
		t.Errorf("停用 Agent 期望 ErrAgentSuspended，实际 %v", err)
	}
	if _, err := s.AuthenticateAgent("tok-nope"); err != ErrTokenInvalid {
		t.Errorf("错误 token 期望 ErrTokenInvalid，实际 %v", err)
	}
}
