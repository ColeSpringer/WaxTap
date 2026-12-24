package waxtap

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image/color"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// apev2Framed is an APEv2 tag with a header and a footer, as mp3gain, kid3
// and mutagen write one behind an MP3.
func apev2Framed(items ...[2]string) []byte {
	var body []byte
	for _, it := range items {
		body = binary.LittleEndian.AppendUint32(body, uint32(len(it[1])))
		body = binary.LittleEndian.AppendUint32(body, 0)
		body = append(append(append(body, it[0]...), 0), it[1]...)
	}
	frame := func(flags uint32) []byte {
		b := []byte("APETAGEX")
		b = binary.LittleEndian.AppendUint32(b, 2000)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(body)+32))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(items)))
		b = binary.LittleEndian.AppendUint32(b, flags)
		return append(b, make([]byte, 8)...)
	}
	return slices.Concat(frame(0xA0000000), body, frame(0x80000000))
}

// joinedChapters writes one MP3 of 2 s chapters joined end to end, each
// closed by an APEv2 tag of its own title and mp3gain's record: an audiobook
// whose chapters were leveled one by one and then concatenated.
func joinedChapters(t *testing.T, c *Client, dir string, titles ...string) string {
	t.Helper()
	chapter, err := os.ReadFile(toneFixture(t, c, dir, "chapter.mp3", FormatMP3))
	if err != nil {
		t.Fatal(err)
	}
	var book []byte
	for _, title := range titles {
		book = slices.Concat(book, chapter, apev2Framed(
			[2]string{"Title", title}, [2]string{"MP3GAIN_UNDO", "+004,+004,N"}, [2]string{"REPLAYGAIN_TRACK_GAIN", "-3.00 dB"}))
	}
	in := filepath.Join(dir, "book.mp3")
	if err := os.WriteFile(in, book, 0o644); err != nil {
		t.Fatal(err)
	}
	return in
}

// MP3 chapters joined end to end play as one file, and each keeps the tag it
// was given. A player reads the one the file ends with, so the carry does
// too: WaxLabel lists every chapter's values side by side, and taking them
// all gave the output three titles. The chapters whose tags go unread are
// counted and said.
func TestCarryTagsReadsAJoinedMP3sClosingTag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := joinedChapters(t, c, dir, "One", "Two", "Three")

	out := filepath.Join(dir, "book.flac")
	res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
	if err != nil {
		t.Fatal(err)
	}
	doc := parseOutput(t, out)
	if v, _ := doc.Get(tag.Title); !slices.Equal(v, []string{"Three"}) {
		t.Errorf("output TITLE = %q, want the closing tag's alone", v)
	}
	if d := doc.Properties().Duration(); d < 5900*time.Millisecond {
		t.Errorf("output plays %v, want all three 2 s chapters", d)
	}
	if res.TagCarry == nil || res.TagCarry.JoinedTags != 2 {
		t.Fatalf("TagCarry = %+v, want 2 joined streams counted", res.TagCarry)
	}
	if it := carryItem(t, res.TagCarry, CarryField, string(tag.Title)); it.Count != 1 || it.Disposition != DispositionCarried {
		t.Errorf("TagCarry TITLE = %+v, want 1 carried", it)
	}
	if d := warningDetail(res, WarnTagCarry); !strings.Contains(d, "the tags of 2 joined streams were not read") {
		t.Errorf("tag-carry-incomplete = %q, want the unread streams counted", d)
	}
	if hasWarning(res, WarnInputDamage) {
		t.Errorf("tags between joined files read as damage: %+v", res.Warnings)
	}
}

// mp3gain's record of the steps it moved an MP3's frames by is true of those
// frames alone, so a re-encode leaves it off with the ReplayGain beside it,
// an MP3 output included: `mp3gain -u` on that one would undo a change its
// frames never had.
func TestCarryTagsLeavesMP3GainsRecordOffAReEncode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	keys := []string{"MP3GAIN_MINMAX", "MP3GAIN_ALBUM_MINMAX", "MP3GAIN_UNDO", "REPLAYGAIN_TRACK_GAIN"}
	in := mp3WithAPE(t, c, dir, 2, map[string]string{
		"MP3GAIN_MINMAX": "110,200", "MP3GAIN_ALBUM_MINMAX": "105,210", "MP3GAIN_UNDO": "+004,+004,N", "REPLAYGAIN_TRACK_GAIN": "-6.50 dB",
	}, nil)

	for _, tc := range []struct {
		name string
		spec TranscodeSpec
	}{
		{"out.flac", TranscodeSpec{Format: FormatFLAC}},
		{"out.mp3", TranscodeSpec{Format: FormatMP3, Force: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, tc.name)
			res, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &tc.spec}})
			if err != nil {
				t.Fatal(err)
			}
			doc := parseOutput(t, out)
			for _, k := range keys {
				if v, ok := doc.Get(tag.Key(k)); ok {
					t.Errorf("output %s = %q, want it left off", k, v)
				}
				if it := carryItem(t, res.TagCarry, CarryField, k); it.Disposition != DispositionExcluded {
					t.Errorf("TagCarry %s = %+v, want excluded", k, it)
				}
			}
			if v, _ := doc.Get(tag.Title); !slices.Equal(v, []string{"Own Title"}) {
				t.Errorf("output TITLE = %q, want the source's", v)
			}
			if hasWarning(res, WarnTagCarry) {
				t.Errorf("values the audio no longer matches warned: %+v", res.Warnings)
			}
		})
	}
}

// A packet copy puts back what describes the audio, which it did not touch,
// and leaves off what names the container an earlier copy of it was in: the
// statistics mkvmerge keeps of a Matroska track and an MP4's brand, which
// ffmpeg writes into the Ogg file it converts either to. Matroska stores no
// tag under a statistics name, so a copy into it used to report them put back
// where the file held none.
func TestCarryTagsRemuxLeavesAncestorStampsOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := toneFixture(t, c, dir, "in.opus", FormatOpus)
	stamps := []string{"BPS", "DURATION", "NUMBER_OF_FRAMES", "NUMBER_OF_BYTES", "_STATISTICS_TAGS", "MAJOR_BRAND"}
	pairs := []string{"TITLE", "A Song", "REPLAYGAIN_TRACK_GAIN", "-3.00 dB", "ENCODER_OPTIONS", "--bitrate 96"}
	for _, k := range stamps {
		pairs = append(pairs, k, "1")
	}
	if err := mediatest.TagFile(ctx, in, pairs...); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"out.mka", "out.ogg"} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(dir, name)
			res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatCopy}}})
			if err != nil {
				t.Fatal(err)
			}
			if res.Transcoded {
				t.Fatal("the copy re-encoded")
			}
			doc := parseOutput(t, out)
			for _, k := range []string{"TITLE", "REPLAYGAIN_TRACK_GAIN", "ENCODER_OPTIONS"} {
				if _, ok := doc.Get(tag.Key(k)); !ok {
					t.Errorf("output lacks %s, which the copy still holds true", k)
				}
				if it := carryItem(t, res.TagCarry, CarryField, k); it.Disposition != DispositionCarried {
					t.Errorf("TagCarry %s = %+v, want carried", k, it)
				}
			}
			for _, k := range stamps {
				if v, ok := doc.Get(tag.Key(k)); ok {
					t.Errorf("output %s = %q, want it left off", k, v)
				}
				if it := carryItem(t, res.TagCarry, CarryField, k); it.Disposition != DispositionExcluded {
					t.Errorf("TagCarry %s = %+v, want excluded", k, it)
				}
			}
			if hasWarning(res, WarnTagCarry) {
				t.Errorf("stamps of a file that is gone warned: %+v", res.Warnings)
			}
		})
	}
}

// chainedRip writes a chained Ogg file of the links given, each a 2 s tone in
// its own format with its own title: a recording of a stream.
func chainedRip(t *testing.T, c *Client, dir string, formats ...TranscodeFormat) (path string, links [][]byte) {
	t.Helper()
	ctx := context.Background()
	for i, f := range formats {
		p := toneFixture(t, c, dir, "link"+string(rune('a'+i))+".ogg", f)
		if err := mediatest.TagFile(ctx, p, "TITLE", "Song "+string(rune('A'+i))); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		links = append(links, b)
	}
	chain, err := mediatest.ChainOgg(links...)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, "rip.ogg")
	if err := os.WriteFile(path, chain, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, links
}

// A rip of a radio stream holds a song a link, each with its own tags. Every
// link plays, the first one's tags are the file's, and the rest are counted
// as unread.
func TestCarryTagsCountsAChainedRipsLaterSongs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, _ := chainedRip(t, c, dir, FormatVorbis, FormatVorbis, FormatVorbis)

	out := filepath.Join(dir, "rip.flac")
	res, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
	if err != nil {
		t.Fatal(err)
	}
	doc := parseOutput(t, out)
	if v, _ := doc.Get(tag.Title); !slices.Equal(v, []string{"Song A"}) {
		t.Errorf("output TITLE = %q, want the first link's", v)
	}
	if d := doc.Properties().Duration(); d < 5900*time.Millisecond {
		t.Errorf("output plays %v, want all three 2 s links", d)
	}
	if res.TagCarry == nil || res.TagCarry.JoinedTags != 2 {
		t.Errorf("TagCarry = %+v, want 2 joined streams counted", res.TagCarry)
	}
	if d := warningDetail(res, WarnTagCarry); !strings.Contains(d, "the tags of 2 joined streams were not read") {
		t.Errorf("tag-carry-incomplete = %q, want the unread streams counted", d)
	}
	if res.InputLoss != nil || res.UnplayedBytes != 0 {
		t.Errorf("InputLoss = %+v, UnplayedBytes = %d; want neither: every link played", res.InputLoss, res.UnplayedBytes)
	}
}

// toneFile is the bytes of ms of a tone in the format given, titled where title
// is not "".
func toneFile(t *testing.T, c *Client, f TranscodeFormat, ext string, ms, channels int, title string) []byte {
	t.Helper()
	ctx, dir := context.Background(), t.TempDir()
	wav, out := filepath.Join(dir, "in.wav"), filepath.Join(dir, "out"+ext)
	if err := os.WriteFile(wav, mediatest.ToneWAVMs(440, ms, channels, 44100), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: f}}}); err != nil {
		t.Fatal(err)
	}
	if title != "" {
		if err := mediatest.TagFile(ctx, out, "TITLE", title); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// recording writes songs, each an Ogg file, as one chained file in dir.
func recording(t *testing.T, dir, name string, songs ...[]byte) string {
	t.Helper()
	chain, err := mediatest.ChainOgg(songs...)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, name)
	if err := os.WriteFile(in, chain, 0o644); err != nil {
		t.Fatal(err)
	}
	return in
}

// cutTo runs a cut of in that keeps [from, to) and nothing else.
func cutTo(t *testing.T, c *Client, in, out string, from, to time.Duration, spec ProcessSpec) *Result {
	t.Helper()
	cut := CutSpec{}
	if spec.Cut != nil {
		cut = *spec.Cut
	}
	if from > 0 {
		cut.Ranges = append(cut.Ranges, TimeRange{Start: 0, End: from})
	}
	cut.Ranges = append(cut.Ranges, TimeRange{Start: to, End: time.Hour})
	spec.Cut, spec.Output = &cut, ToFile(out)
	res, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: spec})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A cut of a rip is tagged from the song it keeps, not from the one the file
