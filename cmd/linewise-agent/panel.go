package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"linewise/internal/agent"
)

// 在终端里直接运行时不滚动输出日志：日志写进 linewise-data/linewise.log，窗口里原地刷新一个面板，
// 只显示探测点自己的状态（在不在测、上报了多少、本地积压多少）；测量结果去中心统计页看。

const maxWarns = 5

// warnTap 把警告以上的日志另外留一份最近几条，给面板显示。
type warnTap struct {
	slog.Handler
	mu    *sync.Mutex
	warns *[]string
}

func (t warnTap) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn || t.Handler.Enabled(ctx, l)
}

func (t warnTap) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		var b strings.Builder
		b.WriteString(r.Time.Format("15:04:05 ") + r.Message)
		r.Attrs(func(a slog.Attr) bool { b.WriteString(" " + a.String()); return true })
		t.mu.Lock()
		*t.warns = append(*t.warns, b.String())
		if len(*t.warns) > maxWarns {
			*t.warns = (*t.warns)[1:]
		}
		t.mu.Unlock()
	}
	if !t.Handler.Enabled(ctx, r.Level) {
		return nil
	}
	return t.Handler.Handle(ctx, r)
}

func (t warnTap) WithAttrs(as []slog.Attr) slog.Handler {
	return warnTap{t.Handler.WithAttrs(as), t.mu, t.warns}
}
func (t warnTap) WithGroup(n string) slog.Handler {
	return warnTap{t.Handler.WithGroup(n), t.mu, t.warns}
}

type panel struct {
	server, spool, logPath, stopHint string
	installHint                      []string
	started                          time.Time
	mu                               sync.Mutex
	warns                            []string
}

// installHintLines 生成 run 前台运行面板里的“装成后台服务”提示行（带当前命令路径与 token）。
func installHintLines(goos, prog, srv, tok string) []string {
	if prog == "" {
		prog = "linewise-agent"
	}
	prefix := ""
	if goos != "windows" {
		prefix = "sudo "
	}
	cmd := prefix + prog + " install"
	if srv != "" && srv != defaultServer {
		cmd += " -server " + srv
	}
	cmd += " -token " + tok
	return []string{
		agent.Tr("如需装成开机后台服务，按 Ctrl+C 停止后执行：", "To install as an auto-start service, press Ctrl+C and run:"),
		"  " + cmd,
	}
}

// runInteractive：stdout 是终端就用面板方式运行探测点，否则照常把日志打到 stderr。
func runInteractive(ctx context.Context, srv, tok, spool, level, stopHint string, installHint []string) error {
	if _, _, ok := termSize(); !ok || !enableVT() {
		if err := setLogger(os.Stderr, level); err != nil {
			return err
		}
		return startAgent(ctx, srv, tok, spool)
	}
	p := &panel{server: srv, spool: spool, logPath: filepath.Join(dataDir(), "linewise.log"), stopHint: stopHint, installHint: installHint, started: time.Now()}
	if err := os.MkdirAll(dataDir(), 0o755); err != nil {
		return err
	}
	if err := setLogger(&rotFile{path: p.logPath}, level); err != nil {
		return err
	}
	slog.SetDefault(slog.New(warnTap{slog.Default().Handler(), &p.mu, &p.warns}))
	done := make(chan error, 1)
	go func() { done <- startAgent(ctx, srv, tok, spool) }()
	fmt.Print("\x1b[?25l\x1b[2J") // 隐藏光标、清屏
	defer fmt.Print("\x1b[?25h\n")
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		p.draw()
		select {
		case err := <-done:
			return err
		case <-tick.C:
		}
	}
}

func (p *panel) draw() {
	w, h, ok := termSize()
	if !ok {
		return
	}
	now := time.Now()
	lines := []string{
		fmt.Sprintf("%s   %s %s   %s", agent.Tr("Linewise 探测点", "Linewise Agent"), agent.Tr("已运行", "Up"), now.Sub(p.started).Truncate(time.Second), p.stopHint),
		agent.Tr("测量结果看中心统计页：", "View results on server: ") + p.server,
		"",
	}
	if st, err := agent.ReadStatus(p.spool); err != nil || st.Started.Before(p.started.Add(-time.Second)) {
		lines = append(lines, agent.Tr("启动中……", "Starting..."))
	} else {
		txt, _ := st.Report(now)
		lines = append(lines, strings.Split(strings.TrimRight(txt, "\n"), "\n")...)
	}
	if len(p.installHint) > 0 {
		lines = append(lines, "")
		lines = append(lines, p.installHint...)
	}
	p.mu.Lock()
	if len(p.warns) > 0 {
		lines = append(lines, "", agent.Tr("最近的警告（全部日志在 "+p.logPath+"）：", "Recent warnings (full log in "+p.logPath+"):"))
		lines = append(lines, p.warns...)
	}
	p.mu.Unlock()
	fmt.Print(render(lines, w, h))
}

// render 把各行裁到窗口宽度（留一列防止自动换行）、最多 h-1 行，从左上角原地覆盖，清掉剩下的旧内容。
func render(lines []string, w, h int) string {
	if len(lines) > h-1 {
		lines = lines[:max(h-1, 0)]
	}
	var b strings.Builder
	b.WriteString("\x1b[H")
	for _, l := range lines {
		b.WriteString(cut(l, w-1) + "\x1b[K\r\n")
	}
	b.WriteString("\x1b[J")
	return b.String()
}

// cut 按显示宽度截断：中日韩文字和全角符号算 2 列。
func cut(s string, w int) string {
	n := 0
	for i, r := range s {
		rw := 1
		if r >= 0x2600 {
			rw = 2
		}
		if n+rw > w {
			return s[:i]
		}
		n += rw
	}
	return s
}
