package indexer

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"

	sdkembedded "github.com/0x3639/znn-sdk-go/api/embedded"
	"github.com/0x3639/znn-sdk-go/utils"
	"github.com/jackc/pgx/v5"
	"github.com/zenon-network/go-zenon/common/types"
	"github.com/zenon-network/go-zenon/rpc/api"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/models"
	"github.com/0x3639/nom-indexer-go/internal/webhooks"
)

// genesisBalanceUpdateThreshold skips per-address balance fetching for
// momentums with this many or more transactions. Genesis has tens of thousands
// of txs and per-address GetAccountInfoByAddress calls would be prohibitive.
const genesisBalanceUpdateThreshold = 1000

// safeBigIntToInt64 converts a *big.Int to int64, capping at math.MaxInt64 if
// the value overflows. Returns 0 if v is nil. Logs a warning on cap.
//
// Storage columns for amounts/balances/supplies are BIGINT, so out-of-range
// values are silently truncated. Reconsider NUMERIC(78,0) if any token's
// supply approaches 9.22e18 satoshi.
func safeBigIntToInt64(v *big.Int, logger *zap.Logger, msg string, fields ...zap.Field) int64 {
	if v == nil {
		return 0
	}
	if v.IsInt64() {
		return v.Int64()
	}
	logger.Warn(msg, fields...)
	return math.MaxInt64
}

// processOptions tunes processMomentum for its different callers. The zero
// value indexes a new momentum without journaling it.
type processOptions struct {
	// journal records the transaction's row changes in the undo log so the
	// momentum can be rolled back if the chain reorganizes.
	journal bool
	// extendsTip makes the transaction wait for other writers and fail with
	// errTipMoved unless the momentum directly follows the stored tip. Callers
	// that leave it unset must hold the lock themselves (see beginRepair).
	//
	// Only such momentums are announced to the streaming API. Its clients take a
	// height they already passed for a reorganization and discard everything
	// from there on, which would be wrong for a gap that a repair filled.
	extendsTip bool
	// indexedBlocks is set when repairing a momentum whose row already exists:
	// it holds the block hashes already stored for it. Those blocks, except for
	// their links, and the momentum-level writes are skipped so nothing is
	// counted twice.
	indexedBlocks map[string]bool
}

// processMomentum processes a single momentum and all its account blocks in one
// transaction. Any error leaves the database unchanged, so the caller can
// retry the height.
func (i *Indexer) processMomentum(ctx context.Context, m *api.Momentum, opts processOptions) error {
	start := time.Now()
	repairing := opts.indexedBlocks != nil

	batch := &pgx.Batch{}
	if opts.extendsTip {
		batch.Queue(`SELECT lock_momentum_tip($1, $2)`, int64(m.Height)-1, m.PreviousHash.String())
	}
	if opts.journal {
		queueUndoCapture(batch, m.Height)
	}

	// blockEvents holds account_block.inserted webhook events collected
	// while building the batch; they are emitted ONLY after the
	// transaction below commits. Nil when webhooks are disabled.
	var blockEvents []webhooks.Event

	// Process account blocks if any
	if len(m.Content) > 0 {
		// Process each account block
		events, err := i.processAccountBlocks(ctx, batch, m, opts)
		if err != nil {
			return fmt.Errorf("failed to process account blocks: %w", err)
		}
		blockEvents = events

		// Skip per-address balance fetching for momentums with too many txs:
		// genesis has tens of thousands and per-address GetAccountInfoByAddress
		// would be prohibitively slow.
		if m.Height > 1 && len(m.Content) < genesisBalanceUpdateThreshold {
			if err := i.updateBalances(ctx, batch, m.Content, int64(m.TimestampUnix)); err != nil {
				return fmt.Errorf("failed to update balances: %w", err)
			}
		}
	}

	if !repairing {
		if err := i.queueMomentum(ctx, batch, m, opts); err != nil {
			return err
		}
	}

	// Run the batch inside a transaction so partial failures roll back and the
	// caller can retry the height instead of advancing past corrupted state.
	tx, err := i.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx for momentum %d: %w", m.Height, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	results := tx.SendBatch(ctx, batch)
	var batchErr error
	for j := 0; j < batch.Len(); j++ {
		if _, err := results.Exec(); err != nil {
			if batchErr == nil {
				batchErr = fmt.Errorf("batch op %d: %w", j, err)
			}
			i.logger.Warn("batch operation failed", zap.Int("index", j), zap.Error(err))
		}
	}
	if closeErr := results.Close(); closeErr != nil && batchErr == nil {
		batchErr = fmt.Errorf("close batch results: %w", closeErr)
	}
	if isTipMoved(batchErr) {
		return fmt.Errorf("momentum %d: %w", m.Height, errTipMoved)
	}
	if batchErr != nil {
		return fmt.Errorf("momentum %d batch failed: %w", m.Height, batchErr)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit momentum %d: %w", m.Height, err)
	}
	committed = true

	// Emit webhook events ONLY now that the transaction has committed.
	// This is strictly after Commit succeeds and the function never reaches
	// here on the batch-error / commit-error paths above (each returns
	// early, leaving committed=false and rolling back). Emit is async and
	// non-blocking. A crash after commit but before/within Emit just means
	// the height is re-processed and events re-fire — at-least-once, which
	// is acceptable for these notifications.
	if i.webhooks != nil {
		if !repairing {
			i.webhooks.Emit(webhooks.Event{
				Type: "momentum.inserted",
				Payload: map[string]any{
					"height":    m.Height,
					"hash":      m.Hash.String(),
					"timestamp": int64(m.TimestampUnix),
				},
			})
		}
		for _, ev := range blockEvents {
			i.webhooks.Emit(ev)
		}
	}

	i.logger.Debug("processed momentum",
		zap.Uint64("height", m.Height),
		zap.Duration("duration", time.Since(start)))

	return nil
}

