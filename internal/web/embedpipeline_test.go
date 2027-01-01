package web

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/joestump/msgbrowse/internal/llm"
	"github.com/joestump/msgbrowse/internal/onboard"
	"github.com/joestump/msgbrowse/internal/source"
	"github.com/joestump/msgbrowse/internal/store"
)

// Tests for the automatic embed pass (issue #191 items c + d): the kick that
// runs it after imports and saves, the Logs notes it writes, and the three
// surfaces that show it — the Providers strip, the Logs section, and the MCP
// tab's semantic-tool card.

// embedEverything seeds a vector for every embeddable message under model, so
// coverage reads fully indexed and a kick has nothing to do.
func embedEverything(t *testing.T, st *store.Store, model string) {
	t.Helper()
	ctx := context.Background()
	for {
		targets, err := st.MessagesNeedingEmbedding(ctx, model, 500)
		if err != nil {
			t.Fatalf("MessagesNeedingEmbedding: %v", err)
		}
		if len(targets) == 0 {
			return
		}
		for _, tg := range targets {
			if err := st.PutEmbedding(ctx, tg.Hash, model, []float32{1, 0}); err != nil {
				t.Fatalf("PutEmbedding: %v", err)
			}
		}
	}
}

// waitForEmbedNote waits until the note ring carries a message containing substr
// (the job goroutine writes asynchronously) and returns the ring.
func waitForEmbedNote(t *testing.T, srv *Server, substr string) []ShellNote {
	t.Helper()
	var snap []ShellNote
	waitFor(t, func() bool {
		snap = srv.embedNoteSnapshot()
		for _, n := range snap {
			if strings.Contains(n.Message, substr) {
				return true
			}
		}
		return false
	})
	return snap
}

// finishIndex releases a held fake job and waits for the guard to clear and the
// outcome note to land.
func finishIndex(t *testing.T, srv *Server, fi *fakeIndexer, outcome string) []ShellNote {
	t.Helper()
	close(fi.release)
	fi.finished.Wait()
	waitFor(t, func() bool { return !srv.indexJobRunning() })
	if outcome == "" {
		return srv.embedNoteSnapshot()
	}
	return waitForEmbedNote(t, srv, outcome)
}

// noteMessages flattens a note ring into its messages, oldest first.
func noteMessages(notes []ShellNote) []string {
	out := make([]string, 0, len(notes))
	for _, n := range notes {
		out = append(out, n.Message)
	}
	return out
}

// TestKickEmbeddingStartsWhenBehind: with an embed model configured and
// messages lacking a vector for it, a kick starts exactly one pass, reports the
// pending count, and the Logs notes name the trigger.
func TestKickEmbeddingStartsWhenBehind(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	fi := newFakeIndexer("test-embed")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	cov, err := st.EmbeddingCoverage(context.Background(), "test-embed")
	if err != nil || cov.Embeddable == 0 || cov.Embedded != 0 {
		t.Fatalf("fixture coverage = %+v, %v (want messages, none embedded)", cov, err)
	}
	started, pending := srv.kickEmbedding(context.Background(), embedTriggerImport)
	if !started {
		t.Error("kick did not start the pass on a behind index")
	}
	if pending != cov.Embeddable {
		t.Errorf("kick pending = %d, want %d", pending, cov.Embeddable)
	}
	waitFor(t, func() bool { return fi.starts() == 1 })
	if fi.lastRst.Load() {
		t.Error("the automatic pass must be incremental (reset=false)")
	}

	notes := waitForEmbedNote(t, srv, "Indexing started")
	if got := notes[len(notes)-1].Message; got != "Indexing started (after an import)." {
		t.Errorf("start note = %q, want the import trigger named", got)
	}

	// The fake writes no embed_runs row, so the outcome note is the plain one.
	notes = finishIndex(t, srv, fi, "Indexing finished.")
	if last := notes[len(notes)-1]; last.Level != ShellNoteInfo {
		t.Errorf("a finished pass logged at level %q, want info", last.Level)
	}
}

