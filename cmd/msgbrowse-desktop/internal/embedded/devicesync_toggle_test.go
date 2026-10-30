//go:build devicesync

// Headless tests for the Settings → Device sync runtime control (issue #180):
// what the seam answers while no engine runs, that a toggle persists the setting
// and only then touches the runtime, that a failed start leaves the control
// retryable instead of claiming success, and that wiring registers the route a
// release build has no reason to answer.
//
// The successful engine start itself is proven by internal/syncthing's suite
// against a fake daemon and by startDeviceSync's own tests; these cover the
// control around it without needing a Syncthing binary on PATH.
//
// Governing: ADR-0021, SPEC-0014 REQ "Supervised Daemon Lifecycle",
// ADR-0035 (proposed).
package embedded

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joestump/msgbrowse/internal/config"
	"github.com/joestump/msgbrowse/internal/store"
	"github.com/joestump/msgbrowse/internal/syncthing"
	"github.com/joestump/msgbrowse/internal/web"
)

// missingEnginePATH points PATH at an empty dir so the non-bundled resolution
// path (config key, then $PATH) fails deterministically: startDeviceSync
// returns before it touches the store, so a control test needs neither a
// Syncthing binary nor a database.
func missingEnginePATH(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	cfg := testConfig(t)
	cfg.DeviceSync = config.DeviceSyncConfig{Enabled: false, SyncthingBin: "", ListenAddr: "127.0.0.1:0"}
	return cfg
}

func newController(cfg *config.Config, configPath func() (string, error)) *deviceSyncController {
	return newDeviceSyncController(context.Background(), cfg, nil, nil, testLogger(), configPath)
}

// TestDeviceSyncControllerAnswersWhileStopped: with no engine running the seam
// still answers every surface honestly, which is what lets it be wired once at
// launch instead of rewired per toggle.
func TestDeviceSyncControllerAnswersWhileStopped(t *testing.T) {
	c := newController(missingEnginePATH(t), nil)
	if c.Enabled() {
		t.Fatal("controller reports device sync on with no engine")
	}
	if _, ok := c.ActivePairing(context.Background()); ok {
		t.Error("ActivePairing reported a payload with no engine")
	}
	if _, err := c.Pair(context.Background(), "MSGB2.whatever"); !errors.Is(err, web.ErrSyncNotRunning) {
		t.Errorf("Pair = %v, want web.ErrSyncNotRunning", err)
	}
	if _, err := c.Unpair(context.Background(), "XW4UY46LGWIFL5GFPWPGDBAB6NXQMMOT"); !errors.Is(err, web.ErrSyncNotRunning) {
		t.Errorf("Unpair = %v, want web.ErrSyncNotRunning", err)
	}
	if peers, err := c.Peers(context.Background()); err != nil || peers != nil {
		t.Errorf("Peers = %v, %v, want no peers and no error", peers, err)
	}
	st, err := c.Status(context.Background())
	if err != nil || st == nil || st.Running {
		t.Errorf("Status = %+v, %v, want a down snapshot and no error", st, err)
	}
	if reps, err := c.ReplicaSources(context.Background()); err != nil || len(reps) != 0 {
		t.Errorf("ReplicaSources = %v, %v, want empty and no error", reps, err)
	}
	if notes := c.notesSnapshot(); notes != nil {
		t.Errorf("notesSnapshot = %v, want nothing before an engine has run", notes)
	}
	c.Drain() // Close calls it whether or not anything started
}

// TestDeviceSyncControllerEnablePersistsBeforeStarting: a toggle writes
// device_sync.enabled first and starts the engine after, so a failed start (no
// engine binary here) leaves the setting the user asked for, an honest Off in
// the UI, and a retry that goes through the same path.
func TestDeviceSyncControllerEnablePersistsBeforeStarting(t *testing.T) {
	cfg := missingEnginePATH(t)
	path := filepath.Join(cfg.DataDir, "config.yaml")
	c := newController(cfg, func() (string, error) { return path, nil })

	err := c.Enable()
	if !errors.Is(err, syncthing.ErrBinaryNotFound) {
		t.Fatalf("Enable = %v, want a missing-engine error", err)
	}
	if c.Enabled() {
		t.Error("controller claims device sync is on after a failed start")
	}
	b, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatalf("read config: %v", rerr)
	}
	if !strings.Contains(string(b), "enabled: true") {
		t.Errorf("config not persisted before the start: %s", b)
	}
	// The retry is a plain Enable again: idempotent in intent, and it re-runs
	// the start rather than reporting an earlier success.
	if err := c.Enable(); err == nil {
		t.Error("second Enable reported success with no engine installed")
	}
	if _, err := os.ReadFile(path); err != nil {
		t.Errorf("retry lost the config: %v", err)
	}
}

