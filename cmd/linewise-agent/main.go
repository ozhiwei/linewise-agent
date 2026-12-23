// linewise-agent：探测点程序，见 README.md。中心是另一个程序 linewise-server。
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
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

func usageText() string {
	return agent.Tr(`用法:
  linewise-agent run       [-server 中心地址] [-token token] [-spool 目录] [-log-level info] [-lang zh|en]  前台运行；token 用 -token 或环境变量 LINEWISE_TOKEN
  linewise-agent install   [-server 中心地址] [-token token] [-log-level info] [-lang zh|en]  装成开机后台服务并启动（已安装则更新配置并重启；服务用的是别的程序文件时换成本程序）
  linewise-agent upgrade   [-lang zh|en]  从 GitHub 下载最新版并把服务换成它（新版起不来自动退回）
  linewise-agent start     [-lang zh|en]  启动服务
  linewise-agent stop      [-lang zh|en]  停止服务
  linewise-agent uninstall [-lang zh|en]  卸载服务
  linewise-agent status    [-spool 目录] [-lang zh|en]  看探测点是否在运行、累计上报多少、本地还有多少没上报
  （中心地址默认 `+defaultServer+`，缓冲目录默认可执行文件旁边的 linewise-data/spool）
  linewise-agent [-token token] [-lang zh|en]  菜单：填 token、安装/升级/启动/重启/停止/卸载服务、看状态、直接运行、切换语言（Windows 双击 linewise-agent.exe 也是它）
  linewise-agent -version  输出版本号`, `Usage:
  linewise-agent run       [-server URL] [-token TOKEN] [-spool DIR] [-log-level info] [-lang zh|en]  Run in foreground; token via -token or LINEWISE_TOKEN
  linewise-agent install   [-server URL] [-token TOKEN] [-log-level info] [-lang zh|en]  Install and start as an auto-start service (updates config & restarts if installed; switches the service to this program if it runs another file)
  linewise-agent upgrade   [-lang zh|en]  Download the latest version from GitHub and switch the service to it (rolls back if it fails to start)
  linewise-agent start     [-lang zh|en]  Start service
  linewise-agent stop      [-lang zh|en]  Stop service
  linewise-agent uninstall [-lang zh|en]  Uninstall service
  linewise-agent status    [-spool DIR] [-lang zh|en]  Check whether the agent is running, rounds reported, and pending spool
  (Default server: `+defaultServer+`, default spool: linewise-data/spool next to the binary)
  linewise-agent [-token TOKEN] [-lang zh|en]  Interactive menu: set token, install/upgrade/start/restart/stop/uninstall service, view status, run in foreground, switch language
  linewise-agent -version  Print version`)
}

const defaultServer = "https://linewise.zhiwei.show"

// errUsage 表示参数不对：打印用法，退出码 2。
var errUsage = fmt.Errorf("invalid arguments")

func initLang(flagLang string) {
	cfg, _ := loadConfig()
	agent.SetLang(agent.ResolveLang(flagLang, agent.EnvLang(), cfg.Lang))
}

func main() {
	initLang("")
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
		fmt.Fprintln(os.Stderr, usageText())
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
	case "install":
		err = runInstall(ctx, args)
	case "upgrade":
		err = runUpgrade(ctx, args)
	case "start":
		err = runStart(args)
	case "stop":
		err = runStop(args)
	case "uninstall":
		err = runUninstall(args)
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
		return fmt.Errorf("%s: %q", agent.Tr("日志等级只能是 debug、info、warn、error", "log level must be debug, info, warn, or error"), level)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l})))
	return nil
}

func runAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	srv := fs.String("server", defaultServer, agent.Tr("中心地址", "server URL"))
	tok := fs.String("token", os.Getenv("LINEWISE_TOKEN"), agent.Tr("探测点 token，不写则用环境变量 LINEWISE_TOKEN", "agent token (or LINEWISE_TOKEN env var)"))
	spool := fs.String("spool", spoolDir(), agent.Tr("本地缓冲目录", "local spool directory"))
	level := fs.String("log-level", "info", agent.Tr("日志等级：debug、info、warn、error", "log level: debug, info, warn, error"))
	lang := fs.String("lang", "", agent.Tr("界面语言：zh 或 en（默认跟随配置/系统）", "display language: zh or en (default: config/OS)"))
	fs.Parse(args)
	initLang(*lang)
	if *tok == "" {
		return fmt.Errorf("%s", agent.Tr("需要 token（-token 或环境变量 LINEWISE_TOKEN）", "token is required (-token or LINEWISE_TOKEN env var)"))
	}
	var hint []string
	if installed, _ := serviceState(); !installed {
		hint = installHintLines(runtime.GOOS, os.Args[0], *srv, *tok)
	}
	return runInteractive(ctx, *srv, *tok, *spool, *level, agent.Tr("按 Ctrl+C 停止", "Press Ctrl+C to stop"), hint)
}

