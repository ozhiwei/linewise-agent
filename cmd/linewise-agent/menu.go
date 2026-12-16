package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"linewise/internal/agent"
	"linewise/internal/version"
)

// 菜单：不带子命令运行 linewise-agent（Windows 双击 linewise-agent.exe）进入，Windows 和 Linux 一样。
// 画面以任务 35 里确认过的样稿为准：介绍 → 状态 → 提示 → 操作；每个操作做完显示结果，按回车回到菜单。

const homeURL = "https://linewise.zhiwei.show"

type tokenState int

const (
	tokenMissing     tokenState = iota // 还没有 token
	tokenOK                            // 中心认这个 token
	tokenRejected                      // 中心明确拒绝（不对或已失效）
	tokenUnreachable                   // 连不上中心，不知道 token 对不对
	tokenUnreadable                    // 配置是管理员装服务时写的，现在没权限读
)

type menuState struct {
	admin, installed, running bool
	token                     tokenState
}

// menuAction 是菜单项要做的事；编号不跟着它走，按显示顺序从 1 排。
type menuAction int

const (
	actInstall menuAction = iota
	actStart
	actRestart
	actStop
	actUninstall
	actStatus
	actRunHere
	actToken
	actQuit
)

type menuItem struct {
	act         menuAction
	label, note string
}

// menuItems：按显示顺序列出当前状态下能用的项，“退出”在最后；编号是位置（从 1 开始，不断号）。
// 安装服务、直接运行要 token 验证通过，服务在运行时不给直接运行（防止误操作重复测量）；启动、重启、停止、卸载只对本机操作，不看 token；管理服务和直接运行都要管理员权限。
func menuItems(s menuState) []menuItem {
	var items []menuItem
	add := func(ok bool, act menuAction, label, note string) {
		if ok {
			items = append(items, menuItem{act, label, note})
		}
	}
	svc := s.admin && s.installed
	add(s.admin && !s.installed && s.token == tokenOK, actInstall, "安装服务", "开机自动运行，不用登录")
	add(svc && !s.running, actStart, "启动服务", "")
	add(svc && s.running, actRestart, "重启服务", "")
	add(svc && s.running, actStop, "停止服务", "")
	add(svc, actUninstall, "卸载服务", "")
	add(true, actStatus, "显示状态", "")
	add(s.admin && s.token == tokenOK && !s.running, actRunHere, "直接运行", "在这个窗口里运行，按 Ctrl+C 回到菜单")
	add(true, actToken, "更换 token", "")
	add(true, actQuit, "退出", "")
	return items
}

// ---- 显示 ----

var useColor bool

