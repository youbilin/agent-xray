#!/usr/bin/env bash
# Reproduces the demo session without an API key: a local fake upstream speaks
# Anthropic-shaped SSE, the real agent-xray proxy sits in front of it, and the
# dashboard is left running so you can look at the cache break it produces.
set -euo pipefail

PROXY_ADDR="${AGENTXRAY_PROXY_ADDR:-127.0.0.1:8787}"
UI_ADDR="${AGENTXRAY_UI_ADDR:-127.0.0.1:8788}"
UPSTREAM_PORT="${FAKE_UPSTREAM_PORT:-9900}"

cd "$(dirname "$0")/.."

echo "1/4 building agentxray"
BIN=./agentxray
if [ "$(go env GOOS)" = "windows" ]; then
  BIN=./agentxray.exe
fi
go build -trimpath -o "$BIN" ./cmd/agentxray

echo "2/4 starting fake Anthropic upstream on 127.0.0.1:${UPSTREAM_PORT}"
python - <<'PY' &
from http.server import BaseHTTPRequestHandler, HTTPServer
import json, os

PORT = int(os.environ.get("FAKE_UPSTREAM_PORT", "9900"))

class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_POST(self):
        length = int(self.headers.get("Content-Length", 0))
        body = self.rfile.read(length)
        try:
            req = json.loads(body or b"{}")
        except Exception:
            req = {}
        prefix = sum(len(str(m)) for m in req.get("messages", []))
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()

        def send(payload):
            data = payload.encode()
            self.wfile.write(b"%x\r\n" % len(data) + data + b"\r\n")
            self.wfile.flush()

        start = {"type": "message_start", "message": {"usage": {
            "input_tokens": 12, "cache_read_input_tokens": prefix, "cache_creation_input_tokens": 0,
            "output_tokens": 1}}}
        send("event: message_start\ndata: " + json.dumps(start) + "\n\n")
        send('event: content_block_delta\ndata: {"type":"content_block_delta","delta":{"text":"ok"}}\n\n')
        send('event: message_delta\ndata: {"type":"message_delta","usage":{"output_tokens":42}}\n\n')
        self.wfile.write(b"0\r\n\r\n")
        self.wfile.flush()

    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
PY
UPSTREAM_PID=$!
trap 'kill $UPSTREAM_PID 2>/dev/null || true' EXIT
sleep 1

echo "3/4 starting the proxy + dashboard"
UPSTREAM_ANTHROPIC_URL="http://127.0.0.1:${UPSTREAM_PORT}" "$BIN" serve &
PROXY_PID=$!
trap 'kill $PROXY_PID $UPSTREAM_PID 2>/dev/null || true' EXIT
sleep 2

echo "4/4 replaying a 5-turn agent session against the proxy"
python - <<PY
import json, urllib.request

BASE = "http://${PROXY_ADDR}"
SYSTEM = "You are Claude Code. Be terse."
TOOLS = [{"name": "mcp__jira__search", "description": "search issues " * 60},
         {"name": "Read", "description": "read a file " * 40}]

def post(body):
    req = urllib.request.Request(BASE + "/v1/messages", data=json.dumps(body).encode(),
                                 headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req) as r:
        r.read()

messages = []
for turn in range(1, 6):
    messages.append({"role": "user", "content": "step %d: keep going" % turn})
    system = SYSTEM
    if turn == 5:
        # exactly the failure mode this tool exists to catch
        system += "\nCurrent date: 2026-12-07T18:47:35Z"
    post({"model": "claude-sonnet-4", "stream": True, "system": system,
          "tools": TOOLS, "messages": list(messages)})
    print("  turn %d sent (%d messages)" % (turn, len(messages)))
    messages.append({"role": "assistant", "content": "step %d done" % turn})
PY

cat <<EOF

demo session ready
  dashboard  http://${UI_ADDR}
  proxy      http://${PROXY_ADDR}
  fake upstream on 127.0.0.1:${UPSTREAM_PORT}

The last turn injected a timestamp into the system prompt, so it should be
flagged as a prefix fracture. Press Ctrl-C to stop everything.
EOF

wait $PROXY_PID
