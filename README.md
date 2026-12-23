# GemGo — Gemini Desktop & Remote MCP for macOS

**English** | [简体中文](README_zh.md)

**Gemini Desktop MCP and Gemini Web/Mobile Remote MCP**, designed for the macOS sandbox. A zero-dependency Go single binary connects local shell and background jobs, with OAuth 2.1 and Tailscale Funnel for remote access.

## Why GemGo?

Most MCP servers on GitHub are built for Claude Desktop using Node.js (`npx`) or Python (`.venv`). When mounted in **Gemini Desktop for macOS**, they frequently suffer from:
- **Strict macOS Sandbox & stripped `PATH`**: `npx`/`uvx`/Python `.venv` fail to spawn or get blocked from reading local folders.
- **~25–30s client timeouts**: long-running shell commands hang or drop the MCP connection.
- **Homebrew upgrade breakage**: Python/Node minor upgrades break symlinks and invalidate macOS TCC permissions.
- **No mobile access**: local `stdio` MCPs cannot be `@`-mentioned from the Gemini Web or Mobile App.

**GemGo solves all of these with one ~6 MB static Go binary (pure standard library, zero external dependencies).**

## Architecture

```mermaid
flowchart LR
    subgraph Local["macOS Local (Gemini Desktop)"]
        GD["Gemini Desktop<br/>(Sandboxed)"] -->|stdio JSON-RPC 2.0| Bridge["gemgo<br/>(Stateless Bridge)"]
        Bridge -->|Unix Domain Socket<br/>0600, ~15ms| Daemon
    end

    subgraph Remote["Remote (Gemini Web / Mobile App)"]
        GW["Gemini Web / App"] -->|HTTPS + OAuth 2.1 PKCE<br/>10-min Pair Code| Tunnel["Tailscale Funnel /<br/>Cloudflare Tunnel"]
        Tunnel -->|127.0.0.1:18765| Daemon
    end

    subgraph Core["Outside Sandbox (LaunchAgent)"]
        Daemon["gemgo --daemon<br/>(Single Native Binary)"] --> Shell["Shell & Background Jobs<br/>(Setpgid Process Group)"]
        Daemon --> CDP["Optional Chrome CDP<br/>(Tabs & Page Reader)"]
    end
```

## Key Features

- **Single Binary, Dual Mode**: One `CGO_ENABLED=0` Go binary acts as both the lightweight `stdio` bridge and the `LaunchAgent` background daemon (`--daemon`).
- **Zero Polling, 15ms Latency**: Local bridge communicates with the daemon over a `0600` Unix Domain Socket (`~/.gemgo/daemon.sock`) with in-memory channel wakeups.
- **Anti-Timeout Background Jobs**: `run_shell` waits up to 18s synchronously and automatically hands off long tasks to background with a `job_id` — never hitting Gemini's client timeout.
- **Clean Process Group Cleanup**: Uses `Setpgid: true` and `SIGTERM → 500ms → SIGKILL` on the entire process group to prevent orphan child processes.
- **Optional Remote Mode (`--remote`)**: Built-in Streamable HTTP `/mcp` + OAuth 2.1 (DCR + PKCE S256 + 10-minute one-time pair code + persistent token hashes). Zero server or domain required when paired with free **Tailscale Funnel**.
- **TCC Permission Warmup**: `install.sh` triggers macOS Desktop/Documents/Downloads permission prompts upfront while you are at your Mac, preventing silent permission blocks when invoking remotely from your phone.

## Prerequisites

- macOS and Go 1.22 or later to build from source. The core shell and background jobs need no external runtime or packages after installation.
- Browser page reading additionally requires Node.js, `playwright-core` resolvable from the home directory (for example, install it there with `npm install playwright-core`), and Chrome running with a remote debugging port enabled. Set `GEMGO_CDP_PORT` if it differs from 8888.

## Quick Start

### 1. Local Mode (Gemini Desktop only — zero ports opened)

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
bash install.sh --remote
```

Expose `127.0.0.1:18765` for free with **Tailscale Funnel** (permanent HTTPS URL, no server or domain needed):

```bash
brew install tailscale
tailscale funnel --bg 18765
```

Then:
1. Open [Gemini Connectors](https://gemini.google.com/customize/connectors) and add `https://<your-machine>.tailxxxx.ts.net/mcp` (leave Client ID & Secret blank — DCR is automatic).
2. Run `~/.gemgo/gemgo pair` in your Mac terminal to get a 10-minute one-time pair code (`XXXX-XXXX`).
3. Enter the pair code on the authorization page, open a new chat, and `@gemgo` from your phone or browser!

### Manage remote access

```bash
~/.gemgo/gemgo tokens      # Count active access and refresh tokens by client
~/.gemgo/gemgo revoke-all  # Revoke all remote tokens immediately and persist the change
```

The daemon must be running in remote mode. Registered clients remain registered. At most 32 clients, 64 active authorization forms, and 16 concurrent jobs are allowed. Registration is limited to 10 requests per minute per peer; authorization and token requests are each limited to 30. Completed jobs and job logs older than seven days are removed at startup and hourly; the bridge log rotates above 5 MiB.

The server only listens on loopback. By default rate limiting uses the TCP peer address, so requests through the same tunnel share a limit. To rate-limit by forwarded IP, set `GEMGO_TRUST_PROXY_HEADERS=1` only when the local proxy overwrites or appends a verified client address as the last `X-Forwarded-For` entry and cannot be bypassed. Otherwise the header can be spoofed.

## Configuration (Environment Variables)

- `GEMGO_DEFAULT_CWD`: Default working directory for `run_shell` / `run_background` (defaults to `$HOME`).
- `GEMGO_CDP_PORT`: Optional local Chrome DevTools Protocol port for browser tab listing/reading (defaults to `8888`).
- `GEMGO_LISTEN`: Local HTTP bind address in `--remote` mode (defaults to `127.0.0.1:18765`).
- `GEMGO_TRUST_PROXY_HEADERS`: Set to `1` only with a trusted, sanitizing local proxy as described above.
- `GEMGO_PUBLIC_URL`: Explicit public HTTPS origin for OAuth metadata (optional; auto-detected from request host if omitted).

## License

MIT
