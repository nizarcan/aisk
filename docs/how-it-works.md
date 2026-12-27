# How `aisk` Works

AI coding subscriptions meter usage in rolling **5-hour session windows** that start on your first request after the previous window expires. `aisk` sleeps until a window ends, sends a single minimal prompt through the provider's official CLI to anchor the next window, confirms it took hold, and goes back to sleep.

A typical idle account costs three requests per 5-hour window: a usage check at the boundary, the ping, and a confirmation check.

## Decision Model

On each check, `aisk` reads the provider's session window and classifies it:

| State | Meaning | Action |
|---|---|---|
| `none` | No window on record | Ping |
| `lapsed` | Window ended (plus 60s grace) | Ping |
| `projected` | 0% usage and reset is a full window away (provider projecting a future window) | Ping |
| `active` / `limited` | Window is running (or at 100% quota) | Sleep until reset + grace (+ jitter) |

### Confirmation

After a ping, `aisk` re-reads the usage endpoint (retrying briefly if the endpoint lags):

- **Non-zero usage**: immediately marked **confirmed**.
- **Still 0%**: could be an anchored window (e.g., Codex reports whole percents) or a projection. `aisk` re-checks once the two can be distinguished: **15 minutes later** for Codex, OpenCode Go, and Antigravity, or **just past the next full hour** for Claude (which floors window ends to the hour). If the reset timestamp stayed put, the window is confirmed; if it drifted, `aisk` treats it as unanchored and tries again.

## Guardrails

- **Ping budget**: at most `engine.max_pings_per_window` (default `3`) unconfirmed pings per 5-hour period, regardless of what the usage endpoint reports.
- **Limit awareness**: never pings while a provider reports the window limit as reached.
- **Exponential backoff**: failing usage checks back off `2m -> 30m`; failing pings back off `5m -> 60m`.
- **Boundary jitter**: adds `[0, engine.jitter)` (default `15s`) past window boundaries so aligned accounts do not fire simultaneously.
- **Rate-limited checks**: when a usage check gets HTTP 429, `aisk` uses a reading made in the last 5 minutes by `/usage` or [alerts](alerts.md), if there is one, instead of failing.
- **Expired access tokens**: treated as routine, not a failure. For Claude, `aisk` asks Claude Code to renew silently via `claude auth status --text` (no model call, no quota). Otherwise, `aisk` trusts the last known window until it ends and lets the next ping renew the token.
- **Crash-safe state**: account metadata and state files are written via fsynced atomic renames; corrupt state files are backed up to `state.json.corrupt` instead of wedging the account.

## Active Hours

By default `aisk` keeps windows rolling 24/7. To skip overnight or weekend pings, configure `[engine.active_hours]` in `config.toml` (or per-account `active_hours` in `account.json`):

```toml
[engine.active_hours]
from = "07:00"
to = "22:00"
timezone = "America/New_York"
days = ["mon", "tue", "wed", "thu", "fri"]
```

Overnight ranges (such as `from = "22:00"`, `to = "06:00"`) are supported. Outside active hours, automatic pings sleep until the next allowed window start (`aisk ping --force` still overrides).

## Daemon Architecture & Layout

- One goroutine per account, coordinated under a single daemon lock (`$STATE_DIR/daemon.lock`).
- CLI commands (`login`, `remove`, `rename`, `pause`, `resume`, `ping`) wake a running daemon immediately over its Unix control socket (`$STATE_DIR/aisk.sock`, mode `0600`). `SIGHUP` also triggers a rescan, with periodic rescans as a fallback.
- `AISK_HOME` overrides XDG directories to root config, data, and state under one path.

```text
~/.config/aisk/config.toml                                    optional global config
~/.local/share/aisk/accounts/<provider>/<name>/account.json   account metadata
~/.local/share/aisk/accounts/<provider>/<name>/home/          managed CLI home
~/.local/share/aisk/accounts/<provider>/<name>/secrets/       usage tokens (0600)
~/.local/state/aisk/<provider>/<name>/                        state.json, alerts.json, paused, workdir
~/.local/state/aisk/aisk.sock                                 daemon control socket (0600)
```
