// Package probe 按 Smokeping 原 FPing 配置的节奏测一轮：ICMP echo（icmp.go）或 TCP 建连（tcp.go）。
package probe

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"linewise/internal/wire"
)

const (
	Count    = wire.Pings              // 每轮每个目标的包数
	Interval = 2800 * time.Millisecond // 同一目标两个包的间隔（原 fping -p 2800）
	Stagger  = 10 * time.Millisecond   // 不同目标之间的最小间隔（fping 默认），目标多时自动缩小以保证 Interval
	Timeout  = 2 * time.Second         // 超过算丢失（fping 在 -p ≥ 2s 时的默认值）
)

type target struct {
	host string
	ip   netip.Addr
	rtt  []float64 // 按发送顺序，毫秒，-1 = 丢失
}

// resolveAll 解析各 host；解析不了的 host 不参加这一轮（算没有数据，不算丢包）。
func resolveAll(ctx context.Context, hosts []string) []*target {
	var ts []*target
	for _, h := range hosts {
		ip, err := resolve(ctx, h)
		if err != nil {
			slog.Debug("跳过目标", "err", err)
			continue
		}
		r := make([]float64, Count)
		for i := range r {
			r[i] = -1
		}
		ts = append(ts, &target{h, ip, r})
	}
	return ts
}

func resolve(ctx context.Context, host string) (netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if !ip.Is4() {
			return netip.Addr{}, fmt.Errorf("%s: 只支持 IPv4", host)
		}
		return ip, nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil || len(ips) == 0 {
		return netip.Addr{}, fmt.Errorf("%s: 解析失败: %v", host, err)
	}
	return ips[0].Unmap(), nil
}

// schedule 按时间表调用 fire：第 k 个包发给第 i 个目标的时刻是 start + k×Interval + i×stagger。被取消时返回 false。
func schedule(ctx context.Context, ts []*target, start time.Time, fire func(t *target, k int)) bool {
	stagger := min(Stagger, Interval/time.Duration(len(ts)))
	for k := 0; k < Count; k++ {
		for i, t := range ts {
			if !sleepUntil(ctx, start.Add(time.Duration(k)*Interval+time.Duration(i)*stagger)) {
				return false
			}
			fire(t, k)
		}
	}
	return true
}

func results(ts []*target) map[string][]float64 {
	out := make(map[string][]float64, len(ts))
	for _, t := range ts {
		out[t.host] = append([]float64(nil), t.rtt...)
	}
	return out
}

func sleepUntil(ctx context.Context, t time.Time) bool {
	d := time.Until(t)
	if d <= 0 {
		return ctx.Err() == nil
	}
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
		return true
	case <-ctx.Done():
		return false
	}
}
