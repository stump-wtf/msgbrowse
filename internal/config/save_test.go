package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	yaml "go.yaml.in/yaml/v3"
)

// TestSaveLLMCreatesMinimalFile: with no config file present, SaveLLM creates
// one containing ONLY the llm block with the four user-editable keys (Option A
// includes api_key) — never a dump of the full default config.
func TestSaveLLMCreatesMinimalFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.yaml")
	if err := SaveLLM(path, "http://127.0.0.1:11434/v1", "nomic-embed-text", "llama3", "sk-abc123"); err != nil {
		t.Fatalf("SaveLLM: %v", err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse back: %v", err)
	}
	if len(doc) != 1 {
		t.Errorf("fresh file has %d top-level keys, want just llm: %v", len(doc), doc)
	}
	llmBlock, _ := doc["llm"].(map[string]any)
	if llmBlock == nil {
		t.Fatalf("no llm block in %s", b)
	}
	if len(llmBlock) != 4 {
		t.Errorf("llm block has %d keys, want exactly 4: %v", len(llmBlock), llmBlock)
	}
	if llmBlock["base_url"] != "http://127.0.0.1:11434/v1" ||
		llmBlock["embed_model"] != "nomic-embed-text" ||
		llmBlock["chat_model"] != "llama3" ||
		llmBlock["api_key"] != "sk-abc123" {
		t.Errorf("llm block = %v", llmBlock)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("config file mode = %o, want 600", perm)
		}
	}
}

// TestSaveLLMPreservesUnrelatedKeys is the surgical-merge contract: only the
// managed llm.* keys change; every unrelated key — top-level and inside the
// llm block — round-trips unchanged. The caller preserves an existing api_key
// by passing it back (the web handler does this for a blank field), so here we
// pass the pre-existing key through and confirm it survives.
func TestSaveLLMPreservesUnrelatedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	existing := "" +
		"data_dir: /var/lib/msgbrowse\n" +
		"listen_addr: 127.0.0.1:9999\n" +
		"llm:\n" +
		"  base_url: http://old.invalid/v1\n" +
		"  api_key: synthetic-placeholder\n" +
		"  max_concurrency: 7\n" +
		"journal:\n" +
		"  digest_enabled: false\n"
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	// Empty embed model is allowed and means semantic search off. The caller
	// passes the pre-existing key back to preserve it (blank-field semantics).
	if err := SaveLLM(path, "https://llm.example/v1", "", "facts-model", "synthetic-placeholder"); err != nil {
		t.Fatalf("SaveLLM: %v", err)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse back: %v", err)
	}

	if doc["data_dir"] != "/var/lib/msgbrowse" || doc["listen_addr"] != "127.0.0.1:9999" {
		t.Errorf("unrelated top-level keys not preserved: %v", doc)
	}
	journal, _ := doc["journal"].(map[string]any)
	if journal == nil || journal["digest_enabled"] != false {
		t.Errorf("journal block not preserved: %v", doc["journal"])
	}
	llmBlock, _ := doc["llm"].(map[string]any)
	if llmBlock == nil {
		t.Fatalf("llm block missing: %s", b)
	}
	if llmBlock["base_url"] != "https://llm.example/v1" || llmBlock["embed_model"] != "" || llmBlock["chat_model"] != "facts-model" {
		t.Errorf("llm keys not updated: %v", llmBlock)
	}
	// Pre-existing keys INSIDE the llm block survive too.
	if llmBlock["api_key"] != "synthetic-placeholder" {
		t.Errorf("pre-existing llm.api_key not preserved: %v", llmBlock["api_key"])
	}
	if llmBlock["max_concurrency"] != 7 {
		t.Errorf("pre-existing llm.max_concurrency not preserved: %v", llmBlock["max_concurrency"])
	}
}

