package pipeline

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/gateway/audit"
	"github.com/lifengGoogle/argus-cli/internal/gateway/authn"
	"github.com/lifengGoogle/argus-cli/internal/gateway/authz"
	"github.com/lifengGoogle/argus-cli/internal/gateway/policy"
	"github.com/lifengGoogle/argus-cli/internal/gateway/redact"
	"github.com/lifengGoogle/argus-cli/internal/gateway/registry"
)

// authn 执行管线第 1 步：Agent Token + 委托用户 JWT。失败即写审计并短路。
func (s *Server) authn(st *reqState, d Deps) (*authn.Identity, *authn.UserIdentity, bool) {
	token := bearerToken(st.r)
	ag, err := d.Agents.AuthenticateAgent(token)
	if err != nil {
		if errors.Is(err, authn.ErrAgentSuspended) {
			s.deny(st, contract.CodeAgentSuspended)
			return nil, nil, true
		}
		s.deny(st, contract.CodeTokenInvalid)
		return nil, nil, true
	}
	st.ev.AgentID = ag.AgentID

	userTok := st.r.Header.Get("X-Delegated-User-Token")
	if userTok == "" {
		s.deny(st, contract.CodeUserContextMissing)
		return nil, nil, true
	}
	user, err := authn.VerifyUserJWT(userTok, s.jwtCfg)
	if err != nil {
		if errors.Is(err, authn.ErrJWTExpired) {
			s.deny(st, contract.CodeTokenExpired)
		} else {
			s.deny(st, contract.CodeTokenInvalid)
		}
		return nil, nil, true
	}
	st.ev.DelegatedUser = user.UserID
	return ag, user, false
}

func bearerToken(r *http.Request) string {
	const p = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) > len(p) && h[:len(p)] == p {
		return h[len(p):]
	}
	return ""
}

// deny 按错误码短路：HTTP 状态取 errors.json 的 http_status。
func (s *Server) deny(st *reqState, code string, fieldErrs ...[]contract.FieldErr) {
	def, ok := contract.ErrorDefOf(code)
	if !ok {
		def, _ = contract.ErrorDefOf(contract.CodeUpstreamUnavailable)
	}
	status := http.StatusInternalServerError
	if def.HTTPStatus != nil {
		status = *def.HTTPStatus
	}
	e := contract.NewError(code)
	for _, fe := range fieldErrs {
		e.WithFieldErrors(fe)
	}
	s.finish(st, status, contract.FailEnvelope(st.trace, st.ev.Tool, e))
}

