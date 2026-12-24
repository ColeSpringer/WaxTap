package waxtap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/internal/pipeline"
)

// warningDetail returns the detail of the first warning carrying code, or "".
func warningDetail(res *Result, code WarningCode) string {
	return warningIn(res.Warnings, code)
}

// warningIn returns the detail of the first warning in ws carrying code, or
// "", for a result type that is not a *Result.
func warningIn(ws []Warning, code WarningCode) string {
	for _, w := range ws {
		if w.Code == code {
			return w.Detail
		}
	}
	return ""
}

// damagedFixture writes a fixture in the given format and returns the intact
// path and a truncated copy of it: the first 60% of the bytes, so 1.2 s of
// its 3 s are gone.
func damagedFixture(t *testing.T, dir, name string, format TranscodeFormat) (intact, truncated string) {
	t.Helper()
	return truncatedFixture(t, dir, name, format, 60)
}

// clippedFixture is damagedFixture with only the last 6% of the bytes gone:
// a file cut short by a fraction of a second, which is damage an album takes
// and warns about, under the half second it refuses a track over.
func clippedFixture(t *testing.T, dir, name string, format TranscodeFormat) (intact, truncated string) {
	t.Helper()
	return truncatedFixture(t, dir, name, format, 94)
}

// truncatedFixture writes a 3 s fixture in the given format and returns the
// intact path and a copy holding the first keep percent of its bytes.
func truncatedFixture(t *testing.T, dir, name string, format TranscodeFormat, keep int) (intact, truncated string) {
	t.Helper()
	ctx := context.Background()
	wav := filepath.Join(dir, name+"-src.wav")
	if err := os.WriteFile(wav, mediatest.SineWAV(3, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	intact = filepath.Join(dir, name)
	if _, err := newOfflineClient(t).Process(ctx, ProcessRequest{
		Input:       wav,
		ProcessSpec: ProcessSpec{Output: ToFile(intact), Transcode: &TranscodeSpec{Format: format}},
	}); err != nil {
		t.Fatalf("fixture transcode: %v", err)
	}
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	truncated = filepath.Join(dir, "cut-"+name)
	if err := os.WriteFile(truncated, whole[:len(whole)*keep/100], 0o644); err != nil {
		t.Fatal(err)
	}
	return intact, truncated
}

// A damaged local input is transcoded from the part that reads, which is the
// right thing to do and the wrong thing to do silently: the run stays exit 0
// and reports the damage as a warning.
func TestProcessWarnsInputDamage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		format TranscodeFormat
		ext    string
		detail string // wording each container uses for the damage it tolerated
		// counted says the header declares a length the file falls short of,
		// so the engine counts what is missing and the warning leads with it.
		counted bool
	}{
		{"wav", FormatWAV, ".wav", "clamped", true},
		{"flac", FormatFLAC, ".flac", "STREAMINFO declares", true},
		// The frame-indexed payloads walk lazily: their probe reads the headers
		// clean, and the truncated frame is found by the read that reaches it,
		// which the write reports and the warning carries. Both word it the same
		// way now that ADTS drops a final frame whose declared span runs past
		// the data end instead of indexing it, which is what MP3's walker always
		// did. The MP3 has a Xing count to fall short of; ADTS declares no
		// length, so there is nothing to count the loss against.
		{"mp3", FormatMP3, ".mp3", "truncated final frame", true},
		{"aac", FormatAAC, ".aac", "truncated final frame", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			intact, truncated := damagedFixture(t, dir, "in"+tc.ext, tc.format)

			clean, err := newOfflineClient(t).Process(ctx, ProcessRequest{
				Input:       intact,
				ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "clean.wav")), Transcode: &TranscodeSpec{Format: FormatWAV}},
			})
			if err != nil {
				t.Fatalf("Process on the intact fixture: %v", err)
			}
			if hasWarning(clean, WarnInputDamage) {
				t.Errorf("an undamaged input warned: %+v", clean.Warnings)
			}

			res, err := newOfflineClient(t).Process(ctx, ProcessRequest{
				Input:       truncated,
				ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "out.wav")), Transcode: &TranscodeSpec{Format: FormatWAV}},
			})
			if err != nil {
				t.Fatalf("Process on the damaged fixture: %v, want the readable part delivered", err)
			}
			detail := warningDetail(res, WarnInputDamage)
			if detail == "" {
				t.Fatalf("no %s warning on a truncated input; warnings = %+v", WarnInputDamage, res.Warnings)
			}
			if !strings.Contains(detail, tc.detail) {
				t.Errorf("detail = %q, want it to carry the parser's own note (%q)", detail, tc.detail)
			}
			if !strings.HasPrefix(detail, "the input is damaged: ") {
				t.Errorf("detail = %q, want the verdict to lead now that the list holds damage alone", detail)
			}
			// The engine's count of the missing audio comes first, in seconds,
			// ahead of the findings that explain it. It is the whole account
			// of the shortfall, so the short-decode note has nothing to add,
			// even for the MP3 whose probe still declared the full length.
			const counted = "the input is damaged: the audio ends "
			if got := strings.HasPrefix(detail, counted) && strings.Contains(detail, "short of the length its source declares"); got != tc.counted {
				t.Errorf("detail = %q, want the count of what the file is short by leading: %v", detail, tc.counted)
			}
			if strings.Contains(detail, "did not read") {
				t.Errorf("detail = %q, want no short-decode note beside the engine's own count", detail)
			}
			if hasWarning(res, WarnInputNote) {
				t.Errorf("a truncated input raised the not-damage note: %+v", res.Warnings)
			}
		})
	}
}