// TestDeviceSyncControllerDisablePersistsAndIsIdempotent: turning it off while
// nothing runs is not an error (the card must not fail on a double click), and
// it still records the choice for the next launch.
func TestDeviceSyncControllerDisablePersistsAndIsIdempotent(t *testing.T) {
	cfg := missingEnginePATH(t)
	path := filepath.Join(cfg.DataDir, "config.yaml")
	c := newController(cfg, func() (string, error) { return path, nil })

	for i := 0; i < 2; i++ {
		if err := c.Disable(); err != nil {
			t.Fatalf("Disable #%d: %v", i+1, err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(b), "enabled: false") {
		t.Errorf("config after disable: %s", b)
	}
}

// TestDeviceSyncControllerConfigPathErrorLeavesRuntimeAlone: when the config
// file cannot even be resolved, nothing is started and nothing is written.
func TestDeviceSyncControllerConfigPathErrorLeavesRuntimeAlone(t *testing.T) {
	c := newController(missingEnginePATH(t), func() (string, error) {
		return "", errors.New("no user config dir")
	})
	if err := c.Enable(); err == nil {
		t.Fatal("Enable succeeded with an unresolvable config path")
	}
	if c.Enabled() {
		t.Error("Enable reached the runtime despite the path error")
	}
}

// TestWireDeviceSyncRegistersTheToggle: the tagged build wires the control, so
// the settings route exists and answers (403 on a tokenless POST, not 404) even
// while device sync is off, which is exactly when the button is shown.
func TestWireDeviceSyncRegistersTheToggle(t *testing.T) {
	cfg := missingEnginePATH(t)
	st, err := store.Open(filepath.Join(cfg.DataDir, store.DBFileName))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv, err := web.NewServer(st, cfg, testLogger())
	if err != nil {
		t.Fatalf("web server: %v", err)
	}
	srv.SetDeviceSyncFeature(deviceSyncCompiledIn)
	handle, err := wireDeviceSync(context.Background(), srv, cfg, st, nil, testLogger(),
		func() (string, error) { return filepath.Join(cfg.DataDir, "config.yaml"), nil })
	if err != nil {
		t.Fatalf("wireDeviceSync: %v", err)
	}
	if handle == nil {
		t.Fatal("wireDeviceSync returned no handle with the feature compiled in")
	}
	toggler, ok := handle.(web.DeviceSyncToggler)
	if !ok {
		t.Fatal("the wired handle is not a web.DeviceSyncToggler")
	}
	if toggler.Enabled() {
		t.Error("device sync started with the setting off")
	}

	req := httptest.NewRequest(http.MethodPost, "/settings/devicesync", strings.NewReader("enabled=on"))
	req.Host = "127.0.0.1:0"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Fatal("POST /settings/devicesync is not registered in the tagged build")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tokenless toggle = %d, want 403 from the privileged gate", rec.Code)
	}
	if toggler.Enabled() {
		t.Error("the rejected POST reached the runtime")
	}
	handle.Drain()
}

// TestDeviceSyncControllerRefusesStartWhileShuttingDown: a toggle that races the
// app's own quit saves the setting but never spawns a child nobody will drain.
func TestDeviceSyncControllerRefusesStartWhileShuttingDown(t *testing.T) {
	cfg := missingEnginePATH(t)
	path := filepath.Join(cfg.DataDir, "config.yaml")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := newDeviceSyncController(ctx, cfg, nil, nil, testLogger(), func() (string, error) { return path, nil })

	if err := c.Enable(); err == nil {
		t.Fatal("Enable succeeded while the app was shutting down")
	}
	if c.Enabled() {
		t.Error("an engine was started during shutdown")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(b), "enabled: true") {
		t.Errorf("the requested setting was not recorded: %s", b)
	}
	c.Drain()
}
