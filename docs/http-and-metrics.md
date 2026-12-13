# HTTP Status Server & Prometheus Metrics

`aisk run` is keepalive-only by default. Enable the optional HTTP server with `--http` (default `127.0.0.1:9878`; `-p`/`--port`, `--host`, and `--live-usage` imply `--http`) or `[http] enabled = true` in `config.toml`.

## Endpoints

| Endpoint | Description |
|---|---|
| `GET /livez` | Returns `ok` while the process is up (exempt from Bearer auth) |
| `GET /healthz` | JSON health report. Returns `503` when `failing` (stalled worker, stale heartbeat, failing scan). Probe/ping failures, exhausted ping budget, and expiring logins report `degraded` (`200` unless `?strict=1`) |
| `GET /status`, `/status/{provider:name}` | Daemon's cached view of every account (state, window, next check/ping, last ping, budget, login lifetime, health, usage windows). Makes no outbound calls |
| `GET /metrics` | Prometheus text exposition |
| `GET /usage`, `/usage/{provider:name}` | Enabled only with `--live-usage`: queries providers concurrently and returns fresh usage windows |

### Live Usage (`/usage`)

- Concurrent requests for the same account share one in-flight probe.
- Successful reads younger than `[http] min_interval` (default `10s`; `0s` disables caching) are reused and marked `"cached": true`. Transient failures are not cached.
- Expired Claude access tokens are renewed automatically during live reads. Failed entries include `error`, `token_expired` (when applicable), and the daemon's `last_known` report. `/usage` returns `502` only if every account failed.
- Live reads refresh what `/status` and `/metrics` display without affecting keepalive decisions.

### Security

- **Loopback DNS-rebinding guard:** when bound to a loopback address without auth configured, requests with non-loopback `Host` headers are rejected with `403`.
- **Bearer authentication:** set `[http] auth_token` or `[http] auth_token_file` in `config.toml` to require `Authorization: Bearer <token>` on all endpoints except `/livez` (strongly recommended for non-loopback binds).

## Prometheus Metrics

Exposed on `GET /metrics` and/or written atomically to `[metrics] textfile` for the `node_exporter` textfile collector. All per-account metrics carry `provider` and `account` labels.

### Gauges

| Metric | Meaning |
|---|---|
| `aisk_build_info{version}` | Build version (always `1`) |
| `aisk_heartbeat_timestamp_seconds` | Last supervisor loop heartbeat |
| `aisk_account_info{model,adopted,plan}` | Registered account (always `1`) |
| `aisk_paused` | `1` while paused |
| `aisk_probe_success` | `1` if the last usage check succeeded |
| `aisk_last_probe_success_timestamp_seconds` | Timestamp of last successful usage check |
| `aisk_ping_success` | `1` if the last ping succeeded |
| `aisk_last_ping_timestamp_seconds` | Timestamp of last ping attempt |
| `aisk_last_successful_ping_timestamp_seconds` | Timestamp of last successful ping |
| `aisk_window_resets_timestamp_seconds` | End of current session window |
| `aisk_window_used_percent` | Session window usage when last checked |
| `aisk_window_confirmed` | `1` when current window is confirmed anchored |
| `aisk_pings_in_budget` | Unconfirmed pings in current budget period |
| `aisk_ping_budget_exhausted` | `1` while ping budget blocks further pings |
| `aisk_next_check_timestamp_seconds` | Next scheduled check |
| `aisk_next_ping_timestamp_seconds` | Next planned ping (accounting for `active_hours`) |
| `aisk_login_expires_timestamp_seconds` | Refresh-token expiry (when published by provider) |
| `aisk_token_expires_timestamp_seconds` | Short-lived access-token expiry |
| `aisk_subscription_active_until_timestamp_seconds` | Subscription paid-through date |
| `aisk_usage_checked_timestamp_seconds` | When the per-window usage report was last read |
| `aisk_usage_used_percent{window}` | Used percent per window (`five_hour`, `weekly`, ...) |
| `aisk_usage_resets_timestamp_seconds{window}` | Reset timestamp per window |
| `aisk_usage_limited{window}` | `1` while window limit is reached |
| `aisk_last_probe_duration_seconds` | Duration of the last usage check |
| `aisk_last_ping_duration_seconds` | Duration of the last ping |

### Counters

| Metric | Meaning |
|---|---|
| `aisk_probes_total{outcome}` | Process-lifetime usage checks (`ok`, `error`, `token_expired`) |
| `aisk_pings_total{outcome}` | Process-lifetime pings (`ok`, `error`) |
| `aisk_token_refreshes_total{outcome}` | Process-lifetime non-ping token renewals (`ok`, `error`) |
| `aisk_ping_cost_usd_total` | Cumulative API-equivalent ping cost reported by provider CLIs |

### Suggested Alert Rules

Exclude paused accounts with `unless on(provider, account) aisk_paused == 1`:

- **Daemon stalled:** `time() - aisk_heartbeat_timestamp_seconds > 1800`
- **Probe failing:** `aisk_probe_success == 0` for `30m`
- **Ping failing:** `aisk_ping_success == 0` for `15m`
- **Window overdue:** `time() - aisk_window_resets_timestamp_seconds > 1800`
- **Budget exhausted:** `aisk_ping_budget_exhausted == 1`
- **Login expiring soon:** `aisk_login_expires_timestamp_seconds - time() < 3 * 86400`