// A measure-only run reads the whole input too, so the damage a lazy walker
// leaves for the read reaches the warning with no output written: a truncated
// ADTS stream declares no length, so nothing else would say it was short.
func TestMeasureOnlyWarnsReadDamage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	_, truncated := damagedFixture(t, dir, "in.aac", FormatAAC)
	res, err := newOfflineClient(t).Process(ctx, ProcessRequest{
		Input:       truncated,
		ProcessSpec: ProcessSpec{Loudness: &LoudnessSpec{Mode: LoudnessMeasureOnly}},
	})
	if err != nil {
		t.Fatalf("measure: %v", err)
	}
	detail := warningDetail(res, WarnInputDamage)
	if !strings.HasPrefix(detail, "the input is damaged: ") || !strings.Contains(detail, "truncated") {
		t.Errorf("measure-only damage = %q, want the verdict and the torn frame the read found", detail)
	}
}

// Measure is Process with a measure-only spec, and it reports what that
// read found: a truncated payload the probe reads clean reaches the caller
// as input-damage, and a whole file reports nothing.
func TestMeasureReportsInputDamage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// "m.aac", not "m": damagedFixture writes the file under the name
	// verbatim, and an extensionless AAC lands in flat MP4, which declares
	// its length and does not have the probes-clean, read-finds-damage
	// shape ADTS has (TestMeasureOnlyWarnsReadDamage uses "in.aac").
	whole, truncated := damagedFixture(t, dir, "m.aac", FormatAAC)
	c := newOfflineClient(t)
	res, err := c.Measure(context.Background(), truncated)
	if err != nil {
		t.Fatal(err)
	}
	if res.Loudness.IntegratedLUFS == 0 {
		t.Errorf("no measurement came back: %+v", res.Loudness)
	}
	if d := warningIn(res.Warnings, WarnInputDamage); !strings.HasPrefix(d, "the input is damaged: ") {
		t.Errorf("input-damage detail = %q, want the damage the read found", d)
	}
	clean, err := c.Measure(context.Background(), whole)
	if err != nil {
		t.Fatal(err)
	}
	if len(clean.Warnings) != 0 {
		t.Errorf("a whole file reports %v, want nothing", clean.Warnings)
	}
}

