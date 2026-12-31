package waxtap

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// writeFile puts b in dir under name and returns its path.
func writeFile(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// MP3s of two rates that ffmpeg joined with a stream copy have one head, whose
// count takes every frame for one of the first file's. The file is whole and
// plays whole, so nothing calls it damaged, a measurement covers it, an album
// takes it, and what plays at another rate than its own is told.
func TestAJoinOfSeveralRatesIsNoDamagedFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := writeFile(t, dir, "book.mp3", mediatest.ConcatRatesMP3())
	played := media.SampleTime(mediatest.ConcatRatesPlayed, 44100)

	check := func(t *testing.T, warns []Warning) {
		t.Helper()
		if d := warningIn(warns, WarnInputDamage); d != "" {
			t.Errorf("input-damage = %q, want none: the file is whole", d)
		}
		if d := warningIn(warns, WarnInputNote); !strings.Contains(d, "24000 Hz stereo, which plays converted to 44100 Hz stereo (from 1.020 s, offset 17179)") {
			t.Errorf("input-note = %q, want the rate the second file is converted from and where a cut leaves it out", d)
		}
	}
	t.Run("transcode", func(t *testing.T) {
		out := filepath.Join(dir, "book.flac")
		res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
		if err != nil {
			t.Fatal(err)
		}
		check(t, res.Warnings)
		if d := parseOutput(t, out).Properties().Duration(); (d - played).Abs() > time.Millisecond {
			t.Errorf("output plays %v, want %v", d, played)
		}
		if got := res.JoinedStreams; len(got) != 2 || got[1].ByteStart != mediatest.ConcatRatesOffset {
			t.Errorf("JoinedStreams = %+v, want the two files", got)
		}
	})
	// A fold turns a copy into an encode, which reads the file as any does.
	t.Run("copy with a downmix", func(t *testing.T) {
		res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "mono.mp3")), Downmix: true, Channels: LayoutMono}})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Transcoded {
			t.Error("the fold was not encoded")
		}
		check(t, res.Warnings)
	})
	t.Run("measure", func(t *testing.T) {
		res, err := c.Measure(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		check(t, res.Warnings)
	})
	t.Run("album", func(t *testing.T) {
		other := writeFile(t, dir, "other.mp3", toneFile(t, c, FormatMP3, ".mp3", 1000, 1, ""))
		measured, err := c.MeasureAlbum(ctx, []string{in, other})
		if err != nil {
			t.Fatal(err)
		}
		check(t, measured.Warnings)
		res, err := c.ProcessAlbum(ctx, []AlbumTrack{{Input: in, Output: filepath.Join(dir, "a1.flac")}, {Input: other, Output: filepath.Join(dir, "a2.flac")}}, -20, TranscodeSpec{Format: FormatFLAC})
		if err != nil {
			t.Fatal(err)
		}
		check(t, res.Warnings)
	})
}

// A rip that opens on a station's announcement goes on in another format, which
// nothing at its head tells and no packet copy carries. A copy nobody named gives
// way to the encoder that was, and one asked for by name is refused for what the
// file is, before anything is written.
func TestCopyOfARipThatChangesFormat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := writeFile(t, dir, "rip.aac", mediatest.RipIntroAAC())

	if ok, err := c.CanCopy(ctx, in, filepath.Join(dir, "x.m4a")); ok || err != nil {
		t.Errorf("CanCopy = %v, %v; want no", ok, err)
	}
	for name, spec := range map[string]TranscodeSpec{"named.m4a": {Format: FormatAAC}, "container.mka": {Format: FormatOpus, FromContainer: true}} {
		out := filepath.Join(dir, name)
		res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &spec}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d := warningDetail(res, WarnCopyDecoded); !res.Transcoded || res.OutputFormat.Codec != "aac" || !strings.Contains(d, "goes on in another format") {
			t.Errorf("%s: Transcoded = %v, codec %q, copy-decoded = %q; want aac encoded and why", name, res.Transcoded, res.OutputFormat.Codec, d)
		}
	}
	out := filepath.Join(dir, "copy.m4a")
	_, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatCopy}}})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "goes on in another format") || strings.Contains(err.Error(), "waxflow:") {
		t.Errorf("err = %v, want the copy refused for the change of format", err)
	}
	if fileExists(out) {
		t.Error("the refused copy left a file")
	}
}