func paint(code, s string) string {
	if !useColor {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}
func bold(s string) string   { return paint("1;97", s) }
func green(s string) string  { return paint("92", s) }
func yellow(s string) string { return paint("93", s) }
func red(s string) string    { return paint("91", s) }
func cyan(s string) string   { return paint("96", s) }
func dim(s string) string    { return paint("90", s) }

// width 是显示宽度：中日韩文字和全角符号算 2 列（和 cut 一致）。
func width(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x2600 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func pad(s string, w int) string { return s + strings.Repeat(" ", max(w-width(s), 1)) }

func kv(k, v string) { fmt.Println("  " + pad(k, 10) + v) }

// ---- 菜单 ----

type menu struct {
	in      *bufio.Reader
	cfg     config
	token   tokenState
	tokErr  error
	targets int
	flash   string // 下一次画菜单时在提示行上方显示一次
	cursor  int    // 菜单光标停在第几项（从 0 数）
	// lineMode：stdin 不是终端（或开不了原始模式）时退回“输入编号回车”
	lineMode bool
}

// runMenu：linewise-agent [-token token] | linewise-agent -version。
func runMenu(args []string) error {
	fs := flag.NewFlagSet("linewise", flag.ContinueOnError)
	tok := fs.String("token", "", "探测点 token（不写就用保存过的，或者在菜单里填）")
	ver := fs.Bool("version", false, "只输出版本号")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return errUsage
	}
	if *ver {
		fmt.Println(version.Version)
		return nil
	}
	useColor = enableVT()
	if useColor {
		fmt.Print("\x1b]0;Linewise 探测点\x07") // 窗口标题
	}
	m := &menu{in: bufio.NewReader(os.Stdin), lineMode: !term.IsTerminal(int(os.Stdin.Fd()))}
	if err := m.run(*tok); err != nil {
		fmt.Println("\n" + red("出错了：") + err.Error())
		m.ask("\n按回车键关闭窗口")
		os.Exit(1)
	}
	return nil
}

func (m *menu) ask(prompt string) string {
	fmt.Print(prompt)
	s, err := m.in.ReadString('\n')
	if err != nil && s == "" {
		os.Exit(0) // 输入关闭了（比如 Ctrl+D），没法再交互
	}
	return strings.TrimSpace(s)
}

func (m *menu) run(flagToken string) error {
	cfg, err := loadConfig()
	if err != nil && !os.IsPermission(err) {
		return fmt.Errorf("配置 %s 格式不对，修好或删掉它再运行: %w", configPath(), err)
	}
	m.cfg = cfg
	switch {
	case err != nil:
		m.token = tokenUnreadable // 没权限只能看服务状态，菜单里会提示用管理员权限运行
	case flagToken != "":
		m.useToken(flagToken)
		if m.token == tokenRejected {
			m.enterToken()
		}
	case cfg.Token != "":
		m.useToken(cfg.Token)
	default:
		m.enterToken()
	}
	for {
		if quit := m.mainScreen(); quit {
			return nil
		}
	}
}

// useToken 向中心验证 token；通过了而且和保存的不一样就保存。
func (m *menu) useToken(t string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	n, err := agent.Check(ctx, m.cfg.Server, t)
	cancel()
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // 只留原因，不重复请求地址
	}
	m.cfg.Token, m.tokErr, m.targets = t, err, n
	switch {
	case err == nil:
		m.token = tokenOK
	case errors.Is(err, agent.ErrTokenRejected):
		m.token = tokenRejected
	default:
		m.token = tokenUnreachable
	}
	if m.token != tokenOK {
		return
	}
	if saved, _ := loadConfig(); saved.Token != t {
		if err := saveConfig(m.cfg); err != nil {
			m.flash = red("token 验证通过但保存失败：") + err.Error()
		}
	}
}

func (m *menu) header() {
	fmt.Print("\x1b[H\x1b[2J") // 清屏
	fmt.Println(bold("Linewise 探测点") + " " + dim(version.Version))
	fmt.Println("每分钟测量到真实目标 IP 的网络延迟和丢包，详情见 " + cyan(homeURL))
	fmt.Println()
}

func claimSteps() {
	fmt.Println("  1. 用浏览器打开 " + cyan(homeURL))
	fmt.Println("  2. 点“领取”，复制页面上的 token")
	fmt.Println("  3. 粘贴到下面，按回车（在窗口里点右键就是粘贴）")
}

// enterToken 在终端里输入 token，验证通过才保存；直接按回车放弃，回到菜单。
func (m *menu) enterToken() {
	m.header()
	switch {
	case m.token == tokenRejected:
		fmt.Println(red("✗ 中心不认现在的 token（不对或已失效）") + "，请重新领取")
	case m.cfg.Token == "":
		fmt.Println(bold("还没有 token"))
	default:
		fmt.Println(bold("填写新的 token"))
	}
	claimSteps()
	fmt.Println(dim("  直接按回车不填，回到菜单"))
	for {
		fmt.Println()
		t := m.ask("token：")
		if t == "" {
			return
		}
		fmt.Println("验证中……")
		old := m.cfg.Token
		m.useToken(t)
		switch m.token {
		case tokenOK:
			fmt.Printf(green("✓ 验证通过，中心给了 %d 个目标，已保存")+"\n", m.targets)
			if old != "" && old != t {
				m.applyToService()
			}
			time.Sleep(time.Second)
			return
		case tokenRejected:
			fmt.Println(red("✗ 中心不认这个 token（不对或已失效），请重新粘贴"))
		default:
			fmt.Println(yellow("连不上中心：") + m.tokErr.Error())
			fmt.Println("检查网络后再粘贴一次，或直接按回车先回到菜单")
		}
	}
}

