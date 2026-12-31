package waxtap

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// A 6 s rip divided into three 2 s tracks, the shape every case below varies.
const splitSheet = `PERFORMER "Test Performer"
TITLE "Test Album"
CATALOG 0012345678905
REM DATE 2026
REM GENRE Test
FILE "rip.wav" WAVE
  TRACK 01 AUDIO
    TITLE "One"
    INDEX 01 00:00:00
  TRACK 02 AUDIO
    TITLE "Two"
    PERFORMER "Guest"
    ISRC AAAAA0000001
    INDEX 00 00:01:70
    INDEX 01 00:02:00
  TRACK 03 AUDIO
    TITLE "Three"
    INDEX 01 00:04:00
`

// splitRip writes a 6 s stereo rip at name in dir.
func splitRip(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, mediatest.SineWAV(6, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPlanSplit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rip := splitRip(t, dir, "rip.wav")

	plan, err := newOfflineClient(t).PlanSplit(ctx, rip, []byte(splitSheet))
	if err != nil {
		t.Fatalf("PlanSplit: %v", err)
	}
	if plan.Rate != 44100 || plan.SheetFile != "rip.wav" {
		t.Errorf("Rate = %d, SheetFile = %q", plan.Rate, plan.SheetFile)
	}
	if len(plan.Pieces) != 3 {
		t.Fatalf("%d pieces, want 3", len(plan.Pieces))
	}
	wantStart := []int64{0, 88200, 176400}
	wantEnd := []int64{88200, 176400, media.ToEnd}
	wantPerf := []string{"Test Performer", "Guest", "Test Performer"}
	for i, p := range plan.Pieces {
		if p.StartSample != wantStart[i] || p.EndSample != wantEnd[i] {
			t.Errorf("piece %d = [%d, %d), want [%d, %d)", i, p.StartSample, p.EndSample, wantStart[i], wantEnd[i])
		}
		if p.Track != i+1 || p.Performer != wantPerf[i] {
			t.Errorf("piece %d = track %d by %q, want track %d by %q", i, p.Track, p.Performer, i+1, wantPerf[i])
		}
		if want := media.SampleTime(wantStart[i], 44100); p.Start != want {
			t.Errorf("piece %d Start = %v, want %v", i, p.Start, want)
		}
	}
	if plan.Album.Title != "Test Album" || plan.Album.Date != "2026" || plan.Album.Genre != "Test" || plan.Album.Catalog != "0012345678905" {
		t.Errorf("album = %+v", plan.Album)
	}
	if plan.Pieces[1].ISRC != "AAAAA0000001" {
		t.Errorf("piece 2 ISRC = %q", plan.Pieces[1].ISRC)
	}
}

func TestSplitWritesPiecesAndTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")

	plan, err := c.PlanSplit(ctx, rip, []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	if len(res.Outputs) != 3 {
		t.Fatalf("outputs = %v", res.Outputs)
	}

	r := media.NewRunner(media.RunnerConfig{})
	var total int64
	for i, out := range res.Outputs {
		pr, perr := r.Probe(ctx, out)
		if perr != nil {
			t.Fatal(perr)
		}
		a, ok := pr.AudioStream()
		if !ok {
			t.Fatalf("piece %d holds no audio", i+1)
		}
		if a.Samples != 88200 {
			t.Errorf("piece %d = %d samples, want 88200", i+1, a.Samples)
		}
		total += a.Samples

		doc, derr := waxlabel.ParseFile(ctx, out)
		if derr != nil {
			t.Fatal(derr)
		}
		get := func(k tag.Key) string {
			v, ok := doc.Get(k)
			if !ok || len(v) == 0 {
				return ""
			}
			return v[0]
		}
		wantTitle := []string{"One", "Two", "Three"}[i]
		wantArtist := []string{"Test Performer", "Guest", "Test Performer"}[i]
		if get(tag.Title) != wantTitle || get(tag.Artist) != wantArtist {
			t.Errorf("piece %d = %q by %q, want %q by %q", i+1, get(tag.Title), get(tag.Artist), wantTitle, wantArtist)
		}
		if get(tag.Album) != "Test Album" || get(tag.AlbumArtist) != "Test Performer" {
			t.Errorf("piece %d album = %q by %q", i+1, get(tag.Album), get(tag.AlbumArtist))
		}
		if got, want := get(tag.TrackNumber), []string{"1", "2", "3"}[i]; got != want {
			t.Errorf("piece %d track number = %q, want %q", i+1, got, want)
		}
		if get(tag.TrackTotal) != "3" {
			t.Errorf("piece %d track total = %q, want 3", i+1, get(tag.TrackTotal))
		}
		// The sheet's CATALOG is the disc's UPC/EAN, not the label's number.
		if get(tag.Genre) != "Test" || get(tag.Barcode) != "0012345678905" || get(tag.CatalogNumber) != "" {
			t.Errorf("piece %d genre = %q, barcode = %q, catalog number = %q", i+1, get(tag.Genre), get(tag.Barcode), get(tag.CatalogNumber))
		}
		if !strings.HasPrefix(get(tag.RecordingDate), "2026") {
			t.Errorf("piece %d date = %q, want 2026", i+1, get(tag.RecordingDate))
		}
		if isrc, want := get(tag.ISRC), ""; i != 1 && isrc != want {
			t.Errorf("piece %d ISRC = %q, want none", i+1, isrc)
		}
		if i == 1 && get(tag.ISRC) != "AAAAA0000001" {
			t.Errorf("piece 2 ISRC = %q", get(tag.ISRC))
		}
	}
	if want := int64(6 * 44100); total != want {
		t.Errorf("the pieces hold %d samples, the rip %d", total, want)
	}
}

// A split into copy moves the rip's packets, a mix in one MP3 or Opus file being
// divided without another lossy generation, and each piece is tagged as any is. A
// rip no copy divides is refused before a piece is written, for its codec, for the
// container a piece names, or for what one piece holds.
func TestSplitCopiesTheRipsPackets(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newOfflineClient(t)
	copying := TranscodeSpec{Format: FormatCopy}
	for ext, f := range map[string]TranscodeFormat{"mp3": FormatMP3, "opus": FormatOpus, "m4a": FormatAAC} {
		t.Run(ext, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			rip := writeFile(t, dir, "rip."+ext, toneFile(t, c, f, "."+ext, 6000, 2, "The Mix"))
			plan, err := c.PlanSplit(ctx, rip, []byte(splitSheet))
			if err != nil {
				t.Fatal(err)
			}
			outs := []string{filepath.Join(dir, "p", "1."+ext), filepath.Join(dir, "p", "2."+ext), filepath.Join(dir, "p", "3."+ext)}
			res, err := c.Split(ctx, plan, outs, copying)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Warnings) != 0 {
				t.Errorf("warnings = %+v, want none", res.Warnings)
			}
			var bytes int64
			for i, title := range []string{"One", "Two", "Three"} {
				a, _ := mustProbeFile(t, c, outs[i]).AudioStream()
				if want := int64(2 * a.SampleRate); a.Samples != want {
					t.Errorf("piece %d holds %d samples, want %d", i+1, a.Samples, want)
				}
				doc := parseOutput(t, outs[i])
				for k, want := range map[tag.Key]string{tag.Title: title, tag.TrackNumber: strconv.Itoa(i + 1), tag.Album: "Test Album"} {
					if v, _ := doc.Get(k); !slices.Equal(v, []string{want}) {
						t.Errorf("piece %d %s = %q, want %q", i+1, k, v, want)
					}
				}
				bytes += fileSize(outs[i])
			}
			// An encode at the presets' rates would be of another size.
			if whole := fileSize(rip); bytes < whole*9/10 || bytes > whole*13/10 {
				t.Errorf("the pieces are %d bytes of a %d byte rip, so they are no copies", bytes, whole)
			}
		})
	}
	dir := t.TempDir()
	joined := toneFile(t, c, FormatMP3, ".mp3", 3000, 2, "")
	for _, tc := range []struct{ name, rip, ext, want string }{
		{"a FLAC", writeFile(t, dir, "rip.flac", toneFile(t, c, FormatFLAC, ".flac", 6000, 2, "")), "flac", "flac packets cannot be cut in place"},
		{"an AAC into raw ADTS", writeFile(t, dir, "rip.m4a", toneFile(t, c, FormatAAC, ".m4a", 6000, 2, "")), "aac", "name a container that can, .m4a or .mka, or pass a format"},
		{"an MP3 into Matroska", writeFile(t, dir, "rip.mp3", toneFile(t, c, FormatMP3, ".mp3", 6000, 2, "")), "mka", "cannot copy mp3 audio into a .mka file"},
		{"a piece of two joined files", writeFile(t, dir, "book.mp3", slices.Concat(joined, joined)), "mp3", "piece 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := c.PlanSplit(ctx, tc.rip, []byte(splitSheet))
			if err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, tc.name)
			_, err = c.Split(ctx, plan, []string{filepath.Join(out, "1."+tc.ext), filepath.Join(out, "2."+tc.ext), filepath.Join(out, "3."+tc.ext)}, copying)
			if !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want a refusal with %q", err, tc.want)
			}
			if _, serr := os.Stat(out); !errors.Is(serr, fs.ErrNotExist) {
				t.Errorf("the refused split left %s behind", out)
			}
		})
	}
}

