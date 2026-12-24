# GemGo — macOS MCP Server for Gemini Desktop, Web & Mobile

[![Release](https://img.shields.io/github/v/release/tronstudio/GemGo?style=flat-square&color=0969da)](https://github.com/tronstudio/GemGo/releases)
[![macOS](https://img.shields.io/badge/macOS-Apple%20Silicon%20%7C%20Intel-black?style=flat-square&logo=apple)](https://github.com/tronstudio/GemGo/releases)
[![Go](https://img.shields.io/badge/Go-1.22%2B%20Zero%20Deps-00ADD8?style=flat-square&logo=go)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-green?style=flat-square)](LICENSE)

**English** | [简体中文](README_zh.md)

![GemGo — Turn your Gemini into 10× Antigravity](docs/assets/hero.png)

A zero-dependency, single-binary **Gemini MCP server for macOS** that lets you **run local shell commands, background jobs, and Chrome CDP page reads** directly from **Gemini Desktop**, **Gemini Web**, and the **Gemini Mobile App** (via Gemini Custom Connectors, OAuth 2.1, and Tailscale Funnel). Built to fix macOS sandbox blocks, `npx`/`uvx` failures, and 30s MCP timeouts.

## Why GemGo?

Most MCP servers on GitHub are built for Claude Desktop using Node.js (`npx`) or Python (`.venv`). When mounted in **Gemini Desktop for macOS**, they frequently suffer from:
- **Strict macOS Sandbox & stripped `PATH`**: `npx`/`uvx`/Python `.venv` fail to spawn or get blocked from reading local folders.
- **~25–30s client timeouts**: long-running shell commands hang or drop the MCP connection.
- **Homebrew upgrade breakage**: Python/Node minor upgrades break symlinks and invalidate macOS TCC permissions.
- **No mobile access**: local `stdio` MCPs cannot be `@`-mentioned from the Gemini Web or Mobile App.

**GemGo solves all of these with one ~6 MB static Go binary (pure standard library, zero external dependencies).**

## Architecture

![GemGo — Control your Mac from your phone](docs/assets/remote-flow.png)

## Key Features

![GemGo — 10× Quota, 15ms Local & Real HTTP MCP](docs/assets/highlights.png)

- **Single Binary, Dual Mode**: One `CGO_ENABLED=0` Go binary acts as both the lightweight `stdio` bridge and the `LaunchAgent` background daemon (`--daemon`).
- **Zero Polling, 15ms Latency**: Local bridge communicates with the daemon over a `0600` Unix Domain Socket (`~/.gemgo/daemon.sock`) with in-memory channel wakeups.
- **Anti-Timeout Background Jobs**: `run_shell` waits up to 18s synchronously and automatically hands off long tasks to background with a `job_id` — never hitting Gemini's client timeout.
- **Clean Process Group Cleanup**: Uses `Setpgid: true` and `SIGTERM → 500ms → SIGKILL` on the entire process group to prevent orphan child processes.
- **Optional Remote Mode (`--remote`)**: Built-in Streamable HTTP `/mcp` + OAuth 2.1 (DCR + PKCE S256 + 10-minute one-time pair code + persistent token hashes). Zero server or domain required when paired with free **Tailscale Funnel**.
- **Optional Compaction-Proof File-IPC Mailbox (`--file-ipc`)**: Opt-in local inbox/outbox watcher (`~/.gemgo/file-ipc/`) so Gemini Desktop (with a connected local folder) can still invoke every GemGo tool with zero permission popups even if long-chat context compaction drops `@gemgo` MCP.
- **TCC Permission Warmup**: `install.sh` triggers macOS Desktop/Documents/Downloads permission prompts upfront while you are at your Mac, preventing silent permission blocks when invoking remotely from your phone.

## Prerequisites

- **macOS (Apple Silicon or Intel)**. Zero runtime dependencies — no Node.js, no Python, no Playwright.
- **Prebuilt binaries** are downloaded automatically from GitHub Releases by `install.sh` (with SHA-256 verification). Go 1.22+ is only needed if you choose to build from source.
- For optional Chrome tab/page reading, simply launch Chrome with `--remote-debugging-port=9222` (or set `GEMGO_CDP_PORT`). GemGo talks directly to Chrome DevTools Protocol over pure Go standard-library HTTP & WebSocket.

## Quick Start

### 1. Local Mode (Gemini Desktop only — zero ports opened)

**Option A — One-line install** (downloads prebuilt macOS binary + LaunchAgent + TCC warmup, no Go required):

```bash
curl -fsSL https://raw.githubusercontent.com/tronstudio/GemGo/main/install.sh | bash
```

**Option B — Homebrew**:

```bash
brew install tronstudio/tap/gemgo
brew services start gemgo
```

Or build from source:

```bash
git clone https://github.com/tronstudio/GemGo.git
cd GemGo
bash install.sh
```

In **Gemini Desktop → Settings → MCP Servers**, add a server named `gemgo` with Command:
```text
/Users/<your-username>/.gemgo/gemgo
```

### 2. Local + Remote Mode (Gemini Desktop + Web / Mobile App)

```bash
curl -fsSL https://raw.githubusercontent.com/tronstudio/GemGo/main/install.sh | bash -s -- --remote
```

*(Or `bash install.sh --remote` inside a cloned repo.)*

Expose `127.0.0.1:18765` for free with **Tailscale Funnel** (permanent HTTPS URL, no server or domain needed):

```bash
brew install tailscale
tailscale funnel --bg 18765
```

Then:
1. Open [Gemini Connectors](https://gemini.google.com/customize/connectors) and add `https://<your-machine>.tailxxxx.ts.net/mcp` (leave Client ID & Secret blank — DCR is automatic).
2. Run `~/.gemgo/gemgo pair` in your Mac terminal to get a 10-minute one-time pair code (`XXXX-XXXX`).
3. Enter the pair code on the authorization page, open a new chat, and `@gemgo` from your phone or browser!

### 3. Compaction-Proof File-IPC Mode (`--file-ipc`, Optional)

In long Gemini Desktop sessions, context compaction can occasionally drop `@gemgo` MCP bindings. If you already connect your home folder (`~`) in Gemini Desktop, you can enable the opt-in **File-IPC Mailbox** so Gemini can seamlessly keep running commands through the host daemon with zero permission popups:

```bash
bash install.sh --file-ipc
# Or combine with remote mode:
bash install.sh --remote --file-ipc
```

Invoke any GemGo tool (`run_shell`, `run_background`, `job_status`, `chrome8888_tabs`, etc.) via the bundled helper script:

```bash
python3 ~/.gemgo/file-ipc/call.py run_shell '{"command":"echo hello","cwd":"~"}'
```

Requests are atomically claimed from `~/.gemgo/file-ipc/inbox/`, executed by the running daemon (excluding internal admin commands like `__pair`), and returned atomically to `outbox/` (cleaned up every 24 hours). **Disabled by default** — enable only on your personal trusted Mac.

### Manage remote access

```bash
~/.gemgo/gemgo tokens      # Count active access and refresh tokens by client
~/.gemgo/gemgo revoke-all  # Revoke all remote tokens immediately and persist the change
```

The daemon must be running in remote mode. Registered clients remain registered. At most 32 clients, 64 active authorization forms, and 16 concurrent jobs are allowed. Registration is limited to 10 requests per minute per peer; authorization and token requests are each limited to 30. Completed jobs and job logs older than seven days are removed at startup and hourly; the bridge log rotates above 5 MiB.


## Configuration (Environment Variables)

- `GEMGO_DEFAULT_CWD`: Default working directory for `run_shell` / `run_background` (defaults to `$HOME`).
- `GEMGO_CDP_PORT`: Optional local Chrome DevTools Protocol port for browser tab listing/reading (defaults to `9222`).
- `GEMGO_LISTEN`: Local HTTP bind address in `--remote` mode (defaults to `127.0.0.1:18765`).
- `GEMGO_TRUST_PROXY_HEADERS`: By default, rate limiting uses the TCP peer address (loopback). Set to `1` **only** when a local proxy overwrites or appends a verified client IP as the last `X-Forwarded-For` entry and cannot be bypassed; otherwise the header can be spoofed.
- `GEMGO_PUBLIC_URL`: Explicit public HTTPS origin for OAuth metadata (optional; auto-detected from request host if omitted).

## Security Model

- **Full Current-User Shell Access**: `run_shell` and `run_background` execute `/bin/bash -lc` as your macOS user (with Desktop/Documents/Downloads TCC permissions pre-warmed). Treat GemGo with the same trust boundary as your local terminal.
- **Prompt Injection Awareness**: Only connect GemGo to your own trusted Gemini account, and avoid letting the model blindly run destructive commands derived from untrusted web pages or files.
- **Minimal Attack Surface**: Local mode opens zero ports. Remote mode binds to loopback only and requires OAuth 2.1 (PKCE S256, 10-minute one-time pair code, refresh token rotation with replay revocation). Optional `--file-ipc` is off by default, rejects symlinks/oversized files/admin commands, and should only be enabled on personal single-user machines where the connected folder is trusted. You can revoke all remote sessions anytime with `~/.gemgo/gemgo revoke-all`.

## License

MIT
