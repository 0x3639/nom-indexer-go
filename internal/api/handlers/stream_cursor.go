package handlers

import (
	"context"
	"time"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

// streamReorgWindow is the number of recent heights the indexer may announce
// again, because a reorganization replaced them or a repair indexed them anew.
// It is the size of the indexer's undo log. The indexer does not announce older
// heights. An indexer from before migration 019 does when it fills a gap, and
// sending that would tell the client to discard everything it has above.
const streamReorgWindow = 60

// streamOverlap is how long after the replay an event may still announce
// something the replay covered. Events arrive within milliseconds of their
// commit, so a match after that is a momentum the chain left and returned to,
// or one that a repair indexed again. If an overlapping event does arrive
// later, the client gets the frame twice, which does no harm.
const streamOverlap = 5 * time.Second

// streamCursor decides which live events a client still needs.
//
// The hub subscription opens before the replay scan, so the two overlap and
// the overlap must not be sent twice. That is all the cursor suppresses, until
// streamOverlap has passed or the first new event got through. From then on
// every event is news, even one for a momentum the client was sent before,
// because the indexer only announces a momentum again after removing it. The
// transaction stream needs the time limit: it gets no event for a replacement
// without (matching) blocks.
type streamCursor struct {
	// floor is the height the client asked to start from.
	floor uint64
	// top is the height of the last frame sent.
	top  uint64
	live bool
	// overlapEnds is when live events stop being taken for the replay's.
	overlapEnds time.Time
	// replayed holds the frames sent by the replay, per height.
	replayed map[uint64]map[string]struct{}
	// below holds the hashes of the momentums just below the floor. The client
	// is taken to have them, so events that replace them must get through.
	below map[uint64]string
}

func newStreamCursor(floor uint64) *streamCursor {
	return &streamCursor{
		floor:    floor,
		replayed: make(map[uint64]map[string]struct{}),
		below:    make(map[uint64]string),
	}
}

// markReplayed records a frame sent by the replay, which goes up in height.
// block identifies the frame within its momentum.
func (c *streamCursor) markReplayed(height uint64, momentumHash, block string) {
	if height > c.top {
		c.top = height
		for h := range c.replayed {
			if h+streamReorgWindow <= height {
				delete(c.replayed, h)
			}
		}
	}
	if c.replayed[height] == nil {
		c.replayed[height] = make(map[string]struct{})
	}
	c.replayed[height][momentumHash+block] = struct{}{}
}

// replayDone starts the overlap period. Call it when the replay has been sent.
func (c *streamCursor) replayDone() {
	c.overlapEnds = time.Now().Add(streamOverlap)
}

// accept reports whether to send a live event, and records it as sent if so.
func (c *streamCursor) accept(height uint64, momentumHash, block string) bool {
	if height+streamReorgWindow <= c.top {
		return false
	}
	if !c.live {
		overlap := time.Now().Before(c.overlapEnds)
		if height < c.floor {
			held, known := c.below[height]
			if !known || (overlap && held == momentumHash) {
				return false
			}
		} else if _, sent := c.replayed[height][momentumHash+block]; overlap && sent {
			// The replay covers one announcement. A second one is news.
			delete(c.replayed[height], momentumHash+block)
			return false
		}
	}
	c.live, c.top = true, height
	c.replayed, c.below = nil, nil
	return true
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

// loadBelowFloor reads the momentums the client is taken to have below the
// height it asked to start from. Call it before subscribing to the hub: read
// later, a replacement whose event is already waiting would pass for one the
// client has. A replacement stored between the two is not sent. It happened
// before the client was connected, and the API tells clients to start
// streamReorgWindow lower if they need those.
func (c *streamCursor) loadBelowFloor(ctx context.Context, repo streamMomentumsRepo) error {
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
		c.below[m.Height] = m.Hash
	}
	return nil
}
