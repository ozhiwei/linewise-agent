// Package agent 是探测点：每分钟测一轮，结果先写本地缓冲目录，再推送到中心（见 ADR-0004）。
package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"linewise/internal/wire"
)

const (
	batchFiles = 60                 // 一次推送最多几轮（补传时一次 1 小时）
	keep       = 7 * 24 * time.Hour // 缓冲最多留多久，防止中心长期不在时占满磁盘
)

// PingFunc 测一轮：返回每个 host 按发送顺序的延迟（毫秒，-1 = 丢失）。
type PingFunc func(ctx context.Context, hosts []string, start time.Time) map[string][]float64

type Config struct {
	Server string // 中心地址，如 https://linewise.example.com
	Token  string
	Spool  string              // 本地缓冲目录
	Ping   map[string]PingFunc // 各探测方式（wire.ICMP、wire.TCP）怎么测一轮
	Trace  TraceFunc           // 线路追踪（trace.go）；nil = 不追踪
	// TraceEvery 是线路追踪的间隔，0 = wire.TraceEvery
	TraceEvery time.Duration
}

type agent struct {
	Config
	client *http.Client
	kick   chan struct{}
	mu     sync.Mutex
	probes []wire.Probe
	busy   map[string]bool // 哪些探测方式的一轮还没测完
	st     Status
	mine   map[string]int64 // 本次启动写的轮缓冲文件名 → 里面的轮数，推出去或丢弃时据此计数

	traceSt map[string]*traceState // 只在 traceLoop 里用
}

func newAgent(c Config, client *http.Client) (*agent, error) {
	if err := os.MkdirAll(c.Spool, 0o755); err != nil {
		return nil, err
	}
	a := &agent{Config: c, client: client, kick: make(chan struct{}, 1), busy: map[string]bool{}, mine: map[string]int64{},
		st: Status{Started: time.Now()}}
	a.loadCachedTargets()
	a.loadTraceState()
	return a, nil
}

func Run(ctx context.Context, c Config) error {
	a, err := newAgent(c, &http.Client{Timeout: 30 * time.Second})
	if err != nil {
		return err
	}
	a.refreshTargets(ctx)
	a.saveStatus()
	go a.sendLoop(ctx)
	if a.Trace != nil {
		go a.traceLoop(ctx)
	}
	for {
		next := time.Now().Truncate(time.Minute).Add(time.Minute)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Until(next)):
		}
		for kind := range a.Ping {
			a.startRound(ctx, kind, next)
		}
		a.logStatus()
		a.refreshTargets(ctx) // 给下一轮用
	}
}

// startRound 在后台测一轮；同一探测方式的上一轮还没测完就跳过这一轮（不让两轮重叠抢时间表）。
func (a *agent) startRound(ctx context.Context, kind string, start time.Time) bool {
	a.mu.Lock()
	if a.busy[kind] {
		a.mu.Unlock()
		slog.Warn("上一轮还没测完，跳过这一轮", "kind", kind, "round", start.Format("15:04"))
		return false
	}
	a.busy[kind] = true
	a.mu.Unlock()
	go func() {
		a.round(ctx, kind, start)
		a.mu.Lock()
		a.busy[kind] = false
		a.mu.Unlock()
	}()
	return true
}

func (a *agent) req(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(a.Server, "/")+path, body)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+a.Token)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Content-Encoding", "gzip")
	}
	resp, err := a.client.Do(r)
	if err == nil && resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		resp.Body.Close()
		err = fmt.Errorf("%s %s: %s %s", method, path, resp.Status, strings.TrimSpace(string(b)))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			err = fmt.Errorf("%w（%v）", ErrTokenRejected, err)
		}
		return nil, err
	}
	return resp, err
}

// ErrTokenRejected：中心明确拒绝了 token（不对或已失效）；连不上中心等其他错误不是它。
var ErrTokenRejected = errors.New("中心不认这个 token")

