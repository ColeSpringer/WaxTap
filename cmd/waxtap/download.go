package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/youtube"
	"github.com/spf13/cobra"
)

// downloadFlags holds every download/process option. The cut/transcode/normalize
// commands reuse the spec-building helpers but expose narrower flag sets.
type downloadFlags struct {
	itag  int
	codec string

	out          string
	dir          string
	template     string
	collisionStr string

	format   string
	bitrate  int
	bitDepth int
	// outFormat is the format an -o name's extension picks when --format is
	// absent (inferOutFormat), set when outFormatSet; outFromContainer says the
	// extension named a container that holds several codecs, so the pipeline
	// keeps the delivery's codec where the container carries it.
	outFormat        waxtap.TranscodeFormat
	outFormatSet     bool
	outFromContainer bool

	channels   string
	downmix    bool
	noFallback bool

	sbCats    string
	ranges    []string
	cutMode   string
	crossfade time.Duration
	sbOnError string

	normalize  bool
	measure    bool
	loudTarget float64
	peakMode   string

	embedThumbnail bool
	embedMetadata  bool
	coverArt       string

	sourcePolicy  string
	archivePath   string
	writeInfoJSON bool

	maxItems         int
	concurrency      int
	maxDownloads     int
	sleepInterval    time.Duration
	maxSleepInterval time.Duration
	listOnly         bool
	continuation     string

	// concurrencyClamped holds the value the user asked for when resolve lowered
	// it to maxConcurrency, and zero otherwise, so the note can be printed on the
	// playlist path where the value is used.
	concurrencyClamped int

	collision        collisionMode        // resolved in RunE
	layout           waxtap.ChannelLayout // resolved in RunE from --channels
	channelsExplicit bool                 // true when a flag or config value requested a layout
	// itagLayoutNote keeps the --itag-overrides---channels note to one per run:
	// it is the same sentence for every item, and OnItem may run concurrently.
	itagLayoutNote sync.Once
	// alacExtNote does the same for the .alac-container note, which fires from
	// the per-item BuildRequest seam where only the run scope exists.
	alacExtNote sync.Once
	// keptNote does the same for the kept-delivery note: --format names one
	// codec for the whole run, so a playlist whose deliveries are already in
	// it would otherwise repeat the sentence per item.
	keptNote sync.Once
	archive  *downloadArchive
	streamW  io.Writer // stdout sink when --out is "-"; nil for a file sink
}

func newDownloadCmd() *cobra.Command {
	df := &downloadFlags{}
	cmd := &cobra.Command{
		Use:   "download <url>",
		Short: "Download audio from a video, playlist, or channel",
		Long: "Download the selected audio stream from a YouTube video, optionally\n" +
			"transcoding, cutting, removing SponsorBlock segments, and normalizing\n" +
			"loudness. A playlist URL, or a channel URL (which resolves to the\n" +
			"channel's uploads feed), is expanded and its entries are downloaded with\n" +
			"bounded parallelism.\n\n" +
			"Use --out for a single exact file, or --dir with --output-template to name\n" +
			"files automatically (the default). Without --format the extension of the\n" +
			"--out name, or a literal one ending --output-template, picks the format, as\n" +
			"on transcode: -o song.mp3 is an MP3, -o song.webm keeps YouTube's Opus\n" +
			"stream untouched, and -o song.m4a writes its AAC as a flat MP4.",
		Args: sponsorblockArgs(cobra.ExactArgs(1), false),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDownload(cmd, df, args[0])
		},
	}
	bindDownloadFlags(cmd, df)
	return cmd
}

func bindDownloadFlags(cmd *cobra.Command, df *downloadFlags) {
	f := cmd.Flags()
	f.IntVar(&df.itag, "itag", 0, "select an exact itag")
	f.StringVar(&df.codec, "codec", "", "select the best source matching a codec (hard filter)")
	f.StringVarP(&df.out, "out", "o", "", "output file path, or - for stdout (single video; without --format the extension picks the format, as on transcode; - is not atomic: a mid-stream failure can leave a truncated stream, and the error/exit code go to stderr)")
	f.StringVarP(&df.dir, "dir", "d", "", "output directory for templated filenames (default: .)")
	f.StringVar(&df.template, "output-template", defaultTemplate, "filename template ({title} {id} {author} {itag} {ext} {index}; {index} numbers playlist items and expands empty for a single video, taking one adjacent -, _, or space with it)")
	bindCollisionFlag(f, &df.collisionStr)
	f.StringVarP(&df.format, "format", "f", "", "output format: "+formatChoices(true)+formatSpellingNote)
	bindBitrateFlag(f, &df.bitrate)
	bindBitDepthFlag(f, &df.bitDepth)
	bindSourceSelectionFlags(f, &df.channels, &df.downmix, &df.noFallback)
	bindSponsorBlockFlag(f, &df.sbCats, "remove SponsorBlock categories (comma-separated; bare flag selects music_offtopic; use sponsorblock to preview)")
	bindCutFlags(f, &df.ranges, &df.cutMode, &df.crossfade, &df.sbOnError)
	f.BoolVar(&df.normalize, "normalize", false, "normalize loudness to --loudness-target (fused into the encode; the default --peak-mode cap is transparent but a loud source can land well short of the target, while --peak-mode limit re-encodes until it reaches it)")
	f.BoolVar(&df.measure, "measure-loudness", false, "measure loudness without altering the audio (still writes the downloaded file)")
	f.Float64Var(&df.loudTarget, "loudness-target", -14, "target integrated loudness (LUFS) for --normalize")
	bindPeakModeFlag(f, &df.peakMode)
	f.BoolVar(&df.embedThumbnail, "embed-thumbnail", false, "embed the YouTube thumbnail as cover art (when the format supports it)")
	f.BoolVar(&df.embedMetadata, "embed-metadata", false, "write tags (title, artist, album, year, copyright, chapters) into the output")
	bindCoverArtFlag(f, &df.coverArt)
	f.StringVar(&df.sourcePolicy, "source-policy", "minimize-loss", "source policy: minimize-loss|best-native|prefer:<codec> (prefer:<codec> is a preference, not a filter)")
	f.StringVar(&df.archivePath, "download-archive", "", "record fetched IDs to this file and skip them on future runs")
	f.BoolVar(&df.writeInfoJSON, "write-info-json", false, "write a <output>.info.json sidecar")
	f.IntVar(&df.maxItems, "max-items", 0, "cap playlist items (0 = all)")
	f.IntVar(&df.concurrency, "concurrency", 0, "parallel playlist downloads (0 uses the default of 2)")
	f.IntVar(&df.maxDownloads, "max-downloads", 0, "maximum download attempts per playlist run (0 = unlimited; skips do not count)")
	f.DurationVar(&df.sleepInterval, "sleep-interval", 0, "minimum delay before each playlist download after the first (e.g. 5s)")
	f.DurationVar(&df.maxSleepInterval, "max-sleep-interval", 0, "maximum randomized delay between playlist downloads (requires --sleep-interval)")
	f.BoolVar(&df.listOnly, "list", false, "list playlist or channel entries without downloading")
	f.StringVar(&df.continuation, "continuation", "", "resume a --list from the continuation an earlier --list --json returned")

	bindConfigFlags(f)
	bindNetworkFlags(f)
	bindSponsorBlockURLFlag(f)
	bindPlayerExtractionFlags(f)
}

