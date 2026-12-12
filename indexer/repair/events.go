// Package repair fixes data that older indexers stored incomplete.
//
// EventRepairer fills in typed events (/bank.TransferEvent, /tm.StorageDepositEvent,
// ...) that indexers before the fix stored without their data, because those events
// carry it at the top level instead of in "attrs". It also links the accounts of
// transfer events (bank transfers and GRC20/GRC721 "Transfer" events) to their
// transactions in address_tx.
//
// It never rewrites the events of a row that is not broken and never deletes
// anything. Each broken transaction is fetched again from the RPC and only
// rewritten when the RPC returns the same events, in the same order, with the data
// now present. Transactions whose events are intact but whose transfer accounts may
// be missing are linked from the stored events, without the RPC. Every batch is
// written in one database transaction and only missing address_tx rows are added,
// so the repair can be stopped and rerun at any time, also while the (fixed)
// indexer is running.
package repair

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	addresscache "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/address_cache"
	dataprocessor "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/data_processor"
	rpcClient "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/rpc_client"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/database/timescaledb"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/logger"
)

var l = logger.Get()

const (
	DefaultWindow    uint64 = 5000
	MaxWindow        uint64 = 50000
	DefaultBatchSize        = 25
	DefaultWorkers          = 4
)

// Store is the database side of the repair.
type Store interface {
	HeightBounds(ctx context.Context, chainName string) (lo, hi uint64, ok bool, err error)
	BlockTimeRange(ctx context.Context, chainName string, fromHeight, toHeight uint64) (from, to time.Time, ok bool, err error)
	RepairCandidates(ctx context.Context, chainName string, fromHeight, toHeight uint64,
		fromTime, toTime time.Time) ([]timescaledb.EventTx, error)
	EventTxsByHash(ctx context.Context, chainName string, hashes [][]byte) ([]timescaledb.EventTx, error)
	ApplyEventRepairs(ctx context.Context, chainName string, repairs []timescaledb.EventRepair) (updated, linked int64, err error)
}

// Source fetches a transaction by its base64 hash.
type Source interface {
	GetTx(hash string) (*rpcClient.TxResponse, error)
}

// Resolver turns addresses into ids, adding the ones that are not stored yet.
type Resolver interface {
	AddressSolver(addresses []string, retryAttempts uint8) (addresscache.Resolved, error)
}

// Options control a repair run.
type Options struct {
	FromHeight uint64
	ToHeight   uint64
	// Window is the number of heights searched per query.
	Window uint64
	// BatchSize is the number of transactions written per database transaction.
	BatchSize int
	// Workers is the number of transactions fetched from the RPC at the same time.
	Workers int
	// Pause is the wait between batches.
	Pause time.Duration
	// DryRun fetches and checks everything but writes nothing.
	DryRun bool
}

// Result counts what a run did.
type Result struct {
	Broken    int // transactions with broken events found
	LinkOnly  int // transactions with intact transfer events, checked for missing links
	Repaired  int // transactions whose events were rewritten
	Linked    int64
	Unchanged int // broken, but the RPC returned no more data than is stored
	// Failed are the base64 hashes that could not be repaired, with the reason.
	Failed map[string]string
	// LastHeight is the last height fully handled, to resume with --from-height.
	LastHeight uint64
}

func (r *Result) fail(hash []byte, err error) {
	if r.Failed == nil {
		r.Failed = make(map[string]string)
	}
	h := base64.StdEncoding.EncodeToString(hash)
	r.Failed[h] = err.Error()
	l.Warn("could not repair transaction", "tx_hash", h, "error", err)
}

// EventRepairer finds and fixes transactions with events that lost their data.
type EventRepairer struct {
	store     Store
	source    Source
	resolver  Resolver
	chainName string
	opts      Options
}

func NewEventRepairer(store Store, source Source, resolver Resolver, chainName string, opts Options) *EventRepairer {
	if opts.Window == 0 {
		opts.Window = DefaultWindow
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultBatchSize
	}
	if opts.Workers <= 0 {
		opts.Workers = DefaultWorkers
	}
	return &EventRepairer{store: store, source: source, resolver: resolver, chainName: chainName, opts: opts}
}

// Run repairs every broken transaction in the height range, one window at a time.
// Without FromHeight/ToHeight the range is the lowest to the highest stored height.
func (r *EventRepairer) Run(ctx context.Context) (*Result, error) {
	res := &Result{}
	lo, hi, err := r.resolveRange(ctx)
	if err != nil {
		return res, err
	}
	l.Info("repairing events", "from_height", lo, "to_height", hi, "window", r.opts.Window, "dry_run", r.opts.DryRun)

	for start := lo; start <= hi; start += r.opts.Window {
		end := min(start+r.opts.Window-1, hi)
		if err := r.window(ctx, res, start, end); err != nil {
			return res, fmt.Errorf("heights %d to %d: %w", start, end, err)
		}
		res.LastHeight = end
		if end == hi { // also guards against overflow at the top of the range
			break
		}
	}
	return res, nil
}

