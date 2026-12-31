package waxtap

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/internal/media/loudness"
	"github.com/colespringer/waxtap/v3/internal/pipeline"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// Process runs the transcode/cut/normalize pipeline on a local file, with no
// YouTube access, through the same source-agnostic pipeline as Download.
// SponsorBlock is not used here: it is keyed by video ID, which a local file does
// not have, so only explicit Cut.Ranges apply.
//
// The input is validated up front (probed); a corrupt or non-audio file fails
// with ErrUnsupportedInput. Writing the output over the input is rejected unless
// the caller targets a different path.
//
// Callers may omit Output only for pure loudness measurement: LoudnessMeasureOnly
// with no transcode, downmix, or cut. Client.Measure wraps that case.
func (c *Client) Process(ctx context.Context, req ProcessRequest) (res *Result, err error) {
	em := newEmitter(req.Events, "")
	defer func() { em.finish(res, err) }()

	if req.Input == "" {
		return nil, fmt.Errorf("waxtap.Process: Input is required")
	}
	if req.Output.kind == outputNone && !isMeasureOnlySpec(req.ProcessSpec) {
		return nil, fmt.Errorf("waxtap.Process: an Output is required")
	}
	if err := validateProcessSpec(req.ProcessSpec); err != nil {
		return nil, err
	}
	if req.Cut != nil && req.Cut.SponsorBlock != nil {
		return nil, fmt.Errorf("%w: SponsorBlock needs a video ID, which a local file has none of; leave CutSpec.SponsorBlock nil on Process", waxerr.ErrIncompatibleSpec)
	}
	if req.Output.kind == outputFile {
		// Ahead of the skip check: a directory at "d/a.wav/" stats as existing,
		// and skip would answer "already done" to a path that never named a file.
		if err := rejectSeparatorPath(req.Output.path); err != nil {
			return nil, err
		}
		if sameFile(req.Output.path, req.Input) {
			return nil, fmt.Errorf("%w: output path equals input path", waxerr.ErrIncompatibleSpec)
		}
		if req.SkipIfExists && fileExists(req.Output.path) {
			em.stage(StageSkipped)
			return &Result{SourceKind: SourceLocalFile, InputPath: req.Input, OutputPath: req.Output.path, Skipped: true}, nil
		}
		if err := ensureParentDir(req.Output.path); err != nil {
			return nil, err
		}
	}

	runner := c.engine()

	srcExt := filepath.Ext(req.Input)
	pipeOut := req.Output.path
	if req.Output.kind == outputWriter {
		// Writer output needs a staging file; direct file output and pure measurement
		// do not.
		jobDir, err := c.makeJobDir()
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(jobDir)
		pipeOut = filepath.Join(jobDir, "output"+outputExt(req.Transcode, srcExt))
	}
	// An exclusive file output stages beside the destination instead: the publish
	// below, not the pipeline's own write, is what claims the path.
	staging, err := stageExclusive(req.Output)
	if err != nil {
		return nil, err
	}
	if staging != nil {
		defer staging.Discard() // no-op after a successful publish
		pipeOut = staging.Path()
	}

	em.stage(StageStaging)
	ranges := cutRanges(processRanges(req.Cut))

	pspec := pipelineSpec(req.ProcessSpec, ranges)
	pres, err := pipeline.Run(ctx, runner, req.Input, pipeOut, pspec, em.pipelineStage)
	if err != nil {
		return nil, err
	}
	// Local inputs have no SponsorBlock source, so no SponsorBlock segments were
	// returned.
	warnEmptyCut(em, req.Cut, pres, false)
	warnRendered(em, req.ProcessSpec, pres)
	warnInputDamage(em, pres)
	warnEmptyInput(em, pres)
	warnLoudnessUnmeasurable(em, pres)

	srcFmt := Format{
		Codec:     pres.SourceCodec,
		Extension: strings.TrimPrefix(srcExt, "."),
	}
	res = newProcessResult(SourceLocalFile, pres, srcFmt, loudnessTarget(req.Loudness))
	res.InputPath = req.Input
	// Beside the warning that words it, and local-only for its reason.
	res.InputLoss = inputLossOf(pres.SourceLoss)
	res.UnplayedBytes = pres.SourceLoss.UnplayedBytes

	deliver := pres.OutputPath
	// The pipeline wrote nothing for a measure-only run, or for an input
	// already in the container and codec the output asks for: either way the
	// output is the input itself.
	asIs := deliver == ""
	res.Unchanged = asIs
	if asIs {
		deliver = req.Input
	} else {
		// A WaxFlow rewrite carries no tags, so restore the input's own embedded
		// metadata onto the output before delivery (both sinks read deliver).
		// An input delivered as it is carries its own and must not be edited. No
		// re-encode and no cut means the output is a whole-file packet copy, the
		// one case where own-audio tags still hold; under the Opus header gain
		// the packets are a copy too, but the loudness the gain tags describe
		// moved, so that family goes and the rest stays.
		own := ownAudioDrop
		switch {
		case pres.GainInHeader:
			own = ownAudioRestoreButGain
		case !pres.Transcoded && !pres.Cut:
			own = ownAudioRestore
		}
		from := c.readTagSource(ctx, req.Input, pres.SourceJoined, appliedCutFrom(pres))
		res.TagCarry = c.carryTags(ctx, from, deliver, req.Output.path, own, em)
		res.JoinedStreams = from.joinedStreams(pres.SourceLoss.Joined)
	}

	em.stage(StageFinalizing)
	switch req.Output.kind {
	case outputFile:
		// An input delivered as it is is the caller's own file, which must be
		// copied and never moved, so it is settled before the shared publish.
		var published string
		var perr error
		if asIs {
			published, perr = copyFile(req.Input, req.Output.path, req.Output)
		} else {
			published, perr = publishProduced(deliver, staging, req.Output)
		}
		if perr != nil {
			return nil, perr
		}
		// A renumbering output lands beside the requested path, so the truthful
		// path is the publish's, not the request's.
		res.OutputPath = published
		res.OutputBytes = fileSize(published)
		// A copy of the input is named as the caller asked: an .ogg delivered
		// under .opus is an .opus file.
		if asIs {
			if ext := strings.TrimPrefix(filepath.Ext(published), "."); ext != "" {
				res.OutputFormat.Extension = strings.ToLower(ext)
			}
		}
	case outputWriter:
		n, err := streamFileTo(req.Output.writer, deliver)
		if err != nil {
			return nil, err
		}
		res.OutputBytes = n
	}
	// contentLength describes the delivered file. The pipeline's output probe
	// runs before carryTags rewrites the file, so the probe size can undercount
	// carried metadata. OutputBytes is stat'd after every write, so it is the
	// authority, same as the download path after its embed pass.
	if res.OutputBytes > 0 {
		res.OutputFormat.ContentLength = res.OutputBytes
	}
	res.SourceBytes = fileSize(req.Input)
	return res, nil
}

