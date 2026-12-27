# Usage Alerts

`aisk` can post a Mattermost incoming webhook message when an opted-in account's usage window crosses a threshold or reaches its limit.

## Configuration

Add an `[alerts]` section to `~/.config/aisk/config.toml`. Accounts are opted in by listing them under `accounts`; unlisted accounts are never polled for alerts.

```toml
[alerts]
webhook_url_file = "~/.config/aisk/alerts.webhook"
interval = "1m"

[[alerts.accounts."claude:work"]]
windows = ["five_hour", "seven_day"]
thresholds = [80, 95]
mention = ["alice", "bob"]

[[alerts.accounts."claude:work"]]   # optional further rules
windows = ["five_hour"]
thresholds = [50]
mention = ["bob"]
```

An account can have several rules. Here `five_hour` tags only bob at 50%, and both at 80%, 95% and the limit.

Store the webhook URL in a `0600` file and test it with the same JSON body `aisk` sends:

```bash
umask 077
printf '%s\n' 'https://chat.example.com/hooks/xxxxxxxx' > ~/.config/aisk/alerts.webhook
chmod 600 ~/.config/aisk/alerts.webhook
curl -sS -H 'Content-Type: application/json' \
  -d '{"text": "aisk alert test"}' "$(cat ~/.config/aisk/alerts.webhook)"
```

Alerts run in `aisk run` whether or not HTTP is enabled. Restart the daemon after changing `config.toml` or the webhook file.

## Options

| Option | Default | Meaning | Limits |
|---|---|---|---|
| `webhook_url_file` | none | File holding the webhook URL | Required when any account is listed; `http(s)` URL; `~` expanded |
| `interval` | `1m` | How often each opted-in account is checked | At least `30s`; Claude is read at most every 5 minutes because its endpoint rate-limits |
| `accounts.<id>[].windows` | none | Provider window names to alert on | At least one; a missing window fails the check |
| `accounts.<id>[].thresholds` | `[80, 95]` | Used percentages that trigger alerts | Integers `1`-`99`; reaching the limit always alerts |
| `accounts.<id>[].mention` | none | Mattermost usernames tagged in the message | Lowercase `[a-z0-9._-]+`, no `@` |

`accounts` keys are full account IDs (`provider:name`). `[http] probe_timeout` bounds every live read, including alert reads.

## Window Names

Use the names the provider reports; `aisk status` lists the names an account reports.

| Provider | Window names |
|---|---|
| `claude` | `five_hour`, `seven_day`, `seven_day_opus`, `seven_day_sonnet` |
| `codex` | `five_hour`, `weekly` |
| `opencode-go` | `rolling`, `weekly`, `monthly` |
| `antigravity` | `gemini-5h`, `gemini-weekly`, `3p-5h`, `3p-weekly` |

## Message

The payload is `{"text": "..."}` in Markdown; mentions render as `@username` and window names replace underscores with spaces:

```text
⚠️ **claude:work**: five hour usage at 80%, resets in 3h (Mon 15:00 UTC) cc: @alice
🚨 **claude:work**: seven day limit reached, resets in 2d (Mon 15:00 UTC) cc: @alice
```

## Behavior

- Each threshold alerts once per window. When one check crosses several, a single alert is sent.
- An alert tags the people of every rule that reached a new threshold or the limit.
- Reaching a window's limit always alerts, even without a matching threshold.
- When the window resets, the thresholds re-arm.
- Sent marks live in each account's state directory as `alerts.json` (separate from `state.json`) and survive restarts.
- Undelivered alerts are not marked sent and are retried on later checks with fresh numbers while the window runs.
- Failing checks (usage read, missing window, webhook error) double the wait from `interval` up to `10m` (or `interval` if larger); checks resume at `interval` once they succeed.
- `aisk pause` stops keepalive pings but not alerts.
- Config changes, including adding or removing an account, need a daemon restart.
- A renamed account must be renamed in `config.toml` too; until then its check fails visibly (warning log, metric `0`).

## Monitoring

`aisk_alert_check_success{provider,account}` is `1` when the last alert check read usage, found every configured window, and delivered every due alert, otherwise `0`. It is exported only for opted-in accounts; see [Metrics](metrics.md) for a suggested rule.
