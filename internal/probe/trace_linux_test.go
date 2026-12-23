package probe

import (
	"context"
	"encoding/binary"
	"net/netip"
	"testing"

	"golang.org/x/sys/unix"
)

// 用真 socket 追踪本机：第 1 跳就是目标。ping socket 和 raw socket（需要 root）、IPv4 和 IPv6 都测；打不开的跳过。
func TestTraceLoopbackLinux(t *testing.T) {
	for _, dst := range []string{"127.0.0.1", "::1"} {
		for _, raw := range []bool{false, true} {
			tr := &Tracer{open: func(v6 bool) (hopConn, error) { return openLinux(raw, v6) }, gap: defaultGap, wait: Timeout}
			if c, err := tr.open(dst == "::1"); err != nil {
				t.Logf("%s raw=%v 打不开，跳过: %v", dst, raw, err)
				continue
			} else {
				c.close()
			}
			r, err := tr.Trace(context.Background(), dst)
			if err != nil {
				t.Fatalf("%s raw=%v: %v", dst, raw, err)
			}
			if len(r.Hops) != 1 || r.Hops[0].IP != dst || r.Hops[0].RTT < 0 {
				t.Fatalf("%s raw=%v: hops = %+v", dst, raw, r.Hops)
			}
		}
	}
}

const testID, testSeq = 0x1234, 7

// echo 拼一个 ICMP Echo 包（typ = 8 / 0 / 128 / 129），校验和随便填（解析不看）。
func echo(typ byte) []byte {
	b := make([]byte, 8+len(payload))
	b[0] = typ
	binary.BigEndian.PutUint16(b[2:], 0xbeef)
	binary.BigEndian.PutUint16(b[4:], testID)
	binary.BigEndian.PutUint16(b[6:], testSeq)
	return b
}

// ip6Header 是原包的 IPv6 头：载荷长度、下一个头 = ICMPv6、hop limit、源、目的。
func ip6Header(plen int, hop byte, src, dst string) []byte {
	b := make([]byte, 40)
	b[0] = 0x60
	binary.BigEndian.PutUint16(b[4:], uint16(plen))
	b[6], b[7] = 58, hop
	s, d := netip.MustParseAddr(src).As16(), netip.MustParseAddr(dst).As16()
	copy(b[8:], s[:])
	copy(b[24:], d[:])
	return b
}

func ip4Header(plen int, ttl, proto byte, src, dst string) []byte {
	b := make([]byte, 20)
	b[0] = 0x45
	binary.BigEndian.PutUint16(b[2:], uint16(20+plen))
	b[8], b[9] = ttl, proto
	s, d := netip.MustParseAddr(src).As4(), netip.MustParseAddr(dst).As4()
	copy(b[12:], s[:])
	copy(b[16:], d[:])
	return b
}

// icmpErr 拼一个 ICMP 错误报文（超时 / 不可达）：8 字节头 + 原来那个包。
func icmpErr(typ byte, orig []byte) []byte {
	return append([]byte{typ, 0, 0xab, 0xcd, 0, 0, 0, 0}, orig...)
}

// raw socket 读到的包：IPv4 带 IP 头，IPv6 不带（内核去掉了）。只认自己 ID 的 Echo Reply 和带着自己 Echo 的超时 / 不可达。
func TestParseReply(t *testing.T) {
	req4, req6 := echo(8), echo(128)
	orig4 := append(ip4Header(len(req4), 1, 1, "192.168.1.2", "198.51.100.9"), req4...)
	orig6 := append(ip6Header(len(req6), 1, "2001:db8:1::2", "2001:db8:9::9"), req6...)
	wrongID := echo(129)
	binary.BigEndian.PutUint16(wrongID[4:], testID+1)
	cases := []struct {
		name    string
		raw, v6 bool
		b       []byte
		ok      bool
	}{
		{"IPv4 ping socket 目标回应", false, false, echo(0), true},
		{"IPv4 raw 目标回应", true, false, append(ip4Header(len(req4), 64, 1, "198.51.100.9", "192.168.1.2"), echo(0)...), true},
		{"IPv4 raw TTL 超时", true, false, append(ip4Header(8+len(orig4), 250, 1, "203.0.113.7", "192.168.1.2"), icmpErr(11, orig4)...), true},
		{"IPv4 raw 目标不可达", true, false, append(ip4Header(8+len(orig4), 250, 1, "203.0.113.7", "192.168.1.2"), icmpErr(3, orig4)...), true},
		{"IPv6 ping socket 目标回应", false, true, echo(129), true},
		{"IPv6 ping socket 不是回应", false, true, echo(128), false},
		{"IPv6 raw 目标回应", true, true, echo(129), true},
		{"IPv6 raw 别人的回应", true, true, wrongID, false},
		{"IPv6 raw hop limit 超时", true, true, icmpErr(3, orig6), true},
		{"IPv6 raw 目标不可达", true, true, icmpErr(1, orig6), true},
		{"IPv6 raw 邻居请求", true, true, []byte{135, 0, 0, 0, 0, 0, 0, 0}, false},
		{"IPv6 raw 截断的超时", true, true, icmpErr(3, orig6[:44]), false},
	}
	for _, c := range cases {
		seq, ok := parseReply(c.b, c.raw, c.v6, testID)
		if ok != c.ok || (ok && seq != testSeq) {
			t.Errorf("%s: seq=%d ok=%v，应为 ok=%v", c.name, seq, ok, c.ok)
		}
	}
}

