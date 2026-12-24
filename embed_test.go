package waxtap

import (
	"bytes"
	"context"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxtap/v3/internal/coverart"
	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/youtube"
)

// coverServer serves body at /cover.jpg and returns a Client pointed at it,
// along with a Video whose ladder already reaches 1280x720 so the walk stays
// local: a shorter ladder would prepend i.ytimg.com probes and leave the test
// reaching the real network.
func coverServer(t *testing.T, body []byte) (*Client, *youtube.Video) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write(body)
	}))
	t.Cleanup(srv.Close)

	c, err := New(Options{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	v := &youtube.Video{
		ID:         "dummyVideo0",
		Title:      "Fixture Track",
		Author:     "Fixture Channel",
		Thumbnails: []youtube.Thumbnail{{URL: srv.URL + "/cover.jpg", Width: 1280, Height: 720}},
	}
	return c, v
}

// webpBytes is a RIFF/WEBP header, how i.ytimg.com's WebP answers open.
var webpBytes = append([]byte("RIFF"), append([]byte{0x20, 0, 0, 0}, []byte("WEBP")...)...)

func TestCoverPictureFrameIsByteIdentical(t *testing.T) {
	// The default mode must not spend a re-encode generation on a feature nobody
	// asked for: the embedded bytes are what the CDN sent.
	sent := mediatest.JPEGBytes(mediatest.ArtTrackCover(1280, 720, 720, color.RGBA{A: 255}), 90)
	c, v := coverServer(t, sent)

	img, note, err := c.coverPicture(context.Background(), v, CoverArtFrame)
	if err != nil || note != "" {
		t.Fatalf("coverPicture = %v, %q; want no error and no note", err, note)
	}
	if !bytes.Equal(img, sent) {
		t.Error("CoverArtFrame must embed the delivered bytes verbatim")
	}
}

// A WEB ladder's own rungs answer WebP or AVIF, which an MP4 cannot label:
// WaxLabel refused the whole edit, so an .m4a lost its tags with its cover.
// Each rung's plain JPEG gives it both, squared.
func TestDoEmbedTagsAnM4AFromAWEBLadder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	art := mediatest.JPEGBytes(mediatest.ArtTrackCover(1280, 720, 720, color.RGBA{A: 255}), 90)
	rungs := webLadder(testVideoID, true)
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		rungs[0].URL: {body: webpBytes},
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg": {body: art},
	}}
	for _, r := range rungs[1:] {
		rt.bodies[r.URL] = coverResponse{body: avifBytes}
	}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Title: "Night Drive", Author: "Small Artist - Topic", Thumbnails: rungs}
	path := encodeFixture(t, c, t.TempDir(), "m4a", media.CodecAAC)

	_, skip, err := c.doEmbed(ctx, path, "m4a", v,
		embedOptions{thumbnail: true, metadata: true, coverArt: CoverArtSquare})
	if err != nil {
		t.Fatalf("doEmbed: %v", err)
	}
	if skip != "" {
		t.Errorf("skipReason = %q, want none", skip)
	}

	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse tagged file: %v", err)
	}
	if got, _ := doc.Get(tag.Title); len(got) != 1 || got[0] != "Night Drive" {
		t.Errorf("TITLE = %q, want the video's title", got)
	}
	pics := doc.Pictures()
	if len(pics) != 1 {
		t.Fatalf("pictures = %d, want the cover", len(pics))
	}
	if pics[0].MIME != "image/jpeg" {
		t.Errorf("cover MIME = %q, want image/jpeg", pics[0].MIME)
	}
	if w, h, derr := coverart.Dimensions(pics[0].Data); derr != nil || w != h {
		t.Errorf("cover = %dx%d (%v), want a square", w, h, derr)
	}
}

