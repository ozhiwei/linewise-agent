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

// Pinger 整个进程共用一个 ICMP socket（ADR-0006：走系统的 ping 方式，不轮换 ICMP ID）：
// 优先用无特权的 ping socket（net.ipv4.ping_group_range，ID 由内核分配，和系统 ping 命令同一条路），不行再用 raw socket（ID 取进程号）。
type Pinger struct {
	conn    packetConn
	clk     clock
	raw     bool
	id      int
	mu      sync.Mutex
	seq     uint16
	pending map[uint16]*slot
}

func NewPinger() (*Pinger, error) {
	raw := false
	c, err := icmp.ListenPacket("udp4", "0.0.0.0")
	if err != nil {
		c, err = icmp.ListenPacket("ip4:icmp", "0.0.0.0")
		if err != nil {
			return nil, fmt.Errorf("打不开 ICMP socket（需要 net.ipv4.ping_group_range 包含当前用户，或 root / CAP_NET_RAW）: %w", err)
		}
		raw = true
	}
	return newPingerWithConn(c, realClock{}, raw, os.Getpid()&0xffff), nil
}

func newPingerWithConn(c packetConn, clk clock, raw bool, id int) *Pinger {
	p := &Pinger{conn: c, clk: clk, raw: raw, id: id, pending: map[uint16]*slot{}}
	go p.read()
	return p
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
	clk := getClock(p.clk)
	buf := make([]byte, 1500)
	for {
		n, peer, err := p.conn.ReadFrom(buf)
		now := clk.Now()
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
			if d := now.Sub(s.sent); d >= 0 && d <= Timeout {
				*s.rtt = float64(d.Microseconds()) / 1000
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

func (p *Pinger) send(ip netip.Addr, rtt *float64) sentSlot {
	clk := getClock(p.clk)
	p.mu.Lock()
	p.seq++
	seq := p.seq
	b, _ := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: p.id, Seq: int(seq), Data: payload}}).Marshal(nil)
	var dst net.Addr = &net.UDPAddr{IP: ip.AsSlice()}
	if p.raw {
		dst = &net.IPAddr{IP: ip.AsSlice()}
	}
	s := &slot{ip: ip, rtt: rtt, sent: clk.Now()}
	p.pending[seq] = s
	p.mu.Unlock()
	if _, err := p.conn.WriteTo(b, dst); err != nil {
		p.mu.Lock()
		if p.pending[seq] == s {
			delete(p.pending, seq)
		}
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
	ok, sentAny, lastSent := schedule(ctx, clk, ts, start, c, func(t *target, k int) {
		seqs = append(seqs, p.send(t.ip, &t.rtt[k]))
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
