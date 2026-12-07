# Releasing agent-xray

Releases are cut from a tag; nothing is uploaded by hand.

```bash
git tag -a v0.2.1 -m "v0.2.1 — short description"
git push origin v0.2.1
```

`.github/workflows/release.yml` then runs the test suite and GoReleaser, which produces:

| artefact | platform |
| --- | --- |
| `agent-xray_<ver>_linux_amd64.tar.gz` | Linux x86-64 |
| `agent-xray_<ver>_linux_arm64.tar.gz` | Linux ARM64 |
| `agent-xray_<ver>_darwin_amd64.tar.gz` | macOS Intel |
| `agent-xray_<ver>_darwin_arm64.tar.gz` | macOS Apple silicon |
| `agent-xray_<ver>_windows_amd64.zip` | Windows x86-64 |
| `checksums.txt` | all of the above |

Verify a download before running it:

```bash
sha256sum -c checksums.txt --ignore-missing
```

## Versioning

`version` in `cmd/agentxray/main.go` is a fallback for `go build` from a checkout. Release binaries get
the tag injected at link time:

```yaml
ldflags:
  - -s -w
  - -X main.version={{ .Tag }}
```

`agentxray --version` is the first thing a user runs when something looks wrong, so check it on a
downloaded artefact after tagging — a `v0.2.1` archive that reports `v0.2.0` means the ldflags stopped
working. Keep the fallback string in the source at least roughly current so `go run` output is not
wildly misleading either.

## Snapshot builds

```bash
goreleaser release --snapshot --clean
```

Writes the same archives into `dist/` without touching GitHub.

## Optional: Homebrew and Scoop

Publishing to a tap/bucket is deliberately **not** wired into the default config — a release must not
fail because an optional channel is unconfigured (it did once; that is why this section exists). To
enable it:

1. Create `youbilin/homebrew-agent-xray` and `youbilin/scoop-agent-xray`.
2. Create a PAT with `contents: write` on both and store it as the `HOMEBREW_TAP_TOKEN` repository
   secret.
3. Append this block to `.goreleaser.yaml`, at the top level:

```yaml
brews:
  - name: agent-xray
    repository:
      owner: youbilin
      name: homebrew-agent-xray
      token: "{{ .Env.HOMEBREW_TAP_TOKEN }}"
    homepage: https://github.com/youbilin/agent-xray
    description: Local AI agent traffic and Prompt Cache breakpoint inspector
    install: |
      bin.install "agentxray"
    test: |
      system "#{bin}/agentxray", "--version"

scoops:
  - name: agent-xray
    repository:
      owner: youbilin
      name: scoop-agent-xray
      token: "{{ .Env.HOMEBREW_TAP_TOKEN }}"
    homepage: https://github.com/youbilin/agent-xray
    description: Local AI agent traffic and Prompt Cache breakpoint inspector
    license: MIT
```

Because the token is referenced only from a block you add yourself, an unset secret can no longer make
`goreleaser` fail — but if you do enable it, set the secret **before** the next tag.

## If a release fails

The GitHub release is published before the optional channels run, so assets are usually already
attached when a later step fails. Fix the cause, delete the tag and the release, then re-tag the same
commit:

```bash
gh release delete v0.2.1 --yes
git push --delete origin v0.2.1
git tag -d v0.2.1
```
