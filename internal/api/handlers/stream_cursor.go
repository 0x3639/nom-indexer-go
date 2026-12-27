package handlers

// streamReorgWindow is how far below the highest height already sent a live
// event may be and still be news. The indexer re-announces heights it
// replaces after a chain reorganization, never deeper than its undo window
// (60 momentums), so anything further back is an event the replay already
// covered.
const streamReorgWindow = 64

// streamCursor decides which live events a client still needs.
//
// The hub subscription opens before the replay scan, so the two overlap and
// the overlap must not be sent twice. Height alone cannot tell the two cases
// apart: after a reorganization the indexer announces the same heights again
// with different hashes, and those must get through. Frames are therefore
// identified by height and key.
type streamCursor struct {
	// floor hides events below the height the client asked to start from.
	// It is lifted by the first live frame: from then on a lower height can
	// only be a replacement.
	floor uint64
	top   uint64
	sent  map[uint64]map[string]struct{}
}

func newStreamCursor(floor uint64) *streamCursor {
	return &streamCursor{floor: floor, sent: make(map[uint64]map[string]struct{})}
}

// skip reports whether a live event was already sent or was not asked for.
func (c *streamCursor) skip(height uint64, key string) bool {
	if height < c.floor || height+streamReorgWindow < c.top {
		return true
	}
	_, dup := c.sent[height][key]
	return dup
}

func (c *streamCursor) markReplayed(height uint64, key string) {
	if height > c.top {
		c.top = height
		for h := range c.sent {
			if h+streamReorgWindow < c.top {
				delete(c.sent, h)
			}
		}
	}
	if c.sent[height] == nil {
		c.sent[height] = make(map[string]struct{})
	}
	c.sent[height][key] = struct{}{}
}

func (c *streamCursor) markLive(height uint64, key string) {
	c.floor = 0
	c.markReplayed(height, key)
}
