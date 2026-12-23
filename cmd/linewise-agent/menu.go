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
	other                     bool // 服务用的是别的程序文件（不是正在运行的这个）
	token                     tokenState
}

// menuAction 是菜单项要做的事；编号不跟着它走，按显示顺序从 1 排。
type menuAction int

const (
	actInstall menuAction = iota
	actUpgrade
	actStart
	actRestart
	actStop
	actUninstall
	actStatus
	actRunHere
	actToken
	actLang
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
	add(s.admin && !s.installed && s.token == tokenOK, actInstall,
		agent.Tr("安装服务", "Install service"),
		agent.Tr("开机自动运行，不用登录", "Start automatically at boot"))
	upNote := agent.Tr("从 GitHub 下载最新版", "Download the latest version from GitHub")
	if s.other {
		upNote = agent.Tr("把服务换成本程序 ", "Switch the service to this program ") + version.Version
	}
	add(svc && !s.running, actStart, agent.Tr("启动服务", "Start service"), "")
	add(svc && s.running, actRestart, agent.Tr("重启服务", "Restart service"), "")
	add(svc && s.running, actStop, agent.Tr("停止服务", "Stop service"), "")
	add(svc, actUpgrade, agent.Tr("升级服务", "Upgrade service"), upNote)
	add(svc, actUninstall, agent.Tr("卸载服务", "Uninstall service"), "")
	add(true, actStatus, agent.Tr("显示状态", "Show status"), "")
	add(s.admin && s.token == tokenOK && !s.running, actRunHere,
		agent.Tr("直接运行", "Run in foreground"),
		agent.Tr("在这个窗口里运行，按 Ctrl+C 回到菜单", "Run in this window, Ctrl+C returns to menu"))
	add(true, actToken, agent.Tr("更换 token", "Change token"), "")
	add(true, actLang, "语言 / Language", agent.Tr("当前：中文（切到 English）", "Current: English (switch to 中文)"))
	add(true, actQuit, agent.Tr("退出", "Quit"), "")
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

func kv(k, v string) {
	w := 10
	if agent.IsEnglish() {
		w = 13
	}
	fmt.Println("  " + pad(k, w) + v)
}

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

// runMenu：linewise-agent [-token token] [-lang zh|en] | linewise-agent -version。
func runMenu(args []string) error {
	fs := flag.NewFlagSet("linewise", flag.ContinueOnError)
	tok := fs.String("token", "", agent.Tr("探测点 token（不写就用保存过的，或者在菜单里填）", "agent token (optional; defaults to saved token or prompts in menu)"))
	lang := fs.String("lang", "", agent.Tr("界面语言：zh 或 en（默认跟随配置/系统）", "display language: zh or en (default: config/OS)"))
	ver := fs.Bool("version", false, agent.Tr("只输出版本号", "print version and exit"))
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return errUsage
	}
	if *ver {
		fmt.Println(version.Version)
		return nil
	}
	initLang(*lang)
	useColor = enableVT()
	setWindowTitle()
	m := &menu{in: bufio.NewReader(os.Stdin), lineMode: !term.IsTerminal(int(os.Stdin.Fd()))}
	if err := m.run(*tok); err != nil {
		fmt.Println("\n" + red(agent.Tr("出错了：", "Error: ")) + err.Error())
		m.ask("\n" + agent.Tr("按回车键关闭窗口", "Press Enter to close"))
		os.Exit(1)
	}
	return nil
}

func setWindowTitle() {
	if useColor {
		fmt.Printf("\x1b]0;%s\x07", agent.Tr("Linewise 探测点", "Linewise Agent"))
	}
}

