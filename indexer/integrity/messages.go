package integrity

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/decoder"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/database/timescaledb"
	s "github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/schema"
)

const (
	// maxTxsPerQuery bounds the tx hashes looked up in one message table query.
	maxTxsPerQuery = 1000
	// maxTxRows bounds the transaction_general rows read in one query.
	maxTxRows = 5000
)

var addressTxTable = s.AddressTx{}.TableName()

// messageGaps checks, for every stored transaction, that each table in its
// msg_types and address_tx has a row for it. msg_types lists every table the
// transaction's messages go to, but only once per table, so this is a check per
// table: one missing message out of two of the same type is only found by
// recover, which compares message counters for the transactions it fetches.
// Rows of one table for a chunk are written by one COPY, so in practice a table
// is stored for a transaction completely or not at all.
func messageGaps(ctx context.Context, store Store, chainName string, txs []timescaledb.StoredTx) ([]MessageGap, error) {
	byTable := make(map[string][]timescaledb.StoredTx)
	for _, tx := range txs {
		for _, table := range tx.MsgTypes {
			byTable[table] = append(byTable[table], tx)
		}
		if len(tx.MsgTypes) > 0 {
			byTable[addressTxTable] = append(byTable[addressTxTable], tx)
		}
	}

	missing := make(map[string]*MessageGap)
	for _, table := range sortedKeys(byTable) {
		expected := byTable[table]
		slices.SortFunc(expected, func(a, b timescaledb.StoredTx) int { return a.Timestamp.Compare(b.Timestamp) })
		for i := 0; i < len(expected); i += maxTxsPerQuery {
			part := expected[i:min(i+maxTxsPerQuery, len(expected))]
			hashes := make([][]byte, len(part))
			for j, tx := range part {
				hashes[j] = tx.Hash
			}
			found, err := store.TxHashesIn(ctx, chainName, table, hashes,
				part[0].Timestamp.Add(-timeSlack), part[len(part)-1].Timestamp.Add(timeSlack))
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", table, err)
			}
			have := make(map[string]struct{}, len(found))
			for _, h := range found {
				have[string(h)] = struct{}{}
			}
			for _, tx := range part {
				if _, ok := have[string(tx.Hash)]; ok {
					continue
				}
				key := string(tx.Hash)
				if missing[key] == nil {
					missing[key] = &MessageGap{Height: tx.Height, TxHash: base64.StdEncoding.EncodeToString(tx.Hash)}
				}
				missing[key].Tables = append(missing[key].Tables, table)
			}
		}
	}

	gaps := make([]MessageGap, 0, len(missing))
	for _, g := range missing {
		gaps = append(gaps, *g)
	}
	slices.SortFunc(gaps, func(a, b MessageGap) int {
		return cmp.Or(cmp.Compare(a.Height, b.Height), strings.Compare(a.TxHash, b.TxHash))
	})
	return gaps, nil
}

// storedTxs reads the transaction_general rows of [lo, hi] in height ranges of at
// most maxTxRows rows, using the per-height counts already read for the window.
func storedTxs(
	ctx context.Context, store Store, chainName string, counts map[uint64]uint64, lo, hi uint64, h1, h2 *header,
) ([]timescaledb.StoredTx, error) {
	fromTime, toTime := h1.time.Add(-timeSlack), h2.time.Add(timeSlack)
	var txs []timescaledb.StoredTx
	var rows uint64
	start := lo
	flush := func(end uint64) error {
		if rows == 0 {
			return nil
		}
		part, err := store.StoredTxs(ctx, chainName, start, end, fromTime, toTime)
		if err != nil {
			return fmt.Errorf("read transactions %d-%d: %w", start, end, err)
		}
		txs = append(txs, part...)
		return nil
	}
	for h := lo; h <= hi; h++ {
		n := counts[h]
		if rows > 0 && rows+n > maxTxRows {
			if err := flush(h - 1); err != nil {
				return nil, err
			}
			start, rows = h, 0
		}
		rows += n
	}
	if err := flush(hi); err != nil {
		return nil, err
	}
	return txs, nil
}

// missingCounters compares the messages of a decoded transaction with the rows
// stored for it, down to the message counter, and checks its address_tx rows.
// It returns the missing entries as "table#counter" (and "address_tx").
func missingCounters(
	ctx context.Context, store Store, chainName string, hash []byte, tables []string, ts time.Time,
) ([]string, error) {
	var missing []string
	stored := make(map[string]map[int16]struct{})
	for counter, table := range tables {
		if _, ok := stored[table]; !ok {
			counters, err := store.MessageCounters(ctx, chainName, table, hash, ts)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", table, err)
			}
			stored[table] = make(map[int16]struct{}, len(counters))
			for _, c := range counters {
				stored[table][c] = struct{}{}
			}
		}
		if _, ok := stored[table][int16(counter)]; !ok {
			missing = append(missing, table+"#"+strconv.Itoa(counter))
		}
	}
	if len(tables) > 0 {
		found, err := store.TxHashesIn(ctx, chainName, addressTxTable, [][]byte{hash},
			ts.Add(-timeSlack), ts.Add(timeSlack))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", addressTxTable, err)
		}
		if len(found) == 0 {
			missing = append(missing, addressTxTable)
		}
	}
	return missing, nil
}

// decodeMessageTables is how recover learns the table of each message of a tx.
func decodeMessageTables(rawTx string) []string {
	return decoder.NewDecodedMsg(rawTx).GetMessageTables()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
