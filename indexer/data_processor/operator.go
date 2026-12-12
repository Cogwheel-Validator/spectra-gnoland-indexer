package dataprocessor

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	addresscache "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/address_cache"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/decoder"
	rpcClient "github.com/Cogwheel-Validator/spectra-gnoland-indexer/indexer/rpc_client"
	"github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/logger"
	s "github.com/Cogwheel-Validator/spectra-gnoland-indexer/pkgs/schema"
)

var l = logger.Get()

// Constructor function for the DataProcessor struct.
//
// Parameters:
//   - db: the database connection interface
//   - addressCache: the address cache interface
//   - validatorCache: the validator cache interface
//   - chainName: the name of the chain string
//
// Returns:
//   - *DataProcessor: the data processor
//
// The method will not throw an error if the data processor is not found, it will just return nil.
func NewDataProcessor(
	db Database,
	addressCache AddressCache,
	validatorCache AddressCache,
	chainName string,
) *DataProcessor {
	return &DataProcessor{
		dbPool:         db,
		addressCache:   addressCache,
		validatorCache: validatorCache,
		chainName:      chainName,
	}
}

// ProcessValidatorAddresses is a method to process the validator addresses from a slice of blocks.
// It will process the validator addresses from the blocks and store them in a map[string]struct{}.
// Then extract the addresses from the map[string]struct{} and insert them into the address cache.
//
// Parameters:
//   - blocks: a slice of blocks
//   - fromHeight: the start height
//   - toHeight: the end height
//
// Returns:
//   - error: if the addresses could not be resolved
func (d *DataProcessor) ProcessValidatorAddresses(
	blocks []*rpcClient.BlockResponse,
	fromHeight uint64,
	toHeight uint64,
) error {
	var mu sync.Mutex
	addressesMap := make(map[string]struct{})
	wg := sync.WaitGroup{}
	wg.Add(len(blocks))

	// Process blocks to extract addresses
	for _, block := range blocks {
		go processPrecommits(&mu, addressesMap, &wg, block)
	}

	wg.Wait()

	// Extract unique addresses from map[string]struct{}
	addresses := extractAddresses(addressesMap)

	// Retry 3 times just for the sake of it
	if _, err := d.validatorCache.AddressSolver(addresses, 3); err != nil {
		return fmt.Errorf("failed to resolve validator addresses from %d to %d: %w", fromHeight, toHeight, err)
	}
	l.Info(fmt.Sprintf("Validator addresses processed from %d to %d", fromHeight, toHeight))
	return nil
}

// extractAddresses is a helper function to extract the addresses from a map[string]struct{}
// it will extract the addresses from the map[string]struct{} and return a slice of strings.
// If the addresses are not found, it will just return an empty slice.
//
// Parameters:
//   - addressesMap: a map[string]struct{}
//
// Returns:
//   - a slice of strings
func extractAddresses(addressesMap map[string]struct{}) []string {
	mapSize := len(addressesMap)
	addresses := make([]string, mapSize)
	idx := 0
	for address := range addressesMap {
		addresses[idx] = address
		idx++
	}
	return addresses
}

func processPrecommits(
	mu *sync.Mutex,
	addressesMap map[string]struct{},
	wg *sync.WaitGroup,
	block *rpcClient.BlockResponse,
) {
	defer wg.Done()

	// Process precommits
	precommits := block.Result.Block.LastCommit.Precommits
	for _, precommit := range precommits {
		if precommit != nil {
			mu.Lock()
			addressesMap[precommit.ValidatorAddress] = struct{}{}
			mu.Unlock()
		}
	}

	// Process proposer
	proposer := block.Result.Block.Header.ProposerAddress
	mu.Lock()
	addressesMap[proposer] = struct{}{}
	mu.Unlock()
}

