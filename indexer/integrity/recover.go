package integrity

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"

	dataprocessor "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/data_processor"
	rpcClient "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/rpc_client"
)

const DefaultBatchSize = 10

// Recoverer writes what a report lists as missing.
//
// It never trusts the report alone: before writing a height it reads the height's
// rows again and fetches only what is still missing, so a stale report, or one that
// overlaps a running indexer, writes nothing twice. The writes follow the
// orchestrator's order: messages and address_tx, then transaction_general, then the
// validator signing, and the block row last. A transaction_general row therefore
// means its messages are stored, and a block row means the whole height is.
// Stored transactions with message rows missing only get their messages written.
// Every transaction recover writes is checked afterwards down to the message
// counter, using the decoder to learn which table each message belongs in.
type Recoverer struct {
	store     Store
	source    Source
	processor Processor
	chainName string
	opts      RecoverOptions
	// decode returns the table of each message of a raw tx, indexed by message counter.
	decode func(rawTx string) []string
}

func NewRecoverer(store Store, source Source, processor Processor, chainName string, opts RecoverOptions) *Recoverer {
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultBatchSize
	}
	return &Recoverer{
		store: store, source: source, processor: processor, chainName: chainName, opts: opts,
		decode: decodeMessageTables,
	}
}

// heightState is what one height is missing right now.
type heightState struct {
	block      bool
	signing    bool
	missingTxs []string
	// messages are stored transactions with message or address_tx rows missing.
	messages []MessageGap
}

func (s heightState) complete() bool {
	return !s.block && !s.signing && len(s.missingTxs) == 0 && len(s.messages) == 0
}

func (s heightState) describe() string {
	var parts []string
	if s.block {
		parts = append(parts, "block")
	}
	if s.signing {
		parts = append(parts, "signing")
	}
	if len(s.missingTxs) > 0 {
		parts = append(parts, fmt.Sprintf("%d txs", len(s.missingTxs)))
	}
	if len(s.messages) > 0 {
		parts = append(parts, fmt.Sprintf("messages of %d txs", len(s.messages)))
	}
	return strings.Join(parts, ", ")
}

// work is one height being recovered.
type work struct {
	header *header
	state  heightState
	// txs are not in transaction_general; msgTxs are, but miss message rows.
	txs    []dataprocessor.TransactionsData
	msgTxs []dataprocessor.TransactionsData
	commit *rpcClient.CommitResponse
	err    error
}

// Recover writes the gaps of report and returns what is still missing afterwards,
// in the same format. Unchecked ranges are carried over as they are: run check on
// them again once the RPC serves them.
//
// When ctx is cancelled the heights not reached yet are returned as remaining,
// together with the context's error.
func (r *Recoverer) Recover(ctx context.Context, report *Report) (*Report, error) {
	remaining := newReport(r.chainName, report.FromHeight, report.ToHeight)
	remaining.Unchecked = append(remaining.Unchecked, report.Unchecked...)
	if report.ChainName != "" && report.ChainName != r.chainName {
		return nil, fmt.Errorf("the report is for chain %s, the indexer is configured for %s", report.ChainName, r.chainName)
	}

	heights := report.GapHeights()
	for i := 0; i < len(heights); i += r.opts.BatchSize {
		batch := heights[i:min(i+r.opts.BatchSize, len(heights))]
		if ctx.Err() != nil {
			copyGaps(remaining, report, heights[i:], ctx.Err().Error())
			return remaining, ctx.Err()
		}
		r.recoverBatch(ctx, batch, report, remaining)
		if i+len(batch) < len(heights) && !sleep(ctx, r.opts.Pause) {
			copyGaps(remaining, report, heights[i+len(batch):], ctx.Err().Error())
			return remaining, ctx.Err()
		}
	}
	return remaining, nil
}

// ScanAndRecover scans like Checker.Scan and recovers every window right after it
// is checked, so the scan never runs far ahead of the writes.
func (r *Recoverer) ScanAndRecover(ctx context.Context, c *Checker, opts CheckOptions) (*Report, error) {
	remaining := newReport(r.chainName, 0, 0)
	scanned, err := c.Scan(ctx, opts, func(w *Report) error {
		left, err := r.Recover(ctx, w)
		if left != nil {
			remaining.merge(left)
		}
		return err
	})
	if scanned == nil {
		return nil, err
	}
	l.Info(fmt.Sprintf("Integrity scan found %s", scanned.Summary()))
	remaining.FromHeight, remaining.ToHeight = scanned.FromHeight, scanned.ToHeight
	return remaining, err
}

