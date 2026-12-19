package tests

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/potoken"
)

// sabrPlayerJSON is a minimal SABR-only /player response: URL-less audio plus a
// serverAbrStreamingUrl (no n, so descramble is a no-op) and ustreamer config.
const sabrPlayerJSON = `{
  "playabilityStatus": {"status": "OK"},
  "streamingData": {
    "expiresInSeconds": "21540",
    "serverAbrStreamingUrl": "https://r1.googlevideo.com/videoplayback?expire=9999999999",
    "adaptiveFormats": [
      {"itag": 251, "mimeType": "audio/webm; codecs=\"opus\"", "bitrate": 130000,
       "contentLength": "27", "audioQuality": "AUDIO_QUALITY_MEDIUM",
       "lastModified": "1700000000000001"}
    ]
  },
  "playerConfig": {"mediaCommonConfig": {"mediaUstreamerRequestConfig": {"videoPlaybackUstreamerConfig": "Q0FFU0FnZ0I="}}},
  "videoDetails": {"videoId": "dummyVideo0", "title": "SABR Facade Test", "lengthSeconds": "1", "author": "T"}
}`

const errorPlayerJSON = `{"playabilityStatus": {"status": "ERROR", "reason": "forced"}}`

type fProvider struct{}

func (fProvider) ProvidePOToken(_ context.Context, _ potoken.Request) (potoken.Response, error) {
	return potoken.Response{Token: "QUJDREVG"}, nil // base64 "ABCDEF"
}

func TestFacade_SABRDownloadToWriter(t *testing.T) {
	initBytes := []byte("INIT-SEG-")
	mediaBytes := []byte("MEDIA-SEGMENT-1-DATA")
	umpBody := fSabrHappyBody(initBytes, mediaBytes)

	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			// Force WEB (X-Youtube-Client-Name 1) to win; other clients fail.
			if r.Header.Get("X-Youtube-Client-Name") == "1" {
				return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			return resp(http.StatusOK, umpBody), nil
		default:
			// Signature-timestamp discovery (embed/base.js) is best-effort; a 404
			// The request omits sts. The watch page is never reached because WEB
			// succeeds.
			return resp(http.StatusNotFound, nil), nil
		}
	})

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:      &http.Client{Transport: rt},
		POTokenProvider: fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	res, err := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToWriter(&buf)},
	})
	if err != nil {
		t.Fatalf("download: %v", err)
	}

	want := append(append([]byte{}, initBytes...), mediaBytes...)
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("downloaded bytes = %q, want %q", buf.Bytes(), want)
	}
	if res.OutputBytes != int64(len(want)) {
		t.Errorf("OutputBytes = %d, want %d", res.OutputBytes, len(want))
	}
	if res.SourceFormat.Itag != 251 {
		t.Errorf("SourceFormat.Itag = %d, want 251", res.SourceFormat.Itag)
	}
}

// TestFacade_SABRRoundCutShortResumes drops the connection part way through the
// first SABR round, after the init segment and segment 1 arrived whole. The
// download keeps them, asks the server to go on, and completes from the second
// round rather than ending with the cut.
func TestFacade_SABRRoundCutShortResumes(t *testing.T) {
	initBytes := []byte("INIT-SEG-")
	seg1 := []byte("MEDIA-SEGMENT-1-DATA")
	seg2 := []byte("MEDIA-SEGMENT-2-DATA")
	round1 := fSabrConcat(fSabrInitSeg(1, initBytes), fSabrMediaSeg(2, 1, seg1))
	round2 := fSabrConcat(fSabrMediaSeg(3, 2, seg2), fSabrFormatInit(2))

	var posts atomic.Int32
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "1" {
				return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			if posts.Add(1) == 1 {
				// The whole parts, then the connection drops before the format
				// metadata that would have completed the round.
				res := resp(http.StatusOK, nil)
				res.Body = &cutReadCloser{data: round1, err: io.ErrUnexpectedEOF}
				return res, nil
			}
			return resp(http.StatusOK, round2), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:      &http.Client{Transport: rt},
		POTokenProvider: fProvider{},
		Retry:           waxtap.RetryPolicy{BaseBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	res, err := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToWriter(&buf)},
	})
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	want := fSabrConcat(initBytes, seg1, seg2)
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("downloaded bytes = %q, want %q", buf.Bytes(), want)
	}
	if res.OutputBytes != int64(len(want)) {
		t.Errorf("OutputBytes = %d, want %d", res.OutputBytes, len(want))
	}
	if posts.Load() != 2 {
		t.Errorf("SABR POSTs = %d, want 2: the cut round and the one that resumed it", posts.Load())
	}
}

// cutReadCloser delivers data and then fails with err, as a body whose
// connection dropped does.
type cutReadCloser struct {
	data []byte
	err  error
}

func (b *cutReadCloser) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, b.err
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

func (*cutReadCloser) Close() error { return nil }

// TestFacade_SABRReloadReportsTheDeliveredEncoding reloads onto a response in
// which the selected rendition was re-encoded at a new lastModified, with a new
// size and bitrate. The stream delivers the re-encode, so the result's source
// format must describe it rather than the format first selected.
func TestFacade_SABRReloadReportsTheDeliveredEncoding(t *testing.T) {
	reencoded := strings.NewReplacer(
		`"bitrate": 130000`, `"bitrate": 131000`,
		`"contentLength": "27"`, `"contentLength": "29"`,
		`"lastModified": "1700000000000001"`, `"lastModified": "1700000000000009"`,
	).Replace(sabrPlayerJSON)
	if strings.Count(reencoded, "131000")+strings.Count(reencoded, `"29"`)+strings.Count(reencoded, "1700000000000009") != 3 {
		t.Fatal("the re-encode edits did not all apply to the fixture")
	}
	body := fSabrHappyBody([]byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA"))

	for _, sink := range []string{"writer", "file", "stream"} {
		t.Run(sink, func(t *testing.T) {
			var mu sync.Mutex
			var players, posts int
			rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/v1/player"):
					// Force WEB (X-Youtube-Client-Name 1) to win; other clients fail.
					if r.Header.Get("X-Youtube-Client-Name") != "1" {
						return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
					}
					players++
					if players == 1 {
						return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
					}
					return resp(http.StatusOK, []byte(reencoded)), nil
				case strings.Contains(r.URL.Path, "/videoplayback"):
					posts++
					if posts == 1 {
						return resp(http.StatusOK, fUmpFrame(46, nil)), nil // RELOAD_PLAYER_RESPONSE
					}
					return resp(http.StatusOK, body), nil
				default:
					return resp(http.StatusNotFound, nil), nil
				}
			})
			c, err := waxtap.New(waxtap.Options{
				HTTPClient:      &http.Client{Transport: rt},
				POTokenProvider: fProvider{},
			})
			if err != nil {
				t.Fatal(err)
			}

			var got waxtap.Format
			if sink == "stream" {
				rc, info, err := c.Stream(context.Background(), waxtap.Request{URL: "dummyVideo0"})
				if err != nil {
					t.Fatalf("stream: %v", err)
				}
				if _, err := io.Copy(io.Discard, rc); err != nil {
					t.Fatalf("read: %v", err)
				}
				rc.Close()
				got = info.Format
			} else {
				var buf bytes.Buffer
				out := waxtap.ToWriter(&buf)
				if sink == "file" {
					out = waxtap.ToFile(filepath.Join(t.TempDir(), "out.webm"))
				}
				res, err := c.Download(context.Background(), waxtap.Request{
					URL:         "dummyVideo0",
					ProcessSpec: waxtap.ProcessSpec{Output: out},
				})
				if err != nil {
					t.Fatalf("download: %v", err)
				}
				got = res.SourceFormat
			}
			if got.ContentLength != 29 || got.Bitrate != 131000 {
				t.Errorf("source format = size %d, bitrate %d; want the re-encode's 29 and 131000", got.ContentLength, got.Bitrate)
			}
		})
	}
}