// Streams of other formats joined behind the first play converted to its, so a
// station's stream behind a low-rate announcement comes out at the
// announcement's rate. A cut that keeps that stream alone is of the stream: it
// is decoded, measured and folded in the stream's own format, as it is copied.
func TestCutToOneStreamKeepsItsFormat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	const s = time.Second
	low, high := toneFileAt(t, c, FormatMP3, ".mp3", 2000, 1, 22050, "Ident"), toneFileAt(t, c, FormatMP3, ".mp3", 4000, 2, 44100, "Show")
	joins := map[string]string{
		"mp3":  writeFile(t, dir, "rip.mp3", slices.Concat(low, high)),
		"opus": recording(t, dir, "rip.opus", toneFile(t, c, FormatOpus, ".opus", 2000, 1, "Ident"), toneFile(t, c, FormatOpus, ".opus", 4000, 2, "Show")),
	}
	for name, in := range joins {
		rate, lowRate := 44100, 22050
		if name == "opus" {
			rate, lowRate = 48000, 48000
		}
		t.Run(name, func(t *testing.T) {
			whole, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, name+"-whole.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
			if err != nil {
				t.Fatal(err)
			}
			if a, _ := mustProbeFile(t, c, whole.OutputPath).AudioStream(); a.SampleRate != lowRate || a.Channels != 1 {
				t.Fatalf("the whole plays at %d Hz in %d channels, want the first stream's %d and 1", a.SampleRate, a.Channels, lowRate)
			}
			res := cutTo(t, c, in, filepath.Join(dir, name+"-show.flac"), 2*s, 6*s, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}, Loudness: &LoudnessSpec{Mode: LoudnessMeasureOnly}})
			a, _ := mustProbeFile(t, c, res.OutputPath).AudioStream()
			if a.SampleRate != rate || a.Channels != 2 || a.Samples != int64(4*rate) {
				t.Errorf("the show is %d samples at %d Hz in %d channels, want %d at %d in 2", a.Samples, a.SampleRate, a.Channels, 4*rate, rate)
			}
			if d := warningDetail(res, WarnInputNote); strings.Contains(d, "converted") {
				t.Errorf("input-note = %q, but nothing the output holds was converted", d)
			}
			if got := res.JoinedStreams; len(got) != 1 || got[0].Start != 0 || (got[0].Duration-4*s).Abs() > time.Millisecond || got[0].ByteStart == 0 || got[0].ByteEnd != fileSize(in) || got[0].TagsUnread {
				t.Errorf("JoinedStreams = %+v, want the show at its place in the file", got)
			}
			if v, _ := parseOutput(t, res.OutputPath).Get(tag.Title); !slices.Equal(v, []string{"Show"}) {
				t.Errorf("TITLE = %q, want Show", v)
			}
			// A mono tone reads 3 LU under the same tone in stereo.
			alone, err := c.Measure(ctx, res.OutputPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := res.Loudness.Input.IntegratedLUFS; math.Abs(got-alone.Loudness.IntegratedLUFS) > 0.1 {
				t.Errorf("the cut measured %.2f LUFS, its output %.2f", got, alone.Loudness.IntegratedLUFS)
			}
			mono := cutTo(t, c, in, filepath.Join(dir, name+"-mono.flac"), 2*s, 6*s, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}, Downmix: true, Channels: LayoutMono})
			if a, _ := mustProbeFile(t, c, mono.OutputPath).AudioStream(); a.SampleRate != rate || a.Channels != 1 {
				t.Errorf("the show folded is %d Hz in %d channels, want %d and 1", a.SampleRate, a.Channels, rate)
			}
		})
	}
}

// Damage a decode finds in the one stream a cut keeps is told once, at its place
// in the recording.
func TestCutToADamagedStreamTellsItInPlace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	low, high := toneFileAt(t, c, FormatMP3, ".mp3", 2000, 1, 22050, ""), toneFileAt(t, c, FormatMP3, ".mp3", 4000, 2, 44100, "")
	at := len(high) / 2
	copy(high[at:], bytes.Repeat([]byte{0}, 3000)) // a hole a broken transfer left
	in := writeFile(t, dir, "rip.mp3", slices.Concat(low, high))
	res := cutTo(t, c, in, filepath.Join(dir, "show.flac"), 2*time.Second, 5*time.Second, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
	d := warningDetail(res, WarnInputDamage)
	if strings.Count(d, "unparsable bytes skipped") != 1 {
		t.Errorf("input-damage = %q, want the one hole told once", d)
	}
}

