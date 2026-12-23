// Package probe 按各探测点的测量节奏测一轮：ICMP echo（icmp_*.go）或 TCP 建连（tcp.go）。
package probe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"syscall"
	"time"

	"linewise/internal/wire"
)

const (
	Stagger = 10 * time.Millisecond // 不同目标之间的最小间隔，目标多时自动缩小以保证包间隔
	Timeout = 2 * time.Second       // 单包等待上限，超过算丢失（不随包间隔变化）
)

type clock interface {
	Now() time.Time
	SleepUntil(ctx context.Context, t time.Time) bool
}

type realClock struct{}

func (realClock) Now() time.Time                                   { return time.Now() }
func (realClock) SleepUntil(ctx context.Context, t time.Time) bool { return sleepUntil(ctx, t) }

func getClock(c clock) clock {
	if c != nil {
		return c
	}
	return realClock{}
}

type target struct {
	host string
	ip   netip.Addr
	rtt  []float64 // 按发送顺序，毫秒，>=0 = 收到，RTTLost(-1) = 丢失，RTTUnsent(-2) = 未发
}

// resolveAll 解析各 host；解析不了的 host 不参加这一轮（算没有数据，不算丢包）。
// 所有包槽位先初始化为 wire.RTTUnsent，实际发出时再改为 wire.RTTLost，收到回包后改为实际延迟。
func resolveAll(ctx context.Context, hosts []string, count int) []*target {
	var ts []*target
	for _, h := range hosts {
		ip, err := resolve(ctx, h)
		if err != nil {
			slog.Debug("跳过目标", "err", err)
			continue
		}
		r := make([]float64, count)
		for i := range r {
			r[i] = wire.RTTUnsent
		}
		ts = append(ts, &target{h, ip, r})
	}
	return ts
}

// resolve 按 wire.IsIPv6Target 的规则（ADR-0013）给目标取地址，ICMP、TCP 和线路追踪都从这里取：
// host 写 IPv6 地址返回的地址 Is6，写 IPv4 地址（含 IPv4-mapped 写法）或域名都返回 IPv4，域名只查 IPv4 地址。
func resolve(ctx context.Context, host string) (netip.Addr, error) {
	if ip, ok := wire.TargetAddr(host); ok {
		if ip.Zone() != "" {
			return netip.Addr{}, fmt.Errorf("%s: 不支持带 zone 的地址", host)
		}
		return ip, nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil || len(ips) == 0 {
		return netip.Addr{}, fmt.Errorf("%s: 解析失败: %v", host, err)
	}
	return ips[0].Unmap(), nil
}

// schedule 按时间表调用 fire：第 k 个包发给第 i 个目标的时刻是 start + k×interval + i×stagger。
// 到达或超过截止时刻 deadline = start + step 时立刻停止发包（剩余包保持 wire.RTTUnsent），
// 已发出的包不中断。被 ctx 取消时返回 ok = false。
func schedule(ctx context.Context, clk clock, ts []*target, start time.Time, c wire.Cadence, fire func(t *target, k int)) (ok bool, sentAny bool, lastSent time.Time) {
	interval := time.Duration(c.IntervalMS()) * time.Millisecond
	deadline := start.Add(time.Duration(c.Step) * time.Second)
	stagger := min(Stagger, interval/time.Duration(len(ts)))
	for k := 0; k < c.Count; k++ {
		for i, t := range ts {
			at := start.Add(time.Duration(k)*interval + time.Duration(i)*stagger)
			if !at.Before(deadline) || !clk.Now().Before(deadline) {
				return true, sentAny, lastSent
			}
			if !clk.SleepUntil(ctx, at) {
				return false, sentAny, lastSent
			}
			if !clk.Now().Before(deadline) {
				return true, sentAny, lastSent
			}
			t.rtt[k] = wire.RTTLost
			fire(t, k)
			sentAny = true
			lastSent = clk.Now()
		}
	}
	return true, sentAny, lastSent
}

// sendErrRTT 决定发包出错的这个包怎么记（ICMP 发包、TCP 建连前的本机路由检查共用；Windows 的 IPv6 发包也用它归类）：
// 发 IPv6 包时系统报网络不可达、无路由、不支持地址族，说明本机没有 IPv6，记未发（不算丢包、不参与探测点断网判定）；
// 其他错误记丢失。每个包单独判断，不缓存"本机有没有 IPv6"，开通或断开后下一轮就生效。IPv4 包出错照旧记丢失。
func sendErrRTT(ip netip.Addr, err error) float64 {
	var e syscall.Errno
	if ip.Is6() && errors.As(err, &e) {
		switch e {
		case syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EAFNOSUPPORT,
			wsaENetUnreach, wsaEHostUnreach, wsaEAFNoSupport:
			return wire.RTTUnsent
		}
	}
	return wire.RTTLost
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