// sockExtErr 拼 ping socket 错误队列的控制信息数据：sock_extended_err + 回应者的 sockaddr。
func sockExtErr(errno uint32, origin, typ byte, from string) []byte {
	d := make([]byte, 16)
	binary.NativeEndian.PutUint32(d[0:], errno)
	d[4], d[5] = origin, typ
	a := netip.MustParseAddr(from)
	if a.Is4() {
		sa := make([]byte, 16)
		binary.NativeEndian.PutUint16(sa[0:], unix.AF_INET)
		b := a.As4()
		copy(sa[4:], b[:])
		return append(d, sa...)
	}
	sa := make([]byte, 28)
	binary.NativeEndian.PutUint16(sa[0:], unix.AF_INET6)
	b := a.As16()
	copy(sa[8:], b[:])
	return append(d, sa...)
}

// ping socket 的错误队列：从控制信息里取超时 / 不可达的回应者地址。
func TestParseErrQueue(t *testing.T) {
	cases := []struct {
		name       string
		level, typ int32
		d          []byte
		want       string
	}{
		{"IPv4 TTL 超时", unix.IPPROTO_IP, unix.IP_RECVERR, sockExtErr(uint32(unix.EHOSTUNREACH), unix.SO_EE_ORIGIN_ICMP, 11, "203.0.113.7"), "203.0.113.7"},
		{"IPv4 不可达", unix.IPPROTO_IP, unix.IP_RECVERR, sockExtErr(uint32(unix.EHOSTUNREACH), unix.SO_EE_ORIGIN_ICMP, 3, "203.0.113.7"), "203.0.113.7"},
		{"IPv6 hop limit 超时", unix.IPPROTO_IPV6, unix.IPV6_RECVERR, sockExtErr(uint32(unix.EHOSTUNREACH), unix.SO_EE_ORIGIN_ICMP6, 3, "2001:db8:7::1"), "2001:db8:7::1"},
		{"IPv6 不可达", unix.IPPROTO_IPV6, unix.IPV6_RECVERR, sockExtErr(uint32(unix.ENETUNREACH), unix.SO_EE_ORIGIN_ICMP6, 1, "2001:db8:7::1"), "2001:db8:7::1"},
		{"IPv6 本机错误（不是 ICMP 来的）", unix.IPPROTO_IPV6, unix.IPV6_RECVERR, sockExtErr(uint32(unix.EMSGSIZE), unix.SO_EE_ORIGIN_LOCAL, 0, "::"), ""},
		{"IPv6 包太大", unix.IPPROTO_IPV6, unix.IPV6_RECVERR, sockExtErr(uint32(unix.EMSGSIZE), unix.SO_EE_ORIGIN_ICMP6, 2, "2001:db8:7::1"), ""},
		{"IPv6 截断", unix.IPPROTO_IPV6, unix.IPV6_RECVERR, sockExtErr(uint32(unix.EHOSTUNREACH), unix.SO_EE_ORIGIN_ICMP6, 3, "2001:db8:7::1")[:30], ""},
	}
	for _, c := range cases {
		from, ok := parseErrQueue(c.level, c.typ, c.d)
		got := ""
		if ok {
			got = from.String()
		}
		if got != c.want {
			t.Errorf("%s: 得到 %q，应为 %q", c.name, got, c.want)
		}
	}
}
