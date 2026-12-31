package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/format"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/youtube"
	"github.com/spf13/cobra"
)

// isLocalFile reports whether arg names an existing path that is not a
// directory (so a process command treats it as a local input rather than a
// URL). A pipe or device passes here and is refused by the engine by name.
func isLocalFile(arg string) bool {
	fi, err := os.Stat(arg)
	return err == nil && !fi.IsDir()
}

// validateLocalSourceFlags rejects source-selection flags for a local input.
// local is false only for a URL source; a directory batch is local by
// construction.
func validateLocalSourceFlags(cmd *cobra.Command, cfg *appConfig, local, downmix bool) error {
	if !local {
		return nil
	}
	if err := rejectChangedFlags(cmd, "is only used with a URL input", "itag", "codec", "source-policy", "no-fallback"); err != nil {
		return err
	}
	// --channels gets its own message rather than joining the list above, because
	// "is only used with a URL input" stops being true the moment --downmix is set:
	// the fold needs a target. The message names both local input shapes, since a
	// directory batch reaches here too. Only an explicit flag is rejected; a
	// configured default exists to steer downloads and must not break local
	// processing.
	if cmd.Flags().Changed("channels") {
		// The value is checked before it is called inert. resolveChannels is the
		// only other thing that parses it, and it runs later and only once a
		// downmix is in force, so `--channels sterio` on a local file used to be
		// answered "has no effect" and the typo never surfaced: the user reads
		// that as a redundant flag, not a misspelled one.
		//
		// The value is read back off the flag set rather than taken as a
		// parameter so all five call sites keep the same ordering without each
		// having to pass it. Changed said yes, so the lookup cannot miss.
		value, _ := cmd.Flags().GetString("channels")
		if _, err := parseChannels(value); err != nil {
			return err
		}
		if !effectiveDownmix(cmd, cfg, downmix) {
			return usagef("--channels selects among a video's source streams and has no effect on a local file or directory; use --downmix to fold to mono or stereo, or drop the flag")
		}
	}
	return nil
}

// validateProcessSource reports whether source is usable by a process command:
// an existing local file, or a clean YouTube URL/ID. A missing path whose shape
// is not a valid video ID is reported as a missing file, since that is the more
// likely intent than a mistyped ID. Commands call it before collision handling so
// an existing output cannot hide a missing input.
func validateProcessSource(source string) error {
	if isLocalFile(source) {
		return nil
	}
	// Process commands take a file path or a clean ID/URL. Strict extraction keeps
	// an ID-shaped filename such as "aqz-KE-bpKQ.opus" from being treated as a
	// video download when the intended local file is missing.
	if _, err := youtube.ExtractVideoIDStrict(source); err != nil {
		// Report both accepted input forms because this is usually a mistyped
		// local path, not an intended video ID.
		if errors.Is(err, waxtap.ErrInvalidVideoID) ||
			errors.Is(err, waxtap.ErrVideoIDTooShort) ||
			errors.Is(err, waxtap.ErrVideoIDTooLong) {
			return usagef("no such file and not a valid YouTube URL or ID: %s", source)
		}
		return err
	}
	return nil
}

// rejectStdoutOutput rejects `-o -` on a process command. Only download streams
// raw media to stdout; transcode, normalize, and cut write files. explicit is the
// merged positional/--out value.
func rejectStdoutOutput(explicit string) error {
	if explicit == "-" {
		return usagef("stdout streaming (-o -) is only supported by download; give a file path")
	}
	return nil
}

// preflightProcessOutput keeps early process-command validation in one order:
// reject stdout output first, then validate the source. It must run before format
// inference so input mistakes are not hidden by format errors.
func preflightProcessOutput(source, explicit string) error {
	if err := rejectStdoutOutput(explicit); err != nil {
		return err
	}
	return validateProcessSource(source)
}

// dispatchProcess runs a ProcessSpec against a local file or a YouTube URL and
// returns the Result. A live progress reporter is attached for the duration.
// noFallback applies only to URL sources.
func dispatchProcess(ctx context.Context, env *appEnv, source string, sel waxtap.AudioSelector, policy waxtap.SourcePolicy, spec waxtap.ProcessSpec, noFallback bool) (*waxtap.Result, error) {
	prog := env.newProgress()
	spec.Events = prog.handle
	defer prog.finish()

	if isLocalFile(source) {
		return env.client.Process(ctx, waxtap.ProcessRequest{Input: source, ProcessSpec: spec})
	}
	// runMeasure does not call resolveProcessOutput, so URL sources are validated
	// here as well.
	if err := validateProcessSource(source); err != nil {
		return nil, err
	}
	// A watch?v=X&list=Y URL processes only the video. The note makes that explicit
	// for process commands, matching info, formats, and download.
	noteDroppedPlaylist(env, source, "processing only this video; the playlist is ignored")
	return env.client.Download(ctx, waxtap.Request{URL: source, Audio: sel, SourcePolicy: policy, NoFallback: noFallback, ProcessSpec: spec})
}

