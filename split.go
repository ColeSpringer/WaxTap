package waxtap

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	// The sheet parser only. It is a standalone package with no engine type in
	// its API; everything that touches the engine goes through internal/media,
	// as the rest of this package does.
	"github.com/colespringer/waxflow/cue"
	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// SplitPlan is what a CUE sheet says about dividing one rip: where each piece
// starts and ends in samples, the metadata the sheet carries for it, and what
// the sheet lists that no piece is written for. It is read-only arithmetic, so
// a caller can show it (or name the outputs from it) before any audio is
// written.
type SplitPlan struct {
	Input string
	// SheetFile is the FILE the sheet names, as spelled. A sheet that names
	// another file may still describe this rip (a sheet written beside a .wav
	// and used on a .flac of it), so it is reported rather than enforced.
	SheetFile string
	// Rate is the source's sample rate, which the sheet's CD frames were
	// converted at.
	Rate int
	// Duration is the rip's length as this plan measured it, which is what a
	// piece reaching the end runs to and what a chapter remap resolves
	// against. It is the read length, not the header's claim, for a source
	// whose headers only claim one.
	Duration time.Duration
	Album    SplitAlbum
	// Pieces are what Split writes, in file order.
	Pieces []SplitPiece
	// Skipped is what the sheet lists that no piece is written for, in the
	// sheet's order: its data tracks, and the pregap after one kept in a FILE
	// of its own. Empty for a sheet of audio tracks alone.
	Skipped []SplitSkip
	// TrackTotal is what TRACKTOTAL states: the disc's own count, every
	// numbered TRACK the sheet lists in any of its files up to and including
	// the last audio one. A mixed-mode disc's audio is so numbered 2 and up of
	// a total that counts its data track, and an Enhanced CD's data track,
	// in a session no player counts, is left out. Audio ahead of track 1, the
	// lead-in or a TRACK 00, is not a track of the disc's.
	TrackTotal int

	// measured is the rip's length as PlanSplit measured it, when its headers
	// only claimed one, and plannedFor the rip that answer is about: the count
	// the pieces were checked against, which Split holds each piece to. Split
	// reuses the pair for that rip and settles the question itself otherwise,
	// since a plan built by hand, restored from its exported fields, or
	// pointed at another file carries no answer to trust (see held).
	measured   media.Measured
	plannedFor string
}

// SplitAlbum is the disc-level metadata a sheet carries.
type SplitAlbum struct {
	Title, Performer      string
	Catalog               string // CATALOG, the disc's UPC/EAN, which the pieces take as their barcode
	Date, Genre, Comment  string // REM DATE, REM GENRE, REM COMMENT
	DiscNumber, DiscTotal string // REM DISCNUMBER, REM TOTALDISCS
}

// SplitPiece is one span of the rip and the metadata for it.
type SplitPiece struct {
	// Track is the sheet's TRACK number, 0 for audio before the first track's
	// INDEX 01: a pregap, or hidden track one audio, which is a song of its own
	// on some discs. It is kept as a piece rather than folded into track 1. A
	// sheet that writes that audio as TRACK 00 gets the same 0, with the title
	// it gave.
	Track int
	// Title is the track's TITLE, "" for the lead-in.
	Title string
	// Performer is the track's PERFORMER, else the disc's.
	Performer string
	ISRC      string
	// Start is the piece's position for display; the cut is made at
	// StartSample.
	Start time.Duration
	// StartSample and EndSample bound the piece, [StartSample, EndSample).
	// EndSample is ToEnd on a piece that runs to whatever the file holds,
	// which the last piece does unless a data track the rip holds follows it.
	StartSample, EndSample int64
}

// ToEnd is the EndSample of a piece, or of a skip, that runs to the rip's end.
const ToEnd = media.ToEnd

// TrackCount is the number of pieces that are tracks: the lead-in is not one,
// and no piece is written for a data track. It is how many of the disc's
// TrackTotal tracks the split writes.
func (p *SplitPlan) TrackCount() int {
	n := 0
	for _, piece := range p.Pieces {
		if piece.Track > 0 {
			n++
		}
	}
	return n
}

