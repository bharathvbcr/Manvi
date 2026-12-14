# ADR 0001: Direct Relay Credit Authorizer and Shared SQLite Spend Ledger

- **Status**: Accepted
- **Date**: 2026-12-13
- **Affects**: `specs/002-policy-enforcement-and-hardening/spec.md` (Section 2, Ownership Matrix)

## Context

`specs/002-policy-enforcement-and-hardening/spec.md` (line 22) established a strict zero-billing boundary stating that `Manvi` neither verifies subscriptions nor holds relay keys, delegating all relay authentication to the desktop host (`Waylode` / `GitPulse-labs`).

In practice, `manvi serve` runs both as a desktop-hosted sidecar and as a standalone headless Unix-socket server (`manvi serve --listen ...`). Without a production `RelayCreditAuthorizer` wired into `manvi serve`, headless instances and concurrent multi-process sessions could bypass `gitpulse-relay` credit ceilings, race past signed capability budget envelopes via unlocked read-check-write sequences, fail open when loading the default config-directory HMAC key, and lose `BudgetPool` and `HostBudgetAuthority` spend totals across restarts.

## Decision

1. **Scoped relaxation of the zero-billing boundary**: Allow `manvi serve` to accept an optional, operator- or host-supplied scoped relay bearer token (`WAYLODE_RELAY_TOKEN` / `MANVI_RELAY_TOKEN`) and HTTPS relay endpoint (`WAYLODE_RELAY_URL` / `MANVI_RELAY_URL`) solely for fail-closed credit reservation checks (`POST /v1/credits/reserve`) via `HTTPRelayCreditAuthorizer`.
2. **Strict secret containment**:
   - Relay bearer tokens are stored in `credentials.Secret` (memguard-locked memory), scrubbed from all logs and error replies via `armScrubber`, and withheld from every spawned child agent process via `childenv.Withheld()`.
   - Non-HTTPS relay URLs are rejected unconditionally except loopback test hosts (`127.0.0.1`, `localhost`, `[::1]`).
   - Local-only / free `Manvi` operation remains 100% functional without any relay configuration or sign-in when metered enforcement is not configured.
3. **Shared WAL-mode SQLite spend ledger**: Both `Manvi` (Go) and `GitPulse-labs` (Rust) share `<waylode_config_dir>/spend-ledger.sqlite` (`PRAGMA journal_mode = WAL`, `PRAGMA busy_timeout = 5000`, `PRAGMA user_version = 1`) with `BEGIN IMMEDIATE` transactions for `host_budget_totals`, `host_reservations`, `budget_pools`, `labs_grant_state`, and `envelope_consumptions`.

## Consequences

- Both desktop-hosted and headless `manvi serve` instances enforce `gitpulse-relay` credit ceilings fail-closed.
- Concurrent processes serialize envelope and pool spend atomically in SQLite without exceeding caps.
- Restarts of `manvi serve` or `GitPulse-labs` preserve committed daily/session spend, $20 Labs grant balances, and `BudgetPool` exhaustion state.
- `Manvi` remains zero-sign-in and free for local use; relay credentials are strictly opt-in and isolated from child agents.
