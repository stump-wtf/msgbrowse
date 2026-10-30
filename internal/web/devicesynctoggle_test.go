package web

// Tests for the Settings → Device sync Enable seam (issue #180): the control
// renders only where a shell can start the engine, its POST rides the same
// privileged gate as every other settings mutation, refusing a request leaves
// the seam untouched, the route does not exist without a seam, and the two
// pairing banners now point at the control instead of at a relaunch.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// fakeSyncToggle records Enable/Disable calls; an injected error drives the
// error banner. started models whether an engine is running behind it.
type fakeSyncToggle struct {
	started    bool
	enableErr  error
	disableErr error
	enables    int
	disables   int
}

func (f *fakeSyncToggle) Enabled() bool { return f.started }

func (f *fakeSyncToggle) Enable() error {
	f.enables++
	if f.enableErr != nil {
		return f.enableErr
	}
	f.started = true
	return nil
}

func (f *fakeSyncToggle) Disable() error {
	f.disables++
	if f.disableErr != nil {
		return f.disableErr
	}
	f.started = false
	return nil
}

// newToggleServer builds a feature-enabled server with the toggle wired. The
// config file's value is deliberately the opposite of the fake's state in the
// tests that care, to prove the card reads the seam and not the launch-time
// mirror.
func newToggleServer(t *testing.T, cfgEnabled bool, toggle *fakeSyncToggle) *Server {
	t.Helper()
	st, cfg, _ := newTestStoreAndConfig(t)
	cfg.DeviceSync.Enabled = cfgEnabled
	srv, err := NewServer(st, cfg, testDiscardLogger())
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	srv.SetDeviceSyncFeature(true)
	if toggle != nil {
		srv.SetDeviceSyncToggler(toggle)
	}
	return srv
}

// togglePOST posts the Enable/Disable form with the given origin/token/state.
func togglePOST(t *testing.T, srv *Server, origin, token, enabled string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{}
	form.Set("enabled", enabled)
	if token != "" {
		form.Set(setupTokenField, token)
	}
	req := httptest.NewRequest(http.MethodPost, "/settings/devicesync", strings.NewReader(form.Encode()))
	req.Host = selfHost
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// TestDeviceSyncToggleAbsentWithoutSeam: with no runtime control wired (browser
// mode, or a release binary without the feature) the page keeps its config-file
// instructions and the route is not registered at all, so there is no button
// that could fail.
func TestDeviceSyncToggleAbsentWithoutSeam(t *testing.T) {
	srv := newToggleServer(t, false, nil)
	body := get(t, srv, "/settings/mcp").Body.String()
	if strings.Contains(body, "/settings/devicesync") {
		t.Fatal("Enable control rendered with no runtime seam")
	}
	if !strings.Contains(body, "Device sync is not enabled.") || !strings.Contains(body, "enabled: true") {
		t.Fatal("config-file instructions missing where the file is still the lever")
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/settings/devicesync", strings.NewReader("enabled=on"))
	req.Host = selfHost
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("POST /settings/devicesync unwired: got %d, want 404", w.Code)
	}
}

// TestDeviceSyncToggleOffShowsEnable: the disabled state offers the control and
// no longer tells the user to edit a file and restart.
func TestDeviceSyncToggleOffShowsEnable(t *testing.T) {
	srv := newToggleServer(t, false, &fakeSyncToggle{})
	body := get(t, srv, "/settings/mcp").Body.String()
	if !strings.Contains(body, "Enable device sync") {
		t.Fatal("Enable control missing")
	}
	if strings.Contains(body, "Enable device sync and restart") || strings.Contains(body, "then restart") {
		t.Fatal("page still asks for a config edit and a restart")
	}
	if !strings.Contains(body, "Nothing syncs to another device") {
		t.Fatal("off state does not say what Off means")
	}
}

// TestDeviceSyncToggleEnableRoundTrip: the POST persists through the seam, and
// the redirected page shows the engine as on with a Disable control.
func TestDeviceSyncToggleEnableRoundTrip(t *testing.T) {
	fake := &fakeSyncToggle{}
	srv := newToggleServer(t, false, fake)
	tok := mintToken(t, srv)

	rec := togglePOST(t, srv, "http://"+selfHost, tok, "on")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("enable POST = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/settings/mcp?devicesync=ok" {
		t.Fatalf("redirect = %q, want the ok state", loc)
	}
	if fake.enables != 1 || !fake.started {
		t.Fatalf("seam saw enables=%d started=%v, want one enable and running", fake.enables, fake.started)
	}

	body := get(t, srv, "/settings/mcp?devicesync=ok").Body.String()
	if !strings.Contains(body, "Device sync updated.") {
		t.Fatal("success banner missing")
	}
	if !strings.Contains(body, "Disable device sync") {
		t.Fatal("control did not flip to Disable")
	}
	if !strings.Contains(body, "No restart needed") {
		t.Fatal("banner does not say the change is live")
	}
}

// TestDeviceSyncToggleDisableRoundTrip: turning it off stops the engine behind
// the seam and the page returns to the Off state.
func TestDeviceSyncToggleDisableRoundTrip(t *testing.T) {
	fake := &fakeSyncToggle{started: true}
	srv := newToggleServer(t, true, fake)
	tok := mintToken(t, srv)

	rec := togglePOST(t, srv, "http://"+selfHost, tok, "off")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("disable POST = %d, want 303", rec.Code)
	}
	if fake.disables != 1 || fake.started {
		t.Fatalf("seam saw disables=%d started=%v, want one disable and stopped", fake.disables, fake.started)
	}
	body := get(t, srv, "/settings/mcp?devicesync=ok").Body.String()
	if !strings.Contains(body, "Enable device sync") {
		t.Fatal("page did not return to the Off state")
	}
}

// TestDeviceSyncToggleErrorBanner: a failed start reports an error state and the
// page keeps the Enable control, since nothing changed.
func TestDeviceSyncToggleErrorBanner(t *testing.T) {
	fake := &fakeSyncToggle{enableErr: errors.New("syncthing binary not found")}
	srv := newToggleServer(t, false, fake)
	tok := mintToken(t, srv)

	rec := togglePOST(t, srv, "http://"+selfHost, tok, "on")
	if loc := rec.Header().Get("Location"); loc != "/settings/mcp?devicesync=error" {
		t.Fatalf("redirect = %q, want the error state", loc)
	}
	body := get(t, srv, "/settings/mcp?devicesync=error").Body.String()
	if !strings.Contains(body, "Device sync did not change.") {
		t.Fatal("error banner missing")
	}
	if !strings.Contains(body, "Enable device sync") {
		t.Fatal("failed enable left the page without its retry")
	}
}

// TestDeviceSyncToggleCrossOriginRejected: a cross-origin POST is rejected 403
// BEFORE the seam is consulted, so a hostile page cannot start a P2P sync engine
// through the loopback UI (SPEC-0013 §Security posture).
func TestDeviceSyncToggleCrossOriginRejected(t *testing.T) {
	fake := &fakeSyncToggle{}
	srv := newToggleServer(t, false, fake)
	tok := mintToken(t, srv)

	rec := togglePOST(t, srv, "http://evil.example", tok, "on")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin toggle = %d, want 403", rec.Code)
	}
	if fake.enables != 0 || fake.started {
		t.Error("seam was consulted despite the 403")
	}
}

