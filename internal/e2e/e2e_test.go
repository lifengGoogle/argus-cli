// Package e2e 是真 argus-cli 二进制 × 真 argus-gateway × 真 argus-executor 的端到端验收测试（L4 / M5 前置验证）。
package e2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/cli/credential"
	"github.com/lifengGoogle/argus-cli/internal/contract"
	exadapt "github.com/lifengGoogle/argus-cli/internal/executor/adapter/textlog"
	exserver "github.com/lifengGoogle/argus-cli/internal/executor/server"
	"github.com/lifengGoogle/argus-cli/internal/gateway/audit"
	"github.com/lifengGoogle/argus-cli/internal/gateway/authn"
	"github.com/lifengGoogle/argus-cli/internal/gateway/metrics"
	"github.com/lifengGoogle/argus-cli/internal/gateway/pipeline"
	"github.com/lifengGoogle/argus-cli/internal/gateway/policy"
	"github.com/lifengGoogle/argus-cli/internal/gateway/redact"
	"github.com/lifengGoogle/argus-cli/internal/gateway/registry"
)

const (
	e2eAgentTok = "e2e-agent-token-01"
	e2eSecret   = "e2e-jwt-secret"
)

type stack struct {
	bin      string
	gwSrv    *httptest.Server
	gwCore   *pipeline.Server
	exSrv    *httptest.Server
	cfgDir   string
	auditLog string
	toolsF   string
	polsF    string
	agentsF  string
}