func TestFacade_IncompleteStreamFallsBackAcrossClients(t *testing.T) {
	initBytes := []byte("INIT-SEG-")
	mediaBytes := []byte("MEDIA-SEGMENT-1-DATA")
	happy := fSabrHappyBody(initBytes, mediaBytes) // IOS: complete in one round
	capped := fSabrBody(initBytes, mediaBytes, 2)  // ANDROID_VR: declares 2 segs, sends 1

	var androidRounds atomic.Int32
	var warned atomic.Bool
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			switch r.Header.Get("X-Youtube-Client-Name") {
			case "28": // ANDROID_VR -> SABR that caps
				return resp(http.StatusOK, []byte(sabrPlayerJSONFor("android"))), nil
			case "5": // IOS completes and also offers a higher-bitrate itag.
				return resp(http.StatusOK, []byte(sabrPlayerJSONForFmts("ios", sabrAudioFmt999+", "+sabrAudioFmt251))), nil
			default: // WEB needs a token (no provider), WEB_EMBEDDED is never reached
				return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
			}
		case strings.Contains(r.URL.RawQuery, "c=android"):
			// First round delivers a partial; later rounds deliver nothing, so the
			// stream stalls (incomplete) instead of looping forever.
			if androidRounds.Add(1) == 1 {
				return resp(http.StatusOK, capped), nil
			}
			return resp(http.StatusOK, nil), nil
		case strings.Contains(r.URL.RawQuery, "c=ios"):
			return resp(http.StatusOK, happy), nil
		default:
			return resp(http.StatusNotFound, nil), nil // sts discovery is best-effort
		}
	})

	c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	out := filepath.Join(dir, "track.webm")
	res, err := c.Download(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnIncompleteFallback {
					warned.Store(true)
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("download should fall back to a complete client: %v", err)
	}

	want := append(append([]byte{}, initBytes...), mediaBytes...)
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, want) {
		t.Errorf("file = %q, want %q (full delivery via the fallback client)", got, want)
	}
	if res.SourceFormat.Itag != 251 {
		t.Errorf("itag = %d, want 251 (same-itag pin held across the switch)", res.SourceFormat.Itag)
	}
	if !warned.Load() {
		t.Error("expected a WarnIncompleteFallback warning when switching clients")
	}
}

// TestFacade_ColdStartWebContextFallbackWarns verifies that a failed
// player-context followed by a successful client emits one fallback warning.
func TestFacade_ColdStartWebContextFallbackWarns(t *testing.T) {
	happy := fSabrHappyBody([]byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA"))
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "28" { // ANDROID_VR delivers
				return resp(http.StatusOK, []byte(sabrPlayerJSONFor("android"))), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.RawQuery, "c=android"):
			return resp(http.StatusOK, happy), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})

	// The failed provider forces the configured client chain.
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		return potoken.PlayerContext{}, errors.New("cold start: provider not ready")
	})

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		POTokenProvider:       fProvider{},
		PlayerContextProvider: pc,
	})
	if err != nil {
		t.Fatal(err)
	}

	var eventWarnings int
	var detail string
	out := filepath.Join(t.TempDir(), "track.webm")
	res, err := c.Download(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnWebContextFallback {
					eventWarnings++
					detail = e.Warning.Detail
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("cold-start should fall back to android_vr: %v", err)
	}
	if res.Client != "ANDROID_VR" {
		t.Errorf("Result.Client = %q, want ANDROID_VR", res.Client)
	}
	if eventWarnings != 1 {
		t.Errorf("web-context-fallback warning events = %d, want exactly 1", eventWarnings)
	}
	// The fallback warning names the served client and includes --no-fallback, so
	// a successful download still reports that the configured player-context was
	// bypassed.
	if !strings.Contains(detail, "served via ANDROID_VR") || !strings.Contains(detail, "--no-fallback") {
		t.Errorf("warning detail = %q, want it to name the served client and the --no-fallback hint", detail)
	}
	inResult := 0
	for _, w := range res.Warnings {
		if w.Code == waxtap.WarnWebContextFallback {
			inResult++
		}
	}
	if inResult != 1 {
		t.Errorf("Result.Warnings web-context-fallback = %d, want exactly 1 (visible in --json)", inResult)
	}
}

// TestFacade_WebContextEndpointFailureSurfaced covers a configured player-context
// endpoint that fails before the fallback chain also fails. The endpoint failure
// should remain visible as a warning instead of being hidden by the final
// aggregate error.
func TestFacade_WebContextEndpointFailureSurfaced(t *testing.T) {
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil // every client unavailable
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	// A non-sidecar endpoint that returns an unexpected response.
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		return potoken.PlayerContext{}, errors.New("unexpected response from non-sidecar")
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		POTokenProvider:       fProvider{},
		PlayerContextProvider: pc,
	})
	if err != nil {
		t.Fatal(err)
	}

	var detail string
	var warnings int
	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnWebContextFallback {
					warnings++
					detail = e.Warning.Detail
				}
			},
		},
	})
	if derr == nil {
		t.Fatal("expected the exhausted chain to fail")
	}
	if warnings != 1 {
		t.Fatalf("web-context warning events = %d, want exactly 1", warnings)
	}
	if !strings.Contains(detail, "the fallback also failed") {
		t.Errorf("warning detail = %q, want it to note the endpoint failure and failed fallback", detail)
	}
}

// TestFacade_NoFallbackSuppressesEndpointWarning covers the no-fallback path. The
// web-context failure is the returned error, so the extra "fallback also failed"
// warning would be inaccurate.
func TestFacade_NoFallbackSuppressesEndpointWarning(t *testing.T) {
	rt := roundTripFn(func(_ *http.Request) (*http.Response, error) {
		return resp(http.StatusNotFound, nil), nil
	})
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		return potoken.PlayerContext{}, errors.New("unexpected response from non-sidecar")
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		POTokenProvider:       fProvider{},
		PlayerContextProvider: pc,
	})
	if err != nil {
		t.Fatal(err)
	}
	var warnings int
	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL:        "dummyVideo0",
		NoFallback: true,
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnWebContextFallback {
					warnings++
				}
			},
		},
	})
	if derr == nil {
		t.Fatal("expected the no-fallback request to fail")
	}
	if warnings != 0 {
		t.Errorf("web-context warnings = %d, want 0 under --no-fallback (no fallback attempted)", warnings)
	}
}

// A GVS mint failure must occur during acquisition so normal fallback remains
// available. Verify both output paths and the terminal --no-fallback case.
func TestFacade_DeadGVSProviderFallsBackToChain(t *testing.T) {
	initBytes, mediaBytes := []byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA")
	happy := fSabrHappyBody(initBytes, mediaBytes)
	want := append(append([]byte{}, initBytes...), mediaBytes...)

	newClient := func(t *testing.T) *waxtap.Client {
		rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/v1/player"):
				if r.Header.Get("X-Youtube-Client-Name") == "28" { // ANDROID_VR needs no GVS token
					return resp(http.StatusOK, []byte(sabrPlayerJSONFor("android"))), nil
				}
				return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
			case strings.Contains(r.URL.RawQuery, "c=android"):
				return resp(http.StatusOK, happy), nil
			default:
				return resp(http.StatusNotFound, nil), nil
			}
		})
		pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
			return iosPlayerContext(), nil // live attested context
		})
		deadPO := potoken.ProviderFunc(func(context.Context, potoken.Request) (potoken.Response, error) {
			return potoken.Response{}, nil // mints nothing usable -> ErrNeedsPOToken
		})
		c, err := waxtap.New(waxtap.Options{
			HTTPClient:            &http.Client{Transport: rt},
			PlayerContextProvider: pc,
			POTokenProvider:       deadPO,
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	webCtxCounter := func() (func(waxtap.Event), *int) {
		n := 0
		return func(e waxtap.Event) {
			if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnWebContextFallback {
				n++
			}
		}, &n
	}

	// The file sink exercises acquireAndDownload; the writer sink exercises acquire.
	t.Run("file sink", func(t *testing.T) {
		ev, n := webCtxCounter()
		out := filepath.Join(t.TempDir(), "track.webm")
		res, err := newClient(t).Download(context.Background(), waxtap.Request{
			URL:         "dummyVideo0",
			ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out), Events: ev},
		})
		if err != nil {
			t.Fatalf("file download should fall back to android_vr: %v", err)
		}
		if res.Client != "ANDROID_VR" {
			t.Errorf("Client = %q, want ANDROID_VR", res.Client)
		}
		if got, _ := os.ReadFile(out); !bytes.Equal(got, want) {
			t.Errorf("file = %q, want %q", got, want)
		}
		if *n != 1 {
			t.Errorf("web-context-fallback warnings = %d, want exactly 1", *n)
		}
	})

	t.Run("writer sink", func(t *testing.T) {
		ev, n := webCtxCounter()
		var buf bytes.Buffer
		res, err := newClient(t).Download(context.Background(), waxtap.Request{
			URL:         "dummyVideo0",
			ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToWriter(&buf), Events: ev},
		})
		if err != nil {
			t.Fatalf("writer download should fall back to android_vr: %v", err)
		}
		if res.Client != "ANDROID_VR" {
			t.Errorf("Client = %q, want ANDROID_VR", res.Client)
		}
		if !bytes.Equal(buf.Bytes(), want) {
			t.Errorf("writer = %q, want %q", buf.Bytes(), want)
		}
		if *n != 1 {
			t.Errorf("web-context-fallback warnings = %d, want exactly 1", *n)
		}
	})

	t.Run("no-fallback hard-fails", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "track.webm")
		_, err := newClient(t).Download(context.Background(), waxtap.Request{
			URL:         "dummyVideo0",
			NoFallback:  true,
			ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
		})
		if !errors.Is(err, waxtap.ErrNeedsPOToken) {
			t.Fatalf("err = %v, want ErrNeedsPOToken (exit 8) under --no-fallback", err)
		}
	})
}

