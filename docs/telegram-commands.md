# Telegram command registration and the native command menu (issue #128)

Autopilot registers every supported public Telegram command with Telegram's
native command menu (`setMyCommands`) automatically when the bot starts — no
manual BotFather configuration is required. Operators discover and select
commands directly from the Telegram interface; selecting a command behaves
identically to typing it.

## The authoritative command registry

`internal/autopilot/commandregistry.go` is the single source of truth. The
SAME registry drives:

- **`/help` generation** — the reply is built from the registry, so help can
  never drift from implemented commands. The single-project help text stays
  byte-identical with earlier releases (a pinned test contract);
  multi-project mode appends a registry-generated line that now also lists
  the scheduling commands (`/priority`, `/scheduler`, `/queue`,
  `/nextproject`).
- **Native menu registration** (`setMyCommands`) — feature-gated and
  constraint-validated.
- **Consistency guard tests** — the tests parse the ACTUAL dispatch switches
  (`HandleTelegram`, `routeRegistryCommand`) with `go/parser` and fail if a
  dispatched command is missing from the registry or the registry advertises
  a command nobody implements.

Every registry entry carries: name, short description (Telegram menu text,
≤256 chars), full usage syntax, argument requirements, category, whether it
requires arguments, its feature-flag predicate, its scope (runner vs.
registry-wide/Supervisor-owned) and whether it is publicly discoverable.

### Adding a new command

1. Add one entry to `runnerCommandSpecs()` (or `registryCommandSpecs()` for
   registry-wide commands) in `commandregistry.go`.
2. Implement the handler in the dispatch switch.
3. Nothing else: `/help`, the native menu and the guard tests pick the
   command up automatically. If the command is gated behind a feature, set
   its `Enabled` predicate — disabled features are never advertised.

## Synchronization semantics

- **Automatic, at startup**: the poll loop that owns the bot registers the
  menu on its first lease-holding pass. In multi-project deployments the
  Supervisor is the bot owner and is the ONLY controller that registers
  (registry-wide commands included); standalone runners register exactly the
  commands they can execute. Multiple controllers can never overwrite each
  other's menu.
- **Idempotent**: `getMyCommands` detects configuration drift first;
  `setMyCommands` (a full replacement per scope) runs only when the menu
  differs. Repeated synchronization is a no-op; removed or obsolete
  commands disappear with the replacement.
- **Non-fatal**: synchronization failures are logged (token-redacted) and
  never stop autonomous development. Retries are bounded with exponential
  backoff; HTTP 429 additionally honors Telegram's `Retry-After` hint
  (capped). A persistent failure simply means the menu is not registered —
  textual commands keep working.
- **Authorization is untouched**: menu visibility never replaces the
  authorized-user/chat checks inside command handlers. Discovering a
  command still requires being allowed to run it.

## Scopes and localization

Registration uses Telegram's **default** command scope for the bot (the
configured chat is the authorized surface; per-chat scopes are unnecessary
with a single authorized chat). An optional BCP 47 language code can be set
with `telegram_commands_language` (empty = Telegram default).

## Commands requiring arguments

Telegram's native menu cannot register parameterized variants. Selecting a
parameterized command without arguments returns clear usage instructions
(usage syntax + argument contract from the registry) instead of mutating
state; the textual forms keep full support. Mutating commands retain their
existing authorization and confirmation requirements (e.g. `/pause all`,
`/remove <id> purge`).

## Configuration

```yaml
# Native command menu (issue #128). Registration is on by default; opt out
# to run textual-only:
telegram_commands_disabled: false
# Optional BCP 47 language code for the registered menu:
telegram_commands_language: ""
```

## Troubleshooting synchronization failures

- Look for `Telegram command menu sync: ...` in the log — messages are
  token-redacted and actionable (`telegram HTTP 429 ...`, transport errors).
- `HTTP 401/403`: invalid or revoked bot token — verify with
  `pi-autopilot discover-chat`.
- `HTTP 429`: rate limited; synchronization backs off automatically and
  retries a bounded number of times before giving up quietly (the menu is
  retried on later poll passes until the bound is reached).
- Feature-flagged commands (`/mainhealth`, `/use`, …) are intentionally
  absent until their feature is configured — this is not a failure.
- In multi-project deployments, menu registration happens in the Supervisor
  process only; a runner logging nothing about sync is expected.
## Interactive inline-keyboard flows (issue #129)

Telegram's native menu can only insert command NAMES — never arguments. For
the supported parameterized commands the bot therefore offers deterministic,
server-bound inline-keyboard selectors, so the whole management surface works
from a phone without memorizing syntax. No inference is involved: navigation
and confirmation are pure Go + Bot API calls.

### What is interactive

| Command | Flow |
|---|---|
| `/use` (bare) | phase → allowed model → **Confirm** (applies exactly `/use <phase> <number>`) |
| `/fix` (bare, blocked issue) | the bot asks for the recovery instruction as your NEXT message; `/cancel` aborts |
| `/pause`, `/resume` (bare, cursorless, 2+ projects) | project selector → **Confirm** (pauses/resumes only that project) |
| `/priority` (bare) | project → preset value (`10/20/50/100/reset`) → **Confirm** |
| `/scheduler` (bare) | mode picker with the full scheduler report → **Confirm** |

Textual commands keep full support and remain byte-compatible: an explicit
argument (`/use implement 2`, `/pause alpha`, `/priority alpha 40`, …) always
goes through the ORIGINAL parser. Interactive execution synthesizes exactly
that textual command, so authorization, confirmation semantics, budgets,
safe checkpoints and execution leases are re-checked there — a menu never
bypasses anything. Where a command already had an exact textual meaning
(e.g. `/pause` with a `/select` cursor, bare `/select`, bare `/remove`), the
textual behavior is unchanged and no menu is offered.

### Security and reliability guarantees

- **Opaque, short callbacks**: `callback_data` is `k:` + 12 hex chars (well
  inside Telegram's 64-byte limit). Prompts, credentials and repository
  content are NEVER encoded in it — all state lives server-side.
- **Bound interactions**: every menu is bound to the authorized user, the
  configured chat, the operation and a 10-minute TTL. Authorization is
  re-checked on EVERY callback and again before the final action; cross-user,
  cross-chat and stale callbacks are refused.
- **No double execution**: confirmed mutations are consumed under a lock —
  duplicate taps, reordered callbacks and Telegram redelivery report
  "already applied" and never re-run.
- **Expired/removed targets**: an expired or post-restart button offers a
  fresh menu instead of executing; a project removed from the registry before
  the confirm tap fails through the normal route validation.
- **Ownership**: only the owning controller handles interactions — the
  Supervisor owns registry-wide menus, a standalone runner owns its own.
- **Disruptive actions always confirm**: skip-style/global controls and mode
  switches show the exact target and effect first; merely opening a menu is
  never approval. Read-only views never mutate state.

### Cancellation

Every menu carries a ✕ Cancel button (textual `/cancel` aborts the `/fix`
prompt). Cancelling makes no change; the free-text `/fix` prompt is
single-use — an unrelated message after it is never consumed.

### Troubleshooting

- "This menu expired. Send the command again…" — the 10-minute TTL elapsed or
  the process restarted; re-invoke the command.
- "This selection was already applied." — the button was tapped twice or
  Telegram redelivered the callback; nothing was re-executed.
- "Access denied. This menu belongs to another operator/chat." — the button
  was bound to a different authorized identity.
- `telegram_commands_disabled: true` disables menus entirely and restores
  pure textual behavior (including the bare `/use` usage line).
