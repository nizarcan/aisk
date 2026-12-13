# Providers

`aisk` identifies every account as `provider:name` (for example `claude:work`). It never copies or writes provider credentials itself—each account either uses a **managed** login created inside `aisk`'s data directory, or **adopts** an existing login that the provider CLI already maintains.

## Overview

| Provider | ID | Usage source | Ping command | Default model |
|---|---|---|---|---|
| Claude (Pro / Max) | `claude` | OAuth usage API (`/api/oauth/usage`) | `claude -p` (no tools, MCP, settings, or session persistence) | `haiku` |
| OpenCode Go | `opencode-go` | Go usage API + read-only Console token | `opencode run` in an archived throwaway session, deleted right after | `cheapest` |
| Codex (ChatGPT) | `codex` | ChatGPT usage API (`/backend-api/wham/usage`) | `codex exec --ephemeral`, read-only sandbox, low reasoning | `luna` |
| Antigravity (Google AI Pro / Ultra) | `antigravity` | `agy usage --json` | `agy -p --sandbox`, throwaway conversation deleted right after | `hydrogen` |

## Login & Isolation

```bash
# Managed (isolated) logins
aisk login -p claude -n work
aisk login -p opencode-go -n alt
aisk login -p codex -n work -- --device-auth
aisk login -p antigravity -n work -- --no-browser

# Adopted (existing) logins
aisk login -p claude -n personal --adopt
aisk login -p opencode-go -n personal --adopt
aisk login -p codex -n personal --adopt
aisk login -p antigravity -n personal --adopt
```

Flags: `--model` overrides the ping model, `--cli` sets the binary path, `--config-dir` adopts a non-default directory, and anything after `--` is forwarded to the provider CLI's login command.

How managed accounts are isolated from your personal environment (ambient API keys such as `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, and `OPENCODE_API_KEY` are also stripped):

| Provider | Managed isolation |
|---|---|
| `claude` | `CLAUDE_CONFIG_DIR=<account>/home` |
| `opencode-go` | `XDG_{DATA,CONFIG,STATE,CACHE}_HOME` under `<account>/home` + `opencode --standalone` |
| `codex` | `CODEX_HOME=<account>/home` |
| `antigravity` | `HOME=<account>/home`, `XDG_CONFIG_HOME=<account>/home/.config`, `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1` |

### OpenCode Go usage token

OpenCode Go requires a **read-only OpenCode Console token** for its usage endpoint. `aisk login` prompts for it (hidden input) or reads it from `--usage-token-file`, storing it with mode `0600` in `<account>/secrets/usage-token`.

### macOS Keychain & `aisk rename`

On macOS, Claude Code stores managed logins in the Keychain under a service name derived from `CLAUDE_CONFIG_DIR`. `aisk rename` moves that Keychain item to the new account's hash (via `security -i` stdin so tokens never appear in process arguments), and `aisk remove --purge` deletes it. Adopted logins are never modified.

## Model Aliases

Full model IDs are always used verbatim. Bare aliases automatically track the cheapest current model without config edits (resolved results are cached in memory and invalidated on ping failure; `aisk doctor` always resolves live):

- **Claude (`haiku`)** — resolved directly by Claude Code.
- **Codex (`luna`, `sol`, ...)** — resolved from `codex debug models` to the newest listed, non-retiring `gpt-<version>-<family>` (e.g. `luna -> gpt-6-luna`).
- **Antigravity (`hydrogen`, `carbon`, `neon`)** — resolved from `agy models` to the newest `gemini-<version>-<family>-low` (lowest effort tier). Selecting a `claude-*` or `gpt-*` model tracks the third-party `3p-5h` quota bucket instead of `gemini-5h`.
- **OpenCode Go (`cheapest`)** — intersects `opencode models` with pricing from [models.dev](https://models.dev) (compact section cached locally for 24h, stale copy used offline), skips deprecated, `$0`, `-free`, and `-contributor` models, and ranks by estimated ping cost. If a model is refused by workspace policy, `aisk` falls through to the next cheapest (up to three).

## Login Lifetimes

| Provider | What expires | Reported by `aisk` |
|---|---|---|
| `claude` | Refresh token (~4 weeks after sign-in); 8h access token renews automatically | Exact `refreshTokenExpiresAt` + access-token expiry |
| `codex` | Opaque refresh token (no published lifetime); 10-day access token renews while in use | Access-token expiry + subscription paid-through date |
| `opencode-go` | Static API key & Console usage token (valid until revoked) | No expiry |
| `antigravity` | Google OAuth refresh token (no published lifetime); 1h access token renews automatically | Access-token expiry + plan tier (when stored on disk) |

`aisk doctor` fails the login check and `/healthz` reports `degraded` within 3 days of a known expiry. Re-run `aisk login` for a managed account, or the provider CLI's login command for an adopted one.
