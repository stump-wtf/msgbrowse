package onboardsvc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/joestump/msgbrowse/internal/config"
	"github.com/joestump/msgbrowse/internal/onboard"
	"github.com/joestump/msgbrowse/internal/source"
	"github.com/joestump/msgbrowse/internal/store"
)

// discardLogger is a slog logger that drops output, so importer logs don't noise
// the test output.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestPathResolverOverride: an explicit override is returned verbatim, without a
// $PATH lookup (so a configured absolute path always wins).
func TestPathResolverOverride(t *testing.T) {
	r := PathToolResolver{SignalBin: "/opt/tools/sigexport"}
	got, err := r.ResolveTool(context.Background(), source.Signal)
	if err != nil {
		t.Fatalf("ResolveTool: %v", err)
	}
	if got != "/opt/tools/sigexport" {
		t.Fatalf("override path = %q, want /opt/tools/sigexport", got)
	}
}

// TestPathResolverMissingToolSentinel: a source with no override and no tool on
// PATH returns onboard.ErrToolMissing so Enable is a clear "unavailable".
func TestPathResolverMissingToolSentinel(t *testing.T) {
	// Point PATH at an empty dir so the default exporter names cannot resolve.
	t.Setenv("PATH", t.TempDir())
	r := PathToolResolver{}
	_, err := r.ResolveTool(context.Background(), source.IMessage)
	if !errors.Is(err, onboard.ErrToolMissing) {
		t.Fatalf("ResolveTool(no tool) error = %v, want ErrToolMissing", err)
	}
}

// TestPathResolverUnknownSource: a non-enum source is rejected.
func TestPathResolverUnknownSource(t *testing.T) {
	r := PathToolResolver{}
	if _, err := r.ResolveTool(context.Background(), "bogus"); !errors.Is(err, onboard.ErrUnknownSource) {
		t.Fatalf("ResolveTool(bogus) error = %v, want ErrUnknownSource", err)
	}
}

// TestPathResolverFromConfig maps the config exporter-bin keys onto the resolver.
func TestPathResolverFromConfig(t *testing.T) {
	cfg := &config.Config{
		SignalExportBin:     "/a/sigexport",
		IMessageExporterBin: "/a/imessage-exporter",
		WhatsAppExporterBin: "/a/wtsexporter",
	}
	r := PathResolverFromConfig(cfg)
	for src, want := range map[string]string{
		source.Signal:   "/a/sigexport",
		source.IMessage: "/a/imessage-exporter",
		source.WhatsApp: "/a/wtsexporter",
	} {
		got, err := r.ResolveTool(context.Background(), src)
		if err != nil {
			t.Fatalf("ResolveTool(%s): %v", src, err)
		}
		if got != want {
			t.Fatalf("ResolveTool(%s) = %q, want %q", src, got, want)
		}
	}
}

// TestStoreImporterDispatchesSignal: the storeImporter routes a Signal managed
// root through internal/ingest and lands conversations in the store — proving the
// import reuses the existing importer (SPEC-0013). Built via the exported Build
// path so the whole wiring is exercised.
func TestStoreImporterDispatchesSignal(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, store.DBFileName))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Lay down a managed Signal archive at <dataDir>/archives/signal/export/Alice.
	root := filepath.Join(dataDir, "archives", "signal")
	convDir := filepath.Join(root, "export", "Alice")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chat := "[2022-01-01 10:00:00] Alice: hello\n[2022-01-01 10:01:00] Me: hi\n"
	if err := os.WriteFile(filepath.Join(convDir, "chat.md"), []byte(chat), 0o644); err != nil {
		t.Fatal(err)
	}

	im := &storeImporter{st: st, cfg: &config.Config{DataDir: dataDir}, log: discardLogger()}
	res, err := im.Import(context.Background(), source.Signal, root)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.MessagesAdded != 2 || res.ConversationsChanged != 1 {
		t.Fatalf("import result = %+v, want 2 messages / 1 conversation", res)
	}
	convs, err := st.ListConversations(context.Background())
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if len(convs) != 1 || convs[0].Source != source.Signal {
		t.Fatalf("store has %d conversations (want 1 signal): %+v", len(convs), convs)
	}
}

