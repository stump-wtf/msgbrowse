//go:build devicesync

// The Settings → Device sync runtime control (issue #180).
//
// Device sync used to be startable only at launch: wireDeviceSync read
// device_sync.enabled once, and the only way to turn the feature on was to edit
// the config file and relaunch the app, which is what the pairing banners told
// the user to do. This controller makes the same setting switchable from the
// Settings screen: one click persists device_sync.enabled through the config
// save-back and starts (or drains) the supervised Syncthing engine in the same
// request, exactly like the Providers one-click Enable, the launch-at-login
// toggle and the auto-refresh card before it.
//
// The controller is wired into the web server ONCE, at Start, as the pairing
// source, the status/roles monitor, the Logs event feed and the toggle, whether
// or not the engine is running. That is deliberate: web.SetPairingSource and
// web.SetSyncMonitor document that handlers read those fields without locking,
// so they may not be rewired while serving. A seam whose engine comes and goes
// behind it keeps that contract intact - the seam itself never changes, only
// what it points at, and it is what lets a pairing POST report "the engine is
// not running" as a value (web.ErrSyncNotRunning) instead of a missing wiring.
//
// Governing: ADR-0021 ("bundle + supervise"), SPEC-0014 REQ "Supervised Daemon
// Lifecycle" and REQ "App quit stops the daemon", ADR-0035 (proposed).
package embedded

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/joestump/msgbrowse/internal/config"
	"github.com/joestump/msgbrowse/internal/devices"
	"github.com/joestump/msgbrowse/internal/devsync"
	"github.com/joestump/msgbrowse/internal/onboard"
	"github.com/joestump/msgbrowse/internal/store"
	"github.com/joestump/msgbrowse/internal/web"
)

// errSyncNotStarted guards the impossible branch where startDeviceSync returns
// no stack and no error. With the flag forced on in the copy it is handed, that
// cannot happen; if it ever did, Enable must not report success with nothing
// running.
var errSyncNotStarted = errors.New("device sync: engine did not start")

// deviceSyncController is the desktop shell's device-sync runtime control and
// the stable device-sync seam the web server holds for the whole session. It
// satisfies web.PairingSource, web.SyncMonitor and web.DeviceSyncToggler, plus
// the embedded server's deviceSyncHandle (Drain).
type deviceSyncController struct {
	appCtx     context.Context
	cfg        *config.Config
	store      *store.Store
	runner     *onboard.Runner
	log        *slog.Logger
	configPath func() (string, error)

	// mu guards the live stack. It is held across a stop's drain so no pairing
	// or status call can reach an engine that is on its way out.
	mu     sync.Mutex
	stack  *deviceSync
	cancel context.CancelFunc
	// notes is the event feed of the most recent stack, kept after a stop so
	// the Logs page still carries why an engine failed after the toggle put it
	// back to Off.
	notes *devsync.Notes
}

// newDeviceSyncController builds the seam; it starts nothing. startLocked (via
// Enable, or wireDeviceSync at launch) is what brings an engine up.
func newDeviceSyncController(ctx context.Context, cfg *config.Config, st *store.Store, runner *onboard.Runner, log *slog.Logger, configPath func() (string, error)) *deviceSyncController {
	return &deviceSyncController{appCtx: ctx, cfg: cfg, store: st, runner: runner, log: log, configPath: configPath}
}

// Enabled reports whether the sync engine is running NOW, which is what the
// Settings card shows. The config file is not consulted: after a start that
// failed (no engine binary, a refused bind) the honest answer is Off, and the
// Enable control then offers a retry instead of a button that appears already
// done.
func (c *deviceSyncController) Enabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stack != nil
}

// Enable turns device sync on from the Settings screen: persist
// device_sync.enabled, then start the supervised engine. Idempotent - an
// already-running engine is a success, not an error.
func (c *deviceSyncController) Enable() error { return c.set(true) }

// Disable stops the engine (supervised child drained, folder-watch workers
// joined) and persists device_sync.enabled = false. Idempotent.
func (c *deviceSyncController) Disable() error { return c.set(false) }

// set is the whole save for both directions. The config file is written first
// and the runtime follows, the order the LLM, Backups and auto-refresh
// save-backs use: if the engine cannot start, the setting the user asked for is
// still on disk and the next launch retries it, while this session keeps
// running without sync and says so in the banner and Logs. The reverse order
// would leave the file disagreeing with the app until the next relaunch.
func (c *deviceSyncController) set(want bool) error {
	path, err := c.configPath()
	if err != nil {
		return err
	}
	if err := config.SaveDeviceSync(path, want); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !want {
		c.stopLocked()
		return nil
	}
	return c.startLocked()
}

