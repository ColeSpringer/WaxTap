package waxtap

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image/color"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxtap/v3/internal/mediatest"
)

// toneFixture writes a 2 s synthesized tone encoded as format at dir/name.
func toneFixture(t *testing.T, c *Client, dir, name string, format TranscodeFormat) string {
	t.Helper()
	wav := filepath.Join(dir, name+".wav")
	if err := os.WriteFile(wav, mediatest.SineWAV(2, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name)
	if _, err := c.Process(context.Background(), ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: format}}}); err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return out
}

// id3v1 is an ID3v1.1 tag as taggers append one: 128 bytes, fields padded
// with NULs, the track in the comment's last byte.
func id3v1(title, artist, album, year, comment string, track, genre byte) []byte {
	field := func(s string, n int) []byte {
		b := make([]byte, n)
		copy(b, s)
		return b
	}
	return slices.Concat([]byte("TAG"), field(title, 30), field(artist, 30), field(album, 30), field(year, 4),
		field(comment, 28), []byte{0, track, genre})
}

// appendTo appends tail to the file at path.
func appendTo(t *testing.T, path string, tail []byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, slices.Concat(b, tail), 0o644); err != nil {
		t.Fatal(err)
	}
}

// An MP3 whose one tag is ID3v1, as old rips and early taggers left them, has
// no tags WaxLabel's own view holds, so its transfer carries nothing. The
// carry writes what the ID3v1 block holds instead, and reports it carried.
func TestCarryTagsCarriesAnID3v1OnlyMP3(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := toneFixture(t, c, dir, "in.mp3", FormatMP3)
	appendTo(t, in, id3v1("Old Title", "Old Artist", "Old Album", "1999", "Ripped long ago", 7, 17))
	doc, err := waxlabel.ParseFile(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Tags().Len() != 0 || len(doc.LegacyOnlyKeys()) == 0 {
		t.Fatalf("the fixture's own tags hold %v and its legacy-only keys are %v; want none and some", doc.Tags().Keys(), doc.LegacyOnlyKeys())
	}

	out := filepath.Join(dir, "out.flac")
	res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(res, WarnTagCarry) {
		t.Errorf("the carry warned: %+v", res.Warnings)
	}
	got := parseOutput(t, out)
	for k, want := range map[tag.Key]string{
		tag.Title: "Old Title", tag.Artist: "Old Artist", tag.Album: "Old Album",
		tag.Comment: "Ripped long ago", tag.TrackNumber: "7", tag.Genre: "Rock",
	} {
		if v, ok := got.Get(k); !ok || !slices.Equal(v, []string{want}) {
			t.Errorf("output %s = %q, want %q", k, v, want)
		}
		if it := carryItem(t, res.TagCarry, CarryField, string(k)); it.Disposition != DispositionCarried {
			t.Errorf("TagCarry %s = %+v, want carried", k, it)
		}
	}
}

// An ID3v1 field ends at its first NUL, whatever a tagger that reused the tag
// left behind that one, and a tag of Debian's id3v2, which keeps a byte of each
// character, spells no words of a name past Latin-1: it is left behind rather
// than carried as text. A quote of a Windows code page is a character like any.
func TestCarryTagsReadsAnID3v1TagAsItsFieldsSpellIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	audio := toneFile(t, c, FormatMP3, ".mp3", 1000, 1, "")
	for _, tc := range []struct {
		name          string
		tail          []byte
		title, artist []string
	}{
		{"old bytes behind the end", id3v1("Title\x00\x01junk", "\x00old", "", "", "", 0, 255), []string{"Title"}, nil},
		{"a Cyrillic title", id3v1("\x13;020 1", "02B>@", "", "", "", 0, 255), nil, nil},
		{"a Windows quote", id3v1("Don\x92t Stop", "Someone", "", "", "", 0, 255), []string{"Don\u0092t Stop"}, []string{"Someone"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := writeFile(t, dir, strings.ReplaceAll(tc.name, " ", "-")+".mp3", slices.Concat(audio, tc.tail))
			res, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(strings.TrimSuffix(in, ".mp3") + ".flac"), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
			if err != nil {
				t.Fatal(err)
			}
			doc := parseOutput(t, res.OutputPath)
			for k, want := range map[tag.Key][]string{tag.Title: tc.title, tag.Artist: tc.artist} {
				if v, _ := doc.Get(k); !slices.Equal(v, want) {
					t.Errorf("%s = %q, want %q", k, v, want)
				}
			}
			if d := warningDetail(res, WarnTagCarry); d != "" {
				t.Errorf("tag-carry-incomplete = %q, want none", d)
			}
		})
	}
}

