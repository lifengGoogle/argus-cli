package textlog

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
)

const fixtureBase = "../../../../testdata/logs"

func defaultLimits(limit int) contract.ExecLimits {
	return contract.ExecLimits{
		TimeoutMS:          10000,
		MaxScanBytes:       536870912,
		MaxLines:           2000000,
		Limit:              limit,
		MaxParseErrorRatio: 0.10,
	}
}

func makeQ(dev, rel string) *Querier {
	q, err := NewLocal(fixtureBase, map[string]string{dev: rel}, 1<<20)
	if err != nil {
		panic(err)
	}
	return q
}

func makeReq(dev string, start, end string, limit int) contract.ExecuteRequest {
	return contract.ExecuteRequest{
		TraceID: "tr_test",
		Tool:    "argus.query",
		Params: contract.ExecuteParams{
			Device: []string{dev},
			Start:  start,
			End:    end,
			Limit:  limit,
			Order:  "asc",
		},
		Limits: defaultLimits(limit),
	}
}

// TestTrapLog_LevelAndKeywordScope AC-07 回归锁：
// --level ERROR 精确匹配（不含 FATAL、不含 message 内含 "ERROR" 的 INFO 行）；
// keyword 默认作用域=message（设备名含 error 不命中）。
func TestTrapLog_LevelAndKeywordScope(t *testing.T) {
	q, nerr := NewLocal(fixtureBase, map[string]string{
		"dev-east-01":       "trap.log",
		"dev-east-02":       "trap.log",
		"dev-error-metrics": "trap.log",
	}, 1<<20)
	if nerr != nil {
		t.Fatal(nerr)
	}
	// 1. --level ERROR 查 dev-east-01：仅 2 条真 ERROR（line 6/7），不含 message 含 "ERROR" 的 INFO（line 1/2）
	req := makeReq("dev-east-01", "2026-12-03T05:00:00+08:00", "2026-12-03T07:00:00+08:00", 100)
	req.Params.Level = []string{"ERROR"}
	res, err := q.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("执行失败: %+v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("期望 2 条 ERROR，实际 %d: %+v", len(res.Items), res.Items)
	}
	for _, it := range res.Items {
		if it.Level != "ERROR" {
			t.Errorf("返回了非 ERROR 行: %+v", it)
		}
	}

	// 2. --level ERROR 查 dev-east-02：FATAL 不得被命中（AC-07 / B12）
	req2 := makeReq("dev-east-02", "2026-12-03T05:00:00+08:00", "2026-12-03T07:00:00+08:00", 100)
	req2.Params.Level = []string{"ERROR"}
	res2, err := q.Execute(context.Background(), req2)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Items) != 0 {
		t.Errorf("FATAL 行不应被 --level ERROR 命中，实际 %d 条", len(res2.Items))
	}

	// 3. --min-level ERROR 查 dev-east-02：FATAL 必须被阈值语义命中
	req3 := makeReq("dev-east-02", "2026-12-03T05:00:00+08:00", "2026-12-03T07:00:00+08:00", 100)
	req3.Params.MinLevel = "ERROR"
	res3, err := q.Execute(context.Background(), req3)
	if err != nil {
		t.Fatal(err)
	}
	if len(res3.Items) != 1 || res3.Items[0].Level != "FATAL" {
		t.Errorf("--min-level ERROR 应命中 FATAL，实际 %+v", res3.Items)
	}

	// 4. keyword=error 默认作用域=message：dev-error-metrics 设备名含 error，message 不含 → 0 命中
	req4 := makeReq("dev-error-metrics", "2026-12-03T05:00:00+08:00", "2026-12-03T07:00:00+08:00", 100)
	req4.Params.Keyword = []string{"error"}
	res4, err := q.Execute(context.Background(), req4)
	if err != nil {
		t.Fatal(err)
	}
	if len(res4.Items) != 0 {
		t.Errorf("keyword=message 作用域不应匹配设备名，实际命中 %d 条", len(res4.Items))
	}

	// 5. keyword_scope=line 时匹配整行 → 2 条命中
	req4.Params.KeywordScope = "line"
	res5, err := q.Execute(context.Background(), req4)
	if err != nil {
		t.Fatal(err)
	}
	if len(res5.Items) != 2 {
		t.Errorf("keyword_scope=line 期望 2 条，实际 %d", len(res5.Items))
	}
}

