package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/integrity"
	mainOperator "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/main_operator"
	mainTypes "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/main_types"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/logger"
	"github.com/spf13/cobra"
)

var checkCmd = &cobra.Command{
	Use:   "check",
	Short: "Find missing blocks, validator signings and transactions.",
	Long: `Compare the database with the chain and write what is missing to a JSON report.

Every height needs a blocks and a validator_block_signing row, and every
transaction of every block a transaction_general row. The range is read one
window of heights after another (--window, at most 10000), each with three
small queries. Transaction counts are checked against the total_txs field of
the block headers, so only the heights where the count is off are compared
hash by hash.

Without --from-height/--to-height the range is the lowest to the highest
stored height. Exits non-zero when anything is missing or could not be
checked. Feed the report to "recover --report".

Examples:
  indexer check -c config.yml
  indexer check -c config.yml --from-height 1 --to-height 500000 -o gaps.json`,
	RunE: func(cmd *cobra.Command, args []string) error {
		l := logger.Get()
		tools, opts, err := initIntegrity(cmd)
		if err != nil {
			return err
		}
		defer tools.Close()
		output, _ := cmd.Flags().GetString("output")

		report, scanErr := tools.Checker.Scan(cmd.Context(), opts, nil)
		if report == nil {
			return scanErr
		}
		if err := report.WriteFile(output); err != nil {
			return err
		}
		l.Info(fmt.Sprintf("Integrity check found %s, report written to %s", report.Summary(), output))
		if scanErr != nil {
			return fmt.Errorf("check stopped at height %d: %w", report.ToHeight, scanErr)
		}
		if !report.IsClean() {
			return errors.New("missing data found, run recover with --report " + output)
		}
		return nil
	},
}

var recoverCmd = &cobra.Command{
	Use:   "recover",
	Short: "Insert the blocks, validator signings and transactions check reports missing.",
	Long: `Fetch only what is missing from the RPC and insert it with the normal data processor.

With --report the gaps come from a check report. Without it the range is
scanned the same way check does and every window is recovered right after it
is checked.

Each height's rows are read again before anything is written, so a stale
report or a running indexer causes no double writes, and the height is
verified afterwards. Heights are written --batch-size at a time with --pause
between batches, transactions and their messages first and the block row last.
Whatever is still missing is written to --output in the check report format,
so it can be fed back with --report.

Examples:
  indexer recover -c config.yml --report integrity_report.json
  indexer recover -c config.yml --from-height 1 --to-height 500000 --batch-size 5 --pause 2s`,
	RunE: func(cmd *cobra.Command, args []string) error {
		l := logger.Get()
		tools, scanOpts, err := initIntegrity(cmd)
		if err != nil {
			return err
		}
		defer tools.Close()

		opts := integrity.RecoverOptions{}
		opts.BatchSize, _ = cmd.Flags().GetInt("batch-size")
		opts.Pause, _ = cmd.Flags().GetDuration("pause")
		opts.CompressEvents, _ = cmd.Flags().GetBool("compress-events")
		reportPath, _ := cmd.Flags().GetString("report")
		output, _ := cmd.Flags().GetString("output")
		if opts.BatchSize < 1 {
			return errors.New("--batch-size must be at least 1")
		}

		ctx := cmd.Context()
		recoverer := tools.Recoverer(opts)
		var remaining *integrity.Report
		var runErr error
		if reportPath != "" {
			report, err := integrity.ReadReport(reportPath)
			if err != nil {
				return err
			}
			l.Info(fmt.Sprintf("Recovering %s from %s", report.Summary(), reportPath))
			remaining, runErr = recoverer.Recover(ctx, report)
		} else {
			remaining, runErr = recoverer.ScanAndRecover(ctx, tools.Checker, scanOpts)
		}
		if remaining == nil {
			return runErr
		}

		if err := remaining.WriteFile(output); err != nil {
			return err
		}
		if runErr != nil {
			return fmt.Errorf("recover stopped, the rest is in %s: %w", output, runErr)
		}
		if !remaining.IsClean() {
			return fmt.Errorf("not everything could be recovered (%s), see %s", remaining.Summary(), output)
		}
		l.Info("Recover complete, nothing is missing", "report", output)
		return nil
	},
}

// initIntegrity reads the flags shared by check and recover and connects.
func initIntegrity(cmd *cobra.Command) (*mainOperator.IntegrityTools, integrity.CheckOptions, error) {
	var opts integrity.CheckOptions
	configPath, _ := cmd.Flags().GetString("config")
	opts.FromHeight, _ = cmd.Flags().GetUint64("from-height")
	opts.ToHeight, _ = cmd.Flags().GetUint64("to-height")
	opts.Window, _ = cmd.Flags().GetUint64("window")
	opts.Pause, _ = cmd.Flags().GetDuration("pause")
	if opts.Window < 1 || opts.Window > integrity.MaxWindow {
		return nil, opts, fmt.Errorf("--window must be between 1 and %d", integrity.MaxWindow)
	}
	if opts.FromHeight != 0 && opts.ToHeight != 0 && opts.FromHeight > opts.ToHeight {
		return nil, opts, errors.New("--from-height must not be above --to-height")
	}

	var rpcFlags mainTypes.RpcFlags
	rpcFlags.RequestsPerWindow, _ = cmd.Flags().GetInt("max-req-per-window")
	rpcFlags.TimeWindow, _ = cmd.Flags().GetDuration("rate-limit-window")
	skipMigrationCheck, _ := cmd.Flags().GetBool("skip-migration-check")

	return mainOperator.InitIntegrity(configPath, ".", rpcFlags, skipMigrationCheck), opts, nil
}

func init() {
	for _, cmd := range []*cobra.Command{checkCmd, recoverCmd} {
		cmd.Flags().StringP("config", "c", "config.yml", "config file path")
		cmd.Flags().Uint64P("from-height", "f", 0, "first height to check (default: the lowest stored height)")
		cmd.Flags().Uint64P("to-height", "t", 0, "last height to check (default: the highest stored height)")
		cmd.Flags().Uint64P("window", "w", integrity.DefaultWindow,
			fmt.Sprintf("heights read per query, at most %d", integrity.MaxWindow))
		cmd.Flags().DurationP("rate-limit-window", "r", 1*time.Minute, "rate limit window")
		cmd.Flags().Bool("skip-migration-check", false,
			"start even if the database schema version doesn't match this binary (for forks with their own schema)")
	}

	checkCmd.Flags().StringP("output", "o", "integrity_report.json", "where to write the report")
	checkCmd.Flags().Duration("pause", 100*time.Millisecond, "wait between windows")
	checkCmd.Flags().IntP("max-req-per-window", "m", 1200, "max RPC requests per rate limit window")

	recoverCmd.Flags().StringP("report", "i", "", "recover the gaps of this check report instead of scanning")
	recoverCmd.Flags().StringP("output", "o", "integrity_remaining.json", "where to write what could not be recovered")
	recoverCmd.Flags().IntP("batch-size", "b", integrity.DefaultBatchSize, "heights written together")
	recoverCmd.Flags().Duration("pause", 1*time.Second, "wait between batches (and between windows when scanning)")
	recoverCmd.Flags().IntP("max-req-per-window", "m", 300, "max RPC requests per rate limit window")
	recoverCmd.Flags().BoolP("compress-events", "e", false, "compress events, as with run --compress-events")
}
