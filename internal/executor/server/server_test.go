package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/executor/adapter/textlog"
	"github.com/lifengGoogle/argus-cli/internal/executor/source"
)

func newTestServer(workers int) *Server {
	q, err := textlog.NewLocal("../../../testdata/logs", map[string]string{"dev-east-01": "basic.log"}, 1<<20)
	if err != nil {
		panic(err)
	}
	return New(q, workers)
}

func postExec(h http.Handler, req contract.ExecuteRequest, headers map[string]string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(req)
	r := httptest.NewRequest(http.MethodPost, "/internal/v1/execute", bytes.NewReader(b))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestExecute_SuccessAndErrors(t *testing.T) {
	s := newTestServer(2)
	h := s.Handler()
	req := contract.ExecuteRequest{
		TraceID: "tr_1",
		Tool:    "argus.query",
		Params: contract.ExecuteParams{
			Device: []string{"dev-east-01"},
			Start:  "2026-12-03T00:00:00+08:00",
			End:    "2026-12-03T23:59:59+08:00",
			Level:  []string{"ERROR"},
			Limit:  100,
			Order:  "asc",
		},
		Limits: contract.ExecLimits{
			TimeoutMS: 10000, MaxScanBytes: 10 << 20, MaxLines: 100000, Limit: 100, MaxParseErrorRatio: 0.1,
		},
	}
	rec := postExec(h, req, map[string]string{"X-Timeout-Ms": "9900"})
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var ok contract.ExecuteSuccess
	if err := json.Unmarshal(rec.Body.Bytes(), &ok); err != nil {
		t.Fatal(err)
	}
	if len(ok.Items) == 0 {
		t.Error("应命中 dev-east-01 ERROR 日志")
	}

	// 不存在的设备 → 404 DEVICE_NOT_FOUND
	req.Params.Device = []string{"../etc/passwd"}
	rec2 := postExec(h, req, nil)
	if rec2.Code != http.StatusNotFound {
		t.Errorf("穿越设备期望 404，实际 %d", rec2.Code)
	}
	var e contract.ExecuteError
	_ = json.Unmarshal(rec2.Body.Bytes(), &e)
	if e.Code != contract.CodeDeviceNotFound {
		t.Errorf("期望 DEVICE_NOT_FOUND，实际 %q", e.Code)
	}
}

// TestWorkerPool_OverloadedReturns503 T2.1：有界并发池满载立即 503 CONCURRENCY_LIMITED，不排队。
func TestWorkerPool_OverloadedReturns503(t *testing.T) {
	s := newTestServer(1)
	// 占满唯一的槽位
	s.pool <- struct{}{}
	defer func() { <-s.pool }()

	rec := postExec(s.Handler(), contract.ExecuteRequest{}, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("满载期望 503，实际 %d", rec.Code)
	}
	var e contract.ExecuteError
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Code != contract.CodeConcurrencyLimited {
		t.Errorf("期望 CONCURRENCY_LIMITED，实际 %q", e.Code)
	}
}

// TestWorkerPool_ReleasesSlots 并发完成后所有槽位归还，无泄漏。
func TestWorkerPool_ReleasesSlots(t *testing.T) {
	s := newTestServer(2)
	h := s.Handler()
	req := contract.ExecuteRequest{
		Params: contract.ExecuteParams{
			Device: []string{"dev-east-01"},
			Start:  "2026-12-03T00:00:00+08:00",
			End:    "2026-12-03T23:59:59+08:00",
			Limit:  10,
		},
		Limits: contract.ExecLimits{
			TimeoutMS: 5000, MaxScanBytes: 10 << 20, MaxLines: 100000, Limit: 10, MaxParseErrorRatio: 0.1,
		},
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			postExec(h, req, nil)
		}()
	}
	wg.Wait()
	if len(s.pool) != 0 {
		t.Errorf("槽位泄漏：剩余占用 %d", len(s.pool))
	}
}

// TestSetQuerier_HotSwap AC-26（P2-5 配套）：SIGHUP 语义——新请求走新查询器，旧查询器仍可独立服务在飞请求。
func TestSetQuerier_HotSwap(t *testing.T) {
	s := newTestServer(2)
	old := s.querier()
	q2, err := textlog.NewLocal("../../../testdata/logs", map[string]string{"dev-east-01": "same_ms.log"}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	s.SetQuerier(q2)
	if s.querier() == old {
		t.Fatal("SetQuerier 后应指向新查询器")
	}
	// 旧查询器在飞语义：仍可独立完成查询（draining）
	req := contract.ExecuteRequest{
		Params: contract.ExecuteParams{
			Device: []string{"dev-east-01"},
			Start:  "2026-12-03T09:00:00+08:00", End: "2026-12-03T11:00:00+08:00", Limit: 5,
		},
		Limits: contract.ExecLimits{TimeoutMS: 5000, MaxScanBytes: 1 << 20, MaxLines: 1000, Limit: 5, MaxParseErrorRatio: 0.1},
	}
	ok, ee := old.Execute(context.Background(), req)
	if ee != nil || len(ok.Items) != 5 {
		t.Fatalf("旧查询器 draining 语义破坏: %+v", ee)
	}
	// 新查询器指向 same_ms.log：同请求应命中 50 行中的 5 行（不同的数据源）
	ok2, ee2 := s.querier().Execute(context.Background(), req)
	if ee2 != nil || len(ok2.Items) != 5 {
		t.Fatalf("新查询器服务失败: %+v", ee2)
	}
}

// TestMetricsEndpoint S-9：executor /metrics 输出接入层指标文本。
func TestMetricsEndpoint(t *testing.T) {
	// 预热一个计数器（空指标表输出为空属正常）
	source.DefaultMetrics.Inc(`executor_source_errors_total{access="test",reason="warmup"}`)
	s := newTestServer(2)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "executor_source_errors_total") {
		t.Fatalf("metrics 端点异常: code=%d body=%q", rec.Code, rec.Body.String())
	}
}
