package store

import (
	"context"
	"testing"
	"time"

	"github.com/joestump/msgbrowse/internal/source"
)

// TestIngestStatePerFile pins the schemaV25 key: one conversation can be spread
// over several files (an iMessage year-blocked archive, ADR-0036), so each file
// keeps its own incremental state and the flat sources keep exactly one row.
func TestIngestStatePerFile(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	conv, err := st.UpsertConversation(ctx, source.IMessage, "Alice")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	for i, rel := range []string{"2024/Alice.txt", "2025/Alice.txt"} {
		if err := st.SetIngestState(ctx, IngestState{
			ConversationID: conv, RelPath: rel,
			MTimeUnix: int64(1700000000 + i), SizeBytes: 100 + int64(i),
			ContentHash: "h" + rel, MessageCount: i, LastIngestedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	all, err := st.GetIngestStates(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("states = %d, want one per file", len(all))
	}
	if all[0].RelPath != "2024/Alice.txt" || all[1].RelPath != "2025/Alice.txt" {
		t.Errorf("rel_paths = %q, %q, want sorted by path", all[0].RelPath, all[1].RelPath)
	}
	if !all[0].LastIngestedAt.Equal(at) {
		t.Errorf("last_ingested_at = %v, want %v", all[0].LastIngestedAt, at)
	}

	// Updating one file's row leaves the other untouched.
	if err := st.SetIngestState(ctx, IngestState{
		ConversationID: conv, RelPath: "2025/Alice.txt",
		MTimeUnix: 1800000000, SizeBytes: 7, ContentHash: "new", MessageCount: 3, LastIngestedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	all, err = st.GetIngestStates(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	if all[1].ContentHash != "new" || all[0].ContentHash != "h2024/Alice.txt" {
		t.Errorf("hashes = %q, %q; the update touched the wrong row", all[0].ContentHash, all[1].ContentHash)
	}

	// Pruning forgets the files that are no longer in the archive.
	n, err := st.PruneIngestStates(ctx, conv, []string{"2024/Alice.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("pruned %d, want 1", n)
	}
	if all, err = st.GetIngestStates(ctx, conv); err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].RelPath != "2024/Alice.txt" {
		t.Errorf("states = %+v, want only 2024/Alice.txt", all)
	}

	// GetIngestState stays the single-file accessor the other sources use.
	one, err := st.GetIngestState(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	if one == nil || one.RelPath != "2024/Alice.txt" {
		t.Errorf("GetIngestState = %+v, want the one remaining file", one)
	}
}

// TestIngestStateCascadeDeletes confirms the rebuild kept the foreign key:
// dropping a conversation drops its state rows, however many it had.
func TestIngestStateCascadeDeletes(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	conv, err := st.UpsertConversation(ctx, source.IMessage, "Gone")
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"2024/Gone.txt", "2025/Gone.txt"} {
		if err := st.SetIngestState(ctx, IngestState{
			ConversationID: conv, RelPath: rel, ContentHash: "h", LastIngestedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DB().ExecContext(ctx, `DELETE FROM conversations WHERE id = ?`, conv); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT count(*) FROM ingest_state WHERE conversation_id = ?`, conv).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("state rows survive the conversation delete: %d", n)
	}
}