func (m *menu) toggleLang() {
	next := "en"
	if agent.IsEnglish() {
		next = "zh"
	}
	agent.SetLang(next)
	setWindowTitle()
	m.cfg.Lang = next
	if err := saveConfig(m.cfg); err != nil {
		m.flash = yellow(agent.Tr("语言已切换，但写入配置失败：", "Language switched, but failed to save config: ")) + err.Error()
	} else {
		m.flash = green(agent.Tr("✓ 已切换为中文", "✓ Switched to English"))
	}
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
		if agent.IsEnglish() {
			return fmt.Errorf("config %s is invalid; fix or delete it and retry: %w", configPath(), err)
		}
		return fmt.Errorf("配置 %s 格式不对，修好或删掉它再运行: %w", configPath(), err)
	}
	if err == nil && cfg.Token == "" {
		cfg = serviceConfig(cfg) // 新程序放在别的目录、还没换过去时，先用服务那边的配置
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

// serviceConfig：服务用的是别的目录里的程序时读那边的配置，读不到就还是 cfg。
func serviceConfig(cfg config) config {
	reg, err := serviceProgram()
	if err != nil {
		return cfg
	}
	exe, err := realPath(reg)
	if err != nil {
		return cfg
	}
	if c, err := loadConfigIn(dataDirIn(filepath.Dir(exe))); err == nil && c.Token != "" {
		return c
	}
	return cfg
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
			m.flash = red(agent.Tr("token 验证通过但保存失败：", "token verified, but failed to save: ")) + err.Error()
		}
	}
}

func (m *menu) header() {
	fmt.Print("\x1b[H\x1b[2J") // 清屏
	fmt.Println(bold(agent.Tr("Linewise 探测点", "Linewise Agent")) + " " + dim(version.Version))
	fmt.Println(agent.Tr("每分钟测量到真实目标 IP 的网络延迟和丢包，详情见 ", "Continuously measures packet loss and latency to VPS targets — ") + cyan(homeURL))
	fmt.Println()
}

func claimSteps() {
	if agent.IsEnglish() {
		fmt.Println("  1. Open " + cyan(homeURL) + " in your browser")
		fmt.Println(`  2. Click "Claim free" and copy your token`)
		fmt.Println("  3. Paste it below and press Enter (right-click pastes on Windows)")
		return
	}
	fmt.Println("  1. 用浏览器打开 " + cyan(homeURL))
	fmt.Println("  2. 点“领取”，复制页面上的 token")
	fmt.Println("  3. 粘贴到下面，按回车（在窗口里点右键就是粘贴）")
}

