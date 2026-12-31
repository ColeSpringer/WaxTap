package media

import (
	"context"
	"fmt"
	"os"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"

	"github.com/colespringer/waxtap/v3/internal/tempfile"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// Spec describes a transcode. Codec selects the output codec; Bitrate overrides
// lossy preset defaults in bits per second; BitDepth forces integer output for
// the codecs that hold integer PCM; Channels downmixes (1 or 2) when positive;
// GainDB applies a normalization gain (0 is a no-op). The zero value is a
// container remux (CodecCopy) with no processing.
type Spec struct {
	Codec    Codec
	Bitrate  int
	BitDepth int     // forced output depth (16 or 24); 0 follows the decoded stream
	Channels int     // output channel count (downmix); 0 keeps the source layout
	GainDB   float64 // scalar normalization gain in dB; 0 is a no-op
}

// Trim is a gapless trim in samples: the encoder delay at the head and the
// padding at the tail, as the source's container states them when it is
// opened.
//
// A container that carries its end trim on the last packet rather than in
// its headers (Matroska, waxflow.StatesTrimsPerPacket) states no Padding
// until a walk has reached that packet. A copy out of one into any other
// container is walked before it is planned (settleForCopy), so the trim
// reported there is the whole of it; where that walk fails the copy reports
// the delay alone, what the source states opened.
type Trim struct{ Delay, Padding int64 }

// Result reports a completed transcode.
type Result struct {
	Output string // final output path
	Size   int64  // output size in bytes (0 if it could not be stat'd)
	Codec  Codec  // codec the output was encoded with
	// Levels is WaxFlow's level measurement of the encode. It is zero for a
	// container copy, which never re-derives samples.
	Levels Levels
	// InputWarnings is the input damage the read worked around, complete as of
	// the end of the write: a demuxer that walks its payload lazily (MP3, bare
	// or inside a WAV or AIFF-C; ADTS; a Matroska with only an advisory
	// length; a fragmented MP4) finds damage where the read reaches it, so a
	// probe of the headers sees the head's share and this list the whole. It is the same
	// list ProbeResult.Warnings carries, the probe's entries included, each
	// once; nil for a clean source.
	InputWarnings []string
	// Loss is the engine's own count of what the source lost that the
	// output's length does not show: silence written where damage took the
	// audio, and what the source declared past its end; and, of a source that
	// is whole, the stream behind its track that did not play and the streams
	// joined into it. Zero for a source of one stream that the output holds
	// all of; see Loss.
	Loss Loss
	// TrimDropped is the source's gapless trim a copy could not carry: the
	// output container states none, so those samples play as audio. Zero
	// for an encode, which applies the trim while decoding, and for a copy
	// into a container that states it.
	TrimDropped Trim
	// Converted is the engine's remarks on the streams joined into the source that
	// a span holds audio of and that play converted to the format of the first
	// (Length.Converted). Only RenderSpan sets it.
	Converted []string
}

// Levels carries WaxFlow's level measurement of one encode as numbers, so the
// caller sets the warning policy (thresholds, per-cause remedies, aggregation)
// instead of receiving a pre-rendered sentence. See waxflow.TranscodeResult for
// the field semantics. The zero value reports nothing.
type Levels struct {
	ClippedSamples int64   // channel samples the integer output clamped
	Samples        int64   // output frames (per channel)
	Channels       int     // output channel count
	TruePeak       float64 // output true peak, linear, 1.0 = full scale
	Quantized      bool    // a quantizer ran (float cut to integer)
}

// Note renders WaxFlow's one-line level warning for these levels, or "" when
// they warrant none: the clipped-sample count, else a true peak past full
// scale on a quantized output. The wording is WaxFlow's own, reconstructed
// through its LevelNote so the two never drift; callers may append remedies.
func (l Levels) Note() string {
	r := waxflow.TranscodeResult{
		Samples:        l.Samples,
		Format:         audio.Format{Channels: l.Channels},
		ClippedSamples: l.ClippedSamples,
		TruePeak:       l.TruePeak,
		Quantized:      l.Quantized,
	}
	return r.LevelNote()
}

// levelsOf extracts the level fields from an engine transcode result.
func levelsOf(r *waxflow.TranscodeResult) Levels {
	return Levels{
		ClippedSamples: r.ClippedSamples,
		Samples:        r.Samples,
		Channels:       r.Format.Channels,
		TruePeak:       r.TruePeak,
		Quantized:      r.Quantized,
	}
}

// Transcode reads input, applies spec, and writes the result to output. The
// output is staged in a temp file in output's directory and atomically renamed
// into place on success; on failure or cancellation the temp is removed and any
// existing file at output is left untouched.
//
// CodecCopy is a whole-file container remux (no re-encode); it rejects a channel
// or gain change, which require decoding.
//
// input and output must name different files. The source stays open across the
// commit, and Windows refuses a rename onto a file something still holds open;
// Process rejects a same-path request before it reaches here. RemuxContainer is
// the exception: it closes the source first, so it can write in place.
func (r *Runner) Transcode(ctx context.Context, input, output string, spec Spec) (Result, error) {
	if spec.Codec == CodecCopy && (spec.Channels > 0 || spec.GainDB != 0) {
		return Result{}, fmt.Errorf("%w: a container copy cannot change channels or loudness", waxerr.ErrIncompatibleSpec)
	}

	src, closeSrc, err := openSource(input)
	if err != nil {
		return Result{}, err
	}
	defer closeSrc()

	staged, err := tempfile.New(output)
	if err != nil {
		return Result{}, err
	}
	defer staged.Discard() // no-op after Commit; cleans up on every error path

	if err := r.acquire(ctx); err != nil {
		return Result{}, err
	}
	defer r.release()

	var levels Levels
	var found []string
	var loss Loss
	var dropped Trim
	if spec.Codec == CodecCopy {
		// remux classifies its own failures; classifying again here would wrap an
		// already-mapped error a second time.
		found, loss, dropped, err = r.remux(ctx, src, input, output, staged)
		if err != nil {
			return Result{}, err
		}
	} else {
		opts := encodeOptions(spec)
		name, _ := codecFormat(spec.Codec)
		opts.Container = containerFor(name, hintFor(output))
		tres, err := r.engine.Transcode(ctx, src, hintFor(input), staged, opts)
		if err != nil {
			return Result{}, classifyEngineError(err, input, output)
		}
		levels, found, loss = levelsOf(tres), sourceWarnings(tres.InputWarnings), lossOf(tres)
	}

	if err := staged.Commit(); err != nil {
		return Result{}, err
	}
	res := Result{Output: output, Codec: spec.Codec, Levels: levels, InputWarnings: found, Loss: loss, TrimDropped: dropped}
	if fi, serr := os.Stat(output); serr == nil {
		res.Size = fi.Size()
	}
	return res, nil
}

// RemuxContainer remuxes input to output using an explicit WaxFlow container
// override, e.g. "progressive" to flatten a fragmented MP4 into a tag-writable
// progressive one. It is a packet copy (no re-encode). input and output may be
// the same path; the source is closed before the atomic rename.
func (r *Runner) RemuxContainer(ctx context.Context, input, output, container string) error {
	src, closeSrc, err := openSource(input)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = closeSrc()
		}
	}()

	if err := r.acquire(ctx); err != nil {
		return err
	}
	defer r.release()

	staged, err := tempfile.New(output)
	if err != nil {
		return err
	}
	defer staged.Discard()

	demux, info, err := format.OpenDemuxer(src, hintFor(input), nil)
	if err != nil {
		return classifyInputError(err, input)
	}
	track := info.Default()
	outFormat, ok := codecToFormat(track.Codec)
	if !ok {
		return remuxDeclined(track.Codec)
	}
	opts := waxflow.TranscodeOptions{Format: outFormat, Container: container}
	if _, err := r.engine.RemuxDemuxer(ctx, demux, track, staged, opts); err != nil {
		return classifyEngineError(err, input, output)
	}
	// Close the source before the rename: on Windows a rename over an open file
	// fails, and input may equal output.
	closed = true
	if err := closeSrc(); err != nil {
		return err
	}
	return staged.Commit()
}

