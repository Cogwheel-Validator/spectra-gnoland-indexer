package timescaledb

import (
	"context"
	"fmt"
	"time"

	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/eventaddr"
	s "github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/schema"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Queries used by the "repair-events" command.
//
// Indexers before the fix kept only "@type" of the typed events (/bank.TransferEvent,
// /tm.StorageDepositEvent, ...), whose data is not in "attrs" but at the top level
// of the event. Such an event is stored with an at_type other than /tm.Event and no
// attributes, which is how the broken rows are found. A repaired row has the
// attributes, so it is not rewritten again and the repair can be rerun at any time.
//
// They also never linked the accounts of transfer events to their transactions in
// address_tx. GRC20/GRC721 "Transfer" events were stored correctly, so those rows
// are found by their event type and linked from the stored events.

// IsBrokenEvent reports whether a stored event lost its data: a typed event other
// than /tm.Event that has no attributes.
func IsBrokenEvent(atType string, attributes int) bool {
	return atType != "" && atType != eventaddr.RealmEventType && attributes == 0
}

// brokenNativeFilter matches native rows with a broken event. Compressed rows are
// all matched and checked in Go after decoding.
const brokenNativeFilter = `(
	compression_on OR EXISTS (
		SELECT 1 FROM unnest(tx_events) AS e
		WHERE e.at_type <> '' AND e.at_type <> '` + eventaddr.RealmEventType + `'
		AND coalesce(cardinality(e.attributes), 0) = 0
	)
)`

// candidateFilter also matches native rows with a token transfer event, whose
// accounts may be missing from address_tx.
const candidateFilter = `(
	` + brokenNativeFilter + ` OR EXISTS (
		SELECT 1 FROM unnest(tx_events) AS e
		WHERE e.at_type = '` + eventaddr.RealmEventType + `' AND e.type = '` + eventaddr.TokenTransferType + `'
	)
)`

// EventTx is a stored transaction as the event repair needs it.
type EventTx struct {
	Hash          []byte
	Timestamp     time.Time
	BlockHeight   uint64
	CompressionOn bool
	// AtTypes are the @type of every stored event, in order.
	AtTypes []string
	// Broken is the number of stored events that lost their data.
	Broken int
	// Addresses are the transfer accounts the stored events name. They are complete
	// only when Broken is 0, the broken events still have to be fetched.
	Addresses []string
}

// BlockTimeRange returns the lowest and highest block timestamp in
// [fromHeight, toHeight]; ok is false when there is no block in the range.
func (t *TimescaleDb) BlockTimeRange(
	ctx context.Context, chainName string, fromHeight, toHeight uint64,
) (from, to time.Time, ok bool, err error) {
	query := fmt.Sprintf(`SELECT min(timestamp), max(timestamp) FROM %s
	WHERE chain_name = $1 AND height BETWEEN $2 AND $3`, s.Blocks{}.TableName())
	var minT, maxT *time.Time
	err = t.readOnly(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, chainName, fromHeight, toHeight).Scan(&minT, &maxT)
	})
	if err != nil || minT == nil || maxT == nil {
		return time.Time{}, time.Time{}, false, err
	}
	return *minT, *maxT, true, nil
}

// RepairCandidates returns the transactions in [fromHeight, toHeight], with a
// timestamp in [fromTime, toTime], that have an event which lost its data or a
// transfer event whose accounts may not be linked yet.
func (t *TimescaleDb) RepairCandidates(
	ctx context.Context, chainName string, fromHeight, toHeight uint64, fromTime, toTime time.Time,
) ([]EventTx, error) {
	query := fmt.Sprintf(`
	SELECT tx_hash, timestamp, block_height, compression_on, tx_events, tx_events_compressed
	FROM %s
	WHERE chain_name = $1 AND block_height BETWEEN $2 AND $3 AND timestamp BETWEEN $4 AND $5
	AND %s
	ORDER BY block_height, tx_hash`, s.TransactionGeneral{}.TableName(), candidateFilter)

	txs, err := t.scanEventTxs(ctx, query, chainName, fromHeight, toHeight, fromTime, toTime)
	if err != nil {
		return nil, err
	}
	candidates := txs[:0]
	for _, tx := range txs {
		if tx.Broken > 0 || len(tx.Addresses) > 0 {
			candidates = append(candidates, tx)
		}
	}
	return candidates, nil
}

// EventTxsByHash returns the stored transactions with the given hashes, broken or not.
func (t *TimescaleDb) EventTxsByHash(ctx context.Context, chainName string, hashes [][]byte) ([]EventTx, error) {
	query := fmt.Sprintf(`
	SELECT tx_hash, timestamp, block_height, compression_on, tx_events, tx_events_compressed
	FROM %s
	WHERE chain_name = $1 AND tx_hash = ANY($2)
	ORDER BY block_height, tx_hash`, s.TransactionGeneral{}.TableName())
	return t.scanEventTxs(ctx, query, chainName, hashes)
}

