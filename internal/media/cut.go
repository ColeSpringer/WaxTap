package media

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/tempfile"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// Mode selects how a cut is rendered. The facade maps waxtap.CutMode onto these.
type Mode uint8

const (
	// ModeSmart copies (lossless cut-remux) when the cut keeps the source codec,
	// and re-encodes when a transcode, downmix, gain, or crossfade is involved.
	ModeSmart Mode = iota
	// ModeCopy forces a lossless cut-remux. It cannot transcode, downmix, or
	// crossfade, and it fails when WaxFlow cannot cut-remux the source codec.
	ModeCopy
	// ModeAccurate forces a re-encode.
	ModeAccurate
	// ModeCopyExact is ModeCopy with spliced interior joins; see
	// CutSpec.SpliceTrims.
	ModeCopyExact
)

func (m Mode) String() string {
	switch m {
	case ModeCopy:
		return "copy"
	case ModeAccurate:
		return "accurate"
	case ModeCopyExact:
		return "copy-exact"
	default:
		return "smart"
	}
}

// CutSpec describes a resolved cut. Keeps are the spans to retain, in order, on
// the source timeline; Total is the source duration. CopyCut asks for a lossless
// cut-remux (kept codec, byte-identical packets), which WaxTap tries first and
// falls back from to Encode when WaxFlow declines the source codec, or the
// destination or the cut's shape, which Declined names. Encode names the
// re-encode used for the re-encode path (or the CopyCut fallback).
type CutSpec struct {
	Keeps     []cutrange.Range
	Total     time.Duration
	Crossfade time.Duration
	CopyCut   bool
	// RequireCopyCutMode and RequireCopyFormat each fail the cut rather than
	// re-encoding when WaxFlow declines the lossless cut-remux: an explicit copy
	// request, which silently re-encoding would break.
	//
	// They are two fields rather than one bool so the refusal can name the flag
	// the caller actually passed. They are independent and may both be set.
	RequireCopyCutMode bool // --cut-mode copy
	RequireCopyFormat  bool // --format copy
	// SpliceTrims asks WaxFlow for exact interior splices (TranscodeOptions
	// .SpliceTrims): the pre-roll packets ahead of each interior head carry a
	// full-duration discard and each interior tail is exact. Only a Matroska
	// destination can state those trims, so the caller has already held the
	// output to .mka/.mkv/.webm; a declined plan fails the cut like every other
	// explicit copy request rather than re-encoding.
	SpliceTrims bool
	Encode      Spec
	// Source is the length a read of the source delivers, when the caller
	// measured it (Runner.MeasureLength) because the headers only claim a
	// length. The composed timeline holds every span to it, in both directions:
	// a span reaching the end asks for what the file has, and a file holding
	// more than its headers declare gives up the declaration, not the audio.
	// The zero value means the caller did not measure, and Render measures the
	// source itself rather than plan a bounded span against a number nothing
	// confirmed; a file whose headers state an exact count is not measured
	// either way.
	Source Measured
}

// requireCopy reports whether either explicit copy request is in force.
func (s CutSpec) requireCopy() bool { return s.RequireCopyCutMode || s.RequireCopyFormat }

// copyFlags names the copy requests this spec carries, for advice that tells
// the caller to drop a flag they actually wrote.
func (s CutSpec) copyFlags() string {
	switch {
	case s.SpliceTrims:
		return "--cut-mode copy-exact"
	case s.RequireCopyCutMode && s.RequireCopyFormat:
		return "--format copy / --cut-mode copy"
	case s.RequireCopyCutMode:
		return "--cut-mode copy"
	default:
		return "--format copy"
	}
}

// decodeReason names what in this spec forces a decode, for the refusal above.
func decodeReason(s CutSpec) string {
	switch {
	case s.Crossfade > 0:
		return "a crossfade"
	case s.Encode.Channels != 0:
		return "a downmix"
	case s.Encode.GainDB != 0:
		return "a loudness gain"
	default:
		return "a re-encode"
	}
}

// CopyDecline says why a cut that would have copied packets decoded instead.
// Render reports it on CutResult.Declined; NotDeclined means the packets were
// copied, or no copy was in question (CutSpec.CopyCut false). WaxFlow's
// declines carry no reason, so the reasons are WaxTap's own: one is decided
// before any plan is asked for, one by asking for a second plan, and the rest
// read off the source and the cut that the plan declined.
type CopyDecline uint8

