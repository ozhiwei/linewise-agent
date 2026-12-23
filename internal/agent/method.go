package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"linewise/internal/probe"
	"linewise/internal/wire"
)

// 探测方式的选择（ADR-0014）：清单里写 tcp 或 auto 的目标，按中心下发的端口列表挨个试，用第一个有回应（连上或被拒绝）的端口；
// auto 的目标所有端口都不回应、ping 有回应时改用 ICMP。启动、端口列表变了、新目标出现时马上选，之后每小时重选一次。
// 选的时候端口和 ping 都没回应（目标或线路正断着）：沿用上次的选择，没有就先用第一个端口，过 recheckSoon 再试。

const (
	recheckEvery = time.Hour
	recheckSoon  = 10 * time.Minute
	methodTick   = time.Minute
)

// checkCadence 是选方式时每个端口（和 ping）试几下：3 个包、相隔 1 秒，任何一个有回应就算通。
var checkCadence = wire.Cadence{Step: 60, Interval: 1, Count: 3}

// choice 是一个目标（host）当前用的方式：TCP 带端口，ICMP 端口为 0。
type choice struct {
	kind  string
	port  int
	ports string    // 选的时候的端口列表（变了要重选）
	next  time.Time // 下次重选的时刻
}

// item 是一轮里要测的一个目标：addr 是交给探测函数的写法（TCP 是 "host:端口"）。
type item struct {
	host, addr string
	port       int
}

// portsKey 把端口列表变成可比较的字符串。
func portsKey(ps []int) string { return fmt.Sprint(ps) }

// currentPortsLocked 是中心下发的端口列表，没下发时用默认的。调用方持有 a.mu。
func (a *agent) currentPortsLocked() []int {
	if len(a.ports) == 0 {
		return wire.DefaultTCPPorts
	}
	return a.ports
}

// plan 返回这一轮按方式 kind 要测的目标（同一个 host 只测一次）：ICMP 是写 icmp 的和改用 ICMP 的 auto；
// TCP 是写 tcp 的和用 TCP 的 auto，端口按选好的，还没选过用端口列表第一个。
func (a *agent) plan(kind string) []item {
	a.mu.Lock()
	defer a.mu.Unlock()
	first := a.currentPortsLocked()[0]
	var out []item
	seen := map[string]bool{}
	for _, p := range a.probes {
		k, port := p.Kind, 0
		if k == wire.TCP || k == wire.Auto {
			k, port = wire.TCP, first
			if c := a.choices[p.Host]; c != nil {
				if p.Kind == wire.Auto {
					k = c.kind
				}
				if c.port > 0 {
					port = c.port
				}
			}
		}
		if k != kind || seen[p.Host] {
			continue
		}
		seen[p.Host] = true
		it := item{host: p.Host, addr: p.Host}
		if k == wire.TCP {
			it.addr, it.port = probe.TCPAddr(p.Host, port), port
		}
		out = append(out, it)
	}
	return out
}

// due 返回现在要选方式的目标：tcp 的和 auto 的分开（auto 的才会退到 ICMP）。
func (a *agent) due(now time.Time) (tcp, auto []string, ports []int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ports = slices.Clone(a.currentPortsLocked())
	pk := portsKey(ports)
	isAuto := map[string]bool{}
	var hosts []string
	for _, p := range a.probes {
		if p.Kind != wire.TCP && p.Kind != wire.Auto {
			continue
		}
		if _, ok := isAuto[p.Host]; !ok {
			hosts = append(hosts, p.Host)
		}
		isAuto[p.Host] = isAuto[p.Host] || p.Kind == wire.Auto
	}
	for _, h := range hosts {
		c := a.choices[h]
		if c != nil && c.ports == pk && now.Before(c.next) {
			continue
		}
		if isAuto[h] {
			auto = append(auto, h)
		} else {
			tcp = append(tcp, h)
		}
	}
	return tcp, auto, ports
}

// replied 返回探测结果里至少收到一个回应的目标。
func replied(res map[string][]float64) map[string]bool {
	out := map[string]bool{}
	for h, rs := range res {
		for _, v := range rs {
			if v >= 0 {
				out[h] = true
				break
			}
		}
	}
	return out
}

// chooseMethods 给到期的目标选方式（见文件开头）。
func (a *agent) chooseMethods(ctx context.Context, now time.Time) {
	tcpHosts, autoHosts, ports := a.due(now)
	if len(tcpHosts)+len(autoHosts) == 0 {
		return
	}
	got := map[string]choice{}
	rest := append(slices.Clone(tcpHosts), autoHosts...)
	if tcpFn := a.Ping[wire.TCP]; tcpFn != nil {
		for _, port := range ports {
			if len(rest) == 0 {
				break
			}
			addrs := make([]string, len(rest))
			for i, h := range rest {
				addrs[i] = probe.TCPAddr(h, port)
			}
			ok := replied(tcpFn(ctx, addrs, time.Now(), checkCadence))
			if ctx.Err() != nil {
				return
			}
			rest = slices.DeleteFunc(rest, func(h string) bool {
				if ok[probe.TCPAddr(h, port)] {
					got[h] = choice{kind: wire.TCP, port: port}
					return true
				}
				return false
			})
		}
	}
	var icmpAsk []string
	for _, h := range rest {
		if slices.Contains(autoHosts, h) {
			icmpAsk = append(icmpAsk, h)
		}
	}
	if icmpFn := a.Ping[wire.ICMP]; icmpFn != nil && len(icmpAsk) > 0 {
		ok := replied(icmpFn(ctx, icmpAsk, time.Now(), checkCadence))
		if ctx.Err() != nil {
			return
		}
		for _, h := range icmpAsk {
			if ok[h] {
				got[h] = choice{kind: wire.ICMP}
			}
		}
	}
	pk := portsKey(ports)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.choices == nil {
		a.choices = map[string]*choice{}
	}
	for _, h := range append(tcpHosts, autoHosts...) {
		old := a.choices[h]
		c, ok := got[h]
		switch {
		case ok:
			c.next = now.Add(recheckEvery)
		case old != nil && slices.Contains(ports, old.port):
			c = *old // 都没回应：沿用上次的
			c.next = now.Add(recheckSoon)
		default:
			c = choice{kind: wire.TCP, port: ports[0], next: now.Add(recheckSoon)}
			if old != nil && old.kind == wire.ICMP {
				c.kind = wire.ICMP
			}
		}
		c.ports = pk
		if old == nil || old.kind != c.kind || old.port != c.port {
			slog.Info(Tr("探测方式", "probe method"), "host", h, "method", methodLabel(c), "replied", ok)
		}
		a.choices[h] = &c
	}
}

func methodLabel(c choice) string {
	if c.kind == wire.TCP {
		return "tcp:" + strconv.Itoa(c.port)
	}
	return c.kind
}

// methodLoop 启动后马上选一次，之后每分钟看有没有到期、新出现或端口列表变了的目标。
func (a *agent) methodLoop(ctx context.Context) {
	nowFn := a.now
	if nowFn == nil {
		nowFn = time.Now
	}
	tick := time.NewTicker(methodTick)
	defer tick.Stop()
	for {
		a.chooseMethods(ctx, nowFn())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-a.methodCh:
		}
	}
}
