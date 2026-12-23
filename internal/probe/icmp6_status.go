package probe

import (
	"encoding/binary"
	"net/netip"
	"time"

	"linewise/internal/wire"
)

// Windows 系统 ping 接口的状态码（ipexport.h 的 IP_STATUS，IPv6 别名写在注释里）。
// 写在不分平台的文件里，回包解析和错误归类在 Linux 上也能跑测试。
const (
	ipSuccess         = 0
	ipDestNetUnreach  = 11002 // IP_DEST_NET_UNREACHABLE / IP_DEST_NO_ROUTE
	ipDestHostUnrch   = 11003 // IP_DEST_HOST_UNREACHABLE / IP_DEST_ADDR_UNREACHABLE
	ipDestProtUnrch   = 11004 // IP_DEST_PROT_UNREACHABLE / IP_DEST_PROHIBITED
	ipDestPortUnrch   = 11005 // IP_DEST_PORT_UNREACHABLE
	ipTTLExpired      = 11013 // IP_TTL_EXPIRED_TRANSIT / IP_HOP_LIMIT_EXCEEDED
	ipGeneralFailure  = 11050 // IP_GENERAL_FAILURE：没有 IPv6 时 ping.exe 报 "General failure" 就是它
	errNotSupported   = 50    // ERROR_NOT_SUPPORTED：本机没有 IPv6 协议栈
	errNetUnreachable = 1231  // ERROR_NETWORK_UNREACHABLE
	errHostUnreach    = 1232  // ERROR_HOST_UNREACHABLE
	wsaENetUnreach    = 10051
	wsaEHostUnreach   = 10065
	wsaEAFNoSupport   = 10047
	wsaEConnRefused   = 10061
)

// echo6Size 是 ICMPV6_ECHO_REPLY 的大小：Address 是 1 字节对齐的 IPV6_ADDRESS_EX（26 字节），
// 之后 Status u32 @28、RoundTripTime u32 @32。
const echo6Size = 36

// parseEcho6 从 Icmp6SendEcho2 的回包缓冲（至少 echo6Size 字节）里取回应者地址（Address.sin6_addr @6）和状态（Status @28）。
func parseEcho6(buf []byte) (from netip.Addr, status uint32) {
	return netip.AddrFrom16([16]byte(buf[6:22])), binary.LittleEndian.Uint32(buf[28:32])
}

// echo6Result 决定一个已结束的 Icmp6SendEcho2 请求怎么记：目标在 Timeout 内回了 echo reply 记延迟；
// 系统在本机就报"没有 IPv6"一类状态（没有回应者地址）记未发；其余（超时、远端路由器回的不可达等）记丢失。规则同 sendErrRTT。
func echo6Result(buf []byte, dst netip.Addr, rtt time.Duration) float64 {
	if len(buf) < echo6Size {
		return wire.RTTLost
	}
	from, status := parseEcho6(buf)
	if status == ipSuccess {
		if from == dst && rtt <= Timeout {
			return float64(rtt.Microseconds()) / 1000
		}
		return wire.RTTLost
	}
	if from.IsValid() && !from.IsUnspecified() { // 远端回的错误：包已经发出去了
		return wire.RTTLost
	}
	return send6ErrRTT(status)
}

// send6ErrRTT 归类 Windows 发 IPv6 包失败的码（Icmp6SendEcho2 当场失败时的 GetLastError，或本机生成的回包状态）：
// 网络不可达、无路由、没有 IPv6 协议栈一类记未发，其他记丢失。
func send6ErrRTT(code uint32) float64 {
	switch code {
	case ipDestNetUnreach, ipDestHostUnrch, ipGeneralFailure,
		errNotSupported, errNetUnreachable, errHostUnreach,
		wsaENetUnreach, wsaEHostUnreach, wsaEAFNoSupport:
		return wire.RTTUnsent
	}
	return wire.RTTLost
}

// traceHop 判断线路追踪的一个回包状态是否表示这一跳有回应：目标回应、中间路由器回的 TTL / hop limit 超时、远端回的不可达。
func traceHop(status uint32) bool {
	switch status {
	case ipSuccess, ipTTLExpired, ipDestNetUnreach, ipDestHostUnrch, ipDestProtUnrch, ipDestPortUnrch:
		return true
	}
	return false
}

// traceHop6 从线路追踪的 Icmp6SendEcho2 回包缓冲里取这一跳的回应者；没有回应者地址（超时、本机生成的错误）返回 false。
func traceHop6(buf []byte) (netip.Addr, bool) {
	if len(buf) < echo6Size {
		return netip.Addr{}, false
	}
	from, status := parseEcho6(buf)
	if !traceHop(status) || from.IsUnspecified() {
		return netip.Addr{}, false
	}
	return from, true
}