// applyToService：换了 token，服务在跑就重启它，让新 token 生效。
func (m *menu) applyToService() {
	installed, running := serviceState()
	if !installed || !running {
		return
	}
	if !elevated() {
		fmt.Println(yellow("服务要重启后才用新的 token（需要管理员权限）"))
		return
	}
	if err := restartService(); err != nil {
		fmt.Println(red("重启服务失败：") + err.Error())
		return
	}
	fmt.Println(green("✓ 已重启服务，换上新的 token"))
}

// mainScreen 画状态和菜单，执行一项操作；返回 true 表示退出。
func (m *menu) mainScreen() bool {
	s := menuState{admin: elevated(), token: m.token}
	s.installed, s.running = serviceState()
	st, stErr := agent.ReadStatus(spoolDir())
	items := menuItems(s)
	m.cursor = min(m.cursor, len(items)-1)
	flash := m.flash
	m.flash = ""

	var picked menuItem
	for {
		m.drawMain(s, st, stErr, items, flash)
		flash = ""
		act, ok := m.choose(items)
		if ok {
			picked = items[act]
			break
		}
		if act < 0 {
			return true
		}
	}
	switch picked.act {
	case actQuit:
		return true
	case actRunHere:
		m.runHere()
		return false
	case actToken:
		m.enterToken()
		return false
	}
	m.header()
	fmt.Println(bold(picked.label))
	switch picked.act {
	case actInstall:
		m.install()
	case actUninstall:
		m.uninstall()
	case actStart:
		m.restart(false)
	case actRestart:
		m.restart(true)
	case actStop:
		m.stop()
	case actStatus:
		m.status(s)
	}
	fmt.Println()
	m.ask(dim("按回车回到菜单"))
	return false
}

// choose 读一次输入。返回 (第几项, true) 表示执行那一项；(-1, false) 表示退出；(0, false) 表示只重画。
// 终端里用方向键选；stdin 不是终端（或开不了原始模式）时退回输入编号回车。
func (m *menu) choose(items []menuItem) (int, bool) {
	if !m.lineMode {
		b, err := readKeys()
		if err == nil {
			cur, res := menuKeys(m.cursor, len(items), b)
			m.cursor = cur
			switch res {
			case keyPick:
				return cur, true
			case keyQuit:
				return -1, false
			}
			return 0, false
		}
		m.lineMode = true // 开不了原始模式就一直用编号
		return 0, false
	}
	choice := m.ask("请输入编号：")
	if choice == "" {
		return 0, false // 只刷新
	}
	if n, err := strconv.Atoi(choice); err == nil && n >= 1 && n <= len(items) {
		m.cursor = n - 1
		return n - 1, true
	}
	m.flash = yellow("没有这个编号：" + choice)
	return 0, false
}