// A sheet states a position to 1/75 s, so its mark for where two joined files meet
// lies up to that far off, and means the join: each piece is then one file, copied or
// decoded to all of what it plays and no more. A mark further off is taken as it is.
func TestSplitTakesTheJoinASheetMeans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	// The second starts at 2.005 s, 150.4 frames, and the third at 4.016 s, 301.2.
	files := [][]byte{toneFileAt(t, c, FormatMP3, ".mp3", 2005, 1, 22050, "Ident"), toneFileAt(t, c, FormatMP3, ".mp3", 2011, 2, 44100, "A"), toneFileAt(t, c, FormatMP3, ".mp3", 2003, 2, 44100, "B")}
	in := writeFile(t, dir, "book.mp3", slices.Concat(files...))
	sheet := func(second, third string) []byte {
		return []byte("FILE \"book.mp3\" MP3\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    INDEX 01 " + second + "\n  TRACK 03 AUDIO\n    INDEX 01 " + third + "\n")
	}
	l, err := c.engine().MeasureLength(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	joins := l.Measured().Joins()
	for _, marks := range [][2]string{{"00:02:00", "00:04:01"}, {"00:02:01", "00:04:02"}} {
		plan, err := c.PlanSplit(ctx, in, sheet(marks[0], marks[1]))
		if err != nil {
			t.Fatal(err)
		}
		if p := plan.Pieces; p[1].StartSample != joins[0] || p[0].EndSample != joins[0] || p[2].StartSample != joins[1] || p[1].EndSample != joins[1] {
			t.Fatalf("marks %v: pieces %+v, want them to meet at the joins %v", marks, p, joins)
		}
		for ext, f := range map[string]TranscodeFormat{"mp3": FormatCopy, "wav": FormatWAV} {
			outs := make([]string, 3)
			for i := range outs {
				outs[i] = filepath.Join(dir, ext, strconv.Itoa(i)+"."+ext)
			}
			res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: f})
			if err != nil {
				t.Fatalf("marks %v into %s: %v", marks, ext, err)
			}
			for _, w := range res.Warnings {
				t.Errorf("marks %v into %s: %v: %s", marks, ext, w.Code, w.Detail)
			}
			for i, b := range files {
				want, _ := mustProbeFile(t, c, writeFile(t, t.TempDir(), "alone.mp3", b)).AudioStream()
				if got, _ := mustProbeFile(t, c, outs[i]).AudioStream(); got.Samples != want.Samples || got.SampleRate != want.SampleRate || got.Channels != want.Channels {
					t.Errorf("marks %v into %s: piece %d is %d samples at %d Hz in %d channels, want the file's %d at %d in %d", marks, ext, i+1, got.Samples, got.SampleRate, got.Channels, want.Samples, want.SampleRate, want.Channels)
				}
			}
		}
	}
	plan, err := c.PlanSplit(ctx, in, sheet("00:02:02", "00:04:01"))
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Pieces[1].StartSample; got != 22050/75*152 {
		t.Errorf("a mark two frames off moved to %d", got)
	}
}

// A ripper writes thirteen zeros for a disc that has no catalog number, which
// name no release.
func TestSplitTakesNoBarcodeFromAnEmptyCatalog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	plan, err := c.PlanSplit(ctx, splitRip(t, dir, "rip.wav"), []byte(strings.Replace(splitSheet, "0012345678905", "0000000000000", 1)))
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Split(ctx, plan, []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := parseOutput(t, res.Outputs[0]).Get(tag.Barcode); ok {
		t.Errorf("BARCODE = %q, want none", v)
	}
}