// handleInvoke 实现管线全部步骤（ADR-6 顺序固化，T3.1）。
func (s *Server) handleInvoke(w http.ResponseWriter, r *http.Request, toolName string) {
	d := s.snapshotDeps()
	st := s.newReqState(w, r, toolName)

	// 1. AuthN
	ag, user, fail := s.authn(st, d)
	if fail {
		return
	}

	// 2. AuthZ粗（同构响应，AC-06/P0-6）：未注册、停用、无 Agent 授权 → 完全一致的 TOOL_NOT_FOUND
	tl, registered := d.Tools.Lookup(toolName)
	apol := findAgentPolicy(d.Policies, ag.AgentID)
	if !registered || !tl.IsEnabled() || apol == nil || !agentHasTool(apol, toolName) {
		s.deny(st, contract.CodeToolNotFound)
		return
	}
	st.ev.RiskLevel = tl.EffectiveRisk()
	st.ev.Downstream = tl.Backend.System

	// FR-4.3：L3（含未声明/非法风险等级的自动降级）本期统一拦截，预留审批钩子位
	if st.ev.RiskLevel == "L3" {
		s.deny(st, contract.CodeApprovalRequired)
		return
	}

	// 3. 契约校验（T3.4 / T3.6）：严格白名单 + 护栏（时间跨度、limit 上限由 schema 保证）
	body := http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		Params map[string]any `json:"params"`
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil || req.Params == nil {
		s.deny(st, contract.CodeParamInvalid)
		return
	}
	schema := tl.ParamsSchema
	if _, hasCursor := req.Params["cursor"]; hasCursor {
		// cursor 与 start 互斥（§3.1）：cursor 模式放宽 start/end 必填
		schema = relaxRequired(schema, "start", "end")
	}
	fieldErrs, norm := contract.ValidateParams(&contract.Tool{ParamsSchema: schema}, req.Params)
	if len(fieldErrs) == 0 {
		fieldErrs = crossChecks(&tl, norm)
	}
	if len(fieldErrs) > 0 {
		s.deny(st, contract.CodeParamInvalid, fieldErrs)
		return
	}
	st.ev.ParamsDigest = audit.ParamsDigest(norm)
	st.ev.ParamsSummary = paramsSummary(norm)
	if ik := r.Header.Get("Idempotency-Key"); ik != "" {
		st.ev.IdempotencyKey = ik // L1 仅透传记审计（FR-5.4 预留）
	}

	// 4. AuthZ细：四元组交集 + 时间窗（FR-1.2 / FR-2.3）
	agentAllowed := authz.AgentDevices(apol, toolName, d.Policies.DeviceGroups)
	userAllowed := authz.UserDevices(user.DeviceGroups, d.UserSnapshot, d.Policies.DeviceGroups)
	devices := norm["device"].([]string)
	if dev, why := authz.DenyDevice(agentAllowed, userAllowed, devices); dev != "" {
		s.deny(st, why, []contract.FieldErr{{
			Field: "device", Code: why,
			Constraint: map[string]any{"authorized": capDevs(sortedKeys(agentAllowed), 20)},
			Actual:     map[string]any{"device": dev},
		}})
		return
	}
	if !authz.InWindow(authz.ToolWindows(apol, toolName), s.now()) {
		s.deny(st, contract.CodeTimeWindowDenied)
		return
	}

	// 5. 防护：限流 → Agent 并发 → 全局并发 → 熔断 → 审计水位（FR-5.2/5.5/5.6）
	guard := s.agentGuardFor(ag.AgentID)
	if guard == nil {
		s.deny(st, contract.CodeToolNotFound)
		return
	}
	if ok, retryAfter := guard.bucket.Allow(); !ok {
		s.deny(st, contract.CodeRateLimited, []contract.FieldErr{{
			Field: "retry_after_ms", Code: contract.CodeRateLimited,
			Constraint: map[string]any{"retry_after_ms": retryAfter.Milliseconds()},
		}})
		return
	}
	if !guard.sem.TryAcquire() {
		s.deny(st, contract.CodeConcurrencyLimited)
		return
	}
	defer guard.sem.Release()
	if !s.sem.TryAcquire() {
		s.deny(st, contract.CodeConcurrencyLimited)
		return
	}
	defer s.sem.Release()
	br := s.breaker(tl.Backend.System)
	if !br.Allow() {
		s.deny(st, contract.CodeCircuitOpen)
		return
	}
	if _, aerr := s.audit.CheckWritable(); aerr != nil {
		s.deny(st, contract.CodeUpstreamUnavailable) // fail-closed：审计不可用拒新请求
		return
	}

	// 6. mTLS 转发（T3.6）：下发 limits + 剩余超时（负数保护）
	ereq := buildExecuteRequest(st.trace, toolName, norm, tl, d.Gw)
	elapsed := time.Since(st.start)
	remaining := time.Duration(tl.Limits.TimeoutMS)*time.Millisecond - elapsed
	xTimeout := remaining.Milliseconds() - int64(d.Gw.TimeoutReserveMS)
	upStart := time.Now()
	succ, status, ee := d.Forward(r.Context(), tl.Backend.ExecutorEndpoint, ereq, xTimeout)
	upstreamMS := time.Since(upStart).Milliseconds()

	switch breakerAction(status, ee) {
	case 1:
		br.ReportFailure()
	case 0:
		br.ReportNeutral()
	default:
		br.ReportSuccess()
	}
	if ee != nil {
		s.denyMapped(st, mapExecutorError(status, ee))
		return
	}

	// 7. 脱敏（FR-3.5 / T3.7）
	items, hits, rules := redactItems(succ.Items, d.RedactP)

	// 8. 信封组装
	env := contract.OKEnvelope(st.trace, toolName,
		&contract.QueryData{Device: devices, Items: items},
		&contract.Meta{
			Count:           len(items),
			Limit:           ereq.Params.Limit,
			Order:           ereq.Params.Order,
			Truncated:       succ.Stats.TruncatedSide != "",
			TruncatedSide:   succ.Stats.TruncatedSide,
			NextCursor:      succ.Stats.NextCursor,
			ScannedLines:    succ.Stats.ScannedLines,
			ScannedBytes:    succ.Stats.ScannedBytes,
			ParseErrors:     succ.Stats.ParseErrors,
			DataFreshnessTS: succ.DataFreshnessTS,
			Redaction:       contract.Redaction{Hits: hits, Rules: rules},
			LatencyMS:       int(time.Since(st.start).Milliseconds()),
			UpstreamMS:      int(upstreamMS),
			GatewayMS:       int(time.Since(st.start).Milliseconds() - upstreamMS),
		})
	s.finish(st, http.StatusOK, env)
}

// denyMapped 用已构造的 ErrorBody 短路（转发错误映射路径）。
func (s *Server) denyMapped(st *reqState, e *contract.ErrorBody) {
	def, _ := contract.ErrorDefOf(e.Code)
	status := http.StatusInternalServerError
	if def.HTTPStatus != nil {
		status = *def.HTTPStatus
	}
	s.finish(st, status, contract.FailEnvelope(st.trace, st.ev.Tool, e))
}