// The dropped trim reaches the caller as gapless-dropped, once, naming the
// container and the samples; a copy into a container that carries the trim
// raises nothing.
func TestProcessWarnsGaplessDroppedOnACopyIntoADTS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	wav := filepath.Join(dir, "src.wav")
	if err := os.WriteFile(wav, mediatest.SineWAV(3, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	// An AAC in progressive MP4, the way damagedFixture writes its formats
	// through the offline client; its edit list states the encoder delay.
	src := filepath.Join(dir, "src.m4a")
	if _, err := c.Process(ctx, ProcessRequest{Input: wav,
		ProcessSpec: ProcessSpec{Output: ToFile(src), Transcode: &TranscodeSpec{Format: FormatAAC}}}); err != nil {
		t.Fatal(err)
	}
	copyTo := func(out string) *Result {
		t.Helper()
		res, err := c.Process(ctx, ProcessRequest{Input: src,
			ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, out)), Transcode: &TranscodeSpec{Format: FormatCopy}}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if d := warningDetail(copyTo("out.aac"), WarnGaplessDropped); !strings.Contains(d, ".aac") || !strings.Contains(d, "encoder delay") {
		t.Errorf("gapless-dropped detail = %q, want the container and the samples named", d)
	}
	if d := warningDetail(copyTo("out.m4a"), WarnGaplessDropped); d != "" {
		t.Errorf("a copy into .m4a warns %q, want nothing", d)
	}
}

// A cut of several spans reads the one source through a timeline, which names
// each span's findings after its member; the warning carries the source's own
// words once, with no member index, whatever the engine's prefix looks like.
// The damage is junk spliced into the middle of an MP3: the frame walk is
// lazy, so the probe passes the file clean and the resync is found by the
// read, and every frame is still there, so no span outruns the file.
func TestCutWarningsCarryNoMemberPrefix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	intact, _ := damagedFixture(t, dir, "in.mp3", FormatMP3)
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	mid := len(whole) / 2
	spliced := filepath.Join(dir, "spliced.mp3")
	if err := os.WriteFile(spliced, slices.Concat(whole[:mid], make([]byte, 300), whole[mid:]), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := newOfflineClient(t).Process(ctx, ProcessRequest{
		Input: spliced,
		ProcessSpec: ProcessSpec{
			Output:    ToFile(filepath.Join(dir, "cut.wav")),
			Transcode: &TranscodeSpec{Format: FormatWAV},
			Cut: &CutSpec{Ranges: []TimeRange{
				{Start: 100 * time.Millisecond, End: 200 * time.Millisecond},
				{Start: 350 * time.Millisecond, End: 450 * time.Millisecond},
			}},
		},
	})
	if err != nil {
		t.Fatalf("cut: %v", err)
	}
	detail := warningDetail(res, WarnInputDamage)
	if detail == "" {
		t.Fatalf("no %s warning on a spliced input; warnings = %+v", WarnInputDamage, res.Warnings)
	}
	if !strings.HasPrefix(detail, "the input is damaged: ") || strings.Contains(detail, "member ") {
		t.Errorf("detail = %q, want the verdict then the engine's finding, with no member index", detail)
	}
	finding := strings.TrimPrefix(detail, "the input is damaged: ")
	if first, _, _ := strings.Cut(finding, ";"); strings.Count(finding, first) != 1 {
		t.Errorf("detail = %q, want each finding once across the spans", detail)
	}
}

// A clipped sample on a source whose decode stays in range is the gain's
// doing, so it warns; on a transform codec the decoder's own overshoot makes
// the count meaningless, so it does not.
func TestDecodeOvershootsGatesClipping(t *testing.T) {
	for codec, want := range map[string]bool{
		"opus": true, "mp3": true, "aac": true, "wma": true, "wmapro": true, "musepack": true,
		"alaw": false, "mulaw": false, "ima-adpcm": false, "ms-adpcm": false, "flac": false, "wmalossless": false, "pcm": false,
	} {
		if got := decodeOvershoots(codec); got != want {
			t.Errorf("decodeOvershoots(%q) = %v, want %v", codec, got, want)
		}
	}
	levels := media.Levels{ClippedSamples: 3, Samples: 8000, Channels: 1, Quantized: true}
	for codec, warns := range map[string]bool{"alaw": true, "flac": true, "opus": false} {
		em := newEmitter(nil, "")
		warnOutputClipping(em, nil, pipeline.Result{SourceCodec: codec, Levels: levels})
		if got := len(em.collected()) == 1; got != warns {
			t.Errorf("%s source with clipped samples warned = %v, want %v", codec, got, warns)
		}
	}
}

// The engine's damage and its remarks on a well-formed input go out under
// different codes: the damage with its verdict, the remarks verbatim.
func TestInputRemarksSplitDamageFromNotes(t *testing.T) {
	em := newEmitter(nil, "")
	warnInputDamage(em, pipeline.Result{
		SourceWarnings: []string{"data chunk clamped to the file"},
		SourceNotes:    []string{"no ftyp box", "ignoring a video track"},
	})
	got := em.collected()
	if len(got) != 2 {
		t.Fatalf("warnings = %+v, want one damage and one note", got)
	}
	if got[0].Code != WarnInputDamage || got[0].Detail != "the input is damaged: data chunk clamped to the file" {
		t.Errorf("damage = %+v, want the verdict then the note", got[0])
	}
	if got[1].Code != WarnInputNote || got[1].Detail != "no ftyp box; ignoring a video track" {
		t.Errorf("note = %+v, want the remarks verbatim under input-note", got[1])
	}
	if em := newEmitter(nil, ""); len(func() []Warning { warnInputDamage(em, pipeline.Result{}); return em.collected() }()) != 0 {
		t.Error("a clean input warned")
	}
}

// A cut resolves against the length the probe clamped to, not the length the
// header claims: inside it the cut runs, past it the spec is rejected before
// the engine reads a sample, exactly as an undamaged file behaves.
func TestCutOnTruncatedSourcePostClamp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	_, truncated := damagedFixture(t, dir, "in.flac", FormatFLAC)

	if _, err := newOfflineClient(t).Process(ctx, ProcessRequest{
		Input: truncated,
		ProcessSpec: ProcessSpec{
			Output: ToFile(filepath.Join(dir, "in-range.flac")),
			Cut:    &CutSpec{Ranges: []TimeRange{{Start: 200 * time.Millisecond, End: 500 * time.Millisecond}}},
		},
	}); err != nil {
		t.Fatalf("cut inside the readable part: %v, want it to run", err)
	}

	_, err := newOfflineClient(t).Process(ctx, ProcessRequest{
		Input: truncated,
		ProcessSpec: ProcessSpec{
			Output: ToFile(filepath.Join(dir, "past.flac")),
			Cut:    &CutSpec{Ranges: []TimeRange{{Start: 2500 * time.Millisecond, End: 2900 * time.Millisecond}}},
		},
	})
	if err == nil {
		t.Fatal("a cut past the readable length succeeded, want it rejected against the clamped duration")
	}
	if !strings.Contains(err.Error(), "do not intersect") {
		t.Errorf("err = %v, want the pre-engine rejection naming a non-intersecting range", err)
	}
	// The rejection is where the surprising duration needs explaining: the user
	// asked for a cut that exists in the file the header describes, so the
	// error carries the probe's damage note alongside the clamped duration,
	// behind the engine's count of how far the file ends short.
	for _, want := range []string{"short of the length its source declares", "STREAMINFO declares"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to explain the short duration with %q", err, want)
		}
	}
}

