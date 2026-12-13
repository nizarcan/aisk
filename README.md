# aisk: AI subscription keepalive

AI coding subscriptions meter usage in rolling **5-hour session windows**. A
window starts with your first request after the previous one ended, so an idle
gap delays the next window until you come back. aisk starts the next window
the moment the previous one ends, by sending a one-word prompt through the
provider's own CLI, and otherwise stays asleep.

| Provider | ID | Usage source | Ping | Default model |
|---|---|---|---|---|
| Claude (Pro/Max) | `claude` | OAuth usage endpoint (the data behind `/usage`) | `claude -p`, no tools, MCP or session persistence | `haiku` |
| OpenCode Go | `opencode-go` | Go usage endpoint, read-only Console token | `opencode run` in an archived throwaway session, deleted afterwards | `cheapest` (alias) |
| Codex (ChatGPT plan) | `codex` | ChatGPT usage endpoint (the data behind `/status`) | `codex exec --ephemeral`, read-only sandbox, low reasoning | `luna` (alias) |
| Antigravity (Google AI Pro/Ultra) | `antigravity` | `agy usage --json` (5-hour and weekly quota buckets) | `agy -p --sandbox`, throwaway conversation deleted afterwards | `hydrogen` (alias) |

A typical idle account costs three requests per window: a usage check at the
boundary, the ping, and a confirmation.

## Install

```bash
brew install nizarcan/tap/aisk     # macOS and Linux (Homebrew)
brew services start aisk           # run the daemon (launchd / systemd)
```

Or download a release tarball (linux/amd64, linux/arm64, darwin/amd64,
darwin/arm64) from the releases page, or build from source with
`make install` (into `~/.local/bin`).

## Accounts

An account is `provider:name`, for example `claude:work`. aisk never copies or
writes provider credentials (except to carry a managed login along on
`aisk rename`). Each account either:

- has a **managed** login of its own, in a directory aisk owns, made with the
  provider's normal login flow; or
- **adopts** a login the provider CLI already maintains, such as your everyday
  `~/.claude`.

```bash
aisk login -p claude -n work                 # fresh, separate Claude Code login
aisk login -p claude -n personal --adopt     # reuse ~/.claude
aisk login -p opencode-go -n personal --adopt   # reuse your OpenCode login; asks for the usage token
aisk login -p opencode-go -n alt             # separate OpenCode login + usage token
aisk login -p codex -n personal --adopt      # reuse ~/.codex
aisk login -p codex -n work -- --device-auth # separate login; args after -- go to `codex login`
aisk login -p antigravity -n personal --adopt # reuse ~/.gemini (Antigravity CLI)
aisk login -p antigravity -n work -- --no-browser # separate login; args after -- go to `agy login`
aisk accounts
aisk rename claude:work job                  # now claude:job; login, state and pause kept
aisk remove claude:work [--purge]
```

`aisk rename` keeps the provider. On macOS, Claude Code keeps a managed
login in the Keychain under a name derived from the account's directory, so
renaming a managed `claude` account moves that Keychain item along (and
`remove --purge` deletes it); adopted logins are never touched.

How managed logins are isolated:

| Provider | Isolation |
|---|---|
| `claude` | `CLAUDE_CONFIG_DIR=<account>/home` |
| `opencode-go` | `XDG_{DATA,CONFIG,STATE,CACHE}_HOME` under `<account>/home`, plus `opencode --standalone` (private server, not the shared background service) |
| `codex` | `CODEX_HOME=<account>/home` |
| `antigravity` | `HOME=<account>/home`, `XDG_CONFIG_HOME=<account>/home/.config`, `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1` (never touches the shared OS keyring) |

OpenCode Go additionally needs a **read-only OpenCode Console token** for the
usage endpoint. `aisk login` prompts for it (hidden input), or takes
`--usage-token-file`. It is stored with mode 0600 in the account's `secrets/`.

Options: `--model` overrides the ping model, `--cli` the CLI binary,
`--config-dir` adopts a non-default CLI directory.

Model aliases keep the cheapest model current without config changes. Claude
Code resolves `haiku` itself. Codex has no aliases, so aisk resolves a bare
family name (`luna`, `sol`, ...) on every ping to the newest listed,
non-retiring `gpt-<version>-<family>` in the account's `codex debug models`
catalog; `aisk doctor` shows the result (`luna -> gpt-6-luna`). Antigravity
similarly resolves a bare Gemini family name (`hydrogen`, `carbon`, `neon`)
from `agy models` to the newest `gemini-<version>-<family>-low`
(`hydrogen -> gemini-4-hydrogen-low`); selecting a `claude-*` or `gpt-*`
model tracks the third-party `3p-5h` window instead of `gemini-5h`.

