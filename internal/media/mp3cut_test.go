package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/container"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// samplesOfFile is what a decode of a lossy file delivers, channel after channel.
func samplesOfFile(t *testing.T, path string) [][]float32 {
	t.Helper()
	med, err := openFileMedia(path, hintFor(path))
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	f := med.Info().Default().Fmt
	out := make([][]float32, f.Channels)
	buf := audio.Get(f, audio.StandardChunk)
	defer audio.Put(buf)
	for {
		err := med.ReadChunk(buf)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		for c := range out {
			out[c] = append(out[c], buf.ChanF(c)[:buf.N]...)
		}
	}
}

// chapterMP3 is an MP3 of ms of a tone.
func chapterMP3(t *testing.T, r *Runner, freq float64, ms, channels, rate int) []byte {
	t.Helper()
	dir := t.TempDir()
	wav, out := filepath.Join(dir, "in.wav"), filepath.Join(dir, "out.mp3")
	if err := os.WriteFile(wav, mediatest.ToneWAVMs(freq, ms, channels, rate), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Transcode(context.Background(), wav, out, Spec{Codec: CodecMP3, Bitrate: 64000}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeTemp(t *testing.T, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// A span of an MP3 is cut without a decode, at the head, at the tail or out of
// the middle, and decodes sample for sample to what the source plays there. Two
// spans are one more than an MP3 packet cut keeps.
func TestRenderCutsAnMP3ByPackets(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	in := writeTemp(t, "in.mp3", chapterMP3(t, r, 440, 3000, 2, 44100))
	want := samplesOfFile(t, in)
	const ms = time.Millisecond
	for _, tc := range []struct {
		name  string
		keeps []cutrange.Range
		why   CopyDecline
	}{
		{"head kept", []cutrange.Range{{Start: 0, End: 1234 * ms}}, NotDeclined},
		{"tail kept", []cutrange.Range{{Start: 777 * ms, End: 3000 * ms}}, NotDeclined},
		{"middle kept", []cutrange.Range{{Start: 777 * ms, End: 2345 * ms}}, NotDeclined},
		{"middle removed", []cutrange.Range{{Start: 0, End: 777 * ms}, {Start: 1234 * ms, End: 3000 * ms}}, DeclinedSpans},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "cut.mp3")
			res, err := r.Render(ctx, in, out, CutSpec{Keeps: tc.keeps, Total: 3000 * ms, CopyCut: true, Encode: Spec{Codec: CodecMP3}})
			if err != nil {
				t.Fatal(err)
			}
			if copied := tc.why == NotDeclined; res.Declined != tc.why || (res.Mode == ModeCopy) != copied {
				t.Fatalf("mode %v declined %v, want declined %v", res.Mode, res.Declined, tc.why)
			}
			if tc.why != NotDeclined {
				return
			}
			from, to := samplesOf(tc.keeps[0].Start, 44100), samplesOf(tc.keeps[0].End, 44100)
			for c, got := range samplesOfFile(t, out) {
				if !slices.Equal(got, want[c][from:to]) {
					t.Errorf("channel %d: %d samples, want the source's own [%d, %d)", c, len(got), from, to)
				}
			}
			if !slices.Equal(res.Keeps, tc.keeps) || res.Snaps != 0 {
				t.Errorf("keeps %v with %d snaps, want the request's %v exactly", res.Keeps, res.Snaps, tc.keeps)
			}
		})
	}
}

// One of the MP3s joined into a file is a file of its own, so a cut to it copies
// it, whether the others are alike or not, to exactly what it plays alone. A cut
// that keeps two says which of the two reasons no copy takes them.
func TestRenderCopiesOneFileOfAJoinedMP3(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	one, two := chapterMP3(t, r, 440, 2000, 2, 44100), chapterMP3(t, r, 330, 2000, 2, 44100)
	low := chapterMP3(t, r, 330, 2000, 1, 22050)
	for _, tc := range []struct {
		name   string
		second []byte
		both   CopyDecline
	}{{"alike", two, DeclinedJoined}, {"of another format", low, DeclinedFormats}} {
		t.Run(tc.name, func(t *testing.T) {
			in := writeTemp(t, "book.mp3", slices.Concat(one, tc.second, one))
			render := func(from, to time.Duration) (CutResult, string) {
				t.Helper()
				out := filepath.Join(t.TempDir(), "cut.mp3")
				res, err := r.Render(ctx, in, out, CutSpec{Keeps: []cutrange.Range{{Start: from, End: to}}, Total: 6 * time.Second, CopyCut: true, Encode: Spec{Codec: CodecMP3}})
				if err != nil {
					t.Fatal(err)
				}
				return res, out
			}
			res, out := render(2*time.Second, 4*time.Second)
			if res.Mode != ModeCopy {
				t.Fatalf("mode %v declined %v, want the packets copied", res.Mode, res.Declined)
			}
			want := samplesOfFile(t, writeTemp(t, "alone.mp3", tc.second))
			if got := samplesOfFile(t, out); !slices.EqualFunc(got, want, slices.Equal) {
				t.Errorf("the second file decodes to other audio out of the book than alone")
			}
			if got := res.Loss.Joined; len(got) != 1 || got[0].Start != 0 || got[0].Duration != 2*time.Second || got[0].Offset != int64(len(one)) || got[0].End != int64(len(one)+len(tc.second)) {
				t.Errorf("joined = %+v, want the second file at its bytes", got)
			}
			if res, _ := render(time.Second, 4*time.Second); res.Mode != ModeAccurate || res.Declined != tc.both {
				t.Errorf("two files: mode %v declined %v, want a decode declined by %v", res.Mode, res.Declined, tc.both)
			}
		})
	}
}

// pcmOf is what the WAV at path holds, as a decode delivers it.
func pcmOf(t *testing.T, path string) (samples [][]float32, rate int) {
	t.Helper()
	med, err := openFileMedia(path, hintFor(path))
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	return samplesOfFile(t, path), med.Info().Default().Fmt.Rate
}

// A cut comes in the format of the first file it keeps, not of the one the input
// opens with: a publisher's low-rate intro cut off a book, or an announcement off a
// radio rip, takes its format with it. What the cut keeps is listed at its bytes of
// the input, only what it converted is told, and a copy is declined for the files it
// keeps alone.
func TestRenderDropsTheFormatOfAnIntroItCuts(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{MaxProcs: 1})
	const s = time.Second
	intro := chapterMP3(t, r, 330, 1000, 1, 22050)
	one, two := chapterMP3(t, r, 440, 2000, 2, 44100), chapterMP3(t, r, 550, 2000, 2, 44100)
	in := writeTemp(t, "book.mp3", slices.Concat(intro, one, two, intro))
	l, err := r.MeasureLength(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	src := l.Measured()
	want := samplesOfFile(t, writeTemp(t, "one.mp3", one))
	for c, more := range samplesOfFile(t, writeTemp(t, "two.mp3", two)) {
		want[c] = append(want[c], more...)
	}
	for _, tc := range []struct {
		name      string
		keeps     []cutrange.Range
		rate      int
		streams   []int64 // their first bytes
		converted bool
		why       CopyDecline
	}{
		{"both chapters", []cutrange.Range{{Start: s, End: 5 * s}}, 44100, []int64{int64(len(intro)), int64(len(intro) + len(one))}, false, DeclinedJoined},
		{"both and what follows them", []cutrange.Range{{Start: s, End: 6 * s}}, 44100, []int64{int64(len(intro)), int64(len(intro) + len(one)), int64(len(intro) + len(one) + len(two))}, true, DeclinedFormats},
		{"the two intros", []cutrange.Range{{Start: 0, End: s}, {Start: 5 * s, End: 6 * s}}, 22050, []int64{0, int64(len(intro) + len(one) + len(two))}, false, DeclinedFormats},
		{"the whole but a second", []cutrange.Range{{Start: 0, End: 2 * s}, {Start: 3 * s, End: 6 * s}}, 22050, nil, true, DeclinedFormats},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "cut.wav")
			res, err := r.Render(ctx, in, out, CutSpec{Keeps: tc.keeps, Total: l.Duration, Encode: Spec{Codec: CodecWAV}, Source: src})
			if err != nil {
				t.Fatal(err)
			}
			got, rate := pcmOf(t, out)
			if rate != tc.rate {
				t.Errorf("the cut is at %d Hz, want %d", rate, tc.rate)
			}
			if tc.name == "both chapters" && !slices.EqualFunc(got, want, slices.Equal) {
				t.Errorf("the cut holds %d samples, want the %d the two chapters play alone, the same", len(got[0]), len(want[0]))
			}
			if tc.streams != nil {
				var at []int64
				for _, j := range res.Loss.Joined {
					at = append(at, j.Offset)
				}
				if !slices.Equal(at, tc.streams) {
					t.Errorf("streams at %v, want %v", at, tc.streams)
				}
			}
			if res.InputWarnings != nil || res.Loss.Counted() {
				t.Errorf("a sound file came out damaged: %q, %+v", res.InputWarnings, res.Loss)
			}
			kept, converted, err := r.ProbeKept(ctx, in, src, tc.keeps, ProbeStream{SampleRate: 22050, Channels: 1})
			if err != nil {
				t.Fatal(err)
			}
			if kept.SampleRate != tc.rate || (converted != nil) != tc.converted {
				t.Errorf("ProbeKept = %d Hz, converted %q; want %d, converted %v", kept.SampleRate, converted, tc.rate, tc.converted)
			}
			for _, w := range converted {
				// The one that differs from what is kept ahead of it is in the input's
				// bytes, the intro at its end or the first chapter.
				want := l.Loss.Joined[1]
				if tc.rate == 44100 {
					want = l.Loss.Joined[3]
				}
				if at, ok := offsetOf(w); !ok || at < want.Offset || at >= want.End {
					t.Errorf("the remark %q is not on the bytes %d to %d", w, want.Offset, want.End)
				}
			}
			res, err = r.Render(ctx, in, filepath.Join(t.TempDir(), "cut.mp3"), CutSpec{Keeps: tc.keeps, Total: l.Duration, CopyCut: true, Encode: Spec{Codec: CodecMP3}, Source: src})
			if err != nil || res.Declined != tc.why {
				t.Errorf("a copy was declined for %v (%v), want %v", res.Declined, err, tc.why)
			}
			if _, br, err := r.PlanEncode(ctx, in, "out.mp3", Spec{Codec: CodecMP3, Bitrate: 256000}, src, tc.keeps); err != nil || (br == 256000) != (tc.rate == 44100) {
				t.Errorf("PlanEncode plans %d b/s (%v) for a cut at %d Hz", br, err, tc.rate)
			}
		})
	}

	// ADTS states no trims, so what is left of a rip once its announcement is gone
	// moves as packets though another file is joined on behind it.
	rip := mediatest.RipIntroAAC()
	if l, err = r.MeasureLength(ctx, writeTemp(t, "rip.aac", rip)); err != nil {
		t.Fatal(err)
	}
	in = writeTemp(t, "rip.aac", slices.Concat(rip, rip[l.Loss.Joined[1].Offset:]))
	if l, err = r.MeasureLength(ctx, in); err != nil {
		t.Fatal(err)
	}
	at := l.Loss.Joined[1].Start
	res, err := r.Render(ctx, in, filepath.Join(t.TempDir(), "cut.m4a"), CutSpec{Keeps: []cutrange.Range{{Start: at, End: l.Duration}}, Total: l.Duration, CopyCut: true, Encode: Spec{Codec: CodecAAC}, Source: l.Measured()})
	if err != nil || res.Mode != ModeCopy || res.Keeps[0].Start != at {
		t.Errorf("the rip without its announcement: mode %v, declined %v, keeps %v (%v); want its packets copied from %v", res.Mode, res.Declined, res.Keeps, err, at)
	}
}