// Audio before track 1's INDEX 01 is a piece of its own: it is a pregap, or on
// some discs an entire hidden song, and folding it into track 1 or dropping it
// would both be silent.
func TestSplitKeepsTheLeadIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	if err := mediatest.TagFile(ctx, rip, "TITLE", "Whole Disc"); err != nil {
		t.Fatal(err)
	}
	sheet := strings.Replace(splitSheet, "    INDEX 01 00:00:00", "    INDEX 01 00:02:00", 1)
	sheet = strings.Replace(sheet, "    INDEX 00 00:01:70\n    INDEX 01 00:02:00", "    INDEX 01 00:04:00", 1)
	sheet = strings.Replace(sheet, `    TITLE "Three"
    INDEX 01 00:04:00`, `    TITLE "Three"
    INDEX 01 00:05:00`, 1)

	plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
	if err != nil {
		t.Fatalf("PlanSplit: %v", err)
	}
	if len(plan.Pieces) != 4 {
		t.Fatalf("%d pieces, want 4 (a lead-in and three tracks)", len(plan.Pieces))
	}
	if p := plan.Pieces[0]; p.Track != 0 || p.Title != "" || p.StartSample != 0 {
		t.Errorf("lead-in = %+v, want track 0 with no title at sample 0", p)
	}

	outs := make([]string, 4)
	for i := range outs {
		outs[i] = filepath.Join(dir, "out", string(rune('a'+i))+".flac")
	}
	if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
		t.Fatalf("Split: %v", err)
	}
	doc, err := waxlabel.ParseFile(ctx, outs[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []tag.Key{tag.Title, tag.TrackNumber, tag.TrackTotal, tag.ISRC} {
		if v, ok := doc.Get(k); ok {
			t.Errorf("lead-in carries %s = %q; the rip's own values describe the disc, not this piece", k, v)
		}
	}
	if v, ok := doc.Get(tag.Album); !ok || len(v) == 0 || v[0] != "Test Album" {
		t.Errorf("lead-in album = %v, want the sheet's", v)
	}
}

// Every refusal is about the pair of sheet and rip, and all of them land before
// a piece is written.
func TestPlanSplitRefusals(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")

	for _, tc := range []struct {
		name  string
		sheet string
		want  error
		says  string
	}{
		{
			name:  "two files",
			sheet: splitSheet + "FILE \"other.wav\" WAVE\n  TRACK 04 AUDIO\n    TITLE \"Four\"\n    INDEX 01 00:00:00\n",
			want:  ErrIncompatibleSpec,
			says:  "already separate",
		},
		{
			name:  "one track",
			sheet: "FILE \"rip.wav\" WAVE\n  TRACK 01 AUDIO\n    TITLE \"Only\"\n    INDEX 01 00:00:00\n",
			want:  ErrIncompatibleSpec,
			says:  "nothing to cut",
		},
		{
			name: "no audio track",
			sheet: strings.NewReplacer("TRACK 01 AUDIO", "TRACK 01 MODE1/2352", "TRACK 02 AUDIO", "TRACK 02 MODE1/2352",
				"TRACK 03 AUDIO", "TRACK 03 MODE1/2352").Replace(splitSheet),
			want: ErrIncompatibleSpec,
			says: "no audio track",
		},
		{
			// A cooked sector is 512 samples where a raw one is a frame's 588,
			// so every boundary past it would land early.
			name:  "cooked data track ahead of the audio",
			sheet: strings.Replace(splitSheet, "TRACK 01 AUDIO", "TRACK 01 MODE1/2048", 1),
			want:  ErrIncompatibleSpec,
			says:  "2352-byte sectors",
		},
		{
			name:  "start past the end",
			sheet: strings.Replace(splitSheet, "INDEX 01 00:04:00", "INDEX 01 00:30:00", 1),
			want:  ErrIncompatibleSpec,
			says:  "does not describe this",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.PlanSplit(ctx, rip, []byte(tc.sheet))
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("err = %v, want %v saying %q", err, tc.want, tc.says)
			}
		})
	}

	// A rate no CD uses cannot place the sheet's frames on a sample.
	odd := filepath.Join(dir, "odd.wav")
	if err := os.WriteFile(odd, mediatest.ToneWAV(440, 6, 2, 32000), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PlanSplit(ctx, odd, []byte(splitSheet)); !errors.Is(err, ErrUnsupportedInput) || !strings.Contains(err.Error(), "CD-family") {
		t.Errorf("a 32 kHz rip = %v, want ErrUnsupportedInput naming the rate", err)
	}
}

// A truncated rip whose header still covers the sheet is refused up front,
// rather than on a later piece with the earlier ones already written. The
// sheet's refusal reads as a sheet for some other file, so it carries the
// engine's count of how far the rip ends short of its own header: from the
// measurement for an MP3, whose probe leaves the frames unwalked, and from
// the probe for a FLAC, whose open settles the length.
func TestPlanSplitRefusesATruncatedRip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		format TranscodeFormat
		ext    string
	}{{"mp3", FormatMP3, ".mp3"}, {"flac", FormatFLAC, ".flac"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := newOfflineClient(t)
			wav := splitRip(t, dir, "src.wav")
			rip := filepath.Join(dir, "rip"+tc.ext)
			if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{
				Output: ToFile(rip), Transcode: &TranscodeSpec{Format: tc.format},
			}}); err != nil {
				t.Fatal(err)
			}
			whole, err := os.ReadFile(rip)
			if err != nil {
				t.Fatal(err)
			}
			cut := filepath.Join(dir, "cut"+tc.ext)
			if err := os.WriteFile(cut, whole[:len(whole)/2], 0o644); err != nil {
				t.Fatal(err)
			}
			_, err = c.PlanSplit(ctx, cut, []byte(splitSheet))
			if !errors.Is(err, ErrIncompatibleSpec) || !strings.Contains(err.Error(), "does not describe this") {
				t.Errorf("err = %v, want the up-front refusal", err)
			}
			for _, want := range []string{"the rip is cut short", "short of the length its source declares"} {
				if err != nil && !strings.Contains(err.Error(), want) {
					t.Errorf("err = %q, want it to say %q", err, want)
				}
			}
		})
	}

	// A sheet that would be refused at any length is not explained by the
	// rip being cut short: the count is added only where the same sheet fits
	// the length the rip declares.
	{
		dir := t.TempDir()
		c := newOfflineClient(t)
		rip := filepath.Join(dir, "rip.flac")
		if _, err := c.Process(ctx, ProcessRequest{Input: splitRip(t, dir, "src.wav"), ProcessSpec: ProcessSpec{
			Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatFLAC},
		}}); err != nil {
			t.Fatal(err)
		}
		whole, err := os.ReadFile(rip)
		if err != nil {
			t.Fatal(err)
		}
		cut := filepath.Join(dir, "cut.flac")
		if err := os.WriteFile(cut, whole[:len(whole)/2], 0o644); err != nil {
			t.Fatal(err)
		}
		oneTrack := "FILE \"rip.wav\" WAVE\n  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n"
		_, err = c.PlanSplit(ctx, cut, []byte(oneTrack))
		if !errors.Is(err, ErrIncompatibleSpec) || !strings.Contains(err.Error(), "names one track") {
			t.Fatalf("a one-track sheet = %v, want its own refusal", err)
		}
		if strings.Contains(err.Error(), "cut short") {
			t.Errorf("err = %q, want the sheet's refusal left alone: no length would make one track a split", err)
		}
	}

	// A whole rip the sheet does not fit is the sheet's mismatch alone.
	dir := t.TempDir()
	small := filepath.Join(dir, "small.wav")
	if err := os.WriteFile(small, mediatest.SineWAV(3, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := newOfflineClient(t).PlanSplit(ctx, small, []byte(splitSheet))
	if !errors.Is(err, ErrIncompatibleSpec) || !strings.Contains(err.Error(), "does not describe this") {
		t.Fatalf("a 3 s rip against a 6 s sheet = %v, want the refusal", err)
	}
	if strings.Contains(err.Error(), "cut short") {
		t.Errorf("err = %q, want no claim that a whole rip is cut short", err)
	}
}

func TestSplitOutputRefusals(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	plan, err := c.PlanSplit(ctx, rip, []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	ok := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}

	for _, tc := range []struct {
		name string
		outs []string
		spec TranscodeSpec
	}{
		{"copy", ok, TranscodeSpec{Format: FormatCopy}},
		{"output is the rip", []string{ok[0], rip, ok[2]}, TranscodeSpec{Format: FormatFLAC}},
		{"two pieces one path", []string{ok[0], ok[1], ok[1]}, TranscodeSpec{Format: FormatFLAC}},
		// One file on Windows and macOS, where the later piece would replace
		// the earlier; refused everywhere so a set is the same set everywhere.
		{"two pieces apart in case", []string{ok[0], filepath.Join(dir, "1.FLAC"), ok[2]}, TranscodeSpec{Format: FormatFLAC}},
		{"wrong count", ok[:2], TranscodeSpec{Format: FormatFLAC}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := c.Split(ctx, plan, tc.outs, tc.spec); !errors.Is(err, ErrIncompatibleSpec) {
				t.Errorf("err = %v, want ErrIncompatibleSpec", err)
			}
		})
	}
	if _, err := os.Stat(ok[0]); err == nil {
		t.Error("a refused split wrote a piece")
	}
}

