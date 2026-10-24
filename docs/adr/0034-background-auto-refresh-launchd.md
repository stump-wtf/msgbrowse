# ADR-0034: Background auto-refresh — one refresh path, three clocks

- **Status:** Proposed
- **Date:** 2026-10-23
- **Related:**
  - [SPEC-0013](../openspec/specs/desktop-onboarding/spec.md) REQ "Refresh" —
    declares scheduled/background auto-refresh a v1 non-goal with "a launchd
    background agent is a follow-on"; this ADR is that follow-on.
  - issue #144 — the remaining scope (closed-app agent + Settings UI),
    rescoped by the 2026-07-25 comment after the in-process scheduler shipped;
    #129 (parent epic), #135 (manual Refresh v1), #146 (all-sources Refresh
    retired), #180 (the Settings-not-config-file model this mirrors).
  - [ADR-0020](0020-bundled-exporters-guided-setup.md) — the
    export→adopt→import pipeline all three clocks share.

## Context and Problem Statement

Auto-refresh today ticks only while `serve` or the desktop app runs
(`internal/web/autorefresh.go`), and enabling it or changing the cadence means
editing `providers.refresh_interval` in the config file and restarting. Two
pieces remain: refresh must also happen while the desktop app is closed, and
the controls must live in Settings (#180's model). The design questions the
thread left open are mechanical, not product-level: what the closed-agent
executes, where its schedule comes from, and how three schedulers avoid
becoming three implementations that can drift.

## Decision

1. **One refresh implementation; the agent is a scheduler, not a pipeline.**
   A new `onboardsvc.RefreshOnce` selects sources exactly as the in-process
   scheduler does — Enabled per the store's presence query, replica-importer
   sources skipped (SPEC-0014 roles, projected straight from the peer registry
   so a headless fire never boots Syncthing) — and drives them through the
   same `onboardsvc.Build` Runner. It is reached three ways: `msgbrowse
   refresh` (CLI, and the operator's manual-test path), `msgbrowse-desktop
   -refresh` (the .app's closed-app entry, so bundled-toolchain resolution
   applies there too), and the in-process ticker (`RefreshOnce` itself blocks
   until jobs finish — the launchd job must not exit while an exporter is
   writing; the in-process path keeps firing jobs and moving on).

2. **The registration is a declarative plist, like the login item (#430).**
   `internal/launchdagent` owns
   `~/Library/LaunchAgents/rocks.stump.msgbrowse.refresh.plist` — pure-Go
   rendering, headless-testable, and a best-effort `launchctl
   bootout`+`bootstrap` so a save takes effect without waiting for the next
   login (launchd re-reads the plist at login regardless, so a launchctl
   failure only delays, never loses, the change). Whole-hour divisors of a day
   render as `StartCalendarInterval` hour entries (sleep-missed fires coalesce
   into one run on wake); anything else renders `StartInterval` seconds.

3. **The agent execs the registering binary.** Settings-serve registers
   `<msgbrowse> refresh`; the .app registers
   `<self>/msgbrowse.app/Contents/MacOS/msgbrowse-desktop -refresh`. Cadence
   changes while installed rewrite the plist in the same save. A moved binary
   (brew upgrade) is detectable because `doctor` compares the installed
   schedule against the config and says to re-save.

4. **Cadence state lives in the config file; the loop reads it live.** The
   Settings card's single save (POST `/settings/autorefresh`, behind the
   standard privileged-POST gate) surgically merges
   `providers.refresh_interval` (the `config.SaveLLM` pattern), re-arms the
   running scheduler through `Server.SetAutoRefresh` (the loop parks on a wake
   channel when off instead of exiting, so off→on needs no restart), and
   installs/removes the agent. One POST, no restart, config stays the single
   source of truth at next launch. The toggle semantics: interval 0 is off
   everywhere (in-process and agent); the agent checkbox cannot be on with a
   zero interval, and turning auto-refresh off removes the registration —
   exactly like #180's one-click model.

5. **Concurrent clocks are tolerated, not coordinated.** The app's ticker and
   the agent may fire near each other around sleep/wake. They share nothing
   per-process, so a collision means two exporters on the same archive;
   delta-only incremental import (#135 semantics) makes the outcome correct,
   and the per-source in-process guard plus idempotent import keep it benign.
   Cross-process locking is deliberately not built for v1 of the agent.

## Consequences

- One code path (`RefreshOnce` → `Runner`) is now load-bearing for clicks,
  ticks, and launchd fires; the pipeline can never drift between modes, and
  the manual test an operator runs IS the agent's command line.
- The .app's closed-app fire uses bundled tools (`bundledResolver`), matching
  the anti-`$PATH` guarantee ADR-0020 established for in-app Enable.
- `doctor` gains a background-refresh check (cadence, registration,
  staleness) so the closed-app story is observable without opening the app.
- Off-by-default posture is preserved for the agent (registration only exists
  once a user saves it on); the in-process cadence keeps its existing 6h
  default.
- If cross-process double-refresh ever proves costly (exporter contention),
  the seam to fix it is `RefreshOnce`'s source selection (e.g. a lockfile or
  last-run timestamp in the store), not the schedulers.
