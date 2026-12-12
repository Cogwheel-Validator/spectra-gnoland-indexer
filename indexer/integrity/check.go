package integrity

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"time"

	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/logger"
)

var l = logger.Get()

// Checker finds missing blocks, validator signings and transactions.
type Checker struct {
	store     Store
	source    Source
	chainName string
	// headers caches the blocks fetched for the window being checked.
	headers map[uint64]*header
}

func NewChecker(store Store, source Source, chainName string) *Checker {
	return &Checker{store: store, source: source, chainName: chainName}
}

// Scan checks [opts.FromHeight, opts.ToHeight] one window after another and returns
// everything that is missing. onWindow, when set, gets each window's report as soon
// as the window is checked, which is how recover repairs while scanning.
//
// When ctx is cancelled the report so far is returned with ToHeight set to the last
// checked height, together with the context's error.
func (c *Checker) Scan(ctx context.Context, opts CheckOptions, onWindow func(*Report) error) (*Report, error) {
	from, to, err := c.resolveRange(ctx, opts)
	if err != nil {
		return nil, err
	}
	window := opts.Window
	if window == 0 {
		window = DefaultWindow
	}
	if window > MaxWindow {
		return nil, fmt.Errorf("window %d is larger than the maximum of %d", window, MaxWindow)
	}

	report := newReport(c.chainName, from, to)
	total := (to-from)/window + 1
	l.Info(fmt.Sprintf("Integrity check of heights %d-%d in %d windows of %d", from, to, total, window))

	for n, lo := uint64(1), from; lo <= to; n, lo = n+1, lo+window {
		hi := min(lo+window-1, to)
		w := c.checkWindow(ctx, lo, hi)
		if ctx.Err() != nil {
			report.ToHeight = lo - 1
			return report, ctx.Err()
		}
		report.merge(w)
		if !w.IsClean() {
			l.Info(fmt.Sprintf("Integrity check: window %d-%d: %s", lo, hi, w.Summary()))
		}
		if onWindow != nil && !w.IsClean() {
			if err := onWindow(w); err != nil {
				report.ToHeight = hi
				return report, err
			}
		}
		if n%25 == 0 || n == total {
			l.Info(fmt.Sprintf("Integrity check: %d/%d windows, up to height %d", n, total, hi))
		}
		if hi < to && !sleep(ctx, opts.Pause) {
			report.ToHeight = hi
			return report, ctx.Err()
		}
	}
	return report, nil
}

// resolveRange fills in the stored height bounds for the ends that were not given,
// and keeps the range below the chain tip.
func (c *Checker) resolveRange(ctx context.Context, opts CheckOptions) (uint64, uint64, error) {
	from, to := opts.FromHeight, opts.ToHeight
	if from == 0 || to == 0 {
		lo, hi, ok, err := c.store.HeightBounds(ctx, c.chainName)
		if err != nil {
			return 0, 0, fmt.Errorf("get stored height bounds: %w", err)
		}
		if !ok {
			return 0, 0, fmt.Errorf("no blocks stored for chain %s, pass --from-height and --to-height", c.chainName)
		}
		if from == 0 {
			from = lo
		}
		if to == 0 {
			to = hi
		}
	}
	latest, err := c.source.GetLatestBlockHeight()
	if err != nil {
		return 0, 0, fmt.Errorf("get latest chain height: %w", err)
	}
	if to > latest {
		l.Warn(fmt.Sprintf("Integrity check: height %d is above the chain tip, checking up to %d", to, latest))
		to = latest
	}
	if from > to {
		return 0, 0, fmt.Errorf("from height %d is above to height %d", from, to)
	}
	return from, to, nil
}

// checkWindow checks one window: three queries, plus the block headers the tx
// count bisection needs, then the message tables of the stored transactions.
func (c *Checker) checkWindow(ctx context.Context, lo, hi uint64) *Report {
	c.headers = make(map[uint64]*header)
	w := newReport(c.chainName, lo, hi)
	first, err := c.header(lo)
	if err == nil {
		_, err = c.header(hi)
	}
	if err != nil {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: lo, ToHeight: hi, Error: err.Error()})
		return w
	}
	fromTime, toTime := first.time.Add(-timeSlack), c.headers[hi].time.Add(timeSlack)

	blocks, err := c.store.BlockHeights(ctx, c.chainName, lo, hi, fromTime, toTime)
	if err != nil {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: lo, ToHeight: hi, Error: "read blocks: " + err.Error()})
		return w
	}
	signings, err := c.store.SigningHeights(ctx, c.chainName, lo, hi, fromTime, toTime)
	if err != nil {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: lo, ToHeight: hi, Error: "read signings: " + err.Error()})
		return w
	}
	counts, err := c.store.TxCountsByHeight(ctx, c.chainName, lo, hi, fromTime, toTime)
	if err != nil {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: lo, ToHeight: hi, Error: "read tx counts: " + err.Error()})
		return w
	}

	hasBlock, hasSigning := toSet(blocks), toSet(signings)
	for h := lo; h <= hi; h++ {
		_, b := hasBlock[h]
		_, s := hasSigning[h]
		if !b || !s {
			w.Heights = append(w.Heights, HeightGap{Height: h, Block: !b, Signing: !s})
		}
	}
	c.bisect(ctx, w, counts, lo, hi)

	txs, err := storedTxs(ctx, c.store, c.chainName, counts, lo, hi, first, c.headers[hi])
	if err == nil {
		w.Messages, err = messageGaps(ctx, c.store, c.chainName, txs)
	}
	if err != nil {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: lo, ToHeight: hi, Error: "messages: " + err.Error()})
	}
	return w
}

