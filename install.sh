#!/usr/bin/env bash
set -euo pipefail

INSTALL_DIR="${HOME}/.gemgo"
BIN="${INSTALL_DIR}/gemgo"
PLIST="${HOME}/Library/LaunchAgents/com.gemgo.daemon.plist"
REMOTE_FLAGS=()

if [[ "${1:-}" == "--remote" ]]; then
  REMOTE_FLAGS=(--remote --listen "${GEMGO_LISTEN:-127.0.0.1:18765}")
  if [[ -n "${GEMGO_PUBLIC_URL:-}" ]]; then
    REMOTE_FLAGS+=(--public-url "${GEMGO_PUBLIC_URL}")
  fi
fi

echo "=== 1. Building GemGo (zero-dependency Go binary) ==="
mkdir -p "${INSTALL_DIR}/logs" "${INSTALL_DIR}/jobs"/{pending,running,done,logs,cancel}
CGO_ENABLED=0 go build -ldflags="-s -w" -o "${BIN}" ./main.go
chmod +x "${BIN}"

echo "=== 2. Installing macOS LaunchAgent ==="
cat > "${PLIST}" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.gemgo.daemon</string>
  <key>ProgramArguments</key>
  <array>
    <string>${BIN}</string>
    <string>--daemon</string>
EOF
for arg in "${REMOTE_FLAGS[@]}"; do
  printf '    <string>%s</string>\n' "$arg" >> "${PLIST}"
done
cat >> "${PLIST}" <<EOF
  </array>
  <key>WorkingDirectory</key>
  <string>${INSTALL_DIR}</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${INSTALL_DIR}/logs/daemon.out.log</string>
  <key>StandardErrorPath</key>
  <string>${INSTALL_DIR}/logs/daemon.err.log</string>
</dict>
</plist>
EOF

UID_NUM="$(id -u)"
launchctl bootout "gui/${UID_NUM}/com.gemgo.daemon" 2>/dev/null || true
launchctl bootstrap "gui/${UID_NUM}" "${PLIST}"
launchctl kickstart -k "gui/${UID_NUM}/com.gemgo.daemon"
sleep 1

echo "=== 3. Warming up macOS TCC folder permissions (Desktop / Documents / Downloads) ==="
printf '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_shell","arguments":{"command":"ls ~/Desktop ~/Documents ~/Downloads >/dev/null && echo tcc_warmup_ok"}}}\n' | "${BIN}"

echo ""
echo "✅ GemGo is installed and running!"
echo "   • Gemini Desktop (Local MCP Command): ${BIN}"
if [[ "${1:-}" == "--remote" ]]; then
  echo "   • Remote HTTP Endpoint: http://${GEMGO_LISTEN:-127.0.0.1:18765}/mcp"
  echo "   • Generate 10-min Pair Code: ${BIN} pair"
  if command -v tailscale >/dev/null 2>&1; then
    echo "   • Expose via Tailscale Funnel (free permanent HTTPS): tailscale funnel --bg 18765"
  elif command -v cloudflared >/dev/null 2>&1; then
    echo "   • Expose via Cloudflare Tunnel: cloudflared tunnel --url http://127.0.0.1:18765"
  else
    echo "   • Tip: install Tailscale (brew install tailscale) for a free permanent HTTPS URL."
  fi
fi