const (
	NotDeclined CopyDecline = iota
	// DeclinedCodec: the source codec cannot be cut in place at all (FLAC's
	// frame numbering, Vorbis's overlap, ALAC, PCM, and every codec WaxFlow
	// only decodes); waxflow.Cuttable.
	DeclinedCodec
	// DeclinedStreamStart: an HE-AAC packet cut must keep the stream start,
	// and this cut's first span does not.
	DeclinedStreamStart
	// DeclinedContainer: the destination declined a cut another container
	// takes (raw ADTS, which states no trims): the same cut planned into
	// flat MP4 was accepted.
	DeclinedContainer
	// DeclinedCut: the codec can and the container could, and WaxFlow
	// declined this cut's shape (a span holding no whole packet, spans too
	// close together, a trim the walk could not place) or the packet walk
	// could not index the source.
	DeclinedCut
	// DeclinedChained: the cut keeps more than one link of a chained stream (a
	// recording of an Icecast stream), and no packet copy carries two links'
	// headers. A cut that stays in one copies (planCut).
	DeclinedChained
	// DeclinedFormats: the cut keeps more than one of the streams joined into a
	// bare MP3 or ADTS source, and those from the first to the last of them, one it
	// leaves out between them included, differ in format.
	DeclinedFormats
	// DeclinedJoined: the cut keeps more than one of the MP3 files joined into
	// the source, whose joins hold trims one MP3 header cannot state.
	DeclinedJoined
	// DeclinedSpans: an MP3 packet cut keeps one span, since the frames of a
	// later one start in the data of frames the cut leaves out.
	DeclinedSpans
)

// String spells the decline, for a log line or a test failure that would
// otherwise print a bare integer.
func (d CopyDecline) String() string {
	switch d {
	case DeclinedCodec:
		return "codec"
	case DeclinedStreamStart:
		return "stream-start"
	case DeclinedContainer:
		return "container"
	case DeclinedCut:
		return "cut"
	case DeclinedChained:
		return "chained"
	case DeclinedFormats:
		return "formats"
	case DeclinedJoined:
		return "joined"
	case DeclinedSpans:
		return "spans"
	default:
		return "none"
	}
}

// Cause words the decline as a clause: of a cut a caller asked to copy by name,
// which it refuses, and of one that decoded instead, which it explains. codec
// is the source's, as a probe names it.
func (d CopyDecline) Cause(codec string) string {
	switch d {
	case DeclinedStreamStart:
		return "an HE-AAC packet cut must keep the stream start, and this cut's first span does not"
	case DeclinedContainer:
		return "raw ADTS (.aac) cannot state the trims this cut needs"
	case DeclinedCut:
		return "the packet copy declined this cut's shape (a span must hold a whole packet, spans must not sit too close together, and the packet walk must index the source)"
	case DeclinedChained:
		return "it keeps more than one link of a chained stream (a radio recording's songs, each with its own headers), which no packet copy carries"
	case DeclinedFormats:
		return "it spans joined streams that differ in sample rate or channel count, and no packet copy carries that"
	case DeclinedJoined:
		return "it keeps more than one of the MP3 files joined into the input, and a copy cannot state the encoder's trim at each join"
	case DeclinedSpans:
		return "an MP3 packet cut keeps one span, and this cut keeps more"
	default:
		return fmt.Sprintf("%s packets cannot be cut in place (%s can)", codec, andList(waxflow.CutFormats()))
	}
}

// CutFormats names the formats WaxFlow cuts without a decode, wherever the cut
// starts, by their probe names.
func CutFormats() []string { return waxflow.CutFormats() }

// andList is names in prose: "opus and aac", "opus, mp3 and aac".
func andList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " and " + names[last]
}

