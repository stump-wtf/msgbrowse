// One-shot background refresh (issue #144): the entry point the macOS
// LaunchAgent runs while the desktop app is closed, and the same path
// `msgbrowse refresh` exposes for manual testing and doctor. It selects the
// sources exactly as the in-process scheduler does — Enabled per the store's
// presence query, replica-importer sources skipped (SPEC-0014 REQ "Importer
// and Replica Roles": the export side runs only on the importer) — and drives
// them through the SAME Runner onboardsvc.Build produces for Enable/Refresh
// (SPEC-0013 REQ "Refresh": delta-only via the incremental import), so the
// agent is a scheduler, never a second implementation.
//
// Unlike the in-process scheduler (which fires jobs and moves on), RefreshOnce
// BLOCKS until every started job reaches a terminal phase: the launchd job
// must not exit while an exporter subprocess is still writing, and exit-code
// visibility is the operator's "did it fire" signal.
//
// Governing: SPEC-0013 REQ "Refresh", REQ "Concurrency Safety"; ADR-0034
// (proposed).
package onboardsvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/joestump/msgbrowse/internal/config"
	"github.com/joestump/msgbrowse/internal/devices"
	"github.com/joestump/msgbrowse/internal/onboard"
	"github.com/joestump/msgbrowse/internal/source"
	"github.com/joestump/msgbrowse/internal/store"
)

// refreshPoll is how often RefreshOnce checks job phase. A variable so tests
// shrink it; production timing is irrelevant (each fire is one cadence apart).
var refreshPoll = 2 * time.Second

// RefreshOnce runs one export→incremental-import pass over every Enabled,
// non-replica source and waits for the results. It returns the number of
// sources whose pass completed and any source that ended in error; a source
// with no resolvable exporter is logged and skipped (the browser-mode story
// unchanged), and zero completed sources is not an error.
func RefreshOnce(ctx context.Context, cfg *config.Config, st *store.Store, resolver onboard.ToolResolver, log *slog.Logger) (int, error) {
	runner, err := Build(cfg, st, resolver, log)
	if err != nil {
		return 0, err
	}
	defer runner.Shutdown()

	present, err := st.SourcesPresent(ctx)
	if err != nil {
		return 0, fmt.Errorf("read source presence: %w", err)
	}
	replicas := replicaSourcesFromStore(ctx, st, log)

	started := make([]string, 0, len(present))
	for _, src := range present {
		if !source.IsKnown(src) {
			continue
		}
		if _, isReplica := replicas[src]; isReplica {
			log.Info("auto-refresh: skipping replica source", "source", src)
			continue
		}
		if _, err := runner.Refresh(src); err != nil {
			if errors.Is(err, onboard.ErrJobInProgress) {
				continue // an app instance is mid-refresh; delta semantics make skipping safe
			}
			log.Warn("auto-refresh: could not start source", "source", src, "error", err)
			continue
		}
		started = append(started, src)
	}

	done := 0
	var errs []error
	for _, src := range started {
		prog, err := waitJob(ctx, runner, src)
		if err != nil {
			err = fmt.Errorf("%s: %w", src, err)
		} else if prog.Phase == onboard.PhaseFailed || prog.Phase == onboard.PhaseCancelled {
			if prog.Err != nil {
				err = fmt.Errorf("%s: %w", src, prog.Err)
			} else {
				err = fmt.Errorf("%s: refresh ended in %v", src, prog.Phase)
			}
		} else {
			done++
			log.Info("auto-refresh: source done", "source", src,
				"messages", prog.Result.MessagesAdded)
		}
		if err != nil {
			errs = append(errs, err)
			log.Warn("auto-refresh: source failed", "source", src, "error", err)
		}
	}
	return done, errors.Join(errs...)
}

// replicaSourcesFromStore projects the paired-peers registry the same way
// devsync.Manager.ReplicaSources does, without starting the sync engine — the
// headless fire must not boot Syncthing just to answer a role question.
func replicaSourcesFromStore(ctx context.Context, st *store.Store, log *slog.Logger) map[string]bool {
	peers, err := st.ListSyncPeers(ctx)
	if err != nil {
		// Fail open like the in-process path (a monitor error there also
		// falls through to "no replicas"), but say so.
		log.Warn("auto-refresh: could not read device-sync roles", "error", err)
		return nil
	}
	out := make(map[string]bool)
	for _, p := range peers {
		for src, role := range p.Roles {
			if role == devices.RoleImporter {
				out[src] = true
			}
		}
	}
	return out
}

// waitJob polls one started job until it reaches a terminal phase or ctx ends.
func waitJob(ctx context.Context, runner *onboard.Runner, src string) (onboard.Progress, error) {
	t := time.NewTicker(refreshPoll)
	defer t.Stop()
	for {
		prog, ok := runner.Status(src)
		if !ok {
			return prog, fmt.Errorf("job vanished")
		}
		if !prog.Active() {
			return prog, nil
		}
		select {
		case <-ctx.Done():
			return prog, ctx.Err()
		case <-t.C:
		}
	}
}