// queueMomentum queues the momentum-level writes: the producing pillar's
// counter, the momentums row and, if it extends the tip, its NOTIFY.
func (i *Indexer) queueMomentum(ctx context.Context, batch *pgx.Batch, m *api.Momentum, opts processOptions) error {
	// Get pillar info for this momentum
	producerOwner, producerName := i.getPillarInfoForProducer(ctx, m.Producer.String(), m.Height)

	// Increment pillar momentum count
	if producerOwner != "" {
		i.repos.Pillar.IncrementMomentumCountBatch(batch, producerOwner)
	}

	// Insert momentum
	momentum := &models.Momentum{
		Height:        m.Height,
		Hash:          m.Hash.String(),
		Timestamp:     int64(m.TimestampUnix),
		TxCount:       len(m.Content),
		Producer:      m.Producer.String(),
		ProducerOwner: producerOwner,
		ProducerName:  producerName,
	}
	i.repos.Momentum.InsertBatch(ctx, batch, momentum)
	if !opts.extendsTip {
		return nil
	}

	// Queue NOTIFY in the same transaction as the row writes. Postgres
	// delivers NOTIFY only when the transaction commits, so live stream
	// clients cannot see an event for rolled-back data, and a pg_notify
	// failure rolls the whole momentum back for the normal retry path.
	if err := queueMomentumNotify(batch, momentum); err != nil {
		return fmt.Errorf("queue momentum %d notify: %w", m.Height, err)
	}
	return nil
}

// queueMomentumNotify appends a NOTIFY momentum_new statement with a snake_case JSON
// payload — same field names as the API's dto.Momentum wire shape, so
// the stream hub can unmarshal directly into the type it ships to
// WebSocket clients. (models.Momentum lacks json tags by design — the
// indexer-side schema is decoupled from the API wire format.)
//
// This must be queued inside processMomentum's transaction. Postgres
// emits NOTIFY messages only after commit, so subscribers are woken
// exactly when the committed row is visible; rollback suppresses the
// notification automatically.
func queueMomentumNotify(batch *pgx.Batch, m *models.Momentum) error {
	payload, err := json.Marshal(map[string]interface{}{
		"height":         m.Height,
		"hash":           m.Hash,
		"timestamp":      m.Timestamp,
		"tx_count":       m.TxCount,
		"producer":       m.Producer,
		"producer_owner": m.ProducerOwner,
		"producer_name":  m.ProducerName,
	})
	if err != nil {
		return fmt.Errorf("marshal notify payload: %w", err)
	}
	// pg_notify is the function form; takes payload as a parameter so
	// we don't have to escape JSON manually.
	batch.Queue(`SELECT pg_notify('momentum_new', $1::text)`, string(payload))
	return nil
}

