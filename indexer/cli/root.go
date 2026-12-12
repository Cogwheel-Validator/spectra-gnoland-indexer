package cli

import (
	"fmt"
	"log/slog"

	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/logger"
	"github.com/spf13/cobra"
)

var (
	Commit  = "unknown" // Set via ldflags at build time
	Version = "unknown" // Set via ldflags at build time
)

var allowedLogLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
	"fatal": logger.LevelFatal,
}

var rootCmd = &cobra.Command{
	Use:           "indexer",
	Short:         "Spectra Gnoland Indexer",
	Long:          "A blockchain indexer for Gnoland that processes blocks and transactions.",
	Version:       Version + " (commit: " + Commit + ")",
	SilenceErrors: true,
	SilenceUsage:  true,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		logLevelStr, err := cmd.Root().PersistentFlags().GetString("log-level")
		if err != nil {
			return fmt.Errorf("failed to get log level flag: %w", err)
		}
		lvl, ok := allowedLogLevels[logLevelStr]
		if !ok {
			return fmt.Errorf("invalid log level %q: must be one of debug, info, warn, error, fatal", logLevelStr)
		}
		logger.Init(logger.Config{
			Level:       lvl,
			ServiceName: "spectra-indexer",
			Pretty:      true,
		})
		return nil
	},
}

func init() {
	rootCmd.AddCommand(runCmd)
	rootCmd.AddCommand(setupCmd)
	rootCmd.AddCommand(migrateCmd)
	rootCmd.AddCommand(repairEventsCmd)
	rootCmd.AddCommand(checkCmd)

	rootCmd.PersistentFlags().StringP("log-level", "l", "info", "define log level (debug, info, warn, error, fatal)")
}

func RootCmd() *cobra.Command {
	return rootCmd
}
