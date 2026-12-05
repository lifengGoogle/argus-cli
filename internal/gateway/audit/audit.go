// Package audit 实现网关防篡改审计日志（FR-6 / T3.8 / ADR-9）。
// 每实例维护独立 SHA-256 哈希链（复合主键 instance_id + seq），同步落盘；
// 磁盘水位超 reject 阈值且 fail_closed=true 时拒绝放行新请求。
package audit

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// GenesisHash 是链首锚点。
const GenesisHash = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// ErrAuditStorageFull 在磁盘达到 reject 水位且 fail_closed=true 时返回。
var ErrAuditStorageFull = errors.New("审计存储已达拒绝水位")

// Event 是单条结构化审计事件（DESIGN §6.1 + ADR-9 instance_id）。
type Event struct {
	InstanceID     string         `json:"instance_id"`
	Seq            int64          `json:"seq"`
	Timestamp      string         `json:"timestamp"`
	TraceID        string         `json:"trace_id"`
	AgentID        string         `json:"agent_id"`
	DelegatedUser  string         `json:"delegated_user"`
	Tool           string         `json:"tool"`
	RiskLevel      string         `json:"risk_level"`
	ParamsDigest   string         `json:"params_digest"`
	ParamsSummary  map[string]any `json:"params_summary,omitempty"`
	IdempotencyKey string         `json:"idempotency_key"`
	Decision       string         `json:"decision"` // allow | deny
	DenyReason     string         `json:"deny_reason"`
	Downstream     string         `json:"downstream"`
	HTTPStatus     int            `json:"http_status"`
	ExitCode       int            `json:"exit_code"`
	ErrorClass     string         `json:"error_class"`
	RowCount       int            `json:"row_count"`
	Truncated      bool           `json:"truncated"`
	LatencyMS      int            `json:"latency_ms"`
	PrevHash       string         `json:"prev_hash"`
	EventHash      string         `json:"event_hash"`
}

// Options 配置审计写盘行为。
type Options struct {
	InstanceID       string
	Path             string
	FailClosed       bool
	WatermarkWarn    float64
	WatermarkReject  float64
	DiskUsageFn      func(dir string) (float64, error) // nil 时使用系统 statfs
}

// Writer 是并发安全的单实例审计链写入器。
type Writer struct {
	mu          sync.Mutex
	opts        Options
	f           *os.File
	seq         int64
	prevHash    string
	diskUsageFn func(string) (float64, error)
}

// Open 打开或创建审计文件；若文件已有记录则恢复最后一条的 seq/event_hash 续链。
func Open(opts Options) (*Writer, error) {
	if opts.InstanceID == "" || opts.Path == "" {
		return nil, errors.New("audit: instance_id 与 path 必填")
	}
	if opts.WatermarkWarn <= 0 {
		opts.WatermarkWarn = 0.80
	}
	if opts.WatermarkReject <= 0 {
		opts.WatermarkReject = 0.95
	}
	if err := os.MkdirAll(filepath.Dir(opts.Path), 0o750); err != nil {
		return nil, fmt.Errorf("audit: 创建目录失败: %w", err)
	}

	seq, prev, err := resumeChain(opts.Path, opts.InstanceID)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(opts.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, fmt.Errorf("audit: 打开文件失败: %w", err)
	}
	usageFn := opts.DiskUsageFn
	if usageFn == nil {
		usageFn = defaultDiskUsage
	}
	return &Writer{
		opts:        opts,
		f:           f,
		seq:         seq,
		prevHash:    prev,
		diskUsageFn: usageFn,
	}, nil
}

// CheckWritable 供 /readyz 及请求入口做水位预检（fail_closed 下超 reject 阈值拒新请求）。
func (w *Writer) CheckWritable() (warn bool, err error) {
	usage, uerr := w.diskUsageFn(filepath.Dir(w.opts.Path))
	if uerr != nil {
		if w.opts.FailClosed {
			return false, fmt.Errorf("audit: 无法检查磁盘水位: %w", uerr)
		}
		return false, nil
	}
	if usage >= w.opts.WatermarkReject {
		if w.opts.FailClosed {
			return true, ErrAuditStorageFull
		}
		return true, nil
	}
	return usage >= w.opts.WatermarkWarn, nil
}

// Write 串行写入一条审计事件并 fsync，返回填好 seq/hash 后的副本。
func (w *Writer) Write(ev Event) (Event, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.seq++
	ev.InstanceID = w.opts.InstanceID
	ev.Seq = w.seq
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().Format(time.RFC3339Nano)
	}
	ev.PrevHash = w.prevHash
	ev.EventHash = ""
	ev.EventHash = computeHash(ev)

	line, err := json.Marshal(ev)
	if err != nil {
		w.seq--
		return ev, err
	}
	line = append(line, '\n')
	if _, err := w.f.Write(line); err != nil {
		w.seq--
		return ev, err
	}
	if err := w.f.Sync(); err != nil {
		// ponytail: 同步 fsync 保证不丢审计；QPS > 2000 时再改为有界组提交
		w.seq--
		return ev, err
	}
	w.prevHash = ev.EventHash
	return ev, nil
}

