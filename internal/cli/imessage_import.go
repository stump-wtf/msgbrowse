package cli

import (
	"fmt"

	"github.com/joestump/msgbrowse/internal/imessage"
	"github.com/spf13/cobra"
)

func newIMessageImportCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "imessage-import",
		Short: "Import (or refresh) an imessage-exporter archive into the local store",
		Long: "imessage-import scans a read-only imessage-exporter archive (the\n" +
			"<ChatName>.txt files produced by `imessage-exporter -f txt`, each with its\n" +
			"attachments/ folder), parses each changed conversation into the unified SQLite\n" +
			"store, and tags every row source=\"imessage\". Incremental and idempotent, like\n" +
			"signal-import.\n" +
			"\n" +
			"Subfolders are scanned too, so an archive exported a year at a time\n" +
			"(archive/2025/<ChatName>.txt, archive/2026/…) needs only the new year: the\n" +
			"yearly files of one chat are one conversation, and every message is stored\n" +
			"once. attachments/ folders hold media, not conversations, and are skipped.\n" +
			"\n" +
			"Targets the imessage-exporter 4.2.0 txt format; the path comes from\n" +
			"imessage_archive_root / MSGBROWSE_IMESSAGE_ARCHIVE_ROOT / --imessage-archive-root.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := resolveConfig()
			if err != nil {
				return err
			}
			if err := requireIMessageArchive(cfg); err != nil {
				return err
			}
			full, err := cmd.Flags().GetBool("full")
			if err != nil {
				return err
			}

			st, err := openStore(cfg)
			if err != nil {
				return err
			}
			defer st.Close()

			run, err := imessage.Run(cmd.Context(), st, imessage.Options{
				ArchiveRoot: cfg.IMessageArchiveRoot,
				Full:        full,
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"imessage-import: %d/%d conversations changed, %d messages total (%d added), %d skipped lines in %dms\n",
				run.ConversationsChanged, run.ConversationsScanned, run.MessagesTotal, run.MessagesAdded,
				run.SkippedLines, run.DurationMS)
			return err
		},
	}
	cmd.Flags().Bool("full", false, "ignore incremental state and re-scan every conversation")
	return cmd
}