// strayID3v2 returns an ID3v2 tag as mid3v2 or EAC's ID3 option writes one
// ahead of a file that is not an MP3: WaxLabel writes it onto an MP3, and its
// bytes are taken from there.
func strayID3v2(t *testing.T, c *Client, dir string, edit func(*waxlabel.Editor)) []byte {
	t.Helper()
	ctx := context.Background()
	carrier := toneFixture(t, c, dir, "carrier.mp3", FormatMP3)
	doc, err := waxlabel.ParseFile(ctx, carrier)
	if err != nil {
		t.Fatal(err)
	}
	ed := doc.Edit()
	edit(ed)
	plan, err := ed.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(carrier)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 10 || string(b[:3]) != "ID3" {
		t.Fatalf("the carrier starts %q, want an ID3v2 tag", b[:min(len(b), 10)])
	}
	size := int(b[6])<<21 | int(b[7])<<14 | int(b[8])<<7 | int(b[9])
	return b[:10+size]
}

// A stray ID3v2 tag ahead of a FLAC stream (EAC's ID3 option, or mid3v2
// pointed at the file) is legacy to WaxLabel: the FLAC's own Vorbis comments
// are the file's tags. What the stray tag holds and the comments lack is
// carried, its cover included; what both hold comes from the comments.
func TestCarryTagsCarriesAStrayID3v2AheadOfFLAC(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	png := mediatest.PNGBytes(mediatest.SolidCover(32, 32, color.RGBA{B: 200, A: 255}))
	stray := strayID3v2(t, c, dir, func(ed *waxlabel.Editor) {
		ed.Set(tag.Title, "Stray Title").Set(tag.Artist, "Stray Artist").
			AddPicture(waxlabel.Picture{Type: waxlabel.PicFrontCover, MIME: "image/png", Data: png})
	})
	flac := toneFixture(t, c, dir, "plain.flac", FormatFLAC)
	doc, err := waxlabel.ParseFile(ctx, flac)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := doc.Edit().Set(tag.Title, "Own Title").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(flac)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "in.flac")
	if err := os.WriteFile(in, slices.Concat(stray, body), 0o644); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "out.opus")
	res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatOpus}}})
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(res, WarnTagCarry) {
		t.Errorf("the carry warned: %+v", res.Warnings)
	}
	got := parseOutput(t, out)
	if v, _ := got.Get(tag.Title); !slices.Equal(v, []string{"Own Title"}) {
		t.Errorf("output TITLE = %q, want the FLAC's own", v)
	}
	if v, _ := got.Get(tag.Artist); !slices.Equal(v, []string{"Stray Artist"}) {
		t.Errorf("output ARTIST = %q, want the stray tag's", v)
	}
	if pics := got.Pictures(); len(pics) != 1 || pics[0].Type != waxlabel.PicFrontCover || !bytes.Equal(pics[0].Data, png) {
		t.Errorf("output pictures = %d, want the stray tag's front cover", len(pics))
	}
	if it := carryItem(t, res.TagCarry, CarryField, string(tag.Artist)); it.Disposition != DispositionCarried {
		t.Errorf("TagCarry ARTIST = %+v, want carried", it)
	}
	if it := carryItem(t, res.TagCarry, CarryPictures, ""); it.Disposition != DispositionCarried || it.Count != 1 {
		t.Errorf("TagCarry pictures = %+v, want 1 carried", it)
	}
}

// A Lyrics3 block, which old Winamp-era taggers wrote between the audio and
// the ID3v1 tag, is legacy content no WaxLabel accessor returns, so the carry
// cannot bring it and says so, beside carrying the ID3v1 values it can.
func TestCarryTagsSaysALyrics3BlockStaysBehind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := toneFixture(t, c, dir, "in.mp3", FormatMP3)
	field := func(id, v string) string { return fmt.Sprintf("%s%05d%s", id, len(v), v) }
	body := "LYRICSBEGIN" + field("IND", "00") + field("LYR", "A line of words")
	appendTo(t, in, slices.Concat([]byte(body), fmt.Appendf(nil, "%06d", len(body)), []byte("LYRICS200"),
		id3v1("Lyric Title", "", "", "", "", 0, 255)))
	doc, err := waxlabel.ParseFile(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !doc.HasUncarriedLegacyContent() {
		t.Fatal("WaxLabel reports no uncarried legacy content; the case below proves nothing")
	}

	res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "out.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
	if err != nil {
		t.Fatal(err)
	}
	if d := warningDetail(res, WarnTagCarry); !strings.Contains(d, "Lyrics3") || !strings.HasPrefix(d, "metadata carried to out.flac with losses") {
		t.Errorf("tag-carry-incomplete = %q, want the Lyrics3 block named beside a carry", d)
	}
	if it := carryItem(t, res.TagCarry, CarryField, string(tag.Title)); it.Disposition != DispositionCarried {
		t.Errorf("TagCarry TITLE = %+v, want carried", it)
	}
}