// ffmpeg's concat writes one head that counts the frames of all it joined. Read
// alone, the first file is then far short of that count, which is no damage: the
// walk of the whole met none. Damage it did meet is told once, in its words, at its
// place, by a copy and a decode alike.
func TestRenderTellsAPartsDamageByTheWholeFile(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	one := chapterMP3(t, r, 440, 2000, 2, 44100)
	low := chapterMP3(t, r, 330, 2000, 1, 22050)
	cut := one[:len(one)*2/3]
	for _, tc := range []struct {
		name    string
		in      string
		stream  int // the one to keep
		damaged bool
	}{
		{"under one head", writeTemp(t, "concat.mp3", mediatest.ConcatRatesMP3()), 0, false},
		{"behind a broken one", writeTemp(t, "book.mp3", slices.Concat(cut, low, one)), 2, false},
		{"the broken one", writeTemp(t, "book.mp3", slices.Concat(low, cut, one)), 1, true},
	} {
		l, err := r.MeasureLength(ctx, tc.in)
		if err != nil {
			t.Fatal(err)
		}
		st := l.Loss.Joined[tc.stream]
		keeps := []cutrange.Range{{Start: st.Start, End: st.Start + st.Duration}}
		for _, copying := range []bool{true, false} {
			enc := Spec{Codec: CodecWAV}
			ext := ".wav"
			if copying {
				enc, ext = Spec{Codec: CodecMP3}, ".mp3"
			}
			res, err := r.Render(ctx, tc.in, filepath.Join(t.TempDir(), "cut"+ext), CutSpec{Keeps: keeps, Total: l.Duration, CopyCut: copying, Encode: enc, Source: l.Measured()})
			if err != nil {
				t.Fatal(err)
			}
			if (res.Mode == ModeCopy) != copying {
				t.Fatalf("%s: mode %v, declined %v", tc.name, res.Mode, res.Declined)
			}
			if !tc.damaged {
				if res.InputWarnings != nil || res.Loss.Counted() {
					t.Errorf("%s (copy %v): %q, %+v; want no damage", tc.name, copying, res.InputWarnings, res.Loss)
				}
				continue
			}
			if len(res.InputWarnings) == 0 {
				t.Errorf("%s (copy %v): no damage told", tc.name, copying)
			}
			for _, w := range res.InputWarnings {
				if !slices.Contains(l.Warnings, w) {
					t.Errorf("%s (copy %v): %q, which the walk of the file puts as %q", tc.name, copying, w, l.Warnings)
				}
			}
		}
	}
}

