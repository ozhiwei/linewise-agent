package main

import (
	"strings"
	"testing"

	"linewise/internal/agent"
)

// labels 按显示顺序列出菜单项的名字，编号就是位置（从 1 开始）。
func labels(s menuState) string {
	var l []string
	for _, it := range menuItems(s) {
		l = append(l, it.label)
	}
	return strings.Join(l, "、")
}

func TestMenuItems(t *testing.T) {
	agent.SetLang("zh")
	cases := []struct {
		name string
		s    menuState
		want string
	}{
		{"未安装、token 通过", menuState{admin: true, token: tokenOK}, "安装服务、显示状态、直接运行、更换 token、语言 / Language、退出"},
		{"在运行：重启、停止、升级、卸载，不给直接运行", menuState{admin: true, installed: true, running: true, token: tokenOK}, "重启服务、停止服务、升级服务、卸载服务、显示状态、更换 token、语言 / Language、退出"},
		{"已停止：启动、升级、卸载", menuState{admin: true, installed: true, token: tokenOK}, "启动服务、升级服务、卸载服务、显示状态、直接运行、更换 token、语言 / Language、退出"},
		{"没有管理员权限", menuState{installed: true, running: true, token: tokenOK}, "显示状态、更换 token、语言 / Language、退出"},
		{"token 失效：不能安装、不能直接运行，卸载停止升级照常", menuState{admin: true, installed: true, running: true, token: tokenRejected}, "重启服务、停止服务、升级服务、卸载服务、显示状态、更换 token、语言 / Language、退出"},
		{"连不上中心、未安装", menuState{admin: true, token: tokenUnreachable}, "显示状态、更换 token、语言 / Language、退出"},
		{"还没有 token", menuState{admin: true, token: tokenMissing}, "显示状态、更换 token、语言 / Language、退出"},
		{"没权限读配置", menuState{installed: true, running: true, token: tokenUnreadable}, "显示状态、更换 token、语言 / Language、退出"},
	}
	for _, c := range cases {
		if got := labels(c.s); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

func TestMenuItemsEnglish(t *testing.T) {
	defer agent.SetLang("zh")
	agent.SetLang("en")
	got := labels(menuState{admin: true, token: tokenOK})
	want := "Install service、Show status、Run in foreground、Change token、语言 / Language、Quit"
	if got != want {
		t.Fatalf("en menu:\n got %s\nwant %s", got, want)
	}
}

// 升级服务的说明：服务用的是别的程序文件时说“换成本程序”，否则说从 GitHub 下载。
func TestMenuUpgradeNote(t *testing.T) {
	agent.SetLang("zh")
	note := func(s menuState) string {
		for _, it := range menuItems(s) {
			if it.act == actUpgrade {
				return it.note
			}
		}
		return ""
	}
	if n := note(menuState{admin: true, installed: true, running: true}); !strings.Contains(n, "GitHub") {
		t.Errorf("服务就是本程序时: %q", n)
	}
	if n := note(menuState{admin: true, installed: true, running: true, other: true}); !strings.Contains(n, "换成本程序") {
		t.Errorf("服务用的是别的程序时: %q", n)
	}
}

func TestMenuItemsNoNotesOnServiceControls(t *testing.T) {
	for _, it := range menuItems(menuState{admin: true, installed: true, token: tokenOK}) {
		if it.label == "启动服务" && it.note != "" {
			t.Errorf("启动服务不该带备注：%q", it.note)
		}
	}
}

func TestPad(t *testing.T) {
	if got := pad("服务", 10); got != "服务      " {
		t.Fatalf("%q", got)
	}
	if got := pad("token", 10); got != "token     " {
		t.Fatalf("%q", got)
	}
}

func TestMenuKeys(t *testing.T) {
	const n = 5 // 5 项，光标 0..4
	cases := []struct {
		name   string
		cursor int
		in     string
		want   int
		res    keyResult
	}{
		{"↓ 下移", 0, "\x1b[B", 1, keyMove},
		{"↑ 上移", 2, "\x1b[A", 1, keyMove},
		{"↓ 到底回到第一项", 4, "\x1b[B", 0, keyMove},
		{"↑ 到顶跳到最后一项", 0, "\x1b[A", 4, keyMove},
		{"应用模式的方向键", 0, "\x1bOB", 1, keyMove},
		{"回车执行当前项", 3, "\r", 3, keyPick},
		{"换行也算回车", 1, "\n", 1, keyPick},
		{"数字只跳光标不执行", 0, "3", 2, keyMove},
		{"超出范围的数字不理", 1, "9", 1, keyNone},
		{"0 不理", 1, "0", 1, keyNone},
		{"Esc 退出", 2, "\x1b", 2, keyQuit},
		{"q 退出", 2, "q", 2, keyQuit},
		{"Ctrl+C 退出", 2, "\x03", 2, keyQuit},
		{"别的键不理", 2, "x", 2, keyNone},
		{"一次读到多个键：移动后回车", 0, "\x1b[B\x1b[B\r", 2, keyPick},
		{"数字后回车：执行那一项", 0, "4\r", 3, keyPick},
		{"不认识的控制序列整段跳过", 1, "\x1b[5~", 1, keyNone},
	}
	for _, c := range cases {
		got, res := menuKeys(c.cursor, n, []byte(c.in))
		if got != c.want || res != c.res {
			t.Errorf("%s: got (%d, %v) want (%d, %v)", c.name, got, res, c.want, c.res)
		}
	}
}
