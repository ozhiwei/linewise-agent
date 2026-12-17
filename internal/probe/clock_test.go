package probe

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeWaiter struct {
	until time.Time
	ch    chan struct{}
}

// fakeClock 是测试用的可控时钟：AdvanceTo 推进虚拟时间并唤醒到期的 SleepUntil。
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeWaiter
	onWait  chan struct{}
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start, onWait: make(chan struct{}, 1)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) SleepUntil(ctx context.Context, t time.Time) bool {
	c.mu.Lock()
	if !c.now.Before(t) {
		c.mu.Unlock()
		return ctx.Err() == nil
	}
	w := &fakeWaiter{until: t, ch: make(chan struct{})}
	c.waiters = append(c.waiters, w)
	c.mu.Unlock()

	select {
	case c.onWait <- struct{}{}:
	default:
	}

	select {
	case <-w.ch:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (c *fakeClock) AdvanceTo(t time.Time) {
	c.mu.Lock()
	if t.After(c.now) {
		c.now = t
	}
	var rest []*fakeWaiter
	for _, w := range c.waiters {
		if !c.now.Before(w.until) {
			close(w.ch)
		} else {
			rest = append(rest, w)
		}
	}
	c.waiters = rest
	c.mu.Unlock()
}

func (c *fakeClock) WaitForWaiters(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		c.mu.Lock()
		got := len(c.waiters)
		c.mu.Unlock()
		if got >= n {
			return
		}
		select {
		case <-c.onWait:
		case <-deadline:
			t.Fatalf("等待 %d 个定时等待者超时（当前 %d）", n, got)
		}
	}
}
