// linewise-agent：探测点程序，见 README.md。中心是另一个程序 linewise-server。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"linewise/internal/agent"
	"linewise/internal/probe"
	"linewise/internal/route"
	"linewise/internal/version"
	"linewise/internal/wire"
)

const usage = `用法:
  linewise-agent run    [-server 中心地址] [-token token] [-spool 目录] [-log-level info]  前台运行；token 用 -token 或环境变量 LINEWISE_TOKEN
  linewise-agent status [-spool 目录]  看探测点是否在运行、累计上报多少、本地还有多少没上报
  （中心地址默认 ` + defaultServer + `，缓冲目录默认可执行文件旁边的 linewise-data/spool）
  linewise-agent [-token token]  菜单：填 token、安装/启动/重启/停止/卸载服务、看状态、直接运行（Windows 双击 linewise-agent.exe 也是它）
  linewise-agent -version  输出版本号`

const defaultServer = "https://linewise.zhiwei.show"

// errUsage 表示参数不对：打印用法，退出码 2。
var errUsage = fmt.Errorf("参数不对")

func main() {
	cmd, args := "", []string{}
	if len(os.Args) > 1 {
		cmd, args = os.Args[1], os.Args[2:]
	}
	var err error
	if cmd == "" || strings.HasPrefix(cmd, "-") {
		err = runMenu(os.Args[1:]) // 菜单自己处理 Ctrl+C：直接运行时回到菜单，其余时候退出
	} else {
		err = runCommand(cmd, args)
	}
	if err == errUsage {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func runCommand(cmd string, args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch cmd {
	case "run":
		err = runAgent(ctx, args)
	case "status":
		err = runStatus(args)
	case "service":
		err = runService()
	default:
		err = errUsage
	}
	return err
}

// dataDir 是可执行文件旁边的 linewise-data：配置、缓冲、日志都放这里（服务的工作目录是 System32，不能用相对路径）。
func dataDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "linewise-data"
	}
	return filepath.Join(filepath.Dir(exe), "linewise-data")
}

func spoolDir() string { return filepath.Join(dataDir(), "spool") }

func setLogger(w io.Writer, level string) error {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return fmt.Errorf("日志等级只能是 debug、info、warn、error: %q", level)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l})))
	return nil
}

func runAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	srv := fs.String("server", defaultServer, "中心地址")
	tok := fs.String("token", os.Getenv("LINEWISE_TOKEN"), "探测点 token，不写则用环境变量 LINEWISE_TOKEN")
	spool := fs.String("spool", spoolDir(), "本地缓冲目录")
	level := fs.String("log-level", "info", "日志等级：debug、info、warn、error")
	fs.Parse(args)
	if *tok == "" {
		return fmt.Errorf("需要 token（-token 或环境变量 LINEWISE_TOKEN）")
	}
	return runInteractive(ctx, *srv, *tok, *spool, *level, "按 Ctrl+C 停止")
}

func startAgent(ctx context.Context, srv, tok, spool string) error {
	p, err := probe.NewPinger()
	if err != nil {
		return err
	}
	slog.Info("探测点启动", "version", version.Version, "server", srv, "spool", spool)
	return agent.Run(ctx, agent.Config{Server: srv, Token: tok, Spool: spool,
		Ping:  map[string]agent.PingFunc{wire.ICMP: p.Round, wire.TCP: probe.TCP{Port: "80"}.Round},
		Trace: tracer()})
}

// tracer 是线路追踪：系统 ping 方式带 TTL 逐跳发包，再查各跳的 AS 号；打不开就不追踪（照常测丢包）。
func tracer() agent.TraceFunc {
	t, err := probe.NewTracer()
	if err != nil {
		slog.Warn("线路追踪不可用，只测丢包和延迟", "err", err)
		return nil
	}
	asn := &route.ASN{}
	return func(ctx context.Context, host string) (wire.Route, error) {
		r, err := t.Trace(ctx, host)
		if err == nil {
			asn.Fill(ctx, &r)
		}
		return r, err
	}
}

// serviceAgent 是服务里运行的探测点：配置读 linewise-data/linewise.json，日志写 linewise-data/linewise.log。
func serviceAgent(ctx context.Context) error {
	c, err := loadConfig()
	if err == nil && c.Token == "" {
		err = fmt.Errorf("%s 里没有 token：先运行 linewise-agent 在菜单里填写", configPath())
	}
	if err == nil {
		err = setLogger(&rotFile{path: filepath.Join(dataDir(), "linewise.log")}, c.LogLevel)
	}
	if err != nil {
		return err
	}
	return startAgent(ctx, c.Server, c.Token, spoolDir())
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	spool := fs.String("spool", spoolDir(), "探测点的缓冲目录")
	fs.Parse(args)
	ok, err := printStatus(*spool)
	if err != nil {
		return err
	}
	if !ok {
		os.Exit(1)
	}
	return nil
}

func printStatus(spool string) (bool, error) {
	st, err := agent.ReadStatus(spool)
	if err != nil {
		return false, fmt.Errorf("读不到探测点状态（%v）：探测点没启动过，或缓冲目录不对", err)
	}
	txt, ok := st.Report(time.Now())
	fmt.Print(txt)
	return ok, nil
}
