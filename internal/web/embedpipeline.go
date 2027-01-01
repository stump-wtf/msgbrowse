// The automatic embed pass behind semantic search (issue #191, items c + d).
//
// Out of the box the desktop app could show coverage but never move it: the
// index only grew when somebody ran `msgbrowse embed` or clicked Build on the
// Search index tab. This file makes the pass run by itself at the moments the
// owner named — after an import the app landed (Enable, a Refresh click, the
// background auto-refresh, the sync re-ingest) and on an LLM save that leaves
// the index behind — and surfaces what it is doing on the surfaces the brief
// names: a progress strip on Providers, progress + failure on Logs, and an
// honest "semantic_search tool" status on the MCP tab.
//
// Design notes:
//   - The pass is the SAME single-flight job the Build button starts
//     (startReindex); kickEmbedding only decides WHETHER to start it. An index
//     that is already current never spawns a run — embed.Run would still write
//     an embed_runs row for nothing, and "Indexed 0 messages" after every
//     import is noise, not progress.
//   - The trigger points are user-attributable by construction: the onboardsvc
//     post-import hook (WithPostImport) fires inside the import the user asked
//     for, and the save hook fires on the POST that saved an embed model. There
//     is deliberately NO app-launch catch-up — embedding is network egress to
//     the configured endpoint (ADR-0010), and it happens when the user imported
//     or saved, not merely because the app opened.
//   - Everything displayed here derives from overviewEmbedding plus the
//     in-process job flag, so the pipeline's own tab (the surface that owns its
//     status per SPEC-0004 REQ-0004-010) and these affordances read the same
//     numbers. The carve-out these surfaces sit under is scoped to live
//     progress, failures, and tool status — no build controls, no run history.
package web

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Trigger tokens: WHAT started a run. Fixed enum, never request-derived.
const (
	embedTriggerManual = "manual" // Build / Reset & rebuild on the Search index tab
	embedTriggerImport = "import" // an in-app import just landed (Enable / Refresh / auto-refresh / sync re-ingest)
	embedTriggerSave   = "save"   // a Settings → LLM save left the index behind
)

// embedTriggerLabel is the human phrase for a trigger, used in the Logs notes.
func embedTriggerLabel(trigger string) string {
	switch trigger {
	case embedTriggerImport:
		return "after an import"
	case embedTriggerSave:
		return "after saving LLM settings"
	default:
		return "from the Search index tab"
	}
}

// embedKickTimeout bounds the store reads the post-import hook does. The hook
// runs on the import job's goroutine, so it must not hang there.
const embedKickTimeout = 5 * time.Second

// embedNoteCap bounds the in-memory semantic-index note ring for the Logs
// page. Start / finish / failure lines only — never message content, never the
// API key — so the ring is cheap; the cap keeps a long desktop session from
// growing it without bound.
const embedNoteCap = 50

// addEmbedNote appends one semantic-index note for the Logs page (see
// embedNoteCap). Safe for the detached job goroutine and request handlers.
func (s *Server) addEmbedNote(level, msg string) {
	s.embedMu.Lock()
	defer s.embedMu.Unlock()
	s.embedNotes = append(s.embedNotes, ShellNote{Time: time.Now(), Level: level, Message: msg})
	if len(s.embedNotes) > embedNoteCap {
		s.embedNotes = s.embedNotes[len(s.embedNotes)-embedNoteCap:]
	}
}

// embedNoteSnapshot returns a copy of the note ring, oldest first.
func (s *Server) embedNoteSnapshot() []ShellNote {
	s.embedMu.Lock()
	defer s.embedMu.Unlock()
	return slices.Clone(s.embedNotes)
}