// The rip's own metadata rides underneath the sheet's: its cover art and the
// fields the sheet has nothing to say about are kept.
func TestSplitCarriesTheRipsOwnMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	wav := splitRip(t, dir, "src.wav")
	rip := filepath.Join(dir, "rip.flac")
	if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{
		Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatFLAC},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := mediatest.TagFile(ctx, rip, "ALBUM", "Rip's Own Album", "COMPOSER", "A Composer"); err != nil {
		t.Fatal(err)
	}
	sheet := strings.Replace(splitSheet, "TITLE \"Test Album\"\n", "", 1)

	plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
		t.Fatalf("Split: %v", err)
	}
	doc, err := waxlabel.ParseFile(ctx, outs[0])
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := doc.Get(tag.Album); !ok || len(v) == 0 || v[0] != "Rip's Own Album" {
		t.Errorf("album = %v, want the rip's, which the sheet did not name", v)
	}
	if v, ok := doc.Get(tag.Composer); !ok || len(v) == 0 || v[0] != "A Composer" {
		t.Errorf("composer = %v, want it carried from the rip", v)
	}
	if v, ok := doc.Get(tag.Title); !ok || len(v) == 0 || v[0] != "One" {
		t.Errorf("title = %v, want the sheet's track title over the rip's", v)
	}
}

// A ripper embeds the sheet in a tag of the rip. It indexes the whole rip, so
// no piece carries it, and the carry says it was left off.
func TestSplitLeavesTheRipsCueSheetTagOffThePieces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	wav := splitRip(t, dir, "src.wav")
	rip := filepath.Join(dir, "rip.flac")
	if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{
		Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatFLAC},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := mediatest.TagFile(ctx, rip, "CUESHEET", splitSheet, "COMPOSER", "A Composer"); err != nil {
		t.Fatal(err)
	}

	plan, err := c.PlanSplit(ctx, rip, []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	for i, out := range outs {
		doc := parseOutput(t, out)
		if v, ok := doc.Get(cueSheetKey); ok {
			t.Errorf("piece %d CUESHEET = %.40q..., want the whole rip's sheet left off", i+1, v)
		}
		if v, _ := doc.Get(tag.Composer); !slices.Equal(v, []string{"A Composer"}) {
			t.Errorf("piece %d COMPOSER = %q, want it carried from the rip", i+1, v)
		}
		if it := carryItem(t, res.TagCarry[i], CarryField, string(cueSheetKey)); it.Disposition != DispositionExcluded || it.Reason == "" {
			t.Errorf("piece %d TagCarry CUESHEET = %+v, want excluded with its reason", i+1, it)
		}
	}
	if hasWarningIn(res.Warnings, WarnTagCarry) {
		t.Errorf("the sheet left off warned: %+v", res.Warnings)
	}
}

// The carry writes the rip's own fields and the sheet's then stand in their
// place, so the piece's report says each of those was left off, not carried:
// the title and number the sheet replaces, and the ISRC it leaves empty.
func TestSplitReportsTheFieldsTheSheetReplaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	wav := splitRip(t, dir, "src.wav")
	rip := filepath.Join(dir, "rip.flac")
	if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{
		Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatFLAC},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := mediatest.TagFile(ctx, rip, "TITLE", "Whole Disc", "ISRC", "ZZZZZ0000000", "TRACKNUMBER", "1", "TRACKTOTAL", "1",
		"ARTIST", "Test Performer", "COMPOSER", "A Composer"); err != nil {
		t.Fatal(err)
	}
	plan, err := c.PlanSplit(ctx, rip, []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	for i, want := range []map[tag.Key]CarryDisposition{
		// Track 1 keeps the rip's number, 1, and its artist, the disc's performer.
		{tag.Title: DispositionExcluded, tag.ISRC: DispositionExcluded, tag.TrackNumber: DispositionCarried, tag.TrackTotal: DispositionExcluded,
			tag.Artist: DispositionCarried, tag.Composer: DispositionCarried},
		// Track 2 has a guest performer and an ISRC of its own.
		{tag.Title: DispositionExcluded, tag.ISRC: DispositionExcluded, tag.TrackNumber: DispositionExcluded, tag.TrackTotal: DispositionExcluded,
			tag.Artist: DispositionExcluded, tag.Composer: DispositionCarried},
	} {
		for k, disp := range want {
			if it := carryItem(t, res.TagCarry[i], CarryField, string(k)); it.Disposition != disp || (disp == DispositionExcluded) != (it.Reason != "") {
				t.Errorf("piece %d TagCarry %s = %+v, want %v", i+1, k, it, disp)
			}
		}
	}
	if v, _ := parseOutput(t, outs[0]).Get(tag.ISRC); len(v) != 0 {
		t.Errorf("piece 1 ISRC = %q, want none: the sheet gives it none", v)
	}
}