func runDownload(cmd *cobra.Command, df *downloadFlags, arg string) error {
	env, err := setup(cmd)
	if err != nil {
		return err
	}
	if err := df.resolve(cmd, env); err != nil {
		return err
	}
	if df.archivePath != "" {
		df.archive, err = openArchive(df.archivePath)
		if err != nil {
			return err
		}
	}

	// Classify the argument before doing network work.
	link, lerr := waxtap.Classify(arg)
	route, err := routeDownload(link, lerr, df.listOnly)
	if err != nil {
		return err
	}
	if route == routePlaylist {
		return runPlaylistDownload(cmd.Context(), env, df, arg)
	}
	if err := rejectChangedFlags(cmd, "is only used with a playlist input",
		"max-items", "concurrency", "max-downloads", "sleep-interval", "max-sleep-interval"); err != nil {
		return err
	}
	// A watch?v=X&list=Y URL downloads only the video; note the dropped playlist.
	noteDroppedPlaylist(env, arg, "pass the playlist URL to download every item, or add --list to enumerate")
	return runSingleDownload(cmd.Context(), env, df, arg)
}

// downloadRoute is the path a download argument takes.
type downloadRoute uint8

const (
	routeSingle   downloadRoute = iota // one video
	routePlaylist                      // a playlist or a channel's uploads, listed or downloaded
)

// routeDownload picks the path for an argument Classify read. A video
// downloads alone, a watch URL's list= dropped; a playlist or channel expands.
// --list ignores the video, a malformed one included, as Enumerate does, so it
// refuses only an input naming no playlist or channel.
func routeDownload(link waxtap.Link, err error, listOnly bool) (downloadRoute, error) {
	if listOnly {
		if link.PlaylistID == "" && link.ChannelID == "" && link.ChannelURL == "" {
			return routeSingle, usagef("--list needs a playlist or channel URL or ID")
		}
		return routePlaylist, nil
	}
	switch {
	case err != nil && link.PlaylistID != "":
		return routeSingle, &videoBesideListError{err: err, playlistID: link.PlaylistID}
	case err != nil:
		return routeSingle, err
	case link.Kind == waxtap.LinkVideo:
		return routeSingle, nil
	default:
		return routePlaylist, nil
	}
}

// videoBesideListError is a malformed video ID in an input that also names a
// playlist, which download once took as the whole playlist. It keeps the
// video's error and carries the list for the hint.
type videoBesideListError struct {
	err        error
	playlistID string
}

func (e *videoBesideListError) Error() string { return e.err.Error() }

func (e *videoBesideListError) Unwrap() error { return e.err }

// maxConcurrency bounds the CLI playlist worker pool. DownloadPlaylist applies
// the same limit for library callers.
const maxConcurrency = 64

// clampConcurrency validates the requested concurrency. It preserves zero so
// each caller can choose its own default, and reports whether the value was
// clamped instead of printing.
//
// The note is the caller's to print, and only where the value is used: resolve
// runs before the argument is classified, so printing here told a single-video
// download that its --concurrency had been clamped moments before rejecting the
// flag as inapplicable.
func clampConcurrency(n int) (clamped int, wasClamped bool, err error) {
	if n < 0 {
		return 0, false, usagef("--concurrency must be non-negative")
	}
	if n > maxConcurrency {
		return maxConcurrency, true, nil
	}
	return n, false, nil
}

// noteConcurrencyClamp prints the clamp note. Call it where the clamped value is
// actually used.
func noteConcurrencyClamp(env *appEnv, requested int) {
	env.note(noteConcurrencyClamped, "--concurrency %d exceeds the maximum of %d; clamping to %d", requested, maxConcurrency, maxConcurrency)
}