// partOfFile renders the streams of in from first to last, as l lists them, by copy
// and by decode, as cuts of the file and as pieces of a split.
func partOfFile(t *testing.T, r *Runner, in string, l Length, first, last int, check func(how string, res Result, declined CopyDecline, path string)) {
	t.Helper()
	ctx, dir := context.Background(), t.TempDir()
	st := l.Loss.Joined
	from, to := st[first].Start, st[last].Start+st[last].Duration
	keeps := []cutrange.Range{{Start: from, End: to}}
	for _, copying := range []bool{true, false} {
		how, out, enc := "cut by decode", filepath.Join(dir, "cut.wav"), Spec{Codec: CodecWAV}
		if copying {
			how, out, enc = "cut by copy", filepath.Join(dir, "cut.mp3"), Spec{Codec: CodecMP3}
		}
		res, err := r.Render(ctx, in, out, CutSpec{Keeps: keeps, Total: l.Duration, CopyCut: copying, Encode: enc, Source: l.Measured()})
		if err != nil {
			t.Fatalf("%s: %v", how, err)
		}
		check(how, Result{InputWarnings: res.InputWarnings, Loss: res.Loss}, res.Declined, out)
	}
	out := filepath.Join(dir, "piece.wav")
	rate := l.track.Fmt.Rate
	res, err := r.RenderSpan(ctx, in, out, samplesOf(from, rate), samplesOf(to, rate), l.Measured(), Spec{Codec: CodecWAV})
	if err != nil {
		t.Fatalf("piece by decode: %v", err)
	}
	check("piece by decode", res, NotDeclined, out)
	copies, _, err := r.PlanSpanCopies(ctx, in, []string{filepath.Join(dir, "piece.mp3")}, keeps, l.Duration, l.Measured())
	if errors.Is(err, waxerr.ErrIncompatibleSpec) {
		return // more than one file
	}
	if err != nil {
		t.Fatalf("piece by copy: %v", err)
	}
	defer copies.Close()
	if res, err = copies.Write(ctx, 0); err != nil {
		t.Fatalf("piece by copy: %v", err)
	}
	check("piece by copy", res, NotDeclined, res.Output)
}