// A piece is one span of the rip, so the rip's chapters land on the piece's
// own timeline: shifted to it, and dropped where the piece does not hold them.
// Carried as they stand they would point at disc positions.
func TestSplitRemapsTheRipsChapters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	wav := splitRip(t, dir, "src.wav")
	rip := filepath.Join(dir, "rip.flac")
	if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{
		Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatFLAC},
	}}); err != nil {
		t.Fatal(err)
	}
	doc, err := waxlabel.ParseFile(ctx, rip)
	if err != nil {
		t.Fatal(err)
	}
	// One chapter per track, at the sheet's own boundaries.
	plan, err := doc.Edit().SetChapters(
		waxlabel.Chapter{Start: 0, Title: "Disc One"},
		waxlabel.Chapter{Start: 2 * time.Second, Title: "Disc Two"},
		waxlabel.Chapter{Start: 4 * time.Second, Title: "Disc Three"},
	).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatal(err)
	}

	sp, err := c.PlanSplit(ctx, rip, []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	if _, err := c.Split(ctx, sp, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
		t.Fatalf("Split: %v", err)
	}
	for i, out := range outs {
		pd, perr := waxlabel.ParseFile(ctx, out)
		if perr != nil {
			t.Fatal(perr)
		}
		chs := pd.Chapters()
		if len(chs) != 1 {
			t.Errorf("piece %d has %d chapters, want the one that falls inside it: %+v", i+1, len(chs), chs)
			continue
		}
		if chs[0].Start != 0 {
			t.Errorf("piece %d chapter starts at %v, want it shifted to the piece's own start", i+1, chs[0].Start)
		}
		if want := []string{"Disc One", "Disc Two", "Disc Three"}[i]; chs[0].Title != want {
			t.Errorf("piece %d chapter = %q, want %q", i+1, chs[0].Title, want)
		}
	}
}

// A sheet that names no title for a track does not leave the rip's disc-wide
// one on the piece: per-track fields are the sheet's whether or not it filled
// them in.
func TestSplitDropsTheRipsTitleWhereTheSheetHasNone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	wav := splitRip(t, dir, "src.wav")
	rip := filepath.Join(dir, "rip.flac")
	if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{
		Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatFLAC},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := mediatest.TagFile(ctx, rip, "TITLE", "Whole Disc", "ISRC", "ZZZZZ0000000"); err != nil {
		t.Fatal(err)
	}
	sheet := strings.Replace(splitSheet, "    TITLE \"Two\"\n", "", 1)

	plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
		t.Fatalf("Split: %v", err)
	}
	doc, err := waxlabel.ParseFile(ctx, outs[1])
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := doc.Get(tag.Title); ok {
		t.Errorf("piece 2 title = %v, want none: the sheet named none and the rip's describes the disc", v)
	}
	// Piece 2 keeps its own ISRC from the sheet; the others drop the rip's.
	if v, ok := doc.Get(tag.ISRC); !ok || len(v) == 0 || v[0] != "AAAAA0000001" {
		t.Errorf("piece 2 ISRC = %v, want the sheet's", v)
	}
	third, err := waxlabel.ParseFile(ctx, outs[2])
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := third.Get(tag.ISRC); ok {
		t.Errorf("piece 3 ISRC = %v, want none: the rip's is the disc's", v)
	}
}

// A lossy rip's decode can overshoot full scale, which is why the clipping
// policy suppresses the warning for such a source. The split has to name the
// source codec for that to hold.
func TestSplitDoesNotWarnClippingOnALossyRip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	wav := filepath.Join(dir, "src.wav")
	// Samples past full scale, so the rip's decode overshoots and the pieces'
	// integer encode clamps: the shape the clipping warning is about.
	if err := os.WriteFile(wav, mediatest.HotFloatWAV(6, 2, 13), 0o644); err != nil {
		t.Fatal(err)
	}
	rip := filepath.Join(dir, "rip.mp3")
	if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{
		Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatMP3},
	}}); err != nil {
		t.Fatal(err)
	}
	plan, err := c.PlanSplit(ctx, rip, []byte(strings.Replace(splitSheet, `FILE "rip.wav" WAVE`, `FILE "rip.mp3" MP3`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.wav"), filepath.Join(dir, "2.wav"), filepath.Join(dir, "3.wav")}
	// 16-bit pieces, so the overs the rip's decode carries are clamped and the
	// level measurement has something to report; a float output would clamp
	// nothing and the suppression would go untested.
	res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatWAV, BitDepth: 16})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	for _, w := range res.Warnings {
		if w.Code == WarnOutputClipping {
			t.Errorf("a lossy rip raised output-clipping: %q", w.Detail)
		}
	}
}

// pieceTag reads one tag off a written piece, "" when it carries none.
func pieceTag(t *testing.T, ctx context.Context, path string, k tag.Key) string {
	t.Helper()
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := doc.Get(k)
	if !ok || len(v) == 0 {
		return ""
	}
	return v[0]
}

// A mixed-mode disc's data track is a piece nothing writes: the split skips it
// and the audio keeps the disc's own numbering, 2 and up of a total that counts
// the data track. Written, it would be noise named after a song.
func TestPlanSplitSkipsADataTrack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	sheet := `PERFORMER "Test Performer"
TITLE "Test Album"
FILE "rip.wav" WAVE
  TRACK 01 MODE1/2352
    INDEX 01 00:00:00
  TRACK 02 AUDIO
    TITLE "Two"
    INDEX 00 00:01:70
    INDEX 01 00:02:00
  TRACK 03 AUDIO
    TITLE "Three"
    INDEX 01 00:04:00
`
	plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
	if err != nil {
		t.Fatalf("PlanSplit: %v", err)
	}
	if len(plan.Pieces) != 2 || plan.Pieces[0].Track != 2 || plan.Pieces[1].Track != 3 {
		t.Fatalf("pieces = %+v, want tracks 2 and 3", plan.Pieces)
	}
	// The audio begins at its own INDEX 01: the mode change puts data-mode
	// sectors inside the pregap after the data track.
	if p := plan.Pieces[0]; p.StartSample != 88200 || p.EndSample != 176400 {
		t.Errorf("track 2 = [%d, %d), want [88200, 176400)", p.StartSample, p.EndSample)
	}
	want := []SplitSkip{{Track: 1, Type: "MODE1/2352", StartSample: 0, EndSample: 88200, End: 2 * time.Second}}
	if !slices.Equal(plan.Skipped, want) {
		t.Errorf("skipped = %+v, want %+v", plan.Skipped, want)
	}
	if plan.TrackTotal != 3 || plan.TrackCount() != 2 {
		t.Errorf("TrackTotal = %d, TrackCount = %d; want 3 on the disc, 2 written", plan.TrackTotal, plan.TrackCount())
	}

	outs := []string{filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	if len(res.Outputs) != 2 {
		t.Fatalf("outputs = %v, want the two audio pieces", res.Outputs)
	}
	r := media.NewRunner(media.RunnerConfig{})
	for i, out := range res.Outputs {
		pr, perr := r.Probe(ctx, out)
		if perr != nil {
			t.Fatal(perr)
		}
		if a, ok := pr.AudioStream(); !ok || a.Samples != 88200 {
			t.Errorf("piece %d holds %d samples, want 88200", i+1, a.Samples)
		}
		number := []string{"2", "3"}[i]
		if got := pieceTag(t, ctx, out, tag.TrackNumber); got != number {
			t.Errorf("piece %d track number = %q, want %q: the disc's own", i+1, got, number)
		}
		if got := pieceTag(t, ctx, out, tag.TrackTotal); got != "3" {
			t.Errorf("piece %d track total = %q, want 3", i+1, got)
		}
	}
}

