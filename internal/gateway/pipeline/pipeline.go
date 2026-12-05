// Package pipeline 是网关拦截管线（ADR-6 顺序固化）：
// AuthN → AuthZ粗(同构) → 契约校验 → AuthZ细(交集+时间窗) → 防护(限流/并发/熔断/水位)
// → mTLS 转发 → 脱敏 → 审计(fail-closed) → 响应。
// 顺序由代码线性结构保证，任何短路即终止并留审计。
package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/gateway/audit"
	"github.com/lifengGoogle/argus-cli/internal/gateway/authn"
	"github.com/lifengGoogle/argus-cli/internal/gateway/authz"
	"github.com/lifengGoogle/argus-cli/internal/gateway/guardrail"
	"github.com/lifengGoogle/argus-cli/internal/gateway/metrics"
	"github.com/lifengGoogle/argus-cli/internal/gateway/policy"
	"github.com/lifengGoogle/argus-cli/internal/gateway/redact"
	"github.com/lifengGoogle/argus-cli/internal/gateway/registry"
)

// Deps 是管线的全部依赖（可注入测试替身）。
type Deps struct {
	Gw       *registry.Gateway
	Tools    *registry.Registry
	Policies *policy.Policies
	Agents   *authn.AgentStore
	RedactP  *redact.Profile
	// UserSnapshot 是 user_id -> 设备组/设备 的本地快照（PRE-4 降级），可空
	UserSnapshot map[string][]string
	// Forward 是网关 → executor 调用；status=0 表示传输层失败
	Forward func(ctx context.Context, endpoint string, req contract.ExecuteRequest, timeoutMs int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError)
}

// Server 是网关 HTTP 服务。
type Server struct {
	mu        sync.RWMutex // 守护可热重载字段
	deps      Deps
	guards    map[string]*agentGuard
	breakers  map[string]*guardrail.Breaker
	jwtCfg    *authn.JWTConfig
	failClosed bool

	audit   *audit.Writer
	metrics *metrics.M
	sem     *guardrail.Semaphore // 每实例全局并发
	now     func() time.Time

	httpSrv *http.Server
}

type agentGuard struct {
	bucket *guardrail.Bucket
	sem    *guardrail.Semaphore
}

// New 构造网关服务并打开审计链。
func New(d Deps, aw *audit.Writer, m *metrics.M) (*Server, error) {
	s := &Server{
		deps:       d,
		guards:     map[string]*agentGuard{},
		breakers:   map[string]*guardrail.Breaker{},
		audit:      aw,
		metrics:    m,
		sem:        guardrail.NewSemaphore(d.Gw.MaxInflightPerInstance),
		now:        time.Now,
		failClosed: d.Gw.Audit.FailClosed,
	}
	for _, ap := range d.Policies.AgentPolicies {
		s.guards[ap.AgentID] = &agentGuard{
			bucket: guardrail.NewBucket(ap.RateLimit.QPS, ap.RateLimit.Burst),
			sem:    guardrail.NewSemaphore(ap.RateLimit.MaxConcurrency),
		}
	}
	jc := &authn.JWTConfig{SharedSecret: d.Gw.JWT.SharedSecret, JWKSURL: d.Gw.JWT.JWKSURL}
	if d.Gw.JWT.PublicKeyFile != "" {
		pem, err := os.ReadFile(d.Gw.JWT.PublicKeyFile)
		if err != nil {
			return nil, fmt.Errorf("读取 JWT 公钥: %w", err)
		}
		jc.PublicKeyPEM = string(pem)
	}
	s.jwtCfg = jc
	return s, nil
}

