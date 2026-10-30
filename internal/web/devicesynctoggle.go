// The Settings → Device sync Enable seam (issue #180). Until now turning device
// sync on meant editing device_sync.enabled in the config file and relaunching
// the app, which is what the pairing section's banners told the user to do. The
// control here follows the model the Providers one-click Enable (#191), the
// launch-at-login toggle (#430) and the auto-refresh card (#144) already set:
// one POST persists the setting through a surgical config merge and starts or
// stops the supervised sync engine in the same request. No restart, and no
// second place where the setting can disagree with the running app.
//
// The seam is wired ONLY by a shell that can actually start an engine (the
// desktop build compiled with the `devicesync` tag). Where it is absent (browser
// mode, or a release binary without the feature) the control renders
// nothing and POST /settings/devicesync is never registered, so the page can
// never offer a dead button (the SetAutostart / SetAutoRefresher contract).
//
// The POST carries the identical privileged gate as every mutating settings
// POST (same-origin plus the per-session token plus a body cap through
// checkSetupPOST) because starting a P2P sync engine is exactly the kind of
// privileged state change a cross-origin page must not be able to trigger
// (SPEC-0013 §Security posture, reused verbatim per issue #157).
//
// Governing: ADR-0021 ("bundle + supervise"), SPEC-0014 REQ "Supervised Daemon
// Lifecycle" (the engine's lifecycle follows the setting), ADR-0035 (proposed).
package web

import (
	"errors"
	"net/http"
)

// ErrSyncNotRunning is what a pairing source reports when no sync engine is
// running behind it (issue #180). Before the Settings control existed, "no
// engine" meant "no source wired at all" and the handlers only had to test the
// seam for nil; now the same source answers across an engine start and stop, so
// the condition has to travel as a value. Both pairing POSTs map it to their
// "unavailable" banner state.
var ErrSyncNotRunning = errors.New("device sync: the sync engine is not running")

// DeviceSyncToggler is the runtime control behind the Device sync card. Enabled
// reports the LIVE state (is the sync engine running now?) rather than the
// config mirror, so the card stays honest when the engine failed to start or
// was stopped by the shell. Enable and Disable each perform the whole save:
// persist device_sync.enabled, then start or drain the supervised engine.
// Their error is what the banner reports.
type DeviceSyncToggler interface {
	Enabled() bool
	Enable() error
	Disable() error
}

// SetDeviceSyncToggler wires the control and rebuilds the mux so
// POST /settings/devicesync exists only when a toggle can actually work (same
// contract as SetAutostart and SetAutoRefresher). Must be called before serving:
// handlers read the field without locking.
func (s *Server) SetDeviceSyncToggler(t DeviceSyncToggler) {
	s.deviceSyncToggler = t
	s.mux = s.routes()
}

// deviceSyncToggleResultStates is the fixed enum of ?devicesync= banner states.
// Anything else renders nothing.
var deviceSyncToggleResultStates = map[string]bool{"ok": true, "error": true}

// handleDeviceSyncToggle is POST /settings/devicesync: flip device sync to the
// submitted state through the seam, then redirect back to the settings page
// (PRG, like the autostart and auto-refresh toggles). No work happens before
// the gate passes, so a rejected request cannot start a sync engine.
func (s *Server) handleDeviceSyncToggle(w http.ResponseWriter, r *http.Request) {
	if s.deviceSyncToggler == nil {
		s.notFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, setupBodyLimit)
	if !s.checkSetupPOST(w, r) {
		return
	}
	state := "error"
	switch r.PostFormValue("enabled") {
	case "on":
		if err := s.deviceSyncToggler.Enable(); err != nil {
			s.log.Warn("devicesync: enable failed", "error", err)
		} else {
			state = "ok"
		}
	case "off":
		if err := s.deviceSyncToggler.Disable(); err != nil {
			s.log.Warn("devicesync: disable failed", "error", err)
		} else {
			state = "ok"
		}
	}
	http.Redirect(w, r, "/settings/mcp?devicesync="+state, http.StatusSeeOther)
}

// deviceSyncOn reports the state the Device sync section renders from: the
// engine's live answer where a toggle is wired (the desktop shell, where a
// mirror read at startup would go stale the moment the button is pressed), and
// otherwise the value read from the config file at startup, which in browser
// mode is the only lever there is.
func (s *Server) deviceSyncOn() bool {
	if s.deviceSyncToggler != nil {
		return s.deviceSyncToggler.Enabled()
	}
	return s.deviceSyncEnabled
}
