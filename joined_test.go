package waxtap

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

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

// A decoded cut opens the rip once a kept span, and each span's read counts the
// streams it has passed from the rip's start. The engine adds those up, which
// is right for members that are files of their own; the rip's streams are
// counted once, by the walk that measured it.
func TestCarryTagsCountsACutRipsStreamsOnce(t *testing.T) {
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, _ := chainedRip(t, c, dir, FormatVorbis, FormatVorbis, FormatVorbis)

	out := filepath.Join(dir, "cut.flac")
	res, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{
		Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatFLAC},
		// Three kept spans, ending in the second link and twice in the third.
		Cut: &CutSpec{Ranges: []TimeRange{{Start: 2500 * time.Millisecond, End: 3 * time.Second}, {Start: 4500 * time.Millisecond, End: 5 * time.Second}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.TagCarry == nil || res.TagCarry.JoinedTags != 2 {
		t.Errorf("TagCarry = %+v, want the rip's 2 unread streams, each once", res.TagCarry)
	}
	// Nothing states where a stream begins, so a cut cannot tell whose audio
	// it kept: the note counts the input's streams and says the tags are one
	// stream's whatever was kept.
	if d := warningDetail(res, WarnTagCarry); !strings.Contains(d, "the tags of 2 joined streams of the input were not read") || !strings.Contains(d, "whatever the cut kept") {
		t.Errorf("tag-carry-incomplete = %q, want the input's 2 streams and whose tags were carried", d)
	}
}

// Joined chapters that each open with a tag of their own and close with an
// APEv2 one: a reader takes the tag the file opens with, so the tag the file
// ends with, another chapter's, fills nothing. Filling from it gave the output
// the first chapter's title beside the last one's track number.
func TestCarryTagsKeepsOneChaptersTagsWhereTheFileOpensWithATag(t *testing.T) {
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
	for _, k := range []tag.Key{tag.TrackNumber, tag.Composer} {
		if v, ok := doc.Get(k); ok {
			t.Errorf("output %s = %q, want none: it is the closing chapter's", k, v)
		}
	}
	if res.TagCarry == nil || res.TagCarry.JoinedTags != 1 {
		t.Errorf("TagCarry = %+v, want the closing chapter counted unread", res.TagCarry)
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
		t.Logf("the open states %d samples", src.Samples)
	}

	_, err = c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{
		Output: ToFile(filepath.Join(dir, "copy.mp3")), Transcode: &TranscodeSpec{Format: FormatCopy},
	}})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "joined end to end") || strings.Contains(err.Error(), "mka") {
		t.Errorf("err = %v, want the copy refused as joined files, with no word of Matroska", err)
	}
}

// A split tags every piece from the stream the rip's tags are read from, so
// the streams whose tags go unread are the rip's, counted once and stated on
// each piece: a ripper that keeps a stream in one file writes the sheet
// beside it.
func TestSplitCountsAChainedRipsLaterSongs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, _ := chainedRip(t, c, dir, FormatVorbis, FormatVorbis, FormatVorbis)

	plan, err := c.PlanSplit(ctx, in, []byte(splitSheet))
	if err != nil {
		t.Fatal(err)
	}
	outs := []string{filepath.Join(dir, "1.flac"), filepath.Join(dir, "2.flac"), filepath.Join(dir, "3.flac")}
	res, err := c.Split(ctx, plan, outs, TranscodeSpec{Format: FormatFLAC})
	if err != nil {
		t.Fatalf("Split: %v", err)
	}
	for i, tc := range res.TagCarry {
		if tc == nil || tc.JoinedTags != 2 {
			t.Errorf("piece %d TagCarry = %+v, want the rip's 2 unread streams", i+1, tc)
		}
	}
	n := 0
	for _, w := range res.Warnings {
		if w.Code == WarnTagCarry && strings.Contains(w.Detail, "the tags of 2 joined streams were not read") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d warnings count the unread streams, want one for the split: %+v", n, res.Warnings)
	}
}

// A rip that goes on in a stream its track does not play: the piece that runs
// to the track's end counts it, the split's one input-note leads with it, and
// a sheet that times tracks inside that stream is refused for that.
func TestSplitSaysARipGoesOnInAStreamThatDoesNotPlay(t *testing.T) {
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
// A chained Ogg file whose later link is of another codec, as a stream that
// fell back to another mount leaves a rip, plays to that link and no further.
// The file is whole, so nothing calls it damaged: the result counts the bytes
// that did not play and the note says so, for a write and for a measurement.
func TestProcessCountsAStreamThatDoesNotPlay(t *testing.T) {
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

// closingTags reads a file's own document where nothing was joined: an MP3
// with one APEv2 tag behind it is parsed once.
func TestClosingTagsOfAFileNeverJoined(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := mp3WithAPE(t, c, dir, 2, map[string]string{"Composer": "Someone"}, nil)
	doc, err := waxlabel.ParseFile(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	ends, another, err := closingTags(ctx, doc, in)
	if err != nil || another || ends != doc {
		t.Errorf("closingTags = %p, %v, %v; want the document itself (%p)", ends, another, err, doc)
	}
}
