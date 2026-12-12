package integrity

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"slices"
	"time"

	dataprocessor "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/data_processor"
	rpcClient "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/rpc_client"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/database/timescaledb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testChain = "gnoland"

var genesis = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// fakeChain serves blocks, commits and txs like the query operator does.
type fakeChain struct {
	blocks      map[uint64]*rpcClient.BlockResponse
	txs         map[string]*rpcClient.TxResponse // by base64 hash
	tip         uint64
	blockCalls  int
	unavailable map[string]bool // tx hashes the RPC fails to return
	// tables is the message table of each message of a raw tx, by counter.
	tables    map[string][]string
	rawByHash map[string]string
}

// txTables is the message layout of the i-th tx of a block: the second one has two
// messages of the same type, which only the per counter check tells apart.
func txTables(i int) []string {
	if i == 0 {
		return []string{"vm_msg_call"}
	}
	return []string{"bank_msg_send", "vm_msg_call", "vm_msg_call"}
}

func (c *fakeChain) decode(rawTx string) []string { return c.tables[rawTx] }

// newFakeChain builds blocks 1..n, txsAt(h) giving the number of txs at height h.
func newFakeChain(n uint64, txsAt func(uint64) int) *fakeChain {
	c := &fakeChain{
		blocks:      map[uint64]*rpcClient.BlockResponse{},
		txs:         map[string]*rpcClient.TxResponse{},
		tip:         n,
		unavailable: map[string]bool{},
		tables:      map[string][]string{},
		rawByHash:   map[string]string{},
	}
	var total int
	for h := uint64(1); h <= n; h++ {
		var raw []string
		for i := range txsAt(h) {
			tx := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "tx-%d-%d", h, i))
			raw = append(raw, tx)
			hash := hashOf(tx)
			resp := rpcClient.NewTestTxResponse(hash, h)
			resp.Result.Tx = tx
			c.txs[hash] = resp
			c.tables[tx] = txTables(i)
			c.rawByHash[hash] = tx
		}
		total += len(raw)
		b := rpcClient.NewTestBlockResponse(h, "test-1").WithTransactions(raw)
		b.Result.Block.Header.Time = genesis.Add(time.Duration(h) * 5 * time.Second)
		b.Result.Block.Header.TotalTxs = strconv.Itoa(total)
		c.blocks[h] = b
	}
	return c
}

func hashOf(rawTx string) string {
	bz, _ := base64.StdEncoding.DecodeString(rawTx)
	sum := sha256.Sum256(bz)
	return base64.StdEncoding.EncodeToString(sum[:])
}

func (c *fakeChain) GetFromToBlocks(from, to uint64) []*rpcClient.BlockResponse {
	var out []*rpcClient.BlockResponse
	for h := from; h <= to; h++ {
		c.blockCalls++
		out = append(out, c.blocks[h])
	}
	return out
}

func (c *fakeChain) GetFromToCommits(from, to uint64) ([]*rpcClient.CommitResponse, error) {
	var out []*rpcClient.CommitResponse
	for h := from; h <= to; h++ {
		cr := &rpcClient.CommitResponse{}
		cr.Result.SignedHeader.Header = c.blocks[h].Result.Block.Header
		out = append(out, cr)
	}
	return out, nil
}

func (c *fakeChain) GetTransactions(hashes []string) []*rpcClient.TxResponse {
	out := make([]*rpcClient.TxResponse, len(hashes))
	for i, h := range hashes {
		if !c.unavailable[h] {
			out[i] = c.txs[h]
		}
	}
	return out
}

func (c *fakeChain) GetLatestBlockHeight() (uint64, error) { return c.tip, nil }

// fakeDB is the stored state; it implements both Store and Processor.
type fakeDB struct {
	chain     *fakeChain
	blocks    map[uint64]bool
	signings  map[uint64]bool
	txs       map[uint64]map[string]bool // height -> raw hash
	msgs      map[string]map[string]map[int16]bool // table -> raw hash -> counters
	addresses map[string]bool                      // raw hashes with address_tx rows
	writes    int
	msgWrites int
	failTxAt  map[uint64]bool
}

func newFakeDB(c *fakeChain) *fakeDB {
	return &fakeDB{
		chain:     c,
		blocks:    map[uint64]bool{},
		signings:  map[uint64]bool{},
		txs:       map[uint64]map[string]bool{},
		msgs:      map[string]map[string]map[int16]bool{},
		addresses: map[string]bool{},
		failTxAt:  map[uint64]bool{},
	}
}