// CutResult reports a completed cut.
type CutResult struct {
	Output  string
	Removed time.Duration
	Mode    Mode
	Applied bool
	// Declined says why a copy cut decoded instead of moving packets;
	// NotDeclined when the copy ran or none was in question.
	Declined CopyDecline
	// Levels is WaxFlow's level measurement of the cut re-encode; see
	// Result.Levels. It is always zero for a lossless cut-remux.
	Levels Levels
	// InputWarnings is the input damage the read found, complete as of the
	// end of the write; see Result.InputWarnings. A cut reads only the spans
	// it keeps, so damage inside a removed span stays unreported here. What
	// opening the file finds is reported whatever the spans: an Ogg file cut
	// short in its last page says so when it is opened.
	InputWarnings []string
	// Loss is the engine's count of what the kept spans lost; see Result.Loss.
	// A hole inside a removed span is not in it, a truncation or a stream
	// that does not play only when the last span runs to the end of the
	// source, and of the joined streams those the kept spans play.
	Loss Loss
	// Keeps are the spans the output really holds, on the source timeline. A
	// packet copy snaps each interior join inward to the packet grid and
	// reports the landed spans here; a re-encode keeps exactly what was asked
	// and reports the request. Removed, and every remap of source-timeline
	// metadata, follow Keeps rather than the request.
	Keeps []cutrange.Range
	// Snaps counts the interior joins the packet copy moved and SnapMax is
	// the largest single move. A join is a cut point, so the one range a
	// caller removed is one join however many of its two edges moved; both
	// are zero for a re-encode and for a copy whose edges already sat on the
	// grid.
	Snaps   int
	SnapMax time.Duration
}

// Render applies spec's cut to input and writes the result to output. Output is
// staged and atomically renamed on success. When CopyCut is set and no downmix,
// gain, or crossfade is requested, Render tries a lossless cut-remux first and
// re-encodes when the copy declines, saying why on Declined.
//
// input and output must name different files, for the reason Transcode gives.
func (r *Runner) Render(ctx context.Context, input, output string, spec CutSpec) (CutResult, error) {
	if len(spec.Keeps) == 0 {
		return CutResult{}, fmt.Errorf("%w: cut would remove the entire track", waxerr.ErrIncompatibleSpec)
	}

	src, closeSrc, err := openSource(input)
	if err != nil {
		return CutResult{}, err
	}
	defer closeSrc()

	// The concurrency slot is taken around the work that reads or writes audio,
	// rather than here: a measurement takes one of its own, and a concurrency-1
	// Runner held one here would deadlock against itself.
	hint := hintFor(input)
	outExt := hintFor(output)
	whole, err := r.settled(ctx, src, hint, input, spec.Source)
	if err != nil {
		return CutResult{}, err
	}
	// A lossless cut-remux applies when the caller wants the source codec kept and
	// nothing forces a decode (no downmix, gain, or crossfade).
	tryRemux := spec.CopyCut && spec.Crossfade == 0 && spec.Encode.Channels == 0 && spec.Encode.GainDB == 0
	in, own, total, err := r.narrowed(ctx, whole, spec.Keeps, spec.Total, joinSlack, tryRemux)
	if err != nil {
		return CutResult{}, err
	}

	staged, err := tempfile.New(output)
	if err != nil {
		return CutResult{}, err
	}
	defer staged.Discard()

	mode := Mode(ModeAccurate)
	declined := NotDeclined
	var levels Levels
	var found []string
	var loss Loss
	keeps := spec.Keeps
	snaps, snapMax := 0, time.Duration(0)
	if tryRemux {
		cut, why, perr := r.planCut(in, outExt, own, total, spec.SpliceTrims)
		if perr != nil {
			return CutResult{}, classifyEngineError(perr, input, output)
		}
		if why == NotDeclined {
			out, werr := r.writeCut(ctx, cut, staged)
			if werr != nil {
				return CutResult{}, classifyEngineError(werr, input, output)
			}
			mode, found, loss = ModeCopy, out.found, out.loss
			if spec.SpliceTrims {
				mode = ModeCopyExact
			}
			keeps, snaps, snapMax = out.keeps, out.snaps, out.snapMax
		} else {
			// WaxFlow declined a lossless cut-remux of the source codec (e.g. FLAC),
			// or of the cut's shape (HE-AAC packet-cuts only from the stream start).
			declined = why
			cause := why.Cause(codecName(in.track.Codec))
			if spec.SpliceTrims {
				// copy-exact asked for a packet cut by name, so it fails here
				// rather than delivering a decode the request ruled out.
				return CutResult{}, fmt.Errorf("%w: copy-exact needs a packet-level cut, and this one declined: %s; use --cut-mode accurate",
					waxerr.ErrIncompatibleSpec, cause)
			}
			if spec.requireCopy() {
				return CutResult{}, fmt.Errorf("%w: cannot losslessly copy-cut this cut: %s; %sdrop %s to re-encode, which stays lossless for a lossless source",
					waxerr.ErrIncompatibleSpec, cause, copyRemedy(why), spec.copyFlags())
			}
			// Fall through to a re-encode, which stays lossless for a lossless
			// source. A copy spec whose source has no same-family encoder (WMA,
			// Musepack) has no fallback to fall to; failing here names the escape, where
			// the engine would only say "no output format requested".
			if spec.Encode.Codec == CodecCopy {
				return CutResult{}, fmt.Errorf("%w: this source codec cannot be packet-cut and has no same-family encoder; pass an explicit format (e.g. flac) to render the cut", waxerr.ErrIncompatibleSpec)
			}
			if levels, found, loss, err = r.cutReencode(ctx, in, outExt, own, total, spec, staged); err != nil {
				return CutResult{}, classifyEngineError(err, input, output)
			}
		}
	} else {
		// An explicit copy request must not reach a decode. Nothing routes one
		// here today (the facade refuses a copy beside a transcode or a
		// crossfade, and the pipeline refuses one beside a fold), so this
		// guards the contract rather than a path: silently re-encoding and
		// reporting ModeAccurate is exactly what CutSpec.SpliceTrims and
		// RequireCopyCutMode exist to prevent.
		if spec.requireCopy() || spec.SpliceTrims {
			return CutResult{}, fmt.Errorf("%w: this cut needs a decode (%s), which %s forbids",
				waxerr.ErrIncompatibleSpec, decodeReason(spec), spec.copyFlags())
		}
		if levels, found, loss, err = r.cutReencode(ctx, in, outExt, own, total, spec, staged); err != nil {
			return CutResult{}, classifyEngineError(err, input, output)
		}
	}
	found = sourceWarnings(slices.Concat(whole.found, found))

	if err := staged.Commit(); err != nil {
		return CutResult{}, err
	}
	return CutResult{
		Output:        output,
		Removed:       spec.Total - cutrange.OutputDuration(keeps, spec.Crossfade),
		Mode:          mode,
		Applied:       true,
		Declined:      declined,
		Levels:        levels,
		InputWarnings: found,
		Loss:          loss,
		Keeps:         keeps,
		Snaps:         snaps,
		SnapMax:       snapMax,
	}, nil
}