OpenCode Go defaults to `cheapest`: on every ping aisk takes the opencode-go
models your installed OpenCode offers (`opencode models`), prices them from
[models.dev](https://models.dev) (cached for a day, stale copy used when
offline), skips deprecated, $0, `-free` and `-contributor` models (the latter
train on requests and are refused unless the workspace allows that), and ranks
the rest by the estimated cost of one ping. If a model is refused, the ping
falls through to the next cheapest (up to three). `aisk doctor` lists the
order with prices.

A full model name is always used as given.

### How long logins last

| Provider | What ends the login | aisk reports |
|---|---|---|
| `claude` | the refresh token, about four weeks after signing in (the 8-hour access token renews itself) | exact expiry from `refreshTokenExpiresAt` |
| `codex` | the refresh token, which is opaque; OpenAI publishes no lifetime, and Codex renews the 10-day access token while the login is used (aisk's pings count) | no expiry; access-token expiry and the subscription's paid-through date |
| `opencode-go` | nothing: a static API key and usage token, valid until revoked | no expiry |
| `antigravity` | the Google OAuth refresh token (no published expiry); `agy` renews the 1-hour access token automatically on usage checks and pings | no expiry; access-token expiry and plan when stored on disk |

`aisk status` and `aisk doctor` show this per account; `doctor` fails the
check within three days of a known expiry. Re-run `aisk login` for a managed
account, or the provider's own login (`claude auth login`) for an adopted one.

## Running

```bash
aisk status [--json]            # live usage per account, state, next check, last ping
aisk accounts [--json]          # list registered accounts
aisk ping claude:work           # one check/act cycle now
aisk ping claude:work --dry-run # check usage and show what would happen, without pinging
aisk ping claude:work --force   # ping even while a window is running or outside active hours
aisk pause claude:work          # stop pinging (aisk resume to undo)
aisk doctor [--json]            # CLI, login and usage endpoint checks, no ping
aisk run                        # the daemon (keepalive only)
aisk run --http -p 9878 --live-usage   # plus the HTTP status server
aisk completion zsh             # print bash, zsh, or fish shell completions
```

As a systemd user service:

```bash
install -Dm644 packaging/systemd/aisk.service ~/.config/systemd/user/aisk.service
systemctl --user daemon-reload && systemctl --user enable --now aisk
loginctl enable-linger "$USER"
journalctl --user -u aisk -f
```

CLI commands (`login`, `remove`, `rename`, `pause`, `resume`, `ping`) wake a
running daemon immediately over its control socket (`$STATE_DIR/aisk.sock`);
`SIGHUP` also triggers an immediate rescan, and periodic rescans act as a
fallback. Only one daemon can run per state directory.

## How it decides

For each account, aisk reads the provider's usage report and turns the session
window into one of these states:

| State | Meaning | Action |
|---|---|---|
| none | no window on record | ping |
| lapsed | the window ended (plus 60 s grace) | ping |
| projected | no usage, and the end is a full window away; the endpoint is projecting a window that is not running | ping |
| active / limited | a window is running | sleep until it ends |

After a ping, aisk reads the window back. A window with recorded usage is
anchored. A window still at 0% might be a projection, so aisk re-checks once
the two can be told apart: 15 minutes later for OpenCode Go and Codex (Codex
reports whole percents, so a fresh window reads 0%), and just past the next
full hour for Claude (Claude rounds window ends to the hour). If the end
time stayed put, the window is **confirmed**. If it moved, the ping did not
anchor a window, and aisk tries again.

Guardrails:

- at most `max_pings_per_window` (default 3) unconfirmed pings per 5 hours;
- no ping while the provider reports the limit as reached;
- exponential backoff on failures (usage checks 2 min → 30 min, pings 5 min → 60 min);
- an expired Claude or Codex access token is routine. For Claude, aisk has
  Claude Code renew it with `claude auth status --text` (no model call, no quota;
  aisk itself never writes the credentials file) and reads again. Otherwise,
  or if that fails, aisk trusts the last known window until it ends, then
  pings, which makes the CLI refresh the token.

## Configuration

Optional, at `~/.config/aisk/config.toml`; see
[`packaging/config.example.toml`](packaging/config.example.toml). `AISK_HOME`
roots config, data and state under one directory instead of the XDG locations.

Layout:

```
~/.local/share/aisk/accounts/<provider>/<name>/account.json   metadata
~/.local/share/aisk/accounts/<provider>/<name>/home/          managed CLI login
~/.local/share/aisk/accounts/<provider>/<name>/secrets/       usage tokens (0600)
~/.local/state/aisk/<provider>/<name>/                        state.json, paused, ping workdir
```

## HTTP status server

`aisk run` only keeps windows alive. `--http` adds a small HTTP server
(default `127.0.0.1:9878`; `-p/--port` and `--host` imply `--http`):

| Endpoint | Returns |
|---|---|
| `GET /livez` | `ok` while the process is up |
| `GET /healthz` | JSON health; 503 when the daemon is not doing its job (a stalled account worker or supervisor loop, a failing account scan). Failing usage checks or pings, an exhausted ping budget and an expiring login are `degraded`: still 200, since a restart does not fix them, unless `?strict=1` |
| `GET /status`, `/status/{provider:name}` | the daemon's view of each account: state, window, next check, last ping, budget, login lifetime, health, and every usage window (session, weekly, ...) as of its last read. Makes no outbound calls |
| `GET /metrics` | Prometheus metrics (below) |
| `GET /usage`, `/usage/{provider:name}` | only with `--live-usage`: reads every account's usage endpoint now, concurrently, and returns all windows |

Live usage details:

- Concurrent requests for an account share one read. A read younger than
  `[http] min_interval` (default 10s, `0s` = read on every request) is served
  again, marked `"cached": true`. Every entry carries `fetched_at`.
- An expired Claude access token is renewed during the read (see above).
  A failed read reports `error` (and `token_expired` for an access token
  that could not be renewed; aisk's next ping renews it), plus the daemon's
  `last_known` report. `/usage` returns 502 only when every read failed.
- Live reads update what `/status` and `/metrics` show, never the keepalive
  decisions.
- The usage endpoints are undocumented; a dashboard polling every few
  seconds sends that many authenticated requests per account. When listening
  on loopback without auth, non-loopback `Host` headers are rejected to
  prevent DNS rebinding. For non-loopback binds, configure `[http] auth_token`
  or `auth_token_file` (required as `Authorization: Bearer <token>` on all
  endpoints except `/livez`).

For `brew services` or a unit you do not want to edit, set `[http] enabled =
true` (and `live_usage`) in the config instead of passing flags. The old
`[metrics] listen` still enables the server at that address but is
deprecated.

## Metrics

Served on `/metrics` (with `--http`) and/or written to `[metrics] textfile`
(for the node_exporter textfile collector). Every per-account series has `provider` and
`account` labels.

| Metric | Meaning |
|---|---|
| `aisk_heartbeat_timestamp_seconds` | daemon loop liveness |
| `aisk_account_info{model,adopted,plan}` | registered account |
| `aisk_paused` | 1 while paused |
| `aisk_probe_success`, `aisk_last_probe_success_timestamp_seconds` | usage check health |
| `aisk_ping_success`, `aisk_last_ping_timestamp_seconds`, `aisk_last_successful_ping_timestamp_seconds` | ping health |
| `aisk_window_resets_timestamp_seconds`, `aisk_window_used_percent` | current session window |
| `aisk_window_confirmed` | 1 when the window is confirmed as anchored |
| `aisk_pings_in_budget`, `aisk_ping_budget_exhausted` | guardrail state |
| `aisk_next_check_timestamp_seconds`, `aisk_next_ping_timestamp_seconds` | next scheduled check and next planned ping (accounting for `active_hours`) |
| `aisk_probes_total{outcome}`, `aisk_pings_total{outcome}`, `aisk_token_refreshes_total{outcome}` | process-lifetime operation counters (`ok`, `error`, `token_expired`) |
| `aisk_ping_cost_usd_total` | cumulative API-equivalent ping cost reported by provider CLIs |
| `aisk_last_probe_duration_seconds`, `aisk_last_ping_duration_seconds` | duration of the last probe and ping |
| `aisk_login_expires_timestamp_seconds` | when a fresh login is needed (providers that publish it) |
| `aisk_token_expires_timestamp_seconds` | short-lived access token expiry (renewed automatically) |
| `aisk_subscription_active_until_timestamp_seconds` | subscription paid-through date carried by the login |
| `aisk_usage_used_percent{window}`, `aisk_usage_resets_timestamp_seconds{window}`, `aisk_usage_limited{window}` | every provider window (session, weekly, ...) as last read |
| `aisk_usage_checked_timestamp_seconds` | when those windows were read |
| `aisk_build_info{version}` | build |

Suggested alerts: heartbeat older than 30 min; `aisk_probe_success == 0` for
30 min; `aisk_ping_success == 0` for 15 min; window end more than 30 min in
the past; `aisk_ping_budget_exhausted == 1`; login expiring within three days
(`aisk_login_expires_timestamp_seconds - time() < 3 * 86400`). Exclude paused accounts with
`unless on(provider, account) aisk_paused == 1`.

## Caveats

- The usage endpoints are undocumented and may change; `aisk doctor` and the
  `aisk_probe_success` metric are how you find out.
- Pings go through each provider's official CLI on purpose. aisk does not call
  model APIs with subscription tokens itself.
- Check your provider's terms for automated use and for multiple accounts.

## Development

```bash
make lint test build
make dist            # release tarballs + SHA256SUMS
```

Providers implement `internal/provider.Provider` (probe, ping, login, doctor,
window parameters) and register themselves from `init()`.