// Read-only SABR resolution must not mint a delivery token.
func TestFacade_InfoResolvedSABRSkipsTokenMint(t *testing.T) {
	var gvsRequested bool
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/v1/player") {
			return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil // WEB -> SABR formats
		}
		return resp(http.StatusNotFound, nil), nil // sts discovery is best-effort
	})
	// Mints the player token (so extraction succeeds) but nothing for GVS.
	playerOnly := potoken.ProviderFunc(func(_ context.Context, req potoken.Request) (potoken.Response, error) {
		if req.Scope == potoken.ScopeGVS {
			gvsRequested = true
			return potoken.Response{}, nil
		}
		return potoken.Response{Token: "QUJDREVG"}, nil
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient:      &http.Client{Transport: rt},
		Client:          "web",
		POTokenProvider: playerOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.InfoResult(context.Background(), "dummyVideo0", waxtap.InfoResolved)
	if err != nil {
		t.Fatalf("InfoResolved on a SABR format must not require a GVS token: %v", err)
	}
	if info.Video == nil || len(info.Video.Formats) == 0 {
		t.Errorf("InfoResult.Video = %+v, want resolved metadata", info.Video)
	}
	if gvsRequested {
		t.Error("read-only resolution requested a GVS token; minting should be deferred to delivery")
	}
}

// TestFacade_StreamTokenMintGetsTheHandoffBudget: WaxSeal answers a video's
// stream token by playing the video, the work a context costs, so the mint a
// SABR stream is primed with runs under Timeouts.WebContext, not the resolve
// budget: a mint the resolve budget would cut finishes, and one past the
// handoff budget is cut.
func TestFacade_StreamTokenMintGetsTheHandoffBudget(t *testing.T) {
	initBytes, mediaBytes := []byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA")
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			return resp(http.StatusOK, fSabrHappyBody(initBytes, mediaBytes)), nil
		}
		return resp(http.StatusNotFound, nil), nil // sts discovery is best-effort
	})
	slowGVS := potoken.ProviderFunc(func(ctx context.Context, req potoken.Request) (potoken.Response, error) {
		if req.Scope == potoken.ScopeGVS {
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				return potoken.Response{}, ctx.Err()
			}
		}
		return potoken.Response{Token: "QUJDREVG"}, nil
	})
	download := func(t *testing.T, timeouts waxtap.Timeouts) ([]byte, error) {
		t.Helper()
		c, err := waxtap.New(waxtap.Options{
			HTTPClient:      &http.Client{Transport: rt},
			Client:          "web",
			POTokenProvider: slowGVS,
			Timeouts:        timeouts,
		})
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, err = c.Download(context.Background(), waxtap.Request{
			URL:         "dummyVideo0",
			NoFallback:  true,
			ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToWriter(&buf)},
		})
		return buf.Bytes(), err
	}

	t.Run("not the resolve budget", func(t *testing.T) {
		got, err := download(t, waxtap.Timeouts{Resolve: 50 * time.Millisecond, WebContext: 5 * time.Second})
		if err != nil {
			t.Fatalf("the stream-token mint must not be charged to the 50ms resolve budget: %v", err)
		}
		if want := append(append([]byte{}, initBytes...), mediaBytes...); !bytes.Equal(got, want) {
			t.Errorf("delivered = %q, want %q", got, want)
		}
	})
	t.Run("the handoff budget", func(t *testing.T) {
		_, err := download(t, waxtap.Timeouts{Resolve: 5 * time.Second, WebContext: 50 * time.Millisecond})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the 50ms handoff budget to cut the 200ms mint", err)
		}
	})
}

// TestFacade_ForcedWebCapReportsIncompleteWithoutWatchPageRetry verifies that a
// forced WEB client does not retry the equivalent WEB watch-page path.
func TestFacade_ForcedWebCapReportsIncompleteWithoutWatchPageRetry(t *testing.T) {
	capped := fSabrBody([]byte("INIT"), []byte("MEDIA"), 2) // declares 2 segs, sends 1
	// Signature discovery may also request /watch, so detect a redundant fallback
	// through its warning rather than the request count.
	watchHTML := []byte("<html><script>var ytInitialPlayerResponse = " + sabrPlayerJSONFor("watchpage") + ";</script></html>")

	var mu sync.Mutex
	rounds := map[string]int{}
	firstRound := func(c string) bool {
		mu.Lock()
		defer mu.Unlock()
		rounds[c]++
		return rounds[c] == 1
	}

	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			return resp(http.StatusOK, []byte(sabrPlayerJSONFor("web"))), nil // forced --client web
		case r.URL.Path == "/watch":
			return resp(http.StatusOK, watchHTML), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			// First round per client delivers a partial; later rounds deliver nothing,
			// so each SABR stream caps (incomplete) instead of looping forever.
			if firstRound(r.URL.Query().Get("c")) {
				return resp(http.StatusOK, capped), nil
			}
			return resp(http.StatusOK, nil), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:      &http.Client{Transport: rt},
		Client:          "web",
		POTokenProvider: fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	var incompleteWarned atomic.Bool
	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnIncompleteFallback {
					incompleteWarned.Store(true)
				}
			},
		},
	})
	if !errors.Is(derr, waxtap.ErrIncompleteStream) {
		t.Fatalf("err = %v, want ErrIncompleteStream (exit 7)", derr)
	}
	if errors.Is(derr, waxtap.ErrExtractionFailed) {
		t.Errorf("a capped forced-WEB stream must not report extraction-failed (exit 4): %v", derr)
	}
	if incompleteWarned.Load() {
		t.Error("forced WEB has no remaining clients, so no incomplete-fallback warning should fire")
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Error("no output file should remain when the forced WEB stream capped")
	}
}

// TestFacade_SessionAdoptionNonWebClientWarnsDowngrade verifies that session
// adoption reports delivery by a non-WEB client.
func TestFacade_SessionAdoptionNonWebClientWarnsDowngrade(t *testing.T) {
	happy := fSabrHappyBody([]byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA"))
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "28" { // ANDROID_VR delivers
				return resp(http.StatusOK, []byte(sabrPlayerJSONFor("android"))), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.RawQuery, "c=android"):
			return resp(http.StatusOK, happy), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	// Force a single non-WEB client while adopting a session.
	c, err := waxtap.New(waxtap.Options{
		HTTPClient: &http.Client{Transport: rt},
		Client:     "android_vr",
		Session:    &waxtap.POTokenSession{VisitorData: "CgtWSVNJVE9SXzAh"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var downgrade int
	out := filepath.Join(t.TempDir(), "track.webm")
	res, err := c.Download(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil &&
					e.Warning.Code == waxtap.WarnFallbackProfile && strings.Contains(e.Warning.Detail, "WEB audio") {
					downgrade++
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if res.Client != "ANDROID_VR" {
		t.Errorf("client = %q, want ANDROID_VR", res.Client)
	}
	if downgrade != 1 {
		t.Errorf("downgrade warning events = %d, want exactly 1", downgrade)
	}
	found := false
	for _, w := range res.Warnings {
		if w.Code == waxtap.WarnFallbackProfile && strings.Contains(w.Detail, "WEB audio") {
			found = true
		}
	}
	if !found {
		t.Error("downgrade warning missing from Result.Warnings (not visible in --json)")
	}
}

// TestFacade_ForcedWebEmbeddedUnavailablePreservesEmbedHint covers an actual
// embed restriction: a PO token is present, /player returns ERROR, and the error
// still carries the embed marker used by the CLI hint.
func TestFacade_ForcedWebEmbeddedUnavailablePreservesEmbedHint(t *testing.T) {
	watchHTML := []byte(`<html><script>var ytInitialPlayerResponse = {"playabilityStatus":{"status":"ERROR","reason":"Video unavailable"}};</script></html>`)
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil // web_embedded: ERROR
		case r.URL.Path == "/watch":
			return resp(http.StatusOK, watchHTML), nil // WEB fallback also unavailable
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}, Client: "web_embedded", POTokenProvider: fProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	})
	if !errors.Is(derr, waxtap.ErrVideoUnavailable) {
		t.Fatalf("err = %v, want ErrVideoUnavailable (exit 3)", derr)
	}
	// The CLI uses Embed to recommend switching to the WEB client.
	pe, ok := errors.AsType[*waxtap.PlayabilityError](derr)
	if !ok || !pe.Embed {
		t.Errorf("err = %v, want a PlayabilityError with Embed=true preserved", derr)
	}
}

// TestFacade_ForcedWebEmbeddedNoTokenNeedsPOToken covers forced web_embedded
// without a token provider. It should fail at token acquisition, matching forced
// WEB, rather than making a tokenless /player request and misclassifying the
// result as unavailable.
func TestFacade_ForcedWebEmbeddedNoTokenNeedsPOToken(t *testing.T) {
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}, Client: "web_embedded"})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		NoFallback:  true, // isolate the forced web_embedded slot from the watch-page fallback
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	})
	if !errors.Is(derr, waxtap.ErrNeedsPOToken) {
		t.Fatalf("err = %v, want ErrNeedsPOToken (exit 8)", derr)
	}
}