// settled is src settled for a cut. A source whose headers only claim a length
// and that the caller did not measure is measured here, so that no span is ever
// planned against a number nothing confirmed. The walk behind it also places the
// trims inside the source and finds the streams joined into it, without which a
// packet cut would meet a refusal part way instead of declining.
func (r *Runner) settled(ctx context.Context, src container.Source, hint, input string, source Measured) (settledSource, error) {
	if err := r.acquire(ctx); err != nil {
		return settledSource{}, err
	}
	demux, info, err := format.OpenDemuxer(src, hint, nil)
	r.release() // which the measurement below takes for itself
	if err != nil {
		return settledSource{}, fmt.Errorf("%w: %v", waxerr.ErrUnsupportedInput, err)
	}
	var found []string
	if source.Samples <= 0 && lengthClaimed(demux, info.Default()) {
		length, err := r.measureSource(ctx, src, hint, input)
		if err != nil {
			return settledSource{}, err
		}
		if length.Samples == 0 {
			// Measured, and empty. Planning on would fall back to the header's
			// claim, the one span shape WaxFlow reports as a blind request
			// rather than as the file it is.
			return settledSource{}, fmt.Errorf("%w: the input holds no audio frames, so there is nothing to cut", waxerr.ErrUnsupportedInput)
		}
		source, found = length.Measured(), length.Warnings
	}
	s := source.of(src, hint, input)
	s.track, s.found = source.over(info.Default()), found
	s.grid = r.gridOnce(ctx, s.src, hint)
	return s, nil
}

// packetCut is a packet-level cut that WaxFlow planned, for writeCut.
type packetCut struct {
	settledSource
	opts  waxflow.TranscodeOptions
	keeps []cutrange.Range
	spans []waxflow.Span
	plan  *waxflow.CutPlan
	toEnd bool // the last span runs to the end of the source
}

