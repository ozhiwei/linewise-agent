package probe

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"linewise/internal/wire"
)

// echo6Buf 按 ICMPV6_ECHO_REPLY 的内存布局（Windows ipexport.h，Address 部分 1 字节对齐）拼一个回包缓冲：
// Address.sin6_port u16 @0、sin6_flowinfo u32 @2、sin6_addr [16]byte @6、sin6_scope_id u32 @22，Status u32 @28，RoundTripTime u32 @32。
func echo6Buf(from netip.Addr, status uint32) []byte {
	b := make([]byte, 64)
	binary.LittleEndian.PutUint32(b[2:], 0x12345) // flowinfo、scope_id 填非零，确认不会被当成地址
	if from.IsValid() {
		a := from.As16()
		copy(b[6:22], a[:])
	}
	binary.LittleEndian.PutUint32(b[22:], 7)
	binary.LittleEndian.PutUint32(b[28:], status)
	binary.LittleEndian.PutUint32(b[32:], 1)
	return b
}

func TestEcho6Result(t *testing.T) {
	dst := netip.MustParseAddr("2001:db8::1")
	router := netip.MustParseAddr("2001:db8:ffff::1")
	none := netip.Addr{}
	cases := []struct {
		name string
		buf  []byte
		rtt  time.Duration
		want float64
	}{
		{"目标回包", echo6Buf(dst, 0), 12500 * time.Microsecond, 12.5},
		{"回包超过 Timeout", echo6Buf(dst, 0), Timeout + time.Millisecond, wire.RTTLost},
		{"成功但来源不是目标", echo6Buf(router, 0), time.Millisecond, wire.RTTLost},
		{"超时", echo6Buf(none, 11010), Timeout, wire.RTTLost},                        // IP_REQ_TIMED_OUT
		{"本机无路由", echo6Buf(none, 11002), time.Millisecond, wire.RTTUnsent},          // IP_DEST_NO_ROUTE
		{"本机地址不可达", echo6Buf(none, 11003), time.Millisecond, wire.RTTUnsent},        // IP_DEST_ADDR_UNREACHABLE
		{"本机发包失败", echo6Buf(none, 11050), time.Millisecond, wire.RTTUnsent},         // IP_GENERAL_FAILURE（无 IPv6 时 ping.exe 报的）
		{"远端路由器回无路由", echo6Buf(router, 11002), 30 * time.Millisecond, wire.RTTLost}, // 包已经发出去了
		{"远端禁止", echo6Buf(router, 11004), 30 * time.Millisecond, wire.RTTLost},      // IP_DEST_PROHIBITED
		{"缓冲太短", make([]byte, 20), time.Millisecond, wire.RTTLost},
	}
	for _, c := range cases {
		if got := echo6Result(c.buf, dst, c.rtt); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// 同步失败（Icmp6SendEcho2 当场返回 0）时 GetLastError 的码：没有 IPv6 一类记未发，其他记丢失。
func TestSend6ErrRTT(t *testing.T) {
	cases := []struct {
		code uint32
		want float64
	}{
		{11002, wire.RTTUnsent}, // IP_DEST_NO_ROUTE
		{11003, wire.RTTUnsent}, // IP_DEST_ADDR_UNREACHABLE
		{11050, wire.RTTUnsent}, // IP_GENERAL_FAILURE
		{1231, wire.RTTUnsent},  // ERROR_NETWORK_UNREACHABLE
		{1232, wire.RTTUnsent},  // ERROR_HOST_UNREACHABLE
		{50, wire.RTTUnsent},    // ERROR_NOT_SUPPORTED：本机没有 IPv6 协议栈
		{10051, wire.RTTUnsent}, // WSAENETUNREACH
		{8, wire.RTTLost},       // ERROR_NOT_ENOUGH_MEMORY
		{87, wire.RTTLost},      // ERROR_INVALID_PARAMETER
		{11010, wire.RTTLost},   // IP_REQ_TIMED_OUT
	}
	for _, c := range cases {
		if got := send6ErrRTT(c.code); got != c.want {
			t.Errorf("%d: got %v want %v", c.code, got, c.want)
		}
	}
}

// Windows 线路追踪（Icmp6SendEcho2 带 hop limit）：中间路由器回的超时、目标回应、远端回的不可达都算这一跳有回应；
// 超时和本机生成的错误（没有回应者地址）不算。
func TestTraceHop6(t *testing.T) {
	dst := netip.MustParseAddr("2001:db8::1")
	router := netip.MustParseAddr("2001:db8:ffff::1")
	cases := []struct {
		name string
		buf  []byte
		want netip.Addr
	}{
		{"目标回应", echo6Buf(dst, ipSuccess), dst},
		{"hop limit 超时", echo6Buf(router, ipTTLExpired), router},
		{"远端回无路由", echo6Buf(router, ipDestNetUnreach), router},
		{"远端禁止", echo6Buf(router, ipDestProtUnrch), router},
		{"远端端口不可达", echo6Buf(router, ipDestPortUnrch), router},
		{"请求超时", echo6Buf(netip.Addr{}, 11010), netip.Addr{}},
		{"本机无路由", echo6Buf(netip.Addr{}, ipDestNetUnreach), netip.Addr{}},
		{"本机发包失败", echo6Buf(netip.Addr{}, ipGeneralFailure), netip.Addr{}},
		{"缓冲太短", make([]byte, 20), netip.Addr{}},
	}
	for _, c := range cases {
		got, ok := traceHop6(c.buf)
		if ok != c.want.IsValid() || (ok && got != c.want) {
			t.Errorf("%s: got %v %v want %v", c.name, got, ok, c.want)
		}
	}
}
