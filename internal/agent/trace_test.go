package agent

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"linewise/internal/wire"
)

// scripted 按调用顺序返回线路：第 k 次调用的时间 = 1000 + 100k。

type scripted struct {
	mu    sync.Mutex
	lines [][]string
	calls []string
	at    []time.Time
}

func (s *scripted) trace(_ context.Context, host string) (wire.Route, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := len(s.calls)
	s.calls, s.at = append(s.calls, host), append(s.at, time.Now())
	if k >= len(s.lines) {
		k = len(s.lines) - 1
	}
	ip := host
	r := wire.Route{T: int64(1000 + 100*len(s.calls)), IP: ip, Line: s.lines[k]}
	for _, as := range s.lines[k] {
		r.Hops = append(r.Hops, wire.Hop{IP: "203.0.113.1", AS: "AS" + as, RTT: 20})
	}
	r.Hops = append(r.Hops, wire.Hop{IP: ip, RTT: 30})
	return r, nil
}

// 线路变了要复测确认才上报；记录时间用第一次发现的时间，Prev = 之前最近一次追踪成功的时间；重启后接着上次的线路比较。

// 一轮里的目标在间隔内均匀错开，同一个 host 不同探测方式只追踪一次。

func TestTraceLoopSpreadsHosts(t *testing.T) {
	fake := &scripted{lines: [][]string{{"4837"}}}
	every := 400 * time.Millisecond
	a, err := newAgent(Config{Spool: t.TempDir(), Trace: fake.trace, TraceEvery: every}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.setTargets(wire.DefaultCadence, []wire.Probe{{Kind: wire.ICMP, Host: "h1"}, {Kind: wire.TCP, Host: "h1"}, {Kind: wire.ICMP, Host: "h2"},
		{Kind: wire.ICMP, Host: "h3"}, {Kind: wire.ICMP, Host: "h4"}})
	ctx, cancel := context.WithTimeout(context.Background(), every+every/2-50*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	a.traceLoop(ctx)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if want := []string{"h1", "h2", "h3", "h4", "h1", "h2"}; !slices.Equal(fake.calls, want) {
		t.Fatalf("calls = %v", fake.calls)
	}
	for i, at := range fake.at {
		d := at.Sub(t0) - time.Duration(i)*every/4
		if d < 0 || d > 60*time.Millisecond {
			t.Errorf("第 %d 次追踪在 %v，应在 %v", i, at.Sub(t0), time.Duration(i)*every/4)
		}
	}
}
