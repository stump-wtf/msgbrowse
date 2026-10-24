// Package autorefresh holds the Settings card's save logic (issue #144),
// shared by `msgbrowse serve` and the desktop shell so the two can never
// drift: persist the cadence into the config file (surgical merge, same
// save-back as the LLM and Backups tabs), re-arm the live in-process
// scheduler, and install or remove the closed-app platform agent. One save,
// no restart.
//
// The agent is macOS-only (internal/launchdagent); on every other platform
// AgentAvailable reports false and the checkbox the template skips — the
// in-process cadence remains the whole story there.
//
// Governing: SPEC-0013 REQ "Refresh"; ADR-0034 (proposed).
package autorefresh

import (
	"errors"
	"time"

	"github.com/joestump/msgbrowse/internal/config"
	"github.com/joestump/msgbrowse/internal/launchdagent"
)

// ErrAgentWithoutCadence rejects the agent-on/cadence-off combination: a
// LaunchAgent with no interval is a registration that can never fire.
var ErrAgentWithoutCadence = errors.New("autorefresh: the closed-app agent needs a cadence")

// Scheduler is the live in-process loop the Applier re-arms
// (web.(*Server).SetAutoRefresh / AutoRefreshInterval satisfy it).
type Scheduler interface {
	SetAutoRefresh(d time.Duration)
	AutoRefreshInterval() time.Duration
}

// Applier is the web.AutoRefresher behind POST /settings/autorefresh. The
// zero value is not usable; callers fill every field.
type Applier struct {
	// ConfigPath resolves the YAML file the cadence persists to — the same
	// resolution the LLM tab saves through.
	ConfigPath func() (string, error)
	// Scheduler is the live loop (the server itself).
	Scheduler Scheduler
	// Agent registers the closed-app refresh; nil where the platform has
	// no launchd.
	Agent *launchdagent.Manager
	// AgentArgs is the agent's ProgramArguments: an absolute executable
	// plus the fixed one-shot refresh argument. Provided by the caller
	// because only the caller knows which binary the closed app should
	// exec (the CLI's own path; the .app passes its bundle binary with
	// its -refresh flag).
	AgentArgs []string
}

// Interval reports the live cadence.
func (a *Applier) Interval() time.Duration { return a.Scheduler.AutoRefreshInterval() }

// AgentAvailable reports whether a closed-app agent can exist here.
func (a *Applier) AgentAvailable() bool { return a.Agent != nil }

// AgentEnabled reports the registration's real on-disk state, read live so a
// plist removed by hand renders honestly.
func (a *Applier) AgentEnabled() bool { return a.Agent != nil && a.Agent.Installed() }

// Apply performs one save: config write → live re-arm → agent install or
// removal. An invalid combination (agent on with cadence off) is rejected
// before any write — the handler already refuses it, and the Applier keeps
// the same rule so it is safe to call from anywhere. A config-write failure
// changes nothing; a late agent failure leaves the saved cadence applied and
// is returned for the banner.
func (a *Applier) Apply(interval time.Duration, agent bool) error {
	if agent && interval <= 0 {
		return ErrAgentWithoutCadence
	}
	path, err := a.ConfigPath()
	if err != nil {
		return err
	}
	if err := config.SaveAutoRefresh(path, interval); err != nil {
		return err
	}
	a.Scheduler.SetAutoRefresh(interval)
	if a.Agent == nil {
		return nil
	}
	if agent && interval > 0 {
		return a.Agent.Enable(a.AgentArgs, interval)
	}
	return a.Agent.Disable()
}
