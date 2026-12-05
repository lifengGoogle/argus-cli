package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/cli/credential"
	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// TestInvoke_RetryOnlyExit6AndMaxOnce T1.3 DoD：仅 exit 6 重试且最多 1 次；幂等键跨重试不变。
func TestInvoke_RetryOnlyExit6AndMaxOnce(t *testing.T) {
	var calls atomic.Int32
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(contract.FailEnvelope("tr_1", "argus.query",
				contract.NewError(contract.CodeRateLimited).WithRetryAfterMS(10)))
			return
		}
		_ = json.NewEncoder(w).Encode(contract.OKEnvelope("tr_1", "argus.query",
			&contract.QueryData{Device: []string{"d1"}, Items: []contract.Item{}},
			&contract.Meta{Redaction: contract.Redaction{Rules: []string{}}}))
	}))
	defer srv.Close()

	cli, errBody := New(&credential.Resolved{GatewayURL: srv.URL, AgentToken: "a", UserToken: "u"}, 2*time.Second, nil)
	if errBody != nil {
		t.Fatal(errBody)
	}
	cli.sleep = func(time.Duration) {}

	env := cli.Invoke(context.Background(), "tr_1", "argus.query", map[string]any{"device": []string{"d1"}})
	if !env.OK {
		t.Fatalf("重试 1 次后应成功: %+v", env.Error)
	}
	if calls.Load() != 2 {
		t.Fatalf("期望调用 2 次（初试+1次重试），实际 %d", calls.Load())
	}
	if keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("FR-5.4 幂等键必须在重试间保持一致: %v", keys)
	}
}

// TestInvoke_NoRetryOnTimeoutOrForbidden 超时/4xx/504 严格 0 次重试（AC-14）。
func TestInvoke_NoRetryOnTimeoutOrForbidden(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
		wantEx int
	}{
		{"timeout", 504, contract.CodeQueryTimeout, 3},
		{"forbidden", 403, contract.CodeDeviceNotAuthorized, 5},
		{"invalid", 400, contract.CodeParamInvalid, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(contract.FailEnvelope("tr_1", "argus.query", contract.NewError(tc.code)))
			}))
			defer srv.Close()
			cli, _ := New(&credential.Resolved{GatewayURL: srv.URL}, 2*time.Second, nil)
			cli.sleep = func(time.Duration) {}
			env := cli.Invoke(context.Background(), "tr_1", "argus.query", map[string]any{})
			if env.OK || env.Error.ExitCode != tc.wantEx {
				t.Fatalf("期望 exit %d，实际 %+v", tc.wantEx, env.Error)
			}
			if calls.Load() != 1 {
				t.Fatalf("%s 严禁重试，实际请求 %d 次", tc.name, calls.Load())
			}
		})
	}
}

// TestInvoke_ClientTimeoutMapsToExit3 客户端超时映射为 QUERY_TIMEOUT (exit 3) 且 0 次重试。
func TestInvoke_ClientTimeoutMapsToExit3(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()
	cli, _ := New(&credential.Resolved{GatewayURL: srv.URL}, 50*time.Millisecond, nil)
	env := cli.Invoke(context.Background(), "tr_to", "argus.query", map[string]any{})
	if env.OK || env.Error.ExitCode != 3 {
		t.Fatalf("期望 exit 3，实际 %+v", env.Error)
	}
	if calls.Load() != 1 {
		t.Fatalf("客户端超时严禁重试，实际请求 %d 次", calls.Load())
	}
}
