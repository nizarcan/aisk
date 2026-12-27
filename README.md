# aisk

**AI subscription keepalive daemon** that starts each provider's next 5-hour session window when the previous one expires by sending a one-word prompt through its official CLI.

| Provider | ID | Default model | Usage source |
|---|---|---|---|
| Claude (Pro / Max) | `claude` | `haiku` | OAuth usage API |
| Codex (ChatGPT) | `codex` | `luna` (alias) | ChatGPT usage API |
| OpenCode Go | `opencode-go` | `cheapest` (alias) | Go usage API + read-only Console token |
| Antigravity (Google AI Pro / Ultra) | `antigravity` | `hydrogen` (alias) | `agy usage --json` |

## Quickstart

```bash
# 1. Install (macOS & Linux)
brew install nizarcan/tap/aisk

# 2. Add an account (--adopt reuses your existing CLI login; omit for an isolated login)
aisk login -p claude -n personal --adopt
aisk login -p codex -n work

# 3. Verify CLI, login, and usage endpoint (no ping sent)
aisk doctor

# 4. Run the daemon
brew services start aisk
```

Prebuilt tarballs (`linux`/`darwin`, `amd64`/`arm64`) are on the [releases page](https://github.com/nizarcan/aisk/releases), or build from source with `make install` (into `~/.local/bin`). A hardened systemd user unit is included in [`packaging/systemd/aisk.service`](packaging/systemd/aisk.service).

## Commands

| Command | Purpose |
|---|---|
| `aisk accounts [--json]` | List registered accounts |
| `aisk status [--json] [--no-probe]` | Live usage, state, and next check/ping |
| `aisk ping claude:work [--dry-run]` | Check and ping if due (`--force` overrides active window/hours) |
| `aisk pause claude:work` | Pause automatic pings (`aisk resume` to undo) |
| `aisk rename claude:work job` | Rename within provider (keeps login, Keychain item, and state) |
| `aisk remove claude:work [--purge]` | Unregister (`--purge` deletes managed login and state) |
| `aisk doctor [--json]` | Check CLI, login expiry, resolved model, and usage API |
| `aisk run [--http [-p 9878] [--live-usage]]` | Start the keepalive daemon with optional HTTP server |
| `aisk completion <shell>` | Generate shell completions for `bash`, `zsh`, or `fish` |

CLI changes (`login`, `pause`, `resume`, `rename`, `remove`, `ping`) wake a running daemon immediately over its control socket; no restart needed. Run `aisk <command> --help` for full flags.

## Configuration

Optional, at `~/.config/aisk/config.toml` (see [`packaging/config.example.toml`](packaging/config.example.toml)). Set `AISK_HOME` to keep config, data, and state under one directory.

| Setting | Behavior |
|---|---|
| `[engine.active_hours]` | Restrict automatic pings to working hours and days (daytime or overnight, timezone-aware); also per-account in `account.json` |
| `[engine]` `jitter`, `max_pings_per_window` | Boundary jitter (`15s` default), unconfirmed ping budget cap (`3` per window), and exponential failure backoff |
| `[http]`, `[metrics]` | `/livez`, `/healthz`, `/status`, `/metrics` (or `node_exporter` textfile), optional `/usage`, loopback DNS-rebinding protection, and optional Bearer auth |
| `[alerts]` | Opt-in per-account usage threshold and limit alerts posted to a Mattermost incoming webhook (`webhook_url_file`, `interval`) |

## Documentation

- [**Providers**](docs/providers.md): managed vs. adopted logins, isolation, model aliases, macOS Keychain handling, and login lifetimes
- [**How It Works**](docs/how-it-works.md): window state machine, confirmation checks, guardrails, active hours, and on-disk layout
- [**HTTP API**](docs/http-api.md): endpoints, live usage caching, security, and example requests
- [**Metrics**](docs/metrics.md): Prometheus gauges, counters, textfile output, and suggested alert rules
- [**Alerts**](docs/alerts.md): usage threshold and limit alerts posted to a Mattermost webhook

## Notes

- Usage endpoints are undocumented and may change; `aisk doctor` and `aisk_probe_success` surface breakage immediately.
- Pings always go through each provider's official CLI; `aisk` never calls model APIs directly with subscription tokens.
- Review your provider's terms for automated usage and multiple accounts.

## Development

```bash
make lint test build
make dist            # release tarballs + SHA256SUMS
```
