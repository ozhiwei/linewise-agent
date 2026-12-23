//go:build !windows

package probe

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"

	"linewise/internal/wire"
)

type sentEcho struct {
	seq  uint16
	ip   netip.Addr
	sent time.Time
}

type fakeReply struct {
	seq uint16
	ip  netip.Addr
}

type fakeICMPConn struct {
	clk    *fakeClock
	id     int
	sentCh chan sentEcho
	inCh   chan fakeReply
	idleCh chan struct{}
	done   chan struct{}
}

func newFakeICMPConn(clk *fakeClock, id int) *fakeICMPConn {
	return &fakeICMPConn{
		clk:    clk,
		id:     id,
		sentCh: make(chan sentEcho, 64),
		inCh:   make(chan fakeReply, 64),
		idleCh: make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
}

func (c *fakeICMPConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case c.idleCh <- struct{}{}:
	default:
	}
	select {
	case <-c.done:
		return 0, nil, net.ErrClosed
	case r := <-c.inCh:
		m := &icmp.Message{
			Type: ipv4.ICMPTypeEchoReply,
			Body: &icmp.Echo{ID: c.id, Seq: int(r.seq), Data: payload},
		}
		raw, err := m.Marshal(nil)
		if err != nil {
			return 0, nil, err
		}
		n := copy(b, raw)
		return n, &net.UDPAddr{IP: r.ip.AsSlice()}, nil
	}
}

func (c *fakeICMPConn) WriteTo(b []byte, dst net.Addr) (int, error) {
	m, err := icmp.ParseMessage(1, b)
	if err != nil {
		return 0, err
	}
	e := m.Body.(*icmp.Echo)
	c.sentCh <- sentEcho{seq: uint16(e.Seq), ip: addrOf(dst), sent: c.clk.Now()}
	return len(b), nil
}

func (c *fakeICMPConn) Close() { close(c.done) }

func (c *fakeICMPConn) waitReaderIdle(t *testing.T) {
	t.Helper()
	select {
	case <-c.idleCh:
	case <-time.After(5 * time.Second):
		t.Fatal("等待 read 协程就绪超时")
	}
}

func (c *fakeICMPConn) nextSent(t *testing.T) sentEcho {
	t.Helper()
	select {
	case s := <-c.sentCh:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("等待发包超时")
		return sentEcho{}
	}
}

// deliver 在当前虚拟时刻向 Pinger 注入回包，并等到 Pinger.read 处理完毕后再返回。
func (c *fakeICMPConn) deliver(t *testing.T, seq uint16, ip netip.Addr) {
	t.Helper()
	c.inCh <- fakeReply{seq: seq, ip: ip}
	c.waitReaderIdle(t)
}

func newTestPinger(t *testing.T, clk *fakeClock) (*Pinger, *fakeICMPConn) {
	t.Helper()
	conn := newFakeICMPConn(clk, 42)
	p := newPinger(icmpSock{conn: conn, id: 42}, clk)
	conn.waitReaderIdle(t)
	t.Cleanup(conn.Close)
	return p, conn
}

