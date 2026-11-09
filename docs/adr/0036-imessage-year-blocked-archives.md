# ADR-0036: A year-blocked iMessage archive is one conversation per chat, not one per file

- **Status:** Accepted
- **Date:** 2026-11-09
- **Related:**
  - [ADR-0005](0005-imessage-txt-parser.md) — the txt format this parses, whose
    "layout is flat" observation this extends rather than contradicts.
  - [ADR-0003](0003-dual-source-archive.md) — the `(source, name)` conversation
    key this keeps.
  - [SPEC-0001](../openspec/specs/ingestion/spec.md) REQ-0001-003 — the txt
    parsing this reuses unchanged, one file at a time.
  - [issue #573](https://gitea.stump.rocks/stump.wtf/msgbrowse/issues/573) — the
    report: an archive exported a year at a time imports nothing and looks like
    a successful no-op.

## Context and Problem Statement

`imessage-exporter -f txt` writes a flat folder of `<ChatName>.txt` files, and
the importer read exactly that: the top level of the archive root, directories
skipped, with a warning that said so. A user who exports history in yearly
blocks — `archive/2024/<Chat>.txt`, `archive/2025/<Chat>.txt`, each with its own
`attachments/` — therefore imported nothing at all, and could not tell from the
run summary that the importer had seen no conversations.

Recursion alone does not fix it. `importConversation` keyed its incremental state
by conversation and replaced that conversation's whole message set from one file,
so two files named `Alice.txt` would each be treated as the complete story of
"alice": whichever the walk reached last would win and the other year's history
would be deleted. The importer is incremental and idempotent per file, so the
real question is what a conversation **is** when it arrives in several files.

## Decision

**Conversation identity stays `(source, name)` — the chat name, not the file
path.** The files of one chat name anywhere under the archive root are one
conversation whose message set is the union of theirs, keyed by the existing
per-message hash. Recursively discovered, grouped by chat name, imported as a
unit:

1. **Discovery** walks the archive root and takes every regular `.txt` file below
   it. `attachments/` and dot-directories are pruned at any depth (an exported
   `.txt` is media, not a chat), and symlinks are neither followed nor imported,
   so an archive cannot reach outside itself through one. The flat layout is the
   one-folder case of the same walk, which keeps it byte-for-byte what it was.
2. **A conversation is rebuilt from all of its files** whenever any of them
   changed, appeared, or disappeared; otherwise the `(mtime, size)` fast path and
   then the content hash skip it, exactly as a single file always did. The atomic
   per-conversation replace is kept, so a rebuild is still all-or-nothing and the
   store can never show a half-applied year.
3. **State is kept per file.** `ingest_state` is keyed by
   `(conversation_id, rel_path)` (schemaV25), where `rel_path` is the file's path
   relative to the archive root. A conversation's rows say which files it was
   built from, which is how an added year is recognized and a deleted one is
   forgotten instead of being rebuilt forever.
4. **Duplicates across files collapse.** A message is keyed by
   (conversation, timestamp, sender, body, seq), so an export that repeats the
   boundary days of two years stores that message once.
5. **Attachments resolve from the archive root.** A relative attachment path line
   is stored rebased onto the file's own folder — `attachments/AB/CD/photo.jpeg`
   inside `archive/2025/Alice.txt` becomes `2025/attachments/AB/CD/photo.jpeg` —
   because every consumer resolves attachments against the root
   (`archivepath.Resolve`), while the exporter writes media beside each year's
   text. Absolute paths, and files at the root, are untouched. The rebase relies
   on the exporter writing folder-relative path lines: a file that already
   carried root-relative paths would double-prefix (`2025/2025/attachments/…`)
   and stop resolving. That is the accepted boundary rather than a guarded
   error, because only the exporter writes these files; a guard that detected
   it would belong with a change to that contract.

## Alternatives Considered

- **One conversation per file** (`Alice (2024)`, `Alice (2025)`). No migration,
  and it is what the code did by accident. Rejected: it splits one relationship
  across several threads the journal and search then show separately, which is
  worse than the overwriting it avoids, and it renames conversations that already
  exist for flat-archive users.
- **Keep state per conversation and pick a "primary" file.** Rejected: it cannot
  express "these three files are this conversation", so a new year would either
  re-import everything or be invisible, and there is nothing left to detect a
  deleted year with.
- **Merge on insert** (append the new file's messages instead of rebuilding).
  Rejected: `ReplaceConversationMessages` is what makes re-imports idempotent and
  reflects edits and deletions. Keeping an append path as well means two
  histories with different rules for the same source.

## Consequences

- Importing a year into a chat with ten year files re-parses all ten. The fast
  path makes that rare, the files are text, and correctness beats the saved
  read; if it ever shows up in profiling, the per-file rows already record which
  files changed and could drive a cheaper merge.
- A conversation whose messages are byte-identical except for their position
  within a file (the `seq` disambiguator) can still arrive twice from two
  overlapping exports. It is the same key the parser has always produced, so
  making it position-independent would rewrite every stored hash.
- The `ingest_state` rebuild is a plain copy of every row: a flat archive's
  conversations have one file each, so their rows are unchanged apart from the
  wider key. The other importers keep `GetIngestState`, which still answers with
  their single row.
- `msgbrowse doctor` and `imessage-import` now share one discovery walk, so the
  setup check cannot promise a nested layout the importer will not read.