func requireAdmin() error {
	if elevated() {
		return nil
	}
	if runtime.GOOS == "windows" {
		return fmt.Errorf("%s", agent.Tr("需要管理员权限，请以管理员身份打开终端重新运行", "administrator privileges required; rerun from an elevated terminal"))
	}
	return fmt.Errorf("%s", agent.Tr("需要 root 权限，请用 sudo 重新运行", "root privileges required; rerun with sudo"))
}

func runInstall(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	srv := fs.String("server", defaultServer, agent.Tr("中心地址", "server URL"))
	tok := fs.String("token", os.Getenv("LINEWISE_TOKEN"), agent.Tr("探测点 token，不写则用环境变量 LINEWISE_TOKEN 或已保存配置", "agent token (or LINEWISE_TOKEN env var / saved config)"))
	level := fs.String("log-level", "info", agent.Tr("日志等级：debug、info、warn、error", "log level: debug, info, warn, error"))
	lang := fs.String("lang", "", agent.Tr("界面语言：zh 或 en（默认跟随配置/系统）", "display language: zh or en (default: config/OS)"))
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return errUsage
	}
	initLang(*lang)
	if err := requireAdmin(); err != nil {
		return err
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(*level)); err != nil {
		return fmt.Errorf("%s: %q", agent.Tr("日志等级只能是 debug、info、warn、error", "log level must be debug, info, warn, or error"), *level)
	}
	installed, _ := serviceState()
	var plan switchPlan
	switching := false
	if installed {
		self, err := selfPath()
		if err != nil {
			return err
		}
		if plan, switching, err = planSwitch(self, version.Version); err != nil {
			return err
		}
		if switching && plan.move && !confirmMove(plan, bufio.NewReader(os.Stdin)) {
			return errNotMoved()
		}
	}
	cfgDir := dataDir()
	if switching && plan.move {
		cfgDir = dataDirIn(plan.oldDir) // 数据还在旧目录，换的时候才搬过来
	}
	cfg, err := loadConfigIn(cfgDir)
	if err != nil {
		return fmt.Errorf("%s: %w", agent.Tr("读取配置失败", "failed to load config"), err)
	}
	t := strings.TrimSpace(*tok)
	if t == "" {
		t = cfg.Token
	}
	if t == "" {
		return fmt.Errorf("%s", agent.Tr("需要 token（-token 或环境变量 LINEWISE_TOKEN）", "token is required (-token or LINEWISE_TOKEN env var)"))
	}
	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	targets, err := agent.Check(checkCtx, *srv, t)
	cancel()
	if err != nil {
		if errors.Is(err, agent.ErrTokenRejected) {
			return fmt.Errorf("%s", agent.Tr("中心不认这个 token（不对或已失效）", "server rejected this token (invalid or expired)"))
		}
		return fmt.Errorf("%s: %w", agent.Tr("连不上中心，无法验证 token", "cannot reach server to verify token"), err)
	}
	cfg.Server, cfg.Token, cfg.LogLevel = *srv, t, *level
	if l := agent.NormalizeLang(*lang); l != "" {
		cfg.Lang = l
	}
	save := func() error {
		if err := saveConfig(cfg); err != nil {
			return fmt.Errorf("%s: %w", agent.Tr("保存配置失败", "failed to save config"), err)
		}
		return nil
	}
	if switching {
		return finishSwitch(plan, save)
	}
	if err := save(); err != nil {
		return err
	}
	since := time.Now()
	if installed {
		if err := restartService(); err != nil {
			return err
		}
		if agent.IsEnglish() {
			fmt.Printf("✓ Config updated and service restarted (%d targets from server)\n", targets)
		} else {
			fmt.Printf("✓ 已更新配置并重启服务（中心给了 %d 个目标）\n", targets)
		}
	} else {
		if err := installService(); err != nil {
			return err
		}
		if agent.IsEnglish() {
			fmt.Printf("✓ Service installed and started (%d targets from server); runs automatically at boot\n", targets)
		} else {
			fmt.Printf("✓ 已装成系统服务并启动（中心给了 %d 个目标），开机自动运行，不用登录\n", targets)
		}
	}
	reportStarted(since)
	printLayout()
	return nil
}

// printLayout 提醒程序和数据在哪、不要挪动。
func printLayout() {
	exe, _ := selfPath()
	dir := filepath.Dir(exe)
	if agent.IsEnglish() {
		fmt.Println("  Program and data are in " + dir + "; do not move this directory, or the service will not find it.")
		fmt.Println("  Config, spool, and logs are in " + dataDir())
	} else {
		fmt.Println("  程序和数据都在 " + dir + "，不要挪动这个目录，否则服务会找不到它。")
		fmt.Println("  配置、缓冲、日志在 " + dataDir())
	}
}