// A run that reads nothing of the file still says how far it ends short: a
// FLAC's open settles the length, so the probe has the count, and it leads
// the damage notes the way a read's count does.
func TestNoOpRunCountsWhatTheProbeSettled(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	intact, truncated := damagedFixture(t, dir, "in.flac", FormatFLAC)
	runner := media.NewRunner(media.RunnerConfig{})

	pres, err := pipeline.Run(ctx, runner, truncated, filepath.Join(dir, "out.flac"), pipeline.Spec{Codec: media.CodecCopy}, nil)
	if err != nil {
		t.Fatalf("pipeline.Run: %v", err)
	}
	if pres.OutputPath != "" {
		t.Fatalf("OutputPath = %q, want a no-op: this spec asks for nothing", pres.OutputPath)
	}
	if len(pres.SourceWarnings) == 0 || !strings.Contains(pres.SourceWarnings[0], "short of the length its source declares") {
		t.Errorf("SourceWarnings = %q, want the probe's count leading", pres.SourceWarnings)
	}
	clean, err := pipeline.Run(ctx, runner, intact, filepath.Join(dir, "clean.flac"), pipeline.Spec{Codec: media.CodecCopy}, nil)
	if err != nil {
		t.Fatalf("pipeline.Run on the intact file: %v", err)
	}
	if len(clean.SourceWarnings) != 0 {
		t.Errorf("a whole file reports %q", clean.SourceWarnings)
	}
}

// A cut counts what its own spans lost. A file cut short lost its audio off
// the end, so a cut that keeps the end says how far the output falls short of
// what the source declared, and one that removes the tail holds everything it
// asked for and counts nothing. The findings are the file's either way.
func TestCutCountsTruncationOnlyThroughTheEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	_, truncated := damagedFixture(t, dir, "in.flac", FormatFLAC) // about 1.76 s held of a declared 3
	c := newOfflineClient(t)
	const counted = "short of the length its source declares"

	cut := func(name string, r TimeRange) string {
		t.Helper()
		res, err := c.Process(ctx, ProcessRequest{Input: truncated, ProcessSpec: ProcessSpec{
			Output: ToFile(filepath.Join(dir, name)),
			Cut:    &CutSpec{Ranges: []TimeRange{r}},
		}})
		if err != nil {
			t.Fatalf("cut %s: %v", name, err)
		}
		detail := warningDetail(res, WarnInputDamage)
		if !strings.Contains(detail, "STREAMINFO declares") {
			t.Errorf("%s: detail = %q, want the file's own finding", name, detail)
		}
		return detail
	}
	if detail := cut("kept-end.flac", TimeRange{Start: 200 * time.Millisecond, End: 500 * time.Millisecond}); !strings.Contains(detail, counted) {
		t.Errorf("a cut that keeps the end: detail = %q, want the count of what the end lost", detail)
	}
	if detail := cut("dropped-end.flac", TimeRange{Start: time.Second, End: 3 * time.Second}); strings.Contains(detail, counted) {
		t.Errorf("a cut that removes the tail: detail = %q, want no count: its one span is all there", detail)
	}
}