// ProcessBlocks is a "swarm" method to process the blocks from a slice of blocks
// it will process the blocks using async workers and store them directly into a result slice
// it will then insert the blocks into the database.
//
// Parameters:
//   - blocks: a slice of blocks
//   - fromHeight: the start height
//   - toHeight: the end height
//
// Returns:
//   - error: if the blocks could not be inserted
func (d *DataProcessor) ProcessBlocks(blocks []*rpcClient.BlockResponse, fromHeight uint64, toHeight uint64) error {
	// Preallocate slice to avoid growing allocations
	blockAmount := len(blocks)
	blocksData := make([]s.Blocks, blockAmount)
	wg := sync.WaitGroup{}
	wg.Add(blockAmount)

	for idx, block := range blocks {
		go d.processBlock(idx, block, &wg, blocksData)
	}

	wg.Wait()

	// add multiplier for the timeout depending on the block amount
	timeout := 10*time.Second + (time.Duration(blockAmount) * time.Second / 5)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err := d.dbPool.InsertRows(ctx, s.AsInsertable(blocksData))
	if err != nil {
		return fmt.Errorf("failed to insert blocks from %d to %d: %w", fromHeight, toHeight, err)
	}
	l.Info(fmt.Sprintf("Blocks processed from %d to %d", fromHeight, toHeight))
	return nil
}

// processBlock is a helper method to process a block and store it at a pre-allocated slice.
func (d *DataProcessor) processBlock(
	idx int,
	block *rpcClient.BlockResponse,
	wg *sync.WaitGroup,
	blocksData []s.Blocks,
) {
	defer wg.Done()
	hash, err := base64.StdEncoding.DecodeString(block.Result.BlockMeta.BlockID.Hash)
	if err != nil {
		l.Error(fmt.Sprintf("Failed to decode block hash %s: %v", block.Result.BlockMeta.BlockID.Hash, err))
		return
	}
	height, err := strconv.ParseUint(block.Result.Block.Header.Height, 10, 64)
	if err != nil {
		l.Error(fmt.Sprintf("Failed to parse block height %s: %v", block.Result.Block.Header.Height, err))
		return
	}
	blocksData[idx] = s.Blocks{
		Hash:      hash,
		Height:    height,
		Timestamp: block.Result.Block.Header.Time,
		ChainID:   block.Result.Block.Header.ChainID,
		ChainName: d.chainName,
	}
}

// ProcessTransactions is a swarm method to process the transactions from a map of transactions and timestamps.
// It will process the transactions using async workers and collect them in a pre allocated slice
// it will then insert the transactions into the database.
//
// Parameters:
//   - transactions: a map of transactions and timestamps
//   - compressEvents: if true, compress the events
//
// Returns:
//   - error: if any transaction was dropped or the insert failed
func (d *DataProcessor) ProcessTransactions(
	transactions []TransactionsData,
	compressEvents bool,
	fromHeight uint64,
	toHeight uint64) error {

	// Preallocate slice to avoid growing allocations
	transactionAmount := len(transactions)
	transactionsData := make([]s.TransactionGeneral, transactionAmount)
	valid := make([]bool, transactionAmount)
	wg := sync.WaitGroup{}
	wg.Add(transactionAmount)

	for idx, transaction := range transactions {
		go d.processTransaction(idx, transaction, &wg, &valid[idx], transactionsData, compressEvents)
	}

	wg.Wait()

	// Collect only the entries that were successfully processed
	result := make([]s.TransactionGeneral, 0, transactionAmount)
	for idx, ok := range valid {
		if ok {
			result = append(result, transactionsData[idx])
		}
	}

	// Entries dropped by processTransaction would otherwise be lost while the range is marked done.
	if len(result) != transactionAmount {
		return fmt.Errorf("failed to process %d of %d transactions from %d to %d",
			transactionAmount-len(result), transactionAmount, fromHeight, toHeight)
	}

	// Add multiplier for the timeout depending on the transaction amount
	timeout := 10*time.Second + (time.Duration(len(result)) * time.Second / 5)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := d.dbPool.InsertRows(ctx, s.AsInsertable(result)); err != nil {
		return fmt.Errorf("failed to insert transactions from %d to %d: %w", fromHeight, toHeight, err)
	}
	l.Info(fmt.Sprintf("Transactions processed from %d to %d", fromHeight, toHeight))
	return nil
}