// SplitSkip is one thing a sheet lists that the split writes no piece for: a
// data track, which a mixed-mode disc carries ahead of its audio (TRACK 01
// MODE1/2352) and an Enhanced CD after it, or the pregap after a data track
// kept in a FILE of its own, which is in the data track's mode. Cut and written
// they would be noise named after a song; the audio keeps the disc's own
// numbering around them.
type SplitSkip struct {
	// Track is the sheet's TRACK number, 0 for the pregap after a data track
	// in another FILE, which no track names.
	Track int
	// Type is the track's datatype, uppercased (MODE1/2352), "" for that
	// pregap.
	Type string
	// Start, StartSample and EndSample bound the span the rip holds, as a
	// piece's do, and End is where it ends: the rip's own length for a span
	// that runs to the end. StartSample == EndSample is a track the rip holds
	// none of: one listed at frame 0 beside the audio, given a FILE of its
	// own, or lying past the rip's end.
	Start, End             time.Duration
	StartSample, EndSample int64
}

// held is the length Split holds the pieces to: the one PlanSplit measured for
// this rip, or, for a plan that did not come from PlanSplit with this Input, a
// measurement taken now when the rip's headers only claim a length. The zero
// answer is a rip whose headers state an exact count, which bounds the pieces
// on its own.
//
// Without it a piece PlanSplit placed past the length a Matroska or an ASF
// under-declares is refused by the rip's own headers, with the pieces before
// it already written.
func (p *SplitPlan) held(ctx context.Context, runner *media.Runner) (media.Measured, error) {
	if p.plannedFor != "" && p.plannedFor == p.Input {
		return p.measured, nil
	}
	probe, err := runner.Probe(ctx, p.Input)
	if err != nil {
		return media.Measured{}, err
	}
	if !probe.LengthClaimed {
		return media.Measured{}, nil
	}
	length, err := runner.MeasureLength(ctx, p.Input)
	if err != nil {
		return media.Measured{}, err
	}
	return length.Measured(), nil
}

// pieceCut describes piece i as the one span of the rip it keeps, so a carry
// remaps the rip's chapters and synced lyrics onto the piece's own timeline.
func (p *SplitPlan) pieceCut(i int) *appliedCut {
	piece := p.Pieces[i]
	end := p.Duration
	if piece.EndSample != media.ToEnd {
		end = media.SampleTime(piece.EndSample, p.Rate)
	}
	if end <= piece.Start {
		return nil
	}
	return &appliedCut{keeps: []cutrange.Range{{Start: piece.Start, End: end}}, total: p.Duration}
}

// copies plans the packet copy of every piece to its output, so that a rip no copy
// divides is refused with none written. codec is the rip's, which each output has
// to be able to hold.
func (p *SplitPlan) copies(ctx context.Context, runner *media.Runner, outputs []string, codec string, held media.Measured) (*media.SpanCopies, error) {
	spans := make([]cutrange.Range, len(p.Pieces))
	fits := media.ContainersFor(codec) // none for one no container is written with
	for i, out := range outputs {
		if len(fits) > 0 && !media.ContainerAccepts(filepath.Ext(out), codec) {
			return nil, fmt.Errorf("%w: piece %d: cannot copy %s audio into a %s file (choose %s); pass a format to decode it into",
				waxerr.ErrIncompatibleSpec, i+1, codec, filepath.Ext(out), strings.Join(fits, "/"))
		}
		cut := p.pieceCut(i)
		if cut == nil {
			return nil, fmt.Errorf("%w: piece %d holds no samples", waxerr.ErrIncompatibleSpec, i+1)
		}
		spans[i] = cut.keeps[0]
	}
	copies, i, err := runner.PlanSpanCopies(ctx, p.Input, outputs, spans, p.Duration, held)
	if err != nil {
		return nil, fmt.Errorf("waxtap.Split: piece %d (%s): %w", i+1, outputs[i], err)
	}
	return copies, nil
}