func (r *Recoverer) recoverBatch(ctx context.Context, heights []uint64, report, remaining *Report) {
	works := make([]*work, 0, len(heights))
	for _, height := range heights {
		h, err := fetchHeader(r.source, height)
		if err != nil {
			copyGaps(remaining, report, []uint64{height}, err.Error())
			continue
		}
		state, err := r.state(ctx, h)
		if err != nil {
			copyGaps(remaining, report, []uint64{height}, err.Error())
			continue
		}
		if state.complete() {
			l.Info(fmt.Sprintf("Recover: height %d is already complete", height))
			continue
		}
		l.Info(fmt.Sprintf("Recover: height %d missing %s", height, state.describe()))
		works = append(works, &work{header: h, state: state})
	}
	if len(works) == 0 {
		return
	}
	lo, hi := works[0].header.height, works[len(works)-1].header.height

	r.fetchTxs(works)
	r.writeEach(filter(works, func(w *work) bool { return len(w.txs)+len(w.msgTxs) > 0 }), lo, hi, r.writeTxs)

	r.fetchCommits(filter(works, func(w *work) bool { return w.state.signing }))
	r.writeEach(filter(works, func(w *work) bool { return w.state.signing }), lo, hi, r.writeSignings)

	// The block row is the completion marker, so it waits for everything else.
	r.writeEach(filter(works, func(w *work) bool { return w.state.block }), lo, hi, r.writeBlocks)

	for _, w := range works {
		after, err := r.state(ctx, w.header)
		if err == nil {
			err = r.verifyMessages(ctx, w, &after)
		}
		switch {
		case err != nil:
			addState(remaining, w.header.height, w.state, "verify: "+err.Error())
		case !after.complete():
			msg := "still missing after recover"
			if w.err != nil {
				msg = w.err.Error()
			}
			l.Error(fmt.Sprintf("Recover: height %d still missing %s: %s", w.header.height, after.describe(), msg))
			addState(remaining, w.header.height, after, msg)
		default:
			l.Info(fmt.Sprintf("Recover: height %d complete", w.header.height))
		}
	}
}

// state reads what is stored for one height and compares it with the block.
func (r *Recoverer) state(ctx context.Context, h *header) (heightState, error) {
	from, to := h.time.Add(-timeSlack), h.time.Add(timeSlack)
	blocks, err := r.store.BlockHeights(ctx, r.chainName, h.height, h.height, from, to)
	if err != nil {
		return heightState{}, fmt.Errorf("read block %d: %w", h.height, err)
	}
	signings, err := r.store.SigningHeights(ctx, r.chainName, h.height, h.height, from, to)
	if err != nil {
		return heightState{}, fmt.Errorf("read signing %d: %w", h.height, err)
	}
	missing, _, err := missingTxs(ctx, r.store, r.chainName, h)
	if err != nil {
		return heightState{}, err
	}
	stored, err := r.store.StoredTxs(ctx, r.chainName, h.height, h.height, from, to)
	if err != nil {
		return heightState{}, fmt.Errorf("read transactions %d: %w", h.height, err)
	}
	messages, err := messageGaps(ctx, r.store, r.chainName, stored)
	if err != nil {
		return heightState{}, err
	}
	return heightState{
		block:      len(blocks) == 0,
		signing:    len(signings) == 0,
		missingTxs: missing,
		messages:   messages,
	}, nil
}

// verifyMessages compares every transaction the work wrote with its stored rows
// down to the message counter, and puts what is missing into state.messages.
func (r *Recoverer) verifyMessages(ctx context.Context, w *work, state *heightState) error {
	pending := make(map[string]struct{}, len(state.missingTxs))
	for _, hash := range state.missingTxs {
		pending[hash] = struct{}{}
	}
	byHash := make(map[string]int, len(state.messages))
	for i, g := range state.messages {
		byHash[g.TxHash] = i
	}
	for _, tx := range slices.Concat(w.txs, w.msgTxs) {
		hash := tx.Response.GetHash()
		if _, ok := pending[hash]; ok {
			continue // reported as a missing transaction already
		}
		raw, err := base64.StdEncoding.DecodeString(hash)
		if err != nil {
			return fmt.Errorf("decode tx hash %s: %w", hash, err)
		}
		missing, err := missingCounters(ctx, r.store, r.chainName, raw, r.decode(tx.Response.Result.Tx), tx.Timestamp)
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			continue
		}
		if i, ok := byHash[hash]; ok {
			state.messages[i].Tables = missing
		} else {
			state.messages = append(state.messages, MessageGap{Height: w.header.height, TxHash: hash, Tables: missing})
		}
	}
	return nil
}

// fetchTxs gets the missing transactions of every height in one fan out.
func (r *Recoverer) fetchTxs(works []*work) {
	var hashes []string
	for _, w := range works {
		hashes = append(hashes, w.state.missingTxs...)
		for _, g := range w.state.messages {
			hashes = append(hashes, g.TxHash)
		}
	}
	if len(hashes) == 0 {
		return
	}
	byHash := make(map[string]*rpcClient.TxResponse, len(hashes))
	for _, tx := range r.source.GetTransactions(hashes) {
		if tx != nil && tx.Error == nil {
			byHash[tx.GetHash()] = tx
		}
	}
	for _, w := range works {
		msgHashes := make([]string, len(w.state.messages))
		for i, g := range w.state.messages {
			msgHashes[i] = g.TxHash
		}
		var err error
		if w.txs, err = txData(w.header, w.state.missingTxs, byHash); err == nil {
			w.msgTxs, err = txData(w.header, msgHashes, byHash)
		}
		if err != nil {
			w.err, w.txs, w.msgTxs = err, nil, nil
		}
	}
}