// 目标列表从中心拉；拉不到就用上次的（也存在缓冲目录里，探测点重启时中心不在也能照常测）。
func (a *agent) refreshTargets(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := a.req(ctx, "GET", "/api/agent/targets", nil)
	if err != nil {
		slog.Warn("拉取目标失败，沿用上次的", "targets", len(a.current()), "err", err)
		return
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	var ps []wire.Probe
	if err == nil {
		err = json.Unmarshal(b, &ps)
	}
	if err != nil {
		slog.Warn("目标列表格式错误", "err", err)
		return
	}
	a.setProbes(ps)
	writeAtomic(filepath.Join(a.Spool, "targets.json"), b)
}

func (a *agent) loadCachedTargets() {
	b, err := os.ReadFile(filepath.Join(a.Spool, "targets.json"))
	var ps []wire.Probe
	if err == nil && json.Unmarshal(b, &ps) == nil {
		a.setProbes(ps)
	}
}

// setProbes 换目标列表，并更新状态里各探测方式的目标数（只算这个探测点会测的方式）。
func (a *agent) setProbes(ps []wire.Probe) {
	n := map[string]int{}
	for kind := range a.Ping {
		n[kind] = 0
	}
	for _, p := range ps {
		if _, ok := n[p.Kind]; ok {
			n[p.Kind]++
		}
	}
	a.mu.Lock()
	a.probes, a.st.Targets = ps, n
	a.mu.Unlock()
}

func (a *agent) current() []wire.Probe {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.probes
}

func (a *agent) round(ctx context.Context, kind string, start time.Time) {
	var hosts []string
	for _, p := range a.current() {
		if p.Kind == kind {
			hosts = append(hosts, p.Host)
		}
	}
	if len(hosts) == 0 {
		return
	}
	res := a.Ping[kind](ctx, hosts, start)
	if ctx.Err() != nil {
		return
	}
	rs := make([]wire.Round, 0, len(res))
	for _, h := range hosts {
		r, ok := res[h]
		if !ok {
			continue
		}
		rs = append(rs, wire.Round{Kind: kind, Host: h, TS: start.Unix(), RTT: r})
		lost := 0
		for _, v := range r {
			if v < 0 {
				lost++
			}
		}
		slog.Debug("一轮结果", "kind", kind, "host", h, "lost", lost)
	}
	if n := len(hosts) - len(rs); n > 0 {
		slog.Warn("有目标这一轮没有结果（解析失败，-log-level debug 看是哪些）", "kind", kind, "count", n)
	}
	if len(rs) == 0 {
		return
	}
	name := fmt.Sprintf("%d-%s.json.gz", start.Unix(), kind)
	a.update(func(s *Status) { // 先登记再写文件，免得推送先读到它时还没登记
		if start.After(s.LastRound) {
			s.LastRound = start
		}
		s.Measured += int64(len(rs))
		a.mine[name] = int64(len(rs))
	})
	if err := writeGz(filepath.Join(a.Spool, name), rs); err != nil {
		slog.Error("写缓冲失败，这一轮丢弃", "err", err)
		a.dropped(name)
		return
	}
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// writeGz 把 v 以 gzip 压缩的 JSON 原子写入 path（目录不在就建）。
func writeGz(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	json.NewEncoder(zw).Encode(v)
	zw.Close()
	return writeAtomic(path, buf.Bytes())
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// 缓冲文件名以时间开头（轮 = 轮开始时间，线路 = 写入时间），按时间顺序推送；中心按 (探测点, 方式, host, 时间) 覆盖写入，重复推送无害。
// 放太久的删掉，删之前交给 drop（可以是 nil）。
func spooled(dir string, drop func(f string)) []string {
	fs, _ := filepath.Glob(filepath.Join(dir, "*.json.gz"))
	sort.Strings(fs)
	var out []string
	for _, f := range fs {
		ts, err := strconv.ParseInt(strings.SplitN(filepath.Base(f), "-", 2)[0], 10, 64)
		if err != nil {
			continue
		}
		if time.Since(time.Unix(ts, 0)) > keep {
			slog.Warn("缓冲太久没推出去，丢弃", "keep", keep, "file", filepath.Base(f))
			if drop != nil {
				drop(f)
			}
			os.Remove(f)
			continue
		}
		out = append(out, f)
	}
	return out
}

func (a *agent) sendLoop(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		for {
			n, err := a.sendBatch(ctx)
			if err != nil {
				if ctx.Err() == nil {
					a.update(func(s *Status) { s.PushErr = err.Error() })
					slog.Warn("推送失败，稍后重试", "err", err)
				}
				break
			}
			if n < batchFiles {
				break
			}
		}
		if err := a.sendTraces(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("推送线路失败，稍后重试", "err", err)
		}
		a.saveStatus()
		select {
		case <-ctx.Done():
			return
		case <-a.kick:
		case <-tick.C:
		}
	}
}

func (a *agent) sendBatch(ctx context.Context) (int, error) {
	fs := spooled(a.Spool, a.dropped)
	if len(fs) > batchFiles {
		fs = fs[:batchFiles]
	}
	if len(fs) == 0 {
		a.update(func(s *Status) { s.PushErr = "" })
		return 0, nil
	}
	var all []wire.Round
	var read []string
	for _, f := range fs {
		rs, err := readGz[wire.Round](f)
		if err != nil {
			slog.Warn("缓冲文件损坏，丢弃", "file", filepath.Base(f), "err", err)
			a.dropped(f)
			os.Remove(f)
			continue
		}
		all = append(all, rs...)
		read = append(read, f)
	}
	resp, err := a.req(ctx, "POST", "/api/agent/rounds", gzBody(all))
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	for _, f := range read {
		os.Remove(f)
	}
	a.update(func(s *Status) {
		for _, f := range read {
			s.Sent += a.settle(f)
		}
		s.LastPush, s.PushErr = time.Now(), ""
	})
	slog.Debug("推送成功", "files", len(fs), "rounds", len(all))
	return len(fs), nil
}

// dropped 记下轮缓冲文件 f 被丢弃（本次启动写的才计数）。
func (a *agent) dropped(f string) {
	a.update(func(s *Status) { s.Dropped += a.settle(f) })
}

// settle 返回 f 里本次启动测的轮数并不再跟踪它；上次启动留下的文件返回 0。调用方持有 a.mu。
func (a *agent) settle(f string) int64 {
	n := a.mine[filepath.Base(f)]
	delete(a.mine, filepath.Base(f))
	return n
}

// sendTraces 推送缓冲里的线路追踪上报（traces/ 子目录）。
func (a *agent) sendTraces(ctx context.Context) error {
	fs := spooled(a.traceDir(), nil)
	if len(fs) > 500 {
		fs = fs[:500]
	}
	if len(fs) == 0 {
		return nil
	}
	var all []wire.Trace
	for _, f := range fs {
		ts, err := readGz[wire.Trace](f)
		if err != nil {
			os.Remove(f)
			continue
		}
		all = append(all, ts...)
	}
	resp, err := a.req(ctx, "POST", "/api/agent/traces", gzBody(all))
	if err != nil {
		return err
	}
	resp.Body.Close()
	for _, f := range fs {
		os.Remove(f)
	}
	return nil
}

func gzBody(v any) *bytes.Buffer {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	json.NewEncoder(zw).Encode(v)
	zw.Close()
	return &buf
}

func readGz[T any](f string) ([]T, error) {
	h, err := os.Open(f)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	zr, err := gzip.NewReader(h)
	if err != nil {
		return nil, err
	}
	var rs []T
	return rs, json.NewDecoder(zr).Decode(&rs)
}

// Check 用 server 和 token 拉一次目标列表，返回目标数；菜单用它确认 token 对不对。token 被拒时 errors.Is(err, ErrTokenRejected)。
func Check(ctx context.Context, server, token string) (int, error) {
	a := &agent{Config: Config{Server: server, Token: token}, client: &http.Client{Timeout: 15 * time.Second}}
	resp, err := a.req(ctx, "GET", "/api/agent/targets", nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var ps []wire.Probe
	if err := json.NewDecoder(resp.Body).Decode(&ps); err != nil {
		return 0, fmt.Errorf("目标列表格式错误: %w", err)
	}
	return len(ps), nil
}
