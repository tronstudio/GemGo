#!/usr/bin/env bash
set -euo pipefail

INSTALL_DIR="${HOME}/.gemgo"
BIN="${INSTALL_DIR}/gemgo"
PLIST="${HOME}/Library/LaunchAgents/com.gemgo.daemon.plist"
REPO="${GEMGO_REPO:-tronstudio/GemGo}"
DAEMON_FLAGS=()
ENABLE_REMOTE=0
ENABLE_FILE_IPC=1

for arg in "$@"; do
  case "$arg" in
    --remote)
      ENABLE_REMOTE=1
      ;;
    --file-ipc)
      ENABLE_FILE_IPC=1
      ;;
    --no-file-ipc)
      ENABLE_FILE_IPC=0
      ;;
    *)
      echo "❌ Unknown flag: $arg (supported: --remote, --file-ipc, --no-file-ipc)" >&2
      exit 1
      ;;
  esac
done

if (( ENABLE_REMOTE )); then
  DAEMON_FLAGS+=(--remote --listen "${GEMGO_LISTEN:-127.0.0.1:18765}")
  if [[ -n "${GEMGO_PUBLIC_URL:-}" ]]; then
    DAEMON_FLAGS+=(--public-url "${GEMGO_PUBLIC_URL}")
  fi
fi
if (( ! ENABLE_FILE_IPC )); then
  DAEMON_FLAGS+=(--file-ipc=false)
fi

echo "=== 1. Installing GemGo (zero-dependency Go binary) ==="
umask 077
mkdir -p "${HOME}/Library/LaunchAgents"
mkdir -p "${INSTALL_DIR}/logs" "${INSTALL_DIR}/jobs"/{pending,running,done,logs}
chmod 0700 "${INSTALL_DIR}" "${INSTALL_DIR}/logs" "${INSTALL_DIR}/jobs" "${INSTALL_DIR}/jobs"/{pending,running,done,logs}

install_from_source() {
  local tmp_bin="${INSTALL_DIR}/.gemgo.tmp.$$"
  echo "Building from local source..."
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "${tmp_bin}" . || { rm -f "${tmp_bin}"; return 1; }
  chmod +x "${tmp_bin}" || { rm -f "${tmp_bin}"; return 1; }
  mv -f "${tmp_bin}" "${BIN}" || { rm -f "${tmp_bin}"; return 1; }
}

install_from_release() {
  local arch asset tag effective_url base_url tmp_dir tmp_bin expected count actual
  case "$(uname -m)" in
    arm64) arch="arm64" ;;
    x86_64) arch="amd64" ;;
    *) echo "❌ Unsupported macOS architecture: $(uname -m)" >&2; return 1 ;;
  esac
  asset="gemgo-darwin-${arch}"
  if [[ -n "${GEMGO_VERSION:-}" ]]; then
    tag="${GEMGO_VERSION}"
  else
    effective_url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")" || return 1
    tag="${effective_url##*/}"
    if [[ -z "${tag}" || "${tag}" == "releases" || "${tag}" == "latest" ]]; then
      echo "❌ No published GitHub Release found for ${REPO}." >&2
      return 1
    fi
  fi
  base_url="https://github.com/${REPO}/releases/download/${tag}"
  tmp_dir="$(mktemp -d)" || return 1
  tmp_bin="${INSTALL_DIR}/.gemgo.tmp.$$"
  trap 'rm -rf "${tmp_dir}" "${tmp_bin}"' RETURN

  echo "Downloading prebuilt ${asset} (${tag}) from GitHub Releases..."
  curl -fsSL "${base_url}/${asset}" -o "${tmp_dir}/${asset}" || return 1
  curl -fsSL "${base_url}/checksums.txt" -o "${tmp_dir}/checksums.txt" || {
    echo "❌ Failed to download checksums.txt for ${tag}; aborting." >&2
    return 1
  }
  count="$(awk -v f="${asset}" '$2 == f {c++} END {print c+0}' "${tmp_dir}/checksums.txt")"
  if [[ "${count}" != "1" ]]; then
    echo "❌ Invalid checksums.txt: expected 1 entry for ${asset}, found ${count}." >&2
    return 1
  fi
  expected="$(awk -v f="${asset}" '$2 == f {print $1}' "${tmp_dir}/checksums.txt")"
  if [[ ! "${expected}" =~ ^[0-9a-fA-F]{64}$ ]]; then
    echo "❌ Invalid SHA-256 format in checksums.txt for ${asset}." >&2
    return 1
  fi
  actual="$(shasum -a 256 "${tmp_dir}/${asset}" | awk '{print $1}')" || return 1
  if [[ "${expected}" != "${actual}" ]]; then
    echo "❌ Checksum mismatch for ${asset}!" >&2
    return 1
  fi
  echo "SHA-256 checksum verified (${tag})."

  cp "${tmp_dir}/${asset}" "${tmp_bin}" || return 1
  chmod +x "${tmp_bin}" || return 1
  xattr -d com.apple.quarantine "${tmp_bin}" 2>/dev/null || true
  mv -f "${tmp_bin}" "${BIN}" || return 1
}

if [[ "${GEMGO_FROM_SOURCE:-0}" == "1" ]]; then
  install_from_source
elif [[ -f "./main.go" && "${GEMGO_USE_RELEASE:-0}" != "1" ]] && command -v go >/dev/null 2>&1; then
  install_from_source
else
  if ! install_from_release; then
    if [[ -f "./main.go" ]] && command -v go >/dev/null 2>&1; then
      echo "Release download failed; falling back to local Go build..."
      install_from_source
    else
      echo "❌ Failed to install GemGo from GitHub Releases and no local Go + source found." >&2
      echo "   Install Go 1.22+ (brew install go) and run inside the cloned repo, or check your network." >&2
      exit 1
    fi
  fi
fi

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
for arg in ${DAEMON_FLAGS[@]+"${DAEMON_FLAGS[@]}"}; do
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

if (( ENABLE_FILE_IPC )); then
  mkdir -p "${INSTALL_DIR}/file-ipc"/{inbox,processing,outbox}
  chmod 0700 "${INSTALL_DIR}/file-ipc" "${INSTALL_DIR}/file-ipc"/{inbox,processing,outbox}
  if [[ -f "./scripts/file_ipc_call.py" ]]; then
    cp -f "./scripts/file_ipc_call.py" "${INSTALL_DIR}/file-ipc/call.py"
    chmod +x "${INSTALL_DIR}/file-ipc/call.py"
  elif command -v curl >/dev/null 2>&1; then
    curl -fsSL "https://raw.githubusercontent.com/${REPO}/main/scripts/file_ipc_call.py" -o "${INSTALL_DIR}/file-ipc/call.py" 2>/dev/null && chmod +x "${INSTALL_DIR}/file-ipc/call.py" || true
  fi
fi

echo ""
echo "✅ GemGo is installed and running!"
echo "   • Gemini Desktop (Local MCP Command): ${BIN}"
if (( ENABLE_FILE_IPC )); then
  echo "   • File-IPC Mailbox (Compaction-Proof): ${INSTALL_DIR}/file-ipc/"
fi
if (( ENABLE_REMOTE )); then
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
