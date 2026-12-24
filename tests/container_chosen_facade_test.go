package tests

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
)

// The container rule against a real delivery: the format an output extension
// implies is a fallback, settled once the download is staged and probed. An
// Opus-in-WebM delivery into .mka is a copy, because Matroska carries Opus,
// and into .m4a it is the encode the container forces, reported as
// implicit-lossy.
func TestFacade_ContainerChosenKeepsTheDeliveredCodec(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	wav := filepath.Join(dir, "src.wav")
	if err := os.WriteFile(wav, mediatest.SineWAV(1, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	webm := filepath.Join(dir, "src.webm")
	if _, err := media.NewRunner(media.RunnerConfig{}).Transcode(ctx, wav, webm, media.Spec{Codec: media.CodecOpus}); err != nil {
		t.Fatalf("synth webm: %v", err)
	}
	body, err := os.ReadFile(webm)
	if err != nil {
		t.Fatal(err)
	}
	umpBody := fSabrHappyBody(body[:len(body)/2], body[len(body)/2:])

	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "1" {
				return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			return resp(http.StatusOK, umpBody), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}, POTokenProvider: fProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	download := func(out string, ts waxtap.TranscodeSpec) *waxtap.Result {
		t.Helper()
		res, derr := c.Download(ctx, waxtap.Request{
			URL: "dummyVideo0",
			ProcessSpec: waxtap.ProcessSpec{
				Output:    waxtap.ToFile(filepath.Join(dir, out)),
				Transcode: &ts,
			},
		})
		if derr != nil {
			t.Fatalf("download to %s: %v", out, derr)
		}
		return res
	}
	warned := func(ws []waxtap.Warning) bool {
		for _, w := range ws {
			if w.Code == waxtap.WarnImplicitLossy {
				return true
			}
		}
		return false
	}

	// Matroska's usual encoder is Opus, and the delivery is Opus: nothing to
	// re-encode, so the packets move into the .mka the caller named.
	kept := download("out.mka", waxtap.TranscodeSpec{Format: waxtap.FormatOpus, FromContainer: true})
	if kept.Transcoded {
		t.Errorf("Transcoded = true, want a copy: Matroska carries Opus")
	}
	if warned(kept.Warnings) {
		t.Errorf("warnings = %v, want no implicit-lossy on a copy", kept.Warnings)
	}
	if kept.OutputFormat.Extension != "mka" || kept.OutputFormat.MIMEType != "audio/x-matroska" {
		t.Errorf("OutputFormat = %+v, want the .mka the packets landed in", kept.OutputFormat)
	}
	pr, err := media.NewRunner(media.RunnerConfig{}).Probe(ctx, filepath.Join(dir, "out.mka"))
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := pr.AudioStream(); pr.Format.Container != "mka" || a.CodecName != "opus" {
		t.Errorf("delivered %s/%s, want mka/opus", pr.Format.Container, a.CodecName)
	}

	// Flat MP4 cannot carry Opus, so the container's own encoder runs and the
	// generation nobody asked for is reported.
	encoded := download("out.m4a", waxtap.TranscodeSpec{Format: waxtap.FormatAAC, FromContainer: true})
	if !encoded.Transcoded {
		t.Errorf("Transcoded = false, want the encode .m4a forces")
	}
	if !strings.Contains(strings.ToLower(encoded.OutputFormat.Codec), "aac") {
		t.Errorf("OutputFormat.Codec = %q, want aac", encoded.OutputFormat.Codec)
	}
	if !warned(encoded.Warnings) {
		t.Errorf("warnings = %v, want implicit-lossy for the forced encode", encoded.Warnings)
	}

	// A named format is the codec to deliver. The delivery is already Opus,
	// so .opus is a remux of the packets into Ogg, reported as the file on
	// disk; Force is the caller asking for the encoder anyway; and a format
	// the delivery is not in encodes without implicit-lossy, since the
	// request named it.
	named := download("out.opus", waxtap.TranscodeSpec{Format: waxtap.FormatOpus})
	if named.Transcoded {
		t.Errorf("Transcoded = true, want a copy: the delivery is already opus")
	}
	if warned(named.Warnings) {
		t.Errorf("warnings = %v, want none on a copy", named.Warnings)
	}
	if named.OutputFormat.Extension != "opus" || named.OutputFormat.MIMEType != `audio/ogg; codecs="opus"` {
		t.Errorf("OutputFormat = %+v, want the .opus the packets landed in", named.OutputFormat)
	}
	if pr, err := media.NewRunner(media.RunnerConfig{}).Probe(ctx, filepath.Join(dir, "out.opus")); err != nil {
		t.Fatal(err)
	} else if a, _ := pr.AudioStream(); pr.Format.Container != "ogg" || a.CodecName != "opus" {
		t.Errorf("delivered %s/%s, want ogg/opus", pr.Format.Container, a.CodecName)
	}
	forced := download("forced.opus", waxtap.TranscodeSpec{Format: waxtap.FormatOpus, Force: true})
	if !forced.Transcoded || !strings.EqualFold(forced.OutputFormat.Codec, "opus") {
		t.Errorf("Transcoded = %v codec %q, want the encode Force asks for", forced.Transcoded, forced.OutputFormat.Codec)
	}
	mp3 := download("out.mp3", waxtap.TranscodeSpec{Format: waxtap.FormatMP3})
	if !mp3.Transcoded || warned(mp3.Warnings) {
		t.Errorf("Transcoded = %v warnings %v, want a named encode with no implicit-lossy", mp3.Transcoded, mp3.Warnings)
	}

}

// A name for the delivery's own container is the delivery itself: the
// container keeps the codec and nothing is rewritten, so the file is the
// bytes YouTube served, however the format was asked for. The delivery is
// ffmpeg's WebM, whose bytes WaxFlow's muxer would not reproduce, so a
// remux shows; one into .mka, another container, is that remux.
func TestFacade_ANameForTheDeliveredContainerKeepsItsBytes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	body := mediatest.FFmpegOpusWebM()
	umpBody := fSabrHappyBody(body[:len(body)/2], body[len(body)/2:])
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "1" {
				return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			return resp(http.StatusOK, umpBody), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}, POTokenProvider: fProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	download := func(name string, ts waxtap.TranscodeSpec) (*waxtap.Result, []byte) {
		t.Helper()
		out := filepath.Join(dir, name)
		_ = os.Remove(out)
		res, derr := c.Download(ctx, waxtap.Request{
			URL:         "dummyVideo0",
			ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out), Transcode: &ts},
		})
		if derr != nil {
			t.Fatalf("download to %s: %v", name, derr)
		}
		got, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return res, got
	}
	for _, ts := range []waxtap.TranscodeSpec{
		{Format: waxtap.FormatOpus, FromContainer: true},
		{Format: waxtap.FormatOpus},
	} {
		res, got := download("same.webm", ts)
		if res.Transcoded || !bytes.Equal(got, body) || res.OutputBytes != res.SourceBytes || res.OutputFormat.Extension != "webm" {
			t.Errorf("%+v: Transcoded = %v, %d bytes of the %d served (equal %v), OutputFormat %+v; want the delivery untouched",
				ts, res.Transcoded, len(got), len(body), bytes.Equal(got, body), res.OutputFormat)
		}
	}
	if res, got := download("other.mka", waxtap.TranscodeSpec{Format: waxtap.FormatOpus, FromContainer: true}); res.Transcoded || bytes.Equal(got, body) {
		t.Errorf("into .mka: Transcoded = %v, bytes equal %v; want a remux, which rewrites the container", res.Transcoded, bytes.Equal(got, body))
	}
}

