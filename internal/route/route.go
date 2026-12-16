// Package route 是线路的判断规则（沿用原 trace.pl）：线路 = 去程各跳 AS 号去掉联通省网后、相邻重复合并成的序列；
// 只比另一条少几段且是否经过联通 9929 一致算同一线路；逐跳 IP、目标 IP、跳数变化都不算换线。
package route

import (
	"slices"

	"linewise/internal/wire"
)

// skip 是联通省网：出口前的本地段，不算线路。
var skip = map[string]bool{"4808": true, "17621": true, "17622": true, "17623": true, "17816": true}

// Line 由逐跳结果算出线路（AS 号，不带 "AS"）。
func Line(hops []wire.Hop) []string {
	l := []string{}
	for _, h := range hops {
		if len(h.AS) < 3 || h.AS[:2] != "AS" || skip[h.AS[2:]] {
			continue
		}
		if n := h.AS[2:]; len(l) == 0 || l[len(l)-1] != n {
			l = append(l, n)
		}
	}
	return l
}

// Reached：这次追踪到达了目标（某一跳就是目标 IP）。
func Reached(r wire.Route) bool {
	return slices.ContainsFunc(r.Hops, func(h wire.Hop) bool { return h.IP == r.IP })
}

// Same：new 和 old 是同一条线路。new 没到达目标而 old 到达了，也当作没变（丢包由 ICMP 探测体现）。
func Same(old, new wire.Route) bool {
	if !Reached(new) && Reached(old) {
		return true
	}
	if slices.Contains(old.Line, "9929") != slices.Contains(new.Line, "9929") {
		return false
	}
	return subseq(old.Line, new.Line) || subseq(new.Line, old.Line)
}

// Fuller：同一条线路，new 更完整（到达了目标，且多查到了几段或 old 没到达）。
func Fuller(old, new wire.Route) bool {
	return Reached(new) && (len(new.Line) > len(old.Line) || !Reached(old))
}

// subseq：a 是 b 的子序列（b 只是多了几段）。
func subseq(a, b []string) bool {
	i := 0
	for _, x := range b {
		if i < len(a) && a[i] == x {
			i++
		}
	}
	return i == len(a)
}
