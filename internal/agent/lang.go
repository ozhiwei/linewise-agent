package agent

import (
	"os"
	"strings"
	"sync/atomic"
)

// currentLang 保存当前语言（"zh" 或 "en"），默认 "zh" 保证单测行为稳定；
// 程序启动时调用 SetLang(ResolveLang(...)) 按参数 > 环境变量 > 配置 > 系统语言初始化。
var currentLang atomic.Value

func init() {
	currentLang.Store("zh")
}

// Lang 返回当前语言（"zh" 或 "en"）。
func Lang() string {
	if v, ok := currentLang.Load().(string); ok && v == "en" {
		return "en"
	}
	return "zh"
}

// IsEnglish 返回当前是否为英文模式。
func IsEnglish() bool { return Lang() == "en" }

// SetLang 设置当前语言（支持 zh/zh-CN/en/en-US 等，不认识时回落到 zh）。
func SetLang(l string) {
	if NormalizeLang(l) == "en" {
		currentLang.Store("en")
		return
	}
	currentLang.Store("zh")
}

// Tr 按当前语言返回中文或英文文案。
func Tr(zh, en string) string {
	if IsEnglish() {
		return en
	}
	return zh
}

// NormalizeLang 把语言标签规整为 "zh"、"en" 或 ""（未指定/无效）。
func NormalizeLang(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "" {
		return ""
	}
	if i := strings.IndexAny(v, ".@"); i >= 0 {
		v = v[:i]
	}
	switch {
	case v == "zh" || strings.HasPrefix(v, "zh-") || strings.HasPrefix(v, "zh_"):
		return "zh"
	case v == "en" || strings.HasPrefix(v, "en-") || strings.HasPrefix(v, "en_"):
		return "en"
	default:
		return ""
	}
}

// ResolveLang 按优先级决定语言：命令行参数 > 环境变量 LINEWISE_LANG > 配置文件 > 本机系统语言。
func ResolveLang(flagVal, envVal, cfgVal string) string {
	for _, v := range []string{flagVal, envVal, cfgVal} {
		if l := NormalizeLang(v); l != "" {
			return l
		}
	}
	return DetectOSLang()
}

// EnvLang 读取环境变量 LINEWISE_LANG。
func EnvLang() string { return os.Getenv("LINEWISE_LANG") }