// TestKickEmbeddingNoopWhenCurrent: an index that already covers every message
// spawns no run and writes no note — "Indexed 0 messages" after every import
// is noise, not progress.
func TestKickEmbeddingNoopWhenCurrent(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	fi := newFakeIndexer("test-embed")
	srv.SetIndexer(fi)
	embedEverything(t, st, "test-embed")

	started, pending := srv.kickEmbedding(context.Background(), embedTriggerImport)
	if started || pending != 0 {
		t.Errorf("kick on a current index = (%v, %d), want (false, 0)", started, pending)
	}
	if fi.starts() != 0 {
		t.Errorf("RunEmbed called %d times on a current index, want 0", fi.starts())
	}
	if n := len(srv.embedNoteSnapshot()); n != 0 {
		t.Errorf("a no-op kick wrote %d notes, want none: %v", n, noteMessages(srv.embedNoteSnapshot()))
	}
}

// TestKickEmbeddingRefusesWithoutModelOrIndexer: no Indexer or no embed model
// means semantic search is off, and an import must never turn it on.
func TestKickEmbeddingRefusesWithoutModelOrIndexer(t *testing.T) {
	srv, _ := newStatusServer(t, "", true)
	fi := newFakeIndexer("") // no model
	srv.SetIndexer(fi)
	if started, pending := srv.kickEmbedding(context.Background(), embedTriggerImport); started || pending != 0 {
		t.Errorf("kick without a model = (%v, %d), want (false, 0)", started, pending)
	}
	if fi.starts() != 0 {
		t.Errorf("RunEmbed called %d times without a model, want 0", fi.starts())
	}

	srv, _ = newStatusServer(t, "test-embed", false) // no Indexer wired
	if started, pending := srv.kickEmbedding(context.Background(), embedTriggerImport); started || pending != 0 {
		t.Errorf("kick without an Indexer = (%v, %d), want (false, 0)", started, pending)
	}
}

// TestKickEmbeddingCoalescesWithLiveRun: a kick that races a live run starts
// nothing second but still reports the pending count, so a save banner can say
// "N still to index" honestly.
func TestKickEmbeddingCoalescesWithLiveRun(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	fi := newFakeIndexer("test-embed")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	if started, _ := srv.kickEmbedding(context.Background(), embedTriggerManual); !started {
		t.Fatal("first kick did not start")
	}
	waitFor(t, func() bool { return fi.starts() == 1 })
	started, pending := srv.kickEmbedding(context.Background(), embedTriggerImport)
	if started {
		t.Error("second kick started a second writer")
	}
	if want := mustCoverage(t, st, "test-embed"); pending != want.Embeddable {
		t.Errorf("coalesced kick pending = %d, want %d", pending, want.Embeddable)
	}
	if fi.starts() != 1 {
		t.Errorf("RunEmbed called %d times, want 1", fi.starts())
	}
	finishIndex(t, srv, fi, "")
}

func mustCoverage(t *testing.T, st *store.Store, model string) store.EmbeddingCoverage {
	t.Helper()
	cov, err := st.EmbeddingCoverage(context.Background(), model)
	if err != nil {
		t.Fatalf("EmbeddingCoverage: %v", err)
	}
	return cov
}

// TestPostImportHookStartsPassWhenBehind: the onboardsvc.WithPostImport hook is
// what serve and desktop hand to Build. After an import, it kicks the pass.
func TestPostImportHookStartsPassWhenBehind(t *testing.T) {
	srv, _ := newStatusServer(t, "test-embed", true)
	fi := newFakeIndexer("test-embed")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	srv.PostImportHook()(source.Signal)
	waitFor(t, func() bool { return fi.starts() == 1 })
	notes := waitForEmbedNote(t, srv, "Indexing started (after an import).")
	if len(notes) != 1 {
		t.Errorf("post-import hook wrote %d notes, want 1: %v", len(notes), noteMessages(notes))
	}
	finishIndex(t, srv, fi, "")
}

// TestPostImportHookSilentWhenOff: no model, no kick, no note — a browser-mode
// or pre-configuration import leaves the Logs page's index section alone.
func TestPostImportHookSilentWhenOff(t *testing.T) {
	srv, _ := newStatusServer(t, "", true)
	fi := newFakeIndexer("")
	srv.SetIndexer(fi)
	srv.PostImportHook()(source.Signal)
	if fi.starts() != 0 || len(srv.embedNoteSnapshot()) != 0 {
		t.Errorf("hook with semantic search off: %d runs, %d notes; want none", fi.starts(), len(srv.embedNoteSnapshot()))
	}
}