// An AAC frame that does not decode plays as silence, and a download that has one
// says so and counts it: the file is written, and nothing else tells a listener
// that the gap is not the recording's. A whole download says nothing.
func TestFacade_ADamagedDownloadSaysWhatItLost(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runner := media.NewRunner(media.RunnerConfig{})
	wav, m4a, adts := filepath.Join(dir, "src.wav"), filepath.Join(dir, "src.m4a"), filepath.Join(dir, "src.aac")
	if err := os.WriteFile(wav, mediatest.SineWAV(2, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Transcode(ctx, wav, m4a, media.Spec{Codec: media.CodecAAC}); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Transcode(ctx, m4a, adts, media.Spec{Codec: media.CodecCopy}); err != nil {
		t.Fatal(err)
	}
	flat, err := os.ReadFile(m4a)
	if err != nil {
		t.Fatal(err)
	}
	whole, err := mediatest.FragmentAAC(flat) // as YouTube serves AAC
	if err != nil {
		t.Fatal(err)
	}
	// The raw ADTS copy says where each frame's bytes are: a 7-byte header,
	// which states the frame's length, and then the bytes the MP4 holds.
	frames, err := os.ReadFile(adts)
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(whole)
	for i, at := 0, 0; at+7 <= len(frames); i++ {
		n := int(frames[at+3]&3)<<11 | int(frames[at+4])<<3 | int(frames[at+5]>>5)
		if i == 20 || i == 40 || i == 60 {
			in := bytes.Index(damaged, frames[at+7:at+n])
			if in < 0 {
				t.Fatalf("frame %d is not in the MP4", i)
			}
			copy(damaged[in:], bytes.Repeat([]byte{0x40}, n-7))
		}
		at += n
	}

	player := strings.NewReplacer(`"itag": 251, "mimeType": "audio/webm; codecs=\"opus\""`, `"itag": 140, "mimeType": "audio/mp4; codecs=\"mp4a.40.2\""`).Replace(sabrPlayerJSON)
	for _, tc := range []struct {
		name string
		body []byte
		lost int64
	}{{"whole", whole, 0}, {"damaged", damaged, 3 * 1024}} {
		t.Run(tc.name, func(t *testing.T) {
			rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/v1/player") && r.Header.Get("X-Youtube-Client-Name") == "1":
					return resp(http.StatusOK, []byte(player)), nil
				case strings.HasSuffix(r.URL.Path, "/v1/player"):
					return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
				case strings.Contains(r.URL.Path, "/videoplayback"):
					return resp(http.StatusOK, fSabrHappyBody(tc.body[:len(tc.body)/2], tc.body[len(tc.body)/2:])), nil
				}
				return resp(http.StatusNotFound, nil), nil
			})
			c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}, POTokenProvider: fProvider{}})
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Download(ctx, waxtap.Request{URL: "dummyVideo0", ProcessSpec: waxtap.ProcessSpec{
				Output: waxtap.ToFile(filepath.Join(dir, tc.name+".flac")), Transcode: &waxtap.TranscodeSpec{Format: waxtap.FormatFLAC}}})
			if err != nil {
				t.Fatal(err)
			}
			detail := ""
			for _, w := range res.Warnings {
				if w.Code == waxtap.WarnInputDamage {
					detail = w.Detail
				}
			}
			if tc.lost == 0 {
				if res.InputLoss != nil || detail != "" {
					t.Errorf("InputLoss = %+v, input-damage %q; want neither of a whole download", res.InputLoss, detail)
				}
				return
			}
			if res.InputLoss == nil || res.InputLoss.LostSamples != tc.lost || res.InputLoss.SampleRate != 44100 {
				t.Errorf("InputLoss = %+v, want %d samples lost", res.InputLoss, tc.lost)
			}
			if !strings.HasPrefix(detail, "the download is damaged: ") || !strings.Contains(detail, "silence where damage took the audio") {
				t.Errorf("input-damage = %q, want the download's silence told", detail)
			}
		})
	}
}