// processTransaction is a helper method to process a transaction and store it at a pre-allocated index.
// No mutex is needed: each goroutine owns its own slot in the pre-allocated slice.
// valid is set to true only when all steps succeed, allowing the caller to filter failed entries.
func (d *DataProcessor) processTransaction(
	idx int,
	transaction TransactionsData,
	wg *sync.WaitGroup,
	valid *bool,
	transactionsData []s.TransactionGeneral,
	compressEvents bool,
) {
	defer wg.Done()
	txResult := transaction.Response.Result.TxResult

	decodedMsg := decoder.NewDecodedMsg(transaction.Response.Result.Tx)

	fee := decodedMsg.GetFee()
	msgTypes := decodedMsg.GetMsgTypes()
	txHash := decodedMsg.GetBasicData().TxHash

	gasWanted, err := strconv.ParseUint(txResult.GasWanted, 10, 64)
	if err != nil {
		l.Error(fmt.Sprintf("Failed to parse gas wanted %s: %v", txResult.GasWanted, err))
		return
	}
	gasUsed, err := strconv.ParseUint(txResult.GasUsed, 10, 64)
	if err != nil {
		l.Error(fmt.Sprintf("Failed to parse gas used %s: %v", txResult.GasUsed, err))
		return
	}

	events, err := EventSolver(transaction.Response, compressEvents)
	if err != nil {
		l.Error(fmt.Sprintf("Failed to solve events: %v", err))
		return
	}

	// if transaction is successful, mark it as such
	success := transaction.GetSuccess()
	var errLog *string
	if !success {
		errLog = transaction.GetTransactionErrorDetails()
	}

	transactionsData[idx] = s.TransactionGeneral{
		TxHash:             txHash,
		ChainName:          d.chainName,
		Timestamp:          transaction.Timestamp,
		BlockHeight:        transaction.BlockHeight,
		MsgTypes:           msgTypes,
		TxEvents:           events.GetNativeEvents(),
		TxEventsCompressed: events.GetCompressedData(),
		CompressionOn:      events.IsCompressed(),
		GasUsed:            gasUsed,
		GasWanted:          gasWanted,
		FeeAmount:          fee.Amount,
		FeeDenom:           fee.Denom,
		Success:            success,
		ErrorLog:           errLog,
	}
	*valid = true
}

