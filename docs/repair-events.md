# Repairing typed events

## What went wrong

Gno emits two kinds of transaction events:

- `/tm.Event`, the events realms emit with `std.Emit`, has its data in `attrs`.
- Typed events emitted by the chain itself have their fields at the **top level**:

```json
{"@type": "/bank.TransferEvent", "from": "g1...", "to": "g1...", "coins": "10000000ugnot"}
{"@type": "/tm.StorageDepositEvent", "bytes_delta": "20", "fee_delta": "2000ugnot", "pkg_path": "gno.land/r/..."}
```

Indexers before this fix only read `@type`, `type`, `attrs` and `pkg_path`, so typed
events were stored with only their `@type`:

```
(/bank.TransferEvent,"",{},"")
```

The accounts in transfer events were also never linked to their transactions in
`address_tx`. A realm that moves coins for a caller (an invoice payment, for example)
did not show up in the recipients' transaction history, and neither did GRC20 and
GRC721 token transfers.

## The fix

- Every top-level field the indexer doesn't know is now stored as an attribute, in
  order: `/bank.TransferEvent` gets `from`, `to` and `coins`. This also covers typed
  events added to gno later.
- The `from` and `to` of every transfer event go into `address_tx`:
  - `/bank.TransferEvent`, emitted for every coin transfer.
  - `/tm.Event` of type `Transfer`, emitted by GRC20 and GRC721 tokens
    (`gno.land/p/nt/grc20`, `gno.land/p/nt/grc721`). The empty `from` of a mint and
    the empty `to` of a burn are skipped.

  Only values that are valid gno bech32 addresses are taken, because any realm can
  emit an event called `Transfer`.

The database schema does not change, so there is no migration. Only the stored data
has to be repaired.

## Repairing stored data

1. Deploy the fixed indexer, so it stops writing broken rows.
2. Take a backup (`indexer backup create`).
3. See what would change:

   ```bash
   indexer repair-events -c config.yml --dry-run
   ```

4. Try it on one transaction first:

   ```bash
   indexer repair-events -c config.yml --tx-hash 30NcutBZ7kS/SnxtbTO4NQzaXNEqMd4M4MpLm42uIsU=
   ```

5. Repair everything:

   ```bash
   indexer repair-events -c config.yml
   ```

`repair-events` handles two kinds of stored transactions:

- **Broken**: it has a typed event (an `@type` other than `/tm.Event`) with no
  attributes. It is fetched from the RPC again, and the command checks that the RPC
  returns the same events in the same order. Only then does it rewrite the events and
  add the missing `address_tx` rows. Rows with compressed events (`compression_on`)
  stay compressed.
- **Token transfers**: its events are intact, but it has a GRC20/GRC721 `Transfer`
  event. Its accounts are linked from the stored events, without the RPC.

### Safety

- Only broken rows are written, and nothing is deleted.
- Each batch (`--batch-size`, default 25) is written in one database transaction:
  either every row of the batch is repaired or none is.
- A repaired row is not rewritten again, and the existing `address_tx` rows of a
  batch are read first, so only missing links are inserted. The command can be
  stopped and rerun at any time, and it can run while the indexer runs. A rerun still
  reads the token transfer rows again, but writes nothing for them. When it stops on an error it prints
  the `--from-height` to resume from.
- Transactions that can't be repaired (RPC error, the RPC returns different events)
  are logged and skipped. The command exits non-zero, and a rerun retries them.

### Load

The repair searches `--window` heights per query (default 5000) and fetches
`--workers` transactions at a time (default 4), limited by `--max-req-per-window`
per `--rate-limit-window` (default 300 per minute). It waits `--pause` between batches.

Updating rows in columnstore (compressed) chunks makes TimescaleDB decompress the
batches that hold them. The policy compresses them again later. If a batch fails with
`tuple decompression limit exceeded`, lower `--batch-size`.