// opens with: the first song it holds more than half of, so that cut points a
// little off the joins change nothing, or, for a clip, the song it is a clip
// of. The other songs it holds a real part of are the ones whose tags it lacks.
func TestCutTakesTheTagsOfTheSongItKeeps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, _ := chainedRip(t, c, dir, FormatVorbis, FormatVorbis, FormatVorbis) // 2 s each
	const ms = time.Millisecond

	for _, tc := range []struct {
		name     string
		from, to time.Duration
		title    string
		unread   int
	}{
		{"the second song", 2000 * ms, 4000 * ms, "Song B", 0},
		{"the second and a little of its neighbors", 1700 * ms, 4300 * ms, "Song B", 0},
		{"a clip of the third", 4500 * ms, 5000 * ms, "Song C", 0},
		{"a clip across a join, most of it the second's", 3300 * ms, 4100 * ms, "Song B", 0},
		{"a clip across a join, a good part of it the third's", 3300 * ms, 4300 * ms, "Song B", 1},
		{"the last two", 2000 * ms, 6000 * ms, "Song B", 1},
		{"all but the start of the first", 500 * ms, 6000 * ms, "Song A", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".flac")
			res := cutTo(t, c, in, out, tc.from, tc.to, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
			if v, _ := parseOutput(t, out).Get(tag.Title); !slices.Equal(v, []string{tc.title}) {
				t.Errorf("output TITLE = %q, want %q", v, tc.title)
			}
			if res.TagCarry == nil || res.TagCarry.JoinedTags != tc.unread {
				t.Fatalf("TagCarry = %+v, want %d joined streams counted", res.TagCarry, tc.unread)
			}
			want := map[int]string{1: "the tags of a joined stream were not read", 2: "the tags of 2 joined streams were not read"}[tc.unread]
			if d := warningDetail(res, WarnTagCarry); (want == "") != (d == "") || !strings.Contains(d, want) {
				t.Errorf("tag-carry-incomplete = %q, want %q", d, want)
			}
		})
	}
	t.Run("two spans of one song", func(t *testing.T) {
		out := filepath.Join(dir, "spans.flac")
		res := cutTo(t, c, in, out, 2000*ms, 4000*ms, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC},
			Cut: &CutSpec{Ranges: []TimeRange{{Start: 2800 * ms, End: 3200 * ms}}}})
		if res.TagCarry == nil {
			t.Fatalf("TagCarry = nil; warnings = %+v", res.Warnings)
		}
		if v, _ := parseOutput(t, out).Get(tag.Title); !slices.Equal(v, []string{"Song B"}) || res.TagCarry.JoinedTags != 0 {
			t.Errorf("output TITLE = %q, %d streams unread; want Song B, and none", v, res.TagCarry.JoinedTags)
		}
	})
}

// A cut is titled by what most of its audio is. A station's ident is a song of
// its own that a cut keeps whole or not at all, and it titles nothing beside a
// longer part of a song. Every song the cut keeps a real part of is counted
// where the output lacks its tags.
func TestCutIsTitledByWhatMostOfItIs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := recording(t, dir, "rip.ogg", toneFile(t, c, FormatVorbis, ".ogg", 4000, 2, "Song A"), toneFile(t, c, FormatVorbis, ".ogg", 400, 2, "Ident"),
		toneFile(t, c, FormatVorbis, ".ogg", 4000, 2, "Song B"), toneFile(t, c, FormatVorbis, ".ogg", 2000, 2, "Song C"))
	const ms = time.Millisecond

	for _, tc := range []struct {
		name     string
		from, to time.Duration
		cut      *CutSpec
		title    string
		unread   int
	}{
		{"the end of a song and the ident behind it", 2200 * ms, 4400 * ms, nil, "Song A", 1},
		{"an ident and the start of the song behind it", 4000 * ms, 5800 * ms, nil, "Song B", 1},
		{"an ident and the song behind it", 4000 * ms, 8400 * ms, nil, "Song B", 1},
		{"half of each of two songs", 2000 * ms, 6400 * ms, nil, "Song A", 2},
		{"a song, and a second of the next", 4400 * ms, 9000 * ms, nil, "Song B", 0},
		{"parts of two songs blended into a whole one", 2000 * ms, 10400 * ms, &CutSpec{Crossfade: 200 * ms, Ranges: []TimeRange{{Start: 3000 * ms, End: 7400 * ms}}}, "Song C", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".flac")
			res := cutTo(t, c, in, out, tc.from, tc.to, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}, Cut: tc.cut})
			if v, _ := parseOutput(t, out).Get(tag.Title); !slices.Equal(v, []string{tc.title}) {
				t.Errorf("output TITLE = %q, want %q", v, tc.title)
			}
			if res.TagCarry == nil || res.TagCarry.JoinedTags != tc.unread || hasWarning(res, WarnTagCarry) != (tc.unread > 0) {
				t.Errorf("TagCarry = %+v, warnings %+v; want %d songs counted and said", res.TagCarry, res.Warnings, tc.unread)
			}
		})
	}
}

// Each song of a chained recording is a file of its own, so a cut that stays in
// one copies that song's packets, under cut points as fine as WaxTap states
// where the songs start. One that reaches into another song decodes, since no
// copy carries two songs' headers.
func TestCutCopiesOneSongOfAChainedRecording(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, links := chainedRip(t, c, dir, FormatOpus, FormatOpus, FormatOpus, FormatVorbis) // 2 s each, the last in a codec that does not play on
	const ms = time.Millisecond

	alone, err := c.Process(ctx, ProcessRequest{Input: filepath.Join(dir, "linkb.ogg"), ProcessSpec: ProcessSpec{
		Output: ToFile(filepath.Join(dir, "alone.opus")), Transcode: &TranscodeSpec{Format: FormatCopy}}})
	if err != nil {
		t.Fatal(err)
	}
	song, err := os.ReadFile(alone.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		from, to time.Duration
	}{
		{"at its joins", 2000 * ms, 4000 * ms},
		{"at its joins as stated to the millisecond", 2000*ms - 400*time.Microsecond, 4000*ms + 400*time.Microsecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := cutTo(t, c, in, filepath.Join(dir, "b.opus"), tc.from, tc.to, ProcessSpec{Cut: &CutSpec{Mode: CutCopy}})
			got, err := os.ReadFile(res.OutputPath)
			if err != nil {
				t.Fatal(err)
			}
			if res.Transcoded || res.CutMode != CutCopy || !bytes.Equal(got, song) {
				t.Errorf("Transcoded = %v, CutMode = %v, %d bytes; want the %d-byte copy of the song's own file", res.Transcoded, cutModeOf(res), len(got), len(song))
			}
			if a := int64(len(links[0])); !slices.Equal(res.JoinedStreams, []JoinedStream{{0, 2000 * ms, a, a + int64(len(links[1])), false}}) {
				t.Errorf("JoinedStreams = %+v, want the second song alone", res.JoinedStreams)
			}
			// The last link is not this cut's to miss, nor any other song's tags.
			if res.UnplayedBytes != 0 || hasWarning(res, WarnTagCarry) || hasWarning(res, WarnCutDecoded) {
				t.Errorf("UnplayedBytes = %d, warnings %+v; want nothing the output lacks", res.UnplayedBytes, res.Warnings)
			}
			if err := os.Remove(res.OutputPath); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("two spans of the last, to the end of what plays", func(t *testing.T) {
		out := filepath.Join(dir, "c.opus")
		res := cutTo(t, c, in, out, 4200*ms, 6000*ms, ProcessSpec{Cut: &CutSpec{Ranges: []TimeRange{{Start: 4900 * ms, End: 5300 * ms}}}})
		if res.Transcoded || hasWarning(res, WarnCutDecoded) {
			t.Fatalf("Transcoded = %v, warnings %+v; want the packets copied", res.Transcoded, res.Warnings)
		}
		if v, _ := parseOutput(t, out).Get(tag.Title); !slices.Equal(v, []string{"Song C"}) {
			t.Errorf("output TITLE = %q, want Song C", v)
		}
		// 1.8 s less the 0.4 s taken out, and under a packet at the join.
		if d := parseOutput(t, out).Properties().Duration(); d > 1400*ms || d < 1360*ms || (res.OutputFormat.Duration-d).Abs() > ms {
			t.Errorf("output plays %v, stated as %v; want 1.4 s less the snap", d, res.OutputFormat.Duration)
		}
		if res.UnplayedBytes != int64(len(links[3])) {
			t.Errorf("UnplayedBytes = %d, want the stream behind the song's %d", res.UnplayedBytes, len(links[3]))
		}
		if got := res.JoinedStreams; len(got) != 1 || got[0].Start != 0 || (got[0].Duration-res.OutputFormat.Duration).Abs() > ms {
			t.Errorf("JoinedStreams = %+v, want the song once, for all the output plays", got)
		}
	})
	t.Run("two songs", func(t *testing.T) {
		res := cutTo(t, c, in, filepath.Join(dir, "two.opus"), 2000*ms, 6000*ms, ProcessSpec{})
		if d := warningDetail(res, WarnCutDecoded); !res.Transcoded || !strings.Contains(d, "more than one link of a chained stream") {
			t.Errorf("Transcoded = %v, cut-decoded %q; want a decode that says the cut keeps two links", res.Transcoded, d)
		}
		_, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "refused.opus")),
			Cut: &CutSpec{Mode: CutCopy, Ranges: []TimeRange{{Start: 0, End: 1900 * ms}}}}})
		if !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "more than one link of a chained stream") {
			t.Errorf("err = %v, want the copy refused for the links it keeps", err)
		}
	})
}

// Damage inside a song that a cut copies is told once, at its place in the
// recording: the song's own file is read behind the walk that found it.
func TestCutOfADamagedSongTellsItOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, links := chainedRip(t, c, dir, FormatOpus, FormatOpus)
	b, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	// A byte of the second song's middle page.
	at := len(links[0]) + bytes.LastIndex(links[1][:len(links[1])/2], []byte("OggS")) + 100
	b[at] ^= 0xff
	if err := os.WriteFile(in, b, 0o644); err != nil {
		t.Fatal(err)
	}
	res := cutTo(t, c, in, filepath.Join(dir, "b.opus"), 2*time.Second, 4*time.Second, ProcessSpec{})
	d := warningDetail(res, WarnInputDamage)
	if res.Transcoded || strings.Count(d, "damaged page") != 1 {
		t.Errorf("Transcoded = %v, input-damage = %q; want a copy, its one bad page told once", res.Transcoded, d)
	}
}

// A station's songs need not share a layout. One copied out of a recording that
// opens in stereo keeps its own, and nothing was folded to get it there.
func TestCutCopiesAMonoSongOfAStereoRecording(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	var links [][]byte
	for i, channels := range []int{2, 1} {
		wav, out := filepath.Join(dir, "in.wav"), filepath.Join(dir, "link"+string(rune('a'+i))+".opus")
		if err := os.WriteFile(wav, mediatest.SineWAV(2, channels), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatOpus}}}); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		links = append(links, b)
	}
	chain, err := mediatest.ChainOgg(links...)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "rip.opus")
	if err := os.WriteFile(in, chain, 0o644); err != nil {
		t.Fatal(err)
	}

	res := cutTo(t, c, in, filepath.Join(dir, "mono.opus"), 2*time.Second, 4*time.Second, ProcessSpec{})
	if a, _ := mustProbeFile(t, c, res.OutputPath).AudioStream(); res.Transcoded || a.Channels != 1 {
		t.Fatalf("Transcoded = %v, %d channels; want the mono song's packets", res.Transcoded, a.Channels)
	}
	if d := warningDetail(res, WarnImplicitDownmix); d != "" {
		t.Errorf("implicit-downmix = %q, want none: nothing was encoded", d)
	}
}

