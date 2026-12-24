package media

import (
	"time"

	"github.com/colespringer/waxflow/container"
)

// JoinedStream is one of the streams joined end to end in a source and played
// as one track (container.JoinedStream): a link of a chained Ogg file, as each
// song of a radio recording is, or an MP3 or ADTS file with others behind it.
type JoinedStream struct {
	// Start is where it plays on the timeline of the result or measurement
	// that lists it, and Duration for how long.
	Start, Duration time.Duration
	// Offset and End are its bytes in the source file, tags and all. They are a
	// file of its own, which a tag library reads its tags from. End is -1 for
	// one whose end no read has met.
	Offset, End int64
	// Unread says it holds tags no reader of the whole file takes. One takes
	// the tags the file opens with, or the APEv2 or ID3v1 tag it ends with
	// where it opens with none.
	Unread bool
}

// joinedStreams is streams, the engine's list at rate, as WaxTap carries it.
// Streams that adjoin in samples adjoin here.
func joinedStreams(streams []container.JoinedStream, rate int) []JoinedStream {
	if len(streams) == 0 || rate <= 0 {
		return nil
	}
	out := make([]JoinedStream, len(streams))
	for i, s := range streams {
		start := SampleTime(s.Start, rate)
		out[i] = JoinedStream{Start: start, Duration: SampleTime(s.Start+max(s.Samples, 0), rate) - start,
			Offset: s.Offset, End: s.End, Unread: s.Unread}
	}
	return out
}