// resolve validates download flags and computes values used by every item. It
// runs before network work so invalid requests fail before a playlist starts.
func (df *downloadFlags) resolve(cmd *cobra.Command, env *appEnv) error {
	cfg := env.cfg
	if df.listOnly {
		if err := rejectChangedFlags(cmd, "cannot be used with --list",
			"itag", "codec", "out", "dir", "output-template", "collision",
			"format", "bitrate", "bit-depth", "channels", "downmix", "cut-range", "sponsorblock",
			"cut-mode", "crossfade", "sponsorblock-on-error", "normalize", "measure-loudness",
			"loudness-target", "peak-mode", "source-policy", "no-fallback", "download-archive",
			"write-info-json", "embed-thumbnail", "embed-metadata", "cover-art",
			"concurrency", "max-downloads", "sleep-interval", "max-sleep-interval"); err != nil {
			return err
		}
	}
	// A download run is resumed by its archive; the token belongs to a listing.
	if df.continuation != "" && !df.listOnly {
		return usagef("--continuation requires --list")
	}
	// An explicitly empty path flag (usually an unset shell/env $VAR) would
	// silently fall back to the default location; reject it before that default
	// is applied. --output-template has a non-empty default and validates an
	// empty string, so Changed distinguishes it too.
	if err := rejectEmptyFlags(cmd, "out", "dir", "output-template"); err != nil {
		return err
	}
	if err := validateItag(cmd, df.itag); err != nil {
		return err
	}
	if df.out != "" && df.dir != "" {
		return usagef("--out and --dir are mutually exclusive")
	}
	if df.out != "" && cmd.Flags().Changed("output-template") {
		return usagef("--output-template cannot be used with --out")
	}
	// Map -o - to the stdout writer sink. Reset first so a reused command struct
	// never carries a stale writer. A writer sink has no file path, so reject the
	// flags that need one.
	df.streamW = nil
	if df.out == "-" {
		if df.writeInfoJSON {
			return usagef("--write-info-json cannot be used with -o - (a writer sink has no file path to attach a sidecar to)")
		}
		if cmd.Flags().Changed("collision") {
			return usagef("--collision cannot be used with -o - (stdout is not a file path)")
		}
		// Refuse to flood a terminal with binary audio when the user forgot to
		// redirect; piping or a file redirect is required.
		if isTerminal(env.out) {
			return usagef("refusing to write audio to the terminal; redirect to a file (e.g. > track.opus) or pipe to another command (e.g. | mpv -)")
		}
		df.streamW = env.out
	}
	// Validate every template before network work; the default template passes here.
	if err := validateOutputTemplate(df.template); err != nil {
		return err
	}
	if err := df.inferOutFormat(cmd.Context(), env); err != nil {
		return err
	}
	if _, has, _ := df.transcodeFormat(); !has && cmd.Flags().Changed("bitrate") {
		return usagef("--bitrate requires --format, or an output name with a format's extension")
	}
	if _, has, _ := df.transcodeFormat(); !has && cmd.Flags().Changed("bit-depth") {
		return usagef("--bit-depth requires --format, or an output name with a format's extension")
	}
	// Report these once per run, not once per playlist item.
	if tf, has, terr := df.transcodeFormat(); terr == nil && has {
		if err := noteKnobFlags(env, tf, df.bitrate, df.bitDepth); err != nil {
			return err
		}
	}
	if cmd.Flags().Changed("loudness-target") && !df.normalize {
		return usagef("--loudness-target requires --normalize")
	}
	if cmd.Flags().Changed("peak-mode") && !df.normalize {
		return usagef("--peak-mode requires --normalize")
	}
	// The value itself is parsed by buildProcessSpec at the tail of resolve, the
	// same as --peak-mode and --cut-mode. Only the dependency is checked here,
	// since nothing else reports it.
	if cmd.Flags().Changed("cover-art") && !df.embedThumbnail {
		return usagef("--cover-art requires --embed-thumbnail")
	}
	if err := rejectEmptySponsorBlock(cmd, df.sbCats); err != nil {
		return err
	}
	if cmd.Flags().Changed("sponsorblock-on-error") && df.sbCats == "" {
		return usagef("--sponsorblock-on-error requires --sponsorblock")
	}
	if (cmd.Flags().Changed("cut-mode") || cmd.Flags().Changed("crossfade")) && len(df.ranges) == 0 && df.sbCats == "" {
		return usagef("--cut-mode and --crossfade require --cut-range or --sponsorblock")
	}
	if df.out == "" && df.dir == "" {
		df.dir = "."
	}
	if err := rejectDirIsFile(df.dir); err != nil {
		return err
	}
	// Default to fail so an existing file is never silently overwritten or
	// renamed; an explicit --collision opts into the other behaviors.
	mode := collisionFail
	if cmd.Flags().Changed("collision") {
		m, err := parseCollisionMode(df.collisionStr)
		if err != nil {
			return err
		}
		mode = m
	}
	df.collision = mode

	layout, downmix, err := resolveChannels(cmd, cfg, df.channels, df.downmix)
	if err != nil {
		return err
	}
	df.layout, df.downmix = layout, downmix
	// Track whether the user requested a layout so the CLI can report a mismatch
	// after delivery.
	df.channelsExplicit = cmd.Flags().Changed("channels") || cfg.channels != ""

	// Validate playlist pacing before starting network work.
	if df.sleepInterval < 0 || df.maxSleepInterval < 0 {
		return usagef("--sleep-interval and --max-sleep-interval must be non-negative")
	}
	if df.maxItems < 0 {
		return usagef("--max-items must be non-negative")
	}
	if df.maxDownloads < 0 {
		return usagef("--max-downloads must be non-negative")
	}
	// Preserve zero so the library applies the playlist default. The note is
	// deferred to the playlist path, which is the only caller that uses the value;
	// a single-video input rejects --concurrency outright.
	// Reset first, for the same reason df.streamW is: resolve mutates
	// df.concurrency in place, so a reused command struct would otherwise report
	// a clamp from an earlier run against an already-clamped value.
	df.concurrencyClamped = 0
	n, clamped, err := clampConcurrency(df.concurrency)
	if err != nil {
		return err
	}
	if clamped {
		df.concurrencyClamped = df.concurrency
	}
	df.concurrency = n
	if df.maxSleepInterval > 0 && df.sleepInterval == 0 {
		return usagef("--max-sleep-interval requires --sleep-interval")
	}
	if df.maxSleepInterval > 0 && df.maxSleepInterval < df.sleepInterval {
		return usagef("--max-sleep-interval must be >= --sleep-interval")
	}

	// Validate processing options before extraction or playlist enumeration.
	// buildProcessSpec handles CLI constraints; ValidateProcessSpec enforces the
	// library-level invariants.
	spec, err := df.buildProcessSpec()
	if err != nil {
		return err
	}
	// The checks that read the output (copy-exact's container) need its name:
	// -o gives it now, while a templated name is only known per item, where
	// the download checks it again.
	switch {
	case df.out == "-":
		spec.Output = waxtap.ToWriter(io.Discard)
	case df.out != "":
		spec.Output = waxtap.ToFile(df.out)
	}
	if err := waxtap.ValidateProcessSpec(spec); err != nil {
		return err
	}
	return nil
}

