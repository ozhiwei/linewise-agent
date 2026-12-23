package probe

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"time"

	"linewise/internal/wire"
)

// TCP 用 TCP 建连计时代替 ICMP（有的线路对 ICMP 限速或降级），节奏和口径同 ICMP（ADR-0014）：
// 每次连接计一个包，收到 SYN-ACK 或 RST（端口没开）都算回来了；SynWait 内没回或其他错误算丢失。
// 每次连接用系统新分配的本机端口（多条并行线路时和真实连接一样随机分到各条上）；连上后直接复位断开，不留 TIME_WAIT 占本机端口。
// Round 的 hosts 是 TCPAddr 拼的"目标:端口"，结果也按它返回。
type TCP struct {
	clk  clock
	dial func(ctx context.Context, addr string) float64
}

// SynWait 是 TCP 每个包的等待上限：系统 1 秒没收到回应会自动重发 SYN，再收到的回应已经不是这个包的，
// 所以超过它就算丢失（ICMP 是 Timeout），丢包不会被记成 1 秒多的高延迟。
const SynWait = time.Second

// TCPAddr 是 TCP.Round 里一个目标的写法：host 加端口（IPv6 地址加方括号）。
func TCPAddr(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }

// Round 同 Pinger.Round；hosts 是 TCPAddr 拼的地址，写错的和解析不了的不参加这一轮。
func (p TCP) Round(ctx context.Context, hosts []string, start time.Time, c wire.Cadence) map[string][]float64 {
	if c.Validate() != nil {
		return nil
	}
	var ts []*target
	ports := map[string]string{}
	for _, a := range hosts {
		h, port, err := net.SplitHostPort(a)
		if err != nil {
			continue
		}
		for _, t := range resolveAll(ctx, []string{h}, c.Count) {
			t.host = a
			ports[a] = port
			ts = append(ts, t)
		}
	}
	if len(ts) == 0 {
		return nil
	}
	clk := getClock(p.clk)
	dialFn := p.dial
	if dialFn == nil {
		dialFn = connect
	}
	var wg sync.WaitGroup
	ok, _, _ := schedule(ctx, clk, ts, start, c, func(t *target, k int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.rtt[k] = dialFn(ctx, net.JoinHostPort(t.ip.String(), ports[t.host]))
		}()
	})
	wg.Wait()
	if !ok || ctx.Err() != nil {
		return nil
	}
	return results(ts)
}

// connect 返回建连用时（毫秒）；addr 是 resolve 得到的地址加端口，按地址自身的协议（IPv4 / IPv6）建连。
func connect(ctx context.Context, addr string) float64 {
	d := net.Dialer{Timeout: SynWait}
	return dialRTT(ctx, addr, localRoute, func(ctx context.Context, addr string) (net.Conn, error) {
		return d.DialContext(ctx, "tcp", addr)
	})
}

// dialRTT 按 connect 的口径计一次建连：IPv6 目标先用 route 做本机路由检查，报无路由、不支持地址族（本机没有 IPv6）
// 按 sendErrRTT 记未发、不建连。建连本身的错误不按"本机没有 IPv6"归类：SYN 发出后远端路由器回 ICMPv6 不可达时，
// 内核同样报 EHOSTUNREACH / ENETUNREACH，那是真实丢包。所以同 IPv4：被拒绝算收到，其他算丢失；用时到了 SynWait 也算丢失。
func dialRTT(ctx context.Context, addr string, route func(addr string) error, dial func(ctx context.Context, addr string) (net.Conn, error)) float64 {
	if ap, err := netip.ParseAddrPort(addr); err == nil && ap.Addr().Is6() {
		if err := route(addr); err != nil && sendErrRTT(ap.Addr(), err) == wire.RTTUnsent {
			return wire.RTTUnsent
		}
	}
	t0 := time.Now()
	c, err := dial(ctx, addr)
	rtt := time.Since(t0)
	if err == nil {
		if tc, ok := c.(*net.TCPConn); ok {
			tc.SetLinger(0) // 关闭时发 RST，本机端口立刻能再用（Windows 的 TIME_WAIT 有 4 分钟，按每分钟几千次连接会把端口占满）
		}
		c.Close()
	} else if !refused(err) {
		return wire.RTTLost
	}
	if rtt >= SynWait {
		return wire.RTTLost
	}
	return float64(rtt.Microseconds()) / 1000
}

// localRoute 让内核查一次到 addr 的本机路由（UDP connect 不发包）。
func localRoute(addr string) error {
	c, err := net.Dial("udp", addr)
	if err == nil {
		c.Close()
	}
	return err
}

func refused(err error) bool {
	var e syscall.Errno
	return errors.As(err, &e) && (e == syscall.ECONNREFUSED || e == wsaEConnRefused)
}