// SplitResult reports a completed split.
type SplitResult struct {
	Outputs []string // in piece order
	// Transcoded says the pieces were encoded, false for a split into FormatCopy,
	// which moved the rip's packets.
	Transcoded bool
	// TagCarry itemizes each piece's metadata carry, in piece order; a nil
	// entry is a piece whose carry did not run (the rip had nothing to carry).
	TagCarry []*TagCarry
	// InputLoss counts what each piece's span of the rip lost that the
	// piece's length does not show, in piece order, at the piece's own rate:
	// a hole in the piece it falls in, and a rip cut short in the piece that
	// runs to its end. A nil entry is a piece that lost nothing by either
	// count. See InputLoss.
	InputLoss []*InputLoss
	// UnplayedBytes counts, in piece order, how far the rip goes on behind
	// the end of its track in a stream that does not play, on the piece that
	// runs to that end and zero on the others; see Result.UnplayedBytes.
	UnplayedBytes []int64
	// JoinedStreams lists, in piece order, the streams joined into the rip
	// that each piece is of; see Result.JoinedStreams.
	JoinedStreams [][]JoinedStream
	Warnings      []Warning
}

// PlanSplit reads a CUE sheet against a local rip and returns where the pieces
// fall. It writes nothing. Every refusal is about the pair: a sheet whose
// audio is indexed against several files describes a rip whose tracks are
// already separate, a one-track sheet divides nothing, a rip that holds no
// audio has nothing to divide, and a start past the file's length says the
// sheet does not describe this rip. A data track is not a refusal, whether the
// sheet lists it beside the audio or in a FILE of its own: it is a piece
// nothing writes, listed in Skipped, and the audio keeps the disc's numbering
// around it.
func (c *Client) PlanSplit(ctx context.Context, input string, sheet []byte) (*SplitPlan, error) {
	runner := c.engine()
	probe, err := runner.Probe(ctx, input)
	if err != nil {
		return nil, err
	}
	audio, ok := probe.AudioStream()
	if !ok {
		return nil, fmt.Errorf("%w: no audio stream in %s", waxerr.ErrUnsupportedInput, input)
	}
	if audio.SampleRate%cue.FramesPerSecond != 0 {
		// A sheet addresses CD frames, 1/75 s; a rate 75 does not divide cannot
		// place them on a sample, and a CUE sheet describes a CD rip.
		return nil, fmt.Errorf("%w: %d Hz is not a CD-family rate, so the sheet's frames do not land on samples", waxerr.ErrUnsupportedInput, audio.SampleRate)
	}
	// Read strictly: a line the parser cannot read is a refusal, since a line
	// skipped instead would move a cut without a word.
	sh, err := cue.Parse(sheet)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", waxerr.ErrUnsupportedInput, err)
	}
	f, err := sh.SingleFile()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", waxerr.ErrIncompatibleSpec, err)
	}
	// The length the pieces are checked against is what a read delivers: a
	// Xing MP3 rip declares its full count however short the file is, and a
	// split that trusted it would fail on a later piece with the earlier ones
	// already written. It is also what places a data track after the audio:
	// no demuxer delivers audio past the count it declares, so a data track
	// addressed past it is past the audio whatever the file holds behind it.
	samples := audio.Samples
	total := probe.Format.Duration
	short := probe.Loss
	var measured media.Measured
	if probe.LengthClaimed {
		length, lerr := runner.MeasureLength(ctx, input)
		if lerr != nil {
			return nil, lerr
		}
		samples, total, measured, short = length.Samples, length.Duration, length.Measured(), length.Loss
	}
	if samples == 0 {
		// Known, not unknown: the probe says -1 for a count it lacks, and a
		// lacking one was measured above.
		return nil, fmt.Errorf("%w: %s holds no audio frames, so there is nothing to split", waxerr.ErrUnsupportedInput, input)
	}
	// The one funnel every splitter divides a file by, so a sheet handed to
	// WaxFlow's own cuts at the same samples: the lead-in before track 1 is a
	// piece of its own, and a data track is a piece nothing writes.
	pieces, err := f.Pieces(audio.SampleRate, samples)
	if err != nil {
		// A track that starts past the rip's end reads as a sheet for some
		// other file. When the same sheet fits the length the rip's own header
		// declares, the rip being cut short is why, and the count says so.
		// Asked rather than read off the refusal's wording, and asked of the
		// sheet: its other refusals (one track, a data track ahead of audio)
		// fail at any length and are no business of the truncation.
		if short.TruncatedSamples > 0 {
			if _, derr := f.Pieces(audio.SampleRate, samples+short.TruncatedSamples); derr == nil {
				return nil, fmt.Errorf("%w: %v; the rip is cut short: %s", waxerr.ErrIncompatibleSpec, err, short.Note())
			}
		}
		// The same question of a rip that goes on in a stream its track does
		// not play, as a recording of a stream that changed codec does: the
		// sheet times the whole recording, and nothing decoded the rest to
		// say how long it is, so any longer rip stands in for it.
		if short.UnplayedBytes > 0 {
			if _, derr := f.Pieces(audio.SampleRate, samples+int64(audio.SampleRate)*86400); derr == nil {
				return nil, fmt.Errorf("%w: %v; %s", waxerr.ErrIncompatibleSpec, err, short.UnplayedNote())
			}
		}
		return nil, fmt.Errorf("%w: %v", waxerr.ErrIncompatibleSpec, err)
	}

	plan := &SplitPlan{Input: input, SheetFile: f.Name, Rate: audio.SampleRate, Duration: total, TrackTotal: trackTotal(sh), measured: measured, plannedFor: input}
	plan.Album = SplitAlbum{Title: sh.Title, Performer: sh.Performer, Catalog: sh.Catalog}
	plan.Album.Date, _ = sh.Rem("DATE")
	plan.Album.Genre, _ = sh.Rem("GENRE")
	plan.Album.Comment, _ = sh.Rem("COMMENT")
	plan.Album.DiscNumber, _ = sh.Rem("DISCNUMBER")
	plan.Album.DiscTotal, _ = sh.Rem("TOTALDISCS")
	markJoins(pieces, measured.Joins(), int64(audio.SampleRate/cue.FramesPerSecond))
	plan.Pieces, plan.Skipped = splitPieces(sh, f, pieces, audio.SampleRate, total)
	return plan, nil
}

