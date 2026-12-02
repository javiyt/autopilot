# Multi-Instance Deployment (Issue #24)

Operators may run Autopilot on more than one host (e.g. a Raspberry Pi and a
macOS Studio). This document defines the two supported deployment modes, the
safe default, and the optional distributed coordination that prevents two
instances from double-polling Telegram or double-processing the same
repository/issue.

## The core rule

**Local file locks do NOT coordinate independent machines.** The
`supervisor.lock` flock in a state dir is advisory and local to one
filesystem (or one `tmpfs`): a second host with its own state dir never sees
it. If two hosts run standalone instances against the same bot token, both
start their own Telegram poller (`getUpdates`) and consume each other's
updates; if they also manage the same repository, they duplicate commits, PRs
and stage work. There is no way to detect this from a single host — it is a
deployment invariant, not a runtime error.

**Standalone safe default:** exactly ONE central Autopilot gateway per bot
token, OR distinct bot tokens per independent instance. Within one host, one
process, per-project runners already never double-poll (one shared poller,
one offset).

## Deployment modes

### 1. Standalone (default — no `coordination:` section)

One host, one bot token, one process. Behavior is byte-identical to pre-#24:
per-state-dir `supervisor.lock`, one runner per project, one shared poller.
Fail-closed at startup: if a *second* process on the same host tries to take
the state lock, it is refused with

```
unsafe concurrent control: another instance holds the state lock for <dir>
and no coordination backend is configured — standalone mode permits exactly
one instance per bot token (enable coordination.mode: distributed with a
shared store to coordinate multiple hosts)
```

Standalone never silently upgrades to coordination; coordination is explicit
opt-in.

### 2. Distributed coordination (explicit opt-in)

```yaml
coordination:
  mode: distributed                # the only new mode value
  store:
    type: fs                       # the only supported backend
    path: /mnt/shared/autopilot-coordination   # MUST be a shared mount
  lease_ttl_seconds: 30            # default 30
  renew_interval_seconds: 10       # default 10 (must be <= ttl/3)
  identity_file: ./autopilot-state/instance.json   # HOST-LOCAL, metadata only
```

- `store.path` must be a **shared POSIX filesystem both hosts can see and
  flock on** (NFS, a mounted share, a local disk on a single host running
  multiple processes). It is validated at config load: resolvable, and never
  nested inside a per-project state dir (a `/remove <id> purge` must not
  delete other instances' live leases). `lease_ttl_seconds` must be at least
  `3 * renew_interval_seconds` so a stalled renewer cannot lose its lease
  before it notices.
- `identity_file` is **host-local** and holds durable instance metadata
  (`instance.json`, mode 0600): a stable `<host>-<8hex>` identity, the host
  name, the launch pid and the issue time. It is identity metadata only —
  never a token or key — and is reloaded (not re-issued) across restarts.

**Startup is fail-closed:** a distributed runner that cannot create/flock its
store root fails startup with an actionable error naming the store. It never
degrades to standalone — for two hosts sharing one token that would mean
double-polling.

## What is coordinated (and how)

Leases are durable JSON records in the shared store, one per key, every
mutation under a per-key advisory `flock` (the cross-host mutual exclusion);
records are published atomically (temp file + rename + fsync).

| Resource | Lease key | Effect |
|---|---|---|
| Telegram poll (per bot token) | `telegram/<sha256(token)[:16]>` | exactly one instance calls `getUpdates` for the token; the token is never stored (hash prefix only) |
| Issue run | `issue/<owner>/<repo>/<number>` | one instance processes a given issue; two instances may work *different* issues of the same repo concurrently |
| Repo-level ops | `repo/<owner>/<repo>` | repo-level (non-issue) operations |

**Fencing (AC-3).** Every lease retake after expiry bumps a monotonic
**generation**. Before every GitHub-mutating operation — commit push, PR
create/edit, `gh pr merge`, workflow dispatch, ruleset rewrite, project item
edit, CI rerun — the runner re-verifies its lease fence *immediately before*
the mutation and aborts before touching GitHub when the fence no longer
holds (lost, foreign-held, or store unreachable — fail closed). Handoff
receipts record the held fence generation (`fence_gen`, omitted in standalone
receipts) so a post-incident audit shows which generation published/merged
what; a stale owner's receipt carries a superseded generation.

**Renewal.** The work-loop gate renews on every iteration, and a lease
monitor renews the held issue lease on the renew interval while a stage is in
flight. A confirmed loss cancels the in-flight stage context **before** the
blocked state lands, then blocks the runner with reason
`fenced: lease lost ...` — the stale owner stops mutating immediately and
performs no repository or GitHub work until the operator acts (`/retry`
re-attempts acquisition and clears the fence only on success).

**Crash & split-brain (AC-5).** A crashed holder leaves its record behind;
after the TTL the survivor retakes at a higher generation, and the dead
owner's later renew fails on the owner/gen mismatch, so its pending publish
aborts. If one host's renewer is paused while the other's retakes, the paused
host is fenced before any merge — exactly one merge is possible. The residual
window is bounded: a mutation that passed the pre-mutation refresh
microseconds before losing the lease cannot be revoked mid-network by a
POSIX store; it surfaces as a GitHub-side merge conflict or duplicate PR,
never a double-merge of the same commit. On any store I/O error during
renewal (partition, mount loss) the runner fails closed to the fenced
blocked phase — never autonomously.

**Telegram redelivery.** Duplicate `update_id`s are dropped by the offset
check; the poll lease guarantees a single poller per token, so a redelivery
arriving after a poll-lease handover is deduped by the new holder's offset
(the offset remains single-writer: only the poll-lease holder persists it).

## Operator visibility

- `/projects` (multi-project) and `/status` gain, in distributed mode only,
  the instance identity and the lease state
  (`held (gen N)` / `none` / `held-by <owner>` / `expired (stale)`).
  Standalone output is byte-identical.
- `pi-autopilot doctor` gains a coordination section: mode, store
  reachability (probe-only — it never creates the store, so a missing shared
  mount fails loudly instead of being materialized on local disk), lease
  timing, and the issued identity. Output never contains tokens or keys.

## Security

- No service token ever reaches the shared store or any log: the Telegram
  lease key is a SHA-256 hash prefix, lease owners are instance identities,
  and `instance.json` (0600) is metadata only. The `service-secrets.env`
  0600 convention is unchanged.
- Threat model: the operator's own hosts are semi-trusted peers; the risks
  are liveness failures (crash, partition, redelivery) and misconfiguration
  (two hosts, one token, one repo). Adversarial token theft is out of scope
  but covered transitively: coordination never stores tokens.

## Recovery runbook (fence-loss incident)

1. `/pause` the affected runner.
2. Clear the foreign/stale lease record in the shared store
   (`rm <store.path>/issue_<owner>_<repo>_<number>.json` — files use the
   sanitized key with `_` in place of `/`).
3. `/resume`; the runner re-acquires at verification and resumes work.

## Rollback

Removing the `coordination:` section (and optionally the store dir) returns
the deployment to exact pre-#24 behavior: standalone is byte-identical by
construction (all coordination code paths are gated on the section being
present and `omitempty` fields keep legacy receipts unchanged). No state
schema field changes were made, so no data rollback is required.
