# Privacy & Security Guarantees

agent-xray sees every prompt an agent sends, which is the most sensitive text on the machine. It is
built so that trust is structural rather than promised.

## Loopback only

Both listeners bind `127.0.0.1` by default and `Config.Validate` rejects `0.0.0.0` / `::` at startup.
A non-loopback bind requires the explicit `AGENTXRAY_ALLOW_PUBLIC_BIND=1` escape hatch, which exists
only for container or VM setups where the network namespace already isolates the port.

## No MITM certificate

Traffic reaches the proxy because the agent is *told* to use it via `ANTHROPIC_BASE_URL` /
`OPENAI_BASE_URL`. The proxy then makes its own ordinary TLS connection to the real upstream. Nothing
is intercepted, so no root CA is installed and no `SSL_CERT_FILE` / `NODE_EXTRA_CA_CERTS` juggling is
needed. Uninstalling is `rm`.

## Zero telemetry

No analytics, no crash reporting, no update checks, no remote logging. The process opens outbound
connections only to the upstream URLs you configured.

## Outbound redaction with local rehydration

Recognised credentials are replaced with `__AXR_SECRET_<n>__` before the request leaves the machine, and
restored in the response before it reaches the agent. The mapping lives in process memory only; it is
never written to a trace, a report, or an API response.

Detectors cover: Anthropic, OpenAI, GitHub (classic + fine-grained), AWS access key ids and secrets,
Slack, Google, Stripe, Hugging Face, npm, JWT, private key headers, `Bearer`, basic auth,
database URLs with inline passwords, and quoted `password=` assignments. An optional Shannon-entropy
heuristic catches opaque blobs the prefix rules miss, and can be turned off
(`AGENTXRAY_REDACT_HIGH_ENTROPY=false`) when it over-masks hashes in code.

The vault has a byte budget (`8 MiB`). Once exceeded, later secrets are **left intact rather than
partially masked** — a half-masked credential is worse than a clearly unmasked one — and the vault
reports `saturated` in `/api/vault`.

## What is retained, and for how long

| data | default | control |
| --- | --- | --- |
| exchanges in memory | 200, ring buffer | `AGENTXRAY_BUFFER_SIZE` |
| request/response body preview | capped at `AGENTXRAY_MAX_BODY_BYTES` | same |
| on disk | nothing | only if `AGENTXRAY_TRACE_DIR` is set |
| trace files | one JSONL per run, redacted | delete the directory |

`POST /api/clear` empties the ring. Killing the process empties everything else.

## Export safety

`/api/export` renders from the stored, already-redacted bodies. The HTML report is a single file with
no scripts, no external assets, and no network references, so it can be attached to a public issue
without a follow-up scrub.

## Reporting a problem

If you find a way to make a secret reach the upstream, a trace file, or an API response, that is the
one bug class this project treats as critical. Open an issue with the detector family and a redacted
sample — never a live credential.
