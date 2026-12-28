package repository

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

type PillarRepository struct {
	pool *pgxpool.Pool
}

func NewPillarRepository(pool *pgxpool.Pool) *PillarRepository {
	return &PillarRepository{pool: pool}
}

// justRevoked holds for a pillar whose revocation was indexed in the last ten
// minutes: a list of active pillars that still has it may have been fetched
// earlier and must not undo it.
const justRevoked = `(pillars.is_revoked AND pillars.name = EXCLUDED.name
				AND pillars.revoke_timestamp > EXTRACT(EPOCH FROM now()) - 600)`

// Upsert inserts or updates a pillar from the node's list of active pillars.
func (r *PillarRepository) Upsert(ctx context.Context, p *models.Pillar) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO pillars (owner_address, producer_address, withdraw_address, name, rank,
			give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable,
			revoke_cooldown, revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (owner_address) DO UPDATE SET
			producer_address = EXCLUDED.producer_address,
			withdraw_address = EXCLUDED.withdraw_address,
			name = EXCLUDED.name,
			rank = EXCLUDED.rank,
			give_momentum_reward_percentage = EXCLUDED.give_momentum_reward_percentage,
			give_delegate_reward_percentage = EXCLUDED.give_delegate_reward_percentage,
			is_revocable = EXCLUDED.is_revocable,
			revoke_cooldown = EXCLUDED.revoke_cooldown,
			revoke_timestamp = CASE WHEN `+justRevoked+` THEN pillars.revoke_timestamp ELSE EXCLUDED.revoke_timestamp END,
			weight = EXCLUDED.weight,
			epoch_produced_momentums = EXCLUDED.epoch_produced_momentums,
			epoch_expected_momentums = EXCLUDED.epoch_expected_momentums,
			is_revoked = `+justRevoked,
		p.OwnerAddress, p.ProducerAddress, p.WithdrawAddress, p.Name, p.Rank,
		p.GiveMomentumRewardPercentage, p.GiveDelegateRewardPercentage, p.IsRevocable,
		p.RevokeCooldown, p.RevokeTimestamp, p.Weight, p.EpochProducedMomentums, p.EpochExpectedMomentums)
	return err
}

// InsertRegisteredBatch records a pillar registration. The row normally does
// not exist yet: the refresh from the node, which owns every other column, only
// runs every few minutes. Pillar names are never reused, so a row under another
// name belongs to a different pillar of the same owner and only takes the new
// spawn info if that pillar is already revoked.
func (r *PillarRepository) InsertRegisteredBatch(batch *pgx.Batch, p *models.Pillar) {
	batch.Queue(`
		INSERT INTO pillars (owner_address, producer_address, withdraw_address, name, rank,
			give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable,
			revoke_cooldown, revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums,
			slot_cost_qsr, spawn_timestamp, voting_activity, produced_momentum_count, is_revoked)
		VALUES ($1, $2, $3, $4, (SELECT COALESCE(MAX(rank) + 1, 0) FROM pillars WHERE NOT is_revoked),
			$5, $6, false, 0, 0, 0, 0, 0, $7, $8, 0, 0, false)
		ON CONFLICT (owner_address) DO UPDATE SET
			slot_cost_qsr = EXCLUDED.slot_cost_qsr,
			spawn_timestamp = EXCLUDED.spawn_timestamp
		WHERE pillars.name = EXCLUDED.name OR pillars.is_revoked`,
		p.OwnerAddress, p.ProducerAddress, p.WithdrawAddress, p.Name,
		p.GiveMomentumRewardPercentage, p.GiveDelegateRewardPercentage,
		p.SlotCostQsr, p.SpawnTimestamp)
}

// SetAsRevoked marks an existing pillar as revoked. Historical fields are
// preserved so queries against revoked pillars still have meaningful data;
// only is_revoked and revoke_timestamp are touched. A row holding another
// pillar of the same owner is left alone.
//
// If the pillar row doesn't exist yet (rare — would mean we observed a Revoke
// before a Register/cached-data sync), insert a minimal row so the revocation
// isn't silently dropped.
func (r *PillarRepository) SetAsRevoked(ctx context.Context, ownerAddress, name string, revokeTimestamp int64) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO pillars (owner_address, producer_address, withdraw_address, name, rank,
			give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable,
			revoke_cooldown, revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums,
			slot_cost_qsr, spawn_timestamp, voting_activity, produced_momentum_count, is_revoked)
		VALUES ($1, '', '', $2, 0, 0, 0, false, 0, $3, 0, 0, 0, 0, 0, 0, 0, true)
		ON CONFLICT (owner_address) DO UPDATE SET
			revoke_timestamp = EXCLUDED.revoke_timestamp,
			is_revoked = true
		WHERE pillars.name = EXCLUDED.name`,
		ownerAddress, name, revokeTimestamp)
	return err
}