// An album folds damage into one warning that names the first damaged file,
// following the aggregation every other ProcessAlbum warning uses: one damaged
// track is identifiable without opening every output, and a batch of damaged
// rips does not bury the summary under one warning per file.
func TestProcessAlbumWarnsInputDamageFolded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	// Cut short by a fraction of a second: an album refuses a track missing
	// more (TestProcessAlbumRefusesATrackCutShort).
	intact, truncated := clippedFixture(t, dir, "track.flac", FormatFLAC)

	albumDamage := func(t *testing.T, tracks []AlbumTrack) []Warning {
		t.Helper()
		res, err := newOfflineClient(t).ProcessAlbum(ctx, tracks, -14, TranscodeSpec{Format: FormatFLAC})
		if err != nil {
			t.Fatalf("ProcessAlbum: %v", err)
		}
		var damage []Warning
		for _, w := range res.Warnings {
			if w.Code == WarnInputDamage {
				damage = append(damage, w)
			}
		}
		return damage
	}

	one := albumDamage(t, []AlbumTrack{
		{Input: intact, Output: filepath.Join(dir, "one.flac")},
		{Input: truncated, Output: filepath.Join(dir, "two.flac")},
	})
	if len(one) != 1 {
		t.Fatalf("got %d input-damage warnings, want exactly 1: %+v", len(one), one)
	}
	if !strings.Contains(one[0].Detail, filepath.Base(truncated)) {
		t.Errorf("detail = %q, want it to name %q", one[0].Detail, filepath.Base(truncated))
	}
	// The track's own count leads its findings, as a single file's does.
	if want := filepath.Base(truncated) + ": the input is damaged: the audio ends "; !strings.HasPrefix(one[0].Detail, want) {
		t.Errorf("detail = %q, want it to lead with how far the track ends short", one[0].Detail)
	}

	_, truncated2 := clippedFixture(t, dir, "more.flac", FormatFLAC)
	two := albumDamage(t, []AlbumTrack{
		{Input: truncated, Output: filepath.Join(dir, "three.flac")},
		{Input: truncated2, Output: filepath.Join(dir, "four.flac")},
	})
	if len(two) != 1 {
		t.Fatalf("two damaged tracks produced %d warnings, want 1 folded: %+v", len(two), two)
	}
	if !strings.Contains(two[0].Detail, "and 1 more track") {
		t.Errorf("detail = %q, want the fold to count the second track", two[0].Detail)
	}
}

// A file cut short has its length restated to what it holds, so the probe and
// the measurement agree on a length and neither says the track is partial.
// The engine counts what the header declared past the end, and an album holds
// a track to that count as it does to a short decode and to a hole: a gain
// measured over the 60% of a track the file still holds describes nothing,
// whether the album is being written or only measured.
func TestProcessAlbumRefusesATrackCutShort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		format TranscodeFormat
		ext    string
	}{{"flac", FormatFLAC, ".flac"}, {"wav", FormatWAV, ".wav"}, {"mp3", FormatMP3, ".mp3"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := newOfflineClient(t)
			intact, truncated := damagedFixture(t, dir, "in"+tc.ext, tc.format)

			tracks := []AlbumTrack{
				{Input: intact, Output: filepath.Join(dir, "one.flac")},
				{Input: truncated, Output: filepath.Join(dir, "two.flac")},
			}
			check := func(what string, err error) {
				t.Helper()
				if !errors.Is(err, ErrUnsupportedInput) {
					t.Fatalf("%s = %v, want ErrUnsupportedInput", what, err)
				}
				for _, want := range []string{filepath.Base(truncated), "short of the length its source declares", "shares one gain"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%s: err = %q, want it to carry %q", what, err, want)
					}
				}
			}
			_, err := c.ProcessAlbum(ctx, tracks, -14, TranscodeSpec{Format: FormatFLAC})
			check("ProcessAlbum", err)
			if _, serr := os.Stat(tracks[0].Output); serr == nil {
				t.Error("an album refused over one track still wrote another")
			}
			_, err = c.MeasureAlbum(ctx, []string{intact, truncated})
			check("MeasureAlbum", err)
		})
	}
}

