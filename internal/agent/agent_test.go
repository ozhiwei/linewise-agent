package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"linewise/internal/wire"
)

const tok = "test-token-0123456789"

// 中心不在 → 缓冲攒着 → 中心恢复 → 补传 → 统计接口算对。

// 同一探测方式上一轮没测完时跳过新一轮；不同方式互不影响。

func TestStartRoundSkipsOverlap(t *testing.T) {
	release := make(chan struct{})
	block := func(ctx context.Context, hosts []string, start time.Time) map[string][]float64 { <-release; return nil }
	a, err := newAgent(Config{Spool: t.TempDir(), Ping: map[string]PingFunc{wire.ICMP: block, wire.TCP: block}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.setProbes([]wire.Probe{{Kind: wire.ICMP, Host: "192.0.2.1"}, {Kind: wire.TCP, Host: "192.0.2.1"}})
	ctx := context.Background()
	now := time.Now()
	if !a.startRound(ctx, wire.ICMP, now) || !a.startRound(ctx, wire.TCP, now) {
		t.Fatal("first rounds should start")
	}
	if a.startRound(ctx, wire.ICMP, now.Add(time.Minute)) {
		t.Fatal("overlapping round should be skipped")
	}
	close(release)
	for deadline := time.Now().Add(time.Second); ; {
		a.mu.Lock()
		idle := !a.busy[wire.ICMP]
		a.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("round did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !a.startRound(ctx, wire.ICMP, now.Add(2*time.Minute)) {
		t.Fatal("round should start after previous finished")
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
	ping := func(ctx context.Context, hosts []string, start time.Time) map[string][]float64 {
		out := map[string][]float64{}
		for _, h := range hosts {
			out[h] = []float64{50}
		}
		return out
	}
	spool := t.TempDir()
	now := time.Now().Truncate(time.Minute)
	writeGz(filepath.Join(spool, fmt.Sprintf("%d-%s.json.gz", now.Add(-time.Hour).Unix(), wire.ICMP)), []wire.Round{{Kind: wire.ICMP, Host: "x", TS: now.Add(-time.Hour).Unix()}}) // 上次启动留下的
	a, err := newAgent(Config{Server: ts.URL, Token: tok, Spool: spool, Ping: map[string]PingFunc{wire.ICMP: ping}}, ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	a.setProbes([]wire.Probe{{Kind: wire.ICMP, Host: "192.0.2.1"}, {Kind: wire.ICMP, Host: "192.0.2.2"}})
	ctx := context.Background()
	a.round(ctx, wire.ICMP, now.Add(-keep-time.Hour)) // 放太久
	a.round(ctx, wire.ICMP, now.Add(-2*time.Minute))  // 文件会损坏
	os.WriteFile(filepath.Join(spool, fmt.Sprintf("%d-%s.json.gz", now.Add(-2*time.Minute).Unix(), wire.ICMP)), []byte("bad"), 0o644)
	a.round(ctx, wire.ICMP, now.Add(-time.Minute))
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