// enterToken 在终端里输入 token，验证通过才保存；输入 lang 切换语言；直接按回车放弃，回到菜单。
func (m *menu) enterToken() {
	for {
		m.header()
		switch {
		case m.token == tokenRejected:
			fmt.Println(red(agent.Tr("✗ 中心不认现在的 token（不对或已失效）", "✗ Server rejected current token (invalid or expired)")) + agent.Tr("，请重新领取", "; please claim a new one"))
		case m.cfg.Token == "":
			fmt.Println(bold(agent.Tr("还没有 token", "No token yet")))
		default:
			fmt.Println(bold(agent.Tr("填写新的 token", "Enter a new token")))
		}
		claimSteps()
		fmt.Println(dim(agent.Tr("  直接按回车不填，回到菜单", "  Press Enter with nothing to go to the menu")))
		fmt.Println(dim("  输入 lang 切换语言 / Type lang to switch language"))
		for {
			fmt.Println()
			t := m.ask(agent.Tr("token：", "token: "))
			if t == "" {
				return
			}
			if strings.EqualFold(t, "lang") {
				m.toggleLang()
				break // 重画当前引导页
			}
			fmt.Println(agent.Tr("验证中……", "Verifying..."))
			old := m.cfg.Token
			m.useToken(t)
			switch m.token {
			case tokenOK:
				if agent.IsEnglish() {
					fmt.Printf(green("✓ Verified (%d targets from server), saved")+"\n", m.targets)
				} else {
					fmt.Printf(green("✓ 验证通过，中心给了 %d 个目标，已保存")+"\n", m.targets)
				}
				if old != "" && old != t {
					m.applyToService()
				}
				time.Sleep(time.Second)
				return
			case tokenRejected:
				fmt.Println(red(agent.Tr("✗ 中心不认这个 token（不对或已失效），请重新粘贴", "✗ Server rejected this token (invalid or expired); please paste again")))
			default:
				fmt.Println(yellow(agent.Tr("连不上中心：", "Cannot reach server: ")) + m.tokErr.Error())
				fmt.Println(agent.Tr("检查网络后再粘贴一次，或直接按回车先回到菜单", "Check your network and try again, or press Enter for the menu"))
			}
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
		fmt.Println(yellow(agent.Tr("服务要重启后才用新的 token（需要管理员权限）", "Restart the service (requires admin/root) for the new token to take effect")))
		return
	}
	if err := restartService(); err != nil {
		fmt.Println(red(agent.Tr("重启服务失败：", "Failed to restart service: ")) + err.Error())
		return
	}
	fmt.Println(green(agent.Tr("✓ 已重启服务，换上新的 token", "✓ Service restarted with the new token")))
}

// mainScreen 画状态和菜单，执行一项操作；返回 true 表示退出。
func (m *menu) mainScreen() bool {
	s := menuState{admin: elevated(), token: m.token}
	s.installed, s.running = serviceState()
	if s.admin && s.installed {
		reg, err1 := serviceProgram()
		self, err2 := selfPath()
		s.other = err1 == nil && err2 == nil && !sameFile(reg, self)
	}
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
	case actLang:
		m.toggleLang()
		return false
	}
	m.header()
	fmt.Println(bold(picked.label))
	switch picked.act {
	case actInstall:
		m.install()
	case actUpgrade:
		m.upgrade(s.other)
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
	m.ask(dim(agent.Tr("按回车回到菜单", "Press Enter to return to menu")))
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
	choice := m.ask(agent.Tr("请输入编号：", "Enter number: "))
	if choice == "" {
		return 0, false // 只刷新
	}
	if n, err := strconv.Atoi(choice); err == nil && n >= 1 && n <= len(items) {
		m.cursor = n - 1
		return n - 1, true
	}
	m.flash = yellow(agent.Tr("没有这个编号：", "Invalid choice: ") + choice)
	return 0, false
}

func (m *menu) drawMain(s menuState, st agent.Status, stErr error, items []menuItem, flash string) {
	en := agent.IsEnglish()
	m.header()
	fmt.Println(bold(agent.Tr("状态", "Status")))
	switch {
	case !s.installed:
		kv(agent.Tr("服务", "Service"), yellow(agent.Tr("未安装", "Not installed")))
	case s.running:
		started := ""
		if stErr == nil {
			if en {
				started = " (started " + st.Started.Format("01-02 15:04") + ")"
			} else {
				started = "（" + st.Started.Format("01-02 15:04") + " 启动）"
			}
		}
		kv(agent.Tr("服务", "Service"), green(agent.Tr("运行中", "Running"))+started)
	default:
		kv(agent.Tr("服务", "Service"), yellow(agent.Tr("已停止", "Stopped")))
	}
	switch m.token {
	case tokenMissing:
		kv("token", yellow(agent.Tr("还没有", "Not set"))+agent.Tr("，选“更换 token”填写", `, select "Change token" to enter`))
	case tokenOK:
		if en {
			kv("token", green("Verified")+fmt.Sprintf(", %d targets from server", m.targets))
		} else {
			kv("token", green("已验证")+fmt.Sprintf("，中心给了 %d 个目标", m.targets))
		}
	case tokenRejected:
		kv("token", red(agent.Tr("✗ 中心不认这个 token", "✗ Rejected by server"))+agent.Tr("（不对或已失效）", " (invalid or expired)"))
	case tokenUnreachable:
		kv("token", yellow(agent.Tr("连不上中心", "Server unreachable"))+agent.Tr("，没法验证：", ", cannot verify: ")+m.tokErr.Error())
	case tokenUnreadable:
		kv("token", yellow(agent.Tr("读不到", "Unreadable"))+agent.Tr("（配置只有管理员能读）", " (config requires admin/root)"))
	}
	if s.installed && stErr == nil {
		kv(agent.Tr("最近一轮", "Last round"), clockOr(st.LastRound))
		kv(agent.Tr("本次启动", "Since start"), st.Rounds(red))
		if st.PushErr != "" {
			kv(agent.Tr("上报", "Upload"), red(agent.Tr("最近一次推送失败", "Last upload failed"))+agent.Tr("，中心恢复后自动补传", "; will retry automatically"))
		}
	}
	if m.token == tokenRejected {
		fmt.Println()
		if en {
			fmt.Println("  Claim a new token: open " + cyan(homeURL) + ",")
			fmt.Println(`  click "Claim free", then choose "Change token" to paste it.`)
		} else {
			fmt.Println("  重新领取：用浏览器打开 " + cyan(homeURL) + "，")
			fmt.Println("  点“领取”，再选“更换 token”填入新的 token。")
		}
	}
	if !s.admin {
		fmt.Println()
		fmt.Println(yellow(agent.Tr("! 没有管理员权限", "! Administrator/root privileges required")))
		for _, l := range adminHint() {
			fmt.Println("  " + l)
		}
	}

	fmt.Println()
	fmt.Println(bold(agent.Tr("操作", "Actions")))
	colW := 12
	if en {
		colW = 20
	}
	for i, it := range items {
		mark, label := " ", it.label
		if !m.lineMode && i == m.cursor {
			mark, label = cyan("›"), cyan(label)
		}
		line := " " + mark + bold(strconv.Itoa(i+1)) + "  " + label
		if it.note != "" {
			line = " " + mark + bold(strconv.Itoa(i+1)) + "  " + label + strings.Repeat(" ", max(colW-width(it.label), 2)) + dim(it.note)
		}
		fmt.Println(line)
	}
	fmt.Println()
	if flash != "" {
		fmt.Println(flash)
	}
	if !m.lineMode {
		fmt.Println(dim(agent.Tr("↑↓ 选择，回车执行；按数字跳到那一项；Esc 或 q 退出", "↑↓ Select, Enter to run; 1-9 to jump; Esc or q to quit")))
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
		return agent.Tr("还没有", "none yet")
	}
	return t.Format("01-02 15:04:05")
}

func fail(what string, err error) {
	fmt.Println("  " + red("✗ "+what+agent.Tr("：", ": ")) + err.Error())
}

// waitStarted 等 since 之后启动的探测点在缓冲目录 spool 里写出状态（启动时先拉目标再写状态，一般几秒钟），最多 limit。
func waitStarted(spool string, since time.Time, limit time.Duration) (agent.Status, bool) {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if st, err := agent.ReadStatus(spool); err == nil && st.Started.After(since.Add(-time.Second)) {
			return st, true
		}
	}
	return agent.Status{}, false
}