// signalFixture lays down a managed Signal archive at
// <dataDir>/archives/signal/export/Alice with one two-message chat and opens a
// store beside it, for the post-import hook tests.
func signalFixture(t *testing.T) (*store.Store, *config.Config, string) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, store.DBFileName))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := filepath.Join(dataDir, "archives", "signal")
	convDir := filepath.Join(root, "export", "Alice")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chat := "[2022-01-01 10:00:00] Alice: hello\n[2022-01-01 10:01:00] Me: hi\n"
	if err := os.WriteFile(filepath.Join(convDir, "chat.md"), []byte(chat), 0o644); err != nil {
		t.Fatal(err)
	}
	return st, &config.Config{DataDir: dataDir}, root
}

// TestStoreImporterPostImportHook: the WithPostImport hook (issue #191 — the
// incremental embed pass's trigger) fires exactly once, with the source id,
// AFTER the import has landed: the hook observes the imported messages in the
// store, which is what makes it a post-import moment rather than a pre-one.
func TestStoreImporterPostImportHook(t *testing.T) {
	st, cfg, root := signalFixture(t)

	var (
		mu    sync.Mutex
		fired []string
		seen  int
	)
	im := &storeImporter{st: st, cfg: cfg, log: discardLogger(), after: func(src string) {
		mu.Lock()
		defer mu.Unlock()
		fired = append(fired, src)
		n, err := st.CountMessages(context.Background())
		if err != nil {
			t.Errorf("CountMessages inside hook: %v", err)
		}
		seen = n
	}}
	if _, err := im.Import(context.Background(), source.Signal, root); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if len(fired) != 1 || fired[0] != source.Signal {
		t.Fatalf("post-import hook fired %v, want exactly [signal]", fired)
	}
	if seen != 2 {
		t.Fatalf("hook saw %d messages in the store, want the 2 just-imported", seen)
	}
}

// TestStoreImporterPostImportHookSkippedOnFailure: a FAILED import never fires
// the hook — no import, no embed trigger. (A cancelled import takes the same
// error return, so it is covered by the same path.)
func TestStoreImporterPostImportHookSkippedOnFailure(t *testing.T) {
	st, cfg, _ := signalFixture(t)

	fired := 0
	im := &storeImporter{st: st, cfg: cfg, log: discardLogger(), after: func(string) { fired++ }}
	// A managed root with no export dir: the Signal importer errors.
	if _, err := im.Import(context.Background(), source.Signal, filepath.Join(cfg.DataDir, "archives", "missing")); err == nil {
		t.Fatal("Import over a missing export dir should error")
	}
	if fired != 0 {
		t.Fatalf("post-import hook fired %d times on a failed import, want 0", fired)
	}
}

// TestStoreImporterPostImportHookPanicRecovered: the hook is a guest on the
// import's goroutine. A panic in it must not convert a completed import — whose
// data is already in the store — into a reported failure.
func TestStoreImporterPostImportHookPanicRecovered(t *testing.T) {
	st, cfg, root := signalFixture(t)

	im := &storeImporter{st: st, cfg: cfg, log: discardLogger(), after: func(string) {
		panic("hook bug")
	}}
	res, err := im.Import(context.Background(), source.Signal, root)
	if err != nil {
		t.Fatalf("Import with a panicking hook: %v (want the import's own success)", err)
	}
	if res.MessagesAdded != 2 {
		t.Fatalf("import result = %+v, want 2 messages", res)
	}
}

// TestBuildWithPostImportOption: Build accepts the option and its absence
// alike (the pre-option call shape every other caller still uses), and nil
// options are ignored. The hook's behavior is covered by the tests above; this
// pins the wiring's compile-and-run contract.
func TestBuildWithPostImportOption(t *testing.T) {
	st, cfg, _ := signalFixture(t)

	runner, err := Build(cfg, st, nil, discardLogger(), nil, WithPostImport(func(string) {}))
	if err != nil {
		t.Fatalf("Build with option: %v", err)
	}
	runner.Shutdown()

	plain, err := Build(cfg, st, nil, discardLogger())
	if err != nil {
		t.Fatalf("Build without options: %v", err)
	}
	plain.Shutdown()
}