// bisect compares the stored transaction count of [a, b] with the chain's, and
// splits the range until the heights with missing transactions are found.
func (c *Checker) bisect(ctx context.Context, w *Report, counts map[uint64]uint64, a, b uint64) {
	if ctx.Err() != nil {
		return
	}
	ha, err := c.header(a)
	if err != nil {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: a, ToHeight: b, Error: err.Error()})
		return
	}
	hb, err := c.header(b)
	if err != nil {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: a, ToHeight: b, Error: err.Error()})
		return
	}
	if hb.totalTxs < ha.totalTxs {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: a, ToHeight: b, Error: fmt.Sprintf(
			"total_txs goes down from %d at %d to %d at %d", ha.totalTxs, a, hb.totalTxs, b)})
		return
	}
	expected := hb.totalTxs - ha.totalTxs + ha.numTxs
	var stored uint64
	for h, n := range counts {
		if h >= a && h <= b {
			stored += n
		}
	}
	if stored == expected {
		return
	}
	if a == b {
		c.compareHashes(ctx, w, ha)
		return
	}
	mid := a + (b-a)/2
	c.bisect(ctx, w, counts, a, mid)
	c.bisect(ctx, w, counts, mid+1, b)
}

// compareHashes lists the transactions of one block that are not stored.
func (c *Checker) compareHashes(ctx context.Context, w *Report, h *header) {
	missing, extra, err := missingTxs(ctx, c.store, c.chainName, h)
	if err != nil {
		w.Unchecked = append(w.Unchecked, Unchecked{FromHeight: h.height, ToHeight: h.height, Error: err.Error()})
		return
	}
	if extra > 0 {
		l.Warn(fmt.Sprintf("Integrity check: height %d has %d stored transactions that are not in the block", h.height, extra))
	}
	for _, hash := range missing {
		w.Transactions = append(w.Transactions, TxGap{Height: h.height, TxHash: hash})
	}
}

func (c *Checker) header(height uint64) (*header, error) {
	if h, ok := c.headers[height]; ok {
		return h, nil
	}
	h, err := fetchHeader(c.source, height)
	if err != nil {
		return nil, err
	}
	c.headers[height] = h
	return h, nil
}

// fetchHeader gets a block from the RPC and reads the fields the check needs.
func fetchHeader(source Source, height uint64) (*header, error) {
	blocks := source.GetFromToBlocks(height, height)
	if len(blocks) == 0 || blocks[0] == nil {
		return nil, fmt.Errorf("block %d not available from the RPC", height)
	}
	block := blocks[0]
	if block.Error != nil {
		return nil, fmt.Errorf("block %d: rpc error %d: %s", height, block.Error.Code, block.Error.Message)
	}
	got, err := block.GetHeight()
	if err != nil {
		return nil, fmt.Errorf("block %d: %w", height, err)
	}
	if got != height {
		return nil, fmt.Errorf("asked the RPC for block %d, got %d", height, got)
	}
	hdr := block.Result.Block.Header
	numTxs, err := strconv.ParseUint(hdr.NumTxs, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("block %d: parse num_txs %q: %w", height, hdr.NumTxs, err)
	}
	totalTxs, err := strconv.ParseUint(hdr.TotalTxs, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("block %d: parse total_txs %q: %w", height, hdr.TotalTxs, err)
	}
	hashes, err := blockTxHashes(block.GetTxHashes())
	if err != nil {
		return nil, fmt.Errorf("block %d: %w", height, err)
	}
	if uint64(len(hashes)) != numTxs {
		return nil, fmt.Errorf("block %d: header says %d txs, block has %d", height, numTxs, len(hashes))
	}
	return &header{
		height:   height,
		time:     block.GetTimestamp(),
		numTxs:   numTxs,
		totalTxs: totalTxs,
		txHashes: hashes,
		block:    block,
	}, nil
}

// blockTxHashes hashes the raw transactions of a block the same way the decoder
// does for transaction_general.tx_hash: sha256 of the amino bytes.
func blockTxHashes(txs []string) ([][]byte, error) {
	hashes := make([][]byte, 0, len(txs))
	for _, tx := range txs {
		bz, err := base64.StdEncoding.DecodeString(tx)
		if err != nil {
			return nil, fmt.Errorf("decode tx: %w", err)
		}
		sum := sha256.Sum256(bz)
		hashes = append(hashes, sum[:])
	}
	return hashes, nil
}

// missingTxs returns the base64 hashes of the block's transactions that are not
// stored, and how many stored ones the block does not have.
func missingTxs(ctx context.Context, store Store, chainName string, h *header) ([]string, int, error) {
	stored, err := store.TxHashes(ctx, chainName, h.height, h.height, h.time.Add(-timeSlack), h.time.Add(timeSlack))
	if err != nil {
		return nil, 0, fmt.Errorf("read tx hashes at %d: %w", h.height, err)
	}
	have := make(map[string]struct{}, len(stored[h.height]))
	for _, hash := range stored[h.height] {
		have[string(hash)] = struct{}{}
	}
	var missing []string
	for _, hash := range h.txHashes {
		if _, ok := have[string(hash)]; ok {
			delete(have, string(hash))
			continue
		}
		missing = append(missing, base64.StdEncoding.EncodeToString(hash))
	}
	return missing, len(have), nil
}

func toSet(heights []uint64) map[uint64]struct{} {
	set := make(map[uint64]struct{}, len(heights))
	for _, h := range heights {
		set[h] = struct{}{}
	}
	return set
}

// sleep waits for d, returning false if ctx is cancelled first.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