// A legacy total goes only beside the number it counts: with the block's own
// number held, or beside the source's number when the block states none, but
// never beside a number another block gave.
func TestLegacyTotalAgrees(t *testing.T) {
	fam := func(f waxlabel.Family, k tag.Key, vs ...string) waxlabel.FamilyValue {
		return waxlabel.FamilyValue{Key: k, Family: f, Values: vs, Legacy: true}
	}
	total := fam(waxlabel.FamilyAPEv2, tag.TrackTotal, "12")
	held := func(vs map[tag.Key][]string) func(tag.Key) []string {
		return func(k tag.Key) []string { return vs[k] }
	}
	for _, tc := range []struct {
		name string
		have map[tag.Key][]string
		from map[tag.Key]waxlabel.Family
		fams []waxlabel.FamilyValue
		want bool
	}{
		{"no number held", nil, nil, []waxlabel.FamilyValue{total}, true},
		{"its own number held", map[tag.Key][]string{tag.TrackNumber: {"03"}}, nil,
			[]waxlabel.FamilyValue{total, fam(waxlabel.FamilyAPEv2, tag.TrackNumber, "3")}, true},
		{"another number held", map[tag.Key][]string{tag.TrackNumber: {"4"}}, nil,
			[]waxlabel.FamilyValue{total, fam(waxlabel.FamilyAPEv2, tag.TrackNumber, "3")}, false},
		{"the source's number, none of its own", map[tag.Key][]string{tag.TrackNumber: {"4"}}, nil,
			[]waxlabel.FamilyValue{total}, true},
		{"another block's number", map[tag.Key][]string{tag.TrackNumber: {"4"}}, map[tag.Key]waxlabel.Family{tag.TrackNumber: waxlabel.FamilyID3v1},
			[]waxlabel.FamilyValue{total}, false},
	} {
		if got := totalAgrees(held(tc.have), tc.from, tc.fams, total); got != tc.want {
			t.Errorf("%s: totalAgrees = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !sameNumber("03", "3") || sameNumber("3", "4") || !sameNumber("A", "A") {
		t.Error("sameNumber compares numbers as numbers and anything else as text")
	}
}

// apev2 is an APEv2 tag as mp3gain and foobar2000 append one: a footer-only
// tag of text items, and binary ones (a cover's "filename\x00" and bytes).
func apev2(text map[string]string, bin map[string][]byte) []byte {
	var items []byte
	n := 0
	item := func(key string, value []byte, flags uint32) {
		h := make([]byte, 8)
		binary.LittleEndian.PutUint32(h, uint32(len(value)))
		binary.LittleEndian.PutUint32(h[4:], flags)
		items = slices.Concat(items, h, []byte(key), []byte{0}, value)
		n++
	}
	for _, k := range slices.Sorted(maps.Keys(text)) {
		item(k, []byte(text[k]), 0)
	}
	for _, k := range slices.Sorted(maps.Keys(bin)) {
		item(k, bin[k], 1<<1)
	}
	footer := make([]byte, 32)
	copy(footer, "APETAGEX")
	binary.LittleEndian.PutUint32(footer[8:], 2000)
	binary.LittleEndian.PutUint32(footer[12:], uint32(len(items)+32))
	binary.LittleEndian.PutUint32(footer[16:], uint32(n))
	return slices.Concat(items, footer)
}

// mp3WithAPE writes an MP3 of seconds of tone whose own ID3v2 tag holds a
// title and whose APEv2 tag, appended the way mp3gain and foobar2000 append
// one, holds text and binary items WaxLabel reads as legacy.
func mp3WithAPE(t *testing.T, c *Client, dir string, seconds int, text map[string]string, bin map[string][]byte) string {
	t.Helper()
	ctx := context.Background()
	wav := filepath.Join(dir, "tone.wav")
	if err := os.WriteFile(wav, mediatest.SineWAV(seconds, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "in.mp3")
	if _, err := c.Process(ctx, ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{Output: ToFile(in), Transcode: &TranscodeSpec{Format: FormatMP3}}}); err != nil {
		t.Fatal(err)
	}
	doc, err := waxlabel.ParseFile(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := doc.Edit().Set(tag.Title, "Own Title").Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatal(err)
	}
	appendTo(t, in, apev2(text, bin))
	return in
}

// What an APEv2 tag beside an MP3's ID3v2 holds alone is graded the way the
// transfer grades the same items: an mp3gain ReplayGain value describes the
// MP3's own audio and stays off a re-encode, counted; a zero-padded track
// number that MP4 stores as a number is carried; a back cover MP4 can hold
// only without its role is downgraded.
func TestCarryTagsGradesAnMP3sAPEv2Tag(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	png := mediatest.PNGBytes(mediatest.SolidCover(32, 32, color.RGBA{G: 200, A: 255}))
	in := mp3WithAPE(t, c, dir, 2,
		map[string]string{"REPLAYGAIN_TRACK_GAIN": "-6.50 dB", "Track": "03/12"},
		map[string][]byte{"Cover Art (Back)": slices.Concat([]byte("back.png\x00"), png)})

	out := filepath.Join(dir, "out.m4a")
	res, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatAAC}}})
	if err != nil {
		t.Fatal(err)
	}
	if it := carryItem(t, res.TagCarry, CarryField, "REPLAYGAIN_TRACK_GAIN"); it.Disposition != DispositionExcluded || it.Count != 1 {
		t.Errorf("TagCarry REPLAYGAIN_TRACK_GAIN = %+v, want 1 excluded", it)
	}
	for _, k := range []tag.Key{tag.TrackNumber, tag.TrackTotal} {
		if it := carryItem(t, res.TagCarry, CarryField, string(k)); it.Disposition != DispositionCarried {
			t.Errorf("TagCarry %s = %+v, want carried", k, it)
		}
	}
	if v, _ := parseOutput(t, out).Get(tag.TrackNumber); !slices.Equal(v, []string{"3"}) {
		t.Errorf("output TRACKNUMBER = %q, want 3", v)
	}
	if it := carryItem(t, res.TagCarry, CarryPictures, ""); it.Disposition != DispositionDowngraded || it.Count != 1 {
		t.Errorf("TagCarry pictures = %+v, want 1 downgraded", it)
	}
	if d := warningDetail(res, WarnTagCarry); !strings.Contains(d, "1 picture downgraded") || strings.Contains(d, "TRACKNUMBER") {
		t.Errorf("tag-carry-incomplete = %q, want the picture alone", d)
	}
}

