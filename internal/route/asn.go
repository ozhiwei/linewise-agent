package route

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"linewise/internal/wire"
)

// cymruName 是 Team Cymru 的查询名：IPv4 按字节倒序接 origin.asn.cymru.com，IPv6 按 nibble（半字节）倒序接 origin6.asn.cymru.com。
func cymruName(ip netip.Addr) string {
	if ip.Is4() {
		b := ip.As4()
		return fmt.Sprintf("%d.%d.%d.%d.origin.asn.cymru.com", b[3], b[2], b[1], b[0])
	}
	b := ip.As16()
	var s strings.Builder
	for i := len(b) - 1; i >= 0; i-- {
		fmt.Fprintf(&s, "%x.%x.", b[i]&0x0f, b[i]>>4)
	}
	return s.String() + "origin6.asn.cymru.com"
}

// ASN 查各跳 IP 属于哪个 AS（Team Cymru 的 DNS 接口，和 mtr -z 一样），查过的记住一天。
type ASN struct {
	LookupTXT func(ctx context.Context, name string) ([]string, error) // nil = 系统 DNS
	mu        sync.Mutex
	cache     map[netip.Addr]asEntry
}

type asEntry struct {
	as string
	at time.Time
}

const asKeep = 24 * time.Hour

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// Fill 给 r 的每一跳填上 AS 号，并算出线路。
func (a *ASN) Fill(ctx context.Context, r *wire.Route) {
	for i := range r.Hops {
		if ip, err := netip.ParseAddr(r.Hops[i].IP); err == nil {
			r.Hops[i].AS = a.lookup(ctx, ip)
		}
	}
	r.Line = Line(r.Hops)
}

func (a *ASN) lookup(ctx context.Context, ip netip.Addr) string {
	ip = ip.Unmap()
	// 只查公网单播：内网（含 IPv6 唯一本地 fc00::/7）、CGNAT、回环、链路本地、组播都不查
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || cgnat.Contains(ip) {
		return ""
	}
	a.mu.Lock()
	if e, ok := a.cache[ip]; ok && time.Since(e.at) < asKeep {
		a.mu.Unlock()
		return e.as
	}
	a.mu.Unlock()
	look := a.LookupTXT
	if look == nil {
		look = net.DefaultResolver.LookupTXT
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	txt, err := look(ctx, cymruName(ip))
	var de *net.DNSError
	if err != nil && !(errors.As(err, &de) && de.IsNotFound) {
		return "" // 超时之类：不记住，下次再查
	}
	as := ""
	if len(txt) > 0 {
		// "4837 9929 | 203.0.113.0/24 | CN | apnic | 2000-01-01"：取第一个 AS 号
		if f := strings.Fields(strings.SplitN(txt[0], "|", 2)[0]); len(f) > 0 {
			as = "AS" + f[0]
		}
	}
	a.mu.Lock()
	if a.cache == nil {
		a.cache = map[netip.Addr]asEntry{}
	}
	a.cache[ip] = asEntry{as, time.Now()}
	a.mu.Unlock()
	return as
}
