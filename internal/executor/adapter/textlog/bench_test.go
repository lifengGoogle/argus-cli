package textlog

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lifengGoogle/argus-cli/internal/contract"
)

// BenchmarkTextlogScan L6 性能基准：10 万行（~10MB）顺序流式扫描 + 纯子串匹配吞吐。
func BenchmarkTextlogScan(b *testing.B) {
	dir := b.TempDir()
	line := "2026-12-03T10:15:22.104+08:00 INFO dev-east-01 eth0-driver heartbeat ok uptime=248400s cpu=18% mem=44%\n"
	target := "2026-12-03T10:15:22.200+08:00 ERROR dev-east-01 eth0-driver link flap detected interface=eth0\n"
	var sb strings.Builder
	sb.Grow(len(line)*100000 + len(target))
	for i := 0; i < 100000; i++ {
		sb.WriteString(line)
	}
	sb.WriteString(target)
	p := filepath.Join(dir, "bench.log")
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		b.Fatal(err)
	}

	q, err := NewLocal(dir, map[string]string{"dev-east-01": "bench.log"}, 1<<20)
	if err != nil {
		b.Fatal(err)
	}
	req := contract.ExecuteRequest{
		TraceID: "tr_bench", Tool: "argus.query",
		Params: contract.ExecuteParams{
			Device: []string{"dev-east-01"},
			Start:  "2026-12-03T10:00:00+08:00", End: "2026-12-03T11:00:00+08:00",
			Level: []string{"ERROR"}, Keyword: []string{"link flap"}, Limit: 100, Order: "asc",
		},
		Limits: contract.ExecLimits{TimeoutMS: 10000, MaxScanBytes: 64 << 20, MaxLines: 2000000, Limit: 100, MaxParseErrorRatio: 0.1},
	}

	b.SetBytes(int64(sb.Len()))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := q.Execute(context.Background(), req)
		if err != nil || len(res.Items) != 1 {
			b.Fatalf("扫描失败: res=%+v err=%+v", res, err)
		}
	}
}

// BenchmarkByteBudgetPreReject L6/AC-16：超预算前置拒绝（仅 probe 首末行，毫秒级拒绝而不扫全盘）。
func BenchmarkByteBudgetPreReject(b *testing.B) {
	dir := b.TempDir()
	line := "2026-12-03T10:15:22.104+08:00 INFO dev-east-01 eth0-driver payload=padding-padding-padding\n"
	p := filepath.Join(dir, "huge.log")
	if err := os.WriteFile(p, []byte(strings.Repeat(line, 50000)), 0o600); err != nil {
		b.Fatal(err)
	}
	q, err := NewLocal(dir, map[string]string{"dev-east-01": "huge.log"}, 1<<20)
	if err != nil {
		b.Fatal(err)
	}
	req := contract.ExecuteRequest{
		TraceID: "tr_b", Tool: "argus.query",
		Params: contract.ExecuteParams{
			Device: []string{"dev-east-01"},
			Start:  "2026-12-03T00:00:00+08:00", End: "2026-12-03T23:59:59+08:00",
			Limit: 100, Order: "asc",
		},
		Limits: contract.ExecLimits{TimeoutMS: 10000, MaxScanBytes: 1024, MaxLines: 2000000, Limit: 100, MaxParseErrorRatio: 0.1},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := q.Execute(context.Background(), req)
		if err == nil || err.Code != contract.CodeQueryTooBroad {
			b.Fatalf("期望 QUERY_TOO_BROAD，实际 %+v", err)
		}
	}
}