// processRanges returns the explicit removal ranges for a local-file process.
// SponsorBlock is ignored because there is no video ID.
func processRanges(cs *CutSpec) []TimeRange {
	if cs == nil {
		return nil
	}
	return cs.Ranges
}

// isMeasureOnlySpec reports whether Process can run without an Output. Any
// transcode, downmix, or cut writes audio, including FormatCopy remuxes.
func isMeasureOnlySpec(s ProcessSpec) bool {
	return s.Loudness != nil && s.Loudness.Mode == LoudnessMeasureOnly &&
		s.Transcode == nil && !s.Downmix && !cutRequested(s.Cut)
}

// AudioProbe describes the first audio stream in a local file. It carries what a
// caller needs in order to tell whether processing would change the audio at all,
// rather than the whole probe: the codec the file is already in, and the layout
// it already has.
type AudioProbe struct {
	// Codec is the codec name, such as "opus" or "aac".
	Codec string
	// Channels is the channel count, or 0 when the probe did not report one.
	Channels int
	// Container is the container the audio was found in, as the engine names
	// it ("wav", "ogg", "mka", ...), or "" when it could not be identified.
	// A codec alone does not say which file the caller is looking at: PCM
	// lives in WAV, AIFF, and MP4 alike.
	Container string
}

// ProbeAudio reports the first audio stream in a local file. It returns
// ErrUnsupportedInput when the file has no audio stream.
func (c *Client) ProbeAudio(ctx context.Context, path string) (AudioProbe, error) {
	runner := c.engine()
	probe, err := runner.Probe(ctx, path)
	if err != nil {
		return AudioProbe{}, err
	}
	audio, ok := probe.AudioStream()
	if !ok {
		return AudioProbe{}, fmt.Errorf("%w: no audio stream in %s", ErrUnsupportedInput, path)
	}
	return AudioProbe{Codec: audio.CodecName, Channels: audio.Channels, Container: probe.Format.Container}, nil
}

// CanCopy reports whether the audio in a local file can be written to output
// as a packet copy, the way FormatCopy delivers it. The codec has to be one a
// container carries unchanged, and the stream's own shape has to survive the
// trip: a Vorbis stream that starts before time zero copies into Matroska and
// not into Ogg, which cannot state the trim. And the copy has to hold all the
// file does, which one of a rip that goes on in a stream of another codec does
// not (Result.UnplayedBytes). It reads headers, and walks the file where they
// cannot say: an MP3, an ADTS or Matroska file, a chained Ogg one.
//
// A caller about to ask for a copy the user did not name, because the file is
// already in the format they did name, asks this first and leaves the request
// as named when the answer is no; Process then hands the file over whole where
// it already is the output, copies what plays, or encodes it.
func (c *Client) CanCopy(ctx context.Context, input, output string) (bool, error) {
	plan, err := c.engine().CopyPlans(ctx, input, output)
	return plan.OK && plan.Unplayed == 0, err
}

// AlbumLoudnessResult reports a group loudness measurement plus per-track
// measurements, in input order. The album value is a true group EBU R128
// measurement, not a mean of the per-track LUFS.
type AlbumLoudnessResult struct {
	Album    LoudnessInfo   // loudness measured across the complete album
	PerTrack []LoudnessInfo // measurements in input order
	// Warnings are what the measurement found in the inputs: damage, the
	// engine's remarks, an empty track, and a figure no gain could be derived
	// from. The same set a processing run reports, since the reading is the
	// same reading.
	Warnings []Warning
	// InputLoss counts what each track lost that its measured length does not
	// show, in input order, each at its own track's rate; a nil entry is a
	// track that lost nothing by either count. Only a loss under the half
	// second an album refuses a track over is ever here. See InputLoss.
	InputLoss []*InputLoss
	// UnplayedBytes counts, in input order, how far each track's file goes on
	// in a stream that does not play; see Result.UnplayedBytes.
	UnplayedBytes []int64
}

// MeasureResult reports a single file's loudness and what the read found in
// the file.
type MeasureResult struct {
	Loudness LoudnessInfo // the file's EBU R128 measurement
	// Warnings are what the measurement found in the input: damage, the
	// engine's remarks, an empty track, and a figure no gain could be derived
	// from. The same set Process reports for a measure-only spec, since the
	// reading is the same reading.
	Warnings []Warning
	// InputLoss counts what the file lost that the measured length does not
	// show, at the file's own rate; nil when it lost nothing by either
	// count. See InputLoss.
	InputLoss *InputLoss
	// UnplayedBytes counts how far the file goes on in a stream that does not
	// play, which the measurement does not cover; see Result.UnplayedBytes.
	UnplayedBytes int64
}