// markJoins moves the mark between two pieces onto the place where two files joined
// into the rip meet, where one lies less than frame, a CD frame in samples, from it.
// A sheet states no position any closer, and a piece cut beside the join would hold a
// sliver of its neighbor, whose format and tags it could then take, and would be of
// two files, which no copy of an MP3 is. joins are in order, and each takes the mark
// nearest to it.
func markJoins(pieces []cue.Piece, joins []int64, frame int64) {
	for _, join := range joins {
		near, mark := frame, int64(-1)
		for _, p := range pieces {
			if d := max(p.From-join, join-p.From); p.From > 0 && d < near {
				near, mark = d, p.From
			}
		}
		if mark < 0 {
			continue
		}
		for i := range pieces {
			if pieces[i].From == mark {
				pieces[i].From = join
			}
			if pieces[i].To == mark {
				pieces[i].To = join
			}
		}
	}
}

// splitPieces pairs the file's pieces with the sheet's tracks: the pieces the
// split writes, in order, and everything the sheet lists that it does not, in
// the sheet's order, with the span the rip holds of each. total is the rip's
// length, where a span that runs to the end ends.
func splitPieces(sh *cue.Sheet, f *cue.File, pieces []cue.Piece, rate int, total time.Duration) (out []SplitPiece, skipped []SplitSkip) {
	// endOf is a piece's end as the plan states it: any negative To is the
	// file's end.
	endOf := func(c cue.Piece) int64 {
		if c.To < 0 {
			return ToEnd
		}
		return c.To
	}
	skipOf := func(c cue.Piece) SplitSkip {
		s := SplitSkip{Start: media.SampleTime(c.From, rate), StartSample: c.From, EndSample: endOf(c), End: total}
		if s.EndSample != ToEnd {
			s.End = media.SampleTime(s.EndSample, rate)
		}
		return s
	}
	// The data tracks the rip holds part of, by index in f, and the pregap
	// after a data track in an earlier FILE, which no track names.
	held := map[int]cue.Piece{}
	var pregap *cue.Piece
	// A lead-in ahead of a TRACK 00's INDEX 01 is that track's own pregap,
	// and there is no track before it for the audio to belong to, so it is
	// folded into track 0 rather than kept as a second numberless piece
	// that would take the same name.
	fold := false
	for i, c := range pieces {
		switch {
		case c.Audio && c.Track < 0 && i+1 < len(pieces) && pieces[i+1].Audio && pieces[i+1].Track == 0 && f.Tracks[0].Number == 0:
			fold = true
		case c.Audio:
			p := SplitPiece{Start: media.SampleTime(c.From, rate), StartSample: c.From, EndSample: endOf(c)}
			if c.Track >= 0 {
				t := f.Tracks[c.Track]
				p.Track, p.Title, p.ISRC = t.Number, t.Title, t.ISRC
				p.Performer = cmp.Or(t.Performer, sh.Performer)
			}
			if fold && c.Track == 0 {
				p.Start, p.StartSample = 0, 0
			}
			out = append(out, p)
		case c.Track >= 0:
			held[c.Track] = c
		default:
			pregap = &c
		}
	}
	for i := range sh.Files {
		file := &sh.Files[i]
		if file == f && pregap != nil {
			skipped = append(skipped, skipOf(*pregap))
		}
		for ti := range file.Tracks {
			t := &file.Tracks[ti]
			if t.IsAudio() {
				continue
			}
			s := SplitSkip{Track: t.Number, Type: t.Type}
			if c, ok := held[ti]; ok && file == f {
				s = skipOf(c)
				s.Track, s.Type = t.Number, t.Type
			}
			skipped = append(skipped, s)
		}
	}
	return out, skipped
}

