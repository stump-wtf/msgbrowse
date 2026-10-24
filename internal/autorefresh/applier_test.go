package autorefresh

// The Applier is the whole save path between the Settings POST and the three
// effects (config file, live scheduler, launchd registration); these tests pin
// the ordering and the refusal rules headlessly — the launchd Manager is a
// NewForPaths over a temp dir, so nothing here touches a real session.

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/joestump/msgbrowse/internal/launchdagent"
)

type fakeScheduler struct {
	set []time.Duration
	cur time.Duration
}

func (f *fakeScheduler) SetAutoRefresh(d time.Duration) { f.set = append(f.set, d); f.cur = d }
func (f *fakeScheduler) AutoRefreshInterval() time.Duration {
	return f.cur
}

func newApplier(t *testing.T, sched *fakeScheduler, withAgent bool) (*Applier, *launchdagent.Manager) {
	t.Helper()
	dir := t.TempDir()
	var m *launchdagent.Manager
	if withAgent {
		m = launchdagent.NewForPaths(filepath.Join(dir, "rocks.stump.msgbrowse.refresh.plist"),
			filepath.Join(dir, "logs"), func(string, ...string) error { return nil })
	}
	return &Applier{
		ConfigPath: func() (string, error) { return filepath.Join(dir, "config.yaml"), nil },
		Scheduler:  sched,
		Agent:      m,
		AgentArgs:  []string{"/bin/echo", "refresh"},
	}, m
}

func TestApplyCadenceOnly(t *testing.T) {
	sched := &fakeScheduler{}
	a, _ := newApplier(t, sched, false)
	if err := a.Apply(12*time.Hour, false); err != nil {
		t.Fatal(err)
	}
	if len(sched.set) != 1 || sched.set[0] != 12*time.Hour {
		t.Fatalf("scheduler re-arm = %v", sched.set)
	}
	if a.AgentAvailable() {
		t.Fatal("no manager wired ⇒ agent unavailable")
	}
}

func TestApplyInstallsAndRemovesAgent(t *testing.T) {
	sched := &fakeScheduler{}
	a, m := newApplier(t, sched, true)
	if !a.AgentAvailable() {
		t.Fatal("agent should be available")
	}
	if a.AgentEnabled() {
		t.Fatal("agent should start unregistered")
	}
	if err := a.Apply(6*time.Hour, true); err != nil {
		t.Fatal(err)
	}
	if !a.AgentEnabled() || !m.Installed() {
		t.Fatal("agent not installed after Apply")
	}
	// Cadence change while installed: plist rewritten to match.
	if err := a.Apply(24*time.Hour, true); err != nil {
		t.Fatal(err)
	}
	if ok, _ := m.CadenceMatches(24 * time.Hour); !ok {
		t.Fatal("plist did not follow the cadence change")
	}
	// Off ⇒ registration removed and scheduler parked.
	if err := a.Apply(0, false); err != nil {
		t.Fatal(err)
	}
	if a.AgentEnabled() {
		t.Fatal("agent still registered after turning auto-refresh off")
	}
	if sched.cur != 0 {
		t.Fatalf("scheduler still at %v, want 0", sched.cur)
	}
}

func TestApplyRefusesAgentWithoutCadence(t *testing.T) {
	sched := &fakeScheduler{}
	a, m := newApplier(t, sched, true)
	if err := a.Apply(0, true); err != ErrAgentWithoutCadence {
		t.Fatalf("err = %v, want ErrAgentWithoutCadence", err)
	}
	if len(sched.set) != 0 || m.Installed() {
		t.Fatal("refused Apply must change nothing")
	}
}
