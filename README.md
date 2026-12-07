# agent-xray

[![ci](https://github.com/youbilin/agent-xray/actions/workflows/ci.yml/badge.svg)](https://github.com/youbilin/agent-xray/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/youbilin/agent-xray)](https://github.com/youbilin/agent-xray/releases)
[![go](https://img.shields.io/badge/go-1.24%20%C2%B7%20no%20deps-00ADD8)](go.mod)
[![license](https://img.shields.io/badge/license-MIT-3b6ea5)](LICENSE)

> **Stop paying for the same prompt twice.**
> 免安装 MITM 证书的本地 AI Agent 流量透视与 Prompt Cache 断点诊断单二进制代理。

![dashboard](docs/screenshots/dashboard.png)

<sub>Dashboard running the built-in demo session. Turn 5 injected a timestamp into the system prompt;
agent-xray pinned the fracture to byte 468 of `system[0]`, listed the offending RFC3339 value and UUID,
and priced the rebuild at 12.5× a cache read — `$0.0143` that did not need to be spent.</sub>

```bash
# nothing to install, no root certificate, no config file
agentxray wrap claude
```

Grab a release binary, or `go build -trimpath -o agentxray ./cmd/agentxray`.

That is the whole onboarding. `agentxray` starts a loopback proxy, points `ANTHROPIC_BASE_URL` and
`OPENAI_BASE_URL` at it, launches the agent as a child process, and opens a DevTools panel at
`http://127.0.0.1:8788` that answers three questions per turn:

| question | where it comes from |
| --- | --- |
| **What is eating my context?** | byte/token attribution across system prompt, per-MCP-server tool schemas, history, tool results, thinking blocks, images |
| **Why did my cache break?** | canonical byte-level prefix diff against the previous turn, with the exact breaking field and the dynamic values responsible |
| **How long until it expires?** | live 5-minute countdown with the rebuild cost in dollars, before it happens |

## Why this exists

Prompt caching is the single largest lever on an agent bill, and it fails **silently**. A plugin that
injects `Current date: …` into the system prompt, a tool list that reorders between turns, a coffee
break longer than five minutes — each one turns a cache read (0.1× input) into a cache write (1.25×),
and nothing in the terminal tells you. `ccusage` and friends tell you the total after the invoice.
agent-xray tells you *which byte*, *which field*, and *how much*, while you are still in the loop.

Two properties make it usable on a locked-down work laptop:

- **No MITM certificate.** It rides the officially supported `ANTHROPIC_BASE_URL` /
  `OPENAI_BASE_URL` environment variables instead of intercepting TLS, so there is no system root CA,
  no `SSL_CERT_FILE`, no admin prompt.
- **Loopback only.** Both listeners bind `127.0.0.1` and the process refuses to start on `0.0.0.0`
  unless you explicitly opt in.

## What you get per turn

![mobile](docs/screenshots/mobile.png)

**Context composition.** A squarified treemap of every piece of the request, with tool definitions
grouped by MCP server (`mcp__jira__*` collapses into one group). The biggest cell is usually not the
conversation — it is a tool schema you installed six weeks ago and forgot about.

**Cache verdict + byte spine.** The prefix is compared *canonically* (sorted keys, stable field order,
conversation last) so a dict that serialized in a different order is not reported as a break, while an
appended turn correctly reads as `intact`. When it does break, the panel names the field —
`system[0]`, `tools[7]`, `messages[12].content[0]` — and shows the bytes either side of the fracture.

**Dynamic value suspects.** Timestamps, UUIDs, `request_id`, `nonce`, long hex ids and unix epochs
found inside what should have been a stable prefix.

**TTL countdown, in the panel and in your terminal.** A live clock on the 5-minute window with the
dollar delta between a cache read and a rebuild for the current prefix size — plus a stderr warning
before it lapses, because you are looking at the agent, not the dashboard:

```text
expiring cache window on turn 12 expires in 58s — say something to keep it warm, or the next turn pays $1.05 (25.0×)
cache turn 13 broke the prompt cache at system[0] (byte 468) — rebuilding this prefix costs $0.0143, 12.5× a cache read
expired cache window on turn 13 lapsed (5m12s idle) — the next request rebuilds 210k tokens at $1.05
```

**Provider usage, honestly labelled.** Cache read/write/input/output counters are parsed out of the SSE
stream when the provider reports them. When it does not, the panel does not show a comforting
`$0.0000`: it prices the input it can actually measure from the request, marks every affected number
`(est.)` — in the panel, in traces and in exported reports — and says plainly that output tokens are
unknown.

## Install

**From source** (Go 1.24+, no third-party dependencies):

```bash
git clone https://github.com/youbilin/agent-xray
cd agent-xray
go build -trimpath -o agentxray ./cmd/agentxray
./agentxray --check     # verifies config, embedded UI, analyzer and redactor
```

**Prebuilt binaries** are attached to each [release](https://github.com/youbilin/agent-xray/releases)
(`linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, `windows/amd64`, plus
`checksums.txt`). Release mechanics live in [docs/RELEASE.md](docs/RELEASE.md).

## Use

```bash
# 1. wrap an agent: proxy starts, env is injected, Ctrl-C tears it all down
agentxray wrap claude
agentxray wrap codex
agentxray wrap opencode
agentxray wrap -- any-agent-binary --with-flags

# 2. or run the proxy on its own and export the env yourself
agentxray serve
export ANTHROPIC_BASE_URL=http://127.0.0.1:8787
export OPENAI_BASE_URL=http://127.0.0.1:8787
```

Then open <http://127.0.0.1:8788>. The turn rail on the left updates live over SSE as requests arrive.

**See it without an API key:**

```bash
AGENTXRAY_DEMO_TRACE=true agentxray serve   # replays a synthetic 5-turn session
bash examples/demo_session.sh               # full loop: fake upstream + real proxy + 5 turns
```

`examples/demo_session.sh` stands up a local fake Anthropic endpoint that speaks real SSE, routes a
real agent session through the real proxy, and injects a timestamp on the fifth turn — the exact
failure this tool exists to find.

## One difference worth calling out

Most "token dashboard" tools re-serialize your JSON and diff strings, which reports a break every time
a map iterates in a different order. agent-xray builds a **canonical stream** first — top-level fields
in a fixed cache-friendly order, object keys sorted, the conversation last because agents only ever
append to it. So:

- appending a turn → *intact*
- the same turn with keys shuffled → *intact*
- one injected timestamp in the system prompt → *fractured at `system[0]`*

## Configuration

Everything is environment-driven; `.env.example` lists every knob.

| variable | default | purpose |
| --- | --- | --- |
| `AGENTXRAY_PROXY_ADDR` | `127.0.0.1:8787` | proxy listener |
| `AGENTXRAY_UI_ADDR` | `127.0.0.1:8788` | dashboard listener |
| `UPSTREAM_ANTHROPIC_URL` | `https://api.anthropic.com` | Anthropic upstream |
| `UPSTREAM_OPENAI_URL` | `https://api.openai.com` | OpenAI upstream |
| `AGENTXRAY_CACHE_TTL_SECONDS` | `300` | prompt cache window |
| `AGENTXRAY_REDACT_SECRETS` | `true` | outbound secret masking + local rehydration |
| `AGENTXRAY_REDACT_HIGH_ENTROPY` | `true` | heuristic detector for opaque blobs |
| `AGENTXRAY_REDACT_EMAIL` | `false` | also mask e-mail addresses |
| `AGENTXRAY_BUFFER_SIZE` | `200` | exchanges kept in the in-memory ring |
| `AGENTXRAY_TRACE_DIR` | *(off)* | append every exchange to `trace-*.jsonl` |
| `AGENTXRAY_DEMO_TRACE` | `false` | seed the dashboard with a demo session |
| `AGENTXRAY_TERMINAL_ALERTS` | `true` | stderr warnings on break / imminent expiry |
| `AGENTXRAY_TTL_WARN_SECONDS` | `60` | how long before expiry the terminal warns |
| `AGENTXRAY_ALLOW_PUBLIC_BIND` | `false` | escape hatch for a non-loopback bind |

## Export a session

```bash
curl -o report.html 'http://127.0.0.1:8788/api/export?format=html'   # self-contained, no scripts
curl -o trace.jsonl 'http://127.0.0.1:8788/api/export?format=jsonl'
```

Both are redacted before they leave the process, so a report can go into a bug ticket.

## HTTP API

| endpoint | purpose |
| --- | --- |
| `GET /api/health` | liveness + listener info |
| `GET /api/stats` | requests, cache hits/breaks, avoidable spend |
| `GET /api/exchanges?limit=N` | turn summaries for the rail |
| `GET /api/exchange?id=…` | full detail: breakdown, diff, usage, bodies, TTL |
| `GET /api/stream` | SSE feed of new exchanges |
| `GET /api/vault` | redaction vault counters (no secret values) |
| `GET /api/pricing` | active per-model price table |
| `GET /api/export?format=html\|jsonl\|json` | session export |
| `POST /api/clear` | empty the in-memory ring |

## How it works

```text
 Claude Code / Codex / OpenCode
    │  ANTHROPIC_BASE_URL=http://127.0.0.1:8787
    ▼
 proxy (internal/proxy)  ── forwards with zero buffering, flushes every SSE chunk
    ├─▶ redactor (internal/redactor)  ── masks outbound secrets, rehydrates inbound
    ├─▶ analyzer (internal/analyzer)  ── context breakdown + canonical prefix diff
    ▼
 upstream api.anthropic.com / api.openai.com   (HTTPS, no interception)
    │
    ▼  response streamed back, placeholders rehydrated across chunk boundaries
 store (internal/store) ──▶ embedded dashboard (internal/ui) on 127.0.0.1:8788
```

The full module walkthrough is in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md); the privacy model is
in [docs/PRIVACY.md](docs/PRIVACY.md).

## Tests

```bash
go test ./... -count=1            # analyzer, redactor, and end-to-end proxy suites
go run ./cmd/agentxray --check    # offline self-check of every subsystem
```

The suite includes the cases that actually matter: appending a turn must not read as a break, a shuffled
key order must not read as a break, an injected timestamp must, a placeholder split across two SSE
chunks must be rehydrated at every possible split offset, and an outbound secret must never reach the
fake upstream.

## Limitations, stated plainly

- **Token counts are estimates** unless the provider reports usage; the estimator is tuned for
  English/code (≈4 bytes per token) and CJK (≈1 token per character), not for billing.
- **Prices are a built-in table**, editable via `AGENTXRAY_PRICING_JSON`. They are a convenience, not
  an invoice.
- **Compressed responses are requested uncompressed** (`Accept-Encoding: identity`) so the tap can read
  the stream. That costs some CPU on very large responses in exchange for reliable parsing.
- **In-memory only** unless `AGENTXRAY_TRACE_DIR` is set; a restart starts empty.

## License

MIT — see [LICENSE](LICENSE).
