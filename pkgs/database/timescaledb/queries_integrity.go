package timescaledb

import (
	"context"
	"fmt"
	"time"

	s "github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/schema"
	"github.com/jackc/pgx/v5"
)

// Queries used by the integrity check and recover commands. Every query is bounded by
// both a height range and a timestamp range. This ensures TimescaleDB only opens the chunks of
// that window, and each one runs in its own read-only transaction with parallel
// workers off, keeping a long scan from competing with the live indexer.

// HeightBounds returns the lowest and highest stored block height of the chain.
// Ok is false when the chain has no blocks yet.
func (t *TimescaleDb) HeightBounds(ctx context.Context, chainName string) (lo, hi uint64, ok bool, err error) {
	query := fmt.Sprintf(`SELECT min(height), max(height) FROM %s WHERE chain_name = $1`, s.Blocks{}.TableName())
	var minH, maxH *int64
	if err := t.pool.QueryRow(ctx, query, chainName).Scan(&minH, &maxH); err != nil {
		return 0, 0, false, err
	}
	if minH == nil || maxH == nil {
		return 0, 0, false, nil
	}
	return uint64(*minH), uint64(*maxH), true, nil
}

// BlockHeights returns the stored block heights in [fromHeight, toHeight] whose
// timestamp is in [fromTime, toTime].
func (t *TimescaleDb) BlockHeights(
	ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time,
) ([]uint64, error) {
	query := fmt.Sprintf(`
	SELECT height FROM %s
	WHERE chain_name = $1 AND height BETWEEN $2 AND $3 AND timestamp BETWEEN $4 AND $5`,
		s.Blocks{}.TableName())
	return t.collectHeights(ctx, query, chainName, fromHeight, toHeight, fromTime, toTime)
}

// SigningHeights returns the block heights in [fromHeight, toHeight] that have a
// validator signing row with a timestamp in [fromTime, toTime].
func (t *TimescaleDb) SigningHeights(
	ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time,
) ([]uint64, error) {
	query := fmt.Sprintf(`
	SELECT block_height FROM %s
	WHERE chain_name = $1 AND block_height BETWEEN $2 AND $3 AND timestamp BETWEEN $4 AND $5`,
		s.ValidatorBlockSigning{}.TableName())
	return t.collectHeights(ctx, query, chainName, fromHeight, toHeight, fromTime, toTime)
}

// TxCountsByHeight returns the number of stored transactions per block height, only
// for the heights in [fromHeight, toHeight] that have any.
func (t *TimescaleDb) TxCountsByHeight(
	ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time,
) (map[uint64]uint64, error) {
	query := fmt.Sprintf(`
	SELECT block_height, count(*) FROM %s
	WHERE chain_name = $1 AND block_height BETWEEN $2 AND $3 AND timestamp BETWEEN $4 AND $5
	GROUP BY block_height`,
		s.TransactionGeneral{}.TableName())
	counts := make(map[uint64]uint64)
	err := t.readOnly(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, chainName, fromHeight, toHeight, fromTime, toTime)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var height, count uint64
			if err := rows.Scan(&height, &count); err != nil {
				return err
			}
			counts[height] = count
		}
		return rows.Err()
	})
	return counts, err
}

// TxHashes returns the stored transaction hashes per block height in [fromHeight, toHeight].
func (t *TimescaleDb) TxHashes(
	ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time,
) (map[uint64][][]byte, error) {
	query := fmt.Sprintf(`
	SELECT block_height, tx_hash FROM %s
	WHERE chain_name = $1 AND block_height BETWEEN $2 AND $3 AND timestamp BETWEEN $4 AND $5`,
		s.TransactionGeneral{}.TableName())
	hashes := make(map[uint64][][]byte)
	err := t.readOnly(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, chainName, fromHeight, toHeight, fromTime, toTime)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var height uint64
			var hash []byte
			if err := rows.Scan(&height, &hash); err != nil {
				return err
			}
			hashes[height] = append(hashes[height], hash)
		}
		return rows.Err()
	})
	return hashes, err
}

