// Package authn 实现网关认证（FR-1 / T3.2）：
// Agent Token（SHA-256 哈希比对 + 常量时间比较）与委托用户 JWT（HS256 / RS256 + JWKS 缓存）。
package authn

import (
	"crypto"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	ErrTokenInvalid = errors.New("agent token 无效")
	ErrAgentSuspended = errors.New("agent 已停用")
	ErrJWTInvalid   = errors.New("用户凭据无效")
	ErrJWTExpired   = errors.New("用户凭据已过期")
)

// UserClaimDeviceGroups 是 JWT 中设备组声明名（PRE-4）。
const UserClaimDeviceGroups = "device_groups"

// ---- Agent Token ----

type agentSpec struct {
	AgentID     string `yaml:"agent_id"`
	TokenSHA256 string `yaml:"token_sha256"`
	Suspended   bool   `yaml:"suspended"`
}

type agentsFile struct {
	Agents []agentSpec `yaml:"agents"`
}

// AgentStore 是已注册 Agent 凭据表（仅存哈希，P0-3）。
type AgentStore struct {
	byHash map[string]*agentSpec
}

// LoadAgents 加载 agents.yaml。
func LoadAgents(path string) (*AgentStore, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", path, err)
	}
	var f agentsFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: YAML 解析失败: %w", path, err)
	}
	if len(f.Agents) == 0 {
		return nil, fmt.Errorf("%s: agents 不能为空", path)
	}
	s := &AgentStore{byHash: make(map[string]*agentSpec, len(f.Agents))}
	for i := range f.Agents {
		a := &f.Agents[i]
		if a.AgentID == "" || len(a.TokenSHA256) != 64 {
			return nil, fmt.Errorf("%s: agent %q 的 agent_id/token_sha256 非法（需 64 位 hex）", path, a.AgentID)
		}
		s.byHash[a.TokenSHA256] = a
	}
	return s, nil
}

// TokenSHA256 计算令牌哈希（注册流程用）。
func TokenSHA256(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Identity 是认证后的 Agent 身份。
type Identity struct {
	AgentID   string
	Suspended bool
}

// AuthenticateAgent 常量时间比对令牌哈希。
func (s *AgentStore) AuthenticateAgent(token string) (*Identity, error) {
	h := TokenSHA256(token)
	var found *agentSpec
	for hash, a := range s.byHash {
		if subtle.ConstantTimeCompare([]byte(hash), []byte(h)) == 1 {
			found = a
			break
		}
	}
	if found == nil {
		return nil, ErrTokenInvalid
	}
	if found.Suspended {
		return nil, ErrAgentSuspended
	}
	return &Identity{AgentID: found.AgentID}, nil
}

// ---- 委托用户 JWT ----

// JWTConfig 声明验签方式：SharedSecret（HS256，开发）或 PublicKeyPEM（RS256）或 JWKSURL（生产）。
type JWTConfig struct {
	SharedSecret  string
	PublicKeyPEM  string
	JWKSURL       string
	jwksMu        sync.Mutex
	jwksCache     map[string]*rsa.PublicKey // kid -> key
	jwksFetchedAt time.Time
	HTTPClient    *http.Client
}

// UserIdentity 是验签后的委托用户身份。
type UserIdentity struct {
	UserID       string
	DeviceGroups []string
}

// VerifyUserJWT 解析并验证 JWT 签名与有效期。
func VerifyUserJWT(token string, cfg *JWTConfig) (*UserIdentity, error) {
	parts := splitJWT(token)
	if parts == nil {
		return nil, ErrJWTInvalid
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeB64JSON(parts[0], &header); err != nil {
		return nil, ErrJWTInvalid
	}
	var claims map[string]any
	switch header.Alg {
	case "HS256":
		if cfg.SharedSecret == "" {
			return nil, ErrJWTInvalid
		}
		mac := hmac.New(sha256.New, []byte(cfg.SharedSecret))
		mac.Write([]byte(parts[0] + "." + parts[1]))
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
			return nil, ErrJWTInvalid
		}
		if err := decodeB64JSON(parts[1], &claims); err != nil {
			return nil, ErrJWTInvalid
		}
	case "RS256":
		key, err := cfg.rs256Key(header.Kid)
		if err != nil {
			return nil, ErrJWTInvalid
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			return nil, ErrJWTInvalid
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
			return nil, ErrJWTInvalid
		}
		if err := decodeB64JSON(parts[1], &claims); err != nil {
			return nil, ErrJWTInvalid
		}
	default:
		return nil, ErrJWTInvalid
	}

	sub, _ := claims["sub"].(string)
	if sub == "" {
		return nil, ErrJWTInvalid
	}
	if exp, ok := claims["exp"].(float64); !ok || time.Now().UnixMilli() >= int64(exp*1000) {
		return nil, ErrJWTExpired
	}
	u := &UserIdentity{UserID: sub}
	if dg, ok := claims[UserClaimDeviceGroups].([]any); ok {
		for _, g := range dg {
			if s, ok := g.(string); ok {
				u.DeviceGroups = append(u.DeviceGroups, s)
			}
		}
	}
	return u, nil
}

// rs256Key 按 kid 取 RSA 公钥：优先静态 PEM，其次 JWKS（10 分钟缓存）。
func (c *JWTConfig) rs256Key(kid string) (*rsa.PublicKey, error) {
	if c.PublicKeyPEM != "" {
		if c.jwksCache == nil {
			return parsePEMPub(c.PublicKeyPEM)
		}
	}
	if c.JWKSURL == "" {
		return parsePEMPub(c.PublicKeyPEM)
	}
	c.jwksMu.Lock()
	defer c.jwksMu.Unlock()
	if c.jwksCache != nil && time.Since(c.jwksFetchedAt) < 10*time.Minute {
		if k, ok := c.jwksCache[kid]; ok {
			return k, nil
		}
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Get(c.JWKSURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &jwks); err != nil {
		return nil, err
	}
	cache := map[string]*rsa.PublicKey{}
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" {
			continue
		}
		pub, err := jwkToRSA(k.N, k.E)
		if err != nil {
			continue
		}
		cache[k.Kid] = pub
	}
	if len(cache) == 0 {
		return nil, errors.New("JWKS 无可用 RSA 密钥")
	}
	c.jwksCache = cache
	c.jwksFetchedAt = time.Now()
	if key, ok := cache[kid]; ok {
		return key, nil
	}
	return nil, errors.New("kid 不存在")
}

func jwkToRSA(nB64, eB64 string) (*rsa.PublicKey, error) {
	n, err := base64.RawURLEncoding.DecodeString(nB64)
	if err != nil {
		return nil, err
	}
	e, err := base64.RawURLEncoding.DecodeString(eB64)
	if err != nil {
		return nil, err
	}
	ei := 0
	for _, b := range e {
		ei = ei<<8 | int(b)
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: ei}, nil
}

func parsePEMPub(pemStr string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("PEM 解析失败")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("非 RSA 公钥")
	}
	return rk, nil
}

func splitJWT(token string) []string {
	parts := [3]string{}
	n := 0
	start := 0
	for i := 0; i <= len(token); i++ {
		if i == len(token) || token[i] == '.' {
			if n >= 3 {
				return nil
			}
			parts[n] = token[start:i]
			n++
			start = i + 1
		}
	}
	if n != 3 {
		return nil
	}
	return parts[:]
}

func decodeB64JSON(s string, v any) error {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}
