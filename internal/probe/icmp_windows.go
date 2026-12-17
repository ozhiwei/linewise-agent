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

// Windows 上用系统 ping 接口 IcmpSendEcho2（ping.exe 用的就是它），ICMP ID 和回包分发都由系统管（ADR-0006）。
// 不需要管理员权限。延迟自己计时（系统返回的 RoundTripTime 只精确到 1ms）。
var (
	iphlpapi    = windows.NewLazySystemDLL("iphlpapi.dll")
	icmpCreate  = iphlpapi.NewProc("IcmpCreateFile")
	icmpSend2   = iphlpapi.NewProc("IcmpSendEcho2")
	icmpParse   = iphlpapi.NewProc("IcmpParseReplies")
	payload     = make([]byte, 56)
	errNoHandle = uintptr(windows.InvalidHandle)
)

// 回包缓冲：ICMP_ECHO_REPLY（64 位 40 字节）+ 数据 + 8 字节 ICMP 错误余量 + IO_STATUS_BLOCK，取整留足。
const replySize = 256

type Pinger struct {
	h    uintptr
	pool chan *echoReq // 用完的请求（事件 + 回包缓冲）留着复用
}

type echoReq struct {
	ev  windows.Handle
	buf [replySize]byte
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

func (p *Pinger) get() (*echoReq, error) {
	select {
	case r := <-p.pool:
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
		a := t.ip.As4()
		addr := uint32(a[0]) | uint32(a[1])<<8 | uint32(a[2])<<16 | uint32(a[3])<<24 // IPAddr：网络字节序
		sent := time.Now()
		ret, _, e := icmpSend2.Call(p.h, uintptr(r.ev), 0, 0, uintptr(addr),
			uintptr(unsafe.Pointer(&payload[0])), uintptr(len(payload)), 0,
			uintptr(unsafe.Pointer(&r.buf[0])), replySize, uintptr(Timeout/time.Millisecond))
		if ret == 0 && e != windows.ERROR_IO_PENDING { // 当场失败（如本机网络断了）：算丢失
			p.put(r)
			return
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
			n, _, _ := icmpParse.Call(uintptr(unsafe.Pointer(&r.buf[0])), replySize)
			// ICMP_ECHO_REPLY：Address u32 @0，Status u32 @4（0 = IP_SUCCESS）
			from := *(*uint32)(unsafe.Pointer(&r.buf[0]))
			status := *(*uint32)(unsafe.Pointer(&r.buf[4]))
			if n > 0 && status == 0 && from == addr && rtt <= Timeout {
				t.rtt[k] = float64(rtt.Microseconds()) / 1000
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
