// The doctor check for background auto-refresh (issue #144): it reports the
// live cadence and, on macOS, whether the LaunchAgent that refreshes while the
// app is closed is registered and still matches that cadence. An agent whose
// plist carries a different interval than the config is a silent drift — the
// archive would refresh on the old schedule forever — so it is surfaced here
// rather than left to the Settings page someone has to open.
package cli

import (
	"fmt"
	"runtime"

	"github.com/joestump/msgbrowse/internal/config"
	"github.com/joestump/msgbrowse/internal/launchdagent"
)

// checkAutoRefresh reports the configured cadence and the closed-app agent.
// A cadence of zero means "auto-refresh off", which is a decision rather than
// a problem, so it passes with the off-state noted.
func checkAutoRefresh(r *report, cfg *config.Config) {
	interval := cfg.Providers.RefreshInterval
	switch {
	case interval <= 0:
		r.add(statusPass, "auto-refresh disabled (providers.refresh_interval = 0)",
			"enable it from Settings, or set providers.refresh_interval to a duration such as 6h")
	default:
		r.add(statusPass, fmt.Sprintf("auto-refresh cadence %s", interval), "")
	}

	if runtime.GOOS != "darwin" {
		// No launchd: the in-process scheduler is the whole story, already
		// reported by the cadence line.
		return
	}
	m := launchdagent.New()
	if m == nil {
		r.add(statusWarn, "cannot resolve home directory for the refresh agent",
			"set HOME or check the desktop app's environment")
		return
	}
	if !m.Installed() {
		if interval > 0 {
			r.add(statusWarn, "background agent not installed",
				"refresh only runs while msgbrowse runs; install it from Settings → Background auto-refresh")
		} else {
			r.add(statusPass, "background agent not installed", "")
		}
		return
	}
	// The agent may exec the CLI or the .app (each registers itself); the
	// doctor question is whether its SCHEDULE still equals the config's —
	// that comparison is binary-agnostic by design.
	if interval <= 0 {
		r.add(statusWarn, "background agent installed while auto-refresh is off",
			"the agent keeps refreshing on its old cadence; turn the toggle off in Settings to remove it")
		return
	}
	current, err := m.CadenceMatches(interval)
	switch {
	case err != nil:
		r.add(statusWarn, "cannot read the refresh agent's plist", err.Error())
	case current:
		r.add(statusPass, fmt.Sprintf("background agent installed and current (%s)", m.PlistPath()),
			fmt.Sprintf("output logs: %s; verify a fire any time with `msgbrowse refresh`", m.LogDir()))
	default:
		r.add(statusWarn, "background agent cadence differs from the config",
			fmt.Sprintf("re-save Background auto-refresh in Settings so the agent picks up %s", interval))
	}
}