// planCut asks WaxFlow for the packet-level cut of in, narrowed to what the cut is
// made of, to keeps, into the container outExt names. A cut it declines comes back as
// why, for the caller to re-encode or refuse.
//
// The cheap answers come first: a codec no cut could ever serve declines ahead of
// the grid's read of every packet.
func (r *Runner) planCut(in settledSource, outExt string, keeps []cutrange.Range, total time.Duration, spliceTrims bool) (cut packetCut, why CopyDecline, err error) {
	track := in.track
	outFormat, ok := codecToFormat(track.Codec)
	if !ok || !waxflow.Cuttable(track) {
		return packetCut{}, DeclinedCodec, nil
	}
	spans := toSpans(keeps, total, track.Fmt.Rate)
	if p := in.part; p != nil {
		for i, sp := range spans {
			if sp.To > p.samples || sp.To == waxflow.ToEnd && p.samples < track.Samples {
				spans[i].To = p.samples
			}
		}
	}
	opts := waxflow.TranscodeOptions{Format: outFormat, Container: containerFor(outFormat, outExt), SpliceTrims: spliceTrims}
	plan, err := r.engine.PlanCut(track, opts, spans, in.grid)
	if err != nil {
		return packetCut{}, NotDeclined, err
	}
	if plan != nil {
		return packetCut{settledSource: in, opts: opts, keeps: keeps, spans: spans, plan: plan, toEnd: keeps[len(keeps)-1].End >= total}, NotDeclined, nil
	}
	// The reason classifies WaxFlow's answer rather than pre-empting it, so a
	// rule it later lifts costs a generation here for nothing: the plan it would
	// return is taken, and only a decline is explained.
	switch {
	// Declined into every container: the spans are not one stream's.
	case changesFormat(track):
		return packetCut{}, DeclinedFormats, nil
	case track.Chained > 0:
		return packetCut{}, DeclinedChained, nil
	case joinedMP3(track):
		return packetCut{}, DeclinedJoined, nil
	case track.Codec == codec.MP3 && len(spans) > 1:
		return packetCut{}, DeclinedSpans, nil
	case track.Codec == codec.HEAAC && spans[0].From > 0:
		// The one rule WaxFlow states in a Debug log and nowhere a caller can
		// read: an HE-AAC packet cut must keep the stream start. Ahead of the
		// container arm because it declines into every container, so a re-plan
		// would only confirm it.
		return packetCut{}, DeclinedStreamStart, nil
	case containerDropsTrims(opts.Container):
		// PlanCut is arithmetic and table lookups past the grid, which is read at
		// most once, so asking again for the flat MP4 muxer costs no more than the
		// re-encode this decline leads to already reads, and an answer there proves
		// it was the destination that declined: raw ADTS states no trims, and a cut
		// synthesizes them. The same container the copy's gapless trim is dropped
		// into, for the same reason.
		opts.Container = ContainerProgressive
		switch p, err := r.engine.PlanCut(track, opts, spans, in.grid); {
		case err != nil:
			return packetCut{}, NotDeclined, err
		case p != nil:
			return packetCut{}, DeclinedContainer, nil
		}
	}
	return packetCut{}, DeclinedCut, nil
}

// gridOnce is src's packet grid as PlanCut asks for it: a read of every packet,
// taken at the first asking and kept. PlanCut asks only once the track, options
// and spans allow a copy, so a cut it declines on those alone never pays it. It
// returns the grid's error unchanged, so one that stopped with ctx comes back as
// the cancellation, and any other as the file it could not read.
func (r *Runner) gridOnce(ctx context.Context, src container.Source, hint string) func() (int, error) {
	var (
		n   int
		err error
		ran bool
	)
	return func() (int, error) {
		if ran {
			return n, err
		}
		ran = true
		if err = r.acquire(ctx); err != nil {
			return 0, err
		}
		defer r.release()
		if n, err = r.engine.PacketGrid(ctx, src, hint); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			} else {
				err = fmt.Errorf("%w: %v", waxerr.ErrUnsupportedInput, err)
			}
		}
		return n, err
	}
}

