package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linewise/internal/version"
	"linewise/internal/wire"
)

const tok = "test-token-0123456789"

// 同一探测方式上一轮没测完时，下一轮照常按时启动，允许相邻两轮重叠。
func TestStartRoundAllowsOverlap(t *testing.T) {
	release := make(chan struct{})
	started := make(chan time.Time, 4)
	done := make(chan time.Time, 4)
	block := func(ctx context.Context, hosts []string, start time.Time, c wire.Cadence) map[string][]float64 {
		started <- start
		<-release
		done <- start
		return nil
	}
	a, err := newAgent(Config{Spool: t.TempDir(), Ping: map[string]PingFunc{wire.ICMP: block, wire.TCP: block}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.setTargets(wire.DefaultCadence, []wire.Probe{{Kind: wire.ICMP, Host: "192.0.2.1"}, {Kind: wire.TCP, Host: "192.0.2.1"}})
	ctx := context.Background()
	now := time.Now().Truncate(time.Minute)

	a.startRound(ctx, wire.ICMP, now, wire.DefaultCadence)
	a.startRound(ctx, wire.ICMP, now.Add(time.Minute), wire.DefaultCadence)

	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("overlapping ICMP rounds should both start concurrently")
		}
	}
	close(release)
	for range 2 {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("overlapping rounds did not finish")
		}
	}
}