// RunHashes repairs the given transactions (base64 hashes). They are rewritten only
// when they have broken events, like in Run.
func (r *EventRepairer) RunHashes(ctx context.Context, hashes []string) (*Result, error) {
	res := &Result{}
	raw := make([][]byte, 0, len(hashes))
	for _, h := range hashes {
		b, err := base64.StdEncoding.DecodeString(h)
		if err != nil {
			return res, fmt.Errorf("tx hash %q is not base64: %w", h, err)
		}
		raw = append(raw, b)
	}
	txs, err := r.store.EventTxsByHash(ctx, r.chainName, raw)
	if err != nil {
		return res, err
	}
	for _, h := range raw {
		if !slices.ContainsFunc(txs, func(tx timescaledb.EventTx) bool { return string(tx.Hash) == string(h) }) {
			res.fail(h, errors.New("not stored in transaction_general"))
		}
	}
	candidates := slices.DeleteFunc(txs, func(tx timescaledb.EventTx) bool {
		if tx.Broken == 0 && len(tx.Addresses) == 0 {
			l.Info("transaction has no broken or transfer events, nothing to do",
				"tx_hash", base64.StdEncoding.EncodeToString(tx.Hash))
			return true
		}
		return false
	})
	return res, r.repair(ctx, res, candidates)
}

func (r *EventRepairer) resolveRange(ctx context.Context) (uint64, uint64, error) {
	lo, hi := r.opts.FromHeight, r.opts.ToHeight
	if lo == 0 || hi == 0 {
		storedLo, storedHi, ok, err := r.store.HeightBounds(ctx, r.chainName)
		if err != nil {
			return 0, 0, err
		}
		if !ok {
			return 0, 0, errors.New("no blocks stored for this chain")
		}
		if lo == 0 {
			lo = storedLo
		}
		if hi == 0 {
			hi = storedHi
		}
	}
	if lo > hi {
		return 0, 0, fmt.Errorf("from height %d is above to height %d", lo, hi)
	}
	return lo, hi, nil
}

func (r *EventRepairer) window(ctx context.Context, res *Result, lo, hi uint64) error {
	fromTime, toTime, ok, err := r.store.BlockTimeRange(ctx, r.chainName, lo, hi)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	txs, err := r.store.RepairCandidates(ctx, r.chainName, lo, hi, fromTime, toTime)
	if err != nil {
		return err
	}
	if len(txs) > 0 {
		l.Info(fmt.Sprintf("found %d transactions with broken or transfer events from %d to %d", len(txs), lo, hi))
	}
	return r.repair(ctx, res, txs)
}

// repair fixes the stored transactions batch by batch.
func (r *EventRepairer) repair(ctx context.Context, res *Result, txs []timescaledb.EventTx) error {
	for batch := range slices.Chunk(txs, r.opts.BatchSize) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.batch(ctx, res, batch); err != nil {
			return err
		}
		if r.opts.Pause > 0 && !sleep(ctx, r.opts.Pause) {
			return ctx.Err()
		}
	}
	return nil
}

// planned is what will be written for one stored transaction.
type planned struct {
	stored timescaledb.EventTx
	// resp is the transaction fetched again, nil when only links are added.
	resp      *rpcClient.TxResponse
	addresses []string
}