// queueAccountBlockNotify appends a NOTIFY account_block_new statement
// for the just-inserted account block. Same transaction as the
// InsertBatch — Postgres only delivers NOTIFY after commit.
//
// Payload field names mirror dto.AccountBlock so the stream hub can
// json.Unmarshal directly. Amount is stringified (matches the REST DTO
// convention; int64 transfers can exceed 2^53). Input is included if
// txData decoded a method. Large inputs (contract calls) can push the
// payload over Postgres' 8 KB NOTIFY cap; when that happens we omit
// bulky optional fields (input, then data) and still stream the core
// account-block frame.
func queueAccountBlockNotify(batch *pgx.Batch, ab *models.AccountBlock, txData *models.TxData) error {
	// Build snake_case payload manually because models.AccountBlock has
	// no json tags. Amount stringified to match dto.AccountBlock wire
	// shape; the hub unmarshals into dto.AccountBlock so its Amount
	// field type (dto.Amount = string) matches.
	method := ""
	var input json.RawMessage
	if txData != nil {
		method = txData.Method
		if len(txData.Inputs) > 0 {
			b, err := json.Marshal(txData.Inputs)
			if err != nil {
				return fmt.Errorf("marshal tx_data inputs: %w", err)
			}
			input = b
		}
	}
	fields := map[string]interface{}{
		"hash":                 ab.Hash,
		"momentum_hash":        ab.MomentumHash,
		"momentum_timestamp":   ab.MomentumTimestamp,
		"momentum_height":      ab.MomentumHeight,
		"block_type":           ab.BlockType,
		"height":               ab.Height,
		"address":              ab.Address,
		"to_address":           ab.ToAddress,
		"amount":               strconv.FormatInt(ab.Amount, 10),
		"token_standard":       ab.TokenStandard,
		"paired_account_block": ab.PairedAccountBlock,
	}
	if ab.Data != "" {
		fields["data"] = ab.Data
	}
	if method != "" {
		fields["method"] = method
	}
	if input != nil {
		fields["input"] = input
	}

	payload, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("marshal account_block notify payload: %w", err)
	}
	if len(payload) > 7900 {
		delete(fields, "input")
		payload, err = json.Marshal(fields)
		if err != nil {
			return fmt.Errorf("marshal account_block notify payload without input: %w", err)
		}
	}
	if len(payload) > 7900 {
		delete(fields, "data")
		payload, err = json.Marshal(fields)
		if err != nil {
			return fmt.Errorf("marshal account_block notify payload without data: %w", err)
		}
	}
	if len(payload) > 7900 {
		return fmt.Errorf("account_block notify payload too large: %d bytes", len(payload))
	}
	batch.Queue(`SELECT pg_notify('account_block_new', $1::text)`, string(payload))
	return nil
}

// updateBalances updates balances for all addresses in a momentum. A failed
// lookup fails the momentum: skipping it would leave the balance stale until
// the address happens to transact again.
func (i *Indexer) updateBalances(ctx context.Context, batch *pgx.Batch, headers []*types.AccountHeader, momentumTimestamp int64) error {
	for _, header := range headers {
		if err := i.updateBalance(batch, header.Address, momentumTimestamp); err != nil {
			return err
		}
	}
	return nil
}

// updateBalance queues storing every balance the node reports for an address.
func (i *Indexer) updateBalance(batch *pgx.Batch, address types.Address, timestamp int64) error {
	accountInfo, err := i.client().LedgerApi.GetAccountInfoByAddress(address)
	if err != nil {
		return fmt.Errorf("get account info for %s: %w", address, err)
	}
	for tokenStandard, balanceInfo := range accountInfo.BalanceInfoMap {
		if balanceInfo.Balance == nil || balanceInfo.Balance.Sign() < 0 {
			continue
		}
		// Check for Int64 overflow before conversion. Balance columns are BIGINT,
		// so values >math.MaxInt64 are silently capped. ZNN/QSR amounts use 1e8
		// satoshi scaling and are well below int64 max today; reconsider if any
		// token's supply approaches 9.22e18 satoshi.
		balanceInt64 := safeBigIntToInt64(balanceInfo.Balance, i.logger,
			"balance overflow",
			zap.String("address", address.String()),
			zap.String("token", tokenStandard.String()))
		i.repos.Balance.UpsertBatch(batch, &models.Balance{
			Address:              address.String(),
			TokenStandard:        tokenStandard.String(),
			Balance:              balanceInt64,
			LastUpdatedTimestamp: timestamp,
		})
	}
	return nil
}

