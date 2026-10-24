package web

// Tests for the background auto-refresh seam (issue #144): the card renders
// only when a save seam is wired, the POST shares the privileged-POST gate,
// invalid cadence/agent combinations are refused without touching the seam,
// and the route does not exist in a server with no seam.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeAutoRefresher records every Apply; an injected error drives the banner.
type fakeAutoRefresher struct {
	interval  time.Duration
	agent     bool
	applyErr  error
	applies   int
	lastDur   time.Duration
	lastAgent bool
}

func (f *fakeAutoRefresher) Interval() time.Duration { return f.interval }
func (f *fakeAutoRefresher) AgentAvailable() bool    { return f.agent }
func (f *fakeAutoRefresher) AgentEnabled() bool      { return f.agent && f.interval > 0 }
func (f *fakeAutoRefresher) Apply(d time.Duration, agent bool) error {
	f.applies++
	f.lastDur, f.lastAgent = d, agent
	if f.applyErr != nil {
		return f.applyErr
	}
	f.interval = d
	return nil
}

// TestAutoRefreshHiddenWithoutSeam: no applier wired — no card, no route.
func TestAutoRefreshHiddenWithoutSeam(t *testing.T) {
	srv, _, _ := newTestServer(t)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/settings/mcp", nil))
	if strings.Contains(w.Body.String(), "autorefresh") {
		t.Fatal("auto-refresh card must not render without a wired seam")
	}
	w2 := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/settings/autorefresh", strings.NewReader("interval=6h"))
	req.Host = selfHost
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	srv.Handler().ServeHTTP(w2, req)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("POST /settings/autorefresh unwired: got %d, want 404", w2.Code)
	}
}

// TestAutoRefreshSaveRoundTrip: cadence + agent save reaches the seam once
// with the parsed values, and the card reflects the new state afterwards.
func TestAutoRefreshSaveRoundTrip(t *testing.T) {
	srv, _, _ := newTestServer(t)
	fake := &fakeAutoRefresher{interval: 6 * time.Hour, agent: true}
	srv.SetAutoRefresher(fake)

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/settings/mcp", nil))
	body := w.Body.String()
	if !strings.Contains(body, "Background auto-refresh") {
		t.Fatal("auto-refresh card missing from wired settings page")
	}
	if !strings.Contains(body, `value="6h" selected`) {
		t.Fatal("current 6h cadence not marked selected")
	}

	tok := mintToken(t, srv)
	rec := contactPOST(t, srv, "/settings/autorefresh", selfOrigin, tok,
		map[string]string{"interval": "12h", "agent": "on"}, nil)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "autorefresh=ok") {
		t.Fatalf("save POST: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if fake.applies != 1 || fake.lastDur != 12*time.Hour || !fake.lastAgent {
		t.Fatalf("seam saw applies=%d dur=%v agent=%v", fake.applies, fake.lastDur, fake.lastAgent)
	}
}

// TestAutoRefreshGateAndValidation: a cross-origin POST is 403'd with the
// seam untouched; an unparsable cadence and the agent-without-cadence
// combination redirect error without reaching Apply.
func TestAutoRefreshGateAndValidation(t *testing.T) {
	srv, _, _ := newTestServer(t)
	fake := &fakeAutoRefresher{interval: 6 * time.Hour, agent: true}
	srv.SetAutoRefresher(fake)
	tok := mintToken(t, srv)

	rec := contactPOST(t, srv, "/settings/autorefresh", "http://evil.example", tok,
		map[string]string{"interval": "1h"}, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: got %d, want 403", rec.Code)
	}
	if fake.applies != 0 {
		t.Fatal("cross-origin POST must not reach the seam")
	}

	rec = contactPOST(t, srv, "/settings/autorefresh", selfOrigin, tok,
		map[string]string{"interval": "banana"}, nil)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "autorefresh=error") {
		t.Fatalf("bad cadence: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	rec = contactPOST(t, srv, "/settings/autorefresh", selfOrigin, tok,
		map[string]string{"interval": "0s", "agent": "on"}, nil)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "autorefresh=error") {
		t.Fatalf("agent-without-cadence: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if fake.applies != 0 {
		t.Fatalf("rejected combinations must not reach Apply, applies=%d", fake.applies)
	}

	// Off with the agent off is a legitimate save (disable everything).
	rec = contactPOST(t, srv, "/settings/autorefresh", selfOrigin, tok,
		map[string]string{"interval": "0s"}, nil)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "autorefresh=ok") {
		t.Fatalf("off save: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if fake.applies != 1 || fake.lastDur != 0 {
		t.Fatalf("seam saw applies=%d dur=%v", fake.applies, fake.lastDur)
	}

	// A seam error surfaces as the error banner, not a 200 lie.
	fake.applyErr = errors.New("disk on fire")
	rec = contactPOST(t, srv, "/settings/autorefresh", selfOrigin, tok,
		map[string]string{"interval": "24h"}, nil)
	if !strings.Contains(rec.Header().Get("Location"), "autorefresh=error") {
		t.Fatalf("seam error: %s", rec.Header().Get("Location"))
	}
}
