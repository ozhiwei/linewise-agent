package probe

import (
	"context"
	"errors"
	"net"
	"sync"
	"syscall"
	"time"
)

// TCP 用 TCP 建连计时代替 ICMP（有的线路对 ICMP 限速或降级，用它对照），节奏和口径同 ICMP：
// 每次连接计一个包，收到 SYN-ACK 或 RST（端口没开）都算回来了，超过 Timeout 或其他错误算丢失。
type TCP struct {
	Port string // 原 TCPPing 用 80
}

// Round 同 Pinger.Round。
func (p TCP) Round(ctx context.Context, hosts []string, start time.Time) map[string][]float64 {
	ts := resolveAll(ctx, hosts)
	if len(ts) == 0 {
		return nil
	}
	var wg sync.WaitGroup
	ok := schedule(ctx, ts, start, func(t *target, k int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.rtt[k] = connect(ctx, net.JoinHostPort(t.ip.String(), p.Port))
		}()
	})
	wg.Wait()
	if !ok || ctx.Err() != nil {
		return nil
	}
	return results(ts)
}

// connect 返回建连用时（毫秒），丢失返回 -1。
func connect(ctx context.Context, addr string) float64 {
	d := net.Dialer{Timeout: Timeout}
	t0 := time.Now()
	c, err := d.DialContext(ctx, "tcp4", addr)
	rtt := time.Since(t0)
	if err == nil {
		c.Close()
	} else if !refused(err) {
		return -1
	}
	if rtt > Timeout {
		return -1
	}
	return float64(rtt.Microseconds()) / 1000
}

func refused(err error) bool {
	var e syscall.Errno
	return errors.As(err, &e) && (e == syscall.ECONNREFUSED || e == 10061) // 10061 = Windows 的 WSAECONNREFUSED
}
