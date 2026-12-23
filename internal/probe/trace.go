package probe

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"linewise/internal/wire"
)

// 线路追踪（任务 04）：每跳发 2 个包，两个都没回就记这一跳未知。
// 第一遍 TTL 从 1 往上每隔 gap 发一个，收到目标的回应后不再发更远的跳；第二遍只补发到目标那一跳（没到达目标时补到最后有回应的那跳）。
// 发包走系统的 ping 方式（ADR-0006），和丢包探测各用各的 socket / 句柄，每次追踪按目标的协议新开一个；IPv6 用 hop limit 代替 TTL。
const MaxTTL = 30

const defaultGap = 50 * time.Millisecond // 第一遍相邻两跳的发包间隔

// hopConn 是一次追踪用的发包通道（各平台实现：trace_linux.go、trace_windows.go）。
type hopConn interface {
	send(ip netip.Addr, ttl, seq int) error
	recv(deadline time.Time) (hopReply, bool) // 等一个回应，到 deadline 还没有返回 false
	close()
}

// hopReply：第 seq 个包的回应来自 from（TTL 超时的路由器或目标本身），at = 收到的时刻。
type hopReply struct {
	seq  int
	from netip.Addr
	at   time.Time
}

type Tracer struct {
	open func(v6 bool) (hopConn, error) // v6 = 给 IPv6 目标用
	gap  time.Duration                  // 第一遍相邻两跳的发包间隔
	wait time.Duration                  // 发完后最多等多久回应
}

// newTracer 启动时只试开 IPv4 的：本机没有 IPv6 时照样能追踪 IPv4 目标，IPv6 目标追踪时再报错。
func newTracer(open func(v6 bool) (hopConn, error)) (*Tracer, error) {
	c, err := open(false)
	if err != nil {
		return nil, err
	}
	c.close()
	return &Tracer{open: open, gap: defaultGap, wait: Timeout}, nil
}

type sent struct {
	ttl int
	at  time.Time
}

type hopAcc struct {
	ip  netip.Addr
	sum time.Duration
	n   int
}

// Trace 追踪一次去程。返回的 Route 只填 T、IP、Hops（AS 由调用方查）；一跳都没回应时返回错误。
func (t *Tracer) Trace(ctx context.Context, host string) (wire.Route, error) {
	ip, err := resolve(ctx, host)
	if err != nil {
		return wire.Route{}, err
	}
	c, err := t.open(ip.Is6())
	if err != nil {
		return wire.Route{}, err
	}
	defer c.close()
	start := time.Now()
	seqs := map[int]sent{}
	hops := make([]hopAcc, MaxTTL+1)
	reached := 0 // 目标回应的最小 TTL
	take := func(r hopReply) {
		s, ok := seqs[r.seq]
		if !ok {
			return
		}
		h := &hops[s.ttl]
		if !h.ip.IsValid() {
			h.ip = r.from
		}
		if h.ip == r.from {
			h.sum += r.at.Sub(s.at)
			h.n++
		}
		if r.from == ip && (reached == 0 || s.ttl < reached) {
			reached = s.ttl
		}
		delete(seqs, r.seq)
	}
	drain := func(until time.Time) error {
		for ctx.Err() == nil {
			r, ok := c.recv(until)
			if !ok {
				break
			}
			take(r)
		}
		return ctx.Err()
	}
	seq := 0
	pass := func(last int, gap time.Duration) error {
		for ttl := 1; ttl <= last; ttl++ {
			if reached > 0 && ttl > reached {
				break
			}
			seq++
			seqs[seq] = sent{ttl, time.Now()}
			if err := c.send(ip, ttl, seq); err != nil {
				return fmt.Errorf("发包失败: %w", err)
			}
			if err := drain(time.Now().Add(gap)); err != nil {
				return err
			}
		}
		// 发完后等回应：都回来了就不再等
		deadline := time.Now().Add(t.wait)
		for len(seqs) > 0 && ctx.Err() == nil {
			r, ok := c.recv(deadline)
			if !ok {
				break
			}
			take(r)
		}
		clear(seqs)
		return ctx.Err()
	}
	if err := pass(MaxTTL, t.gap); err != nil {
		return wire.Route{}, err
	}
	last := reached
	if last == 0 {
		for ttl := MaxTTL; ttl > 0 && last == 0; ttl-- {
			if hops[ttl].ip.IsValid() {
				last = ttl
			}
		}
	}
	if last == 0 {
		return wire.Route{}, errors.New(host + ": 一跳都没有回应")
	}
	if err := pass(last, t.gap); err != nil {
		return wire.Route{}, err
	}
	r := wire.Route{T: start.Unix(), IP: ip.String()}
	for ttl := 1; ttl <= last; ttl++ {
		h := wire.Hop{RTT: -1}
		if a := hops[ttl]; a.ip.IsValid() {
			h.IP = a.ip.String()
			h.RTT = float64((a.sum / time.Duration(a.n)).Microseconds()) / 1000
		}
		r.Hops = append(r.Hops, h)
	}
	return r, nil
}