// corruptedFixture writes name in the given format and returns the intact path
// and a copy with n bytes overwritten in place, starting 60% in: the byte
// count and headers stay intact, so the probe passes it clean, and the damage
// only surfaces when a decode actually reaches it.
//
// What the decode then delivers depends on the container. An Ogg Vorbis
// stream loses the damaged page and whatever its packets held, so the decode
// comes up short of the declared length. A FLAC resyncs on the next frame and
// the frame numbers say how much is missing, so the engine fills the hole with
// silence and the length holds.
func corruptedFixture(t *testing.T, dir, name string, format TranscodeFormat, n int) (intact, corrupt string) {
	t.Helper()
	intact, _ = damagedFixture(t, dir, name, format)
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	corrupt = filepath.Join(dir, "corrupt-"+name)
	off := len(whole) * 6 / 10
	if off+n > len(whole) {
		t.Fatalf("the fixture holds %d bytes, too few to overwrite %d from %d", len(whole), n, off)
	}
	for i := range n {
		whole[off+i] = 0xA5
	}
	if err := os.WriteFile(corrupt, whole, 0o644); err != nil {
		t.Fatal(err)
	}
	return intact, corrupt
}

// Mid-file corruption is invisible to the probe (same byte count, clean
// headers, full declared length), so the decode coming up short is the
// evidence of how much went missing. A transcode that silently delivered part
// of the audio at exit 0 was the bug; it succeeds with the damage reported.
func TestProcessWarnsShortDecode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	intact, corrupt := corruptedFixture(t, dir, "in.ogg", FormatVorbis, 512)

	res, err := newOfflineClient(t).Process(ctx, ProcessRequest{
		Input:       corrupt,
		ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "out.wav")), Transcode: &TranscodeSpec{Format: FormatWAV}},
	})
	if err != nil {
		t.Fatalf("Process: %v, want the readable part delivered", err)
	}
	detail := warningDetail(res, WarnInputDamage)
	if detail == "" {
		t.Fatalf("no %s warning on a corrupt-middle input; warnings = %+v", WarnInputDamage, res.Warnings)
	}
	if !strings.Contains(detail, "did not read") {
		t.Errorf("detail = %q, want it to report the decode ending early", detail)
	}

	clean, err := newOfflineClient(t).Process(ctx, ProcessRequest{
		Input:       intact,
		ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "clean.wav")), Transcode: &TranscodeSpec{Format: FormatWAV}},
	})
	if err != nil {
		t.Fatalf("Process on the intact fixture: %v", err)
	}
	if hasWarning(clean, WarnInputDamage) {
		t.Errorf("an undamaged input warned: %+v", clean.Warnings)
	}
}

// A FLAC numbers its frames, so the engine knows how much a damaged stretch
// took and fills it with silence: the output keeps the declared length, the
// audio after the hole sits where the stream puts it, and the warning carries
// the engine's own count of what was lost rather than a decode that ended
// early. An album takes a track whose hole is a frame or so, under the
// threshold a short decode is held to, and folds the damage into its one
// warning.
func TestProcessFillsAFLACHoleWithSilence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	intact, corrupt := corruptedFixture(t, dir, "in.flac", FormatFLAC, 512)

	samples := func(path string) int64 {
		t.Helper()
		a, _ := mustProbeFile(t, c, path).AudioStream()
		return a.Samples
	}
	out := filepath.Join(dir, "out.wav")
	res, err := c.Process(ctx, ProcessRequest{
		Input:       corrupt,
		ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatWAV}},
	})
	if err != nil {
		t.Fatalf("Process: %v, want the hole filled and the rest delivered", err)
	}
	detail := warningDetail(res, WarnInputDamage)
	if !strings.Contains(detail, "samples lost") {
		t.Errorf("detail = %q, want the engine's finding for the frames the damage took", detail)
	}
	if !strings.Contains(detail, "are silence where damage took the audio") {
		t.Errorf("detail = %q, want the engine's count of the silence standing in for them", detail)
	}
	if strings.Contains(detail, "did not read") {
		t.Errorf("detail = %q, want no short-decode note: the length holds", detail)
	}
	if got, want := samples(out), samples(intact); got != want {
		t.Errorf("output holds %d samples, want the declared %d with the hole as silence", got, want)
	}

	album, err := c.ProcessAlbum(ctx, []AlbumTrack{
		{Input: intact, Output: filepath.Join(dir, "one.flac")},
		{Input: corrupt, Output: filepath.Join(dir, "two.flac")},
	}, -14, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatalf("ProcessAlbum: %v, want a track with a frame-sized hole taken", err)
	}
	folded := warningIn(album.Warnings, WarnInputDamage)
	if !strings.Contains(folded, filepath.Base(corrupt)) || !strings.Contains(folded, "are silence where damage took the audio") {
		t.Errorf("album damage = %q, want it to name %s and the loss", folded, filepath.Base(corrupt))
	}
}

