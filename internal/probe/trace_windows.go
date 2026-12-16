package probe

import (
	"fmt"
	"net/netip"
	"time"
	"unsafe"
)

// Windows：用系统 ping 接口 IcmpSendEcho2 带 TTL（tracert.exe 也是它），每次追踪单独开一个句柄，和丢包探测分开（ADR-0006）。
// 每个包在自己的 goroutine 里同步调用，结果送回 channel。
var icmpClose = iphlpapi.NewProc("IcmpCloseHandle")

// IP_OPTION_INFORMATION
type ipOptions struct {
	ttl, tos, flags, optSize uint8
	optData                  uintptr
}

const (
	ipSuccess        = 0
	ipDestNetUnreach = 11002
	ipDestHostUnrch  = 11003
	ipDestProtUnrch  = 11004
	ipDestPortUnrch  = 11005
	ipTTLExpired     = 11013
)

type winConn struct {
	h  uintptr
	ch chan hopReply
}

func NewTracer() (*Tracer, error) {
	return newTracer(func() (hopConn, error) {
		if err := icmpCreate.Find(); err != nil {
			return nil, fmt.Errorf("找不到系统 ping 接口: %w", err)
		}
		h, _, err := icmpCreate.Call()
		if h == errNoHandle {
			return nil, fmt.Errorf("打不开系统 ping 接口（IcmpCreateFile）: %w", err)
		}
		return &winConn{h: h, ch: make(chan hopReply, 2*MaxTTL+2)}, nil
	})
}

func (c *winConn) send(ip netip.Addr, ttl, seq int) error {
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
		switch *(*uint32)(unsafe.Pointer(&buf[4])) {
		case ipSuccess, ipTTLExpired, ipDestNetUnreach, ipDestHostUnrch, ipDestProtUnrch, ipDestPortUnrch:
			if f := netip.AddrFrom4(from); !f.IsUnspecified() && at.Sub(sent) <= Timeout {
				c.ch <- hopReply{seq: seq, from: f, at: at}
			}
		}
	}()
	return nil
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
