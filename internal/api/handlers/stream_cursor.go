package handlers

import (
	"context"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

// streamReorgWindow is how far below the highest height already sent a live
// event may be and still be news. The indexer re-announces heights it
// replaces after a chain reorganization, never deeper than its undo window
// (60 momentums), so anything further back is an event the replay already
// covered.
const streamReorgWindow = 64

// streamCursor decides which live events a client still needs, by tracking the
// chain the client holds: which momentum it was last told about at each recent
// height, and which frames of that momentum it was sent.
//
// The hub subscription opens before the replay scan, so the two overlap and
// the overlap must not be sent twice. Height alone cannot tell that apart from
// a reorganization, after which the indexer announces the same heights again
// with different hashes. Nor can the set of hashes ever sent, because the chain
// may return to a branch it left.
type streamCursor struct {
	// floor hides events below the height the client asked to start from,
	// unless they replace a momentum the client may already have. It is lifted
	// by the first live frame: from then on a lower height can only be a
	// replacement.
	floor uint64
	top   uint64
	held  map[uint64]heldMomentum
}

// heldMomentum is what the client knows of the momentum at one height. Frames
// are identified by block hash; the momentum stream has one per momentum.
type heldMomentum struct {
	hash   string
	frames map[string]struct{}
}

func newStreamCursor(floor uint64) *streamCursor {
	return &streamCursor{floor: floor, held: make(map[uint64]heldMomentum)}
}

// skip reports whether a live event was already sent or was not asked for.
func (c *streamCursor) skip(height uint64, momentumHash, frame string) bool {
	if height+streamReorgWindow < c.top {
		return true
	}
	held, known := c.held[height]
	if height < c.floor {
		return !known || held.hash == momentumHash
	}
	_, sent := held.frames[frame]
	return sent && held.hash == momentumHash
}

// assume records a momentum below the floor that the client is taken to have
// from an earlier connection, so that only a different one is sent.
func (c *streamCursor) assume(height uint64, momentumHash string) {
	c.held[height] = heldMomentum{hash: momentumHash}
}

func (c *streamCursor) markReplayed(height uint64, momentumHash, frame string) {
	for h, m := range c.held {
		// A frame at this height replaces everything above it.
		if h > height || h+streamReorgWindow < height {
			delete(c.held, h)
			continue
		}
		// The block moved here from another momentum.
		delete(m.frames, frame)
	}
	c.top = height
	held, known := c.held[height]
	if !known || held.hash != momentumHash || held.frames == nil {
		held = heldMomentum{hash: momentumHash, frames: make(map[string]struct{})}
		c.held[height] = held
	}
	held.frames[frame] = struct{}{}
}

func (c *streamCursor) markLive(height uint64, momentumHash, frame string) {
	c.floor = 0
	c.markReplayed(height, momentumHash, frame)
}

// streamMomentumsRepo is the slice of MomentumRepository both stream handlers
// need for replay. Defined as an interface so tests can swap a fake without
// spinning up Postgres.
//
// ListByHeightRange exists specifically so replay is a single range
// scan rather than N point lookups — see comment on replay().
type streamMomentumsRepo interface {
	GetLatest(ctx context.Context) (*models.Momentum, error)
	ListByHeightRange(ctx context.Context, from, to uint64, limit int) ([]*models.Momentum, error)
}

// assumeBelowFloor tells the cursor which momentums the client is taken to have
// below the height it asked to start from.
func (c *streamCursor) assumeBelowFloor(ctx context.Context, repo streamMomentumsRepo) error {
	if c.floor <= 1 {
		return nil
	}
	from := uint64(1)
	if c.floor > streamReorgWindow {
		from = c.floor - streamReorgWindow
	}
	rows, err := repo.ListByHeightRange(ctx, from, c.floor-1, streamReorgWindow)
	if err != nil {
		return err
	}
	for _, m := range rows {
		c.assume(m.Height, m.Hash)
	}
	return nil
}
