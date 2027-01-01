package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joestump/msgbrowse/internal/store"
)

// newStatusServer builds a Server over the fixture archive with embedModel
// configured and (optionally) a fake Indexer wired, so the Status page's
// semantic-index card renders its controls. Returns the store for seeding
// embed_runs / vectors to drive the card's states.
func newStatusServer(t *testing.T, embedModel string, withIndexer bool) (*Server, *store.Store) {
	t.Helper()
	st, cfg, _ := newTestStoreAndConfig(t)
	cfg.LLM.EmbedModel = embedModel
	srv, err := NewServer(st, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if withIndexer {
		srv.SetIndexer(newFakeIndexer(embedModel))
	}
	return srv, st
}

// fakeIndexer is a test double for the Indexer seam. It never touches the
// network: RunEmbed blocks on a release channel so a test can hold a job "in
// flight" and prove the single-flight guard coalesces a second start.
type fakeIndexer struct {
	model    string
	release  chan struct{} // RunEmbed blocks until this is closed/received
	started  int32         // RunEmbed invocations (atomic)
	lastRst  atomic.Bool   // reset arg of the most recent RunEmbed
	finished sync.WaitGroup
	queryVec []float32 // returned by EmbedQuery; nil = "embedding unavailable"
	// err, when non-nil, is what RunEmbed returns after release — the failed
	// pass, for the Logs failure note (#191). nil = success.
	err error
}

func newFakeIndexer(model string) *fakeIndexer {
	return &fakeIndexer{model: model, release: make(chan struct{})}
}

func (f *fakeIndexer) EmbedModel() string { return f.model }

func (f *fakeIndexer) EmbedQuery(ctx context.Context, query string) []float32 { return f.queryVec }

func (f *fakeIndexer) RunEmbed(ctx context.Context, reset bool) error {
	atomic.AddInt32(&f.started, 1)
	f.lastRst.Store(reset)
	<-f.release // block until the test lets the job finish
	f.finished.Done()
	return f.err
}

// starts returns how many times RunEmbed was invoked.
func (f *fakeIndexer) starts() int { return int(atomic.LoadInt32(&f.started)) }

// tokenCount reports how many live tokens the server's set holds, so a test can
// prove the 2s progress poll is not churning the capped set.
func tokenCount(s *setupTokens) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tokens)
}

