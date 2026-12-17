package agent

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"linewise/internal/wire"
)

// Status 是探测点的运行状态：每轮测完和每次推送后写进缓冲目录的 status.json，`linewise-agent status` 读它。
type Status struct {
	Started   time.Time      `json:"started"`
	Updated   time.Time      `json:"updated"` // 探测点在运行就至少每 30 秒更新一次
	Targets   map[string]int `json:"targets"` // 各探测方式的目标数
	Cadence   wire.Cadence   `json:"cadence,omitzero"`
	LastRound time.Time      `json:"last_round"` // 最近一轮的开始时间
	// 本次启动以来测的轮，按去向分：已上报（中心收下）、丢弃（缓冲放太久或文件损坏），其余待上报（见 Unsent）。
	// 上次启动留在缓冲里的轮不算在内。
	Measured int64     `json:"measured"`
	Sent     int64     `json:"sent"`
	Dropped  int64     `json:"dropped"`
	LastPush time.Time `json:"last_push"` // 本次启动以来上次推送成功的时间
	PushErr  string    `json:"push_err"`  // 上次推送失败的原因，成功后清空
	Pending  int       `json:"pending"`   // 缓冲里还没推出去的分钟数
	Oldest   time.Time `json:"oldest"`    // 其中最早的一分钟
}

const statusFile = "status.json"

func (a *agent) update(f func(*Status)) {
	a.mu.Lock()
	f(&a.st)
	a.mu.Unlock()
}

func (a *agent) saveStatus() {
	minutes := map[int64]bool{}
	for _, f := range spooled(a.Spool, a.dropped) {
		ts, _ := strconv.ParseInt(strings.SplitN(filepath.Base(f), "-", 2)[0], 10, 64)
		minutes[ts] = true
	}
	var oldest time.Time
	for ts := range minutes {
		if t := time.Unix(ts, 0); oldest.IsZero() || t.Before(oldest) {
			oldest = t
		}
	}
	a.mu.Lock()
	a.st.Updated, a.st.Pending, a.st.Oldest = time.Now(), len(minutes), oldest
	b, _ := json.MarshalIndent(a.st, "", "  ")
	a.mu.Unlock()
	if err := writeAtomic(filepath.Join(a.Spool, statusFile), b); err != nil {
		slog.Warn(Tr("写状态文件失败", "failed to write status file"), "err", err)
	}
}

// logStatus 每分钟打一行状态日志，盯着窗口或 docker logs 就能看到数字在涨。
func (a *agent) logStatus() {
	a.mu.Lock()
	s := a.st
	a.mu.Unlock()
	if IsEnglish() {
		slog.Info("status", "targets", s.targets(), "last_round", clock(s.LastRound),
			"measured", s.Measured, "sent", s.Sent, "unsent", s.Unsent(), "dropped", s.Dropped, "failure_rate", FailRate(s.Dropped, s.Measured),
			"pending_mins", s.Pending, "last_push", clock(s.LastPush))
		return
	}
	slog.Info("状态", "目标", s.targets(), "最近一轮", clock(s.LastRound),
		"本次启动测了", s.Measured, "已上报", s.Sent, "待上报", s.Unsent(), "丢弃", s.Dropped, "失败率", FailRate(s.Dropped, s.Measured),
		"缓冲待上报分钟", s.Pending, "上次上报", clock(s.LastPush))
}

// ReadStatus 读缓冲目录里的状态文件。
func ReadStatus(spool string) (Status, error) {
	var s Status
	b, err := os.ReadFile(filepath.Join(spool, statusFile))
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	return s, err
}

