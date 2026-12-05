// Package source 是二期 ADR-13 的「字节搬运层」抽象：
// Source 只搬字节（Stat/List/Open），禁止解析、过滤、正则、截断、预算判定——
// 所有查询语义留在 textlog，保证 local 与 ssh 对同一份日志逐字节等价（AC-20）。
package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// 接入方式枚举。
const (
	AccessLocal = "local"
	AccessSSH   = "ssh"
)

// 哨兵错误：由各实现返回，textlog 统一映射到 contract 错误码（ADR-16 映射表）。
// 禁止接入层直接产出协议码。
var (
	ErrUnreachable     = errors.New("日志源暂时不可达")            // TCP 超时/拒绝/握手失败/隧道失败 → SOURCE_UNREACHABLE(6)
	ErrAuth            = errors.New("日志源认证失败")              // 公钥被拒/账号受限 → LOG_SOURCE_UNAVAILABLE(7)
	ErrHostKeyMismatch = errors.New("主机指纹不匹配")            // → LOG_SOURCE_UNAVAILABLE(7) + 安全审计
	ErrNotFound        = errors.New("日志文件不存在")              // → DEVICE_NOT_FOUND(7)
	ErrIsDir           = errors.New("目录接入不受支持")            // 二期 D-3：ssh 仅单文件 → LOG_SOURCE_UNAVAILABLE(7)
	ErrBusy            = errors.New("接入配额已满")                // 设备/跳板配额满载立即拒绝（ADR-10/19）→ CONCURRENCY_LIMITED(6)
	ErrBastionPending  = errors.New("bastion-api 待堡垒机协议（Q-5a）提供后启用") // fail-fast，不降级
)

// Ref 是一个可读日志文件的定位描述。铁律：Path 全部来自已校验的配置表，禁止任何拼接。
type Ref struct {
	Device string
	Access string // local | ssh
	Path   string // local: 绝对路径；ssh: root+path 合并后的远端绝对路径
}

// FileInfo 是 Stat 结果。
type FileInfo struct {
	Size    int64
	ModTime time.Time
	IsDir   bool
}

// Source 是单设备（或共享）的字节搬运接口。
type Source interface {
	Stat(ctx context.Context, ref Ref) (FileInfo, error)
	List(ctx context.Context, ref Ref) ([]Ref, error) // 仅目录 ref；返回目录内 *.log 文件 Ref
	Open(ctx context.Context, ref Ref, offset int64) (io.ReadCloser, error) // 从 offset 起流式读
	Close() error
}

// Entry 是 Registry 中「设备 → 接入实现」的绑定。
type Entry struct {
	Src Source
	Ref Ref // 模板 Ref（单文件设备即目标；目录设备为目录路径）
	// TrustFileMtime：远端/本地时钟是否可信（ADR-14 trust_remote_mtime）。
	// false 时游标代际校验不含 mtime 指纹（§6.2 R-3 缓解）。local 恒 true。
	TrustFileMtime bool
}

// Stat / List / Open / Files 是 Entry 便捷转发。
func (e *Entry) Stat(ctx context.Context, ref Ref) (FileInfo, error) { return e.Src.Stat(ctx, ref) }

func (e *Entry) Open(ctx context.Context, ref Ref, offset int64) (io.ReadCloser, error) {
	return e.Src.Open(ctx, ref, offset)
}

// Files 返回设备的文件列表：单文件返回自身；目录展开 *.log；ssh 目录不受支持（D-3）。
func (e *Entry) Files(ctx context.Context) ([]Ref, error) {
	fi, err := e.Src.Stat(ctx, e.Ref)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir {
		return []Ref{e.Ref}, nil
	}
	refs, err := e.Src.List(ctx, e.Ref)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, ErrNotFound
	}
	return refs, nil
}

// Registry 是设备 → Entry 的解析表（ADR-8：只查表，禁止拼接）。
type Registry struct {
	entries map[string]*Entry
}

// NewRegistry 构建注册表；设备名重复视为构建错误由调用方保证。
func NewRegistry(entries map[string]*Entry) (*Registry, error) {
	if len(entries) == 0 {
		return nil, errors.New("source: 设备注册表不能为空")
	}
	return &Registry{entries: entries}, nil
}

// ResolveEntry 返回设备绑定；未注册设备与非法设备名一律同构 NotFound（不泄露存在性）。
func (r *Registry) ResolveEntry(device string) (*Entry, error) {
	e, ok := r.entries[device]
	if !ok {
		return nil, ErrNotFound
	}
	return e, nil
}

// Devices 返回已注册设备名（健康检查/调试用）。
func (r *Registry) Devices() []string {
	out := make([]string, 0, len(r.entries))
	for d := range r.entries {
		out = append(out, d)
	}
	return out
}

// Close 关闭全部接入实现（热重载 draining 后调用：旧 Registry 的 ssh 池主动回收，P2-5）。
func (r *Registry) Close() {
	for _, e := range r.entries {
		_ = e.Src.Close()
	}
}

// ---- 最小可观测（P1-4 / 设计 §8）：进程内计数器 + 结构化日志 ----

// LogWriter 是接入层结构化事件日志的输出（默认 stderr；测试可替换捕获，AC-27）。
var LogWriter io.Writer = os.Stderr

// Metrics 是进程内轻量计数器/仪表（Prometheus 文本格式，S-9 最小集）。
type Metrics struct {
	mu      sync.Mutex
	counters map[string]uint64
	gauges  map[string]float64
}

// DefaultMetrics 是 executor 接入层共享指标。
var DefaultMetrics = &Metrics{counters: map[string]uint64{}, gauges: map[string]float64{}}

// Inc 计数器 +1（label 直接组合进键名，调用方保证基数有限）。
func (m *Metrics) Inc(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[name]++
}

// SetGauge 设置仪表最新值。
func (m *Metrics) SetGauge(name string, v float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gauges[name] = v
}

// Text 输出 Prometheus 文本格式（供 executor /metrics）。
func (m *Metrics) Text() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	for _, k := range sortedKeysU64(m.counters) {
		fmt.Fprintf(&b, "%s %d\n", k, m.counters[k])
	}
	for _, k := range sortedKeysF64(m.gauges) {
		fmt.Fprintf(&b, "%s %g\n", k, m.gauges[k])
	}
	return b.String()
}

func sortedKeysU64(m map[string]uint64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeysF64(m map[string]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// LogSourceEvent 输出一条接入层结构化事件（S-9/§8.2）。
// 铁律：endpoint/via 只出现 sha256 前 8 位哈希（endpoint_hash/via_hash），不落明文主机地址。
func LogSourceEvent(device, access, endpointHash, viaHash, reason, traceID string, elapsed time.Duration) {
	if LogWriter == nil {
		return
	}
	ev := map[string]any{
		"ts": time.Now().Format(time.RFC3339Nano), "level": "warn",
		"event": "source_error", "device": device, "access": access,
		"endpoint_hash": endpointHash, "reason": reason,
		"elapsed_ms": elapsed.Milliseconds(),
	}
	if viaHash != "" {
		ev["via_hash"] = viaHash
	}
	if traceID != "" {
		ev["trace_id"] = traceID
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	fmt.Fprintf(LogWriter, "%s\n", b)
}
