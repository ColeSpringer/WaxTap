package waxtap

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxtap/v3/internal/mediatest"
)

// frontTrimmedVorbis writes an Ogg Vorbis stream that starts before time zero
// (mediatest.FrontTrimVorbis): a front trim Matroska states and a packet copy
// into Ogg cannot, so the engine declines that copy.
func frontTrimmedVorbis(t *testing.T, c *Client, dir string) string {
	t.Helper()
	ctx := context.Background()
	wav := filepath.Join(dir, "src.wav")
	if err := os.WriteFile(wav, mediatest.SineWAV(2, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "plain.ogg")
	if _, err := c.Process(ctx, ProcessRequest{
		Input:       wav,
		ProcessSpec: ProcessSpec{Output: ToFile(plain), Transcode: &TranscodeSpec{Format: FormatVorbis}},
	}); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	whole, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	trimmed, _, err := mediatest.FrontTrimVorbis(whole)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "trimmed.ogg")
	if err := os.WriteFile(in, trimmed, 0o644); err != nil {
		t.Fatal(err)
	}
	return in
}

// A request for the format a source is already in is delivered as a packet
// copy, which nobody asked for by name, or, in the container the output
// names, as the file itself. A Vorbis stream that starts before time zero is
// one no copy into Ogg takes: under an Ogg name it is the output already and
// is handed over whole; from Matroska into Ogg the engine declines the copy,
// so the encoder the request named delivers it, the trim applied by the
// decode, and says why. An explicit copy into Ogg is refused, and Matroska,
// which states the trim, takes the packets.
func TestProcessEncodesWhereAKeptCopyDeclines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := frontTrimmedVorbis(t, c, dir)
	src, _ := mustProbeFile(t, c, in).AudioStream()
	if src.Delay <= 0 {
		t.Fatalf("the fixture states no front trim: %+v", src)
	}

	if ok, err := c.CanCopy(ctx, in, filepath.Join(dir, "x.ogg")); err != nil || ok {
		t.Errorf("CanCopy into Ogg = %v, %v; want false", ok, err)
	}
	if ok, err := c.CanCopy(ctx, in, filepath.Join(dir, "x.mka")); err != nil || !ok {
		t.Errorf("CanCopy into Matroska = %v, %v; want true", ok, err)
	}
	process := func(input, out string, f TranscodeFormat) (*Result, error) {
		return c.Process(ctx, ProcessRequest{Input: input, ProcessSpec: ProcessSpec{Output: ToFile(filepath.Join(dir, out)), Transcode: &TranscodeSpec{Format: f}}})
	}

	same, err := process(in, "named.ogg", FormatVorbis)
	if err != nil {
		t.Fatalf("a named vorbis into Ogg: %v", err)
	}
	whole, _ := os.ReadFile(in)
	if got, _ := os.ReadFile(filepath.Join(dir, "named.ogg")); same.Transcoded || !same.Unchanged || !bytes.Equal(got, whole) || hasWarning(same, WarnCopyDecoded) {
		t.Errorf("Transcoded = %v, Unchanged = %v, bytes equal %v, warnings %v; want the Ogg handed over whole",
			same.Transcoded, same.Unchanged, bytes.Equal(got, whole), same.Warnings)
	}

	if _, err := process(in, "copy.ogg", FormatCopy); !errors.Is(err, ErrIncompatibleSpec) {
		t.Errorf("an explicit copy into Ogg = %v, want ErrIncompatibleSpec", err)
	}

	kept, err := process(in, "named.mka", FormatVorbis)
	if err != nil {
		t.Fatalf("a named vorbis into Matroska: %v", err)
	}
	if kept.Transcoded || hasWarning(kept, WarnCopyDecoded) {
		t.Errorf("Transcoded = %v, warnings %v into Matroska, which states the trim and takes the copy", kept.Transcoded, kept.Warnings)
	}

	res, err := process(filepath.Join(dir, "named.mka"), "back.ogg", FormatVorbis)
	if err != nil {
		t.Fatalf("a named vorbis from Matroska into Ogg: %v, want the encoder the request named", err)
	}
	if !res.Transcoded {
		t.Error("Transcoded = false; the copy the engine declines cannot have been taken")
	}
	if d := warningDetail(res, WarnCopyDecoded); !strings.Contains(d, "before time zero") || !strings.Contains(d, "second lossy generation") {
		t.Errorf("copy-decoded = %q, want it naming the front trim and the generation", d)
	}
	if out, _ := mustProbeFile(t, c, filepath.Join(dir, "back.ogg")).AudioStream(); out.CodecName != "vorbis" || out.Delay != 0 || out.Samples != src.Samples {
		t.Errorf("output = %s, %d samples after a %d-sample trim; want vorbis holding the %d the source plays, from time zero",
			out.CodecName, out.Samples, out.Delay, src.Samples)
	}
}