// A downmix is of the song a cut keeps, whatever layout the recording opens in: a
// stereo one behind a mono one is folded, which no copy does, and the request
// that named the fold is told nothing of it. A song with nothing to fold copies.
func TestCutFoldsAStereoSongOfAMonoRecording(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := recording(t, dir, "rip.opus", toneFile(t, c, FormatOpus, ".opus", 2000, 1, "Mono"), toneFile(t, c, FormatOpus, ".opus", 2000, 2, "Stereo"))
	mono := ProcessSpec{Downmix: true, Channels: LayoutMono}

	for _, tc := range []struct {
		name     string
		from     time.Duration
		spec     ProcessSpec
		channels int
		encoded  bool
	}{
		{"the stereo song, folded", 2 * time.Second, mono, 1, true},
		{"the stereo song as it is", 2 * time.Second, ProcessSpec{}, 2, false},
		{"the mono song", 0, mono, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := cutTo(t, c, in, filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".opus"), tc.from, tc.from+2*time.Second, tc.spec)
			if a, _ := mustProbeFile(t, c, res.OutputPath).AudioStream(); a.Channels != tc.channels || res.Transcoded != tc.encoded {
				t.Errorf("%d channels, Transcoded = %v; want %d and %v", a.Channels, res.Transcoded, tc.channels, tc.encoded)
			}
			if d := warningDetail(res, WarnCutDecoded); d != "" {
				t.Errorf("cut-decoded = %q, want none", d)
			}
		})
	}
}

// cutModeOf is the mode a result says rendered its cut, "" for none.
func cutModeOf(res *Result) string {
	if !res.CutApplied {
		return ""
	}
	return map[CutMode]string{CutCopy: "copy", CutCopyExact: "copy-exact", CutAccurate: "accurate"}[res.CutMode]
}

// A song a station named nothing for has no tags to give: the ones the rip
// opens with are another song's, whether or not a later one has its own.
func TestCutOfAnUntaggedSongTakesNoOthersTags(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	song := func(title string) []byte {
		p := toneFixture(t, c, dir, "song.ogg", FormatVorbis)
		if title != "" {
			if err := mediatest.TagFile(ctx, p, "TITLE", title); err != nil {
				t.Fatal(err)
			}
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		return b
	}
	a, untagged, last := song("Song A"), song(""), song("Song C")

	for _, tc := range []struct {
		name  string
		songs [][]byte
		to    time.Duration // of a cut from the second song's start
		title []string
	}{
		{"alone", [][]byte{a, untagged, last}, 4 * time.Second, nil},
		{"with the next", [][]byte{a, untagged, last}, 6 * time.Second, []string{"Song C"}},
		{"behind the one tagged song", [][]byte{a, untagged}, 4 * time.Second, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain, err := mediatest.ChainOgg(tc.songs...)
			if err != nil {
				t.Fatal(err)
			}
			in, out := filepath.Join(dir, tc.name+".ogg"), filepath.Join(dir, tc.name+".flac")
			if err := os.WriteFile(in, chain, 0o644); err != nil {
				t.Fatal(err)
			}
			res := cutTo(t, c, in, out, 2*time.Second, tc.to, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
			if v, _ := parseOutput(t, out).Get(tag.Title); !slices.Equal(v, tc.title) {
				t.Errorf("output TITLE = %q, want %q", v, tc.title)
			}
			if d := warningDetail(res, WarnTagCarry); d != "" {
				t.Errorf("tag-carry-incomplete = %q, want none: nothing was left behind", d)
			}
		})
	}
}

// Joined chapters that each open with a tag of their own and close with an
// APEv2 one: a reader takes the tag the file opens with, the first chapter's, so
// what that one lacks is filled from the tag the same chapter ends with. The tag
// the file ends with is another's: filling from it gave the output the first
// chapter's title beside the last one's track number. A cut to a chapter reads
// that one's file, both its tags.
func TestCarryTagsKeepsOneChaptersTagsWhereTheFileOpensWithATag(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	var book []byte
	for i, title := range []string{"One", "Two"} {
		p := toneFixture(t, c, dir, "ch"+title+".mp3", FormatMP3)
		if err := mediatest.TagFile(ctx, p, "TITLE", title); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		book = slices.Concat(book, b, apev2Framed([2]string{"Track", string(rune('1' + i))}, [2]string{"Composer", "Composer " + title}))
	}
	in := filepath.Join(dir, "book.mp3")
	if err := os.WriteFile(in, book, 0o644); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "book.flac")
	res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
	if err != nil {
		t.Fatal(err)
	}
	doc := parseOutput(t, out)
	if v, _ := doc.Get(tag.Title); !slices.Equal(v, []string{"One"}) {
		t.Errorf("output TITLE = %q, want the tag the file opens with", v)
	}
	for k, want := range map[tag.Key]string{tag.TrackNumber: "1", tag.Composer: "Composer One"} {
		if v, _ := doc.Get(k); !slices.Equal(v, []string{want}) {
			t.Errorf("output %s = %q, want the first chapter's %q", k, v, want)
		}
	}
	for i, title := range []string{"One", "Two"} {
		cut := cutTo(t, c, in, filepath.Join(dir, title+".flac"), time.Duration(i)*2*time.Second, time.Duration(i+1)*2*time.Second, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
		doc := parseOutput(t, cut.OutputPath)
		for k, want := range map[tag.Key]string{tag.Title: title, tag.TrackNumber: string(rune('1' + i)), tag.Composer: "Composer " + title} {
			if v, _ := doc.Get(k); !slices.Equal(v, []string{want}) {
				t.Errorf("chapter %s's %s = %q, want %q", title, k, v, want)
			}
		}
	}
	if res.TagCarry == nil || res.TagCarry.JoinedTags != 1 {
		t.Errorf("TagCarry = %+v, want the closing chapter counted unread", res.TagCarry)
	}
}

// A cut of joined MP3 or ADTS files is tagged from the file it keeps, wherever
// that one's tags lie: in front of it, as an ID3v2 tag does, or behind it, as an
// APEv2 or an ID3v1 one does. A book tagged as a whole, in front or behind, has
// one tag for all its chapters, and any cut of it carries that.
func TestCutOfJoinedFilesTakesTheOneItKeeps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	bare := func(name string, f TranscodeFormat) []byte {
		b, err := os.ReadFile(toneFixture(t, c, dir, name, f))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	mp3, aac := bare("bare.mp3", FormatMP3), bare("bare.aac", FormatAAC)
	// opened is audio opening with an ID3v2 tag of one field, and front one of
	// a title.
	opened := func(ext string, audio []byte, key, value string) []byte {
		p := filepath.Join(dir, "front"+ext)
		if err := os.WriteFile(p, audio, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := mediatest.TagFile(ctx, p, key, value); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	front := func(ext string, audio []byte, title string) []byte { return opened(ext, audio, "TITLE", title) }
	stamped := opened(".mp3", mp3, "ENCODER", "Lavf62.3.100") // as ffmpeg leaves a file given no tags
	ape := func(title string) []byte {
		return apev2Framed([2]string{"Title", title}, [2]string{"Composer", "Composer of " + title})
	}
	v1 := func(title string) []byte { return id3v1(title, "Someone", "", "", "", 0, 255) }

	for _, tc := range []struct {
		name, ext string
		chapters  [3][]byte
		titles    [3]string // of a cut to each chapter, "" for none
		whole     string    // of the whole
		unread    int       // of the whole
	}{
		{"an intro nobody tagged", ".mp3", [3][]byte{mp3, front(".mp3", mp3, "Two"), front(".mp3", mp3, "Three")}, [3]string{"", "Two", "Three"}, "", 2},
		{"an intro a muxer stamped, the rest tagged at both ends", ".mp3", [3][]byte{stamped, slices.Concat(front(".mp3", mp3, "Two"), v1("Two")), slices.Concat(front(".mp3", mp3, "Three"), v1("Three"))}, [3]string{"", "Two", "Three"}, "Three", 1},
		{"one in the middle nobody tagged", ".mp3", [3][]byte{front(".mp3", mp3, "One"), mp3, front(".mp3", mp3, "Three")}, [3]string{"One", "", "Three"}, "One", 1},
		{"ADTS, an intro nobody tagged", ".aac", [3][]byte{aac, front(".aac", aac, "Two"), front(".aac", aac, "Three")}, [3]string{"", "Two", "Three"}, "", 2},
		{"tagged in front", ".mp3", [3][]byte{front(".mp3", mp3, "One"), front(".mp3", mp3, "Two"), front(".mp3", mp3, "Three")}, [3]string{"One", "Two", "Three"}, "One", 2},
		{"tagged behind", ".mp3", [3][]byte{slices.Concat(mp3, ape("One")), slices.Concat(mp3, ape("Two")), slices.Concat(mp3, ape("Three"))}, [3]string{"One", "Two", "Three"}, "Three", 2},
		{"stamped in front, tagged behind", ".mp3", [3][]byte{slices.Concat(stamped, ape("One")), slices.Concat(stamped, ape("Two")), slices.Concat(stamped, ape("Three"))}, [3]string{"One", "Two", "Three"}, "Three", 2},
		{"tagged behind in ID3v1", ".mp3", [3][]byte{slices.Concat(mp3, v1("One")), slices.Concat(mp3, v1("Two")), slices.Concat(mp3, v1("Three"))}, [3]string{"One", "Two", "Three"}, "Three", 2},
		{"tagged as a whole in front", ".mp3", [3][]byte{front(".mp3", mp3, "Book"), mp3, mp3}, [3]string{"Book", "Book", "Book"}, "Book", 0},
		{"tagged as a whole behind", ".mp3", [3][]byte{mp3, mp3, slices.Concat(mp3, ape("Book"))}, [3]string{"Book", "Book", "Book"}, "Book", 0},
		{"tagged behind, then as a whole", ".mp3", [3][]byte{front(".mp3", slices.Concat(mp3, ape("One")), "Book"), slices.Concat(mp3, ape("Two")), slices.Concat(mp3, v1("Book"))}, [3]string{"Book", "Two", "Book"}, "Book", 2},
		{"ADTS, tagged in front", ".aac", [3][]byte{front(".aac", aac, "One"), front(".aac", aac, "Two"), front(".aac", aac, "Three")}, [3]string{"One", "Two", "Three"}, "One", 2},
		{"ADTS, tagged behind", ".aac", [3][]byte{slices.Concat(aac, ape("One")), slices.Concat(aac, ape("Two")), slices.Concat(aac, ape("Three"))}, [3]string{"One", "Two", "Three"}, "Three", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			in := filepath.Join(dir, "book"+tc.ext)
			if err := os.WriteFile(in, slices.Concat(tc.chapters[0], tc.chapters[1], tc.chapters[2]), 0o644); err != nil {
				t.Fatal(err)
			}
			check := func(res *Result, title string, unread int) {
				t.Helper()
				if v, _ := parseOutput(t, res.OutputPath).Get(tag.Title); !slices.Equal(v, []string{title}) && (title != "" || v != nil) {
					t.Errorf("%s: TITLE = %q, want %q", filepath.Base(res.OutputPath), v, title)
				}
				if title == "" && unread == 0 {
					if res.TagCarry != nil && res.TagCarry.JoinedTags != 0 || hasWarning(res, WarnTagCarry) {
						t.Errorf("%s: TagCarry = %+v, warnings %+v; want nothing said of a chapter with no tags", filepath.Base(res.OutputPath), res.TagCarry, res.Warnings)
					}
					return
				}
				if v, ok := parseOutput(t, res.OutputPath).Get(tag.Composer); ok && !slices.Equal(v, []string{"Composer of " + title}) {
					t.Errorf("%s: COMPOSER = %q beside the title %q, another recording's", filepath.Base(res.OutputPath), v, title)
				}
				if res.TagCarry == nil || res.TagCarry.JoinedTags != unread {
					t.Errorf("%s: TagCarry = %+v, want %d streams counted", filepath.Base(res.OutputPath), res.TagCarry, unread)
				}
			}
			whole, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "whole.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
			if err != nil {
				t.Fatal(err)
			}
			check(whole, tc.whole, tc.unread)
			for i, title := range tc.titles {
				from := time.Duration(i) * 2 * time.Second
				spec, name := ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}}, "cut"+string(rune('1'+i))+".flac"
				if tc.ext == ".aac" { // whose packets a cut copies
					spec, name = ProcessSpec{Cut: &CutSpec{Mode: CutCopy}}, "cut"+string(rune('1'+i))+".m4a"
				}
				// A little into each neighbor, as cut points timed by hand are.
				unread := 0
				if tc.titles[i] == "Book" && tc.name == "tagged behind, then as a whole" && i == 0 {
					unread = 1 // the first chapter's own, which the book's tag went over
				}
				check(cutTo(t, c, in, filepath.Join(dir, name), max(from-300*time.Millisecond, 0), from+2300*time.Millisecond, spec), title, unread)
			}
		})
	}
}

