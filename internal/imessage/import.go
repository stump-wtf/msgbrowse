package imessage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/joestump/msgbrowse/internal/signal"
	"github.com/joestump/msgbrowse/internal/source"
	"github.com/joestump/msgbrowse/internal/store"
)

// ErrArchiveNotFound is returned when the iMessage archive directory is missing.
// It is a sentinel so the CLI can attach an actionable hint.
var ErrArchiveNotFound = errors.New("imessage archive directory not found")

// attachmentsDir is imessage-exporter's media folder. Its contents are
// attachment paths, never conversations, so discovery does not descend into any
// directory of this name at any depth (issue #573).
const attachmentsDir = "attachments"

// Options configures an iMessage import run.
type Options struct {
	// ArchiveRoot is the imessage-exporter output directory: <ChatName>.txt files
	// plus an attachments/ folder, either written directly here or grouped in
	// subfolders such as a per-year export (archive/2025/<ChatName>.txt).
	// Read-only.
	ArchiveRoot string
	// Full forces every conversation to be re-parsed, ignoring incremental state.
	Full bool
	// Now supplies the current time; defaults to time.Now.
	Now func() time.Time
	// Logger receives progress; defaults to slog.Default().
	Logger *slog.Logger
}

// conversationFile is one discovered .txt file. A conversation can be spread
// over several of them: the name is what they share, the paths are what they
// each contribute (ADR-0036).
type conversationFile struct {
	name    string // conversation name: the basename without .txt
	relPath string // path relative to the archive root, slash-separated
	dir     string // relPath's directory; "." when the file sits at the root
	path    string // the file on disk
	info    os.FileInfo
	hash    string // content hash, filled in only when the fast path misses
}

// archiveScan is what discovery found under the root, kept so the "nothing
// imported" warning can say what the importer actually saw.
type archiveScan struct {
	files    []conversationFile
	dirCount int
}

// Run imports the iMessage archive into st and returns the recorded summary.
// It mirrors the Signal importer's incremental, idempotent contract: each
// <ChatName>.txt is a conversation, re-parsed only when its file changes, and
// messages are replaced atomically. Every row is tagged source="imessage".
//
// Discovery is recursive (issue #573), so a chat exported in yearly blocks is
// ONE conversation whose message set is the union of its files, keyed by the
// existing per-message hash. The atomic replace stays per conversation, which
// means a conversation is rebuilt from all of its files whenever any of them
// changed or appeared or disappeared; the fast path keeps that rare. See
// ADR-0036 for the semantics and why the alternatives were rejected.
func Run(ctx context.Context, st *store.Store, opts Options) (store.IngestRun, error) {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	start := now()
	run := store.IngestRun{Source: source.IMessage, StartedAt: start}
	log.Info("importing imessage archive", "archive", opts.ArchiveRoot, "full", opts.Full)

	info, err := os.Stat(opts.ArchiveRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return run, fmt.Errorf("%w at %s", ErrArchiveNotFound, opts.ArchiveRoot)
		}
		return run, fmt.Errorf("read imessage archive: %w", err)
	}
	if !info.IsDir() {
		return run, fmt.Errorf("read imessage archive: %s is not a directory", opts.ArchiveRoot)
	}

	// Diagnose the common "0 imported" case up front: if no <ChatName>.txt turns
	// up anywhere in the tree, say so loudly with what we DID see, so an archive
	// in the wrong format does not silently look like a successful no-op.
	scan, err := discover(opts.ArchiveRoot, log)
	if err != nil {
		return run, err
	}
	if len(scan.files) == 0 {
		log.Warn("no <ChatName>.txt files found anywhere in the imessage archive — "+
			"point --imessage-archive-root at the directory imessage-exporter wrote with `-f txt` "+
			"(<ChatName>.txt files, either here or in year subfolders; "+attachmentsDir+"/ folders are never imported)",
			"archive", opts.ArchiveRoot, "subdirs", scan.dirCount)
	}

	for _, group := range groupByName(scan.files) {
		changed, added, skipped, cerr := importConversation(ctx, st, opts, log, group, now())
		if cerr != nil {
			log.Error("imessage conversation import failed", "conversation", group.name, "error", cerr)
			run.Errors++
			continue
		}
		run.ConversationsScanned++
		run.SkippedLines += skipped
		if changed {
			run.ConversationsChanged++
			run.MessagesAdded += added
			log.Info("imported conversation", "conversation", group.name, "files", len(group.files),
				"messages", added, "skipped_lines", skipped)
		}
	}

	total, err := st.CountMessages(ctx)
	if err != nil {
		return run, err
	}
	run.MessagesTotal = total

	run.FinishedAt = now()
	run.DurationMS = run.FinishedAt.Sub(run.StartedAt).Milliseconds()
	if _, err := st.RecordIngestRun(ctx, run); err != nil {
		return run, err
	}
	// Fold re-imported identities back onto their merged person (ADR-0024 /
	// SPEC-0018). Idempotent, local-only; nil resolver = no address book.
	// Best-effort: the import is committed and hash-idempotent, and reconcile
	// re-runs next import, so a failure is logged rather than failing the import.
	// Heal rows written under the old name-as-identifier rule before matching
	// runs, so an existing archive fixes itself on its next import rather than
	// needing a reimport (issue #363). Best-effort for the same reason
	// reconcile is: the import is already committed and idempotent.
	if rep, rerr := st.RepairContactIdentities(ctx); rerr != nil {
		log.Error("contact identity repair failed (import committed; will retry next run)", "error", rerr)
		run.Errors++
	} else if rep.Changed() {
		log.Info("repaired contact identities",
			"groups_marked", rep.GroupsMarked,
			"identifiers_rewritten", rep.IdentifiersRewritten,
			"contacts_orphaned", rep.ContactsOrphaned)
	}
	if err := st.ReconcileContacts(ctx, nil); err != nil {
		log.Error("contact reconcile failed (import committed; will retry next run)", "error", err)
		run.Errors++
	}
	log.Info("imessage import complete",
		"scanned", run.ConversationsScanned, "changed", run.ConversationsChanged,
		"messages_added", run.MessagesAdded, "skipped_lines", run.SkippedLines,
		"errors", run.Errors, "duration_ms", run.DurationMS)
	return run, nil
}