// TestSameMS_CursorPagination AC-05：同毫秒 50 条，limit=20 翻 3 页，合并去重后恰好 50 条且无重无漏。
func TestSameMS_CursorPagination(t *testing.T) {
	q := makeQ("dev-east-01", "same_ms.log")
	seen := map[int64]bool{}
	var all []contract.LogEntry
	cur := ""
	for page := 1; page <= 5; page++ {
		req := makeReq("dev-east-01", "", "", 20)
		if cur == "" {
			req.Params.Start = "2026-12-03T09:00:00+08:00"
			req.Params.End = "2026-12-03T11:00:00+08:00"
		} else {
			req.Params.Cursor = cur
		}
		res, err := q.Execute(context.Background(), req)
		if err != nil {
			t.Fatalf("第 %d 页失败: %+v", page, err)
		}
		for _, it := range res.Items {
			if seen[it.LineNo] {
				t.Errorf("重复行号 line_no=%d（页 %d）", it.LineNo, page)
			}
			seen[it.LineNo] = true
			all = append(all, it)
		}
		if res.Stats.NextCursor == "" {
			break
		}
		if res.Stats.TruncatedSide != "tail" {
			t.Errorf("asc 截断方向应为 tail，实际 %q", res.Stats.TruncatedSide)
		}
		cur = res.Stats.NextCursor
	}
	if len(all) != 50 {
		t.Fatalf("期望合并 50 条，实际 %d 条", len(all))
	}
}

// TestLongLine AC-11：2MB 单行不导致整体失败，parse_errors=1，前后两行正常返回。
func TestLongLine(t *testing.T) {
	q := makeQ("dev-east-01", "longline.log")
	req := makeReq("dev-east-01", "2026-12-03T07:00:00+08:00", "2026-12-03T09:00:00+08:00", 100)
	res, err := q.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("超长行不应使查询失败: %+v", err)
	}
	if res.Stats.ParseErrors != 1 {
		t.Errorf("期望 parse_errors=1，实际 %d", res.Stats.ParseErrors)
	}
	if len(res.Items) != 2 || res.Items[0].Message != "start" || res.Items[1].Message != "end" {
		t.Errorf("其余 2 行应正常返回，实际 %+v", res.Items)
	}
}

// TestMalformedAndNoMatch AC-12：空结果 ≠ 格式错配。
func TestMalformedAndNoMatch(t *testing.T) {
	// malformed.log：33% 坏行 > 10% → LOG_FORMAT_UNSUPPORTED
	qm := makeQ("dev-east-02", "malformed.log")
	req := makeReq("dev-east-02", "2026-12-03T10:00:00+08:00", "2026-12-03T13:00:00+08:00", 100)
	_, err := qm.Execute(context.Background(), req)
	if err == nil || err.Code != contract.CodeLogFormatUnsupported {
		t.Fatalf("malformed 期望 LOG_FORMAT_UNSUPPORTED，实际 %+v", err)
	}

	// no_match.log：合法但无关键词命中 → ok + items=[] + parse_errors=0
	qn := makeQ("dev-east-03", "no_match.log")
	req2 := makeReq("dev-east-03", "2026-12-03T06:00:00+08:00", "2026-12-03T08:00:00+08:00", 100)
	req2.Params.Keyword = []string{"never-exists"}
	res, err2 := qn.Execute(context.Background(), req2)
	if err2 != nil {
		t.Fatalf("no_match 不应报错: %+v", err2)
	}
	if len(res.Items) != 0 || res.Items == nil || res.Stats.ParseErrors != 0 {
		t.Errorf("期望空切片且 parse_errors=0，实际 %+v", res)
	}
}

