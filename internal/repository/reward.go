package repository

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

type RewardRepository struct {
	pool *pgxpool.Pool
}

func NewRewardRepository(pool *pgxpool.Pool) *RewardRepository {
	return &RewardRepository{pool: pool}
}

// UpdateCumulativeRewards updates or inserts cumulative rewards
func (r *RewardRepository) UpdateCumulativeRewards(ctx context.Context, address string, rewardType models.RewardType, amount int64, tokenStandard string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO cumulative_rewards (address, reward_type, amount, token_standard)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (address, reward_type, token_standard) DO UPDATE SET
			amount = cumulative_rewards.amount + $3`,
		address, int(rewardType), amount, tokenStandard)
	return err
}

// UpdateCumulativeRewardsBatch adds a cumulative rewards update to a batch
func (r *RewardRepository) UpdateCumulativeRewardsBatch(batch *pgx.Batch, address string, rewardType models.RewardType, amount int64, tokenStandard string) {
	batch.Queue(`
		INSERT INTO cumulative_rewards (address, reward_type, amount, token_standard)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (address, reward_type, token_standard) DO UPDATE SET
			amount = cumulative_rewards.amount + $3`,
		address, int(rewardType), amount, tokenStandard)
}

// InsertRewardTransaction inserts a reward transaction
func (r *RewardRepository) InsertRewardTransaction(ctx context.Context, rt *models.RewardTransaction) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO reward_transactions (hash, address, reward_type, momentum_timestamp,
			momentum_height, account_height, amount, token_standard, source_address)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (hash) DO NOTHING`,
		rt.Hash, rt.Address, int(rt.RewardType), rt.MomentumTimestamp,
		rt.MomentumHeight, rt.AccountHeight, rt.Amount, rt.TokenStandard, rt.SourceAddress)
	return err
}

// InsertRewardTransactionBatch adds a reward transaction insert to a batch
func (r *RewardRepository) InsertRewardTransactionBatch(batch *pgx.Batch, rt *models.RewardTransaction) {
	batch.Queue(`
		INSERT INTO reward_transactions (hash, address, reward_type, momentum_timestamp,
			momentum_height, account_height, amount, token_standard, source_address)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (hash) DO NOTHING`,
		rt.Hash, rt.Address, int(rt.RewardType), rt.MomentumTimestamp,
		rt.MomentumHeight, rt.AccountHeight, rt.Amount, rt.TokenStandard, rt.SourceAddress)
}

