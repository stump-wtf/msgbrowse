// The Settings → background auto-refresh seam (issue #144). The card on the
// Connect/Settings page replaces "edit providers.refresh_interval in your
// config file and restart": the form carries the cadence and the closed-app
// toggle, the POST persists the config through the SAME surgical merge the LLM
// and Backups tabs use, re-arms the live in-process scheduler via
// Server.SetAutoRefresh, and installs/removes the platform agent (macOS
// launchd today; other platforms simply have no agent and keep the in-process
// cadence). One save, no restart — #180's model.
//
// The POST carries the identical privileged gate as every mutating Setup/
// settings POST — same-origin + per-session token + body cap via
// checkSetupPOST — so a cross-origin page cannot reschedule background work
// (SPEC-0013 §Security posture).
//
// Governing: SPEC-0013 REQ "Refresh"; ADR-0034 (proposed).
package web

import (
	"net/http"
	"time"
)

// AutoRefresher is the shell/serve wiring behind the card. Interval reports
// the LIVE cadence (0 = off); AgentAvailable/AgentEnabled describe the
// closed-app agent (false/false where the platform has none); Apply performs
// the whole save — config write, live re-arm, agent install/removal — and its
// error is what the banner reports.
type AutoRefresher interface {
	Interval() time.Duration
	AgentAvailable() bool
	AgentEnabled() bool
	Apply(interval time.Duration, agent bool) error
}

// SetAutoRefresher wires the seam and rebuilds the mux so
// POST /settings/autorefresh exists only when a save can actually work (same
// contract as SetAutostart). Must be called before serving.
func (s *Server) SetAutoRefresher(a AutoRefresher) {
	s.autoRefresher = a
	s.mux = s.routes()
}

// autoRefreshResultStates is the fixed enum of ?autorefresh= banner states.
var autoRefreshResultStates = map[string]bool{"ok": true, "error": true}

// autoCadenceBounds are the accepted cadences: 0 turns auto-refresh off;
// anything else must be at least a minute and at most a month. Parsing the
// form value as a Go duration (the config's own format) keeps the UI, the
// config file, and the scheduler speaking one unit.
func parseAutoCadence(raw string) (time.Duration, bool) {
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, false
	}
	if d == 0 {
		return 0, true
	}
	if d < time.Minute || d > 30*24*time.Hour {
		return 0, false
	}
	return d, true
}

// handleAutoRefresh is POST /settings/autorefresh: validate the submitted
// cadence and closed-app toggle, hand both to the seam in one save, then
// redirect back to the settings page (PRG, like the autostart toggle).
func (s *Server) handleAutoRefresh(w http.ResponseWriter, r *http.Request) {
	if s.autoRefresher == nil {
		s.notFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, setupBodyLimit)
	if !s.checkSetupPOST(w, r) {
		return
	}
	interval, ok := parseAutoCadence(r.PostFormValue("interval"))
	agent := r.PostFormValue("agent") == "on"
	// A closed-app agent with auto-refresh off (or on a platform without
	// one) is a form built by something other than our page: refuse the
	// combination rather than half-applying it.
	if agent && (interval <= 0 || !s.autoRefresher.AgentAvailable()) {
		ok = false
	}
	if ok {
		if err := s.autoRefresher.Apply(interval, agent); err != nil {
			s.log.Warn("autorefresh: save failed", "error", err)
			ok = false
		}
	}
	state := "error"
	if ok {
		state = "ok"
	}
	http.Redirect(w, r, "/settings/mcp?autorefresh="+state, http.StatusSeeOther)
}

// autoRefreshPageData fills the card's display fields when the seam is wired.
// AgentEnabled is read through the seam so a plist removed by hand renders its
// real state, exactly like the autostart toggle.
func (s *Server) autoRefreshPageData() (available, agentAvailable, agentEnabled bool, cadence string) {
	if s.autoRefresher == nil {
		return false, false, false, ""
	}
	return true, s.autoRefresher.AgentAvailable(), s.autoRefresher.AgentEnabled(),
		s.autoRefresher.Interval().String()
}