// TestDeviceSyncToggleRejectsMissingToken: no token, no start, same as the pair
// and autostart POSTs.
func TestDeviceSyncToggleRejectsMissingToken(t *testing.T) {
	fake := &fakeSyncToggle{}
	srv := newToggleServer(t, false, fake)
	rec := togglePOST(t, srv, "http://"+selfHost, "", "on")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tokenless toggle = %d, want 403", rec.Code)
	}
	if fake.enables != 0 {
		t.Error("seam was consulted despite the 403")
	}
}

// TestDeviceSyncToggleUnknownStateIsNotAFailure: an unknown form value changes
// nothing and reports the error state rather than guessing a direction.
func TestDeviceSyncToggleUnknownStateIsNotAFailure(t *testing.T) {
	fake := &fakeSyncToggle{}
	srv := newToggleServer(t, false, fake)
	tok := mintToken(t, srv)
	form := url.Values{"enabled": {"perhaps"}}
	form.Set(setupTokenField, tok)
	req := httptest.NewRequest(http.MethodPost, "/settings/devicesync", strings.NewReader(form.Encode()))
	req.Host = selfHost
	req.Header.Set("Origin", "http://"+selfHost)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if loc := rec.Header().Get("Location"); loc != "/settings/mcp?devicesync=error" {
		t.Fatalf("redirect = %q, want the error state", loc)
	}
	if fake.enables != 0 || fake.disables != 0 {
		t.Error("an unknown value reached the seam")
	}
}

// TestDeviceSyncToggleOnReflectsLiveEngineNotConfig: a launch-time start that
// failed (the config says on, nothing is running) shows Off with a retry, so the
// card never claims a sync that is not happening.
func TestDeviceSyncToggleOnReflectsLiveEngineNotConfig(t *testing.T) {
	fake := &fakeSyncToggle{started: false}
	srv := newToggleServer(t, true, fake)
	body := get(t, srv, "/settings/mcp").Body.String()
	if !strings.Contains(body, "Enable device sync") {
		t.Fatal("card did not fall back to the live Off state")
	}
	if strings.Contains(body, "Disable device sync") {
		t.Fatal("card claims device sync is on with no engine running")
	}
}

// TestDeviceSyncPairingUnavailableSaysUseTheControl: the two pairing banners
// that used to read "enable device sync and restart" now point at the control on
// the same page (issue #180).
func TestDeviceSyncPairingUnavailableSaysUseTheControl(t *testing.T) {
	srv := newToggleServer(t, false, &fakeSyncToggle{})
	body := get(t, srv, "/settings/mcp?pair=unavailable").Body.String()
	if !strings.Contains(body, "Device sync is not running.") {
		t.Fatal("pair-unavailable banner missing")
	}
	if strings.Contains(body, "Enable device sync and restart") {
		t.Fatal("pair banner still sends the user to a config edit and a restart")
	}
	if !strings.Contains(body, "Turn device sync on with the control above") {
		t.Fatal("pair banner does not point at the control")
	}
	body = get(t, srv, "/settings/mcp?unpair=unavailable").Body.String()
	if !strings.Contains(body, "Turn device sync on with the control above, then try again") {
		t.Fatal("unpair banner does not point at the control")
	}
}
