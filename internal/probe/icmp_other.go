//go:build !windows

package probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"

	"linewise/internal/wire"
)

var payload = make([]byte, 56)

type packetConn interface {
	ReadFrom(b []byte) (int, net.Addr, error)
	WriteTo(b []byte, dst net.Addr) (int, error)
}

type slot struct {
	ip   netip.Addr
	sent time.Time
	rtt  *float64
}

// icmpSock 是一个 ICMP socket：IPv4 和 IPv6 各一个，共用 Pinger 的序号和在途表（回包按 序号 + 来源地址 认领）。
type icmpSock struct {
	conn packetConn
	raw  bool // raw socket 要自己认 ID；ping socket 由内核按端口分发
	id   int
	v6   bool
}

// Pinger 整个进程共用一个 IPv4 ICMP socket（ADR-0006：走系统的 ping 方式，不轮换 ICMP ID），第一次遇到 IPv6 目标时再开一个 IPv6 的：
// 优先用无特权的 ping socket（net.ipv4.ping_group_range，IPv6 同样受它控制；ID 由内核分配，和系统 ping 命令同一条路），不行再用 raw socket（ID 取进程号）。
type Pinger struct {
	v4      icmpSock
	clk     clock
	mu      sync.Mutex
	seq     uint16
	pending map[uint16]*slot

	mu6 sync.Mutex
	v6  *icmpSock // 打不开时不缓存失败，下一轮再试（本机开通 IPv6 后不用重启）
}

func NewPinger() (*Pinger, error) {
	s, err := listenICMP(false)
	if err != nil {
		return nil, err
	}
	return newPinger(s, realClock{}), nil
}

func listenICMP(v6 bool) (icmpSock, error) {
	id := os.Getpid() & 0xffff
	ping, raw, addr := "udp4", "ip4:icmp", "0.0.0.0"
	if v6 {
		ping, raw, addr = "udp6", "ip6:ipv6-icmp", "::"
	}
	c, err := icmp.ListenPacket(ping, addr)
	if err == nil {
		return icmpSock{conn: c, id: id, v6: v6}, nil
	}
	c, err2 := icmp.ListenPacket(raw, addr)
	if err2 != nil {
		return icmpSock{}, fmt.Errorf("打不开 %s ICMP socket（需要 net.ipv4.ping_group_range 包含当前用户，或 root / CAP_NET_RAW）: %w", ping, errors.Join(err, err2))
	}
	return icmpSock{conn: c, raw: true, id: id, v6: v6}, nil
}

func newPinger(s icmpSock, clk clock) *Pinger {
	p := &Pinger{v4: s, clk: clk, pending: map[uint16]*slot{}}
	go p.read(s)
	return p
}

// sock6 返回 IPv6 socket，还没开就现在开。
func (p *Pinger) sock6() (*icmpSock, error) {
	p.mu6.Lock()
	defer p.mu6.Unlock()
	if p.v6 == nil {
		s, err := listenICMP(true)
		if err != nil {
			return nil, err
		}
		p.v6 = &s
		go p.read(s)
	}
	return p.v6, nil
}

func addrOf(a net.Addr) netip.Addr {
	var ip net.IP
	switch v := a.(type) {
	case *net.UDPAddr:
		ip = v.IP
	case *net.IPAddr:
		ip = v.IP
	}
	r, _ := netip.AddrFromSlice(ip)
	return r.Unmap()
}

func (p *Pinger) read(s icmpSock) {
	clk := getClock(p.clk)
	proto, reply := 1, icmp.Type(ipv4.ICMPTypeEchoReply)
	if s.v6 {
		proto, reply = 58, ipv6.ICMPTypeEchoReply
	}
	buf := make([]byte, 1500)
	for {
		n, peer, err := s.conn.ReadFrom(buf)
		now := clk.Now()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		m, err := icmp.ParseMessage(proto, buf[:n])
		if err != nil || m.Type != reply {
			continue
		}
		e, ok := m.Body.(*icmp.Echo)
		if !ok || (s.raw && e.ID != s.id) {
			continue
		}
		ip := addrOf(peer)
		p.mu.Lock()
		if sl := p.pending[uint16(e.Seq)]; sl != nil && sl.ip == ip {
			if d := now.Sub(sl.sent); d >= 0 && d <= Timeout {
				*sl.rtt = float64(d.Microseconds()) / 1000
			}
			delete(p.pending, uint16(e.Seq))
		}
		p.mu.Unlock()
	}
}

type sentSlot struct {
	seq uint16
	s   *slot
}

// send 发一个包；发不出去时按 sendErrRTT 把这个包记成丢失或未发。
func (p *Pinger) send(so *icmpSock, ip netip.Addr, rtt *float64) sentSlot {
	clk := getClock(p.clk)
	p.mu.Lock()
	p.seq++
	seq := p.seq
	var typ icmp.Type = ipv4.ICMPTypeEcho
	if so.v6 {
		typ = ipv6.ICMPTypeEchoRequest // 校验和由内核算（ping socket 和 IPv6 raw socket 都是）
	}
	b, _ := (&icmp.Message{Type: typ, Body: &icmp.Echo{ID: so.id, Seq: int(seq), Data: payload}}).Marshal(nil)
	var dst net.Addr = &net.UDPAddr{IP: ip.AsSlice()}
	if so.raw {
		dst = &net.IPAddr{IP: ip.AsSlice()}
	}
	s := &slot{ip: ip, rtt: rtt, sent: clk.Now()}
	p.pending[seq] = s
	p.mu.Unlock()
	if _, err := so.conn.WriteTo(b, dst); err != nil {
		p.mu.Lock()
		if p.pending[seq] == s {
			delete(p.pending, seq)
		}
		*rtt = sendErrRTT(ip, err)
		p.mu.Unlock()
	}
	return sentSlot{seq: seq, s: s}
}

// Round 从 start 开始按节奏 c 的时间表给每个 host 发 c.Count 个包（见 schedule）。
// 返回每个 host 按发送顺序的延迟（毫秒，>=0 = 收到，RTTLost = 丢失，RTTUnsent = 未发）；
// 解析不了的 host 不出现在结果里（这一轮算没有数据，不算丢包）。
func (p *Pinger) Round(ctx context.Context, hosts []string, start time.Time, c wire.Cadence) map[string][]float64 {
	if c.Validate() != nil {
		return nil
	}
	ts := resolveAll(ctx, hosts, c.Count)
	if len(ts) == 0 {
		return nil
	}
	clk := getClock(p.clk)
	var seqs []sentSlot
	defer func() { // 只清理本轮发出的序号，不干扰并发在途的另一轮
		p.mu.Lock()
		for _, tr := range seqs {
			if p.pending[tr.seq] == tr.s {
				delete(p.pending, tr.seq)
			}
		}
		p.mu.Unlock()
	}()
	var s6 *icmpSock
	var err6 error
	if slices.ContainsFunc(ts, func(t *target) bool { return t.ip.Is6() }) {
		s6, err6 = p.sock6()
	}
	ok, sentAny, lastSent := schedule(ctx, clk, ts, start, c, func(t *target, k int) {
		so := &p.v4
		if t.ip.Is6() {
			if so = s6; so == nil {
				t.rtt[k] = sendErrRTT(t.ip, err6)
				return
			}
		}
		seqs = append(seqs, p.send(so, t.ip, &t.rtt[k]))
	})
	if !ok {
		return nil
	}
	if sentAny && !clk.SleepUntil(ctx, lastSent.Add(Timeout)) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return results(ts)
}