// Measure reports EBU R128 loudness for a single local audio file, and what
// the read found in it. It uses Process with a measure-only spec and no
// Output, so no output or scratch file is created.
//
// Use MeasureAlbum to measure several files as one album, or Process with a
// LoudnessApply spec to normalize and write audio.
func (c *Client) Measure(ctx context.Context, path string) (*MeasureResult, error) {
	res, err := c.Process(ctx, ProcessRequest{
		Input:       path,
		ProcessSpec: ProcessSpec{Loudness: &LoudnessSpec{Mode: LoudnessMeasureOnly}},
	})
	if err != nil {
		return nil, err
	}
	if res.Loudness == nil || res.Loudness.Input == nil {
		return nil, fmt.Errorf("waxtap.Measure: no loudness measured for %s", path)
	}
	return &MeasureResult{Loudness: *res.Loudness.Input, Warnings: res.Warnings, InputLoss: res.InputLoss, UnplayedBytes: res.UnplayedBytes}, nil
}

// MeasureAlbum measures local audio files as one album and also returns each
// track's loudness. It does not write output files; callers can use the album
// value for ReplayGain tags or playback gain.
//
// Use ProcessAlbum to measure the album and write normalized tracks.
func (c *Client) MeasureAlbum(ctx context.Context, paths []string) (*AlbumLoudnessResult, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("waxtap.MeasureAlbum: no inputs")
	}
	runner := c.engine()
	probes := make([]albumProbe, len(paths))
	for i, in := range paths {
		probes[i] = probeAudio(ctx, runner, in)
	}
	// No folds: a measurement written to nothing is reported at the layout the
	// files carry, and the caller chooses an encode later.
	album, perTrack, err := loudness.MeasureAlbum(ctx, runner, paths, nil)
	if err != nil {
		return nil, albumTrackError(err, paths)
	}
	if err := albumShortDecode(paths, probes, perTrack); err != nil {
		return nil, err
	}
	res := &AlbumLoudnessResult{
		Album:     loudnessInfo(album),
		PerTrack:  make([]LoudnessInfo, len(perTrack)),
		Warnings:  albumInputWarnings(paths, probes, perTrack, album, nil),
		InputLoss: make([]*InputLoss, len(perTrack)),

		UnplayedBytes: make([]int64, len(perTrack)),
	}
	for i, l := range perTrack {
		res.PerTrack[i] = loudnessInfo(l)
		res.UnplayedBytes[i] = l.Loss.UnplayedBytes
		res.InputLoss[i] = inputLossOf(l.Loss)
	}
	return res, nil
}

// albumRead is what one track's write found in its input: the damage notes,
// which reach past the headers the way a measurement's do, and the engine's
// counts of what the output lacks of the input (media.Loss), at the rate of
// the file written.
type albumRead struct {
	found []string
	loss  media.Loss
}

// albumInputWarnings folds what a read of an album's inputs found into the
// album's warnings: damage and remarks per track, an empty track, and a group
// figure no gain could be derived from. ProcessAlbum raises the same set from
// the same facts, plus what its own writes found.
//
// written, when given, is what each track's write found. Its count is the one
// the track's detail leads with, so the sentence and the numbers on the
// result are one read's, on the timeline of the file delivered; a measurement
// has no writes and leads with its own.
func albumInputWarnings(inputs []string, probes []albumProbe, perTrack []loudness.Loudness, album loudness.Loudness, written []albumRead) []Warning {
	em := newEmitter(nil, "")
	damaged := albumInputRemarks{code: WarnInputDamage}
	noted := albumInputRemarks{code: WarnInputNote}
	var empty albumEmptyWarns
	for i, in := range inputs {
		var p albumProbe
		if i < len(probes) {
			p = probes[i]
		}
		var measured []string
		var loss media.Loss
		if i < len(perTrack) {
			measured, loss = perTrack[i].Warnings, perTrack[i].Loss
		}
		var found []string
		if i < len(written) {
			found, loss = written[i].found, written[i].loss
		}
		empty.observe(in, p.empty)
		// The count of what the track lost leads its findings. Only a loss
		// under the threshold albumShortDecode refuses reaches here.
		damaged.observe(in, inputDamageNote(loss.Lead(mergeRemarks(p.damage, measured, found))), loss.Counted())
		noted.observe(in, inputNote(loss.LeadNotes(slices.Concat(p.converted, p.notes))), loss.UnplayedBytes > 0)
	}
	damaged.warn(em)
	noted.warn(em)
	empty.warn(em)
	// The album figure has no frames behind it only when every track was empty;
	// one empty track among full ones leaves a measurable album.
	if cause := unmeasurableLoudnessCause(album.Duration, empty.all(len(inputs)), &album); cause != "" {
		em.warn(WarnLoudnessUnmeasurable, "album integrated loudness could not be measured: "+cause)
	}
	return em.collected()
}

// AlbumTrack names one album input and where its processed output should be
// written.
type AlbumTrack struct {
	Input  string // source file path
	Output string // destination file path
}