// remux rewrites the source packets into the container the output extension
// names, choosing WaxFlow's output format from the source codec (the codec must
// survive the trip) so no re-encode happens. It takes the paths rather than their
// container hints so its failures can name the file they are about. It
// returns the damage the packet walk found (see Result.InputWarnings), the
// copy's count of what the source lost (see Result.Loss: the silent frames it
// wrote for a hole, and what the source declared past its end), and the
// gapless trim the destination container could not state (see
// Result.TrimDropped).
func (r *Runner) remux(ctx context.Context, src container.Source, input, output string, dst *tempfile.File) ([]string, Loss, Trim, error) {
	demux, info, err := format.OpenDemuxer(src, hintFor(input), nil)
	if err != nil {
		return nil, Loss{}, Trim{}, classifyInputError(err, input)
	}
	track := info.Default()
	opts, ok := copyOptions(track, output)
	if !ok {
		return nil, Loss{}, Trim{}, remuxDeclined(track.Codec)
	}
	if track, err = r.settleForCopy(ctx, demux, info, track, opts.Container); err != nil {
		return nil, Loss{}, Trim{}, err
	}
	// Ask before running: the engine declines a copy the stream's own shape
	// rules out, and its run says only that the source "cannot be remuxed".
	// The plan is headers and table lookups, and a decline here is explained.
	plan, err := r.engine.PlanRemux(track, opts)
	if err != nil {
		return nil, Loss{}, Trim{}, classifyEngineError(err, input, output)
	}
	if plan == nil {
		return nil, Loss{}, Trim{}, copyDeclined(track, opts.Container)
	}
	// The packets move unchanged, so a container with nowhere to state the
	// source's trim delivers those samples as audio. WaxFlow's ADTS muxer
	// takes the trailer and discards it rather than refusing it, which is
	// right for a fresh encode's own priming and silent about this.
	var dropped Trim
	if containerDropsTrims(opts.Container) {
		dropped = Trim{Delay: track.Delay, Padding: track.Padding}
	}
	tres, err := r.engine.RemuxDemuxer(ctx, demux, track, dst, opts)
	if err != nil {
		return nil, Loss{}, Trim{}, classifyEngineError(err, input, output)
	}
	return sourceWarnings(tres.InputWarnings), lossOf(tres), dropped, nil
}