// TestFacade_InfoResultCarriesClient verifies the metadata client name.
func TestFacade_InfoResultCarriesClient(t *testing.T) {
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "28" { // ANDROID_VR leads the chain
				return resp(http.StatusOK, []byte(sabrPlayerJSONFor("android"))), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}})
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.InfoResult(context.Background(), "dummyVideo0", waxtap.InfoBasic)
	if err != nil {
		t.Fatal(err)
	}
	if info.Client != "ANDROID_VR" {
		t.Errorf("InfoResult.Client = %q, want ANDROID_VR", info.Client)
	}
	if info.Video == nil || info.Video.Title == "" {
		t.Errorf("InfoResult.Video = %+v, want populated metadata", info.Video)
	}
}

// TestFacade_InfoResultNoFallbackSkipsWatchPage verifies that WithNoFallback
// disables the watch-page extraction attempt on the read path. The default
// fetches the watch page (and succeeds via it); WithNoFallback does not.
func TestFacade_InfoResultNoFallbackSkipsWatchPage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		opts        []waxtap.ReadOption
		wantWatched bool
		wantErr     bool
	}{
		{"default falls back to the watch page", nil, true, false},
		{"no-fallback skips the watch page", []waxtap.ReadOption{waxtap.WithNoFallback()}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			watchHTML := []byte("<html><script>var ytInitialPlayerResponse = " + sabrPlayerJSONFor("watchpage") + ";</script></html>")
			var watched atomic.Bool
			rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/v1/player"):
					return resp(http.StatusOK, []byte(errorPlayerJSON)), nil // every configured client fails
				case r.URL.Path == "/watch":
					watched.Store(true)
					return resp(http.StatusOK, watchHTML), nil
				default:
					return resp(http.StatusNotFound, nil), nil
				}
			})
			// Force ANDROID_VR (a non-cipher client) so the only thing that fetches
			// the watch page is the fallback attempt, not WEB player-JS discovery.
			c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}, Client: "android_vr"})
			if err != nil {
				t.Fatal(err)
			}
			_, infoErr := c.InfoResult(context.Background(), "dummyVideo0", waxtap.InfoBasic, tc.opts...)
			if watched.Load() != tc.wantWatched {
				t.Errorf("watch-page fetched = %v, want %v", watched.Load(), tc.wantWatched)
			}
			if (infoErr != nil) != tc.wantErr {
				t.Errorf("InfoResult err = %v, wantErr %v", infoErr, tc.wantErr)
			}
		})
	}
}

// iosPlayerContext returns a SABR context served by the test transport.
func iosPlayerContext() potoken.PlayerContext {
	return potoken.PlayerContext{
		ServerAbrURL:    "https://r1.googlevideo.com/videoplayback?expire=9999999999", // no n, descramble is a no-op
		UstreamerConfig: "Q0FFU0FnZ0I=",
		VisitorData:     "CgtWSVNJVE9SXzAh",
		ClientVersion:   "2.20260606.02.00",
		Title:           "Forced iOS via WEB context", Author: "T", LengthSeconds: 1,
		ChannelID:   "UCdummy",
		Description: "desc",
		PublishDate: "2021-05-20",
		AudioFormats: []potoken.PlayerContextFormat{
			{Itag: 251, LMT: "1700000000000001", MimeType: `audio/webm; codecs="opus"`, Bitrate: 130000, AudioChannels: 2, AudioSampleRate: 48000, ContentLength: 27, ApproxDurationMs: 1000},
		},
	}
}

// TestFacade_ForcedIOSDeliversViaPlayerContext verifies that WEB player-context
// delivery takes precedence over the configured iOS client.
func TestFacade_ForcedIOSDeliversViaPlayerContext(t *testing.T) {
	initBytes, mediaBytes := []byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA")
	umpBody := fSabrHappyBody(initBytes, mediaBytes)
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/videoplayback") {
			return resp(http.StatusOK, umpBody), nil
		}
		return resp(http.StatusNotFound, nil), nil // /player is never called when web-context delivers
	})
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		return iosPlayerContext(), nil
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		Client:                "ios",
		PlayerContextProvider: pc,
		POTokenProvider:       fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "track.webm")
	res, err := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out), IncludeMetadata: true},
	})
	if err != nil {
		t.Fatalf("forced iOS + delivering player-context should stream via WEB_CONTEXT: %v", err)
	}
	if res.Client != "WEB_CONTEXT" {
		t.Errorf("Result.Client = %q, want WEB_CONTEXT (player-context should take precedence over iOS)", res.Client)
	}
	// The context's metadata reaches Result.Metadata as every other path's does.
	if res.Metadata == nil {
		t.Fatal("Result.Metadata = nil, want the context's metadata")
	}
	if res.Metadata.ChannelID != "UCdummy" || res.Metadata.Description != "desc" {
		t.Errorf("Metadata = %+v, want the context's channel and description", res.Metadata)
	}
	if res.Metadata.PublishDate.Year() != 2021 {
		t.Errorf("Metadata.PublishDate = %v, want the context's 2021 date", res.Metadata.PublishDate)
	}
	want := append(append([]byte{}, initBytes...), mediaBytes...)
	if got, _ := os.ReadFile(out); !bytes.Equal(got, want) {
		t.Errorf("file = %q, want %q", got, want)
	}
}

// TestFacade_WebContextPresentsTheContextUserAgent pins the identity on the
// wire. A context that states the browser it was minted on has the WEB requests
// under it present that navigator.userAgent, so the signed URL, the visitor id,
// the token, and the request all come from one browser; a context that states
// none presents WaxTap's own web identity, with ChromeMajor applied. SABR's
// debug log does not print the header, so the request is the only place to
// assert it.
func TestFacade_WebContextPresentsTheContextUserAgent(t *testing.T) {
	const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"
	const ownMajor = 151

	for _, tc := range []struct {
		name      string
		contextUA string
		want      string
	}{
		{"context identity", browserUA, browserUA},
		{"no context identity", "", "Chrome/" + fmt.Sprint(ownMajor)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initBytes, mediaBytes := []byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA")
			umpBody := fSabrHappyBody(initBytes, mediaBytes)
			var mu sync.Mutex
			var agents []string
			rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "/videoplayback") {
					mu.Lock()
					agents = append(agents, r.Header.Get("User-Agent"))
					mu.Unlock()
					return resp(http.StatusOK, umpBody), nil
				}
				return resp(http.StatusNotFound, nil), nil
			})
			ctxt := iosPlayerContext()
			ctxt.UserAgent = tc.contextUA
			c, err := waxtap.New(waxtap.Options{
				HTTPClient:  &http.Client{Transport: rt},
				ChromeMajor: ownMajor,
				PlayerContextProvider: potoken.PlayerContextProviderFunc(
					func(context.Context, string) (potoken.PlayerContext, error) { return ctxt, nil },
				),
				POTokenProvider: fProvider{},
			})
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			res, err := c.Download(context.Background(), waxtap.Request{
				URL:         "dummyVideo0",
				ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToWriter(&buf)},
			})
			if err != nil {
				t.Fatalf("download: %v", err)
			}
			if res.Client != "WEB_CONTEXT" {
				t.Fatalf("Result.Client = %q, want WEB_CONTEXT", res.Client)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(agents) == 0 {
				t.Fatal("no SABR request reached the origin")
			}
			for _, got := range agents {
				if !strings.Contains(got, tc.want) {
					t.Errorf("SABR User-Agent = %q, want it to carry %q", got, tc.want)
				}
			}
			if tc.contextUA == "" && strings.Contains(agents[0], browserUA) {
				t.Errorf("SABR User-Agent = %q, want WaxTap's own identity: the context stated none", agents[0])
			}
		})
	}
}

// TestFacade_WebContextStreamsWithTheContextToken: a context that carries its
// stream token delivers over WEB_CONTEXT with that token even when the token
// provider mints nothing, because the provider is not asked.
func TestFacade_WebContextStreamsWithTheContextToken(t *testing.T) {
	initBytes, mediaBytes := []byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA")
	umpBody := fSabrHappyBody(initBytes, mediaBytes)
	var mu sync.Mutex
	var bodies [][]byte
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/videoplayback") {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, b)
			mu.Unlock()
			return resp(http.StatusOK, umpBody), nil
		}
		return resp(http.StatusNotFound, nil), nil
	})
	ctxt := iosPlayerContext()
	ctxt.POToken = "Q1RYVE9L" // base64 of CTXTOK
	var asked atomic.Int32
	deadPO := potoken.ProviderFunc(func(context.Context, potoken.Request) (potoken.Response, error) {
		asked.Add(1)
		return potoken.Response{}, nil // mints nothing usable
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient: &http.Client{Transport: rt},
		PlayerContextProvider: potoken.PlayerContextProviderFunc(
			func(context.Context, string) (potoken.PlayerContext, error) { return ctxt, nil },
		),
		POTokenProvider: deadPO,
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	res, err := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		NoFallback:  true,
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToWriter(&buf)},
	})
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if res.Client != "WEB_CONTEXT" {
		t.Errorf("Result.Client = %q, want WEB_CONTEXT", res.Client)
	}
	if want := append(append([]byte{}, initBytes...), mediaBytes...); !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("delivered = %q, want %q", buf.Bytes(), want)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("token provider asked %d times, want 0", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("no SABR request reached the origin")
	}
	for i, b := range bodies {
		if got := fSabrRequestToken(t, b); got != "CTXTOK" {
			t.Errorf("SABR request %d token = %q, want the context's CTXTOK", i, got)
		}
	}
}