func (m *menu) drawMain(s menuState, st agent.Status, stErr error, items []menuItem, flash string) {
	m.header()
	fmt.Println(bold("状态"))
	switch {
	case !s.installed:
		kv("服务", yellow("未安装"))
	case s.running:
		started := ""
		if stErr == nil {
			started = "（" + st.Started.Format("01-02 15:04") + " 启动）"
		}
		kv("服务", green("运行中")+started)
	default:
		kv("服务", yellow("已停止"))
	}
	switch m.token {
	case tokenMissing:
		kv("token", yellow("还没有")+"，选“更换 token”填写")
	case tokenOK:
		kv("token", green("已验证")+fmt.Sprintf("，中心给了 %d 个目标", m.targets))
	case tokenRejected:
		kv("token", red("✗ 中心不认这个 token")+"（不对或已失效）")
	case tokenUnreachable:
		kv("token", yellow("连不上中心")+"，没法验证："+m.tokErr.Error())
	case tokenUnreadable:
		kv("token", yellow("读不到")+"（配置只有管理员能读）")
	}
	if s.installed && stErr == nil {
		kv("最近一轮", clockOr(st.LastRound))
		kv("本次启动", st.Rounds(red))
		if st.PushErr != "" {
			kv("上报", red("最近一次推送失败")+"，中心恢复后自动补传")
		}
	}
	if m.token == tokenRejected {
		fmt.Println()
		fmt.Println("  重新领取：用浏览器打开 " + cyan(homeURL) + "，")
		fmt.Println("  点“领取”，再选“更换 token”填入新的 token。")
	}
	if !s.admin {
		fmt.Println()
		fmt.Println(yellow("! 没有管理员权限"))
		for _, l := range adminHint() {
			fmt.Println("  " + l)
		}
	}

	fmt.Println()
	fmt.Println(bold("操作"))
	for i, it := range items {
		mark, label := " ", it.label
		if !m.lineMode && i == m.cursor {
			mark, label = cyan("›"), cyan(label)
		}
		line := " " + mark + bold(strconv.Itoa(i+1)) + "  " + label
		if it.note != "" {
			line = " " + mark + bold(strconv.Itoa(i+1)) + "  " + label + strings.Repeat(" ", max(12-width(it.label), 1)) + dim(it.note)
		}
		fmt.Println(line)
	}
	fmt.Println()
	if flash != "" {
		fmt.Println(flash)
	}
	if !m.lineMode {
		fmt.Println(dim("↑↓ 选择，回车执行；按数字跳到那一项；Esc 或 q 退出"))
	}
}

// keyResult 是一次按键的结果：没变化、光标动了、执行当前项、退出菜单。
type keyResult int

const (
	keyNone keyResult = iota
	keyMove
	keyPick
	keyQuit
)

// menuKeys 把一次读到的按键（原始模式下的字节）作用到光标上：↑↓ 移动（首尾相接），数字只把光标跳到那一项，
// 回车执行，Esc、q、Ctrl+C 退出；遇到执行或退出就停，后面的键不管。n 是菜单项数。
func menuKeys(cursor, n int, b []byte) (int, keyResult) {
	res := keyNone
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == 0x1b:
			if i+1 >= len(b) || (b[i+1] != '[' && b[i+1] != 'O') {
				return cursor, keyQuit // 单独的 Esc
			}
			j := i + 2 // 控制序列：参数字节之后以 0x40–0x7e 结尾
			for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
				j++
			}
			if j < len(b) && j == i+2 {
				switch b[j] {
				case 'A':
					cursor, res = (cursor+n-1)%n, keyMove
				case 'B':
					cursor, res = (cursor+1)%n, keyMove
				}
			}
			i = j
		case c == '\r' || c == '\n':
			return cursor, keyPick
		case c == 'q' || c == 'Q' || c == 0x03:
			return cursor, keyQuit
		case c >= '1' && c <= '9' && int(c-'1') < n:
			cursor, res = int(c-'1'), keyMove
		}
	}
	return cursor, res
}

// readKeys 切到原始模式读一次按键，读完马上恢复终端：菜单以外的地方（填 token、直接运行）始终是正常的行输入模式。
// Windows 上 x/term 的原始模式会打开 VT 输入，方向键也是 ESC [ A 这样的序列。
func readKeys() ([]byte, error) {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	defer term.Restore(fd, old)
	buf := make([]byte, 64)
	n, err := os.Stdin.Read(buf)
	if n == 0 && err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func clockOr(t time.Time) string {
	if t.IsZero() {
		return "还没有"
	}
	return t.Format("01-02 15:04:05")
}

func fail(what string, err error) { fmt.Println("  " + red("✗ "+what+"：") + err.Error()) }

// waitStarted 等 since 之后启动的探测点写出状态（启动时先拉目标再写状态，一般几秒钟），最多 limit。
func waitStarted(since time.Time, limit time.Duration) (agent.Status, bool) {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if st, err := agent.ReadStatus(spoolDir()); err == nil && st.Started.After(since.Add(-time.Second)) {
			return st, true
		}
	}
	return agent.Status{}, false
}

