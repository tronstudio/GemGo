# GemGo

[English](README.md) | **简体中文**

**专为 macOS 版 Gemini 打造的零依赖 Go 单文件 MCP 桥与后台守护进程** —— 同时支持 **本地 Gemini Desktop（Unix Socket 毫秒直连）** 与 **远程 Gemini 网页版 / 手机 App（`--remote` OAuth 2.1 + Tailscale Funnel / Cloudflare Tunnel）**。

## 为什么做 GemGo？

GitHub 上绝大多数 MCP 都是为 Claude Desktop 写的 Node.js（`npx`）或 Python（`.venv`）方案，直接挂到 **Gemini Desktop (macOS)** 时经常踩坑：
- **严格的沙盒与 `PATH` 剥离**：`npx` / `uvx` / Python `.venv` 经常拉不起或被拦截访问本地目录。
- **25–30 秒强制超时**：跑长命令容易卡死心跳导致断连。
- **Homebrew 升级断链**：Python/Node 升个小版本就会导致软链和 macOS TCC 磁盘权限失效。
- **手机端用不了**：纯本地 `stdio` MCP 在 Gemini 网页版和手机 App 里无法 `@` 到。

**GemGo 用一个 ~6 MB 的纯 Go 标准库静态二进制彻底解决以上所有问题（零第三方依赖）。**

## 架构图

```mermaid
flowchart LR
    subgraph Local["macOS 本机（Gemini Desktop）"]
        GD["Gemini Desktop<br/>（沙盒内）"] -->|stdio JSON-RPC 2.0| Bridge["gemgo<br/>（无状态轻量桥）"]
        Bridge -->|Unix Domain Socket<br/>0600，约 15ms| Daemon
    end

    subgraph Remote["远程（Gemini 网页版 / 手机 App）"]
        GW["Gemini 网页 / 手机 App"] -->|HTTPS + OAuth 2.1 PKCE<br/>10 分钟一次性配对码| Tunnel["Tailscale Funnel /<br/>Cloudflare Tunnel"]
        Tunnel -->|127.0.0.1:18765| Daemon
    end

    subgraph Core["沙盒外（LaunchAgent 常驻）"]
        Daemon["gemgo --daemon<br/>（单文件原生二进制）"] --> Shell["Shell 与后台长任务<br/>（Setpgid 进程组清理）"]
        Daemon --> CDP["可选 Chrome CDP<br/>（标签页与正文读取）"]
    end
```

## 核心特性

- **单文件双模式**：同一个 `CGO_ENABLED=0` Go 二进制，默认是轻量 `stdio` 桥，加 `--daemon` 是 `LaunchAgent` 后台守护进程。
- **全链路 Unix Socket，15ms 响应**：零文件轮询、零外部运行时依赖，不卡协议心跳。
- **防超时自动转后台**：`run_shell` 最多同步等 18 秒，超时自动转后台并返回 `job_id`，绝不撞客户端超时红线。
- **完整进程组清理**：子进程启用 `Setpgid: true`，取消/超时时对整棵进程组先 `SIGTERM` 等 500ms 再 `SIGKILL`，杜绝孤儿进程。
- **可选远程模式（`--remote`）**：内置极简 Streamable HTTP `/mcp` + OAuth 2.1（DCR + PKCE S256 + 10 分钟一次性配对码 + Token 摘要落盘）。配合免费 **Tailscale Funnel**，**0 元、无需服务器、无需买域名**即可在手机 Gemini App 里 `@` 本机。
- **安装期 TCC 权限预热**：`install.sh` 装完时主动访问一次桌面/文稿/下载目录，趁你在电脑前一次性点掉 macOS 授权弹窗，避免出门手机远程调用时卡权限。

## 快速开始

### 1. 纯本地模式（仅 Gemini Desktop，不监听任何端口）

```bash
git clone https://github.com/tronstudio/GemGo.git
cd GemGo
bash install.sh
```

在 **Gemini Desktop → 设置 → MCP 服务器** 中添加名称 `gemgo`，命令填：
```text
/Users/<你的用户名>/.gemgo/gemgo
```

### 2. 本地 + 远程模式（电脑桌面端 + 手机 App / 网页版通吃）

```bash
bash install.sh --remote
```

用免费 **Tailscale Funnel** 暴露 `127.0.0.1:18765`（永久免费 HTTPS 域名，重启不变）：

```bash
brew install tailscale
tailscale funnel --bg 18765
```

接着 3 步完成手机/网页端连接：
1. 打开 [Gemini 连接器设置](https://gemini.google.com/customize/connectors)，添加 `https://<你的机器名>.tailxxxx.ts.net/mcp`（客户端 ID 和密钥留空即可）。
2. 在 Mac 终端运行 `~/.gemgo/gemgo pair` 获取 10 分钟一次性配对码（`XXXX-XXXX`）。
3. 在弹出的授权页输入配对码确认，新开对话输入 `@gemgo` 即可在手机上遥控 Mac！

## 环境变量配置

- `GEMGO_DEFAULT_CWD`：默认工作目录（默认为当前用户的 `$HOME`）。
- `GEMGO_CDP_PORT`：可选的本机 Chrome CDP 端口（默认 `8888`）。
- `GEMGO_LISTEN`：`--remote` 模式监听地址（默认 `127.0.0.1:18765`）。
- `GEMGO_PUBLIC_URL`：显式指定公网 HTTPS 地址（可选，不填则自动从请求头推导）。

## License

MIT
