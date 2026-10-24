// `msgbrowse refresh` (issue #144): the one-shot background auto-refresh from
// the command line. It is two things at once — the manual-test path an
// operator runs to prove scheduled refresh works ("run it by hand, watch it
// add the delta"), and the ProgramArguments target the macOS LaunchAgent execs
// when the desktop app is closed. Both ride onboardsvc.RefreshOnce, the same
// Runner the in-app Enable/Refresh/auto-refresh share, so this command can
// never drift from what the app does on its ticks.
package cli

import (
	"fmt"
	"log/slog"

	"github.com/joestump/msgbrowse/internal/onboardsvc"
	"github.com/spf13/cobra"
)

func newRefreshCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "refresh",
		Short: "Refresh every enabled source once (export + incremental import)",
		Long: "refresh re-runs export + incremental import for every source that is\n" +
			"enabled in the store, adding only the delta — the same pass the\n" +
			"in-process scheduler and the background agent perform, run once and\n" +
			"waited to completion. Sources paired as replicas are skipped (the\n" +
			"importer side exports); a source whose exporter cannot be found is\n" +
			"reported and skipped. This is also exactly what the launchd agent\n" +
			"executes while the desktop app is closed, so it doubles as the\n" +
			"manual test for scheduled background refresh.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := resolveConfig()
			if err != nil {
				return err
			}
			st, err := openStore(cfg)
			if err != nil {
				return err
			}
			defer st.Close()

			done, err := onboardsvc.RefreshOnce(cmd.Context(), cfg, st,
				onboardsvc.PathResolverFromConfig(cfg), slog.Default())
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "refresh: %d source(s) refreshed\n", done)
			return err
		},
	}
	return cmd
}
