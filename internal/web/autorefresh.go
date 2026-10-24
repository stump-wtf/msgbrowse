// The background auto-refresh scheduler: msgbrowse re-runs each Enabled source's
// export→incremental-import pipeline on a fixed interval so the archive stays
// current without a manual click (replacing the retired "Refresh all sources"
// button). It reuses refreshEnabledSources (refresh.go), so it inherits the same
// Enabled-source selection, replica skip, and per-source concurrency guard — an
// auto-refresh can never collide with a manual Refresh.
//
// Issue #144 made the cadence live: the loop re-reads the current interval on
// every pass and wakes immediately when SetAutoRefresh changes it, so a Settings
// save re-cadences (or stops/starts) the running scheduler without an app
// restart — the same "persist + swap live" model as the LLM tab (#191) and the
// launch-at-login toggle (#430).
//
// Governing: SPEC-0013 REQ "Refresh" (delta-only, incremental), REQ
// "Concurrency Safety" (one job per source).
package web

import (
	"context"
	"sync"
	"time"
)

// autoWakeSignal is the sentinel pushed onto the wake channel; the channel is
// buffered 1, so repeated saves coalesce into at most one extra loop pass.
var autoWakeSignal = struct{}{}

// autoRefreshState is the scheduler's live cadence: an interval of 0 means
// "off", and the mutex makes SetAutoRefresh raceless against the loop's reads.
type autoRefreshState struct {
	mu       sync.Mutex
	interval time.Duration
}

func (a *autoRefreshState) get() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.interval
}

func (a *autoRefreshState) set(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.interval = d
}

// StartAutoRefresh runs the periodic refresh loop until ctx is cancelled. It is
// a no-op (returns immediately) when no Enabler is wired — browser mode with no
// resolvable exporters has nothing to refresh. An interval <= 0 is NOT a no-op
// (#144): the loop parks idle instead of exiting, because "off" is now a
// setting a live SetAutoRefresh can turn back on without a restart. The shell
// starts it in its own goroutine after SetEnabler; it does NOT fire an
// immediate refresh on start (boot ingest-on-start already covers launch
// freshness), only on each tick.
func (s *Server) StartAutoRefresh(ctx context.Context, interval time.Duration) {
	if s.enabler == nil {
		return
	}
	s.auto.set(interval)
	s.log.Info("provider auto-refresh enabled", "interval", s.auto.get().String())
	for {
		var (
			timer *time.Timer
			tick  <-chan time.Time
		)
		if d := s.auto.get(); d > 0 {
			timer = time.NewTimer(d)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-s.autoWake:
			// Cadence changed (or toggled off/on): re-arm from the new value.
		case <-tick:
			if n := s.refreshEnabledSources(ctx); n > 0 {
				s.log.Info("provider auto-refresh started jobs", "sources", n)
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// SetAutoRefresh changes the running scheduler's cadence without a restart:
// d <= 0 parks it (off), d > 0 (re)arms it. Safe before and while
// StartAutoRefresh runs (the value is simply stored, and the loop wakes only if
// one exists).
func (s *Server) SetAutoRefresh(d time.Duration) {
	s.auto.set(d)
	select {
	case s.autoWake <- autoWakeSignal:
	default:
	}
}

// AutoRefreshInterval reports the live cadence (0 = off) for the Settings card.
func (s *Server) AutoRefreshInterval() time.Duration { return s.auto.get() }