// TestIndexFailureNote: a failed pass writes an error-level note carrying the
// summarized error and the way forward, so the Logs page surfaces the failure.
func TestIndexFailureNote(t *testing.T) {
	srv, _ := newStatusServer(t, "test-embed", true)
	fi := newFakeIndexer("test-embed")
	fi.err = errors.New("embed: model not configured")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	rec := indexPOST(t, srv, "/status/index", selfOrigin, mintToken(t, srv))
	if rec.Code != http.StatusOK {
		t.Fatalf("build POST status = %d", rec.Code)
	}
	notes := finishIndex(t, srv, fi, "Indexing failed:")
	last := notes[len(notes)-1]
	if last.Level != ShellNoteError || !last.IsError() {
		t.Errorf("failure note level = %q, want %q", last.Level, ShellNoteError)
	}
	if !strings.Contains(last.Message, "embed: model not configured") || !strings.Contains(last.Message, "Search index tab") {
		t.Errorf("failure note = %q, want the summarized error and the way forward", last.Message)
	}
	// The manual build's start note names its trigger.
	if first := notes[0].Message; first != "Indexing started (from the Search index tab)." {
		t.Errorf("manual start note = %q", first)
	}
}

// TestEmbedNoteRingCap: the Logs note ring is bounded; the oldest lines go.
func TestEmbedNoteRingCap(t *testing.T) {
	srv, _ := newStatusServer(t, "test-embed", true)
	for i := 0; i < embedNoteCap+5; i++ {
		srv.addEmbedNote(ShellNoteInfo, "note")
	}
	notes := srv.embedNoteSnapshot()
	if len(notes) != embedNoteCap {
		t.Errorf("ring holds %d notes, want %d", len(notes), embedNoteCap)
	}
}

