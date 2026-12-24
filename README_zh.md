# GemGo — 面向 Gemini 桌面端、网页版与手机 App 的 macOS MCP 服务器

[![Release](https://img.shields.io/github/v/release/tronstudio/GemGo?style=flat-square&color=0969da)](https://github.com/tronstudio/GemGo/releases)
[![macOS](https://img.shields.io/badge/macOS-Apple%20Silicon%20%7C%20Intel-black?style=flat-square&logo=apple)](https://github.com/tronstudio/GemGo/releases)
[![Go](https://img.shields.io/badge/Go-1.22%2B%20%E9%9B%B6%E4%BE%9D%E8%B5%96-00ADD8?style=flat-square&logo=go)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-green?style=flat-square)](LICENSE)

[English](README.md) | **简体中文**

![GemGo — Turn your Gemini into 10× Antigravity](docs/assets/hero.png)

零依赖单文件 **macOS Gemini MCP 服务器**：让你在 **Gemini Desktop**、**Gemini 网页版**和**手机 Gemini App**（通过自定义连接器 + OAuth 2.1 + Tailscale Funnel）里直接执行本机终端命令、管理后台长任务并读取本地 Chrome 网页正文，彻底解决 macOS 沙盒拦截、`npx`/`uvx` 报错和 30 秒超时断连。

## 为什么做 GemGo？

GitHub 上绝大多数 MCP 都是为 Claude Desktop 写的 Node.js（`npx`）或 Python（`.venv`）方案，直接挂到 **Gemini Desktop (macOS)** 时经常踩坑：
- **严格的沙盒与 `PATH` 剥离**：`npx` / `uvx` / Python `.venv` 经常拉不起或被拦截访问本地目录。
- **25–30 秒强制超时**：跑长命令容易卡死心跳导致断连。
- **Homebrew 升级断链**：Python/Node 升个小版本就会导致软链和 macOS TCC 磁盘权限失效。
- **手机端用不了**：纯本地 `stdio` MCP 在 Gemini 网页版和手机 App 里无法 `@` 到。

**GemGo 用一个 ~6 MB 的纯 Go 标准库静态二进制彻底解决以上所有问题（零第三方依赖）。**

## 架构图

![GemGo — Control your Mac from your phone](docs/assets/remote-flow.png)

## 核心特性

![GemGo — 10× Quota, 15ms Local & Real HTTP MCP](docs/assets/highlights.png)

- **单文件双模式**：同一个 `CGO_ENABLED=0` Go 二进制，默认是轻量 `stdio` 桥，加 `--daemon` 是 `LaunchAgent` 后台守护进程。
- **全链路 Unix Socket，15ms 响应**：零文件轮询、零外部运行时依赖，不卡协议心跳。
- **防超时自动转后台**：`run_shell` 最多同步等 18 秒，超时自动转后台并返回 `job_id`，绝不撞客户端超时红线。
- **完整进程组清理**：子进程启用 `Setpgid: true`，取消/超时时对整棵进程组先 `SIGTERM` 等 500ms 再 `SIGKILL`，杜绝孤儿进程。
- **可选远程模式（`--remote`）**：内置极简 Streamable HTTP `/mcp` + OAuth 2.1（DCR + PKCE S256 + 10 分钟一次性配对码 + Token 摘要落盘）。配合免费 **Tailscale Funnel**，**0 元、无需服务器、无需买域名**即可在手机 Gemini App 里 `@` 本机。
- **可选防压缩掉线文件信箱（`--file-ipc`）**：默认关闭的本地 `inbox/outbox` 通道（`~/.gemgo/file-ipc/`）。在 Gemini 桌面端已挂载本地目录时，即使长对话上下文压缩导致 `@gemgo` MCP 掉线，也能零权限弹窗无缝调用 GemGo 全部工具。
- **安装期 TCC 权限预热**：`install.sh` 装完时主动访问一次桌面/文稿/下载目录，趁你在电脑前一次性点掉 macOS 授权弹窗，避免出门手机远程调用时卡权限。

## 前置条件

- **macOS（Apple Silicon 或 Intel）**。全功能零外部运行时依赖——不需要 Node.js、Python 或 Playwright。
- `install.sh` 默认直接从 GitHub Releases 下载预编译二进制并校验 SHA-256，无需安装 Go；仅从源码编译时需要 Go 1.22+。
- 可选的 Chrome 标签页与正文读取只需开启远程调试端口（默认 `9222`，可用 `GEMGO_CDP_PORT` 修改），GemGo 通过纯 Go 标准库 HTTP + WebSocket 直连 Chrome CDP。

## 快速开始

### 1. 纯本地模式（仅 Gemini Desktop，不监听任何端口）

**方式 A：一行安装**（自动下载预编译二进制 + 配置 LaunchAgent + 预热 TCC 权限，无需安装 Go）：

```bash
curl -fsSL https://raw.githubusercontent.com/tronstudio/GemGo/main/install.sh | bash
```

**方式 B：Homebrew 安装**：

```bash
brew install tronstudio/tap/gemgo
brew services start gemgo
```

或从源码编译安装：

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
curl -fsSL https://raw.githubusercontent.com/tronstudio/GemGo/main/install.sh | bash -s -- --remote
```

*（在本地克隆目录中也可直接运行 `bash install.sh --remote`。）*

用免费 **Tailscale Funnel** 暴露 `127.0.0.1:18765`（永久免费 HTTPS 域名，重启不变）：

```bash
brew install tailscale
tailscale funnel --bg 18765
```

接着 3 步完成手机/网页端连接：
1. 打开 [Gemini 连接器设置](https://gemini.google.com/customize/connectors)，添加 `https://<你的机器名>.tailxxxx.ts.net/mcp`（客户端 ID 和密钥留空即可）。
2. 在 Mac 终端运行 `~/.gemgo/gemgo pair` 获取 10 分钟一次性配对码（`XXXX-XXXX`）。
3. 在弹出的授权页输入配对码确认，新开对话输入 `@gemgo` 即可在手机上遥控 Mac！

### 3. 防压缩掉线文件信箱模式（`--file-ipc`，可选）

在 Gemini 桌面端长对话中，触发上下文压缩有时会导致 `@gemgo` MCP 掉线。如果你习惯在会话中挂载本机目录（如 `~`），可以开启可选的 **File-IPC 文件信箱通道**，实现零弹窗、永不因压缩断联的本机调用：

```bash
bash install.sh --file-ipc
# 也可与远程模式同时开启：
bash install.sh --remote --file-ipc
```

开启后，可通过内置脚本直接调用 GemGo 全部工具（`run_shell`、`run_background`、`job_status`、`chrome8888_tabs` 等）：

```bash
python3 ~/.gemgo/file-ipc/call.py run_shell '{"command":"echo hello","cwd":"~"}'
```

请求会从 `~/.gemgo/file-ipc/inbox/` 原子认领，由宿主机守护进程执行（自动拒绝 `__pair` 等内部管理指令）并原子写回 `outbox/`（超过 24 小时自动清理）。该模式**默认关闭**，仅建议在个人受控 Mac 上启用。

### 管理远程授权

```bash
~/.gemgo/gemgo tokens      # 按客户端统计活跃的访问令牌和刷新令牌
~/.gemgo/gemgo revoke-all  # 立即撤销全部远程令牌并保存
```

守护进程须以远程模式运行；撤销令牌不会删除已注册客户端。系统最多允许 32 个客户端、64 个活跃授权表单和 16 个并发任务；注册每来源每分钟最多 10 次，授权和令牌请求各最多 30 次。超过 7 天的已完成任务和日志在启动时及每小时清理，桥接日志超过 5 MiB 时轮转。


## 环境变量配置

- `GEMGO_DEFAULT_CWD`：默认工作目录（默认为当前用户的 `$HOME`）。
- `GEMGO_CDP_PORT`：可选的本机 Chrome CDP 端口（默认 `9222`）。
- `GEMGO_LISTEN`：`--remote` 模式监听地址（默认 `127.0.0.1:18765`）。
- `GEMGO_TRUST_PROXY_HEADERS`：默认按直连 TCP 地址限流（仅监听回环地址）。仅当本机代理会覆盖或追加经验证的客户端地址到 `X-Forwarded-For` 最后一项且无法绕过代理时，才可设为 `1`；否则该请求头可能被伪造。
- `GEMGO_PUBLIC_URL`：显式指定公网 HTTPS 地址（可选，不填则自动从请求头推导）。

## 安全边界说明

- **完整当前用户 Shell 权限**：`run_shell` / `run_background` 以当前 macOS 用户身份执行 `/bin/bash -lc`（并已预热桌面/文稿/下载目录权限），具备与本机终端相同的读写与执行能力。
- **防范 Prompt Injection**：仅在你信任的 Gemini 个人账号下连接 GemGo；读取不可信网页或外部内容时，注意不要让模型直接执行未经确认的破坏性命令。
- **最小暴露面**：本地模式不监听任何网络端口；远程模式强制只绑定回环地址，并通过 OAuth 2.1（PKCE S256 + 10 分钟一次性配对码 + Refresh Token 轮换与重放吊销）保护；可选 `--file-ipc` 默认关闭，内置符号链接/超大请求/管理指令拦截，仅建议在个人单用户受控电脑上启用。可随时执行 `~/.gemgo/gemgo revoke-all` 撤销全部远程令牌。

## License

MIT
