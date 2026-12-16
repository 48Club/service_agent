# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

`service_agent` is a small Go reverse proxy ("agent") that sits in front of 48Club's BSC RPC sentry node. It accepts JSON-RPC over HTTP and WebSocket on `:80`, enforces per-IP rate limits, answers or rejects some requests locally, and forwards the rest to the single upstream configured as `sentry` in `config.json`. It is designed to run behind Cloudflare.

## Commands

- Build: `go build ./...`
- Run: `go run .` — binds `:80` (needs privileges) and must have `config.json` in its working directory; `config.init()` reads it and panics if it is missing or malformed.
- Fast tests: `go test ./types/`
- Rate-limit tests: `handler/limit_method_test.go` needs a `config.json` in `handler/` that declares an `exception_limiter` for `fast.bsc-rpc.com` (the file's header comment has one); copy it in, `go test ./handler/ -run 'TestReads|TestTransactions|TestReadBatch'`, then delete it.
- `tools` and `test` tests import packages that initialize the config, and `go test` runs each package with that package's directory as CWD, so `config.json` must be copied into the package dir first:
  ```bash
  cp config.json tools/ && go test ./tools/ -run TestIsValidMethodName; rm tools/config.json
  cp config.json test/  && go test ./test/  -run TestHexFormat;       rm test/config.json
  ```
- Avoid running `go test ./...` or the whole `test/` package blindly: `TestByteSpace` (2^29 iterations), `TestIpcidr` (100M iterations) and `TestWsConn` (dials `wss://0.48.club`) are slow or network-dependent. Select tests with `-run`.
- `go vet ./...` currently reports one pre-existing issue (`t.Fatal` called from a goroutine in `test/websocket_test.go`).
- Known failure: `TestDecodeRequestBodyRejectsInvalidMethod` expects the error payload under the `error` key, but `buildGethResponse` always emits it under `result`. Don't assume your change caused it.
- No CI, Makefile, or linter config exists; standard Go tooling only.

## Architecture

### Entry point and middleware

`main.go` registers no routes: both `NoRoute` and `NoMethod` go to `handler.AnyHandler`, so every RPC request funnels through one handler. Middleware order: `CustomLoggerMiddleware` (suppresses routine statuses 200/204/429/422 and websocket 400), CORS `*` (`handler.CORSConfig`, preflight Max-Age 7200 s), `CheckHeader` (per-domain `X-48-Token` gate), `SetMaxRequestBodySize` (0.5 MB request cap), `CheckIPMiddleware` (CDN trust + rate-limit check + `X-RateLimit-*` headers), `CustomRecoveryMiddleware`. `TrustedPlatform` is Cloudflare by default so `c.ClientIP()` honors `CF-Connecting-IP`; the `cdn_platforms` config value overrides it.

### Request routing (`handler.AnyHandler`)

1. Host must be in `domains` or end with `.48.club` / `.bsc-rpc.com` (`tools.IsRpc`); otherwise 403.
2. `HEAD` / `OPTIONS` → `tools.GetRpcStatus()` dials the sentry and returns 204 if its head block is at most 20 s old, else 500.
3. `POST` → `rpcHandler`: `tools.DecodeRequestBody` decides whether the agent answers locally or forwards to `sentry` via `proxyHandler`, and how much rate-limit quota the request consumes.
4. `GET /ws/` with an upgrade request → `handleWebSocket` tunnels to `ws://<sentry host>`; each client text message goes through the same decode/limit pipeline, and agent-built responses are written back directly.
5. Anything else → `proxyHandler` (websockets reaching it get 400).

### Local answers and limit decisions (`tools.DecodeRequestBody`)

- Classifies the body by its first non-space byte: `{` single request, `[` batch. Unparseable JSON is forwarded untouched.
- Single requests: the method name may contain only ASCII letters/digits and at most one `_`; otherwise the agent replies `-32601` without forwarding. Batch requests are **not** method-name-validated.
- Methods listed in `skip_limit_methods` (transaction sending) are never rate limited, on any host.
- Agent-answered special cases: `eth_gasPrice` on host `0.48.club` returns `0x1`; `eth_call` with `to == 0x…48` and `value == 48` returns `0x30`. `buildGethResponse` wraps these payloads under `result`.
- Batches: when every call is a `skip_limit_methods` call, `skipLimit` is true (and `batchCount` is the number of those calls); otherwise `batchCount` is the number of non-skip calls. How they are charged is decided by `handler.chargeRequest` (below).

### Rate limiting (`limit`)

Fixed-window per-IP limiters. Global tiers are 80 req/5 s and 720 req/1 min (`limit.Limits`). IP keys come from `tools.FormatIP`: exact IPv4, IPv6 collapsed to `/64`. The rules do not depend on the Host. JSON-RPC (HTTP POST and WebSocket text messages) is charged in `rpcHandler` / `handleWebSocket` via `handler.chargeRequest`:

- Requests made only of `skip_limit_methods` (transaction sending, e.g. `eth_sendRawTransaction`) are never limited: not counted, any batch size, and not blocked when the IP has used up its read quota.
- Requests containing any other method are charged per non-skip call against the global tiers, and batches with more than `max_batch_query` such calls get 429. Transactions inside a mixed batch are not counted.

`CheckIPMiddleware` does not pre-check POSTs (the decision needs the methods); `rpcHandler` writes the `X-RateLimit-*` headers. Other requests (GET and other non-JSON-RPC traffic, non-text WebSocket messages) get a pass-only pre-check against the global tiers.

Until 2026-12 the rules were per Host: `exception_limiter` hosts (`fast.bsc-rpc.com`, `privacy.bsc-rpc.com`) gave every method 400 req/5 s and skipped the batch cap, which let one client push ~80 Multicall reads per second through them; and on normal hosts the pre-check could 429 `eth_sendRawTransaction` once the IP had used its read quota. `exception_limiter` entries are still parsed and their `x-48-token` is still enforced by `CheckHeader`, but `window` / `limit` no longer have any effect. `handler/limit_method_test.go` pins the behaviour.

### IP trust (`tools.CheckGinIP`, `cloudflare`)

The direct peer (`RemoteIP`) must be a Cloudflare IP (embedded `cloudflare/ips-v4` / `ips-v6`, refreshed with `cloudflare/update.sh`), unless `cdn_platforms` is configured; otherwise 403. The resolved client IP is what gets rate limited and placed in `X-Forwarded-For`.

### Proxying (`handler.proxyHandler`)

`httputil.ReverseProxy` to `sentry`: preserves the client `Host`, strips `cf-*` request headers, sets `X-Forwarded-Proto`, caps the response body at 100 MB, and returns 502 on upstream errors.

Browser simple requests (2026-12, OKX asked to skip the CORS preflight when an in-app page broadcasts transactions): a `POST` whose Content-Type media type is `text/plain` (browsers send `text/plain;charset=UTF-8` for a string body) is forwarded with `Content-Type: application/json`, because geth answers 415 to anything that is not a JSON type. Such a request is still parsed, limited and answered as JSON-RPC like any other. Other methods and content types are passed through unchanged. Preflight answers carry `Access-Control-Max-Age: 7200` (`handler.CORSConfig`; without it Chromium caches a preflight for only 5 s). Same behaviour as comptoir (its 2026-12-12 change). Tests: `handler/simple_request_test.go` (needs a `config.json` in `handler/`). The local `ethclient` package's `Send2Sentry` exists but is not used by the request path.

### eth_getLogs range statistics (`stats`, `tools/getlogs.go`)

`get_logs_watch` is disabled by default. When enabled, `tools.DecodeRequestBody` observes every `eth_getLogs` sub-request (single, batch, and WebSocket) at call time — statistics are advisory and never affect forwarding. Requests with `toBlock - fromBlock > threshold` (default 250) are counted by address and topic, both globally and per Host. Missing / `latest` / `safe` / `finalized` / `pending` block tags resolve against a latest height cached from `sentry` and refreshed every 3 s in the background; the request path never calls the node. Addresses (string or array; missing → `*`) and topics (all positions, OR arrays flattened) are deduplicated within a request, lowercased, and tracked with bounded Space-Saving heavy-hitter lists (`max_keys` is the per-list capacity; counts are approximate upper bounds, and `evictions` counts key replacements). `stats.RunReporter` rewrites the configured JSON file every `interval` seconds with window (reset per snapshot) and cumulative scopes, top-N lists, `algorithm`/`key_capacity`, parse-error/eviction counters, and latest-height metadata.

### Config (`config`)

`config.json` is read once at process start and is gitignored. Fields: `sentry`, `cdn_platforms`, `domains`, `exception_limiter` (`domain`, `x-48-token`, `window` in seconds, `limit`), `skip_limit_methods`, `max_batch_query`, and the optional `get_logs_watch` block (`enabled`, `file`, `interval` seconds, `threshold`, `top_n`, `max_keys`). Defaults when omitted: interval 60 s, threshold 250, top_n 20, max_keys 2000, file `getlogs_stats.json`. Derived lookup sets/maps are built in `init()`; tests that need a different `SkipLimitMethods` must set `config.GlobalConfig.SkipLimitMethods` themselves.

```json
"get_logs_watch": {
  "enabled": true,
  "file": "/var/lib/service_agent/getlogs_stats.json",
  "interval": 60,
  "threshold": 250,
  "top_n": 20,
  "max_keys": 2000
}
```

### Deployment scripts

`upgrade.sh` is the server-side script fetched and piped to zsh from GitHub; it installs jq, runs `go install github.com/48Club/service_agent@<commit>`, patches `~/.config/service_agent/config.json` to add `skip_limit_methods`, and restarts `service_agent.service`. `run.sh` SSHes over a hard-coded list of production hosts and runs the same upgrade. Both target live servers — don't execute them unless explicitly asked.