// SetAsRevokedBatch adds a revoke update to a batch. See SetAsRevoked.
func (r *PillarRepository) SetAsRevokedBatch(batch *pgx.Batch, ownerAddress, name string, revokeTimestamp int64) {
	batch.Queue(`
		INSERT INTO pillars (owner_address, producer_address, withdraw_address, name, rank,
			give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable,
			revoke_cooldown, revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums,
			slot_cost_qsr, spawn_timestamp, voting_activity, produced_momentum_count, is_revoked)
		VALUES ($1, '', '', $2, 0, 0, 0, false, 0, $3, 0, 0, 0, 0, 0, 0, 0, true)
		ON CONFLICT (owner_address) DO UPDATE SET
			revoke_timestamp = EXCLUDED.revoke_timestamp,
			is_revoked = true
		WHERE pillars.name = EXCLUDED.name`,
		ownerAddress, name, revokeTimestamp)
}

// IncrementMomentumCount increments the produced momentum count
func (r *PillarRepository) IncrementMomentumCount(ctx context.Context, ownerAddress string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE pillars SET produced_momentum_count = produced_momentum_count + 1
		WHERE owner_address = $1`,
		ownerAddress)
	return err
}

// IncrementMomentumCountBatch adds a produced-momentum counter update to a batch.
func (r *PillarRepository) IncrementMomentumCountBatch(batch *pgx.Batch, ownerAddress string) {
	batch.Queue(`
		UPDATE pillars SET produced_momentum_count = produced_momentum_count + 1
		WHERE owner_address = $1`,
		ownerAddress)
}

// UpdateVotingActivity updates the voting activity
func (r *PillarRepository) UpdateVotingActivity(ctx context.Context, ownerAddress string, votingActivity float32) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE pillars SET voting_activity = $2
		WHERE owner_address = $1`,
		ownerAddress, votingActivity)
	return err
}