// copyOptions is the remux a packet copy of track into output's container runs
// as: WaxFlow's output format for the source codec and the container override
// the extension asks for. ok is false for a codec no container carries
// unchanged (remuxDeclined says why).
func copyOptions(track container.Track, output string) (opts waxflow.TranscodeOptions, ok bool) {
	outFormat, ok := codecToFormat(track.Codec)
	if !ok {
		return waxflow.TranscodeOptions{}, false
	}
	return waxflow.TranscodeOptions{Format: outFormat, Container: containerFor(outFormat, hintFor(output))}, true
}

// CopyPlan is the engine's answer to a packet copy (Runner.CopyPlans).
type CopyPlan struct {
	OK bool
	// Declined names what in the stream's shape declined the copy, as a clause,
	// when WaxTap can name it.
	Declined string
	// Unplayed is how many bytes the input goes on for in a stream the copy
	// leaves out (Loss.UnplayedBytes).
	Unplayed int64
}

// CopyPlans asks whether the engine would write input's audio into the
// container output names as a packet copy: the codec has to be one a
// container carries unchanged, and the stream's own shape has to survive the
// trip (Engine.PlanRemux). It reads headers, and the payload's own where only
// those can say (settleForCopy).
//
// It is the question a caller asks before choosing a copy nobody named. A
// request for a codec the source is already in is delivered as a copy, and
// when the engine would decline that copy the encoder the request named is
// what delivers it; an explicit copy is not asked here, since its refusal is
// the answer the caller wants (Transcode).
func (r *Runner) CopyPlans(ctx context.Context, input, output string) (CopyPlan, error) {
	src, closeSrc, err := openSource(input)
	if err != nil {
		return CopyPlan{}, err
	}
	defer closeSrc()
	if err := r.acquire(ctx); err != nil {
		return CopyPlan{}, err
	}
	defer r.release()
	demux, info, err := format.OpenDemuxer(src, hintFor(input), nil)
	if err != nil {
		return CopyPlan{}, classifyInputError(err, input)
	}
	track := info.Default()
	opts, ok := copyOptions(track, output)
	if !ok {
		return CopyPlan{}, nil
	}
	if track, err = r.settleForCopy(ctx, demux, info, track, opts.Container); err != nil {
		return CopyPlan{}, err
	}
	plan, err := r.engine.PlanRemux(track, opts)
	if err != nil {
		return CopyPlan{}, classifyEngineError(err, input, output)
	}
	if plan == nil {
		r.log.DebugContext(ctx, "the engine declines a packet copy of this stream into this container",
			"codec", codecName(track.Codec), "container", opts.Container)
		return CopyPlan{Declined: copyDeclineCause(track, opts.Container)}, nil
	}
	return CopyPlan{OK: true, Unplayed: container.UnplayedOf(demux)}, nil
}

