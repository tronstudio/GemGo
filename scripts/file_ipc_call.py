#!/usr/bin/env python3
"""Zero-popup File-IPC client for GemGo daemon (--file-ipc mode).

Usage:
  python3 ~/.gemgo/file-ipc/call.py <tool_name> '<json_args>' [--timeout 25]

Example:
  python3 ~/.gemgo/file-ipc/call.py run_shell '{"command":"echo hello"}'
"""
import json
import os
import sys
import time
import uuid
from pathlib import Path

ROOT = Path(os.environ.get("GEMGO_FILE_IPC_DIR") or (Path.home() / ".gemgo" / "file-ipc"))
INBOX = ROOT / "inbox"
OUTBOX = ROOT / "outbox"


def main():
    if len(sys.argv) < 2:
        sys.exit("Usage: call.py <tool_name> [json_args] [--timeout SEC]")
    tool_name = sys.argv[1]
    args = {}
    timeout = 25.0
    rest = sys.argv[2:]
    if rest and not rest[0].startswith("--"):
        args = json.loads(rest[0])
        rest = rest[1:]
    if len(rest) >= 2 and rest[0] == "--timeout":
        timeout = float(rest[1])

    INBOX.mkdir(parents=True, exist_ok=True)
    OUTBOX.mkdir(parents=True, exist_ok=True)

    req_id = f"req_{int(time.time())}_{uuid.uuid4().hex[:10]}"
    payload = {"id": req_id, "name": tool_name, "args": args}

    tmp_path = INBOX / f".{req_id}.tmp"
    req_path = INBOX / f"{req_id}.json"
    out_path = OUTBOX / f"{req_id}.json"

    tmp_path.write_text(json.dumps(payload, ensure_ascii=False), encoding="utf-8")
    os.replace(tmp_path, req_path)

    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if out_path.exists():
            try:
                raw = out_path.read_text(encoding="utf-8")
                resp = json.loads(raw)
            except (OSError, json.JSONDecodeError):
                time.sleep(0.05)
                continue
            try:
                out_path.unlink()
            except OSError:
                pass
            print(resp.get("result", ""))
            sys.exit(0 if resp.get("ok") else 1)
        time.sleep(0.1)

    sys.exit(f"file-ipc timeout after {timeout}s (id={req_id}); check if GemGo daemon is running with --file-ipc")


if __name__ == "__main__":
    main()