// A book tagged once it was joined has a tag in front that is the whole's, and
// the files behind the first keep their own. Its chapters are listed there on the
// book's timeline, so any cut keeps those it holds, and a cut that holds several
// files is still of the book, by its tag. One file cut out is tagged by its own,
// and so is each piece of a split; the first file's own tag went when the book's
// was put over it, so its piece has the sheet's title or none.
func TestCutOfABookTaggedOnceItWasJoined(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newOfflineClient(t)
	part := func(title string) []byte { return toneFile(t, c, FormatMP3, ".mp3", 2000, 2, title) }
	const sec = time.Second
	listed := []waxlabel.Chapter{{Title: "Ch 1", End: 2 * sec}, {Title: "Ch 2", Start: 2 * sec, End: 4 * sec}, {Title: "Ch 3", Start: 4 * sec, End: 6 * sec}}

	for _, tc := range []struct {
		name         string
		first        []byte
		title, album string // of the book, "" for one nobody tagged as a whole
		behind       []byte // the tagger's ID3v1 tag, at the end of the file
		chapters     []waxlabel.Chapter
		lastTwo      string    // the title of a cut to the last two files
		firstCut     string    // of a cut to the first
		pieces       [3]string // of a split by a sheet that names no titles
	}{
		{"with its chapters listed", part(""), "The Book, Unabridged", "The Book", nil, listed, "The Book, Unabridged", "The Book, Unabridged", [3]string{"", "Two", "Three"}},
		{"over a first file that ends with its own tag", slices.Concat(part(""), id3v1("One", "Someone", "The Book", "", "", 1, 255)), "The Book, Unabridged", "The Book", nil, nil, "The Book, Unabridged", "The Book, Unabridged", [3]string{"", "Two", "Three"}},
		{"by its album's name", part(""), "The Book", "The Book", nil, nil, "The Book", "The Book", [3]string{"", "Two", "Three"}},
		{"in front and behind", part(""), "The Book, Unabridged and Read Aloud", "The Book", id3v1("The Book, Unabridged and Read Aloud", "Someone", "The Book", "", "", 0, 255), nil, "The Book, Unabridged and Read Aloud", "The Book, Unabridged and Read Aloud", [3]string{"", "Two", "Three"}},
		{"not at all", part("One"), "", "", nil, nil, "Two", "One", [3]string{"One", "Two", "Three"}},
		{"not at all, each file at both ends", slices.Concat(part("One"), id3v1("One", "", "", "", "", 1, 255)), "", "", id3v1("Three", "", "", "", "", 3, 255), nil, "Two", "One", [3]string{"One", "Two", "Three"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			in := filepath.Join(dir, "book.mp3")
			if err := os.WriteFile(in, slices.Concat(tc.first, part("Two"), part("Three")), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.title != "" {
				doc := parseOutput(t, in)
				plan, err := doc.Edit().Set(tag.Title, tc.title).Set(tag.Album, tc.album).SetChapters(tc.chapters...).Prepare()
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
					t.Fatal(err)
				}
			}
			appendTo(t, in, tc.behind)
			check := func(name, path, title string, from, to int) {
				t.Helper()
				doc := parseOutput(t, path)
				if v, _ := doc.Get(tag.Title); !slices.Equal(v, []string{title}) && (title != "" || v != nil) {
					t.Errorf("%s: TITLE = %q, want %q", name, v, title)
				}
				var got, want []string
				for _, ch := range doc.Chapters() {
					got = append(got, ch.Title+" at "+ch.Start.String())
				}
				if tc.chapters != nil {
					for i := from; i < to; i++ {
						want = append(want, listed[i].Title+" at "+(listed[i].Start-listed[from].Start).String())
					}
				}
				if !slices.Equal(got, want) {
					t.Errorf("%s: chapters %q, want %q", name, got, want)
				}
			}
			for _, cut := range []struct {
				name     string
				from, to int // files
				title    string
			}{{"the first", 0, 1, tc.firstCut}, {"the second", 1, 2, "Two"}, {"the last two", 1, 3, tc.lastTwo}, {"the first two", 0, 2, tc.firstCut}} {
				res := cutTo(t, c, in, filepath.Join(dir, strings.ReplaceAll(cut.name, " ", "-")+".flac"), time.Duration(cut.from)*2*sec, time.Duration(cut.to)*2*sec, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
				check(cut.name, res.OutputPath, cut.title, cut.from, cut.to)
			}
			sheet := "FILE \"book.mp3\" MP3\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    INDEX 01 00:02:00\n  TRACK 03 AUDIO\n    INDEX 01 00:04:00\n"
			plan, err := c.PlanSplit(ctx, in, []byte(sheet))
			if err != nil {
				t.Fatal(err)
			}
			outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
			if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
				t.Fatal(err)
			}
			for i, title := range tc.pieces {
				check("piece "+string(rune('1'+i)), outs[i], title, i, i+1)
			}
		})
	}
}

// One file out of a book tagged once it was joined is that file by its title, its
// numbers and its lyrics, and of the book by the rest: the album's fields and the
// cover are the book's, over what the file was tagged with before, and what else
// the book's tag says fills what the file's lacks. The pieces of a split are one
// album then, under one cover.
func TestCutOfOneFileKeepsTheBooksFields(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	cover := func(shade uint8) waxlabel.Picture {
		return waxlabel.Picture{Type: waxlabel.PicFrontCover, MIME: "image/png", Data: mediatest.PNGBytes(mediatest.SolidCover(8, 8, color.RGBA{shade, 0, 0, 255}))}
	}
	tagAs := func(path string, pic waxlabel.Picture, pairs ...string) {
		t.Helper()
		ed := parseOutput(t, path).Edit().ClearPictures().AddPicture(pic)
		for i := 0; i < len(pairs); i += 2 {
			ed.Set(tag.Key(pairs[i]), pairs[i+1])
		}
		plan, err := ed.Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
			t.Fatal(err)
		}
	}
	var book []byte
	for i, title := range []string{"One", "Two", "Three"} {
		p := filepath.Join(dir, title+".mp3")
		if err := os.WriteFile(p, toneFile(t, c, FormatMP3, ".mp3", 2000, 2, ""), 0o644); err != nil {
			t.Fatal(err)
		}
		pairs := []string{"TITLE", title, "ARTIST", "Reader " + title, "ALBUM", "old name", "RECORDINGDATE", "2001", "TRACKNUMBER", string(rune('1' + i)), "TRACKTOTAL", "3"}
		if i == 0 {
			pairs = append(pairs, "LYRICS", "the first one's words")
		}
		tagAs(p, cover(10), pairs...)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		book = slices.Concat(book, b)
	}
	in := filepath.Join(dir, "book.mp3")
	if err := os.WriteFile(in, book, 0o644); err != nil {
		t.Fatal(err)
	}
	tagAs(in, cover(200), "TITLE", "The Book", "ARTIST", "An Author", "ALBUM", "The Book", "ALBUMARTIST", "An Author", "RECORDINGDATE", "2024", "NARRATOR", "A Narrator", "SERIES", "The Series")

	check := func(name, path, title string, tc *TagCarry) {
		t.Helper()
		doc := parseOutput(t, path)
		for k, want := range map[tag.Key]string{tag.Title: title, tag.Artist: "Reader Two", tag.TrackNumber: "2", tag.TrackTotal: "3", tag.Lyrics: "",
			tag.Album: "The Book", tag.AlbumArtist: "An Author", tag.RecordingDate: "2024", tag.Narrator: "A Narrator", "SERIES": "The Series"} {
			if v, _ := doc.Get(k); !slices.Equal(v, []string{want}) && (want != "" || v != nil) {
				t.Errorf("%s: %s = %q, want %q", name, k, v, want)
			}
		}
		if pics := doc.Pictures(); len(pics) != 1 || !bytes.Equal(pics[0].Data, cover(200).Data) {
			t.Errorf("%s: %d pictures, want the book's cover alone", name, len(pics))
		}
		seen := map[string]int{}
		for _, it := range tc.Items {
			if seen[string(rune(it.Kind))+it.Key]++; seen[string(rune(it.Kind))+it.Key] > 1 || it.Kind == CarryPictures && it.Count != 1 {
				t.Errorf("%s: the report states %+v beside another", name, it)
			}
		}
	}
	out := filepath.Join(dir, "cut.flac")
	res := cutTo(t, c, in, out, 2*time.Second, 4*time.Second, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
	check("a cut", out, "Two", res.TagCarry)

	plan, err := c.PlanSplit(ctx, in, []byte(strings.NewReplacer("PERFORMER \"Test Performer\"\n", "", "    PERFORMER \"Guest\"\n", "").Replace(splitSheet)))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	split, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatal(err)
	}
	check("a piece", outs[1], "Two", split.TagCarry[1])
}