// cutOutcome is what a packet cut delivered.
type cutOutcome struct {
	keeps   []cutrange.Range // landed, on the file's timeline
	snaps   int
	snapMax time.Duration
	found   []string // input damage the copy's read found
	loss    Loss     // what the copied spans lost (CutResult.Loss)
}

// writeCut moves the packets of a cut that planCut planned to dst, and tells what
// it did on the timeline and at the bytes of the file.
func (r *Runner) writeCut(ctx context.Context, c packetCut, dst *tempfile.File) (cutOutcome, error) {
	if err := r.acquire(ctx); err != nil {
		return cutOutcome{}, err
	}
	defer r.release()
	tres, err := r.engine.CutStream(ctx, c.src, c.hint, dst, c.opts, c.spans, c.plan.Grid, c.plan.Source)
	if err != nil {
		return cutOutcome{}, err
	}
	out := cutOutcome{found: sourceWarnings(tres.InputWarnings), loss: lossOf(tres)}
	out.keeps, out.snaps, out.snapMax = landedKeeps(c.keeps, c.spans, c.plan.Landed, c.track.Fmt.Rate)
	// The read may stop short of what the walk found the file to go on with.
	out.loss.UnplayedBytes = 0
	if c.toEnd {
		out.loss.UnplayedBytes = c.source.unplayed
	}
	if p := c.part; p != nil {
		out.found, out.loss.TruncatedSamples = p.damage(out.found), p.truncated(out.loss.TruncatedSamples)
		for i, k := range out.keeps {
			out.keeps[i] = cutrange.Range{Start: k.Start + p.start, End: k.End + p.start}
		}
	}
	return out, nil
}

// copyRemedy is what else than dropping the copy request gets the cut a caller
// asked to copy, as the start of the refusal's advice, or "" for nothing.
func copyRemedy(why CopyDecline) string {
	switch why {
	case DeclinedContainer:
		return "name a container that can, .m4a or .mka, or "
	case DeclinedChained, DeclinedFormats, DeclinedJoined:
		return "cut each of them out on its own, or "
	}
	return ""
}

// landedKeeps maps the spans a packet cut delivered back onto the time
// ranges the caller asked for: one for one, an open-ended tail keeping the
// request's end.
//
// It also counts the joins the cut moved and the largest single move. A join
// is a cut point, the boundary between one kept span and the next, which is
// what the caller removed a range at and what every report calls it. Its two
// edges are the tail of the span before and the head of the span after, and
// either or both may move; the join counts once. Counting edges instead would
// report two joins for the one range a caller asked to remove.
//
// Heads move in both copy modes (no container states a front trim); tails
// move only in the plain copy.
func landedKeeps(keeps []cutrange.Range, asked, landed []waxflow.Span, rate int) ([]cutrange.Range, int, time.Duration) {
	if len(keeps) == 0 {
		return nil, 0, 0 // no span, no join; Render refuses this before here
	}
	out := make([]cutrange.Range, len(keeps))
	moved := make([]bool, len(keeps)) // per join, indexed by the span after it
	maxSnap := time.Duration(0)
	for i, k := range keeps {
		out[i] = k
		if i >= len(landed) {
			continue
		}
		if landed[i].From != asked[i].From {
			out[i].Start = durationOf(landed[i].From, rate)
			moved[i] = true
			maxSnap = max(maxSnap, durationOf(absDiff(landed[i].From, asked[i].From), rate))
		}
		if asked[i].To != waxflow.ToEnd && landed[i].To != asked[i].To {
			out[i].End = durationOf(landed[i].To, rate)
			if i+1 < len(moved) {
				moved[i+1] = true // the same join as the next span's head
			}
			maxSnap = max(maxSnap, durationOf(absDiff(landed[i].To, asked[i].To), rate))
		}
	}
	// One count per interior join: moved[i] for i > 0 is the join before span
	// i, set by either of its two edges. moved[0] is the first span's head,
	// which is exact by construction and never a join.
	joins := 0
	for _, m := range moved[1:] {
		if m {
			joins++
		}
	}
	return out, joins, maxSnap
}

// durationOf converts a sample count at rate to a duration, the inverse of
// samplesOf.
func durationOf(n int64, rate int) time.Duration {
	if rate <= 0 {
		return 0
	}
	return time.Duration(math.Round(float64(n) / float64(rate) * float64(time.Second)))
}

