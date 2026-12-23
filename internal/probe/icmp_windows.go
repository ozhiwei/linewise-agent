package probe

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"linewise/internal/wire"
)

// Windows 上用系统 ping 接口 IcmpSendEcho2 / Icmp6SendEcho2（ping.exe 用的就是它们），ICMP ID 和回包分发都由系统管（ADR-0006）。
// 不需要管理员权限。延迟自己计时（系统返回的 RoundTripTime 只精确到 1ms）。
var (
	iphlpapi    = windows.NewLazySystemDLL("iphlpapi.dll")
	icmpCreate  = iphlpapi.NewProc("IcmpCreateFile")
	icmpSend2   = iphlpapi.NewProc("IcmpSendEcho2")
	icmpParse   = iphlpapi.NewProc("IcmpParseReplies")
	icmp6Create = iphlpapi.NewProc("Icmp6CreateFile")
	icmp6Send2  = iphlpapi.NewProc("Icmp6SendEcho2")
	icmp6Parse  = iphlpapi.NewProc("Icmp6ParseReplies")
	payload     = make([]byte, 56)
	errNoHandle = uintptr(windows.InvalidHandle)
)

// 回包缓冲：ICMP_ECHO_REPLY（64 位 40 字节）或 ICMPV6_ECHO_REPLY（36 字节）+ 数据 + 8 字节 ICMP 错误余量 + IO_STATUS_BLOCK，取整留足。
const replySize = 256

type Pinger struct {
	h    uintptr
	mu   sync.Mutex
	h6   uintptr       // Icmp6CreateFile 的句柄，第一次遇到 IPv6 目标时才开；打不开不缓存，下一个包再试
	pool chan *echoReq // 用完的请求（事件 + 回包缓冲）留着复用
}

type echoReq struct {
	ev       windows.Handle
	buf      [replySize]byte
	src, dst windows.RawSockaddrInet6 // IPv6 请求的源（全零 = 系统选）和目的地址，和请求同生命周期
}

func NewPinger() (*Pinger, error) {
	if err := icmpCreate.Find(); err != nil {
		return nil, fmt.Errorf("找不到系统 ping 接口: %w", err)
	}
	h, _, err := icmpCreate.Call()
	if h == errNoHandle {
		return nil, fmt.Errorf("打不开系统 ping 接口（IcmpCreateFile）: %w", err)
	}
	return &Pinger{h: h, pool: make(chan *echoReq, 512)}, nil
}

// handle6 返回 IPv6 用的句柄，没开过就现在开。
func (p *Pinger) handle6() (uintptr, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.h6 != 0 {
		return p.h6, nil
	}
	if err := icmp6Create.Find(); err != nil {
		return 0, err
	}
	h, _, err := icmp6Create.Call()
	if h == errNoHandle {
		return 0, err
	}
	p.h6 = h
	return h, nil
}

func (p *Pinger) get() (*echoReq, error) {
	select {
	case r := <-p.pool:
		r.buf = [replySize]byte{} // 复用前清掉上一个请求的回包，避免请求没写缓冲时读到旧结果
		return r, windows.ResetEvent(r.ev)
	default:
		ev, err := windows.CreateEvent(nil, 1, 0, nil)
		return &echoReq{ev: ev}, err
	}
}

func (p *Pinger) put(r *echoReq) {
	select {
	case p.pool <- r:
	default:
		windows.CloseHandle(r.ev)
	}
}

