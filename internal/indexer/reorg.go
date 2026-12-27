package indexer

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

// undoWindow is how many momentums behind the node's frontier are journaled
// for rollback. go-zenon and go-zenon-v1 both refuse reorganizations deeper
// than 30 momentums; the margin covers an indexer that is itself behind.
const undoWindow = 60

// queueUndoCapture makes the current per-momentum transaction journal its row
// changes (see migrations/019_momentum_undo) and drops entries that have aged
// out of the window. It must be queued before any other statement.
func queueUndoCapture(batch *pgx.Batch, height uint64) {
	batch.Queue(`SELECT set_config('nom.undo_height', $1, true)`, strconv.FormatUint(height, 10))
	if height > undoWindow {
		batch.Queue(`DELETE FROM momentum_undo WHERE height <= $1`, int64(height-undoWindow))
	}
}

// rollbackReorg is called when the node's momentum at tip.Height+1 does not
// build on the indexed tip. It finds the last momentum both sides agree on and
// restores the database to that height, so catch-up can index the new branch.
//
// It fails, leaving the database untouched, when no common momentum exists
// within undoWindow (wrong network, or a node on an unrelated fork) or when
// the undo log does not reach back far enough.
func (i *Indexer) rollbackReorg(ctx context.Context, tip *models.Momentum) error {
	from := uint64(1)
	if tip.Height > undoWindow {
		from = tip.Height - undoWindow
	}
	nodeSide, err := i.client().LedgerApi.GetMomentumsByHeight(from, tip.Height-from+1)
	if err != nil {
		return fmt.Errorf("fetch node momentums for reorg at %d: %w", tip.Height, err)
	}
	indexed, err := i.repos.Momentum.ListByHeightRange(ctx, from, tip.Height, 0)
	if err != nil {
		return fmt.Errorf("load indexed momentums for reorg at %d: %w", tip.Height, err)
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
		return fmt.Errorf("node and database share no momentum in heights %d-%d: "+
			"the node is on a different network or fork; refusing to index on top of it", from, tip.Height)
	}
	if ancestor == tip.Height {
		// The node moved back onto the indexed branch between the two calls.
		return nil
	}

	removed, err := i.repos.Momentum.RollbackTo(ctx, ancestor)
	if err != nil {
		return fmt.Errorf("roll back reorg from %d to %d: %w", tip.Height, ancestor, err)
	}
	i.logger.Warn("chain reorganization: rolled back orphaned momentums",
		zap.Uint64("common_ancestor", ancestor),
		zap.Uint64("orphaned_tip", tip.Height),
		zap.String("orphaned_hash", tip.Hash),
		zap.Int64("momentums_removed", removed))
	return nil
}