// AlbumProcessResult reports the album loudness, the gain applied to every track,
// the input measurements, and the output paths.
type AlbumProcessResult struct {
	Album LoudnessInfo // loudness measured across the complete album
	// GainDB is the gain applied to every track: Target - album integrated LUFS,
	// held under the album-wide true-peak clamp in PeakCap mode, and 0 for a silent
	// album.
	GainDB float64
	// LoudnessApplied says the album gain actually reached the encodes. It is
	// false when the album's integrated loudness could not be measured: no gain
	// can be derived from one, so every track is a plain re-encode and GainDB's
	// 0 is the absence of a gain rather than a gain of nothing.
	LoudnessApplied bool
	PerTrack        []LoudnessInfo // input measurements in track order
	Outputs         []string       // completed output paths in track order
	// TagCarry itemizes each track's metadata carry, in track order; a nil
	// entry is a track whose carry did not run (nothing to carry). See TagCarry.
	TagCarry []*TagCarry
	// InputLoss counts what each track's input lost that its output's length
	// does not show, in track order, as the track's write counted it and at
	// the rate of the file written; a nil entry is a track that lost nothing
	// by either count. Only a loss under the half second an album refuses a
	// track over is ever here. See InputLoss.
	InputLoss []*InputLoss
	// UnplayedBytes counts, in track order, how far each track's input goes
	// on in a stream that does not play; see Result.UnplayedBytes.
	UnplayedBytes []int64
	// JoinedStreams lists, in track order, the streams joined into each
	// track's input; see Result.JoinedStreams.
	JoinedStreams [][]JoinedStream
	// Delivered is the loudness of the normalized album. It is measured, over the
	// written outputs, only where a measurement is the sole way to know it: a
	// boosting gain in PeakLimit mode, where the true-peak limiter gives back an
	// unpredictable part of the gain. Everywhere else it is derived, because the
	// delivered result is analytic: a capping gain leaves the limiter idle, and the
	// limiter never engages on an attenuating gain, so the album lands at
	// Album + GainDB with the peaks shifted by the same scalar and the range
	// unchanged. A derived value therefore describes a pure gain and does not
	// account for a lossy encoder overshooting the source true peak. It is nil for a
	// silent album, which no gain moves, and when a measurement was attempted and
	// failed.
	Delivered *LoudnessInfo
	Warnings  []Warning // non-fatal signals (loudness miss, metadata carry), across all tracks
	// HeaderGain says the gain rode in each track's Opus header (OpusHead
	// output gain) with the packets copied untouched, rather than being
	// applied to the samples by a re-encode. Every compliant decoder applies
	// it, so the delivered loudness is the normalized one.
	HeaderGain bool
}

// AlbumOption configures [Client.ProcessAlbum].
type AlbumOption func(*albumOptions)

type albumOptions struct{ peakMode PeakMode }

// WithAlbumPeakMode selects album peak protection. The default is [PeakLimit]:
// one gain aimed at the target, with WaxFlow's true-peak limiter guarding each
// track's peaks. [PeakCap] instead clamps the single gain by the least true-peak
// headroom across the album, which leaves the limiter idle and so reproduces the
// input's track-to-track spacing exactly, at the cost of landing short of the
// target whenever one track is already loud.
func WithAlbumPeakMode(m PeakMode) AlbumOption {
	return func(o *albumOptions) { o.peakMode = m }
}

