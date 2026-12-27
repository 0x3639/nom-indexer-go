package repository

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

// PtlcRepository owns the ptlcs table (point-time-locked contract entries,
// introduced by go-zenon-v1's PTLC spork).
type PtlcRepository struct {
	pool *pgxpool.Pool
}

func NewPtlcRepository(pool *pgxpool.Pool) *PtlcRepository {
	return &PtlcRepository{pool: pool}
}

const ptlcCols = `id, time_locked_address, destination_address, token_standard, amount,
	expiration_timestamp, point_type, point_lock, reclaim_point_type, reclaim_point_lock,
	status, signature, creation_momentum_height, creation_momentum_timestamp,
	settle_momentum_height, settle_momentum_timestamp`

// InsertBatch enqueues a PTLC Create on the per-momentum batch.
func (r *PtlcRepository) InsertBatch(batch *pgx.Batch, p *models.Ptlc) {
	batch.Queue(`
		INSERT INTO ptlcs (`+ptlcCols+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		ON CONFLICT (id) DO NOTHING`,
		p.ID, p.TimeLockedAddress, p.DestinationAddress, p.TokenStandard, p.Amount,
		p.ExpirationTimestamp, p.PointType, p.PointLock, p.ReclaimPointType, p.ReclaimPointLock,
		p.Status, p.Signature, p.CreationMomentumHeight, p.CreationMomentumTimestamp,
		p.SettleMomentumHeight, p.SettleMomentumTimestamp)
}

// SettleBatch enqueues an Unlock/Reclaim settle on the per-momentum batch.
// Settling a non-existent id is a silent no-op.
func (r *PtlcRepository) SettleBatch(batch *pgx.Batch, id string, status int16, signature string, height, ts int64) {
	batch.Queue(`
		UPDATE ptlcs SET status = $2, signature = $3,
			settle_momentum_height = $4, settle_momentum_timestamp = $5
		WHERE id = $1`,
		id, status, signature, height, ts)
}

// GetByID retrieves a PTLC by ID.
func (r *PtlcRepository) GetByID(ctx context.Context, id string) (*models.Ptlc, error) {
	var p models.Ptlc
	err := r.pool.QueryRow(ctx, `SELECT `+ptlcCols+` FROM ptlcs WHERE id = $1`, id).Scan(
		&p.ID, &p.TimeLockedAddress, &p.DestinationAddress, &p.TokenStandard, &p.Amount,
		&p.ExpirationTimestamp, &p.PointType, &p.PointLock, &p.ReclaimPointType, &p.ReclaimPointLock,
		&p.Status, &p.Signature, &p.CreationMomentumHeight, &p.CreationMomentumTimestamp,
		&p.SettleMomentumHeight, &p.SettleMomentumTimestamp)
	if err != nil {
		return nil, err
	}
	return &p, nil
}