// CountConversationFiles reports how many .txt conversation files Run would
// find under root, using the same walk (issue #573). `msgbrowse doctor` uses it
// so its archive check and the importer never disagree about what counts as a
// conversation.
func CountConversationFiles(root string) (int, error) {
	scan, err := discover(root, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return len(scan.files), err
}

// conversationFiles is one conversation's files, sorted by path, as discovery
// grouped them.
type conversationFiles struct {
	name  string
	files []conversationFile
}

// discover walks root and returns every regular .txt file below it, sorted by
// path. Symlinks are never followed and never imported, so an archive cannot
// reach outside itself through one; attachments/ and dot-directories are pruned
// because neither holds a conversation. A subdirectory that cannot be read is
// logged and skipped rather than failing the whole import — the files that are
// readable are still correct on their own.
func discover(root string, log *slog.Logger) (archiveScan, error) {
	var scan archiveScan
	// WalkDir lstats its root, so an archive root that is itself a symlink (a
	// folder pointed at an external volume) would be visited as a single
	// non-directory entry and nothing imported. Resolve the root; files below it
	// are still never followed through a link.
	walkRoot := root
	if resolved, rerr := filepath.EvalSymlinks(root); rerr == nil {
		walkRoot = resolved
	}
	err := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == walkRoot {
				return fmt.Errorf("read imessage archive: %w", err)
			}
			log.Warn("skipping unreadable imessage archive directory", "dir", p, "error", err)
			return nil
		}
		if d.IsDir() {
			if p == walkRoot {
				return nil
			}
			scan.dirCount++
			if d.Name() == attachmentsDir || strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), ".txt") {
			return nil
		}
		rel, rerr := filepath.Rel(walkRoot, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		info, serr := d.Info()
		if serr != nil {
			log.Warn("skipping imessage conversation file", "file", p, "error", serr)
			return nil
		}
		scan.files = append(scan.files, conversationFile{
			name:    strings.TrimSuffix(d.Name(), ".txt"),
			relPath: rel,
			dir:     path.Dir(rel),
			path:    p,
			info:    info,
		})
		return nil
	})
	if err != nil {
		return scan, err
	}
	sort.SliceStable(scan.files, func(i, j int) bool { return scan.files[i].relPath < scan.files[j].relPath })
	return scan, nil
}

// groupByName folds discovered files into one entry per conversation, keeping
// the path order discovery established. Entries come back sorted by name so a
// run imports (and logs) in a stable order.
func groupByName(files []conversationFile) []conversationFiles {
	byName := map[string]*conversationFiles{}
	var names []string
	for _, f := range files {
		g := byName[f.name]
		if g == nil {
			g = &conversationFiles{name: f.name}
			byName[f.name] = g
			names = append(names, f.name)
		}
		g.files = append(g.files, f)
	}
	sort.Strings(names)
	out := make([]conversationFiles, 0, len(names))
	for _, n := range names {
		out = append(out, *byName[n])
	}
	return out
}

