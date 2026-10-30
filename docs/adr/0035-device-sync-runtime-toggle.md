# ADR-0035: Device sync is switched at runtime, behind one always-wired seam

- **Status:** Proposed
- **Date:** 2026-10-30
- **Related:**
  - [ADR-0021](0021-syncthing-sync-engine.md) — the supervised Syncthing engine
    this switches on and off, and the `devicesync` build tag that keeps it out of
    release builds.
  - [SPEC-0014](../openspec/specs/device-sync-syncthing/spec.md) REQ "Supervised
    Daemon Lifecycle" — already requires a clean stop "on device-sync disable";
    this ADR decides how the switch happens and adds the enable scenario.
  - [ADR-0034](0034-background-auto-refresh-launchd.md) — the same
    persist-then-apply "one save, no restart" model, and the ADR that cites this
    issue for it.
  - issue #180 — the report: Settings still told users to edit `device_sync` in
    the config file and relaunch.

## Context and Problem Statement

`wireDeviceSync` read `device_sync.enabled` once, at launch. Everything downstream
followed from that single read: the pairing manager and status monitor were wired
only when an engine had started, and when it had not, the web server had no seam at
all, so the pairing banners' only advice was "enable device sync and restart". Two
problems, then: the switch lives in a file the desktop user is not supposed to have
to open, and the web layer's idea of device sync is a wiring decision made before
the user has said anything.

The web seams in this app are wired once, before serving, and read without locking
(`SetPairingSource`, `SetSyncMonitor`). A control that starts and stops an engine
cannot rewire them per click without racing the handlers, so the shape of the fix is
the real decision here, not the button.

There is also a case the issue left open: release builds compile the engine out
entirely. What does an Enable control mean there?

## Decision

1. **One seam, wired once, whose engine comes and goes.** The desktop shell wires a
   controller as the pairing source, the status/roles monitor, the Logs event feed
   and the toggle, at `Start`, whether or not an engine is running. The controller
   holds the stack behind a mutex. "No engine" therefore stops being an absent
   dependency and becomes a value: `ActivePairing` answers `ok=false`, and a pairing
   POST against a stopped engine answers `web.ErrSyncNotRunning`, which the handlers
   map to their existing `unavailable` banner state. Nothing is rewired while
   serving.

2. **The file is written first, the runtime follows.** Same order as the LLM,
   Backups and auto-refresh save-backs. If the engine cannot start, the setting the
   user asked for is on disk and this session carries on without sync, visibly Off,
   with the reason in Logs and a retry on the same page. The reverse order would
   leave a running engine whose setting says off until the next relaunch.

3. **A build that cannot run the engine shows no control.** When the feature is not
   compiled in, the whole Device sync section stays hidden, as it is today, rather
   than rendering a disabled control with a reason. The engine is absent because the
   feature is unfinished and deliberately unreleased (ADR-0021), so naming it on a
   release screen would advertise a sync that cannot start and invite users to look
   for a setting that does nothing. Where the section renders but no runtime control
   is wired (a tagged `msgbrowse serve`), the card keeps its config-file
   instructions, because there the file really is the lever.

## Consequences

- The desktop binary now always holds the device-sync seam objects; the `!devicesync`
  stub still links without them and returns no handle, so release builds are
  unchanged in code as well as in UI.
- `settingsData.DeviceSyncEnabled` becomes live state rather than a launch-time
  mirror, so a failed start can never render as "on".
- Toggling is privileged: the POST rides the same-origin plus per-session-token gate
  as every settings mutation, because starting a P2P listener is not something a
  cross-origin page should be able to do through a loopback UI.
- Disabling while peers are paired leaves the registry intact and stops sync; the
  engine has to be running to unpair a device, unchanged from a build where the
  seam was simply absent.