// runPlaylistDownload lists or downloads a playlist.
func runPlaylistDownload(ctx context.Context, env *appEnv, df *downloadFlags, url string) error {
	if df.out != "" {
		return usagef("--out cannot be used with a playlist; use --dir")
	}
	if df.listOnly {
		opts := waxtap.EnumerateOptions{MaxItems: df.maxItems, Enrich: true, Continuation: df.continuation}
		// Listing performs enumeration and enrichment before printing any rows. On
		// an interactive stderr, show a transient status line for those network
		// phases. JSON, quiet, piped stderr, and verbose mode stay untouched.
		var hb *listHeartbeat
		if isTerminal(env.errOut) && !env.jsonMode() && !env.quiet() && !env.cfg.verbose {
			hb = &listHeartbeat{w: env.errOut}
			opts.OnProgress = func(items int) {
				hb.write(fmt.Sprintf("enumerating... %d items", items))
			}
			opts.OnEnrichProgress = func(done, total int) {
				hb.write(fmt.Sprintf("enriching... %d/%d items", done, total))
			}
		}
		pl, err := env.client.Enumerate(ctx, url, opts)
		hb.finish() // safe when hb is nil; ends the transient line before output/error
		if err != nil {
			return err
		}
		return emitPlaylistList(env, pl, df.maxItems, df.continuation != "")
	}

	// Report the clamp here rather than in resolve: this is the only path that
	// uses the value, and --list rejects the flag outright.
	if df.concurrencyClamped > 0 {
		noteConcurrencyClamp(env, df.concurrencyClamped)
	}

	out := &syncWriter{env: env}
	reserver := newPathReserver()
	stamps := newItemStamps()
	// OnItem may run concurrently, so track the actionable-WEB signal atomically and
	// emit the nudge once after the run instead of per item.
	var actionableWeb atomic.Bool
	res, runErr := env.client.DownloadPlaylist(ctx, url, waxtap.PlaylistDownloadOptions{
		MaxItems:         df.maxItems,
		Concurrency:      df.concurrency, // 0 => library uses config/default
		MaxDownloads:     df.maxDownloads,
		SleepInterval:    df.sleepInterval,
		MaxSleepInterval: df.maxSleepInterval,
		BuildRequest: func(rctx context.Context, e waxtap.PlaylistEntry) (waxtap.Request, string, error) {
			req, skip, path, err := resolveItem(rctx, env, df, reserver, e.VideoID, e.Title, e.Author, e.Index+1)
			// Stamp before the item downloads, for the same reason the single-download
			// path does: a cancellation has to tell a file this run committed from one
			// that was already sitting there.
			stamps.record(e.VideoID, path)
			return req, skip, err
		},
		OnItem: func(o waxtap.PlaylistItemOutcome) {
			// Notes are collected per item, not per run. These handlers are
			// concurrent and arrive out of order, and BuildRequest for the next
			// item overlaps this one, so a shared collector would hand item 7's
			// note to whichever record happened to be written next.
			item := env.withScopedNotes()
			// Write sidecars and the archive before the result line.
			if o.Attempted && o.Err == nil && o.Result != nil {
				finishItem(env, item, df, o.Entry.VideoID, o.Result)
				warnChannelLayout(env, item, df, o.Result)
				warnContainerExtMismatch(item, df, o.Result)
				measureNote(item, df, o.Result)
			}
			if webOutcomeActionable(o.Result, o.Err) {
				actionableWeb.Store(true)
			}
			out.emitItem(o.Entry, o.Result, o.SkipReason, o.Err, item.notes.drain())
			// noteKeptItem fires after the record is written, so its note belongs
			// to the run rather than to an item document already gone.
			noteKeptItem(ctx, env, df, stamps, o)
		},
	})
	if res == nil {
		return runErr
	}

	// Enumeration may return a partial listing with item errors. Recorded as
	// notes so the summary document carries the messages and not just its count:
	// the count says entries are missing, the notes say which and why.
	for _, perr := range res.EnumErrors {
		env.note(noteEnumerationError, "playlist enumeration: %v", perr)
	}
	// The player-context nudge fires once if any item capped, fell back, or
	// failed on a WEB path, and it must land before the summary serializes the
	// run's notes; every OnItem has returned by the time DownloadPlaylist did.
	if actionableWeb.Load() {
		nudgePlayerContext(env)
	}
	sumErr := out.emitSummary(playlistSummary{
		total:              res.Enumerated,
		ok:                 res.Downloaded,
		skipped:            res.Skipped,
		buildRequestFailed: res.BuildRequestFailed,
		downloadFailed:     res.DownloadFailed,
		remaining:          res.Remaining,
		enumErrors:         len(res.EnumErrors),
		capReached:         res.CapReached,
		outcomes:           res.Outcomes,
	})
	// JSON mode has already written the item records and summary. Preserve the
	// failure exit code without appending another JSON document.
	err := sumErr
	if runErr != nil {
		err = runErr // the partial-run summary has already been written
	}
	if env.jsonMode() {
		return alreadyRendered(err)
	}
	return err
}

// runSingleDownload downloads one video with a live progress bar.
func runSingleDownload(ctx context.Context, env *appEnv, df *downloadFlags, arg string) (err error) {
	// When streaming to stdout, every status line and JSON document must go to
	// stderr so stdout carries only audio bytes. rep is a copy with out redirected,
	// and one deferred seam keeps any returned error off stdout (the audio sink):
	// render it to stderr and tell main not to write an error document there. This
	// covers every return below, including pre-stream and emit failures.
	rep := env
	if df.streamW != nil {
		se := *env
		se.out = env.errOut
		se.audioStream = true
		rep = &se
		defer func() {
			if err == nil {
				return
			}
			// Reclassify before rendering, or the document says incomplete stream
			// while main exits 130 next to it. reportKeptOutput below can also render,
			// but only for a file output, and this seam only exists for a stdout
			// stream, so the two can never both fire; reportKeptOutput's own guard is
			// what enforces that.
			err = finalError(ctx, err)
			renderError(env.errOut, env.jsonMode(), err)
			err = alreadyRendered(err)
		}()
	}

	req, skipped, outPath, err := resolveItem(ctx, env, df, nil, arg, "", "", 0)
	if err != nil {
		return err
	}
	if skipped != "" {
		// Pathless, which keeps this document byte-identical: resolveItem returns ""
		// on a skip because the path it resolves feeds the cancellation stamp, and
		// stamping a skipped item would let a file that was already sitting there be
		// reported as one this run committed.
		return emitSkip(rep, skipped, "")
	}

	// Stamp the output path before the download so a cancellation can tell a file
	// this run committed from one that was already sitting there. Nothing there is
	// fine, and is the common case.
	before := stampOutputPath(outPath)

	prog := env.newProgress()
	req.Events = prog.handle
	res, err := env.client.Download(ctx, req)
	prog.finish()
	if err != nil {
		noteForcedIOSIncomplete(env, err)
		nudgePlayerContextIfActionable(env, res, err) // res is nil here; err-gated
		return env.reportKeptOutput(ctx, df, outPath, before, err)
	}

	id, _ := youtube.ExtractVideoID(arg) // already validated by resolveItem
	finishItem(env, env, df, id, res)
	// The note helpers run before the result is emitted, because the document
	// carries the notes now: emitting first left every one of them out of it,
	// which is how a container mismatch could be told to a human on stderr and to
	// a script not at all. They only read res, so the order is free to change.
	// The visible consequence is that the human notes print above the result
	// block rather than below it.
	warnChannelLayout(env, env, df, res)
	warnContainerExtMismatch(env, df, res)
	measureNote(env, df, res)
	nudgePlayerContextIfActionable(env, res, nil)
	return emitResult(rep, res)
}

// resolveItem builds a request for one item, or returns a skip reason. Playlist
// callers pass a reserver and fallback metadata; single-video callers pass nil
// and empty fallbacks.
//
// The resolved output path is returned as well: waxtap.Output is opaque, so a
// caller that needs the path (to notice a file a canceled run committed) cannot
// read it back out of the request. It is "" for a stdout stream, which has no path.
func resolveItem(ctx context.Context, env *appEnv, df *downloadFlags, reserve *pathReserver, idOrURL, fallbackTitle, fallbackAuthor string, index int) (waxtap.Request, string, string, error) {
	id, err := youtube.ExtractVideoID(idOrURL)
	if err != nil {
		return waxtap.Request{}, "", "", err
	}
	if df.archive != nil && df.archive.Has(id) {
		return waxtap.Request{}, "archive", "", nil
	}

	// Streaming to stdout has no file path: skip naming and collision handling and
	// pass "-" through (buildRequest routes to the writer sink).
	if df.streamW != nil {
		req, err := df.buildRequest(idOrURL, "-")
		if err != nil {
			return waxtap.Request{}, "", "", err
		}
		return req, "", "", nil
	}

	target := df.out
	if target == "" {
		td, nerr := env.namingData(ctx, idOrURL, df, fallbackTitle, fallbackAuthor, index)
		if nerr != nil {
			return waxtap.Request{}, "", "", nerr
		}
		target = filepath.Join(df.dir, resolveOutputName(df.template, td))
		if err := ensureUnderDir(df.dir, target); err != nil {
			return waxtap.Request{}, "", "", err
		}
	}
	resolved, skip, err := reserve.reserveOr(target, df.collision)
	if err != nil {
		return waxtap.Request{}, "", "", err
	}
	if skip {
		return waxtap.Request{}, "exists", "", nil
	}
	if tf, has, terr := df.transcodeFormat(); terr == nil && has {
		// Once per run, like the itag layout note: this seam runs per item with
		// the run scope (item scopes exist only inside OnItem), the sentence is
		// the same for every item, and repeating it N times on the summary said
		// nothing N-1 of the times.
		df.alacExtNote.Do(func() { warnALACToAlacExt(env, resolved, tf) })
	}

	req, err := df.buildRequest(idOrURL, resolved)
	if err != nil {
		return waxtap.Request{}, "", "", err
	}
	return req, "", resolved, nil
}