// A hole keeps a FLAC's length, so the length cannot say how much of a track
// the album's gain was measured over. The read's own count of what it lost
// does: a track that lost more than a short decode is allowed to come up short
// by is refused, for the reason a short decode is, whether the album is being
// written or only measured.
func TestProcessAlbumRefusesATrackWithALargeHole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	intact, corrupt := corruptedFixture(t, dir, "in.flac", FormatFLAC, 12000)

	// The fixture is what the test says it is: a full-length read that lost
	// more than the threshold to one hole.
	single, err := c.Process(ctx, ProcessRequest{
		Input:       corrupt,
		ProcessSpec: ProcessSpec{Loudness: &LoudnessSpec{Mode: LoudnessMeasureOnly, Target: -14}},
	})
	if err != nil {
		t.Fatalf("measuring the holed track alone: %v, want it measured with the damage warned", err)
	}
	// The single file's warning leads with the engine's own count, which is
	// the number the album holds the track to.
	detail := warningDetail(single, WarnInputDamage)
	if !strings.HasPrefix(detail, "the input is damaged: ") || !strings.Contains(detail, "silence where damage took the audio") {
		t.Fatalf("damage = %q, want it to count the silence the hole left", detail)
	}

	tracks := []AlbumTrack{
		{Input: intact, Output: filepath.Join(dir, "one.flac")},
		{Input: corrupt, Output: filepath.Join(dir, "two.flac")},
	}
	check := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrUnsupportedInput) {
			t.Fatalf("%s = %v, want ErrUnsupportedInput", what, err)
		}
		for _, want := range []string{filepath.Base(corrupt), "silence where damage took the audio", "shares one gain"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %q, want it to carry %q", what, err, want)
			}
		}
	}
	_, err = c.ProcessAlbum(ctx, tracks, -14, TranscodeSpec{Format: FormatFLAC})
	check("ProcessAlbum", err)
	if _, serr := os.Stat(tracks[0].Output); serr == nil {
		t.Error("an album refused over one track still wrote another")
	}
	_, err = c.MeasureAlbum(ctx, []string{intact, corrupt})
	check("MeasureAlbum", err)
}

// The measure-only path has no output to compare, but the meter reports how
// much audio it read, which is the same evidence: a measurement over part of a
// track is not a measurement of the track.
func TestMeasureOnlyWarnsShortDecode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	_, corrupt := corruptedFixture(t, dir, "in.ogg", FormatVorbis, 512)

	res, err := newOfflineClient(t).Process(ctx, ProcessRequest{
		Input:       corrupt,
		ProcessSpec: ProcessSpec{Loudness: &LoudnessSpec{Mode: LoudnessMeasureOnly, Target: -14}},
	})
	if err != nil {
		t.Fatalf("measure-only Process: %v", err)
	}
	detail := warningDetail(res, WarnInputDamage)
	if detail == "" {
		t.Fatalf("no %s warning on a corrupt-middle measure; warnings = %+v", WarnInputDamage, res.Warnings)
	}
	if !strings.Contains(detail, "measurement covered") {
		t.Errorf("detail = %q, want the measurement wording", detail)
	}
}

// An album refuses a track whose decode comes up short rather than warning
// past it: every track shares one gain, and a gain computed over the part that
// decodes would normalize the whole record against a number that describes
// nothing. The refusal must name the file, not make the user count members,
// and it must keep the covered-vs-declared cause.
func TestProcessAlbumRefusesShortDecodeNamingTrack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	intact, corrupt := corruptedFixture(t, dir, "in.ogg", FormatVorbis, 512)

	_, err := newOfflineClient(t).ProcessAlbum(ctx, []AlbumTrack{
		{Input: intact, Output: filepath.Join(dir, "one.flac")},
		{Input: corrupt, Output: filepath.Join(dir, "two.flac")},
	}, -14, TranscodeSpec{Format: FormatFLAC})
	if err == nil {
		t.Fatal("ProcessAlbum succeeded on a track that does not decode to its declared length")
	}
	if !errors.Is(err, ErrUnsupportedInput) {
		t.Errorf("err = %v, want ErrUnsupportedInput", err)
	}
	if !strings.Contains(err.Error(), filepath.Base(corrupt)) {
		t.Errorf("err = %q, want it to name %s", err, filepath.Base(corrupt))
	}
	if !strings.Contains(err.Error(), "covered") || !strings.Contains(err.Error(), "declared") {
		t.Errorf("err = %q, want the covered-vs-declared cause kept", err)
	}
}