// Each piece of a split that is of one stream is of that stream's format too,
// and of the pieces that are not the conversion is told.
func TestSplitKeepsEachStreamsFormat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := writeFile(t, dir, "rip.mp3", slices.Concat(toneFileAt(t, c, FormatMP3, ".mp3", 2000, 1, 22050, "Ident"), toneFileAt(t, c, FormatMP3, ".mp3", 4000, 2, 44100, "Show")))
	for _, tc := range []struct {
		name, second string
		rate         int
		converted    bool
	}{{"at the join", "00:02:00", 44100, false}, {"off the join", "00:01:60", 22050, true}} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			plan, err := c.PlanSplit(ctx, in, []byte("FILE \"rip.mp3\" MP3\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    INDEX 01 "+tc.second+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Split(ctx, plan, []string{filepath.Join(out, "1.flac"), filepath.Join(out, "2.flac")}, TranscodeSpec{Format: FormatFLAC})
			if err != nil {
				t.Fatal(err)
			}
			for i, want := range []int{22050, tc.rate} {
				if a, _ := mustProbeFile(t, c, res.Outputs[i]).AudioStream(); a.SampleRate != want {
					t.Errorf("piece %d is at %d Hz, want %d", i+1, a.SampleRate, want)
				}
			}
			if d := warningIn(res.Warnings, WarnInputNote); strings.Contains(d, "converted") != tc.converted {
				t.Errorf("input-note = %q; the conversion told: want %v", d, tc.converted)
			}
		})
	}
}

// A cut that leaves out what differs converts nothing: the chapters behind a
// publisher's low-rate intro come in their own format, encoded at the rate asked
// for, and a rip with an advertisement in another format cut out of its middle is
// not said to hold any of it. Where a cut to raw ADTS decodes, the advice names a
// container that a copy of one stream can go into.
func TestCutWithoutWhatDiffersConvertsNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	const s = time.Second
	low, high := toneFileAt(t, c, FormatMP3, ".mp3", 1000, 1, 22050, "Ident"), toneFileAt(t, c, FormatMP3, ".mp3", 2000, 2, 44100, "Chapter")
	book := writeFile(t, dir, "book.mp3", slices.Concat(low, high, high))
	res := cutTo(t, c, book, filepath.Join(dir, "chapters.mp3"), s, 5*s, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatMP3, Bitrate: 256000}})
	if a, _ := mustProbeFile(t, c, res.OutputPath).AudioStream(); a.SampleRate != 44100 || a.Channels != 2 {
		t.Errorf("the chapters are at %d Hz in %d channels, want their own 44100 and 2", a.SampleRate, a.Channels)
	}
	for _, code := range []WarningCode{WarnInputNote, WarnBitrateAdjusted, WarnInputDamage, WarnImplicitDownmix} {
		if d := warningDetail(res, code); d != "" {
			t.Errorf("%v = %q, want none", code, d)
		}
	}

	// A cut made by ear leaves some of the intro, whose format it then comes in. The
	// note says where to cut instead, on the input's own timeline.
	res = cutTo(t, c, book, filepath.Join(dir, "sliver.mp3"), 950*time.Millisecond, 5*s, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatMP3}})
	if d := warningDetail(res, WarnInputNote); !strings.Contains(d, "converted to 22050 Hz mono (from 1.000 s, ") {
		t.Errorf("input-note = %q, want where the chapters begin", d)
	}

	song, ad := toneFileAt(t, c, FormatAAC, ".aac", 2000, 2, 44100, ""), toneFileAt(t, c, FormatAAC, ".aac", 1000, 1, 22050, "")
	rip := writeFile(t, dir, "rip.aac", slices.Concat(song, ad, song))
	l, err := c.engine().MeasureLength(context.Background(), rip)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "noad.aac")
	res, err = c.Process(context.Background(), ProcessRequest{Input: rip, ProcessSpec: ProcessSpec{Output: ToFile(out),
		Cut: &CutSpec{Ranges: []TimeRange{{Start: l.Loss.Joined[1].Start, End: l.Loss.Joined[2].Start}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if d := warningDetail(res, WarnInputNote); strings.Contains(d, "converted") {
		t.Errorf("input-note = %q, but the advertisement is gone", d)
	}
	if d := warningDetail(res, WarnCutDecoded); !strings.Contains(d, "spans joined streams that differ") || !strings.Contains(d, "copies its packets into .m4a or .mka") {
		t.Errorf("cut-decoded = %q, want what stands between and where one stream can go", d)
	}
}

// Files of several channel counts have no one fold, which the engine refuses. The
// refusal says what gets there.
func TestDownmixOfSeveralWidthsNamesTheWay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	stereo, mono := toneFile(t, c, FormatMP3, ".mp3", 1000, 2, ""), toneFile(t, c, FormatMP3, ".mp3", 1000, 1, "")
	in := writeFile(t, dir, "book.mp3", slices.Concat(stereo, mono))
	fold := func(in, name string, l *LoudnessSpec) error {
		_, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, name)), Transcode: &TranscodeSpec{Format: FormatOpus}, Downmix: true, Channels: LayoutMono, Loudness: l}})
		return err
	}
	for name, l := range map[string]*LoudnessSpec{"folded.opus": nil, "level.opus": {Mode: LoudnessApply, Target: -14}} {
		if err := fold(in, name, l); !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "lossless file without --downmix") || strings.Contains(err.Error(), "waxflow:") {
			t.Errorf("%s: err = %v, want the way to a fold", name, err)
		}
	}
	whole := filepath.Join(dir, "book.flac")
	if _, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(whole), Transcode: &TranscodeSpec{Format: FormatFLAC}}}); err != nil {
		t.Fatal(err)
	}
	if err := fold(whole, "folded.opus", nil); err != nil {
		t.Errorf("the way it names: %v", err)
	}
}

