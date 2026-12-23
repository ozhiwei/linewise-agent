package probe

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// fakeNet 模拟一条路径：第 ttl 跳（从 1 起）是 path[ttl-1]（"" = 不回应），超过路径长度的由目标回应（destUp 时）；
// drop[ttl] = 这一跳只回第一个包。
type fakeNet struct {
	path   []string
	dest   string
	destUp bool
	drop   map[int]bool

	mu    sync.Mutex
	sends map[int]int
	ch    chan hopReply
}

func (f *fakeNet) open(bool) (hopConn, error) {
	f.sends, f.ch = map[int]int{}, make(chan hopReply, 1000)
	return f, nil
}

func (f *fakeNet) send(ip netip.Addr, ttl, seq int) error {
	f.mu.Lock()
	f.sends[ttl]++
	n := f.sends[ttl]
	f.mu.Unlock()
	if ip.String() != f.dest || (f.drop[ttl] && n > 1) {
		return nil
	}
	from := f.dest
	if ttl <= len(f.path) {
		from = f.path[ttl-1]
	} else if !f.destUp {
		from = ""
	}
	if from != "" {
		f.ch <- hopReply{seq: seq, from: netip.MustParseAddr(from), at: time.Now().Add(5 * time.Millisecond)}
	}
	return nil
}

func (f *fakeNet) recv(deadline time.Time) (hopReply, bool) {
	select {
	case r := <-f.ch:
		return r, true
	case <-time.After(time.Until(deadline)):
		return hopReply{}, false
	}
}

func (f *fakeNet) close() {}

func testTracer(f *fakeNet) *Tracer {
	return &Tracer{open: f.open, gap: time.Millisecond, wait: 50 * time.Millisecond}
}

// addrs 是一套测试地址：内网两跳、一个中间路由器、目标、一个不回应的地址。追踪测试 IPv4、IPv6 各跑一遍。
type addrs struct{ lan1, lan2, mid, dest, other string }

var families = map[string]addrs{
	"IPv4": {"10.0.0.1", "10.0.0.2", "203.0.113.7", "198.51.100.9", "192.0.2.1"},
	"IPv6": {"fd00::1", "fe80::2", "2001:db8:7::1", "2001:db8:9::9", "2001:db8:1::1"},
}

func eachFamily(t *testing.T, f func(t *testing.T, a addrs)) {
	for name, a := range families {
		t.Run(name, func(t *testing.T) { f(t, a) })
	}
}

func TestTraceReachesTarget(t *testing.T) {
	eachFamily(t, func(t *testing.T, a addrs) {
		f := &fakeNet{path: []string{a.lan1, "", a.mid}, dest: a.dest, destUp: true}
		r, err := testTracer(f).Trace(context.Background(), a.dest)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{a.lan1, "", a.mid, a.dest}
		if len(r.Hops) != len(want) {
			t.Fatalf("hops = %+v", r.Hops)
		}
		for i, h := range r.Hops {
			if h.IP != want[i] {
				t.Fatalf("hop %d = %+v, want %s", i+1, h, want[i])
			}
			if (h.IP == "") != (h.RTT < 0) {
				t.Fatalf("hop %d: 有回应才有延迟: %+v", i+1, h)
			}
		}
		if r.IP != a.dest || r.T == 0 {
			t.Fatalf("route = %+v", r)
		}
		for ttl := 1; ttl <= 4; ttl++ {
			if f.sends[ttl] != 2 {
				t.Errorf("第 %d 跳发了 %d 个包，应为 2", ttl, f.sends[ttl])
			}
		}
		if f.sends[5] != 0 {
			t.Errorf("到达目标后不该再发更远的跳: %v", f.sends)
		}
	})
}

func TestTraceOneOfTwoAnsweredIsKnown(t *testing.T) {
	eachFamily(t, func(t *testing.T, a addrs) {
		f := &fakeNet{path: []string{a.lan1, a.lan2}, dest: a.dest, destUp: true, drop: map[int]bool{2: true}}
		r, err := testTracer(f).Trace(context.Background(), a.dest)
		if err != nil {
			t.Fatal(err)
		}
		if r.Hops[1].IP != a.lan2 {
			t.Fatalf("只回了一个包的跳也算知道: %+v", r.Hops)
		}
	})
}

func TestTraceTargetSilentStopsAtLastAnswer(t *testing.T) {
	eachFamily(t, func(t *testing.T, a addrs) {
		f := &fakeNet{path: []string{a.lan1, a.lan2, a.mid}, dest: a.dest}
		r, err := testTracer(f).Trace(context.Background(), a.dest)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Hops) != 3 || r.Hops[2].IP != a.mid {
			t.Fatalf("hops = %+v", r.Hops)
		}
		if f.sends[MaxTTL] != 1 || f.sends[4] != 1 || f.sends[3] != 2 {
			t.Fatalf("没到达目标：第一遍发到 %d 跳，第二遍只补到最后有回应的那跳: %v", MaxTTL, f.sends)
		}
	})
}

func TestTraceNoAnswerIsError(t *testing.T) {
	eachFamily(t, func(t *testing.T, a addrs) {
		f := &fakeNet{dest: a.dest}
		if _, err := testTracer(f).Trace(context.Background(), a.other); err == nil {
			t.Fatal("一跳都没回应应返回错误")
		}
	})
}
