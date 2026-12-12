package cli

import (
	"errors"
	"fmt"
	"time"

	mainOperator "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/main_operator"
	mainTypes "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/main_types"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/repair"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/logger"
	"github.com/spf13/cobra"
)

var repairEventsCmd = &cobra.Command{
	Use:   "repair-events",
	Short: "Fill in the transfer and other typed events older indexers stored without data.",
	Long: `Indexers before this fix stored typed events such as /bank.TransferEvent and
/tm.StorageDepositEvent with only their @type, because their data is at the top
level of the event and not in "attrs". The accounts of the transfer events were
also never linked to their transactions in address_tx.

This command finds the stored transactions with such an event (an @type other
than /tm.Event and no attributes), fetches each one again from the RPC and, when
the RPC returns the same events in the same order, rewrites the events and adds
the missing address_tx rows. Compressed events stay compressed.

Nothing is deleted and only broken rows are written, each batch in one database
transaction. A repaired row is not found again, so the command can be stopped and
rerun at any time, and it can run while the fixed indexer is running. Run it
after the fixed indexer is deployed, so no new broken rows are written.

Use --dry-run first to see how many transactions would change, and take a backup
before the real run.

Examples:
  indexer repair-events -c config.yml --dry-run
  indexer repair-events -c config.yml --tx-hash 30NcutBZ7kS/SnxtbTO4NQzaXNEqMd4M4MpLm42uIsU=
  indexer repair-events -c config.yml --from-height 1 --to-height 2000000 --batch-size 25 --pause 500ms`,
	RunE: func(cmd *cobra.Command, args []string) error {
		l := logger.Get()
		var opts repair.Options
		configPath, _ := cmd.Flags().GetString("config")
		opts.FromHeight, _ = cmd.Flags().GetUint64("from-height")
		opts.ToHeight, _ = cmd.Flags().GetUint64("to-height")
		opts.Window, _ = cmd.Flags().GetUint64("window")
		opts.BatchSize, _ = cmd.Flags().GetInt("batch-size")
		opts.Workers, _ = cmd.Flags().GetInt("workers")
		opts.Pause, _ = cmd.Flags().GetDuration("pause")
		opts.DryRun, _ = cmd.Flags().GetBool("dry-run")
		hashes, _ := cmd.Flags().GetStringSlice("tx-hash")

		if opts.Window < 1 || opts.Window > repair.MaxWindow {
			return fmt.Errorf("--window must be between 1 and %d", repair.MaxWindow)
		}
		if opts.BatchSize < 1 || opts.Workers < 1 {
			return errors.New("--batch-size and --workers must be at least 1")
		}
		if opts.FromHeight != 0 && opts.ToHeight != 0 && opts.FromHeight > opts.ToHeight {
			return errors.New("--from-height must not be above --to-height")
		}

		var rpcFlags mainTypes.RpcFlags
		rpcFlags.RequestsPerWindow, _ = cmd.Flags().GetInt("max-req-per-window")
		rpcFlags.TimeWindow, _ = cmd.Flags().GetDuration("rate-limit-window")
		skipMigrationCheck, _ := cmd.Flags().GetBool("skip-migration-check")

		tools := mainOperator.InitIntegrity(configPath, ".", rpcFlags, skipMigrationCheck)
		defer tools.Close()
		repairer := tools.EventRepairer(opts)

		var res *repair.Result
		var err error
		if len(hashes) > 0 {
			res, err = repairer.RunHashes(cmd.Context(), hashes)
		} else {
			res, err = repairer.Run(cmd.Context())
		}

		verb := "repaired"
		if opts.DryRun {
			verb = "would repair"
		}
		linked := fmt.Sprintf("linked %d addresses", res.Linked)
		if opts.DryRun {
			linked = "linked nothing (a dry run doesn't resolve addresses)"
		}
		l.Info(fmt.Sprintf("Event repair: %d transactions with broken events (%s %d, %d unchanged, %d failed), "+
			"%d with intact transfer events, %s", res.Broken, verb, res.Repaired, res.Unchanged, len(res.Failed),
			res.LinkOnly, linked))
		for hash, reason := range res.Failed {
			l.Warn("failed", "tx_hash", hash, "reason", reason)
		}
		if err != nil {
			if len(hashes) == 0 && res.LastHeight > 0 {
				return fmt.Errorf("repair stopped, resume with --from-height %d: %w", res.LastHeight+1, err)
			}
			return err
		}
		if len(res.Failed) > 0 {
			return fmt.Errorf("%d transactions could not be repaired, rerun to retry them", len(res.Failed))
		}
		return nil
	},
}

func init() {
	f := repairEventsCmd.Flags()
	f.StringP("config", "c", "config.yml", "config file path")
	f.Uint64P("from-height", "f", 0, "first height to repair (default: the lowest stored height)")
	f.Uint64P("to-height", "t", 0, "last height to repair (default: the highest stored height)")
	f.Uint64P("window", "w", repair.DefaultWindow, fmt.Sprintf("heights searched per query, at most %d", repair.MaxWindow))
	f.IntP("batch-size", "b", repair.DefaultBatchSize, "transactions written per database transaction")
	f.Int("workers", repair.DefaultWorkers, "transactions fetched from the RPC at the same time")
	f.Duration("pause", 500*time.Millisecond, "wait between batches")
	f.Bool("dry-run", false, "fetch and check, but write nothing")
	f.StringSlice("tx-hash", nil, "repair only these transactions (base64 hashes), can be repeated")
	f.IntP("max-req-per-window", "m", 300, "max RPC requests per rate limit window")
	f.DurationP("rate-limit-window", "r", 1*time.Minute, "rate limit window")
	f.Bool("skip-migration-check", false,
		"start even if the database schema version doesn't match this binary (for forks with their own schema)")
}
