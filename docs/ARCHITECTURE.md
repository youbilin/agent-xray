# Agent X-Ray Architecture

`agent-xray` sits cleanly between local AI coding CLIs and upstream LLM endpoints via standard `*_BASE_URL` environment variables:

```text
Coding Agent CLI (Claude Code / Codex / OpenCode)
   │  ANTHROPIC_BASE_URL=http://127.0.0.1:8787
   ▼
Local Transparent Proxy (internal/proxy/proxy.go)
   ├─▶ Redactor (internal/redactor) ── masks outbound secrets & rehydrates responses
   ├─▶ Analyzer (internal/analyzer) ── builds ContextBreakdown + byte-level CacheDiff
   └─▶ Upstream API (Anthropic / OpenAI) via zero-buffering SSE pass-through
   ▼
Embedded DevTools Web UI (internal/ui/server.go) on http://127.0.0.1:8788
```
