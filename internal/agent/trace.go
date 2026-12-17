package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"linewise/internal/route"
	"linewise/internal/wire"
)

// TraceFunc 追踪一次去程，返回带线路的记录（T = 追踪时间）。
type TraceFunc func(ctx context.Context, host string) (wire.Route, error)

// traceState 是一个 host 上次上报的线路和最近一次追踪成功的时间，存在缓冲目录的 trace-state.json，重启后接着比较。
type traceState struct {
	Route *wire.Route `json:"route"`
	OK    int64       `json:"ok"`
}

func (a *agent) traceDir() string       { return filepath.Join(a.Spool, "traces") }
func (a *agent) traceStateFile() string { return filepath.Join(a.Spool, "trace-state.json") }

func (a *agent) loadTraceState() {
	a.traceSt = map[string]*traceState{}
	if b, err := os.ReadFile(a.traceStateFile()); err == nil {
		json.Unmarshal(b, &a.traceSt)
	}
}

// traceHosts 是要追踪的 host（不分探测方式，同一个 host 只追踪一次）。
func (a *agent) traceHosts() []string {
	var hs []string
	seen := map[string]bool{}
	for _, p := range a.current() {
		if !seen[p.Host] {
			seen[p.Host] = true
			hs = append(hs, p.Host)
		}
	}
	return hs
}

// traceLoop 每 TraceEvery 一轮，一轮里的 host 在这段时间内均匀错开；线路变了的复测在半个间隔后（最多 1 分钟）。
func (a *agent) traceLoop(ctx context.Context) {
	every := a.TraceEvery
	if every == 0 {
		every = wire.TraceEvery * time.Second
	}
	for {
		start := time.Now()
		hosts := a.traceHosts()
		if len(hosts) == 0 {
			if !sleepUntil(ctx, start.Add(time.Minute)) {
				return
			}
			continue
		}
		keep := map[string]bool{}
		for _, h := range hosts {
			keep[h] = true
		}
		for h := range a.traceSt {
			if !keep[h] {
				delete(a.traceSt, h)
			}
		}
		gap := every / time.Duration(len(hosts))
		for i, h := range hosts {
			if !sleepUntil(ctx, start.Add(time.Duration(i)*gap)) {
				return
			}
			a.traceOne(ctx, h, min(gap/2, time.Minute))
		}
		if !sleepUntil(ctx, start.Add(every)) {
			return
		}
	}
}

// traceOne 追踪一个 host，按 trace.pl 的规则决定上报什么（见 internal/route）：
// 同一线路只报追踪成功（更完整时补全上次那条，时间不变）；线路变了等 retestAfter 后复测，复测仍变才报新线路。
func (a *agent) traceOne(ctx context.Context, host string, retestAfter time.Duration) {
	r, err := a.Trace(ctx, host)
	if err != nil {
		slog.Debug(Tr("线路追踪失败", "route trace failed"), "host", host, "err", err)
		return
	}
	st := a.traceSt[host]
	if st == nil {
		st = &traceState{}
		a.traceSt[host] = st
	}
	rep := wire.Trace{Host: host, OK: r.T}
	switch {
	case st.Route == nil:
		rep.Route = &r
	case route.Same(*st.Route, r):
		if route.Fuller(*st.Route, r) {
			r.T, r.Prev = st.Route.T, st.Route.Prev
			rep.Route = &r
		}
	default:
		if !sleepUntil(ctx, time.Now().Add(retestAfter)) {
			return
		}
		again, err := a.Trace(ctx, host)
		if err != nil {
			break // 复测失败：不算换线
		}
		rep.OK = again.T
		if !route.Same(*st.Route, again) {
			again.T, again.Prev = r.T, st.OK
			rep.Route = &again
		}
	}
	if rep.Route != nil {
		st.Route = rep.Route
	}
	st.OK = rep.OK
	if b, err := json.Marshal(a.traceSt); err == nil {
		writeAtomic(a.traceStateFile(), b)
	}
	if err := writeGz(filepath.Join(a.traceDir(), fmt.Sprintf("%d-%d.json.gz", time.Now().Unix(), time.Now().UnixNano())), []wire.Trace{rep}); err != nil {
		slog.Error(Tr("写线路缓冲失败", "failed to write route trace spool"), "err", err)
	}
}

func sleepUntil(ctx context.Context, t time.Time) bool {
	tm := time.NewTimer(time.Until(t))
	defer tm.Stop()
	select {
	case <-tm.C:
		return true
	case <-ctx.Done():
		return false
	}
}