// runUpgrade 是 linewise-agent upgrade：从 GitHub 下载最新版并把服务换成它。
func runUpgrade(ctx context.Context, args []string) error {
	if _, err := parseSvcArgs("upgrade", args); err != nil {
		return err
	}
	return upgradeService(ctx)
}

func parseSvcArgs(name string, args []string) (running bool, err error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	lang := fs.String("lang", "", agent.Tr("界面语言：zh 或 en（默认跟随配置/系统）", "display language: zh or en (default: config/OS)"))
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return false, errUsage
	}
	initLang(*lang)
	if err := requireAdmin(); err != nil {
		return false, err
	}
	installed, running := serviceState()
	if !installed {
		if name == "start" {
			return false, fmt.Errorf("%s", agent.Tr("服务尚未安装，请先执行 linewise-agent install -token <token>", "service is not installed; run linewise-agent install -token <token> first"))
		}
		return false, fmt.Errorf("%s", agent.Tr("服务尚未安装", "service is not installed"))
	}
	return running, nil
}

func runStart(args []string) error {
	running, err := parseSvcArgs("start", args)
	if err != nil {
		return err
	}
	since := time.Now()
	if err := restartService(); err != nil {
		return err
	}
	if running {
		fmt.Println(agent.Tr("✓ 服务已重启", "✓ Service restarted"))
	} else {
		fmt.Println(agent.Tr("✓ 服务已启动", "✓ Service started"))
	}
	reportStarted(since)
	return nil
}

func runStop(args []string) error {
	if _, err := parseSvcArgs("stop", args); err != nil {
		return err
	}
	if err := stopService(); err != nil {
		return err
	}
	fmt.Println(agent.Tr("✓ 服务已停止", "✓ Service stopped"))
	fmt.Println(agent.Tr("  开机后还会自动运行；彻底移除请执行 linewise-agent uninstall。", "  It will still start on next boot; run linewise-agent uninstall to remove it."))
	return nil
}

func runUninstall(args []string) error {
	if _, err := parseSvcArgs("uninstall", args); err != nil {
		return err
	}
	if err := uninstallService(); err != nil {
		return err
	}
	fmt.Println(agent.Tr("✓ 服务已卸载", "✓ Service uninstalled"))
	fmt.Println(agent.Tr("  配置、缓冲、日志留在 "+dataDir()+"，不需要可以手动删掉。", "  Config, spool, and logs remain in "+dataDir()+"; delete manually if no longer needed."))
	return nil
}

func startAgent(ctx context.Context, srv, tok, spool string) error {
	p, err := probe.NewPinger()
	if err != nil {
		return err
	}
	slog.Info(agent.Tr("探测点启动", "agent started"), "version", version.Version, "server", srv, "spool", spool)
	return agent.Run(ctx, agent.Config{Server: srv, Token: tok, Spool: spool,
		Ping:  map[string]agent.PingFunc{wire.ICMP: p.Round, wire.TCP: probe.TCP{}.Round},
		Trace: tracer()})
}

// tracer 是线路追踪：系统 ping 方式带 TTL 逐跳发包，再查各跳的 AS 号；打不开就不追踪（照常测丢包）。
func tracer() agent.TraceFunc {
	t, err := probe.NewTracer()
	if err != nil {
		slog.Warn(agent.Tr("线路追踪不可用，只测丢包和延迟", "route tracing unavailable; measuring loss and latency only"), "err", err)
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
	if err == nil {
		agent.SetLang(agent.ResolveLang("", agent.EnvLang(), c.Lang))
	}
	if err == nil && c.Token == "" {
		if agent.IsEnglish() {
			err = fmt.Errorf("no token in %s: run linewise-agent to enter your token in the menu", configPath())
		} else {
			err = fmt.Errorf("%s 里没有 token：先运行 linewise-agent 在菜单里填写", configPath())
		}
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
	spool := fs.String("spool", spoolDir(), agent.Tr("探测点的缓冲目录", "agent spool directory"))
	lang := fs.String("lang", "", agent.Tr("界面语言：zh 或 en（默认跟随配置/系统）", "display language: zh or en (default: config/OS)"))
	fs.Parse(args)
	initLang(*lang)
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
		if agent.IsEnglish() {
			return false, fmt.Errorf("cannot read agent status (%v): agent has not started yet or spool path is wrong", err)
		}
		return false, fmt.Errorf("读不到探测点状态（%v）：探测点没启动过，或缓冲目录不对", err)
	}
	txt, ok := st.Report(time.Now())
	fmt.Print(txt)
	return ok, nil
}
