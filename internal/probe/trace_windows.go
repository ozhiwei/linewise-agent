package probe

import (
	"fmt"
	"net/netip"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows：用系统 ping 接口 IcmpSendEcho2 / Icmp6SendEcho2 带 TTL / hop limit（tracert.exe 也是它们），
// 每次追踪按目标的协议单独开一个句柄（IcmpCreateFile / Icmp6CreateFile），和丢包探测分开（ADR-0006）。
// 每个包在自己的 goroutine 里同步调用，结果送回 channel。
var icmpClose = iphlpapi.NewProc("IcmpCloseHandle")

// IP_OPTION_INFORMATION（IPv6 也只用首字节 ttl 当 hop limit）
type ipOptions struct {
	ttl, tos, flags, optSize uint8
	optData                  uintptr
}

type winConn struct {
	h  uintptr
	v6 bool
	ch chan hopReply
}

func NewTracer() (*Tracer, error) {
	return newTracer(func(v6 bool) (hopConn, error) {
		create, name := icmpCreate, "IcmpCreateFile"
		if v6 {
			create, name = icmp6Create, "Icmp6CreateFile"
		}
		if err := create.Find(); err != nil {
			return nil, fmt.Errorf("找不到系统 ping 接口 %s: %w", name, err)
		}
		h, _, err := create.Call()
		if h == errNoHandle {
			return nil, fmt.Errorf("打不开系统 ping 接口（%s）: %w", name, err)
		}
		return &winConn{h: h, v6: v6, ch: make(chan hopReply, 2*MaxTTL+2)}, nil
	})
}

func (c *winConn) send(ip netip.Addr, ttl, seq int) error {
	if c.v6 {
		go c.send6(ip, ttl, seq)
		return nil
	}
	a := ip.As4()
	addr := uint32(a[0]) | uint32(a[1])<<8 | uint32(a[2])<<16 | uint32(a[3])<<24 // 网络字节序
	go func() {
		opt := ipOptions{ttl: uint8(ttl)}
		var buf [512]byte
		sent := time.Now()
		icmpSend2.Call(c.h, 0, 0, 0, uintptr(addr), uintptr(unsafe.Pointer(&payload[0])), uintptr(len(payload)),
			uintptr(unsafe.Pointer(&opt)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(Timeout/time.Millisecond))
		at := time.Now()
		// ICMP_ECHO_REPLY：Address u32 @0，Status u32 @4。TTL 超时时返回值可能是 0，但回应者地址照样写在缓冲里
		from := *(*[4]byte)(unsafe.Pointer(&buf[0]))
		if traceHop(*(*uint32)(unsafe.Pointer(&buf[4]))) {
			if f := netip.AddrFrom4(from); !f.IsUnspecified() && at.Sub(sent) <= Timeout {
				c.ch <- hopReply{seq: seq, from: f, at: at}
			}
		}
	}()
	return nil
}

// send6 同步调用 Icmp6SendEcho2（事件为 0 时 timeout 生效），源地址全零由系统选；回包按 ICMPV6_ECHO_REPLY 解析（traceHop6）。
func (c *winConn) send6(ip netip.Addr, ttl, seq int) {
	opt := ipOptions{ttl: uint8(ttl)}
	src := windows.RawSockaddrInet6{Family: windows.AF_INET6}
	dst := windows.RawSockaddrInet6{Family: windows.AF_INET6, Addr: ip.As16()}
	var buf [512]byte
	sent := time.Now()
	icmp6Send2.Call(c.h, 0, 0, 0, uintptr(unsafe.Pointer(&src)), uintptr(unsafe.Pointer(&dst)),
		uintptr(unsafe.Pointer(&payload[0])), uintptr(len(payload)),
		uintptr(unsafe.Pointer(&opt)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(Timeout/time.Millisecond))
	at := time.Now()
	if f, ok := traceHop6(buf[:]); ok && at.Sub(sent) <= Timeout {
		c.ch <- hopReply{seq: seq, from: f, at: at}
	}
}

func (c *winConn) recv(deadline time.Time) (hopReply, bool) {
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	select {
	case r := <-c.ch:
		return r, true
	case <-t.C:
		return hopReply{}, false
	}
}

// close：还在途的请求会在 Timeout 内由系统结束，等它们结束再关句柄。
func (c *winConn) close() {
	go func() {
		time.Sleep(Timeout + time.Second)
		icmpClose.Call(c.h)
	}()
}
