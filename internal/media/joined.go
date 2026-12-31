package media

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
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

// streamHead is what the head of one of the streams joined into a source, read as a
// file of its own, says of it.
type streamHead struct {
	format string // formatWords, "" for one that does not open
	counts bool   // it states a length
}

// headsOf reads the heads of streams, those joined into src.
func headsOf(ctx context.Context, src container.Source, hint string, streams []container.JoinedStream) ([]streamHead, error) {
	out := make([]streamHead, len(streams))
	for i, s := range streams {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := s.End
		if end < 0 { // no read met it: the source's last
			end = src.Size()
		}
		if _, info, err := format.OpenDemuxer(io.NewSectionReader(src, s.Offset, end-s.Offset), hint, nil); err == nil {
			t := info.Default()
			out[i] = streamHead{format: formatWords(t.Fmt), counts: t.Samples >= 0}
		}
	}
	return out, nil
}

// conversions is the remarks on those of streams, by index, that kept says are played
// and that play converted to base: one for each format, at the first of them in it, in
// the words of WaxFlow's own on an MP3 or ADTS file (convertedMark).
func conversions(streams []container.JoinedStream, heads []streamHead, base string, kept func(i int) bool) []string {
	var out []string
	told := []string{base, ""}
	for i, s := range streams {
		if f := heads[i].format; kept(i) && !slices.Contains(told, f) {
			told = append(told, f)
			out = append(out, fmt.Sprintf("the stream goes on at %s%s%s (offset %d)", f, convertedMark, base, s.Offset))
		}
	}
	return out
}

// formatWords is f as WaxFlow's remark on a stream of another format has it.
func formatWords(f audio.Format) string {
	switch f.Channels {
	case 1:
		return fmt.Sprintf("%d Hz mono", f.Rate)
	case 2:
		return fmt.Sprintf("%d Hz stereo", f.Rate)
	}
	return fmt.Sprintf("%d Hz in %d channels", f.Rate, f.Channels)
}

// holds reports whether keeps, spans of the source s is joined into, hold more
// than slack of it.
func (s JoinedStream) holds(keeps []cutrange.Range, slack time.Duration) bool {
	return slices.ContainsFunc(keeps, func(k cutrange.Range) bool {
		return min(k.End, s.Start+s.Duration)-max(k.Start, s.Start) > slack
	})
}

// joinSlack is how much of a neighbor a cut may hold and still be at a stream's
// edge: a cut point is taken to a millisecond, which is how finely a caller may
// have read where one starts.
const joinSlack = time.Millisecond

// settledSource is an open source as a cut is planned on it: its track with the
// measurement over it, and the measurement. found is the damage a measurement
// taken here met, nil where the caller had measured already and has it.
type settledSource struct {
	src         container.Source // the source, with the index its measurement built
	hint, input string           // input names the file for an error
	track       container.Track
	source      Measured
	found       []string
	grid        func() (int, error) // the packet grid (gridOnce)
	part        *part               // what src is of the file, nil for the whole of it
	parts       map[[2]int64]settledSource
}

// part is a run of the streams joined into a file, from the first to the last that
// a cut keeps audio of. Its bytes are a file of their own, which opens in the format
// of its first stream, so a cut made of it comes in the format of the first stream
// it keeps and converts no stream for one it leaves out.
//
// What the walk of the file says of the part stands over what is read off the part
// alone: ffmpeg's concat writes one head for all it joins, whose count is of more
// than the part and whose trim ends the last of them.
type part struct {
	start   time.Duration // where it plays in the file
	offset  int64         // and where its bytes begin
	samples int64         // as many of its own samples as the file plays

	found    []string // the damage the walk of the file met in it
	walked   []string // what the walk of the part alone did that found stands for
	counts   bool     // the count at its head is of no more than the part
	unplayed int64    // Loss.UnplayedBytes, for one that ends where the file's track does
}