// TestSaveLLMRoundTripsThroughLoad: a saved file loads back through the real
// config loader with the saved values effective — including the empty embed
// model overriding the built-in default (semantic search off).
func TestSaveLLMRoundTripsThroughLoad(t *testing.T) {
	// Neutralize env vars that would override the saved file's values.
	t.Setenv("MSGBROWSE_LLM_BASE_URL", "")
	t.Setenv("MSGBROWSE_LLM_CHAT_MODEL", "")
	t.Setenv("MSGBROWSE_LLM_EMBED_MODEL", "")
	t.Setenv("MSGBROWSE_LLM_API_KEY", "")

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := SaveLLM(path, "http://127.0.0.1:8080/v1", "", "my-chat", ""); err != nil {
		t.Fatalf("SaveLLM: %v", err)
	}
	v, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg, err := Unmarshal(v)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if cfg.LLM.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Errorf("BaseURL = %q", cfg.LLM.BaseURL)
	}
	if cfg.LLM.EmbedModel != "" {
		t.Errorf("EmbedModel = %q, want empty (explicitly saved empty must beat the default)", cfg.LLM.EmbedModel)
	}
	if cfg.LLM.ChatModel != "my-chat" {
		t.Errorf("ChatModel = %q", cfg.LLM.ChatModel)
	}
	// Untouched keys keep their defaults — the file froze nothing else.
	if cfg.LLM.MaxConcurrency != 4 {
		t.Errorf("MaxConcurrency = %d, want default 4", cfg.LLM.MaxConcurrency)
	}
	// And the loader recorded which file it read (the save-back target).
	if cfg.SourceFile != path {
		t.Errorf("SourceFile = %q, want %q", cfg.SourceFile, path)
	}
}

// TestSaveLLMRejectsMalformedExisting: a file that is not YAML is an error,
// not a silent overwrite.
func TestSaveLLMRejectsMalformedExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{not yaml: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	err := SaveLLM(path, "http://x.invalid/v1", "e", "c", "")
	if err == nil {
		t.Fatal("SaveLLM should refuse to overwrite a file it cannot parse")
	}
	if !strings.Contains(err.Error(), "parse existing config") {
		t.Errorf("error = %v, want a parse error", err)
	}
	// The malformed original is untouched.
	b, _ := os.ReadFile(path)
	if string(b) != "{not yaml: [" {
		t.Errorf("original file was modified: %q", b)
	}
}

// TestSaveBackupsRoundTrip (issue #300): SaveBackups creates a minimal file
// on first save, merges surgically into an existing one, and round-trips
// unrelated keys verbatim.
func TestSaveBackupsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := SaveBackups(path, "/srv/backups", RetentionConfig{Daily: 7, Monthly: 6}); err != nil {
		t.Fatalf("SaveBackups: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse back: %v", err)
	}
	if len(doc) != 1 {
		t.Errorf("fresh file has %d top-level keys, want just backups: %v", len(doc), doc)
	}
	blk, _ := doc["backups"].(map[string]any)
	if blk == nil {
		t.Fatalf("no backups block in %s", b)
	}
	if blk["dir"] != "/srv/backups" {
		t.Errorf("dir = %v, want /srv/backups", blk["dir"])
	}
	ret, _ := blk["retention"].(map[string]any)
	if ret == nil || ret["daily"] != 7 || ret["monthly"] != 6 {
		t.Errorf("retention = %v, want daily 7 monthly 6", ret)
	}

	// Second save: unrelated keys round-trip, backups keys update.
	if err := SaveBackups(path, "", DefaultRetention); err != nil {
		t.Fatalf("SaveBackups 2: %v", err)
	}
	b, _ = os.ReadFile(path)
	doc = map[string]any{}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse back 2: %v", err)
	}
	blk, _ = doc["backups"].(map[string]any)
	if blk == nil || blk["dir"] != "" {
		t.Errorf("second save dir = %v, want empty (default)", blk)
	}
	ret, _ = blk["retention"].(map[string]any)
	if ret == nil || ret["yearly"] != 2 {
		t.Errorf("second save retention = %v, want yearly 2", ret)
	}
}

