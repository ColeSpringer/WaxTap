package media

import (
	"testing"
	"time"

	"github.com/colespringer/waxflow/audio"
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

// A cut is made of the streams from the first to the last it holds audio of, with a
// millisecond of slack at either end for a cut point read off a rounded position,
// and of the whole where that is all of them.
func TestStreamsACutHolds(t *testing.T) {
	const s, ms = time.Second, time.Millisecond
	// Three of 10 s, at bytes 0, 100 and 200 of 300.
	m := Measured{Samples: 30000, walked: container.Track{Fmt: audio.Format{Rate: 1000}, Joined: []container.JoinedStream{
		{Samples: 10000, End: 100}, {Start: 10000, Samples: 10000, Offset: 100, End: 200}, {Start: 20000, Samples: 10000, Offset: 200, End: -1}}}}
	of := m.of(container.BytesSource(make([]byte, 300)), "", "")
	keep := func(from, to time.Duration) cutrange.Range { return cutrange.Range{Start: from, End: to} }
	for _, tc := range []struct {
		name     string
		keeps    []cutrange.Range
		slack    time.Duration
		from, to int64 // 0, 0 for the whole
	}{
		{"inside the first", []cutrange.Range{keep(2*s, 3*s)}, ms, 0, 100},
		{"the whole of the second", []cutrange.Range{keep(10*s, 20*s)}, ms, 100, 200},
		{"two spans of the second", []cutrange.Range{keep(11*s, 12*s), keep(13*s, 20*s)}, ms, 100, 200},
		{"off by the slack", []cutrange.Range{keep(10*s-ms, 20*s+ms)}, ms, 100, 200},
		{"off by the slack, exactly", []cutrange.Range{keep(10*s-ms, 20*s)}, 0, 0, 200},
		{"off by more", []cutrange.Range{keep(10*s-2*ms, 20*s)}, ms, 0, 200},
		{"the last two", []cutrange.Range{keep(12*s, 30*s)}, ms, 100, 300},
		{"one span in each of the first two", []cutrange.Range{keep(2*s, 3*s), keep(12*s, 13*s)}, ms, 0, 200},
		{"all but the second", []cutrange.Range{keep(0, 10*s), keep(20*s, 30*s)}, ms, 0, 0},
		{"next to nothing", []cutrange.Range{keep(10*s, 10*s+ms)}, ms, 0, 0},
	} {
		_, _, from, to, ok := of.run(tc.keeps, tc.slack)
		if !ok {
			from, to = 0, 0
		}
		if ok != (tc.to > 0) || from != tc.from || to != tc.to {
			t.Errorf("%s: bytes %d to %d, %v; want %d to %d", tc.name, from, to, ok, tc.from, tc.to)
		}
	}
}