// run is the streams joined into s from the first to the last that keeps hold more
// than slack of, by index, and the bytes they take. ok is false where they are all
// of s, or there is no telling.
func (s settledSource) run(keeps []cutrange.Range, slack time.Duration) (first, last int, from, to int64, ok bool) {
	streams := s.source.Joined(s.track.Fmt.Rate)
	held := func(st JoinedStream) bool { return st.holds(keeps, slack) }
	if first = slices.IndexFunc(streams, held); first < 0 {
		return 0, 0, 0, 0, false
	}
	last = len(streams) - 1
	for !held(streams[last]) {
		last--
	}
	from, to = streams[first].Offset, streams[last].End
	if to < 0 { // no read met it: the file's last
		to = s.src.Size()
	}
	return first, last, from, to, last-first < len(streams)-1
}

// narrowed is what a cut of s to keeps is made of, which is total long, with the two
// on its own timeline: s, or the part of it that keeps holds audio of where its
// streams do not play on as one. Streams that are all alike read the same either
// way, but no copy states the trims where MP3s meet, so one is made of as few as it
// can be. The part is measured, which takes a concurrency slot, so a caller holding
// one must not reach here. Where its own walk does not find in it what that of the
// whole did, the cut is made of the whole after all (partOf).
func (r *Runner) narrowed(ctx context.Context, s settledSource, keeps []cutrange.Range, total, slack time.Duration, copying bool) (settledSource, []cutrange.Range, time.Duration, error) {
	if s.track.Chained == 0 && !(copying && joinedMP3(s.track)) {
		return s, keeps, total, nil
	}
	first, last, from, to, ok := s.run(keeps, slack)
	if !ok {
		return s, keeps, total, nil
	}
	streams := s.source.Joined(s.track.Fmt.Rate)
	start := streams[first].Start
	length := streams[last].Start + streams[last].Duration - start
	own := make([]cutrange.Range, len(keeps))
	for i, k := range keeps {
		own[i] = cutrange.Range{Start: max(k.Start-start, 0), End: min(k.End-start, length)}
		if own[i].Start >= own[i].End { // of a stream left out alone
			return s, keeps, total, nil
		}
	}
	of, known := s.parts[[2]int64{from, to}]
	if !known {
		src := io.NewSectionReader(s.src, from, to-from)
		l, err := r.measureSource(ctx, src, s.hint, s.input)
		if err != nil {
			return settledSource{}, nil, 0, err
		}
		if err := r.acquire(ctx); err != nil {
			return settledSource{}, nil, 0, err
		}
		of = s.partOf(first, last, src, l)
		r.release()
		of.grid = r.gridOnce(ctx, of.src, of.hint)
		s.parts[[2]int64{from, to}] = of
	}
	if of.part == nil {
		return s, keeps, total, nil
	}
	return of, own, length, nil
}

