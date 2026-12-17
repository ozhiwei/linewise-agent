package probe

import (
	"context"
	"sync"
	"testing"
	"time"

	"linewise/internal/wire"
)

// TCP 探测同样遵循截止时刻未发（-2）、已发包继续等满 2 秒、晚于包间隔回包记实际延迟以及两轮重叠隔离。
func TestTCPCadenceCutoffAndOverlap(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	clk := newFakeClock(t0)

	var mu sync.Mutex
	call := 0
	started := make(chan int, 16)
	release := make([]chan float64, 8)
	for i := range release {
		release[i] = make(chan float64, 1)
	}

	p := TCP{
		Port: "80",
		clk:  clk,
		dial: func(ctx context.Context, addr string) float64 {
			mu.Lock()
			idx := call
			call++
			mu.Unlock()
			started <- idx
			return <-release[idx]
		},
	}

	// 第 1 轮：start=0s，轮长 3s、包间隔 1s、每轮 3 包（计划 0s、1s、2s）
	cad := wire.Cadence{Step: 3, Interval: 1, Count: 3}
	r1Ch := make(chan map[string][]float64, 1)
	go func() { r1Ch <- p.Round(context.Background(), []string{"192.0.2.10"}, t0, cad) }()

	// pkt 0 在 t=0 发出，返回 1500ms（晚于 1s 间隔但在 2s 内）
	if idx := <-started; idx != 0 {
		t.Fatalf("idx=%d", idx)
	}
	clk.WaitForWaiters(t, 1)

	// pkt 1 在 t=1s 发出
	clk.AdvanceTo(t0.Add(1 * time.Second))
	if idx := <-started; idx != 1 {
		t.Fatalf("idx=%d", idx)
	}
	clk.WaitForWaiters(t, 1)

	// 时钟卡顿直接跳到 t=3s（deadline）：pkt 2 不发（-2），同时第 2 轮准时启动！
	clk.AdvanceTo(t0.Add(3 * time.Second))
	r2Ch := make(chan map[string][]float64, 1)
	go func() {
		r2Ch <- p.Round(context.Background(), []string{"192.0.2.10"}, t0.Add(3*time.Second), wire.Cadence{Step: 3, Interval: 1, Count: 2})
	}()

	// 第 2 轮 pkt 0 在 t=3s 发出（idx=2），此时第 1 轮的 pkt 0 和 pkt 1 仍在等待
	if idx := <-started; idx != 2 {
		t.Fatalf("idx=%d", idx)
	}
	clk.WaitForWaiters(t, 1) // 第 2 轮等 t=4s

	// 分别放行：R2 pkt 0 先回 30ms，R1 pkt 0 晚到 1500ms，R1 pkt 1 超时 -1
	release[2] <- 30
	release[0] <- 1500
	release[1] <- wire.RTTLost

	r1 := <-r1Ch
	got1 := r1["192.0.2.10"]
	if len(got1) != 3 || got1[0] != 1500 || got1[1] != wire.RTTLost || got1[2] != wire.RTTUnsent {
		t.Fatalf("TCP round 1 = %v, want [1500 -1 -2]", got1)
	}

	// 推进到 t=4s，第 2 轮 pkt 1 发出（idx=3）并回 45ms
	clk.AdvanceTo(t0.Add(4 * time.Second))
	if idx := <-started; idx != 3 {
		t.Fatalf("idx=%d", idx)
	}
	release[3] <- 45

	r2 := <-r2Ch
	got2 := r2["192.0.2.10"]
	if len(got2) != 2 || got2[0] != 30 || got2[1] != 45 {
		t.Fatalf("TCP round 2 = %v, want [30 45]", got2)
	}
}