func TestDoEmbedSquaresWithoutWarning(t *testing.T) {
	sent := mediatest.JPEGBytes(mediatest.ArtTrackCover(1280, 720, 720, color.RGBA{A: 255}), 90)
	c, v := coverServer(t, sent)
	path := writeWAVFixture(t)

	_, skip, err := c.doEmbed(context.Background(), path, "wav", v,
		embedOptions{thumbnail: true, metadata: true, coverArt: CoverArtSquare})
	if err != nil {
		t.Fatalf("doEmbed: %v", err)
	}
	// The over-trim guard and the near-square fast path both deliver a picture the
	// user asked for, so nothing on the success path may warn.
	if skip != "" {
		t.Errorf("skipReason = %q, want empty", skip)
	}

	// The picture actually landed, and landed square.
	out, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	pic := embeddedJPEG(out)
	if pic == nil {
		t.Fatal("no JPEG cover picture found in the tagged file")
	}
	w, h, derr := coverart.Dimensions(pic)
	if derr != nil {
		t.Fatalf("embedded picture: %v", derr)
	}
	if w != h || w < 716 || w > 724 {
		t.Errorf("embedded cover = %dx%d, want a square within 4px of the 720px art", w, h)
	}
}

// TestDoEmbedWritesCoverArtIntoWavPack pins the APEv2 arm of the embed pass:
// cover art and tags land in a .wv file's APEv2 block (a Cover Art item), the
// post-pass that a mux-time special case used to bypass, and the chapters
// APEv2 cannot hold are reported rather than skipped silently.
func TestDoEmbedWritesCoverArtIntoWavPack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sent := mediatest.JPEGBytes(mediatest.ArtTrackCover(1280, 720, 720, color.RGBA{A: 255}), 90)
	c, v := coverServer(t, sent)
	v.Chapters = []youtube.Chapter{{Title: "One"}, {Start: time.Second, Title: "Two"}}

	wav := writeWAVFixture(t)
	path := filepath.Join(t.TempDir(), "track.wv")
	if _, err := c.engine().Transcode(ctx, wav, path, media.Spec{Codec: media.CodecWavPack}); err != nil {
		t.Fatalf("synth wv: %v", err)
	}

	_, skip, err := c.doEmbed(ctx, path, "wv", v, embedOptions{thumbnail: true, metadata: true})
	if err != nil {
		t.Fatalf("doEmbed: %v", err)
	}
	if !strings.Contains(skip, "chapters cannot be embedded in a WavPack file") {
		t.Errorf("skipReason = %q, want the chapter skip reported", skip)
	}
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse tagged wv: %v", err)
	}
	if vs, _ := doc.Get(tag.Title); len(vs) == 0 || vs[0] != "Fixture Track" {
		t.Errorf("TITLE = %v, want the video title", vs)
	}
	pics := doc.Pictures()
	if len(pics) != 1 {
		t.Fatalf("pictures = %d, want the embedded cover", len(pics))
	}
	if !bytes.Equal(pics[0].Data, sent) {
		t.Error("cover bytes differ from the delivered thumbnail (frame mode embeds verbatim)")
	}
}