// copyDeclined explains a packet copy the engine's plan declined, for a caller
// who asked for the copy by name. The reason classifies the engine's answer
// rather than pre-empting it: the plan was asked first, and only a decline is
// explained, in the terms of the one shape WaxTap can name.
func copyDeclined(track container.Track, containerName string) error {
	name := codecName(track.Codec)
	if vorbisTrimIntoOgg(track, containerName) {
		// Vorbis I A.2: the stream starts before time zero, and a decoder
		// drops that much from the front. Ogg states it only as the granule
		// its first page starts at, which WaxFlow's Ogg writer does not write,
		// so a copy would play the samples the stream says to drop. Matroska
		// states the trim, and takes the copy.
		return fmt.Errorf("%w: cannot copy this vorbis stream into Ogg: it starts before time zero (a %d-sample front trim), which a copy into Ogg cannot state; name a .mka output to keep the packets, or pass --format vorbis to re-encode",
			waxerr.ErrIncompatibleSpec, track.Delay)
	}
	into := "this container"
	if containerName != "" {
		into = containerName
	}
	if track.Chained > 0 {
		return fmt.Errorf("%w: cannot copy this %s stream unchanged: %s; pass --format to re-encode", waxerr.ErrIncompatibleSpec, name, chainedCause(track))
	}
	if joinedMP3(track) {
		return fmt.Errorf("%w: cannot copy this %s stream unchanged: %s; pass --format to re-encode", waxerr.ErrIncompatibleSpec, name, joinedCause)
	}
	if track.MidPadding > 0 {
		return fmt.Errorf("%w: cannot copy this %s stream into %s: %s; name a .mka output to keep the packets, or pass --format to re-encode",
			waxerr.ErrIncompatibleSpec, name, into, innerTrimCause)
	}
	return fmt.Errorf("%w: cannot copy this %s stream into %s unchanged; pass --format to re-encode", waxerr.ErrIncompatibleSpec, name, into)
}

// chainedCause is why no copy takes a track with streams chained on behind its
// first (container.Track.Chained), as a clause.
func chainedCause(track container.Track) string {
	if changesFormat(track) {
		return "it goes on in another format (sample rate or channel count) part way, which no copy carries"
	}
	return "it is a chained stream (a radio recording's links, each with its own headers), which no copy carries"
}

// changesFormat reports a bare MP3 or ADTS stream that goes on in another format
// than it opens in: files of several joined end to end, or a rip of a station
// that changed what it sends. Any other chained track is an Ogg file's.
func changesFormat(track container.Track) bool {
	switch track.Codec {
	case codec.MP3, codec.AACLC, codec.HEAAC:
		return track.Chained > 0
	}
	return false
}