// indexPOST issues a privileged POST to a /status/index* route with the given
// origin + token, mirroring llmPOST.
func indexPOST(t *testing.T, srv *Server, path, origin, token string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{}
	if token != "" {
		form.Set(setupTokenField, token)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Host = selfHost
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// waitFor polls until cond() is true or the deadline elapses (the detached
// goroutine's RunEmbed call is async).
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met before deadline")
}

// TestStatusIndexBuildStartsJob: a valid same-origin POST with a live token
// starts exactly one detached job and re-renders Status with the "started"
// banner.
func TestStatusIndexBuildStartsJob(t *testing.T) {
	srv, _, _ := newTestServer(t)
	fi := newFakeIndexer("test-embed")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	rec := indexPOST(t, srv, "/status/index", selfOrigin, mintToken(t, srv))
	if rec.Code != http.StatusOK {
		t.Fatalf("build POST status = %d, want 200", rec.Code)
	}
	if !contains(rec.Body.String(), "Indexing started") {
		t.Errorf("build response missing the started banner:\n%s", rec.Body.String())
	}
	waitFor(t, func() bool { return fi.starts() == 1 })
	if fi.lastRst.Load() {
		t.Error("Build must call RunEmbed with reset=false")
	}
	close(fi.release)
	fi.finished.Wait()
}

// TestStatusIndexResetStartsResetJob: the reset route starts a job with
// reset=true and shows the reset banner.
func TestStatusIndexResetStartsResetJob(t *testing.T) {
	srv, _, _ := newTestServer(t)
	fi := newFakeIndexer("test-embed")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	rec := indexPOST(t, srv, "/status/index/reset", selfOrigin, mintToken(t, srv))
	if rec.Code != http.StatusOK {
		t.Fatalf("reset POST status = %d, want 200", rec.Code)
	}
	if !contains(rec.Body.String(), "Reset &amp; rebuild started") {
		t.Errorf("reset response missing the reset banner:\n%s", rec.Body.String())
	}
	waitFor(t, func() bool { return fi.starts() == 1 })
	if !fi.lastRst.Load() {
		t.Error("Reset must call RunEmbed with reset=true")
	}
	close(fi.release)
	fi.finished.Wait()
}

// TestStatusIndexSingleFlight: with a job held in flight, a second Build
// coalesces — RunEmbed is invoked exactly once and the second POST returns the
// "in progress" banner, never a duplicate writer.
func TestStatusIndexSingleFlight(t *testing.T) {
	srv, _, _ := newTestServer(t)
	fi := newFakeIndexer("test-embed")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	// First start: the job begins and blocks on release.
	first := indexPOST(t, srv, "/status/index", selfOrigin, mintToken(t, srv))
	if first.Code != http.StatusOK {
		t.Fatalf("first build status = %d", first.Code)
	}
	// Wait on the counter the assertion below reads. The handler raises the
	// single-flight flag before spawning the goroutine, so waiting on
	// srv.indexJobRunning() is satisfied before RunEmbed is necessarily
	// reached, and the starts() check then races the goroutine it measures.
	waitFor(t, func() bool { return fi.starts() == 1 })

	// Second start while the first is in flight: coalesced.
	second := indexPOST(t, srv, "/status/index", selfOrigin, mintToken(t, srv))
	if second.Code != http.StatusOK {
		t.Fatalf("second build status = %d", second.Code)
	}
	if !contains(second.Body.String(), "already in progress") {
		t.Errorf("second build missing the in-progress banner:\n%s", second.Body.String())
	}
	if fi.starts() != 1 {
		t.Errorf("RunEmbed called %d times under single-flight, want 1", fi.starts())
	}

	// Let the job finish; the guard clears.
	close(fi.release)
	fi.finished.Wait()
	waitFor(t, func() bool { return !srv.indexJobRunning() })
}

// TestStatusIndexUnavailableWithoutIndexer: no Indexer wired (browser / no-op
// mode) — the POST reports "unavailable" and starts nothing, rather than 500.
func TestStatusIndexUnavailableWithoutIndexer(t *testing.T) {
	srv, _, _ := newTestServer(t)
	// No SetIndexer.
	rec := indexPOST(t, srv, "/status/index", selfOrigin, mintToken(t, srv))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (unavailable is a banner, not an error)", rec.Code)
	}
	if !contains(rec.Body.String(), "not available here") {
		t.Errorf("missing the unavailable banner:\n%s", rec.Body.String())
	}
}

// TestStatusIndexNoModel: an Indexer with an empty embed model refuses to start
// (a Reset would otherwise clear the index and no-op into 0-of-N).
func TestStatusIndexNoModel(t *testing.T) {
	srv, _, _ := newTestServer(t)
	fi := newFakeIndexer("") // no model
	srv.SetIndexer(fi)

	rec := indexPOST(t, srv, "/status/index", selfOrigin, mintToken(t, srv))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !contains(rec.Body.String(), "No embedding model configured") {
		t.Errorf("missing the no-model banner:\n%s", rec.Body.String())
	}
	if fi.starts() != 0 {
		t.Errorf("RunEmbed called %d times with no model, want 0", fi.starts())
	}
}

// TestStatusIndexCrossOriginRejected: a cross-origin POST is 403 and starts
// nothing, even with a valid token (the checkSetupPOST contract).
func TestStatusIndexCrossOriginRejected(t *testing.T) {
	srv, _, _ := newTestServer(t)
	fi := newFakeIndexer("test-embed")
	srv.SetIndexer(fi)

	rec := indexPOST(t, srv, "/status/index", "http://evil.example", mintToken(t, srv))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", rec.Code)
	}
	if fi.starts() != 0 {
		t.Errorf("cross-origin POST started %d jobs, want 0", fi.starts())
	}
}

// TestStatusIndexMissingTokenRejected: same-origin but tokenless → 403, nothing
// started.
func TestStatusIndexMissingTokenRejected(t *testing.T) {
	srv, _, _ := newTestServer(t)
	fi := newFakeIndexer("test-embed")
	srv.SetIndexer(fi)

	rec := indexPOST(t, srv, "/status/index", selfOrigin, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing-token status = %d, want 403", rec.Code)
	}
	if fi.starts() != 0 {
		t.Errorf("tokenless POST started %d jobs, want 0", fi.starts())
	}
}

