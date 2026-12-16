//go:build !windows

package probe

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

var payload = make([]byte, 56)

type slot struct {
	ip   netip.Addr
	sent time.Time
	rtt  *float64
}

// Pinger 整个进程共用一个 ICMP socket（ADR-0006：走系统的 ping 方式，不轮换 ICMP ID）：
// 优先用无特权的 ping socket（net.ipv4.ping_group_range，ID 由内核分配，和系统 ping 命令同一条路），不行再用 raw socket（ID 取进程号）。
type Pinger struct {
	conn    *icmp.PacketConn
	raw     bool
	id      int
	mu      sync.Mutex
	seq     uint16
	pending map[uint16]*slot
}

func NewPinger() (*Pinger, error) {
	p := &Pinger{id: os.Getpid() & 0xffff, pending: map[uint16]*slot{}}
	c, err := icmp.ListenPacket("udp4", "0.0.0.0")
	if err != nil {
		c, err = icmp.ListenPacket("ip4:icmp", "0.0.0.0")
		if err != nil {
			return nil, fmt.Errorf("打不开 ICMP socket（需要 net.ipv4.ping_group_range 包含当前用户，或 root / CAP_NET_RAW）: %w", err)
		}
		p.raw = true
	}
	p.conn = c
	go p.read()
	return p, nil
}

func addrOf(a net.Addr) netip.Addr {
	var ip net.IP
	switch v := a.(type) {
	case *net.UDPAddr:
		ip = v.IP
	case *net.IPAddr:
		ip = v.IP
	}
	r, _ := netip.AddrFromSlice(ip.To4())
	return r
}

func (p *Pinger) read() {
	buf := make([]byte, 1500)
	for {
		n, peer, err := p.conn.ReadFrom(buf)
		now := time.Now()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		m, err := icmp.ParseMessage(1, buf[:n])
		if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		e, ok := m.Body.(*icmp.Echo)
		if !ok || (p.raw && e.ID != p.id) { // ping socket 由内核按端口分发，raw socket 要自己认 ID
			continue
		}
		ip := addrOf(peer)
		p.mu.Lock()
		if s := p.pending[uint16(e.Seq)]; s != nil && s.ip == ip {
			if d := now.Sub(s.sent); d <= Timeout {
				*s.rtt = float64(d.Microseconds()) / 1000
			}
			delete(p.pending, uint16(e.Seq))
		}
		p.mu.Unlock()
	}
}

func (p *Pinger) send(ip netip.Addr, rtt *float64) uint16 {
	p.mu.Lock()
	p.seq++
	seq := p.seq
	b, _ := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: p.id, Seq: int(seq), Data: payload}}).Marshal(nil)
	var dst net.Addr = &net.UDPAddr{IP: ip.AsSlice()}
	if p.raw {
		dst = &net.IPAddr{IP: ip.AsSlice()}
	}
	p.pending[seq] = &slot{ip: ip, rtt: rtt, sent: time.Now()}
	p.mu.Unlock()
	if _, err := p.conn.WriteTo(b, dst); err != nil {
		p.mu.Lock()
		delete(p.pending, seq)
		p.mu.Unlock()
	}
	return seq
}

// Round 从 start 开始按时间表给每个 host 发 Count 个包（见 schedule）。
// 返回每个 host 按发送顺序的延迟（毫秒，-1 = 丢失）；解析不了的 host 不出现在结果里（这一轮算没有数据，不算丢包）。
func (p *Pinger) Round(ctx context.Context, hosts []string, start time.Time) map[string][]float64 {
	ts := resolveAll(ctx, hosts)
	if len(ts) == 0 {
		return nil
	}
	var seqs []uint16
	defer func() { // 没回来的包不再等
		p.mu.Lock()
		for _, s := range seqs {
			delete(p.pending, s)
		}
		p.mu.Unlock()
	}()
	if !schedule(ctx, ts, start, func(t *target, k int) { seqs = append(seqs, p.send(t.ip, &t.rtt[k])) }) ||
		!sleepUntil(ctx, time.Now().Add(Timeout)) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return results(ts)
}
