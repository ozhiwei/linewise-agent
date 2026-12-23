package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"linewise/internal/agent"
)

// Windows：探测点装成系统服务 linewise（显示名“Linewise 探测点”），服务管理器用 `linewise-agent service` 启动它。

const svcName = "linewise"

func elevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

func adminHint() []string {
	if agent.IsEnglish() {
		return []string{"To install the service or run in foreground, press q/Esc to exit,", `then right-click linewise-agent.exe → "Run as administrator".`}
	}
	return []string{"要安装服务或在窗口里运行，请先退出，", "再右键 linewise-agent.exe →“以管理员身份运行”。"}
}

// serviceState 不需要管理员权限也能查。
func serviceState() (installed, running bool) {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false, false
	}
	defer windows.CloseServiceHandle(m)
	name, _ := windows.UTF16PtrFromString(svcName)
	h, err := windows.OpenService(m, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false, false
	}
	defer windows.CloseServiceHandle(h)
	var st windows.SERVICE_STATUS
	if windows.QueryServiceStatus(h, &st) != nil {
		return true, false
	}
	return true, st.CurrentState == windows.SERVICE_RUNNING
}

// openService 连上服务管理器打开 linewise 服务；用完调 close。
func openService() (s *mgr.Service, close func(), err error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, nil, err
	}
	if s, err = m.OpenService(svcName); err != nil {
		m.Disconnect()
		return nil, nil, fmt.Errorf("%s: %w", agent.Tr("服务没有安装", "service is not installed"), err)
	}
	return s, func() { s.Close(); m.Disconnect() }, nil
}

func installService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	entry, err := prepareEntry()
	if err != nil {
		return err
	}
	s, err := m.CreateService(svcName, entry, mgr.Config{
		DisplayName: agent.Tr("Linewise 探测点", "Linewise Agent"),
		Description: svcDescription(dataDir()),
		StartType:   mgr.StartAutomatic,
	}, "service")
	if err != nil {
		return fmt.Errorf("%s: %w", agent.Tr("安装服务失败", "failed to install service"), err)
	}
	defer s.Close()
	s.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: time.Minute}}, 24*3600) // 出错退出 1 分钟后自动重启
	s.SetRecoveryActionsOnNonCrashFailures(true)
	if err := s.Start(); err != nil {
		return fmt.Errorf("%s: %w", agent.Tr("服务装好了但启动失败", "service installed but failed to start"), err)
	}
	return nil
}

func svcDescription(data string) string {
	return agent.Tr("测量到各 VPS 的丢包和延迟并上报中心。配置、缓冲、日志在 "+data, "Measures packet loss and latency to VPS targets and reports to Linewise server. Data in "+data)
}

// registerService 让服务运行 exe（固定入口软链），data 是写进服务说明的数据目录。
func registerService(exe, data string) error {
	s, close, err := openService()
	if err != nil {
		return err
	}
	defer close()
	c, err := s.Config()
	if err != nil {
		return err
	}
	c.BinaryPathName = syscall.EscapeArg(exe) + " service"
	c.Description = svcDescription(data)
	if err := s.UpdateConfig(c); err != nil {
		return fmt.Errorf("%s: %w", agent.Tr("修改服务失败", "failed to update service"), err)
	}
	return nil
}

// serviceProgram 是服务登记的程序路径（服务命令行里 service 参数前面的部分）。
func serviceProgram() (string, error) {
	s, close, err := openService()
	if err != nil {
		return "", err
	}
	defer close()
	c, err := s.Config()
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(c.BinaryPathName)
	if strings.HasPrefix(p, `"`) {
		if i := strings.Index(p[1:], `"`); i >= 0 {
			return p[1 : i+1], nil
		}
	}
	return strings.TrimSuffix(p, " service"), nil
}

func uninstallService() error {
	s, close, err := openService()
	if err != nil {
		return err
	}
	defer close()
	stopAndWait(s)
	return s.Delete()
}

// restartService：在运行就先停再启动，停着就直接启动。
func restartService() error {
	s, close, err := openService()
	if err != nil {
		return err
	}
	defer close()
	if err := stopAndWait(s); err != nil {
		return err
	}
	return s.Start()
}

func stopService() error {
	s, close, err := openService()
	if err != nil {
		return err
	}
	defer close()
	return stopAndWait(s)
}

// stopAndWait 让服务停下并等它真正停住（最多 30 秒）；本来就停着不算错。
func stopAndWait(s *mgr.Service) error {
	st, err := s.Query()
	if err != nil {
		return err
	}
	if st.State == svc.Stopped {
		return nil
	}
	if st.State != svc.StopPending {
		if _, err := s.Control(svc.Stop); err != nil {
			return fmt.Errorf("%s: %w", agent.Tr("停止服务失败", "failed to stop service"), err)
		}
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if st, err = s.Query(); err != nil || st.State == svc.Stopped {
			return err
		}
	}
	return errors.New(agent.Tr("服务 30 秒内没有停下来", "service did not stop within 30 seconds"))
}

// runService 由服务管理器启动（linewise-agent service），不要手动运行。
func runService() error {
	return svc.Run(svcName, handler{})
}

type handler struct{}

func (handler) Execute(_ []string, r <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	st <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serviceAgent(ctx) }()
	st <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				st <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				st <- svc.Status{State: svc.StopPending}
				cancel()
				<-done
				slog.Info(agent.Tr("探测点停止", "agent stopped"))
				return false, 0
			}
		case err := <-done:
			slog.Error(agent.Tr("探测点退出", "agent exited"), "err", err)
			return true, 1 // 非 0 退出码让服务管理器按恢复设置重启
		}
	}
}