// absDiff is |a-b| on sample counts.
func absDiff(a, b int64) int64 {
	if a < b {
		return b - a
	}
	return a - b
}

// cutReencode renders the cut by decoding: it slices keeps out of in, concatenates
// them (with an optional crossfade), and re-encodes with spec.Encode. It reports
// the encode's level measurement, the damage the read found, and its count of
// what the kept spans lost alongside; see Result.Levels, Result.InputWarnings
// and Result.Loss.
func (r *Runner) cutReencode(ctx context.Context, in settledSource, outExt string, keeps []cutrange.Range, total time.Duration, spec CutSpec, dst *tempfile.File) (Levels, []string, Loss, error) {
	if err := r.acquire(ctx); err != nil {
		return Levels{}, nil, Loss{}, err
	}
	defer r.release()
	med, err := in.compose(ctx, keeps, total, spec.Crossfade)
	if err != nil {
		return Levels{}, nil, Loss{}, err
	}
	defer med.Close()

	opts := encodeOptions(spec.Encode)
	name, _ := codecFormat(spec.Encode.Codec)
	opts.Container = containerFor(name, outExt)
	tres, err := r.engine.TranscodeMedia(ctx, med, dst, opts)
	if err != nil {
		return Levels{}, nil, Loss{}, err
	}
	return levelsOf(tres), sourceWarnings(tres.InputWarnings), lossOf(tres), nil
}

// compose builds the WaxFlow Media for the kept spans of s, which is total long: a
// single Slice for one span, or a Concat of per-span slices (with an optional
// crossfade) for several. The caller closes the returned Media.
//
// ctx outlives the call: each span seeks to its start on its first read, which
// can be a walk of the payload (an MP3's frame index, a WMA's frame counts),
// and a read carries no context of its own, so the span keeps this one to stop
// that walk with (waxflow.SliceMeasured).
func (s settledSource) compose(ctx context.Context, keeps []cutrange.Range, total, crossfade time.Duration) (format.Media, error) {
	// held is the measurement as every opened media is held to it, so the
	// span's own up-front check accepts every span the plan holds and an
	// overrun reports as the damaged file it is rather than as a span built
	// blind. Unmeasured, it leaves the source's declaration alone.
	//
	// A bounded span is clamped under the track's count, which is the
	// measurement's where there is one: MeasureLength returns the count the run
	// enforces, already settled against the declaration (container.SettleLength
	// clamps a capped track to what its packets hold and takes the raw run for
	// one that only claimed a length), so re-clamping here could only subtract
	// from an answer that is already the truth.
	held, track := s.source.track(), s.track
	if len(keeps) == 1 {
		from, to := s.bounds(keeps[0], total)
		med, err := s.open()
		if err != nil {
			return nil, fmt.Errorf("%w: %v", waxerr.ErrUnsupportedInput, err)
		}
		return waxflow.SliceMeasured(ctx, med, held, from, to) // closes med on error
	}

	members := make([]waxflow.ConcatSource, len(keeps))
	for i, k := range keeps {
		from, to := s.bounds(k, total)
		st, err := waxflow.SpanTrack(track, from, to)
		if err != nil {
			return nil, err
		}
		members[i] = waxflow.ConcatSource{Track: st, Open: func() (format.Media, error) {
			m, err := s.open()
			if err != nil {
				return nil, fmt.Errorf("%w: %v", waxerr.ErrUnsupportedInput, err)
			}
			return waxflow.SliceMeasured(ctx, m, held, from, to)
		}}
	}
	// The engine takes a crossfade per seam; a cut fades every one alike.
	var fades []int64
	if crossfade > 0 {
		fades = slices.Repeat([]int64{samplesOf(crossfade, track.Fmt.Rate)}, len(members)-1)
	}
	return waxflow.Concat(members, waxflow.ConcatOptions{Crossfades: fades})
}