func txData(h *header, hashes []string, byHash map[string]*rpcClient.TxResponse) ([]dataprocessor.TransactionsData, error) {
	out := make([]dataprocessor.TransactionsData, 0, len(hashes))
	for _, hash := range hashes {
		tx, ok := byHash[hash]
		if !ok {
			return nil, fmt.Errorf("tx %s not available from the RPC", hash)
		}
		out = append(out, dataprocessor.TransactionsData{Response: tx, Timestamp: h.time, BlockHeight: h.height})
	}
	return out, nil
}

func (r *Recoverer) fetchCommits(works []*work) {
	for _, w := range works {
		if w.err != nil {
			continue
		}
		commits, err := r.source.GetFromToCommits(w.header.height, w.header.height)
		if err != nil || len(commits) == 0 || commits[0] == nil {
			w.err = fmt.Errorf("commit %d not available from the RPC: %v", w.header.height, err)
			continue
		}
		w.commit = commits[0]
	}
}

// writeEach writes all works in one go, and if that fails, one height at a time,
// so one bad height doesn't hold back the rest of the batch. Works that already
// failed an earlier step are skipped.
func (r *Recoverer) writeEach(works []*work, lo, hi uint64, write func([]*work, uint64, uint64) error) {
	works = filter(works, func(w *work) bool { return w.err == nil })
	if len(works) == 0 {
		return
	}
	err := write(works, lo, hi)
	if err == nil {
		return
	}
	if len(works) == 1 {
		works[0].err = err
		return
	}
	l.Warn(fmt.Sprintf("Recover: batch %d-%d failed, retrying one height at a time", lo, hi), "error", err)
	for _, w := range works {
		if err := write([]*work{w}, w.header.height, w.header.height); err != nil {
			w.err = err
		}
	}
}

func (r *Recoverer) writeTxs(works []*work, lo, hi uint64) error {
	var txs, msgTxs []dataprocessor.TransactionsData
	for _, w := range works {
		txs = append(txs, w.txs...)
		msgTxs = append(msgTxs, w.msgTxs...)
	}
	// Messages first: a transaction_general row is what marks the tx as stored.
	// Rows that already exist are skipped by the insert.
	if err := r.processor.ProcessMessages(slices.Concat(txs, msgTxs), lo, hi); err != nil {
		return err
	}
	if len(txs) == 0 {
		return nil
	}
	return r.processor.ProcessTransactions(txs, r.opts.CompressEvents, lo, hi)
}

func (r *Recoverer) writeSignings(works []*work, lo, hi uint64) error {
	commits := make([]*rpcClient.CommitResponse, 0, len(works))
	for _, w := range works {
		commits = append(commits, w.commit)
	}
	return r.processor.ProcessValidatorSignings(commits, lo, hi)
}

func (r *Recoverer) writeBlocks(works []*work, lo, hi uint64) error {
	blocks := make([]*rpcClient.BlockResponse, 0, len(works))
	for _, w := range works {
		blocks = append(blocks, w.header.block)
	}
	return r.processor.ProcessBlocks(blocks, lo, hi)
}

func filter(works []*work, keep func(*work) bool) []*work {
	var out []*work
	for _, w := range works {
		if keep(w) {
			out = append(out, w)
		}
	}
	return out
}

// copyGaps adds the report's gaps at heights to remaining, with errMsg.
func copyGaps(remaining, report *Report, heights []uint64, errMsg string) {
	set := toSet(heights)
	for _, g := range report.Heights {
		if _, ok := set[g.Height]; ok {
			g.Error = errMsg
			remaining.Heights = append(remaining.Heights, g)
		}
	}
	for _, g := range report.Transactions {
		if _, ok := set[g.Height]; ok {
			g.Error = errMsg
			remaining.Transactions = append(remaining.Transactions, g)
		}
	}
	for _, g := range report.Messages {
		if _, ok := set[g.Height]; ok {
			g.Error = errMsg
			remaining.Messages = append(remaining.Messages, g)
		}
	}
}

func addState(remaining *Report, height uint64, s heightState, errMsg string) {
	if s.block || s.signing {
		remaining.Heights = append(remaining.Heights, HeightGap{Height: height, Block: s.block, Signing: s.signing, Error: errMsg})
	}
	for _, hash := range s.missingTxs {
		remaining.Transactions = append(remaining.Transactions, TxGap{Height: height, TxHash: hash, Error: errMsg})
	}
	for _, g := range s.messages {
		g.Error = errMsg
		remaining.Messages = append(remaining.Messages, g)
	}
}