// A cover-art request on a WebM stream, which holds no picture, remuxes it
// into its codec's own container only when that is the container the
// delivered name says: an Opus stream under .opus or .ogg. Under any other
// name the copy would leave Ogg bytes misnamed (a keep-source download can
// put a WebM stream under .m4a, .mp3 or .flac), so the picture is skipped
// with the reason and the name the stream fits, and the file is left as it
// was.
func TestDoEmbedRemuxesForThePictureOnlyIntoTheNamedContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sent := mediatest.PNGBytes(mediatest.SolidCover(320, 180, color.RGBA{B: 200, A: 255}))
	c, v := coverServer(t, sent)
	wav := writeWAVFixture(t)
	for _, tc := range []struct {
		ext   string
		remux bool
	}{
		{"opus", true}, {"ogg", true}, {"m4a", false}, {"mp3", false}, {"flac", false}, {"webm", false},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "in.webm")
			if _, err := c.engine().Transcode(ctx, wav, path, media.Spec{Codec: media.CodecOpus}); err != nil {
				t.Fatalf("synth webm: %v", err)
			}
			to, skip, err := c.doEmbed(ctx, path, tc.ext, v, embedOptions{thumbnail: true})
			if err != nil {
				t.Fatalf("doEmbed: %v", err)
			}
			container := mustProbeFile(t, c, path).Format.Container
			if tc.remux {
				if skip != "" || to != tc.ext || container != "ogg" {
					t.Errorf("remuxedTo %q, skip %q, container %q; want the picture written in Ogg, delivered as .%s", to, skip, container, tc.ext)
				}
				return
			}
			if to != "" || container == "ogg" {
				t.Errorf("remuxedTo %q, container %q; want the file left as delivered", to, container)
			}
			if !strings.Contains(skip, "."+tc.ext) || !strings.Contains(skip, ".opus") {
				t.Errorf("skipReason = %q, want the name asked for and the one the stream fits", skip)
			}
		})
	}
}

func TestNativeExtAndSameContainer(t *testing.T) {
	for codec, want := range map[string]string{"opus": "opus", "vorbis": "ogg", "flac": "flac", "mp3": "mp3"} {
		if got, ok := media.NativeExt(codec); !ok || got != want {
			t.Errorf("NativeExt(%q) = %q, %v; want %q", codec, got, ok, want)
		}
	}
	if _, ok := media.NativeExt("wma"); ok {
		t.Error("NativeExt(wma) found a row, want none: WaxFlow writes no WMA")
	}
	for _, p := range [][2]string{{"opus", "ogg"}, {"OGG", "oga"}, {"m4a", "mp4"}, {"m4b", "M4A"}, {"mka", "mkv"}} {
		if !media.SameContainer(p[0], p[1]) {
			t.Errorf("SameContainer(%q, %q) = false", p[0], p[1])
		}
	}
	for _, p := range [][2]string{{"opus", "m4a"}, {"webm", "mka"}, {"mp3", "m4a"}} {
		if media.SameContainer(p[0], p[1]) {
			t.Errorf("SameContainer(%q, %q) = true", p[0], p[1])
		}
	}
}

// TestDiscardNotes pins the write-warning relay: discard warnings surface,
// advisory ones stay silent, and a long list is capped.
func TestDiscardNotes(t *testing.T) {
	if got := discardNotes(nil); got != "" {
		t.Errorf("no warnings = %q, want empty", got)
	}
	ws := []waxlabel.Warning{
		{Code: waxlabel.WarnValueDropped, Message: "d1"},
		{Code: waxlabel.WarnFragmented, Message: "advisory"},
		{Code: waxlabel.WarnLegacyStripDropped, Message: "d2"},
	}
	if got := discardNotes(ws); got != "d1; d2" {
		t.Errorf("discardNotes = %q, want %q", got, "d1; d2")
	}
	var many []waxlabel.Warning
	for i := range 5 {
		many = append(many, waxlabel.Warning{Code: waxlabel.WarnValueDropped, Message: fmt.Sprintf("m%d", i)})
	}
	if got := discardNotes(many); got != "m0; m1; m2; and 2 more" {
		t.Errorf("capped = %q, want %q", got, "m0; m1; m2; and 2 more")
	}
}