// TestFacade_ForcedIOSPlayerContextFailureFallsThroughToIOSChain verifies that a
// failed player-context falls through to the configured iOS client.
func TestFacade_ForcedIOSPlayerContextFailureFallsThroughToIOSChain(t *testing.T) {
	var attemptedIOS bool
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/v1/player") || strings.Contains(r.URL.Path, "/videoplayback") {
			attemptedIOS = true // the forced iOS chain was attempted
		}
		return resp(http.StatusNotFound, nil), nil
	})
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		return potoken.PlayerContext{}, errors.New("player-context unavailable")
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		Client:                "ios",
		PlayerContextProvider: pc,
		POTokenProvider:       fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	})
	if derr == nil {
		t.Fatal("want an error from the failed iOS extraction, got nil")
	}
	if !attemptedIOS {
		t.Error("the forced iOS chain should be attempted after the player-context fails")
	}
}

// TestFacade_WebContextCapRetriesOnceThenSucceeds covers a capped WEB_CONTEXT
// stream that succeeds after one fresh /player-context. The retry should commit
// the complete delivery, call the provider exactly twice, and emit one
// WarnWebContextRetry.
func TestFacade_WebContextCapRetriesOnceThenSucceeds(t *testing.T) {
	init, media := []byte("INIT"), []byte("MEDIA")
	capped := fSabrBody(init, media, 2)  // declares 2 segs, sends 1, then caps
	happy := fSabrHappyBody(init, media) // 1 of 1, complete

	var mu sync.Mutex
	gen, vpInGen, providerCalls := 0, 0, 0
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		mu.Lock()
		gen++
		vpInGen = 0
		providerCalls++
		mu.Unlock()
		return iosPlayerContext(), nil
	})
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "/videoplayback") {
			return resp(http.StatusNotFound, nil), nil // web-context delivers without /player
		}
		mu.Lock()
		g, round := gen, vpInGen+1
		vpInGen = round
		mu.Unlock()
		switch {
		case g >= 2:
			return resp(http.StatusOK, happy), nil // the fresh retry delivers fully
		case round == 1:
			return resp(http.StatusOK, capped), nil // first attempt sends 1 of 2
		default:
			return resp(http.StatusOK, nil), nil // later rounds deliver nothing, then cap
		}
	})

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		PlayerContextProvider: pc,
		POTokenProvider:       fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	var retries atomic.Int32
	out := filepath.Join(t.TempDir(), "track.webm")
	res, derr := c.Download(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnWebContextRetry {
					retries.Add(1)
				}
			},
		},
	})
	if derr != nil {
		t.Fatalf("a one-shot retry should deliver the full stream: %v", derr)
	}
	if res.Client != "WEB_CONTEXT" {
		t.Errorf("Result.Client = %q, want WEB_CONTEXT", res.Client)
	}
	if got := retries.Load(); got != 1 {
		t.Errorf("WarnWebContextRetry events = %d, want exactly 1", got)
	}
	inResult := 0
	for _, w := range res.Warnings {
		if w.Code == waxtap.WarnWebContextRetry {
			inResult++
		}
	}
	if inResult != 1 {
		t.Errorf("Result.Warnings web-context-retry = %d, want exactly 1 (visible in --json)", inResult)
	}
	mu.Lock()
	calls := providerCalls
	mu.Unlock()
	if calls != 2 {
		t.Errorf("player-context fetches = %d, want exactly 2 (initial + one retry)", calls)
	}
	want := append(append([]byte{}, init...), media...)
	if got, _ := os.ReadFile(out); !bytes.Equal(got, want) {
		t.Errorf("file = %q, want %q", got, want)
	}
}

// TestFacade_WebContextCapRetryHonoredUnderNoFallback verifies the retry fires even
// under --no-fallback (it re-runs the same WEB attempt, not a client switch) and is
// bounded to one retry before the cap is reported as ErrIncompleteStream.
func TestFacade_WebContextCapRetryHonoredUnderNoFallback(t *testing.T) {
	init, media := []byte("INIT"), []byte("MEDIA")
	capped := fSabrBody(init, media, 2)

	var mu sync.Mutex
	vpInGen, providerCalls := 0, 0
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		mu.Lock()
		vpInGen = 0
		providerCalls++
		mu.Unlock()
		return iosPlayerContext(), nil
	})
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "/videoplayback") {
			return resp(http.StatusNotFound, nil), nil
		}
		mu.Lock()
		round := vpInGen + 1
		vpInGen = round
		mu.Unlock()
		if round == 1 {
			return resp(http.StatusOK, capped), nil
		}
		return resp(http.StatusOK, nil), nil // every attempt caps
	})

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		PlayerContextProvider: pc,
		POTokenProvider:       fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	var retries atomic.Int32
	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL:        "dummyVideo0",
		NoFallback: true,
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnWebContextRetry {
					retries.Add(1)
				}
			},
		},
	})
	if !errors.Is(derr, waxtap.ErrIncompleteStream) {
		t.Fatalf("err = %v, want ErrIncompleteStream after the bounded retry", derr)
	}
	if got := retries.Load(); got != 1 {
		t.Errorf("WarnWebContextRetry events = %d, want exactly 1 (bounded)", got)
	}
	mu.Lock()
	calls := providerCalls
	mu.Unlock()
	if calls != 2 {
		t.Errorf("player-context fetches = %d, want exactly 2 (initial + one retry, no client switch)", calls)
	}
}

func TestFacade_CreatesMissingOutputDir(t *testing.T) {
	happy := fSabrHappyBody([]byte("INIT"), []byte("MEDIA"))
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "1" { // WEB wins (has a token)
				return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			return resp(http.StatusOK, happy), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}, POTokenProvider: fProvider{}})
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "new", "sub", "track.webm")
	if _, err := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	}); err != nil {
		t.Fatalf("download into a missing nested dir should create it: %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Errorf("output file not written to the created dir: %v", err)
	}
}

// TestFacade_WebContextCapRetryFailurePreservesIncomplete covers a first
// WEB_CONTEXT attempt that caps before the retry can establish a fresh context.
// The original cap should remain the reported cause instead of being replaced by
// the retry's lower-rank setup error.
func TestFacade_WebContextCapRetryFailurePreservesIncomplete(t *testing.T) {
	init, media := []byte("INIT"), []byte("MEDIA")
	capped := fSabrBody(init, media, 2)

	var mu sync.Mutex
	vpInGen, providerCalls := 0, 0
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		mu.Lock()
		providerCalls++
		n := providerCalls
		vpInGen = 0
		mu.Unlock()
		if n >= 2 {
			return potoken.PlayerContext{}, errors.New("fresh context fetch failed") // retry can't re-establish
		}
		return iosPlayerContext(), nil
	})
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "/videoplayback") {
			return resp(http.StatusNotFound, nil), nil
		}
		mu.Lock()
		round := vpInGen + 1
		vpInGen = round
		mu.Unlock()
		if round == 1 {
			return resp(http.StatusOK, capped), nil
		}
		return resp(http.StatusOK, nil), nil
	})

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		PlayerContextProvider: pc,
		POTokenProvider:       fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		NoFallback:  true,
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	})
	if !errors.Is(derr, waxtap.ErrIncompleteStream) {
		t.Fatalf("err = %v, want ErrIncompleteStream preserved from the first cap", derr)
	}
	mu.Lock()
	calls := providerCalls
	mu.Unlock()
	if calls != 2 {
		t.Errorf("player-context fetches = %d, want exactly 2 (initial + one retry)", calls)
	}
}