// The parts of one tale share its title, each at both ends, and differ by number.
// That the input ends with the title it opens with does not make the first part's
// tag the whole's: a cut without that part is numbered from the first it holds.
func TestCutOfPartsOfOneTitle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	const title = "The Tale"
	var tale []byte
	for i := range 3 {
		p := filepath.Join(dir, "part.mp3")
		if err := os.WriteFile(p, toneFile(t, c, FormatMP3, ".mp3", 2000, 2, title), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := mediatest.TagFile(ctx, p, "ALBUM", "Tales", "TRACKNUMBER", string(rune('1'+i))); err != nil {
			t.Fatal(err)
		}
		appendTo(t, p, id3v1(title, "", "Tales", "", "", byte(1+i), 255))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		tale = slices.Concat(tale, b)
	}
	in, out := filepath.Join(dir, "tale.mp3"), filepath.Join(dir, "rest.flac")
	if err := os.WriteFile(in, tale, 0o644); err != nil {
		t.Fatal(err)
	}
	cutTo(t, c, in, out, 2*time.Second, 6*time.Second, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
	if v, _ := parseOutput(t, out).Get(tag.TrackNumber); !slices.Equal(v, []string{"2"}) {
		t.Errorf("the last two parts are number %q, want the first of them, 2", v)
	}
}

// An ID3v1 tag keeps 30 characters of a name. A sheet that names the same
// performer whole says more than the piece's own tag, and so does the tag of the
// book a chapter was joined into.
func TestAWholeNameGoesOverOneCutShort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	const name = "The Imaginary Philharmonic Orchestra"
	audio := toneFile(t, c, FormatMP3, ".mp3", 2000, 2, "")
	in := filepath.Join(dir, "rip.mp3")
	if err := os.WriteFile(in, slices.Concat(audio, id3v1("One", name, "", "", "", 1, 255), audio, id3v1("Two", "Someone Else", "", "", "", 2, 255)), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := c.PlanSplit(ctx, in, []byte("PERFORMER \""+name+"\"\nFILE \"rip.mp3\" MP3\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    INDEX 01 00:02:00\n"))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac")}
	if _, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{name, "Someone Else"} {
		if v, _ := parseOutput(t, outs[i]).Get(tag.Artist); !slices.Equal(v, []string{want}) {
			t.Errorf("piece %d ARTIST = %q, want %q", i+1, v, want)
		}
	}

	book := filepath.Join(dir, "book.mp3")
	if err := os.WriteFile(book, slices.Concat(audio, id3v1("One", name, "", "", "", 1, 255), audio, id3v1("Two", name, "", "", "", 2, 255), audio, id3v1("Three", "Someone Else", "", "", "", 3, 255)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mediatest.TagFile(ctx, book, "TITLE", "The Book", "ARTIST", name); err != nil {
		t.Fatal(err)
	}
	for i, want := range [][2]string{{"Two", name}, {"Three", "Someone Else"}} {
		out := filepath.Join(dir, want[0]+".flac")
		cutTo(t, c, book, out, time.Duration(i+1)*2*time.Second, time.Duration(i+2)*2*time.Second, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
		title, _ := parseOutput(t, out).Get(tag.Title)
		artist, _ := parseOutput(t, out).Get(tag.Artist)
		if !slices.Equal(title, want[:1]) || !slices.Equal(artist, want[1:]) {
			t.Errorf("chapter %d is %q by %q, want %q", i+2, title, artist, want)
		}
	}
}

// A chapter tool gives a joined book a tag in front of chapters alone. A cut to a
// file nobody tagged has those to carry and nothing else.
func TestCutOfAnUntaggedFileKeepsTheBooksChapters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	audio := toneFile(t, c, FormatMP3, ".mp3", 2000, 2, "")
	in := filepath.Join(dir, "book.mp3")
	if err := os.WriteFile(in, slices.Concat(audio, audio, audio, id3v1("Three", "", "", "", "", 3, 255), audio, id3v1("Four", "", "", "", "", 4, 255)), 0o644); err != nil {
		t.Fatal(err)
	}
	const sec = time.Second
	plan, err := parseOutput(t, in).Edit().SetChapters(waxlabel.Chapter{Title: "Ch 1", End: 2 * sec}, waxlabel.Chapter{Title: "Ch 2", Start: 2 * sec, End: 4 * sec}, waxlabel.Chapter{Title: "Ch 3", Start: 4 * sec, End: 8 * sec}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct{ title, chapter string }{{"", "Ch 1"}, {"", "Ch 2"}, {"Three", "Ch 3"}} {
		out := filepath.Join(dir, "cut"+string(rune('1'+i))+".flac")
		cutTo(t, c, in, out, time.Duration(i)*2*sec, time.Duration(i+1)*2*sec, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
		doc := parseOutput(t, out)
		if chs := doc.Chapters(); len(chs) != 1 || chs[0].Title != want.chapter || chs[0].Start != 0 {
			t.Errorf("file %d: chapters = %+v, want %s alone", i+1, chs, want.chapter)
		}
		if v, _ := doc.Get(tag.Title); (want.title != "" || v != nil) && !slices.Equal(v, []string{want.title}) {
			t.Errorf("file %d: TITLE = %q, want %q", i+1, v, want.title)
		}
	}
}

// What plays of joined files ends where the layout changes. The tags of a file
// that does not play are not the output's, though the input ends with them, and
// neither are two files' at once.
func TestCarryTagsLeavesTheTagsOfWhatDoesNotPlay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	chapter := func(ext string, f TranscodeFormat, channels, rate int, title string) []byte {
		wav, out := filepath.Join(dir, "in.wav"), filepath.Join(dir, "chapter"+ext)
		if err := os.WriteFile(wav, mediatest.ToneWAV(440, 4, channels, rate), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: f, Force: true}}}); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(out); err != nil {
			t.Fatal(err)
		}
		return slices.Concat(b, apev2Framed([2]string{"Title", title}, [2]string{"Track", title}))
	}
	for _, tc := range []struct {
		name, ext      string
		format         TranscodeFormat
		channels, rate int // of the file that does not play
	}{
		{"MP3, then mono", ".mp3", FormatMP3, 1, 44100}, {"MP3, then 48 kHz", ".mp3", FormatMP3, 2, 48000},
		{"ADTS, then mono", ".aac", FormatAAC, 1, 44100}, {"ADTS, then 48 kHz", ".aac", FormatAAC, 2, 48000},
	} {
		one, two, other := chapter(tc.ext, tc.format, 2, 44100, "1"), chapter(tc.ext, tc.format, 2, 44100, "2"), chapter(tc.ext, tc.format, tc.channels, tc.rate, "3")
		for _, book := range []struct {
			name  string
			parts [][]byte
			from  time.Duration // of a cut, 0 for none
			title string
		}{
			{"one plays", [][]byte{one, other}, 0, "1"},
			{"two play", [][]byte{one, two, other}, 0, "2"},
			{"two play, cut to the second", [][]byte{one, two, other}, 4 * time.Second, "2"},
		} {
			t.Run(tc.name+", "+book.name, func(t *testing.T) {
				dir := t.TempDir()
				in := filepath.Join(dir, "book"+tc.ext)
				if err := os.WriteFile(in, slices.Concat(book.parts...), 0o644); err != nil {
					t.Fatal(err)
				}
				spec := ProcessSpec{Output: ToFile(filepath.Join(dir, "out.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}
				if book.from > 0 {
					spec.Cut = &CutSpec{Ranges: []TimeRange{{Start: 0, End: book.from}}}
				}
				res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: spec})
				if err != nil {
					t.Fatal(err)
				}
				doc := parseOutput(t, res.OutputPath)
				for _, k := range []tag.Key{tag.Title, tag.TrackNumber} {
					if v, _ := doc.Get(k); !slices.Equal(v, []string{book.title}) {
						t.Errorf("%s = %q, want the last chapter that plays, %q", k, v, book.title)
					}
				}
			})
		}
	}
}

// A level is true of the audio it was measured on. Chapters leveled one by one
// and then joined hold one each, and a copy of the whole takes none of them for
// its own.
func TestCopyOfJoinedFilesKeepsNoOnesLevel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	var book []byte
	for i, gain := range []string{"-1.00 dB", "-9.00 dB"} {
		p := toneFixture(t, c, dir, "ch"+string(rune('1'+i))+".aac", FormatAAC)
		if err := mediatest.TagFile(ctx, p, "TITLE", "Chapter "+string(rune('1'+i))); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		book = slices.Concat(book, b, apev2Framed([2]string{"REPLAYGAIN_TRACK_GAIN", gain}))
	}
	in := filepath.Join(dir, "book.aac")
	if err := os.WriteFile(in, book, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "book.m4a")), Transcode: &TranscodeSpec{Format: FormatCopy}}})
	if err != nil {
		t.Fatal(err)
	}
	doc := parseOutput(t, res.OutputPath)
	if v, _ := doc.Get(tag.Title); res.Transcoded || !slices.Equal(v, []string{"Chapter 1"}) {
		t.Errorf("Transcoded = %v, TITLE = %q; want a copy with the tag the file opens with", res.Transcoded, v)
	}
	if v, ok := doc.Get("REPLAYGAIN_TRACK_GAIN"); ok {
		t.Errorf("REPLAYGAIN_TRACK_GAIN = %q on both chapters, want none", v)
	}
}

// A book joined from files and then tagged and leveled as one has a tag at each
// end, both the whole's: what the front one lacks is filled from the other, and
// its level goes with a copy, whose audio it still describes. Files leveled one
// by one before they were joined end in a tag each, and none of those is the
// whole's.
func TestCarryTagsReadsBothTagsOfAJoinedBook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	tagged := func(key, value string) []byte {
		p := toneFixture(t, c, dir, "part.aac", FormatAAC)
		if err := mediatest.TagFile(ctx, p, key, value); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		return b
	}
	front, stamped := tagged("TITLE", "Book"), tagged("ENCODER", "Lavf62.3.100") // as ffmpeg stamps a part it was given no tags for
	level := [2]string{"REPLAYGAIN_TRACK_GAIN", "-4.00 dB"}

	for _, tc := range []struct {
		name     string
		book     []byte
		composer []string
		gain     []string // of a copy
	}{
		{"tagged and leveled as one", slices.Concat(front, stamped, stamped, apev2Framed([2]string{"Composer", "Someone"}, level)), []string{"Someone"}, []string{"-4.00 dB"}},
		{"leveled part by part", slices.Concat(front, apev2Framed(level), stamped, apev2Framed(level), stamped, apev2Framed(level)), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			in := filepath.Join(dir, "book.aac")
			if err := os.WriteFile(in, tc.book, 0o644); err != nil {
				t.Fatal(err)
			}
			whole, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "whole.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
			if err != nil {
				t.Fatal(err)
			}
			copied, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "copy.m4a")), Transcode: &TranscodeSpec{Format: FormatCopy}}})
			if err != nil {
				t.Fatal(err)
			}
			part := cutTo(t, c, in, filepath.Join(dir, "part.flac"), 2*time.Second, 4*time.Second, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
			for _, res := range []*Result{whole, copied, part} {
				if n := len(res.JoinedStreams); res != part && n != 3 {
					t.Fatalf("%d joined streams, want 3", n)
				}
				gain := tc.gain
				if res != copied {
					gain = nil // the level of audio that was encoded again
				}
				doc := parseOutput(t, res.OutputPath)
				for k, want := range map[tag.Key][]string{tag.Title: {"Book"}, tag.Composer: tc.composer, "REPLAYGAIN_TRACK_GAIN": gain} {
					if v, _ := doc.Get(k); !slices.Equal(v, want) {
						t.Errorf("%s: %s = %q, want %q", filepath.Base(res.OutputPath), k, v, want)
					}
				}
			}
		})
	}
}