// A data track the rip holds none of is still the disc's: it is listed as
// skipped, so a caller can say why the numbering starts at 2, and counted in
// TrackTotal when it precedes the audio. EAC lists a mixed-mode disc's data
// track at frame 0 beside the audio session it ripped, XLD gives it a FILE of
// its own, and an Enhanced CD's sits in a second session past the rip, which no
// player counts.
func TestPlanSplitListsTheDataTracksTheRipHoldsNoneOf(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	const audio = `  TRACK 02 AUDIO
    TITLE "Two"
    INDEX 01 00:00:00
  TRACK 03 AUDIO
    TITLE "Three"
    INDEX 01 00:03:00
`
	const dataFile = "FILE \"rip.bin\" BINARY\n  TRACK 01 MODE1/2352\n    INDEX 01 00:00:00\n"
	for _, tc := range []struct {
		name    string
		sheet   string
		tracks  []int // the pieces', in order
		skipped []SplitSkip
		total   int
	}{
		{
			name:    "beside the audio at frame 0",
			sheet:   "FILE \"rip.wav\" WAVE\n  TRACK 01 MODE1/2352\n    INDEX 01 00:00:00\n" + audio,
			tracks:  []int{2, 3},
			skipped: []SplitSkip{{Track: 1, Type: "MODE1/2352"}},
			total:   3,
		},
		{
			name:    "in a FILE of its own",
			sheet:   dataFile + "FILE \"rip.wav\" WAVE\n" + audio,
			tracks:  []int{2, 3},
			skipped: []SplitSkip{{Track: 1, Type: "MODE1/2352"}},
			total:   3,
		},
		{
			// The audio ahead of track 2's INDEX 01 is the data track's pregap,
			// in the data track's mode, and is skipped as the data track is.
			name: "in a FILE of its own, with its pregap in the rip",
			sheet: dataFile + "FILE \"rip.wav\" WAVE\n" +
				strings.Replace(audio, "    INDEX 01 00:00:00", "    INDEX 00 00:00:00\n    INDEX 01 00:02:00", 1),
			tracks:  []int{2, 3},
			skipped: []SplitSkip{{Track: 1, Type: "MODE1/2352"}, {StartSample: 0, EndSample: 88200, End: 2 * time.Second}},
			total:   3,
		},
		{
			name: "after the audio",
			sheet: "FILE \"rip.wav\" WAVE\n  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n" +
				"  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:02:00\n" +
				"  TRACK 03 MODE1/2352\n    INDEX 00 00:08:00\n    INDEX 01 00:10:00\n",
			tracks:  []int{1, 2},
			skipped: []SplitSkip{{Track: 3, Type: "MODE1/2352"}},
			total:   2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := c.PlanSplit(ctx, rip, []byte(tc.sheet))
			if err != nil {
				t.Fatalf("PlanSplit: %v", err)
			}
			var tracks []int
			for _, p := range plan.Pieces {
				tracks = append(tracks, p.Track)
			}
			if !slices.Equal(tracks, tc.tracks) {
				t.Errorf("the pieces are tracks %v, want %v", tracks, tc.tracks)
			}
			if !slices.Equal(plan.Skipped, tc.skipped) {
				t.Errorf("skipped = %+v, want %+v", plan.Skipped, tc.skipped)
			}
			if plan.TrackTotal != tc.total {
				t.Errorf("TrackTotal = %d, want %d", plan.TrackTotal, tc.total)
			}
			if last := plan.Pieces[len(plan.Pieces)-1]; last.EndSample != media.ToEnd {
				t.Errorf("the last audio piece ends at %d, want the rip's end", last.EndSample)
			}
		})
	}
}

// A sheet that numbers the hidden track TRACK 00 gets the piece the lead-in
// does, track 0 with no number of its own, but keeps the title the sheet gave
// it; the disc's tracks are numbered of a total that leaves it out.
func TestSplitKeepsATrackZerosTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	sheet := `PERFORMER "Test Performer"
TITLE "Test Album"
FILE "rip.wav" WAVE
  TRACK 00 AUDIO
    TITLE "Secret"
    INDEX 01 00:00:00
  TRACK 01 AUDIO
    TITLE "One"
    INDEX 01 00:02:00
  TRACK 02 AUDIO
    TITLE "Two"
    INDEX 01 00:04:00
`
	plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
	if err != nil {
		t.Fatalf("PlanSplit: %v", err)
	}
	if len(plan.Pieces) != 3 || plan.Pieces[0].Track != 0 || plan.Pieces[0].Title != "Secret" {
		t.Fatalf("pieces = %+v, want track 0 \"Secret\" first", plan.Pieces)
	}
	if plan.TrackTotal != 2 {
		t.Errorf("TrackTotal = %d, want 2: track 0 is not a track of the disc's", plan.TrackTotal)
	}
	outs := []string{filepath.Join(dir, "0.flac"), filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac")}
	if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
		t.Fatalf("Split: %v", err)
	}
	if got := pieceTag(t, ctx, outs[0], tag.Title); got != "Secret" {
		t.Errorf("track 0 title = %q, want the sheet's", got)
	}
	for _, k := range []tag.Key{tag.TrackNumber, tag.TrackTotal} {
		if got := pieceTag(t, ctx, outs[0], k); got != "" {
			t.Errorf("track 0 carries %s = %q; it has no number", k, got)
		}
	}
	if n, total := pieceTag(t, ctx, outs[1], tag.TrackNumber), pieceTag(t, ctx, outs[1], tag.TrackTotal); n != "1" || total != "2" {
		t.Errorf("track 1 is %s of %s, want 1 of 2", n, total)
	}
}

// A data track between two audio tracks ends the audio before it at its INDEX
// 00, the frame CUETools ends it at too, and the audio after it begins at its
// own INDEX 01.
func TestPlanSplitSkipsADataTrackBetweenAudioTracks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	sheet := strings.Replace(splitSheet, "TRACK 02 AUDIO", "TRACK 02 MODE1/2352", 1)

	plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
	if err != nil {
		t.Fatalf("PlanSplit: %v", err)
	}
	if len(plan.Pieces) != 2 || plan.Pieces[0].Track != 1 || plan.Pieces[1].Track != 3 {
		t.Fatalf("pieces = %+v, want tracks 1 and 3", plan.Pieces)
	}
	const index00 = 145 * 588 // 00:01:70 at 44.1 kHz
	if p := plan.Pieces[0]; p.EndSample != index00 {
		t.Errorf("track 1 ends at %d, want %d, the data track's INDEX 00", p.EndSample, index00)
	}
	want := []SplitSkip{{Track: 2, Type: "MODE1/2352", Start: media.SampleTime(index00, 44100), StartSample: index00, EndSample: 176400, End: 4 * time.Second}}
	if !slices.Equal(plan.Skipped, want) {
		t.Errorf("skipped = %+v, want %+v", plan.Skipped, want)
	}
	if plan.TrackTotal != 3 {
		t.Errorf("TrackTotal = %d, want 3", plan.TrackTotal)
	}
}