// 主循环按当前轮长对齐触发；拉到新节奏后等到在途轮发包窗口结束再按新轮长对齐生效；中心卡顿时不阻塞短轮长触发且不堆积刷新请求。
func TestRunLoopCadenceSwitchAndAsyncRefresh(t *testing.T) {
	var (
		mu             sync.Mutex
		curCadence     = wire.Cadence{Step: 60, Interval: 3, Count: 20}
		blockServer    = false
		unblockSrv     = make(chan struct{})
		releaseRefresh = make(chan struct{})
		inflight       atomic.Int32
		maxInflight    atomic.Int32
		srvCalls       atomic.Int32
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/targets" {
			w.WriteHeader(200)
			return
		}
		n := srvCalls.Add(1)
		cur := inflight.Add(1)
		for {
			prev := maxInflight.Load()
			if cur <= prev || maxInflight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inflight.Add(-1)

		if n == 2 {
			select {
			case <-releaseRefresh:
			case <-r.Context().Done():
				return
			}
		}
		mu.Lock()
		blk := blockServer
		cad := curCadence
		mu.Unlock()
		if blk {
			select {
			case <-unblockSrv:
			case <-r.Context().Done():
				return
			}
		}
		json.NewEncoder(w).Encode(wire.TargetsResp{
			Cadence: cad,
			Targets: []wire.Probe{{Kind: wire.ICMP, Host: "192.0.2.1"}},
		})
	}))
	defer ts.Close()
	defer close(unblockSrv)

	type pingCall struct {
		start time.Time
		cad   wire.Cadence
	}
	calls := make(chan pingCall, 8)
	holdFirst := make(chan struct{})
	var firstHeld atomic.Bool

	ping := func(ctx context.Context, hosts []string, start time.Time, c wire.Cadence) map[string][]float64 {
		calls <- pingCall{start: start, cad: c}
		if firstHeld.CompareAndSwap(false, true) {
			<-holdFirst // 第 1 轮故意卡住，验证第 2 轮照常重叠启动
		}
		return map[string][]float64{"192.0.2.1": make([]float64, c.Count)}
	}

	var clkMu sync.Mutex
	curNow := time.Unix(1_700_000_005, 0) // 00:00:05（相对于 60s 边界）
	type timerReq struct {
		d  time.Duration
		ch chan time.Time
	}
	timerCh := make(chan timerReq, 16)

	a, err := newAgent(Config{Server: ts.URL, Token: tok, Spool: t.TempDir(), Ping: map[string]PingFunc{wire.ICMP: ping}}, ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curNow
	}
	a.after = func(d time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		timerCh <- timerReq{d: d, ch: ch}
		return ch
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.run(ctx) }()

	// 启动后第 1 个定时器应对齐到 60s 边界（1700000040，因为 1700000005 / 60 * 60 + 60 = 1700000040，等待 35s）
	t1 := <-timerCh
	want1 := curNow.Truncate(60 * time.Second).Add(60 * time.Second)
	if t1.d != want1.Sub(curNow) {
		t.Fatalf("第 1 轮等待时长 = %v, want %v", t1.d, want1.Sub(curNow))
	}

	// 推进到 want1 触发第 1 轮，同时中心改节奏为 Step=10s
	mu.Lock()
	curCadence = wire.Cadence{Step: 10, Interval: 1, Count: 5}
	mu.Unlock()
	clkMu.Lock()
	curNow = want1
	clkMu.Unlock()
	t1.ch <- want1

	c1 := <-calls
	if !c1.start.Equal(want1) || c1.cad != (wire.Cadence{Step: 60, Interval: 3, Count: 20}) {
		t.Fatalf("第 1 轮 = %+v", c1)
	}

	// 先消费刷新前的旧 60s 定时器，再推进 1 秒并放行第 2 次刷新，确认 cadenceCh 重排后依然等到 want1+60s（剩 59s）
	tPre := <-timerCh
	if tPre.d != 60*time.Second {
		t.Fatalf("刷新前第 2 轮等待时长 = %v, want 60s", tPre.d)
	}
	clkMu.Lock()
	curNow = want1.Add(time.Second)
	clkMu.Unlock()
	close(releaseRefresh)

	t2 := <-timerCh
	if t2.d != 59*time.Second {
		t.Fatalf("改节奏 60s→10s 后第 2 轮等待时长 = %v, want 59s（等到第 1 轮窗口结束）", t2.d)
	}

	// 让中心卡住，验证后续 10s 轮不会被慢请求拖慢，且单飞不堆积
	mu.Lock()
	blockServer = true
	mu.Unlock()

	want2 := want1.Add(60 * time.Second)
	clkMu.Lock()
	curNow = want2
	clkMu.Unlock()
	t2.ch <- want2

	// 第 1 轮仍在 holdFirst 中阻塞，第 2 轮应立即重叠启动且使用新节奏
	c2 := <-calls
	if !c2.start.Equal(want2) || c2.cad != (wire.Cadence{Step: 10, Interval: 1, Count: 5}) {
		t.Fatalf("第 2 轮 = %+v", c2)
	}

	// 第 3 轮同样在中心卡住时准时触发（10s 后）
	t3 := <-timerCh
	if t3.d != 10*time.Second {
		t.Fatalf("第 3 轮等待时长 = %v, want 10s", t3.d)
	}
	want3 := want2.Add(10 * time.Second)
	clkMu.Lock()
	curNow = want3
	clkMu.Unlock()
	t3.ch <- want3

	c3 := <-calls
	if !c3.start.Equal(want3) || c3.cad != (wire.Cadence{Step: 10, Interval: 1, Count: 5}) {
		t.Fatalf("第 3 轮 = %+v", c3)
	}
	if maxInflight.Load() > 1 {
		t.Fatalf("异步刷新应单飞不堆积，最大并发请求数 = %d", maxInflight.Load())
	}

	cancel()
	close(holdFirst)
	if err := <-done; err != nil {
		t.Fatalf("run 返回错误: %v", err)
	}
}