// Only audio behind a tag ends what a file's tags are read from. Padding there
// hides nothing: the tag behind it is the file's.
func TestCarryTagsReadsATagBehindPadding(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := toneFixture(t, c, dir, "in.mp3", FormatMP3)
	appendTo(t, in, slices.Concat(apev2Framed([2]string{"MP3GAIN_UNDO", "+004,+004,N"}), make([]byte, 1024), id3v1("A Title", "Someone", "", "", "", 0, 255)))
	res, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "out.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := parseOutput(t, res.OutputPath).Get(tag.Title); !slices.Equal(v, []string{"A Title"}) {
		t.Errorf("output TITLE = %q, want the ID3v1 tag's", v)
	}
}

// A stream whose end no read met, as one behind the length a file's head states
// is, runs to the end of the file, where its tag lies.
func TestTagSourceOfAStreamWithNoEndMet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := joinedChapters(t, c, dir, "One", "Two")
	fi, err := os.Stat(in)
	if err != nil {
		t.Fatal(err)
	}
	half := fi.Size() / 2
	from := c.readTagSource(context.Background(), in, []media.JoinedStream{{Duration: 2 * time.Second, End: half, Unread: true}, {Start: 2 * time.Second, Offset: half, End: -1}}, nil)
	if from.src == nil || from.err != nil {
		t.Fatalf("the source did not read: %+v", from)
	}
	if got := legacyFloorOf(from.src, from.ends, ownAudioDrop).values[tag.Title]; !slices.Equal(got, []string{"Two"}) {
		t.Errorf("the closing title = %q, want the last file's", got)
	}
}

// A result lists each stream once, for as long as the output plays it, however
// many spans of it a cut kept. Under a millisecond of a neighbor, which a cut
// point read off where a stream starts leaves, is no stream of the output's, and
// one whose end no read met runs to the end of the file.
func TestResultListsEachStreamOnce(t *testing.T) {
	const ms = time.Millisecond
	from := tagSource{size: 900, joined: []media.JoinedStream{{Offset: 0, End: 300, Unread: true}, {Offset: 300, End: 600}, {Offset: 600, End: -1, Unread: true}}}
	played := []media.JoinedStream{
		{Duration: 400 * time.Microsecond, Offset: 0, End: 300},
		{Start: 400 * time.Microsecond, Duration: 1000 * ms, Offset: 300, End: 600}, {Start: 900 * ms, Duration: 500 * ms, Offset: 300, End: 600}, // blended by a crossfade
		{Start: 1400 * ms, Duration: 2000 * ms, Offset: 600, End: -1},
	}
	want := []JoinedStream{
		{Start: 400 * time.Microsecond, Duration: 1400*ms - 400*time.Microsecond, ByteStart: 300, ByteEnd: 600},
		{Start: 1400 * ms, Duration: 2000 * ms, ByteStart: 600, ByteEnd: 900, TagsUnread: true},
	}
	if got := from.joinedStreams(played); !slices.Equal(got, want) {
		t.Errorf("joinedStreams = %+v, want %+v", got, want)
	}
	if got := from.joinedStreams(nil); got != nil {
		t.Errorf("an output of one stream lists %+v", got)
	}
}

// Chapters joined from downloads, one of which broke off: the lengths their
// headers state are taken for the book's, so it ends before its last chapters do.
// The run says that audio is missing, and each listed stream has an end. When the
// engine plays such a book whole, this goes with media.Loss.BehindNote
// (docs/deferred-work.md).
func TestProcessSaysAJoinedBookDidNotPlayOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	chapter := toneFile(t, c, FormatMP3, ".mp3", 2000, 2, "")
	for _, tc := range []struct {
		name  string
		short int // bytes the second chapter lacks
	}{{"whole", 0}, {"cut-short", 3000}} {
		t.Run(tc.name, func(t *testing.T) {
			in := filepath.Join(dir, tc.name+".mp3")
			if err := os.WriteFile(in, slices.Concat(chapter, chapter[:len(chapter)-tc.short], chapter), 0o644); err != nil {
				t.Fatal(err)
			}
			res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, tc.name+".flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
			if err != nil {
				t.Fatal(err)
			}
			const note = "the files joined into it state 4s of audio, and what they hold past that did not play"
			if d := warningDetail(res, WarnInputDamage); strings.Contains(d, note) != (tc.short > 0) {
				t.Errorf("input-damage = %q; the rest of the book told: want %v", d, tc.short > 0)
			}
			for _, s := range res.JoinedStreams {
				if s.ByteEnd <= s.ByteStart || s.ByteEnd > fileSize(in) {
					t.Errorf("a stream of bytes [%d, %d) in a file of %d", s.ByteStart, s.ByteEnd, fileSize(in))
				}
			}
		})
	}
}

// A debug line about a carry names the file the tags came from. The output's
// name is a staging one until it is published.
func TestTagCarryLogsNameTheInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	in := toneFixture(t, newOfflineClient(t), dir, "song.ogg", FormatVorbis)
	if err := mediatest.TagFile(context.Background(), in, "TITLE", "A Song"); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	c, err := New(Options{Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "out.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}}); err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(log.String()) {
		if strings.Contains(line, "tag carry: ") && !strings.Contains(line, "from="+strconv.Quote(in)) && !strings.Contains(line, "from="+in) {
			t.Errorf("a line that does not name %s: %s", filepath.Base(in), line)
		}
	}
	if !strings.Contains(log.String(), "tag carry: ") {
		t.Error("the carry logged nothing")
	}
}

// What marks a file as tagged is a tag that says something of the recording. A
// muxer stamps a file it was given no tags for, mp3gain leaves its figures, and
// an ID3v1 tag has a genre whether it was given one or not.
func TestKeySpeaks(t *testing.T) {
	for k, want := range map[tag.Key]bool{tag.Title: true, tag.Album: true, tag.TrackNumber: true, tag.Comment: true,
		tag.Genre: false, tag.Encoder: false, "ENCODER_OPTIONS": false, "REPLAYGAIN_TRACK_GAIN": false, "R128_TRACK_GAIN": false, "MP3GAIN_UNDO": false} {
		if got := keySpeaks(k); got != want {
			t.Errorf("keySpeaks(%s) = %v, want %v", k, got, want)
		}
	}
}

// The stream an output is tagged from, over the shapes joined files come in: u
// marks a stream with tags no reader of the whole takes, and reads the one whose
// it does.
func TestTaggingStream(t *testing.T) {
	const s = time.Second
	streams := func(marks string) []media.JoinedStream { // 10 s each
		var out []media.JoinedStream
		for i, m := range marks {
			out = append(out, media.JoinedStream{Start: time.Duration(i) * 10 * s, Duration: 10 * s, Offset: int64(i), End: int64(i + 1), Unread: m == 'u'})
		}
		return out
	}
	cut := func(keeps ...time.Duration) *appliedCut {
		c := &appliedCut{total: 30 * s}
		for i := 0; i < len(keeps); i += 2 {
			c.keeps = append(c.keeps, cutrange.Range{Start: keeps[i], End: keeps[i+1]})
		}
		return c
	}
	for _, tc := range []struct {
		name  string
		marks string
		cut   *appliedCut
		reads int
		whole bool
		from  int // -1 for the file's own tags
		held  []int
		own   bool
	}{
		{"a recording, uncut", "-uu", nil, 0, false, -1, []int{0, 1, 2}, false},
		{"its first song", "-uu", cut(0, 10*s), 0, false, 0, []int{0}, true},
		{"its second, and a little of its third", "-uu", cut(10*s, 22*s), 0, false, 1, []int{1}, true},
		{"its second, and a quarter as much of its third", "-uu", cut(10*s, 22500*time.Millisecond), 0, false, 1, []int{1, 2}, false},
		{"its first and last", "-uu", cut(0, 10*s, 20*s, 30*s), 0, false, 0, []int{0, 2}, false},
		{"all but its start", "-uu", cut(4*s, 30*s), 0, false, -1, []int{0, 1, 2}, false},
		{"all but most of its first", "-uu", cut(6*s, 30*s), 0, false, 1, []int{0, 1, 2}, false},
		{"a clip", "-uu", cut(12*s, 14*s), 0, false, 1, []int{1}, false},
		{"a clip across a join", "-uu", cut(8*s, 13*s), 0, false, 1, []int{0, 1}, false},
		{"an untagged song", "--u", cut(10*s, 20*s), 0, false, 1, []int{1}, true},
		{"an untagged song and a tagged one", "--u", cut(10*s, 30*s), 0, false, 2, []int{1, 2}, false},
		{"a song of a recording tagged at its start alone", "---", cut(10*s, 20*s), 0, false, 1, []int{1}, true},
		{"chapters tagged behind, uncut", "uu-", nil, 2, false, -1, []int{0, 1, 2}, false},
		{"their first", "uu-", cut(0, 10*s), 2, false, 0, []int{0}, true},
		{"their last two", "uu-", cut(10*s, 30*s), 2, false, 1, []int{1, 2}, false},
		{"their last", "uu-", cut(20*s, 30*s), 2, false, 2, []int{2}, true},
		{"chapters behind an untagged one", "-uu", cut(20*s, 30*s), -1, false, 2, []int{2}, true},
		{"a chapter of a book tagged as a whole", "---", cut(10*s, 20*s), -1, true, -1, []int{1}, false},
		{"the first of a book tagged over its chapters' tags", "uuu", cut(0, 10*s), -1, true, -1, []int{0}, false},
		{"its second", "uuu", cut(10*s, 20*s), -1, true, 1, []int{1}, true},
		{"its last two", "uuu", cut(10*s, 30*s), -1, true, -1, []int{1, 2}, false},
		{"its one untagged chapter", "u-u", cut(10*s, 20*s), -1, true, -1, []int{1}, false},
	} {
		if from, held, own := taggingStream(streams(tc.marks), tc.cut, tc.reads, tc.whole); from != tc.from || own != tc.own || !slices.Equal(held, tc.held) {
			t.Errorf("%s: from %d, holds %v, own %v; want %d, %v, %v", tc.name, from, held, own, tc.from, tc.held, tc.own)
		}
	}
}

// chapteredFiles writes 2 s MP3s joined end to end, each with a title, two
// chapters and two timed lines of its own.
func chapteredFiles(t *testing.T, c *Client, dir string, titles ...string) string {
	t.Helper()
	ctx := context.Background()
	var book []byte
	for _, title := range titles {
		p := toneFixture(t, c, dir, "ch"+title+".mp3", FormatMP3)
		doc, err := waxlabel.ParseFile(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := doc.Edit().Set(tag.Title, title).
			SetChapters(waxlabel.Chapter{Title: title + " a", End: 1200 * time.Millisecond}, waxlabel.Chapter{Title: title + " b", Start: 1200 * time.Millisecond, End: 2 * time.Second}).
			SetSyncedLyrics(waxlabel.SyncedLyrics{Language: "eng", Lines: []waxlabel.SyncedLine{{Text: title + " opens"}, {Time: 500 * time.Millisecond, Text: title + " line"}}}).Prepare()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		book = slices.Concat(book, b)
	}
	in := filepath.Join(dir, "book.mp3")
	if err := os.WriteFile(in, book, 0o644); err != nil {
		t.Fatal(err)
	}
	return in
}

// A list of chapters in front of joined files is the first one's or the whole's,
// told by where it ends. The first file's own may state its end a second late, as
// a length rounded up does.
func TestRunsPast(t *testing.T) {
	const s = time.Second
	first := 2400 * time.Millisecond
	for _, tc := range []struct {
		name string
		chs  []waxlabel.Chapter
		want bool
	}{
		{"none", nil, false},
		{"to the first file's end", []waxlabel.Chapter{{End: s}, {Start: s, End: first}}, false},
		{"to its end rounded up", []waxlabel.Chapter{{End: s}, {Start: s, End: 3 * s}}, false},
		{"on to the second's", []waxlabel.Chapter{{End: first}, {Start: first, End: 2 * first}}, true},
		{"to a start behind it, with no ends", []waxlabel.Chapter{{}, {Start: first}, {Start: 2 * first}}, true},
	} {
		if got := runsPast(tc.chs, first); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A joined file's last chapter ends with that file, whatever the cut keeps
// behind it.
func TestCutEndsAJoinedFilesLastChapterWithIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := chapteredFiles(t, c, dir, "One", "Two", "Three")
	const ms = time.Millisecond
	for _, tc := range []struct {
		name     string
		from, to time.Duration
		title    string
		end      time.Duration // of the file on the output
	}{
		{"the last two", 2000 * ms, 6000 * ms, "Two", 2000 * ms},
		{"the last two, from inside the first of them", 2500 * ms, 6000 * ms, "Two", 1500 * ms},
		{"the first two", 0, 4000 * ms, "One", 2000 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".mp3")
			cutTo(t, c, in, out, tc.from, tc.to, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatMP3, Force: true}})
			chs := parseOutput(t, out).Chapters()
			if len(chs) != 2 || chs[1].Title != tc.title+" b" || chs[1].End != tc.end {
				t.Errorf("chapters = %+v, want %s's two, the last to %v", chs, tc.title, tc.end)
			}
		})
	}
}