// ProcessMessages processes all messages from transactions using concurrent "swarm method"
// This method uses a two-phase concurrent approach:
// 1. Collect and resolve all addresses to IDs using concurrent workers and map[string]struct{}
// 2. Convert messages to database-ready format with address IDs using concurrent processing
//
// Parameters:
//   - transactions: a map of transactions and timestamps
//   - fromHeight: the start height
//   - toHeight: the end height
//
// Returns:
//   - error: if processing fails
func (d *DataProcessor) ProcessMessages(
	transactions []TransactionsData,
	fromHeight uint64,
	toHeight uint64) error {

	// Phase 1: Concurrent address collection using map[string]struct{}
	var mu sync.Mutex
	transactionAmount := len(transactions)
	allDecodedMsgs, addressesMap := transactionDecoding(&mu, transactions, transactionAmount)

	// Extract addresses from map[string]struct{} and resolve to IDs
	allAddresses := extractAddresses(addressesMap)

	resolved, err := d.addressCache.AddressSolver(allAddresses, 3)
	if err != nil {
		return fmt.Errorf("failed to resolve addresses: %w", err)
	}
	l.Info(fmt.Sprintf("Resolved %d unique addresses for messages from %d to %d", len(allAddresses), fromHeight, toHeight))

	// Phase 2: Process message groups, each goroutine writes to its own index slot.
	msgResults := make([]*decoder.DbMessages, transactionAmount)
	msgErrors := make([]error, transactionAmount)
	wg := sync.WaitGroup{}
	wg.Add(transactionAmount)

	for idx, transaction := range transactions {
		// Guard against index out of bounds
		if idx >= transactionAmount {
			wg.Done()
			continue
		}
		go d.processMessageGroup(idx, transaction, allDecodedMsgs[idx], resolved, &wg, msgResults, msgErrors)
	}

	wg.Wait()

	// Abort before any insert if any message conversion failed, otherwise the
	// nil results would be silently skipped during aggregation and the rows
	// dropped while the range is still reported as successfully processed.
	var conversionErrors []string
	for _, convErr := range msgErrors {
		if convErr != nil {
			conversionErrors = append(conversionErrors, convErr.Error())
		}
	}
	if len(conversionErrors) > 0 {
		return fmt.Errorf("failed to convert messages: %s", strings.Join(conversionErrors, "; "))
	}

	aggregatedDbMessages := &decoder.DbMessages{}
	for _, result := range msgResults {
		if result != nil {
			aggregatedDbMessages.Merge(result)
		}
	}

	eventEntries := transferAddressEntries(transactions, allDecodedMsgs, resolved, d.chainName)
	addresses := createAddressTx(aggregatedDbMessages, eventEntries)
	timeout := 10*time.Second + (time.Duration(len(addresses)) * time.Second / 5)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	err = d.dbPool.InsertRows(ctx, s.AsInsertable(addresses))
	cancel()
	if err != nil {
		return fmt.Errorf("failed to insert address tx: %w", err)
	}

	batches := aggregatedDbMessages.InsertBatches()
	if err := d.insertMessageBatches(batches); err != nil {
		return fmt.Errorf("failed to insert messages: %w", err)
	}

	counts := make([]string, len(batches))
	for i, batch := range batches {
		counts[i] = fmt.Sprintf("%s=%d", batch.Rows[0].TableName(), len(batch.Rows))
	}
	l.Info(fmt.Sprintf("Messages processed from %d to %d: %s", fromHeight, toHeight, strings.Join(counts, ", ")))

	return nil
}

// transactionDecoding decodes all transactions and stores the decoded messages at the pre-allocated index.
func transactionDecoding(
	mu *sync.Mutex,
	transactions []TransactionsData,
	txCount int,
) ([]*decoder.DecodedMsg, map[string]struct{}) {
	decodedMsgs := make([]*decoder.DecodedMsg, txCount)
	addressesMap := make(map[string]struct{})
	wg := sync.WaitGroup{}
	wg.Add(txCount)

	for idx, transaction := range transactions {
		go decodeTx(mu, addressesMap, &wg, decodedMsgs, transaction, idx)
	}

	wg.Wait()

	return decodedMsgs, addressesMap
}

// decodeTx decodes a transaction and stores the decoded message at the pre-allocated index.
func decodeTx(
	mu *sync.Mutex,
	addressesMap map[string]struct{},
	wg *sync.WaitGroup,
	decodedMsgs []*decoder.DecodedMsg,
	transaction TransactionsData,
	idx int,
) {
	defer wg.Done()
	decodedMsg := decoder.NewDecodedMsg(transaction.Response.Result.Tx)
	if decodedMsg == nil {
		l.Error(fmt.Sprintf("The transaction couldn't be decoded, tx hash: %s", transaction.Response.GetHash()))
		return
	}
	// Collect addresses from this transaction and store in map[string]struct{}
	addresses := decodedMsg.CollectAllAddresses()
	addresses = append(addresses, TransferAddresses(transaction.Response.GetEvents())...)
	mu.Lock()
	for _, address := range addresses {
		addressesMap[address] = struct{}{}
	}
	decodedMsgs[idx] = decodedMsg
	mu.Unlock()

}

