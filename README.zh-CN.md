# linewise-agent

[English](README.md) | 简体中文

Linewise 的探测点程序，给想知道“从我家宽带连哪家 VPS 最稳”的人用。

把它装在家里常开的电脑、NAS 或软路由上，它会持续测量到各家 VPS 的丢包和延迟，你在网页上看排名。

## 快速开始

1. 打开 <https://linewise.zhiwei.show/>，领取 token。不用注册，token 只显示一次。
2. 从 [Releases](https://github.com/ozhiwei/linewise-agent/releases) 下载对应系统的程序。
3. 运行程序，把 `<token>` 换成你的 token。
4. 几分钟后，打开领取时给的私密页面看排名。

**Linux**（程序存为 `/opt/linewise/linewise-agent`）：

```sh
sudo chmod +x /opt/linewise/linewise-agent
sudo /opt/linewise/linewise-agent run -token <token>
```

**Windows**（在管理员终端里，进入程序所在的文件夹）：

```powershell
.\linewise-agent-<版本>-windows-amd64.exe run -token <token>
```

领取页面会给出填好 token 和版本号的完整命令。

## 常用命令

| 命令 | 作用 |
|---|---|
| `run` | 在当前窗口运行 |
| `install` | 装成开机自启的后台服务 |
| `status` | 查看运行状态 |
| `upgrade` | 升级到最新版本 |
| `uninstall` | 卸载后台服务 |

不带命令直接运行，会打开交互菜单。

## 会连接哪里

| 连接对象 | 用途 |
|---|---|
| 目标清单里的地址 | 用 ping 或 TCP 连接测量，并追踪线路；TCP 端口由中心下发，默认 80 和 443 |
| Linewise 中心 | 获取目标清单，上报测量结果和线路 |
| Team Cymru（经 DNS） | 查询线路上每一跳 IP 属于哪家运营商 |
| GitHub | 仅在升级时检查和下载新版本 |

测量结果只上报到中心。

## 自己编译

需要 Go 1.25 或更高版本：

```sh
go build ./cmd/linewise-agent
```

这里是探测点的全部源码。中心负责收数据和展示网页，不在这个仓库里。

## 许可

[MIT](LICENSE)