// Round 同 icmp_other.go 的 Round：按节奏 c 的时间表发包，返回每个 host 按发送顺序的延迟（毫秒，RTTLost = 丢失，RTTUnsent = 未发）。
// IPv4 目标走 IcmpSendEcho2，IPv6 目标走 Icmp6SendEcho2，同一轮共用一个发包时间表。
func (p *Pinger) Round(ctx context.Context, hosts []string, start time.Time, c wire.Cadence) map[string][]float64 {
	if c.Validate() != nil {
		return nil
	}
	ts := resolveAll(ctx, hosts, c.Count)
	if len(ts) == 0 {
		return nil
	}
	var wg sync.WaitGroup
	ok, _, _ := schedule(ctx, realClock{}, ts, start, c, func(t *target, k int) {
		r, err := p.get()
		if err != nil {
			slog.Warn("建不了 ping 请求，这个包算丢失", "err", err)
			return
		}
		var sent time.Time
		var ret, addr uintptr
		var e error
		if t.ip.Is4() {
			a := t.ip.As4()
			addr = uintptr(uint32(a[0]) | uint32(a[1])<<8 | uint32(a[2])<<16 | uint32(a[3])<<24) // IPAddr：网络字节序
			sent = time.Now()
			ret, _, e = icmpSend2.Call(p.h, uintptr(r.ev), 0, 0, addr,
				uintptr(unsafe.Pointer(&payload[0])), uintptr(len(payload)), 0,
				uintptr(unsafe.Pointer(&r.buf[0])), replySize, uintptr(Timeout/time.Millisecond))
			if ret == 0 && e != windows.ERROR_IO_PENDING { // 当场失败（如本机网络断了）：算丢失
				p.put(r)
				return
			}
		} else {
			h6, err := p.handle6()
			if err != nil { // 打不开 IPv6 接口：当作本机没有 IPv6
				slog.Debug("打不开 IPv6 ping 接口（Icmp6CreateFile）", "err", err)
				t.rtt[k] = wire.RTTUnsent
				p.put(r)
				return
			}
			r.src = windows.RawSockaddrInet6{Family: windows.AF_INET6}
			r.dst = windows.RawSockaddrInet6{Family: windows.AF_INET6, Addr: t.ip.As16()}
			sent = time.Now()
			ret, _, e = icmp6Send2.Call(h6, uintptr(r.ev), 0, 0,
				uintptr(unsafe.Pointer(&r.src)), uintptr(unsafe.Pointer(&r.dst)),
				uintptr(unsafe.Pointer(&payload[0])), uintptr(len(payload)), 0,
				uintptr(unsafe.Pointer(&r.buf[0])), replySize, uintptr(Timeout/time.Millisecond))
			if ret == 0 && e != windows.ERROR_IO_PENDING { // 当场失败：没有 IPv6 一类记未发，其他记丢失
				if en, isErrno := e.(windows.Errno); isErrno {
					t.rtt[k] = send6ErrRTT(uint32(en))
				}
				p.put(r)
				return
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 系统在 Timeout 后一定会结束这个请求；多等一会儿兜底
			w, _ := windows.WaitForSingleObject(r.ev, uint32((Timeout+5*time.Second)/time.Millisecond))
			rtt := time.Since(sent)
			if w != windows.WAIT_OBJECT_0 {
				return // 请求还没结束，缓冲可能还会被写：不复用、不释放
			}
			if t.ip.Is4() {
				n, _, _ := icmpParse.Call(uintptr(unsafe.Pointer(&r.buf[0])), replySize)
				// ICMP_ECHO_REPLY：Address u32 @0，Status u32 @4（0 = IP_SUCCESS）
				from := *(*uint32)(unsafe.Pointer(&r.buf[0]))
				status := *(*uint32)(unsafe.Pointer(&r.buf[4]))
				if n > 0 && status == 0 && uintptr(from) == addr && rtt <= Timeout {
					t.rtt[k] = float64(rtt.Microseconds()) / 1000
				}
			} else {
				icmp6Parse.Call(uintptr(unsafe.Pointer(&r.buf[0])), replySize) // 按文档先解析；结果直接读缓冲（失败时它返回 0）
				t.rtt[k] = echo6Result(r.buf[:], t.ip, rtt)
			}
			p.put(r)
		}()
	})
	wg.Wait()
	if !ok || ctx.Err() != nil {
		return nil
	}
	return results(ts)
}