// processMessageGroup converts a single transaction's messages into database-ready structs
// and stores the result at the pre-allocated index.
func (d *DataProcessor) processMessageGroup(
	idx int,
	transaction TransactionsData,
	decodedMsg *decoder.DecodedMsg,
	resolved addresscache.Resolved,
	wg *sync.WaitGroup,
	results []*decoder.DbMessages,
	errs []error,
) {
	defer wg.Done()

	if decodedMsg == nil {
		l.Error(fmt.Sprintf("The transaction couldn't be decoded, tx hash: %s", transaction.Response.GetHash()))
		return
	}

	dbMessages, err := decodedMsg.ConvertToDbMessages(
		resolved, decodedMsg.GetBasicData().TxHash, d.chainName, transaction.Timestamp, decodedMsg.GetSigners(),
	)
	if err != nil {
		l.Error(fmt.Sprintf("Failed to convert messages for tx %s: %v", transaction.Response.GetHash(), err))
		errs[idx] = fmt.Errorf("tx %s: %w", transaction.Response.GetHash(), err)
		return
	}

	results[idx] = dbMessages
}

// insertMessageBatches inserts every per-table batch via the generic COPY path,
// collecting any failures (with the tx hashes involved) into a single error.
func (d *DataProcessor) insertMessageBatches(batches []decoder.InsertBatch) error {
	var insertErrors []error
	for _, batch := range batches {
		if len(batch.Rows) > 0 {
			d.insertMessageBatch(batch, &insertErrors)
		}
	}
	if len(insertErrors) > 0 {
		msgs := make([]string, len(insertErrors))
		for i, err := range insertErrors {
			msgs[i] = err.Error()
		}
		return fmt.Errorf("multiple insertion errors: %s", strings.Join(msgs, "; "))
	}
	return nil
}

func (d *DataProcessor) insertMessageBatch(batch decoder.InsertBatch, errors *[]error) {
	timeout := 10*time.Second + (time.Duration(len(batch.Rows)) * time.Second / 5)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := d.dbPool.InsertRows(ctx, batch.Rows); err != nil {
		hashes := make([]string, len(batch.TxHashes))
		for i, h := range batch.TxHashes {
			hashes[i] = base64.StdEncoding.EncodeToString(h)
		}
		*errors = append(*errors, fmt.Errorf("failed to insert %s: %w, hashes: %v", batch.Rows[0].TableName(), err, hashes))
	}
}

func (d *DataProcessor) ProcessValidatorSignings(
	commits []*rpcClient.CommitResponse,
	fromHeight uint64,
	toHeight uint64) error {

	// The cache may have evicted validators since ProcessValidatorAddresses ran,
	// so resolve exactly the ones these commits reference.
	resolved, err := d.validatorCache.AddressSolver(commitAddresses(commits), 3)
	if err != nil {
		return fmt.Errorf("failed to resolve validator addresses for signings from %d to %d: %w", fromHeight, toHeight, err)
	}

	commitAmount := len(commits)
	validatorData := make([]s.ValidatorBlockSigning, commitAmount)
	valid := make([]bool, commitAmount)
	wg := sync.WaitGroup{}
	wg.Add(commitAmount)

	for idx, commit := range commits {
		go d.processValidatorSigning(idx, commit, resolved, &wg, &valid[idx], validatorData)
	}

	wg.Wait()

	// Collect only the entries that were successfully processed
	result := make([]s.ValidatorBlockSigning, 0, commitAmount)
	for idx, ok := range valid {
		if ok {
			result = append(result, validatorData[idx])
		}
	}

	timeout := 10*time.Second + (time.Duration(len(result)) * time.Second / 5)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	err = d.dbPool.InsertRows(ctx, s.AsInsertable(result))
	cancel()
	if err != nil {
		return fmt.Errorf("failed to insert validator commit signings from %d to %d: %w", fromHeight, toHeight, err)
	}
	l.Info(fmt.Sprintf("Validator commit signings processed from %d to %d", fromHeight, toHeight))
	return nil
}