// reportKeptOutput names a complete output file a canceled run left behind, and
// returns an already-rendered error so main exits 130 without writing a second
// document.
//
// Detection is by comparing the output path against a stamp taken before the
// download, not by latching a stage event. StageFinalizing means "entering
// finalization", not "committed": it fires before the measure-only move runs, so a
// latch on it plus an os.Stat would report a stale file under --collision overwrite
// as the kept output. Keying on a canceled context plus a file that actually
// changed is site-agnostic and cannot make that mistake.
//
// Only a finished root context qualifies, which today means a signal. Any other
// failure either wrote nothing or already carries its own cause, and a partial file
// cannot reach the output path: every writer stages and commits atomically. It keys
// on ctx.Err() rather than context.Canceled for the same reason finalError does: a
// root deadline, if one is ever wired in, leaves a complete file behind exactly the
// same way and deserves the same note.
// Under --collision auto-number the stamped path is the pre-flight's pick, which
// the publish may renumber past. That opens two small windows, both bounded by
// publish-to-return: a renumbered file this note cannot name, and, in the other
// direction, a concurrent writer's file landing at the stamped path being
// attributed to this run. The alternative is stamping names nothing can know in
// advance, so the gap stands; every other cancellation is covered.
func (env *appEnv) reportKeptOutput(ctx context.Context, df *downloadFlags, outPath string, before outputStamp, err error) error {
	// A stdout stream has no output path, so this and the audio-sink render seam in
	// runSingleDownload can never both fire; no guard is needed for that.
	if outPath == "" || ctx.Err() == nil {
		return err
	}
	kept := changedOutput(outPath, before)
	if kept == nil {
		return err
	}
	// Reclassify first, or the document names the download failure while main exits
	// 130 next to it.
	err = finalError(ctx, err)
	// The note is recorded before the envelope renders, because the envelope IS
	// this failure's document (main sees alreadyRendered and writes nothing): a
	// note recorded after it reaches no document at all, and this note only ever
	// fires on this failure path.
	if df.archive != nil {
		// finishItem never ran, so the file is not recorded and a re-run refetches it.
		// Say so rather than letting the archive look authoritative.
		env.note(noteArchiveNotRecorded, "the run was canceled before post-processing, so %s was not added to the download archive; a re-run will fetch it again", kept.path)
	}
	// Match main's routing exactly, so taking over the rendering does not move the
	// error between streams: JSON to stdout, human-readable to stderr.
	w := env.errOut
	if env.jsonMode() {
		w = env.out
	}
	renderErrorKept(w, env.jsonMode(), err, kept)
	return alreadyRendered(err)
}

// itemStamps records each playlist item's resolved output path and what was at it
// before the item ran. BuildRequest and OnItem both execute on the playlist's
// workers, so it is guarded.
type itemStamps struct {
	mu sync.Mutex
	m  map[string]itemStamp
}

type itemStamp struct {
	path   string
	before outputStamp
}

func newItemStamps() *itemStamps { return &itemStamps{m: make(map[string]itemStamp)} }

// record stamps path for id. An empty path (a skip, or a stdout stream) records
// nothing, so kept reports nothing for it either.
func (s *itemStamps) record(id, path string) {
	if path == "" {
		return
	}
	st := itemStamp{path: path, before: stampOutputPath(path)}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[id] = st
}

// kept reports the file now at id's output path when this run put it there. It
// reads the pre-flight path, so an auto-number publish that renumbered past it
// is invisible here, and a concurrent writer landing on that path inside the
// same window can be misattributed; see reportKeptOutput for why both stand.
func (s *itemStamps) kept(id string) *keptOutput {
	s.mu.Lock()
	st, ok := s.m[id]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	return changedOutput(st.path, st.before)
}

// noteKeptItem names a file a canceled playlist item nevertheless finished. This
// is the playlist half of reportKeptOutput: the item's own result line reports the
// failure but carries no path, so without this the file is invisible. It is also
// not in the archive, and under the default --collision fail a re-run stops on it
// with nothing to explain why.
//
// It only adds a note. Unlike the single-download path there is no rendering to
// take over: the playlist already printed the item, and main renders the run error.
func noteKeptItem(ctx context.Context, env *appEnv, df *downloadFlags, stamps *itemStamps, o waxtap.PlaylistItemOutcome) {
	if !o.Attempted || o.Err == nil || ctx.Err() == nil {
		return
	}
	kept := stamps.kept(o.Entry.VideoID)
	if kept == nil {
		return
	}
	env.note(noteKeptOutput, "the finished file was kept: %s (%d bytes)", displayPath(kept.path), kept.bytes)
	if df.archive != nil {
		env.note(noteArchiveNotRecorded, "%s was not added to the download archive; a re-run will fetch it again", displayPath(kept.path))
	}
}

// finishItem writes the optional sidecar and archive entry after a successful
// download. Errors are reported as warnings.
//
// runEnv carries the run-level note scope and itemEnv the per-item one, for
// the reason warnChannelLayout takes both: the kept-delivery note is one fact
// about the whole run, and a sync.Once against an item scope would hand it to
// whichever item fired first and to no other.
func finishItem(runEnv, itemEnv *appEnv, df *downloadFlags, id string, res *waxtap.Result) {
	// The pipeline kept the delivery: it was already in the codec --format,
	// or the -o name's extension, asked for. download has no --force, so the
	// remedy names the command that does.
	if df.keptFormatDelivery(res) {
		target := "--format " + df.format
		if df.format == "" {
			target = keptTarget(res.OutputPath, "")
		}
		df.keptNote.Do(func() {
			keptDeliveryNote(runEnv, res, target, "transcode --force re-encodes")
		})
	}
	if df.writeInfoJSON && res.OutputPath != "" {
		if werr := writeInfoSidecar(res.OutputPath, res); werr != nil {
			itemEnv.note(noteSidecarWriteFailed, "could not write info sidecar: %v", werr)
		}
	}
	if df.archive != nil {
		if aerr := df.archive.Add(id); aerr != nil {
			// The same code the kept-output paths use: whatever the cause, the
			// consumer's question is "is this file in the archive", and here it
			// is not.
			itemEnv.note(noteArchiveNotRecorded, "could not update download archive: %v; a re-run will fetch %s again", aerr, displayPath(res.OutputPath))
		}
	}
}