// A chained stream, as a recording of an Icecast stream is, is one no packet
// copy carries: each link opens with its own headers. Under an Ogg name the
// rip already is the output and is handed over whole, every link with it; a
// request for its format in another container encodes it and says why; an
// explicit copy is refused naming the cause; a smart cut decodes and says the
// same; and a lossless format, which loses nothing further, says nothing.
func TestProcessChainedStreamSaysWhyItEncoded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := filepath.Join(dir, "rip.opus")
	if err := os.WriteFile(in, mediatest.ChainedOpus(), 0o644); err != nil {
		t.Fatal(err)
	}
	process := func(name string, spec ProcessSpec) (*Result, error) {
		spec.Output = ToFile(filepath.Join(dir, name))
		return c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: spec})
	}

	res, err := process("named.opus", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatOpus}})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(res.OutputPath); res.Transcoded || !res.Unchanged || !bytes.Equal(got, mediatest.ChainedOpus()) || hasWarning(res, WarnCopyDecoded) {
		t.Errorf("Transcoded = %v, Unchanged = %v, warnings %v; want the rip handed over whole", res.Transcoded, res.Unchanged, res.Warnings)
	}

	res, err = process("named.mka", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatOpus}})
	if err != nil {
		t.Fatal(err)
	}
	if d := warningDetail(res, WarnCopyDecoded); !res.Transcoded || !strings.Contains(d, "already opus") || !strings.Contains(d, "chained stream") {
		t.Errorf("Transcoded = %v, copy-decoded %q; want an encode that names the chained stream", res.Transcoded, d)
	}
	if out, _ := mustProbeFile(t, c, res.OutputPath).AudioStream(); out.Samples != mediatest.ChainedOpusSamples {
		t.Errorf("output holds %d samples, want every link's %d", out.Samples, mediatest.ChainedOpusSamples)
	}

	_, err = process("copy.opus", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatCopy}})
	if !errors.Is(err, ErrIncompatibleSpec) || !strings.Contains(err.Error(), "chained stream") {
		t.Errorf("an explicit copy = %v, want ErrIncompatibleSpec naming the chained stream", err)
	}

	res, err = process("cut.opus", ProcessSpec{Cut: &CutSpec{Ranges: []TimeRange{{Start: 0, End: 100 * time.Millisecond}}}})
	if err != nil {
		t.Fatal(err)
	}
	if d := warningDetail(res, WarnCutDecoded); !strings.Contains(d, "chained stream") {
		t.Errorf("cut-decoded = %q, want it naming the chained stream", d)
	}

	res, err = process("lossless.flac", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatFLAC}})
	if err != nil {
		t.Fatal(err)
	}
	if hasWarning(res, WarnCopyDecoded) {
		t.Errorf("a FLAC encode warned copy-decoded: %v", res.Warnings)
	}
}

