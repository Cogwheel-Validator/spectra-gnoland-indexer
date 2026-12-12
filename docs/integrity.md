# Integrity check and recover

Two commands find and fill the data the indexer failed to store: `check` writes a
JSON report of what is missing, and `recover` inserts it.

They cover:

| Table                     | Expected                                                     |
|---------------------------|--------------------------------------------------------------|
| `blocks`                  | one row per height                                           |
| `validator_block_signing` | one row per height                                           |
| `transaction_general`     | one row per transaction of each block                        |
| message tables            | rows for every table in the transaction's `msg_types`        |
| `address_tx`              | rows for every transaction with messages                     |

## check

```sh
indexer check -c config.yml                                # lowest to highest stored height
indexer check -c config.yml -f 1 -t 500000 -o gaps.json
```

The range is read in windows of `--window` heights (default 1000, at most 10000), one
window after the other with `--pause` in between. Each window takes three small
queries, bounded by height and by the blocks' timestamps so only the matching chunks
are opened.

The `blocks` table does not list a block's transactions. Instead the check uses the
`total_txs` field of the block headers: it is the consensus-checked running count of
transactions, so a height range should hold `total_txs(to) - total_txs(from) +
num_txs(from)` rows. Ranges whose count matches are done after two block fetches. The
others are split in half until single heights remain, and those blocks' transactions
are compared hash by hash. A clean range of 1000 heights costs 2 RPC calls.

Messages are checked from the database alone. `msg_types` lists the message tables a
transaction's messages are stored in, so every table it lists, and `address_tx`, must
have a row for the transaction. The hashes are looked up 1000 at a time with the
transactions' own timestamps as bounds. `msg_types` lists each table only once, so
this check works per table: if a transaction has two `vm_msg_call` messages and only
one is stored, `check` can't see it. Recover compares message counters for every
transaction it writes (see below). Messages of one table in a chunk are written by a
single COPY, so the per-table check catches what the indexer actually loses.

The command exits non-zero when anything is missing or could not be checked, so it can
run from cron or CI. The RPC node has to serve the whole range (an archive node).

### Report

```json
{
  "chain_name": "gnoland",
  "from_height": 1,
  "to_height": 659643,
  "created_at": "2026-10-25T14:58:04Z",
  "heights": [{ "height": 656020, "block": true, "signing": true }],
  "transactions": [{ "height": 656699, "tx_hash": "BPQelgaweSihGAcAf/FRZO/k8k0/2vPGCW0jCeyNzZM=" }],
  "messages": [{ "height": 30, "tx_hash": "…", "tables": ["bank_msg_send", "address_tx"] }],
  "unchecked": [{ "from_height": 101, "to_height": 200, "error": "block 200 not available from the RPC" }]
}
```

`tx_hash` is base64, which is the format the `tx` RPC endpoint takes. `unchecked` lists
ranges the RPC did not serve; run `check` on them again later.

## recover

```sh
indexer recover -c config.yml --report integrity_report.json   # from a check report
indexer recover -c config.yml -f 1 -t 500000                   # scan and recover window by window
```

Recover is built to go slowly and safely:

- Before writing a height, it reads that height's rows again and fetches only what is
  still missing. A stale report, a report run twice, or a live indexer running at
  the same time does not cause double writes.
- Heights are written `--batch-size` at a time (default 10) with `--pause` between
  batches (default 1s), and RPC calls are rate limited to `--max-req-per-window`
  (default 300 per minute).
- Writes follow the orchestrator's order: messages and `address_tx`, then
  `transaction_general`, then the validator signing, and the block row last. A block
  row is not written while any of its transactions is still missing. For a stored
  transaction that only misses message rows, only its messages are written. Rows that
  already exist are skipped by the insert.
- Every transaction it writes is decoded and checked down to the `message_counter`.
  A message that is still missing is reported as `table#counter`.
- If a batch fails, it is retried one height at a time, so one bad height does not
  hold back the rest.
- Each height is checked again after writing. Whatever is still missing is written to
  `--output` (default `integrity_remaining.json`) in the same report format, with an
  `error` on each entry, so it can be fed back with `--report`.

Ctrl+C stops after the current batch. The heights not yet reached are written to
`--output` too.

Pass `--compress-events` if the indexer runs with it.