// start brings the engine up for a launch-time start (wireDeviceSync), where
// the config file already said device sync is on and nothing is being persisted.
// A runtime switch from the Settings screen goes through Enable instead.
func (c *deviceSyncController) start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.startLocked()
}

// startLocked brings up the engine under a context the controller owns, so a
// Disable can stop it without touching the app's lifetime context. The config is
// passed as a copy with the flag forced on: startDeviceSync returns (nil, nil)
// for a disabled config, and mutating the shared *config.Config while requests
// are being served would be a data race.
func (c *deviceSyncController) startLocked() error {
	if c.stack != nil {
		return nil
	}
	// A toggle that races the app's own shutdown must not spawn a child the
	// drain has already finished waiting for.
	if err := c.appCtx.Err(); err != nil {
		return err
	}
	cfg := *c.cfg
	cfg.DeviceSync.Enabled = true
	sctx, cancel := context.WithCancel(c.appCtx)
	stack, err := startDeviceSync(sctx, &cfg, c.store, c.runner, c.log)
	if err != nil {
		cancel()
		return err
	}
	if stack == nil {
		cancel()
		return errSyncNotStarted
	}
	c.stack, c.cancel, c.notes = stack, cancel, stack.Notes
	return nil
}

// stopLocked drains the running stack, if any. The fields are cleared before
// waiting so a concurrent Enabled() cannot report a stopping engine as up.
func (c *deviceSyncController) stopLocked() {
	if c.stack == nil {
		return
	}
	stack, cancel := c.stack, c.cancel
	c.stack, c.cancel = nil, nil
	cancel()
	stack.Drain()
}

// Drain implements deviceSyncHandle: embedded.Close calls it after the app's
// context is already cancelled, so an engine still running at quit is stopped
// and waited for (SPEC-0014 REQ "App quit stops the daemon").
func (c *deviceSyncController) Drain() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked()
}

// manager returns the live stack's pairing/status source, or nil when no engine
// is running.
func (c *deviceSyncController) manager() *devsync.Manager {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stack == nil {
		return nil
	}
	return c.stack.Manager
}

// ActivePairing reports this node's pairing payload, or ok=false while no
// engine is running. That is what keeps the QR section out of a page whose
// engine is off, exactly as before the control existed.
func (c *deviceSyncController) ActivePairing(ctx context.Context) (*devices.SyncPayload, bool) {
	m := c.manager()
	if m == nil {
		return nil, false
	}
	return m.ActivePairing(ctx)
}

// Pair pairs this node with another, or reports web.ErrSyncNotRunning when the
// engine is off.
func (c *deviceSyncController) Pair(ctx context.Context, code string) (devices.SyncPeer, error) {
	m := c.manager()
	if m == nil {
		return devices.SyncPeer{}, web.ErrSyncNotRunning
	}
	return m.Pair(ctx, code)
}

// Unpair severs a paired peer, or reports web.ErrSyncNotRunning when the engine
// is off (the same answer a build with no pairing source gave, so an unpair
// against a stopped engine mutates nothing).
func (c *deviceSyncController) Unpair(ctx context.Context, deviceID string) (devices.SyncPeer, error) {
	m := c.manager()
	if m == nil {
		return devices.SyncPeer{}, web.ErrSyncNotRunning
	}
	return m.Unpair(ctx, deviceID)
}

// Peers lists the paired-device registry; nothing is listed while the engine is
// off, because the pairing section that renders the list is not rendered.
func (c *deviceSyncController) Peers(ctx context.Context) ([]devices.SyncPeer, error) {
	m := c.manager()
	if m == nil {
		return nil, nil
	}
	return m.Peers(ctx)
}

// Status reports a down engine (Running=false, never an error) while stopped, so
// the status surfaces read "not running" instead of "unreadable".
func (c *deviceSyncController) Status(ctx context.Context) (*devsync.Status, error) {
	m := c.manager()
	if m == nil {
		return &devsync.Status{}, nil
	}
	return m.Status(ctx)
}

// ReplicaSources reports no replicas while the engine is off: with sync stopped
// this node is importing everything itself, which is the truth the Providers
// cards' conflict guard needs.
func (c *deviceSyncController) ReplicaSources(ctx context.Context) (map[string]devsync.ReplicaOf, error) {
	m := c.manager()
	if m == nil {
		return nil, nil
	}
	return m.ReplicaSources(ctx)
}

// notesSnapshot backs web.SetSyncNotes. It keeps answering after a Disable so
// the engine's last events remain readable in Logs.
func (c *deviceSyncController) notesSnapshot() []devsync.Note {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.notes == nil {
		return nil
	}
	return c.notes.Snapshot()
}