// TestFacade_SponsorBlockFailFastBeforeDownload verifies that the fail policy
// checks SponsorBlock before downloading media. An outage should stop the request
// before any /videoplayback request or staged output.
func TestFacade_SponsorBlockFailFastBeforeDownload(t *testing.T) {
	happy := fSabrHappyBody([]byte("INIT"), []byte("MEDIA"))
	var videoplaybacks atomic.Int32
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "skipSegments"):
			return resp(http.StatusInternalServerError, []byte("boom")), nil // SponsorBlock is down
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			return resp(http.StatusOK, []byte(sabrPlayerJSONFor("android"))), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			videoplaybacks.Add(1)
			return resp(http.StatusOK, happy), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:   &http.Client{Transport: rt},
		SponsorBlock: waxtap.SponsorBlockOptions{BaseURL: "http://sb.test"},
	})
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Cut: &waxtap.CutSpec{
				SponsorBlock: []waxtap.Category{waxtap.CategoryMusicOffTopic},
				OnError:      waxtap.FailDownload,
			},
			Output: waxtap.ToFile(out),
		},
	})
	if derr == nil {
		t.Fatal("a SponsorBlock outage under the fail policy must fail the request")
	}
	if !strings.Contains(derr.Error(), "SponsorBlock") {
		t.Errorf("err = %v, want it to name the SponsorBlock fetch failure", derr)
	}
	if n := videoplaybacks.Load(); n != 0 {
		t.Errorf("/videoplayback requests = %d, want 0 (fail before the download stage)", n)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("output exists (stat err = %v), want nothing staged after a fail-fast", err)
	}
}

func TestFacade_StreamReadReportsIncompleteCap(t *testing.T) {
	capped := fSabrBody([]byte("INIT"), []byte("MEDIA"), 2) // declares 2 segs, sends 1
	var rounds atomic.Int32
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "1" { // WEB wins (has a token)
				return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			if rounds.Add(1) == 1 {
				return resp(http.StatusOK, capped), nil
			}
			return resp(http.StatusOK, nil), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	c, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: rt}, POTokenProvider: fProvider{}})
	if err != nil {
		t.Fatal(err)
	}

	rc, _, err := c.Stream(context.Background(), waxtap.Request{URL: "dummyVideo0"})
	if err != nil {
		t.Fatalf("Stream open: %v", err)
	}
	defer rc.Close()
	if _, readErr := io.ReadAll(rc); !errors.Is(readErr, waxtap.ErrIncompleteStream) {
		t.Fatalf("read err = %v, want ErrIncompleteStream on a mid-read cap", readErr)
	}
}

// A reader the caller closes before EOF still ends in StageDone: abandoning a
// stream is the caller's decision, not a failure. The terminal event carries
// what was taken and what was there, so a partial read is legible as one.
func TestFacade_StreamCloseBeforeEOFIsDone(t *testing.T) {
	body := bytes.Repeat([]byte("A"), 300_000)
	umpBody := fSabrHappyBody([]byte("INIT"), body)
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

	var mu sync.Mutex
	var terminal waxtap.Event
	rc, info, err := c.Stream(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Events: func(e waxtap.Event) {
			if e.Stage == waxtap.StageDone || e.Stage == waxtap.StageFailed {
				mu.Lock()
				terminal = e
				mu.Unlock()
			}
		}},
	})
	if err != nil {
		t.Fatalf("Stream open: %v", err)
	}
	// io.Copy, not ReadFull: a reader that embedded *os.File would promote its
	// WriteTo, and io.Copy would take that path instead of the Read that does
	// the counting, leaving the terminal event at zero bytes.
	const take = 64 << 10
	if _, rerr := io.Copy(io.Discard, io.LimitReader(rc, take)); rerr != nil {
		t.Fatalf("read %d bytes: %v", take, rerr)
	}
	if cerr := rc.Close(); cerr != nil {
		t.Fatalf("close: %v", cerr)
	}

	mu.Lock()
	got := terminal
	mu.Unlock()
	if got.Stage != waxtap.StageDone {
		t.Fatalf("terminal stage = %v, want StageDone: closing early is the caller's choice", got.Stage)
	}
	if got.Bytes != take {
		t.Errorf("terminal Bytes = %d, want %d (what the caller took)", got.Bytes, take)
	}
	if got.Total != info.ContentLength || got.Total == 0 {
		t.Errorf("terminal Total = %d, want the content length %d", got.Total, info.ContentLength)
	}
}

// The same contract on the processed path, whose reader wraps a temp file.
// It is the one that could regress: *os.File carries WriteTo, so a reader
// embedding one promotes it and io.Copy never calls the Read that counts.
func TestFacade_StreamProcessedCopyCountsItsBytes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	wav := filepath.Join(dir, "src.wav")
	if err := os.WriteFile(wav, mediatest.SineWAV(4, 2), 0o644); err != nil {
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

	var mu sync.Mutex
	var terminal waxtap.Event
	// A cut forces the processed path, so the reader is the temp-file one.
	rc, info, err := c.Stream(ctx, waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Cut: &waxtap.CutSpec{Ranges: []waxtap.TimeRange{{Start: time.Second, End: 2 * time.Second}}},
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageDone || e.Stage == waxtap.StageFailed {
					mu.Lock()
					terminal = e
					mu.Unlock()
				}
			},
		},
	})
	if err != nil {
		t.Fatalf("Stream open: %v", err)
	}
	// Straight from the reader, with nothing wrapping it: a LimitReader would
	// mask the very promotion this is here to catch, since it implements no
	// WriteTo of its own.
	n, rerr := io.Copy(io.Discard, rc)
	if rerr != nil {
		t.Fatalf("copy: %v", rerr)
	}
	if cerr := rc.Close(); cerr != nil {
		t.Fatalf("close: %v", cerr)
	}

	mu.Lock()
	got := terminal
	mu.Unlock()
	if got.Stage != waxtap.StageDone {
		t.Fatalf("terminal stage = %v, want StageDone", got.Stage)
	}
	if got.Bytes != n || got.Bytes == 0 {
		t.Errorf("terminal Bytes = %d, want the %d io.Copy moved: the copy must go through the counting Read", got.Bytes, n)
	}
	if got.Total != info.ContentLength || got.Total == 0 {
		t.Errorf("terminal Total = %d, want the content length %d", got.Total, info.ContentLength)
	}
}

// fSabrRequestToken reads the PO token a SABR request body carries:
// streamer_context (19) po_token (2), empty when it sent none.
func fSabrRequestToken(t *testing.T, body []byte) string {
	t.Helper()
	return string(fProtoBytes(t, fProtoBytes(t, body, 19), 2))
}

// fProtoBytes returns the first length-delimited field num at one message
// level, or nil when it is absent.
func fProtoBytes(t *testing.T, b []byte, num protowire.Number) []byte {
	t.Helper()
	for len(b) > 0 {
		n, typ, l := protowire.ConsumeTag(b)
		if l < 0 {
			t.Fatalf("bad protobuf tag: %v", protowire.ParseError(l))
		}
		b = b[l:]
		if typ == protowire.BytesType {
			v, vl := protowire.ConsumeBytes(b)
			if vl < 0 {
				t.Fatalf("bad protobuf field %d: %v", n, protowire.ParseError(vl))
			}
			if n == num {
				return v
			}
			b = b[vl:]
			continue
		}
		if l = protowire.ConsumeFieldValue(n, typ, b); l < 0 {
			t.Fatalf("bad protobuf field %d: %v", n, protowire.ParseError(l))
		}
		b = b[l:]
	}
	return nil
}

// Test-only HTTP and UMP helpers.

type roundTripFn func(*http.Request) (*http.Response, error)

func (f roundTripFn) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func resp(status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Body:       readCloser(body),
		Header:     make(http.Header),
	}
}

func readCloser(b []byte) *bodyReader { return &bodyReader{Reader: bytes.NewReader(b)} }

type bodyReader struct{ *bytes.Reader }

func (bodyReader) Close() error { return nil }

