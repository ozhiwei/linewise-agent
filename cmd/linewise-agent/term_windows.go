package main

import "golang.org/x/sys/windows"

// termSize 返回控制台窗口的列数和行数；stdout 不是控制台时 ok = false。
func termSize() (w, h int, ok bool) {
	var info windows.ConsoleScreenBufferInfo
	if windows.GetConsoleScreenBufferInfo(windows.Stdout, &info) != nil {
		return 0, 0, false
	}
	r := info.Window
	return int(r.Right-r.Left) + 1, int(r.Bottom-r.Top) + 1, true
}

// enableVT 打开控制台的 ANSI 控制序列支持（Windows 10 起才有），面板靠它原地刷新。
func enableVT() bool {
	var mode uint32
	if windows.GetConsoleMode(windows.Stdout, &mode) != nil {
		return false
	}
	return windows.SetConsoleMode(windows.Stdout, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
