//go:build windows

package agent

import "golang.org/x/sys/windows"

var procGetUserDefaultUILanguage = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetUserDefaultUILanguage")

// DetectOSLang 调用 Win32 GetUserDefaultUILanguage 判断系统界面语言：
// 主语言 ID（低 10 位）为 0x04（LANG_CHINESE）返回 "zh"，其余返回 "en"。
func DetectOSLang() string {
	r, _, _ := procGetUserDefaultUILanguage.Call()
	if r&0x3ff == 0x04 {
		return "zh"
	}
	return "en"
}
