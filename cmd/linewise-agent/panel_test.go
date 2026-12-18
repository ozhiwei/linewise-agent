package main

import (
	"strings"
	"testing"

	"linewise/internal/agent"
)

func TestRender(t *testing.T) {
	out := render([]string{"第一行很长很长", "abcdefghij", "第三行"}, 9, 3)
	want := "\x1b[H第一行很\x1b[K\r\nabcdefgh\x1b[K\r\n\x1b[J" // 宽 9 留 1 列；高 3 只画 2 行
	if out != want {
		t.Fatalf("%q", out)
	}
	if strings.Contains(render([]string{"x"}, 10, 0), "x") {
		t.Fatal("zero height should draw nothing")
	}
}

func TestInstallHintLines(t *testing.T) {
	defer agent.SetLang("zh")

	agent.SetLang("zh")
	zhLinux := installHintLines("linux", "/opt/linewise/linewise-agent", defaultServer, "lw_tok123")
	if len(zhLinux) != 2 || !strings.Contains(zhLinux[0], "开机后台服务") || zhLinux[1] != "  sudo /opt/linewise/linewise-agent install -token lw_tok123" {
		t.Fatalf("zh linux hint: %#v", zhLinux)
	}

	zhWin := installHintLines("windows", `C:\linewise\linewise-agent.exe`, "https://custom.example", "lw_tok123")
	if len(zhWin) != 2 || zhWin[1] != `  C:\linewise\linewise-agent.exe install -server https://custom.example -token lw_tok123` {
		t.Fatalf("zh windows hint: %#v", zhWin)
	}

	agent.SetLang("en")
	enLinux := installHintLines("linux", "/opt/linewise/linewise-agent", defaultServer, "lw_tok123")
	if len(enLinux) != 2 || !strings.Contains(enLinux[0], "auto-start service") || enLinux[1] != "  sudo /opt/linewise/linewise-agent install -token lw_tok123" {
		t.Fatalf("en linux hint: %#v", enLinux)
	}
}

func TestUsageTextSubcommands(t *testing.T) {
	defer agent.SetLang("zh")
	for _, lang := range []string{"zh", "en"} {
		agent.SetLang(lang)
		u := usageText()
		for _, sub := range []string{"run", "install", "start", "stop", "uninstall", "status"} {
			if !strings.Contains(u, sub) {
				t.Errorf("%s usage missing %s", lang, sub)
			}
		}
	}
}
