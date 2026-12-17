//go:build !windows

package agent

import (
	"os"
	"strings"
)

// DetectOSLang 按 POSIX 区域环境变量判断系统语言：zh 开头返回 "zh"，其余返回 "en"。
func DetectOSLang() string {
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		v := strings.TrimSpace(os.Getenv(k))
		if v == "" {
			continue
		}
		if NormalizeLang(v) == "zh" {
			return "zh"
		}
		return "en"
	}
	return "en"
}