// --- Status card render states ---

// TestStatusCardNeverState: embed model configured, an Indexer wired, and
// nothing indexed yet — the card shows 0-of-N coverage, "never", and the enabled
// Build / Reset controls with a live token.
func TestStatusCardNeverState(t *testing.T) {
	srv, _ := newStatusServer(t, "test-embed", true)
	body := get(t, srv, "/settings/search-index").Body.String()
	for _, want := range []string{
		"Semantic search index",
		"of", "messages (0%)", // coverage line, 0% before any embedding
		"never",
		`action="/status/index"`,
		`action="/status/index/reset"`,
		"Build index",
		"Reset &amp; rebuild",
		`name="setup_token"`,
	} {
		if !contains(body, want) {
			t.Errorf("never-state Status missing %q", want)
		}
	}
	// Buttons enabled: no disabled submit while idle.
	if contains(body, "setup-btn setup-btn-ghost\" disabled") || contains(body, "setup-btn\" disabled") {
		t.Error("Build/Reset buttons disabled while no run is in progress")
	}
}

// TestStatusCardCompleteState: a finished run makes the last-run line carry the
// stamp, and the card no longer reads "never".
func TestStatusCardCompleteState(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	ctx := context.Background()
	fin := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	id, err := st.BeginEmbedRun(ctx, "test-embed", fin.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishEmbedRun(ctx, store.EmbedRun{ID: id, FinishedAt: fin, DurationMS: 1200, Embedded: 3, Batches: 1}); err != nil {
		t.Fatal(err)
	}
	body := get(t, srv, "/settings/search-index").Body.String()
	if !contains(body, fin.Local().Format("2006-01-02 15:04")) {
		t.Error("complete-state Status missing the finished-run stamp")
	}
	if contains(body, ">never<") {
		t.Error("last-run line still reads never after a completed run")
	}
}

// TestStatusCardInProgressState: a live embed_runs heartbeat renders the
// Indexing… marker AND disables the Build / Reset buttons so a click cannot
// race the running job.
func TestStatusCardInProgressState(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	ctx := context.Background()
	id, err := st.BeginEmbedRun(ctx, "test-embed", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateEmbedRunProgress(ctx, id, 42, 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	body := get(t, srv, "/settings/search-index").Body.String()
	if !contains(body, "Indexing…") || !contains(body, "42 messages embedded so far") {
		t.Error("in-progress Status missing the live indexing marker")
	}
	if !contains(body, "disabled") {
		t.Error("Build/Reset buttons not disabled while a run is in progress")
	}
}

// TestStatusCardNotConfigured: no embed model — the card points at Settings →
// LLM and renders no Build controls (even with an Indexer wired).
func TestStatusCardNotConfigured(t *testing.T) {
	srv, _ := newStatusServer(t, "", true)
	body := get(t, srv, "/settings/search-index").Body.String()
	if !contains(body, "Semantic search is not configured") || !contains(body, "/settings/llm") {
		t.Error("not-configured Status missing the LLM-settings pointer")
	}
	if contains(body, `action="/status/index"`) {
		t.Error("Build form rendered with no embed model configured")
	}
}

// TestStatusCardUnavailable: no Indexer wired (browser / no-op mode) — the card
// renders the unavailable note and no Build controls.
func TestStatusCardUnavailable(t *testing.T) {
	srv, _ := newStatusServer(t, "test-embed", false)
	body := get(t, srv, "/settings/search-index").Body.String()
	if !contains(body, "Index management is unavailable in this mode") {
		t.Error("no-indexer Status missing the unavailable note")
	}
	if contains(body, `action="/status/index"`) {
		t.Error("Build form rendered with no Indexer wired")
	}
}

// TestOverviewSharesIndexCard: the Search index tab renders the shared
// semantic_index_card define (#224), including the Build form when an indexer
// is wired, and Home renders no copy of it. Home carrying its own copy is what
// SPEC-0004 REQ-0004-010 forbids — the two drifted while both claimed to be
// authoritative — so the pointer is the only thing Home may show (#368).
func TestOverviewSharesIndexCard(t *testing.T) {
	srv, _ := newStatusServer(t, "test-embed", true)
	body := get(t, srv, "/settings/search-index").Body.String()
	// The shared card renders (not the old inline copy).
	if !contains(body, "semantic-index-card") {
		t.Error("Search index tab missing the shared semantic_index_card")
	}
	// With an indexer wired, the tab shows the Build form. The POST route is
	// unchanged by the move (#368) — only the surface rendering it moved.
	if !contains(body, `action="/status/index"`) {
		t.Error("Search index tab should render the Build form via the shared card")
	}
	// Home renders no copy of the card: it carries a pointer instead.
	home := get(t, srv, "/").Body.String()
	if contains(home, "semantic-index-card") {
		t.Error("Home must not render the semantic-index card")
	}
	if !contains(home, `href="/settings/search-index"`) {
		t.Error("Home should point at Settings → Search index for index management")
	}
}

// TestStatusIndexProgressFragment: the live-refresh endpoint returns JUST the
// semantic-index card fragment (not the whole Status shell), 200, with the
// card's id so the poll swaps itself.
func TestStatusIndexProgressFragment(t *testing.T) {
	srv, _ := newStatusServer(t, "test-embed", true)
	rec := get(t, srv, "/status/index/progress")
	if rec.Code != http.StatusOK {
		t.Fatalf("progress status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !contains(body, `id="semantic-index-card"`) {
		t.Errorf("progress fragment missing the card id:\n%s", body)
	}
	if !contains(body, "Semantic search index") {
		t.Errorf("progress fragment missing the card title")
	}
	// It is a fragment, not the full page: no sidebar / stat strip.
	if contains(body, "Archive freshness") {
		t.Errorf("progress endpoint returned the whole Status page, not just the card")
	}
}

// TestStatusIndexRunHistory: with recorded runs, the Status card renders the
// run-history table with a badge per run.

// TestStatusIndexRunHistory: with recorded runs, the Status card renders the
// run-history table with a badge per run.
func TestStatusIndexRunHistory(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	ctx := context.Background()
	start := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	id, err := st.BeginEmbedRun(ctx, "test-embed", start)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishEmbedRun(ctx, store.EmbedRun{
		ID: id, FinishedAt: start.Add(time.Minute), DurationMS: 2500, Embedded: 42, Batches: 2,
	}); err != nil {
		t.Fatal(err)
	}
	body := get(t, srv, "/settings/search-index").Body.String()
	if !contains(body, "Recent runs") {
		t.Errorf("Status missing the run-history section")
	}
	if !contains(body, "Completed") {
		t.Errorf("Status run-history missing the completed badge")
	}
	// The progress bar is present when coverage is known (embeddable > 0 needs a
	// message; with none the bar is omitted — assert the card still renders).
	if !contains(body, `id="semantic-index-card"`) {
		t.Errorf("Status missing the semantic index card")
	}
}

// TestStatusIndexRefusesWhileCLIRunInFlight: the in-memory single-flight flag
// only knows about jobs THIS process started. A `msgbrowse embed` CLI run
// against the same SQLite file shows up solely as an unfinished embed_runs row
// with a live heartbeat — the template disables the buttons on it, but that is
// client-side only. A POST from a page rendered before the CLI started must
// still coalesce instead of launching a second concurrent writer.

// TestStatusIndexRefusesWhileCLIRunInFlight: the in-memory single-flight flag
// only knows about jobs THIS process started. A `msgbrowse embed` CLI run
// against the same SQLite file shows up solely as an unfinished embed_runs row
// with a live heartbeat — the template disables the buttons on it, but that is
// client-side only. A POST from a page rendered before the CLI started must
// still coalesce instead of launching a second concurrent writer.
func TestStatusIndexRefusesWhileCLIRunInFlight(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	fi := newFakeIndexer("test-embed")
	srv.SetIndexer(fi)

	// A "CLI" run: begun, heartbeat fresh, never finished.
	if _, err := st.BeginEmbedRun(context.Background(), "test-embed", time.Now()); err != nil {
		t.Fatal(err)
	}

	rec := indexPOST(t, srv, "/status/index", selfOrigin, mintToken(t, srv))
	if rec.Code != http.StatusOK {
		t.Fatalf("build POST status = %d, want 200", rec.Code)
	}
	if !contains(rec.Body.String(), "A run is already in progress") {
		t.Errorf("POST during a CLI run should coalesce, got:\n%s", rec.Body.String())
	}
	if fi.starts() != 0 {
		t.Errorf("RunEmbed invoked %d times; a concurrent CLI run must not be joined by a second writer", fi.starts())
	}
}

// TestStatusIndexStaleRunDoesNotBlockBuild: the heartbeat guard classifies a
// run the same way embeddingStatus does — an unfinished row whose heartbeat
// went stale is a CRASHED run, not a live one. Build must still work, or a
// killed `msgbrowse embed` would wedge the in-app control forever.

// TestStatusIndexStaleRunDoesNotBlockBuild: the heartbeat guard classifies a
// run the same way embeddingStatus does — an unfinished row whose heartbeat
// went stale is a CRASHED run, not a live one. Build must still work, or a
// killed `msgbrowse embed` would wedge the in-app control forever.
func TestStatusIndexStaleRunDoesNotBlockBuild(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	fi := newFakeIndexer("test-embed")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	// Begun well outside embedRunStaleAfter and never finished: crashed.
	if _, err := st.BeginEmbedRun(context.Background(), "test-embed",
		time.Now().Add(-2*embedRunStaleAfter)); err != nil {
		t.Fatal(err)
	}

	rec := indexPOST(t, srv, "/status/index", selfOrigin, mintToken(t, srv))
	if rec.Code != http.StatusOK {
		t.Fatalf("build POST status = %d", rec.Code)
	}
	if !contains(rec.Body.String(), "Indexing started") {
		t.Errorf("a stale (crashed) run must not block a rebuild, got:\n%s", rec.Body.String())
	}
	waitFor(t, func() bool { return fi.starts() == 1 })
	close(fi.release)
	fi.finished.Wait()
}

// TestStatusIndexProgressMintsNoTokenWhileRunning: the card polls itself every
// 2s while a run is in flight. Minting a privileged token on every tick would
// push ~1800 tokens/hour through a set capped at setupTokenCap, evicting the
// still-valid tokens armed on other open pages (Providers, Settings → LLM) and
// 403ing their next save mid-run. The buttons are disabled while running, so
// the poll mints only once the controls come back enabled.

// TestStatusIndexProgressMintsNoTokenWhileRunning: the card polls itself every
// 2s while a run is in flight. Minting a privileged token on every tick would
// push ~1800 tokens/hour through a set capped at setupTokenCap, evicting the
// still-valid tokens armed on other open pages (Providers, Settings → LLM) and
// 403ing their next save mid-run. The buttons are disabled while running, so
// the poll mints only once the controls come back enabled.
func TestStatusIndexProgressMintsNoTokenWhileRunning(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	ctx := context.Background()

	id, err := st.BeginEmbedRun(ctx, "test-embed", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	before := tokenCount(srv.setupTokens)
	for i := 0; i < 5; i++ { // five poll ticks
		if rec := get(t, srv, "/status/index/progress"); rec.Code != http.StatusOK {
			t.Fatalf("progress poll status = %d", rec.Code)
		}
	}
	if after := tokenCount(srv.setupTokens); after != before {
		t.Errorf("in-flight polls minted %d tokens (%d → %d); want none", after-before, before, after)
	}

	// The run finishes: the next poll renders enabled controls and must arm
	// them with a live token.
	if err := st.FinishEmbedRun(ctx, store.EmbedRun{ID: id, FinishedAt: time.Now(), Embedded: 1, Batches: 1}); err != nil {
		t.Fatal(err)
	}
	rec := get(t, srv, "/status/index/progress")
	if rec.Code != http.StatusOK {
		t.Fatalf("post-run progress status = %d", rec.Code)
	}
	if tokenCount(srv.setupTokens) != before+1 {
		t.Errorf("the poll that observes the run finish should mint exactly one token, count = %d", tokenCount(srv.setupTokens))
	}
	if contains(rec.Body.String(), `name="setup_token" value=""`) {
		t.Errorf("finished-run fragment left the forms armed with an empty token:\n%s", rec.Body.String())
	}
}