// ProcessAlbum measures local files as one album, then applies the same gain to
// every track. The shared offset preserves track-to-track loudness differences;
// per-track normalization would flatten them.
//
// How exactly it preserves them depends on the peak mode. The default
// [PeakLimit] aims one gain at the target and lets WaxFlow's true-peak limiter
// guard each track, so a boosting gain is given back further on the loudest
// tracks and the spacing compresses; [WithAlbumPeakMode] with [PeakCap] clamps
// the gain album-wide instead, leaving the limiter idle and the spacing exact.
// An attenuating gain never engages the limiter at all, so the two modes agree
// there.
//
// Album processing requires a non-copy transcode format. A silent
// album applies a no-op gain, leaving each track unchanged apart from re-encoding.
// Each track's embedded metadata is carried onto its output, the same pass
// Process runs; carry losses accumulate in the result's Warnings, as does a
// delivered loudness that misses the target.
//
// Tracks are written by path rather than through an [Output], so each one
// publishes with a replacing rename: [ToNewFile]'s exclusive delivery is not
// available here, and two concurrent runs writing one album directory can still
// lose a track.
func (c *Client) ProcessAlbum(ctx context.Context, tracks []AlbumTrack, target float64, spec TranscodeSpec, opts ...AlbumOption) (*AlbumProcessResult, error) {
	if len(tracks) == 0 {
		return nil, fmt.Errorf("waxtap.ProcessAlbum: no inputs")
	}
	ao := albumOptions{peakMode: PeakLimit}
	for _, opt := range opts {
		opt(&ao)
	}
	if spec.Format == FormatCopy {
		return nil, fmt.Errorf("%w: album normalization requires an encode, not copy", waxerr.ErrIncompatibleSpec)
	}
	// Album processing always applies gain and does not build a ProcessSpec.
	if err := validateLoudnessTarget(&LoudnessSpec{Mode: LoudnessApply, Target: target}); err != nil {
		return nil, err
	}
	if err := validateBitrate(&spec); err != nil {
		return nil, err
	}
	if err := validateBitDepth(&spec); err != nil {
		return nil, err
	}
	codec := transcodeCodec(spec.Format)
	for _, t := range tracks {
		if t.Input == "" || t.Output == "" {
			return nil, fmt.Errorf("waxtap.ProcessAlbum: each track needs an input and an output path")
		}
		// Album processing builds its own media.Spec, so it never reaches the
		// pipeline's container check. The CLI always names outputs stem +
		// transcodeExt, but a library caller can pass any path.
		if err := media.CheckOutputContainer(codec, t.Output); err != nil {
			return nil, err
		}
	}
	// Validate the whole album before the first write. Otherwise one track could
	// replace another track's source, or two tracks could share an output path.
	for i, ti := range tracks {
		for j, tj := range tracks {
			if sameFile(ti.Output, tj.Input) {
				return nil, fmt.Errorf("%w: album output %q would overwrite track input %q", waxerr.ErrIncompatibleSpec, ti.Output, tj.Input)
			}
			if i < j && sameFile(ti.Output, tj.Output) {
				return nil, fmt.Errorf("%w: album tracks %d and %d share output %q", waxerr.ErrIncompatibleSpec, i, j, ti.Output)
			}
		}
	}

	runner := c.engine()

	inputs := make([]string, len(tracks))
	for i, t := range tracks {
		inputs[i] = t.Input
	}
	// Every input is probed and planned before any measurement, in one pass:
	// the probes are kept for the write loop, which reads the same facts
	// (damage, notes, emptiness, the source width the fold warning names),
	// and the plan says what each track's own encode delivers.
	//
	// Each track is measured at that width: a lossy row folds a source wider
	// than stereo itself, and a gain derived from unfolded figures describes
	// audio the encoder never meters.
	probes := make([]albumProbe, len(tracks))
	folds := make([]int, len(tracks))
	// The rate the encoder really runs at. The first track whose plan differs
	// from the request supplies the figure; the warning's job is to say the
	// album did not encode at the rate it was given. Any track, not track 0:
	// the encoder's floor is per channel on the AAC family, so a mono member
	// and a stereo one answer differently, and reading only the first made
	// the warning depend on the order the caller listed its files in.
	adjustedRate := 0
	for i, t := range tracks {
		probes[i] = probeAudio(ctx, runner, t.Input)
		n, br, perr := runner.PlanEncode(ctx, t.Input, t.Output, media.Spec{Codec: codec, Bitrate: spec.Bitrate, BitDepth: spec.BitDepth}, media.Measured{}, nil)
		if perr != nil {
			// Named the way albumTrackError names one, so a single command
			// cannot report a track two different ways; the index was
			// zero-based besides, so the first file read as "track 0".
			return nil, fmt.Errorf("waxtap.ProcessAlbum: track %s: %w", filepath.Base(t.Input), perr)
		}
		if w := probes[i].channels; n > 0 && w > 0 && n < w {
			folds[i] = n
		}
		if adjustedRate == 0 && spec.Bitrate > 0 && media.TakesBitRate(codec) && br > 0 && br != spec.Bitrate {
			adjustedRate = br
		}
	}
	album, perTrack, err := loudness.MeasureAlbum(ctx, runner, inputs, folds)
	if err != nil {
		return nil, albumTrackError(err, inputs)
	}
	if err := albumShortDecode(inputs, probes, perTrack); err != nil {
		return nil, err
	}

	// One uniform gain for the whole album, capped or limited per the peak mode.
	//
	// This deliberately stays a single pass, unlike the per-track PeakLimit path
	// in internal/pipeline, which measures its output and corrects the gain onto
	// the target. Correcting per track here would reintroduce exactly the
	// per-track variation album mode removes; correcting the album gain as a
	// whole would mean re-encoding every track on each iteration. A limiting album
	// therefore lands wherever the limiter leaves it, which is what the delivered
	// measurement below reports and warns about.
	tspec := media.Spec{
		Codec:    codec,
		Bitrate:  spec.Bitrate,
		BitDepth: spec.BitDepth,
		GainDB:   loudness.AlbumGain(target, album, perTrack, ao.peakMode == PeakCap),
	}

	// The album takes the Opus header-gain path on the same terms a single
	// file does: cap mode's one scalar, every member already Opus, staying
	// Opus, with no bitrate asked for, and a packet copy the engine plans for
	// every member (a chained stream declines one). A fold cannot arise here,
	// since a fold needs an encode and every member would need the same one,
	// and the same holds for a declined copy: the whole album encodes.
	headerGain := ao.peakMode == PeakCap && codec == media.CodecOpus && spec.Bitrate == 0
	var copyDeclined string // the copy-decoded detail, when a member declined
	for i, pr := range probes {
		if !headerGain {
			// Nothing planned the head (limit, a bit rate, another format), so
			// a declined copy forces no encode the album was not running.
			break
		}
		if pr.codec != "opus" {
			headerGain = false
			break
		}
		// A question that fails takes the copy, which reports the failure.
		if plan, cerr := runner.CopyPlans(ctx, tracks[i].Input, tracks[i].Output); !plan.OK && cerr == nil {
			headerGain = false
			copyDeclined = fmt.Sprintf("%s is already opus, but %s, so the album was re-encoded to opus: a second lossy generation; a lossless --format loses nothing further",
				filepath.Base(tracks[i].Input), cmp.Or(plan.Declined, "its packets cannot be copied into this container unchanged"))
			break
		}
	}
	if headerGain {
		// The heads state the quantized gain, so that is the gain the result
		// names: a reader comparing it against the file finds what is there.
		tspec.GainDB = media.OpusGainDB(media.OpusGainQ78(tspec.GainDB))
	}

	res := &AlbumProcessResult{
		Album:  loudnessInfo(album),
		GainDB: tspec.GainDB,
		// Same predicate AlbumGain guarded on: below it the gain is 0 because
		// none could be derived, not because the album was already on target.
		LoudnessApplied: loudness.Gainable(album.IntegratedLUFS),
		PerTrack:        make([]LoudnessInfo, len(perTrack)),
		Outputs:         make([]string, len(tracks)),
		TagCarry:        make([]*TagCarry, len(tracks)),
		InputLoss:       make([]*InputLoss, len(tracks)),
		UnplayedBytes:   make([]int64, len(tracks)),
		JoinedStreams:   make([][]JoinedStream, len(tracks)),
	}
	for i, l := range perTrack {
		res.PerTrack[i] = loudnessInfo(l)
	}
	em := newEmitter(nil, "")
	if adjustedRate > 0 {
		em.warn(WarnBitrateAdjusted, fmt.Sprintf("the %s encoder cannot run at %d b/s; it encoded at %d b/s, the nearest rate it supports",
			codec, spec.Bitrate, adjustedRate))
	}
	if copyDeclined != "" {
		em.warn(WarnCopyDecoded, copyDeclined)
	}
	var fold albumFold
	var levels albumLevels
	var carry albumCarryWarns
	// Each write's own read finds damage past the headers that the probe and
	// the measurement did not; the rest of the input-side warnings are the
	// ones a measurement raises too, folded by the shared helper below.
	written := make([]albumRead, len(tracks))
	for i, t := range tracks {
		if err := ensureParentDir(t.Output); err != nil {
			return nil, fmt.Errorf("waxtap.ProcessAlbum: track %d (%s): %w", i, t.Input, err)
		}
		// Album mode writes through runner.Transcode rather than the pipeline, so
		// nothing here computes the probes warnImplicitDownmix reads. Without this
		// the fold is doubly silent, since the engine's own log line is demoted.
		in := probes[i]
		var tres media.Result
		var err error
		switch {
		case headerGain && res.LoudnessApplied:
			tres, _, err = runner.RemuxWithOpusGain(ctx, t.Input, t.Output, media.OpusGainQ78(tspec.GainDB))
		case headerGain:
			// No measurable loudness, so no gain to write: the album is
			// delivered as the copies it would have been anyway.
			tres, err = runner.Transcode(ctx, t.Input, t.Output, media.Spec{Codec: media.CodecCopy})
		default:
			tres, err = runner.Transcode(ctx, t.Input, t.Output, tspec)
		}
		if err != nil {
			return nil, fmt.Errorf("waxtap.ProcessAlbum: track %d (%s): %w", i, t.Input, err)
		}
		// The probe's damage list covers the headers; the measurement's and
		// the encode's cover the whole read, the probe's entries included.
		written[i] = albumRead{found: tres.InputWarnings, loss: tres.Loss}
		res.InputLoss[i] = inputLossOf(tres.Loss)
		res.UnplayedBytes[i] = tres.Loss.UnplayedBytes
		if !headerGain {
			// A packet copy encodes nothing, so there are no output levels to
			// read and no fold to find; both would cost a probe to learn what
			// the copy already guarantees.
			levels.observe(t.Output, in.codec, tres.Levels)
			fold.observe(in.channels, probeAudio(ctx, runner, t.Output).channels)
		}
		// An encoded album track changed its own audio, so no cut remap and no
		// own-audio restore apply: carried ReplayGain would be wrong twice
		// over, since the gain just changed the loudness it describes. A
		// header-gain album copied its packets, so everything but the gain
		// family still holds.
		// Album tracks are written straight to their destinations, so the file
		// warnings name is the file that was written. The carry warnings run
		// through a per-track emitter so the album can fold them into one.
		tem := newEmitter(nil, "")
		// The same condition the write switch above used: an album that copied
		// its packets with no gain to write changed nothing, so every own-audio
		// value still holds.
		own := ownAudioDrop
		switch {
		case headerGain && res.LoudnessApplied:
			own = ownAudioRestoreButGain
		case headerGain:
			own = ownAudioRestore
		}
		from := c.readTagSource(ctx, t.Input, tres.Loss.Joined, nil)
		res.TagCarry[i] = c.carryTags(ctx, from, t.Output, t.Output, own, tem)
		res.JoinedStreams[i] = from.joinedStreams(tres.Loss.Joined)
		carry.observe(em, tem.collected())
		res.Outputs[i] = t.Output
	}
	fold.warn(em, codec)
	levels.warn(em, ao.peakMode)
	carry.warn(em)
	for _, w := range albumInputWarnings(inputs, probes, perTrack, album, written) {
		em.warn(w.Code, w.Detail)
	}
	res.HeaderGain = headerGain && res.LoudnessApplied
	res.Delivered = albumDelivered(ctx, runner, res.Outputs, album, tspec.GainDB, ao.peakMode)
	warnAlbumTargetMissed(em, target, ao.peakMode, album, perTrack, res.Delivered)
	res.Warnings = em.collected()
	return res, nil
}

