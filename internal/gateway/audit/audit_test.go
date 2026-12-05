package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMultiInstanceChain_VerifyDetectDeleteAndTamper AC-09：
// 双实例各写 100 条 → ① 全量验证通过且两实例无冲突；② 删 1 条检出缺失；③ 改 1 字节检出篡改。
func TestMultiInstanceChain_VerifyDetectDeleteAndTamper(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "gw-1.jsonl")
	p2 := filepath.Join(dir, "gw-2.jsonl")

	w1, err := Open(Options{InstanceID: "gw-1", Path: p1, FailClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := Open(Options{InstanceID: "gw-2", Path: p2, FailClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, err := w1.Write(Event{TraceID: "tr_1", AgentID: "a1", Decision: "allow", HTTPStatus: 200}); err != nil {
			t.Fatal(err)
		}
		if _, err := w2.Write(Event{TraceID: "tr_2", AgentID: "a2", Decision: "deny", DenyReason: "DEVICE_NOT_AUTHORIZED", HTTPStatus: 403, ExitCode: 5}); err != nil {
			t.Fatal(err)
		}
	}
	_ = w1.Close()
	_ = w2.Close()

	// ① 全量校验通过
	res, err := Verify(p1, p2)
	if err != nil {
		t.Fatalf("双实例审计链校验失败: %v", err)
	}
	if res.TotalEvents != 200 || res.Instances["gw-1"] != 100 || res.Instances["gw-2"] != 100 {
		t.Fatalf("统计不符: %+v", res)
	}

	// ② 删 1 条检出缺失
	raw, _ := os.ReadFile(p1)
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	deleted := strings.Join(append(lines[:50], lines[51:]...), "\n") + "\n"
	pDel := filepath.Join(dir, "deleted.jsonl")
	_ = os.WriteFile(pDel, []byte(deleted), 0o600)
	if _, err := Verify(pDel); err == nil {
		t.Fatal("删除中间行必须检出失败")
	}

	// ③ 改 1 字节检出篡改
	tampered := strings.Replace(string(raw), `"decision":"allow"`, `"decision":"ALLOW"`, 1)
	pTam := filepath.Join(dir, "tampered.jsonl")
	_ = os.WriteFile(pTam, []byte(tampered), 0o600)
	if _, err := Verify(pTam); err == nil {
		t.Fatal("篡改 1 字节必须检出失败")
	}
}

// TestWatermark_FailClosed 水位双阈值测试（80% warn / 95% reject）。
func TestWatermark_FailClosed(t *testing.T) {
	dir := t.TempDir()
	usage := 0.50
	w, err := Open(Options{
		InstanceID:      "gw-1",
		Path:            filepath.Join(dir, "a.jsonl"),
		FailClosed:      true,
		WatermarkWarn:   0.80,
		WatermarkReject: 0.95,
		DiskUsageFn:     func(string) (float64, error) { return usage, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if warn, err := w.CheckWritable(); warn || err != nil {
		t.Fatalf("50%% 应正常: warn=%v err=%v", warn, err)
	}
	usage = 0.85
	if warn, err := w.CheckWritable(); !warn || err != nil {
		t.Fatalf("85%% 应 warn 但不拒: warn=%v err=%v", warn, err)
	}
	usage = 0.96
	if _, err := w.CheckWritable(); err != ErrAuditStorageFull {
		t.Fatalf("96%% fail_closed 应返回 ErrAuditStorageFull，实际 %v", err)
	}
}