func agentHasTool(ap *policy.AgentPolicy, tool string) bool {
	for _, g := range ap.Grants {
		if g.Tool == tool {
			return true
		}
	}
	return false
}

func buildExecuteRequest(trace, tool string, norm map[string]any, tl contract.Tool, gw *registry.Gateway) contract.ExecuteRequest {
	ep := contract.ExecuteParams{
		Device:       norm["device"].([]string),
		Start:        strOf(norm, "start"),
		End:          strOf(norm, "end"),
		Level:        strSliceOf(norm, "level"),
		MinLevel:     strOf(norm, "min_level"),
		Keyword:      strSliceOf(norm, "keyword"),
		KeywordScope: strOf(norm, "keyword_scope"),
		Exclude:      strSliceOf(norm, "exclude"),
		Source:       strSliceOf(norm, "source"),
		Limit:        intOf(norm, "limit", tl.Limits.DefaultLimit),
		Order:        strOf(norm, "order"),
		Cursor:       strOf(norm, "cursor"),
	}
	if ep.Order == "" {
		ep.Order = "asc"
	}
	if ep.KeywordScope == "" {
		ep.KeywordScope = "message"
	}
	return contract.ExecuteRequest{
		TraceID: trace,
		Tool:    tool,
		Params:  ep,
		Limits: contract.ExecLimits{
			TimeoutMS:          int64(gw.TimeoutMS - gw.TimeoutReserveMS),
			MaxScanBytes:       tl.Limits.MaxScanBytes,
			MaxLines:           tl.Limits.MaxLines,
			Limit:              ep.Limit,
			MaxParseErrorRatio: tl.Limits.MaxParseErrorRatio,
		},
		DeadlineUnixMS: time.Now().Add(time.Duration(gw.TimeoutMS) * time.Millisecond).UnixMilli(),
	}
}

// crossChecks 是 schema 之外的业务级交叉校验。
func crossChecks(tl *contract.Tool, norm map[string]any) []contract.FieldErr {
	start, end := strOf(norm, "start"), strOf(norm, "end")
	if start == "" || end == "" {
		return nil // cursor 模式
	}
	st, err1 := time.Parse(time.RFC3339Nano, start)
	en, err2 := time.Parse(time.RFC3339Nano, end)
	if err1 == nil && err2 == nil {
		maxH := time.Duration(tl.Limits.MaxTimeRangeHours) * time.Hour
		if en.Sub(st) > maxH {
			return []contract.FieldErr{{
				Field: "start", Code: contract.CodeTimeRangeExceeded,
				Constraint: map[string]any{"max_time_range_hours": tl.Limits.MaxTimeRangeHours},
				Actual:     map[string]any{"span_hours": en.Sub(st).Hours()},
			}}
		}
	}
	return nil
}

func paramsSummary(norm map[string]any) map[string]any {
	m := map[string]any{"device": norm["device"], "limit": norm["limit"], "order": norm["order"]}
	if s, e := strOf(norm, "start"), strOf(norm, "end"); s != "" && e != "" {
		st, err1 := time.Parse(time.RFC3339Nano, s)
		en, err2 := time.Parse(time.RFC3339Nano, e)
		if err1 == nil && err2 == nil {
			m["time_range_sec"] = int(en.Sub(st).Seconds())
		}
	}
	if lv := strSliceOf(norm, "level"); len(lv) > 0 {
		m["level"] = lv
	}
	return m
}

func redactItems(entries []contract.LogEntry, prof *redact.Profile) ([]contract.Item, int, []string) {
	items := make([]contract.Item, 0, len(entries))
	hits := 0
	ruleSet := map[string]bool{}
	for _, en := range entries {
		msg := en.Message
		if prof != nil {
			var rules []string
			var h int
			msg, h, rules = prof.Redact(en.Message)
			hits += h
			for _, r := range rules {
				ruleSet[r] = true
			}
		}
		items = append(items, contract.Item{
			TS: en.TS, Level: en.Level, Device: en.Device,
			Source: en.Source, Message: msg, LineNo: en.LineNo,
		})
	}
	rules := make([]string, 0, len(ruleSet))
	for r := range ruleSet {
		rules = append(rules, r)
	}
	return items, hits, rules
}

func relaxRequired(schema map[string]contract.ParamSpec, names ...string) map[string]contract.ParamSpec {
	out := make(map[string]contract.ParamSpec, len(schema))
	for k, v := range schema {
		out[k] = v
	}
	for _, n := range names {
		if ps, ok := out[n]; ok {
			ps.Required = false
			out[n] = ps
		}
	}
	return out
}

func strOf(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return v
	}
	return ""
}

func strSliceOf(m map[string]any, k string) []string {
	switch v := m[k].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			if s, ok := it.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func intOf(m map[string]any, k string, def int) int {
	if v, ok := m[k].(int); ok {
		return v
	}
	return def
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}
