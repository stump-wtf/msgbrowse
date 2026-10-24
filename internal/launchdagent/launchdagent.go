// Package launchdagent manages the macOS LaunchAgent that keeps the archive
// current while the desktop app is CLOSED (issue #144). The in-process
// scheduler (internal/web/autorefresh.go) only ticks while `serve` or the app
// runs; SPEC-0013 REQ "Refresh" names the launchd background agent as the
// follow-on for everything else. This package is that agent's registration.
//
// Like internal/autostart (issue #430), the registration is a declarative
// LaunchAgent plist — here ~/Library/LaunchAgents/
// rocks.stump.msgbrowse.refresh.plist — so the whole renderer is pure Go and
// headlessly testable on Linux. Unlike autostart it must take effect without
// waiting for the next login, so Enable/Disable also issue a best-effort
// `launchctl bootstrap`/`bootout` against the user's GUI domain; a launchctl
// failure never fails the registration, because launchd re-reads the plist at
// next login regardless.
//
// The agent execs the SAME one-shot refresh entry point the operator can run
// by hand (`msgbrowse refresh` / `msgbrowse-desktop -refresh`), which reuses
// the existing export→incremental-import path — the agent is a scheduler, not
// a second implementation.
//
// Governing: SPEC-0013 REQ "Refresh" (scheduled auto-refresh as follow-on),
// ADR-0034 (proposed).
package launchdagent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/template"
	"time"
)

// label is the launchd job label. Reverse-DNS under the same root the
// login-item agent uses (rocks.stump.msgbrowse.desktop), so the two never
// collide (autostart's label comment anticipated this agent).
const label = "rocks.stump.msgbrowse.refresh"

// Manager installs and removes the LaunchAgent for one user. The zero value
// is not usable; New returns nil on platforms without launchd, which callers
// treat as "no background agent, in-process scheduler only".
type Manager struct {
	// path is the plist this manager owns.
	path string
	// dir is the plist's parent directory, created on Enable.
	dir string
	// logDir receives the agent's stdout/stderr so a missed fire is
	// observable (doctor surfaces this path).
	logDir string
	// run executes launchctl; tests swap it for a recorder.
	run func(name string, arg ...string) error
}

// New returns a Manager for the runtime platform, or nil when launchd is not
// present (Linux/Windows: the in-process scheduler is the only cadence).
func New() *Manager {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	switch runtime.GOOS {
	case "darwin":
		dir := filepath.Join(home, "Library", "LaunchAgents")
		return &Manager{
			path:   filepath.Join(dir, label+".plist"),
			dir:    dir,
			logDir: filepath.Join(home, "Library", "Logs", "msgbrowse"),
			run:    runQuiet,
		}
	default:
		return nil
	}
}

// NewForPaths builds a Manager over explicit paths — the seam the headless
// tests use; production callers use New. run may be nil (launchctl skipped).
func NewForPaths(plistPath, logDir string, run func(string, ...string) error) *Manager {
	return &Manager{
		path:   plistPath,
		dir:    filepath.Dir(plistPath),
		logDir: logDir,
		run:    run,
	}
}

// Supported reports whether the runtime platform has launchd.
func Supported() bool { return New() != nil }

// PlistPath reports the registration file this manager owns (doctor).
func (m *Manager) PlistPath() string { return m.path }

// LogDir reports where the agent's output lands (doctor copy).
func (m *Manager) LogDir() string { return m.logDir }

// plistTmpl renders the LaunchAgent. The schedule comes from scheduleBlock:
// whole hour divisors of a day fire on the hour via StartCalendarInterval
// (launchd coalesces fires missed during sleep into one run on wake);
// anything else — sub-hour or multi-day — uses StartInterval in seconds.
var plistTmpl = template.Must(template.New("plist").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{.Label}}</string>
	<key>ProgramArguments</key>
	<array>
{{- range .Args}}
		<string>{{.}}</string>
{{- end}}
	</array>
{{.Schedule}}
	<key>StandardOutPath</key>
	<string>{{.LogDir}}/refresh.out.log</string>
	<key>StandardErrorPath</key>
	<string>{{.LogDir}}/refresh.err.log</string>