// processAccountBlocks processes all account blocks in a momentum. When
// webhooks are enabled it also returns one account_block.inserted event
// per processed block; these are NOT emitted here — processMomentum emits
// them only after the per-momentum transaction commits. blockEvents is nil
// (no allocation) when webhooks are disabled. Blocks in opts.indexedBlocks
// only have their links written again, because those may point at a block that
// was missing until now.
//
// Every block a momentum lists must be fetched: a missing one is an error, not
// a skip, because the height would otherwise be committed with a hole in it.
func (i *Indexer) processAccountBlocks(ctx context.Context, batch *pgx.Batch, m *api.Momentum, opts processOptions) ([]webhooks.Event, error) {
	var blockEvents []webhooks.Event

	// Links between blocks are written after every block is inserted, so they
	// hold regardless of the order the momentum lists its blocks in.
	links := &pgx.Batch{}
	// Owners of the pillars registered so far in this momentum, by name.
	newPillars := map[string]string{}

	for _, header := range m.Content {
		block, err := i.client().LedgerApi.GetAccountBlockByHash(header.Hash)
		if err != nil {
			return nil, fmt.Errorf("get account block %s: %w", header.Hash, err)
		}
		// The node answers null for a block it does not have (for example when
		// a reorg orphaned it), which the SDK decodes to an empty block.
		if block == nil || block.Hash != header.Hash {
			return nil, fmt.Errorf("account block %s of momentum %d not found on node", header.Hash, m.Height)
		}

		// Update paired block reference. For a send the node reports the receiver
		// it knows at its frontier, which may be on a branch that is abandoned
		// later. The receiver sets the link when it is indexed itself, so the
		// node's answer only matters if that has already happened.
		pairedAccountBlock := ""
		if block.PairedAccountBlock != nil {
			paired := block.PairedAccountBlock.Hash.String()
			if !block.IsSendBlock() {
				pairedAccountBlock = paired
				i.repos.AccountBlock.UpdatePairedBlockBatch(links, paired, block.Hash.String())
			} else if !opts.extendsTip {
				i.repos.AccountBlock.LinkStoredReceiverBatch(links, block.Hash.String(), paired)
			}
		}
		// Update descendant blocks
		for _, descendant := range block.DescendantBlocks {
			i.repos.AccountBlock.UpdateDescendantOfBatch(links, descendant.Hash.String(), block.Hash.String())
		}
		if opts.indexedBlocks[header.Hash.String()] {
			continue
		}

		// Decode transaction data if any
		txData := i.tryDecodeTxData(block)

		// Add pillar owner address to inputs for pillar-related transactions
		if block.ToAddress.String() == models.PillarAddress && txData != nil {
			pillarName := txData.Inputs["name"]
			if pillarName != "" {
				method := txData.Method
				if method == "Delegate" || method == "Register" || method == "RegisterLegacy" ||
					method == "Revoke" || method == "UpdatePillar" {
					txData.Inputs["pillarOwner"] = i.resolvePillarOwner(ctx, pillarName, m.Height)
				}
			}
		}

		// Insert account
		account := &models.Account{
			Address:    block.Address.String(),
			BlockCount: int64(block.Height),
			PublicKey:  hex.EncodeToString(block.PublicKey),
		}
		i.repos.Account.UpsertBatch(batch, account)

		// Build account block model
		data := ""
		if len(block.Data) > 0 {
			data = hex.EncodeToString(block.Data)
		}

		amountInt64 := safeBigIntToInt64(block.Amount, i.logger,
			"amount overflow",
			zap.String("hash", block.Hash.String()))

		accountBlock := &models.AccountBlock{
			Hash:               block.Hash.String(),
			MomentumHash:       m.Hash.String(),
			MomentumTimestamp:  int64(m.TimestampUnix),
			MomentumHeight:     int64(m.Height),
			BlockType:          int16(block.BlockType),
			Height:             int64(block.Height),
			Address:            block.Address.String(),
			ToAddress:          block.ToAddress.String(),
			Amount:             amountInt64,
			TokenStandard:      block.TokenStandard.String(),
			Data:               data,
			PairedAccountBlock: pairedAccountBlock,
		}

		i.repos.AccountBlock.InsertBatch(batch, accountBlock, txData)

		// Queue NOTIFY for the transactions WS stream. Same transaction
		// as the InsertBatch above — Postgres only delivers NOTIFY on
		// commit, so subscribers never see an event for a rolled-back
		// block. A payload marshal failure rolls the whole momentum
		// back via the normal retry path.
		if opts.extendsTip {
			if err = queueAccountBlockNotify(batch, accountBlock, txData); err != nil {
				return nil, fmt.Errorf("queue account_block %s notify: %w", accountBlock.Hash, err)
			}
		}

		// Collect an account_block.inserted webhook event (emitted by
		// processMomentum only after commit). Skipped when webhooks are
		// disabled so the common path allocates nothing.
		if i.webhooks != nil {
			blockEvents = append(blockEvents, webhooks.Event{
				Type: "account_block.inserted",
				Payload: map[string]any{
					"momentumHeight": m.Height,
					"hash":           block.Hash.String(),
					"address":        block.Address.String(),
					"toAddress":      block.ToAddress.String(),
					"blockType":      int(block.BlockType),
				},
			})
		}

		// Track ZNN/QSR flow + activity on the involved accounts. Sends bump
		// znn_sent/qsr_sent on the sender; receives bump znn_received/qsr_received
		// on the receiver. Both always update first/last activity.
		ts := int64(m.TimestampUnix)
		sender := block.Address.String()
		tokenStd := block.TokenStandard.String()
		switch block.BlockType {
		case utils.BlockTypeUserSend, utils.BlockTypeContractSend:
			i.repos.Account.AddSendBatch(batch, sender, tokenStd, amountInt64, ts)
		case utils.BlockTypeUserReceive, utils.BlockTypeContractReceive, utils.BlockTypeGenesisReceive:
			// A receive block carries no amount or token of its own; the value
			// moved is on the paired send. Genesis receives have neither: nodes
			// report amount 0 for them, so genesis funds are not counted here.
			receivedToken, received := tokenStd, amountInt64
			if block.PairedAccountBlock != nil {
				receivedToken = block.PairedAccountBlock.TokenStandard.String()
				received = safeBigIntToInt64(block.PairedAccountBlock.Amount, i.logger,
					"received amount overflow",
					zap.String("hash", block.Hash.String()))
			}
			i.repos.Account.AddReceiveBatch(batch, sender, receivedToken, received, ts)
			// At genesis (height 1), seed genesis_*_balance from the received amount.
			if block.BlockType == utils.BlockTypeGenesisReceive && m.Height == 1 {
				i.repos.Account.SetGenesisBalanceBatch(batch, sender, tokenStd, amountInt64)
			}
		}

		// Bump tx_count + first_seen/last_seen for every role the address
		// plays in this block. Mirrors the WHERE address=$1 OR to_address=$1
		// filter on /accounts/{address}/transactions so the totals match.
		// Self-sends (sender == recipient) count once, matching the OR.
		i.repos.Account.BumpTxCountBatch(batch, sender, ts)
		recipient := block.ToAddress.String()
		if recipient != "" && recipient != sender {
			i.repos.Account.BumpTxCountBatch(batch, recipient, ts)
		}

		// Process embedded contract events: a contract-receive block paired
		// with a user-send call into one of our tracked embedded contracts.
		// Calls the contract rejected changed no state and are not events.
		if block.BlockType == utils.BlockTypeContractReceive &&
			block.PairedAccountBlock != nil &&
			!contractCallFailed(block) &&
			models.IsEmbeddedContract(block.Address.String()) {

			pairedTxData := i.tryDecodeTxData(block.PairedAccountBlock)
			if pairedTxData != nil {
				i.indexEmbeddedContracts(ctx, batch, block, pairedTxData, m, newPillars)

				// These two change a token without sending any of it, so no
				// block of this momentum carries the token's new state.
				if block.Address == types.TokenContract {
					var changed types.ZenonTokenStandard
					switch pairedTxData.Method {
					case "Burn":
						changed = block.PairedAccountBlock.TokenStandard
					case "UpdateToken":
						changed, err = types.ParseZTS(pairedTxData.Inputs["tokenStandard"])
						if err != nil {
							return nil, fmt.Errorf("token of UpdateToken call %s: %w", block.PairedAccountBlock.Hash, err)
						}
					}
					if changed != (types.ZenonTokenStandard{}) {
						if err := i.refreshToken(batch, changed); err != nil {
							return nil, err
						}
					}
				}
			}
		}

		// Process reward receive transactions: legacy liquidity-treasury
		// payouts, and rewards minted by a CollectReward call.
		if block.PairedAccountBlock != nil && block.BlockType == utils.BlockTypeUserReceive {
			if block.PairedAccountBlock.Address.String() == models.LiquidityTreasuryAddress {
				i.indexLiquidityReward(batch, block, m)
			} else if err := i.indexReceivedReward(ctx, batch, block, m); err != nil {
				return nil, err
			}
		}

		// Update token info from TokenInfo field
		if block.TokenInfo != nil {
			i.queueToken(batch, &sdkembedded.Token{
				Name:          block.TokenInfo.TokenName,
				Symbol:        block.TokenInfo.TokenSymbol,
				Domain:        block.TokenInfo.TokenDomain,
				TotalSupply:   block.TokenInfo.TotalSupply,
				Decimals:      block.TokenInfo.Decimals,
				Owner:         block.TokenInfo.Owner,
				TokenStandard: block.TokenInfo.ZenonTokenStandard,
				MaxSupply:     block.TokenInfo.MaxSupply,
				IsBurnable:    block.TokenInfo.IsBurnable,
				IsMintable:    block.TokenInfo.IsMintable,
				IsUtility:     block.TokenInfo.IsUtility,
			})
			i.repos.Token.IncrementTransactionCountBatch(batch, block.TokenInfo.ZenonTokenStandard.String())
		}
	}

	batch.QueuedQueries = append(batch.QueuedQueries, links.QueuedQueries...)

	return blockEvents, nil
}