// Chapters and timed lyrics in a joined file's tags count from its own first
// sample. A cut that keeps it places them on the output by where the file lies
// in the input, a little of the one in front kept or not.
func TestCutPlacesAJoinedFilesOwnChaptersAndLyrics(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := chapteredFiles(t, c, dir, "One", "Two")

	for _, tc := range []struct {
		name string
		from time.Duration // of the cut; the second file starts at 2 s
		at   time.Duration // where the output plays the second file's first sample
	}{
		{"from its start", 2 * time.Second, 0},
		{"from its start as stated to the millisecond", 2*time.Second + 400*time.Microsecond, 0},
		{"from a little ahead", 1700 * time.Millisecond, 300 * time.Millisecond},
		{"from inside it", 2400 * time.Millisecond, -400 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".mp3")
			cutTo(t, c, in, out, tc.from, 4*time.Second, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatMP3, Force: true}})
			doc := parseOutput(t, out)
			chs := doc.Chapters()
			if len(chs) != 2 || chs[0].Title != "Two a" || chs[1].Title != "Two b" {
				t.Fatalf("chapters = %+v, want the second file's two", chs)
			}
			if a, b := chs[0].Start, chs[1].Start; a != max(tc.at, 0) || b != tc.at+1200*time.Millisecond {
				t.Errorf("chapters start at %v and %v, want %v and %v", a, b, max(tc.at, 0), tc.at+1200*time.Millisecond)
			}
			want := []waxlabel.SyncedLine{{Time: tc.at, Text: "Two opens"}, {Time: tc.at + 500*time.Millisecond, Text: "Two line"}}
			if tc.at < 0 { // the cut took the first line's instant
				want = want[1:]
			}
			if sls := doc.SyncedLyrics(); len(sls) != 1 || !slices.Equal(sls[0].Lines, want) {
				t.Errorf("synced lyrics = %+v, want the second file's %+v", sls, want)
			}
		})
	}
}

// stripInfoFrame returns an engine-written MP3 without the metadata frame it
// opens with, as encoders that write none leave a file.
func stripInfoFrame(t *testing.T, mp3 []byte) []byte {
	t.Helper()
	for off := 0; off+4 <= len(mp3); off++ {
		if mp3[off] != 0xFF || mp3[off+1]&0xFE != 0xFA { // MPEG-1 Layer III
			continue
		}
		rates := [4]int{44100, 48000, 32000}
		kbps := [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
		rate, br := rates[mp3[off+2]>>2&3], kbps[mp3[off+2]>>4]
		if rate == 0 || br == 0 {
			continue
		}
		size := 144*br*1000/rate + int(mp3[off+2]>>1&1)
		if !bytes.Contains(mp3[off:off+size], []byte("Info")) && !bytes.Contains(mp3[off:off+size], []byte("Xing")) {
			t.Fatal("the fixture's first frame is no metadata frame")
		}
		return slices.Concat(mp3[:off], mp3[off+size:])
	}
	t.Fatal("no MPEG frame in the fixture")
	return nil
}

// A join is stated when the file is opened only where the first file's
// metadata frame says so. Behind a first file with none, the engine finds the
// trims at the joins part way through a copy and refuses there, in words that
// point at a Matroska output WaxTap does not write MP3 into. The copy is
// walked first, so it is declined for what the file is.
func TestProcessNamesJoinedMP3sAWalkFinds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	chapter, err := os.ReadFile(toneFixture(t, c, dir, "chapter.mp3", FormatMP3))
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "book.mp3")
	if err := os.WriteFile(in, slices.Concat(stripInfoFrame(t, chapter), chapter, chapter), 0o644); err != nil {
		t.Fatal(err)
	}
	if src, _ := mustProbeFile(t, c, in).AudioStream(); src.Samples > 0 {
		t.Fatalf("the open states %d samples, so it found the joins itself and nothing here needs the walk", src.Samples)
	}

	_, err = c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{
		Output: ToFile(filepath.Join(dir, "copy.mp3")), Transcode: &TranscodeSpec{Format: FormatCopy},
	}})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "joined end to end") || strings.Contains(err.Error(), "mka") {
		t.Errorf("err = %v, want the copy refused as joined files, with no word of Matroska", err)
	}
}

// taggedRip is chainedRip of three 2 s Vorbis songs, each with an album and a
// date of its own beside its title.
func taggedRip(t *testing.T, c *Client, dir string) string {
	t.Helper()
	ctx := context.Background()
	var links [][]byte
	for i, song := range []string{"A", "B", "C"} {
		p := toneFixture(t, c, dir, "song"+song+".ogg", FormatVorbis)
		if err := mediatest.TagFile(ctx, p, "TITLE", "Song "+song, "ARTIST", "Artist "+song, "ALBUM", "Album "+song, "ISRC", "AAAAA000001"+string(rune('0'+i)), "TRACKNUMBER", string(rune('7'+i))); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		links = append(links, b)
	}
	chain, err := mediatest.ChainOgg(links...)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "rip.ogg")
	if err := os.WriteFile(in, chain, 0o644); err != nil {
		t.Fatal(err)
	}
	return in
}

// A ripper that keeps a stream in one file writes the sheet beside it, a track
// a song. Each piece is tagged from its own song, under what the sheet states,
// so no song's album is put on another and no tags go unread; a sheet timed a
// little off the joins, as one timed by a clock is, changes nothing; and where
// the sheet names no title the song's own stands, as its artist does where the
// sheet names the disc's performer alone. The numbers are always the sheet's.
func TestSplitTagsEachPieceFromItsOwnSong(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := taggedRip(t, c, dir)

	untitled := strings.NewReplacer(`    TITLE "One"`+"\n", "", `    TITLE "Two"`+"\n", "", `    TITLE "Three"`+"\n", "", "    ISRC AAAAA0000001\n", "").Replace(splitSheet)
	for _, tc := range []struct {
		name, sheet string
		titles      [3]string
		isrcs       [3]string
	}{
		{"at the joins", splitSheet, [3]string{"One", "Two", "Three"}, [3]string{"AAAAA0000010", "AAAAA0000001", "AAAAA0000012"}},
		{"off the joins", strings.NewReplacer("INDEX 01 00:02:00", "INDEX 01 00:02:20", "INDEX 01 00:04:00", "INDEX 01 00:03:55").Replace(splitSheet),
			[3]string{"One", "Two", "Three"}, [3]string{"AAAAA0000010", "AAAAA0000001", "AAAAA0000012"}},
		{"with no titles", untitled, [3]string{"Song A", "Song B", "Song C"}, [3]string{"AAAAA0000010", "AAAAA0000011", "AAAAA0000012"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := c.PlanSplit(ctx, in, []byte(tc.sheet))
			if err != nil {
				t.Fatal(err)
			}
			out := t.TempDir()
			outs := []string{filepath.Join(out, "1.flac"), filepath.Join(out, "2.flac"), filepath.Join(out, "3.flac")}
			res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
			if err != nil {
				t.Fatalf("Split: %v", err)
			}
			for i, song := range []string{"A", "B", "C"} {
				doc := parseOutput(t, outs[i])
				for k, want := range map[tag.Key]string{tag.Title: tc.titles[i], tag.Artist: []string{"Artist A", "Guest", "Artist C"}[i], tag.Album: "Album " + song, tag.ISRC: tc.isrcs[i], tag.TrackNumber: string(rune('1' + i)), tag.TrackTotal: "3"} {
					if v, _ := doc.Get(k); !slices.Equal(v, []string{want}) {
						t.Errorf("piece %d %s = %q, want %q", i+1, k, v, want)
					}
				}
				if got := res.TagCarry[i]; got == nil || got.JoinedTags != 0 {
					t.Errorf("piece %d TagCarry = %+v, want no stream's tags unread", i+1, got)
				}
			}
			if d := warningIn(res.Warnings, WarnTagCarry); d != "" {
				t.Errorf("tag-carry-incomplete = %q, want none: every song's tags were read", d)
			}
		})
	}
}