// bounds is the sample span of k, a kept range of s, which is total long
// (sampleBounds).
//
// An open-ended final span inherits the track's own claim about its length, and
// a Concat refuses one that is advisory (a WMA nobody measured) or absent
// altogether (raw ADTS, MP3 in an AIFF-C, both SamplesAdvisory false with no
// claim at all), so the open form is used only where the count is trusted or
// measured. An open span is held to an exact length all the same: a source that
// ends short of it without reporting damage fails the read rather than
// delivering a short cut.
//
// Nor is it used for a part that is longer alone than the file plays of it.
func (s settledSource) bounds(k cutrange.Range, total time.Duration) (from, to int64) {
	bound, open := s.track.Samples, !s.track.SamplesAdvisory && s.track.Samples >= 0
	if s.part != nil {
		bound, open = s.part.samples, open && s.part.samples == bound
	}
	return sampleBounds(k, total, s.track.Fmt.Rate, bound, open)
}

// OpenComposed opens the cut-composed Media for measurement (loudness), without
// re-encoding. The caller closes it. source is the zero value or what a
// caller's Runner.MeasureLength delivered; see CutSpec.Source; a source whose
// headers only claim a length is measured here when it is zero. ctx bounds
// the reads the returned Media makes to reach each span, so it must outlive
// them.
func (r *Runner) OpenComposed(ctx context.Context, input string, keeps []cutrange.Range, total, crossfade time.Duration, source Measured) (format.Media, func() error, error) {
	src, closeSrc, err := openSource(input)
	if err != nil {
		return nil, nil, err
	}
	in, err := r.settled(ctx, src, hintFor(input), input, source)
	if err == nil {
		in, keeps, total, err = r.narrowed(ctx, in, keeps, total, joinSlack, false)
	}
	if err != nil {
		_ = closeSrc()
		return nil, nil, err
	}
	med, err := in.compose(ctx, keeps, total, crossfade)
	if err != nil {
		_ = closeSrc()
		return nil, nil, err
	}
	closer := func() error {
		cerr := med.Close()
		if serr := closeSrc(); cerr == nil {
			cerr = serr
		}
		return cerr
	}
	return med, closer, nil
}

// toSpans converts kept time ranges to WaxFlow sample spans. The final span uses
// ToEnd when it reaches the source end so the trailer resolves the exact length.
func toSpans(keeps []cutrange.Range, total time.Duration, rate int) []waxflow.Span {
	spans := make([]waxflow.Span, len(keeps))
	for i, k := range keeps {
		from := samplesOf(k.Start, rate)
		to := samplesOf(k.End, rate)
		if k.End >= total {
			to = waxflow.ToEnd
		}
		spans[i] = waxflow.Span{From: from, To: to}
	}
	return spans
}

// sampleBounds returns the [from, to) sample bounds of a kept range. A range
// reaching total takes ToEnd when openEnded, as toSpans does: an open-ended
// slice runs to whatever the source holds and declares no limit a short
// source can fall foul of, where a bounded one is held to its declaration
// (Slice refuses a source that ends inside a declared span). An interior
// bound, and a final one on a track whose claim cannot be trusted open, is
// clamped to bound, the count the opened media and the timeline both
// refuse to be asked past.
func sampleBounds(k cutrange.Range, total time.Duration, rate int, bound int64, openEnded bool) (from, to int64) {
	from = samplesOf(k.Start, rate)
	if k.End >= total && openEnded {
		to = waxflow.ToEnd
	} else {
		to = samplesOf(min(k.End, total), rate)
		if bound > 0 && to > bound {
			to = bound
		}
	}
	if bound > 0 && from > bound {
		from = bound
	}
	return from, to
}

// samplesOf converts a duration to a sample count at rate.
func samplesOf(d time.Duration, rate int) int64 {
	return int64(math.Round(d.Seconds() * float64(rate)))
}

// ValidateCrossfade checks whether the retained spans can supply the requested
// overlap. A crossfade consumes d from both sides of each join, so an interior
// span must be at least 2*d. Rejecting short spans up front avoids an encode that
// emits no audio.
func ValidateCrossfade(keeps []cutrange.Range, d time.Duration) error {
	if d <= 0 || len(keeps) < 2 {
		return nil
	}
	for i, k := range keeps {
		required := d
		if i != 0 && i != len(keeps)-1 {
			required = 2 * d
		}
		if k.Duration() < required {
			return fmt.Errorf("%w: crossfade %v is too long for the %v span kept at %v (needs %v)",
				waxerr.ErrIncompatibleSpec, d, k.Duration(), k.Start, required)
		}
	}
	return nil
}
