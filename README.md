# claude-fp-scrubber

A **CLIProxyAPI** plugin that strips browser / IDE-forged fingerprint headers from
outbound Claude API requests and force-overrides the identity headers to a stable
`claude-cli` device profile.

Targets a common leak: when clients like Cursor (Electron-based) proxy requests
through CPA, they leak headers such as `Sec-Fetch-Mode: cors`,
`X-Stainless-Helper-Method: stream`, and `Accept-Language: *` — telltale signs of a
non-CLI client. Anthropic uses these signals for anti-abuse rate-limiting.

## What it does

Implements `RequestInterceptor.InterceptRequestAfterAuth`. Runs **after** credential
selection, **before** dispatch to Anthropic. For requests where `ToFormat == "claude"`:

1. **Strips** browser / IDE-specific headers:
   - `Sec-Fetch-Mode` / `Sec-Fetch-Dest` / `Sec-Fetch-Site` / `Sec-Fetch-User`
   - `Origin`, `Referer`
   - `X-Stainless-Helper-Method`
2. **Force-overrides** identity headers to a stable Claude Code profile:
   - `User-Agent: claude-cli/2.1.63 (external, cli)`
   - `X-Stainless-Package-Version: 0.74.0`
   - `X-Stainless-Runtime-Version: v24.3.0`
   - `X-Stainless-Os: MacOS`
   - `X-Stainless-Arch: arm64`
   - `X-Stainless-Lang: js`, `X-Stainless-Runtime: node`
   - `Accept-Language: en-US,en;q=0.9`
   - `X-Stainless-Retry-Count: 0`

Both lists are overridable via plugin config.

## Config

`config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    claude-fp-scrubber:
      enabled: true
      priority: 10
      enabled_scrub: true         # master switch (default true)
      only_claude_format: true    # only touch ToFormat==claude (default true)
      # Optional: override the built-in strip/override lists
      # strip_headers: ["Sec-Fetch-Mode", "Origin", ...]
      # override_headers:
      #   User-Agent: "claude-cli/2.1.70 (external, cli)"
      #   X-Stainless-Package-Version: "0.80.0"
```

## Build

Requires Go 1.26+, CGO, and a CPA source tree.

```bash
# Adjust the replace path in go.mod to point to your CPA source, then:
CGO_ENABLED=1 go build -buildmode=c-shared -o claude-fp-scrubber.so .
cp claude-fp-scrubber.so <cpa-data>/plugins/
```

Or via Docker (avoids installing Go locally):

```bash
docker run --rm \
  -v $(pwd):/src \
  -v /path/to/CLIProxyAPI:/cpasrc:ro \
  -v $(pwd)/dist:/out \
  -w /src \
  -e CGO_ENABLED=1 \
  golang:1.26 \
  sh -c "go build -buildmode=c-shared -o /out/claude-fp-scrubber.so ."
```

## License

MIT
