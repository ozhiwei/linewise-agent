# linewise-agent

English | [简体中文](README.zh-CN.md)

The probing agent for Linewise, for anyone asking "which VPS is most stable from my home connection?"

Run it on an always-on PC, NAS, or router. It continuously measures packet loss and latency to VPS providers, and you see the rankings on a web page.

## Quick start

1. Open <https://linewise.zhiwei.show/> and claim a token. No sign-up; the token is shown only once.
2. Download the binary for your system from [Releases](https://github.com/ozhiwei/linewise-agent/releases).
3. Run it, replacing `<token>` with your token.
4. After a few minutes, open the private page you were given to see your rankings.

**Linux** (binary saved as `/opt/linewise/linewise-agent`):

```sh
sudo chmod +x /opt/linewise/linewise-agent
sudo /opt/linewise/linewise-agent run -token <token>
```

**Windows** (in an administrator terminal, from the folder with the binary):

```powershell
.\linewise-agent-<version>-windows-amd64.exe run -token <token>
```

The claim page shows the full commands with your token and the version filled in.

## Commands

| Command | What it does |
|---|---|
| `run` | Run in the current window |
| `install` | Install as a background service that starts on boot |
| `status` | Show the running status |
| `upgrade` | Upgrade to the latest version |
| `uninstall` | Remove the background service |

Run it without a command to open the interactive menu.

## What it connects to

| Destination | Purpose |
|---|---|
| Addresses in your target list | Measure with ping or TCP connections, and trace routes. The server sets the TCP ports; the defaults are 80 and 443 |
| Linewise server | Fetch the target list; report measurements and routes |
| Team Cymru (over DNS) | Look up which network each route hop belongs to |
| GitHub | Check for and download new versions, only when you upgrade |

Measurements are reported only to the Linewise server.

## Build from source

Requires Go 1.25 or later:

```sh
go build ./cmd/linewise-agent
```

This repository holds the complete agent source. The server, which collects data and serves the web pages, is not included.

## License

[MIT](LICENSE)
