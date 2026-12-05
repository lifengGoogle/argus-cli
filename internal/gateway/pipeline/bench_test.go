package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/gateway/audit"
	"github.com/lifengGoogle/argus-cli/internal/gateway/authn"
	"github.com/lifengGoogle/argus-cli/internal/gateway/metrics"
	"github.com/lifengGoogle/argus-cli/internal/gateway/policy"
	"github.com/lifengGoogle/argus-cli/internal/gateway/redact"
	"github.com/lifengGoogle/argus-cli/internal/gateway/registry"
)

// TestSLO_GatewayOverheadP99Under50ms §6.3 SLO 实测：网关自身附加延迟 P99 <= 50ms（不含下游）。
func TestSLO_GatewayOverheadP99Under50ms(t *testing.T) {
	// 零耗时 stub executor，纯粹测量网关认证/授权/校验/限流/熔断/脱敏/审计落盘全管线附加开销
	zeroExec := func(ctx context.Context, ep string, req contract.ExecuteRequest, tm int64) (*contract.ExecuteSuccess, int, *contract.ExecuteError) {
		return &contract.ExecuteSuccess{
			Items: []contract.LogEntry{{
				TS: "2026-12-03T10:15:22.104+08:00", Level: "ERROR", Device: "dev-east-01",
				Source: "eth0-driver", Message: "link flap phone=13812345678", LineNo: 1,
			}},
			Stats:           contract.ExecStats{ScannedLines: 1, ScannedBytes: 128},
			DataFreshnessTS: "2026-12-03T10:15:22.104+08:00",
		}, 200, nil
	}

	tmp := t.TempDir()
	polsF := filepath.Join(tmp, "policies.yaml")
	_ = os.WriteFile(polsF, []byte(`default_decision: "deny"
device_groups:
  edge-east: ["dev-east-01"]
agent_policies:
  - agent_id: "wb-ops-agent-01"
    rate_limit: { qps: 10000, burst: 10000, max_concurrency: 100 }
    grants:
      - tool: "argus.query"
        device_groups: ["edge-east"]
        time_windows:
          - weekdays: ["Mon","Tue","Wed","Thu","Fri","Sat","Sun"]
            start: "00:00"
            end: "23:59"
            timezone: "Asia/Shanghai"
`), 0o600)

	aw, err := audit.Open(audit.Options{InstanceID: "gw-slo", Path: filepath.Join(tmp, "audit.jsonl"), FailClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	defer aw.Close()

	tools, _ := registry.LoadTools("../../../configs/tools.yaml")
	pols, _ := policy.Load(polsF)
	agents, _ := authn.LoadAgents(mkAgentsFile(t))
	prof, _ := redact.LoadProfile("../../../configs/redaction.yaml", "default-log")
	gw := &registry.Gateway{
		ContractVersion: 1, Instances: 1, MaxInflightTotal: 100, MaxInflightPerInstance: 100,
		TimeoutMS: 10000, TimeoutReserveMS: 100, InstanceID: "gw-slo",
		Audit:   registry.AuditConfig{FailClosed: true, DiskWatermarkWarn: 0.8, DiskWatermarkReject: 0.95, HashAnchorIntervalSec: 60},
		JWT:     registry.JWTConfig{SharedSecret: devSecret},
		Breaker: registry.BreakerConfig{FailThreshold: 5, CooldownMS: 1000, MaxProbes: 2},
	}
	srv, err := New(Deps{
		Gw: gw, Tools: tools, Policies: pols, Agents: agents, RedactP: prof,
		UserSnapshot: map[string][]string{devUser: {"edge-east"}},
		Forward:      zeroExec,
	}, aw, metrics.New())
	if err != nil {
		t.Fatal(err)
	}

	jwt := mkJWT(t, devUser, []string{"edge-east"}, time.Now().Add(15*time.Minute))
	body, _ := json.Marshal(map[string]any{"params": goodParams})

	const N = 100
	latencies := make([]time.Duration, 0, N)
	for i := 0; i < N; i++ {
		r := httptest.NewRequest(http.MethodPost, "/v1/tools/argus.query:invoke", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+devAgentToken)
		r.Header.Set("X-Delegated-User-Token", jwt)
		rec := httptest.NewRecorder()
		t0 := time.Now()
		srv.ServeHTTP(rec, r)
		latencies = append(latencies, time.Since(t0))
		if rec.Code != 200 {
			t.Fatalf("第 %d 次请求失败: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[N/2]
	p99 := latencies[int(float64(N)*0.99)]
	t.Logf("网关全管线附加延迟（含同步 fsync 审计 + 脱敏）: P50=%v P99=%v (SLO <= 50ms)", p50, p99)
	if p99 > 50*time.Millisecond {
		t.Fatalf("P99=%v 超过 SLO 50ms 上限", p99)
	}
}
