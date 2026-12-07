# Privacy & Security Guarantees

- **Loopback Only**: Both proxy (`127.0.0.1:8787`) and Web UI (`127.0.0.1:8788`) bind strictly to localhost by default so traffic is never exposed to a LAN.
- **Zero MITM Certificates**: Uses official `ANTHROPIC_BASE_URL` / `OPENAI_BASE_URL` routing instead of installing a system-wide root CA certificate.
- **Zero Telemetry**: No analytics, update checks, or remote logging. All request traces remain in local memory/disk.
- **Outbound Secret Redaction**: Ephemeral mapping keeps real API keys and tokens on your machine while masking outbound prompts.