// fill stores the whole chain.
func (d *fakeDB) fill(c *fakeChain) {
	for h, b := range c.blocks {
		d.blocks[h], d.signings[h] = true, true
		for _, raw := range b.GetTxHashes() {
			d.addTx(h, hashOf(raw))
			d.addMessages(raw)
		}
	}
}

func rawHash(b64 string) string {
	raw, _ := base64.StdEncoding.DecodeString(b64)
	return string(raw)
}

func (d *fakeDB) addTx(h uint64, b64 string) {
	if d.txs[h] == nil {
		d.txs[h] = map[string]bool{}
	}
	d.txs[h][rawHash(b64)] = true
}

func (d *fakeDB) addMessages(rawTx string) {
	hash := rawHash(hashOf(rawTx))
	for counter, table := range d.chain.tables[rawTx] {
		if d.msgs[table] == nil {
			d.msgs[table] = map[string]map[int16]bool{}
		}
		if d.msgs[table][hash] == nil {
			d.msgs[table][hash] = map[int16]bool{}
		}
		d.msgs[table][hash][int16(counter)] = true
	}
	d.addresses[hash] = true
}

func (d *fakeDB) dropTx(c *fakeChain, h uint64, i int) {
	delete(d.txs[h], rawHash(hashOf(c.blocks[h].GetTxHashes()[i])))
}

func (d *fakeDB) dropMessage(c *fakeChain, h uint64, i int, table string, counter int16) {
	delete(d.msgs[table][rawHash(hashOf(c.blocks[h].GetTxHashes()[i]))], counter)
}

func (d *fakeDB) HeightBounds(context.Context, string) (uint64, uint64, bool, error) {
	var lo, hi uint64
	for h := range d.blocks {
		if lo == 0 || h < lo {
			lo = h
		}
		hi = max(hi, h)
	}
	return lo, hi, lo != 0, nil
}

func heightsIn(set map[uint64]bool, from, to uint64) []uint64 {
	var out []uint64
	for h := range set {
		if h >= from && h <= to {
			out = append(out, h)
		}
	}
	return out
}

func (d *fakeDB) BlockHeights(_ context.Context, _ string, from, to uint64, _, _ time.Time) ([]uint64, error) {
	return heightsIn(d.blocks, from, to), nil
}

func (d *fakeDB) SigningHeights(_ context.Context, _ string, from, to uint64, _, _ time.Time) ([]uint64, error) {
	return heightsIn(d.signings, from, to), nil
}

func (d *fakeDB) TxCountsByHeight(_ context.Context, _ string, from, to uint64, _, _ time.Time) (map[uint64]uint64, error) {
	out := map[uint64]uint64{}
	for h, set := range d.txs {
		if h >= from && h <= to && len(set) > 0 {
			out[h] = uint64(len(set))
		}
	}
	return out, nil
}

func (d *fakeDB) TxHashes(_ context.Context, _ string, from, to uint64, _, _ time.Time) (map[uint64][][]byte, error) {
	out := map[uint64][][]byte{}
	for h, set := range d.txs {
		if h >= from && h <= to {
			for hash := range set {
				out[h] = append(out[h], []byte(hash))
			}
		}
	}
	return out, nil
}

func (d *fakeDB) StoredTxs(_ context.Context, _ string, from, to uint64, _, _ time.Time) ([]timescaledb.StoredTx, error) {
	var out []timescaledb.StoredTx
	for h, set := range d.txs {
		if h < from || h > to {
			continue
		}
		for hash := range set {
			rawTx := d.chain.rawByHash[base64.StdEncoding.EncodeToString([]byte(hash))]
			var types []string
			for _, table := range d.chain.tables[rawTx] {
				if !slices.Contains(types, table) {
					types = append(types, table)
				}
			}
			out = append(out, timescaledb.StoredTx{
				Height: h, Hash: []byte(hash), Timestamp: d.chain.blocks[h].GetTimestamp(), MsgTypes: types,
			})
		}
	}
	return out, nil
}

func (d *fakeDB) TxHashesIn(_ context.Context, _, table string, hashes [][]byte, _, _ time.Time) ([][]byte, error) {
	var out [][]byte
	for _, h := range hashes {
		if table == addressTxTable && d.addresses[string(h)] || len(d.msgs[table][string(h)]) > 0 {
			out = append(out, h)
		}
	}
	return out, nil
}

