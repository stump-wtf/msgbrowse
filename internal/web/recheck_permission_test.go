package web

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/joestump/msgbrowse/internal/onboard"
	"github.com/joestump/msgbrowse/internal/setup"
	"github.com/joestump/msgbrowse/internal/source"
)

// Issue #183: a source that is already imported but whose LAST RECORDED JOB
// FAILURE was permission-shaped is sitting on guidance whose last step says
// "click Recheck". Recheck must therefore re-run the live OS-consent probe and
// keep the Needs-permission card while that probe still fails — probe-result
// precedence over store-presence in exactly this state, and nowhere else.

// permissionFailedSignalProgress scripts the terminal job state of a Signal
// export that died on a missing OS consent grant (issue #174): PhaseFailed with
// an error wrapping onboard.ErrPermissionDenied.
func permissionFailedSignalProgress() onboard.Progress {
	return onboard.Progress{
		Phase:   onboard.PhaseFailed,
		Message: "Signal export was blocked by macOS — grant access, then try again",
		Err:     fmt.Errorf("Signal export was blocked by macOS: %w (exit status 1)", onboard.ErrPermissionDenied),
	}
}

// keychainDetector is detectorFor with the Signal keychain check injected, so a
// test can script the live Signal permission probe as either still missing
// (false, the off-macOS default) or now granted (true).
func keychainDetector(home string, keychainGranted bool) setup.Detector {
	d := detectorFor(home, true)
	d.KeychainAccessible = func(string) bool { return keychainGranted }
	return d
}

// recheckSignal renders the card POST /setup/recheck swaps in for Signal.
func recheckSignal(t *testing.T, srv *Server) string {
	t.Helper()
	tok := mintToken(t, srv)
	rec := enablePOST(t, srv, "/setup/recheck", selfOrigin, tok, source.Signal)
	if rec.Code != http.StatusOK {
		t.Fatalf("recheck status = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

// TestRecheckPermissionFlaggedStaysNeedsPermission: imported store + a
// permission-shaped last failure + a live probe that still reports the grant
// missing → Recheck must NOT report the source Enabled. Before #183 store
// presence won and the swap read "Signal: Enabled", so the guidance card's
// "click Recheck" step was a placebo and the user only learned the grant was
// still missing at the next failing Refresh.
func TestRecheckPermissionFlaggedStaysNeedsPermission(t *testing.T) {
	srv, _, _ := newTestServer(t) // fixture store has Signal conversations
	srv.SetDetector(keychainDetector(signalPlusIMessageHome(t), false))
	srv.SetEnabler(&fakeEnabler{progress: permissionFailedSignalProgress()})

	body := recheckSignal(t, srv)

	if !contains(body, `id="setup-card-signal"`) {
		t.Error("recheck response missing the Signal card swap")
	}
	if !contains(body, "setup-card-needs-permission") {
		t.Error("permission-flagged recheck did not keep the Needs-permission card")
	}
	if contains(body, `aria-label="Signal: Enabled"`) {
		t.Error("permission-flagged recheck reported Enabled without re-probing the grant — the #183 placebo")
	}
	// The guidance affordances the card is useless without: the modal with its
	// Recheck button, so the user can retry after granting.
	if !contains(body, `hx-post="/setup/recheck"`) {
		t.Error("permission-flagged recheck card is missing the Recheck affordance")
	}
}

// TestRecheckPermissionFlaggedClearsOnProbePass: the same flagged source, but the
// live probe now passes (the grant was re-added) → the card flips to Enabled, so
// a stale permission flag can never strand a working source on guidance.
func TestRecheckPermissionFlaggedClearsOnProbePass(t *testing.T) {
	srv, _, _ := newTestServer(t)
	srv.SetDetector(keychainDetector(signalPlusIMessageHome(t), true))
	srv.SetEnabler(&fakeEnabler{progress: permissionFailedSignalProgress()})

	body := recheckSignal(t, srv)

	if !contains(body, `aria-label="Signal: Enabled"`) {
		t.Error("recheck after the grant was restored should read Enabled")
	}
	if contains(body, "setup-card-needs-permission") {
		t.Error("a passing probe must clear the permission-flagged card (issue #183)")
	}
}

// TestRecheckWithoutPermissionFlagUnchanged is the issue #149 half of the matrix:
// an imported source with no permission-shaped failure in its job record keeps
// reading Enabled from store presence, with the live probe never consulted.
func TestRecheckWithoutPermissionFlagUnchanged(t *testing.T) {
	srv, _, _ := newTestServer(t)
	srv.SetDetector(keychainDetector(signalPlusIMessageHome(t), false))
	srv.SetEnabler(&fakeEnabler{progress: onboard.Progress{
		Phase:   onboard.PhaseDone,
		Message: "Enabled Signal",
	}})

	body := recheckSignal(t, srv)

	if !contains(body, `aria-label="Signal: Enabled"`) {
		t.Error("store presence must still win when no job failure is permission-shaped (#149)")
	}
	if contains(body, "setup-card-needs-permission") {
		t.Error("an unflagged imported source must not enter the guidance state")
	}
}

// TestSetupPageStaysNeedsPermissionWhileFlagged: the flag is read on every render,
// not only on the Recheck swap, so reloading the page cannot hand the user back
// an Enabled card for a source whose grant is still missing.
func TestSetupPageStaysNeedsPermissionWhileFlagged(t *testing.T) {
	srv, _, _ := newTestServer(t)
	srv.SetDetector(keychainDetector(signalPlusIMessageHome(t), false))
	srv.SetEnabler(&fakeEnabler{progress: permissionFailedSignalProgress()})

	rec := get(t, srv, "/providers")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()

	if !contains(body, `aria-label="Signal: Needs permission"`) {
		t.Error("permission-flagged Signal card should stay on guidance across a reload")
	}
	if contains(body, `aria-label="Signal: Enabled"`) {
		t.Error("permission-flagged Signal card reads Enabled on the page render")
	}
}