// resolveProcessOutput validates the source, then resolves the output path for a
// single-file process command and applies the collision mode. explicit is the
// positional/--out path (may be empty). When empty and the source is local, the
// name is derived from the input; a URL source requires an explicit output.
//
// Validating first keeps an existing output from hiding a missing input.
func resolveProcessOutput(source, explicit, newExt, tag string, mode collisionMode) (path string, skip bool, err error) {
	if err := validateProcessSource(source); err != nil {
		return "", false, err
	}
	if explicit == "" {
		if !isLocalFile(source) {
			return "", false, usagef("provide an output path (positional or --out) for a URL source")
		}
		explicit = deriveLocalOutput(source, newExt, tag)
	}
	return resolveCollision(explicit, mode)
}

// deriveLocalOutput builds an output path beside a local input: the input stem
// with a new extension (when newExt is set) and a tag suffix when the result
// would otherwise collide with the input.
func deriveLocalOutput(input, newExt, tag string) string {
	dir := filepath.Dir(input)
	ext := filepath.Ext(input)
	stem := strings.TrimSuffix(filepath.Base(input), ext)
	if newExt != "" {
		ext = "." + newExt
	}
	out := filepath.Join(dir, stem+ext)
	if sameLocalPath(out, input) {
		out = filepath.Join(dir, stem+" ("+tag+")"+ext)
	}
	return out
}

func sameLocalPath(a, b string) bool {
	pa, e1 := filepath.Abs(a)
	pb, e2 := filepath.Abs(b)
	return e1 == nil && e2 == nil && pa == pb
}

// warnALACToAlacExt warns when an ALAC stream will use an MP4 container despite
// the output path ending in ".alac".
func warnALACToAlacExt(env *appEnv, outPath string, tf waxtap.TranscodeFormat) {
	if tf == waxtap.FormatALAC && strings.EqualFold(filepath.Ext(outPath), ".alac") {
		env.note(noteALACContainer, ".alac output uses an MP4 container; use .m4a for the conventional filename")
	}
}

// isLosslessFormat reports whether a transcode preset encodes losslessly. The CLI
// keeps this small mirror because the TranscodeFormat-to-codec mapping is
// unexported. FormatCopy is a remux, not an encoder, so it is included; note that
// a copy the pipeline promotes to a re-encode is no longer one (see
// copyPromotionNote).
func isLosslessFormat(tf waxtap.TranscodeFormat) bool {
	return tf == waxtap.FormatCopy || tf == waxtap.FormatFLAC ||
		tf == waxtap.FormatALAC || tf == waxtap.FormatWAV ||
		tf == waxtap.FormatAIFF || tf == waxtap.FormatWavPack ||
		tf == waxtap.FormatAPE
}

// copyPromotionNote is the shared reason --bitrate and --bit-depth cannot be
// called "ignored" on a copy target: the pipeline promotes a copy to a real
// encode when the source codec cannot enter the output container or a downmix is
// requested, and it builds the encode spec after that promotion, so the value is
// honored. `transcode x.opus --format copy --downmix --bitrate 32000` really does
// re-encode at 32 kbps.
//
// "only where" is a necessary condition, not a sufficient one: a promotion to
// Vorbis still drops --bitrate, and one to a lossy codec still drops --bit-depth.
const copyPromotionNote = "reaches a copy target only where the copy is promoted to a re-encode (an output container the source codec cannot enter, or --downmix)"

// knobEffect says whether a target format's encoder uses an encoding knob. It is
// one classification for two questions that must not drift apart: what the run
// tells the user about the value, and whether setting it is a reason to re-encode
// a file that already matches the target.
type knobEffect int

const (
	knobHonored     knobEffect = iota // the encoder uses the value
	knobIgnored                       // the encoder drops it; setting it changes nothing
	knobConditional                   // copy: honored only where the copy is promoted (copyPromotionNote)
)

// knobNote is one knob's classification for one target format: what the encoder
// does with the value, and the clause that says so. Both leave the same switch
// arm, so a format cannot be reclassified while keeping a neighbor's explanation
// (a lossy row inheriting "ignored for lossless targets" is exactly the drift the
// enum exists to prevent). why is empty when the value is honored.
type knobNote struct {
	effect knobEffect
	why    string
}

// bitrateEffect classifies --bitrate for a target format.
func bitrateEffect(tf waxtap.TranscodeFormat) knobNote {
	switch {
	case tf == waxtap.FormatCopy:
		return knobNote{knobConditional, copyPromotionNote}
	case isLosslessFormat(tf):
		return knobNote{knobIgnored, "is ignored for lossless targets"}
	case tf == waxtap.FormatVorbis:
		// Vorbis is quality-driven (VBR); WaxFlow has no ABR rate control.
		return knobNote{knobIgnored, "is ignored for Vorbis, which is quality-driven (VBR)"}
	}
	return knobNote{effect: knobHonored}
}

