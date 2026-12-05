package ssh_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lifengGoogle/argus-cli/internal/contract"
	"github.com/lifengGoogle/argus-cli/internal/executor/adapter/textlog"
	"github.com/lifengGoogle/argus-cli/internal/executor/source"
	"github.com/lifengGoogle/argus-cli/internal/executor/source/ssh"
)

func writeClientKey(t *testing.T, dir string) string {
	t.Helper()
	k := getKeys(t)
	p := filepath.Join(dir, "id_test")
	if err := os.WriteFile(p, k.clientPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeFixture(t *testing.T, dir, name string) string {
	t.Helper()
	src, err := os.ReadFile("../../../../testdata/logs/basic.log")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, src, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// newSSHQuerier 组装经 fake SSH 服务查询远端日志的查询器。remotePath 是「远端机器上的
// 日志绝对路径」（fake 服务端在本进程内按真实路径执行命令，模拟远端机器）。
func newSSHQuerier(t *testing.T, targetAddr string, remotePath, clientKeyPath, hostFP string, via *ssh.ViaOptions) (*textlog.Querier, *ssh.Source) {
	t.Helper()
	dev := "dev-ssh-01"
	src, err := ssh.New(ssh.Options{
		Device: dev, Host: hostOf(targetAddr), Port: portOf(targetAddr),
		User: "tester", IdentityFile: clientKeyPath, HostKeySHA256: hostFP,
		MaxConns: 2, Via: via,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := source.NewRegistry(map[string]*source.Entry{
		dev: {Src: src, Ref: source.Ref{Device: dev, Access: source.AccessSSH, Path: remotePath}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	return &textlog.Querier{Reg: reg, MaxLineBytes: 1 << 20}, src
}

func hostOf(addr string) string {
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[:i]
		}
	}
	return addr
}

func portOf(addr string) int {
	idx := strings.LastIndex(addr, ":")
	if idx < 0 {
		return 0
	}
	n := 0
	for i := idx + 1; i < len(addr); i++ {
		if addr[i] < '0' || addr[i] > '9' {
			return n
		}
		n = n*10 + int(addr[i]-'0')
	}
	return n
}

// exitOf 取错误码对应的契约退出码（ExecuteError 线上结构不含 exit 字段，ADR-4 由 errors.json 权威定义）。
func exitOf(code string) int {
	d, _ := contract.ErrorDefOf(code)
	return d.ExitCode
}

func queryReq(start, end string, limit int) contract.ExecuteRequest {
	return contract.ExecuteRequest{
		TraceID: "tr_ssh_test", Tool: "argus.query",
		Params: contract.ExecuteParams{
			Device: []string{"dev-ssh-01"},
			Start:  start, End: end, Limit: limit, Order: "asc",
		},
		Limits: contract.ExecLimits{TimeoutMS: 8000, MaxScanBytes: 536870912, MaxLines: 2000000, Limit: limit, MaxParseErrorRatio: 0.1},
	}
}

func marshalItems(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestSSH_EquivalenceWithLocal AC-20：同一份日志经 local 与 ssh 查询，items/cursor/统计逐字节一致。
func TestSSH_EquivalenceWithLocal(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	fixtureDir := t.TempDir()
	fixture := writeFixture(t, fixtureDir, "remote.log")

	fake := startFakeSSH(t, k, fixtureDir, "")
	sshQ, _ := newSSHQuerier(t, fake.addr(), fixture, keyPath, k.hostFP, nil)
	localQ, err := textlog.NewLocal(fixtureDir, map[string]string{"dev-ssh-01": "remote.log"}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}

	req := queryReq("2026-12-03T00:00:00+08:00", "2026-12-03T12:00:00+08:00", 3)
	rs, rerr := sshQ.Execute(context.Background(), req)
	if rerr != nil {
		t.Fatalf("ssh 查询失败: %+v", rerr)
	}
	ls, lerr := localQ.Execute(context.Background(), req)
	if lerr != nil {
		t.Fatalf("local 查询失败: %+v", lerr)
	}
	// ts/device/level/message/line_no 与游标、截断语义全部一致
	if marshalItems(t, rs) != marshalItems(t, ls) {
		t.Fatalf("local/ssh 结果不等价:\nssh : %s\nlocal: %s", marshalItems(t, rs), marshalItems(t, ls))
	}

	// 游标翻页续读等价（AC-05 延伸）
	if rs.Stats.NextCursor != "" {
		req2 := queryReq("", "", 3)
		req2.Params.Cursor = rs.Stats.NextCursor
		rs2, e1 := sshQ.Execute(context.Background(), req2)
		ls2, e2 := localQ.Execute(context.Background(), req2)
		if e1 != nil || e2 != nil {
			t.Fatalf("游标续读失败: %v / %v", e1, e2)
		}
		if marshalItems(t, rs2) != marshalItems(t, ls2) {
			t.Fatal("游标续读 local/ssh 结果不等价")
		}
	}
}

// TestSSH_FingerprintMismatch AC-22：目标机指纹变更 → 拒绝且对外为不可重试的「源不可用」。
func TestSSH_FingerprintMismatch(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	fixtureDir := t.TempDir()
	fixture := writeFixture(t, fixtureDir, "remote.log")
	fake := startFakeSSH(t, k, fixtureDir, "")

	sshQ, _ := newSSHQuerier(t, fake.addr(), fixture, keyPath, "SHA256:ZmFrZQ==", nil) // 错误指纹
	_, rerr := sshQ.Execute(context.Background(), queryReq("2026-12-03T00:00:00+08:00", "2026-12-03T12:00:00+08:00", 3))
	if rerr == nil || rerr.Code != contract.CodeLogSourceUnavail || exitOf(rerr.Code) != 7 {
		t.Fatalf("指纹不匹配期望 LOG_SOURCE_UNAVAILABLE(exit 7)，实际 %+v", rerr)
	}
}

// TestSSH_BudgetPreReject AC-16/AC-24：超预算前置拒绝（不进入扫描，exit 2 而非超时）。
func TestSSH_BudgetPreReject(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	fixtureDir := t.TempDir()
	fixture := writeFixture(t, fixtureDir, "remote.log")
	fake := startFakeSSH(t, k, fixtureDir, "")

	sshQ, _ := newSSHQuerier(t, fake.addr(), fixture, keyPath, k.hostFP, nil)
	sshQ.MaxLineBytes = 1 << 20
	req := queryReq("2026-12-03T00:00:00+08:00", "2026-12-03T12:00:00+08:00", 3)
	req.Limits.MaxScanBytes = 100 // 远小于文件体积
	_, rerr := sshQ.Execute(context.Background(), req)
	if rerr == nil || rerr.Code != contract.CodeQueryTooBroad || exitOf(rerr.Code) != 2 {
		t.Fatalf("期望 QUERY_TOO_BROAD(exit 2)，实际 %+v", rerr)
	}
	// P1-3 修复后：预算判定在 probe 之前 → 全量读取（cat）必须为 0 次
	if cat := fake.count("cat"); cat != 0 {
		t.Fatalf("预算前置拒绝应零内容读取，cat=%d", cat)
	}
}

// TestSSH_JumpChain AC-28：经 1 层跳板查询与直连逐字节一致；跳板指纹独立校验。
func TestSSH_JumpChain(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	fixtureDir := t.TempDir()
	fixture := writeFixture(t, fixtureDir, "remote.log")

	target := startFakeSSH(t, k, fixtureDir, "")
	bastion := startFakeSSH(t, k, fixtureDir, target.addr()) // 跳板仅允许转发到目标机

	via := &ssh.ViaOptions{
		Host: "127.0.0.1", Port: bastion.port(), User: "jump",
		IdentityFile: keyPath, HostKeySHA256: k.hostFP, MaxConns: 2,
	}
	sshQ, _ := newSSHQuerier(t, target.addr(), fixture, keyPath, k.hostFP, via)
	req := queryReq("2026-12-03T00:00:00+08:00", "2026-12-03T12:00:00+08:00", 5)
	viaRes, verr := sshQ.Execute(context.Background(), req)
	if verr != nil {
		t.Fatalf("跳板链查询失败: %+v", verr)
	}

	directQ, _ := newSSHQuerier(t, target.addr(), fixture, keyPath, k.hostFP, nil)
	directRes, derr := directQ.Execute(context.Background(), req)
	if derr != nil {
		t.Fatalf("直连查询失败: %+v", derr)
	}
	if marshalItems(t, viaRes) != marshalItems(t, directRes) {
		t.Fatal("跳板与直连结果不等价")
	}

	// 跳板指纹独立校验：跳板指纹错误 → 拒绝（不影响同指纹直连）
	badVia := &ssh.ViaOptions{
		Host: "127.0.0.1", Port: bastion.port(), User: "jump",
		IdentityFile: keyPath, HostKeySHA256: "SHA256:ZmFrZQ==", MaxConns: 2,
	}
	badQ, _ := newSSHQuerier(t, target.addr(), fixture, keyPath, k.hostFP, badVia)
	if _, berr := badQ.Execute(context.Background(), req); berr == nil || exitOf(berr.Code) != 7 {
		t.Fatalf("跳板指纹不匹配应拒绝，实际 %+v", berr)
	}
}

// TestSSH_CancelPropagation AC-25：ctx 超时 → 查询返回 timeout 且不产生部分成功假象。
func TestSSH_CancelPropagation(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	fixtureDir := t.TempDir()
	fixture := writeFixture(t, fixtureDir, "remote.log")
	// 远端每条命令人为延迟 300ms：任何预算 < 300ms 的查询必超时
	fake := startFakeSSHDelay(t, k, fixtureDir, "", 300*time.Millisecond)

	sshQ, _ := newSSHQuerier(t, fake.addr(), fixture, keyPath, k.hostFP, nil)
	req := queryReq("2026-12-03T00:00:00+08:00", "2026-12-03T12:00:00+08:00", 100)
	req.Limits.TimeoutMS = 120 // 大于拨号窗口、小于命令延迟
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_, rerr := sshQ.Execute(ctx, req)
	if rerr == nil || exitOf(rerr.Code) != 3 {
		t.Fatalf("取消传播期望 exit 3，实际 %+v", rerr)
	}
}

// TestSSH_DialRefused 瞬时不可达 → SOURCE_UNREACHABLE（可重试，ADR-16 新码语义）。
func TestSSH_DialRefused(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	// 无人监听的端口 → connection refused
	sshQ, _ := newSSHQuerier(t, "127.0.0.1:1", "/tmp/na.log", keyPath, k.hostFP, nil)
	_, rerr := sshQ.Execute(context.Background(), queryReq("2026-12-03T00:00:00+08:00", "2026-12-03T12:00:00+08:00", 3))
	if rerr == nil || rerr.Code != contract.CodeSourceUnreachable || exitOf(rerr.Code) != 6 {
		t.Fatalf("拒绝连接期望 SOURCE_UNREACHABLE(exit 6)，实际 %+v", rerr)
	}
}

// TestSSH_ViaBreakerFastFail AC-29（P1-2）：跳板连续 3 次连接失败 → 30s 内直拒且不再拨号。
func TestSSH_ViaBreakerFastFail(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	// 无人监听的跳板端口：每次拨号立即 refused（计连接失败）
	bastion := "127.0.0.1:1"
	via := &ssh.ViaOptions{
		Host: "127.0.0.1", Port: 1, User: "jump",
		IdentityFile: keyPath, HostKeySHA256: k.hostFP, MaxConns: 2,
	}
	_ = bastion
	sshQ, src := newSSHQuerier(t, "127.0.0.1:1", "/tmp/na.log", keyPath, k.hostFP, via)
	req := queryReq("2026-12-03T00:00:00+08:00", "2026-12-03T12:00:00+08:00", 3)

	// 前 3 次：拨号失败（fast，refused）
	for i := 0; i < 3; i++ {
		if _, rerr := sshQ.Execute(context.Background(), req); rerr == nil {
			t.Fatalf("第 %d 次应失败", i+1)
		}
	}
	// 指标：跳板熔断打开
	if mt := source.DefaultMetrics.Text(); !strings.Contains(mt, `executor_via_breaker_state{via_hash="`) || !strings.Contains(mt, " 1") {
		t.Fatalf("跳板熔断指标应为 Open:\n%s", mt)
	}
	// 第 4 次：熔断直拒，必须显著快于完整拨号（含 RSA 握手 3s 预算）
	start := time.Now()
	_, rerr := sshQ.Execute(context.Background(), req)
	elapsed := time.Since(start)
	if rerr == nil || exitOf(rerr.Code) != 6 {
		t.Fatalf("熔断期应返回可重试错误，实际 %+v", rerr)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("熔断期应快速拒绝，耗时 %v", elapsed)
	}
	_ = src
}

// TestSSH_TopologyNoLeak AC-27（P1-4）：失败路径的日志/指标/错误消息不含明文主机端口。
func TestSSH_TopologyNoLeak(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	fixtureDir := t.TempDir()
	fixture := writeFixture(t, fixtureDir, "remote.log")
	fake := startFakeSSH(t, k, fixtureDir, "")

	// 捕获结构化日志
	var buf logBuffer
	old := source.LogWriter
	source.LogWriter = &buf
	defer func() { source.LogWriter = old }()

	// 错误指纹 → hostkey 拒绝路径
	sshQ, _ := newSSHQuerier(t, fake.addr(), fixture, keyPath, "SHA256:ZmFrZQ==", nil)
	_, rerr := sshQ.Execute(context.Background(), queryReq("2026-12-03T00:00:00+08:00", "2026-12-03T12:00:00+08:00", 3))
	if rerr == nil {
		t.Fatal("应失败")
	}
	if !strings.Contains(buf.String(), "endpoint_hash") || !strings.Contains(buf.String(), `"reason":"hostkey"`) {
		t.Fatalf("结构化日志应含 endpoint_hash 与 reason=hostkey:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "127.0.0.1") {
		t.Fatalf("日志泄露明文拓扑:\n%s", buf.String())
	}
	// 指标文本同样不落明文
	if mt := source.DefaultMetrics.Text(); strings.Contains(mt, "127.0.0.1") {
		t.Fatalf("指标泄露明文拓扑:\n%s", mt)
	}
	// 错误消息为契约通用文案，不含主机地址
	if strings.Contains(rerr.Message, "127.0.0.1") {
		t.Fatalf("错误消息泄露明文拓扑: %s", rerr.Message)
	}
}

type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// TestSSH_BusyFastFail P1-1：配额满载立即拒绝（不排队），错误归类 CONCURRENCY_LIMITED。
func TestSSH_BusyFastFail(t *testing.T) {
	k := getKeys(t)
	keyPath := writeClientKey(t, t.TempDir())
	fixtureDir := t.TempDir()
	fixture := writeFixture(t, fixtureDir, "remote.log")
	// 每条命令 300ms：第一条 Stat 占住唯一并发槽
	fake := startFakeSSHDelay(t, k, fixtureDir, "", 300*time.Millisecond)

	dev := "dev-ssh-01"
	src, err := ssh.New(ssh.Options{
		Device: dev, Host: hostOf(fake.addr()), Port: portOf(fake.addr()),
		User: "tester", IdentityFile: keyPath, HostKeySHA256: k.hostFP, MaxConns: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go src.Stat(ctx, source.Ref{Device: dev, Access: source.AccessSSH, Path: fixture})
	time.Sleep(80 * time.Millisecond) // 让第一条进入 exec（槽已占）

	t0 := time.Now()
	_, err2 := src.Stat(ctx, source.Ref{Device: dev, Access: source.AccessSSH, Path: fixture})
	elapsed := time.Since(t0)
	if !errors.Is(err2, source.ErrBusy) {
		t.Fatalf("满载应立即返回 ErrBusy，实际 %v", err2)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("满载应快速拒绝（不排队），耗时 %v", elapsed)
	}
}
