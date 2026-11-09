package imessage

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joestump/msgbrowse/internal/archivepath"
	"github.com/joestump/msgbrowse/internal/store"
)

// writeChat writes one conversation file: blocks joined by the blank line the
// exporter puts between messages.
func writeChat(t *testing.T, path string, blocks ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Join(blocks, "\n\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// block renders one message block in the exporter's txt shape.
func block(ts, sender, body string) string {
	return ts + "\n" + sender + "\n" + body
}

func runArchive(t *testing.T, st *store.Store, root string, full bool, at time.Time) store.IngestRun {
	t.Helper()
	run, err := Run(context.Background(), st, Options{
		ArchiveRoot: root,
		Full:        full,
		Now:         func() time.Time { return at },
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("import %s: %v", root, err)
	}
	return run
}

// TestNestedYearBlocks covers the shape issue #573 asks for: the same chat in
// archive/2024 and archive/2025 is ONE conversation holding the union of both
// files, with a message the two files repeat stored once.
func TestNestedYearBlocks(t *testing.T) {
	root := t.TempDir()
	writeChat(t, filepath.Join(root, "2024", "Alice.txt"),
		block("Jan 2, 2024 10:00:00 AM", "Alice", "happy new year"),
		block("Dec 30, 2024 5:00:00 PM", "Me", "see you at midnight"))
	writeChat(t, filepath.Join(root, "2025", "Alice.txt"),
		block("Dec 30, 2024 5:00:00 PM", "Me", "see you at midnight"), // the overlap the user re-exported
		block("Jan 1, 2025 9:00:00 AM", "Alice", "happy new year again"))
	writeChat(t, filepath.Join(root, "2025", "Bob.txt"),
		block("Feb 1, 2025 11:00:00 AM", "Bob", "ping"))

	st := newStore(t)
	run := runArchive(t, st, root, false, time.Unix(1700000000, 0))

	if run.ConversationsScanned != 2 {
		t.Errorf("scanned = %d, want 2 conversations (3 files)", run.ConversationsScanned)
	}
	if run.ConversationsChanged != 2 {
		t.Errorf("changed = %d, want 2 conversations", run.ConversationsChanged)
	}
	if n := scalar(t, st, `SELECT count(*) FROM conversations WHERE source='imessage'`); n != 2 {
		t.Errorf("conversations = %d, want 2 (one per chat name)", n)
	}
	if n := scalar(t, st, `SELECT count(*) FROM messages`); n != 4 {
		t.Errorf("messages = %d, want 4 (union, overlap stored once)", n)
	}
	if n := scalar(t, st, `SELECT count(*) FROM messages WHERE body='see you at midnight'`); n != 1 {
		t.Errorf("overlapping message stored %d times, want 1", n)
	}

	// Chronological across the year boundary.
	rows, err := st.DB().Query(`SELECT body FROM messages m JOIN conversations c ON c.id = m.conversation_id WHERE c.name='Alice' ORDER BY m.ts_unix, m.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			t.Fatal(err)
		}
		got = append(got, b)
	}
	want := []string{"happy new year", "see you at midnight", "happy new year again"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("Alice reads %v, want %v", got, want)
	}

	// Incremental state is kept per file, so a year is never mistaken for
	// another year of the same chat.
	if n := scalar(t, st, `SELECT count(*) FROM ingest_state`); n != 3 {
		t.Errorf("ingest_state rows = %d, want one per file", n)
	}

	// A second run over the same tree adds nothing.
	again := runArchive(t, st, root, false, time.Unix(1700003600, 0))
	if again.ConversationsChanged != 0 {
		t.Errorf("re-import changed %d conversations, want 0", again.ConversationsChanged)
	}
	if n := scalar(t, st, `SELECT count(*) FROM messages`); n != 4 {
		t.Errorf("messages after re-import = %d, want 4", n)
	}
}

// TestNestedNewYearAddsOnlyThatYear is the reporter's workflow: import, drop a
// new year folder in, import again, and get just the new year.
func TestNestedNewYearAddsOnlyThatYear(t *testing.T) {
	root := t.TempDir()
	writeChat(t, filepath.Join(root, "2024", "Alice.txt"),
		block("Jan 2, 2024 10:00:00 AM", "Alice", "one"),
		block("Dec 30, 2024 5:00:00 PM", "Me", "two"))

	st := newStore(t)
	if run := runArchive(t, st, root, false, time.Unix(1700000000, 0)); run.MessagesAdded != 2 {
		t.Fatalf("first import added %d, want 2", run.MessagesAdded)
	}

	writeChat(t, filepath.Join(root, "2025", "Alice.txt"),
		block("Jan 1, 2025 9:00:00 AM", "Alice", "three"))
	run := runArchive(t, st, root, false, time.Unix(1700003600, 0))

	if run.ConversationsChanged != 1 {
		t.Errorf("changed = %d, want 1", run.ConversationsChanged)
	}
	if n := scalar(t, st, `SELECT count(*) FROM messages`); n != 3 {
		t.Errorf("messages = %d, want 3 after adding 2025", n)
	}
	// The 2024 history is still there — a later file must not replace it.
	if n := scalar(t, st, `SELECT count(*) FROM messages WHERE body IN ('one','two')`); n != 2 {
		t.Errorf("2024 messages = %d, want both kept", n)
	}
}

// TestNestedUnchangedFastPath confirms the (mtime, size) fast path works for
// nested files: an untouched tree is skipped without reading any of it.
func TestNestedUnchangedFastPath(t *testing.T) {
	root := t.TempDir()
	writeChat(t, filepath.Join(root, "2024", "Alice.txt"), block("Jan 2, 2024 10:00:00 AM", "Alice", "one"))
	writeChat(t, filepath.Join(root, "year", "Bob.txt"), block("Mar 3, 2024 1:00:00 PM", "Bob", "two"))

	st := newStore(t)
	runArchive(t, st, root, false, time.Unix(1700000000, 0))

	// Same bytes, new mtime: the content-hash check keeps it a no-op, and the
	// bookkeeping is refreshed so the next run takes the (mtime, size) path.
	now := time.Now().Add(1 * time.Hour)
	for _, p := range []string{filepath.Join(root, "2024", "Alice.txt"), filepath.Join(root, "year", "Bob.txt")} {
		if err := os.Chtimes(p, now, now); err != nil {
			t.Fatal(err)
		}
	}
	run := runArchive(t, st, root, false, time.Unix(1700003600, 0))
	if run.ConversationsChanged != 0 {
		t.Errorf("changed = %d, want 0 for touched-but-unchanged files", run.ConversationsChanged)
	}

	// --full re-parses the whole tree.
	full := runArchive(t, st, root, true, time.Unix(1700007200, 0))
	if full.ConversationsChanged != 2 {
		t.Errorf("--full changed = %d, want 2", full.ConversationsChanged)
	}
}

// TestNestedAttachmentsResolveUnderTheirFolder is why the importer rebases
// relative attachment paths: the exporter writes media beside each year's text,
// while the path line inside the file still reads "attachments/…".
func TestNestedAttachmentsResolveUnderTheirFolder(t *testing.T) {
	root := t.TempDir()
	media := filepath.Join(root, "2025", "attachments", "AB", "CD")
	if err := os.MkdirAll(media, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, "photo.jpeg"), []byte("jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeChat(t, filepath.Join(root, "2025", "Alice.txt"),
		block("Jan 1, 2025 9:00:00 AM", "Alice", "look\nattachments/AB/CD/photo.jpeg"))

	st := newStore(t)
	runArchive(t, st, root, false, time.Unix(1700000000, 0))

	var rel string
	if err := st.DB().QueryRow(`SELECT rel_path FROM attachments`).Scan(&rel); err != nil {
		t.Fatal(err)
	}
	if want := "2025/attachments/AB/CD/photo.jpeg"; rel != want {
		t.Fatalf("rel_path = %q, want %q", rel, want)
	}
	got, ok := archivepath.Resolve("imessage", archivepath.Roots{IMessage: root}, "Alice", rel)
	if !ok {
		t.Fatalf("attachment %q does not resolve from the archive root", rel)
	}
	if _, err := os.Stat(got); err != nil {
		t.Errorf("resolved attachment %q: %v", got, err)
	}
}

// TestNestedArchivePrunesDeletedYear keeps a removed folder from making the
// conversation look changed forever: its rows go, and the run after the rebuild
// is a no-op.
func TestNestedArchivePrunesDeletedYear(t *testing.T) {
	root := t.TempDir()
	writeChat(t, filepath.Join(root, "2024", "Alice.txt"), block("Jan 2, 2024 10:00:00 AM", "Alice", "one"))
	writeChat(t, filepath.Join(root, "2025", "Alice.txt"), block("Jan 1, 2025 9:00:00 AM", "Alice", "two"))

	st := newStore(t)
	runArchive(t, st, root, false, time.Unix(1700000000, 0))

	if err := os.RemoveAll(filepath.Join(root, "2025")); err != nil {
		t.Fatal(err)
	}
	runArchive(t, st, root, false, time.Unix(1700003600, 0))
	if n := scalar(t, st, `SELECT count(*) FROM messages`); n != 1 {
		t.Errorf("messages = %d, want the 2024 one only", n)
	}
	if n := scalar(t, st, `SELECT count(*) FROM ingest_state`); n != 1 {
		t.Errorf("ingest_state rows = %d, want the deleted file forgotten", n)
	}
	if again := runArchive(t, st, root, false, time.Unix(1700007200, 0)); again.ConversationsChanged != 0 {
		t.Errorf("changed = %d, want 0 once the deleted year is forgotten", again.ConversationsChanged)
	}
}

// TestDiscoverySkipsAttachmentsSymlinksAndHidden pins what discovery refuses to
// import: media folders, dot-directories, and anything reachable only through a
// symlink out of the archive.
func TestDiscoverySkipsAttachmentsSymlinksAndHidden(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	writeChat(t, filepath.Join(outside, "Escape.txt"), block("Jan 2, 2024 10:00:00 AM", "X", "outside"))
	writeChat(t, filepath.Join(root, "2024", "Alice.txt"), block("Jan 2, 2024 10:00:00 AM", "Alice", "one"))
	writeChat(t, filepath.Join(root, "2024", "attachments", "AB", "CD", "note.txt"), "not a chat")
	if err := os.MkdirAll(filepath.Join(root, ".cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeChat(t, filepath.Join(root, ".cache", "Hidden.txt"), block("Jan 2, 2024 10:00:00 AM", "H", "hidden"))
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "Escape.txt"), filepath.Join(root, "2024", "Link.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	n, err := CountConversationFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("discovered %d conversation files, want 1 (Alice only)", n)
	}
}

// TestSymlinkedArchiveRootIsRead covers the root itself being a symlink — an
// archive folder pointed at an external volume. Discovery walks into it, while
// links inside the archive stay unfollowed.
func TestSymlinkedArchiveRootIsRead(t *testing.T) {
	target := t.TempDir()
	writeChat(t, filepath.Join(target, "2024", "Alice.txt"), block("Jan 2, 2024 10:00:00 AM", "Alice", "one"))
	root := filepath.Join(t.TempDir(), "archive")
	if err := os.Symlink(target, root); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	st := newStore(t)
	run := runArchive(t, st, root, false, time.Unix(1700000000, 0))
	if run.ConversationsChanged != 1 {
		t.Errorf("changed = %d, want 1 through a symlinked archive root", run.ConversationsChanged)
	}
	if n := scalar(t, st, `SELECT count(*) FROM messages`); n != 1 {
		t.Errorf("messages = %d, want 1", n)
	}
}
