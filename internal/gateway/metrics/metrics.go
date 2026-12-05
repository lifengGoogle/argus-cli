// Package metrics 提供网关自研轻量指标（T3.9）：计数器 + 固定桶直方图 + Prometheus 文本输出。
// ponytail: 不引入 prometheus client；指标形态稳定后再考虑换库。
package metrics

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

var buckets = []float64{5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000}

// M 是进程内指标注册表。
type M struct {
	mu       sync.Mutex
	counters map[string]float64
	hists    map[string]*hist
}

type hist struct {
	counts []uint64
	sum    float64
	total  uint64
}

// New 构造注册表。
func New() *M {
	return &M{counters: map[string]float64{}, hists: map[string]*hist{}}
}

// Inc 计数器 +1（label 以 key 组合进名称，调用方保证基数有限）。
func (m *M) Inc(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[name]++
}

// Add 计数器 +n。
func (m *M) Add(name string, n float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[name] += n
}

// Observe 直方图观测（毫秒）。
func (m *M) Observe(name string, ms float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.hists[name]
	if !ok {
		h = &hist{counts: make([]uint64, len(buckets)+1)}
		m.hists[name] = h
	}
	h.sum += ms
	h.total++
	for i, b := range buckets {
		if ms <= b {
			h.counts[i]++
			return
		}
	}
	h.counts[len(buckets)]++
}

// GaugeSet 设置型指标（如熔断状态）：以计数器模拟最新值。
func (m *M) GaugeSet(name string, v float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[name] = v
}

// Text 输出 Prometheus 文本格式。
func (m *M) Text() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	names := make([]string, 0, len(m.counters))
	for k := range m.counters {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		fmt.Fprintf(&b, "%s %g\n", k, m.counters[k])
	}
	hn := make([]string, 0, len(m.hists))
	for k := range m.hists {
		hn = append(hn, k)
	}
	sort.Strings(hn)
	for _, k := range hn {
		h := m.hists[k]
		cum := uint64(0)
		for i, bk := range buckets {
			cum += h.counts[i]
			fmt.Fprintf(&b, "%s_bucket{le=\"%g\"} %d\n", k, bk, cum)
		}
		fmt.Fprintf(&b, "%s_bucket{le=\"+Inf\"} %d\n", k, h.total)
		fmt.Fprintf(&b, "%s_sum %g\n", k, h.sum)
		fmt.Fprintf(&b, "%s_count %d\n", k, h.total)
	}
	return b.String()
}