// TestSaveAutoRefreshRoundTrip (issue #144): the Settings cadence save writes
// only providers.refresh_interval, creates a minimal file when absent, and
// round-trips every unrelated key — including an existing providers block's
// siblings.
func TestSaveAutoRefreshRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("llm:\n  base_url: http://x/v1\nproviders:\n  refresh_interval: \"2h\"\n  other_key: keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveAutoRefresh(path, 12*time.Hour); err != nil {
		t.Fatalf("SaveAutoRefresh: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	llmBlk, _ := doc["llm"].(map[string]any)
	if llmBlk == nil || llmBlk["base_url"] != "http://x/v1" {
		t.Errorf("llm block lost: %v", doc)
	}
	p, _ := doc["providers"].(map[string]any)
	if p == nil || p["refresh_interval"] != "12h0m0s" || p["other_key"] != "keep" {
		t.Errorf("providers = %v, want refresh_interval 12h0m0s + other_key kept", p)
	}

	// Fresh file: only the providers block.
	fresh := filepath.Join(t.TempDir(), "nested", "config.yaml")
	if err := SaveAutoRefresh(fresh, 0); err != nil {
		t.Fatalf("SaveAutoRefresh fresh: %v", err)
	}
	b, _ = os.ReadFile(fresh)
	doc = map[string]any{}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc) != 1 {
		t.Errorf("fresh file keys = %v, want providers only", doc)
	}
	p, _ = doc["providers"].(map[string]any)
	if p == nil || p["refresh_interval"] != "0s" {
		t.Errorf("fresh providers = %v, want refresh_interval 0s", p)
	}

	// And it round-trips through Load the way the scheduler reads it.
	if err := SaveAutoRefresh(path, 6*time.Hour); err != nil {
		t.Fatal(err)
	}
	v, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg, err := Unmarshal(v)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if cfg.Providers.RefreshInterval != 6*time.Hour {
		t.Errorf("loaded interval = %v, want 6h", cfg.Providers.RefreshInterval)
	}
}

// TestSaveDeviceSyncRoundTrip (issue #180): the Settings Enable control
// persists only device_sync.enabled. An existing engine path, listener address
// or device name must survive the toggle untouched, since silently resetting
// them would be a worse config than the one the user wrote by hand.
func TestSaveDeviceSyncRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	seed := "llm:\n  base_url: http://x/v1\ndevice_sync:\n  enabled: false\n  syncthing_bin: /opt/syncthing/syncthing\n  listen_addr: \"0.0.0.0:8384\"\n  device_name: kitchen-mac\n"
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveDeviceSync(path, true); err != nil {
		t.Fatalf("SaveDeviceSync: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	llmBlk, _ := doc["llm"].(map[string]any)
	if llmBlk == nil || llmBlk["base_url"] != "http://x/v1" {
		t.Errorf("llm block lost: %v", doc)
	}
	ds, _ := doc["device_sync"].(map[string]any)
	if ds == nil || ds["enabled"] != true {
		t.Fatalf("device_sync = %v, want enabled true", ds)
	}
	if ds["syncthing_bin"] != "/opt/syncthing/syncthing" || ds["listen_addr"] != "0.0.0.0:8384" || ds["device_name"] != "kitchen-mac" {
		t.Errorf("device_sync siblings changed: %v", ds)
	}

	// Turning it back off rewrites only the one key.
	if err := SaveDeviceSync(path, false); err != nil {
		t.Fatalf("SaveDeviceSync off: %v", err)
	}
	b, _ = os.ReadFile(path)
	doc = map[string]any{}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	ds, _ = doc["device_sync"].(map[string]any)
	if ds == nil || ds["enabled"] != false || ds["device_name"] != "kitchen-mac" {
		t.Errorf("after off: device_sync = %v", ds)
	}

	// A fresh file gets only the device_sync block, and it round-trips through
	// Load the way the shell reads it at startup.
	fresh := filepath.Join(t.TempDir(), "nested", "config.yaml")
	if err := SaveDeviceSync(fresh, true); err != nil {
		t.Fatalf("SaveDeviceSync fresh: %v", err)
	}
	b, _ = os.ReadFile(fresh)
	doc = map[string]any{}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc) != 1 {
		t.Errorf("fresh file keys = %v, want device_sync only", doc)
	}
	v, err := Load(fresh)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg, err := Unmarshal(v)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !cfg.DeviceSync.Enabled {
		t.Error("loaded config has device sync disabled, want enabled")
	}
}

// TestSaveDeviceSyncRejectsMalformedExisting matches the other save-backs: an
// unparseable file is never overwritten by a toggle.
func TestSaveDeviceSyncRejectsMalformedExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{not yaml: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveDeviceSync(path, true); err == nil {
		t.Fatal("SaveDeviceSync accepted a malformed config file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "{not yaml: [" {
		t.Errorf("original file was modified: %q", b)
	}
}