// LRC-timed lyrics a legacy tag holds alone move through a cut as the
// source's own do: a line in the removed span goes, and the rest shift.
func TestCarryTagsCutRemapsLegacyLyrics(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := mp3WithAPE(t, c, dir, 6, map[string]string{"Lyrics": "[00:01.00]one\n[00:03.00]three\n[00:05.00]five"}, nil)

	out := filepath.Join(dir, "cut.flac")
	res, err := c.Process(context.Background(), ProcessRequest{Input: in, ProcessSpec: ProcessSpec{
		Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatFLAC},
		Cut: &CutSpec{Ranges: []TimeRange{{Start: 500 * time.Millisecond, End: 2500 * time.Millisecond}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := parseOutput(t, out).Get(tag.Lyrics)
	want := []waxlabel.SyncedLine{{Time: time.Second, Text: "three"}, {Time: 3 * time.Second, Text: "five"}}
	if len(v) != 1 || !slices.EqualFunc(waxlabel.ParseLRCFull(v[0]), want, func(a, b waxlabel.SyncedLine) bool { return a.Time == b.Time && a.Text == b.Text }) {
		t.Errorf("output LYRICS = %q, want three and five shifted 2 s back and one gone", v)
	}
	if it := carryItem(t, res.TagCarry, CarryField, string(tag.Lyrics)); it.Disposition != DispositionCarried || it.Removed != 1 {
		t.Errorf("TagCarry LYRICS = %+v, want carried with 1 removed", it)
	}
	if d := warningDetail(res, WarnTagCarry); !strings.Contains(d, "1 timed lyric line") {
		t.Errorf("tag-carry-incomplete = %q, want the removed line counted", d)
	}
}