</dict>
</plist>
`))

type plistData struct {
	Label    string
	Args     []string
	Schedule string
	LogDir   string
}

// scheduleBlock renders just the schedule element of the plist for one
// cadence. Sharing the exact bytes between Render and CadenceMatches is what
// lets doctor answer "does the installed schedule still equal the config's"
// without a plist parser — and without caring which binary (CLI or .app)
// wrote the registration around it.
func scheduleBlock(interval time.Duration) string {
	var b strings.Builder
	if hours, ok := calendarSchedule(interval); ok {
		b.WriteString("\t<key>StartCalendarInterval</key>\n\t<array>\n")
		for _, h := range hours {
			fmt.Fprintf(&b, "\t\t<dict>\n\t\t\t<key>Hour</key>\n\t\t\t<integer>%d</integer>\n\t\t\t<key>Minute</key>\n\t\t\t<integer>0</integer>\n\t\t</dict>\n", h)
		}
		b.WriteString("\t</array>")
		return b.String()
	}
	fmt.Fprintf(&b, "\t<key>StartInterval</key>\n\t<integer>%d</integer>", int64(interval.Seconds()))
	return b.String()
}

// Render renders the plist body for the given program arguments and cadence.
// Exported so callers can byte-compare (tests); doctor uses CadenceMatches.
func Render(args []string, interval time.Duration, logDir string) ([]byte, error) {
	d := plistData{Label: label, Args: args, Schedule: scheduleBlock(interval), LogDir: logDir}
	var buf strings.Builder
	if err := plistTmpl.Execute(&buf, d); err != nil {
		return nil, fmt.Errorf("render launchd plist: %w", err)
	}
	return []byte(buf.String()), nil
}

// calendarSchedule maps a cadence to fire-hours-of-day: whole hour divisors of
// 24h (1,2,3,4,6,8,12,24) fire at minute 0 of each such hour — 24h once, at
// midnight. Sub-hour or odd cadences report !ok and fall back to StartInterval.
func calendarSchedule(interval time.Duration) ([]int, bool) {
	if interval <= 0 {
		return nil, false
	}
	h := int(interval / time.Hour)
	if time.Duration(h)*time.Hour != interval || h > 24 || 24%h != 0 {
		return nil, false
	}
	hours := make([]int, 0, 24/h)
	for t := 0; t < 24; t += h {
		hours = append(hours, t)
	}
	return hours, true
}

// Enable writes the plist and best-effort (re)loads it into the current
// session. args must be an absolute executable plus its fixed arguments
// (never interpolated user input); interval is the cadence to fire on.
func (m *Manager) Enable(args []string, interval time.Duration) error {
	if len(args) == 0 || args[0] == "" {
		return fmt.Errorf("launchdagent: no executable to register")
	}
	if interval <= 0 {
		return fmt.Errorf("launchdagent: interval must be positive")
	}
	body, err := Render(args, interval, m.logDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return fmt.Errorf("launchdagent: create %s: %w", m.dir, err)
	}
	if err := os.MkdirAll(m.logDir, 0o755); err != nil {
		return fmt.Errorf("launchdagent: create %s: %w", m.logDir, err)
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return fmt.Errorf("launchdagent: write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, m.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("launchdagent: install %s: %w", m.path, err)
	}
	m.reload(true)
	return nil
}

// Disable removes the registration (file + best-effort bootout). A missing
// file is success: disabling twice is not an error.
func (m *Manager) Disable() error {
	m.reload(false)
	err := os.Remove(m.path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("launchdagent: remove %s: %w", m.path, err)
	}
	return nil
}

// Installed reports whether the plist is present.
func (m *Manager) Installed() bool {
	_, err := os.Stat(m.path)
	return err == nil
}

// CadenceMatches reports whether the installed plist's schedule equals the
// given cadence, regardless of which binary the registration execs — the
// doctor "registration is current" check.
func (m *Manager) CadenceMatches(interval time.Duration) (bool, error) {
	got, err := os.ReadFile(m.path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return strings.Contains(string(got), scheduleBlock(interval)), nil
}

// reload best-effort nudges launchd for the current login session. A failure
// (already loaded, unsupported bootout syntax, sandbox) is ignored: the plist
// on disk is the source of truth and launchd re-reads it at next login.
func (m *Manager) reload(load bool) {
	if m.run == nil {
		return
	}
	uid := strconv.Itoa(os.Getuid())
	domain := "gui/" + uid
	if load {
		// bootout first so an updated plist replaces the loaded job; its
		// "not loaded" error is expected and ignored.
		_ = m.run("launchctl", "bootout", domain+"/"+label)
		_ = m.run("launchctl", "bootstrap", domain, m.path)
		return
	}
	_ = m.run("launchctl", "bootout", domain+"/"+label)
}

func runQuiet(name string, arg ...string) error {
	if _, err := exec.LookPath(name); err != nil {
		return err
	}
	return exec.Command(name, arg...).Run()
}