// importConversation imports one conversation — one file in a flat archive,
// several in a year-blocked one — if any of its files changed since the last
// run. The replace is per conversation, so "changed" covers a file whose
// contents changed, a file that appeared (a new year folder), and a file that
// vanished from disk; a conversation that only had files touched is rewritten
// with fresh (mtime, size) and skipped.
func importConversation(
	ctx context.Context, st *store.Store, opts Options, log *slog.Logger,
	group conversationFiles, at time.Time,
) (changed bool, added, skipped int, err error) {
	convID, err := st.UpsertConversation(ctx, source.IMessage, group.name)
	if err != nil {
		return false, 0, 0, err
	}
	prev, err := st.GetIngestStates(ctx, convID)
	if err != nil {
		return false, 0, 0, err
	}
	byPath := make(map[string]store.IngestState, len(prev))
	for _, p := range prev {
		byPath[p.RelPath] = p
	}

	// A file the store has never seen, or one no longer on disk, changes the
	// conversation's message set on its own.
	dirty := opts.Full || len(byPath) != len(group.files)
	for i := range group.files {
		f := &group.files[i]
		p, seen := byPath[f.relPath]
		if !seen {
			dirty = true
			continue
		}
		// Fast path: unchanged (mtime, size) → this file says the same thing.
		if !opts.Full && p.MTimeUnix == f.info.ModTime().Unix() && p.SizeBytes == f.info.Size() {
			continue
		}
		if f.hash, err = hashFile(f.path); err != nil {
			return false, 0, 0, err
		}
		// Touched rather than changed: refresh the bookkeeping, keep the rows.
		if !opts.Full && f.hash == p.ContentHash {
			p.MTimeUnix, p.SizeBytes, p.LastIngestedAt = f.info.ModTime().Unix(), f.info.Size(), at
			if serr := st.SetIngestState(ctx, p); serr != nil {
				return false, 0, 0, serr
			}
			continue
		}
		dirty = true
	}
	if !dirty {
		return false, 0, 0, nil
	}

	// The replace deletes the conversation's messages, so it is rebuilt from
	// every file it lives in — that is what keeps an older year's history
	// standing while a newer year is added.
	msgs := make([]signal.Message, 0, 64)
	states := make([]store.IngestState, 0, len(group.files))
	for i := range group.files {
		f := &group.files[i]
		if f.hash == "" {
			if f.hash, err = hashFile(f.path); err != nil {
				return false, 0, 0, err
			}
		}
		fm, skips, perr := parseFile(group.name, f.path, log)
		if perr != nil {
			return false, 0, 0, perr
		}
		rebaseAttachments(f.dir, fm)
		msgs = append(msgs, fm...)
		skipped += skips
		states = append(states, store.IngestState{
			ConversationID: convID,
			RelPath:        f.relPath,
			MTimeUnix:      f.info.ModTime().Unix(),
			SizeBytes:      f.info.Size(),
			ContentHash:    f.hash,
			MessageCount:   len(fm),
			LastIngestedAt: at,
		})
	}

	added, err = st.ReplaceConversationMessages(ctx, convID, source.IMessage, mergeMessages(msgs))
	if err != nil {
		return false, 0, 0, err
	}
	// The bookkeeping is recorded only once the rows are in: a file marked
	// ingested while its messages never landed would be skipped by every later
	// run, so that year's history would never arrive.
	keep := make([]string, 0, len(states))
	for _, rec := range states {
		if err = st.SetIngestState(ctx, rec); err != nil {
			return false, 0, 0, err
		}
		keep = append(keep, rec.RelPath)
	}
	// Forget files that are gone, or the store would keep telling us this
	// conversation differs from disk and rebuild it on every run.
	if n, derr := st.PruneIngestStates(ctx, convID, keep); derr != nil {
		return false, 0, 0, derr
	} else if n > 0 {
		log.Info("dropped imessage files no longer in the archive", "conversation", group.name, "files", n)
	}
	return true, added, skipped, nil
}

// mergeMessages drops the messages two year files both contain — an overlapping
// export repeats the boundary days — keeping the first occurrence, and orders
// the result by timestamp so a conversation assembled from several files reads
// chronologically. A conversation's single file keeps the parser's own order
// untouched, which is what flat archives have always stored.
func mergeMessages(msgs []signal.Message) []signal.Message {
	seen := make(map[string]bool, len(msgs))
	out := msgs[:0]
	for _, m := range msgs {
		key := m.HashWithSource(source.IMessage)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, m)
	}
	if len(out) > 1 && !chronological(out) {
		sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	}
	return out
}

// chronological reports whether messages already run in timestamp order, which
// is the usual case for a conversation assembled in path order.
func chronological(msgs []signal.Message) bool {
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Timestamp.Before(msgs[i-1].Timestamp) {
			return false
		}
	}
	return true
}

// rebaseAttachments rewrites each relative attachment path so it resolves from
// the archive root instead of from the .txt file's own folder. A year-blocked
// export keeps its media beside its text (archive/2025/attachments/…), while
// the path line inside the file is still the flat "attachments/…", and every
// consumer resolves attachments against the root. Files at the root, and
// absolute paths the exporter wrote in place mode, are left alone.
func rebaseAttachments(dir string, msgs []signal.Message) {
	if dir == "" || dir == "." {
		return
	}
	for i := range msgs {
		for j := range msgs[i].Attachments {
			a := &msgs[i].Attachments[j]
			if filepath.IsAbs(a.RelPath) {
				continue
			}
			a.RelPath = path.Join(dir, filepath.ToSlash(a.RelPath))
		}
	}
}

// parseFile streams a .txt file and returns its parsed messages plus a count of
// skipped (pre-timestamp) lines.
func parseFile(name, path string, log *slog.Logger) ([]signal.Message, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	var (
		msgs    []signal.Message
		skipped int
	)
	err = Parse(name, f,
		func(m signal.Message) error { msgs = append(msgs, m); return nil },
		func(line int, text string) {
			skipped++
			log.Warn("skipped pre-timestamp line", "conversation", name, "line", line)
		},
	)
	return msgs, skipped, err
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