// commitAddresses returns the unique proposer and signer addresses of the commits.
func commitAddresses(commits []*rpcClient.CommitResponse) []string {
	addressesMap := make(map[string]struct{})
	for _, commit := range commits {
		addressesMap[commit.GetProposerAddress()] = struct{}{}
		for _, precommit := range commit.GetSigners() {
			if precommit != nil {
				addressesMap[precommit.ValidatorAddress] = struct{}{}
			}
		}
	}
	return extractAddresses(addressesMap)
}

// processValidatorSigning processes a single commit and stores it at a pre-allocated index.
func (d *DataProcessor) processValidatorSigning(
	idx int,
	commit *rpcClient.CommitResponse,
	resolved addresscache.Resolved,
	wg *sync.WaitGroup,
	valid *bool,
	validatorData []s.ValidatorBlockSigning,
) {
	defer wg.Done()

	proposer := resolved.GetAddress(commit.GetProposerAddress())
	precommits := commit.GetSigners()
	signedVals := make([]int32, 0, len(precommits))
	for _, precommit := range precommits {
		if precommit != nil {
			signedVals = append(signedVals, resolved.GetAddress(precommit.ValidatorAddress))
		}
	}

	height, err := commit.GetHeight()
	if err != nil {
		l.Error(fmt.Sprintf("Failed to get commit height: %v", err))
		return
	}

	validatorData[idx] = s.ValidatorBlockSigning{
		BlockHeight: height,
		Timestamp:   commit.GetTimestamp(),
		Proposer:    proposer,
		SignedVals:  signedVals,
		ChainName:   d.chainName,
	}
	*valid = true
}

// createAddressTx builds a flat slice of AddressTx rows from all message groups
// and the extra entries, without duplicates.
func createAddressTx(msgs *decoder.DbMessages, extra []decoder.AddressEntry) []s.AddressTx {
	seen := make(map[key]s.AddressTx)
	for _, entry := range msgs.AddressEntries() {
		addToAddressTx(seen, entry.Addresses, entry.ChainName, entry.Timestamp)
	}
	for _, entry := range extra {
		addToAddressTx(seen, entry.Addresses, entry.ChainName, entry.Timestamp)
	}
	result := make([]s.AddressTx, 0, len(seen))
	for _, e := range seen {
		result = append(result, e)
	}
	return result
}

func addToAddressTx(
	seen map[key]s.AddressTx,
	addresses *s.TxAddresses,
	chainName string,
	ts time.Time,
) {
	for _, addr := range addresses.GetAddressList() {
		k := key{addr, string(addresses.TxHash), chainName}
		if _, ok := seen[k]; !ok {
			seen[k] = s.AddressTx{
				Address:   addr,
				TxHash:    addresses.TxHash,
				ChainName: chainName,
				Timestamp: ts,
			}
		}
	}
}

// transferAddressEntries returns one address entry per transaction whose transfer
// events name accounts, so those accounts are linked to the transaction in address_tx.
// Transactions that couldn't be decoded are skipped, as their messages are.
func transferAddressEntries(
	transactions []TransactionsData,
	decodedMsgs []*decoder.DecodedMsg,
	resolved addresscache.Resolved,
	chainName string,
) []decoder.AddressEntry {
	var entries []decoder.AddressEntry
	for idx, transaction := range transactions {
		if idx >= len(decodedMsgs) || decodedMsgs[idx] == nil {
			continue
		}
		addresses := TransferAddresses(transaction.Response.GetEvents())
		if len(addresses) == 0 {
			continue
		}
		txAddresses := s.NewTxAddresses(decodedMsgs[idx].GetBasicData().TxHash)
		for _, address := range addresses {
			if id := resolved.GetAddress(address); id != 0 {
				txAddresses.AddAddress(id)
			}
		}
		entries = append(entries, decoder.AddressEntry{
			Addresses: txAddresses,
			ChainName: chainName,
			Timestamp: transaction.Timestamp,
			MsgType:   "transfer_events",
		})
	}
	return entries
}