// Head 返回当前实例的链头 (seq, event_hash)，供定期外发锚定（ADR-9）。
func (w *Writer) Head() (int64, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq, w.prevHash
}

// StartAnchorTicker 按 interval 定期将链头哈希交由 emit 外发（防整文件被静默替换回滚，ADR-9 / T4.1）。
// 返回 stop 函数用于优雅退出。
func (w *Writer) StartAnchorTicker(interval time.Duration, emit func(instanceID string, seq int64, headHash string, at time.Time)) func() {
	if interval <= 0 || emit == nil {
		return func() {}
	}
	stop := make(chan struct{})
	t := time.NewTicker(interval)
	go func() {
		defer t.Stop()
		for {
			select {
			case now := <-t.C:
				seq, h := w.Head()
				emit(w.opts.InstanceID, seq, h, now)
			case <-stop:
				return
			}
		}
	}()
	return func() { close(stop) }
}

// Close 关闭底层文件句柄。
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// ParamsDigest 计算规范化参数 JSON 的 SHA-256（原始关键词不落审计明文，DESIGN §6.1）。
func ParamsDigest(params any) string {
	b, _ := json.Marshal(params)
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func computeHash(ev Event) string {
	ev.EventHash = ""
	b, _ := json.Marshal(ev)
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// VerifyResult 汇报多实例校验统计。
type VerifyResult struct {
	TotalEvents int
	Instances   map[string]int64 // instance_id -> last seq
}

// Verify 离线校验一个或多个 JSONL 审计文件的链完整性（AC-09：检出删行、改字节、断链）。
// 每个 instance_id 维护各自独立的 (seq, prev_hash) 状态，支持多实例独立文件或合并归档。
func Verify(paths ...string) (*VerifyResult, error) {
	res := &VerifyResult{Instances: map[string]int64{}}
	lastHash := map[string]string{}

	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return nil, fmt.Errorf("打开 %s: %w", p, err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4<<20)
		lineNo := 0
		for sc.Scan() {
			lineNo++
			raw := sc.Bytes()
			if len(raw) == 0 {
				continue
			}
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				f.Close()
				return nil, fmt.Errorf("%s:%d JSON 解析失败: %w", p, lineNo, err)
			}
			if ev.InstanceID == "" {
				f.Close()
				return nil, fmt.Errorf("%s:%d 缺少 instance_id", p, lineNo)
			}
			wantSeq := res.Instances[ev.InstanceID] + 1
			if ev.Seq != wantSeq {
				f.Close()
				return nil, fmt.Errorf("%s:%d 实例 %s 序号不连续：期望 %d 实际 %d（疑似缺失或乱序）",
					p, lineNo, ev.InstanceID, wantSeq, ev.Seq)
			}
			wantPrev := lastHash[ev.InstanceID]
			if wantPrev == "" {
				wantPrev = GenesisHash
			}
			if ev.PrevHash != wantPrev {
				f.Close()
				return nil, fmt.Errorf("%s:%d 实例 %s prev_hash 断裂", p, lineNo, ev.InstanceID)
			}
			wantHash := computeHash(ev)
			if ev.EventHash != wantHash {
				f.Close()
				return nil, fmt.Errorf("%s:%d 实例 %s event_hash 校验失败（内容被篡改）", p, lineNo, ev.InstanceID)
			}
			res.Instances[ev.InstanceID] = ev.Seq
			lastHash[ev.InstanceID] = ev.EventHash
			res.TotalEvents++
		}
		if err := sc.Err(); err != nil {
			f.Close()
			return nil, fmt.Errorf("读取 %s: %w", p, err)
		}
		f.Close()
	}
	return res, nil
}

func resumeChain(path, instanceID string) (int64, string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, GenesisHash, nil
	}
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	var seq int64
	prev := GenesisHash
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var ev Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return 0, "", fmt.Errorf("audit: 恢复链失败: %w", err)
		}
		if ev.InstanceID == instanceID {
			seq = ev.Seq
			prev = ev.EventHash
		}
	}
	return seq, prev, sc.Err()
}

func defaultDiskUsage(dir string) (float64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	if st.Blocks == 0 {
		return 0, nil
	}
	used := float64(st.Blocks-st.Bavail) / float64(st.Blocks)
	return used, nil
}
