package indexer

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/zenon-network/go-zenon/rpc/api"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

// indexLiquidityReward handles liquidity reward receive transactions
func (i *Indexer) indexLiquidityReward(batch *pgx.Batch, block *api.AccountBlock, m *api.Momentum) {
	if block.PairedAccountBlock == nil {
		return
	}

	amount := safeBigIntToInt64(block.PairedAccountBlock.Amount, i.logger,
		"liquidity reward amount overflow",
		zap.String("hash", block.Hash.String()))
	rt := &models.RewardTransaction{
		Hash:              block.Hash.String(),
		Address:           block.Address.String(),
		RewardType:        models.RewardTypeLiquidity,
		MomentumTimestamp: int64(m.TimestampUnix),
		MomentumHeight:    int64(m.Height),
		AccountHeight:     int64(block.Height),
		Amount:            amount,
		TokenStandard:     block.PairedAccountBlock.TokenStandard.String(),
		SourceAddress:     block.PairedAccountBlock.Address.String(),
	}

	i.repos.Reward.InsertRewardTransactionBatch(batch, rt)
	i.repos.Reward.UpdateCumulativeRewardsBatch(batch, rt.Address, rt.RewardType, rt.Amount, rt.TokenStandard)

	i.logger.Debug("indexed liquidity reward",
		zap.String("address", rt.Address),
		zap.Int64("amount", rt.Amount))
}

// indexReceivedReward records a user-receive block as a reward if it claims
// tokens minted by a CollectReward call.
//
// Reward contracts never pay out directly. CollectReward makes them call
// Token.Mint, and it is the token contract that sends the minted ZNN/QSR to the
// claimant. A direct send from a reward contract is a refund of the user's own
// funds (stake cancel, QSR withdrawal, revoked registration), not a reward.
func (i *Indexer) indexReceivedReward(ctx context.Context, batch *pgx.Batch, block *api.AccountBlock, m *api.Momentum) error {
	paired := block.PairedAccountBlock
	if paired == nil || paired.Address.String() != models.TokenAddress {
		return nil
	}
	tokenStandard := paired.TokenStandard.String()
	if tokenStandard != models.ZnnTokenStandard && tokenStandard != models.QsrTokenStandard {
		return nil
	}

	sourceAddress, err := i.repos.AccountBlock.GetRewardSource(ctx, paired.Hash.String(), models.RewardContractAddresses())
	if err != nil {
		return fmt.Errorf("trace reward source of %s: %w", block.Hash, err)
	}
	if sourceAddress == "" {
		return nil
	}

	receiverAddress := block.Address.String()
	amount := safeBigIntToInt64(paired.Amount, i.logger,
		"reward amount overflow",
		zap.String("hash", block.Hash.String()),
		zap.String("source", sourceAddress))
	rt := &models.RewardTransaction{
		Hash:              block.Hash.String(),
		Address:           receiverAddress,
		RewardType:        i.classifyReward(ctx, sourceAddress, receiverAddress, m.Height),
		MomentumTimestamp: int64(m.TimestampUnix),
		MomentumHeight:    int64(m.Height),
		AccountHeight:     int64(block.Height),
		Amount:            amount,
		TokenStandard:     tokenStandard,
		SourceAddress:     sourceAddress,
	}

	i.repos.Reward.InsertRewardTransactionBatch(batch, rt)
	i.repos.Reward.UpdateCumulativeRewardsBatch(batch, rt.Address, rt.RewardType, rt.Amount, rt.TokenStandard)

	i.logger.Debug("indexed reward",
		zap.String("type", rt.RewardType.String()),
		zap.String("address", rt.Address),
		zap.Int64("amount", rt.Amount))
	return nil
}

// classifyReward maps (source contract, receiver) to a RewardType. Pillar
// rewards split into PillarTypePillar (when the receiver is the pillar's own
// withdraw address) vs RewardTypeDelegation (delegator share). Other sources
// route directly to their type. Errors fall back to "Pillar" so we don't lose
// the row entirely when the lookup fails.
func (i *Indexer) classifyReward(ctx context.Context, sourceAddress, receiverAddress string, height uint64) models.RewardType {
	switch sourceAddress {
	case models.SentinelAddress:
		return models.RewardTypeSentinel
	case models.StakeAddress:
		return models.RewardTypeStake
	case models.LiquidityAddress:
		return models.RewardTypeLiquidity
	case models.PillarAddress:
		isPillar, err := i.repos.Pillar.IsWithdrawAddress(ctx, receiverAddress, height)
		if err != nil {
			i.logger.Warn("classifyReward: IsWithdrawAddress failed, defaulting to Pillar",
				zap.String("receiver", receiverAddress),
				zap.Error(err))
			return models.RewardTypePillar
		}
		if isPillar {
			return models.RewardTypePillar
		}
		return models.RewardTypeDelegation
	default:
		return models.RewardTypeUnknown
	}
}