// trackTotal is the disc's track count for SplitPlan.TrackTotal: the highest
// number among the sheet's tracks, in any FILE, up to and including the last
// audio one. The highest rather than a count, since a sheet may leave the
// data track out and number its audio from 02, or skip a number, and the disc
// has that many tracks either way.
func trackTotal(sh *cue.Sheet) int {
	high, total := 0, 0
	for _, f := range sh.Files {
		for _, t := range f.Tracks {
			high = max(high, t.Number)
			if t.IsAudio() {
				total = high
			}
		}
	}
	return total
}

// Split writes plan's pieces to outputs, one file per piece in plan order, under
// spec. An encode decodes only each piece's own span, so the whole split costs
// about one decode of the rip. FormatCopy moves the rip's packets instead, for a
// codec that is cut without a decode (MP3, Opus, AAC-LC), and the pieces are as
// exact as decoded ones: they meet to the sample. A rip no copy divides is refused
// before any piece is written. An Opus or AAC decoder settles over the first tenth
// of a second of a copied piece. The sheet's metadata is written onto each piece
// over the rip's own tags and cover art; a metadata failure warns and leaves the
// audio, the way a single file's carry does.
func (c *Client) Split(ctx context.Context, plan *SplitPlan, outputs []string, spec TranscodeSpec) (*SplitResult, error) {
	if plan == nil || len(plan.Pieces) == 0 {
		return nil, fmt.Errorf("%w: no split plan", waxerr.ErrIncompatibleSpec)
	}
	if len(outputs) != len(plan.Pieces) {
		return nil, fmt.Errorf("%w: %d outputs for %d pieces", waxerr.ErrIncompatibleSpec, len(outputs), len(plan.Pieces))
	}
	if err := validateBitrate(&spec); err != nil {
		return nil, err
	}
	if err := validateBitDepth(&spec); err != nil {
		return nil, err
	}
	codec := transcodeCodec(spec.Format)
	for i, out := range outputs {
		if out == "" {
			return nil, fmt.Errorf("%w: piece %d has no output path", waxerr.ErrIncompatibleSpec, i+1)
		}
		if sameFile(out, plan.Input) {
			return nil, fmt.Errorf("%w: piece %d would overwrite the rip at %q", waxerr.ErrIncompatibleSpec, i+1, out)
		}
		for j := i + 1; j < len(outputs); j++ {
			if sameFile(out, outputs[j]) || foldsTogether(out, outputs[j]) {
				return nil, fmt.Errorf("%w: pieces %d and %d share output %q, or differ in it only by case", waxerr.ErrIncompatibleSpec, i+1, j+1, out)
			}
		}
		if err := media.CheckOutputContainer(codec, out); err != nil {
			return nil, err
		}
	}

	runner := c.engine()
	// One probe of the rip, for the facts every piece shares: the source codec
	// (which a copy keeps, and a lossy rip's decode can overshoot, which the
	// clipping policy suppresses) and the engine's remarks on the file.
	in := probeAudio(ctx, runner, plan.Input)
	held, err := plan.held(ctx, runner)
	if err != nil {
		return nil, fmt.Errorf("waxtap.Split: %w", err)
	}
	// render writes piece i. Held to the length the pieces were checked against: a
	// cut in the gap between what the headers declare and what the rip holds
	// passed the plan, and the rip's own declaration would refuse it here.
	render := func(i int) (media.Result, error) {
		p := plan.Pieces[i]
		return runner.RenderSpan(ctx, plan.Input, outputs[i], p.StartSample, p.EndSample, held,
			media.Spec{Codec: codec, Bitrate: spec.Bitrate, BitDepth: spec.BitDepth})
	}
	if codec == media.CodecCopy {
		copies, err := plan.copies(ctx, runner, outputs, in.codec, held)
		if err != nil {
			return nil, err
		}
		defer copies.Close()
		render = func(i int) (media.Result, error) { return copies.Write(ctx, i) }
	}
	res := &SplitResult{Outputs: make([]string, len(outputs)), Transcoded: codec != media.CodecCopy, TagCarry: make([]*TagCarry, len(outputs)), InputLoss: make([]*InputLoss, len(outputs)),
		UnplayedBytes: make([]int64, len(outputs)), JoinedStreams: make([][]JoinedStream, len(outputs))}
	em := newEmitter(nil, "")
	var carry albumCarryWarns
	var levels albumLevels
	damaged := albumInputRemarks{code: WarnInputDamage}
	noted := albumInputRemarks{code: WarnInputNote}
	// joined is the streams joined into the rip, each tagging the pieces that
	// are of it. A rip of a radio stream is such a file, a song a link, and a
	// ripper that keeps it whole writes the sheet beside it.
	joined := held.Joined(plan.Rate)
	// unplayed is the stream behind the rip's track, as the piece that ran to
	// the track's end met it; it leads the rip's remarks. converted is what the
	// pieces play in another format than its own.
	var unplayed media.Loss
	var converted []string
	for i, out := range outputs {
		if err := ensureParentDir(out); err != nil {
			return nil, fmt.Errorf("waxtap.Split: piece %d (%s): %w", i+1, out, err)
		}
		sres, err := render(i)
		if err != nil {
			return nil, fmt.Errorf("waxtap.Split: piece %d (%s): %w", i+1, out, err)
		}
		// The findings are the rip's, found again by each piece's read. The
		// count is the piece's own: a hole in the piece it falls in, and a rip
		// cut short in the piece that runs to its end. A piece with a count
		// leads the one warning (albumInputRemarks), which is what names the
		// span the damage fell in.
		res.InputLoss[i] = inputLossOf(sres.Loss)
		res.UnplayedBytes[i] = sres.Loss.UnplayedBytes
		damaged.observe(out, inputDamageNote(sres.Loss.Lead(sres.InputWarnings)), sres.Loss.Counted())
		unplayed.UnplayedBytes = max(unplayed.UnplayedBytes, sres.Loss.UnplayedBytes)
		converted = mergeRemarks(converted, sres.Converted)
		levels.observe(out, in.codec, sres.Levels)
		tem := newEmitter(nil, "")
		// The piece is one kept span of the rip, so the rip's chapters and synced
		// lyrics are remapped onto it the way a cut's are: shifted to the piece's
		// own timeline, dropped where the piece does not hold them. Carried as
		// they stand they would point at disc positions the piece never had.
		from := c.readTagSource(ctx, plan.Input, joined, plan.pieceCut(i))
		tc, terr := c.splitTags(ctx, plan, i, out, from, tem)
		if terr != nil {
			tem.warn(WarnTagCarry, fmt.Sprintf("could not write the sheet's metadata onto %s: %v", filepath.Base(out), terr))
		}
		res.TagCarry[i], res.JoinedStreams[i] = tc, from.joinedStreams(sres.Loss.Joined)
		carry.observe(em, tem.collected())
		res.Outputs[i] = out
	}
	noted.observe(plan.Input, inputNote(unplayed.LeadNotes(slices.Concat(media.Placed(converted, joined), in.notes))), false)
	carry.warn(em)
	damaged.warn(em)
	noted.warn(em)
	levels.warn(em, PeakCap)
	res.Warnings = em.collected()
	return res, nil
}

