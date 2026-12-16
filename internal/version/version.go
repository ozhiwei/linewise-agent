// Package version 是程序的版本号（语义化版本，如 v0.1.0；探测点和中心各自一套，ADR-0008）：tools/release-agent.sh、release-server.sh 发版时用
// -ldflags "-X linewise/internal/version.Version=<版本>" 编进去；本地开发构建是 dev。
package version

var Version = "dev"
