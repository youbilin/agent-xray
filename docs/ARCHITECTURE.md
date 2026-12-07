# Agent X-Ray Architecture

`agent-xray` sits between local AI coding CLIs and the upstream LLM endpoints, using the officially
supported `*_BASE_URL` environment variables rather than TLS interception.

```text
Coding Agent CLI (Claude Code / Codex / OpenCode)
   │  ANTHROPIC_BASE_URL=http://127.0.0.1:8787
   ▼
Local transparent proxy (internal/proxy)
   ├─▶ redactor (internal/redactor) ── masks outbound secrets, rehydrates inbound across SSE chunks
   ├─▶ analyzer (internal/analyzer) ── ContextBreakdown + canonical CacheDiff + TTL tracker
   ▼
Upstream (api.anthropic.com / api.openai.com) over HTTPS, zero-buffering SSE pass-through
   │
   ▼
Bounded ring buffer (internal/store) ──▶ embedded dashboard (internal/ui) on 127.0.0.1:8788
                                     └─▶ optional JSONL trace (internal/trace)
```

## Packages

| package | responsibility |
| --- | --- |
| `cmd/agentxray` | CLI: `serve`, `wrap`, short-cuts (`claude`/`codex`/`opencode`), `--check` |
| `internal/config` | env-driven config with loopback-only validation |
| `internal/proxy` | request/response tap, provider routing, SSE pass-through, usage extraction |
| `internal/analyzer` | context breakdown, token estimation, canonical prefix diff, pricing, TTL |
| `internal/redactor` | credential detectors, entropy heuristic, streaming rehydration state machine |
| `internal/store` | ring buffer, subscriber fan-out, usage parsers, conversation keying |
| `internal/ui` | embedded single-page dashboard + JSON/SSE endpoints |
| `internal/trace` | JSONL writer and the self-contained HTML report renderer |
| `internal/demo` | deterministic 5-turn session with exactly one injected cache break |

## Request lifecycle

1. **Read** — the body is read once (capped at `AGENTXRAY_MAX_BODY_BYTES` for the retained copy) because
   it must be both replayed upstream and inspected.
2. **Route** — `UpstreamFor` picks Anthropic vs OpenAI from the path first (`/v1/messages` vs
   `/v1/chat/completions`, `/v1/responses`), then from `anthropic-beta` / `anthropic-version` headers,
   then from the body shape. Explicit prefixes (`/_anthropic/`, `/_openai/`) override everything.
3. **Redact** — outbound bodies pass through the redactor; matched secrets become
   `__AXR_SECRET_<n>__` and are recorded in an ephemeral in-memory vault with a byte budget.
4. **Analyze** — the redacted body is parsed into a `ContextBreakdown`: system blocks, tool schemas
   grouped by MCP server, history, tool results, thinking blocks, images.
5. **Diff** — the previous turn of the same conversation (keyed by model + first user message, *not*
   the system prompt) is compared canonically. The result names the breaking field and prices the
   rebuild.
6. **Forward** — a new upstream request is built with hop-by-hop headers stripped and
   `Accept-Encoding: identity` so the tap can read the stream.
7. **Publish early** — the exchange is added to the store as soon as headers arrive, so the dashboard
   shows the turn while it is still streaming.
8. **Stream** — chunks are written and flushed immediately; a `StreamRehydrator` holds back at most a
   partial placeholder at the tail so `__AXR_SECRET_1__` split across two chunks is restored.
9. **Finalize** — the tapped copy is scanned for usage (`message_start` / `message_delta` / OpenAI
   `usage`), costed against the price table, and the exchange is replaced in the store.

## Why the diff is canonical

A naive string diff of two JSON bodies is useless: `encoding/json` map iteration order, client-side key
reordering, and whitespace all produce false "cache break" reports. `canonicalStream` therefore:

- emits top-level fields in a fixed cache-friendly order (model → system → tools → params → extras →
  conversation) because agents only ever *append* to the conversation;
- sorts object keys recursively;
- splits system/messages into one segment per block, recording each segment's byte range so an offset
  can be translated back into `messages[7].content[0]`.

`stableFirst` exists precisely so a plugin injecting an unknown top-level key is still caught — it
lands with the stable prefix, not with the growing conversation.

## SSE handling rules

- Never buffer a whole response to analyze it. Read, tap, write, flush.
- The tapped copy is bounded; the client stream is not.
- `Content-Length` is dropped because rehydration changes the byte count.
- `Cache-Control: no-cache` and `X-Accel-Buffering: no` are set so intermediaries do not coalesce.

## Cost model

`internal/analyzer/pricing.go` holds per-million-token input/output/cache-read/cache-write rows with
longest-prefix model matching and a mid-tier fallback for unknown models. Cache read is priced at the
provider's discounted rate, cache write at the premium, and the "avoidable" number in the UI is
`rebuild − cached` for the current prefix size. `AGENTXRAY_PRICING_JSON` merges overrides at startup.

## Failure behaviour

| condition | behaviour |
| --- | --- |
| upstream unreachable | 502 to the agent, the attempt is recorded with its error |
| upstream 4xx/5xx | status and body pass through unchanged, still recorded |
| body not JSON | forwarded untouched, exchange marked `protocol: raw` |
| vault budget exceeded | secret left intact rather than half-masked; vault reports `saturated` |
| non-loopback bind | startup refused unless `AGENTXRAY_ALLOW_PUBLIC_BIND=1` |