func (t *TimescaleDb) collectHeights(ctx context.Context, query string, args ...any) ([]uint64, error) {
	var heights []uint64
	err := t.readOnly(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		heights, err = pgx.CollectRows(rows, pgx.RowTo[uint64])
		return err
	})
	return heights, err
}

// readOnly runs fn in a read-only transaction without parallel workers. SET LOCAL
// only lasts until the end of the transaction, so the pooled connection is unaffected.
func (t *TimescaleDb) readOnly(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, t.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL max_parallel_workers_per_gather = 0"); err != nil {
			return err
		}
		return fn(tx)
	})
}

// StoredTx is a transaction_general row as the message check needs it.
type StoredTx struct {
	Height    uint64
	Hash      []byte
	Timestamp time.Time
	MsgTypes  []string
}

// StoredTxs returns the stored transactions in [fromHeight, toHeight] with their
// message types, which are the names of the message tables they have rows in.
func (t *TimescaleDb) StoredTxs(
	ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time,
) ([]StoredTx, error) {
	query := fmt.Sprintf(`
	SELECT block_height, tx_hash, timestamp, msg_types FROM %s
	WHERE chain_name = $1 AND block_height BETWEEN $2 AND $3 AND timestamp BETWEEN $4 AND $5`,
		s.TransactionGeneral{}.TableName())
	var txs []StoredTx
	err := t.readOnly(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, chainName, fromHeight, toHeight, fromTime, toTime)
		if err != nil {
			return err
		}
		txs, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (StoredTx, error) {
			var st StoredTx
			err := row.Scan(&st.Height, &st.Hash, &st.Timestamp, &st.MsgTypes)
			return st, err
		})
		return err
	})
	return txs, err
}

// TxHashesIn returns which of hashes have at least one row in table, a message
// table or address_tx.
func (t *TimescaleDb) TxHashesIn(
	ctx context.Context, chainName, table string, hashes [][]byte, fromTime, toTime time.Time,
) ([][]byte, error) {
	if !isTxTable(table) {
		return nil, fmt.Errorf("%q is not a message table", table)
	}
	query := fmt.Sprintf(`
	SELECT tx_hash FROM %s
	WHERE chain_name = $1 AND timestamp BETWEEN $2 AND $3 AND tx_hash = ANY($4)`,
		pgx.Identifier{table}.Sanitize())
	var found [][]byte
	err := t.readOnly(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, chainName, fromTime, toTime, hashes)
		if err != nil {
			return err
		}
		found, err = pgx.CollectRows(rows, pgx.RowTo[[]byte])
		return err
	})
	return found, err
}

// MessageCounters returns the message_counter values one transaction has in a message table.
func (t *TimescaleDb) MessageCounters(
	ctx context.Context, chainName, table string, hash []byte, timestamp time.Time,
) ([]int16, error) {
	if !isTxTable(table) || table == (s.AddressTx{}).TableName() {
		return nil, fmt.Errorf("%q is not a message table", table)
	}
	query := fmt.Sprintf(`
	SELECT DISTINCT message_counter FROM %s
	WHERE chain_name = $1 AND tx_hash = $2 AND timestamp = $3`,
		pgx.Identifier{table}.Sanitize())
	var counters []int16
	err := t.readOnly(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, chainName, hash, timestamp)
		if err != nil {
			return err
		}
		counters, err = pgx.CollectRows(rows, pgx.RowTo[int16])
		return err
	})
	return counters, err
}

// isTxTable reports whether table is address_tx or a message table (a hypertable
// with a message_counter column). The names come from msg_types, so they are
// checked against the schema before they are put into a query.
func isTxTable(table string) bool {
	if table == (s.AddressTx{}).TableName() {
		return true
	}
	for _, h := range s.Hypertables() {
		if h.Table.TableName() != table {
			continue
		}
		info, err := h.Table.GetTableInfo()
		if err != nil {
			return false
		}
		for _, col := range info.Columns {
			if col.Name == "message_counter" {
				return true
			}
		}
	}
	return false
}
