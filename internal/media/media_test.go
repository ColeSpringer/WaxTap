package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colespringer/waxflow"
	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/format"
	wferr "github.com/colespringer/waxflow/waxerr"
	"github.com/colespringer/waxlabel"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/waxerr"
)

// wavFixture writes a pure-Go WAV sine of the given length/channels and returns
// its path.
func wavFixture(t *testing.T, seconds, channels int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "in.wav")
	if err := os.WriteFile(p, mediatest.SineWAV(seconds, channels), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// encodeFixture transcodes a WAV to codec at name (in dir) and returns its path.
func encodeFixture(t *testing.T, r *Runner, dir, name string, c Codec) string {
	t.Helper()
	src := wavFixture(t, 3, 2)
	out := filepath.Join(dir, name)
	if _, err := r.Transcode(context.Background(), src, out, Spec{Codec: c}); err != nil {
		t.Fatalf("encode %s: %v", name, err)
	}
	return out
}

// hotFixture writes a float WAV carrying overs samples per channel planted
// past full scale and returns its path; encoding it to an integer output must
// clip exactly 2*overs samples (stereo).
func hotFixture(t *testing.T, overs int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hot.wav")
	if err := os.WriteFile(p, mediatest.HotFloatWAV(1, 2, overs), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTranscodeReportsLevels(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()

	out := filepath.Join(dir, "hot.flac")
	res, err := r.Transcode(context.Background(), hotFixture(t, 13), out, Spec{Codec: CodecFLAC})
	if err != nil {
		t.Fatal(err)
	}
	// 13 overs per channel, stereo: the quantizer clamps all 26.
	l := res.Levels
	if l.ClippedSamples != 26 || l.Samples != 44100 || l.Channels != 2 || !l.Quantized {
		t.Errorf("Levels = %+v, want 26 clipped of 44100x2 quantized", l)
	}
	if want := "clipping: 26 of 88200"; !strings.Contains(l.Note(), want) {
		t.Errorf("Note() = %q, want it to carry %q", l.Note(), want)
	}

	// A clean encode warrants no note...
	clean := filepath.Join(dir, "clean.flac")
	cres, err := r.Transcode(context.Background(), wavFixture(t, 1, 2), clean, Spec{Codec: CodecFLAC})
	if err != nil {
		t.Fatal(err)
	}
	if cres.Levels.ClippedSamples != 0 || cres.Levels.Note() != "" {
		t.Errorf("clean encode Levels = %+v (note %q), want no clipping and no note", cres.Levels, cres.Levels.Note())
	}

	// ...and a container copy never earns one, whatever the source held.
	copied := filepath.Join(dir, "hot.mka")
	rres, err := r.Transcode(context.Background(), out, copied, Spec{Codec: CodecCopy})
	if err != nil {
		t.Fatal(err)
	}
	if rres.Levels != (Levels{}) {
		t.Errorf("remux Levels = %+v, want zero (a packet copy re-derives no samples)", rres.Levels)
	}
}

// TestTranscodeReportsTruePeakOnly covers the other half of the level report: a
// source whose stored samples stay under full scale while the waveform between
// them crosses it. The quantizer clamps nothing, so only the output true-peak
// meter can say playback will clip.
func TestTranscodeReportsTruePeakOnly(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := filepath.Join(dir, "isp.wav")
	if err := os.WriteFile(in, mediatest.IntersampleHotWAV(1, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := r.Transcode(context.Background(), in, filepath.Join(dir, "isp.flac"), Spec{Codec: CodecFLAC})
	if err != nil {
		t.Fatal(err)
	}
	l := res.Levels
	if l.ClippedSamples != 0 || !l.Quantized || l.TruePeak < 1.1 || l.TruePeak > 1.3 {
		t.Errorf("Levels = %+v, want no clipped samples and a ~1.2 true peak", l)
	}
	if !strings.Contains(l.Note(), "true peak:") {
		t.Errorf("Note() = %q, want the true-peak wording", l.Note())
	}
}

func TestCodecStringExtensionLossless(t *testing.T) {
	cases := []struct {
		c        Codec
		str, ext string
		lossless bool
	}{
		{CodecCopy, "copy", "", true},
		{CodecFLAC, "flac", "flac", true},
		{CodecALAC, "alac", "m4a", true},
		{CodecWAV, "wav", "wav", true},
		{CodecMP3, "mp3", "mp3", false},
		{CodecAAC, "aac", "m4a", false},
		{CodecOpus, "opus", "opus", false},
		{CodecVorbis, "vorbis", "ogg", false},
		{CodecAIFF, "aiff", "aiff", true},
		{CodecHEAAC, "he-aac", "m4a", false},
		{CodecWavPack, "wavpack", "wv", true},
		{CodecAPE, "ape", "ape", true},
	}
	for _, tc := range cases {
		if got := tc.c.String(); got != tc.str {
			t.Errorf("%v String() = %q, want %q", tc.c, got, tc.str)
		}
		if got := tc.c.Extension(); got != tc.ext {
			t.Errorf("%v Extension() = %q, want %q", tc.c, got, tc.ext)
		}
		if got := tc.c.IsLossless(); got != tc.lossless {
			t.Errorf("%v IsLossless() = %v, want %v", tc.c, got, tc.lossless)
		}
	}
}

func TestEncodeOptionsBitrateDefaults(t *testing.T) {
	if o := encodeOptions(Spec{Codec: CodecMP3}); o.Format != "mp3" || o.Bitrate != defaultMP3Bitrate || o.VBR {
		t.Errorf("MP3 default = %+v, want CBR %d", o, defaultMP3Bitrate)
	}
	if o := encodeOptions(Spec{Codec: CodecMP3, Bitrate: 128000}); o.Bitrate != 128000 {
		t.Errorf("MP3 override = %d, want 128000", o.Bitrate)
	}
	if o := encodeOptions(Spec{Codec: CodecAAC}); o.Bitrate != defaultAACBitrate {
		t.Errorf("AAC default = %d, want %d", o.Bitrate, defaultAACBitrate)
	}
	if o := encodeOptions(Spec{Codec: CodecOpus}); o.Bitrate != defaultOpusBitrate || o.VBR {
		t.Errorf("Opus default = %+v, want CBR %d", o, defaultOpusBitrate)
	}
	if o := encodeOptions(Spec{Codec: CodecVorbis, Bitrate: 200000}); o.VorbisQuality != defaultVorbisQuality || o.Bitrate != 0 {
		t.Errorf("Vorbis = %+v, want quality %v and no bitrate (bitrate ignored)", o, defaultVorbisQuality)
	}
	if o := encodeOptions(Spec{Codec: CodecFLAC, Channels: 2, GainDB: -3}); o.Channels != 2 || o.GainDB != -3 || o.BitDepth != 0 {
		t.Errorf("FLAC opts = %+v, want channels 2, gain -3, keep depth", o)
	}
	// HE-AAC rides the AAC bitrate anchor with its own low-rate default; WaxTap
	// encodes v1 only, so the v2 selector must stay off.
	if o := encodeOptions(Spec{Codec: CodecHEAAC}); o.Format != "he-aac" || o.Bitrate != defaultHEAACBitrate || o.HEAACv2 {
		t.Errorf("HE-AAC default = %+v, want format he-aac at %d, v1", o, defaultHEAACBitrate)
	}
	if o := encodeOptions(Spec{Codec: CodecHEAAC, Bitrate: 48000}); o.Bitrate != 48000 {
		t.Errorf("HE-AAC override = %d, want 48000", o.Bitrate)
	}
	// The lossless WavPack/APE rows take no bitrate and keep the level defaults.
	if o := encodeOptions(Spec{Codec: CodecWavPack}); o.Format != "wavpack" || o.WavPackLevel != 0 {
		t.Errorf("WavPack = %+v, want format wavpack at the default level", o)
	}
	if o := encodeOptions(Spec{Codec: CodecAPE}); o.Format != "ape" || o.APELevel != 0 {
		t.Errorf("APE = %+v, want format ape at the default level", o)
	}
}

// TakesBitRate is hand-maintained; the engine's knob table is the authority,
// and since it refuses a Bitrate on a row without the knob, drift would fail
// an encode rather than be ignored.
func TestTakesBitRatePinnedToEngineKnobs(t *testing.T) {
	for c := range Codec(math.MaxUint8) {
		format, ok := codecFormat(c)
		if !ok {
			continue
		}
		takes, known := FormatTakesBitRate(format)
		if !known {
			t.Errorf("%v: the engine encodes no %q", c, format)
			continue
		}
		if got := TakesBitRate(c); got != takes {
			t.Errorf("TakesBitRate(%v) = %v, the engine's %q row says %v", c, got, format, takes)
		}
	}
}

// WaxFlow refuses a knob the format does not take (a Bitrate on a lossless
// row, a quality on a bit rate row) before it plans, so every option set
// encodeOptions builds must pass the engine's own Check, a requested rate
// included: the CLI passes --bitrate through whatever the format.
func TestEncodeOptionsPassEngineCheck(t *testing.T) {
	for c := range Codec(math.MaxUint8) {
		if _, ok := codecFormat(c); !ok {
			continue // CodecCopy and unassigned values: no encode
		}
		for _, br := range []int{0, 128000} {
			o := encodeOptions(Spec{Codec: c, Bitrate: br, Channels: 2, GainDB: -3})
			if err := o.Check(); err != nil {
				t.Errorf("%v at %d b/s: Check() = %v", c, br, err)
			}
		}
	}
}

func TestCodecNameBoundary(t *testing.T) {
	// Every codec.ID WaxTap handles must map to a name ContainerAccepts understands.
	cases := map[codec.ID]string{
		codec.Opus: "opus", codec.AACLC: "aac", codec.FLAC: "flac",
		codec.ALAC: "alac", codec.MP3: "mp3", codec.Vorbis: "vorbis", codec.PCM: "pcm",
		codec.HEAAC: "he-aac", codec.WavPack: "wavpack", codec.APE: "ape", codec.WMA: "wma",
		codec.Musepack: "musepack",
	}
	for id, want := range cases {
		if got := codecName(id); got != want {
			t.Errorf("codecName(%v) = %q, want %q", id, got, want)
		}
	}
	// codecToFormat is the write-direction inverse for the remuxable codecs. PCM is
	// excluded because its wire layout belongs to the container, so no packet copy
	// survives (see TestPCMRemuxDeclined).
	for _, id := range []codec.ID{codec.Opus, codec.AACLC, codec.HEAAC, codec.FLAC, codec.ALAC, codec.MP3, codec.Vorbis, codec.WavPack, codec.APE} {
		if _, ok := codecToFormat(id); !ok {
			t.Errorf("codecToFormat(%v) not ok", id)
		}
	}
	if _, ok := codecToFormat(codec.PCM); ok {
		t.Error("codecToFormat(pcm) ok = true; PCM must decline so the caller gets ErrIncompatibleSpec, not an engine error")
	}
	// The decode-only codecs (WMA, Musepack) have no output row, so a remux
	// must decline with WaxTap's own wording rather than reach the engine. This
	// walks the production table, so it cannot name a different set than
	// TestDecoderRegistryParity checks against the engine.
	for _, id := range format.Decoders() {
		if _, decodeOnly := DecodeOnlyCodec(codecName(id)); !decodeOnly {
			continue
		}
		if _, ok := codecToFormat(id); ok {
			t.Errorf("codecToFormat(%s) ok = true; it has no WaxFlow output row and must decline", id)
		}
	}
}

func TestProbeReportsSourceFacts(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	in := wavFixture(t, 2, 2)
	pr, err := r.Probe(context.Background(), in)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	a, ok := pr.AudioStream()
	if !ok {
		t.Fatal("no audio stream")
	}
	if a.CodecName != "pcm" || a.SampleRate != 44100 || a.Channels != 2 {
		t.Errorf("stream = %+v, want pcm/44100/2ch", a)
	}
	if d := pr.Format.Duration; d < 1900*time.Millisecond || d > 2100*time.Millisecond {
		t.Errorf("duration = %v, want ~2s", d)
	}
	if pr.Format.Size <= 0 || pr.Format.Container == "" {
		t.Errorf("format = %+v, want size>0 and a container name", pr.Format)
	}
}

func TestProbeRejectsNonAudio(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	junk := filepath.Join(t.TempDir(), "x.bin")
	os.WriteFile(junk, []byte("not audio at all"), 0o644)
	if _, err := r.Probe(context.Background(), junk); err == nil {
		t.Error("probe of junk should error")
	}
}

func TestTranscodeRoundTripsCodecs(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		c    Codec
		want string
	}{
		{"out.flac", CodecFLAC, "flac"},
		{"out.mp3", CodecMP3, "mp3"},
		{"out.opus", CodecOpus, "opus"},
		{"out.ogg", CodecVorbis, "vorbis"},
		{"out.m4a", CodecAAC, "aac"},
		{"out_he.m4a", CodecHEAAC, "he-aac"},
		{"out.wv", CodecWavPack, "wavpack"},
		{"out.ape", CodecAPE, "ape"},
	} {
		out := encodeFixture(t, r, dir, tc.name, tc.c)
		pr, err := r.Probe(context.Background(), out)
		if err != nil {
			t.Fatalf("probe %s: %v", tc.name, err)
		}
		if a, _ := pr.AudioStream(); a.CodecName != tc.want {
			t.Errorf("%s codec = %q, want %q", tc.name, a.CodecName, tc.want)
		}
	}
}

func TestTranscodeCopyRemuxChangesContainer(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	// Encode a native FLAC, then copy-remux it into Matroska: codec stays flac.
	flac := encodeFixture(t, r, dir, "a.flac", CodecFLAC)
	out := filepath.Join(dir, "a.mka")
	if _, err := r.Transcode(context.Background(), flac, out, Spec{Codec: CodecCopy}); err != nil {
		t.Fatalf("remux: %v", err)
	}
	pr, err := r.Probe(context.Background(), out)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := pr.AudioStream(); a.CodecName != "flac" {
		t.Errorf("remux changed codec to %q, want flac", a.CodecName)
	}
	if pr.Format.Container != "mka" {
		t.Errorf("container = %q, want mka", pr.Format.Container)
	}
}

func TestTranscodeCopyRejectsProcessing(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	in := wavFixture(t, 1, 2)
	out := filepath.Join(t.TempDir(), "o.wav")
	if _, err := r.Transcode(context.Background(), in, out, Spec{Codec: CodecCopy, Channels: 1}); !errors.Is(err, waxerr.ErrIncompatibleSpec) {
		t.Errorf("copy + channel change err = %v, want ErrIncompatibleSpec", err)
	}
	if _, err := r.Transcode(context.Background(), in, out, Spec{Codec: CodecCopy, GainDB: 3}); !errors.Is(err, waxerr.ErrIncompatibleSpec) {
		t.Errorf("copy + gain err = %v, want ErrIncompatibleSpec", err)
	}
}

func TestRenderCutRemuxOpusIsLossless(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "in.opus", CodecOpus) // 3s
	out := filepath.Join(dir, "cut.opus")
	res, err := r.Render(context.Background(), in, out, CutSpec{
		Keeps:   []cutrange.Range{{Start: 0, End: time.Second}},
		Total:   3 * time.Second,
		CopyCut: true,
		Encode:  Spec{Codec: CodecOpus},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if res.Mode != ModeCopy {
		t.Errorf("Opus cut mode = %v, want ModeCopy (cut-remux, no re-encode)", res.Mode)
	}
	if !res.Applied {
		t.Error("cut not applied")
	}
	if res.Levels != (Levels{}) {
		t.Errorf("cut-remux Levels = %+v, want zero (a packet copy re-derives no samples)", res.Levels)
	}
	if res.Declined != NotDeclined {
		t.Errorf("Declined = %v, want NotDeclined: the packets were copied", res.Declined)
	}
}

func TestRenderCutReportsLevels(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	out := filepath.Join(t.TempDir(), "cut.flac")
	// The fixture's overs all land in the first ~13ms, inside the kept span, so
	// the cut re-encode must clamp and report all 26 of them.
	res, err := r.Render(context.Background(), hotFixture(t, 13), out, CutSpec{
		Keeps:  []cutrange.Range{{Start: 0, End: 500 * time.Millisecond}},
		Total:  time.Second,
		Encode: Spec{Codec: CodecFLAC},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Levels.ClippedSamples != 26 {
		t.Errorf("Levels = %+v, want 26 clipped samples", res.Levels)
	}
	if want := "clipping: 26 of "; !strings.Contains(res.Levels.Note(), want) {
		t.Errorf("Note() = %q, want it to carry %q", res.Levels.Note(), want)
	}
}

func TestRenderCutFlacFallsBackToReencode(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "in.flac", CodecFLAC) // 3s
	out := filepath.Join(dir, "cut.flac")
	// FLAC is off the cut-remux allowlist, so a copy cut re-encodes losslessly.
	res, err := r.Render(context.Background(), in, out, CutSpec{
		Keeps:   []cutrange.Range{{Start: 0, End: time.Second}},
		Total:   3 * time.Second,
		CopyCut: true,
		Encode:  Spec{Codec: CodecFLAC},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if res.Mode != ModeAccurate {
		t.Errorf("FLAC cut mode = %v, want ModeAccurate (re-encode)", res.Mode)
	}
	if a, _ := mustProbe(t, r, out).AudioStream(); a.CodecName != "flac" {
		t.Errorf("re-encoded codec = %q, want flac", a.CodecName)
	}
	if res.Declined != DeclinedCodec {
		t.Errorf("Declined = %v, want DeclinedCodec", res.Declined)
	}
}

// A smart cut reports why it decoded: MP3 packets cannot be cut in place,
// an HE-AAC packet cut must keep the stream start, raw ADTS cannot state
// the trims an AAC cut synthesizes. The copy that ran reports nothing.
func TestRenderCutReportsWhyTheCopyDeclined(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(RunnerConfig{})
	keeps := []cutrange.Range{{Start: 0, End: 500 * time.Millisecond}, {Start: 1200 * time.Millisecond, End: 2 * time.Second}}
	render := func(in, out string, enc Codec, keeps []cutrange.Range) CutResult {
		t.Helper()
		res, err := r.Render(context.Background(), in, filepath.Join(dir, out), CutSpec{
			Keeps: keeps, Total: 2 * time.Second, CopyCut: true, Encode: Spec{Codec: enc}})
		if err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		return res
	}
	if res := render(encodedFixture(t, dir, CodecMP3), "mp3.mp3", CodecMP3, keeps); res.Mode != ModeAccurate || res.Declined != DeclinedCodec {
		t.Errorf("mp3: mode %v declined %v, want a decode declined by the codec", res.Mode, res.Declined)
	}
	if res := render(encodedFixture(t, dir, CodecFLAC), "flac.flac", CodecFLAC, keeps); res.Declined != DeclinedCodec {
		t.Errorf("flac: declined %v, want the codec", res.Declined)
	}
	m4a := filepath.Join(dir, "src.m4a") // progressive MP4, whose edit list states the delay a cut carries
	if _, err := r.Transcode(context.Background(), wavFixture(t, 2, 2), m4a, Spec{Codec: CodecAAC}); err != nil {
		t.Fatal(err)
	}
	if res := render(m4a, "adts.aac", CodecAAC, keeps); res.Mode != ModeAccurate || res.Declined != DeclinedContainer {
		t.Errorf("aac into .aac: mode %v declined %v, want a decode the destination declined", res.Mode, res.Declined)
	}
	if res := render(m4a, "kept.m4a", CodecAAC, keeps); res.Mode != ModeCopy || res.Declined != NotDeclined {
		t.Errorf("aac into .m4a: mode %v declined %v, want the copy", res.Mode, res.Declined)
	}
	he := filepath.Join(dir, "he.m4a")
	if _, err := r.Transcode(context.Background(), wavFixture(t, 2, 2), he, Spec{Codec: CodecHEAAC}); err != nil {
		t.Fatal(err)
	}
	mid := []cutrange.Range{{Start: 500 * time.Millisecond, End: 2 * time.Second}}
	if res := render(he, "mid.m4a", CodecHEAAC, mid); res.Mode != ModeAccurate || res.Declined != DeclinedStreamStart {
		t.Errorf("he-aac past the start: mode %v declined %v, want a decode declined by the stream start", res.Mode, res.Declined)
	}
}

func TestRenderRequireCopyRejectsFlac(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "in.flac", CodecFLAC)
	out := filepath.Join(dir, "cut.flac")
	_, err := r.Render(context.Background(), in, out, CutSpec{
		Keeps:             []cutrange.Range{{Start: 0, End: time.Second}},
		Total:             3 * time.Second,
		CopyCut:           true,
		RequireCopyFormat: true, // explicit copy: no re-encode fallback allowed
		Encode:            Spec{Codec: CodecFLAC},
	})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) {
		t.Fatalf("explicit-copy FLAC cut err = %v, want ErrIncompatibleSpec", err)
	}
	if fileExists(out) {
		t.Error("rejected cut wrote output")
	}
}

func TestRenderMultiRangeReencode(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "in.flac", CodecFLAC) // 3s
	out := filepath.Join(dir, "cut.flac")
	// Two kept ranges force a Concat re-encode. Kept 0-1 and 2-3 = ~2s.
	res, err := r.Render(context.Background(), in, out, CutSpec{
		Keeps:  []cutrange.Range{{Start: 0, End: time.Second}, {Start: 2 * time.Second, End: 3 * time.Second}},
		Total:  3 * time.Second,
		Encode: Spec{Codec: CodecFLAC},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !res.Applied {
		t.Error("cut not applied")
	}
	if d := mustProbe(t, r, out).Format.Duration; d < 1700*time.Millisecond || d > 2300*time.Millisecond {
		t.Errorf("multi-range cut duration = %v, want ~2s", d)
	}
}

func TestValidateCrossfade(t *testing.T) {
	keeps := []cutrange.Range{{Start: 0, End: time.Second}, {Start: 2 * time.Second, End: 3 * time.Second}}
	if err := ValidateCrossfade(keeps, 0); err != nil {
		t.Errorf("zero crossfade should pass: %v", err)
	}
	if err := ValidateCrossfade(keeps, 500*time.Millisecond); err != nil {
		t.Errorf("fitting crossfade should pass: %v", err)
	}
	if err := ValidateCrossfade(keeps, 2*time.Second); err == nil {
		t.Error("crossfade longer than a span should be rejected")
	}
}

func TestContainerAcceptsTable(t *testing.T) {
	cases := []struct {
		ext, codec string
		want       bool
	}{
		{"flac", "flac", true}, {"flac", "aac", false},
		{"m4a", "aac", true}, {"m4a", "alac", true}, {"m4a", "opus", false},
		{"ogg", "opus", true}, {"ogg", "vorbis", true}, {"ogg", "aac", false},
		{"wav", "pcm", true}, {"opus", "opus", true},
		{"webm", "opus", true}, {"webm", "aac", false},
		{"mka", "aac", true}, {"aac", "aac", true}, {"aac", "alac", false},
		{"", "aac", true}, // unknown container: permissive
		// PCM's two names must not cross: .aiff cannot hold RIFF and .wav cannot hold
		// AIFF, though both hold a probed "pcm" source.
		{"aiff", "aiff", true}, {"aif", "aiff", true}, {"aiff", "pcm_s16le", true},
		{"aiff", "wav", false}, {"aiff", "flac", false}, {"aiff", "aac", false},
		{"wav", "aiff", false},
		// All four registered spellings answer identically; when .aifc was missing it
		// collected RIFF bytes.
		{"aifc", "aiff", true}, {"afc", "aiff", true},
		{"aifc", "pcm_s16le", true}, {"afc", "pcm_s16le", true},
		{"aifc", "wav", false}, {"afc", "flac", false},
		// Matroska takes PCM through the wav row. The aiff row has no alternate
		// container, so aiff into .mka has to be rejected before the encode.
		{"mka", "aiff", false}, {"mka", "pcm_s16le", true},
		// HE-AAC rides everywhere the AAC family does, and nowhere else.
		{"m4a", "he-aac", true}, {"mp4", "he-aac", true}, {"m4b", "he-aac", true},
		{"aac", "he-aac", true}, {"mka", "he-aac", true},
		{"webm", "he-aac", false}, {"ogg", "he-aac", false},
		// WavPack and APE fit only their own containers; WaxFlow writes neither
		// into Matroska.
		{"wv", "wavpack", true}, {"wv", "flac", false}, {"wv", "ape", false},
		{"ape", "ape", true}, {"ape", "wavpack", false},
		{"mka", "wavpack", false}, {"mka", "ape", false},
		// WaxFlow's wav row registers four spellings and its mp3 row two; a
		// spelling one table missed would collect the wrong bytes under the
		// right name.
		{"wave", "pcm", true}, {"rf64", "pcm", true}, {"bw64", "pcm", true},
		{"wave", "opus", false}, {"rf64", "opus", false}, {"bw64", "opus", false},
		{"wave", "aiff", false},
		{"mpga", "mp3", true}, {"mpga", "opus", false},
	}
	for _, c := range cases {
		if got := ContainerAccepts(c.ext, c.codec); got != c.want {
			t.Errorf("ContainerAccepts(%q,%q) = %v, want %v", c.ext, c.codec, got, c.want)
		}
	}
}

// Every spelling WaxFlow writes is one WaxTap infers, so an output named
// with it is constrained by its name rather than force-muxed under it (a
// FLAC under out.rf64). The container overrides WaxFlow reaches through a
// format row's container func are not in Outputs and are pinned by hand.
func TestInferableContainersCoverWaxFlowsOutputs(t *testing.T) {
	for _, o := range waxflow.Outputs() {
		for _, ext := range o.Exts {
			if !inferableContainers[ext] {
				t.Errorf(".%s (WaxFlow's %s row) is not inferable", ext, o.Name)
			}
			if _, ok := ContainerCodec(ext); !ok {
				t.Errorf(".%s names no usual encoder", ext)
			}
			if c, _ := ContainerCodec(ext); !ContainerAccepts(ext, c.String()) && c != CodecWAV && c != CodecAIFF {
				t.Errorf(".%s does not accept its own usual encoder %v", ext, c)
			}
		}
	}
	for _, ext := range []string{"mka", "mkv", "webm", "mp4"} {
		if !inferableContainers[ext] {
			t.Errorf(".%s is not inferable", ext)
		}
	}
}

// A named codec is kept when the source is already in it: the source's own
// family encoder is the target, or the target is AAC-LC and the source is
// HE-AAC, which WaxFlow copies under its own identity. The reverse is an
// encode, PCM matches whichever of WAV and AIFF the output names, and an
// unknown source matches nothing.
func TestSourceMatchesNamesTheSameFamily(t *testing.T) {
	cases := []struct {
		source string
		target Codec
		ext    string
		want   bool
	}{
		{"opus", CodecOpus, "opus", true},
		{"opus", CodecOpus, "mka", true},
		{"opus", CodecOpus, "", true},
		{"he-aac", CodecAAC, "m4a", true},
		{"aac", CodecHEAAC, "m4a", false},
		{"he-aac", CodecHEAAC, "m4a", true},
		{"mp3", CodecOpus, "opus", false},
		{"pcm_s16le", CodecWAV, "wav", true},
		{"pcm_s16le", CodecAIFF, "aiff", true},
		{"pcm_s16le", CodecWAV, "aiff", false},
		{"flac", CodecFLAC, "flac", true},
		{"wma", CodecMP3, "mp3", false},
		{"", CodecOpus, "opus", false},
		{"opus", CodecCopy, "opus", false},
	}
	for _, tc := range cases {
		if got := SourceMatches(tc.source, tc.target, tc.ext); got != tc.want {
			t.Errorf("SourceMatches(%q, %v, %q) = %v, want %v", tc.source, tc.target, tc.ext, got, tc.want)
		}
	}
}

func TestAnalyzeFileCancellationNotBadInput(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	in := wavFixture(t, 2, 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := r.AnalyzeFile(ctx, in, 0)
	if err == nil {
		// WaxFlow's AnalyzeMedia checks ctx.Err() per chunk, so a context
		// canceled before the call fails on the first chunk. Skipping here
		// would hide the classification this test exists to pin.
		t.Fatal("a canceled analysis returned no error")
	}
	if errors.Is(err, waxerr.ErrUnsupportedInput) {
		t.Errorf("canceled analyze classified as bad input: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled analyze err = %v, want context.Canceled", err)
	}
}

func TestContainerForFormatAware(t *testing.T) {
	cases := []struct {
		format, ext, want string
	}{
		{"aac", "m4a", "progressive"}, // else fragmented CMAF (Apple-hostile)
		{"alac", "m4a", "progressive"},
		// Keyed on the format, not the extension: AAC and ALAC are MP4 either way.
		{"alac", "alac", "progressive"},
		{"aac", "", "progressive"},    // extensionless output
		{"aac", "xyz", "progressive"}, // unrelated extension
		{"flac", "ogg", "ogg"},        // else a bare FLAC stream in a .ogg file
		{"opus", "ogg", ""},           // Opus is Ogg natively
		{"vorbis", "ogg", ""},
		{"opus", "mka", "mka"},
		{"opus", "webm", "webm"},
		{"aac", "aac", "adts"},
		{"flac", "flac", ""},
		{"mp3", "mp3", ""},
		// HE-AAC is MP4 like the rest of its family, and ADTS on a .aac path.
		{"he-aac", "m4a", "progressive"},
		{"he-aac", "", "progressive"},
		{"he-aac", "aac", "adts"},
		{"he-aac", "mka", "mka"},
		// WavPack and APE have no alternate containers; any override would error.
		{"wavpack", "wv", ""},
		{"ape", "ape", ""},
		// The aiff row has no alternate container, so any override would error.
		{"aiff", "aiff", ""},
		{"aiff", "aif", ""},
		{"aiff", "", ""},
	}
	for _, c := range cases {
		if got := containerFor(c.format, c.ext); got != c.want {
			t.Errorf("containerFor(%q,%q) = %q, want %q", c.format, c.ext, got, c.want)
		}
	}
}

func TestContainerTablesRejectUnmuxable(t *testing.T) {
	// The tables must not advertise .mka for mp3/alac, which WaxFlow cannot mux.
	if ContainerAccepts("mka", "mp3") || ContainerAccepts("mka", "alac") {
		t.Error("mka must not accept mp3 or alac")
	}
	if err := CheckOutputContainer(CodecMP3, "out.mka"); err == nil {
		t.Error("mp3 into .mka should be rejected before the engine")
	}
	if err := CheckOutputContainer(CodecALAC, "out.mka"); err == nil {
		t.Error("alac into .mka should be rejected before the engine")
	}
}

func TestRenderCutRemuxAACProgressive(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "in.m4a", CodecAAC) // 3s AAC-LC, progressive
	out := filepath.Join(dir, "cut.m4a")
	res, err := r.Render(context.Background(), in, out, CutSpec{
		Keeps:   []cutrange.Range{{Start: 0, End: time.Second}},
		Total:   3 * time.Second,
		CopyCut: true,
		Encode:  Spec{Codec: CodecAAC},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if res.Mode != ModeCopy {
		t.Errorf("AAC cut mode = %v, want ModeCopy (cut-remux)", res.Mode)
	}
	// The cut output must be a progressive (tag-friendly) MP4, not fragmented CMAF.
	b, rerr := os.ReadFile(out)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if bytes.Contains(b, []byte("moof")) {
		t.Error("AAC cut produced a fragmented MP4 (moof); want progressive")
	}
}

// TestEncodeMP4ProgressiveOffM4APath covers AAC and ALAC written to paths that do
// not name MP4. They are MP4 regardless, so they need the progressive override;
// a fragmented file cannot be tagged and Apple players reject it.
func TestEncodeMP4ProgressiveOffM4APath(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	cases := []struct {
		name string
		c    Codec
	}{
		{"out.alac", CodecALAC}, // codec-named extension
		{"out", CodecALAC},      // extensionless
		{"aac_out", CodecAAC},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := encodeFixture(t, r, t.TempDir(), tc.name, tc.c)
			b, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(b, []byte("moof")) {
				t.Errorf("%s encode to %q produced a fragmented MP4 (moof); want progressive", tc.c, tc.name)
			}
		})
	}
}

// magicOf returns a file's first four bytes, the container's magic.
func magicOf(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 4 {
		t.Fatalf("%s is %d bytes", path, len(b))
	}
	return string(b[:4])
}

// TestAIFFWritesFORMNotRIFF covers the encode side of the PCM split. An .aiff
// output must carry AIFF's FORM magic, not the RIFF that PCM's default wav row
// would write.
func TestAIFFWritesFORMNotRIFF(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()

	enc := encodeFixture(t, r, dir, "encoded.aiff", CodecAIFF)
	if got := magicOf(t, enc); got != "FORM" {
		t.Errorf("AIFF encode magic = %q, want %q", got, "FORM")
	}
	if c := mustProbe(t, r, enc).Format.Container; c != "aiff" {
		t.Errorf("AIFF encode container = %q, want %q", c, "aiff")
	}
	// The mirror, confirming the choice follows the codec and is not blanket.
	if got := magicOf(t, encodeFixture(t, r, dir, "encoded.wav", CodecWAV)); got != "RIFF" {
		t.Errorf("WAV encode magic = %q, want %q", got, "RIFF")
	}
}

// TestPCMRemuxDeclined covers why PCM is missing from codecToFormat and what
// depends on that. PCM packets are raw samples whose layout belongs to the
// container, so WaxFlow declines every PCM remux; declining in WaxTap instead
// gives the caller ErrIncompatibleSpec at exit 2 rather than an engine string at
// exit 1.
//
// A WaxFlow bump that lifts the decline fails the second half. PCM would then
// need a row here plus extension-directed selection between wav and aiff, or a
// copy into .aiff writes RIFF bytes.
func TestPCMRemuxDeclined(t *testing.T) {
	if f, ok := codecToFormat(codec.PCM); ok {
		t.Errorf("codecToFormat(PCM) = %q,true; want a decline (no PCM remux survives)", f)
	}

	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	src := encodeFixture(t, r, dir, "src.aiff", CodecAIFF)

	for _, out := range []string{"copy.aiff", "copy.wav"} {
		dst := filepath.Join(dir, out)
		_, err := r.Transcode(context.Background(), src, dst, Spec{Codec: CodecCopy})
		if !errors.Is(err, waxerr.ErrIncompatibleSpec) {
			t.Errorf("copy PCM -> %s: err = %v, want ErrIncompatibleSpec (exit 2)", out, err)
		}
		if fileExists(dst) {
			t.Errorf("copy PCM -> %s left a partial output behind", out)
		}
	}

	// Confirm through WaxFlow that the engine still declines, so the check above is
	// doing real work rather than duplicating one the engine would make.
	if survives := codecSurvivesPCMProbe(t, r, src); survives {
		t.Error("WaxFlow now remuxes PCM; codecToFormat needs a PCM row with extension-directed wav/aiff selection")
	}
}

// codecSurvivesPCMProbe asks WaxFlow whether a PCM track can be packet-copied,
// bypassing codecToFormat's decline.
func codecSurvivesPCMProbe(t *testing.T, r *Runner, path string) bool {
	t.Helper()
	src, closeSrc, err := openSource(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSrc()
	_, info, err := format.OpenDemuxer(src, hintFor(path), nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.engine.PlanRemux(info.Default(), waxflow.TranscodeOptions{Format: "aiff"})
	return err == nil && plan != nil
}

// TestIsAIFFExt covers the single list behind AIFF's four spellings. Every table
// that chooses between PCM's two containers reads it, so a missing spelling means
// that extension gets RIFF bytes.
func TestIsAIFFExt(t *testing.T) {
	for _, ext := range []string{"aiff", "aif", "aifc", "afc"} {
		if !IsAIFFExt(ext) {
			t.Errorf("IsAIFFExt(%q) = false, want true", ext)
		}
		// Each spelling is container-checked rather than force-muxed, so a mismatched
		// format is rejected before the encode instead of writing the wrong bytes.
		if needsForcedMuxer("out." + ext) {
			t.Errorf("needsForcedMuxer(out.%s) = true; an AIFF spelling must be container-checked", ext)
		}
		if err := CheckOutputContainer(CodecAIFF, "out."+ext); err != nil {
			t.Errorf("CheckOutputContainer(aiff, out.%s) = %v, want nil", ext, err)
		}
		if err := CheckOutputContainer(CodecFLAC, "out."+ext); !errors.Is(err, waxerr.ErrIncompatibleSpec) {
			t.Errorf("CheckOutputContainer(flac, out.%s) = %v, want ErrIncompatibleSpec", ext, err)
		}
		if err := CheckOutputContainer(CodecWAV, "out."+ext); !errors.Is(err, waxerr.ErrIncompatibleSpec) {
			t.Errorf("CheckOutputContainer(wav, out.%s) = %v, want ErrIncompatibleSpec", ext, err)
		}
	}
	for _, ext := range []string{"wav", "flac", "m4a", "aiffx", "af", ""} {
		if IsAIFFExt(ext) {
			t.Errorf("IsAIFFExt(%q) = true, want false", ext)
		}
	}
}

func TestCheckOutputContainerAndInfer(t *testing.T) {
	if err := CheckOutputContainer(CodecFLAC, "out.flac"); err != nil {
		t.Errorf("flac into .flac should pass: %v", err)
	}
	if err := CheckOutputContainer(CodecFLAC, "out.opus"); err == nil {
		t.Error("flac into .opus should be rejected")
	}
	if err := CheckOutputContainer(CodecCopy, "out.flac"); err != nil {
		t.Errorf("copy is never constrained: %v", err)
	}
	if needsForcedMuxer("x.flac") || !needsForcedMuxer("x.alac") || !needsForcedMuxer("x") {
		t.Error("needsForcedMuxer should be false for .flac, true for codec-name/extensionless paths")
	}
	// A force-muxed path takes its container from the format, so its extension does
	// not constrain the codec.
	for _, out := range []string{"x.alac", "x"} {
		if err := CheckOutputContainer(CodecFLAC, out); err != nil {
			t.Errorf("CheckOutputContainer(flac, %q) = %v, want nil", out, err)
		}
	}
}

// formTypeOf returns an IFF file's form type, the 4 bytes after the FORM header
// and length. It is what separates AIFF from AIFF-C; the leading magic is "FORM"
// for both.
func formTypeOf(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 12 {
		t.Fatalf("%s is %d bytes, too short for an IFF header", path, len(b))
	}
	return string(b[8:12])
}

// probeSampleFormat reports the written file's sample type and depth. ProbeStream
// carries neither, so this asks WaxFlow directly, the same way ffprobe's
// sample_fmt/bits_per_raw_sample rows do in the manual sweep.
func probeSampleFormat(t *testing.T, r *Runner, path string) audio.Format {
	t.Helper()
	src, closeSrc, err := openSource(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer closeSrc()
	info, err := r.Engine().Probe(context.Background(), src, hintFor(path), nil)
	if err != nil {
		t.Fatalf("probe %s: %v", path, err)
	}
	return info.Default().Fmt
}

// TestBitDepthForcesIntegerOutput is F8's knob: decoding runs in float, so a
// lossy source writes float WAV and 24-bit FLAC. BitDepth forces integer output
// on the four formats that hold integer PCM, and the lossy rows drop it.
func TestBitDepthForcesIntegerOutput(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	// An Opus round trip puts a genuine float stream in front of the encoders.
	lossy := encodeFixture(t, r, dir, "lossy.opus", CodecOpus)

	encode := func(name string, spec Spec) string {
		t.Helper()
		out := filepath.Join(dir, name)
		if _, err := r.Transcode(context.Background(), lossy, out, spec); err != nil {
			t.Fatalf("encode %s: %v", name, err)
		}
		return out
	}

	// The default: follow the decoded stream, which is float.
	if f := probeSampleFormat(t, r, encode("f32.wav", Spec{Codec: CodecWAV})); f.Type != audio.Float {
		t.Errorf("default WAV from a lossy source = %v/%d-bit, want float", f.Type, f.BitDepth)
	}
	if f := probeSampleFormat(t, r, encode("d24.flac", Spec{Codec: CodecFLAC})); f.Type != audio.Int || f.BitDepth != 24 {
		t.Errorf("default FLAC from a lossy source = %v/%d-bit, want 24-bit int", f.Type, f.BitDepth)
	}

	for _, tc := range []struct {
		name  string
		codec Codec
		depth int
	}{
		{"i16.wav", CodecWAV, 16},
		{"i24.wav", CodecWAV, 24},
		{"i16.flac", CodecFLAC, 16},
		{"i16.aiff", CodecAIFF, 16},
		{"i24.aiff", CodecAIFF, 24},
		{"i16.m4a", CodecALAC, 16},
	} {
		f := probeSampleFormat(t, r, encode(tc.name, Spec{Codec: tc.codec, BitDepth: tc.depth}))
		if f.Type != audio.Int || f.BitDepth != tc.depth {
			t.Errorf("%s = %v/%d-bit, want %d-bit int", tc.name, f.Type, f.BitDepth, tc.depth)
		}
	}

	// A plain AIFF rather than AIFF-C float is what --bit-depth buys on the aiff
	// row. The magic cannot show it: both variants open "FORM". The form type at
	// offset 8 is the discriminator, AIFC for the float variant.
	if got := formTypeOf(t, encode("f32b.aiff", Spec{Codec: CodecAIFF})); got != "AIFC" {
		t.Errorf("default AIFF from a float source = %q, want AIFC (the float variant)", got)
	}
	if got := formTypeOf(t, encode("i16b.aiff", Spec{Codec: CodecAIFF, BitDepth: 16})); got != "AIFF" {
		t.Errorf("16-bit AIFF form type = %q, want plain AIFF", got)
	}

	// The lossy rows zero the depth in their adjust hooks, so the request reaches
	// the encoder and is dropped rather than failing.
	for _, c := range []Codec{CodecMP3, CodecAAC, CodecOpus, CodecVorbis} {
		if o := encodeOptions(Spec{Codec: c, BitDepth: 16}); o.BitDepth != 16 {
			t.Errorf("%v encodeOptions dropped BitDepth before WaxFlow saw it: %+v", c, o)
		}
	}
}

// TestBitDepthMatchingSourceIsBitExact: asking for the depth a 16-bit source
// already has must be a clean no-op. Neither the dither nor the widen branch
// fires, so a WAV round trip has to return the same samples.
func TestBitDepthMatchingSourceIsBitExact(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := wavFixture(t, 2, 2)

	mid := filepath.Join(dir, "mid.flac")
	if _, err := r.Transcode(context.Background(), in, mid, Spec{Codec: CodecFLAC, BitDepth: 16}); err != nil {
		t.Fatalf("encode flac: %v", err)
	}
	out := filepath.Join(dir, "out.wav")
	if _, err := r.Transcode(context.Background(), mid, out, Spec{Codec: CodecWAV, BitDepth: 16}); err != nil {
		t.Fatalf("encode wav: %v", err)
	}

	src, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	// Compare samples, not headers: WaxFlow's RIFF chunk layout need not match the
	// fixture generator's canonical 44-byte one.
	samples := src[44:]
	if len(dst) < len(samples) || !bytes.Equal(samples, dst[len(dst)-len(samples):]) {
		t.Error("--bit-depth 16 on an already-16-bit source was not bit-exact")
	}
}

func mustProbe(t *testing.T, r *Runner, path string) ProbeResult {
	t.Helper()
	pr, err := r.Probe(context.Background(), path)
	if err != nil {
		t.Fatalf("probe %s: %v", path, err)
	}
	return pr
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// wvTagFixture encodes a stereo sine to WavPack and tags it through WaxLabel
// (an APEv2 block, the file's only tag form), including an own-audio value.
func wvTagFixture(t *testing.T, r *Runner, dir string) string {
	t.Helper()
	out := encodeFixture(t, r, dir, "tagged.wv", CodecWavPack)
	if err := mediatest.TagFile(context.Background(), out,
		"TITLE", "Tagged Sine",
		"ARTIST", "WaxTap Test",
		"REPLAYGAIN_TRACK_GAIN", "-3.00 dB"); err != nil {
		t.Fatalf("tag fixture: %v", err)
	}
	return out
}

func tagValue(pr ProbeResult, key string) string {
	if vs := pr.Tags[key]; len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// WaxLabel writes the APEv2 block on a finished .wv and the probe's demuxer
// reads it back, the read parity the client's post-pass tagging rests on. A
// whole-file remux does not carry it: WaxFlow rewrites carry no tags, which is
// what lets the client's carry pass own every output without a double write.
func TestWavPackWaxLabelTagsProbeReadAndRemuxStrips(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := wvTagFixture(t, r, dir)

	pr := mustProbe(t, r, in)
	if got := tagValue(pr, "TITLE"); got != "Tagged Sine" {
		t.Fatalf("encoded TITLE = %q, want %q (tags = %v)", got, "Tagged Sine", pr.Tags)
	}

	out := filepath.Join(dir, "copy.wv")
	if _, err := r.Transcode(context.Background(), in, out, Spec{Codec: CodecCopy}); err != nil {
		t.Fatalf("remux: %v", err)
	}
	pr = mustProbe(t, r, out)
	if a, _ := pr.AudioStream(); a.CodecName != "wavpack" {
		t.Errorf("remux codec = %q, want wavpack", a.CodecName)
	}
	if got := tagValue(pr, "TITLE"); got != "" {
		t.Errorf("remuxed TITLE = %q, want stripped (the client's carry pass restores metadata)", got)
	}
}

// A copy cut of a WavPack source falls back to a re-encode: WavPack is not on
// WaxFlow's cut allowlist (lossless, so the re-encode costs CPU and zero
// generation loss, the ALAC rule).
func TestCutWavPackFallsBackToReencode(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := wvTagFixture(t, r, dir)
	out := filepath.Join(dir, "cut.wv")
	res, err := r.Render(context.Background(), in, out, CutSpec{
		Keeps:   []cutrange.Range{{Start: 0, End: time.Second}},
		Total:   3 * time.Second,
		CopyCut: true,
		Encode:  Spec{Codec: CodecWavPack},
	})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if res.Mode != ModeAccurate {
		t.Errorf("wavpack cut mode = %v, want ModeAccurate (not on the cut allowlist)", res.Mode)
	}
	pr := mustProbe(t, r, out)
	if a, _ := pr.AudioStream(); a.CodecName != "wavpack" {
		t.Errorf("cut codec = %q, want wavpack (fallback keeps the family)", a.CodecName)
	}
}

// The facade's tag carry parses sources with WaxLabel alone (no probe
// fallback), resting on the cross-library invariant that WaxLabel identifies
// every format the engine handles. This pins it for every format the engine
// can write; the decode-only inputs are TestWaxLabelReadsDecodeOnlyInputs's
// business, on the fixtures the engine decodes.
func TestWaxLabelReadsEveryEngineOutput(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	for _, c := range []Codec{
		CodecFLAC, CodecALAC, CodecWAV, CodecMP3, CodecAAC, CodecOpus,
		CodecVorbis, CodecAIFF, CodecHEAAC, CodecWavPack, CodecAPE,
	} {
		out := encodeFixture(t, r, dir, "out_"+c.String()+"."+c.Extension(), c)
		if _, err := waxlabel.ParseFile(context.Background(), out); err != nil {
			t.Errorf("%s: WaxLabel cannot parse the engine's own output: %v", c, err)
		}
	}
}

// The APE container takes the same WaxLabel-written APEv2 block, and the
// probe's demuxer reads it back.
func TestAPEWaxLabelTagsProbeRead(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	out := encodeFixture(t, r, dir, "tagged.ape", CodecAPE)
	if err := mediatest.TagFile(context.Background(), out, "ALBUM", "Test Album"); err != nil {
		t.Fatalf("tag fixture: %v", err)
	}
	pr := mustProbe(t, r, out)
	if a, _ := pr.AudioStream(); a.CodecName != "ape" {
		t.Errorf("codec = %q, want ape", a.CodecName)
	}
	if got := tagValue(pr, "ALBUM"); got != "Test Album" {
		t.Errorf("ALBUM = %q, want %q (tags = %v)", got, "Test Album", pr.Tags)
	}
}

// A copy of an HE-AAC source keeps its identity: the probe reports he-aac and
// the remux carries the packets rather than declining (pre-bump the codec ID
// did not exist; a decline here would break --format copy on such files).
func TestHEAACRemuxKeepsIdentity(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "he.m4a", CodecHEAAC)
	pr := mustProbe(t, r, in)
	if a, _ := pr.AudioStream(); a.CodecName != "he-aac" {
		t.Fatalf("encoded codec = %q, want he-aac", a.CodecName)
	}
	out := filepath.Join(dir, "copy.m4a")
	if _, err := r.Transcode(context.Background(), in, out, Spec{Codec: CodecCopy}); err != nil {
		t.Fatalf("remux: %v", err)
	}
	pr = mustProbe(t, r, out)
	if a, _ := pr.AudioStream(); a.CodecName != "he-aac" {
		t.Errorf("remuxed codec = %q, want he-aac (identity preserved)", a.CodecName)
	}
}

// HE-AAC's cut-remux is positional in WaxFlow's allowlist: a cut keeping the
// stream head packet-copies, one starting later declines and re-encodes. Both
// halves are pinned so an upstream allowlist change surfaces here instead of
// silently changing what a cut costs.
func TestRenderCutHEAACHeadOnly(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "he.m4a", CodecHEAAC)

	head := filepath.Join(dir, "head.m4a")
	res, err := r.Render(context.Background(), in, head, CutSpec{
		Keeps:   []cutrange.Range{{Start: 0, End: time.Second}},
		Total:   3 * time.Second,
		CopyCut: true,
		Encode:  Spec{Codec: CodecHEAAC},
	})
	if err != nil {
		t.Fatalf("head cut: %v", err)
	}
	if res.Mode != ModeCopy {
		t.Errorf("head-keeping HE-AAC cut mode = %v, want ModeCopy", res.Mode)
	}

	mid := filepath.Join(dir, "mid.m4a")
	res, err = r.Render(context.Background(), in, mid, CutSpec{
		Keeps:   []cutrange.Range{{Start: time.Second, End: 2 * time.Second}},
		Total:   3 * time.Second,
		CopyCut: true,
		Encode:  Spec{Codec: CodecHEAAC},
	})
	if err != nil {
		t.Fatalf("mid cut: %v", err)
	}
	if res.Mode != ModeAccurate {
		t.Errorf("mid-stream HE-AAC cut mode = %v, want ModeAccurate (WaxFlow cuts HE-AAC only from the stream head)", res.Mode)
	}
}

// The explicit-copy refusal for a positionally-declined HE-AAC cut names the
// constraint rather than implying the file is not AAC.
func TestRenderRequireCopyHEAACMidStream(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "he.m4a", CodecHEAAC)
	_, err := r.Render(context.Background(), in, filepath.Join(dir, "cut.m4a"), CutSpec{
		Keeps:              []cutrange.Range{{Start: time.Second, End: 2 * time.Second}},
		Total:              3 * time.Second,
		CopyCut:            true,
		RequireCopyCutMode: true,
		Encode:             Spec{Codec: CodecHEAAC},
	})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) {
		t.Fatalf("err = %v, want ErrIncompatibleSpec", err)
	}
	if !strings.Contains(err.Error(), "stream start") {
		t.Errorf("err = %v, want it to name HE-AAC's head-only constraint", err)
	}
	// The one reason that applied, not a catalogue of every reason a copy
	// cut can decline: the destination was never in question here.
	if strings.Contains(err.Error(), "ADTS") {
		t.Errorf("err = %v, want it to name only the reason that applied", err)
	}
}

// Each explicit copy request is refused in the terms of the reason that
// actually applied: the codec for an MP3, the cut's shape for a span holding
// no whole packet, and copy-exact says the same in its own words.
func TestRenderRequireCopyNamesTheReason(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	keeps := []cutrange.Range{{Start: 0, End: 500 * time.Millisecond}, {Start: 1200 * time.Millisecond, End: 2 * time.Second}}
	_, err := r.Render(context.Background(), encodedFixture(t, dir, CodecMP3), filepath.Join(dir, "a.mp3"), CutSpec{
		Keeps: keeps, Total: 2 * time.Second, CopyCut: true, RequireCopyCutMode: true, Encode: Spec{Codec: CodecMP3}})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) {
		t.Fatalf("err = %v, want ErrIncompatibleSpec", err)
	}
	if !strings.Contains(err.Error(), "cannot be cut in place") || strings.Contains(err.Error(), "stream start") {
		t.Errorf("err = %v, want the codec reason alone", err)
	}
	_, err = r.Render(context.Background(), encodedFixture(t, dir, CodecMP3), filepath.Join(dir, "b.mka"), CutSpec{
		Keeps: keeps, Total: 2 * time.Second, CopyCut: true, SpliceTrims: true, Encode: Spec{Codec: CodecMP3}})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) {
		t.Fatalf("copy-exact err = %v, want ErrIncompatibleSpec", err)
	}
	if !strings.Contains(err.Error(), "cannot be cut in place") {
		t.Errorf("copy-exact err = %v, want the codec reason named", err)
	}
}

// A copy-cut source with no same-family encoder (WMA) fails with WaxTap's own
// wording instead of reaching the engine with an empty format.
func TestRenderCutCopyFallbackNeedsEncoder(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	in := filepath.Join(t.TempDir(), "in.wav")
	if err := os.WriteFile(in, mediatest.SineWAV(3, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	// PCM declines the cut-remux like WMA does, and a CodecCopy fallback is the
	// same impossible spec either way.
	_, err := r.Render(context.Background(), in, filepath.Join(t.TempDir(), "out.wav"), CutSpec{
		Keeps:   []cutrange.Range{{Start: 0, End: time.Second}},
		Total:   3 * time.Second,
		CopyCut: true,
		Encode:  Spec{Codec: CodecCopy},
	})
	if !errors.Is(err, waxerr.ErrIncompatibleSpec) {
		t.Fatalf("err = %v, want ErrIncompatibleSpec", err)
	}
	if !strings.Contains(err.Error(), "pass an explicit format") {
		t.Errorf("err = %v, want the --format escape named", err)
	}
}

// A tolerant parser that works around damage must say so: the probe carries
// WaxFlow's warnings through, so a caller can tell a short file from a short
// recording. The clamped duration is the other half: the damaged file must not
// keep claiming the length its header declares.
func TestProbeSurfacesDamageWarnings(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	ctx := context.Background()

	intact := wavFixture(t, 2, 2)
	full, err := r.Probe(ctx, intact)
	if err != nil {
		t.Fatalf("probe intact: %v", err)
	}
	if len(full.Warnings) != 0 {
		t.Errorf("Warnings = %v on an undamaged file, want none", full.Warnings)
	}

	truncated := filepath.Join(t.TempDir(), "short.wav")
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(truncated, whole[:len(whole)/2], 0o644); err != nil {
		t.Fatal(err)
	}

	short, err := r.Probe(ctx, truncated)
	if err != nil {
		t.Fatalf("probe truncated: %v", err)
	}
	if len(short.Warnings) == 0 {
		t.Fatal("Warnings is empty on a truncated file, want the tolerated damage reported")
	}
	if short.Format.Duration >= full.Format.Duration {
		t.Errorf("duration = %v on half a file, want less than the intact %v", short.Format.Duration, full.Format.Duration)
	}
}

// encodedFixture encodes a 2 s stereo sine to codec and returns its path,
// named by the codec's own extension (aac lands as ADTS).
// webmFixture writes an Opus track in a Matroska, whose open reads to the first
// cluster and states only the Info Duration; encodedFixture's Opus row is Ogg,
// which settles its length at open from the granule position.
func webmFixture(t *testing.T, dir string) string {
	t.Helper()
	out := filepath.Join(dir, "fixture.webm")
	if _, err := NewRunner(RunnerConfig{}).Transcode(context.Background(), wavFixture(t, 2, 2), out, Spec{Codec: CodecOpus}); err != nil {
		t.Fatalf("fixture webm: %v", err)
	}
	return out
}

func encodedFixture(t *testing.T, dir string, codec Codec) string {
	t.Helper()
	ext := map[Codec]string{CodecMP3: "mp3", CodecAAC: "aac", CodecFLAC: "flac", CodecWAV: "wav", CodecOpus: "opus"}[codec]
	out := filepath.Join(dir, "fixture."+ext)
	if _, err := NewRunner(RunnerConfig{}).Transcode(context.Background(), wavFixture(t, 2, 2), out, Spec{Codec: codec}); err != nil {
		t.Fatalf("fixture %s: %v", ext, err)
	}
	return out
}

func TestProbeReportsClaimedLength(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	wma := filepath.Join(dir, "lossless.wma")
	// an advisory total, and a codec with no frame counts to walk
	if err := os.WriteFile(wma, mediatest.LosslessWMA(), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		path    string
		claimed bool
	}{
		{"mp3", encodedFixture(t, dir, CodecMP3), true},
		{"adts", encodedFixture(t, dir, CodecAAC), true},
		{"wma", wma, true},
		// An Opus row is Ogg, settled at open by its granule position; the same
		// codec in a Matroska is not, since an open reads to the first cluster
		// and reports the Info Duration.
		{"webm", webmFixture(t, dir), true},
		{"flac", encodedFixture(t, dir, CodecFLAC), false},
		{"wav", encodedFixture(t, dir, CodecWAV), false},
		{"opus", encodedFixture(t, dir, CodecOpus), false},
	} {
		pr, err := r.Probe(context.Background(), tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if pr.LengthClaimed != tc.claimed {
			t.Errorf("%s: LengthClaimed = %v, want %v", tc.name, pr.LengthClaimed, tc.claimed)
		}
	}
}

// TestShortDecodeNotes pins the thresholds: a real mid-file failure trips, the
// frame-level drift ordinary encoders produce does not, and neither does a
// proportionally tiny shortfall on very long audio. A shortfall the engine
// counted as truncation is not a decode that ended early, and only what the
// count leaves unexplained is held to the threshold.
func TestShortDecodeNotes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		got       time.Duration
		declared  time.Duration
		truncated time.Duration
		want      bool
	}{
		{"corrupt frame stops the decode", 1800 * time.Millisecond, 3 * time.Second, 0, true},
		{"encoder padding drift", 2950 * time.Millisecond, 3 * time.Second, 0, false},
		{"seconds lost on long audio", 10*time.Minute - 5*time.Second, 10 * time.Minute, 0, true},
		{"framing drift on long audio", 10*time.Hour - 200*time.Millisecond, 10 * time.Hour, 0, false},
		{"most of a short file gone", 400 * time.Millisecond, time.Second, 0, true},
		{"unknown declared", time.Second, 0, 0, false},
		{"unknown got", 0, time.Second, 0, false},
		{"delivered long", 3 * time.Second, 2 * time.Second, 0, false},
		{"the engine counted the whole shortfall", 1800 * time.Millisecond, 3 * time.Second, 1200 * time.Millisecond, false},
		{"the count leaves a second unexplained", 800 * time.Millisecond, 3 * time.Second, 1200 * time.Millisecond, true},
		{"a negative count explains nothing", 1800 * time.Millisecond, 3 * time.Second, -time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note := ShortDecodeNote(tc.got, tc.declared, tc.truncated)
			if got := note != ""; got != tc.want {
				t.Fatalf("ShortDecodeNote(%v, %v, %v) = %q, want note=%v", tc.got, tc.declared, tc.truncated, note, tc.want)
			}
			if tc.want && !strings.Contains(note, "did not read") {
				t.Errorf("note = %q, want it to say the remainder did not read", note)
			}
			if m := ShortMeasureNote(tc.got, tc.declared, tc.truncated); (m != "") != tc.want {
				t.Errorf("ShortMeasureNote(%v, %v, %v) = %q, want note=%v", tc.got, tc.declared, tc.truncated, m, tc.want)
			}
		})
	}
}

// A hole keeps a FLAC's length, so the length cannot say how much of a read
// is the file's own; the engine's count does. This holds that count to a real
// hole: a FLAC with a stretch overwritten mid-file reads to its declared
// length, the measurement's LostSamples is exactly the silence standing in the
// decode for the frames that went, and a write of the same file counts the
// same.
func TestLossCountsAHole(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	ctx := context.Background()
	dir := t.TempDir()
	intact := encodedFixture(t, dir, CodecFLAC)
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	off := len(whole) * 6 / 10
	for i := range 512 {
		whole[off+i] = 0xA5
	}
	holed := writeFixture(t, dir, "holed.flac", whole)

	res, err := r.AnalyzeFile(ctx, holed, 0)
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	loss := AnalysisLoss(res)
	if loss.LostSamples <= 0 || loss.TruncatedSamples != 0 {
		t.Fatalf("loss = %+v over %q, want a count of the hole and no truncation", loss, res.InputWarnings)
	}
	declared, _ := mustProbe(t, r, intact).AudioStream()
	if res.Samples != declared.Samples {
		t.Fatalf("the holed read delivered %d samples, want the declared %d with silence in the hole", res.Samples, declared.Samples)
	}
	// The hole is whole frames of digital silence: count the silent samples
	// of the decode and they cover what the read says it lost.
	if silent := silentFrames(t, holed); silent < loss.LostSamples {
		t.Errorf("the decode holds %d silent samples, fewer than the %d the read says it lost", silent, loss.LostSamples)
	}
	if loss.Lost() != SampleTime(loss.LostSamples, declared.SampleRate) {
		t.Errorf("Lost = %v, want the count timed at the source's %d Hz", loss.Lost(), declared.SampleRate)
	}
	if loss.Material() {
		t.Errorf("a frame-sized hole (%v) is material; it is under the threshold a short decode is held to", loss.Lost())
	}
	if note := loss.Note(); !strings.Contains(note, "silence where damage took the audio") {
		t.Errorf("Note = %q, want the engine's line on the silence", note)
	}

	// An encode and a packet copy count the hole they wrote silence for.
	for _, tc := range []struct {
		name string
		spec Spec
	}{{"out.wav", Spec{Codec: CodecWAV}}, {"copy.flac", Spec{Codec: CodecCopy}}} {
		wres, err := r.Transcode(ctx, holed, filepath.Join(dir, tc.name), tc.spec)
		if err != nil {
			t.Fatalf("Transcode to %s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(wres.Loss, loss) {
			t.Errorf("%s: Loss = %+v, want the measurement's %+v", tc.name, wres.Loss, loss)
		}
	}

	clean, err := r.AnalyzeFile(ctx, intact, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := AnalysisLoss(clean); got.LostSamples != 0 || got.TruncatedSamples != 0 || got.Note() != "" {
		t.Errorf("a clean read lost %+v (%q)", got, got.Note())
	}
}

// A file cut short has its length restated to what it holds, so a probe and a
// read agree and neither says the track is partial. The engine's count is the
// difference: what the header declares past the end, the same from a
// measurement, an encode and a packet copy.
func TestLossCountsATruncation(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	ctx := context.Background()
	dir := t.TempDir()
	intact := encodedFixture(t, dir, CodecFLAC) // 2 s
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	cut := writeFixture(t, dir, "cut.flac", whole[:len(whole)*6/10])

	declared, _ := mustProbe(t, r, intact).AudioStream()
	held, _ := mustProbe(t, r, cut).AudioStream()
	if held.Samples <= 0 || held.Samples >= declared.Samples {
		t.Fatalf("the cut file probes at %d samples, want fewer than the whole file's %d", held.Samples, declared.Samples)
	}
	res, err := r.AnalyzeFile(ctx, cut, 0)
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	loss := AnalysisLoss(res)
	if want := declared.Samples - held.Samples; loss.TruncatedSamples != want || loss.LostSamples != 0 {
		t.Fatalf("loss = %+v, want %d truncated (the declared %d less the %d held) and none lost", loss, want, declared.Samples, held.Samples)
	}
	// A FLAC's open settles the length, so the probe counts it without a read.
	if got := mustProbe(t, r, cut).Loss; !reflect.DeepEqual(got, loss) {
		t.Errorf("the probe's Loss = %+v, want the read's %+v", got, loss)
	}
	if got := mustProbe(t, r, intact).Loss; got.Note() != "" {
		t.Errorf("a whole file's probe counts %+v", got)
	}
	if res.Samples != held.Samples {
		t.Errorf("the read delivered %d samples, want the %d the file holds", res.Samples, held.Samples)
	}
	if !loss.Material() {
		t.Errorf("a file missing %v of its audio is not material", loss.Truncated())
	}
	if note := loss.Note(); !strings.Contains(note, "short of the length its source declares") {
		t.Errorf("Note = %q, want the engine's line on the truncation", note)
	}
	for _, tc := range []struct {
		name string
		spec Spec
	}{{"out.wav", Spec{Codec: CodecWAV}}, {"copy.flac", Spec{Codec: CodecCopy}}} {
		wres, err := r.Transcode(ctx, cut, filepath.Join(dir, tc.name), tc.spec)
		if err != nil {
			t.Fatalf("Transcode to %s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(wres.Loss, loss) {
			t.Errorf("%s: Loss = %+v, want the measurement's %+v", tc.name, wres.Loss, loss)
		}
	}
}

// An MP3's frames are walked lazily, so a probe of one cut short still reads
// the Xing count and has nothing to compare it with. The measurement walks
// the frames and comes back with the count, the same one a read reports.
func TestLossOfALazyPayloadComesFromTheMeasurement(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	ctx := context.Background()
	dir := t.TempDir()
	intact := encodedFixture(t, dir, CodecMP3) // 2 s, with a Xing frame
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	cut := writeFixture(t, dir, "cut.mp3", whole[:len(whole)*6/10])

	pr := mustProbe(t, r, cut)
	if !pr.LengthClaimed || pr.Loss.TruncatedSamples != 0 {
		t.Fatalf("probe: LengthClaimed = %v, Loss = %+v, want a claimed length and nothing counted yet", pr.LengthClaimed, pr.Loss)
	}
	length, err := r.MeasureLength(ctx, cut)
	if err != nil {
		t.Fatalf("MeasureLength: %v", err)
	}
	if length.Loss.TruncatedSamples <= 0 || length.Loss.LostSamples != 0 {
		t.Fatalf("the measurement's Loss = %+v, want the frames the Xing count runs past the file", length.Loss)
	}
	res, err := r.AnalyzeFile(ctx, cut, 0)
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	if got := AnalysisLoss(res); !reflect.DeepEqual(got, length.Loss) {
		t.Errorf("a read counts %+v, the measurement %+v; want one number", got, length.Loss)
	}
	if clean, err := r.MeasureLength(ctx, intact); err != nil || clean.Loss.Note() != "" {
		t.Errorf("a whole file's measurement counts %+v (err %v)", clean.Loss, err)
	}
}

// A stream that does not play is no damage: it leads the engine's remarks on a
// whole file, in WaxFlow's wording, and stays out of the damage line and its
// count.
func TestUnplayedLeadsTheNotesAndIsNoDamage(t *testing.T) {
	l := Loss{UnplayedBytes: 4096, Joined: []JoinedStream{{End: 2048}, {Offset: 2048, End: 4096, Unread: true}}, Rate: 44100}
	if l.Counted() || l.Material() || l.Note() != "" {
		t.Errorf("an unplayed stream read as damage: counted %v, material %v, note %q", l.Counted(), l.Material(), l.Note())
	}
	note := l.UnplayedNote()
	if !strings.Contains(note, "4096 bytes") {
		t.Fatalf("UnplayedNote = %q, want the byte count", note)
	}
	remarks := []string{"an extra stream was ignored"}
	led := l.LeadNotes(remarks)
	if len(led) != 2 || led[0] != note || led[1] != remarks[0] {
		t.Errorf("LeadNotes = %q, want the unplayed line then the remark", led)
	}
	if again := l.LeadNotes(led); len(again) != 2 {
		t.Errorf("LeadNotes led twice: %q", again)
	}
	if got := (Loss{Rate: 44100}).LeadNotes(remarks); len(got) != 1 || (Loss{}).UnplayedNote() != "" {
		t.Errorf("a source that plays to its end got a line: %q", got)
	}
	if got := l.Lead(remarks); len(got) != 1 {
		t.Errorf("Lead = %q, want the damage notes untouched", got)
	}
}

// A short-decode check holds a read to a declared length and credits the
// truncation the engine counted, but only the part that length still
// includes. Crediting the read's whole count against a length that already
// has it out subtracts it twice, and hides a decode that ended early behind a
// file that was also cut short.
func TestTruncatedPastCreditsOnlyWhatTheLengthStillIncludes(t *testing.T) {
	at := func(d time.Duration) Loss {
		return Loss{TruncatedSamples: int64(d.Seconds() * 44100), Rate: 44100}
	}
	const cut = 450 * time.Millisecond
	read := at(cut)

	// A length the headers only claimed: the probe counted nothing, the claim
	// still includes the missing tail, and all of it is credited.
	if got := read.TruncatedPast(Loss{}); got != read.Truncated() {
		t.Errorf("against a claimed length: credit %v, want the read's whole %v", got, read.Truncated())
	}
	// A length opening the file restated: the probe counted it all and the
	// length has it out, so nothing is credited.
	if got := read.TruncatedPast(at(cut)); got != 0 {
		t.Errorf("against a restated length: credit %v, want 0", got)
	}
	// A cut that stops short of the end counts none of a truncation the probe
	// did; that is no negative credit.
	if got := (Loss{Rate: 44100}).TruncatedPast(at(cut)); got != 0 {
		t.Errorf("a read that counted less than the probe: credit %v, want 0", got)
	}
	// The same audio counted at two rates is still the same audio.
	resampled := Loss{TruncatedSamples: int64(cut.Seconds() * 48000), Rate: 48000}
	if got := resampled.TruncatedPast(at(cut)); got > time.Millisecond {
		t.Errorf("one truncation counted at 48 kHz and at 44.1 kHz: credit %v, want none", got)
	}

	// The case the double subtraction hid: a file restated to 9.55 s (0.45 s
	// cut short) whose read then ends at 8.65 s. 0.9 s of what the file holds
	// did not read, whatever the truncation.
	restated, got := 9550*time.Millisecond, 8650*time.Millisecond
	if note := ShortMeasureNote(got, restated, read.TruncatedPast(at(cut))); note == "" {
		t.Error("a read 0.9 s short of a restated length drew no note")
	}
	if note := ShortMeasureNote(got, restated, read.Truncated()); note != "" {
		t.Error("the fixture no longer shows the bug: the whole count credited still draws a note")
	}
	// The same read against the 10 s the headers claimed is short by 1.35 s,
	// of which the engine counted 0.45: 0.9 s is still unexplained.
	if note := ShortMeasureNote(got, 10*time.Second, read.TruncatedPast(Loss{})); note == "" {
		t.Error("a read 0.9 s short past its counted truncation drew no note")
	}
	// And a claimed length the count explains in full draws none.
	if note := ShortMeasureNote(restated, 10*time.Second, read.TruncatedPast(Loss{})); note != "" {
		t.Errorf("a shortfall the engine counted in full drew %q", note)
	}
	if !read.Counted() || (Loss{Rate: 44100}).Counted() {
		t.Error("Counted disagrees with the counts")
	}
}

// The two counts are judged together and timed only at a known rate, and the
// line that states them leads a read's findings without touching the list it
// was given.
func TestLossArithmetic(t *testing.T) {
	half := Loss{LostSamples: 13230, TruncatedSamples: 13230, Rate: 44100} // 0.3 s of each
	if half.Lost() != 300*time.Millisecond || half.Truncated() != 300*time.Millisecond {
		t.Errorf("Lost, Truncated = %v, %v, want 300ms each", half.Lost(), half.Truncated())
	}
	if !half.Material() {
		t.Error("0.3 s of silence and 0.3 s cut short are 0.6 s missing; want that material")
	}
	if (Loss{LostSamples: 13230, Rate: 44100}).Material() {
		t.Error("0.3 s alone is material; it is under the threshold")
	}
	bare := Loss{LostSamples: 1 << 40, TruncatedSamples: 1 << 40}
	if bare.Lost() != 0 || bare.Truncated() != 0 || bare.Material() {
		t.Errorf("counts with no rate timed at %v and %v; nothing says how long they are", bare.Lost(), bare.Truncated())
	}
	if (Loss{}).Note() != "" {
		t.Errorf("a source that lost nothing drew %q", (Loss{}).Note())
	}

	findings := []string{"a finding", "another"}
	led := half.Lead(findings)
	if len(led) != 3 || led[0] != half.Note() || led[1] != "a finding" {
		t.Errorf("Lead = %q, want the loss line ahead of the findings", led)
	}
	if len(findings) != 2 || findings[0] != "a finding" {
		t.Errorf("Lead rewrote its argument: %q", findings)
	}
	if again := half.Lead(led); len(again) != 3 {
		t.Errorf("Lead added the line twice: %q", again)
	}
	if got := (Loss{}).Lead(findings); len(got) != 2 {
		t.Errorf("a source that lost nothing changed the notes: %q", got)
	}
}

// silentFrames decodes path and counts the frames in which every channel is
// digital silence.
func silentFrames(t *testing.T, path string) int64 {
	t.Helper()
	m, err := openFileMedia(path, hintFor(path))
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer m.Close()
	buf := audio.Get(m.Info().Default().Fmt, 4096)
	defer audio.Put(buf)
	var n int64
	for {
		err := m.ReadChunk(buf)
		if err == io.EOF {
			return n
		}
		if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		for i := range buf.N {
			silent := true
			for ch := range buf.Fmt.Channels {
				if buf.I[ch*buf.Stride+i] != 0 {
					silent = false
				}
			}
			if silent {
				n++
			}
		}
	}
}

// decodedFrames reads path to its end and counts the frames the decode
// delivers: the independent count a measurement is checked against.
func decodedFrames(t *testing.T, path string) int64 {
	t.Helper()
	m, err := openFileMedia(path, hintFor(path))
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer m.Close()
	buf := audio.Get(m.Info().Default().Fmt, 4096)
	defer audio.Put(buf)
	var n int64
	for {
		err := m.ReadChunk(buf)
		if err == io.EOF {
			return n
		}
		if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		n += int64(buf.N)
	}
}

// The measured length is what a lazily walked payload really has. The walk
// settles it for both codecs: it replaces a Xing count it came up short of
// and drops a final frame whose declared span runs past the data end, so the
// walked count and an independent decode agree to the sample.
//
// The split is 61%, not the rounder 60%: this fixture is ~1044.875-byte CBR
// MP3 frames in an 83590-byte file, so 5% of it is almost exactly 4 frames,
// and every multiple of 5% lands close enough to a frame boundary that the
// truncated byte range ends up holding only whole frames - a clean,
// undamaged, shorter MP3 whose stale Xing count the walk still corrects, but
// with nothing to warn about. 61% does not land on a boundary and is confirmed
// against this fixture.
func TestMeasureLengthOfTruncatedPayloads(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	for _, codec := range []Codec{CodecMP3, CodecAAC} {
		intact := encodedFixture(t, dir, codec) // 2 s
		whole, err := os.ReadFile(intact)
		if err != nil {
			t.Fatal(err)
		}
		cut := filepath.Join(dir, "cut"+filepath.Ext(intact))
		if err := os.WriteFile(cut, whole[:len(whole)*61/100], 0o644); err != nil {
			t.Fatal(err)
		}
		full, err := r.MeasureLength(context.Background(), intact)
		if err != nil {
			t.Fatal(err)
		}
		short, err := r.MeasureLength(context.Background(), cut)
		if err != nil {
			t.Fatal(err)
		}
		pr, err := r.Probe(context.Background(), cut)
		if err != nil {
			t.Fatalf("%s: probe: %v", codec, err)
		}
		declared, ok := pr.AudioStream()
		if !ok {
			t.Fatalf("%s: probe reported no audio stream", codec)
		}
		if short.Samples <= 0 || short.Samples >= full.Samples || (declared.Samples > 0 && short.Samples >= declared.Samples) {
			t.Fatalf("%s: truncated count %d, want inside (0, intact %d) and below the declared %d", codec, short.Samples, full.Samples, declared.Samples)
		}
		if short.Duration <= 0 || short.Duration >= full.Duration {
			t.Errorf("%s: Duration = %v, want inside (0, %v)", codec, short.Duration, full.Duration)
		}
		// The measurement is exactly what a decode delivers, for both codecs and
		// whichever way it was taken. The walk drops a final frame whose declared
		// span runs past the data end rather than counting it, so a walked count
		// and a decoded one agree to the sample; any gap at all is a real
		// mismeasurement.
		if decoded := decodedFrames(t, cut); decoded != short.Samples {
			t.Errorf("%s: MeasureLength %d, decode %d: the walk and the decode must agree", codec, short.Samples, decoded)
		}
		// Both payloads have a walk, so neither measurement is a decode.
		if short.Counted || full.Counted {
			t.Errorf("%s: Counted = %v (truncated), %v (intact); a frame walk measures these, not a decode", codec, short.Counted, full.Counted)
		}
		// A truncated file is damaged, and the measurement that found the
		// shortfall is the one that has to say so.
		if len(short.Warnings) == 0 {
			t.Errorf("%s: the measurement of a truncated file found no damage to report", codec)
		}
	}
}

// TestMeasureLengthWalksAXingMP3 covers an MP3 whose Xing frame declares the
// intact length over a payload that stops early. The walk replaces that count
// with what it found, so the measurement costs a header scan rather than a
// decode, and it says why.
func TestMeasureLengthWalksAXingMP3(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	intact := encodedFixture(t, dir, CodecMP3) // 2 s, with a Xing frame
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(dir, "cut.mp3")
	if err := os.WriteFile(cut, whole[:len(whole)*61/100], 0o644); err != nil {
		t.Fatal(err)
	}
	walked, err := r.MeasureLength(context.Background(), cut)
	if err != nil {
		t.Fatalf("MeasureLength: %v", err)
	}
	if walked.Counted {
		t.Fatal("the walk did not settle a Xing MP3's count; the measurement fell back to a decode")
	}
	if decoded := decodedFrames(t, cut); walked.Samples != decoded {
		t.Errorf("walked %d, decoded %d: the walk is the measurement, so the two must agree", walked.Samples, decoded)
	}
	joined := strings.Join(walked.Warnings, "; ")
	if !strings.Contains(joined, "declares") {
		t.Errorf("warnings = %q, want the declared-versus-held mismatch", joined)
	}
	if !strings.Contains(joined, "truncated final frame") {
		t.Errorf("warnings = %q, want the dropped final frame", joined)
	}
}

// TestMeasureLengthCountsALosslessWMAByDecoding covers the one route that
// decodes: WMA Lossless states its positions as times and counts no frames, so
// its length is what a decode to the end delivers, and the measurement says so
// (Counted), which is what lets a later shortfall be told from a damaged file.
// The Runner is bounded to one concurrent operation: the measurement is one
// read under one slot, and it must not wait on a second.
func TestMeasureLengthCountsALosslessWMAByDecoding(t *testing.T) {
	r := NewRunner(RunnerConfig{MaxProcs: 1})
	wma := filepath.Join(t.TempDir(), "in.wma")
	if err := os.WriteFile(wma, mediatest.LosslessWMA(), 0o644); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		length Length
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		l, err := r.MeasureLength(context.Background(), wma)
		done <- answer{l, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("MeasureLength: %v", got.err)
		}
		if !got.length.Counted {
			t.Error("Counted = false; a WMA Lossless length is a decode's count")
		}
		if decoded := decodedFrames(t, wma); got.length.Samples != decoded {
			t.Errorf("MeasureLength %d, decode %d", got.length.Samples, decoded)
		}
		if m := got.length.Measured(); m.Samples != got.length.Samples || !m.Counted {
			t.Errorf("Measured() = %+v, want the count and its route", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("MeasureLength did not return at concurrency one")
	}
}

// TestMeasureLengthWalksAWMAFrameCount covers the walk WMA v1/v2 has: the
// superframes count their own frames, so the length an ASF header only rounds
// to a millisecond is settled by reading packet headers, and it is the count a
// decode delivers, more than the header declares on this fixture.
func TestMeasureLengthWalksAWMAFrameCount(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	ctx := context.Background()
	wma := filepath.Join(t.TempDir(), "in.wma")
	if err := os.WriteFile(wma, mediatest.ChapteredWMA(), 0o644); err != nil {
		t.Fatal(err)
	}
	pr, err := r.Probe(ctx, wma)
	if err != nil {
		t.Fatal(err)
	}
	declared, _ := pr.AudioStream()
	if !pr.LengthClaimed || !declared.SamplesAdvisory {
		t.Fatalf("probe = %+v claimed %v; want an advisory length reported as a claim", declared, pr.LengthClaimed)
	}
	got, err := r.MeasureLength(ctx, wma)
	if err != nil {
		t.Fatalf("MeasureLength: %v", err)
	}
	if got.Counted {
		t.Error("Counted = true; a WMA v1/v2 track is measured by its frame counts, not a decode")
	}
	if decoded := decodedFrames(t, wma); got.Samples != decoded {
		t.Errorf("MeasureLength %d, decode %d: the frame counts and the decode must agree", got.Samples, decoded)
	}
	if got.Samples <= declared.Samples {
		t.Errorf("measured %d against a declared %d; the fixture's header no longer under-declares", got.Samples, declared.Samples)
	}
}

// walkEndingContext is a context that ends the first time a walk reads it:
// container.WalkCanceled is what every walk reads its context through, before
// each of its steps, so a cancellation delivered there arrives part-way
// through a walk whatever else reads the context before or after. The cancel
// is a real one, so anything waiting on Done or derived from this context
// sees it too.
type walkEndingContext struct {
	context.Context
	cancel context.CancelFunc
	ended  atomic.Bool
}

func endsInAWalk() *walkEndingContext {
	ctx, cancel := context.WithCancel(context.Background())
	return &walkEndingContext{Context: ctx, cancel: cancel}
}

func (c *walkEndingContext) Err() error {
	if !c.ended.Load() && calledFrom("container.WalkCanceled") {
		c.ended.Store(true)
		c.cancel()
	}
	return c.Context.Err()
}

// calledFrom reports whether a function whose name ends in name is on the
// calling goroutine's stack.
func calledFrom(name string) bool {
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, name) {
			return true
		}
		if !more {
			return false
		}
	}
}

// A walk stops with its context, and a stopped walk is a cancellation: the
// engine reports it under its own code from inside the read, and classifying
// that as bad input would turn a Ctrl-C into "unsupported or unreadable
// input" at exit 2. Both walks a cut runs are covered: the frame walk a
// measurement takes, and the read of every packet a copy cut plans from.
func TestAWalkStoppedByItsContextIsACancellation(t *testing.T) {
	dir := t.TempDir()
	check := func(t *testing.T, ctx *walkEndingContext, err error) {
		t.Helper()
		if !ctx.ended.Load() {
			t.Fatalf("no walk read the context, so nothing was stopped part-way; err = %v", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if errors.Is(err, waxerr.ErrUnsupportedInput) {
			t.Errorf("err = %v, want no bad-input sentinel on a cancellation", err)
		}
	}
	t.Run("measure", func(t *testing.T) {
		ctx := endsInAWalk()
		_, err := NewRunner(RunnerConfig{}).MeasureLength(ctx, encodedFixture(t, dir, CodecMP3))
		check(t, ctx, err)
	})
	t.Run("copy cut", func(t *testing.T) {
		ctx := endsInAWalk()
		out := filepath.Join(dir, "cut.opus")
		_, err := NewRunner(RunnerConfig{}).Render(ctx, encodedFixture(t, dir, CodecOpus), out, CutSpec{
			Keeps:   []cutrange.Range{{Start: 0, End: 500 * time.Millisecond}, {Start: time.Second, End: 2 * time.Second}},
			Total:   2 * time.Second,
			CopyCut: true,
			Encode:  Spec{Codec: CodecOpus},
		})
		check(t, ctx, err)
		if _, serr := os.Stat(out); serr == nil {
			t.Error("a canceled cut left an output behind")
		}
	})
}

// A dead context never gets a concurrency slot. A select picks at random among
// ready cases, so acquire's send-or-done race would hand out a free slot to a
// cancelled context about half the time, and the work that followed would fail
// somewhere downstream and be classified as bad input rather than as the
// cancellation it is. Run enough times that a random pick could not stay quiet.
func TestAcquireRefusesACanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, r := range []*Runner{NewRunner(RunnerConfig{MaxProcs: 1}), NewRunner(RunnerConfig{})} {
		for i := range 100 {
			if err := r.acquire(ctx); !errors.Is(err, context.Canceled) {
				if err == nil {
					r.release()
				}
				t.Fatalf("acquire %d on a canceled context = %v, want context.Canceled", i, err)
			}
		}
	}
}

// TestOpenComposedHoldsSpansToTheMeasure covers the cut-composition half of
// MeasureLength: a truncated MP3 still declares its full Xing duration, so a
// keep that reaches it asks OpenComposed for more than the file holds. Handing
// over the measurement (source) makes such a span run open-ended
// instead of to the untrustworthy declared total, so the read reaches the
// file's real end cleanly rather than hitting the "source ended... its cut
// points do not describe this file" refusal.
//
// Covered for both a single keep spanning the whole (clamped) length and a
// multi-keep composition whose final span is the one that reaches it. A caller
// that passes no count no longer gets the refusal either: openComposed measures
// the file itself rather than plan a bounded span against a number nothing
// confirmed. What it does not do is trust a count past what the file holds -
// the last subtest hands one over deliberately, and the overrun reports as the
// damaged file it is (CodeMalformedInput, exit 2), never as a request built
// blind.
func TestOpenComposedHoldsSpansToTheMeasure(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	ctx := context.Background()
	intact := encodedFixture(t, dir, CodecMP3) // 2 s
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(dir, "cut.mp3")
	if err := os.WriteFile(cut, whole[:len(whole)*6/10], 0o644); err != nil {
		t.Fatal(err)
	}
	pr, err := r.Probe(ctx, cut)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	total := pr.Format.Duration // the untrustworthy Xing-declared ~2s
	length, err := r.MeasureLength(ctx, cut)
	if err != nil {
		t.Fatalf("measure: %v", err)
	}

	readToEOF := func(t *testing.T, keeps []cutrange.Range, source Measured) error {
		t.Helper()
		med, closer, err := r.OpenComposed(ctx, cut, keeps, total, 0, source)
		if err != nil {
			return err
		}
		defer closer()
		buf := audio.Get(med.Info().Default().Fmt, 4096)
		defer audio.Put(buf)
		for {
			if err := med.ReadChunk(buf); err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}
		}
	}

	multiKeeps := []cutrange.Range{
		{Start: 0, End: 300 * time.Millisecond},
		{Start: 600 * time.Millisecond, End: total},
	}

	t.Run("single keep to total", func(t *testing.T) {
		if err := readToEOF(t, []cutrange.Range{{Start: 0, End: total}}, length.Measured()); err != nil {
			t.Fatalf("ReadChunk: %v", err)
		}
	})
	t.Run("two keeps, second to total", func(t *testing.T) {
		if err := readToEOF(t, multiKeeps, length.Measured()); err != nil {
			t.Fatalf("ReadChunk: %v", err)
		}
	})
	t.Run("two keeps, unmeasured", func(t *testing.T) {
		// A caller with no count of its own used to get the seam refusal here,
		// because the final span declared the untrustworthy Xing length to
		// Concat. openComposed now measures the file first, so the composition
		// reads to the real end like the measured cases above.
		if err := readToEOF(t, multiKeeps, Measured{}); err != nil {
			t.Fatalf("ReadChunk: %v", err)
		}
	})
	t.Run("a count past the file is the file's fault", func(t *testing.T) {
		// A caller that hands over more than the file holds gets the overrun
		// reported as damage, which is exit 2 with no path error, rather than
		// as a blind request (CodeInvalidRequest), which openComposed cannot
		// produce: every bounded span it plans is over a measured track.
		err := readToEOF(t, multiKeeps, Measured{Samples: length.Samples * 2})
		if err == nil {
			t.Fatal("want an error: the count declares audio the file does not hold")
		}
		if code := wferr.CodeOf(err); code != wferr.CodeMalformedInput {
			t.Errorf("code = %v, want CodeMalformedInput: the file is short, the request is not blind", code)
		}
		if !errors.Is(classifyEngineError(err, cut, ""), waxerr.ErrUnsupportedInput) {
			t.Errorf("classified as %v, want ErrUnsupportedInput (exit 2)", classifyEngineError(err, cut, ""))
		}
	})
}

// TestRenderMeasuresAClaimedLengthAtConcurrencyOne covers a Runner bounded to
// one concurrent operation cutting a file whose headers only claim a length,
// with no count from the caller. openComposed measures the source itself there,
// and that measurement takes a slot: if Render still held one around the whole
// call, this would deadlock instead of writing the cut.
func TestRenderMeasuresAClaimedLengthAtConcurrencyOne(t *testing.T) {
	r := NewRunner(RunnerConfig{MaxProcs: 1})
	dir := t.TempDir()
	intact := encodedFixture(t, dir, CodecMP3) // 2 s, Xing frame
	whole, err := os.ReadFile(intact)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(dir, "cut.mp3")
	if err := os.WriteFile(cut, whole[:len(whole)*61/100], 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.flac")

	done := make(chan error, 1)
	go func() {
		// Source zero: nobody measured, and the keeps reach the declared
		// (untrustworthy) end, which is the shape that needs the measurement.
		_, rerr := r.Render(context.Background(), cut, out, CutSpec{
			Keeps: []cutrange.Range{
				{Start: 0, End: 300 * time.Millisecond},
				{Start: 600 * time.Millisecond, End: 2 * time.Second},
			},
			Total:  2 * time.Second,
			Encode: Spec{Codec: CodecFLAC},
		})
		done <- rerr
	}()
	select {
	case rerr := <-done:
		if rerr != nil {
			t.Fatalf("Render: %v", rerr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Render did not return: the composition's measurement deadlocked against the slot Render held")
	}
	if _, serr := os.Stat(out); serr != nil {
		t.Errorf("no output written: %v", serr)
	}
}

// A track with no declared length at all (raw ADTS; also MP3 in an AIFF-C)
// reports SamplesAdvisory false, the same as a plain, trustworthy count -
// false means "not a rounded estimate", not "known" - so openEnded has to
// gate on Samples >= 0 too, or an unmeasured final span on such a track is
// sent to Concat as open-ended and refused outright ("timeline member N has
// no declared length; measure it before planning a timeline") instead of
// running the bounded math an untruncated file's declared total supports
// fine. Regression for the openEnded fix in openComposed.
func TestOpenComposedNoDeclaredLengthFallsBackToBounded(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	intact := encodedFixture(t, dir, CodecAAC) // 2 s, intact: raw ADTS declares no length at all
	total := 2 * time.Second
	keeps := []cutrange.Range{
		{Start: 0, End: 300 * time.Millisecond},
		{Start: 600 * time.Millisecond, End: total},
	}
	// source zero: nobody measured it, which is exactly the case openEnded
	// must not treat as open-ended just because SamplesAdvisory happens to be
	// false for a track that also has no length claim at all.
	med, closer, err := r.OpenComposed(context.Background(), intact, keeps, total, 0, Measured{})
	if err != nil {
		t.Fatalf("open composed: %v", err)
	}
	defer closer()
	buf := audio.Get(med.Info().Default().Fmt, 4096)
	defer audio.Put(buf)
	for {
		if err := med.ReadChunk(buf); err != nil {
			if err == io.EOF {
				return
			}
			t.Fatalf("ReadChunk: %v", err)
		}
	}
}

// The plan is the encoder's own: the lossy rows fold a source wider than
// stereo to stereo themselves, the lossless ones keep every channel, and a
// copy keeps the source layout.
func TestPlanEncodeFollowsTheEncoder(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	in := wavFixture(t, 1, 6)
	for _, tc := range []struct {
		codec Codec
		ext   string
		want  int
	}{
		{CodecOpus, "opus", 2},
		{CodecMP3, "mp3", 2},
		{CodecAAC, "aac", 2},
		{CodecFLAC, "flac", 6},
		{CodecWAV, "wav", 6},
		{CodecCopy, "wav", 6},
	} {
		got, _, err := r.PlanEncode(context.Background(), in, filepath.Join(t.TempDir(), "out."+tc.ext), Spec{Codec: tc.codec})
		if err != nil {
			t.Fatalf("%s: %v", tc.codec, err)
		}
		if got != tc.want {
			t.Errorf("%s: PlanEncode = %d channels, want %d", tc.codec, got, tc.want)
		}
	}
}

// TestMeasureLengthWalksAFragmentedMP4: a fragmented movie's head states its
// length through the segment index, a declared count the open does not check,
// so a probe reports it claimed; the walk reads the moof headers and settles
// it exact, which is the measurement a cut or a timeline member takes without
// a decode.
func TestMeasureLengthWalksAFragmentedMP4(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	ctx := context.Background()
	dir := t.TempDir()
	progressive, err := os.ReadFile(encodeFixture(t, r, dir, "in.m4a", CodecAAC))
	if err != nil {
		t.Fatal(err)
	}
	fragmented, err := mediatest.FragmentAAC(progressive)
	if err != nil {
		t.Fatal(err)
	}
	frag := writeFixture(t, dir, "frag.m4a", fragmented)

	pr, err := r.Probe(ctx, frag)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	a, ok := pr.AudioStream()
	if !ok || a.Samples <= 0 || a.SamplesExact || a.SamplesAdvisory || !pr.LengthClaimed {
		t.Fatalf("probe = %+v claimed %v; want a declared count that is neither exact nor advisory, reported as a claim", a, pr.LengthClaimed)
	}
	// A walker's answer has to come from the walk: a decode of the same file
	// would agree on the count, so what pins the cheap path is that the
	// measurement says it was not one.
	walked, err := r.MeasureLength(ctx, frag)
	if err != nil || walked.Counted {
		t.Fatalf("MeasureLength = %+v, %v; want the walk to settle the count", walked, err)
	}
	if walked.Samples != a.Samples {
		t.Errorf("the walk counted %d frames where the index declared %d", walked.Samples, a.Samples)
	}
	// The declaration is the sidx's, so a fragmented movie whose index lies is
	// settled by the walk rather than believed. Cutting the last fragment's
	// declared size leaves an index that over-declares, which the walk must
	// disagree with; a walk that echoed the header could not.
	lying := writeFixture(t, dir, "lying.m4a", overstatedSidx(t, fragmented))
	pr2, err := r.Probe(ctx, lying)
	if err != nil {
		t.Fatalf("probe the overstated index: %v", err)
	}
	a2, _ := pr2.AudioStream()
	walked2, err := r.MeasureLength(ctx, lying)
	if err != nil || walked2.Counted {
		t.Fatalf("MeasureLength on the overstated index = %+v, %v", walked2, err)
	}
	if a2.Samples <= walked2.Samples {
		t.Errorf("index declared %d and the walk found %d; the fixture does not overstate", a2.Samples, walked2.Samples)
	}
	if walked2.Samples != walked.Samples {
		t.Errorf("the walk counted %d frames on the overstated index, %d on the honest one; the fragments are the same", walked2.Samples, walked.Samples)
	}
}

// overstatedSidx returns frag with one fragment's subsegment_duration in the
// segment index inflated, so the head declares a length the fragments do not
// hold. The sidx is the box right after the init segment; its first entry's
// duration is the second word of the first reference.
func overstatedSidx(t *testing.T, frag []byte) []byte {
	t.Helper()
	i := bytes.Index(frag, []byte("sidx"))
	if i < 0 {
		t.Fatal("no sidx in the fixture")
	}
	out := bytes.Clone(frag)
	// box header (4 size + 4 type) then 24 bytes of sidx fields, then the
	// first reference's size word; the duration follows it.
	at := i + 4 + 24 + 4
	binary.BigEndian.PutUint32(out[at:], binary.BigEndian.Uint32(out[at:])+44100)
	return out
}

// TestPlanEncodeCapsEveryCodecAtOneWidth pins the property an album's
// group measurement rests on: for one codec and one spec, every source wide
// enough to be folded is folded to the same count.
//
// loudness.groupPass builds a mixed album's timeline at that one count, and
// refuses a set that names two, because one timeline carries one width and a
// member folded to a width its own encode does not deliver would put the
// album's gain on figures that describe no file that was written. Client
// .ProcessAlbum derives its folds from this function, so what makes that
// refusal unreachable is the table below rather than anything in WaxTap.
//
// The caps are WaxFlow's encoders', so a dependency bump is what would change
// them. This is the test that says so: a codec that folds 8 channels to 6 and
// 3 to 2 would make an album of the two a set groupPass has to refuse, and the
// fix then is per-member widths in the timeline, not a wider cap here.
func TestPlanEncodeCapsEveryCodecAtOneWidth(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	ctx := context.Background()
	dir := t.TempDir()
	widths := []int{1, 2, 3, 4, 6, 8}
	srcs := make(map[int]string, len(widths))
	for _, w := range widths {
		srcs[w] = writeFixture(t, dir, fmt.Sprintf("src%d.wav", w), mediatest.SineWAV(1, w))
	}
	for _, c := range []Codec{CodecMP3, CodecAAC, CodecHEAAC, CodecOpus, CodecVorbis, CodecFLAC, CodecWAV, CodecAIFF} {
		t.Run(c.String(), func(t *testing.T) {
			out := filepath.Join(dir, "out"+c.Extension())
			folds := map[int][]int{}
			for _, w := range widths {
				n, _, err := r.PlanEncode(ctx, srcs[w], out, Spec{Codec: c})
				if err != nil {
					t.Fatalf("plan %d channels: %v", w, err)
				}
				if n <= 0 {
					t.Fatalf("plan for %d channels = %d, want a positive count", w, n)
				}
				if n < w {
					folds[n] = append(folds[n], w)
				} else if n > w {
					t.Errorf("plan for %d channels = %d; an encode that widens its source is not a fold and the album pass does not model it", w, n)
				}
			}
			if len(folds) > 1 {
				t.Errorf("folds to %v; one codec and one spec must name one fold width, since an album builds one timeline at it", folds)
			}
			// The other half of the precondition: nothing escapes the fold.
			// A member left at its source width beside a folded one would
			// deliver a second width, which is the set groupPass refuses.
			for fold := range folds {
				for _, w := range widths {
					if w <= fold {
						continue
					}
					n, _, err := r.PlanEncode(ctx, srcs[w], out, Spec{Codec: c})
					if err != nil || n != fold {
						t.Errorf("a %d-channel source plans %d (err %v) beside a fold to %d; every source above the fold takes it", w, n, err, fold)
					}
				}
			}
		})
	}
}

// A multi-span packet copy lands its interior joins on the packet grid, inside
// the request, and reports where. The fixture puts silence in the removed
// second: under the old policy the output carried up to 100 ms of it and ran
// long; now it runs at most one packet short per interior edge and carries
// none of it.
func TestRenderCopyCutLandsInsideTheRequest(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	wav := filepath.Join(dir, "seg.wav")
	if err := os.WriteFile(wav, mediatest.SegmentedWAV(2, 48000,
		mediatest.Segment{Seconds: 1, FreqHz: 440}, mediatest.Segment{Seconds: 1}, mediatest.Segment{Seconds: 1, FreqHz: 880}), 0o644); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "seg.opus")
	if _, err := r.Transcode(context.Background(), wav, in, Spec{Codec: CodecOpus}); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "cut.opus")
	// 1.01 s and 2.01 s sit off the 20 ms Opus grid, so both interior edges snap.
	keeps := []cutrange.Range{{Start: 0, End: 1010 * time.Millisecond}, {Start: 2010 * time.Millisecond, End: 3 * time.Second}}
	res, err := r.Render(context.Background(), in, out, CutSpec{Keeps: keeps, Total: 3 * time.Second, CopyCut: true, Encode: Spec{Codec: CodecOpus}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != ModeCopy {
		t.Fatalf("mode = %v, want ModeCopy", res.Mode)
	}
	if len(res.Keeps) != 2 {
		t.Fatalf("Keeps = %v, want the two landed spans", res.Keeps)
	}
	// Inside the request by under one packet at each interior edge.
	if res.Keeps[0].Start != 0 || res.Keeps[0].End > keeps[0].End || keeps[0].End-res.Keeps[0].End >= 20*time.Millisecond {
		t.Errorf("first span landed at %v, want [0, 1.01s) snapped down by under 20 ms", res.Keeps[0])
	}
	if res.Keeps[1].Start < keeps[1].Start || res.Keeps[1].Start-keeps[1].Start >= 20*time.Millisecond || res.Keeps[1].End != keeps[1].End {
		t.Errorf("second span landed at %v, want [2.01s, 3s) snapped up by under 20 ms", res.Keeps[1])
	}
	// One removed range is one join, however many of its two edges moved.
	if res.Snaps != 1 || res.SnapMax <= 0 || res.SnapMax >= 20*time.Millisecond {
		t.Errorf("Snaps = %d, SnapMax = %v, want the 1 join moved by under 20 ms", res.Snaps, res.SnapMax)
	}
	if want := 3*time.Second - cutrange.OutputDuration(res.Keeps, 0); res.Removed != want {
		t.Errorf("Removed = %v, want %v (from the landed spans)", res.Removed, want)
	}
	// The written file is the landed length, and the removed silence is not in it.
	pr := mustProbe(t, r, out)
	if got, want := pr.Format.Duration, cutrange.OutputDuration(res.Keeps, 0); got < want-time.Millisecond || got > want+time.Millisecond {
		t.Errorf("output duration = %v, want %v", got, want)
	}
	dec := filepath.Join(dir, "dec.wav")
	if _, err := r.Transcode(context.Background(), out, dec, Spec{Codec: CodecWAV}); err != nil {
		t.Fatal(err)
	}
	if run := longestQuietRun(t, dec, 20*time.Millisecond); run > 40*time.Millisecond {
		t.Errorf("the decoded cut holds %v of near-silence, so the removed span leaked in", run)
	}
}

// An interior span narrower than the packet grid keeps no whole packet, which
// the copy rung declines; the cut re-encodes exactly instead of delivering a
// packet from outside the request. It has to be an interior span: the first
// span's head and the last span's tail land exactly where they were asked for,
// their slop carried as the synthesized gapless trims rather than delivered,
// so a narrow final span is copied and only its head moves.
func TestRenderCopyCutDeclinesASpanWithNoWholePacket(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	dir := t.TempDir()
	in := encodeFixture(t, r, dir, "in.opus", CodecOpus)
	narrow := cutrange.Range{Start: 1505 * time.Millisecond, End: 1515 * time.Millisecond}
	render := func(t *testing.T, name string, keeps []cutrange.Range) CutResult {
		t.Helper()
		res, err := r.Render(context.Background(), in, filepath.Join(dir, name), CutSpec{
			Keeps:   keeps,
			Total:   3 * time.Second,
			CopyCut: true,
			Encode:  Spec{Codec: CodecOpus},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := render(t, "interior.opus", []cutrange.Range{{Start: 0, End: time.Second}, narrow, {Start: 2 * time.Second, End: 3 * time.Second}})
	if res.Mode != ModeAccurate {
		t.Errorf("interior: mode = %v, want ModeAccurate (the copy rung declined)", res.Mode)
	}
	if res.Declined != DeclinedCut {
		t.Errorf("interior: Declined = %v, want DeclinedCut", res.Declined)
	}
	if res.Snaps != 0 || !slices.Equal(res.Keeps, []cutrange.Range{{Start: 0, End: time.Second}, narrow, {Start: 2 * time.Second, End: 3 * time.Second}}) {
		t.Errorf("interior: Keeps = %v, Snaps = %d, want the request back from a re-encode", res.Keeps, res.Snaps)
	}
	last := render(t, "last.opus", []cutrange.Range{{Start: 0, End: time.Second}, narrow})
	if last.Mode != ModeCopy {
		t.Errorf("last: mode = %v, want ModeCopy (the final tail is exact by trim)", last.Mode)
	}
	if last.Keeps[1].End != narrow.End {
		t.Errorf("last: final span ended at %v, want the requested %v", last.Keeps[1].End, narrow.End)
	}
}

// longestQuietRun reads wavPath and returns the longest stretch of near
// silence in its first channel, measured in window-sized frames whose RMS
// sits below -40 dBFS. The cut fixtures carry a -6 dBFS tone, so anything
// quiet in the output came from the segment the cut removed.
func longestQuietRun(t *testing.T, wavPath string, window time.Duration) time.Duration {
	t.Helper()
	f, err := os.Open(wavPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	src, err := container.FileSource(f)
	if err != nil {
		t.Fatal(err)
	}
	med, err := format.Open(src, "wav", nil)
	if err != nil {
		t.Fatalf("open %s: %v", wavPath, err)
	}
	defer med.Close()
	fm := med.Info().Default().Fmt
	frames := int(window.Seconds() * float64(fm.Rate))
	if frames <= 0 {
		t.Fatalf("window %v is under one frame at %d Hz", window, fm.Rate)
	}
	full := float64(int64(1) << (fm.BitDepth - 1))
	buf := audio.Get(fm, frames)
	defer audio.Put(buf)
	longest, run := 0, 0
	for {
		err := med.ReadChunk(buf)
		if buf.N > 0 {
			var sum float64
			if buf.I != nil {
				for _, s := range buf.ChanI(0) {
					v := float64(s) / full
					sum += v * v
				}
			} else {
				for _, s := range buf.ChanF(0) {
					sum += float64(s) * float64(s)
				}
			}
			if math.Sqrt(sum/float64(buf.N)) < 0.01 {
				run++
				longest = max(longest, run)
			} else {
				run = 0
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read %s: %v", wavPath, err)
		}
	}
	return time.Duration(longest) * window
}

// The rate an encode really runs at is the plan's, not the request's: each
// encoder has its own range and grid, and a rate under its floor is refused
// before anything is written.
func TestPlanEncodeReportsTheEncodersRate(t *testing.T) {
	r := NewRunner(RunnerConfig{})
	ctx := context.Background()
	in := wavFixture(t, 1, 2)
	dir := t.TempDir()

	for _, tc := range []struct {
		name      string
		codec     Codec
		ext       string
		requested int
		want      int
	}{
		{"mp3 off the CBR table snaps down", CodecMP3, "mp3", 200000, 192000},
		{"mp3 on the table is kept", CodecMP3, "mp3", 192000, 192000},
		{"opus over the frame cap clamps", CodecOpus, "opus", 512000, 510000},
		{"flac carries no rate", CodecFLAC, "flac", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch, br, err := r.PlanEncode(ctx, in, filepath.Join(dir, tc.name+"."+tc.ext), Spec{Codec: tc.codec, Bitrate: tc.requested})
			if err != nil {
				t.Fatal(err)
			}
			if ch != 2 {
				t.Errorf("channels = %d, want 2", ch)
			}
			if br != tc.want {
				t.Errorf("bit rate = %d, want %d", br, tc.want)
			}
		})
	}

	if _, _, err := r.PlanEncode(ctx, in, filepath.Join(dir, "floor.opus"), Spec{Codec: CodecOpus, Bitrate: 2000}); !errors.Is(err, waxerr.ErrIncompatibleSpec) {
		t.Errorf("PlanEncode at 2000 b/s Opus = %v, want ErrIncompatibleSpec", err)
	}
}

// A copy into raw ADTS keeps every packet and loses the trim: ADTS states
// no gapless fields, so WaxFlow's muxer accepts and discards the trailer,
// and the priming the MP4's edit list hid plays as audio. The copy reports
// what it dropped; the same copy into .m4a drops nothing.
func TestRemuxIntoADTSReportsTheDroppedTrim(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(RunnerConfig{})
	wav := writeFixture(t, dir, "src.wav", mediatest.SineWAV(3, 2))
	src := filepath.Join(dir, "src.m4a") // the .m4a extension puts the AAC in progressive MP4, not ADTS
	if _, err := r.Transcode(context.Background(), wav, src, Spec{Codec: CodecAAC}); err != nil {
		t.Fatal(err)
	}
	p, err := r.Probe(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := p.AudioStream()
	if a.Delay <= 0 {
		t.Fatalf("the AAC source declares no encoder delay (%d); the fixture cannot show a dropped trim", a.Delay)
	}
	res, err := r.Transcode(context.Background(), src, filepath.Join(dir, "out.aac"), Spec{Codec: CodecCopy})
	if err != nil {
		t.Fatal(err)
	}
	if res.TrimDropped.Delay != a.Delay || res.TrimDropped.Padding != a.Padding {
		t.Errorf("TrimDropped = %+v, want delay %d padding %d", res.TrimDropped, a.Delay, a.Padding)
	}
	kept, err := r.Transcode(context.Background(), src, filepath.Join(dir, "out2.m4a"), Spec{Codec: CodecCopy})
	if err != nil {
		t.Fatal(err)
	}
	if kept.TrimDropped != (Trim{}) {
		t.Errorf("a copy into .m4a reports %+v dropped, want nothing", kept.TrimDropped)
	}
}

// The rule containerDropsTrims states, held against every container WaxTap
// writes rather than against its own one-arm list: a copy either delivers
// the same audio the source did, or refuses, or reports what it dropped. A
// destination that quietly turns a source's gapless trim into audio fails
// here, which is what keeps the list in step with WaxFlow's muxers.
func TestCopyEitherKeepsTheTrimRefusesOrReportsIt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	r := NewRunner(RunnerConfig{})
	wav := writeFixture(t, dir, "src.wav", mediatest.SineWAV(1, 2))
	decoded := func(path string) int64 {
		t.Helper()
		l, err := r.MeasureLength(ctx, path)
		if err != nil {
			t.Fatalf("length %s: %v", path, err)
		}
		return l.Samples
	}
	// The two codecs that carry a trim: AAC primes 1024 samples and pads its
	// last frame, Opus states a pre-skip. Each is written into the container
	// that declares the trim, so the copies below start from one.
	for _, src := range []struct {
		codec Codec
		name  string
		path  string
	}{
		{CodecAAC, "aac", filepath.Join(dir, "src.m4a")},
		{CodecOpus, "opus", filepath.Join(dir, "src.opus")},
	} {
		if _, err := r.Transcode(ctx, wav, src.path, Spec{Codec: src.codec}); err != nil {
			t.Fatal(err)
		}
		want := decoded(src.path)
		for _, ext := range OutputContainerExts() {
			ext = strings.TrimPrefix(ext, ".")
			if !ContainerAccepts(ext, src.name) {
				continue
			}
			t.Run(src.name+"-to-"+ext, func(t *testing.T) {
				out := filepath.Join(dir, src.name+"-copy."+ext)
				res, err := r.Transcode(ctx, src.path, out, Spec{Codec: CodecCopy})
				if err != nil {
					return // a refusal is a safe answer: nothing was written to mislead
				}
				if res.TrimDropped != (Trim{}) {
					return // it said so, which is the whole point of the field
				}
				if got := decoded(out); got != want {
					t.Errorf("a copy into .%s delivers %d samples where the source delivers %d, and reported nothing dropped; containerDropsTrims does not know about it",
						ext, got, want)
				}
			})
		}
	}
}