// noteEmbedOutcome records how the run that just finished ended, read back
// from the terminal embed_runs row embed.Run wrote. A test double that writes
// no row still gets a plain "finished" line.
func (s *Server) noteEmbedOutcome(ctx context.Context) {
	run, err := s.store.LatestEmbedRun(ctx)
	if err != nil || run == nil || run.InFlight() {
		s.log.Warn("semantic index: could not read the finished run for the Logs note", "error", err)
		s.addEmbedNote(ShellNoteInfo, "Indexing finished.")
		return
	}
	if run.Embedded == 0 {
		s.addEmbedNote(ShellNoteInfo, "Index is up to date — nothing new to embed.")
		return
	}
	s.addEmbedNote(ShellNoteInfo, fmt.Sprintf("Indexed %d messages in %s.",
		run.Embedded, (time.Duration(run.DurationMS)*time.Millisecond).Round(time.Second)))
}

// kickEmbedding starts the incremental pass ONLY when the index is behind for
// the configured model: some embeddable message still lacks a vector. It
// returns whether a run started and how many messages were pending either way,
// so a caller can explain "N still to index" even when a run was already in
// flight and the kick coalesced.
//
// It refuses, silently and without a run, when no Indexer is wired, no embed
// model is configured (semantic search off — an import must never turn it on),
// or the index is current. startReindex's own guards still apply on top: a
// kick that races a live run reports not-started, and the live run finishes
// the job.
func (s *Server) kickEmbedding(ctx context.Context, trigger string) (started bool, pending int) {
	if s.indexer == nil {
		return false, 0
	}
	model := strings.TrimSpace(s.indexer.EmbedModel())
	if model == "" {
		return false, 0
	}
	cov, err := s.store.EmbeddingCoverage(ctx, model)
	if err != nil {
		s.log.Warn("semantic index: coverage check for the automatic pass failed", "trigger", trigger, "error", err)
		return false, 0
	}
	pending = cov.Embeddable - cov.Embedded
	if pending <= 0 {
		return false, 0
	}
	if s.startReindex(ctx, false, trigger) != indexResultStarted {
		return false, pending
	}
	return true, pending
}

// PostImportHook is the onboardsvc.WithPostImport hook serve and the desktop
// shell hand to onboardsvc.Build: after every import the app lands, it kicks
// the pass when the new messages left the index behind. It runs synchronously
// on the import job's goroutine (the hook contract), but only for the coverage
// read — the pass itself is startReindex's detached job. Model names and
// counts are safe to log; message content never reaches this path.
func (s *Server) PostImportHook() func(src string) {
	return func(src string) {
		if s.indexer == nil || strings.TrimSpace(s.indexer.EmbedModel()) == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), embedKickTimeout)
		defer cancel()
		started, pending := s.kickEmbedding(ctx, embedTriggerImport)
		s.log.Info("post-import embed check", "source", src, "pending", pending, "started", started)
	}
}

// The semantic-search index's display state for the affordances in this file.
// One token, computed once in embedProgress, so every template is logic-free
// and the Providers strip, the MCP card and the Logs section cannot disagree.
const (
	embedStateOff         = "off"         // no embed model: semantic search disabled
	embedStateUnavailable = "unavailable" // no Indexer wired; `msgbrowse embed` is the only way
	embedStateRunning     = "running"     // a run is live (in-process flag or a fresh embed_runs heartbeat)
	embedStateStalled     = "stalled"     // the last run died before its terminal write
	embedStateFailed      = "failed"      // behind, and the last finished run aborted
	embedStateBehind      = "behind"      // messages still lack a vector and nothing is running
	embedStateEmpty       = "empty"       // nothing embeddable yet
	embedStateCurrent     = "current"     // fully indexed for the configured model
)

