package media

import (
	"testing"
	"time"

	"github.com/colespringer/waxflow/container"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
)

// Streams that adjoin in samples adjoin in time, though neither length is a
// whole number of nanoseconds; one whose end no read met has no length yet.
func TestJoinedStreamsKeepTheirJoins(t *testing.T) {
	got := joinedStreams([]container.JoinedStream{{Samples: 44101, End: 10}, {Start: 44101, Samples: 30001, Offset: 10, End: 20, Unread: true}, {Start: 74102, Samples: -1, Offset: 20, End: -1}}, 44100)
	if len(got) != 3 || got[0].Start+got[0].Duration != got[1].Start || got[1].Start+got[1].Duration != got[2].Start {
		t.Fatalf("streams = %+v, want each starting where the last ends", got)
	}
	if got[1].Start != SampleTime(44101, 44100) || got[1].Offset != 10 || got[1].End != 20 || !got[1].Unread || got[0].Unread {
		t.Errorf("the second stream = %+v", got[1])
	}
	if got[2].Duration != 0 || got[2].End != -1 {
		t.Errorf("the unfinished stream = %+v, want no length and no end", got[2])
	}
	if joinedStreams(nil, 44100) != nil || joinedStreams([]container.JoinedStream{{}}, 0) != nil {
		t.Error("no streams, or none a rate can time, make a list")
	}
}

// A cut is one link's where every span lies in it, a millisecond of slack at
// either end for a cut point read off a rounded position.
func TestLinkHolding(t *testing.T) {
	const s, ms = time.Second, time.Millisecond
	links := []JoinedStream{{Duration: 10 * s, End: 1}, {Start: 10 * s, Duration: 10 * s, Offset: 1, End: 2}}
	keep := func(from, to time.Duration) cutrange.Range { return cutrange.Range{Start: from, End: to} }
	for _, tc := range []struct {
		name  string
		keeps []cutrange.Range
		link  int // -1 for none
	}{
		{"inside the first", []cutrange.Range{keep(2*s, 3*s)}, 0},
		{"the whole of the second", []cutrange.Range{keep(10*s, 20*s)}, 1},
		{"two spans of the second", []cutrange.Range{keep(11*s, 12*s), keep(13*s, 20*s)}, 1},
		{"off by the slack", []cutrange.Range{keep(10*s-ms, 20*s+ms)}, 1},
		{"off by more", []cutrange.Range{keep(10*s-2*ms, 20*s)}, -1},
		{"one span in each", []cutrange.Range{keep(2*s, 3*s), keep(12*s, 13*s)}, -1},
		{"across the join", []cutrange.Range{keep(9*s, 11*s)}, -1},
	} {
		link, ok := linkHolding(links, tc.keeps)
		if ok != (tc.link >= 0) || ok && link != links[tc.link] {
			t.Errorf("%s: %+v, %v; want link %d", tc.name, link, ok, tc.link)
		}
	}
}
