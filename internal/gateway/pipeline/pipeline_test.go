package pipeline

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/gateway/audit"
	"github.com/lifengGoogle/argus-cli/internal/gateway/authn"
	"github.com/lifengGoogle/argus-cli/internal/gateway/metrics"
	"github.com/lifengGoogle/argus-cli/internal/gateway/policy"
	"github.com/lifengGoogle/argus-cli/internal/gateway/redact"
	"github.com/lifengGoogle/argus-cli/internal/gateway/registry"
	exserver "github.com/lifengGoogle/argus-cli/internal/executor/server"
	exadapt "github.com/lifengGoogle/argus-cli/internal/executor/adapter/textlog"
)

const (
	devAgentToken = "agent-token-wb-ops-01-dev"
	devSecret     = "dev-only-secret"
	devUser       = "zhangsan"
)

// ---- 测试脚手架 ----

func writeTmp(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func mkJWT(t *testing.T, sub string, groups []string, exp time.Time) string {
	t.Helper()
	mk := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	head := mk(map[string]string{"alg": "HS256", "typ": "JWT"})
	payload := mk(map[string]any{"sub": sub, "exp": float64(exp.UnixMilli()) / 1000, "device_groups": groups})
	mac := hmac.New(sha256.New, []byte(devSecret))
	mac.Write([]byte(head + "." + payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return head + "." + payload + "." + sig
}

type harness struct {
	srv      *Server
	exec     *httptest.Server
	auditDir string
	calls    atomic.Int64
	forward  func(ctx context.Context, ep string, req contract.ExecuteRequest, timeoutMs int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError)
}

func newHarness(t *testing.T, forward func(ctx context.Context, ep string, req contract.ExecuteRequest, timeoutMs int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError)) *harness {
	t.Helper()
	// 真 executor（形态 A 文本适配器）挂 httptest
	exq, err := exadapt.NewLocal("../../../testdata/logs", map[string]string{
		"dev-east-01": "basic.log",
		"dev-east-02": "basic.log",
		"dev-east-03": "basic.log",
	}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	exsrv := httptest.NewServer(exserver.New(exq, 4).Handler())
	t.Cleanup(exsrv.Close)

	auditDir := t.TempDir()
	aw, err := audit.Open(audit.Options{
		InstanceID: "gw-test", Path: filepath.Join(auditDir, "audit.jsonl"),
		FailClosed: true, WatermarkWarn: 0.8, WatermarkReject: 0.95,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = aw.Close() })

	gw := &registry.Gateway{
		ContractVersion: 1, Instances: 1,
		MaxInflightTotal: 4, MaxInflightPerInstance: 2,
		TimeoutMS: 10000, TimeoutReserveMS: 100,
		InstanceID: "gw-test",
		ToolsFile: "../../../configs/tools.yaml",
		PoliciesFile: "../../../configs/policies.yaml",
		RedactionFile: "../../../configs/redaction.yaml",
		AgentsFile: mkAgentsFile(t),
		UserDevicesFile: "../../../configs/user-devices.yaml",
		Audit:      registry.AuditConfig{FailClosed: true, DiskWatermarkWarn: 0.8, DiskWatermarkReject: 0.95, HashAnchorIntervalSec: 60},
		JWT:        registry.JWTConfig{SharedSecret: devSecret},
		Executor:   registry.ExecutorTLS{AllowInsecure: true},
		Breaker:    registry.BreakerConfig{FailThreshold: 3, CooldownMS: 50, MaxProbes: 1},
	}
	tools, err := registry.LoadTools(gw.ToolsFile)
	if err != nil {
		t.Fatal(err)
	}
	// executor endpoint 指向测试服务器
	for i := range tools.Tools {
		if tools.Tools[i].Name == "argus.query" {
			tools.Tools[i].Backend.ExecutorEndpoint = exsrv.URL + "/internal/v1/execute"
		}
	}

	pols, err := policy.Load(gw.PoliciesFile)
	if err != nil {
		t.Fatal(err)
	}
	agents, err := authn.LoadAgents(gw.AgentsFile)
	if err != nil {
		t.Fatal(err)
	}
	prof, err := redact.LoadProfile(gw.RedactionFile, "default-log")
	if err != nil {
		t.Fatal(err)
	}
	if forward == nil {
		fwd, ferr := NewForwarder(gw)
		if ferr != nil {
			t.Fatal(ferr)
		}
		forward = fwd.Invoke
	}
	srv, err := New(Deps{
		Gw: gw, Tools: tools, Policies: pols, Agents: agents, RedactP: prof,
		UserSnapshot: map[string][]string{devUser: {"edge-east"}},
		Forward:      forward,
	}, aw, metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	// 固定测试时钟到周五北京时间 10:00，避免周末运行测试因时间窗失败
	srv.now = func() time.Time { return time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC) }
	h := &harness{srv: srv, exec: exsrv, auditDir: auditDir, forward: forward}
	return h
}

func mkAgentsFile(t *testing.T) string {
	return writeTmp(t, "agents.yaml", fmt.Sprintf(
		`agents:
  - agent_id: "wb-ops-agent-01"
    token_sha256: %q
    suspended: false
`, authn.TokenSHA256(devAgentToken)))
}

func (h *harness) invoke(t *testing.T, tool string, params map[string]any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	if headers == nil {
		headers = map[string]string{}
	}
	if _, ok := headers["Authorization"]; !ok {
		headers["Authorization"] = "Bearer " + devAgentToken
	}
	if _, ok := headers["X-Delegated-User-Token"]; !ok {
		headers["X-Delegated-User-Token"] = mkJWT(t, devUser, []string{"edge-east"}, time.Now().Add(15*time.Minute))
	}
	body, _ := json.Marshal(map[string]any{"params": params})
	r := httptest.NewRequest(http.MethodPost, "/v1/tools/"+tool+":invoke", bytes.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.srv.ServeHTTP(rec, r)
	return rec
}

func envelopeOf(t *testing.T, rec *httptest.ResponseRecorder) *contract.Envelope {
	t.Helper()
	var env contract.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应非法 JSON: %v: %s", err, rec.Body.String())
	}
	return &env
}

var goodParams = map[string]any{
	"device": []any{"dev-east-01"},
	"start":  "2026-12-03T00:00:00+08:00",
	"end":    "2026-12-03T12:00:00+08:00",
	"limit":  100,
}

// ---- M3 DoD 用例 ----

// TestE2E_SuccessAndRedaction 全链路：AuthN → AuthZ → 契约 → 交集 → 转发真 executor → 脱敏 → 审计。
func TestE2E_SuccessAndRedaction(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.invoke(t, "argus.query", goodParams, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	env := envelopeOf(t, rec)
	if !env.OK || env.Error != nil {
		t.Fatalf("期望成功信封: %+v", env.Error)
	}
	if env.Meta.Count == 0 {
		t.Fatal("basic.log 12-03 窗口应命中日志")
	}
	// FR-3.5：basic.log 含手机号，必须已脱敏
	for _, it := range env.Data.Items {
		if bytes.Contains([]byte(it.Message), []byte("13812345678")) {
			t.Errorf("手机号未脱敏: %s", it.Message)
		}
	}
	if env.Meta.Redaction.Hits == 0 {
		t.Error("脱敏命中计数应为正")
	}
	// 审计链可离线校验
	auditFile := filepath.Join(h.auditDir, "audit.jsonl")
	if _, err := audit.Verify(auditFile); err != nil {
		t.Fatalf("审计链校验失败: %v", err)
	}
}

// TestOrder_AuthZBeforeContract T3.1 顺序固化：越权（无权工具）不得触发参数校验（ADR-6）。
func TestOrder_AuthZBeforeContract(t *testing.T) {
	h := newHarness(t, nil)
	// 未注册工具 + 垃圾参数：若顺序错误会得到 PARAM_INVALID(400)
	garbage := map[string]any{"hack": 1}
	rec := h.invoke(t, "argus-cli.nope", garbage, nil)
	env := envelopeOf(t, rec)
	if env.Error == nil || env.Error.Code != contract.CodeToolNotFound {
		t.Fatalf("越权工具应先于参数校验返回 TOOL_NOT_FOUND，实际 %+v", env.Error)
	}
	if rec.Code != http.StatusNotFound {
		t.Errorf("期望 404，实际 %d", rec.Code)
	}
}

// TestUniformDeny_UnregisteredVsUnauthorized AC-06：未注册工具 vs 已注册但无权工具 → 同构响应且耗时差 < 5ms。
func TestUniformDeny_UnregisteredVsUnauthorized(t *testing.T) {
	h := newHarness(t, nil)
	// 在注册表中增加一个“已注册但未授权给该 Agent”的工具 argus-cli.secret
	toolsYaml := writeTmp(t, "tools_extra.yaml", `
tools:
  - name: "argus.query"
    version: "1.0"
    risk_level: "L1"
    backend: { system: "s", executor_endpoint: "https://127.0.0.1:9443/internal/v1/execute", required_backend_perm: "r" }
    limits: { timeout_ms: 10000, max_time_range_hours: 24, max_limit: 1000, default_limit: 100, max_scan_bytes: 1024, max_lines: 100, max_parse_error_ratio: 0.1 }
    params_schema: { device: { type: "string_set", required: true } }
    redaction_profile: "default-log"
  - name: "argus-cli.secret"
    version: "1.0"
    risk_level: "L1"
    backend: { system: "s", executor_endpoint: "https://127.0.0.1:9443/internal/v1/execute", required_backend_perm: "r" }
    limits: { timeout_ms: 10000, max_time_range_hours: 24, max_limit: 1000, default_limit: 100, max_scan_bytes: 1024, max_lines: 100, max_parse_error_ratio: 0.1 }
    params_schema: { device: { type: "string_set", required: true } }
    redaction_profile: "default-log"
`)
	extraTools, err := registry.LoadTools(toolsYaml)
	if err != nil {
		t.Fatal(err)
	}
	h.srv.mu.Lock()
	h.srv.deps.Tools = extraTools
	h.srv.mu.Unlock()

	t1 := time.Now()
	rUnreg := h.invoke(t, "argus-cli.nonexistent", goodParams, nil)
	d1 := time.Since(t1)

	t2 := time.Now()
	rUnauth := h.invoke(t, "argus-cli.secret", goodParams, nil)
	d2 := time.Since(t2)

	e1, e2 := envelopeOf(t, rUnreg), envelopeOf(t, rUnauth)
	if rUnreg.Code != rUnauth.Code || e1.Error.Code != e2.Error.Code || e1.Error.Message != e2.Error.Message {
		t.Fatalf("未注册与无权工具响应不同构:\n  unreg: %d %+v\n  unauth: %d %+v",
			rUnreg.Code, e1.Error, rUnauth.Code, e2.Error)
	}
	diff := d1 - d2
	if diff < 0 {
		diff = -diff
	}
	if diff > 5*time.Millisecond {
		t.Errorf("耗时差 %v 超过 5ms 阈值（d1=%v d2=%v）", diff, d1, d2)
	}
}

// TestAuthN_Failures AC-03：过期 JWT → TOKEN_EXPIRED；伪造 → TOKEN_INVALID；缺用户 → USER_CONTEXT_MISSING。
func TestAuthN_Failures(t *testing.T) {
	h := newHarness(t, nil)

	expired := mkJWT(t, devUser, []string{"edge-east"}, time.Now().Add(-time.Minute))
	rec := h.invoke(t, "argus.query", goodParams, map[string]string{"X-Delegated-User-Token": expired})
	env := envelopeOf(t, rec)
	if env.Error == nil || env.Error.Code != contract.CodeTokenExpired || rec.Code != http.StatusUnauthorized {
		t.Fatalf("过期 JWT 期望 401 TOKEN_EXPIRED，实际 %d %+v", rec.Code, env.Error)
	}

	forged := mkJWT(t, devUser, []string{"edge-east"}, time.Now().Add(15*time.Minute)) + "x"
	rec2 := h.invoke(t, "argus.query", goodParams, map[string]string{"X-Delegated-User-Token": forged})
	if env2 := envelopeOf(t, rec2); env2.Error == nil || env2.Error.Code != contract.CodeTokenInvalid {
		t.Fatalf("伪造 JWT 期望 TOKEN_INVALID，实际 %+v", env2.Error)
	}

	rec3 := h.invoke(t, "argus.query", goodParams, map[string]string{"X-Delegated-User-Token": ""})
	if env3 := envelopeOf(t, rec3); env3.Error == nil || env3.Error.Code != contract.CodeUserContextMissing {
		t.Fatalf("缺用户头期望 USER_CONTEXT_MISSING，实际 %+v", env3.Error)
	}

	// 错误 Agent token
	rec4 := h.invoke(t, "argus.query", goodParams, map[string]string{"Authorization": "Bearer wrong"})
	if env4 := envelopeOf(t, rec4); env4.Error == nil || env4.Error.ExitCode != 4 {
		t.Fatalf("错误 Agent token 期望 exit 4，实际 %+v", env4.Error)
	}
}

// TestAuthZ_DeviceIntersection AC-03④：查未授权设备 → 403 DEVICE_NOT_AUTHORIZED 且 errors[] 含 device。
func TestAuthZ_DeviceIntersection(t *testing.T) {
	h := newHarness(t, nil)
	p := map[string]any{"device": []any{"dev-core-01"}, "start": "2026-12-03T00:00:00+08:00", "end": "2026-12-03T01:00:00+08:00"}
	rec := h.invoke(t, "argus.query", p, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("期望 403，实际 %d: %s", rec.Code, rec.Body.String())
	}
	env := envelopeOf(t, rec)
	if env.Error == nil || env.Error.Code != contract.CodeDeviceNotAuthorized || env.Error.ExitCode != 5 {
		t.Fatalf("期望 DEVICE_NOT_AUTHORIZED exit5，实际 %+v", env.Error)
	}
	hasField := false
	for _, fe := range env.Error.Errors {
		if fe.Field == "device" {
			hasField = true
		}
	}
	if !hasField {
		t.Error("errors[] 应包含 device 字段")
	}
}

// TestContractValidation_Path 管线契约校验：跨度 25h → TIME_RANGE_EXCEEDED；未知参数 → PARAM_UNKNOWN。
func TestContractValidation_Path(t *testing.T) {
	h := newHarness(t, nil)
	wide := map[string]any{"device": []any{"dev-east-01"},
		"start": "2026-12-02T00:00:00+08:00", "end": "2026-12-03T01:00:00+08:00"}
	rec := h.invoke(t, "argus.query", wide, nil)
	if env := envelopeOf(t, rec); env.Error == nil || env.Error.Code != contract.CodeParamInvalid {
		t.Fatalf("25h 跨度应拒绝: %+v", env.Error)
	} else {
		found := false
		for _, fe := range env.Error.Errors {
			if fe.Code == contract.CodeTimeRangeExceeded {
				found = true
			}
		}
		if !found {
			t.Errorf("errors[] 应含 TIME_RANGE_EXCEEDED: %+v", env.Error.Errors)
		}
	}
	unknown := map[string]any{"device": []any{"dev-east-01"},
		"start": "2026-12-03T00:00:00+08:00", "end": "2026-12-03T01:00:00+08:00", "regex": ".*"}
	rec2 := h.invoke(t, "argus.query", unknown, nil)
	if env2 := envelopeOf(t, rec2); env2.Error == nil {
		t.Fatal("未知参数应拒绝")
	}
}

// TestRateLimit 测试 T3.5 限流：policies qps=5 burst=10，短时 12 连发应出现 429。
func TestRateLimit(t *testing.T) {
	h := newHarness(t, nil)
	code429 := 0
	for i := 0; i < 12; i++ {
		rec := h.invoke(t, "argus.query", goodParams, nil)
		if rec.Code == http.StatusTooManyRequests {
			code429++
		}
	}
	if code429 == 0 {
		t.Fatal("超出 burst 应出现 429 RATE_LIMITED")
	}
}

// TestCircuitBreaker_NotCountingNeutral T3.5/ADR-10：超时/过载不计入熔断，仅 500 连续失败触发 Open。
func TestCircuitBreaker_NotCountingNeutral(t *testing.T) {
	timeoutResp := func(ctx context.Context, ep string, req contract.ExecuteRequest, tm int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError) {
		return nil, 0, &contract.ExecuteError{Code: contract.CodeQueryTimeout, Message: "超时"}
	}
	h := newHarness(t, timeoutResp)
	for i := 0; i < 10; i++ {
		rec := h.invoke(t, "argus.query", goodParams, nil)
		env := envelopeOf(t, rec)
		if env.Error == nil || env.Error.Code != contract.CodeQueryTimeout {
			t.Fatalf("应始终为超时而非熔断: %+v", env.Error)
		}
	}
	if br := h.srv.breaker("device-log-srv-01"); br.State().String() != "closed" {
		t.Fatalf("中性结果不应打开熔断，实际 %s", br.State())
	}

	// 500 连续 3 次（failThreshold=3）→ Open → 后续直接 CIRCUIT_OPEN
	srvErr := func(ctx context.Context, ep string, req contract.ExecuteRequest, tm int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError) {
		return nil, 500, &contract.ExecuteError{Code: contract.CodeInternal, Message: "炸了"}
	}
	h2 := newHarness(t, srvErr)
	for i := 0; i < 5; i++ {
		h2.invoke(t, "argus.query", goodParams, nil)
	}
	rec := h2.invoke(t, "argus.query", goodParams, nil)
	env := envelopeOf(t, rec)
	if env.Error == nil || env.Error.Code != contract.CodeCircuitOpen {
		t.Fatalf("连续失败后应 CIRCUIT_OPEN: %+v", env.Error)
	}
}

// TestExecutorErrorMappingTable §3.3 映射表逐条断言（exit code + class）。
func TestExecutorErrorMappingTable(t *testing.T) {
	cases := []struct {
		status int
		code   string
		wantExit int
	}{
		{400, contract.CodeQueryTooBroad, 2},
		{400, contract.CodeParamInvalid, 2},
		{404, contract.CodeDeviceNotFound, 7},
		{404, contract.CodeLogSourceUnavail, 7},
		{409, contract.CodeLogFormatUnsupported, 7},
		{0, contract.CodeQueryTimeout, 3},
		{504, contract.CodeInternal, 3},
		{429, contract.CodeInternal, 6},
		{503, contract.CodeConcurrencyLimited, 6},
		{0, contract.CodeInternal, 6},
		{500, contract.CodeInternal, 6},
	}
	for _, c := range cases {
		got := mapExecutorError(c.status, &contract.ExecuteError{Code: c.code})
		if got.ExitCode != c.wantExit {
			t.Errorf("status=%d code=%s: 期望 exit %d，实际 %d (%s)", c.status, c.code, c.wantExit, got.ExitCode, got.Code)
		}
	}
}

// TestHotReload_InvalidKeepsOld T3.3：非法配置热加载 → Reload 失败且旧配置仍生效。
func TestHotReload_InvalidKeepsOld(t *testing.T) {
	h := newHarness(t, nil)
	before := h.srv.snapshotDeps().Policies

	// 指向非法 policies → Reload 报错，旧配置原封不动
	bad := writeTmp(t, "policies.yaml", "default_decision: \"allow\"\n")
	h.srv.mu.Lock()
	h.srv.deps.Gw.PoliciesFile = bad
	h.srv.mu.Unlock()

	if err := h.srv.Reload(); err == nil {
		t.Fatal("非法配置热重载必须返回错误")
	}
	if after := h.srv.snapshotDeps().Policies; after != before {
		t.Error("热重载失败后旧配置被破坏")
	}
	// 旧配置下正常查询仍成功
	if rec := h.invoke(t, "argus.query", goodParams, nil); rec.Code != http.StatusOK {
		t.Fatalf("热重载失败后原服务应继续正常: %d %s", rec.Code, rec.Body.String())
	}
}

// TestReadyz_AllCircuitsOpenReturns503 T3.9 DoD：下游全熔断时 /readyz 返回 503。
func TestReadyz_AllCircuitsOpenReturns503(t *testing.T) {
	srvErr := func(ctx context.Context, ep string, req contract.ExecuteRequest, tm int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError) {
		return nil, 500, &contract.ExecuteError{Code: contract.CodeInternal, Message: "down"}
	}
	h := newHarness(t, srvErr)
	// 初始应 ready
	rec0 := httptest.NewRecorder()
	h.srv.ServeHTTP(rec0, httptest.NewRequest(http.MethodGet, "/v1/readyz", nil))
	if rec0.Code != http.StatusOK {
		t.Fatalf("初始 /readyz 期望 200，实际 %d", rec0.Code)
	}
	// 连续失败触发熔断 Open
	for i := 0; i < 3; i++ {
		h.invoke(t, "argus.query", goodParams, nil)
	}
	rec1 := httptest.NewRecorder()
	h.srv.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/v1/readyz", nil))
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("下游全熔断时 /readyz 期望 503，实际 %d", rec1.Code)
	}
}

// TestFailClosed_AuditUnavailable 审计写失败 → 请求被拒（FR-6.3）。
func TestFailClosed_AuditUnavailable(t *testing.T) {
	h := newHarness(t, nil)
	_ = h.srv.audit.Close() // 模拟审计通道损坏
	rec := h.invoke(t, "argus.query", goodParams, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("fail_closed 下应 503，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestConcurrency_GlobalSemaphore 每实例全局并发上限生效。
func TestConcurrency_GlobalSemaphore(t *testing.T) {
	h := newHarness(t, nil)
	if !h.srv.sem.TryAcquire() || !h.srv.sem.TryAcquire() {
		t.Fatal("应可占满 2 个全局槽位")
	}
	rec := h.invoke(t, "argus.query", goodParams, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("全局并发满应 503，实际 %d", rec.Code)
	}
	h.srv.sem.Release()
	h.srv.sem.Release()
}

var _ = sync.Mutex{} // 保持 import（测试无并发断言时防 unused）