// reportStarted 只确认探测点起来了，不等第一轮：一轮从下一个整分钟开始、要测将近 1 分钟。
func reportStarted(since time.Time) {
	st, ok := waitStarted(spoolDir(), since, 15*time.Second)
	if !ok {
		fmt.Println("  " + red(agent.Tr("✗ 探测点 15 秒内没有启动", "✗ Agent did not start within 15s")) + agent.Tr("，原因看日志：", "; check log: ") + filepath.Join(dataDir(), "linewise.log"))
		return
	}
	n := 0
	for _, c := range st.Targets {
		n += c
	}
	if agent.IsEnglish() {
		fmt.Printf("  %s (%d targets); the first round begins at the next minute and takes ~1 min — check \"Show status\" afterward\n", green("✓ Agent started"), n)
		return
	}
	fmt.Printf("  %s，目标 %d 个；第一轮在下一个整分钟开始，约 1 分钟后测完，之后选“显示状态”能看到\n", green("✓ 探测点已启动"), n)
}

func (m *menu) install() {
	since := time.Now()
	if err := installService(); err != nil {
		fail(agent.Tr("安装失败", "Install failed"), err)
		return
	}
	fmt.Println("  " + green(agent.Tr("✓ 已装成系统服务并启动", "✓ Service installed and started")) + agent.Tr("，开机自动运行，不用登录", "; runs automatically at boot"))
	reportStarted(since)
	fmt.Println()
	printLayout()
}

