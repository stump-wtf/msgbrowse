package launchdagent

// Headless tests (the whole package is pure Go file I/O + an injectable
// launchctl runner, so they run everywhere): the schedule renderer's two
// shapes, install/uninstall via explicit paths, and doctor's cadence match.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCalendarSchedule(t *testing.T) {
	cases := []struct {
		d        time.Duration
		ok       bool
		firstLen int
	}{
		{6 * time.Hour, true, 4},  // 0,6,12,18
		{24 * time.Hour, true, 1}, // midnight once
		{168 * time.Hour, false, 0},
		{90 * time.Minute, false, 0},
		{5 * time.Hour, false, 0}, // not a divisor of 24h → StartInterval
		{0, false, 0},
	}
	for _, c := range cases {
		hours, ok := calendarSchedule(c.d)
		if ok != c.ok || (ok && len(hours) != c.firstLen) {
			t.Fatalf("calendarSchedule(%v) = %v/%v, want len %d/%v", c.d, hours, ok, c.firstLen, c.ok)
		}
	}
}

func TestRenderShapes(t *testing.T) {
	body, err := Render([]string{"/Applications/msgbrowse.app/Contents/MacOS/msgbrowse-desktop", "-refresh"}, 6*time.Hour, "/Users/u/Library/Logs/msgbrowse")
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	for _, want := range []string{
		"rocks.stump.msgbrowse.refresh",
		"<string>-refresh</string>",
		"<key>StartCalendarInterval</key>",
		"<key>Hour</key>\n\t\t\t<integer>18</integer>",
		"<key>StandardOutPath</key>",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("plist missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "StartInterval") {
		t.Fatal("6h must render as calendar hours, not StartInterval")
	}

	body, err = Render([]string{"/usr/local/bin/msgbrowse", "refresh"}, 168*time.Hour, "/Users/u/Library/Logs/msgbrowse")
	if err != nil {
		t.Fatal(err)
	}
	s = string(body)
	if !strings.Contains(s, "<key>StartInterval</key>\n\t<integer>604800</integer>") {
		t.Fatalf("weekly cadence must render StartInterval seconds:\n%s", s)
	}
}

// newTestManager: plist under t.TempDir, launchctl recorded, not executed.
func newTestManager(t *testing.T) (*Manager, *[]string) {
	t.Helper()
	plist := filepath.Join(t.TempDir(), "Library", "LaunchAgents", label+".plist")
	logDir := filepath.Join(t.TempDir(), "Logs")
	var calls []string
	m := NewForPaths(plist, logDir, func(name string, arg ...string) error {
		calls = append(calls, name+" "+strings.Join(arg, " "))
		return nil
	})
	return m, &calls
}

func TestEnableDisable(t *testing.T) {
	m, calls := newTestManager(t)
	if m.Installed() {
		t.Fatal("fresh path reports installed")
	}
	args := []string{"/usr/local/bin/msgbrowse", "refresh"}
	if err := m.Enable(args, 6*time.Hour); err != nil {
		t.Fatal(err)
	}
	if !m.Installed() {
		t.Fatal("not installed after Enable")
	}
	body, err := os.ReadFile(m.path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "<string>refresh</string>") {
		t.Fatal("plist does not carry the program arguments")
	}
	joined := strings.Join(*calls, "\n")
	if !strings.Contains(joined, "launchctl bootout gui/") || !strings.Contains(joined, "launchctl bootstrap gui/") {
		t.Fatalf("Enable must bootout-then-bootstrap launchd:\n%s", joined)
	}

	// Re-Enable at a new cadence rewrites the schedule in place.
	if err := m.Enable(args, 12*time.Hour); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.CadenceMatches(6 * time.Hour); err != nil || ok {
		t.Fatalf("stale cadence still matches: %v %v", ok, err)
	}
	if ok, err := m.CadenceMatches(12 * time.Hour); err != nil || !ok {
		t.Fatalf("current cadence does not match: %v %v", ok, err)
	}

	if err := m.Disable(); err != nil {
		t.Fatal(err)
	}
	if m.Installed() {
		t.Fatal("still installed after Disable")
	}
	if err := m.Disable(); err != nil {
		t.Fatalf("Disable must be idempotent: %v", err)
	}
	if ok, err := m.CadenceMatches(12 * time.Hour); err != nil || ok {
		t.Fatalf("removed registration must not match: %v %v", ok, err)
	}
}

func TestEnableRejectsGarbage(t *testing.T) {
	m, _ := newTestManager(t)
	if err := m.Enable(nil, time.Hour); err == nil {
		t.Fatal("Enable with no executable must fail")
	}
	if err := m.Enable([]string{"/bin/echo"}, 0); err == nil {
		t.Fatal("Enable with zero interval must fail")
	}
	if m.Installed() {
		t.Fatal("failed Enable must not install")
	}
}