// The songs of a chained Ogg recording can differ as joined MP3s do: a station's mono
// ident ahead of its stereo program folds the program to mono, which the engine makes
// no remark on. It is told wherever the recording is read, and of a cut or a piece of
// a split only where that holds a song it converts.
func TestAChainedRecordingTellsWhatItConverts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	const s = time.Second
	ident, show := toneFile(t, c, FormatOpus, ".opus", 2000, 1, "Ident"), toneFile(t, c, FormatOpus, ".opus", 4000, 2, "Show")
	in := recording(t, dir, "rip.opus", ident, show)
	const want = "the stream goes on at 48000 Hz stereo, which plays converted to 48000 Hz mono (from 2.000 s, "
	flac := &TranscodeSpec{Format: FormatFLAC}
	res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "whole.flac")), Transcode: flac}})
	if err != nil {
		t.Fatal(err)
	}
	measured, err := c.Measure(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	album, err := c.ProcessAlbum(ctx, []AlbumTrack{{Input: in, Output: filepath.Join(dir, "a.flac")}}, -20, *flac)
	if err != nil {
		t.Fatal(err)
	}
	split := func(second string) []Warning {
		t.Helper()
		plan, err := c.PlanSplit(ctx, in, []byte("FILE \"rip.opus\" WAVE\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    INDEX 01 "+second+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		res, err := c.Split(ctx, plan, []string{filepath.Join(out, "1.flac"), filepath.Join(out, "2.flac")}, *flac)
		if err != nil {
			t.Fatal(err)
		}
		return res.Warnings
	}
	for _, tc := range []struct {
		name  string
		warns []Warning
		told  bool
	}{
		{"whole", res.Warnings, true},
		{"measured", measured.Warnings, true},
		{"in an album", album.Warnings, true},
		{"cut across", cutTo(t, c, in, filepath.Join(dir, "across.flac"), s, 5*s, ProcessSpec{Transcode: flac}).Warnings, true},
		{"cut to the show", cutTo(t, c, in, filepath.Join(dir, "show.flac"), 2*s, 6*s, ProcessSpec{Transcode: flac}).Warnings, false},
		{"split at the join", split("00:02:00"), false},
		{"split off it", split("00:02:05"), true},
	} {
		if d := warningIn(tc.warns, WarnInputNote); strings.Contains(d, want) != tc.told {
			t.Errorf("%s: input-note = %q; want the conversion told: %v", tc.name, d, tc.told)
		}
		if d := warningIn(tc.warns, WarnInputDamage); d != "" {
			t.Errorf("%s: input-damage = %q, want none", tc.name, d)
		}
	}
}