// embedProgressData is the shared view model behind the Providers strip, the
// Logs section and the MCP tab's semantic-tool card (issue #191). Every field
// is server-computed; nothing is request-derived.
type embedProgressData struct {
	// State is one of the embedState* tokens, "" when the status could not be
	// read (the Logs page degrades to omitting the section).
	State string
	// Available reports an Indexer is wired, so the index can be built in-app.
	Available bool
	// Model is the configured embed model ("" when off).
	Model string
	// Embedded / Embeddable / Pending / Percent are the coverage for Model:
	// how much of the embeddable corpus carries a vector, and how much does not.
	Embedded   int
	Embeddable int
	Pending    int
	Percent    int
	// Running is true for a live run; Stalled for a dead one. (They mirror
	// State for the templates' badge logic.)
	Running bool
	Stalled bool
	// Failed marks the last finished run aborted while the index is behind;
	// LastError is its raw error (summarized at render time via summarizeError).
	Failed    bool
	LastError string
	// HasLastRun gates the "last run" line on the Logs section.
	HasLastRun     bool
	LastFinished   string
	LastEmbedded   int
	LastDurationMS int64
	// Show is the Providers strip's visibility: only while something is
	// happening or wrong (running / stalled / failed). A current or idle index
	// renders nothing there — the pipeline's own tab owns the steady state.
	Show bool
	// SwapOOB marks the Providers strip as an out-of-band swap target (the
	// Done fragment of an Enable/Refresh swaps it in so the strip appears the
	// moment an import lands and the pass starts).
	SwapOOB bool
}

// embedProgress assembles the shared index state from overviewEmbedding (the
// Search index tab's own numbers) plus the in-process job flag. Precedence:
// off > unavailable > running > stalled > empty > failed > behind > current.
//
// "Failed" is scoped to a behind index on purpose: a run that aborted after
// the corpus was already covered leaves nothing pending, and flagging it would
// send the user to rebuild an index that is already complete.
func (s *Server) embedProgress(ctx context.Context) (embedProgressData, error) {
	st, err := s.overviewEmbedding(ctx)
	if err != nil {
		return embedProgressData{}, err
	}
	// The raw gap for the configured model, computed for every state with
	// coverage — including stalled, where the interrupted run left messages
	// without a vector and the strip / MCP card name the count.
	pending := st.Embeddable - st.Embedded
	d := embedProgressData{
		Available:      s.indexer != nil,
		Model:          st.Model,
		Embedded:       st.Embedded,
		Embeddable:     st.Embeddable,
		Pending:        pending,
		Percent:        st.Percent,
		LastError:      st.LastError,
		HasLastRun:     st.HasLastRun,
		LastFinished:   st.LastFinished,
		LastEmbedded:   st.LastEmbedded,
		LastDurationMS: st.LastDurationMS,
		Running:        st.InProgress || s.indexJobRunning(),
	}
	switch {
	case !st.Configured:
		d.State = embedStateOff
	case s.indexer == nil:
		d.State = embedStateUnavailable
	case d.Running:
		d.State = embedStateRunning
	case st.Stalled:
		d.State = embedStateStalled
		d.Stalled = true
	case st.Embeddable == 0:
		d.State = embedStateEmpty
	default:
		switch {
		case d.Pending > 0 && st.LastError != "":
			d.State = embedStateFailed
			d.Failed = true
		case d.Pending > 0:
			d.State = embedStateBehind
		default:
			d.State = embedStateCurrent
		}
	}
	d.Show = d.Running || d.Stalled || d.Failed
	return d, nil
}

// handleSetupEmbedStatus is GET /setup/embed/status — the Providers strip's
// live-refresh endpoint. While a run is in flight the strip polls it every 2s
// and swaps itself; the fresh HTML drops the trigger once the run ends. A
// read-only GET: no token, no mint (the strip carries no privileged control).
func (s *Server) handleSetupEmbedStatus(w http.ResponseWriter, r *http.Request) {
	data, err := s.embedProgress(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.renderFragment(w, "setup_embed_strip", data)
}

// handleSettingsMCPSemantic is GET /settings/mcp/semantic — the MCP tab's
// semantic-tool card as a fragment, polled while a run is live so "Indexing N
// of M" advances without a reload. Read-only; no token.
func (s *Server) handleSettingsMCPSemantic(w http.ResponseWriter, r *http.Request) {
	data, err := s.embedProgress(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.renderFragment(w, "mcp_semantic_card", data)
}