// joinedCause is why no copy takes MP3 files joined end to end, as a clause.
// Each file's encoder delay and padding sit at its join, where a decoder
// drops them, and an MP3's one header states a trim at the two ends alone, so
// a copy would play each join's as audio.
const joinedCause = "it is MP3 files joined end to end, and a copy cannot state the encoder's trim at each join"

// joinedMP3 reports a bare MP3 of files joined end to end, whose joins hold
// trims (container.Track.MidPadding).
func joinedMP3(track container.Track) bool {
	return track.Codec == codec.MP3 && track.MidPadding > 0
}

// innerTrimCause is why a stream that trims samples between its packets
// copies into Matroska alone, as a clause: mkvmerge's append and ffmpeg's
// concat leave the end trim of each file they join inside the track, and an
// exact packet cut (ModeCopyExact) writes one at each join.
const innerTrimCause = "it trims samples in the middle of the stream, as a Matroska file joined from others or cut exactly does, which only a copy into Matroska can state"

// settleForCopy finishes the walk a source defers before a copy of it is
// planned, where only the walk can say whether a copy carries the stream. The
// plan has to know to decline; planned on the headers alone, a copy starts and
// the engine refuses it part way, or one it could make is declined.
//
// A trim in the middle of the stream (container.Track.MidPadding) is one: a
// Matroska source states its trims on its packets, and a bare MP3 whose first
// file carries no Xing or Info frame states none of its joins when it is
// opened. A copy into Matroska carries such a trim, so it is not asked. The
// streams chained on behind a first Ogg link (container.Track.Chained) are
// another: an open sees that the file goes on and not whether what follows
// plays, so it calls a rip of a station that changed codec chained, and a walk
// finds one song and nothing behind it, which copies. A change of format in a
// bare MP3 or ADTS stream is the last (container.Track.ChainUnread): no head
// tells of it, and a copy that met one has written all in front of it.
//
// A walk reads frame headers, about 10 ms a 10-minute file, or an Ogg file's
// pages. One that fails leaves the track as opened: the copy reads the file
// itself and reports what it finds.
func (r *Runner) settleForCopy(ctx context.Context, demux container.Demuxer, info *format.Info, track container.Track, into string) (container.Track, error) {
	innerTrims := !waxflow.StatesTrimsPerPacket(into) && (waxflow.StatesTrimsPerPacket(info.Container) || track.Codec == codec.MP3)
	if track.Chained == 0 && !track.ChainUnread && !innerTrims {
		return track, nil
	}
	walked, walkErr, ctxErr := walkDefault(ctx, demux, info, track)
	if ctxErr != nil {
		return track, ctxErr
	}
	if walkErr != nil {
		r.log.DebugContext(ctx, "the walk ahead of a copy failed; planning on the headers", "err", walkErr)
		return track, nil
	}
	return walked, nil
}

// vorbisTrimIntoOgg reports a Vorbis stream that starts before time zero
// bound for a container other than Matroska, which cannot state that trim.
func vorbisTrimIntoOgg(track container.Track, containerName string) bool {
	return track.Codec == codec.Vorbis && track.Delay > 0 && containerName != "mka" && containerName != "webm"
}

// copyDeclineCause names, as a clause, what in track's own shape keeps a
// packet copy of it out of containerName, or "" when it is nothing WaxTap can
// name (the engine's decline carries no reason).
func copyDeclineCause(track container.Track, containerName string) string {
	switch {
	case track.Chained > 0:
		return chainedCause(track)
	case joinedMP3(track):
		return joinedCause
	case track.MidPadding > 0:
		return innerTrimCause
	case vorbisTrimIntoOgg(track, containerName):
		return fmt.Sprintf("it starts before time zero (a %d-sample front trim), which a copy into Ogg cannot state", track.Delay)
	}
	return ""
}