// writeWAVFixture stages a short WAV, a container WaxLabel writes pictures into
// and WaxFlow probes without a remux.
func writeWAVFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "track.wav")
	if err := os.WriteFile(path, mediatest.SineWAV(1, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// embeddedJPEG returns the first embedded JPEG in a tagged file, found by its
// SOI/EOI markers. It avoids re-parsing the container just to read one picture.
func embeddedJPEG(data []byte) []byte {
	start := bytes.Index(data, []byte{0xFF, 0xD8, 0xFF})
	if start < 0 {
		return nil
	}
	end := bytes.LastIndex(data[start:], []byte{0xFF, 0xD9})
	if end < 0 {
		return nil
	}
	return data[start : start+end+2]
}

// TestDoEmbedRemapsChaptersThroughCut pins the download-side chapter fix: with
// a rendered cut attached, --embed-metadata writes chapter marks on the
// delivered timeline, not the source's. Removing [1s,2s) from a 3s track
// erases chapter Two's content and shifts Three from 2s to 1s.
func TestDoEmbedRemapsChaptersThroughCut(t *testing.T) {
	ctx := context.Background()
	c := newOfflineClient(t)
	dir := t.TempDir()
	wav := filepath.Join(dir, "in.wav")
	if err := os.WriteFile(wav, mediatest.SineWAV(3, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	flac := filepath.Join(dir, "in.flac")
	if _, err := c.Process(ctx, ProcessRequest{
		Input: wav,
		ProcessSpec: ProcessSpec{
			Output:    ToFile(flac),
			Transcode: &TranscodeSpec{Format: FormatFLAC},
		},
	}); err != nil {
		t.Fatalf("fixture transcode: %v", err)
	}

	v := &youtube.Video{
		Title: "Fixture Track",
		Chapters: []youtube.Chapter{
			{Start: 0, Title: "One"},
			{Start: 1 * time.Second, Title: "Two"},
			{Start: 2 * time.Second, Title: "Three"},
		},
	}
	cut := &appliedCut{
		keeps: []cutrange.Range{{Start: 0, End: 1 * time.Second}, {Start: 2 * time.Second, End: 3 * time.Second}},
		total: 3 * time.Second,
	}
	if _, _, err := c.doEmbed(ctx, flac, "flac", v, embedOptions{metadata: true, cut: cut}); err != nil {
		t.Fatalf("doEmbed: %v", err)
	}

	doc, err := waxlabel.ParseFile(ctx, flac)
	if err != nil {
		t.Fatalf("parse output: %v", err)
	}
	chs := doc.Chapters()
	if len(chs) != 2 {
		t.Fatalf("chapters = %+v, want One and Three", chs)
	}
	if chs[0].Title != "One" || chs[0].Start != 0 {
		t.Errorf("chapter 0 = %q@%v, want One@0", chs[0].Title, chs[0].Start)
	}
	if chs[1].Title != "Three" || chs[1].Start != 1*time.Second {
		t.Errorf("chapter 1 = %q@%v, want Three@1s", chs[1].Title, chs[1].Start)
	}
}

// WebM holds no picture, so a cover-art request remuxes the Opus stream into
// its own Ogg container and reports which container it left the file in: the
// caller names the delivered format from that, since the source's ".webm"
// would describe a file that no longer exists.
func TestDoEmbedRemuxesWebMToOggForThePicture(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sent := mediatest.PNGBytes(mediatest.SolidCover(320, 180, color.RGBA{B: 200, A: 255}))
	c, v := coverServer(t, sent)

	wav := writeWAVFixture(t)
	path := filepath.Join(t.TempDir(), "in.webm")
	if _, err := c.engine().Transcode(ctx, wav, path, media.Spec{Codec: media.CodecOpus}); err != nil {
		t.Fatalf("synth webm: %v", err)
	}
	// The precondition the remux exists for: the source container holds no
	// picture. (The engine's probe names the whole Matroska family "mka", so
	// it cannot tell a WebM from an MKA; what the picture path reads is this.)
	fixture, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if fixture.Capabilities().Pictures.Write != waxlabel.AccessNone {
		t.Fatal("the fixture can hold a picture, so nothing would remux")
	}

	to, skip, err := c.doEmbed(ctx, path, "opus", v, embedOptions{thumbnail: true})
	if err != nil {
		t.Fatalf("doEmbed: %v", err)
	}
	if skip != "" {
		t.Errorf("skipReason = %q, want the picture written", skip)
	}
	// The extension the file is delivered under, which is what the result has
	// to name: a container name ("ogg") would not be a file on disk.
	if to != "opus" {
		t.Errorf("remuxedTo = %q, want the delivered extension opus", to)
	}
	pr := mustProbeFile(t, c, path)
	if pr.Format.Container != "ogg" {
		t.Errorf("container = %q, want ogg", pr.Format.Container)
	}
	if a, _ := pr.AudioStream(); a.CodecName != "opus" {
		t.Errorf("codec = %q, want opus (the remux copies packets)", a.CodecName)
	}
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		t.Fatalf("parse remuxed file: %v", err)
	}
	if pics := doc.Pictures(); len(pics) != 1 {
		t.Fatalf("pictures = %d, want the embedded cover", len(pics))
	}
}

// The delivered format names the file on disk: the extension it was written
// under, never a canonical spelling of the codec's container.
func TestRemuxedFormat(t *testing.T) {
	src := Format{Codec: "opus", Extension: "webm", MIMEType: `audio/webm; codecs="opus"`, Itag: 251, Bitrate: 128000, ContentLength: 999}
	got := remuxedFormat(src, "opus")
	if got.Extension != "opus" || got.MIMEType != `audio/ogg; codecs="opus"` {
		t.Errorf("remuxedFormat = %+v, want the Ogg-Opus names", got)
	}
	if got.Itag != src.Itag || got.Codec != src.Codec || got.Bitrate != src.Bitrate {
		t.Errorf("remuxedFormat = %+v, want the delivery's own itag, codec, and rate kept", got)
	}
	// The wrapper changed, so the source's byte count no longer describes the
	// file; Result.OutputBytes carries the delivered size.
	if got.ContentLength != 0 {
		t.Errorf("ContentLength = %d, want it cleared: it described the pre-remux file", got.ContentLength)
	}
	if remuxedFormat(src, "") != src {
		t.Error("no remux must leave the format alone")
	}
	// An .ogg output keeps its own name rather than being renamed .opus.
	if got := remuxedFormat(src, ".ogg"); got.Extension != "ogg" || got.MIMEType != `audio/ogg; codecs="opus"` {
		t.Errorf("an .ogg delivery = %+v, want the name it was written under", got)
	}
	if got := remuxedFormat(Format{Codec: "vorbis", Extension: "webm"}, "ogg"); got.Extension != "ogg" || got.MIMEType != `audio/ogg; codecs="vorbis"` {
		t.Errorf("a Vorbis remux = %+v, want .ogg", got)
	}
	// The containers a copy of a delivery can land in each name their own
	// type rather than leaving it blank or keeping the one they came from.
	m4a := Format{Codec: "mp4a.40.2", Extension: "m4a", MIMEType: `audio/mp4; codecs="mp4a.40.2"`, Itag: 140}
	for _, tc := range []struct{ ext, want string }{
		{"m4b", `audio/mp4; codecs="mp4a.40.2"`},
		{"mka", "audio/x-matroska"},
		{"aac", "audio/aac"},
	} {
		if got := remuxedFormat(m4a, tc.ext); got.Extension != tc.ext || got.MIMEType != tc.want {
			t.Errorf("a copy into .%s = %+v, want %q", tc.ext, got, tc.want)
		}
	}
}

func mustProbeFile(t *testing.T, c *Client, path string) media.ProbeResult {
	t.Helper()
	pr, err := c.engine().Probe(context.Background(), path)
	if err != nil {
		t.Fatalf("probe %s: %v", filepath.Base(path), err)
	}
	return pr
}

// fractionalMP3 writes an MP3 of a 2.4 s tone: a length that is no whole
// second, as a real track's is, where YouTube states the video's length in
// whole seconds.
func fractionalMP3(t *testing.T, c *Client, dir string) string {
	t.Helper()
	wav := filepath.Join(dir, "tone.wav")
	if err := os.WriteFile(wav, mediatest.SegmentedWAV(2, 44100, mediatest.Segment{Seconds: 2.4, FreqHz: 440}), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "in.mp3")
	if _, err := c.Process(context.Background(), ProcessRequest{Input: wav, ProcessSpec: ProcessSpec{Output: ToFile(out), Transcode: &TranscodeSpec{Format: FormatMP3}}}); err != nil {
		t.Fatal(err)
	}
	return out
}

// YouTube states no chapter ends; youtube.Video.Chapters closes the last at
// the video's whole-second length, short of the audio. The embed leaves it
// open, so the file's own format ends it where the file ends (an ID3 CHAP
// takes the file's length), and a later carry onto a format that stores
// starts alone has nothing to report.
func TestDoEmbedEndsTheLastChapterWithTheFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newOfflineClient(t)
	dir := t.TempDir()
	mp3 := fractionalMP3(t, c, dir)
	v := &youtube.Video{
		Title:    "Fixture Track",
		Duration: 2 * time.Second,
		Chapters: []youtube.Chapter{
			{Start: 0, End: time.Second, Title: "One"},
			{Start: time.Second, End: 2 * time.Second, Title: "Two"},
		},
	}
	if _, _, err := c.doEmbed(ctx, mp3, "mp3", v, embedOptions{metadata: true}); err != nil {
		t.Fatalf("doEmbed: %v", err)
	}
	doc, err := waxlabel.ParseFile(ctx, mp3)
	if err != nil {
		t.Fatal(err)
	}
	chs, length := doc.Chapters(), doc.Properties().Duration()
	if len(chs) != 2 || chs[1].End < length.Truncate(time.Millisecond) {
		t.Errorf("chapters %+v in a %v file, want the last to end with the file", chs, length)
	}

	res, err := c.Process(ctx, ProcessRequest{Input: mp3, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, "out.flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}}})
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(res, WarnTagCarry) {
		t.Errorf("the carry warned: %+v", res.Warnings)
	}
}

// A file an earlier WaxTap embedded closes its last chapter at the video's
// whole-second length, under a second short of the audio. The carry reads
// that end as the end of the file, as WaxLabel reads one at or past it, so
// neither a transcode nor a cut onto a format that stores starts alone
// reports the list stopped short.
func TestCarryTagsReadsAWholeSecondLastEndAsTheFilesEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newOfflineClient(t)
	dir := t.TempDir()
	mp3 := fractionalMP3(t, c, dir)
	doc, err := waxlabel.ParseFile(ctx, mp3)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := doc.Edit().SetChapters(
		waxlabel.Chapter{Start: 0, End: time.Second, Title: "One"},
		waxlabel.Chapter{Start: time.Second, End: 2 * time.Second, Title: "Two"},
	).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Execute(ctx, waxlabel.SaveBack()); err != nil {
		t.Fatal(err)
	}
	if chs := parseOutput(t, mp3).Chapters(); len(chs) != 2 || chs[1].End != 2*time.Second {
		t.Fatalf("fixture chapters %+v, want the last closed at 2 s", chs)
	}

	for _, tc := range []struct {
		name string
		cut  *CutSpec
	}{
		{"transcode", nil},
		{"cut", &CutSpec{Ranges: []TimeRange{{Start: 200 * time.Millisecond, End: 400 * time.Millisecond}}}},
	} {
		res, err := c.Process(ctx, ProcessRequest{Input: mp3, ProcessSpec: ProcessSpec{
			Output: ToFile(filepath.Join(dir, tc.name+".flac")), Transcode: &TranscodeSpec{Format: FormatFLAC}, Cut: tc.cut,
		}})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if hasWarning(res, WarnTagCarry) {
			t.Errorf("%s warned: %+v", tc.name, res.Warnings)
		}
		if it := carryItem(t, res.TagCarry, CarryChapters, ""); it.Disposition != DispositionCarried || it.Count != 2 {
			t.Errorf("%s TagCarry chapters = %+v, want 2 carried", tc.name, it)
		}
	}
}