func (s *Server) breaker(system string) *guardrail.Breaker {
	s.mu.RLock()
	b, ok := s.breakers[system]
	s.mu.RUnlock()
	if ok {
		return b
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok = s.breakers[system]
	if ok {
		return b
	}
	b = guardrail.NewBreaker(s.deps.Gw.Breaker.FailThreshold,
		time.Duration(s.deps.Gw.Breaker.CooldownMS)*time.Millisecond,
		s.deps.Gw.Breaker.MaxProbes)
	s.breakers[system] = b
	return b
}

// Reload 热重载全部策略文件（SIGHUP）：全量校验成功才替换，失败保留旧配置（T3.3 DoD）。
func (s *Server) Reload() error {
	tools, err := registry.LoadTools(s.deps.Gw.ToolsFile)
	if err != nil {
		return err
	}
	pols, err := policy.Load(s.deps.Gw.PoliciesFile)
	if err != nil {
		return err
	}
	prof, err := redact.LoadProfile(s.deps.Gw.RedactionFile, "default-log")
	if err != nil {
		return err
	}
	agents, err := authn.LoadAgents(s.deps.Gw.AgentsFile)
	if err != nil {
		return err
	}
	snapshot := s.deps.UserSnapshot
	if b, rerr := os.ReadFile(s.deps.Gw.UserDevicesFile); rerr == nil {
		var f struct {
			Users map[string][]string `yaml:"users"`
		}
		if yaml.Unmarshal(b, &f) == nil {
			snapshot = f.Users
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.deps.Tools = tools
	s.deps.Policies = pols
	s.deps.RedactP = prof
	s.deps.Agents = agents
	s.deps.UserSnapshot = snapshot
	// 限流参数随策略重建；熔断状态保留（下游稳定性状态不因重载丢失）
	s.guards = map[string]*agentGuard{}
	for _, ap := range pols.AgentPolicies {
		s.guards[ap.AgentID] = &agentGuard{
			bucket: guardrail.NewBucket(ap.RateLimit.QPS, ap.RateLimit.Burst),
			sem:    guardrail.NewSemaphore(ap.RateLimit.MaxConcurrency),
		}
	}
	return nil
}

func (s *Server) snapshotDeps() Deps {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deps
}

// ServeHTTP 路由：POST /v1/tools/{tool}:invoke、GET /v1/tools、/v1/healthz、/v1/readyz、/metrics。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/v1/healthz":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	case r.URL.Path == "/v1/readyz":
		s.readyz(w)
	case r.URL.Path == "/metrics":
		if !isOpsNet(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, s.metrics.Text())
	case r.URL.Path == "/v1/tools" && r.Method == http.MethodGet:
		s.handleListTools(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/tools/") && strings.HasSuffix(r.URL.Path, ":invoke") && r.Method == http.MethodPost:
		tool := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/tools/"), ":invoke")
		s.handleInvoke(w, r, tool)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func isOpsNet(r *http.Request) bool {
	// ponytail: 生产应限运维网段；本地开发放宽到内网回环与私网段
	host := r.RemoteAddr
	return strings.HasPrefix(host, "127.") || strings.HasPrefix(host, "[::1]") ||
		strings.HasPrefix(host, "10.") || strings.HasPrefix(host, "192.168.")
}

func (s *Server) agentGuardFor(agentID string) *agentGuard {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.guards[agentID]
}

func (s *Server) readyz(w http.ResponseWriter) {
	if _, err := s.audit.CheckWritable(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("audit unavailable: " + err.Error()))
		return
	}
	// T3.9 DoD：下游全熔断时返回 503
	s.mu.RLock()
	nBreakers := len(s.breakers)
	allOpen := nBreakers > 0
	for _, b := range s.breakers {
		if b.State() != guardrail.StateOpen {
			allOpen = false
			break
		}
	}
	s.mu.RUnlock()
	if allOpen {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("all downstream circuits open"))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ready"))
}

// reqState 贯穿一次调用的状态与审计事件累积。
type reqState struct {
	w        http.ResponseWriter
	r        *http.Request
	trace    string
	start    time.Time
	ev       audit.Event
	finished bool
}

// finish 短路收口：写审计（fail-closed）→ 写 HTTP 响应。
func (s *Server) finish(st *reqState, status int, env *contract.Envelope) {
	if st.finished {
		return
	}
	st.finished = true
	if env.Error != nil {
		st.ev.Decision = "deny"
		st.ev.DenyReason = env.Error.Code
		st.ev.ExitCode = env.Error.ExitCode
		st.ev.ErrorClass = env.Error.Class
	} else {
		st.ev.Decision = "allow"
		st.ev.ExitCode = 0
		if env.Meta != nil {
			st.ev.RowCount = env.Meta.Count
			st.ev.Truncated = env.Meta.Truncated
		}
	}
	st.ev.HTTPStatus = status
	st.ev.LatencyMS = int(time.Since(st.start).Milliseconds())

	// fail-closed：审计写失败 → 拒绝放行（宁可不可用，不留无审计调用）
	ev, aerr := s.audit.Write(st.ev)
	if aerr != nil && s.failClosed {
		env = contract.FailEnvelope(st.trace, st.ev.Tool,
			contract.NewError(contract.CodeUpstreamUnavailable).WithMessage("审计通道不可用，请求被拒绝"))
		status = http.StatusServiceUnavailable
		st.ev.Decision = "deny"
	} else if aerr == nil {
		s.metrics.Inc(fmt.Sprintf("gateway_requests_total{instance=%q,agent=%q,tool=%q,decision=%q,exit=%d}",
			ev.InstanceID, ev.AgentID, ev.Tool, ev.Decision, ev.ExitCode))
		s.metrics.Observe("gateway_overhead_ms", float64(ev.LatencyMS))
	}

	st.w.Header().Set("Content-Type", "application/json")
	st.w.WriteHeader(status)
	_ = json.NewEncoder(st.w).Encode(env)
}

// finishRaw 是 tools.list 等非信封响应的收口。
func (s *Server) finishRaw(st *reqState, status int, payload any) {
	if st.finished {
		return
	}
	st.finished = true
	st.ev.Decision = "allow"
	st.ev.HTTPStatus = status
	st.ev.LatencyMS = int(time.Since(st.start).Milliseconds())
	if _, aerr := s.audit.Write(st.ev); aerr == nil {
		s.metrics.Inc(fmt.Sprintf("gateway_requests_total{instance=%q,agent=%q,tool=%q,decision=\"allow\",exit=0}",
			st.ev.InstanceID, st.ev.AgentID, st.ev.Tool))
	}
	st.w.Header().Set("Content-Type", "application/json")
	st.w.WriteHeader(status)
	_ = json.NewEncoder(st.w).Encode(payload)
}

func (s *Server) newReqState(w http.ResponseWriter, r *http.Request, toolName string) *reqState {
	trace := r.Header.Get("X-Trace-ID")
	if trace == "" {
		trace = genTraceID()
	}
	// start 用真实单调时钟算耗时与超时预算；策略时间窗独立使用 s.now()
	st := &reqState{w: w, r: r, trace: trace, start: time.Now()}
	st.ev.TraceID = trace
	st.ev.Tool = toolName
	return st
}

func genTraceID() string {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "tr_unknown"
	}
	return "tr_" + hex.EncodeToString(b)
}

// handleListTools 能力发现（FR-2.1）：只返回该身份有权使用的工具子集，隐藏无权/停用工具。
func (s *Server) handleListTools(w http.ResponseWriter, r *http.Request) {
	d := s.snapshotDeps()
	st := s.newReqState(w, r, "tools.list")
	ag, user, fail := s.authn(st, d)
	if fail {
		return
	}
	st.ev.AgentID = ag.AgentID
	st.ev.DelegatedUser = user.UserID

	tools := []contract.ToolView{}
	if apol := findAgentPolicy(d.Policies, ag.AgentID); apol != nil {
		userDevs := authz.UserDevices(user.DeviceGroups, d.UserSnapshot, d.Policies.DeviceGroups)
		for i := range d.Tools.Tools {
			t := &d.Tools.Tools[i]
			if !t.IsEnabled() {
				continue
			}
			agDevs := authz.AgentDevices(apol, t.Name, d.Policies.DeviceGroups)
			allowed := []string{}
			for dev := range agDevs {
				if userDevs[dev] {
					allowed = append(allowed, dev)
				}
			}
			if len(allowed) == 0 {
				continue
			}
			sortStrings(allowed)
			tools = append(tools, contract.ToolView{
				Name: t.Name, Version: t.Version, Description: t.Description,
				Limits: t.Limits, Params: t.ParamsSchema, Devices: capDevs(allowed, 100),
			})
		}
	}
	s.finishRaw(st, http.StatusOK, contract.ToolsResponse{
		SchemaVersion: contract.SchemaVersion,
		OK:            true,
		TraceID:       st.trace,
		Tools:         tools,
	})
}

func capDevs(devs []string, n int) []string {
	if len(devs) > n {
		return devs[:n]
	}
	return devs
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func findAgentPolicy(p *policy.Policies, agentID string) *policy.AgentPolicy {
	for i := range p.AgentPolicies {
		if p.AgentPolicies[i].AgentID == agentID {
			return &p.AgentPolicies[i]
		}
	}
	return nil
}