func startStack(t *testing.T, devices map[string]string, wrapForward func(next func(context.Context, string, contract.ExecuteRequest, int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError)) func(context.Context, string, contract.ExecuteRequest, int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError)) *stack {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "argus-cli")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/argus-cli")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译 argus-cli 失败: %v\n%s", err, string(out))
	}

	if devices == nil {
		devices = map[string]string{
			"dev-east-01": "basic.log",
			"dev-east-02": "basic.log",
			"dev-east-03": "basic.log",
		}
	}
	exq, err := exadapt.NewLocal("../../testdata/logs", devices, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	exSrv := httptest.NewTLSServer(exserver.New(exq, 4).Handler())
	t.Cleanup(exSrv.Close)

	tmp := t.TempDir()
	toolsF := filepath.Join(tmp, "tools.yaml")
	polsF := filepath.Join(tmp, "policies.yaml")
	agentsF := filepath.Join(tmp, "agents.yaml")
	writeToolsYAML(t, toolsF, exSrv.URL+"/internal/v1/execute", 1000, 536870912, false)
	writePoliciesYAML(t, polsF, false)
	_ = os.WriteFile(agentsF, []byte(fmt.Sprintf(
		"agents:\n  - agent_id: wb-ops-agent-01\n    token_sha256: %q\n    suspended: false\n",
		authn.TokenSHA256(e2eAgentTok))), 0o600)

	auditLog := filepath.Join(tmp, "audit.jsonl")
	aw, err := audit.Open(audit.Options{InstanceID: "gw-e2e", Path: auditLog, FailClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = aw.Close() })

	gw := &registry.Gateway{
		ContractVersion: 1, Instances: 1,
		MaxInflightTotal: 4, MaxInflightPerInstance: 4,
		TimeoutMS: 2000, TimeoutReserveMS: 100, // 测试中缩短 2s 方便测超时 AC-14
		InstanceID:      "gw-e2e",
		ToolsFile:       toolsF,
		PoliciesFile:    polsF,
		RedactionFile:   "../../configs/redaction.yaml",
		AgentsFile:      agentsF,
		UserDevicesFile: "../../configs/user-devices.yaml",
		Audit:           registry.AuditConfig{FailClosed: true, DiskWatermarkWarn: 0.8, DiskWatermarkReject: 0.95, HashAnchorIntervalSec: 60},
		JWT:             registry.JWTConfig{SharedSecret: e2eSecret},
		Executor:        registry.ExecutorTLS{AllowInsecure: true},
		Breaker:         registry.BreakerConfig{FailThreshold: 5, CooldownMS: 100, MaxProbes: 2},
	}
	tools, err := registry.LoadTools(toolsF)
	if err != nil {
		t.Fatal(err)
	}
	pols, err := policy.Load(polsF)
	if err != nil {
		t.Fatal(err)
	}
	agents, err := authn.LoadAgents(agentsF)
	if err != nil {
		t.Fatal(err)
	}
	prof, err := redact.LoadProfile(gw.RedactionFile, "default-log")
	if err != nil {
		t.Fatal(err)
	}
	fwd, err := pipeline.NewForwarder(gw)
	if err != nil {
		t.Fatal(err)
	}
	fn := fwd.Invoke
	if wrapForward != nil {
		fn = wrapForward(fn)
	}
	srv, err := pipeline.New(pipeline.Deps{
		Gw: gw, Tools: tools, Policies: pols, Agents: agents, RedactP: prof,
		UserSnapshot: map[string][]string{"zhangsan": {"edge-east"}},
		Forward:      fn,
	}, aw, metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	gwSrv := httptest.NewServer(srv)
	t.Cleanup(gwSrv.Close)

	return &stack{
		bin: bin, gwSrv: gwSrv, gwCore: srv, exSrv: exSrv,
		cfgDir: filepath.Join(tmp, "cli-cfg"), auditLog: auditLog,
		toolsF: toolsF, polsF: polsF, agentsF: agentsF,
	}
}

func writeToolsYAML(t *testing.T, path, endpoint string, maxLimit int, maxScan int64, withExtraTool bool) {
	t.Helper()
	extra := ""
	if withExtraTool {
		extra = fmt.Sprintf(`
  - name: "argus.health"
    version: "1.0"
    risk_level: "L1"
    enabled: true
    backend:
      system: "device-log-srv-01"
      executor_endpoint: %q
      required_backend_perm: "argus-cli:read"
    limits:
      timeout_ms: 2000
      max_time_range_hours: 24
      max_limit: 10
      default_limit: 5
      max_scan_bytes: %d
      max_lines: 2000000
      max_parse_error_ratio: 0.10
    params_schema:
      device: { type: "string_set", required: true, max_items: 10, pattern: "^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$" }
      start:  { type: "rfc3339", required: true }
      end:    { type: "rfc3339", required: true }
    redaction_profile: "default-log"
`, endpoint, maxScan)
	}
	content := fmt.Sprintf(`tools:
  - name: "argus.query"
    version: "1.0"
    risk_level: "L1"
    enabled: true
    backend:
      system: "device-log-srv-01"
      executor_endpoint: %q
      required_backend_perm: "argus-cli:read"
    limits:
      timeout_ms: 2000
      max_time_range_hours: 24
      max_limit: %d
      default_limit: 100
      max_scan_bytes: %d
      max_lines: 2000000
      max_parse_error_ratio: 0.10
    params_schema:
      device: { type: "string_set", required: true, max_items: 10, pattern: "^[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?$" }
      start:  { type: "rfc3339", required: true }
      end:    { type: "rfc3339", required: true }
      level:  { type: "enum_set", values: ["DEBUG","INFO","WARN","ERROR","FATAL"] }
      min_level: { type: "enum", values: ["DEBUG","INFO","WARN","ERROR","FATAL"] }
      keyword: { type: "plain_text_set", max_items: 5, max_len: 128 }
      keyword_scope: { type: "enum", values: ["message","line"], default: "message" }
      exclude: { type: "plain_text_set", max_items: 5, max_len: 128 }
      source: { type: "string_set", max_items: 5, pattern: "^[a-z0-9][a-z0-9-]{0,31}$" }
      limit: { type: "int", min: 1, max: %d, default: "100" }
      order: { type: "enum", values: ["asc","desc"], default: "asc" }
      cursor: { type: "opaque", max_len: 512 }
    redaction_profile: "default-log"
%s`, endpoint, maxLimit, maxScan, maxLimit, extra)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writePoliciesYAML(t *testing.T, path string, withExtraGrant bool) {
	t.Helper()
	extra := ""
	if withExtraGrant {
		extra = `
      - tool: "argus.health"
        device_groups: ["edge-east"]
        time_windows:
          - weekdays: ["Mon","Tue","Wed","Thu","Fri","Sat","Sun"]
            start: "00:00"
            end: "23:59"
            timezone: "Asia/Shanghai"
`
	}
	content := fmt.Sprintf(`default_decision: "deny"
device_groups:
  edge-east: ["dev-east-01", "dev-east-02", "dev-east-03"]
  core-prod: ["dev-core-01"]
agent_policies:
  - agent_id: "wb-ops-agent-01"
    rate_limit: { qps: 500, burst: 500, max_concurrency: 10 }
    grants:
      - tool: "argus.query"
        device_groups: ["edge-east"]
        time_windows:
          - weekdays: ["Mon","Tue","Wed","Thu","Fri","Sat","Sun"]
            start: "00:00"
            end: "23:59"
            timezone: "Asia/Shanghai"
%s`, extra)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func signJWT(sub string, groups []string, exp time.Time) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	h := enc(map[string]string{"alg": "HS256", "typ": "JWT"})
	p := enc(map[string]any{"sub": sub, "exp": float64(exp.Unix()), "device_groups": groups})
	mac := hmac.New(sha256.New, []byte(e2eSecret))
	mac.Write([]byte(h + "." + p))
	return h + "." + p + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *stack) runCLI(jwt string, args ...string) (int, string, string) {
	cmd := exec.Command(s.bin, args...)
	cmd.Env = []string{
		credential.EnvGatewayURL + "=" + s.gwSrv.URL,
		credential.EnvAgentToken + "=" + e2eAgentTok,
		credential.EnvUserToken + "=" + jwt,
		credential.EnvConfigDir + "=" + s.cfgDir,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return code, stdout.String(), stderr.String()
}

// TestE2E_CoreAcceptance 串联验证 AC-01/03/04/05/07/13/15/16/17 + 审计链完整性。
func TestE2E_CoreAcceptance(t *testing.T) {
	st := startStack(t, nil, nil)
	jwt := signJWT("zhangsan", []string{"edge-east"}, time.Now().Add(15*time.Minute))

	// 1. tools 发现
	code, out, errOut := st.runCLI(jwt, "tools", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("tools 失败: code=%d out=%s err=%s", code, out, errOut)
	}

	// 2. 主路径 query + 脱敏校验
	code, out, errOut = st.runCLI(jwt, "query", "--device", "dev-east-01",
		"--start", "2026-12-03T00:00:00+08:00", "--end", "2026-12-03T12:00:00+08:00", "--min-level", "WARN")
	if code != 0 || errOut != "" {
		t.Fatalf("query 失败: code=%d out=%s err=%s", code, out, errOut)
	}
	if strings.Contains(out, "13812345678") {
		t.Fatalf("手机号未脱敏: %s", out)
	}

	// 3. AC-03：过期 JWT → exit 4；越权设备 → exit 5 且 errors[] 含 device
	expJWT := signJWT("zhangsan", []string{"edge-east"}, time.Now().Add(-time.Minute))
	code, out, _ = st.runCLI(expJWT, "query", "--device", "dev-east-01",
		"--start", "2026-12-03T00:00:00+08:00", "--end", "2026-12-03T01:00:00+08:00")
	if code != 4 || !strings.Contains(out, "TOKEN_EXPIRED") {
		t.Fatalf("AC-03 过期 JWT 期望 exit 4 TOKEN_EXPIRED，实际 %d %s", code, out)
	}
	code, out, _ = st.runCLI(jwt, "query", "--device", "dev-core-01",
		"--start", "2026-12-03T00:00:00+08:00", "--end", "2026-12-03T01:00:00+08:00")
	if code != 5 || !strings.Contains(out, "DEVICE_NOT_AUTHORIZED") {
		t.Fatalf("AC-03 越权设备期望 exit 5 DEVICE_NOT_AUTHORIZED，实际 %d %s", code, out)
	}

	// 4. AC-01：仅改 yaml + Reload，不改 CLI 代码直接 argus-cli invoke 新工具
	writeToolsYAML(t, st.toolsF, st.exSrv.URL+"/internal/v1/execute", 1000, 536870912, true)
	writePoliciesYAML(t, st.polsF, true)
	if err := st.gwCore.Reload(); err != nil {
		t.Fatalf("AC-01 热重载失败: %v", err)
	}
	code, out, errOut = st.runCLI(jwt, "invoke", "argus.health",
		"--arg", "device=dev-east-01",
		"--arg", "start=2026-12-03T00:00:00+08:00",
		"--arg", "end=2026-12-03T12:00:00+08:00")
	if code != 0 || errOut != "" {
		t.Fatalf("AC-01 新工具零改 CLI 调用失败: code=%d out=%s err=%s", code, out, errOut)
	}

	// 5. AC-17：缩小 max_limit=500 并热加载，不重启 CLI 传 limit=800 → 网关拒绝 exit 2
	writeToolsYAML(t, st.toolsF, st.exSrv.URL+"/internal/v1/execute", 500, 536870912, false)
	if err := st.gwCore.Reload(); err != nil {
		t.Fatal(err)
	}
	code, out, _ = st.runCLI(jwt, "query", "--device", "dev-east-01",
		"--start", "2026-12-03T00:00:00+08:00", "--end", "2026-12-03T01:00:00+08:00", "--limit", "800")
	if code != 2 {
		t.Fatalf("AC-17 期望 exit 2，实际 %d %s", code, out)
	}

	// 6. AC-16：字节预算前置拒绝 → exit 2 QUERY_TOO_BROAD（不是超时 exit 3）
	writeToolsYAML(t, st.toolsF, st.exSrv.URL+"/internal/v1/execute", 1000, 100, false)
	if err := st.gwCore.Reload(); err != nil {
		t.Fatal(err)
	}
	code, out, _ = st.runCLI(jwt, "query", "--device", "dev-east-01",
		"--start", "2026-12-03T00:00:00+08:00", "--end", "2026-12-03T12:00:00+08:00")
	if code != 2 || !strings.Contains(out, "QUERY_TOO_BROAD") {
		t.Fatalf("AC-16 期望 exit 2 QUERY_TOO_BROAD，实际 %d %s", code, out)
	}
	// 恢复正常预算
	writeToolsYAML(t, st.toolsF, st.exSrv.URL+"/internal/v1/execute", 1000, 536870912, false)
	_ = st.gwCore.Reload()

	// 7. AC-13：凭据零扩散（auth status 无明文 token，cfgDir 无明文 agent_token）
	code, out, _ = st.runCLI(jwt, "auth", "status", "--json")
	if code != 0 || strings.Contains(out, e2eAgentTok) || strings.Contains(out, jwt) {
		t.Fatalf("AC-13 auth status 泄露明文 token: %s", out)
	}
	if ents, err := os.ReadDir(st.cfgDir); err == nil {
		for _, e := range ents {
			raw, _ := os.ReadFile(filepath.Join(st.cfgDir, e.Name()))
			if strings.Contains(string(raw), e2eAgentTok) {
				t.Fatalf("AC-13 磁盘文件 %s 含明文 agent_token", e.Name())
			}
		}
	}

	// 8. AC-15：连续调用输出确定性（stdout 恰 1 行合法 JSON，stderr 为空）
	for i := 0; i < 20; i++ {
		c, o, eo := st.runCLI(jwt, "query", "--device", "dev-east-01",
			"--start", "2026-12-03T10:00:00+08:00", "--end", "2026-12-03T11:00:00+08:00", "--limit", "5")
		if c != 0 || eo != "" {
			t.Fatalf("AC-15 第 %d 次失败: code=%d err=%s", i, c, eo)
		}
		lines := strings.Split(strings.TrimSuffix(o, "\n"), "\n")
		if len(lines) != 1 || !json.Valid([]byte(lines[0])) {
			t.Fatalf("AC-15 第 %d 次非单行合法 JSON: %q", i, o)
		}
	}

	// 9. 审计链端到端离线验证
	if res, err := audit.Verify(st.auditLog); err != nil || res.TotalEvents == 0 {
		t.Fatalf("端到端审计链校验失败: res=%+v err=%v", res, err)
	}
}

// TestE2E_CursorPaginationAndZeroRetryTimeout AC-05 翻页无重无漏 + AC-14 超时零重试。
func TestE2E_CursorPaginationAndZeroRetryTimeout(t *testing.T) {
	// AC-05：same_ms.log 50 条，--limit 20 经真二进制连续翻页
	st := startStack(t, map[string]string{"dev-east-01": "same_ms.log"}, nil)
	jwt := signJWT("zhangsan", []string{"edge-east"}, time.Now().Add(15*time.Minute))
	seen := map[int64]bool{}
	cur := ""
	for page := 0; page < 5; page++ {
		args := []string{"query", "--device", "dev-east-01", "--limit", "20"}
		if cur == "" {
			args = append(args, "--start", "2026-12-03T09:00:00+08:00", "--end", "2026-12-03T11:00:00+08:00")
		} else {
			args = append(args, "--cursor", cur)
		}
		code, out, errOut := st.runCLI(jwt, args...)
		if code != 0 || errOut != "" {
			t.Fatalf("第 %d 页失败: code=%d out=%s err=%s", page, code, out, errOut)
		}
		var env contract.Envelope
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatal(err)
		}
		for _, it := range env.Data.Items {
			if seen[it.LineNo] {
				t.Fatalf("翻页重复 line_no=%d", it.LineNo)
			}
			seen[it.LineNo] = true
		}
		if !env.Meta.Truncated {
			break
		}
		cur = env.Meta.NextCursor
	}
	if len(seen) != 50 {
		t.Fatalf("AC-05 期望合并 50 条，实际 %d", len(seen))
	}

	// AC-14：注入延迟超网关超时 → CLI exit 3，executor 仅收到 1 次请求（零重试）
	var execCalls atomic.Int32
	stSlow := startStack(t, nil, func(next func(context.Context, string, contract.ExecuteRequest, int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError)) func(context.Context, string, contract.ExecuteRequest, int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError) {
		return func(ctx context.Context, ep string, req contract.ExecuteRequest, timeoutMs int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError) {
			execCalls.Add(1)
			select {
			case <-time.After(3 * time.Second):
				return next(ctx, ep, req, timeoutMs)
			case <-ctx.Done():
				return nil, 0, &contract.ExecuteError{Code: contract.CodeQueryTimeout, Message: "超时"}
			}
		}
	})
	// 把超时调小，快速验证
	code, out, _ := stSlow.runCLI(jwt, "query", "--timeout", "400ms", "--device", "dev-east-01",
		"--start", "2026-12-03T00:00:00+08:00", "--end", "2026-12-03T12:00:00+08:00")
	if code != 3 {
		t.Fatalf("AC-14 期望 exit 3，实际 %d: %s", code, out)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("AC-14 超时严禁重试，executor 实际收到 %d 次请求", execCalls.Load())
	}
}