// A cut of a lazily walked payload resolves against the length a decode
// delivers, not the header's claim: inside it the cut runs, past it the spec
// is rejected before the engine reads a sample, as a truncated FLAC's clamped
// probe already behaves. Before this the engine refused the run as "the source
// ended N samples into a span that declared M" and the CLI called it an I/O
// failure.
func TestCutOnTruncatedLazyPayloadMeasuresFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		format TranscodeFormat
		ext    string
		// damage is the wording the container's own walker uses for the
		// shortfall it found. MP3 has a stale Xing count to contradict as
		// well as a frame to drop; ADTS declared no length to begin with.
		damage string
	}{{"mp3", FormatMP3, ".mp3", "declares"}, {"adts", FormatAAC, ".aac", "truncated final frame"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			_, truncated := damagedFixture(t, dir, "in"+tc.ext, tc.format) // 3 s declared, ~1.8 s real
			c := newOfflineClient(t)

			// Remove the head: the kept span runs to the real end.
			res, err := c.Process(ctx, ProcessRequest{Input: truncated, ProcessSpec: ProcessSpec{
				Output:    ToFile(filepath.Join(dir, "tail.flac")),
				Transcode: &TranscodeSpec{Format: FormatFLAC},
				Cut:       &CutSpec{Ranges: []TimeRange{{Start: 0, End: 500 * time.Millisecond}}},
			}})
			if err != nil {
				t.Fatalf("cut to the real end: %v", err)
			}
			if d := res.OutputFormat.Duration; d <= 0 || d > 1800*time.Millisecond {
				t.Errorf("output duration %v, want the readable remainder (about 1.3 s)", d)
			}
			got := warningDetail(res, WarnInputDamage)
			if got == "" {
				t.Error("no input-damage warning for the truncated source")
			}
			if !strings.Contains(got, tc.damage) {
				t.Errorf("input-damage detail = %q, want it to carry %q", got, tc.damage)
			}

			// A span past the real end is rejected up front, naming the damage.
			_, err = c.Process(ctx, ProcessRequest{Input: truncated, ProcessSpec: ProcessSpec{
				Output:    ToFile(filepath.Join(dir, "past.flac")),
				Transcode: &TranscodeSpec{Format: FormatFLAC},
				Cut:       &CutSpec{Ranges: []TimeRange{{Start: 2500 * time.Millisecond, End: 2900 * time.Millisecond}}},
			}})
			if err == nil || !strings.Contains(err.Error(), "do not intersect") || !errors.Is(err, ErrIncompatibleSpec) {
				t.Fatalf("err = %v, want the pre-engine rejection", err)
			}

			// An interior cut composes several spans, whose seam holds each
			// member to the measured count. It runs for both codecs now that
			// the walk of a truncated ADTS no longer counts a frame it cannot
			// read. A normalizing cut takes the same path and no longer flips
			// to exit 2.
			if _, err := c.Process(ctx, ProcessRequest{Input: truncated, ProcessSpec: ProcessSpec{
				Output:    ToFile(filepath.Join(dir, "norm.flac")),
				Transcode: &TranscodeSpec{Format: FormatFLAC},
				Loudness:  &LoudnessSpec{Mode: LoudnessApply, Target: -16},
				Cut:       &CutSpec{Ranges: []TimeRange{{Start: 200 * time.Millisecond, End: 400 * time.Millisecond}}},
			}}); err != nil {
				t.Fatalf("normalizing cut: %v", err)
			}
		})
	}
}

// The numbers the run reports describe the file it read, not the length the
// header claimed: a truncated source's declared total would put a 3 s source
// duration and a 500 ms removal beside a 1.3 s output.
func TestCutOnTruncatedLazyPayloadReportsMeasuredNumbers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	_, truncated := damagedFixture(t, dir, "in.mp3", FormatMP3)

	pres, err := pipeline.Run(ctx, media.NewRunner(media.RunnerConfig{}), truncated, filepath.Join(dir, "tail.flac"), pipeline.Spec{
		Remove: []cutrange.Range{{Start: 0, End: 500 * time.Millisecond}},
		Codec:  media.CodecFLAC,
	}, nil)
	if err != nil {
		t.Fatalf("pipeline.Run: %v", err)
	}
	if pres.SourceDuration <= 0 || pres.SourceDuration > 2*time.Second {
		t.Errorf("SourceDuration = %v, want the measured length (about 1.8 s), not the declared 3 s", pres.SourceDuration)
	}
	kept := pres.SourceDuration - pres.Removed
	out, err := media.NewRunner(media.RunnerConfig{}).Probe(ctx, pres.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	if d := (kept - out.Format.Duration).Abs(); d > 60*time.Millisecond {
		t.Errorf("source %v less removed %v = %v, want the delivered %v", pres.SourceDuration, pres.Removed, kept, out.Format.Duration)
	}
}
