//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"linewise/internal/agent"
)

// Linux：探测点装成 systemd 服务 linewise.service（以 root 运行），systemd 用 `linewise-agent service` 启动它。

const unitPath = "/etc/systemd/system/linewise.service"

func elevated() bool { return os.Geteuid() == 0 }

func adminHint() []string {
	if agent.IsEnglish() {
		return []string{"To install the service or run in foreground, press q/Esc to exit", "and run as root: sudo " + os.Args[0]}
	}
	return []string{"要安装服务或在窗口里运行，请先退出，", "再用 root 运行：sudo " + os.Args[0]}
}

func serviceState() (installed, running bool) {
	if _, err := os.Stat(unitPath); err != nil {
		return false, false
	}
	return true, exec.Command("systemctl", "is-active", "--quiet", "linewise").Run() == nil
}

func systemctl(args ...string) error {
	var out bytes.Buffer
	cmd := exec.Command("systemctl", args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl %s: %v %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return nil
}

func installService() error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New(agent.Tr("这台机器没有 systemd（找不到 systemctl），装不了服务；可以选“直接运行”", `systemd not found (no systemctl); cannot install service — use "Run in foreground" instead`))
	}
	entry, err := prepareEntry()
	if err != nil {
		return err
	}
	if err := registerService(entry, dataDir()); err != nil {
		return err
	}
	if err := systemctl("enable", "--now", "linewise"); err != nil {
		return fmt.Errorf("%s: %w", agent.Tr("服务装好了但启动失败", "service installed but failed to start"), err)
	}
	return nil
}

// registerService 让服务运行 exe（固定入口软链），data 是写进服务说明的数据目录。
func registerService(exe, data string) error {
	desc := agent.Tr("Linewise 探测点（配置、缓冲、日志在 "+data+"）", "Linewise Agent (config, spool, logs in "+data+")")
	unit := fmt.Sprintf(`[Unit]
Description=%s
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=%s service
Restart=on-failure
RestartSec=60

[Install]
WantedBy=multi-user.target
`, desc, exe)
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return fmt.Errorf("%s: %w", agent.Tr("写服务文件失败", "failed to write unit file"), err)
	}
	return systemctl("daemon-reload")
}

// serviceProgram 是服务登记的程序路径（服务文件里 ExecStart 的程序）。
func serviceProgram() (string, error) {
	b, err := os.ReadFile(unitPath)
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "ExecStart="); ok {
			return strings.TrimSuffix(strings.TrimSpace(v), " service"), nil
		}
	}
	return "", fmt.Errorf("%s: %s", agent.Tr("服务文件里没有 ExecStart", "no ExecStart in unit file"), unitPath)
}

func uninstallService() error {
	systemctl("disable", "--now", "linewise") // 停不下来也继续删
	if err := os.Remove(unitPath); err != nil {
		return err
	}
	return systemctl("daemon-reload")
}

func restartService() error { return systemctl("restart", "linewise") }

func stopService() error { return systemctl("stop", "linewise") }

// runService 由 systemd 启动（linewise-agent service），不要手动运行；出错退出后 systemd 1 分钟后重启它。
func runService() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return serviceAgent(ctx)
}