func (t *TimescaleDb) scanEventTxs(ctx context.Context, query string, args ...any) ([]EventTx, error) {
	var txs []EventTx
	err := t.readOnly(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				row        EventTx
				native     []s.Event
				compressed []byte
			)
			if err := rows.Scan(
				&row.Hash, &row.Timestamp, &row.BlockHeight, &row.CompressionOn, &native, &compressed,
			); err != nil {
				return err
			}
			var addresses eventaddr.Collector
			if row.CompressionOn {
				events, err := decodeEvents(compressed)
				if err != nil {
					return fmt.Errorf("failed to decode the compressed events of tx %x: %w", row.Hash, err)
				}
				for _, e := range *events {
					row.add(e.AtType, len(e.Attributes))
					for _, a := range e.Attributes {
						addresses.Add(e.AtType, e.Type, a.Key, a.Value)
					}
				}
			} else {
				for _, e := range native {
					row.add(e.AtType, len(e.Attributes))
					for _, a := range e.Attributes {
						addresses.Add(e.AtType, e.Type, a.Key, a.Value)
					}
				}
			}
			row.Addresses = addresses.List()
			txs = append(txs, row)
		}
		return rows.Err()
	})
	return txs, err
}

func (tx *EventTx) add(atType string, attributes int) {
	tx.AtTypes = append(tx.AtTypes, atType)
	if IsBrokenEvent(atType, attributes) {
		tx.Broken++
	}
}

// EventRepair is the corrected event data of one stored transaction.
type EventRepair struct {
	Hash        []byte
	Timestamp   time.Time
	BlockHeight uint64
	// UpdateEvents is false when only address_tx rows are added.
	UpdateEvents       bool
	TxEvents           []s.Event
	TxEventsCompressed []byte
	CompressionOn      bool
	// Addresses are the address ids to link to the transaction in address_tx.
	Addresses []int32
}

// ApplyEventRepairs writes the corrected events and the missing address_tx rows of
// every repair in one transaction: either all of them are stored or none.
//
// A row is only updated while it still has a broken event, so a row repaired in
// the meantime is left alone. The address_tx rows of the batch are read first and
// only the missing ones are inserted, so a rerun doesn't write to (and decompress)
// columnstore chunks for links that exist. Returns how many transaction_general
// rows and address_tx rows were written.
func (t *TimescaleDb) ApplyEventRepairs(
	ctx context.Context, chainName string, repairs []EventRepair,
) (updated, linked int64, err error) {
	if len(repairs) == 0 {
		return 0, 0, nil
	}
	// block_height lets TimescaleDB skip the columnstore batches that can't hold the
	// row, so only the batch with the row is decompressed.
	update := fmt.Sprintf(`
	UPDATE %s SET tx_events = $1, tx_events_compressed = $2, compression_on = $3
	WHERE chain_name = $4 AND tx_hash = $5 AND timestamp = $6 AND block_height = $7
	AND %s`, s.TransactionGeneral{}.TableName(), brokenNativeFilter)
	insert := fmt.Sprintf(`
	INSERT INTO %s (address, tx_hash, chain_name, timestamp) VALUES ($1, $2, $3, $4)
	ON CONFLICT DO NOTHING`, s.AddressTx{}.TableName())

	err = pgx.BeginFunc(ctx, t.pool, func(tx pgx.Tx) error {
		linkedBefore, err := linkedAddresses(ctx, tx, chainName, repairs)
		if err != nil {
			return err
		}
		batch := &pgx.Batch{}
		for _, r := range repairs {
			if r.UpdateEvents {
				var events []s.Event
				if !r.CompressionOn {
					events = r.TxEvents
				}
				batch.Queue(update, events, r.TxEventsCompressed, r.CompressionOn,
					chainName, r.Hash, r.Timestamp, r.BlockHeight).Exec(func(tag pgconn.CommandTag) error {
					updated += tag.RowsAffected()
					return nil
				})
			}
			for _, address := range r.Addresses {
				if _, ok := linkedBefore[linkKey{address, string(r.Hash)}]; ok {
					continue
				}
				batch.Queue(insert, address, r.Hash, chainName, r.Timestamp).Exec(func(tag pgconn.CommandTag) error {
					linked += tag.RowsAffected()
					return nil
				})
			}
		}
		if batch.Len() == 0 {
			return nil
		}
		return tx.SendBatch(ctx, batch).Close()
	})
	if err != nil {
		return 0, 0, err
	}
	return updated, linked, nil
}

type linkKey struct {
	address int32
	txHash  string
}

// linkedAddresses returns the address_tx rows that exist for the repaired transactions.
func linkedAddresses(ctx context.Context, tx pgx.Tx, chainName string, repairs []EventRepair) (map[linkKey]struct{}, error) {
	hashes := make([][]byte, 0, len(repairs))
	from, to := repairs[0].Timestamp, repairs[0].Timestamp
	for _, r := range repairs {
		if len(r.Addresses) == 0 {
			continue
		}
		hashes = append(hashes, r.Hash)
		from, to = minTime(from, r.Timestamp), maxTime(to, r.Timestamp)
	}
	linked := make(map[linkKey]struct{})
	if len(hashes) == 0 {
		return linked, nil
	}
	query := fmt.Sprintf(`SELECT address, tx_hash FROM %s
	WHERE chain_name = $1 AND tx_hash = ANY($2) AND timestamp BETWEEN $3 AND $4`, s.AddressTx{}.TableName())
	rows, err := tx.Query(ctx, query, chainName, hashes, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			address int32
			hash    []byte
		)
		if err := rows.Scan(&address, &hash); err != nil {
			return nil, err
		}
		linked[linkKey{address, string(hash)}] = struct{}{}
	}
	return linked, rows.Err()
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