// 缩短轮长（如 300s → 60s）时，下一轮必须等到在途轮的发包窗口（lastStart + prevStep）结束后再按新轮长对齐启动，
// 不得在 00:01 提前开跑导致与 300s 轮重叠发包或截断已有轮；尾包等待仍可与下一轮重叠。
func TestRunLoopShrinkStepWaitsForInFlightWindow(t *testing.T) {
	var (
		mu             sync.Mutex
		curCadence     = wire.Cadence{Step: 300, Interval: 5, Count: 10}
		releaseRefresh = make(chan struct{})
		srvCalls       atomic.Int32
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/targets" {
			w.WriteHeader(200)
			return
		}
		n := srvCalls.Add(1)
		if n == 2 {
			select {
			case <-releaseRefresh:
			case <-r.Context().Done():
				return
			}
		}
		mu.Lock()
		cad := curCadence
		mu.Unlock()
		json.NewEncoder(w).Encode(wire.TargetsResp{
			Cadence: cad,
			Targets: []wire.Probe{{Kind: wire.ICMP, Host: "192.0.2.1"}},
		})
	}))
	defer ts.Close()

	type pingCall struct {
		start time.Time
		cad   wire.Cadence
	}
	calls := make(chan pingCall, 8)
	holdFirst := make(chan struct{})
	var firstHeld atomic.Bool
	ping := func(ctx context.Context, hosts []string, start time.Time, c wire.Cadence) map[string][]float64 {
		calls <- pingCall{start: start, cad: c}
		if firstHeld.CompareAndSwap(false, true) {
			<-holdFirst // 模拟 300s 轮尾包 2s 等待越过 00:05
		}
		return map[string][]float64{"192.0.2.1": make([]float64, c.Count)}
	}

	var clkMu sync.Mutex
	base := time.Unix(1_796_860_800, 0) // 整点 00:00:00（同时对齐 300s 和 60s）
	curNow := base.Add(-10 * time.Second)
	type timerReq struct {
		d  time.Duration
		ch chan time.Time
	}
	timerCh := make(chan timerReq, 16)

	a, err := newAgent(Config{Server: ts.URL, Token: tok, Spool: t.TempDir(), Ping: map[string]PingFunc{wire.ICMP: ping}}, ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curNow
	}
	a.after = func(d time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		timerCh <- timerReq{d: d, ch: ch}
		return ch
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.run(ctx) }()

	// 第 1 轮在 base (00:00) 以 300s 节奏启动
	t1 := <-timerCh
	if t1.d != 10*time.Second {
		t.Fatalf("第 1 轮等待时长 = %v, want 10s", t1.d)
	}
	mu.Lock()
	curCadence = wire.Cadence{Step: 60, Interval: 3, Count: 20}
	mu.Unlock()
	clkMu.Lock()
	curNow = base
	clkMu.Unlock()
	t1.ch <- base

	c1 := <-calls
	if !c1.start.Equal(base) || c1.cad.Step != 300 {
		t.Fatalf("第 1 轮 = %+v, want start=%v step=300", c1, base)
	}

	// 刷新前主循环先排 300s 定时器；推进到 00:00:01 后放行第 2 次刷新（返回 60s），确认重排后依然等到 00:05（299s）而非 00:01（59s）
	tPre := <-timerCh
	if tPre.d != 300*time.Second {
		t.Fatalf("刷新前等待时长 = %v, want 300s", tPre.d)
	}
	clkMu.Lock()
	curNow = base.Add(time.Second)
	clkMu.Unlock()
	close(releaseRefresh)

	t2 := <-timerCh
	if t2.d != 299*time.Second {
		t.Fatalf("缩短轮长 300s→60s 时等待时长 = %v, want 299s（等到 00:05）", t2.d)
	}

	// 00:05 到达：第 1 轮仍在 holdFirst（模拟尾包等待），第 2 轮应按 60s 节奏准时启动
	want2 := base.Add(300 * time.Second)
	clkMu.Lock()
	curNow = want2
	clkMu.Unlock()
	t2.ch <- want2

	c2 := <-calls
	if !c2.start.Equal(want2) || c2.cad.Step != 60 {
		t.Fatalf("第 2 轮 = %+v, want start=%v step=60", c2, want2)
	}

	// 第 3 轮应正常按 60s 在 00:06 启动
	t3 := <-timerCh
	if t3.d != 60*time.Second {
		t.Fatalf("第 3 轮等待时长 = %v, want 60s", t3.d)
	}

	cancel()
	close(holdFirst)
	if err := <-done; err != nil {
		t.Fatalf("run 返回错误: %v", err)
	}
}

// 本次启动测的轮按去向计数：中心收下算已上报；放太久、文件损坏被丢算丢弃；推送失败的在补上前算待上报；上次启动留下的不算。

