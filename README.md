# linewise-agent

The Linewise probing agent: runs on an always-on PC, NAS, or router at home, continuously measures packet loss and latency to VPS provider test IPs, and reports results to the Linewise server so you can see which VPS is most stable from your own ISP. This repository contains the complete agent source code; the server (ingestion, storage, stats UI) lives in a separate repo.

The agent only sends ICMP ping and TCP:80 probes to addresses in the target list from the server and reports measurements only to that server. Hop IPs from route traces are queried via DNS against Team Cymru to resolve carrier ASNs.

Build from source: `go build ./cmd/linewise-agent`

Claim a token, download binaries, and view install steps: <https://linewise.zhiwei.show/>

License: MIT, see [LICENSE](LICENSE).

---

Linewise 的探测点程序：跑在你家里常开的电脑、NAS 或软路由上，持续测量到各 VPS 商家测试 IP 的丢包和延迟，
上报到 Linewise 中心，帮你挑出你这条线路上最稳的 VPS。这里是探测点的全部源码；中心（收数据、出统计页）不在这个仓库。

程序只对中心发来的目标清单发 ping 和 TCP:80 连接，测量结果只上报到中心；线路追踪的逐跳 IP 会经 DNS 向 Team Cymru 查询所属运营商（AS 号）。

自己编译：`go build ./cmd/linewise-agent`

领取、下载和安装步骤见演示首页：<https://linewise.zhiwei.show/>

许可：MIT，见 [LICENSE](LICENSE)。