// fUmpVarint encodes a UMP variable-length integer, the inverse of the reader's
// readVarint: the prefix's leading 1 bits give the total length, its trailing
// (8-size) bits hold the value's low bits, and each following byte stacks above
// them. The 5-byte form ignores the prefix's low bits and carries a little-endian
// uint32.
//
// Every branch past the first is exercised only by payloads of 128 bytes or more,
// which the placeholder fixtures never reach; a test serving real audio does.
func fUmpVarint(v uint64) []byte {
	switch {
	case v < 1<<7:
		return []byte{byte(v)}
	case v < 1<<14: // 6 prefix bits + 8
		return []byte{0x80 | byte(v&0x3F), byte(v >> 6)}
	case v < 1<<21: // 5 prefix bits + 16
		return []byte{0xC0 | byte(v&0x1F), byte(v >> 5), byte(v >> 13)}
	case v < 1<<28: // 4 prefix bits + 24
		return []byte{0xE0 | byte(v&0x0F), byte(v >> 4), byte(v >> 12), byte(v >> 20)}
	default:
		b := []byte{0xF0, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(b[1:], uint32(v))
		return b
	}
}

func fUmpFrame(partType int, payload []byte) []byte {
	b := fUmpVarint(uint64(partType))
	b = append(b, fUmpVarint(uint64(len(payload)))...)
	return append(b, payload...)
}

// fSabrHappyBody builds a one-round response containing an init segment and one
// media segment, declaring exactly one segment so the stream completes.
func fSabrHappyBody(initBytes, mediaBytes []byte) []byte {
	return fSabrBody(initBytes, mediaBytes, 1)
}

// fSabrBody builds a one-round response with an init segment and media segment 1,
// declaring endSeg as the final segment number. endSeg > 1 leaves later segments
// undelivered, so the stream stalls and reports an incomplete delivery.
func fSabrBody(initBytes, mediaBytes []byte, endSeg uint64) []byte {
	return fSabrConcat(fSabrInitSeg(1, initBytes), fSabrMediaSeg(2, 1, mediaBytes), fSabrFormatInit(endSeg))
}

// fSabrConcat joins byte slices, UMP parts or output, into one.
func fSabrConcat(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

// fSabrMediaHeader encodes a MediaHeader: header_id (1), is_init_seg (8),
// sequence_number (9).
func fSabrMediaHeader(id uint64, isInit bool, seq uint64) []byte {
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.VarintType)
	b = protowire.AppendVarint(b, id)
	if isInit {
		b = protowire.AppendTag(b, 8, protowire.VarintType)
		b = protowire.AppendVarint(b, 1)
	}
	if seq != 0 {
		b = protowire.AppendTag(b, 9, protowire.VarintType)
		b = protowire.AppendVarint(b, seq)
	}
	return b
}

// fSabrInitSeg builds a whole init segment: header, bytes, and the MEDIA_END
// (22) that closes it, as the server sends one.
func fSabrInitSeg(id uint64, data []byte) []byte {
	return fSabrConcat(
		fUmpFrame(20, fSabrMediaHeader(id, true, 0)),
		fUmpFrame(21, append(fUmpVarint(id), data...)),
		fUmpFrame(22, fUmpVarint(id)),
	)
}

// fSabrMediaSeg builds a whole media segment, closed by MEDIA_END.
func fSabrMediaSeg(id, seq uint64, data []byte) []byte {
	return fSabrConcat(
		fUmpFrame(20, fSabrMediaHeader(id, false, seq)),
		fUmpFrame(21, append(fUmpVarint(id), data...)),
		fUmpFrame(22, fUmpVarint(id)),
	)
}

// fSabrFormatInit builds the FORMAT_INITIALIZATION_METADATA (42) declaring
// endSeg as the last segment.
func fSabrFormatInit(endSeg uint64) []byte {
	return fUmpFrame(42, protowire.AppendVarint(protowire.AppendTag(nil, 4, protowire.VarintType), endSeg))
}

// sabrAudioFmt251 is the baseline opus itag-251 SABR audio format.
const sabrAudioFmt251 = `{"itag": 251, "mimeType": "audio/webm; codecs=\"opus\"", "bitrate": 130000,
       "contentLength": "27", "audioQuality": "AUDIO_QUALITY_MEDIUM", "lastModified": "1700000000000001"}`

// sabrAudioFmt999 is ranked above sabrAudioFmt251 without an itag pin.
const sabrAudioFmt999 = `{"itag": 999, "mimeType": "audio/webm; codecs=\"opus\"", "bitrate": 256000,
       "contentLength": "27", "audioQuality": "AUDIO_QUALITY_HIGH", "lastModified": "1700000000000002"}`

// sabrPlayerJSONFor builds a response that offers only itag 251.
func sabrPlayerJSONFor(client string) string {
	return sabrPlayerJSONForFmts(client, sabrAudioFmt251)
}

// sabrPlayerJSONForFmts builds a SABR response with an explicit format list.
func sabrPlayerJSONForFmts(client, formats string) string {
	return fmt.Sprintf(`{
  "playabilityStatus": {"status": "OK"},
  "streamingData": {
    "expiresInSeconds": "21540",
    "serverAbrStreamingUrl": "https://r1.googlevideo.com/videoplayback?expire=9999999999&c=%s",
    "adaptiveFormats": [%s]
  },
  "playerConfig": {"mediaCommonConfig": {"mediaUstreamerRequestConfig": {"videoPlaybackUstreamerConfig": "Q0FFU0FnZ0I="}}},
  "videoDetails": {"videoId": "dummyVideo0", "title": "Fallback", "lengthSeconds": "1", "author": "T"}
}`, client, formats)
}

// reportingContextProvider supplies attested contexts stamped with a session
// generation and records the session reports it receives, like a WaxSeal
// sidecar's /player-context + /report pair. vpRound counts /videoplayback
// requests within the current context so the fake transport can cap each one.
type reportingContextProvider struct {
	mu      sync.Mutex
	gen     uint64
	calls   int
	vpRound int
	reports []potoken.SessionInvalidation
}

func (p *reportingContextProvider) ProvidePlayerContext(context.Context, string) (potoken.PlayerContext, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.vpRound = 0
	pc := iosPlayerContext()
	pc.Generation = p.gen
	return pc, nil
}

func (p *reportingContextProvider) InvalidateSession(_ context.Context, inv potoken.SessionInvalidation) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reports = append(p.reports, inv)
	return nil
}

// nextRound advances and returns the /videoplayback round within the current
// context.
func (p *reportingContextProvider) nextRound() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.vpRound++
	return p.vpRound
}

func (p *reportingContextProvider) snapshot() (calls int, reports []potoken.SessionInvalidation) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, append([]potoken.SessionInvalidation(nil), p.reports...)
}

// cappedContextTransport serves capped web-context streams (no c= marker on the
// context URL) and a complete ANDROID_VR chain fallback (c=android).
func cappedContextTransport(p *reportingContextProvider, capped, happy []byte) roundTripFn {
	return func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "28" { // ANDROID_VR delivers fully
				return resp(http.StatusOK, []byte(sabrPlayerJSONFor("android"))), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.RawQuery, "c=android"):
			return resp(http.StatusOK, happy), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			// The attested context's URL carries no c= marker. Every context caps:
			// one partial round, then nothing.
			if p.nextRound() == 1 {
				return resp(http.StatusOK, capped), nil
			}
			return resp(http.StatusOK, nil), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	}
}

// TestFacade_WebContextSecondCapReportsSession is the SABR delivery-cap escape:
// when the fresh-context retry caps too, the session behind the provider is
// reported for replacement and the download completes through the fallback
// chain.
func TestFacade_WebContextSecondCapReportsSession(t *testing.T) {
	init, media := []byte("INIT"), []byte("MEDIA")
	p := &reportingContextProvider{gen: 7}

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: cappedContextTransport(p, fSabrBody(init, media, 2), fSabrHappyBody(init, media))},
		PlayerContextProvider: p,
		POTokenProvider:       fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "track.webm")
	res, derr := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	})
	if derr != nil {
		t.Fatalf("download should complete through the fallback chain: %v", derr)
	}
	if res.Client != "ANDROID_VR" {
		t.Errorf("Result.Client = %q, want ANDROID_VR", res.Client)
	}
	want := append(append([]byte{}, init...), media...)
	if got, _ := os.ReadFile(out); !bytes.Equal(got, want) {
		t.Errorf("file = %q, want %q", got, want)
	}

	calls, reports := p.snapshot()
	if calls != 2 {
		t.Errorf("player-context fetches = %d, want 2 (initial + one retry)", calls)
	}
	if len(reports) != 1 {
		t.Fatalf("session reports = %d, want 1 (only the second cap reports)", len(reports))
	}
	if got := reports[0]; got.Generation != 7 || got.VideoID != "dummyVideo0" || got.Reason != "stream-capped" {
		t.Errorf("report = %+v, want generation 7 for dummyVideo0 with reason stream-capped", got)
	}

	var fallbackDetail string
	for _, w := range res.Warnings {
		if w.Code == waxtap.WarnWebContextFallback {
			fallbackDetail = w.Detail
		}
	}
	if !strings.Contains(fallbackDetail, "reported to the provider") {
		t.Errorf("WarnWebContextFallback detail = %q, want it to mention the session report", fallbackDetail)
	}
}

// TestFacade_WebContextSecondCapReportsUnderNoFallback pins that the report
// fires before the --no-fallback stop: the download still fails, but the
// session is retired for the next one.
func TestFacade_WebContextSecondCapReportsUnderNoFallback(t *testing.T) {
	init, media := []byte("INIT"), []byte("MEDIA")
	p := &reportingContextProvider{gen: 7}

	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: cappedContextTransport(p, fSabrBody(init, media, 2), fSabrHappyBody(init, media))},
		PlayerContextProvider: p,
		POTokenProvider:       fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		NoFallback:  true,
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	})
	if !errors.Is(derr, waxtap.ErrIncompleteStream) {
		t.Fatalf("err = %v, want ErrIncompleteStream under --no-fallback", derr)
	}
	_, reports := p.snapshot()
	if len(reports) != 1 {
		t.Fatalf("session reports = %d, want 1 (the report must precede the no-fallback stop)", len(reports))
	}
	if reports[0].Generation != 7 {
		t.Errorf("reported generation = %d, want 7", reports[0].Generation)
	}
}

