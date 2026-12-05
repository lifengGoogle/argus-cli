package guardrail

import (
	"testing"
	"time"
)

// TestBreaker_AllEightTransitions T3.5 DoD：熔断状态机 8 条转移全覆盖。
func TestBreaker_AllEightTransitions(t *testing.T) {
	b := NewBreaker(3, 50*time.Millisecond, 2)

	// 1. Closed 放行
	if !b.Allow() {
		t.Fatal("closed 应放行")
	}
	// 2. Closed 成功重置计数
	b.ReportFailure()
	b.ReportFailure()
	b.ReportSuccess()
	b.ReportFailure()
	b.ReportFailure()
	if b.State() != StateClosed {
		t.Fatal("成功后连续计数应重置")
	}
	// 3. Closed → Open（连续失败达阈值）
	b.ReportFailure() // 第 3 次
	if b.State() != StateOpen {
		t.Fatal("连续 3 次失败应转 Open")
	}
	// 4. Open 期间拒绝
	if b.Allow() {
		t.Fatal("open 应拒绝")
	}
	// 5. Open → HalfOpen（冷却到期，Allow 触发）
	time.Sleep(60 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("冷却后应进入 HalfOpen 并放行探测")
	}
	if b.State() != StateHalfOpen {
		t.Fatal("应处于 HalfOpen")
	}
	// 6. HalfOpen 有界探测：第 2 个名额放行，第 3 个拒绝
	if !b.Allow() {
		t.Fatal("探测名额 2 应放行第 2 个")
	}
	if b.Allow() {
		t.Fatal("探测名额已满应拒绝")
	}
	// 7. HalfOpen 任一失败 → 回 Open
	b.ReportFailure()
	if b.State() != StateOpen {
		t.Fatal("HalfOpen 探测失败应回 Open")
	}
	// 8. HalfOpen 全部成功 → Closed
	time.Sleep(60 * time.Millisecond)
	if !b.Allow() || !b.Allow() {
		t.Fatal("应放行 2 个探测")
	}
	if b.Allow() {
		t.Fatal("第 3 个探测应拒绝")
	}
	b.ReportSuccess()
	b.ReportSuccess()
	if b.State() != StateClosed {
		t.Fatal("探测全部成功应恢复 Closed")
	}
	if !b.Allow() {
		t.Fatal("Closed 应恢复常规放行")
	}
}

// TestBucket_RateLimited 令牌桶超速拒绝并给出退避建议。
func TestBucket_RateLimited(t *testing.T) {
	b := NewBucket(2, 2) // qps=2 burst=2
	if ok1, _ := b.Allow(); !ok1 {
		t.Fatal("burst 内第 1 次应放行")
	}
	if ok2, _ := b.Allow(); !ok2 {
		t.Fatal("burst 内第 2 次应放行")
	}
	ok, retry := b.Allow()
	if ok {
		t.Fatal("超速应拒绝")
	}
	if retry <= 0 || retry > time.Second {
		t.Errorf("退避建议应在 (0,1s] 内，实际 %v", retry)
	}
	time.Sleep(550 * time.Millisecond) // 补 ~1 个令牌
	if ok3, _ := b.Allow(); !ok3 {
		t.Fatal("按速率回复后应放行")
	}
}

func TestSemaphore(t *testing.T) {
	s := NewSemaphore(2)
	if !s.TryAcquire() || !s.TryAcquire() {
		t.Fatal("容量内应获取成功")
	}
	if s.TryAcquire() {
		t.Fatal("满载应失败")
	}
	if s.InFlight() != 2 {
		t.Errorf("InFlight=%d", s.InFlight())
	}
	s.Release()
	s.Release()
	if s.InFlight() != 0 {
		t.Error("释放后应为 0")
	}
}