func TestRoundCounts(t *testing.T) {
	up := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up {
			http.Error(w, "down", 502)
		}
	}))
	defer ts.Close()
	ping := func(ctx context.Context, hosts []string, start time.Time, c wire.Cadence) map[string][]float64 {
		out := map[string][]float64{}
		for _, h := range hosts {
			out[h] = []float64{50}
		}
		return out
	}
	spool := t.TempDir()
	now := time.Now().Truncate(time.Minute)
	writeGz(filepath.Join(spool, fmt.Sprintf("%d-%s.json.gz", now.Add(-time.Hour).Unix(), wire.ICMP)), []wire.Round{{Kind: wire.ICMP, Host: "x", TS: now.Add(-time.Hour).Unix(), Step: wire.DefaultStep, Interval: wire.DefaultInterval, RTT: []float64{50}}}) // 上次启动留下的
	a, err := newAgent(Config{Server: ts.URL, Token: tok, Spool: spool, Ping: map[string]PingFunc{wire.ICMP: ping}}, ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	a.setTargets(wire.DefaultCadence, []wire.Probe{{Kind: wire.ICMP, Host: "192.0.2.1"}, {Kind: wire.ICMP, Host: "192.0.2.2"}})
	ctx := context.Background()
	a.round(ctx, wire.ICMP, now.Add(-keep-time.Hour), wire.DefaultCadence) // 放太久
	a.round(ctx, wire.ICMP, now.Add(-2*time.Minute), wire.DefaultCadence)  // 文件会损坏
	os.WriteFile(filepath.Join(spool, fmt.Sprintf("%d-%s.json.gz", now.Add(-2*time.Minute).Unix(), wire.ICMP)), []byte("bad"), 0o644)
	a.round(ctx, wire.ICMP, now.Add(-time.Minute), wire.DefaultCadence)
	if _, err := a.sendBatch(ctx); err == nil {
		t.Fatal("send should fail while center is down")
	}
	a.saveStatus()
	if st, _ := ReadStatus(spool); st.Measured != 6 || st.Sent != 0 || st.Dropped != 4 || st.Unsent() != 2 {
		t.Fatalf("while down: %+v", st)
	}
	up = true
	if _, err := a.sendBatch(ctx); err != nil {
		t.Fatal(err)
	}
	a.saveStatus()
	st, _ := ReadStatus(spool)
	if st.Measured != 6 || st.Sent != 2 || st.Dropped != 4 || st.Unsent() != 0 || st.LastPush.IsZero() {
		t.Fatalf("after resend: %+v", st)
	}
	if txt, _ := st.Report(time.Now()); !strings.Contains(txt, "本次启动：测了 6 轮：已上报 2，待上报 0，丢弃 4（失败率 66.67%）") {
		t.Fatalf("report:\n%s", txt)
	}
}

func TestReportNotRunning(t *testing.T) {
	now := time.Now()
	s := Status{Started: now.Add(-time.Hour), Updated: now.Add(-10 * time.Minute), Targets: map[string]int{wire.ICMP: 3}, LastRound: now.Add(-11 * time.Minute)}
	if txt, ok := s.Report(now); ok || !strings.Contains(txt, "没有在运行") {
		t.Fatalf("ok=%v\n%s", ok, txt)
	}
}

// 菜单靠 Check 区分“token 被拒”（要重新领取）和“连不上中心”（token 可能没问题）。

// 拉目标清单时带上探测点版本（中心按它决定是否下发 IPv6 目标）。
func TestTargetsRequestCarriesVersion(t *testing.T) {
	got := make(chan string, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get(wire.VersionHeader)
		json.NewEncoder(w).Encode(wire.TargetsResp{Cadence: wire.DefaultCadence, Targets: []wire.Probe{{Kind: wire.ICMP, Host: "192.0.2.1"}}})
	}))
	defer ts.Close()
	old := version.Version
	version.Version = "v0.2.0"
	defer func() { version.Version = old }()
	if _, err := Check(context.Background(), ts.URL, tok); err != nil {
		t.Fatal(err)
	}
	if v := <-got; v != "v0.2.0" {
		t.Fatalf("请求头 %s = %q，want v0.2.0", wire.VersionHeader, v)
	}
}