// splitTags writes a piece's metadata: the rip's own tags and pictures, as from
// read them, carried first (the transfer, own-audio values dropped since they
// describe the whole rip), then the sheet's fields on top. Per-track fields
// (title, ISRC, the numbering) are the sheet's whether or not it filled them in,
// since the rip's own describe the whole disc; the artist falls back to the
// disc's performer, which is the track's on an ordinary rip. Disc-level fields
// fill only where the rip carried none, since a tagged rip usually knows its
// album better than a REM line does.
//
// A piece that is one of the streams joined into the rip (from.own) carries that
// song's own tags instead, which describe the piece: its title and ISRC stand
// where the sheet states none, and its artist where the sheet names no more than
// the disc's performer, unless an ID3v1 tag cut that very name short.
func (c *Client) splitTags(ctx context.Context, plan *SplitPlan, i int, out string, from tagSource, em *emitter) (*TagCarry, error) {
	p := plan.Pieces[i]
	tc := c.carryTags(ctx, from, out, out, ownAudioDrop, em)
	doc, err := waxlabel.ParseFile(ctx, out)
	if err != nil {
		return tc, err
	}
	ed := doc.Edit()
	set := func(k tag.Key, v string) {
		if v != "" {
			ed.Set(k, v)
		}
	}
	fill := func(k tag.Key, v string) {
		if _, ok := doc.Get(k); !ok {
			set(k, v)
		}
	}
	// Per-track fields are the sheet's whether or not it filled them in: the
	// rip's own TITLE and ISRC describe the whole disc, so keeping them on a
	// piece would label every track with the album's name. The carry wrote
	// the rip's and reported it carried, so one the sheet's value replaces,
	// or leaves empty, is reported left off.
	why := "not carried; the rip's value describes the whole disc, and the piece takes the cue sheet's"
	if from.own {
		why = "not carried; the piece takes the cue sheet's"
	}
	take := func(k tag.Key, v string) {
		have, had := doc.Get(k)
		switch {
		case v != "":
			ed.Set(k, v)
			had = had && !sameValues(k, have, []string{v})
		default:
			ed.Clear(k)
		}
		if had {
			tc.leftOff(string(k), why)
		}
	}
	if p.Title != "" || !from.own {
		take(tag.Title, p.Title)
	}
	if p.ISRC != "" || !from.own {
		take(tag.ISRC, p.ISRC)
	}
	if p.Track == 0 {
		// Audio ahead of track 1 is no track of the disc's, so it has no
		// number, whether the sheet left it unnamed (the lead-in) or wrote it
		// as TRACK 00; a title it gave stays, as any track's does.
		take(tag.TrackNumber, "")
		take(tag.TrackTotal, "")
	} else {
		take(tag.TrackNumber, strconv.Itoa(p.Track))
		// A plan that states no total clears the rip's own, which described a
		// single file and under the sheet's numbers would read "2 of 1".
		total := ""
		if plan.TrackTotal > 0 {
			total = strconv.Itoa(plan.TrackTotal)
		}
		take(tag.TrackTotal, total)
	}
	switch artist, has := doc.Get(tag.Artist); {
	case p.Performer == "":
	case from.own && has && p.Performer == plan.Album.Performer && !id3v1Keeps(artist[0], p.Performer):
	default:
		take(tag.Artist, p.Performer)
	}
	fill(tag.Album, plan.Album.Title)
	fill(tag.AlbumArtist, plan.Album.Performer)
	if strings.Trim(plan.Album.Catalog, "0") != "" { // all zeros for a disc with none
		fill(tag.Barcode, plan.Album.Catalog)
	}
	fill(tag.RecordingDate, plan.Album.Date)
	fill(tag.Genre, plan.Album.Genre)
	fill(tag.Comment, plan.Album.Comment)
	fill(tag.DiscNumber, plan.Album.DiscNumber)
	fill(tag.DiscTotal, plan.Album.DiscTotal)
	planned, err := ed.Prepare()
	if err != nil {
		return tc, err
	}
	_, _, err = executeSaveBack(ctx, planned)
	return tc, err
}

// foldsTogether reports whether two output paths would be one file on a file
// system that folds case, as NTFS and APFS do. A split refuses the pair on
// every system, so a set of pieces is the same set everywhere, and the later
// piece cannot replace the earlier where the fold applies. Normalization is
// not folded: two titles apart only in a composed accent are not a case a
// sheet produces.
func foldsTogether(a, b string) bool {
	pa, e1 := filepath.Abs(a)
	pb, e2 := filepath.Abs(b)
	return e1 == nil && e2 == nil && strings.EqualFold(pa, pb)
}