// Report 把状态翻译成给人看的几行字；ok = 探测点在运行、在测、推送正常。
func (s Status) Report(now time.Time) (text string, ok bool) {
	en := IsEnglish()
	var b strings.Builder
	ok = true
	bad := func(format string, a ...any) { ok = false; fmt.Fprintf(&b, "  ⚠ "+format+"\n", a...) }
	ago := func(t time.Time) string {
		if en {
			return now.Sub(t).Round(time.Second).String() + " ago"
		}
		return now.Sub(t).Round(time.Second).String() + "前"
	}
	if now.Sub(s.Updated) > 2*time.Minute {
		if en {
			fmt.Fprintf(&b, "Agent: not running (last updated %s, %s)\n", s.Updated.Format("01-02 15:04"), ago(s.Updated))
		} else {
			fmt.Fprintf(&b, "探测点：没有在运行（状态最后更新于 %s，%s）\n", s.Updated.Format("01-02 15:04"), ago(s.Updated))
		}
		ok = false
	} else {
		if en {
			fmt.Fprintf(&b, "Agent: running (started %s)\n", s.Started.Format("01-02 15:04"))
		} else {
			fmt.Fprintf(&b, "探测点：在运行（%s 启动）\n", s.Started.Format("01-02 15:04"))
		}
	}
	if en {
		fmt.Fprintf(&b, "Probing: %s, last round %s\n", s.targets(), clock(s.LastRound))
	} else {
		fmt.Fprintf(&b, "测量：目标 %s，最近一轮 %s\n", s.targets(), clock(s.LastRound))
	}
	total := 0
	for _, n := range s.Targets {
		total += n
	}
	stale := 3 * time.Minute
	if s.Cadence.Step > 0 {
		if d := 3 * time.Duration(s.Cadence.Step) * time.Second; d > stale {
			stale = d
		}
	}
	switch {
	case total == 0:
		bad("%s", Tr("目标列表为空：还没从中心拉到目标，检查中心地址和 token", "target list is empty: could not fetch targets from server; check server URL and token"))
	case s.LastRound.IsZero() && now.Sub(s.Started) < stale:
		b.WriteString(Tr("  刚启动，等第一轮测完\n", "  Just started; waiting for the first round to finish\n"))
	case now.Sub(s.LastRound) > stale:
		if en {
			bad("no round completed in over %d minutes", int(stale/time.Minute))
		} else {
			bad("超过 %d 分钟没有测完一轮", int(stale/time.Minute))
		}
	}
	if en {
		fmt.Fprintf(&b, "Since start: %s\n", s.Rounds(func(s string) string { return s }))
		fmt.Fprintf(&b, "Upload: last succeeded %s\n", clock(s.LastPush))
	} else {
		fmt.Fprintf(&b, "本次启动：%s\n", s.Rounds(func(s string) string { return s }))
		fmt.Fprintf(&b, "上报：上次成功 %s\n", clock(s.LastPush))
	}
	if s.PushErr != "" {
		bad("%s%s", Tr("最近一次推送失败：", "last upload failed: "), s.PushErr)
	}
	if s.Pending == 0 {
		b.WriteString(Tr("本地缓存：没有待上报的数据\n", "Local spool: no pending data\n"))
	} else if en {
		fmt.Fprintf(&b, "Local spool: %d min of data pending (oldest %s); will auto-retry when server is reachable (kept up to %d days)\n", s.Pending, s.Oldest.Format("01-02 15:04"), int(keep.Hours()/24))
	} else {
		fmt.Fprintf(&b, "本地缓存：%d 分钟的数据待上报（最早 %s），中心恢复后自动补传，最多存 %d 天\n", s.Pending, s.Oldest.Format("01-02 15:04"), int(keep.Hours()/24))
	}
	return b.String(), ok
}

func (s Status) targets() string {
	if len(s.Targets) == 0 {
		return Tr("无", "none")
	}
	var ks []string
	for k, n := range s.Targets {
		if IsEnglish() {
			ks = append(ks, fmt.Sprintf("%d %s", n, k))
		} else {
			ks = append(ks, fmt.Sprintf("%s %d 个", k, n))
		}
	}
	sort.Strings(ks)
	return strings.Join(ks, Tr("、", ", "))
}

func clock(t time.Time) string {
	if t.IsZero() {
		return Tr("还没有", "none yet")
	}
	return t.Format("01-02 15:04:05")
}

// FailRate 是失败率 = 丢弃 ÷ 测量轮数，写成百分比：保留两位小数、去掉末尾的 0；有丢弃但不到 0.01% 写成 <0.01%，没测或没丢是 0%。
func FailRate(dropped, measured int64) string {
	if dropped <= 0 || measured <= 0 {
		return "0%"
	}
	p := float64(dropped) * 100 / float64(measured)
	if p < 0.005 {
		return "<0.01%"
	}
	s := strings.TrimRight(strings.TrimRight(strconv.FormatFloat(p, 'f', 2, 64), "0"), ".")
	return s + "%"
}

// Unsent 是本次启动以来测了、还在缓冲里等着上报的轮数；推送失败后重试补上的轮在补上前算在这里。
func (s Status) Unsent() int64 { return s.Measured - s.Sent - s.Dropped }

// Rounds 是“本次启动以来”的一行：测了几轮、已上报、待上报、丢弃、失败率；有丢弃时丢弃数和失败率用 mark 标出（菜单标红）。
func (s Status) Rounds(mark func(string) string) string {
	if s.Measured == 0 {
		return Tr("还没测完一轮", "no rounds completed yet")
	}
	dropped, rate := thousands(s.Dropped), FailRate(s.Dropped, s.Measured)
	if s.Dropped > 0 {
		dropped, rate = mark(dropped), mark(rate)
	}
	if IsEnglish() {
		return fmt.Sprintf("%s measured: %s reported, %s pending, %s dropped (failure rate %s)",
			thousands(s.Measured), thousands(s.Sent), thousands(s.Unsent()), dropped, rate)
	}
	return fmt.Sprintf("测了 %s 轮：已上报 %s，待上报 %s，丢弃 %s（失败率 %s）",
		thousands(s.Measured), thousands(s.Sent), thousands(s.Unsent()), dropped, rate)
}

// thousands 把 18240 写成 18,240。
func thousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