// TestFacade_WebContextVerdictIsNotAnEndpointFailure covers a sidecar relaying
// the video's own playability verdict: it is the returned error, it arms no
// cooldown, and it is not reported as an unexpected endpoint response.
func TestFacade_WebContextVerdictIsNotAnEndpointFailure(t *testing.T) {
	verdict := &waxtap.SidecarResponseError{
		Label: "player-context server", Endpoint: "http://127.0.0.1:4416/player-context",
		StatusCode: 422, Code: waxtap.SidecarCodeVideoUnavailable, Details: "ERROR",
		Reason: "video unplayable: Video unavailable",
	}
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/v1/player") {
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil // every client unavailable
		}
		return resp(http.StatusNotFound, nil), nil
	})
	var calls atomic.Int64
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		calls.Add(1)
		return potoken.PlayerContext{}, verdict
	})
	newClient := func(t *testing.T) *waxtap.Client {
		t.Helper()
		c, err := waxtap.New(waxtap.Options{
			HTTPClient:            &http.Client{Transport: rt},
			POTokenProvider:       fProvider{},
			PlayerContextProvider: pc,
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	c := newClient(t)
	var warnings int
	download := func(noFallback bool) error {
		out := filepath.Join(t.TempDir(), "track.webm")
		_, err := c.Download(context.Background(), waxtap.Request{
			URL:        "dummyVideo0",
			NoFallback: noFallback,
			ProcessSpec: waxtap.ProcessSpec{
				Output: waxtap.ToFile(out),
				Events: func(e waxtap.Event) {
					if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnWebContextFallback {
						warnings++
					}
				},
			},
		})
		return err
	}

	err := download(false)
	if !errors.Is(err, waxtap.ErrVideoUnavailable) {
		t.Fatalf("download error = %v, want the relayed verdict", err)
	}
	if warnings != 0 {
		t.Errorf("web-context warnings = %d, want none: a verdict is not an unexpected response", warnings)
	}
	// The cooldown was not armed, so the next item in a batch still asks.
	if err := download(false); !errors.Is(err, waxtap.ErrVideoUnavailable) {
		t.Fatalf("second download error = %v, want the relayed verdict", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("player-context calls = %d, want 2 (no cooldown armed)", got)
	}

	err = download(true)
	sre, ok := errors.AsType[*waxtap.SidecarResponseError](err)
	if !ok || sre.Code != waxtap.SidecarCodeVideoUnavailable {
		t.Errorf("--no-fallback error = %v, want the sidecar error itself", err)
	}
	if !errors.Is(err, waxtap.ErrVideoUnavailable) {
		t.Errorf("--no-fallback error = %v, want the verdict", err)
	}
}

// TestFacade_WebContextVerdictStillWarnsWhenAnotherClientDelivers pins the other
// half: after a verdict the native chain delivering is exactly what the fallback
// warning should report.
func TestFacade_WebContextVerdictStillWarnsWhenAnotherClientDelivers(t *testing.T) {
	initBytes, mediaBytes := []byte("INIT-SEG-"), []byte("MEDIA-SEGMENT-1-DATA")
	umpBody := fSabrHappyBody(initBytes, mediaBytes)
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			// Every native client delivers; only the built-in WEB one does not.
			if r.Header.Get("X-Youtube-Client-Name") == "1" {
				return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
			}
			return resp(http.StatusOK, []byte(sabrPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			return resp(http.StatusOK, umpBody), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		return potoken.PlayerContext{}, &waxtap.SidecarResponseError{
			Label: "player-context server", Endpoint: "http://127.0.0.1:4416/player-context",
			StatusCode: 422, Code: waxtap.SidecarCodeVideoUnavailable, Details: "ERROR",
			Reason: "video unplayable: Video unavailable",
		}
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		POTokenProvider:       fProvider{},
		PlayerContextProvider: pc,
	})
	if err != nil {
		t.Fatal(err)
	}
	var details []string
	out := filepath.Join(t.TempDir(), "track.webm")
	res, derr := c.Download(context.Background(), waxtap.Request{
		URL: "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{
			Output: waxtap.ToFile(out),
			Events: func(e waxtap.Event) {
				if e.Stage == waxtap.StageWarning && e.Warning != nil && e.Warning.Code == waxtap.WarnWebContextFallback {
					details = append(details, e.Warning.Detail)
				}
			},
		},
	})
	if derr != nil {
		t.Fatalf("download: %v", derr)
	}
	if len(details) != 1 {
		t.Fatalf("web-context warnings = %v, want exactly one", details)
	}
	if !strings.Contains(details[0], "did not deliver") || !strings.Contains(details[0], res.Client) {
		t.Errorf("warning detail = %q, want it to name the delivering client %q", details[0], res.Client)
	}
}

// TestFacade_DeliveredStreamDisprovesRelayedVerdict is the end-to-end shape of
// the precedence rule: the sidecar relays a bot check as a per-video verdict
// while a native client reaches the stream and ends short. Reporting the verdict
// would call a video that demonstrably streams unavailable, which is skip-class
// and tells the user to stop retrying; the incomplete delivery is the honest
// answer and is retryable.
func TestFacade_DeliveredStreamDisprovesRelayedVerdict(t *testing.T) {
	capped := fSabrBody([]byte("INIT"), []byte("MEDIA"), 2) // declares 2 segments, sends 1

	var mu sync.Mutex
	rounds := map[string]int{}
	firstRound := func(c string) bool {
		mu.Lock()
		defer mu.Unlock()
		rounds[c]++
		return rounds[c] == 1
	}

	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			if r.Header.Get("X-Youtube-Client-Name") == "28" { // ANDROID_VR, token-free
				return resp(http.StatusOK, []byte(sabrPlayerJSONFor("android"))), nil
			}
			return resp(http.StatusOK, []byte(errorPlayerJSON)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			// First round per client delivers a partial; later rounds deliver
			// nothing, so the stream caps instead of looping forever.
			if firstRound(r.URL.Query().Get("c")) {
				return resp(http.StatusOK, capped), nil
			}
			return resp(http.StatusOK, nil), nil
		default:
			return resp(http.StatusNotFound, nil), nil
		}
	})
	pc := potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
		return potoken.PlayerContext{}, &waxtap.SidecarResponseError{
			Label: "player-context server", Endpoint: "http://127.0.0.1:4416/player-context",
			StatusCode: 422, Code: waxtap.SidecarCodeVideoUnavailable, Details: "LOGIN_REQUIRED",
			Reason: "video unplayable: Sign in to confirm you're not a bot",
		}
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient:            &http.Client{Transport: rt},
		PlayerContextProvider: pc,
		POTokenProvider:       fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "track.webm")
	_, derr := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	})
	if derr == nil {
		t.Fatal("a short delivery should fail")
	}
	if !errors.Is(derr, waxtap.ErrIncompleteStream) {
		t.Errorf("err = %v, want ErrIncompleteStream: a client streamed bytes from this video", derr)
	}
	if errors.Is(derr, waxtap.ErrLoginRequired) || errors.Is(derr, waxtap.ErrVideoUnavailable) {
		t.Errorf("err = %v, want the relayed verdict disproved by the delivery", derr)
	}
	// The verdict is still on the record for diagnosis.
	if !strings.Contains(derr.Error(), "not a bot") {
		t.Errorf("err = %v, want the demoted verdict kept in the per-attempt detail", derr)
	}
}

// A forced WEB run whose player request failed is delivered by the watch page,
// which needs no PO token: the token was minted and never exercised, and
// nothing else in the result says so. A delivery that worked reads as proof
// the token works, when it proves only that the watch page answered.
func TestFacade_WatchPageDeliveryReportsTheUnexercisedToken(t *testing.T) {
	rt := roundTripFn(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			return resp(http.StatusForbidden, []byte(`{"error":"denied"}`)), nil
		case r.URL.Path == "/watch":
			return resp(http.StatusOK, []byte(fullMetaWatchHTML)), nil
		case strings.Contains(r.URL.Path, "/videoplayback"):
			return resp(http.StatusOK, bytes.Repeat([]byte("A"), 1000)), nil
		default:
			return resp(http.StatusOK, nil), nil
		}
	})
	c, err := waxtap.New(waxtap.Options{
		HTTPClient:      &http.Client{Transport: rt},
		Client:          "web",
		POTokenProvider: fProvider{},
	})
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "t.webm")
	res, err := c.Download(context.Background(), waxtap.Request{
		URL:         "dummyVideo0",
		ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(out)},
	})
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if !res.ViaWatchPage {
		t.Fatalf("ViaWatchPage = false; the fixture's /player refuses, so the watch page should have answered")
	}
	var detail string
	for _, w := range res.Warnings {
		if w.Code == waxtap.WarnWatchPageNoToken {
			detail = w.Detail
		}
	}
	if detail == "" {
		t.Fatalf("warnings = %+v, want watch-page-no-token", res.Warnings)
	}
	if !strings.Contains(detail, "not exercised") {
		t.Errorf("detail = %q, want it to say the token was not exercised", detail)
	}
}