// playedLength is how long the file at path plays, stated or not.
func playedLength(t *testing.T, r *Runner, path string) time.Duration {
	t.Helper()
	l, err := r.MeasureLength(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return l.Duration
}

// frameCut is an MP3 of ms at 48 kHz and 64 kb/s, whose frames are 192 bytes each,
// broken off where a frame ends after two thirds of it.
func frameCut(t *testing.T, r *Runner, ms int) []byte {
	t.Helper()
	b := chapterMP3(t, r, 440, ms, 2, 48000)
	if len(b)%192 != 0 {
		t.Fatalf("the file is %d bytes, not whole frames of 192", len(b))
	}
	return b[:len(b)/192*2/3*192]
}

// A download that broke off where a frame ends states how short it is at its very
// last byte, which for the file's last stream is the file's own end and for another
// is where the next one begins. It is told of the one it is about.
func TestDamageAtTheEndOfAPart(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	low, broke := chapterMP3(t, r, 330, 1000, 1, 22050), frameCut(t, r, 3000)
	for _, tc := range []struct {
		name    string
		files   [][]byte
		damaged []int
	}{{"last", [][]byte{low, broke}, []int{1}}, {"ahead of another", [][]byte{low, broke, low}, []int{1}}, {"two in a row", [][]byte{low, broke, broke, low}, []int{1, 2}}} {
		in := writeTemp(t, "book.mp3", slices.Concat(tc.files...))
		l, err := r.MeasureLength(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Loss.Joined) != len(tc.files) || len(l.Warnings) != len(tc.damaged) {
			t.Fatalf("%s: streams %+v, damage %q", tc.name, l.Loss.Joined, l.Warnings)
		}
		for i := range tc.files {
			var want []string
			if j := slices.Index(tc.damaged, i); j >= 0 {
				want = l.Warnings[j : j+1]
			}
			partOfFile(t, r, in, l, i, i, func(how string, res Result, _ CopyDecline, _ string) {
				if !slices.Equal(res.InputWarnings, want) || (res.Loss.TruncatedSamples > 0) != (want != nil) {
					t.Errorf("%s, file %d, %s: damage %q, %d samples short; want %q", tc.name, i, how, res.InputWarnings, res.Loss.TruncatedSamples, want)
				}
			})
		}
	}
}

// The walk of a file that opens with a broken-off MP3 can put how short that is at
// the end of the file, on no stream or the wrong one. The one that broke off still
// counts it: the file behind it has a head of its own, so its head's count is its own.
// Broken off inside a frame, that frame runs on over the next one's head.
func TestABrokenFileCountsItsOwnLoss(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	for name, onAFrame := range map[string]bool{"on a frame": true, "inside a frame": false} {
		b := mediatest.BrokenChapterMP3(onAFrame)
		in := writeTemp(t, "book.mp3", b)
		l, err := r.MeasureLength(context.Background(), in)
		if err != nil {
			t.Fatal(err)
		}
		if at, _ := offsetOf(l.Warnings[len(l.Warnings)-1]); len(l.Loss.Joined) != 3 || at != int64(len(b)) {
			t.Fatalf("%s: streams %+v, damage %q; want 3, and the count at the end of the file", name, l.Loss.Joined, l.Warnings)
		}
		for i := range 3 {
			partOfFile(t, r, in, l, i, i, func(how string, res Result, _ CopyDecline, _ string) {
				if short := res.Loss.TruncatedSamples > 0; short != (i == 0) {
					t.Errorf("%s, file %d, %s: %d samples short, damage %q; want the count on the first alone", name, i, how, res.Loss.TruncatedSamples, res.InputWarnings)
				}
			})
		}
	}
}

// The head a broken-off frame ran over is sought in a file's last bytes, which are no
// more than half of a short one, whose own head they would hold.
func TestAFilesOwnHeadIsNotTheNextOnes(t *testing.T) {
	short := settledSource{src: container.BytesSource(chapterMP3(t, NewRunner(RunnerConfig{}), 440, 200, 1, 48000))}
	if short.ranOver(0, short.src.Size()) {
		t.Error("a file's own head was taken for the next one's")
	}
}

// WaxFlow lists 64 findings of a file and no more, so what lies past the last of them
// is told by the part that it is in. How short one broke off is a count there, as
// anywhere, and no sentence beside it.
func TestAPartTellsDamagePastTheFilesList(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	low, high := chapterMP3(t, r, 330, 60000, 1, 22050), chapterMP3(t, r, 440, 3000, 2, 44100)
	for i := range 300 { // a connection that kept dropping
		copy(low[(i+1)*len(low)/302:], make([]byte, 120))
	}
	hole := len(high) / 2
	copy(high[hole:], make([]byte, 600))
	in := writeTemp(t, "rip.mp3", slices.Concat(low, high, frameCut(t, r, 3000)))
	l, err := r.MeasureLength(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	st := l.Loss.Joined
	if len(l.Warnings) != container.MaxWarnings || len(st) != 3 {
		t.Fatalf("%d findings in %d streams, want a full list and 3", len(l.Warnings), len(st))
	}
	partOfFile(t, r, in, l, 2, 2, func(how string, res Result, _ CopyDecline, _ string) {
		if res.InputWarnings != nil || res.Loss.TruncatedSamples == 0 {
			t.Errorf("the broken-off one, %s: damage %q, %d samples short; want the count alone", how, res.InputWarnings, res.Loss.TruncatedSamples)
		}
	})
	partOfFile(t, r, in, l, 1, 1, func(how string, res Result, _ CopyDecline, _ string) {
		if !slices.ContainsFunc(res.InputWarnings, func(w string) bool {
			at, ok := offsetOf(w)
			return ok && strings.Contains(w, "unparsable bytes skipped") && at > st[1].Offset && (at-st[1].Offset-int64(hole)) < 700
		}) {
			t.Errorf("%s: damage %q, want the hole at %d", how, res.InputWarnings, st[1].Offset+int64(hole))
		}
	})
}

// A span of a file that does not open says so once, under the class of what failed.
func TestRenderSpanOfNoAudio(t *testing.T) {
	in := writeTemp(t, "in.mp3", bytes.Repeat([]byte("no audio here "), 500))
	_, err := NewRunner(RunnerConfig{}).RenderSpan(context.Background(), in, filepath.Join(t.TempDir(), "out.wav"), 0, 100, Measured{}, Spec{Codec: CodecWAV})
	if !errors.Is(err, waxerr.ErrUnsupportedInput) || strings.Count(err.Error(), waxerr.ErrUnsupportedInput.Error()) != 1 {
		t.Errorf("err = %v, want ErrUnsupportedInput told once", err)
	}
}

// Read alone, the files behind a broken-off one are taken for the rest of it. A cut
// that keeps them with it is made of the whole file instead, which knows better.
func TestPartBehindABrokenFileIsReadWithTheWhole(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	low, broke := chapterMP3(t, r, 330, 1000, 1, 22050), chapterMP3(t, r, 440, 6000, 2, 44100)
	in := writeTemp(t, "book.mp3", slices.Concat(low, broke[:len(broke)/2], chapterMP3(t, r, 550, 1000, 2, 44100)))
	l, err := r.MeasureLength(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Loss.Joined) != 3 {
		t.Fatalf("streams %+v, want 3", l.Loss.Joined)
	}
	want := l.Loss.Joined[1].Duration + l.Loss.Joined[2].Duration
	// It comes in the format the whole opens in, which is what an encoder gets.
	keeps := []cutrange.Range{{Start: l.Loss.Joined[1].Start, End: l.Duration}}
	if _, br, err := r.PlanEncode(context.Background(), in, "out.mp3", Spec{Codec: CodecMP3, Bitrate: 320000}, l.Measured(), keeps); err != nil || br != 160000 {
		t.Errorf("PlanEncode plans %d b/s (%v), want the 160000 of 22050 Hz", br, err)
	}
	partOfFile(t, r, in, l, 1, 2, func(how string, res Result, declined CopyDecline, path string) {
		if got := res.Loss.Joined; len(got) != 2 || got[0].Offset != l.Loss.Joined[1].Offset || got[1].Offset != l.Loss.Joined[2].Offset {
			t.Errorf("%s: streams %+v, want the two kept", how, got)
		}
		if how == "cut by copy" && declined == NotDeclined {
			t.Errorf("%s: two files were copied as one", how)
		}
		if got := playedLength(t, r, path); (got - want).Abs() > 2*time.Millisecond {
			t.Errorf("%s: %v, want the %v the two play", how, got, want)
		}
	})
}

// A part plays as much as the file plays of it. The trim at the end of what ffmpeg
// joined is in the one head it wrote, which the last file read alone lacks.
func TestAPartIsAsLongAsInTheFile(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	in := writeTemp(t, "concat.mp3", mediatest.ConcatRatesMP3())
	l, err := r.MeasureLength(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	for i, st := range l.Loss.Joined {
		partOfFile(t, r, in, l, i, i, func(how string, res Result, _ CopyDecline, path string) {
			if got := playedLength(t, r, path); (got - st.Duration).Abs() > time.Millisecond {
				t.Errorf("file %d, %s: %v, the file plays %v of it", i, how, got, st.Duration)
			}
			if got := res.Loss.Joined; len(got) != 1 || (got[0].Duration-st.Duration).Abs() > time.Millisecond {
				t.Errorf("file %d, %s: listed as %+v, want %v", i, how, got, st.Duration)
			}
		})
	}
}

// Behind an MP3 that broke off, a file can play longer in the whole than alone, its
// head as audio with it. A cut that ends in what only the whole plays of it is of
// all that it holds alone.
func TestSpansStayInsideAPart(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	one := chapterMP3(t, r, 440, 1000, 2, 44100)
	in := writeTemp(t, "book.mp3", slices.Concat(one, one))
	l, err := r.MeasureLength(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	src, closeSrc, err := openSource(in)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSrc()
	const s, ms = time.Second, time.Millisecond
	of, _, _, err := r.narrowed(ctx, l.Measured().of(src, "mp3", in), []cutrange.Range{{Start: s, End: 2 * s}}, 2*s, 0, true)
	if err != nil || of.part == nil {
		t.Fatalf("the second file is no part of the two (%v)", err)
	}
	past := cutrange.Range{Start: 0, End: s + 50*ms}
	cut, why, err := r.planCut(of, "mp3", []cutrange.Range{past}, s+87*ms, false)
	if err != nil || why != NotDeclined || cut.spans[0].To != 44100 {
		t.Errorf("planned to sample %v, declined %v (%v); want its last, 44100", cut.spans, why, err)
	}
	if from, to := of.bounds(past, s+87*ms); from != 0 || to != 44100 {
		t.Errorf("decoded over %d to %d, want 0 to 44100", from, to)
	}
}

// A hole in the first of the files ffmpeg joined is told where it is, and brings no
// count of what is missing with it: the head's is of all of them.
func TestDamageUnderOneHeadBringsNoCount(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	b := mediatest.ConcatRatesMP3()
	copy(b[6000:], make([]byte, 900))
	in := writeTemp(t, "concat.mp3", b)
	l, err := r.MeasureLength(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	hole := l.Warnings[:1] // what follows is of the whole, at its end
	partOfFile(t, r, in, l, 0, 0, func(how string, res Result, _ CopyDecline, _ string) {
		if !slices.Equal(res.InputWarnings, hole) || res.Loss.TruncatedSamples != 0 {
			t.Errorf("%s: damage %q, %d samples short; want %q and none", how, res.InputWarnings, res.Loss.TruncatedSamples, hole)
		}
	})
}

// What a cut converts is told by the streams it keeps: each format once, at the
// first of them in it, never one that only a stream left out was in.
func TestProbeKeptTellsOfTheStreamsKept(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	song, ad, talk := chapterMP3(t, r, 440, 1000, 2, 44100), chapterMP3(t, r, 330, 1000, 1, 22050), chapterMP3(t, r, 330, 1000, 1, 24000)
	in := writeTemp(t, "radio.mp3", slices.Concat(song, ad, talk, ad, song, ad))
	l, err := r.MeasureLength(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	st := l.Loss.Joined
	if len(st) != 6 {
		t.Fatalf("streams %+v, want 6", st)
	}
	remark := func(format string, i int) string {
		return fmt.Sprintf("the stream goes on at %s, which plays converted to 44100 Hz stereo (offset %d)", format, st[i].Offset)
	}
	for _, tc := range []struct {
		name string
		drop [][2]int
		want []string
	}{
		{"the first ad and the talk cut out", [][2]int{{1, 2}}, []string{remark("22050 Hz mono", 3)}},
		{"the first ad cut out", [][2]int{{1, 1}}, []string{remark("24000 Hz mono", 2), remark("22050 Hz mono", 3)}},
		{"all but the songs cut out", [][2]int{{1, 3}, {5, 5}}, nil},
	} {
		var drop []cutrange.Range
		for _, d := range tc.drop {
			drop = append(drop, cutrange.Range{Start: st[d[0]].Start, End: st[d[1]].Start + st[d[1]].Duration})
		}
		_, got, err := r.ProbeKept(ctx, in, l.Measured(), cutrange.Keeps(drop, l.Duration), ProbeStream{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q\nwant %q", tc.name, got, tc.want)
		}
	}
	// The wording is the engine's, which tells of the whole.
	if len(l.Converted) != 2 || !strings.HasPrefix(l.Converted[0], "the stream goes on at 22050 Hz mono, which plays converted to 44100 Hz stereo (offset ") {
		t.Errorf("the engine's remarks = %q", l.Converted)
	}
}

// A copy into raw ADTS is declined for the container only once the packets were
// read, and a plan canceled there is canceled, not declined for the cut's shape.
func TestCanceledPlanIsNoRefusal(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	in := encodedFixture(t, t.TempDir(), CodecAAC)
	src, closeSrc, err := openSource(in)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSrc()
	ctx, cancel := context.WithCancel(context.Background())
	of, err := r.settled(ctx, src, "m4a", in, Measured{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	total := SampleTime(of.track.Samples, of.track.Fmt.Rate)
	if _, why, err := r.planCut(of, "aac", []cutrange.Range{{Start: 200 * time.Millisecond, End: total}}, total, false); !errors.Is(err, context.Canceled) {
		t.Errorf("declined %v (%v), want the cancellation", why, err)
	}
}

// A long MP3's index comes with its measurement (WaxFlow keeps one of 4096 frames
// up, and seeks for 2 MiB ahead of a cut), and a cut placed by it is the one a read
// of all that lies ahead places.
func TestCutPlacedByTheIndexIsTheSame(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := filepath.Join(dir, "long.mp3")
	if _, err := r.Transcode(ctx, writeTemp(t, "in.wav", mediatest.ToneWAVMs(440, 112000, 1, 22050)), in, Spec{Codec: CodecMP3, Bitrate: 160000}); err != nil {
		t.Fatal(err)
	}
	l, err := r.MeasureLength(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	src := l.Measured()
	if len(src.index) == 0 {
		t.Fatal("the measurement kept no index")
	}
	render := func(src Measured) []byte {
		t.Helper()
		out := filepath.Join(t.TempDir(), "cut.mp3")
		if res, err := r.Render(ctx, in, out, CutSpec{Keeps: []cutrange.Range{{Start: 110543 * time.Millisecond, End: 111 * time.Second}}, Total: l.Duration, CopyCut: true, Encode: Spec{Codec: CodecMP3}, Source: src}); err != nil || res.Mode != ModeCopy {
			t.Fatalf("mode %v (%v)", res.Mode, err)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	placed := render(src)
	src.index = nil
	if read := render(src); !slices.Equal(placed, read) {
		t.Errorf("the cut placed by the index is %d bytes, by a read %d, and they differ", len(placed), len(read))
	}
}

// Each explicit copy request is refused in the terms of the reason that applied,
// and with what else gets the cut where something does.
func TestRenderRequireCopyNamesTheReason(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	mp3, flac := encodedFixture(t, dir, CodecMP3), encodedFixture(t, dir, CodecFLAC)
	book := chapterMP3(t, r, 440, 1000, 1, 44100)
	joined := writeTemp(t, "book.mp3", slices.Concat(book, book))
	keeps := []cutrange.Range{{Start: 0, End: 500 * time.Millisecond}, {Start: 1200 * time.Millisecond, End: 2 * time.Second}}
	for _, tc := range []struct {
		name, in, out string
		spec          CutSpec
		want          []string
	}{
		{"the codec", flac, "a.flac", CutSpec{RequireCopyCutMode: true}, []string{"flac packets cannot be cut in place (opus, mp3 and aac can)", "drop --cut-mode copy"}},
		{"the codec, spliced", flac, "b.mka", CutSpec{SpliceTrims: true}, []string{"flac packets cannot be cut in place", "--cut-mode accurate"}},
		{"the spans", mp3, "c.mp3", CutSpec{RequireCopyFormat: true}, []string{"keeps one span", "drop --format copy"}},
		{"the joins", joined, "d.mp3", CutSpec{RequireCopyCutMode: true, Keeps: []cutrange.Range{{Start: 200 * time.Millisecond, End: 2 * time.Second}}}, []string{"more than one of the MP3 files joined", "cut each of them out on its own"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.Total, tc.spec.CopyCut, tc.spec.Encode = 2*time.Second, true, Spec{Codec: CodecMP3}
			if tc.spec.Keeps == nil {
				tc.spec.Keeps = keeps
			}
			_, err := r.Render(context.Background(), tc.in, filepath.Join(dir, tc.out), tc.spec)
			if !errors.Is(err, waxerr.ErrIncompatibleSpec) {
				t.Fatalf("err = %v, want ErrIncompatibleSpec", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want %q in it", err, want)
				}
			}
			if strings.Contains(err.Error(), "stream start") {
				t.Errorf("err = %v, want the one reason alone", err)
			}
		})
	}
}

// The engine's remarks on joined files come apart: a stream that plays converted
// is told, where one begins is not, since the streams are listed. Both are known
// by the engine's wording, which this holds to files it reads.
func TestMeasureLengthSortsItsRemarks(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	rip, err := r.MeasureLength(ctx, writeTemp(t, "rip.aac", mediatest.RipIntroAAC()))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"the stream goes on at 44100 Hz stereo, which plays converted to 22050 Hz mono (offset 2483)"}; !slices.Equal(rip.Converted, want) || rip.Notes != nil {
		t.Errorf("converted %q, notes %q; want %q alone", rip.Converted, rip.Notes, want)
	}
	one := chapterMP3(t, r, 440, 1000, 1, 44100)
	id3v1 := append([]byte("TAGChapter"), make([]byte, 118)...)
	book, err := r.MeasureLength(ctx, writeTemp(t, "book.mp3", slices.Concat(one, id3v1, one)))
	if err != nil {
		t.Fatal(err)
	}
	if len(book.Loss.Joined) != 2 || book.Converted != nil || book.Notes != nil {
		t.Errorf("joined %+v, converted %q, notes %q; want two streams and no remark", book.Loss.Joined, book.Converted, book.Notes)
	}
	// The remark is there to be left out.
	med, err := openFileMedia(writeTemp(t, "book.mp3", slices.Concat(one, id3v1, one)), "mp3")
	if err != nil {
		t.Fatal(err)
	}
	defer med.Close()
	if _, err := med.SeekSample(ctx, 1<<40); err != nil {
		t.Fatal(err)
	}
	if notes := med.Info().Notes; len(notes) != 1 || !strings.Contains(notes[0], joinedMark) {
		t.Errorf("the engine's notes = %q, want one with %q", notes, joinedMark)
	}
}

// A head that counts frames of two lengths as if of one states no length, and the
// probe says that only a walk has it. The measurement's is what a decode delivers.
func TestProbeSaysAStreamMayChangeFormat(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{})
	in := writeTemp(t, "book.mp3", mediatest.ConcatRatesMP3())
	p := mustProbe(t, r, in)
	if a, _ := p.AudioStream(); !p.MayChangeFormat || a.Samples != mediatest.ConcatRatesStated {
		t.Errorf("MayChangeFormat = %v, %d samples; want true and the head's %d", p.MayChangeFormat, a.Samples, mediatest.ConcatRatesStated)
	}
	l, err := r.MeasureLength(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if got := int64(len(samplesOfFile(t, in)[0])); l.Samples != mediatest.ConcatRatesPlayed || got != l.Samples {
		t.Errorf("measured %d, decoded %d; want %d", l.Samples, got, mediatest.ConcatRatesPlayed)
	}
	if p := mustProbe(t, r, encodedFixture(t, t.TempDir(), CodecMP3)); p.MayChangeFormat {
		t.Error("an MP3 whose encoder counted it may change format")
	}
}

func TestOffsetBy(t *testing.T) {
	found := []string{"19 unparsable bytes skipped (offset 2464)", "no place", "(offset 5) inside"}
	want := []string{"19 unparsable bytes skipped (offset 2564)", "no place", "(offset 5) inside"}
	if got := offsetBy(found, 100); !slices.Equal(got, want) || found[0] != "19 unparsable bytes skipped (offset 2464)" {
		t.Errorf("offsetBy = %q, want %q and the list left as it was", got, want)
	}
}

func TestAndList(t *testing.T) {
	for want, names := range map[string][]string{"": nil, "opus": {"opus"}, "opus and aac": {"opus", "aac"}, "opus, mp3 and aac": {"opus", "mp3", "aac"}} {
		if got := andList(names); got != want {
			t.Errorf("andList(%q) = %q, want %q", names, got, want)
		}
	}
}

// Spans copied out of a file meet exactly: one after another they decode to what
// the file does, sample for sample. All are planned before any is written, so one
// that no copy takes is refused by its index with nothing on disk.
func TestSpanCopiesMeetExactly(t *testing.T) {
	ctx := context.Background()
	r := NewRunner(RunnerConfig{MaxProcs: 1})
	dir := t.TempDir()
	const s = time.Second
	spans := []cutrange.Range{{Start: 0, End: 1200 * time.Millisecond}, {Start: 1200 * time.Millisecond, End: 2160 * time.Millisecond}, {Start: 2160 * time.Millisecond, End: 3 * s}}
	m4a := filepath.Join(dir, "in.m4a")
	if _, err := r.Transcode(ctx, wavFixture(t, 3, 2), m4a, Spec{Codec: CodecAAC}); err != nil {
		t.Fatal(err)
	}
	for in, ext := range map[string]string{
		writeTemp(t, "in.mp3", chapterMP3(t, r, 440, 3000, 2, 44100)): "mp3",
		encodeFixture(t, r, dir, "in.opus", CodecOpus):                "opus",
		m4a: "m4a",
	} {
		t.Run(ext, func(t *testing.T) {
			l, err := r.MeasureLength(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			outs := []string{filepath.Join(dir, "1."+ext), filepath.Join(dir, "2."+ext), filepath.Join(dir, "3."+ext)}
			copies, _, err := r.PlanSpanCopies(ctx, in, outs, spans, l.Duration, l.Measured())
			if err != nil {
				t.Fatal(err)
			}
			defer copies.Close()
			got := make([][]float32, 2)
			for i, out := range outs {
				res, err := copies.Write(ctx, i)
				if err != nil {
					t.Fatal(err)
				}
				if res.Codec != CodecCopy || res.Size == 0 || res.Loss.Counted() || res.InputWarnings != nil {
					t.Errorf("span %d: %+v, want a clean copy", i, res)
				}
				for c, more := range samplesOfFile(t, out) {
					got[c] = append(got[c], more...)
				}
			}
			for c, want := range samplesOfFile(t, in) {
				if len(got[c]) != len(want) {
					t.Fatalf("channel %d: the spans hold %d samples, the file %d", c, len(got[c]), len(want))
				}
				// A decoder that starts inside a stream converges on it: an MP3's is
				// exact behind the frame the cut opens on, an Opus one settles over
				// the piece's first tenth of a second, and an AAC one is within the
				// noise of its coding.
				var worst float32
				for i := range want {
					worst = max(worst, got[c][i]-want[i], want[i]-got[c][i])
				}
				if limit := map[string]float32{"mp3": 0, "opus": 6e-2, "m4a": 1e-3}[ext]; worst > limit {
					t.Errorf("channel %d is off by up to %g, want %g at most", c, worst, limit)
				}
			}
		})
	}
	flac := encodeFixture(t, r, dir, "in.flac", CodecFLAC)
	if _, i, err := r.PlanSpanCopies(ctx, flac, []string{"1.flac", "2.flac", "3.flac"}, spans, 3*s, Measured{}); i != 0 || !errors.Is(err, waxerr.ErrIncompatibleSpec) || !strings.Contains(err.Error(), "flac packets cannot be cut in place") {
		t.Errorf("a flac: span %d, %v; want the first refused by the codec", i, err)
	}
	one := chapterMP3(t, r, 440, 1500, 1, 44100)
	if _, i, err := r.PlanSpanCopies(ctx, writeTemp(t, "book.mp3", slices.Concat(one, one)), []string{"1.mp3", "2.mp3", "3.mp3"}, spans, 3*s, Measured{}); i != 1 || !strings.Contains(err.Error(), "more than one of the MP3 files joined") {
		t.Errorf("a joined mp3: span %d, %v; want the one across the join refused for it", i, err)
	}
}
