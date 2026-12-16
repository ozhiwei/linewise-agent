//go:build !windows

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// termSize 返回终端的列数和行数；stdout 不是终端时 ok = false。
func termSize() (w, h int, ok bool) {
	ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Col == 0 {
		return 0, 0, false
	}
	return int(ws.Col), int(ws.Row), true
}

func enableVT() bool { return true }