// bitDepthEffect classifies --bit-depth for a target format. The lossless set
// holds integer PCM; every lossy row encodes in the float domain.
func bitDepthEffect(tf waxtap.TranscodeFormat) knobNote {
	switch {
	case tf == waxtap.FormatCopy:
		return knobNote{knobConditional, copyPromotionNote}
	case isLosslessFormat(tf):
		return knobNote{effect: knobHonored}
	}
	return knobNote{knobIgnored, "is ignored for lossy targets, which encode in the float domain"}
}

// warnKnob notes when an encoding knob will not reach the encoder, so a user who
// set it deliberately gets a signal instead of silence. Call it once per
// invocation with the parsed format, not per batch item.
func warnKnob(env *appEnv, flag string, value int, n knobNote) {
	if value <= 0 || n.effect == knobHonored {
		return
	}
	env.note(noteFlagInert, "%s %s", flag, n.why)
}

func warnBitrateIgnored(env *appEnv, tf waxtap.TranscodeFormat, bitrate int) {
	warnKnob(env, "--bitrate", bitrate, bitrateEffect(tf))
}

func warnBitDepthIgnored(env *appEnv, tf waxtap.TranscodeFormat, bitDepth int) {
	warnKnob(env, "--bit-depth", bitDepth, bitDepthEffect(tf))
}

// noteKnobFlags validates the encoder knobs and then reports the ones this
// format ignores. The order is the point: a value the encoder could never
// take is a usage error, and noting that it would have been ignored first
// tells the user their mistake does not matter, a moment before the run
// refuses it for exactly that mistake.
//
// One call rather than a validate-then-warn pair at each site, so the order
// cannot drift back apart.
func noteKnobFlags(env *appEnv, tf waxtap.TranscodeFormat, bitrate, bitDepth int) error {
	// The library's own check, on a spec carrying nothing but the knobs, so
	// every rule it applies to them applies here and none can be missed by
	// restating a subset: the plausibility bounds matter as much as the sign,
	// and it was an out-of-range rate on a knob-ignoring format (a Vorbis
	// --bitrate) that the restated pair let through to note-then-refuse.
	//
	// This moves where the check runs, not what it accepts, so a caller
	// matching on ErrIncompatibleSpec keeps working.
	if err := waxtap.ValidateProcessSpec(waxtap.ProcessSpec{
		Transcode: &waxtap.TranscodeSpec{Format: tf, Bitrate: bitrate, BitDepth: bitDepth},
	}); err != nil {
		return err
	}
	warnBitrateIgnored(env, tf, bitrate)
	warnBitDepthIgnored(env, tf, bitDepth)
	return nil
}