// albumFold records the widest channel fold seen across an album's tracks, so one
// warning covers the album instead of one per track.
type albumFold struct{ src, out int }

func (f *albumFold) observe(src, out int) {
	if src <= 0 || out <= 0 || out >= src {
		return
	}
	if src-out > f.src-f.out {
		f.src, f.out = src, out
	}
}

func (f *albumFold) warn(em *emitter, c media.Codec) {
	if f.src == 0 {
		return
	}
	em.warn(WarnImplicitDownmix, fmt.Sprintf(
		"%s cannot hold %d channels, so the encode folded them to %d; album mode has no --downmix, so pick a format that keeps the layout to avoid the fold",
		c, f.src, f.out))
}

// albumInputRemarks folds per-track input remarks of one class (damage, or the
// engine's notes on a well-formed file) into one album warning under code, the
// same way every other ProcessAlbum warning aggregates: the first track's
// detail leads and the rest are counted, so a batch of damaged rips does not
// bury the summary under one warning per file. observe takes the track's
// rendered detail, "" for none, so the class's wording stays with the
// single-file renderers (inputDamageNote, inputNote).
//
// The row that leads is the first whose detail counts what it lost, and the
// first of any kind when none does. An album's tracks are files of their own
// and either order would do there; a split's pieces are spans of one rip,
// where a finding made as the rip is opened repeats on every piece and the
// count is the only thing that names the span the damage fell in. One rule
// for both keeps the two folds reading alike.
type albumInputRemarks struct {
	code    WarningCode
	first   string
	n       int
	counted bool // first is a row whose detail counts what it lost
}