// upgrade：服务用的是别的程序文件时换成本程序（不同目录先问要不要搬数据），否则从 GitHub 下载最新版。
func (m *menu) upgrade(other bool) {
	err := func() error {
		if !other {
			return upgradeService(context.Background())
		}
		self, err := selfPath()
		if err != nil {
			return err
		}
		p, need, err := planSwitch(self, version.Version)
		if err != nil || !need {
			return err
		}
		if p.move && !confirmMove(p, m.in) {
			return errNotMoved()
		}
		return finishSwitch(p, nil)
	}()
	if err != nil {
		fmt.Println("  " + red("✗ "+err.Error()))
	}
}

func (m *menu) uninstall() {
	if !strings.EqualFold(m.ask(agent.Tr("  卸载后探测点不再测量。确定卸载吗？[y/N]：", "  Uninstalling stops probing. Confirm uninstall? [y/N]: ")), "y") {
		fmt.Println(agent.Tr("  没有卸载。", "  Cancelled."))
		return
	}
	if err := uninstallService(); err != nil {
		fail(agent.Tr("卸载失败", "Uninstall failed"), err)
		return
	}
	fmt.Println("  " + green(agent.Tr("✓ 服务已卸载", "✓ Service uninstalled")))
	fmt.Println(agent.Tr("  配置、缓冲、日志留在 "+dataDir()+"，不需要可以手动删掉。", "  Config, spool, and logs remain in "+dataDir()+"; delete manually if no longer needed."))
}

func (m *menu) restart(wasRunning bool) {
	since := time.Now()
	if err := restartService(); err != nil {
		fail(agent.Tr("重启失败", "Restart failed"), err)
		return
	}
	if wasRunning {
		fmt.Println("  " + green(agent.Tr("✓ 服务已重启", "✓ Service restarted")))
	} else {
		fmt.Println("  " + green(agent.Tr("✓ 服务已启动", "✓ Service started")))
	}
	reportStarted(since)
}

func (m *menu) stop() {
	if err := stopService(); err != nil {
		fail(agent.Tr("停止失败", "Stop failed"), err)
		return
	}
	fmt.Println("  " + green(agent.Tr("✓ 服务已停止", "✓ Service stopped")))
	fmt.Println(agent.Tr("  开机后还会自动运行；不想要了就选“卸载服务”。", `  It will still start on next boot; choose "Uninstall service" to remove it.`))
}

func (m *menu) status(s menuState) {
	switch {
	case !s.installed:
		kv(agent.Tr("服务", "Service"), yellow(agent.Tr("未安装", "Not installed")))
	case s.running:
		kv(agent.Tr("服务", "Service"), green(agent.Tr("运行中", "Running")))
	default:
		kv(agent.Tr("服务", "Service"), yellow(agent.Tr("已停止", "Stopped")))
	}
	if st, err := agent.ReadStatus(spoolDir()); err != nil {
		kv(agent.Tr("探测点", "Agent"), agent.Tr("还没运行过", "Not started yet"))
	} else {
		txt, _ := st.Report(time.Now())
		for _, l := range strings.Split(strings.TrimRight(txt, "\n"), "\n") {
			fmt.Println("  " + l)
		}
	}
	fmt.Println()
	kv(agent.Tr("配置", "Config"), configPath())
	kv(agent.Tr("日志", "Log"), dataDir()+string(os.PathSeparator)+"linewise.log")
	kv(agent.Tr("中心", "Server"), m.cfg.Server)
}

// runHere 在当前窗口直接运行，按 Ctrl+C 回到菜单（服务在运行时菜单不给这一项，免得误操作重复测量）。
func (m *menu) runHere() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := runInteractive(ctx, m.cfg.Server, m.cfg.Token, spoolDir(), m.cfg.LogLevel, agent.Tr("按 Ctrl+C 回到菜单", "Press Ctrl+C to return to menu"), nil)
	if err != nil && ctx.Err() == nil {
		m.header()
		fail(agent.Tr("直接运行出错", "Foreground run failed"), err)
		fmt.Println()
		m.ask(dim(agent.Tr("按回车回到菜单", "Press Enter to return to menu")))
	}
}