func (d *fakeDB) MessageCounters(_ context.Context, _, table string, hash []byte, _ time.Time) ([]int16, error) {
	var out []int16
	for c := range d.msgs[table][string(hash)] {
		out = append(out, c)
	}
	return out, nil
}

func (d *fakeDB) ProcessBlocks(blocks []*rpcClient.BlockResponse, _, _ uint64) error {
	for _, b := range blocks {
		h, _ := b.GetHeight()
		d.blocks[h] = true
		d.writes++
	}
	return nil
}

func (d *fakeDB) ProcessTransactions(txs []dataprocessor.TransactionsData, _ bool, _, _ uint64) error {
	for _, tx := range txs {
		if d.failTxAt[tx.BlockHeight] {
			return errors.New("insert failed")
		}
	}
	for _, tx := range txs {
		d.addTx(tx.BlockHeight, hashOf(tx.Response.Result.Tx))
		d.writes++
	}
	return nil
}

func (d *fakeDB) ProcessMessages(txs []dataprocessor.TransactionsData, _, _ uint64) error {
	for _, tx := range txs {
		d.addMessages(tx.Response.Result.Tx)
		d.msgWrites++
	}
	return nil
}

func (d *fakeDB) ProcessValidatorSignings(commits []*rpcClient.CommitResponse, _, _ uint64) error {
	for _, c := range commits {
		h, _ := c.GetHeight()
		d.signings[h] = true
		d.writes++
	}
	return nil
}

func newTestRecoverer(db *fakeDB, chain *fakeChain, opts RecoverOptions) *Recoverer {
	r := NewRecoverer(db, chain, db, testChain, opts)
	r.decode = chain.decode
	return r
}

func everyThird(h uint64) int {
	if h%3 == 0 {
		return 2
	}
	return 0
}

func TestCheckCleanRangeOnlyReadsWindowEdges(t *testing.T) {
	chain := newFakeChain(1000, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)

	report, err := NewChecker(db, chain, testChain).Scan(context.Background(), CheckOptions{Window: 100}, nil)
	require.NoError(t, err)
	assert.True(t, report.IsClean(), report.Summary())
	assert.Equal(t, uint64(1), report.FromHeight)
	assert.Equal(t, uint64(1000), report.ToHeight)
	// Two headers per window and nothing else when the counts match.
	assert.Equal(t, 20, chain.blockCalls)
}

func TestCheckFindsEveryKindOfGap(t *testing.T) {
	chain := newFakeChain(1000, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)

	delete(db.blocks, 1000)  // last height, also a window edge
	delete(db.signings, 450) // signing only
	delete(db.blocks, 451)
	db.dropTx(chain, 3, 0)   // first window, near the edge
	db.dropTx(chain, 300, 1) // last height of a window
	db.dropTx(chain, 600, 0) // both txs of a height
	db.dropTx(chain, 600, 1)

	opts := CheckOptions{FromHeight: 1, ToHeight: 1000, Window: 100}
	report, err := NewChecker(db, chain, testChain).Scan(context.Background(), opts, nil)
	require.NoError(t, err)

	assert.ElementsMatch(t, []HeightGap{
		{Height: 450, Signing: true},
		{Height: 451, Block: true},
		{Height: 1000, Block: true},
	}, report.Heights)
	assert.ElementsMatch(t, []TxGap{
		{Height: 3, TxHash: hashOf(chain.blocks[3].GetTxHashes()[0])},
		{Height: 300, TxHash: hashOf(chain.blocks[300].GetTxHashes()[1])},
		{Height: 600, TxHash: hashOf(chain.blocks[600].GetTxHashes()[0])},
		{Height: 600, TxHash: hashOf(chain.blocks[600].GetTxHashes()[1])},
	}, report.Transactions)
	assert.Empty(t, report.Unchecked)
}

