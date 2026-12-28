package handlers

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/0x3639/nom-indexer-go/internal/models"
)

type streamFrame struct {
	height          uint64
	momentum, block string
}

// momentumFrame is a frame of the momentum stream, which has one per momentum.
func momentumFrame(height uint64, hash string) streamFrame {
	return streamFrame{height, hash, hash}
}

func TestStreamCursor(t *testing.T) {
	stored := &fakeStreamRepo{byH: map[uint64]*models.Momentum{
		98: {Height: 98, Hash: "98a"},
		99: {Height: 99, Hash: "99a"},
	}}
	tests := []struct {
		name     string
		floor    uint64
		replayed []streamFrame
		live     []streamFrame
		late     []streamFrame // live events after the overlap period
		want     []streamFrame
	}{
		{
			name:     "overlap with the replay is sent once",
			floor:    100,
			replayed: []streamFrame{momentumFrame(100, "100a"), momentumFrame(101, "101a")},
			live:     []streamFrame{momentumFrame(99, "99a"), momentumFrame(100, "100a"), momentumFrame(101, "101a"), momentumFrame(102, "102a")},
			want:     []streamFrame{momentumFrame(102, "102a")},
		},
		{
			name:     "chain returns to a branch it left",
			floor:    100,
			replayed: []streamFrame{momentumFrame(100, "100a"), momentumFrame(101, "101a")},
			live:     []streamFrame{momentumFrame(101, "101b"), momentumFrame(101, "101a"), momentumFrame(102, "102a")},
			want:     []streamFrame{momentumFrame(101, "101b"), momentumFrame(101, "101a"), momentumFrame(102, "102a")},
		},
		{
			// The events were buffered before the replay read the new branch.
			// 100a makes the client drop 101b, so that has to come again.
			name:     "buffered events of an abandoned branch",
			floor:    100,
			replayed: []streamFrame{momentumFrame(100, "100b"), momentumFrame(101, "101b")},
			live:     []streamFrame{momentumFrame(100, "100a"), momentumFrame(100, "100b"), momentumFrame(101, "101b")},
			want:     []streamFrame{momentumFrame(100, "100a"), momentumFrame(100, "100b"), momentumFrame(101, "101b")},
		},
		{
			name:  "replacement below the starting height before any live frame",
			floor: 100,
			live:  []streamFrame{momentumFrame(99, "99b"), momentumFrame(100, "100b")},
			want:  []streamFrame{momentumFrame(99, "99b"), momentumFrame(100, "100b")},
		},
		{
			name:  "starting height is in the future",
			floor: 103,
			live:  []streamFrame{momentumFrame(101, "101a"), momentumFrame(102, "102a"), momentumFrame(103, "103a")},
			want:  []streamFrame{momentumFrame(103, "103a")},
		},
		{
			name:     "blocks of one momentum are separate frames",
			floor:    100,
			replayed: []streamFrame{{100, "100a", "x"}},
			live:     []streamFrame{{100, "100a", "x"}, {100, "100a", "y"}},
			want:     []streamFrame{{100, "100a", "y"}},
		},
		{
			// 100b has no blocks, so nothing tells this stream about it.
			name:     "one block moves to another momentum and back",
			floor:    100,
			replayed: []streamFrame{{100, "100a", "x"}, {100, "100a", "y"}},
			live:     []streamFrame{{101, "101b", "x"}, {100, "100a", "x"}, {100, "100a", "y"}},
			want:     []streamFrame{{101, "101b", "x"}, {100, "100a", "x"}, {100, "100a", "y"}},
		},
		{
			name:     "a second announcement is not overlap",
			floor:    100,
			replayed: []streamFrame{{100, "100a", "x"}},
			live:     []streamFrame{{100, "100a", "x"}, {100, "100a", "x"}},
			want:     []streamFrame{{100, "100a", "x"}},
		},
		{
			// x was announced before the client subscribed, so its first
			// event is the one after the return.
			name:     "chain leaves a branch for empty momentums and returns",
			floor:    100,
			replayed: []streamFrame{{100, "100a", "x"}},
			late:     []streamFrame{{100, "100a", "x"}},
			want:     []streamFrame{{100, "100a", "x"}},
		},
		{
			name:  "chain returns to a momentum below the starting height",
			floor: 100,
			late:  []streamFrame{{99, "99a", "x"}},
			want:  []streamFrame{{99, "99a", "x"}},
		},
		{
			name:  "starting height is still in the future after the overlap period",
			floor: 103,
			late:  []streamFrame{momentumFrame(101, "101a"), momentumFrame(102, "102a"), momentumFrame(103, "103a")},
			want:  []streamFrame{momentumFrame(103, "103a")},
		},
		{
			name: "same momentums indexed again after a repair",
			live: []streamFrame{momentumFrame(100, "100a"), momentumFrame(101, "101a"), momentumFrame(100, "100a"), momentumFrame(101, "101a")},
			want: []streamFrame{momentumFrame(100, "100a"), momentumFrame(101, "101a"), momentumFrame(100, "100a"), momentumFrame(101, "101a")},
		},
		{
			name:  "old heights repaired by a backfill",
			floor: 0,
			live:  []streamFrame{momentumFrame(500, "500a"), momentumFrame(20, "20a"), momentumFrame(440, "440a"), momentumFrame(441, "441b")},
			want:  []streamFrame{momentumFrame(500, "500a"), momentumFrame(441, "441b")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newStreamCursor(tt.floor)
			if err := c.loadBelowFloor(context.Background(), stored); err != nil {
				t.Fatal(err)
			}
			for _, f := range tt.replayed {
				c.markReplayed(f.height, f.momentum, f.block)
			}
			c.replayDone()
			var got []streamFrame
			send := func(frames []streamFrame) {
				for _, f := range frames {
					if c.accept(f.height, f.momentum, f.block) {
						got = append(got, f)
					}
				}
			}
			send(tt.live)
			c.overlapEnds = time.Now()
			send(tt.late)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("sent %v, want %v", got, tt.want)
			}
		})
	}
}