func (r *EventRepairer) batch(ctx context.Context, res *Result, batch []timescaledb.EventTx) error {
	plans := r.plan(res, batch)
	if len(plans) == 0 {
		return nil
	}

	if r.opts.DryRun {
		for _, p := range plans {
			if p.resp != nil {
				res.Repaired++
			}
			l.Debug("would repair transaction",
				"tx_hash", base64.StdEncoding.EncodeToString(p.stored.Hash), "height", p.stored.BlockHeight,
				"broken_events", p.stored.Broken, "rewrite_events", p.resp != nil,
				"transfer_addresses", len(p.addresses))
		}
		return nil
	}

	var addresses []string
	for _, p := range plans {
		addresses = append(addresses, p.addresses...)
	}
	var resolved addresscache.Resolved
	if len(addresses) > 0 {
		var err error
		if resolved, err = r.resolver.AddressSolver(addresses, 3); err != nil {
			return fmt.Errorf("failed to resolve transfer addresses: %w", err)
		}
	}

	repairs := make([]timescaledb.EventRepair, 0, len(plans))
	for _, p := range plans {
		repair := timescaledb.EventRepair{
			Hash:        p.stored.Hash,
			Timestamp:   p.stored.Timestamp,
			BlockHeight: p.stored.BlockHeight,
		}
		if p.resp != nil {
			events, err := dataprocessor.EventSolver(p.resp, p.stored.CompressionOn)
			if err != nil {
				res.fail(p.stored.Hash, err)
				continue
			}
			repair.UpdateEvents = true
			repair.TxEvents = events.GetNativeEvents()
			repair.TxEventsCompressed = events.GetCompressedData()
			repair.CompressionOn = events.IsCompressed()
		}
		for _, address := range p.addresses {
			id := resolved.GetAddress(address)
			if id == 0 {
				return fmt.Errorf("address %s of tx %s was not resolved", address,
					base64.StdEncoding.EncodeToString(p.stored.Hash))
			}
			repair.Addresses = append(repair.Addresses, id)
		}
		repairs = append(repairs, repair)
	}
	if len(repairs) == 0 {
		return nil
	}

	updated, linked, err := r.store.ApplyEventRepairs(ctx, r.chainName, repairs)
	if err != nil {
		return fmt.Errorf("failed to write %d repaired transactions (nothing of this batch was written): %w",
			len(repairs), err)
	}
	res.Repaired += int(updated)
	res.Linked += linked
	if updated > 0 || linked > 0 {
		l.Info(fmt.Sprintf("repaired the events of %d transactions and linked %d addresses up to height %d",
			updated, linked, repairs[len(repairs)-1].BlockHeight))
	}
	return nil
}

// plan decides what to write for every transaction of the batch. Broken ones are
// fetched again from the RPC, the others are linked from their stored events.
func (r *EventRepairer) plan(res *Result, batch []timescaledb.EventTx) []planned {
	var broken []timescaledb.EventTx
	var plans []planned
	for _, tx := range batch {
		if tx.Broken > 0 {
			broken = append(broken, tx)
			continue
		}
		res.LinkOnly++
		plans = append(plans, planned{stored: tx, addresses: tx.Addresses})
	}
	res.Broken += len(broken)

	for i, f := range r.fetch(broken) {
		tx := broken[i]
		if f.err != nil {
			res.fail(tx.Hash, f.err)
			continue
		}
		if err := verify(tx, f.resp); err != nil {
			res.fail(tx.Hash, err)
			continue
		}
		if brokenAfter(f.resp) >= tx.Broken {
			// Nothing to gain from rewriting, but the intact events may still name accounts.
			res.Unchanged++
			if len(tx.Addresses) > 0 {
				plans = append(plans, planned{stored: tx, addresses: tx.Addresses})
			}
			continue
		}
		plans = append(plans, planned{
			stored:    tx,
			resp:      f.resp,
			addresses: dataprocessor.TransferAddresses(f.resp.GetEvents()),
		})
	}
	return plans
}

type fetchResult struct {
	resp *rpcClient.TxResponse
	err  error
}

// fetch gets the transactions from the RPC, Workers at a time.
func (r *EventRepairer) fetch(batch []timescaledb.EventTx) []fetchResult {
	results := make([]fetchResult, len(batch))
	sem := make(chan struct{}, r.opts.Workers)
	var wg sync.WaitGroup
	for i, tx := range batch {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			resp, err := r.source.GetTx(base64.StdEncoding.EncodeToString(tx.Hash))
			results[i] = fetchResult{resp: resp, err: err}
		}()
	}
	wg.Wait()
	return results
}

// verify checks that the RPC returned the stored transaction with the same events.
func verify(stored timescaledb.EventTx, resp *rpcClient.TxResponse) error {
	if resp == nil {
		return errors.New("empty RPC response")
	}
	if got := resp.GetHash(); got != base64.StdEncoding.EncodeToString(stored.Hash) {
		return fmt.Errorf("RPC returned tx %s", got)
	}
	if height, err := resp.GetHeight(); err != nil || height != stored.BlockHeight {
		return fmt.Errorf("RPC returned height %s, stored height is %d", resp.Result.Height, stored.BlockHeight)
	}
	events := resp.GetEvents()
	atTypes := make([]string, len(events))
	for i, e := range events {
		atTypes[i] = e.AtType
	}
	if !slices.Equal(atTypes, stored.AtTypes) {
		return fmt.Errorf("RPC events %v don't match the stored events %v", atTypes, stored.AtTypes)
	}
	return nil
}

// brokenAfter counts the events that still have no data after decoding them again.
func brokenAfter(resp *rpcClient.TxResponse) int {
	n := 0
	for _, e := range resp.GetEvents() {
		if timescaledb.IsBrokenEvent(e.AtType, len(e.Attrs)) {
			n++
		}
	}
	return n
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
