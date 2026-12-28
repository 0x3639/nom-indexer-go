package indexer

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/zenon-network/go-zenon/common/types"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

// undoWindow is how many momentums behind the node's frontier are journaled
// for rollback. go-zenon and go-zenon-v1 both refuse reorganizations deeper
// than 30 momentums; the margin covers an indexer that is itself behind.
const undoWindow = 60

// queueUndoCapture makes the current per-momentum transaction journal its row
// changes (see migrations/019_momentum_undo) and drops entries that have aged
// out of the window. It must be queued before any statement that writes.
func queueUndoCapture(batch *pgx.Batch, height uint64) {
	batch.Queue(`SELECT set_config('nom.undo_height', $1, true)`, strconv.FormatUint(height, 10))
	if height > undoWindow {
		batch.Queue(`DELETE FROM momentum_undo WHERE height <= $1`, int64(height-undoWindow))
	}
}

// errTipMoved is returned for a momentum that no longer follows the stored tip,
// because another process rolled momentums back after the caller read the tip.
var errTipMoved = errors.New("stored tip changed")

// isTipMoved recognizes the error lock_momentum_tip raises (migration 019).
func isTipMoved(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "NM001"
}

// beginRepair prepares the database for writes to momentums that are already
// behind the tip. It keeps other processes from writing momentum data until
// release is called, and rolls back the momentums still in the undo log: that
// log holds copies of rows from before the repair, which a later rollback would
// bring back. Catch-up indexes the removed momentums again. Returns the height
// that is left.
func (i *Indexer) beginRepair(ctx context.Context) (tip uint64, release func(), err error) {
	// Not from the pool: the repair needs pool connections while this one is
	// held, and the pool may have only one.
	conn, err := pgx.ConnectConfig(ctx, i.pool.Config().ConnConfig)
	if err != nil {
		return 0, nil, err
	}
	release = func() {
		// Closing the session releases its lock. ctx may be canceled by now.
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}
	// The same lock as in lock_momentum_tip, held by the session.
	if _, err = conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext('nom_indexer.momentums'))`); err != nil {
		release()
		return 0, nil, fmt.Errorf("lock momentums: %w", err)
	}
	var removed int64
	if err = conn.QueryRow(ctx, `SELECT rollback_journaled_momentums()`).Scan(&removed); err != nil {
		release()
		return 0, nil, fmt.Errorf("roll back recent momentums: %w", err)
	}
	if err = conn.QueryRow(ctx, `SELECT COALESCE(MAX(height), 0) FROM momentums`).Scan(&tip); err != nil {
		release()
		return 0, nil, fmt.Errorf("read tip: %w", err)
	}
	i.logger.Info("rolled back recent momentums before the repair; they are indexed again afterwards",
		zap.Int64("momentums_removed", removed), zap.Uint64("tip", tip))
	return tip, release, nil
}

// queueNodeStateRefresh queues re-reading the balances and tokens that the
// momentums above ancestor wrote. The undo log cannot restore these exactly:
// they are copied from the node's frontier, so the copy made at an earlier
// height may already include the branch being abandoned.
func (i *Indexer) queueNodeStateRefresh(ctx context.Context, batch *pgx.Batch, ancestor uint64) error {
	addresses, tokens, err := i.repos.Momentum.NodeStateAbove(ctx, ancestor)
	if err != nil {
		return fmt.Errorf("list balances and tokens above %d: %w", ancestor, err)
	}
	for _, a := range addresses {
		address, err := types.ParseAddress(a)
		if err != nil {
			return fmt.Errorf("stored address %q: %w", a, err)
		}
		i.repos.Balance.ZeroBatch(batch, a)
		// Timestamp 0 keeps the stored one.
		if err := i.updateBalance(batch, address, 0); err != nil {
			return err
		}
	}
	for _, t := range tokens {
		zts, err := types.ParseZTS(t)
		if err != nil {
			return fmt.Errorf("stored token %q: %w", t, err)
		}
		token, err := i.client().TokenApi.GetByZts(zts)
		if err != nil {
			return fmt.Errorf("get token %s: %w", zts, err)
		}
		if token.TokenStandard == zts { // else it was issued on the abandoned branch
			i.queueToken(batch, token)
		}
	}
	return nil
}

// rollbackReorg is called when the node seems to be on another branch than the
// indexed tip. It finds the last momentum both sides agree on and restores the
// database to that height, so catch-up can index the new branch.
//
// It reports false, leaving the database untouched, unless the node returns
// another momentum at the tip's height. That call may be answered by another
// node than the one before it, and one that is merely behind proves nothing.
//
// It fails, leaving the database untouched, when no common momentum exists
// within undoWindow (wrong network, or a node on an unrelated fork) or when
// the undo log does not reach back far enough.
func (i *Indexer) rollbackReorg(ctx context.Context, tip *models.Momentum) (bool, error) {
	from := uint64(1)
	if tip.Height > undoWindow {
		from = tip.Height - undoWindow
	}
	nodeSide, err := i.client().LedgerApi.GetMomentumsByHeight(from, tip.Height-from+1)
	if err != nil {
		return false, fmt.Errorf("fetch node momentums for reorg at %d: %w", tip.Height, err)
	}
	confirmed := false
	for _, m := range nodeSide.List {
		confirmed = confirmed || (m.Height == tip.Height && m.Hash.String() != tip.Hash)
	}
	if !confirmed {
		i.logger.Warn("node does not confirm a chain reorganization, waiting",
			zap.Uint64("height", tip.Height), zap.String("hash", tip.Hash))
		return false, nil
	}
	indexed, err := i.repos.Momentum.ListByHeightRange(ctx, from, tip.Height, 0)
	if err != nil {
		return false, fmt.Errorf("load indexed momentums for reorg at %d: %w", tip.Height, err)
	}
	indexedHash := make(map[uint64]string, len(indexed))
	for _, m := range indexed {
		indexedHash[m.Height] = m.Hash
	}

	var ancestor uint64
	for _, m := range nodeSide.List {
		if m.Height > ancestor && indexedHash[m.Height] == m.Hash.String() {
			ancestor = m.Height
		}
	}
	if ancestor == 0 {
		return false, fmt.Errorf("node and database share no momentum in heights %d-%d: "+
			"the node is on a different network or fork; refusing to index on top of it", from, tip.Height)
	}

	refresh := &pgx.Batch{}
	if err = i.queueNodeStateRefresh(ctx, refresh, ancestor); err != nil {
		return false, fmt.Errorf("refresh node state for reorg at %d: %w", tip.Height, err)
	}
	removed, err := i.repos.Momentum.RollbackTo(ctx, ancestor, refresh)
	if err != nil {
		return false, fmt.Errorf("roll back reorg from %d to %d: %w", tip.Height, ancestor, err)
	}
	i.logger.Warn("chain reorganization: rolled back orphaned momentums",
		zap.Uint64("common_ancestor", ancestor),
		zap.Uint64("orphaned_tip", tip.Height),
		zap.String("orphaned_hash", tip.Hash),
		zap.Int64("momentums_removed", removed))
	return true, nil
}