// remuxDeclined reports that a codec cannot be packet-copied. PCM gets its own
// wording because the obvious advice, re-encode instead, sounds lossy and is not.
func remuxDeclined(id codec.ID) error {
	if id == codec.PCM {
		return fmt.Errorf("%w: cannot container-copy PCM audio: its sample layout belongs to the container (RIFF is little-endian, AIFF big-endian), so the packets cannot move unchanged; drop --format copy to re-encode, which is bit-exact for PCM",
			waxerr.ErrIncompatibleSpec)
	}
	name := codecName(id)
	if display, decodeOnly := DecodeOnlyCodec(name); decodeOnly {
		return fmt.Errorf("%w: cannot remux %s audio: WaxFlow decodes %s but does not write it, so no container can carry the packets unchanged; pass --format to re-encode",
			waxerr.ErrIncompatibleSpec, name, display)
	}
	return fmt.Errorf("%w: cannot remux %s audio", waxerr.ErrIncompatibleSpec, name)
}

// containerFor returns the WaxFlow Container override for delivering format into
// the container named by ext, or "" for the format's own default container.
//
// It is format-aware because the right override depends on both: AAC/ALAC need
// "progressive" (else WaxFlow ships fragmented CMAF, which Apple players and tag
// editors reject), and FLAC into .ogg needs "ogg" (else WaxFlow writes a bare
// FLAC stream in a .ogg file). Opus/Vorbis are Ogg natively, so "" suffices.
//
// Callers must pair format with an ext that can hold it; this does not
// re-validate, and WaxFlow errors on an override its row rejects rather than
// falling back. The facade validates through CheckOutputContainer, the pipeline
// through containerAccepts and containerCodec. AIFF accepts no override and falls
// through to "".
func containerFor(format, ext string) string {
	switch ext {
	case "mka", "mkv":
		return "mka"
	case "webm":
		return "webm"
	case "aac":
		return "adts"
	case "ogg", "oga":
		if format == "flac" {
			return "ogg"
		}
	}
	// The AAC family and ALAC mux into MP4 whatever the path is named, so the
	// override is keyed on the format rather than an .m4a extension: -o out.alac
	// and an extensionless -o out need it as much as -o out.m4a does.
	if format == "aac" || format == "he-aac" || format == "alac" {
		return ContainerProgressive
	}
	return ""
}

// ContainerProgressive is WaxFlow's flat (moov+mdat) MP4 container override,
// re-exported for callers that remux through RemuxContainer.
const ContainerProgressive = waxflow.ContainerProgressive

// codecToFormat maps a source codec ID to the WaxFlow output format that carries
// it unchanged, for a remux. It reports false for a codec WaxTap cannot remux.
//
// PCM is absent on purpose. Its packets are raw samples whose layout belongs to
// the container (RIFF little-endian, AIFF big-endian, Matroska signed 8-bit), so
// WaxFlow's codecSurvives declines every PCM remux. Listing it here would only
// defer that failure to the engine. classifyEngineError now gives an engine-side
// refusal the same exit code this table's does, so the reason to keep PCM out is
// no longer the exit code but the message: remuxDeclined can say that a PCM
// re-encode is bit-exact, which the engine's own wording cannot.
func codecToFormat(id codec.ID) (string, bool) {
	switch id {
	case codec.Opus:
		return "opus", true
	case codec.AACLC:
		return "aac", true
	case codec.HEAAC:
		// The he-aac row exists so a copy keeps an HE source its identity
		// (WaxFlow's own format=aac requests redirect there too) instead of
		// declining into a lossy LC re-encode.
		return "he-aac", true
	case codec.FLAC:
		return "flac", true
	case codec.ALAC:
		return "alac", true
	case codec.MP3:
		return "mp3", true
	case codec.Vorbis:
		return "vorbis", true
	case codec.WavPack:
		return "wavpack", true
	case codec.APE:
		return "ape", true
	}
	// The decode-only codecs (decodeOnlyCodecs: WMA, Musepack) stay out: WaxFlow
	// registers no output row for them, so there is no format name a remux
	// could run as; remuxDeclined names the escape. TestDecoderRegistryParity
	// keeps both tables in step with the engine's decoder list.
	return "", false
}