// 场景 1 & 2：晚于包间隔但在 2 秒内回包记录实际延迟；超过 2 秒（或无回包）记为丢失（-1）。
func TestICMPLateReplyAndTimeout(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	clk := newFakeClock(t0)
	p, conn := newTestPinger(t, clk)

	// 轮长 4 秒、包间隔 1 秒、每轮 3 包（发包时刻 0s、1s、2s）
	cad := wire.Cadence{Step: 4, Interval: 1, Count: 3}
	resCh := make(chan map[string][]float64, 1)
	go func() {
		resCh <- p.Round(context.Background(), []string{"192.0.2.10"}, t0, cad)
	}()

	// 包 0 在 t=0 发出，1.5s 后回（晚于 1s 包间隔，但在 2s 超时内）→ 记 1500ms
	s0 := conn.nextSent(t)
	clk.WaitForWaiters(t, 1)

	// 推进到 t=1s，包 1 发出；包 1 在 t=3.001s 才回（超过 2s）→ 记丢失 -1
	clk.AdvanceTo(t0.Add(1 * time.Second))
	s1 := conn.nextSent(t)
	clk.WaitForWaiters(t, 1)

	// 推进到 t=1.5s，交付包 0 的晚到回包
	clk.AdvanceTo(t0.Add(1500 * time.Millisecond))
	conn.deliver(t, s0.seq, s0.ip)

	// 推进到 t=2s，包 2 发出（不回包 → 超时丢失 -1）
	clk.AdvanceTo(t0.Add(2 * time.Second))
	_ = conn.nextSent(t)
	clk.WaitForWaiters(t, 1) // Round 进入尾包 2s 等待（到 t=4s）

	// 推进到 t=3.001s，交付包 1 超过 2s 的回包（2001ms > 2000ms）
	clk.AdvanceTo(t0.Add(3001 * time.Millisecond))
	conn.deliver(t, s1.seq, s1.ip)

	// 推进到 t=4s，Round 完成尾包等待
	clk.AdvanceTo(t0.Add(4 * time.Second))
	res := <-resCh
	got := res["192.0.2.10"]
	want := []float64{1500, wire.RTTLost, wire.RTTLost}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// 场景 3：到达 start + step 时还没发出的包立刻停发并标为未发（-2），已发出的包继续等满 2 秒。
func TestICMPDeadlineCutoffUnsentAndWaitSent(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	clk := newFakeClock(t0)
	p, conn := newTestPinger(t, clk)

	// 轮长 4 秒、包间隔 1 秒、每轮 4 包（计划时刻 0s、1s、2s、3s，截止 4s）
	cad := wire.Cadence{Step: 4, Interval: 1, Count: 4}
	resCh := make(chan map[string][]float64, 1)
	go func() {
		resCh <- p.Round(context.Background(), []string{"192.0.2.10"}, t0, cad)
	}()

	// 包 0 在 t=0 发出，50ms 回
	s0 := conn.nextSent(t)
	clk.WaitForWaiters(t, 1)
	clk.AdvanceTo(t0.Add(50 * time.Millisecond))
	conn.deliver(t, s0.seq, s0.ip)

	// 包 1 在 t=1s 发出
	clk.AdvanceTo(t0.Add(1 * time.Second))
	s1 := conn.nextSent(t)
	clk.WaitForWaiters(t, 1)

	// 模拟系统卡顿/休眠：时钟在包 2 原计划 t=2s 前直接跳到 t=2.5s → 包 2 立刻在 t=2.5s 发出
	clk.AdvanceTo(t0.Add(2500 * time.Millisecond))
	s2 := conn.nextSent(t)
	clk.WaitForWaiters(t, 1) // 等待包 3（计划 t=3s）

	// 再次卡顿：直接跳到 t=4.0s（到达 deadline = start + step）→ 包 3 不得发出，标为未发 -2
	clk.AdvanceTo(t0.Add(4 * time.Second))
	clk.WaitForWaiters(t, 1) // 此时 Round 正在等已发出的包 2 满 2 秒（到 2.5s + 2s = 4.5s）

	// 确认没有发出包 3
	select {
	case extra := <-conn.sentCh:
		t.Fatalf("截止时刻后不应再发包，但发了 %+v", extra)
	default:
	}

	// 包 1 在 t=1s 发出，此时已过 3s（>2s），不回 → 丢失 -1
	_ = s1

	// 在 t=4.2s（越过 start+step，但仍在包 2 发出后 1.7s <= 2s）收到包 2 回包 → 应记 1700ms！
	clk.AdvanceTo(t0.Add(4200 * time.Millisecond))
	conn.deliver(t, s2.seq, s2.ip)

	// 推进到 t=4.5s（lastSent + 2s），Round 结束
	clk.AdvanceTo(t0.Add(4500 * time.Millisecond))
	res := <-resCh
	got := res["192.0.2.10"]
	want := []float64{50, wire.RTTLost, 1700, wire.RTTUnsent}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// 场景 4：两轮重叠向同一目标发包，回包互不串台，且第 1 轮结束清理超时条目不影响第 2 轮在途包。
func TestICMPOverlappingRoundsIsolated(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	clk := newFakeClock(t0)
	p, conn := newTestPinger(t, clk)

	// 每轮 2 秒、包间隔 1 秒、每轮 2 包：
	// 第 1 轮：start=0s，发包 0s、1s，尾包等到 3s
	// 第 2 轮：start=2s，发包 2s、3s，尾包等到 5s
	// 在 [2s, 3s] 期间两轮同时有包在途！
	cad := wire.Cadence{Step: 2, Interval: 1, Count: 2}
	r1Ch := make(chan map[string][]float64, 1)
	r2Ch := make(chan map[string][]float64, 1)

	go func() { r1Ch <- p.Round(context.Background(), []string{"192.0.2.10"}, t0, cad) }()

	// t=0s: R1 pkt 0（故意不回，用于验证 R1 defer 清理只清自己）
	_ = conn.nextSent(t)
	clk.WaitForWaiters(t, 1)

	// t=1s: R1 pkt 1 发出
	clk.AdvanceTo(t0.Add(1 * time.Second))
	r1p1 := conn.nextSent(t)
	clk.WaitForWaiters(t, 1) // R1 等待到 t=3s

	// t=2s: R2 准时启动，R2 pkt 0 发出（此时 R1 pkt 1 仍在途！）
	clk.AdvanceTo(t0.Add(2 * time.Second))
	go func() { r2Ch <- p.Round(context.Background(), []string{"192.0.2.10"}, t0.Add(2*time.Second), cad) }()
	r2p0 := conn.nextSent(t)
	clk.WaitForWaiters(t, 2) // R1 等 t=3s，R2 等 t=3s

	// 乱序回包：t=2.05s 先回 R2 pkt 0（50ms），再在 t=2.6s 回 R1 pkt 1（1600ms）
	clk.AdvanceTo(t0.Add(2050 * time.Millisecond))
	conn.deliver(t, r2p0.seq, r2p0.ip)

	clk.AdvanceTo(t0.Add(2600 * time.Millisecond))
	conn.deliver(t, r1p1.seq, r1p1.ip)

	// t=3s: R1 结束并清理自己的 pending；同时 R2 pkt 1 发出！
	clk.AdvanceTo(t0.Add(3 * time.Second))
	r1 := <-r1Ch
	r2p1 := conn.nextSent(t)
	clk.WaitForWaiters(t, 1) // R2 等待到 t=5s

	// t=3.2s: R2 pkt 1 回包（200ms），确认未被 R1 清理误删
	clk.AdvanceTo(t0.Add(3200 * time.Millisecond))
	conn.deliver(t, r2p1.seq, r2p1.ip)

	// t=5s: R2 结束
	clk.AdvanceTo(t0.Add(5 * time.Second))
	r2 := <-r2Ch

	got1, want1 := r1["192.0.2.10"], []float64{wire.RTTLost, 1600}
	if len(got1) != 2 || got1[0] != want1[0] || got1[1] != want1[1] {
		t.Fatalf("round 1 = %v, want %v", got1, want1)
	}
	got2, want2 := r2["192.0.2.10"], []float64{50, 200}
	if len(got2) != 2 || got2[0] != want2[0] || got2[1] != want2[1] {
		t.Fatalf("round 2 = %v, want %v", got2, want2)
	}
}