// refreshToken queues the token's current state as the node reports it.
func (i *Indexer) refreshToken(batch *pgx.Batch, zts types.ZenonTokenStandard) error {
	token, err := i.client().TokenApi.GetByZts(zts)
	if err != nil {
		return fmt.Errorf("get token %s: %w", zts, err)
	}
	if token.TokenStandard != zts {
		return fmt.Errorf("token %s not found on node", zts)
	}
	i.queueToken(batch, token)
	return nil
}

func (i *Indexer) queueToken(batch *pgx.Batch, t *sdkembedded.Token) {
	zts := t.TokenStandard.String()
	i.repos.Token.UpsertBatch(batch, &models.Token{
		TokenStandard: zts,
		Name:          t.Name,
		Symbol:        t.Symbol,
		Domain:        t.Domain,
		Decimals:      int(t.Decimals),
		Owner:         t.Owner.String(),
		TotalSupply:   safeBigIntToInt64(t.TotalSupply, i.logger, "total_supply overflow", zap.String("token", zts)),
		MaxSupply:     safeBigIntToInt64(t.MaxSupply, i.logger, "max_supply overflow", zap.String("token", zts)),
		IsBurnable:    t.IsBurnable,
		IsMintable:    t.IsMintable,
		IsUtility:     t.IsUtility,
	})
}

// contractCallFailed reports whether an embedded contract rejected the call a
// contract-receive block answers. go-zenon and go-zenon-v1 both store the
// outcome as the block's data: a big-endian uint64, 1 for success and 2 for a
// rolled-back call (whose funds, if any, are refunded in a descendant block).
func contractCallFailed(block *api.AccountBlock) bool {
	const resultFail = 2
	return len(block.Data) == 8 && binary.BigEndian.Uint64(block.Data) == resultFail
}

// getPillarInfoForProducer retrieves pillar info for a producer address at a given height
func (i *Indexer) getPillarInfoForProducer(ctx context.Context, producerAddress string, height uint64) (string, string) {
	// Try to get from pillar updates first
	ownerAddress, name, err := i.repos.PillarUpdate.GetInfoAtHeightByProducer(ctx, producerAddress, int64(height))
	if err == nil && ownerAddress != "" {
		return ownerAddress, name
	}

	// Fall back to current pillar info
	pillar, err := i.repos.Pillar.GetByProducer(ctx, producerAddress)
	if err == nil && pillar != nil {
		return pillar.OwnerAddress, pillar.Name
	}

	return "", ""
}