// GetByName retrieves a pillar by name
func (r *PillarRepository) GetByName(ctx context.Context, name string) (*models.Pillar, error) {
	var p models.Pillar
	err := r.pool.QueryRow(ctx, `
		SELECT owner_address, producer_address, withdraw_address, name, rank,
			give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable,
			revoke_cooldown, revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums,
			slot_cost_qsr, spawn_timestamp, voting_activity, produced_momentum_count, is_revoked
		FROM pillars WHERE name = $1`, name).Scan(
		&p.OwnerAddress, &p.ProducerAddress, &p.WithdrawAddress, &p.Name, &p.Rank,
		&p.GiveMomentumRewardPercentage, &p.GiveDelegateRewardPercentage, &p.IsRevocable,
		&p.RevokeCooldown, &p.RevokeTimestamp, &p.Weight, &p.EpochProducedMomentums, &p.EpochExpectedMomentums,
		&p.SlotCostQsr, &p.SpawnTimestamp, &p.VotingActivity, &p.ProducedMomentumCount, &p.IsRevoked)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// GetByProducer retrieves a pillar by producer address
func (r *PillarRepository) GetByProducer(ctx context.Context, producerAddress string) (*models.Pillar, error) {
	var p models.Pillar
	err := r.pool.QueryRow(ctx, `
		SELECT owner_address, producer_address, withdraw_address, name, rank,
			give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable,
			revoke_cooldown, revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums,
			slot_cost_qsr, spawn_timestamp, voting_activity, produced_momentum_count, is_revoked
		FROM pillars WHERE producer_address = $1`, producerAddress).Scan(
		&p.OwnerAddress, &p.ProducerAddress, &p.WithdrawAddress, &p.Name, &p.Rank,
		&p.GiveMomentumRewardPercentage, &p.GiveDelegateRewardPercentage, &p.IsRevocable,
		&p.RevokeCooldown, &p.RevokeTimestamp, &p.Weight, &p.EpochProducedMomentums, &p.EpochExpectedMomentums,
		&p.SlotCostQsr, &p.SpawnTimestamp, &p.VotingActivity, &p.ProducedMomentumCount, &p.IsRevoked)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// GetSpawnTimestamp retrieves spawn timestamp by withdraw address
func (r *PillarRepository) GetSpawnTimestamp(ctx context.Context, withdrawAddress string) (int64, error) {
	var timestamp int64
	err := r.pool.QueryRow(ctx, `
		SELECT spawn_timestamp FROM pillars WHERE withdraw_address = $1`,
		withdrawAddress).Scan(&timestamp)
	if err != nil {
		return -1, err
	}
	return timestamp, nil
}

// GetSpawnTimestampByOwner retrieves spawn timestamp by owner address
func (r *PillarRepository) GetSpawnTimestampByOwner(ctx context.Context, ownerAddress string) (int64, error) {
	var timestamp int64
	err := r.pool.QueryRow(ctx, `
		SELECT spawn_timestamp FROM pillars WHERE owner_address = $1`,
		ownerAddress).Scan(&timestamp)
	if err != nil {
		return -1, err
	}
	return timestamp, nil
}

// isWithdrawAddress returns an SQL condition: is address the withdraw address of
// some pillar, or was it one, before the momentum at height? pillar_updates has
// that history. Pillars that exist since genesis have no entry for their original
// address, so an address in pillars that no update ever set counts from the start.
func isWithdrawAddress(address, height string) string {
	return `(EXISTS (SELECT 1 FROM pillar_updates u
			WHERE u.withdraw_address = ` + address + ` AND u.momentum_height < ` + height + `)
		OR (EXISTS (SELECT 1 FROM pillars p WHERE p.withdraw_address = ` + address + `)
			AND NOT EXISTS (SELECT 1 FROM pillar_updates u WHERE u.withdraw_address = ` + address + `)))`
}

// IsWithdrawAddress reports whether address was a pillar's withdraw address
// before the momentum at height. The reward classifier uses it to tell a pillar's
// own reward from a delegator's.
func (r *PillarRepository) IsWithdrawAddress(ctx context.Context, address string, height uint64) (bool, error) {
	var exists bool
	err := r.pool.QueryRow(ctx, `SELECT `+isWithdrawAddress("$1", "$2"), address, int64(height)).Scan(&exists)
	return exists, err
}

// GetRevokeTimestamp retrieves revoke timestamp by owner address
func (r *PillarRepository) GetRevokeTimestamp(ctx context.Context, ownerAddress string) (int64, error) {
	var timestamp int64
	err := r.pool.QueryRow(ctx, `
		SELECT revoke_timestamp FROM pillars WHERE owner_address = $1`,
		ownerAddress).Scan(&timestamp)
	if err != nil {
		return 0, err
	}
	return timestamp, nil
}

// List returns pillars ordered by rank ascending. If includeRevoked is
// false (the default for /api/v1/pillars), revoked pillars are excluded.
func (r *PillarRepository) List(ctx context.Context, includeRevoked bool, opts ListOpts) ([]*models.Pillar, int64, error) {
	where := "WHERE is_revoked = false"
	if includeRevoked {
		where = ""
	}
	query := fmt.Sprintf(`
		SELECT owner_address, producer_address, withdraw_address, name, rank,
			give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable,
			revoke_cooldown, revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums,
			slot_cost_qsr, spawn_timestamp, voting_activity, produced_momentum_count, is_revoked,
			COUNT(*) OVER () AS total
		FROM pillars
		%s
		ORDER BY rank ASC
		LIMIT $1 OFFSET $2`, where)
	rows, err := r.pool.Query(ctx, query, opts.Limit, opts.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var (
		out   []*models.Pillar
		total int64
	)
	for rows.Next() {
		var p models.Pillar
		if err := rows.Scan(
			&p.OwnerAddress, &p.ProducerAddress, &p.WithdrawAddress, &p.Name, &p.Rank,
			&p.GiveMomentumRewardPercentage, &p.GiveDelegateRewardPercentage, &p.IsRevocable,
			&p.RevokeCooldown, &p.RevokeTimestamp, &p.Weight, &p.EpochProducedMomentums, &p.EpochExpectedMomentums,
			&p.SlotCostQsr, &p.SpawnTimestamp, &p.VotingActivity, &p.ProducedMomentumCount, &p.IsRevoked, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, &p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) == 0 && opts.Offset > 0 {
		var err error
		total, err = fallbackCount(ctx, r.pool, `SELECT COUNT(*) FROM pillars `+where)
		if err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

// PillarDelegator is a flattened view of an account currently delegating
// to a pillar. Returned by ListDelegators.
type PillarDelegator struct {
	Address                  string `db:"address"`
	DelegationStartTimestamp int64  `db:"delegation_start_timestamp"`
}

// ListDelegators returns the addresses currently delegated to a pillar,
// paginated. Uses the accounts.delegate column (the indexer keeps this in
// sync with each Delegate / Undelegate event).
func (r *PillarRepository) ListDelegators(ctx context.Context, pillarOwner string, opts ListOpts) ([]*PillarDelegator, int64, error) {
	if pillarOwner == "" {
		return nil, 0, fmt.Errorf("pillar owner is required")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT address, delegation_start_timestamp, COUNT(*) OVER () AS total
		FROM accounts
		WHERE delegate = $1
		ORDER BY delegation_start_timestamp ASC
		LIMIT $2 OFFSET $3`, pillarOwner, opts.Limit, opts.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var (
		out   []*PillarDelegator
		total int64
	)
	for rows.Next() {
		var d PillarDelegator
		if err := rows.Scan(&d.Address, &d.DelegationStartTimestamp, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, &d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) == 0 && opts.Offset > 0 {
		var err error
		total, err = fallbackCount(ctx, r.pool,
			`SELECT COUNT(*) FROM accounts WHERE delegate = $1`, pillarOwner)
		if err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

// GetAll retrieves all pillars
func (r *PillarRepository) GetAll(ctx context.Context) ([]*models.Pillar, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT owner_address, producer_address, withdraw_address, name, rank,
			give_momentum_reward_percentage, give_delegate_reward_percentage, is_revocable,
			revoke_cooldown, revoke_timestamp, weight, epoch_produced_momentums, epoch_expected_momentums,
			slot_cost_qsr, spawn_timestamp, voting_activity, produced_momentum_count, is_revoked
		FROM pillars WHERE is_revoked = false`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pillars []*models.Pillar
	for rows.Next() {
		var p models.Pillar
		err := rows.Scan(
			&p.OwnerAddress, &p.ProducerAddress, &p.WithdrawAddress, &p.Name, &p.Rank,
			&p.GiveMomentumRewardPercentage, &p.GiveDelegateRewardPercentage, &p.IsRevocable,
			&p.RevokeCooldown, &p.RevokeTimestamp, &p.Weight, &p.EpochProducedMomentums, &p.EpochExpectedMomentums,
			&p.SlotCostQsr, &p.SpawnTimestamp, &p.VotingActivity, &p.ProducedMomentumCount, &p.IsRevoked)
		if err != nil {
			return nil, err
		}
		pillars = append(pillars, &p)
	}
	return pillars, rows.Err()
}