func newCutCmd() *cobra.Command {
	var (
		out          string
		ranges       []string
		sbCats       string
		cutMode      string
		crossfade    time.Duration
		sbOnError    string
		format       string
		bitrate      int
		bitDepth     int
		itag         int
		codec        string
		channels     string
		downmix      bool
		noFallback   bool
		sourcePolicy string
		collisionStr string
	)
	cmd := &cobra.Command{
		Use:   "cut <input> [output]",
		Short: "Remove time ranges and/or SponsorBlock segments",
		Long: "Cut time ranges out of a local audio file or a YouTube video. Provide one\n" +
			"or more --cut-range, and/or --sponsorblock (YouTube only). Smart mode\n" +
			"stream-copies when cutting alone and fuses the cut into a transcode when\n" +
			"one is requested.\n\n" +
			"A packet-level copy keeps whole packets: the first and last cut points are\n" +
			"exact, and each interior join moves inward to the packet grid, so under one\n" +
			"frame of wanted audio goes at each and nothing from a removed span is kept.\n" +
			"The run reports it as cut-snapped. --cut-mode copy-exact keeps the copy and\n" +
			"makes each interior tail exact on a .mka, .mkv, or .webm output. An MP3 is\n" +
			"copied when the cut keeps one span and re-encoded when it keeps more.",
		Args: sponsorblockArgs(cobra.RangeArgs(1, 2), true),
		RunE: func(cmd *cobra.Command, args []string) error {
			env, err := setup(cmd)
			if err != nil {
				return err
			}
			source := args[0]
			explicit := out
			if len(args) == 2 {
				if out != "" {
					return usagef("give the output once (positional or --out, not both)")
				}
				explicit = args[1]
			}

			// Check directory input before generic source validation so the user sees
			// the specific directory message instead of a missing-file fallback.
			if fi, serr := os.Stat(source); serr == nil && fi.IsDir() {
				return usagef("cut does not support a directory input; pass a single file or a YouTube URL")
			}
			if err := validateLocalSourceFlags(cmd, env.cfg, isLocalFile(source), downmix); err != nil {
				return err
			}
			if err := validateItag(cmd, itag); err != nil {
				return err
			}
			// Keep empty SponsorBlock validation before source validation so this flag
			// error is reported consistently across cut, download, and preview.
			if err := rejectEmptySponsorBlock(cmd, sbCats); err != nil {
				return err
			}
			// An explicitly empty --out (usually an unset $VAR) would derive a
			// beside-input name instead; reject it before resolving the output. cut
			// has no --dir (it rejects directory input), so only --out applies.
			if err := rejectEmptyFlags(cmd, "out"); err != nil {
				return err
			}
			// Reject stdout output, invalid sources, and directory outputs before
			// parsing cut format details. These direct input errors should not be
			// masked by bitrate or format inference.
			if err := preflightProcessOutput(source, explicit); err != nil {
				return err
			}
			if err := rejectDirOutput(explicit); err != nil {
				return err
			}

			// Parse every shared cut flag before the early returns so cut and
			// download apply the same validation.
			rangeList, mode, pol, err := parseCutInputs(ranges, cutMode, sbOnError, crossfade)
			if err != nil {
				return err
			}
			sbSet := sbCats != ""
			if len(rangeList) == 0 && !sbSet {
				return usagef("nothing to cut: pass --cut-range and/or --sponsorblock")
			}
			if sbSet && isLocalFile(source) {
				return usagef("--sponsorblock needs a YouTube source (no video ID for a local file)")
			}
			if cmd.Flags().Changed("sponsorblock-on-error") && !sbSet {
				return usagef("--sponsorblock-on-error requires --sponsorblock")
			}

			layout, doDownmix, err := resolveChannels(cmd, env.cfg, channels, downmix)
			if err != nil {
				return err
			}
			// An explicit copy mode and a crossfade contradict each other: the
			// crossfade decodes, which is what copy forbids. Named here rather
			// than let the format inference below report a missing --format,
			// which blames the wrong flag.
			if (mode == waxtap.CutCopy || mode == waxtap.CutCopyExact) && crossfade > 0 {
				return usagef("--cut-mode %s cannot be combined with --crossfade, which re-encodes; drop one", cutMode)
			}
			cs := &waxtap.CutSpec{Ranges: rangeList, Mode: mode, Crossfade: crossfade}
			if sbSet {
				cats, err := parseCategories(sbCats)
				if err != nil {
					return err
				}
				cs.SponsorBlock, cs.OnError = cats, pol
			}

			specLayout, specDownmix := downmixFields(layout, doDownmix)
			spec := waxtap.ProcessSpec{Cut: cs, Channels: specLayout, Downmix: specDownmix}
			newExt := ""
			var tf waxtap.TranscodeFormat // FormatCopy when no transcode is requested
			// Choose the transcode format once. An explicit --format wins. Re-encoding
			// cuts can also use a recognized output extension, which lets
			// `cut in.flac --crossfade 500ms -o out.mp3` work without a separate
			// --format. Plain copy cuts treat the extension only as a container hint,
			// and copy/remux pseudo-formats are not valid output extensions.
			haveFormat := false
			if format != "" {
				if tf, err = parseTranscodeFormat(format); err != nil {
					return err
				}
				haveFormat = true
			} else if mode == waxtap.CutAccurate || crossfade > 0 {
				if ext := strings.TrimPrefix(filepath.Ext(explicit), "."); ext != "" {
					if f, perr := parseTranscodeFormat(ext); perr == nil && f != waxtap.FormatCopy {
						tf, haveFormat = f, true
					}
				}
			}
			// Checked after inference so --bitrate pairs with an inferred lossy format.
			if cmd.Flags().Changed("bitrate") && !haveFormat {
				return usagef("--bitrate requires --format")
			}
			if cmd.Flags().Changed("bit-depth") && !haveFormat {
				return usagef("--bit-depth requires --format")
			}
			if haveFormat {
				spec.Transcode = &waxtap.TranscodeSpec{Format: tf, Bitrate: bitrate, BitDepth: bitDepth}
				newExt = transcodeExt(tf)
			}

			mc, err := collisionFor(cmd, collisionStr)
			if err != nil {
				return err
			}
			outPath, skip, err := resolveProcessOutput(source, explicit, newExt, "cut", mc)
			if err != nil {
				return err
			}
			if skip {
				return emitSkip(env, "exists", outPath)
			}
			warnALACToAlacExt(env, outPath, tf)
			if err := noteKnobFlags(env, tf, bitrate, bitDepth); err != nil {
				return err
			}
			spec.Output = outputFor(outPath, mc)

			sel, policy, err := urlSelection(itag, codec, sourcePolicy, layout)
			if err != nil {
				return err
			}
			res, err := dispatchProcess(cmd.Context(), env, source, sel, policy, spec, noFallback)
			if err != nil {
				noteForcedIOSIncomplete(env, err)
				return err
			}
			return emitResult(env, res)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&out, "out", "o", "", "output file path")
	bindCutFlags(f, &ranges, &cutMode, &crossfade, &sbOnError)
	bindSponsorBlockFlag(f, &sbCats, "remove SponsorBlock categories (YouTube only; comma-separated; bare flag selects music_offtopic; use sponsorblock to preview)")
	f.StringVarP(&format, "format", "f", "", "also re-encode to: "+formatChoices(false)+formatSpellingNote)
	bindBitrateFlag(f, &bitrate)
	bindBitDepthFlag(f, &bitDepth)
	f.IntVar(&itag, "itag", 0, "select an exact itag (URL input)")
	f.StringVar(&codec, "codec", "", "select the best source matching a codec (hard filter, URL input)")
	bindSourceSelectionFlags(f, &channels, &downmix, &noFallback)
	f.StringVar(&sourcePolicy, "source-policy", "minimize-loss", "source policy for a URL input: minimize-loss|best-native|prefer:<codec> (prefer:<codec> is a preference, not a filter)")
	bindCollisionFlag(f, &collisionStr)
	bindConfigFlags(f)
	bindNetworkFlags(f)
	bindSponsorBlockURLFlag(f)
	bindPlayerExtractionFlags(f)
	return cmd
}

func newTranscodeCmd() *cobra.Command {
	var (
		out          string
		format       string
		bitrate      int
		bitDepth     int
		itag         int
		codec        string
		channels     string
		downmix      bool
		noFallback   bool
		sourcePolicy string
		collisionStr string
		dir          string
		recursive    bool
		force        bool
		concurrency  int
	)
	cmd := &cobra.Command{
		Use:   "transcode <input> [output]",
		Short: "Transcode a local file or YouTube audio to another format",
		Long: "Re-encode audio to a target format. The format comes from --format or from\n" +
			"the output file extension. FLAC/ALAC/WAV/WavPack/APE are lossless re-encodes\n" +
			"(no further loss); copy/remux is the only no-re-encode path.\n\n" +
			"Without --format the extension names a container: one that holds several\n" +
			"codecs (.ogg, .mka, .webm, .mp4, .m4a, .aac) keeps the source codec when it\n" +
			"can carry it and otherwise runs its own usual encoder, reported as\n" +
			"implicit-lossy. A format-named extension (.flac, .mp3, .opus, .wav, .aiff,\n" +
			".wv, .ape) names that format.\n\n" +
			"Either way the format is the codec to deliver: a source already in it is\n" +
			"copied rather than re-encoded, a URL's once the download is staged, and\n" +
			"--force is the request to encode it anyway. --downmix still encodes, since\n" +
			"folding channels needs one.\n\n" +
			"When both --format and an output extension are given, the extension must be\n" +
			"a container that can hold the format (for example, mp3 uses .mp3 only, not\n" +
			".mka or .flac).\n\n" +
			"Decoding runs in float, so output depth follows the decoded stream: a lossy\n" +
			"source gives 32-bit float WAV, 24-bit FLAC, and AIFF-C float rather than\n" +
			"plain AIFF. That is lossless but larger, and some older players reject float\n" +
			"WAV. --bit-depth 16 or 24 forces integer output; narrowing is dithered, not\n" +
			"truncated.",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			env, err := setup(cmd)
			if err != nil {
				return err
			}
			source := args[0]
			explicit := out
			if len(args) == 2 {
				if out != "" {
					return usagef("give the output once (positional or --out, not both)")
				}
				explicit = args[1]
			}

			// Reject an explicitly empty --out/--dir (usually an unset $VAR) for
			// both file and directory inputs, before either path applies its default.
			if err := rejectEmptyFlags(cmd, "out", "dir"); err != nil {
				return err
			}
			if fi, serr := os.Stat(source); serr == nil && fi.IsDir() {
				return runDirectoryTranscode(cmd, env, directoryTranscodeParams{
					root: source, explicit: explicit, dir: dir, recursive: recursive,
					format: format, bitrate: bitrate, bitDepth: bitDepth,
					channels: channels, downmix: downmix,
					collisionStr: collisionStr, force: force, concurrency: concurrency,
				})
			}
			if err := rejectChangedFlags(cmd, "is only used with a directory input", "dir", "recursive", "concurrency"); err != nil {
				return err
			}
			if err := validateLocalSourceFlags(cmd, env.cfg, isLocalFile(source), downmix); err != nil {
				return err
			}
			if err := validateItag(cmd, itag); err != nil {
				return err
			}

			// Validate stdout output and the source before format inference so direct
			// input errors are not hidden by "specify --format".
			if err := preflightProcessOutput(source, explicit); err != nil {
				return err
			}
			// Check the output path before format inference so a directory gets a
			// useful error instead of a missing file extension error.
			if err := rejectDirOutput(explicit); err != nil {
				return err
			}
			var tf waxtap.TranscodeFormat
			inferred, kept := false, false
			var inferProbe waxtap.AudioProbe
			if format != "" {
				tf, err = parseTranscodeFormat(format)
			} else {
				// No --format: the output extension names a container, which
				// keeps the source codec when it can hold it and otherwise
				// runs its own usual encoder. The probe it takes is kept for
				// the same-format shortcut below, which asks the same
				// question of the same file.
				tf, kept, inferred, inferProbe, err = inferOutputFormatProbed(cmd.Context(), env, source, filepath.Ext(explicit))
			}
			if err != nil {
				return err
			}
			layout, doDownmix, err := resolveChannels(cmd, env.cfg, channels, downmix)
			if err != nil {
				return err
			}
			if force && tf == waxtap.FormatCopy {
				return usagef("--force re-encodes, which --format copy never does; drop one")
			}
			specLayout, specDownmix := downmixFields(layout, doDownmix)
			spec := waxtap.ProcessSpec{
				// FromContainer when the container picked the encoder, which
				// for a URL is every inferred extension: the pipeline then
				// keeps the source codec if the staged file's container
				// carries it. --force means an encode, so it names the
				// container's encoder instead.
				//
				// Force is the same flag on the library: the pipeline keeps a
				// source already in the target, and --force is the request to
				// encode it anyway.
				Transcode: &waxtap.TranscodeSpec{Format: tf, Bitrate: bitrate, BitDepth: bitDepth, FromContainer: inferred && !kept && !force, Force: force},
				Channels:  specLayout,
				Downmix:   specDownmix,
			}

			mc, err := collisionFor(cmd, collisionStr)
			if err != nil {
				return err
			}
			outPath, skip, err := resolveProcessOutput(source, explicit, transcodeExt(tf), "transcoded", mc)
			if err != nil {
				return err
			}
			if skip {
				return emitSkip(env, "exists", outPath)
			}
			warnALACToAlacExt(env, outPath, tf)
			if err := noteKnobFlags(env, tf, bitrate, bitDepth); err != nil {
				return err
			}
			spec.Output = outputFor(outPath, mc)

			// If a local file already uses the requested codec and no other transform
			// is pending, stream-copy it instead of encoding it again. This avoids
			// unnecessary work and an extra lossy pass for MP3, AAC, Opus, and Vorbis.
			//
			// The pipeline's keep rule reaches the same answer from the staged
			// file, which is how a URL gets it. This stays for what only a local
			// probe can do: deliver a PCM source verbatim, where the pipeline
			// runs the bit-exact encode, and name the file it probed in the note.
			//
			// The output path does not constrain this. A remux picks its container
			// from the source codec and passes the extension only as an override, so a
			// codec-named or extensionless path lands in the format's own default
			// container, exactly as the encode path would leave it.
			remuxNoop := false
			probedCodec := ""
			if !force && spec.Transcode != nil && targetCodecFamily(tf) != "" && !audioChangeIsCertain(spec) &&
				isLocalFile(source) {
				// Check the requested format before rewriting to copy, so an
				// incompatible extension such as opus into .flac is still rejected.
				if err := waxtap.ValidateProcessSpec(spec); err != nil {
					return err
				}
				// If probing fails, or the file is a different codec family, or the spec
				// would still change its audio, run the normal encode path.
				p, perr := inferProbe, error(nil)
				if p.Codec == "" {
					p, perr = env.client.ProbeAudio(cmd.Context(), source)
				}
				if perr == nil && matchesTargetFamily(p, tf, containerExtOf(outPath)) && !specChangesAudio(spec, p.Channels) {
					// Zero the knobs with the format: a copy has no encoder to hand them
					// to. Only an inert knob can have reached here, since a honored one
					// sets audioChangeIsCertain.
					//
					// Downmix stays set. It is inert by this probe's reckoning, and the
					// pipeline reaches the same fold = 0 from its own; leaving it means a
					// source that turns out to have more channels than seen here is still
					// folded, rather than silently delivered wide.
					//
					// PCM takes no stage at all rather than FormatCopy: its
					// packets are raw samples whose layout belongs to the
					// container, so the engine declines every PCM remux, and a
					// spec with no stage delivers the file verbatim, which is
					// what "already this format" means here.
					//
					// A copy the engine would decline for the stream's own
					// shape (a Vorbis front trim into Ogg), or one that would
					// leave out what a rip goes on with behind the song that
					// plays, is not rewritten: the user named an encoder, not
					// a copy, so the request goes on as named, and the
					// pipeline hands the file over whole, copies, or encodes
					// it. A question that fails takes the copy, which reports
					// the failure.
					switch {
					case tf == waxtap.FormatWAV || tf == waxtap.FormatAIFF:
						spec.Transcode = nil
						remuxNoop = true
					case canCopy(cmd.Context(), env, source, outPath):
						spec.Transcode.Format = waxtap.FormatCopy
						spec.Transcode.Bitrate, spec.Transcode.BitDepth = 0, 0
						remuxNoop = true
					}
					probedCodec = p.Codec
				}
			}

			sel, policy, err := urlSelection(itag, codec, sourcePolicy, layout)
			if err != nil {
				return err
			}
			res, err := dispatchProcess(cmd.Context(), env, source, sel, policy, spec, noFallback)
			if err != nil {
				noteForcedIOSIncomplete(env, err)
				return err
			}
			if remuxNoop || probedCodec != "" && !res.Transcoded && !res.Unchanged { // here, or by the pipeline
				// The probed codec, not the requested family: an HE-AAC file
				// satisfies --format aac by copying, and calling it "aac" here
				// while the result line says he-aac would have the two disagree.
				//
				// A kept codec written into a different container is a remux, not
				// a copy of the file: the packets are the same and the wrapper is
				// not, and saying "copied" of an .opus that came from a .webm
				// would have the user looking for a byte-identical file.
				if to := containerExtOf(res.OutputPath); to != "" && to != containerExtOf(source) {
					env.note(noteSameFormatCopied, "%s is already %s; remuxed into .%s without re-encoding (use --force to re-encode)", source, probedCodec, to)
				} else {
					env.note(noteSameFormatCopied, "%s is already %s; copied without re-encoding (use --force to re-encode)", source, probedCodec)
				}
			} else if spec.Transcode != nil && spec.Transcode.Format != waxtap.FormatCopy && keptDelivery(res) {
				// The pipeline kept the delivery: the staged download was
				// already what the named format, or the named container,
				// holds. The local shortcut's note names the file it probed;
				// a delivery is named by its family.
				//
				// A path naming no container (extensionless, or a codec name)
				// constrains nothing, so what the request asked for is its
				// own --format; inferOutputFormatProbed refuses such a path
				// without one, so it is always set when the extension is not.
				keptDeliveryNote(env, res, keptTarget(res.OutputPath, format), "use --force to re-encode")
			} else if spec.Transcode != nil && spec.Transcode.Format != waxtap.FormatCopy && res.Unchanged && res.SourceKind == waxtap.SourceLocalFile {
				// The shortcut stepped aside (canCopy) and the pipeline found
				// the file already is the output, so it was handed over whole.
				env.note(noteSameFormatCopied, "%s is already %s in that container; delivered unchanged (use --force to re-encode)", source, res.SourceFormat.Codec)
			}
			return emitResult(env, res)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&out, "out", "o", "", "output file path (single file)")
	f.StringVarP(&format, "format", "f", "", "output format: "+formatChoices(true)+formatSpellingNote)
	bindBitrateFlag(f, &bitrate)
	bindBitDepthFlag(f, &bitDepth)
	f.IntVar(&itag, "itag", 0, "select an exact itag (URL input)")
	f.StringVar(&codec, "codec", "", "select the best source matching a codec (hard filter, URL input)")
	bindSourceSelectionFlags(f, &channels, &downmix, &noFallback)
	f.StringVar(&sourcePolicy, "source-policy", "minimize-loss", "source policy for a URL input: minimize-loss|best-native|prefer:<codec> (prefer:<codec> is a preference, not a filter)")
	bindCollisionFlag(f, &collisionStr)
	f.StringVarP(&dir, "dir", "d", "", "output directory for a directory input (default: beside each input)")
	f.BoolVarP(&recursive, "recursive", "r", false, "recurse into subdirectories for a directory input")
	f.BoolVar(&force, "force", false, "re-encode even when the source already matches the target format")
	f.IntVar(&concurrency, "concurrency", 0, "parallel jobs (0 runs serially)")
	bindConfigFlags(f)
	bindNetworkFlags(f)
	bindPlayerExtractionFlags(f)
	return cmd
}

// canCopy asks whether all source holds can go into outPath's container
// unchanged (waxtap.Client.CanCopy), answering yes when the question itself
// fails so the copy runs and reports the failure as its own.
func canCopy(ctx context.Context, env *appEnv, source, outPath string) bool {
	ok, err := env.client.CanCopy(ctx, source, outPath)
	return ok || err != nil
}

// containerExtOf is path's extension, lowercased and undotted, or "" when it
// has none.
func containerExtOf(path string) string {
	return strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
}

// keptDelivery reports a URL result the pipeline wrote by keeping the
// delivery rather than encoding it. Nothing is said for an encode, a
// loudness apply (a kept Opus riding the header gain is normalized, and the
// re-encode remedy would sit beside a loudness line), a local file (the
// shortcut's note), or a stream to stdout, which has no path to name. The
// caller checks that a format was named.
func keptDelivery(res *waxtap.Result) bool {
	return res != nil && res.SourceKind == waxtap.SourceYouTube && !res.Transcoded && !res.LoudnessApplied && res.OutputPath != ""
}

// keptTarget names what a kept delivery was asked to land in: the output's
// own container when the path names one, and the request's --format when it
// does not (an extensionless or codec-named -o path, where nothing
// constrains the write and the muxer comes from the format).
func keptTarget(outPath, format string) string {
	if ext := containerExtOf(outPath); ext != "" {
		return "." + ext
	}
	return "--format " + format
}

// keptDeliveryNote is what a URL command says when the pipeline kept the
// delivery rather than encoding it: the family the stream arrived in, what
// the request asked it to land in, and how to ask for the encode instead.
// One sentence for both commands, which differ only in those two: transcode
// names the output's container and has --force, while download names the
// --format the user typed and points at transcode, having no --force.
func keptDeliveryNote(env *appEnv, res *waxtap.Result, target, remedy string) {
	how := "remuxed without re-encoding"
	if verbatimDelivery(res) {
		how = "delivered unchanged"
	}
	env.note(noteSameFormatCopied, "the delivered %s stream is already what %s holds; %s (%s)",
		deliveredFamily(res), target, how, remedy)
}

// verbatimDelivery reports a kept delivery the pipeline handed over as it
// arrived (Result.Unchanged), so no remux ran.
func verbatimDelivery(res *waxtap.Result) bool {
	return res.Unchanged && res.OutputPath != ""
}

// deliveredFamily names the codec family of a result's source, for a note
// that speaks of the delivery rather than of a file on disk. It is a
// function because the transcode command's --format variable shadows the
// format package inside its RunE.
func deliveredFamily(res *waxtap.Result) string {
	return format.CodecFamily(res.SourceFormat.Codec)
}

// multiCodecExt reports whether ext names a container that holds several
// codecs, so the source's own codec decides what the output takes. A
// format-named extension (.flac, .mp3, .opus, .wav, .aiff, .wv, .ape) names
// its format and never reaches the probe here; the pipeline settles what that
// format does once the source is staged, keeping one already in it. .aac and
// .m4a parse as AAC, and listing them here lets an HE-AAC or ALAC source keep
// its codec.
func multiCodecExt(ext string) bool {
	switch ext {
	case "ogg", "oga", "mka", "mkv", "webm", "mp4", "m4a", "m4b", "aac":
		return true
	}
	return false
}

// inferOutputFormat resolves the format an extension-named output takes when
// --format is absent: media.OutputCodecFor on the probed source codec, mapped
// to the public format. kept says the source codec was kept, so the caller
// knows a copy (or the Opus header-gain path) is what will run, and inferred
// says the answer came from a container that holds several codecs rather than
// from an extension that names its own format.
//
// An unprobeable source keeps nothing, which lands on the container's usual
// encoder: the same answer the run gives when the source codec has no place
// in the container.
func inferOutputFormat(ctx context.Context, env *appEnv, source, ext string) (tf waxtap.TranscodeFormat, kept, inferred bool, err error) {
	tf, kept, inferred, _, err = inferOutputFormatProbed(ctx, env, source, ext)
	return tf, kept, inferred, err
}

// inferOutputFormatProbed is inferOutputFormat plus the probe it took, for a
// caller that needs the same facts again: transcode's same-format shortcut
// asks the identical question of the identical file a moment later, and
// reading the headers twice in one run is work nothing needs.
//
// probed is the zero AudioProbe when no probe ran (a format-named extension,
// or a source that is not a local file), which the shortcut treats as "cannot
// confirm a match" exactly as a failed probe.
func inferOutputFormatProbed(ctx context.Context, env *appEnv, source, ext string) (tf waxtap.TranscodeFormat, kept, inferred bool, probed waxtap.AudioProbe, err error) {
	ext = strings.ToLower(strings.TrimPrefix(ext, "."))
	if ext == "" {
		return 0, false, false, probed, usagef("specify --format or an output file with an extension")
	}
	if tf, perr := parseTranscodeFormat(ext); perr == nil && !multiCodecExt(ext) {
		return tf, false, false, probed, nil // a format-named extension names its format
	}
	if isLocalFile(source) {
		if p, perr := env.client.ProbeAudio(ctx, source); perr == nil {
			probed = p
		}
	}
	c, kept, err := media.OutputCodecFor(ext, probed.Codec)
	if err != nil {
		return 0, false, false, probed, usagef("%v; or pass --format (%s)", err, formatChoices(true))
	}
	return formatForCodec(c, ext), kept, true, probed, nil
}

// formatForCodec is transcodeCodec's inverse: the public format that asks for
// codec c. ext picks between PCM's two containers, which share one codec
// family and differ only in the file they are written into.
func formatForCodec(c media.Codec, ext string) waxtap.TranscodeFormat {
	switch c {
	case media.CodecFLAC:
		return waxtap.FormatFLAC
	case media.CodecALAC:
		return waxtap.FormatALAC
	case media.CodecWAV:
		if media.IsAIFFExt(ext) {
			return waxtap.FormatAIFF
		}
		return waxtap.FormatWAV
	case media.CodecAIFF:
		return waxtap.FormatAIFF
	case media.CodecMP3:
		return waxtap.FormatMP3
	case media.CodecAAC:
		return waxtap.FormatAAC
	case media.CodecHEAAC:
		return waxtap.FormatHEAAC
	case media.CodecOpus:
		return waxtap.FormatOpus
	case media.CodecVorbis:
		return waxtap.FormatVorbis
	case media.CodecWavPack:
		return waxtap.FormatWavPack
	case media.CodecAPE:
		return waxtap.FormatAPE
	default:
		return waxtap.FormatCopy
	}
}

// urlSelection builds the audio selector and source policy used when a process
// command is given a URL source. layout sets its preferred native channel
// layout.
func urlSelection(itag int, codec, sourcePolicy string, layout waxtap.ChannelLayout) (waxtap.AudioSelector, waxtap.SourcePolicy, error) {
	sel, err := audioSelector(itag, codec, layout)
	if err != nil {
		return sel, waxtap.SourcePolicy{}, err
	}
	policy, err := parseSourcePolicy(sourcePolicy)
	return sel, policy, err
}

// collisionFor resolves the collision mode from a --collision flag, defaulting to
// fail (these commands name an explicit output, so silent renaming is surprising).
func collisionFor(cmd *cobra.Command, value string) (collisionMode, error) {
	if !cmd.Flags().Changed("collision") {
		return collisionFail, nil
	}
	return parseCollisionMode(value)
}