// keptFormatDelivery reports a run whose named format the pipeline kept: the
// delivery was already in it, so the packets moved into the output container
// and nothing was encoded. The note that says so and the measure-only note
// that must not contradict it both read this. A delivery handed over as it
// arrived (its own container named) is no such remux: it is the plain
// download it looks like, and says nothing.
func (df *downloadFlags) keptFormatDelivery(res *waxtap.Result) bool {
	tf, named, err := df.transcodeFormat()
	return err == nil && named && tf != waxtap.FormatCopy && keptDelivery(res) && !verbatimDelivery(res)
}

// warnChannelLayout reports when the delivered audio does not satisfy an
// explicitly requested layout. LayoutAny and unknown channel counts do not
// produce a warning.
//
// An exact --itag is still reported, with the reason: format.Select's itag
// branch deliberately ignores the layout, so --channels never affected the
// selection. That is documented behavior rather than an error, so it is a note
// and not an exit-2 rejection.
// runEnv carries the run-level note scope and itemEnv the per-item one; a
// single download passes the same env twice. The split exists because the two
// notes have different owners: the itag note is one fact about the whole run
// (its sync.Once would otherwise land it on whichever item's record happened to
// fire first, and on no other), while the mismatch note describes the item at
// hand.
func warnChannelLayout(runEnv, itemEnv *appEnv, df *downloadFlags, res *waxtap.Result) {
	if !df.channelsExplicit || df.layout == waxtap.LayoutAny {
		return
	}
	delivered := res.OutputFormat.Channels
	if delivered <= 0 {
		// Transcoded results do not record an output channel count. Use the source
		// count, adjusted for an applied downmix.
		delivered = res.SourceFormat.Channels
		if target := df.layout.ChannelCount(); df.downmix && target > 0 && delivered > target {
			delivered = target
		}
	}
	if delivered <= 0 || df.layout.Matches(delivered) {
		return
	}
	if df.itag > 0 {
		// The itag fixes the encoding, so every item of a playlist run reports the
		// same thing. Say it once, the way --bitrate and --bit-depth do.
		df.itagLayoutNote.Do(func() {
			runEnv.note(noteChannelsIgnored, "--itag names an exact encoding, so --channels did not affect selection; requested %s, delivered %s",
				df.layout, channelCountLabel(delivered))
		})
		return
	}
	itemEnv.note(noteChannelsUnavailable, "requested %s; delivered %s", df.layout, channelCountLabel(delivered))
}

// warnContainerExtMismatch reports when a keep-source download uses an output
// extension that names a different container: since an -o extension WaxTap
// reads as a format picks it (inferOutFormat), only a name it reads as no
// format. A transcode or remux muxes into the requested container and cannot
// produce this mismatch.
func warnContainerExtMismatch(env *appEnv, df *downloadFlags, res *waxtap.Result) {
	if _, has, _ := df.transcodeFormat(); has {
		return // a --format (copy/transcode) muxes to the named container
	}
	// Only keep-source delivery writes the stream bytes without remuxing.
	if res.Transcoded || res.CutApplied || res.SponsorBlockApplied || res.LoudnessApplied {
		return
	}
	if res.OutputPath == "" || res.SourceFormat.Extension == "" {
		return
	}
	outExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(res.OutputPath), "."))
	srcExt := strings.ToLower(res.SourceFormat.Extension)
	// A cover-art embed remuxes a source whose container cannot hold a picture
	// into its codec's own, and the result reports the container the file is
	// really in. That is a remux the run made, not a mismatch to warn about,
	// and the user is told what happened rather than left to infer it from an
	// extension that no longer matches the source's.
	if (df.embedThumbnail || df.embedMetadata) && res.OutputFormat.Extension != "" &&
		!strings.EqualFold(res.OutputFormat.Extension, srcExt) {
		env.note(noteCoverArtRemuxed, "the %s source was remuxed to %s so the cover art could be embedded; the packets are unchanged",
			srcExt, containerLabel(res.OutputFormat.Extension))
		return
	}
	if outExt == "" || sameContainer(outExt, srcExt) {
		return
	}
	env.note(noteContainerExtMismatch, "output path uses .%s, but the source container is .%s; bytes were not re-encoded (rename to .%s or pass --format to convert)", outExt, srcExt, srcExt)
}

// containerLabel names a container for a note, by the family rather than the
// extension: an .opus and an .ogg are both Ogg files.
func containerLabel(ext string) string {
	switch strings.ToLower(ext) {
	case "opus", "ogg", "oga":
		return "Ogg"
	case "mka", "mkv", "webm":
		return "Matroska"
	case "m4a", "mp4", "m4b":
		return "MP4"
	default:
		return "." + strings.ToLower(ext)
	}
}

// sameContainer reports whether two file extensions name the same media
// container. Both .m4a and .mp4 use the ISO base media file format.
func sameContainer(a, b string) bool {
	if a == b {
		return true
	}
	mp4 := func(e string) bool { return e == "m4a" || e == "mp4" }
	return mp4(a) && mp4(b)
}

// channelCountLabel names mono and stereo and renders other layouts as a channel
// count.
func channelCountLabel(ch int) string {
	switch ch {
	case 1:
		return "mono (1ch)"
	case 2:
		return "stereo (2ch)"
	default:
		return fmt.Sprintf("%dch", ch)
	}
}

// measureNote reports the output path for a measure-only run. Processing
// operations suppress the note because the output is no longer an unaltered copy.
//
// So does a named format the pipeline kept: the packets are the delivery's,
// but the file around them is not, and the kept-delivery note says that in
// the same run. Two notes calling one file an unaltered copy and a remux
// would leave the reader to pick.
func measureNote(env *appEnv, df *downloadFlags, res *waxtap.Result) {
	if df.keptFormatDelivery(res) {
		return
	}
	if measureOnly(res) && res.OutputPath != "" {
		env.note(noteUnalteredCopy, "wrote unaltered copy to %s", displayPath(res.OutputPath))
	}
}