// partOf is the part of s made of its streams from first to last, whose bytes are
// src, as l, a measurement of those, found it. It has no part where that found other
// streams than the walk of the file did: the count at the head of an MP3 that broke
// off is taken for that of the files behind it too, whose joins then play as audio
// (docs/upstream-requests.md, WaxFlow).
func (s settledSource) partOf(first, last int, src *io.SectionReader, l Length) settledSource {
	streams, base := s.source.walked.Joined[first:last+1], s.track.Fmt.Rate
	_, from, size := src.Outer()
	to := from + size
	m := l.Measured()
	p := &part{start: SampleTime(streams[0].Start, base), offset: from, samples: m.Samples, walked: l.Warnings}
	m.walked.Joined = p.placed(streams, m)
	if !slices.EqualFunc(m.walked.Joined, streams, func(a, b container.JoinedStream) bool { return a.Offset == b.Offset }) {
		return settledSource{}
	}
	for _, w := range s.source.found {
		// One on the edge is of the stream that ends there, which states how short it
		// is at its last byte, or of the one that begins there, as its own walk tells.
		at, ok := offsetOf(w)
		if ok && (from < at && at < to || (at == from || at == to) && slices.ContainsFunc(l.Warnings, func(own string) bool { o, ok := offsetOf(own); return ok && from+o == at })) {
			p.found = append(p.found, w)
		}
	}
	if n := len(s.source.found); n >= container.MaxWarnings {
		// A full list holds no more, so what lies past its last is the part's to tell,
		// but for a count at its head, which truncated tells.
		past, _ := offsetOf(s.source.found[n-1])
		p.walked = slices.DeleteFunc(slices.Clone(p.walked), func(own string) bool {
			o, ok := offsetOf(own)
			return ok && from+o > past && !strings.Contains(own, countMark)
		})
	}
	if l.Loss.TruncatedSamples > 0 {
		// ffmpeg's concat leaves the streams behind its one head without any, so the
		// count is of the part alone where the next stream has a head, or where the
		// walk of the file found the count short here.
		p.counts = last == len(s.source.walked.Joined)-1 || s.source.heads[last+1].counts ||
			slices.ContainsFunc(p.found, func(w string) bool { return strings.Contains(w, countMark) }) || s.ranOver(from, to)
	}
	// Each stream's length in the file is rounded to a sample of the first one's rate.
	end := streams[len(streams)-1]
	length := SampleTime(end.Start+end.Samples, base) - p.start
	if rate := m.walked.Fmt.Rate; SampleTime(m.Samples, rate) > length+SampleTime(int64(len(streams)+1), base) {
		p.samples = samplesOf(length, rate)
	}
	if last == len(s.source.walked.Joined)-1 {
		p.unplayed = s.source.unplayed
	}
	m.unplayed, m.heads = p.unplayed, s.source.heads[first:last+1]
	return settledSource{src: &indexed{Source: src, index: m.index}, hint: s.hint, input: s.input, source: m, track: m.over(m.walked), part: p}
}

// placed is the streams of the part, as m, its own measurement, found them on its
// timeline, at the bytes and with the tags that streams, the file's list of them,
// says they have there.
func (p *part) placed(streams []container.JoinedStream, m Measured) []container.JoinedStream {
	out := slices.Clone(m.walked.Joined)
	if len(out) == 0 { // a file of one stream lists none
		out = []container.JoinedStream{{Samples: m.Samples}}
	}
	for i := range out {
		at := out[i].Offset + p.offset
		out[i].Offset = at
		if out[i].End > 0 {
			out[i].End += p.offset
		}
		if j := slices.IndexFunc(streams, func(s container.JoinedStream) bool { return s.Offset == at }); j >= 0 {
			out[i].End, out[i].Unread = streams[j].End, streams[j].Unread
		}
	}
	return out
}

// damage is what a read of the part found damaged, told at its place in the file:
// what the walk of the file met there in that walk's words, then what no walk finds.
func (p *part) damage(found []string) []string {
	return slices.Concat(p.found, offsetBy(slices.DeleteFunc(slices.Clone(found), func(w string) bool { return slices.Contains(p.walked, w) }), p.offset))
}

// truncated is n, how far a read of the part ended short of the length its head
// states, or nothing where that is a count of more than the part.
func (p *part) truncated(n int64) int64 {
	if !p.counts {
		return 0
	}
	return n
}

// ranOver reports whether the MP3 at the bytes from to to broke off inside a frame
// that ran on over the head of the file behind it, whose first bytes then lie in it:
// a tag, or the frame that counts the others.
func (s settledSource) ranOver(from, to int64) bool {
	// No frame is longer than 1441 bytes, and the next is found within as many.
	last := make([]byte, min(4096, (to-from)/2))
	if _, err := s.src.ReadAt(last, to-int64(len(last))); err != nil {
		return false
	}
	return slices.ContainsFunc([]string{"ID3\x02", "ID3\x03", "ID3\x04", "Xing", "Info", "VBRI"}, func(mark string) bool { return bytes.Contains(last, []byte(mark)) })
}

// open opens s to decode. The error is the engine's.
func (s settledSource) open() (format.Media, error) {
	med, err := format.Open(s.src, s.hint, nil)
	if err != nil || s.part == nil {
		return med, err
	}
	return &partMedia{Forwarder: format.Forwarder{Media: med}, part: s.part}, nil
}