func TestCheckReportsUnavailableBlocksAsUnchecked(t *testing.T) {
	chain := newFakeChain(300, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	delete(chain.blocks, 150)

	report, err := NewChecker(db, chain, testChain).Scan(context.Background(), CheckOptions{Window: 100}, nil)
	require.NoError(t, err)
	// The window's edges are there, so the block checks still ran; the tx counts
	// matched without needing height 150.
	assert.Empty(t, report.Unchecked)

	delete(chain.blocks, 200)
	report, err = NewChecker(db, chain, testChain).Scan(context.Background(), CheckOptions{Window: 100}, nil)
	require.NoError(t, err)
	assert.Equal(t, []Unchecked{{FromHeight: 101, ToHeight: 200, Error: "block 200 not available from the RPC"}}, report.Unchecked)
}

func TestCheckRejectsTooLargeWindow(t *testing.T) {
	chain := newFakeChain(10, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	_, err := NewChecker(db, chain, testChain).Scan(context.Background(), CheckOptions{Window: MaxWindow + 1}, nil)
	assert.Error(t, err)
}

func TestRecoverFromReport(t *testing.T) {
	chain := newFakeChain(500, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	// A height that failed whole, as a skipped historic chunk leaves it.
	delete(db.blocks, 99)
	delete(db.signings, 99)
	db.dropTx(chain, 99, 0)
	db.dropTx(chain, 99, 1)
	db.dropTx(chain, 201, 1)
	delete(db.signings, 400)

	checker := NewChecker(db, chain, testChain)
	report, err := checker.Scan(context.Background(), CheckOptions{Window: 100}, nil)
	require.NoError(t, err)
	require.False(t, report.IsClean())

	// Round trip through the file, the way the two commands hand it over.
	path := filepath.Join(t.TempDir(), "report.json")
	require.NoError(t, report.WriteFile(path))
	loaded, err := ReadReport(path)
	require.NoError(t, err)

	remaining, err := newTestRecoverer(db, chain, RecoverOptions{BatchSize: 2}).Recover(context.Background(), loaded)
	require.NoError(t, err)
	assert.True(t, remaining.IsClean(), remaining.Summary())
	// 2+1 txs, 2 signings and 1 block.
	assert.Equal(t, 6, db.writes)

	again, err := checker.Scan(context.Background(), CheckOptions{Window: 100}, nil)
	require.NoError(t, err)
	assert.True(t, again.IsClean(), again.Summary())

	// The same report again is a no-op: every height is re-read first.
	db.writes, db.msgWrites = 0, 0
	remaining, err = newTestRecoverer(db, chain, RecoverOptions{}).Recover(context.Background(), loaded)
	require.NoError(t, err)
	assert.True(t, remaining.IsClean())
	assert.Zero(t, db.writes)
	assert.Zero(t, db.msgWrites)
}

func TestRecoverWithholdsBlockWhileTxsAreMissing(t *testing.T) {
	chain := newFakeChain(30, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	delete(db.blocks, 12)
	db.dropTx(chain, 12, 0)
	delete(db.blocks, 15)
	db.dropTx(chain, 15, 1)
	chain.unavailable[hashOf(chain.blocks[12].GetTxHashes()[0])] = true

	checker := NewChecker(db, chain, testChain)
	report, err := checker.Scan(context.Background(), CheckOptions{}, nil)
	require.NoError(t, err)

	remaining, err := newTestRecoverer(db, chain, RecoverOptions{}).Recover(context.Background(), report)
	require.NoError(t, err)
	assert.False(t, db.blocks[12], "block 12 must wait for its tx")
	assert.True(t, db.blocks[15], "height 15 is not held back by height 12")
	assert.Equal(t, []HeightGap{{Height: 12, Block: true, Error: remaining.Heights[0].Error}}, remaining.Heights)
	assert.Contains(t, remaining.Heights[0].Error, "not available from the RPC")
	assert.Len(t, remaining.Transactions, 1)
}

func TestRecoverIsolatesFailingHeightInBatch(t *testing.T) {
	chain := newFakeChain(30, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	db.dropTx(chain, 6, 0)
	db.dropTx(chain, 9, 0)
	db.failTxAt[6] = true

	report, err := NewChecker(db, chain, testChain).Scan(context.Background(), CheckOptions{}, nil)
	require.NoError(t, err)
	remaining, err := newTestRecoverer(db, chain, RecoverOptions{}).Recover(context.Background(), report)
	require.NoError(t, err)
	require.Len(t, remaining.Transactions, 1)
	assert.Equal(t, uint64(6), remaining.Transactions[0].Height)
	assert.Len(t, db.txs[9], 2)
}

func TestScanAndRecover(t *testing.T) {
	chain := newFakeChain(400, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	delete(db.blocks, 1)
	db.dropTx(chain, 333, 0)
	delete(db.signings, 400)

	checker := NewChecker(db, chain, testChain)
	remaining, err := newTestRecoverer(db, chain, RecoverOptions{}).
		ScanAndRecover(context.Background(), checker, CheckOptions{FromHeight: 1, Window: 100})
	require.NoError(t, err)
	assert.True(t, remaining.IsClean(), remaining.Summary())
	assert.Equal(t, uint64(1), remaining.FromHeight)
	assert.Equal(t, uint64(400), remaining.ToHeight)

	again, err := checker.Scan(context.Background(), CheckOptions{FromHeight: 1}, nil)
	require.NoError(t, err)
	assert.True(t, again.IsClean(), again.Summary())
}

func TestRecoverStopsOnCancelAndKeepsTheRest(t *testing.T) {
	chain := newFakeChain(30, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	delete(db.blocks, 3)
	delete(db.blocks, 6)

	report, err := NewChecker(db, chain, testChain).Scan(context.Background(), CheckOptions{}, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	remaining, err := newTestRecoverer(db, chain, RecoverOptions{}).Recover(ctx, report)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Len(t, remaining.Heights, 2)
	assert.Zero(t, db.writes)
}

func TestCheckFindsMissingMessageTables(t *testing.T) {
	chain := newFakeChain(300, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	// A whole table of a tx, and address_tx of another.
	db.dropMessage(chain, 30, 1, "bank_msg_send", 0)
	delete(db.addresses, rawHash(hashOf(chain.blocks[201].GetTxHashes()[0])))
	// One of two messages of the same table: only the counter check sees it.
	db.dropMessage(chain, 99, 1, "vm_msg_call", 2)

	report, err := NewChecker(db, chain, testChain).Scan(context.Background(), CheckOptions{Window: 100}, nil)
	require.NoError(t, err)
	assert.Equal(t, []MessageGap{
		{Height: 30, TxHash: hashOf(chain.blocks[30].GetTxHashes()[1]), Tables: []string{"bank_msg_send"}},
		{Height: 201, TxHash: hashOf(chain.blocks[201].GetTxHashes()[0]), Tables: []string{"address_tx"}},
	}, report.Messages)
	assert.Empty(t, report.Heights)
	assert.Empty(t, report.Transactions)
}

func TestRecoverWritesOnlyMessagesOfStoredTxs(t *testing.T) {
	chain := newFakeChain(300, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	db.dropMessage(chain, 30, 1, "bank_msg_send", 0)
	db.dropMessage(chain, 30, 1, "vm_msg_call", 2)

	checker := NewChecker(db, chain, testChain)
	report, err := checker.Scan(context.Background(), CheckOptions{Window: 100}, nil)
	require.NoError(t, err)
	require.Len(t, report.Messages, 1)

	remaining, err := newTestRecoverer(db, chain, RecoverOptions{}).Recover(context.Background(), report)
	require.NoError(t, err)
	assert.True(t, remaining.IsClean(), remaining.Summary())
	assert.Equal(t, 1, db.msgWrites)
	assert.Zero(t, db.writes, "transaction_general and blocks were complete")
	assert.True(t, db.msgs["vm_msg_call"][rawHash(hashOf(chain.blocks[30].GetTxHashes()[1]))][2])
}

func TestRecoverReportsMessageCountersItCouldNotStore(t *testing.T) {
	chain := newFakeChain(30, everyThird)
	db := newFakeDB(chain)
	db.fill(chain)
	db.dropTx(chain, 9, 1)
	db.dropMessage(chain, 9, 1, "vm_msg_call", 1)

	report, err := NewChecker(db, chain, testChain).Scan(context.Background(), CheckOptions{}, nil)
	require.NoError(t, err)
	r := newTestRecoverer(db, chain, RecoverOptions{})
	// The node now decodes the tx with one message more than gets written.
	r.decode = func(raw string) []string { return append(chain.decode(raw), "vm_msg_run") }
	remaining, err := r.Recover(context.Background(), report)
	require.NoError(t, err)
	require.Len(t, remaining.Messages, 1)
	assert.Equal(t, []string{"vm_msg_run#3"}, remaining.Messages[0].Tables)
	assert.Equal(t, "still missing after recover", remaining.Messages[0].Error)
}
