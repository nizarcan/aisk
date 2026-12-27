# HTTP API

`aisk run` is keepalive-only by default. Enable the optional HTTP server with `--http` (default `127.0.0.1:9878`; `-p`/`--port`, `--host`, and `--live-usage` imply `--http`) or in `config.toml`:

```toml
[http]
enabled = true
host = "127.0.0.1"
port = 9878
live_usage = false
min_interval = "10s"
# auth_token = "secret"
# auth_token_file = "~/.config/aisk/http.token"
```

## Endpoints

| Endpoint | Description |
|---|---|
| `GET /livez` | Returns `ok` while the process is up (exempt from Bearer auth) |
| `GET /healthz` | JSON health report. Returns `503` when `failing` (stalled worker, stale heartbeat, failing scan). Probe/ping failures, exhausted ping budget, and expiring logins report `degraded` (`200` unless `?strict=1`) |
| `GET /status`, `/status/{provider:name}` | Daemon's cached view of every account (state, window, next check/ping, last ping, budget, login lifetime, health, usage windows). Makes no outbound calls |
| `GET /metrics` | Prometheus text exposition (see [Metrics](metrics.md)) |
| `GET /usage`, `/usage/{provider:name}` | Enabled only with `--live-usage`: queries providers concurrently and returns fresh usage windows |

### Example Requests

With auth disabled (the default):

```bash
curl -s http://127.0.0.1:9878/livez
curl -s http://127.0.0.1:9878/status
curl -s http://127.0.0.1:9878/status/claude:work
curl -s http://127.0.0.1:9878/usage/claude:work   # requires --live-usage
```

When Bearer auth is enabled, send the token on every endpoint except `/livez`:

```bash
curl -s -H "Authorization: Bearer $TOKEN" http://127.0.0.1:9878/healthz
```

### Live Usage (`/usage`)

- Concurrent reads for the same account, including alert checks, share one in-flight probe, bounded by `[http] probe_timeout` (default `10s`).
- Successful reads younger than `[http] min_interval` (default `10s`; `0s` disables caching) are reused and marked `"cached": true`. Transient failures are not cached.
- Expired Claude access tokens are renewed automatically during live reads. Failed entries include `error`, `token_expired` (when applicable), and the daemon's `last_known` report. `/usage` returns `502` only if every account failed.
- Live reads refresh what `/status` and `/metrics` display. Keepalive only falls back on them when its own check is rate-limited.

### Security

- **Loopback DNS-rebinding guard:** when bound to a loopback address without auth configured, requests with non-loopback `Host` headers are rejected with `403`.
- **Bearer authentication:** set `[http] auth_token` or `[http] auth_token_file` in `config.toml` to require `Authorization: Bearer <token>` on all endpoints except `/livez` (strongly recommended for non-loopback binds).
