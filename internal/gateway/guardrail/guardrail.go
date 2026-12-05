// Package guardrail 实现网关侧稳定性防护（T3.5 / FR-5.2 / FR-5.5）：
// 按 Agent 令牌桶限流、并发信号量、按下游三态熔断。
// ADR-10：executor 504/503/429 不计入熔断，仅 500/连接失败计数。
package guardrail

import (
	"sync"
	"time"
)

// Bucket 是按 Agent 身份的令牌桶。
type Bucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
	rate   float64 // tokens/sec
	burst  float64
}

// NewBucket 构造令牌桶。
func NewBucket(qps, burst int) *Bucket {
	return &Bucket{tokens: float64(burst), last: time.Now(), rate: float64(qps), burst: float64(burst)}
}

// Allow 尝试取 1 个令牌；不足时返回建议等待时长。
func (b *Bucket) Allow() (ok bool, retryAfter time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.tokens += now.Sub(b.last).Seconds() * b.rate
	if b.tokens > b.burst {
		b.tokens = b.burst
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	need := (1 - b.tokens) / b.rate
	return false, time.Duration(need * float64(time.Second))
}

// Semaphore 是有界并发槽位（TryAcquire 满载立即失败，不排队，ADR-10）。
type Semaphore struct {
	ch chan struct{}
}

// NewSemaphore 构造信号量。
func NewSemaphore(capacity int) *Semaphore {
	return &Semaphore{ch: make(chan struct{}, capacity)}
}

// TryAcquire 尝试占用槽位。
func (s *Semaphore) TryAcquire() bool {
	select {
	case s.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

// Release 归还槽位。
func (s *Semaphore) Release() { <-s.ch }

// InFlight 当前占用数（metrics 用）。
func (s *Semaphore) InFlight() int { return len(s.ch) }

// BreakerState 是三态熔断状态。
type BreakerState int

const (
	StateClosed BreakerState = iota
	StateOpen
	StateHalfOpen
)

func (s BreakerState) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateOpen:
		return "open"
	default:
		return "half_open"
	}
}

// Breaker 是按下游系统的三态熔断器。
// Closed：连续失败 >= failThreshold → Open；
// Open：冷却 cooldown 后 → HalfOpen；
// HalfOpen：最多 maxProbes 并发探测，全部成功 → Closed，任一失败 → Open。
type Breaker struct {
	mu           sync.Mutex
	state        BreakerState
	consecFails  int
	openedAt     time.Time
	halfInFlight int
	halfOK       int

	failThreshold int
	cooldown      time.Duration
	maxProbes     int
}

// NewBreaker 构造熔断器。
func NewBreaker(failThreshold int, cooldown time.Duration, maxProbes int) *Breaker {
	return &Breaker{
		state:         StateClosed,
		failThreshold: failThreshold,
		cooldown:      cooldown,
		maxProbes:     maxProbes,
	}
}

// Allow 报告当前是否放行；HalfOpen 下占用一个探测名额（须配对 Report）。
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case StateClosed:
		return true
	case StateOpen:
		if time.Since(b.openedAt) >= b.cooldown {
			b.state = StateHalfOpen
			b.halfInFlight = 0
			b.halfOK = 0
		} else {
			return false
		}
		fallthrough
	case StateHalfOpen:
		if b.halfInFlight >= b.maxProbes {
			return false
		}
		b.halfInFlight++
		return true
	}
	return false
}

// ReportSuccess 汇报一次成功（含 Closed 状态的常规成功，重置连续失败计数）。
func (b *Breaker) ReportSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.consecFails = 0
	if b.state == StateHalfOpen {
		b.halfInFlight--
		b.halfOK++
		if b.halfOK >= b.maxProbes {
			b.state = StateClosed
			b.consecFails = 0
		}
	}
}

// ReportFailure 汇报一次下游失败（仅 500/连接失败调用，ADR-10）。
func (b *Breaker) ReportFailure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case StateClosed:
		b.consecFails++
		if b.consecFails >= b.failThreshold {
			b.state = StateOpen
			b.openedAt = time.Now()
		}
	case StateHalfOpen:
		if b.halfInFlight > 0 {
			b.halfInFlight--
		}
		b.state = StateOpen
		b.openedAt = time.Now()
	}
}

// ReportNeutral 汇报中性结果（ADR-10：4xx/503/504 不计入熔断，但需归还 HalfOpen 探测名额）。
func (b *Breaker) ReportNeutral() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == StateHalfOpen && b.halfInFlight > 0 {
		b.halfInFlight--
	}
}

// State 返回当前状态（metrics 用）。
func (b *Breaker) State() BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == StateOpen && time.Since(b.openedAt) >= b.cooldown {
		return StateHalfOpen // 展示层视图；实际转换在 Allow 时发生
	}
	return b.state
}