// reportStarted 只确认探测点起来了，不等第一轮：一轮从下一个整分钟开始、要测将近 1 分钟。
func reportStarted(since time.Time) {
	st, ok := waitStarted(since, 15*time.Second)
	if !ok {
		fmt.Println("  " + red("✗ 探测点 15 秒内没有启动") + "，原因看日志：" + filepath.Join(dataDir(), "linewise.log"))
		return
	}
	n := 0
	for _, c := range st.Targets {
		n += c
	}
	fmt.Printf("  %s，目标 %d 个；第一轮在下一个整分钟开始，约 1 分钟后测完，之后选“显示状态”能看到\n", green("✓ 探测点已启动"), n)
}

func (m *menu) install() {
	since := time.Now()
	if err := installService(); err != nil {
		fail("安装失败", err)
		return
	}
	fmt.Println("  " + green("✓ 已装成系统服务并启动") + "，开机自动运行，不用登录")
	reportStarted(since)
	exe, _ := os.Executable()
	fmt.Println()
	fmt.Println("  不要再挪动 " + exe + " 的位置，否则服务会找不到它。")
	fmt.Println("  配置、缓冲、日志在 " + dataDir())
}

func (m *menu) uninstall() {
	if !strings.EqualFold(m.ask("  卸载后探测点不再测量。确定卸载吗？[y/N]："), "y") {
		fmt.Println("  没有卸载。")
		return
	}
	if err := uninstallService(); err != nil {
		fail("卸载失败", err)
		return
	}
	fmt.Println("  " + green("✓ 服务已卸载"))
	fmt.Println("  配置、缓冲、日志留在 " + dataDir() + "，不需要可以手动删掉。")
}

func (m *menu) restart(wasRunning bool) {
	since := time.Now()
	if err := restartService(); err != nil {
		fail("重启失败", err)
		return
	}
	if wasRunning {
		fmt.Println("  " + green("✓ 服务已重启"))
	} else {
		fmt.Println("  " + green("✓ 服务已启动"))
	}
	reportStarted(since)
}

func (m *menu) stop() {
	if err := stopService(); err != nil {
		fail("停止失败", err)
		return
	}
	fmt.Println("  " + green("✓ 服务已停止"))
	fmt.Println("  开机后还会自动运行；不想要了就选“卸载服务”。")
}

func (m *menu) status(s menuState) {
	switch {
	case !s.installed:
		kv("服务", yellow("未安装"))
	case s.running:
		kv("服务", green("运行中"))
	default:
		kv("服务", yellow("已停止"))
	}
	if st, err := agent.ReadStatus(spoolDir()); err != nil {
		kv("探测点", "还没运行过")
	} else {
		txt, _ := st.Report(time.Now())
		for _, l := range strings.Split(strings.TrimRight(txt, "\n"), "\n") {
			fmt.Println("  " + l)
		}
	}
	fmt.Println()
	kv("配置", configPath())
	kv("日志", dataDir()+string(os.PathSeparator)+"linewise.log")
	kv("中心", m.cfg.Server)
}

// runHere 在当前窗口直接运行，按 Ctrl+C 回到菜单（服务在运行时菜单不给这一项，免得误操作重复测量）。
func (m *menu) runHere() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := runInteractive(ctx, m.cfg.Server, m.cfg.Token, spoolDir(), m.cfg.LogLevel, "按 Ctrl+C 回到菜单")
	if err != nil && ctx.Err() == nil {
		m.header()
		fail("直接运行出错", err)
		fmt.Println()
		m.ask(dim("按回车回到菜单"))
	}
}