// nudgePlayerContextIfActionable prints the player-context note only when the
// run hit a WEB cap, fallback, or failure a player context could have helped. A
// clean delivery stays silent.
func nudgePlayerContextIfActionable(env *appEnv, res *waxtap.Result, err error) {
	if msg, ok := playerContextNote(env.cfg); ok && webOutcomeActionable(res, err) {
		env.note(noteWebSources, "%s", msg)
	}
}

// webOutcomeActionable reports whether a download outcome shows a WEB-specific
// failure a player context could address. A failed Download returns a nil
// Result, so the err checks carry that case. A success counts only when it
// came through the watch page after the WEB player request failed, so the
// default chain settling on VISIONOS stays silent. The note it gates runs only
// without a configured context, so the context's own retry and fallback
// warnings never reach it. Plain IO/disk/network errors are not WEB-relevant.
func webOutcomeActionable(res *waxtap.Result, err error) bool {
	if res != nil {
		for _, w := range res.Warnings {
			if w.Code == waxtap.WarnWatchPageNoToken {
				// A delivery that worked, but through the watch page: the
				// player request failed and the token was never tried, which
				// a context's handoff does not depend on.
				return true
			}
		}
	}
	// An availability verdict is not something a player context would change,
	// whichever provider relayed it.
	if exitCodeFor(err) == 3 {
		return false
	}
	// SponsorBlock is a ProviderError too, but a player context would not have
	// changed anything it does; the nudge is for delivery-side providers.
	return errors.Is(err, waxtap.ErrIncompleteStream) ||
		errors.Is(err, waxtap.ErrExtractionFailed) ||
		errors.Is(err, waxtap.ErrNeedsPOToken) ||
		(isProviderError(err) && !isSponsorBlockProvider(err))
}

// buildRequest assembles a Download request for url delivering to outPath.
func (df *downloadFlags) buildRequest(url, outPath string) (waxtap.Request, error) {
	sel, err := audioSelector(df.itag, df.codec, df.layout)
	if err != nil {
		return waxtap.Request{}, err
	}
	policy, err := parseSourcePolicy(df.sourcePolicy)
	if err != nil {
		return waxtap.Request{}, err
	}
	spec, err := df.buildProcessSpec()
	if err != nil {
		return waxtap.Request{}, err
	}
	if df.streamW != nil {
		spec.Output = waxtap.ToWriter(df.streamW)
	} else {
		spec.Output = outputFor(outPath, df.collision)
	}
	// Publish date, chapters, the credit, and the page's Music card come only
	// from the watch-page pass, and both --embed-metadata and --write-info-json
	// promise them.
	return waxtap.Request{
		URL:          url,
		Audio:        sel,
		SourcePolicy: policy,
		NoFallback:   df.noFallback,
		FullMetadata: df.embedMetadata || df.writeInfoJSON,
		ProcessSpec:  spec,
	}, nil
}

// buildProcessSpec builds the shared ProcessSpec (transcode/cut/loudness) from
// the flags, without an Output.
func (df *downloadFlags) buildProcessSpec() (waxtap.ProcessSpec, error) {
	specLayout, specDownmix := downmixFields(df.layout, df.downmix)
	spec := waxtap.ProcessSpec{
		Channels:        specLayout,
		Downmix:         specDownmix,
		IncludeMetadata: df.writeInfoJSON,
		EmbedThumbnail:  df.embedThumbnail,
		EmbedMetadata:   df.embedMetadata,
	}
	cover, err := parseCoverArt(df.coverArt)
	if err != nil {
		return spec, err
	}
	spec.CoverArt = cover
	tf, hasTranscode, err := df.transcodeFormat()
	if err != nil {
		return spec, err
	}
	if hasTranscode {
		spec.Transcode = &waxtap.TranscodeSpec{Format: tf, Bitrate: df.bitrate, BitDepth: df.bitDepth,
			FromContainer: df.format == "" && df.outFromContainer}
	}
	cut, err := df.buildCutSpec()
	if err != nil {
		return spec, err
	}
	spec.Cut = cut
	loud, err := df.buildLoudnessSpec()
	if err != nil {
		return spec, err
	}
	// Loudness normalization is a filter, so it needs a real encode target.
	if loud != nil && loud.Mode == waxtap.LoudnessApply && (!hasTranscode || tf == waxtap.FormatCopy) {
		return spec, usagef("--normalize re-encodes; add --format <format> (e.g. flac), not copy")
	}
	spec.Loudness = loud
	return spec, nil
}

// transcodeFormat returns the requested format and whether one was set:
// --format, or without it the format an -o name's extension picks.
func (df *downloadFlags) transcodeFormat() (waxtap.TranscodeFormat, bool, error) {
	if df.format == "" {
		return df.outFormat, df.outFormatSet, nil
	}
	f, err := parseTranscodeFormat(df.format)
	return f, err == nil, err
}