// observe folds one row in. counted says detail leads with the engine's count
// of what the row lost (media.Loss.Lead).
func (a *albumInputRemarks) observe(track, detail string, counted bool) {
	if detail == "" {
		return
	}
	a.n++
	if a.n == 1 || counted && !a.counted {
		// Named per track: an album warning that did not say which file is
		// damaged would send the listener through the whole record to find it.
		a.first, a.counted = filepath.Base(track)+": "+detail, counted
	}
}

func (a *albumInputRemarks) warn(em *emitter) {
	switch {
	case a.n == 0:
		return
	case a.n == 2:
		a.first += " (and 1 more track)"
	case a.n > 2:
		a.first += fmt.Sprintf(" (and %d more tracks)", a.n-1)
	}
	em.warn(a.code, a.first)
}

// albumEmptyWarns folds per-track empty inputs into one album warning, the same
// shape as albumDamageWarns: the first empty track is named and the rest are
// counted, so the listener has a place to start without one warning per file.
type albumEmptyWarns struct {
	first string
	n     int
}

func (a *albumEmptyWarns) observe(track string, empty bool) {
	if !empty {
		return
	}
	a.n++
	if a.n == 1 {
		a.first = filepath.Base(track)
	}
}

// all reports whether every one of n tracks came back empty, which is the only
// case where the album measurement itself has no frames behind it.
func (a *albumEmptyWarns) all(tracks int) bool { return tracks > 0 && a.n == tracks }

func (a *albumEmptyWarns) warn(em *emitter) {
	if a.n == 0 {
		return
	}
	detail := a.first + " contains no audio frames; its output holds no audio"
	switch {
	case a.n == 2:
		detail += " (and 1 more track)"
	case a.n > 2:
		detail += fmt.Sprintf(" (and %d more tracks)", a.n-1)
	}
	em.warn(WarnEmptyInput, detail)
}

// albumCarryWarns folds the per-track tag-carry warnings into one album
// warning, the albumFold rule: an album into WavPack drops the same chapters
// on every track, and one warning per track would print the near-identical
// sentence N times. The first track's detail speaks for the album, with a
// count of the others; any other warning code a track emits passes through
// unfolded.
type albumCarryWarns struct {
	first string
	n     int
}

func (a *albumCarryWarns) observe(em *emitter, ws []Warning) {
	for _, w := range ws {
		if w.Code != WarnTagCarry {
			em.warn(w.Code, w.Detail)
			continue
		}
		a.n++
		if a.n == 1 {
			a.first = w.Detail
		}
	}
}

func (a *albumCarryWarns) warn(em *emitter) {
	switch {
	case a.n == 0:
		return
	case a.n == 2:
		a.first += " (and 1 more track)"
	case a.n > 2:
		a.first += fmt.Sprintf(" (and %d more tracks)", a.n-1)
	}
	em.warn(WarnTagCarry, a.first)
}

// albumLevels aggregates per-track level measurements into one album warning,
// the way albumFold folds the downmix observation: the worst track speaks for
// the album, with a count of the others that clipped. A track whose decode
// can overshoot never counts, for the reason warnOutputClipping gives.
type albumLevels struct {
	worst     media.Levels
	worstPath string
	n         int
}

func (a *albumLevels) observe(path, srcCodec string, l media.Levels) {
	if l.Note() == "" || decodeOvershoots(srcCodec) {
		return
	}
	a.n++
	if a.n == 1 || worseLevels(l, a.worst) {
		a.worst, a.worstPath = l, path
	}
}

// worseLevels orders two level measurements by damage: more clamped samples,
// then a higher true peak when neither clamped.
func worseLevels(l, r media.Levels) bool {
	if l.ClippedSamples != r.ClippedSamples {
		return l.ClippedSamples > r.ClippedSamples
	}
	return l.TruePeak > r.TruePeak
}

func (a *albumLevels) warn(em *emitter, mode PeakMode) {
	if a.n == 0 {
		return
	}
	detail := a.worstPath + ": " + a.worst.Note()
	if a.n == 2 {
		detail += " (and 1 more track)"
	} else if a.n > 2 {
		detail += fmt.Sprintf(" (and %d more tracks)", a.n-1)
	}
	// The album always normalizes, so the single-file remedy split reduces to
	// its applied half: point at the peak mode, or at nothing.
	if mode == PeakLimit {
		detail += clipRemedyCap
	}
	em.warn(WarnOutputClipping, detail)
}

// groupMemberRe matches the index in an album error, which names the member as
// "group member N: ", behind a classifier's own text where one prepended any.
// The word boundary keeps it from finding one inside another word ("remember
// 3", a file named "dismember 2.flac"), which would relabel an unrelated
// failure with the wrong track. A non-match only means the error goes out
// without a filename, never that it goes missing.
var groupMemberRe = regexp.MustCompile(`\bmember (\d+)`)

// albumTrackError names the track file behind an album error, which reports
// members by index. An album error that says "member 1" makes the user
// count their inputs; one that names the file does not. Anything the pattern
// does not match passes through unchanged.
func albumTrackError(err error, inputs []string) error {
	m := groupMemberRe.FindStringSubmatch(err.Error())
	if m == nil {
		return err
	}
	idx, aerr := strconv.Atoi(m[1])
	if aerr != nil || idx < 0 || idx >= len(inputs) {
		return err
	}
	return fmt.Errorf("track %s: %w", filepath.Base(inputs[idx]), err)
}