// A trailing data track the rip does hold (a whole-disc image of an Enhanced
// CD) ends the last audio piece at its INDEX 00 and is skipped to the end; the
// disc's count stops at the audio.
func TestPlanSplitHoldsATrailingDataTrack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	sheet := `FILE "rip.wav" WAVE
  TRACK 01 AUDIO
    TITLE "One"
    INDEX 01 00:00:00
  TRACK 02 AUDIO
    TITLE "Two"
    INDEX 01 00:02:00
  TRACK 03 MODE1/2352
    INDEX 00 00:05:00
    INDEX 01 00:05:50
`
	plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
	if err != nil {
		t.Fatalf("PlanSplit: %v", err)
	}
	if len(plan.Pieces) != 2 || plan.Pieces[1].EndSample != 5*44100 {
		t.Fatalf("pieces = %+v, want two, the last ending at the data track's INDEX 00", plan.Pieces)
	}
	want := []SplitSkip{{Track: 3, Type: "MODE1/2352", Start: 5 * time.Second, StartSample: 5 * 44100, EndSample: ToEnd, End: plan.Duration}}
	if !slices.Equal(plan.Skipped, want) {
		t.Errorf("skipped = %+v, want %+v", plan.Skipped, want)
	}
	if plan.TrackTotal != 2 {
		t.Errorf("TrackTotal = %d, want 2: a data track after the audio is not counted", plan.TrackTotal)
	}
}

// TRACKTOTAL is the disc's highest track number, not a count of the sheet's
// lines: a sheet that leaves the data track out and numbers its audio from 02,
// or skips a number, still says how many tracks the disc has.
func TestPlanSplitTrackTotalIsTheDiscsHighestNumber(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	for _, tc := range []struct {
		name    string
		numbers []string
		total   int
	}{
		{"data track left out", []string{"02", "03", "04"}, 4},
		{"a number skipped", []string{"01", "02", "04"}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sheet := strings.NewReplacer("TRACK 01", "TRACK "+tc.numbers[0], "TRACK 02", "TRACK "+tc.numbers[1], "TRACK 03", "TRACK "+tc.numbers[2]).Replace(splitSheet)
			plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
			if err != nil {
				t.Fatalf("PlanSplit: %v", err)
			}
			if plan.TrackTotal != tc.total {
				t.Errorf("TrackTotal = %d, want %d", plan.TrackTotal, tc.total)
			}
			out := filepath.Join(dir, tc.name+".flac")
			outs := []string{out, filepath.Join(dir, tc.name+"-b.flac"), filepath.Join(dir, tc.name+"-c.flac")}
			if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
				t.Fatalf("Split: %v", err)
			}
			if got := pieceTag(t, ctx, out, tag.TrackTotal); got != strconv.Itoa(tc.total) {
				t.Errorf("track total = %q, want %d", got, tc.total)
			}
		})
	}
}

// A sheet that numbers the hidden track TRACK 00 and gives it a pregap of its
// own has no track before it for that audio to belong to: it is folded into
// track 0 rather than kept as a second numberless piece with the same name.
func TestPlanSplitFoldsTheLeadInIntoATrackZero(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	sheet := `FILE "rip.wav" WAVE
  TRACK 00 AUDIO
    TITLE "Secret"
    INDEX 00 00:00:00
    INDEX 01 00:01:00
  TRACK 01 AUDIO
    TITLE "One"
    INDEX 01 00:02:00
  TRACK 02 AUDIO
    TITLE "Two"
    INDEX 01 00:04:00
`
	plan, err := c.PlanSplit(ctx, rip, []byte(sheet))
	if err != nil {
		t.Fatalf("PlanSplit: %v", err)
	}
	if len(plan.Pieces) != 3 {
		t.Fatalf("%d pieces, want 3: track 0 whole, then tracks 1 and 2", len(plan.Pieces))
	}
	if p := plan.Pieces[0]; p.Track != 0 || p.Title != "Secret" || p.StartSample != 0 || p.EndSample != 88200 || p.Start != 0 {
		t.Errorf("track 0 = %+v, want \"Secret\" over [0, 88200)", p)
	}
}

// A rip that holds no audio is refused before a piece is attempted, rather
// than failing on the first one with the output directory already made.
func TestPlanSplitRefusesAnEmptyRip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.wav")
	if err := os.WriteFile(empty, mediatest.SineWAV(0, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := newOfflineClient(t).PlanSplit(ctx, empty, []byte(splitSheet))
	if !errors.Is(err, ErrUnsupportedInput) || !strings.Contains(err.Error(), "no audio") {
		t.Errorf("err = %v, want ErrUnsupportedInput saying the rip holds no audio", err)
	}
}

// A plan that states no total clears the rip's own TRACKTOTAL rather than
// leaving it under the sheet's numbers: a single-file rip tagged 1/1 would
// otherwise hand every piece "of 1".
func TestSplitClearsATrackTotalThePlanDoesNotState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := splitRip(t, dir, "rip.wav")
	if err := mediatest.TagFile(ctx, rip, "TRACKNUMBER", "1", "TRACKTOTAL", "1"); err != nil {
		t.Fatal(err)
	}
	plan, err := c.PlanSplit(ctx, rip, []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	plan.TrackTotal = 0
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
		t.Fatalf("Split: %v", err)
	}
	if n, total := pieceTag(t, ctx, outs[1], tag.TrackNumber), pieceTag(t, ctx, outs[1], tag.TrackTotal); n != "2" || total != "" {
		t.Errorf("piece 2 is %q of %q, want 2 of nothing", n, total)
	}
}