// inferOutFormat reads the format an -o name's extension (or an
// --output-template's literal one) picks when --format is absent, as
// transcode does: a format-named extension (.mp3, .flac, .opus)
// names that format, and a container that holds several codecs (.m4a, .webm,
// .mka, .ogg) keeps the delivery's codec where it carries it and otherwise
// runs its usual encoder. A name in the delivery's own container stays the
// untouched stream (the pipeline delivers a kept input as it arrived). An
// extensionless name, stdout, and a name WaxTap reads as no format keep the
// source as delivered; a name for a format WaxTap only reads is refused, as
// transcode refuses it.
func (df *downloadFlags) inferOutFormat(ctx context.Context, env *appEnv) error {
	df.outFormat, df.outFormatSet, df.outFromContainer = 0, false, false
	// An --output-template that ends in a literal extension names every file
	// as -o names one; one that ends in {ext} follows the format instead.
	name := df.out
	if name == "" && !strings.Contains(filepath.Ext(df.template), "{") {
		name = df.template
	}
	if df.format != "" || name == "" || name == "-" {
		return nil
	}
	// A copy cut keeps the codec by definition, and the name only says which
	// container its packets go into, as on cut: a format would contradict it.
	if mode, err := parseCutMode(df.cutMode); err == nil && (mode == waxtap.CutCopy || mode == waxtap.CutCopyExact) {
		return nil
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	if ext == "" {
		return nil
	}
	if name, decodeOnly := media.DecodeOnlyContainer(ext); decodeOnly {
		return usagef("cannot write a .%s file: WaxTap reads %s but does not write it; name the output for a format it writes, or pass --format", ext, name)
	}
	// The source is a URL, so nothing is probed: the pipeline settles the
	// container's choice once the delivery is staged.
	tf, kept, inferred, err := inferOutputFormat(ctx, env, "", ext)
	if err != nil {
		return nil // a name WaxTap reads as no format is just a name
	}
	df.outFormat, df.outFormatSet, df.outFromContainer = tf, true, inferred && !kept
	return nil
}

// buildCutSpec builds a CutSpec from explicit ranges and/or --sponsorblock.
// sbSet reports whether the SponsorBlock flag was present (so the bare form, which
// yields the default category, still enables SponsorBlock).
func (df *downloadFlags) buildCutSpec() (*waxtap.CutSpec, error) {
	// Parse every shared cut flag before extraction, even when there is nothing to
	// cut.
	ranges, mode, pol, err := parseCutInputs(df.ranges, df.cutMode, df.sbOnError, df.crossfade)
	if err != nil {
		return nil, err
	}
	sbSet := df.sbCats != ""
	if len(ranges) == 0 && !sbSet {
		return nil, nil
	}
	cs := &waxtap.CutSpec{Ranges: ranges, Mode: mode, Crossfade: df.crossfade}
	if sbSet {
		cats, err := parseCategories(df.sbCats)
		if err != nil {
			return nil, err
		}
		cs.SponsorBlock = cats
		cs.OnError = pol
	}
	return cs, nil
}

func (df *downloadFlags) buildLoudnessSpec() (*waxtap.LoudnessSpec, error) {
	pm, err := parsePeakMode(df.peakMode)
	if err != nil {
		return nil, err
	}
	switch {
	case df.normalize && df.measure:
		return nil, usagef("--normalize and --measure-loudness are mutually exclusive")
	case df.normalize:
		return &waxtap.LoudnessSpec{Mode: waxtap.LoudnessApply, Target: df.loudTarget, PeakMode: pm}, nil
	case df.measure:
		// Carry the target so a measure-only JSON result does not report zero.
		return &waxtap.LoudnessSpec{Mode: waxtap.LoudnessMeasureOnly, Target: df.loudTarget}, nil
	default:
		return nil, nil
	}
}

// pathReserver hands out output paths for concurrent playlist downloads. It
// tracks paths already chosen in this run as well as paths present on disk.
type pathReserver struct {
	mu      sync.Mutex
	claimed map[string]bool
}

func newPathReserver() *pathReserver { return &pathReserver{claimed: map[string]bool{}} }

// reserveOr resolves a collision and claims the chosen path. A nil reserver (the
// single-video path, which has no concurrency) falls back to plain
// resolveCollision.
func (r *pathReserver) reserveOr(path string, mode collisionMode) (string, bool, error) {
	if r == nil {
		return resolveCollision(path, mode)
	}
	// resolveCollision's lexical guard, for the concurrent path: the directory a
	// trailing separator names usually does not exist yet, so the stat below sees
	// nothing wrong with it.
	if err := rejectTrailingSeparator(path); err != nil {
		return "", false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	// Use one stat for both the directory guard and the first collision check,
	// matching resolveCollision's handling of the candidate path.
	exists, isDir := statOutputPath(path)
	if isDir {
		return "", false, dirOutputError(path)
	}
	taken := func(p string) bool { return r.claimed[p] || pathExists(p) }
	if !r.claimed[path] && !exists {
		r.claimed[path] = true
		return path, false, nil
	}
	switch mode {
	case collisionOverwrite:
		r.claimed[path] = true
		return path, false, nil
	case collisionSkip:
		return path, true, nil
	case collisionAutoNumber:
		next, err := nextAvailableFunc(path, taken)
		if err != nil {
			return "", false, err
		}
		r.claimed[next] = true
		return next, false, nil
	default: // collisionFail
		return "", false, usagef("output file already exists: %s (set --collision to auto-number, overwrite, or skip)", path)
	}
}

// namingData gathers the template fields for a download. It fetches InfoBasic only
// when needed: when the title is unknown (single video), the output extension
// depends on the source (a copy/keep download), or the template references a
// lookup-only field such as {itag}. It reads under the download's own
// --no-fallback.
func (env *appEnv) namingData(ctx context.Context, url string, df *downloadFlags, title, author string, index int) (templateData, error) {
	id, err := youtube.ExtractVideoID(url)
	if err != nil {
		return templateData{}, err
	}
	td := templateData{ID: id, Title: title, Author: author, Index: index, Ext: "webm"}

	tf, hasTranscode, terr := df.transcodeFormat()
	if terr != nil {
		return td, terr
	}
	extKnown := hasTranscode && tf != waxtap.FormatCopy
	if extKnown {
		td.Ext = transcodeExt(tf)
	}

	// {itag} comes from the Info lookup below, and so does an {author} the
	// listing did not name.
	needAuthor := td.Author == "" && strings.Contains(df.template, "{author}")
	needLookup := needAuthor || strings.Contains(df.template, "{itag}")
	if td.Title != "" && extKnown && !needLookup {
		return td, nil // all requested template fields are already known
	}

	sel, err := audioSelector(df.itag, df.codec, df.layout)
	if err != nil {
		return td, err
	}
	policy, err := parseSourcePolicy(df.sourcePolicy)
	if err != nil {
		return td, err
	}
	// A listing names the channel YouTube credits, which for a video on its own
	// only the watch page does.
	needCredit := needAuthor && !df.noFallback
	var ropts []waxtap.ReadOption
	if needCredit {
		ropts = append(ropts, waxtap.WithFullMetadata())
	}
	if df.noFallback {
		ropts = append(ropts, waxtap.WithNoFallback())
	}
	info, err := env.client.InfoResult(ctx, url, waxtap.InfoBasic, ropts...)
	if err != nil {
		return td, err
	}
	video := info.Video
	if td.Title == "" {
		td.Title = video.Title
	}
	if td.Author == "" {
		td.Author = cmp.Or(video.Credit.Author, video.Author)
	}
	if needCredit && !info.FullMetadata {
		env.note(noteCreditUnchecked, "the watch page of %s could not be read, so {author} is the uploader, %s; a run that reads it may name the file for another channel", id, video.Author)
	}
	if idx, serr := sel.Select(video.Formats, policy, waxtap.Target{}); serr == nil {
		td.Itag = video.Formats[idx].Itag
		if !extKnown {
			if e := video.Formats[idx].Extension; e != "" {
				td.Ext = e
			}
			if df.embedThumbnail {
				// WebM carries tags but not cover art, so name a keep-source Opus/Vorbis
				// download for its cover-capable Ogg container; the embed post-pass
				// remuxes it to match.
				td.Ext = coverContainerExt(td.Ext, video.Formats[idx].Codec)
			}
		}
	}
	return td, nil
}

// coverContainerExt maps a keep-source container extension to a cover-art-capable
// one when the source is WebM (which cannot hold a picture): Opus-in-WebM becomes
// .opus and Vorbis-in-WebM becomes .ogg. Every other extension is returned as is.
func coverContainerExt(ext, codec string) string {
	if strings.ToLower(ext) != "webm" {
		return ext
	}
	c := strings.ToLower(codec)
	switch {
	case strings.Contains(c, "opus"):
		return "opus"
	case strings.Contains(c, "vorbis"):
		return "ogg"
	}
	return ext
}
