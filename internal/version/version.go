// Package version 是程序的版本号（探测点是语义化版本如 v0.1.0，中心上线前是提交号，ADR-0008）：tools/release-agent.sh、deploy-server.sh 用
// -ldflags "-X linewise/internal/version.Version=<版本>" 编进去；本地开发构建是 dev。
package version

// Dev 是本地开发构建的版本号。
const Dev = "dev"

var Version = Dev