// A result lists the streams joined into its input where the output plays them,
// each by its own bytes, and says which hold tags the output lacks: of the
// whole, of a cut, whose neighbors' few milliseconds are listed too, and of a
// packet copy. An input of one stream lists none.
func TestResultListsTheJoinedStreams(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, links := chainedRip(t, c, dir, FormatVorbis, FormatVorbis, FormatVorbis)
	a, b := int64(len(links[0])), int64(len(links[0])+len(links[1]))
	all := b + int64(len(links[2]))
	const ms = time.Millisecond
	toFLAC := ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}}

	whole, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "whole.flac")), Transcode: toFLAC.Transcode}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []JoinedStream{{0, 2000 * ms, 0, a, false}, {2000 * ms, 2000 * ms, a, b, true}, {4000 * ms, 2000 * ms, b, all, true}}; !slices.Equal(whole.JoinedStreams, want) {
		t.Errorf("the whole lists %+v, want %+v", whole.JoinedStreams, want)
	}
	cut := cutTo(t, c, in, filepath.Join(dir, "cut.flac"), 1900*ms, 4300*ms, toFLAC)
	if want := []JoinedStream{{0, 100 * ms, 0, a, true}, {100 * ms, 2000 * ms, a, b, false}, {2100 * ms, 300 * ms, b, all, true}}; !slices.Equal(cut.JoinedStreams, want) {
		t.Errorf("a cut to the second song lists %+v, want %+v", cut.JoinedStreams, want)
	}
	// At the output's own rate, and in the packets a copy moves.
	opus := cutTo(t, c, in, filepath.Join(dir, "cut.opus"), 2000*ms, 6000*ms, ProcessSpec{Transcode: &TranscodeSpec{Format: FormatOpus}})
	if want := []JoinedStream{{0, 2000 * ms, a, b, false}, {2000 * ms, 2000 * ms, b, all, true}}; !slices.Equal(opus.JoinedStreams, want) {
		t.Errorf("a cut into Opus lists %+v, want %+v", opus.JoinedStreams, want)
	}
	chapter := toneFixture(t, c, dir, "ch.aac", FormatAAC)
	if err := mediatest.TagFile(ctx, chapter, "TITLE", "Chapter"); err != nil { // what tells one file from the next
		t.Fatal(err)
	}
	adts, err := os.ReadFile(chapter)
	if err != nil {
		t.Fatal(err)
	}
	book := filepath.Join(dir, "book.aac")
	if err := os.WriteFile(book, slices.Concat(adts, adts), 0o644); err != nil {
		t.Fatal(err)
	}
	copied, err := c.Process(ctx, ProcessRequest{Input: book, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "book.m4a")), Transcode: &TranscodeSpec{Format: FormatCopy}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := copied.JoinedStreams; copied.Transcoded || len(got) != 2 || got[1].ByteStart != int64(len(adts)) || got[1].ByteEnd != int64(2*len(adts)) || got[1].Start != got[0].Duration {
		t.Errorf("a copy (transcoded %v) lists %+v, want its two files end to end", copied.Transcoded, got)
	}

	one := filepath.Join(dir, "linka.ogg")
	alone, err := c.Process(ctx, ProcessRequest{Input: one, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "one.flac")), Transcode: toFLAC.Transcode}})
	if err != nil {
		t.Fatal(err)
	}
	if alone.JoinedStreams != nil {
		t.Errorf("a file of one stream lists %+v", alone.JoinedStreams)
	}

	album, err := c.ProcessAlbum(ctx, []AlbumTrack{{Input: one, Output: filepath.Join(dir, "a1.flac")}, {Input: in, Output: filepath.Join(dir, "a2.flac")}}, -20, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatal(err)
	}
	if got := album.JoinedStreams; len(got) != 2 || got[0] != nil || !slices.Equal(got[1], whole.JoinedStreams) {
		t.Errorf("an album lists %+v, want the second track's three", got)
	}
	plan, err := c.PlanSplit(ctx, in, []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	split, err := c.Split(ctx, plan, []string{filepath.Join(dir, "p1.flac"), filepath.Join(dir, "p2.flac"), filepath.Join(dir, "p3.flac")}, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatal(err)
	}
	if want := [][]JoinedStream{{{0, 2000 * ms, 0, a, false}}, {{0, 2000 * ms, a, b, false}}, {{0, 2000 * ms, b, all, false}}}; !slices.EqualFunc(split.JoinedStreams, want, slices.Equal) {
		t.Errorf("a split lists %+v, want each piece's one", split.JoinedStreams)
	}
}

// Under a sheet that names no titles, a piece takes a song's title only where it
// is that song: more than half of it, and no other. A shorter piece of one has
// no title, as a track of a disc whose tag names the disc has none, and neither
// has a piece of several songs, which is tagged from the first and says how many
// others it lacks the tags of.
func TestSplitTitlesAPieceOnlyByTheSongItIs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := taggedRip(t, c, dir)

	plan, err := c.PlanSplit(ctx, in, []byte("FILE \"rip.ogg\" WAVE\n  TRACK 01 AUDIO\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    INDEX 01 00:00:60\n  TRACK 03 AUDIO\n    INDEX 01 00:02:00\n"))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	for i, want := range []struct {
		title, album string
		unread       int
	}{{"", "Album A", 0}, {"Song A", "Album A", 0}, {"", "Album B", 1}} { // 0.8 s of the first song, the 1.2 s left of it, and the other two
		doc := parseOutput(t, outs[i])
		if v, ok := doc.Get(tag.Title); ok != (want.title != "") || ok && !slices.Equal(v, []string{want.title}) {
			t.Errorf("piece %d TITLE = %q, want %q", i+1, v, want.title)
		}
		if v, _ := doc.Get(tag.Album); !slices.Equal(v, []string{want.album}) {
			t.Errorf("piece %d ALBUM = %q, want %q", i+1, v, want.album)
		}
		if got := res.TagCarry[i]; got == nil || got.JoinedTags != want.unread {
			t.Errorf("piece %d TagCarry = %+v, want %d songs counted", i+1, got, want.unread)
		}
	}
	if d := warningIn(res.Warnings, WarnTagCarry); !strings.Contains(d, "3.flac") || !strings.Contains(d, "the tags of a joined stream were not read") {
		t.Errorf("tag-carry-incomplete = %q, want the third piece named and its song counted", d)
	}
}

// A rip that goes on in a stream its track does not play: the piece that runs
// to the track's end counts it, the split's one input-note leads with it, and
// a sheet that times tracks inside that stream is refused for that.
func TestSplitSaysARipGoesOnInAStreamThatDoesNotPlay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)

	t.Run("split", func(t *testing.T) {
		in, links := chainedRip(t, c, t.TempDir(), FormatVorbis, FormatVorbis, FormatVorbis, FormatOpus)
		plan, err := c.PlanSplit(ctx, in, []byte(splitSheet))
		if err != nil {
			t.Fatal(err)
		}
		outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
		res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
		if err != nil {
			t.Fatalf("Split: %v", err)
		}
		if got, want := res.UnplayedBytes, []int64{0, 0, int64(len(links[3]))}; !slices.Equal(got, want) {
			t.Errorf("UnplayedBytes = %v, want %v: the last piece runs to the track's end", got, want)
		}
		if d := warningIn(res.Warnings, WarnInputNote); !strings.Contains(d, "the source goes on for ") || !strings.Contains(d, "does not play") {
			t.Errorf("input-note = %q, want the stream that does not play", d)
		}
		if hasWarningIn(res.Warnings, WarnInputDamage) {
			t.Errorf("a whole rip read as damaged: %+v", res.Warnings)
		}
	})
	t.Run("a sheet that reaches into it", func(t *testing.T) {
		in, _ := chainedRip(t, c, t.TempDir(), FormatVorbis, FormatOpus)
		_, err := c.PlanSplit(ctx, in, []byte(splitSheet))
		if !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "does not play") {
			t.Errorf("err = %v, want the sheet refused with the stream that does not play", err)
		}
	})
}

// A chained Ogg file whose later link is of another codec, as a stream that
// fell back to another mount leaves a rip, plays to that link and no further.
// The file is whole, so nothing calls it damaged: the result counts the bytes
// that did not play and the note says so, for a write and for a measurement.
func TestProcessCountsAStreamThatDoesNotPlay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, links := chainedRip(t, c, dir, FormatVorbis, FormatOpus)
	want := int64(len(links[1]))

	check := func(t *testing.T, unplayed int64, loss *InputLoss, warns []Warning) {
		t.Helper()
		if unplayed != want || loss != nil {
			t.Errorf("UnplayedBytes = %d, InputLoss = %+v; want %d and no damage counted", unplayed, loss, want)
		}
		if d := warningIn(warns, WarnInputNote); !strings.HasPrefix(d, "the source goes on for ") || !strings.Contains(d, "does not play") {
			t.Errorf("input-note = %q, want it to lead with the stream that does not play", d)
		}
		if d := warningIn(warns, WarnInputDamage); d != "" {
			t.Errorf("input-damage = %q, want none: the file is whole", d)
		}
	}
	t.Run("transcode", func(t *testing.T) {
		out := filepath.Join(dir, "rip.flac")
		res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
		if err != nil {
			t.Fatal(err)
		}
		check(t, res.UnplayedBytes, res.InputLoss, res.Warnings)
		if d := parseOutput(t, out).Properties().Duration(); d < 1900*time.Millisecond || d > 2100*time.Millisecond {
			t.Errorf("output plays %v, want the first link's 2 s", d)
		}
	})
	t.Run("measure", func(t *testing.T) {
		res, err := c.Measure(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		check(t, res.UnplayedBytes, res.InputLoss, res.Warnings)
	})
}

// Cut ranges timed against the whole recording fall past a track that ends
// where the file goes on in another codec. The refusal says so.
func TestProcessCutPastAnUnplayedStreamSaysWhy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, _ := chainedRip(t, c, dir, FormatVorbis, FormatOpus)

	_, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{
		Output: ToFile(filepath.Join(dir, "cut.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC},
		Cut: &CutSpec{Ranges: []TimeRange{{Start: 3 * time.Second, End: 4 * time.Second}}},
	}})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "does not play") {
		t.Errorf("err = %v, want the cut refused with the stream that does not play", err)
	}
}

// In an album, the track that goes on in a stream that does not play leads
// the one input-note, ahead of another track's remark on a file that lacks
// nothing.
func TestMeasureAlbumLeadsWithTheTrackThatDoesNotPlayOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	noted := filepath.Join(dir, "a-noted.opus")
	if err := os.WriteFile(noted, mediatest.ChainedOpus(), 0o644); err != nil {
		t.Fatal(err)
	}
	rip, links := chainedRip(t, c, dir, FormatVorbis, FormatOpus)

	res, err := c.MeasureAlbum(context.Background(), []string{noted, rip})
	if err != nil {
		t.Fatal(err)
	}
	if d := warningIn(res.Warnings, WarnInputNote); !strings.HasPrefix(d, "rip.ogg: the source goes on for ") || !strings.Contains(d, "1 more track") {
		t.Errorf("input-note = %q, want the rip's unplayed stream leading, the other track counted", d)
	}
	if got := res.UnplayedBytes; len(got) != 2 || got[0] != 0 || got[1] != int64(len(links[1])) {
		t.Errorf("UnplayedBytes = %v, want the second track's %d", got, len(links[1]))
	}
	if res.InputLoss[1] != nil {
		t.Errorf("InputLoss = %+v on an undamaged rip", res.InputLoss[1])
	}
}

// A packet cut that keeps the end of the track counts the stream behind it as
// a decoded one does, and one that removes the end counts none: the engine's
// packet cut states no such stream, so the count is the measurement's.
func TestProcessCountsAStreamBehindAPacketCut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, links := chainedRip(t, c, dir, FormatOpus, FormatVorbis)

	for _, tc := range []struct {
		name string
		cut  TimeRange
		want int64
	}{
		{"keeps the end", TimeRange{Start: 500 * time.Millisecond, End: time.Second}, int64(len(links[1]))},
		{"removes the end", TimeRange{Start: time.Second, End: time.Minute}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".opus")
			res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{
				Output: ToFile(out), Cut: &CutSpec{Ranges: []TimeRange{tc.cut}, Mode: CutCopy},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if res.Transcoded {
				t.Fatal("the packet cut re-encoded")
			}
			if res.UnplayedBytes != tc.want || res.InputLoss != nil {
				t.Errorf("UnplayedBytes = %d, InputLoss = %+v; want %d and no damage counted", res.UnplayedBytes, res.InputLoss, tc.want)
			}
			if lead := strings.HasPrefix(warningDetail(res, WarnInputNote), "the source goes on for "); lead != (tc.want > 0) {
				t.Errorf("input-note = %q, want the unplayed line to lead: %v", warningDetail(res, WarnInputNote), tc.want > 0)
			}
		})
	}
}

// A copy of MP3 files joined end to end is refused for what they are: each
// join holds an encoder's trim that one MP3 header cannot state.
func TestProcessNamesWhyJoinedMP3sDoNotCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := joinedChapters(t, c, dir, "One", "Two")

	_, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{
		Output: ToFile(filepath.Join(dir, "copy.mp3")), Transcode: &TranscodeSpec{Format: FormatCopy},
	}})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "joined end to end") {
		t.Errorf("err = %v, want the copy refused as joined files", err)
	}
}