// A rip of a station that changed codec behind a song plays that song and
// nothing chained on behind it. Opening it cannot tell that from a rip whose
// later songs play on; a walk can, so the copy is walked first, and every route
// that can keep the song's packets does. What does not play is counted.
func TestProcessCopiesARipThatChangesCodec(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in, links := chainedRip(t, c, dir, FormatOpus, FormatVorbis)
	song := filepath.Join(dir, "linka.ogg") // the first link, a file of its own
	process := func(t *testing.T, input, name string, spec ProcessSpec) *Result {
		t.Helper()
		spec.Output = ToFile(filepath.Join(dir, name))
		res, err := c.Process(ctx, ProcessRequest{Input: input, ProcessSpec: spec})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// A copy nobody named would leave the rest of the file behind.
	if ok, err := c.CanCopy(ctx, in, filepath.Join(dir, "x.opus")); err != nil || ok {
		t.Errorf("CanCopy = %v, %v; want false: the file goes on behind the song", ok, err)
	}
	if ok, err := c.CanCopy(ctx, song, filepath.Join(dir, "x.opus")); err != nil || !ok {
		t.Errorf("CanCopy of the song's own file = %v, %v; want true", ok, err)
	}
	whole := process(t, in, "whole.opus", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatOpus}})
	if got, want := fileBytes(t, whole.OutputPath), fileBytes(t, in); !whole.Unchanged || !bytes.Equal(got, want) {
		t.Errorf("the format it is in, into its own container: Unchanged = %v, %d bytes; want the file's %d", whole.Unchanged, len(got), len(want))
	}
	for _, tc := range []struct {
		name, ext string
		spec      ProcessSpec
	}{
		{"an explicit copy", ".opus", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatCopy}}},
		{"the format it is in", ".mka", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatOpus}}},
		{"a gain in the header", ".opus", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatOpus}, Loudness: &LoudnessSpec{Mode: LoudnessApply, Target: -20}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := process(t, in, "rip"+tc.ext, tc.spec)
			if res.Transcoded || hasWarning(res, WarnCopyDecoded) {
				t.Fatalf("Transcoded = %v, warnings %v; want the packets copied", res.Transcoded, res.Warnings)
			}
			if res.UnplayedBytes != int64(len(links[1])) || !strings.HasPrefix(warningDetail(res, WarnInputNote), "the source goes on for ") {
				t.Errorf("UnplayedBytes = %d, input-note %q; want the second link's %d told", res.UnplayedBytes, warningDetail(res, WarnInputNote), len(links[1]))
			}
			// The song's own file comes out the same.
			alone := process(t, song, "alone"+tc.ext, tc.spec)
			got, _ := os.ReadFile(res.OutputPath)
			want, _ := os.ReadFile(alone.OutputPath)
			if len(want) == 0 || !bytes.Equal(got, want) {
				t.Errorf("the rip's copy is %d bytes, the song's own %d; want the same file", len(got), len(want))
			}
			for _, r := range []*Result{res, alone} {
				if err := os.Remove(r.OutputPath); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// A Matroska track can trim samples between its packets: an exact packet cut
// writes such a trim at each join, and mkvmerge's append leaves one where it
// joined two files. Only a copy into Matroska carries it, and only a walk of
// the packets finds it, so a copy planned on the headers started and the
// engine refused it part way, failing a request the encoder could deliver.
// The copy is walked first: one nobody named falls back to the encoder and
// says why, and one named is refused for what the file is.
func TestProcessEncodesWhereAWalkFindsAnInnerTrim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := filepath.Join(dir, "cut.mka")
	if _, err := c.Process(ctx, ProcessRequest{Input: opusFixture(t, c, dir, "src"), ProcessSpec: ProcessSpec{
		Output: ToFile(in), Cut: &CutSpec{Ranges: []TimeRange{{Start: time.Second, End: 1500 * time.Millisecond}}, Mode: CutCopyExact},
	}}); err != nil {
		t.Fatal(err)
	}
	process := func(name string, spec ProcessSpec) (*Result, error) {
		spec.Output = ToFile(filepath.Join(dir, name))
		return c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: spec})
	}

	if ok, err := c.CanCopy(ctx, in, filepath.Join(dir, "x.opus")); err != nil || ok {
		t.Errorf("CanCopy into Ogg = %v, %v; want false", ok, err)
	}
	if ok, err := c.CanCopy(ctx, in, filepath.Join(dir, "x.mka")); err != nil || !ok {
		t.Errorf("CanCopy into Matroska = %v, %v; want true", ok, err)
	}
	res, err := process("named.opus", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatOpus}})
	if err != nil {
		t.Fatalf("a named opus into Ogg: %v", err)
	}
	if d := warningDetail(res, WarnCopyDecoded); !res.Transcoded || !strings.Contains(d, "already opus") || !strings.Contains(d, "middle of the stream") {
		t.Errorf("Transcoded = %v, copy-decoded %q; want an encode that names the inner trim", res.Transcoded, d)
	}
	_, err = process("copy.opus", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatCopy}})
	if !errors.Is(err, ErrIncompatibleSpec) || !strings.Contains(err.Error(), "middle of the stream") || !strings.Contains(err.Error(), ".mka") {
		t.Errorf("an explicit copy = %v, want ErrIncompatibleSpec naming the inner trim and the Matroska way out", err)
	}
	if res, err = process("copy.mka", ProcessSpec{Transcode: &TranscodeSpec{Format: FormatCopy}}); err != nil || res.Transcoded {
		t.Errorf("a copy into Matroska = %+v, %v; want the packets copied", res, err)
	}
}

// A file handed over as it is reports itself as the output it became: the
// name it was delivered under and what its probe says, not the input's
// extension and zeros.
func TestProcessHandedOverAsItIsReportsTheOutput(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	c := newOfflineClient(t)
	in := opusFixture(t, c, dir, "in")
	res, err := c.Process(ctx, ProcessRequest{Input: in, ProcessSpec: ProcessSpec{
		Output: ToFile(filepath.Join(dir, "out.ogg")), Transcode: &TranscodeSpec{Format: FormatOpus},
	}})
	if err != nil {
		t.Fatal(err)
	}
	f := res.OutputFormat
	if !res.Unchanged || res.Transcoded || f.Extension != "ogg" || f.SampleRate != 48000 || f.Channels != 2 || f.Duration <= 0 {
		t.Errorf("Unchanged = %v, Transcoded = %v, OutputFormat = %+v; want the .ogg it is, at 48 kHz stereo with a length",
			res.Unchanged, res.Transcoded, f)
	}
}

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