// TestTimezoneNorm tz.log：4 种时区表达归一化到同一 +08:00 时刻。
func TestTimezoneNorm(t *testing.T) {
	q := makeQ("dev-east-01", "tz.log")
	req := makeReq("dev-east-01", "2026-12-03T09:59:59+08:00", "2026-12-03T10:00:01+08:00", 100)
	res, err := q.Execute(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 4 {
		t.Fatalf("期望 4 条全命中，实际 %d", len(res.Items))
	}
	for _, it := range res.Items {
		if it.TS != "2026-12-03T10:00:00.000+08:00" {
			t.Errorf("未归一化到 +08:00: %q", it.TS)
		}
	}
}

// TestByteBudget_PreReject AC-16：字节预算前置拒绝 → QUERY_TOO_BROAD（不超时、不扫描）。
func TestByteBudget_PreReject(t *testing.T) {
	q := makeQ("dev-east-01", "basic.log")
	req := makeReq("dev-east-01", "2026-12-01T00:00:00+08:00", "2026-12-03T23:59:59+08:00", 100)
	req.Limits.MaxScanBytes = 100 // 小于 basic.log 体积，强制前置触发
	_, err := q.Execute(context.Background(), req)
	if err == nil || err.Code != contract.CodeQueryTooBroad {
		t.Fatalf("期望 QUERY_TOO_BROAD，实际 %+v", err)
	}
}

// TestProbe_SkipsOutOfWindowFiles T2.5：窗口外文件被首末行探测跳过，0 字节扫描。
func TestProbe_SkipsOutOfWindowFiles(t *testing.T) {
	dir := t.TempDir()
	// 12-01 文件 + 12-03 文件
	oldF := filepath.Join(dir, "2026-12-01.log")
	newF := filepath.Join(dir, "2026-12-03.log")
	_ = os.WriteFile(oldF, []byte(strings.Repeat("2026-12-01T10:00:00.000+08:00 INFO dev-east-01 s old\n", 500)), 0o600)
	_ = os.WriteFile(newF, []byte("2026-12-03T10:00:00.000+08:00 ERROR dev-east-01 s target\n"), 0o600)

	q, nerr := NewLocal(dir, map[string]string{"dev-east-01": "."}, 1<<20)
	if nerr != nil {
		t.Fatal(nerr)
	}
	req := makeReq("dev-east-01", "2026-12-03T00:00:00+08:00", "2026-12-03T23:59:59+08:00", 100)
	// 预算 64KB：仅够读 newF（oldF 被 probe 窗口剔除后不占预算）
	req.Limits.MaxScanBytes = 64 << 10
	res, err := q.Execute(context.Background(), req)
	if err != nil {
		t.Fatalf("窗口外文件未被跳过: %+v", err)
	}
	if len(res.Items) != 1 || res.Stats.ScannedLines != 1 {
		t.Errorf("期望仅扫描 1 行，实际 items=%d scanned=%d", len(res.Items), res.Stats.ScannedLines)
	}
}

// TestDescOrder_TruncatedHead desc 返回尾部（最新）limit 条，truncated_side=head。
func TestDescOrder_TruncatedHead(t *testing.T) {
	q := makeQ("dev-east-01", "same_ms.log")
	req := makeReq("dev-east-01", "2026-12-03T09:00:00+08:00", "2026-12-03T11:00:00+08:00", 5)
	req.Params.Order = "desc"
	res, err := q.Execute(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Items) != 5 || res.Stats.TruncatedSide != "head" {
		t.Fatalf("期望 5 条且 truncated_side=head，实际 %d / %q", len(res.Items), res.Stats.TruncatedSide)
	}
	if res.Items[0].LineNo != 50 || res.Items[4].LineNo != 46 {
		t.Errorf("desc 应从最新行倒序：首=%d 尾=%d", res.Items[0].LineNo, res.Items[4].LineNo)
	}
}

// TestCancel_Propagates 超时/取消立刻停止，返回 QUERY_TIMEOUT。
func TestCancel_Propagates(t *testing.T) {
	q := makeQ("dev-east-01", "basic.log")
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	req := makeReq("dev-east-01", "2026-12-01T00:00:00+08:00", "2026-12-03T23:59:59+08:00", 100)
	_, err := q.Execute(ctx, req)
	if err == nil || err.Code != contract.CodeQueryTimeout {
		t.Fatalf("已取消 ctx 期望 QUERY_TIMEOUT，实际 %+v", err)
	}
}
