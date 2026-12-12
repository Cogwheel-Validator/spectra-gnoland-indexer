// Package integrity finds the data the indexer failed to store and inserts only that.
//
// The orchestrator writes a chunk's transactions and messages first, then the
// validator signings, and the blocks last, as the marker that the range is done.
// That ordering still leaves gaps: a transaction that could not be fetched is
// dropped without failing the chunk, and a chunk that fails is skipped by historic
// mode. The check compares the database with the chain:
//
//   - blocks and validator_block_signing must have a row for every height;
//   - transaction_general must hold every transaction of every block. The blocks
//     table does not store a block's transactions, but every header carries
//     TotalTxs, the consensus-checked running count of transactions up to and
//     including that block. So the number a height range should hold is
//     TotalTxs(to) - TotalTxs(from) + NumTxs(from), which takes two headers. Ranges
//     whose count matches are done; the others are split in half until single
//     heights remain, whose block transactions are then compared hash by hash;
//   - every stored transaction must have a row in each message table its msg_types
//     lists, and in address_tx. Recover goes further and compares the message
//     counters of every transaction it fetches.
//
// Recover takes a report (from a file, or from a scan running alongside it), and
// for each height re-reads what is stored, fetches only what is missing and writes
// it through the normal data processor, in the orchestrator's order.
package integrity

import (
	"context"
	"time"

	dataprocessor "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/data_processor"
	rpcClient "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/rpc_client"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/database/timescaledb"
)

const (
	DefaultWindow = 1000
	MaxWindow     = 10000
	// timeSlack widens the timestamp bounds of the queries. The height bounds are
	// exact; the timestamps only have to let TimescaleDB skip unrelated chunks.
	timeSlack = time.Second
)

// Store is the part of the database the check and recover read.
type Store interface {
	HeightBounds(ctx context.Context, chainName string) (lo, hi uint64, ok bool, err error)
	BlockHeights(ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time) ([]uint64, error)
	SigningHeights(ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time) ([]uint64, error)
	TxCountsByHeight(ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time) (map[uint64]uint64, error)
	TxHashes(ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time) (map[uint64][][]byte, error)
	StoredTxs(ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time) ([]timescaledb.StoredTx, error)
	TxHashesIn(ctx context.Context, chainName, table string, hashes [][]byte, fromTime, toTime time.Time) ([][]byte, error)
	MessageCounters(ctx context.Context, chainName, table string, hash []byte, timestamp time.Time) ([]int16, error)
}

// Source is the part of the query operator the check and recover use.
type Source interface {
	GetFromToBlocks(fromHeight uint64, toHeight uint64) []*rpcClient.BlockResponse
	GetFromToCommits(fromHeight uint64, toHeight uint64) ([]*rpcClient.CommitResponse, error)
	GetTransactions(txs []string) []*rpcClient.TxResponse
	GetLatestBlockHeight() (uint64, error)
}

// Processor is the part of the data processor recover writes through.
type Processor interface {
	ProcessBlocks(blocks []*rpcClient.BlockResponse, fromHeight uint64, toHeight uint64) error
	ProcessTransactions(transactions []dataprocessor.TransactionsData, compressEvents bool, fromHeight uint64, toHeight uint64) error
	ProcessMessages(transactions []dataprocessor.TransactionsData, fromHeight uint64, toHeight uint64) error
	ProcessValidatorSignings(commits []*rpcClient.CommitResponse, fromHeight uint64, toHeight uint64) error
}

// CheckOptions configures a scan.
type CheckOptions struct {
	// FromHeight and ToHeight default to the lowest and highest stored height.
	FromHeight uint64
	ToHeight   uint64
	// Window is the number of heights read per query, at most MaxWindow.
	Window uint64
	// Pause is the wait between windows.
	Pause time.Duration
}

// RecoverOptions configures a recover.
type RecoverOptions struct {
	// BatchSize is the number of heights written together.
	BatchSize int
	// Pause is the wait between batches.
	Pause          time.Duration
	CompressEvents bool
}

// header is what the check needs from one block.
type header struct {
	height   uint64
	time     time.Time
	numTxs   uint64
	totalTxs uint64
	txHashes [][]byte
	block    *rpcClient.BlockResponse
}
