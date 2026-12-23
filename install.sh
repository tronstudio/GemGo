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
umask 077
mkdir -p "${HOME}/Library/LaunchAgents"
mkdir -p "${INSTALL_DIR}/logs" "${INSTALL_DIR}/jobs"/{pending,running,done,logs,cancel}
chmod 0700 "${INSTALL_DIR}" "${INSTALL_DIR}/logs" "${INSTALL_DIR}/jobs" "${INSTALL_DIR}/jobs"/{pending,running,done,logs,cancel}
CGO_ENABLED=0 go build -ldflags="-s -w" -o "${BIN}" ./main.go
chmod +x "${BIN}"

echo "=== 2. Installing macOS LaunchAgent ==="
xml_escape() {
  printf '%s' "$1" | sed 's/\&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g'
}
XML_BIN="$(xml_escape "${BIN}")"
XML_INSTALL_DIR="$(xml_escape "${INSTALL_DIR}")"
cat > "${PLIST}" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>com.gemgo.daemon</string>
  <key>ProgramArguments</key>
  <array>
    <string>${XML_BIN}</string>
    <string>--daemon</string>
EOF
for arg in ${REMOTE_FLAGS[@]+"${REMOTE_FLAGS[@]}"}; do
  printf '    <string>%s</string>\n' "$(xml_escape "$arg")" >> "${PLIST}"
done
cat >> "${PLIST}" <<EOF
  </array>
  <key>WorkingDirectory</key>
  <string>${XML_INSTALL_DIR}</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>${XML_INSTALL_DIR}/logs/daemon.out.log</string>
  <key>StandardErrorPath</key>
  <string>${XML_INSTALL_DIR}/logs/daemon.err.log</string>
</dict>
</plist>
EOF

if [[ -n "${GEMGO_DEFAULT_CWD+x}" || -n "${GEMGO_CDP_PORT+x}" || -n "${GEMGO_TRUST_PROXY_HEADERS+x}" ]]; then
  /usr/bin/plutil -insert EnvironmentVariables -dictionary -- "${PLIST}"
  if [[ -n "${GEMGO_DEFAULT_CWD+x}" ]]; then
    /usr/bin/plutil -insert EnvironmentVariables.GEMGO_DEFAULT_CWD -string "${GEMGO_DEFAULT_CWD}" -- "${PLIST}"
  fi
  if [[ -n "${GEMGO_CDP_PORT+x}" ]]; then
    /usr/bin/plutil -insert EnvironmentVariables.GEMGO_CDP_PORT -string "${GEMGO_CDP_PORT}" -- "${PLIST}"
  fi
  if [[ -n "${GEMGO_TRUST_PROXY_HEADERS+x}" ]]; then
    /usr/bin/plutil -insert EnvironmentVariables.GEMGO_TRUST_PROXY_HEADERS -string "${GEMGO_TRUST_PROXY_HEADERS}" -- "${PLIST}"
  fi
fi

UID_NUM="$(id -u)"
launchctl bootout "gui/${UID_NUM}/com.gemgo.daemon" 2>/dev/null || true
launchctl bootstrap "gui/${UID_NUM}" "${PLIST}"
launchctl kickstart -k "gui/${UID_NUM}/com.gemgo.daemon"
ready=0
start=$SECONDS
while (( SECONDS - start < 5 )); do
  if health="$(printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"runner_health","arguments":{}}}' | "${BIN}")" && [[ "$health" == *'daemon_alive=true'* && "$health" == *'"isError":false'* ]]; then
    ready=1
    break
  fi
  sleep 0.1
done
if (( ! ready )); then
  echo "❌ GemGo daemon did not become ready within 5 seconds. Check ${INSTALL_DIR}/logs/daemon.err.log." >&2
  exit 1
fi

echo "=== 3. Warming up macOS TCC folder permissions (Desktop / Documents / Downloads) ==="
if warmup="$(printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_shell","arguments":{"command":"ls ~/Desktop ~/Documents ~/Downloads >/dev/null"}}}' | "${BIN}")" && [[ "$warmup" == *'state=done exit_code=0 '* && "$warmup" == *'"isError":false'* ]]; then
  echo "TCC folder access check succeeded."
else
  echo "⚠️ TCC folder access check failed. Allow access to Desktop, Documents and Downloads in macOS Privacy & Security, then retry." >&2
  echo "$warmup" >&2
fi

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