// partMedia is the media of a part, whose Info tells what it finds as part.damage
// does. The streams are listed by the measurement the media is held to.
type partMedia struct {
	format.Forwarder
	part *part
	info format.Info
}

func (m *partMedia) Info() *format.Info {
	in := m.Media.Info()
	m.info = *in
	m.info.Warnings, m.info.Notes = m.part.damage(in.Warnings), offsetBy(in.Notes, m.part.offset)
	m.info.Truncated, m.info.Unplayed = m.part.truncated(in.Truncated), m.part.unplayed
	return &m.info
}

// converted is the remarks on the streams that keeps, spans of s, hold audio of and
// that play converted to the format s opens in.
func (s settledSource) converted(keeps []cutrange.Range, slack time.Duration) []string {
	streams := s.source.Joined(s.track.Fmt.Rate)
	return conversions(s.source.walked.Joined, s.source.heads, formatWords(s.track.Fmt), func(i int) bool { return streams[i].holds(keeps, slack) })
}

// ProbeKept is audio, the stream a probe of input found, as a cut to keeps opens it:
// in the format of the first of the streams joined into it that the cut keeps.
// converted is what the measurement remarked on those it keeps that play converted
// to that. source is what [Runner.MeasureLength] found of input.
func (r *Runner) ProbeKept(ctx context.Context, input string, source Measured, keeps []cutrange.Range, audio ProbeStream) (kept ProbeStream, converted []string, err error) {
	if source.walked.Chained == 0 {
		return audio, nil, nil
	}
	src, closeSrc, err := openSource(input)
	if err != nil {
		return ProbeStream{}, nil, err
	}
	defer closeSrc()
	of, own, err := r.kept(ctx, source.of(src, hintFor(input), input), keeps)
	if err != nil {
		return ProbeStream{}, nil, err
	}
	if of.part != nil {
		p, err := r.ProbeSource(ctx, of.src, input, of.hint)
		if err != nil {
			return ProbeStream{}, nil, err
		}
		if a, ok := p.AudioStream(); ok {
			audio = a
		}
	}
	return audio, of.converted(own, joinSlack), nil
}

// kept is what a decode of a cut of s, a whole file, to keeps is made of (narrowed),
// and keeps on its timeline.
func (r *Runner) kept(ctx context.Context, s settledSource, keeps []cutrange.Range) (of settledSource, own []cutrange.Range, err error) {
	of, own, _, err = r.narrowed(ctx, s, keeps, SampleTime(s.source.Samples, s.track.Fmt.Rate), joinSlack, false)
	return of, own, err
}

// of is src, the source m is of, as a cut is planned on it.
func (m Measured) of(src container.Source, hint, input string) settledSource {
	return settledSource{src: &indexed{Source: src, index: m.index}, hint: hint, input: input, track: m.over(m.walked), source: m, parts: map[[2]int64]settledSource{}}
}

// Joins is where the streams joined into the source meet, in samples of its rate: the
// start of each but the first.
func (m Measured) Joins() []int64 {
	var out []int64
	for i, s := range m.walked.Joined {
		if i > 0 {
			out = append(out, s.Start)
		}
	}
	return out
}

// indexed is a source that keeps the index its measurement built, which the engine
// places a cut's first packet by instead of reading all that lies ahead of it. It has
// one for an MP3 of one stream with nothing damaged in it.
type indexed struct {
	container.Source
	index []byte
}

// indexes is the engine's index cache (waxflow.IndexCache): each source keeps its own.
type indexes struct{}

func (indexes) Load(src container.Source) []byte {
	if s, ok := src.(*indexed); ok {
		return s.index
	}
	return nil
}

func (indexes) Save(src container.Source, index []byte) {
	if s, ok := src.(*indexed); ok {
		s.index = index
	}
}

func (c indexes) Drop(src container.Source) { c.Save(src, nil) }