// TestSetupEmbedStatusFragment: the Providers strip's poll endpoint returns just
// the strip, with the poll trigger only while a run is live, and mints no token
// (the strip carries no privileged control; a 2s mint would churn the capped set).
func TestSetupEmbedStatusFragment(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	ctx := context.Background()
	id, err := st.BeginEmbedRun(ctx, "test-embed", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateEmbedRunProgress(ctx, id, 1, 1, time.Now()); err != nil {
		t.Fatal(err)
	}

	before := tokenCount(srv.setupTokens)
	rec := get(t, srv, "/setup/embed/status")
	if rec.Code != http.StatusOK {
		t.Fatalf("embed status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="setup-embed-strip" hx-get="/setup/embed/status" hx-trigger="every 2s"`,
		"Semantic index",
		"Indexing…",
		`<progress class="index-progress"`,
		`href="/settings/search-index"`,
		`href="/logs"`,
	} {
		if !contains(body, want) {
			t.Errorf("running strip missing %q:\n%s", want, body)
		}
	}
	if contains(body, `<main`) {
		t.Error("embed status returned a page shell, not the strip fragment")
	}
	for i := 0; i < 3; i++ {
		get(t, srv, "/setup/embed/status")
	}
	if after := tokenCount(srv.setupTokens); after != before {
		t.Errorf("strip polls minted %d tokens; want none", after-before)
	}

	// The run finishes: the strip hides and stops polling — unless the index
	// is still behind, which it is here (1 of N), so it reads "behind": hidden,
	// no trigger.
	if err := st.FinishEmbedRun(ctx, embedRunFinish(id, 1)); err != nil {
		t.Fatal(err)
	}
	rec = get(t, srv, "/setup/embed/status")
	body = rec.Body.String()
	if contains(body, "hx-get=") {
		t.Errorf("idle strip still polls:\n%s", body)
	}
	if !contains(body, `id="setup-embed-strip" class="hidden"`) {
		t.Errorf("a behind-but-idle index should keep the strip hidden:\n%s", body)
	}

	// A failed run behind the index shows the strip (so the failure is seen)
	// without polling.
	fid, err := st.BeginEmbedRun(ctx, "test-embed", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fin := embedRunFinish(fid, 0)
	fin.Error = "embed: model not configured"
	if err := st.FinishEmbedRun(ctx, fin); err != nil {
		t.Fatal(err)
	}
	body = get(t, srv, "/setup/embed/status").Body.String()
	// The poll renders a plain strip (SwapOOB is the Done fragment's mark).
	for _, want := range []string{`<div id="setup-embed-strip">`, "Failed", "Indexing failed: embed: model not configured"} {
		if !contains(body, want) {
			t.Errorf("failed strip missing %q:\n%s", want, body)
		}
	}
	if contains(body, "hx-get=") {
		t.Error("failed strip must not poll")
	}
}

// embedRunFinish builds a terminal embed_runs row for id, for tests that drive
// the shared state through the store rather than through a fake job.
func embedRunFinish(id int64, embedded int) store.EmbedRun {
	return store.EmbedRun{ID: id, FinishedAt: time.Now(), DurationMS: 1200, Embedded: embedded, Batches: 1}
}

// TestProvidersPageStripVisibility: the Providers page always carries the strip
// element (so the Done fragment's OOB swap has a target), hidden while the index
// is idle and live while a pass runs.
func TestProvidersPageStripVisibility(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	body := get(t, srv, "/providers").Body.String()
	if !contains(body, `id="setup-embed-strip" class="hidden"`) {
		t.Errorf("idle Providers page should carry a hidden strip:\n%s", body)
	}

	if _, err := st.BeginEmbedRun(context.Background(), "test-embed", time.Now()); err != nil {
		t.Fatal(err)
	}
	body = get(t, srv, "/providers").Body.String()
	if !contains(body, `<div id="setup-embed-strip" hx-get="/setup/embed/status"`) || !contains(body, "Indexing…") {
		t.Errorf("running Providers page should show the live strip:\n%s", body)
	}
	if contains(body, `id="setup-embed-strip" class="hidden"`) {
		t.Error("strip still hidden while a pass runs")
	}
}

// TestEnableDoneCarriesEmbedStripOOB: the Enable/Refresh Done fragment swaps the
// Providers strip in out-of-band, so the strip appears in the very response
// that reports the import landed. The Active fragment carries no swap.
func TestEnableDoneCarriesEmbedStripOOB(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	fe := &fakeEnabler{progress: onboard.Progress{Phase: onboard.PhaseDone, Message: "Imported."}}
	srv.SetEnabler(fe)
	// No pass running at Done time (hook skipped or not wired): the swapped
	// strip is the hidden one — still a swap, so a stale live strip clears.
	body := enablePOST(t, srv, "/setup/enable", selfOrigin, mintToken(t, srv), source.IMessage).Body.String()
	if !contains(body, `id="setup-embed-strip" class="hidden" hx-swap-oob="true"`) {
		t.Errorf("Done fragment missing the hidden strip OOB swap:\n%s", body)
	}

	// A pass in flight at Done time: the swapped strip is live and polling.
	if _, err := st.BeginEmbedRun(context.Background(), "test-embed", time.Now()); err != nil {
		t.Fatal(err)
	}
	body = enablePOST(t, srv, "/setup/enable", selfOrigin, mintToken(t, srv), source.IMessage).Body.String()
	if !contains(body, `id="setup-embed-strip" hx-swap-oob="true" hx-get="/setup/embed/status"`) {
		t.Errorf("Done fragment missing the live strip OOB swap:\n%s", body)
	}

	fe.progress = onboard.Progress{Phase: onboard.PhaseExporting, Message: "Exporting…"}
	body = enablePOST(t, srv, "/setup/enable", selfOrigin, mintToken(t, srv), source.IMessage).Body.String()
	if contains(body, "setup-embed-strip") {
		t.Error("Active fragment must not carry the strip swap")
	}
}

// TestLogsEmbedSection: the Logs page carries the Semantic index section with
// the session's notes, polls itself only while a run is live, and serves the
// section alone on ?fragment=embed. With semantic search never configured and
// no pass ever run, the section is omitted.
func TestLogsEmbedSection(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	fi := newFakeIndexer("test-embed")
	fi.finished.Add(1)
	srv.SetIndexer(fi)

	if started, _ := srv.kickEmbedding(context.Background(), embedTriggerSave); !started {
		t.Fatal("kick did not start")
	}
	notes := waitForEmbedNote(t, srv, "Indexing started (after saving LLM settings).")

	body := get(t, srv, "/logs").Body.String()
	if !contains(body, `id="logs-embed"`) || !contains(body, "Semantic index") || !contains(body, "Running") {
		t.Errorf("Logs page missing the running Semantic index section:\n%s", body)
	}
	if !contains(body, `hx-get="/logs?fragment=embed" hx-trigger="every 2s"`) {
		t.Error("running Logs section does not self-poll")
	}
	if !contains(body, notes[0].Message) {
		t.Errorf("Logs section missing the start note %q", notes[0].Message)
	}

	rec := get(t, srv, "/logs?fragment=embed")
	frag := rec.Body.String()
	if rec.Code != http.StatusOK || !contains(frag, `id="logs-embed"`) || contains(frag, `<main`) {
		t.Errorf("?fragment=embed should return just the section, got %d:\n%s", rec.Code, frag)
	}

	// Finished: the section stops polling and keeps the notes.
	notes = finishIndex(t, srv, fi, "Indexing finished.")
	body = get(t, srv, "/logs").Body.String()
	if contains(body, `hx-get="/logs?fragment=embed"`) {
		t.Error("idle Logs section still polls")
	}
	if !contains(body, "Indexing finished.") || len(notes) != 2 {
		t.Errorf("Logs section lost the notes: %v", noteMessages(notes))
	}

	// Off and never run: no section.
	off, _ := newStatusServer(t, "", true)
	if body := get(t, off, "/logs").Body.String(); contains(body, "log-title-embed") {
		t.Error("Logs page rendered the Semantic index section for a never-configured index")
	}
	_ = st
}

// TestMCPSemanticCardStates: the MCP tab's card states the semantic_search
// tool's real status — needs AI provider, partial, indexing, available — and
// serves itself as a fragment for the live poll.
func TestMCPSemanticCardStates(t *testing.T) {
	ctx := context.Background()

	off, _ := newStatusServer(t, "", true)
	body := get(t, off, "/settings/mcp").Body.String()
	if !contains(body, "Semantic search tool") || !contains(body, "Needs AI provider") || !contains(body, "/settings/llm") {
		t.Errorf("off-state MCP card missing the needs-provider status:\n%s", body)
	}

	unavail, _ := newStatusServer(t, "test-embed", false)
	if body := get(t, unavail, "/settings/mcp").Body.String(); !contains(body, "Unavailable") || !contains(body, "msgbrowse embed") {
		t.Error("unavailable-state MCP card missing the CLI pointer")
	}

	srv, st := newStatusServer(t, "test-embed", true)
	body = get(t, srv, "/settings/mcp").Body.String()
	if !contains(body, "Partial") || !contains(body, "0 of ") || !contains(body, "messages are indexed") {
		t.Errorf("behind-state MCP card missing the partial status:\n%s", body)
	}
	if contains(body, `hx-get="/settings/mcp/semantic"`) {
		t.Error("idle MCP card should not poll")
	}

	id, err := st.BeginEmbedRun(ctx, "test-embed", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	body = get(t, srv, "/settings/mcp").Body.String()
	if !contains(body, "Indexing…") || !contains(body, `hx-get="/settings/mcp/semantic" hx-trigger="every 2s"`) || !contains(body, "Indexing 0 of ") {
		t.Errorf("running-state MCP card missing the indexing status:\n%s", body)
	}
	rec := get(t, srv, "/settings/mcp/semantic")
	frag := rec.Body.String()
	if rec.Code != http.StatusOK || !contains(frag, `id="mcp-semantic-card"`) || contains(frag, `<main`) || contains(frag, "MCP server") {
		t.Errorf("?semantic fragment should be just the card, got %d:\n%s", rec.Code, frag)
	}
	if err := st.FinishEmbedRun(ctx, embedRunFinish(id, 0)); err != nil {
		t.Fatal(err)
	}

	embedEverything(t, st, "test-embed")
	body = get(t, srv, "/settings/mcp").Body.String()
	if !contains(body, "Available") || !contains(body, "covers the whole archive") {
		t.Errorf("current-state MCP card missing the available status:\n%s", body)
	}
}

// TestLLMSaveKicksEmbedWhenBehind: saving an embed model with messages still
// lacking a vector starts the pass and says so in the banner — the
// "save-when-behind" trigger (#191). A save over a current index starts nothing
// and keeps the plain banner.
func TestLLMSaveKicksEmbedWhenBehind(t *testing.T) {
	srv, st, _ := newTestServer(t)
	fc := &fakeLLMConfigurator{cur: llm.Settings{EmbedModel: "old-embed"}, models: validLLMModels()}
	srv.SetLLMConfig(fc)
	fi := newFakeIndexer("nomic-embed-text")
	fi.finished.Add(1)
	srv.SetIndexer(fi)
	// The last run used another model, so the save also trips the
	// model-changed note — which must now point at the running rebuild.
	if id, err := st.BeginEmbedRun(context.Background(), "old-embed", time.Now().Add(-time.Hour)); err == nil {
		if err := st.FinishEmbedRun(context.Background(), embedRunFinish(id, 3)); err != nil {
			t.Fatal(err)
		}
	}

	rec := llmPOST(t, srv, selfOrigin, mintToken(t, srv), validLLMForm())
	if rec.Code != http.StatusOK {
		t.Fatalf("save status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !contains(body, "LLM settings saved — indexing in the background.") {
		t.Errorf("save over a behind index missing the indexing banner:\n%s", body)
	}
	if !contains(body, "message(s) still needed a vector") || !contains(body, "/settings/search-index") {
		t.Error("indexing banner missing the pending count or the way to follow it")
	}
	if !contains(body, "being rebuilt with the new model") {
		t.Error("model-changed note should point at the running rebuild")
	}
	waitFor(t, func() bool { return fi.starts() == 1 })
	notes := waitForEmbedNote(t, srv, "Indexing started (after saving LLM settings).")
	if len(notes) != 1 {
		t.Errorf("save kick wrote %d notes, want 1: %v", len(notes), noteMessages(notes))
	}
	finishIndex(t, srv, fi, "")
}

func TestLLMSaveNoKickWhenCurrent(t *testing.T) {
	srv, st, _ := newTestServer(t)
	fc := &fakeLLMConfigurator{cur: llm.Settings{EmbedModel: "nomic-embed-text"}, models: validLLMModels()}
	srv.SetLLMConfig(fc)
	fi := newFakeIndexer("nomic-embed-text")
	srv.SetIndexer(fi)
	embedEverything(t, st, "nomic-embed-text")

	rec := llmPOST(t, srv, selfOrigin, mintToken(t, srv), validLLMForm())
	if rec.Code != http.StatusOK {
		t.Fatalf("save status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !contains(body, "LLM settings saved.") || contains(body, "indexing in the background") {
		t.Errorf("save over a current index should keep the plain banner:\n%s", body)
	}
	if fi.starts() != 0 || len(srv.embedNoteSnapshot()) != 0 {
		t.Errorf("save over a current index started %d runs and wrote %d notes; want none", fi.starts(), len(srv.embedNoteSnapshot()))
	}
}

// TestStalledRunReportsItsPendingCount: a run whose heartbeat went stale reads
// as interrupted, and the interrupted lines on the Providers strip and the MCP
// card name how many messages still lack a vector. Both render .Pending, which
// embedProgress must fill for the stalled state too — a dead pass is precisely
// the case where the gap is real, and a zero there tells the user to rebuild an
// index that is not finished.
func TestStalledRunReportsItsPendingCount(t *testing.T) {
	srv, st := newStatusServer(t, "test-embed", true)
	ctx := context.Background()
	// An in-flight row with an hour-old heartbeat: past embedRunStaleAfter, so
	// it classifies as crashed rather than live.
	if _, err := st.BeginEmbedRun(ctx, "test-embed", time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	cov := mustCoverage(t, st, "test-embed")
	if cov.Embedded != 0 || cov.Embeddable == 0 {
		t.Fatalf("fixture coverage = %+v, want a corpus with nothing embedded", cov)
	}
	gap, err := num(cov.Embeddable)
	if err != nil {
		t.Fatal(err)
	}

	card := get(t, srv, "/settings/mcp/semantic").Body.String()
	if !contains(card, "Interrupted") {
		t.Errorf("MCP card missing the interrupted badge:\n%s", card)
	}
	if want := gap + " of " + gap + " messages lack a vector"; !contains(card, want) {
		t.Errorf("MCP card should name the real gap (%q):\n%s", want, card)
	}

	strip := get(t, srv, "/setup/embed/status").Body.String()
	if !contains(strip, "Interrupted") {
		t.Errorf("Providers strip missing the interrupted badge:\n%s", strip)
	}
	if want := gap + " messages still need a vector"; !contains(strip, want) {
		t.Errorf("Providers strip should name the real gap (%q):\n%s", want, strip)
	}
}

// TestEmbedStatusGETsAreSafe: the two new GET endpoints mint no token on their
// own and answer 200 without a model (the "off" strip / card), so nothing in
// the poll path can 403 a save elsewhere.
func TestEmbedStatusGETsAreSafe(t *testing.T) {
	srv, _, _ := newTestServer(t)
	before := tokenCount(srv.setupTokens)
	for _, path := range []string{"/setup/embed/status", "/settings/mcp/semantic"} {
		rec := get(t, srv, path)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
	}
	if after := tokenCount(srv.setupTokens); after != before {
		t.Errorf("status GETs minted %d tokens; want none", after-before)
	}
}