// albumProbe is what album mode reads off a track's probe: enough to describe
// a fold, an empty input, and the input's damage and the engine's notes on it,
// all best-effort, because failing to describe a file must not fail the album.
type albumProbe struct {
	channels int
	codec    string
	damage   []string
	notes    []string
	// converted is what the engine says of streams joined into the track that
	// play converted to the format it opens in (media.Length.Converted).
	converted []string
	empty     bool
	// duration is the length the container declares and advisory says the
	// declaration is one a decode is not expected to match (ASF, a Matroska
	// on its Info Duration). albumShortDecode holds a member to an exact
	// declaration and lets an advisory one be whatever it reads.
	duration time.Duration
	advisory bool
	// settled is the truncation opening the file counted, which duration
	// already has out of it: all of it for a length the open restated, none
	// for one the headers only claim (media.ProbeResult.Loss).
	settled media.Loss
}

func probeAudio(ctx context.Context, r *media.Runner, path string) albumProbe {
	pr, err := r.Probe(ctx, path)
	if err != nil {
		return albumProbe{}
	}
	p := albumProbe{damage: pr.Warnings, notes: pr.Notes, settled: pr.Loss}
	if a, ok := pr.AudioStream(); ok {
		// Exactly 0 frames. -1 means the container states no length, which is
		// not a claim that there is nothing there.
		p.channels, p.codec, p.empty = a.Channels, a.CodecName, a.Samples == 0
		p.duration, p.advisory = a.Duration, a.SamplesAdvisory || a.Samples < 0
	}
	if pr.MayChangeFormat {
		// The length its head states may count frames of several lengths as if of
		// one, so a member is held to what a walk finds.
		if l, err := r.MeasureLength(ctx, path); err == nil {
			p.duration, p.advisory, p.settled, p.converted = l.Duration, false, l.Loss, media.Placed(l.Converted, l.Loss.Joined)
		}
	}
	return p
}

// albumShortDecode refuses a member whose measurement covers materially less
// than the track. The engine counts two ways a read can look whole and not
// be: silence where damage took the audio (a FLAC or an AAC stream keeps its
// length through a hole), and a file that ends short of the length its header
// declares, whose length the probe restates to what is there. The third it
// leaves to the lengths: a read that stops short of what the container states
// exactly, the way a damaged Ogg page takes its packets with it. Every track in
// an album shares one gain, so a figure computed over the 60% of a track that
// decodes would normalize the whole record against a number that describes
// nothing; a single file warns past the same damage and delivers what read,
// because there the user gets the audio and the warning together.
//
// The two checks do not overlap. The declared length is the probe's, and one
// the probe restated already has the truncation out of it, so a read that
// ends short of that ended early by the whole gap; only a length the headers
// merely claim (an MP3 on its Xing count) still includes what the read then
// counted, and is credited it (media.Loss.TruncatedPast).
//
// A declaration a decode is never expected to match (ASF, a Matroska on its
// Info Duration) is not one to hold a member to; those read to their end and
// the length they deliver is the length. The engine's counts are held against
// any member: they are the read's own tally of what it lost, and it counts no
// truncation against a length that was only advisory.
func albumShortDecode(inputs []string, probes []albumProbe, perTrack []loudness.Loudness) error {
	refuse := func(i int, note string) error {
		return fmt.Errorf("track %s: %w: %s; every track in an album shares one gain, so a measurement of part of one cannot derive it",
			filepath.Base(inputs[i]), waxerr.ErrUnsupportedInput, note)
	}
	for i := range perTrack {
		loss := perTrack[i].Loss
		if loss.Material() {
			return refuse(i, loss.Note())
		}
		if i >= len(probes) || probes[i].advisory || probes[i].duration <= 0 {
			continue
		}
		if note := media.ShortMeasureNote(perTrack[i].Duration, probes[i].duration, loss.TruncatedPast(probes[i].settled)); note != "" {
			return refuse(i, note)
		}
	}
	return nil
}

// albumDelivered reports the loudness of the normalized album, measuring it only
// where measurement is the only way to know it: a boosting gain that the
// true-peak limiter is free to give part of back. A capping gain holds every
// track under the ceiling, and no gain at or below zero engages the limiter at
// all, so both land analytically at album + gain. See
// AlbumProcessResult.Delivered.
//
// The analytic shift is correct only because the group figure was measured at
// the widths the encode delivers: loudness.MeasureAlbum decodes each member at
// its own delivered width and runs the gates over every member's blocks, so
// album + gain describes the files that were written rather than a wider mix
// of their sources.
//
// Deriving the analytic cases is not a shortcut: the measurement is a second
// decode of every track in the album, and running it to confirm an answer that is
// already known would double the cost of the common case.
func albumDelivered(ctx context.Context, runner *media.Runner, outputs []string, album loudness.Loudness, gain float64, mode PeakMode) *LoudnessInfo {
	if !album.Finite() {
		return nil // silence: no gain was applied and none would change it
	}
	if mode == PeakCap || gain <= 0 {
		// The limiter is idle, so the album is the measured album shifted by a
		// scalar: the loudness and both peaks move with the gain, the range does not.
		return &LoudnessInfo{
			IntegratedLUFS: album.IntegratedLUFS + gain,
			TruePeakDBTP:   album.TruePeakDBTP + gain,
			LRA:            album.LRA,
			SamplePeakDB:   album.SamplePeakDB + gain,
		}
	}
	// Best-effort, like the pipeline's post-measure: every track is already
	// written, so a failed measurement must not fail the album. Each output is
	// measured at the width it was written at (no fold), and the group's gates
	// run over every one of them at once.
	group, _, err := runner.AnalyzeGroup(ctx, outputs, nil)
	if err != nil {
		return nil
	}
	return &LoudnessInfo{
		IntegratedLUFS: group.IntegratedLUFS,
		TruePeakDBTP:   group.TruePeakDB,
		LRA:            group.LoudnessRange,
		SamplePeakDB:   group.SamplePeakDB,
	}
}