// Rebuild re-derives reward_transactions and cumulative_rewards from
// account_blocks, replacing their contents in one transaction. It applies the
// same rules as live indexing (see AccountBlockRepository.GetRewardSource and
// PillarRepository.IsWithdrawAddress). Returns the number of reward
// transactions written.
//
// It first rolls back the momentums still in the undo log; the indexer indexes
// them again. It refuses to run if account_blocks lacks blocks or links that a
// reward may depend on.
func (r *RewardRepository) Rebuild(ctx context.Context) (int64, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err = tx.Exec(ctx, `SELECT rollback_journaled_momentums()`); err != nil {
		return 0, fmt.Errorf("roll back recent momentums: %w", err)
	}
	var incomplete int64
	if err = tx.QueryRow(ctx, `SELECT COUNT(*) FROM (`+incompleteHeights+`) t`).Scan(&incomplete); err != nil {
		return 0, fmt.Errorf("check for gaps: %w", err)
	}
	if incomplete > 0 {
		return 0, fmt.Errorf("%d momentums are missing or incomplete, so rewards could be missed: "+
			"fill the gaps with cmd/backfill first, or reindex", incomplete)
	}
	// Every contract send descends from a contract receive.
	var unlinked int64
	if err = tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM account_blocks
		WHERE block_type = 4 AND COALESCE(descendant_of, '') = ''`).Scan(&unlinked); err != nil {
		return 0, fmt.Errorf("check block links: %w", err)
	}
	if unlinked > 0 {
		return 0, fmt.Errorf("%d contract sends have no parent block, so rewards could be missed: "+
			"reindex the database", unlinked)
	}

	if _, err = tx.Exec(ctx, `TRUNCATE reward_transactions, cumulative_rewards`); err != nil {
		return 0, fmt.Errorf("clear reward tables: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO reward_transactions (hash, address, reward_type, momentum_timestamp,
			momentum_height, account_height, amount, token_standard, source_address)
		SELECT receive.hash, receive.address,
			CASE mint.address
				WHEN $1 THEN CASE WHEN `+isWithdrawAddress("receive.address", "receive.momentum_height")+`
					THEN $6::int ELSE $7::int END
				WHEN $2 THEN $8::int
				WHEN $3 THEN $9::int
				WHEN $4 THEN $10::int
			END,
			receive.momentum_timestamp, receive.momentum_height, receive.height,
			payout.amount, payout.token_standard, mint.address
		FROM account_blocks claim
		JOIN account_blocks reward_receive ON reward_receive.hash = claim.paired_account_block
		JOIN account_blocks mint           ON mint.descendant_of  = reward_receive.hash
		JOIN account_blocks token_receive  ON token_receive.hash  = mint.paired_account_block
		JOIN account_blocks payout         ON payout.descendant_of = token_receive.hash
		JOIN account_blocks receive        ON receive.hash        = payout.paired_account_block
		WHERE claim.method = 'CollectReward' AND mint.method = 'Mint'
			AND mint.address IN ($1, $2, $3, $4)
			AND payout.token_standard IN ($11, $12)
		UNION ALL
		SELECT receive.hash, receive.address, $10::int,
			receive.momentum_timestamp, receive.momentum_height, receive.height,
			payout.amount, payout.token_standard, payout.address
		FROM account_blocks payout
		JOIN account_blocks receive ON receive.hash = payout.paired_account_block
		WHERE payout.address = $5 AND receive.block_type = 3`,
		models.PillarAddress, models.SentinelAddress, models.StakeAddress, models.LiquidityAddress,
		models.LiquidityTreasuryAddress,
		int(models.RewardTypePillar), int(models.RewardTypeDelegation), int(models.RewardTypeSentinel),
		int(models.RewardTypeStake), int(models.RewardTypeLiquidity),
		models.ZnnTokenStandard, models.QsrTokenStandard)
	if err != nil {
		return 0, fmt.Errorf("derive reward transactions: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO cumulative_rewards (address, reward_type, amount, token_standard)
		SELECT address, reward_type, SUM(amount)::bigint, token_standard
		FROM reward_transactions GROUP BY address, reward_type, token_standard`); err != nil {
		return 0, fmt.Errorf("sum cumulative rewards: %w", err)
	}
	return tag.RowsAffected(), tx.Commit(ctx)
}

// CumulativeByAddress returns the rolled-up cumulative_rewards rows for
// an address (one row per reward_type x token_standard).
func (r *RewardRepository) CumulativeByAddress(ctx context.Context, address string) ([]*models.CumulativeReward, error) {
	if address == "" {
		return nil, fmt.Errorf("address is required")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, address, reward_type, amount, token_standard
		FROM cumulative_rewards WHERE address = $1
		ORDER BY reward_type ASC, token_standard ASC`, address)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*models.CumulativeReward
	for rows.Next() {
		var c models.CumulativeReward
		var rt int
		if err := rows.Scan(&c.ID, &c.Address, &rt, &c.Amount, &c.TokenStandard); err != nil {
			return nil, err
		}
		c.RewardType = models.RewardType(rt)
		out = append(out, &c)
	}
	return out, rows.Err()
}

// HistoryByAddress returns per-event reward transactions for an address,
// newest first, paginated.
func (r *RewardRepository) HistoryByAddress(ctx context.Context, address string, opts ListOpts) ([]*models.RewardTransaction, int64, error) {
	if address == "" {
		return nil, 0, fmt.Errorf("address is required")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT hash, address, reward_type, momentum_timestamp, momentum_height,
			account_height, amount, token_standard, source_address,
			COUNT(*) OVER () AS total
		FROM reward_transactions
		WHERE address = $1
		ORDER BY momentum_height DESC
		LIMIT $2 OFFSET $3`, address, opts.Limit, opts.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var (
		out   []*models.RewardTransaction
		total int64
	)
	for rows.Next() {
		var rt models.RewardTransaction
		var rtype int
		if err := rows.Scan(&rt.Hash, &rt.Address, &rtype, &rt.MomentumTimestamp,
			&rt.MomentumHeight, &rt.AccountHeight, &rt.Amount, &rt.TokenStandard, &rt.SourceAddress, &total); err != nil {
			return nil, 0, err
		}
		rt.RewardType = models.RewardType(rtype)
		out = append(out, &rt)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) == 0 && opts.Offset > 0 {
		var err error
		total, err = fallbackCount(ctx, r.pool,
			`SELECT COUNT(*) FROM reward_transactions WHERE address = $1`, address)
		if err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

// GetByAddress retrieves reward transactions for an address
func (r *RewardRepository) GetByAddress(ctx context.Context, address string) ([]*models.RewardTransaction, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT hash, address, reward_type, momentum_timestamp, momentum_height,
			account_height, amount, token_standard, source_address
		FROM reward_transactions WHERE address = $1
		ORDER BY momentum_height DESC`, address)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rewards []*models.RewardTransaction
	for rows.Next() {
		var rt models.RewardTransaction
		var rewardType int
		err := rows.Scan(&rt.Hash, &rt.Address, &rewardType, &rt.MomentumTimestamp,
			&rt.MomentumHeight, &rt.AccountHeight, &rt.Amount, &rt.TokenStandard, &rt.SourceAddress)
		if err != nil {
			return nil, err
		}
		rt.RewardType = models.RewardType(rewardType)
		rewards = append(rewards, &rt)
	}
	return rewards, nil
}