// A split holds each piece to the length its plan was checked against. A
// Matroska rip states its length as a duration nothing checked, and one that
// under-declares (here by half) still holds every track the sheet names. The
// plan measures the rip and places all three, so each piece has to be cut
// against that measurement too: the rip's own headers refuse a track past the
// length they claim, with the pieces before it already written.
func TestSplitHoldsPiecesToTheMeasuredLength(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := filepath.Join(dir, "rip.mka")
	if _, err := c.Process(ctx, ProcessRequest{
		Input:       splitRip(t, dir, "rip.wav"),
		ProcessSpec: ProcessSpec{Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatFLAC}},
	}); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	// Halve the Info Duration: element 0x4489 holding an 8-byte float.
	whole, err := os.ReadFile(rip)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(whole[:min(len(whole), 4096)], []byte{0x44, 0x89, 0x88})
	if at < 0 {
		t.Fatal("no Duration element in the fixture's head")
	}
	d := math.Float64frombits(binary.BigEndian.Uint64(whole[at+3:]))
	binary.BigEndian.PutUint64(whole[at+3:], math.Float64bits(d/2))
	if err := os.WriteFile(rip, whole, 0o644); err != nil {
		t.Fatal(err)
	}

	samples := func(path string) int64 {
		t.Helper()
		a, _ := mustProbeFile(t, c, path).AudioStream()
		return a.Samples
	}
	if declared := samples(rip); declared >= 176400 {
		t.Fatalf("the rip declares %d samples; the fixture no longer under-declares past track 3's start", declared)
	}

	plan, err := c.PlanSplit(ctx, rip, []byte(splitSheet))
	if err != nil {
		t.Fatalf("PlanSplit: %v, want the plan made against the measured length", err)
	}
	if plan.Duration != 6*time.Second {
		t.Errorf("Duration = %v, want the measured 6s", plan.Duration)
	}
	// A plan rebuilt from its exported fields, as a caller that stored one
	// would hand it back, carries no measurement. Split takes one itself
	// rather than hold the pieces to the header.
	rebuilt := &SplitPlan{
		Input: plan.Input, SheetFile: plan.SheetFile, Rate: plan.Rate, Duration: plan.Duration,
		Album: plan.Album, Pieces: plan.Pieces, Skipped: plan.Skipped, TrackTotal: plan.TrackTotal,
	}
	for name, p := range map[string]*SplitPlan{"planned": plan, "rebuilt": rebuilt} {
		outs := []string{filepath.Join(dir, name+"-1.flac"), filepath.Join(dir, name+"-2.flac"), filepath.Join(dir, name+"-3.flac")}
		if _, err := c.Split(ctx, p, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
			t.Fatalf("Split of the %s plan: %v, want every piece the plan placed written", name, err)
		}
		for i, out := range outs {
			if got := samples(out); got != 88200 {
				t.Errorf("%s plan: piece %d holds %d samples, want 88200", name, i+1, got)
			}
		}
	}
}

// A measurement is about one rip. A plan pointed at another file after it was
// made is held to that file's own length, not to the one the plan measured.
func TestSplitDoesNotCarryAMeasurementToAnotherRip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	plan, err := c.PlanSplit(ctx, splitRip(t, dir, "rip.wav"), []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	// As if the first rip had measured longer than it is.
	plan.measured = media.Measured{Samples: 10 * 44100}
	other := splitRip(t, dir, "other.wav")
	plan.Input = other
	held, err := plan.held(ctx, c.engine())
	if err != nil || !reflect.DeepEqual(held, media.Measured{}) {
		t.Errorf("held = %+v, %v; want the other rip's own exact length to bound the pieces", held, err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
		t.Fatalf("Split: %v", err)
	}
}

// The rip's findings repeat on every piece whose read meets them, and one made
// when the rip is opened repeats on all of them, so they cannot say which
// piece the damage fell in. The engine's count can: a hole is counted by the
// piece it falls in and a rip cut short by the piece that runs to its end, and
// that piece is the one the warning names.
func TestSplitNamesThePieceThatLostAudio(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	rip := filepath.Join(dir, "rip.flac")
	if _, err := c.Process(ctx, ProcessRequest{
		Input:       splitRip(t, dir, "rip.wav"),
		ProcessSpec: ProcessSpec{Output: ToFile(rip), Transcode: &TranscodeSpec{Format: FormatFLAC}},
	}); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	whole, err := os.ReadFile(rip)
	if err != nil {
		t.Fatal(err)
	}
	// Cut short inside track 3, which starts at 4 s of 6.
	short := filepath.Join(dir, "short.flac")
	if err := os.WriteFile(short, whole[:len(whole)*85/100], 0o644); err != nil {
		t.Fatal(err)
	}
	// A stretch overwritten inside track 2, which runs from 2 s to 4 s.
	holed := filepath.Join(dir, "holed.flac")
	damaged := slices.Clone(whole)
	for i := range 512 {
		damaged[len(damaged)/2+i] = 0xA5
	}
	if err := os.WriteFile(holed, damaged, 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, rip string
		piece     int    // the piece that lost audio, from 1
		count     string // the engine's line for what it lost
		others    string // how the fold counts the pieces that only repeat the findings
		truncated bool   // the loss is off the end, not a hole
	}{
		{"cut short", short, 3, "short of the length its source declares", "(and 2 more tracks)", true},
		{"a hole", holed, 2, "silence where damage took the audio", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := c.PlanSplit(ctx, tc.rip, []byte(splitSheet))
			if err != nil {
				t.Fatalf("PlanSplit: %v", err)
			}
			out := t.TempDir()
			outs := []string{filepath.Join(out, "1.flac"), filepath.Join(out, "2.flac"), filepath.Join(out, "3.flac")}
			res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
			if err != nil {
				t.Fatalf("Split: %v, want the pieces written with the damage warned", err)
			}
			var damage []Warning
			for _, w := range res.Warnings {
				if w.Code == WarnInputDamage {
					damage = append(damage, w)
				}
			}
			if len(damage) != 1 {
				t.Fatalf("input-damage warnings = %+v, want one", res.Warnings)
			}
			detail := damage[0].Detail
			if want := filepath.Base(outs[tc.piece-1]) + ": the input is damaged: "; !strings.HasPrefix(detail, want) {
				t.Errorf("detail = %q, want it to name piece %d, the one that lost audio", detail, tc.piece)
			}
			if !strings.Contains(detail, tc.count) {
				t.Errorf("detail = %q, want the piece's own count (%q)", detail, tc.count)
			}
			if tc.others != "" && !strings.HasSuffix(detail, tc.others) {
				t.Errorf("detail = %q, want it to end %q", detail, tc.others)
			}
			// The same fact as numbers, on the piece it belongs to alone.
			if len(res.InputLoss) != len(outs) {
				t.Fatalf("InputLoss has %d entries, want one per piece", len(res.InputLoss))
			}
			for i, l := range res.InputLoss {
				switch {
				case i != tc.piece-1:
					if l != nil {
						t.Errorf("piece %d counts %+v, want nil: its span lost nothing", i+1, l)
					}
				case l == nil || l.SampleRate != 44100:
					t.Errorf("piece %d counts %+v, want its own loss at 44100 Hz", i+1, l)
				case tc.truncated != (l.TruncatedSamples > 0) || tc.truncated == (l.LostSamples > 0):
					t.Errorf("piece %d counts %+v, want truncated=%v", i+1, *l, tc.truncated)
				}
			}
		})
	}
}
