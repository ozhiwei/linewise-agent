package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// config 是 linewise-data/linewise.json：菜单里填 token 时写入，服务和直接运行都读它。
// 中心地址不在菜单里问，要改就手动改这个文件，然后在菜单里重启服务。
type config struct {
	Server   string `json:"server"`
	Token    string `json:"token"`
	LogLevel string `json:"log_level"`      // debug、info、warn、error
	Lang     string `json:"lang,omitempty"` // zh / en，空 = 跟随系统语言
}

func configPath() string { return filepath.Join(dataDir(), "linewise.json") }

// loadConfig 读配置；文件不存在时返回默认值（token 为空），没有错误。
func loadConfig() (config, error) { return loadConfigIn(dataDir()) }

// loadConfigIn 读数据目录 dir 里的配置（换服务程序时读旧目录的）。
func loadConfigIn(dir string) (config, error) {
	c := config{Server: defaultServer, LogLevel: "info"}
	b, err := os.ReadFile(filepath.Join(dir, "linewise.json"))
	if os.IsNotExist(err) {
		return c, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if c.Server == "" {
		c.Server = defaultServer
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	return c, err
}

func saveConfig(c config) error {
	if err := os.MkdirAll(dataDir(), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, configPath())
}
