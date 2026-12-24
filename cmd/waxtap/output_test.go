package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/internal/httpx"
	"github.com/colespringer/waxtap/v3/internal/iox"
	"github.com/colespringer/waxtap/v3/internal/tempfile"
)

func TestJSONFloatNonFinite(t *testing.T) {
	cases := map[float64]string{
		-14.0:        "-14",
		0:            "0",
		math.Inf(1):  "null",
		math.Inf(-1): "null",
		math.NaN():   "null",
	}
	for in, want := range cases {
		b, err := json.Marshal(jsonFloat(in))
		if err != nil {
			t.Fatalf("marshal %v: %v", in, err)
		}
		if string(b) != want {
			t.Errorf("jsonFloat(%v) = %s, want %s", in, b, want)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	cases := map[int64]string{
		0:        "0 B",
		512:      "512 B",
		1024:     "1.0 KiB",
		1536:     "1.5 KiB",
		1048576:  "1.0 MiB",
		23592960: "22.5 MiB",
	}
	for in, want := range cases {
		if got := humanBytes(in); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestHumanDuration(t *testing.T) {
	cases := map[time.Duration]string{
		0:                "0:00",
		19 * time.Second: "0:19",
		90 * time.Second: "1:30",
		time.Hour + 2*time.Minute + 3*time.Second: "1:02:03",
	}
	for in, want := range cases {
		if got := humanDuration(in); got != want {
			t.Errorf("humanDuration(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestHumanLUFS(t *testing.T) {
	if got := humanLUFS(-14.2); got != "-14.2" {
		t.Errorf("humanLUFS finite = %q", got)
	}
	if got := humanLUFS(math.Inf(-1)); got != "n/a" {
		t.Errorf("humanLUFS(-inf) = %q, want n/a", got)
	}
}

// TestCleanMessage pins the library prefixes the CLI strips before adding its
// own: a sentinel's leading "waxtap: ", the same prefix nested behind context
// the library wrapped around it, and an entry point's "waxtap.Func: " name.
// Anything else, a file named waxtap.something included, is left alone.
func TestCleanMessage(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"waxtap: boom", "boom"},
		{"plain", "plain"},
		{"track one.wma: waxtap: unsupported or unreadable input: cause", "track one.wma: unsupported or unreadable input: cause"},
		{"waxtap.ProcessAlbum: track 0 (x.flac): waxtap: unsupported or unreadable input: cause", "track 0 (x.flac): unsupported or unreadable input: cause"},
		{"waxtap.Measure: no loudness measured for x.flac", "no loudness measured for x.flac"},
		{"waxtap.json: unknown key", "waxtap.json: unknown key"},
	} {
		if got := cleanMessage(tc.in); got != tc.want {
			t.Errorf("cleanMessage(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNoteForcedIOSIncomplete(t *testing.T) {
	cases := []struct {
		name   string
		client string
		err    error
		want   bool
	}{
		{"forced ios incomplete", "ios", waxtap.ErrIncompleteStream, true},
		{"forced ios case-insensitive", "iOS", waxtap.ErrIncompleteStream, true},
		{"forced ios wrapped incomplete", "ios", fmt.Errorf("deliver: %w", waxtap.ErrIncompleteStream), true},
		{"forced ios other error", "ios", waxtap.ErrVideoUnavailable, false},
		{"default chain incomplete", "", waxtap.ErrIncompleteStream, false},
		{"forced web incomplete", "web", waxtap.ErrIncompleteStream, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf strings.Builder
			env := &appEnv{out: &strings.Builder{}, errOut: &errBuf, cfg: &appConfig{client: tc.client}}
			noteForcedIOSIncomplete(env, tc.err)
			got := strings.Contains(errBuf.String(), "iOS media delivery is unreliable")
			if got != tc.want {
				t.Errorf("note emitted=%v (%q), want %v", got, errBuf.String(), tc.want)
			}
		})
	}
}

func TestErrorHint_WebEmbeddedFallback(t *testing.T) {
	err := &waxtap.PlayabilityError{
		Status:   "ERROR",
		Reason:   "Video unavailable",
		Sentinel: waxtap.ErrVideoUnavailable,
		Embed:    true,
	}
	hint := errorHint(err)
	if !strings.Contains(hint, "--client web") {
		t.Errorf("errorHint = %q, want it to suggest --client web for a web_embedded fallback", hint)
	}
	// A regular unavailable video does not get web_embedded guidance.
	plain := &waxtap.PlayabilityError{Status: "ERROR", Reason: "Video unavailable", Sentinel: waxtap.ErrVideoUnavailable}
	if h := errorHint(plain); strings.Contains(h, "web_embedded") {
		t.Errorf("errorHint(non-embed) = %q, should not mention web_embedded", h)
	}
}

func TestChannelURLError(t *testing.T) {
	c := classifyError(waxtap.ErrIsChannel)
	if c.exitCode != 2 || c.code != "is-channel" {
		t.Errorf("classifyError(ErrIsChannel) = {exit %d, code %q}, want {2, is-channel}", c.exitCode, c.code)
	}
	msg := friendlyError(waxtap.ErrIsChannel)
	if strings.HasPrefix(msg, "waxtap:") {
		t.Errorf("friendlyError leaked the wrapped sentinel prefix: %q", msg)
	}
	if !strings.Contains(msg, "channel") || !strings.Contains(msg, "single video") {
		t.Errorf("friendlyError = %q, want it to name a channel URL and a single video", msg)
	}
}

func TestShortsPlaylistError(t *testing.T) {
	// Shorts shelf playlists are classified as unsupported input, not parser
	// failures.
	c := classifyError(waxtap.ErrShortsPlaylist)
	if c.exitCode != 2 || c.code != "unsupported-input" {
		t.Errorf("classifyError(ErrShortsPlaylist) = {exit %d, code %q}, want {2, unsupported-input}", c.exitCode, c.code)
	}
	msg := friendlyError(waxtap.ErrShortsPlaylist)
	if strings.HasPrefix(msg, "waxtap:") {
		t.Errorf("friendlyError leaked the wrapped sentinel prefix: %q", msg)
	}
	if !strings.Contains(msg, "Shorts") || !strings.Contains(msg, "uploads playlist") || !strings.Contains(msg, "with UU") {
		t.Errorf("friendlyError = %q, want it to name Shorts and explain how to select the uploads playlist", msg)
	}
	if strings.Contains(strings.ToLower(msg), "parser") || strings.Contains(strings.ToLower(msg), "stale") {
		t.Errorf("friendlyError = %q, must not describe Shorts playlists as a stale parser", msg)
	}
}

func TestExitCodeFor(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errors.Join(errInterrupted, context.Canceled), 130},
		// A cancellation with no signal marker came from inside WaxTap: it is a
		// defect, not an interrupt, and reporting 130 would blame the user.
		{context.Canceled, 1},
		{waxtap.ErrVideoUnavailable, 3},
		{waxtap.ErrVideoRestricted, 3},
		{waxtap.ErrLoginRequired, 3},
		{waxtap.ErrLiveContent, 3},
		{waxtap.ErrLiveNotStarted, 3}, // availability verdicts share exit 3
		{waxtap.ErrAgeRestricted, 3},
		{waxtap.ErrMembersOnly, 3},
		{waxtap.ErrGeoBlocked, 3},
		{waxtap.ErrNoAudioFormats, 3},
		{waxtap.ErrPlaylistUnavailable, 3},
		{&waxtap.PlaylistUnavailableError{Kind: waxtap.PlaylistUnavailablePrivate}, 3},
		{&waxtap.PlaylistUnavailableError{Kind: waxtap.PlaylistUnavailableUnviewable}, 3},
		{waxtap.ErrPlaylistEmpty, 3},
		{waxtap.ErrExtractionFailed, 4},
		{waxtap.ErrCipherSolve, 4},
		{fmt.Errorf("fetch: %w", iox.ErrResponseTooLarge), 4}, // over-cap body = anomalous extraction failure (player/innertube/SABR agree)
		{waxtap.ErrPlaylistParse, 4},                          // maintainer-must-act, same class as extraction
		{waxtap.ErrRateLimited, 5},
		{waxtap.ErrTemporarilyUnavailable, 5},
		{waxtap.ErrIncompleteStream, 7}, // distinct from extraction and cipher failures
		{waxtap.ErrNeedsPOToken, 8},     // distinct precondition failure
		{&usageError{msg: "bad"}, 2},
		{waxtap.ErrInvalidVideoID, 2},
		{waxtap.ErrVideoIDTooShort, 2},
		{waxtap.ErrVideoIDTooLong, 2},
		{waxtap.ErrInvalidPlaylistID, 2},
		{waxtap.ErrIncompatibleSpec, 2},
		{waxtap.ErrUnsupportedInput, 2}, // a correctable bad local input
		{waxtap.ErrShortsPlaylist, 2},   // known unsupported playlist type
		{waxtap.ErrIsPlaylist, 2},       // user can select the playlist command
		{waxtap.ErrIsChannel, 2},        // channel URL, not a single video
		{waxtap.ErrInvalidConfig, 2},
		{waxtap.ErrURLExpired, 7},                 // parity with incomplete-stream
		{waxtap.ErrRequestedFormatUnavailable, 2}, // correctable request error
		{&waxtap.ProviderError{Endpoint: "player-context", Cause: errFake("down")}, 9},
		{&url.Error{Op: "Get", URL: "x", Err: &net.OpError{Op: "proxyconnect", Err: errFake("refused")}}, 9},
		// A proxy that answers CONNECT with 407 arrives untyped from net/http; the
		// transport hook makes it classifiable instead of exit 1 (F7).
		{&url.Error{Op: "Get", URL: "x", Err: &proxyStatusError{status: http.StatusProxyAuthRequired}}, 9},
		// A proxy that answered nothing before the budget: the deadline is
		// there too, and only the proxy case's position decides between them.
		{&url.Error{Err: &proxyDeadlineError{host: "http://p:1", err: context.DeadlineExceeded}}, 9},
		{&net.OpError{Op: "dial", Err: errFake("connection refused")}, 9},
		// A stall is a timeout: the server stopped answering, not the user.
		{&httpx.StallError{Idle: 30 * time.Second, Host: "rr1---sn-abc.googlevideo.com"}, 9},
		{&fs.PathError{Op: "mkdir", Path: "/root/x", Err: errFake("permission denied")}, 10},
		{errFake("other"), 1},
	}
	for _, tt := range cases {
		if got := exitCodeFor(tt.err); got != tt.want {
			t.Errorf("exitCodeFor(%v) = %d, want %d", tt.err, got, tt.want)
		}
	}
}

// A stall is attributed to the service the way a status is, not to a CDN
// hostname, and an unknown host stays anonymous.
func TestFriendlyError_StallNamesTheService(t *testing.T) {
	cases := []struct {
		err  *httpx.StallError
		want string
	}{
		{&httpx.StallError{Idle: 30 * time.Second, Headers: true, Received: 10, Host: "rr1---sn-abc.googlevideo.com"}, "googlevideo sent nothing for 30s after 10 bytes"},
		{&httpx.StallError{Idle: 30 * time.Second, Host: "i.ytimg.com"}, "the thumbnail CDN did not answer within 30s"},
		{&httpx.StallError{Idle: 30 * time.Second, Headers: true, Host: "cdn.example"}, "the server sent nothing for 30s"},
		{&httpx.StallError{Idle: 30 * time.Second}, "the server did not answer within 30s"},
	}
	for _, tt := range cases {
		if got := friendlyError(tt.err); got != tt.want {
			t.Errorf("friendlyError(%v) = %q, want %q", tt.err, got, tt.want)
		}
	}
}

// A proxy that never answered a stalled attempt still reads as a proxy failure:
// the stall keeps the transport's cause beside its chain, and the proxy hint
// depends on seeing it.
func TestFriendlyError_StalledProxyDialKeepsTheHint(t *testing.T) {
	ctx, w := httpx.WithStallWatch(context.Background(), 20*time.Millisecond)
	defer w.Stop()
	<-ctx.Done()
	err := w.Err(&url.Error{Op: "Get", URL: "https://media.example/x", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errFake("operation was canceled")}})
	if got := exitCodeFor(err); got != 9 {
		t.Errorf("exitCodeFor = %d, want 9", got)
	}
	if got := friendlyError(err); !strings.Contains(got, "proxy") {
		t.Errorf("friendlyError = %q, want the proxy named", got)
	}
}

// A sidecar connection failure is a network failure whatever failed inside the
// dial. A TLS handshake that rejected the certificate, or a body cut mid-read,
// arrives without a net.OpError, and without a case of its own the error fell
// through to the generic exit 1 with no hint, for every sidecar.
func TestClassifyError_SidecarConnectionWithoutOpError(t *testing.T) {
	cause := &url.Error{Op: "Get", URL: "https://seal.example/ping?strict=true", Err: &tls.CertificateVerificationError{Err: errFake("x509: certificate signed by unknown authority")}}
	se := &waxtap.SidecarError{Label: "sidecar health endpoint", Endpoint: "https://seal.example/ping?strict=true", Err: cause}
	c := classifyError(se)
	if c.exitCode != 9 || c.code != "network" {
		t.Errorf("exit = %d, code = %q, want 9 and network", c.exitCode, c.code)
	}
	if !strings.Contains(c.hint, "--session-url") || !strings.Contains(c.hint, "--potoken-url") {
		t.Errorf("hint = %q, want the sidecar URL flags named", c.hint)
	}
	if !strings.Contains(c.message, "sidecar health endpoint unreachable at https://seal.example/ping:") || strings.Contains(c.message, "strict") {
		t.Errorf("message = %q, want the self-redacting unreachable text", c.message)
	}
}

// A download's provider failure keeps the provider's own hint, which names the
// two flags that provider can come from, even though the sidecar connection
// failure it wraps has a case of its own for the bare error.
func TestClassifyError_ProviderErrorKeepsItsHint(t *testing.T) {
	se := &waxtap.SidecarError{Label: "session endpoint", Endpoint: "http://127.0.0.1:4416/session", Err: &net.OpError{Op: "dial", Err: errFake("refused")}}
	pe := &waxtap.ProviderError{Endpoint: "session", Cause: se}
	c := classifyError(pe)
	if c.exitCode != 9 || c.code != "network" {
		t.Errorf("exit = %d, code = %q, want 9 and network", c.exitCode, c.code)
	}
	if c.hint != providerHint(pe) {
		t.Errorf("hint = %q, want the provider's own %q", c.hint, providerHint(pe))
	}
}

func TestClassifyError_DeadPOTokenSidecar(t *testing.T) {
	se := &waxtap.SidecarError{Label: "bgutil PO-token server", Endpoint: "http://127.0.0.1:4416/get_pot", Err: &net.OpError{Op: "dial", Err: errFake("refused")}}
	wrapped := fmt.Errorf("%w: PO token provider failed: %w", waxtap.ErrNeedsPOToken, se)
	if got := exitCodeFor(wrapped); got != 9 {
		t.Errorf("unreachable PO-token sidecar exit = %d, want 9 (a dead sidecar is a network failure)", got)
	}
	if got := errorCode(wrapped); got != "network" {
		t.Errorf("code = %q, want network", got)
	}
	// A missing provider remains a token precondition failure.
	unconfigured := fmt.Errorf("%w: client %q requires a player PO token but no provider is configured", waxtap.ErrNeedsPOToken, "WEB")
	if got := exitCodeFor(unconfigured); got != 8 {
		t.Errorf("unconfigured PO-token exit = %d, want 8", got)
	}
	if got := errorCode(unconfigured); got != "needs-po-token" {
		t.Errorf("unconfigured code = %q, want needs-po-token", got)
	}
}

func TestClassifyError_SidecarAuth(t *testing.T) {
	for _, status := range []int{401, 403} {
		sre := &waxtap.SidecarResponseError{Label: "bgutil PO-token server", Endpoint: "http://127.0.0.1:4416/get_pot", StatusCode: status}
		c := classifyError(sre)
		if c.exitCode != 2 || c.code != "invalid-config" {
			t.Errorf("status %d = %+v, want invalid-config/2", status, c)
		}
		if !strings.Contains(c.hint, "--api-key") {
			t.Errorf("status %d hint = %q, want it to mention --api-key", status, c.hint)
		}
	}
	// Wrapped sidecar responses retain the authentication hint.
	wrapped := fmt.Errorf("%w: %w", waxtap.ErrNeedsPOToken, &waxtap.SidecarResponseError{Label: "bgutil", Endpoint: "http://h/get_pot", StatusCode: 401})
	if c := classifyError(wrapped); !strings.Contains(c.hint, "--api-key") {
		t.Errorf("wrapped 401 hint = %q, want it to mention --api-key", c.hint)
	}
}

// TestClassifyError_NewCodesAndHints covers network, I/O, format, and cipher
// classifications.
func TestClassifyError_NewCodesAndHints(t *testing.T) {
	if c := classifyError(&waxtap.ProviderError{Endpoint: "session", Cause: errFake("x")}); c.code != "network" || c.exitCode != 9 {
		t.Errorf("provider error = %+v, want network/9", c)
	}
	if c := classifyError(&fs.PathError{Op: "open", Path: "/x", Err: errFake("x")}); c.code != "io" || c.exitCode != 10 {
		t.Errorf("path error = %+v, want io/10", c)
	}
	// Input errors do not receive output-directory guidance.
	if c := classifyError(&fs.PathError{Op: "read", Path: "/in.flac", Err: errFake("x")}); c.hint != "" {
		t.Errorf("input read error hint = %q, want none (it is not an output failure)", c.hint)
	}
	// Output errors receive output-directory guidance.
	oe := tempfile.WrapOutput("create", &fs.PathError{Op: "open", Path: "/ro/out.flac", Err: errFake("permission denied")})
	if c := classifyError(oe); c.code != "io" || c.exitCode != 10 || !strings.Contains(c.hint, "output directory") {
		t.Errorf("output error = %+v, want io/10 with the output-directory hint", c)
	}
	// Rename failures remain classified as output I/O errors.
	re := tempfile.WrapOutput("rename", &os.LinkError{Op: "rename", Old: "/t/a", New: "/ro/b", Err: errFake("permission denied")})
	if c := classifyError(re); c.code != "io" || c.exitCode != 10 || !strings.Contains(c.hint, "output directory") {
		t.Errorf("rename output error = %+v, want io/10 with the output-directory hint", c)
	}
	cipher := fmt.Errorf("descramble: %w", waxtap.ErrCipherSolve)
	if c := classifyError(cipher); c.code != "cipher-solve" || c.exitCode != 4 || !strings.Contains(c.hint, "--player-context-url") {
		t.Errorf("cipher solve = %+v, want cipher-solve/4 with the player-context hint", c)
	}
	rfe := &waxtap.RequestedFormatError{Selector: "itag(999)", Itags: []int{140, 251}}
	c := classifyError(rfe)
	if c.code != "format-unavailable" || c.exitCode != 2 || !strings.Contains(c.hint, "formats") {
		t.Errorf("requested-format = %+v, want format-unavailable/2 with a formats hint", c)
	}
	if !strings.Contains(c.message, "140") {
		t.Errorf("message = %q, want it to name the available itags", c.message)
	}
}

// TestClassifyError_AvailabilityCodes checks the four new availability verdicts
// map to distinct exit-3 code strings.
func TestClassifyError_AvailabilityCodes(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{waxtap.ErrLiveNotStarted, "live-not-started"},
		{waxtap.ErrAgeRestricted, "age-restricted"},
		{waxtap.ErrMembersOnly, "members-only"},
		{waxtap.ErrGeoBlocked, "geo-blocked"},
	}
	for _, tc := range cases {
		if c := classifyError(tc.err); c.exitCode != 3 || c.code != tc.code {
			t.Errorf("classifyError(%v) = {exit %d, code %q}, want {3, %q}", tc.err, c.exitCode, c.code, tc.code)
		}
	}
}

// TestClassifyError_SentinelBeatsStructural verifies that domain sentinels
// outrank wrapped transport and filesystem errors.
func TestClassifyError_SentinelBeatsStructural(t *testing.T) {
	reset := &net.OpError{Op: "read", Net: "tcp", Err: errFake("connection reset by peer")}

	// A stream truncated by a mid-download TCP reset stays incomplete (exit 7),
	// not network (exit 9): scripts key on 7 for cross-client retry.
	incomplete := fmt.Errorf("%w: stream stalled at offset 524288: %w", waxtap.ErrIncompleteStream, reset)
	if c := classifyError(incomplete); c.exitCode != 7 || c.code != "incomplete-stream" {
		t.Errorf("incomplete-over-OpError = %+v, want incomplete-stream/7", c)
	}

	// A ProviderError whose cause is a meaningful sentinel ranks on that sentinel.
	rl := &waxtap.ProviderError{Endpoint: "session", Cause: waxtap.ErrRateLimited}
	if c := classifyError(rl); c.exitCode != 5 || c.code != "rate-limited" {
		t.Errorf("provider-over-rate-limited = %+v, want rate-limited/5", c)
	}
	unavail := &waxtap.ProviderError{Endpoint: "player-context", Cause: waxtap.ErrVideoUnavailable}
	if c := classifyError(unavail); c.exitCode != 3 || c.code != "video-unavailable" {
		t.Errorf("provider-over-unavailable = %+v, want video-unavailable/3", c)
	}

	// A ProviderError with no meaningful cause is still the network class.
	netProvider := &waxtap.ProviderError{Endpoint: "player-context", Cause: reset}
	if c := classifyError(netProvider); c.exitCode != 9 || c.code != "network" {
		t.Errorf("provider-over-OpError = %+v, want network/9", c)
	}
}

// An upstream service that answers with an error status is the same failure
// class as one that cannot be reached; a script branching on 9 should not have to
// care which happened.
func TestClassifyError_HTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		hint   string
	}{
		{"server error", 500, "upstream service is failing"},
		{"gateway timeout", 504, "upstream service is failing"},
		{"request timeout", 408, "upstream service is failing"},
		{"rejected request", 400, "may need an update"},
		{"forbidden", 403, "may need an update"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &waxtap.HTTPStatusError{StatusCode: tc.status, URL: "https://sponsor.ajay.app/api/skipSegments?videoID=x"}
			c := classifyError(err)
			if c.exitCode != 9 || c.code != "network" {
				t.Errorf("classify = %+v, want network/9", c)
			}
			if !strings.Contains(c.hint, tc.hint) {
				t.Errorf("hint = %q, want it to contain %q", c.hint, tc.hint)
			}
			// The message attributes the service without leaking the URL.
			if !strings.Contains(c.message, "SponsorBlock") || strings.Contains(c.message, "videoID") {
				t.Errorf("message = %q, want the service named and the URL withheld", c.message)
			}
		})
	}

	// A domain sentinel still wins: an extraction failure carrying a bad status is
	// a stale-parser signal, not a network one.
	ext := &waxtap.ExtractionError{Stage: "player-response", Cause: &waxtap.HTTPStatusError{StatusCode: 500}}
	if c := classifyError(ext); c.exitCode != 4 || c.code != "extraction-failed" {
		t.Errorf("extraction-over-status = %+v, want extraction-failed/4", c)
	}
}

// TestClassifyError_TimeoutConsistentAcrossPhases verifies that dial and read
// deadlines share the timeout classification.
func TestClassifyError_TimeoutConsistentAcrossPhases(t *testing.T) {
	dial := &url.Error{Op: "Get", URL: "x", Err: &net.OpError{Op: "dial", Err: context.DeadlineExceeded}}
	read := &url.Error{Op: "Get", URL: "x", Err: context.DeadlineExceeded}
	for name, err := range map[string]error{"dial-phase": dial, "read-phase": read} {
		c := classifyError(err)
		if c.code != "timeout" || c.exitCode != 9 {
			t.Errorf("%s timeout = %+v, want code timeout and exit 9", name, c)
		}
	}
	// A connection failure with no deadline still classifies as the network class.
	refused := &net.OpError{Op: "dial", Err: errFake("connection refused")}
	if c := classifyError(refused); c.code != "network" || c.exitCode != 9 {
		t.Errorf("refused dial = %+v, want network/9", c)
	}
}

func TestClassifyError_SidecarResponse(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		code422 string // refusal code, when the case is a coded refusal
		details string
		reason  string
		exit    int
		code    string
	}{
		{name: "redirect", status: 307, exit: 2, code: "invalid-config"},
		{name: "bad request", status: 400, exit: 2, code: "invalid-config"},
		{name: "unauthorized", status: 401, exit: 2, code: "invalid-config"},
		{name: "too many requests", status: 429, exit: 5, code: "rate-limited"},
		{name: "request timeout", status: 408, exit: 9, code: "network"},
		{name: "server error", status: 500, exit: 9, code: "network"},
		{name: "invalid 200 response", status: 0, exit: 9, code: "network"},
		// A relayed playability verdict classifies as the verdict, not by status:
		// a dead video is not an invalid configuration.
		{name: "video-unavailable", status: 422, code422: waxtap.SidecarCodeVideoUnavailable,
			details: "LOGIN_REQUIRED", reason: "video unplayable: This video is private",
			exit: 3, code: "video-restricted"},
		{name: "video-unavailable, age gate", status: 422, code422: waxtap.SidecarCodeVideoUnavailable,
			details: "LOGIN_REQUIRED", reason: "video unplayable: Sign in to confirm your age",
			exit: 3, code: "age-restricted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason := tc.reason
			if reason == "" {
				reason = "x"
			}
			sre := &waxtap.SidecarResponseError{Label: "session endpoint", Endpoint: "http://127.0.0.1:4416/session", StatusCode: tc.status, Reason: reason, Code: tc.code422, Details: tc.details}
			prov := &waxtap.ProviderError{Endpoint: "session", Cause: sre}
			if c := classifyError(prov); c.exitCode != tc.exit || c.code != tc.code {
				t.Errorf("provider %s = %+v, want exit %d and code %s", tc.name, c, tc.exit, tc.code)
			}
			po := fmt.Errorf("%w: PO token provider failed: %w", waxtap.ErrNeedsPOToken, sre)
			if c := classifyError(po); c.exitCode != tc.exit || c.code != tc.code {
				t.Errorf("po-token %s = %+v, want exit %d and code %s", tc.name, c, tc.exit, tc.code)
			}
		})
	}
}

func TestFriendlyError_Sidecar429NamesSidecar(t *testing.T) {
	sre := &waxtap.SidecarResponseError{Label: "bgutil PO-token server", Endpoint: "http://user:pass@127.0.0.1:4416/get_pot?key=secret", StatusCode: 429}
	msg := friendlyError(sre)
	// The message names the specific provider (distinct from YouTube) and status;
	// the "check the sidecar's rate limits" advisory now rides on the hint channel.
	if !strings.Contains(msg, "bgutil PO-token server") || !strings.Contains(msg, "429") {
		t.Errorf("msg = %q, want it to attribute throttling to the named sidecar", msg)
	}
	if strings.Contains(msg, "secret") || strings.Contains(msg, "user:pass") {
		t.Errorf("msg = %q, want the endpoint redacted without query or user info", msg)
	}
	if h := classifyError(sre).hint; !strings.Contains(h, "rate limit") {
		t.Errorf("hint = %q, want a sidecar rate-limit advisory", h)
	}
}

func TestFriendlyError_RateLimitNamesThrottlingHost(t *testing.T) {
	rle := &waxtap.RateLimitError{Host: "127.0.0.1", RetryAfter: 30 * time.Second, StatusCode: 429}
	msg := friendlyError(rle)
	// The warning line from a throttled run names the host with its status code and
	// the terminal message with its retry-after, so they match on the host alone.
	if !strings.Contains(msg, "127.0.0.1") {
		t.Errorf("msg = %q, want it to name the throttling host", msg)
	}
	if strings.Contains(msg, "YouTube") {
		t.Errorf("msg = %q, want no hardcoded YouTube attribution", msg)
	}
	if c := classifyError(rle); c.exitCode != 5 || c.code != "rate-limited" {
		t.Errorf("classify = %+v, want exit 5 and code rate-limited", c)
	}
}

// A Ctrl-C mid-transfer must exit 130 whatever the in-flight failure reported.
// The helper lives in output.go rather than main so this is reachable.
func TestFinalError(t *testing.T) {
	truncated := fmt.Errorf("%w: short chunk at offset 4096", waxtap.ErrIncompleteStream)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	got := finalError(canceled, truncated)
	c := classifyError(got)
	if c.exitCode != 130 || c.code != "canceled" {
		t.Errorf("classify = %+v, want canceled/130", c)
	}
	if c.message != "canceled" || c.hint != "" {
		t.Errorf("message = %q hint = %q, want a bare canceled message", c.message, c.hint)
	}

	// A live context leaves the failure and its exit code alone.
	if c := classifyError(finalError(t.Context(), truncated)); c.exitCode != 7 {
		t.Errorf("live-context classify = %+v, want incomplete-stream/7", c)
	}
	if finalError(canceled, nil) != nil {
		t.Error("finalError(nil) must stay nil")
	}
	// An error that already reports the cancellation still gains the signal
	// marker: without it the renderer cannot tell a cancellation a signal
	// produced from one WaxTap made itself.
	plain := fmt.Errorf("download: %w", context.Canceled)
	marked := finalError(canceled, plain)
	if !errors.Is(marked, errInterrupted) || !errors.Is(marked, plain) {
		t.Errorf("err = %v, want the cause marked as a signal", marked)
	}
	if c := classifyError(marked); c.exitCode != 130 || c.code != "canceled" {
		t.Errorf("classify = %+v, want canceled/130", c)
	}
	// The same error without the marker is a defect WaxTap made, not an
	// interrupt, and says so.
	if c := classifyError(plain); c.exitCode != 1 || c.code != "error" || !strings.Contains(c.message, "no signal") {
		t.Errorf("unmarked classify = %+v, want exit 1 naming the absent signal", c)
	}

	// Joining, not wrapping: main still needs to see an already-rendered marker
	// through the cancellation.
	rendered := alreadyRendered(truncated)
	if _, ok := errors.AsType[*alreadyRenderedError](finalError(canceled, rendered)); !ok {
		t.Error("an alreadyRenderedError must survive the cancellation join")
	}
}

func TestClassifyError_PlaylistAvailability(t *testing.T) {
	if c := classifyError(&waxtap.PlaylistUnavailableError{Reason: "The playlist does not exist."}); c.exitCode != 3 || c.code != "playlist-unavailable" {
		t.Errorf("unavailable = %+v, want code playlist-unavailable and exit 3", c)
	}
	if c := classifyError(waxtap.ErrPlaylistEmpty); c.exitCode != 3 || c.code != "playlist-empty" {
		t.Errorf("empty = %+v, want code playlist-empty and exit 3", c)
	}
	if c := classifyError(waxtap.ErrInvalidPlaylistID); c.exitCode != 2 {
		t.Errorf("malformed ID exit = %d, want 2", c.exitCode)
	}
	// Preserve YouTube's reason in the user-facing message.
	if c := classifyError(&waxtap.PlaylistUnavailableError{Reason: "The playlist does not exist."}); !strings.Contains(c.message, "does not exist") {
		t.Errorf("message = %q, want YouTube's reason preserved", c.message)
	}
	// A sentinel wrapped around an HTTPStatusError, the shape a browse 404 had
	// before it was typed, keeps the exit code and hides the endpoint URL.
	wrapped := fmt.Errorf("%w: %v", waxtap.ErrPlaylistUnavailable,
		&waxtap.HTTPStatusError{StatusCode: 404, URL: "https://www.youtube.com/youtubei/v1/browse"})
	if c := classifyError(wrapped); c.exitCode != 3 || c.code != "playlist-unavailable" {
		t.Errorf("wrapped 404 = %+v, want playlist-unavailable exit 3", c)
	}
	if c := classifyError(wrapped); strings.Contains(c.message, "youtubei") {
		t.Errorf("message = %q, leaked the internal endpoint URL", c.message)
	}
}

// The kind rides under the code as error.kind, absent while unknown, and the
// private and unviewable kinds say what to do. A private list keeps WaxTap's
// own words, since YouTube's say it does not exist.
func TestClassifyError_PlaylistKind(t *testing.T) {
	const gone = "The playlist does not exist."
	cases := []struct {
		name    string
		err     error
		kind    string
		message string
		hint    string // a word the hint must carry; "" for no hint
	}{
		{"unknown", &waxtap.PlaylistUnavailableError{Reason: gone}, "", gone, ""},
		{"not found", &waxtap.PlaylistUnavailableError{Kind: waxtap.PlaylistUnavailableNotFound, Reason: gone}, "not-found", gone, ""},
		// A browse 404 has no reason: the message follows the kind rather than
		// guessing at one the kind rules out.
		{"not found from a 404", &waxtap.PlaylistUnavailableError{Kind: waxtap.PlaylistUnavailableNotFound}, "not-found", "YouTube reports no such playlist", ""},
		{"private", &waxtap.PlaylistUnavailableError{Kind: waxtap.PlaylistUnavailablePrivate, Reason: gone}, "private", "playlist is private", "guest"},
		{"private from a 404", &waxtap.PlaylistUnavailableError{Kind: waxtap.PlaylistUnavailablePrivate}, "private", "playlist is private", "Watch Later"},
		{"unviewable", &waxtap.PlaylistUnavailableError{Kind: waxtap.PlaylistUnavailableUnviewable, Reason: "This playlist type is unviewable."}, "unviewable", "This playlist type is unviewable.", "mixes"},
		{"wrapped", fmt.Errorf("enumerate: %w", &waxtap.PlaylistUnavailableError{Kind: waxtap.PlaylistUnavailablePrivate}), "private", "playlist is private", "guest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := classifyError(tc.err)
			if c.exitCode != 3 || c.code != "playlist-unavailable" {
				t.Errorf("classified = %+v, want playlist-unavailable, exit 3", c)
			}
			if c.kind != tc.kind {
				t.Errorf("kind = %q, want %q", c.kind, tc.kind)
			}
			if c.message != tc.message {
				t.Errorf("message = %q, want %q", c.message, tc.message)
			}
			switch {
			case tc.hint == "" && c.hint != "":
				t.Errorf("hint = %q, want none", c.hint)
			case !strings.Contains(c.hint, tc.hint):
				t.Errorf("hint = %q, want it to mention %q", c.hint, tc.hint)
			}

			var doc bytes.Buffer
			renderError(&doc, true, tc.err)
			var envelope struct {
				Error map[string]any `json:"error"`
			}
			if err := json.Unmarshal(doc.Bytes(), &envelope); err != nil {
				t.Fatalf("unmarshal %q: %v", doc.String(), err)
			}
			got, has := envelope.Error["kind"]
			switch {
			case tc.kind == "" && has:
				t.Errorf("error.kind = %v, want the key absent for an unknown kind", got)
			case tc.kind != "" && got != tc.kind:
				t.Errorf("error.kind = %v, want %q", got, tc.kind)
			}
		})
	}
	// Only a playlist refusal has a kind.
	if c := classifyError(waxtap.ErrVideoUnavailable); c.kind != "" {
		t.Errorf("video-unavailable kind = %q, want none", c.kind)
	}
}

func TestFriendlyError_HTTPStatusNoURL(t *testing.T) {
	// An otherwise-unclassified status error, such as an innertube 503, should
	// render without leaking its endpoint URL and still name the right service.
	cases := []struct {
		name       string
		url        string
		wantSource string
	}{
		{"youtube innertube", "https://www.youtube.com/youtubei/v1/browse", "YouTube"},
		{"sponsorblock", "https://sponsor.ajay.app/api/skipSegments", "SponsorBlock"},
		{"googlevideo", "https://rr3---sn-abc.googlevideo.com/videoplayback?x=1", "googlevideo"},
		{"unknown host", "https://example.test/x", "the server"},
		{"no url", "", "the server"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := friendlyError(&waxtap.HTTPStatusError{StatusCode: 503, URL: tc.url})
			if strings.Contains(msg, "youtubei") || strings.Contains(msg, "skipSegments") || strings.Contains(msg, "videoplayback") {
				t.Errorf("msg = %q, leaked the endpoint path", msg)
			}
			if !strings.Contains(msg, "503") {
				t.Errorf("msg = %q, want it to report the HTTP status", msg)
			}
			if !strings.Contains(msg, tc.wantSource) {
				t.Errorf("msg = %q, want it attributed to %q", msg, tc.wantSource)
			}
		})
	}
}

func TestFriendlyError_SponsorBlockNotMisattributed(t *testing.T) {
	// A SponsorBlock fetch failure under --sponsorblock-on-error fail wraps a
	// SponsorBlock HTTPStatusError; it must not be reported as a YouTube outage.
	wrapped := fmt.Errorf("waxtap: SponsorBlock fetch failed: %w",
		&waxtap.HTTPStatusError{StatusCode: 503, URL: "https://sponsor.ajay.app/api/skipSegments"})
	msg := friendlyError(wrapped)
	if strings.Contains(msg, "YouTube") {
		t.Errorf("msg = %q, misattributed a SponsorBlock failure to YouTube", msg)
	}
	if !strings.Contains(msg, "SponsorBlock") {
		t.Errorf("msg = %q, want it attributed to SponsorBlock", msg)
	}
}

// TestNormalizeExecuteError_FlagOrder verifies that a Cobra unknown-command for a
// YouTube-looking token becomes a usage error (exit 2) with the flag-order hint.
func TestNormalizeExecuteError_FlagOrder(t *testing.T) {
	err := normalizeExecuteError(errFake(`unknown command "dummyVideo0" for "waxtap"`), []string{"dummyVideo0"})
	if got := exitCodeFor(err); got != 2 {
		t.Errorf("unknown-command exit = %d, want 2", got)
	}
	if hint := errorHint(err); !strings.Contains(hint, "waxtap download dummyVideo0") {
		t.Errorf("hint = %q, want a download suggestion", hint)
	}
	// A non-target unknown command becomes a plain usage error with no hint.
	plain := normalizeExecuteError(errFake(`unknown command "boguscmd" for "waxtap"`), []string{"boguscmd"})
	if got := exitCodeFor(plain); got != 2 {
		t.Errorf("bogus-command exit = %d, want 2", got)
	}
	if hint := errorHint(plain); hint != "" {
		t.Errorf("hint = %q, want none for a non-target token", hint)
	}
}

// A flag before the subcommand makes cobra blame the token after it, so
// `waxtap --bogus info <id>` is reported as an unknown command "<id>" and the
// target-shaped hint then suggests downloading the video the user asked for
// info about. Naming the flag says what actually went wrong.
func TestNormalizeExecuteError_MisplacedFlagNamed(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"unknown flag", []string{"--bogus", "info", "dummyVideo0"}},
		{"real flag in the wrong place", []string{"--no-cache", "info", "dummyVideo0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := normalizeExecuteError(errFake(`unknown command "dummyVideo0" for "waxtap"`), tc.args)
			if got := exitCodeFor(err); got != 2 {
				t.Errorf("exit = %d, want 2", got)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.args[0]) {
				t.Errorf("msg = %q, want the misplaced flag named", msg)
			}
			if strings.Contains(msg, "unknown command") {
				t.Errorf("msg = %q, want the misleading unknown-command wording replaced", msg)
			}
			for _, global := range []string{"--json", "--quiet", "--verbose"} {
				if !strings.Contains(msg, global) {
					t.Errorf("msg = %q, want it to list %s", msg, global)
				}
			}
			// The message carries the guidance, so a second copy as a hint would
			// print the same advice twice.
			if hint := errorHint(err); hint != "" {
				t.Errorf("hint = %q, want none once the message says it", hint)
			}
		})
	}

	// A flag value that coincides with a subcommand name is named as neither:
	// the rewrite blames the flag, so the value cannot be mistaken for the
	// command the user meant.
	coincide := normalizeExecuteError(errFake(`unknown command "abc123" for "waxtap"`), []string{"--cache-dir", "version", "abc123"})
	if msg := coincide.Error(); !strings.Contains(msg, "--cache-dir") || strings.Contains(msg, `"version"`) {
		t.Errorf("msg = %q, want the flag blamed and the value not treated as the subcommand", msg)
	}

	// A genuine subcommand typo has no flag to blame and keeps cobra's wording.
	typo := normalizeExecuteError(errFake(`unknown command "boguscmd" for "waxtap"`), []string{"boguscmd"})
	if !strings.Contains(typo.Error(), "unknown command") {
		t.Errorf("msg = %q, want cobra's wording for a bare typo", typo)
	}
	// A target with no subcommand after it is a missing subcommand, not a
	// misplaced flag: the download suggestion is still the useful answer.
	target := normalizeExecuteError(errFake(`unknown command "dummyVideo0" for "waxtap"`), []string{"--json", "dummyVideo0"})
	if !strings.Contains(errorHint(target), "waxtap download") {
		t.Errorf("hint = %q, want the download suggestion preserved", errorHint(target))
	}
}

func TestMisplacedFlag(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string // "" means no misplaced flag
	}{
		{"flag before subcommand", []string{"--no-cache", "--cache-dir", "/p", "info", "id"}, "--no-cache"},
		{"single flag before subcommand", []string{"--no-cache", "info", "id"}, "--no-cache"},
		{"subcommand first", []string{"info", "--no-cache", "id"}, ""},
		{"no subcommand", []string{"--json", "boguscmd"}, ""},
		{"bare dash is not a flag", []string{"-", "info"}, ""},
		{"terminator is not a flag", []string{"--", "info"}, ""},
		{"alias recognized", []string{"--no-cache", "sb", "id"}, "--no-cache"},
		{"shorthand", []string{"-x", "info", "id"}, "-x"},
		// The root's own persistent flags are legal before the subcommand, so
		// the one to blame is the first token that is not one of them.
		{"legit global flag skipped", []string{"--json", "--bogus", "info", "id"}, "--bogus"},
		{"legit shorthand skipped", []string{"-q", "-v", "--bogus", "info", "id"}, "--bogus"},
		{"legit with value form skipped", []string{"--json=true", "--bogus", "info", "id"}, "--bogus"},
		{"only legit flags is not misplaced", []string{"--json", "-q", "info", "id"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := misplacedFlag(tc.args, rootSubcommandNames)
			if ok != (tc.want != "") || got != tc.want {
				t.Errorf("misplacedFlag(%v) = %q,%v, want %q,%v", tc.args, got, ok, tc.want, tc.want != "")
			}
		})
	}
}

// TestFlagOrderHint checks hints for unknown commands and leading-dash IDs,
// including the guard that an 11-character long flag gets no hint.
func TestFlagOrderHint(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want string // substring the hint must contain; "" means no hint
	}{
		{"unknown command target", `unknown command "dummyVideo0" for "waxtap"`, "waxtap download dummyVideo0"},
		{"unknown command non-target", `unknown command "boguscmd" for "waxtap"`, ""},
		{"dash shorthand 11-char id", "unknown shorthand flag: 'b' in -bcdefghijk", "-- -bcdefghijk"},
		{"dash shorthand short token", "unknown shorthand flag: 'a' in -abc", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := flagOrderHint(&usageError{msg: tc.msg})
			if tc.want == "" {
				if got != "" {
					t.Errorf("flagOrderHint(%q) = %q, want no hint", tc.msg, got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("flagOrderHint(%q) = %q, want it to contain %q", tc.msg, got, tc.want)
			}
		})
	}

	// Exercise pflag itself: a leading-dash video ID gets the dash hint, while an
	// unknown long flag gets no hint. Long-flag hints stay disabled because real
	// command flags can also look like video IDs.
	t.Run("real shorthand dash id", func(t *testing.T) {
		err := newInfoCmd().ParseFlags([]string{"-bcdefghijk"})
		if err == nil {
			t.Fatal("expected pflag to reject -bcdefghijk as shorthand flags")
		}
		if got := flagOrderHint(&usageError{msg: err.Error()}); !strings.Contains(got, "-- -bcdefghijk") {
			t.Errorf("hint = %q, want the leading-dash guidance", got)
		}
	})
	t.Run("real long flag no hint", func(t *testing.T) {
		err := newInfoCmd().ParseFlags([]string{"--collision"})
		if err == nil {
			t.Fatal("expected info to reject the unknown --collision flag")
		}
		if got := flagOrderHint(&usageError{msg: err.Error()}); got != "" {
			t.Errorf("hint = %q, want none for an 11-char long flag", got)
		}
	})
}

// TestRootSubcommandNamesMatchTree keeps the static order-hint set aligned with
// the live command tree.
func TestRootSubcommandNamesMatchTree(t *testing.T) {
	root := newRootCmd()
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	want := map[string]bool{}
	for _, c := range root.Commands() {
		want[c.Name()] = true
		for _, a := range c.Aliases {
			want[a] = true
		}
	}
	for name := range want {
		if !rootSubcommandNames[name] {
			t.Errorf("command %q is in the tree but missing from rootSubcommandNames", name)
		}
	}
	for name := range rootSubcommandNames {
		if !want[name] {
			t.Errorf("rootSubcommandNames has %q, which is not a command name or alias in the tree", name)
		}
	}
}

func TestErrorCode(t *testing.T) {
	if got := errorCode(&usageError{msg: "x"}); got != "usage" {
		t.Errorf("errorCode(usage) = %q", got)
	}
	if got := errorCode(waxtap.ErrPlaylistParse); got != "stale-parser" {
		t.Errorf("errorCode(playlist parse) = %q, want stale-parser", got)
	}
	if got := errorCode(waxtap.ErrIncompleteStream); got != "incomplete-stream" {
		t.Errorf("errorCode(incomplete) = %q, want incomplete-stream", got)
	}
	if got := errorCode(waxtap.ErrInvalidPlaylistID); got != "invalid-input" {
		t.Errorf("errorCode(invalid playlist) = %q, want invalid-input", got)
	}
	if got := errorCode(waxtap.ErrVideoIDTooShort); got != "invalid-input" {
		t.Errorf("errorCode(too-short id) = %q, want invalid-input", got)
	}
	if got := errorCode(waxtap.ErrInvalidConfig); got != "invalid-config" {
		t.Errorf("errorCode(invalid config) = %q, want invalid-config", got)
	}
}

func TestIsProxyError(t *testing.T) {
	// net/http wraps a proxyconnect OpError in a url.Error.
	typed := &url.Error{Op: "Get", URL: "https://www.youtube.com", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New("connection refused")}}
	if !isProxyError(typed) {
		t.Error("typed proxyconnect OpError should be detected")
	}
	// String fallback for transports that do not expose a typed proxyconnect.
	if !isProxyError(errors.New("proxyconnect tcp: dial tcp 127.0.0.1:8080: connection refused")) {
		t.Error("string-match proxyconnect should be detected")
	}
	if isProxyError(errors.New("some unrelated network error")) {
		t.Error("a non-proxy error must not be classified as a proxy failure")
	}
	// A proxy that answered CONNECT with an error status carries no proxyconnect
	// marker, so only the typed branch finds it.
	if !isProxyError(&url.Error{Op: "Get", URL: "x", Err: &proxyStatusError{status: http.StatusProxyAuthRequired}}) {
		t.Error("a non-200 CONNECT response should be detected as a proxy failure")
	}
	// A deadline that expired during the CONNECT leaves both markers in one
	// chain; the proxy is still what failed.
	both := &url.Error{Op: "Get", URL: "x", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: context.DeadlineExceeded}}
	if !isProxyError(both) {
		t.Error("a proxyconnect carrying a deadline should still be detected as a proxy failure")
	}
}

// A proxy that hangs until the operation deadline expires must be reported as a
// proxy failure. Both markers sit in the chain, so only the case order decides,
// and "timeout" with no mention of the proxy sends the user looking at their
// network instead of the setting that broke.
func TestClassifyError_ProxyDeadline(t *testing.T) {
	both := &url.Error{Op: "Get", URL: "x", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: context.DeadlineExceeded}}
	c := classifyError(both)
	if c.exitCode != 9 || c.code != "network" {
		t.Errorf("proxy deadline = %+v, want network/9", c)
	}
	if !strings.Contains(c.hint, "proxy") {
		t.Errorf("proxy deadline hint = %q, want the proxy named", c.hint)
	}
	// A deadline with no proxy in the chain keeps the timeout classification.
	bare := &url.Error{Op: "Get", URL: "x", Err: context.DeadlineExceeded}
	if c := classifyError(bare); c.code != "timeout" || c.exitCode != 9 {
		t.Errorf("bare deadline = %+v, want timeout/9", c)
	}
}

func TestFriendlyError_ProxyConnectStatus(t *testing.T) {
	// 407 names the status and points at credentials, rather than being flattened
	// to the generic "proxy connection failed".
	msg := friendlyError(&url.Error{Op: "Get", URL: "x", Err: &proxyStatusError{status: http.StatusProxyAuthRequired}})
	if !strings.Contains(msg, "407") {
		t.Errorf("407 friendlyError = %q, want the status named", msg)
	}
	if !strings.Contains(msg, "--proxy") {
		t.Errorf("407 friendlyError = %q, want the credentials remedy", msg)
	}
	if strings.Contains(msg, "proxy connection failed") {
		t.Errorf("407 friendlyError = %q, want the status-specific message, not the generic one", msg)
	}
	// A non-407 status still reports the status without the credentials advice.
	other := friendlyError(&url.Error{Op: "Get", URL: "x", Err: &proxyStatusError{status: http.StatusBadGateway}})
	if !strings.Contains(other, "502") || strings.Contains(other, "credentials") {
		t.Errorf("502 friendlyError = %q, want the status without credentials advice", other)
	}
}

func TestFriendlyError_ProxyAndInvalidPlaylist(t *testing.T) {
	proxy := &url.Error{Op: "Get", URL: "x", Err: &net.OpError{Op: "proxyconnect", Err: errors.New("refused")}}
	if msg := friendlyError(proxy); !strings.Contains(msg, "proxy connection failed") {
		t.Errorf("proxy friendlyError = %q, want a proxy failure message", msg)
	}
	if msg := friendlyError(waxtap.ErrInvalidPlaylistID); !strings.Contains(msg, "playlist ID") {
		t.Errorf("invalid-playlist friendlyError = %q", msg)
	}
}

func TestFriendlyError_SidecarUnreachableBeatsPOToken(t *testing.T) {
	se := &waxtap.SidecarError{Label: "bgutil PO-token server", Endpoint: "http://127.0.0.1:4416/get_pot", Err: errors.New("connection refused")}
	// The YouTube layer wraps provider failures with ErrNeedsPOToken.
	wrapped := fmt.Errorf("%w: PO token provider failed: %w", waxtap.ErrNeedsPOToken, se)
	msg := friendlyError(wrapped)
	if !strings.Contains(msg, "unreachable") || !strings.Contains(msg, "127.0.0.1:4416") {
		t.Errorf("friendlyError = %q, want it to name the unreachable provider", msg)
	}
	if strings.Contains(msg, "verified PO token") {
		t.Errorf("friendlyError = %q, want the unreachable message to win over the generic PO-token text", msg)
	}
}

// TestAlreadyRenderedMarker verifies that the marker suppresses rendering while
// preserving the wrapped failure's exit code.
func TestAlreadyRenderedMarker(t *testing.T) {
	if alreadyRendered(nil) != nil {
		t.Error("alreadyRendered(nil) must stay nil (success)")
	}
	wrapped := alreadyRendered(waxtap.ErrNeedsPOToken)
	if _, ok := errors.AsType[*alreadyRenderedError](wrapped); !ok {
		t.Error("alreadyRendered(err) must be recognizable as the marker")
	}
	if got := exitCodeFor(wrapped); got != 8 {
		t.Errorf("exitCodeFor(alreadyRendered(needs-po-token)) = %d, want 8 (unwrapped cause drives the exit)", got)
	}
	// normalizeExecuteError must not strip the marker even when the cause's message
	// begins with "unknown ..." (which would otherwise rewrap it as a usage error).
	marker := alreadyRendered(errFake(`unknown subcommand "x" for "waxtap doctor"`))
	if _, ok := errors.AsType[*alreadyRenderedError](normalizeExecuteError(marker, nil)); !ok {
		t.Error("normalizeExecuteError stripped the already-rendered marker")
	}
}

type errFake string

func (e errFake) Error() string { return string(e) }

// TestRenderErrorKept covers the additive kept-output reporting. The nil case must
// be byte-identical to renderError: every existing failure path goes through it,
// and a stray extra line would break scripted stderr parsing and the JSON contract.
func TestRenderErrorKept(t *testing.T) {
	err := errors.New("something failed")
	for _, jsonMode := range []bool{false, true} {
		var plain, kept bytes.Buffer
		renderError(&plain, jsonMode, err)
		renderErrorKept(&kept, jsonMode, err, nil)
		if plain.String() != kept.String() {
			t.Errorf("jsonMode=%v: nil kept diverged from renderError:\n%q\n%q", jsonMode, plain.String(), kept.String())
		}
	}

	// Human form: the existing error line, then a note naming the file.
	var human bytes.Buffer
	renderErrorKept(&human, false, errors.Join(errInterrupted, context.Canceled), &keptOutput{path: "/out/track.flac", bytes: 4096})
	got := human.String()
	if !strings.HasPrefix(got, "waxtap: canceled\n") {
		t.Errorf("human output does not start with the usual error line:\n%q", got)
	}
	// The kept path is reported, so it is normalized like every other reported
	// path, in both the human line and the JSON envelope's outputPath.
	for _, want := range []string{"note:", displayPath("/out/track.flac"), "4096 bytes"} {
		if !strings.Contains(got, want) {
			t.Errorf("human output missing %q:\n%s", want, got)
		}
	}

	// JSON form: additive fields on the existing envelope.
	var doc bytes.Buffer
	renderErrorKept(&doc, true, errors.Join(errInterrupted, context.Canceled), &keptOutput{path: "/out/track.flac", bytes: 4096})
	var envelope struct {
		SchemaVersion int    `json:"schemaVersion"`
		OutputPath    string `json:"outputPath"`
		OutputBytes   int64  `json:"outputBytes"`
		Error         struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if uerr := json.Unmarshal(doc.Bytes(), &envelope); uerr != nil {
		t.Fatalf("unmarshal %q: %v", doc.String(), uerr)
	}
	if envelope.SchemaVersion != schemaVersion {
		t.Errorf("schemaVersion = %d, want %d", envelope.SchemaVersion, schemaVersion)
	}
	if envelope.OutputPath != displayPath("/out/track.flac") || envelope.OutputBytes != 4096 {
		t.Errorf("envelope = %+v, want the kept path and byte count", envelope)
	}
	if envelope.Error.Code != "canceled" {
		t.Errorf("error.code = %q, want canceled", envelope.Error.Code)
	}

	// The fields are omitempty, so an ordinary failure document does not gain keys.
	var bare bytes.Buffer
	renderError(&bare, true, err)
	if strings.Contains(bare.String(), "outputPath") {
		t.Errorf("ordinary error document gained an outputPath key:\n%s", bare.String())
	}
}

// The fixed sentence alone is what the 2026-08-15 pass had to diagnose an
// intermittent exit 7 with. Every attempt's own cause and refresh accounting now
// rides with it, in both the human line and the --json message.
func TestFriendlyError_IncompleteStreamNamesEveryAttempt(t *testing.T) {
	ide := &waxtap.IncompleteDeliveryError{
		Attempts: []string{
			"android_vr: incomplete stream: short chunk at offset 33554432: got 1048576 bytes, want 10485760 [2 refreshes, 2 session rotations]",
			"web: url expired: refresh budget spent [3 refreshes, 0 session rotations]",
		},
		Err: waxtap.ErrIncompleteStream,
	}
	c := classifyError(ide)
	if c.exitCode != 7 || c.code != "incomplete-stream" {
		t.Fatalf("classify = %+v, want exit 7 and code incomplete-stream", c)
	}
	if !strings.Contains(c.message, "the download ended before the full stream was received") {
		t.Errorf("message = %q, want the fixed sentence kept", c.message)
	}
	for _, want := range []string{"android_vr", "web", "offset 33554432", "2 session rotations", "refresh budget spent"} {
		if !strings.Contains(c.message, want) {
			t.Errorf("message = %q, want it to carry %q", c.message, want)
		}
	}
}

// A bare sentinel with no recorded attempts keeps the message it always had.
func TestFriendlyError_IncompleteStreamWithoutAttempts(t *testing.T) {
	if got := friendlyError(waxtap.ErrIncompleteStream); got != "the download ended before the full stream was received" {
		t.Errorf("msg = %q, want the fixed sentence alone", got)
	}
	if got := friendlyError(&waxtap.IncompleteDeliveryError{Err: waxtap.ErrIncompleteStream}); got != "the download ended before the full stream was received" {
		t.Errorf("msg = %q, want the fixed sentence alone", got)
	}
}

// TestClassifyError_OutputCollision covers F6's reporting half: an exclusive
// publish that lost the race is a collision, not a raw OS I/O failure, so it
// exits like the sequential pre-flight instead of exit 10 with
// "rename race3.mp3: Access is denied.".
func TestClassifyError_OutputCollision(t *testing.T) {
	exists := tempfile.WrapOutput("publish", &fs.PathError{Op: "publish", Path: "/out/race3.mp3", Err: fs.ErrExist})

	c := classifyError(exists)
	if c.exitCode != 2 || c.code != "usage" {
		t.Errorf("collision = %+v, want usage/2", c)
	}
	if !strings.Contains(c.message, "output file already exists: /out/race3.mp3") {
		t.Errorf("message = %q, want the existing-file wording naming the path", c.message)
	}
	// Every CLI path stats the destination before starting, so a collision that
	// only shows up at publish time means the file appeared mid-run.
	if !strings.Contains(c.message, "while this run was working") {
		t.Errorf("message = %q, want it to say the file appeared mid-run", c.message)
	}
	// auto-number renumbers at publish rather than failing, so only --collision
	// fail reaches here and every listed mode is a real remedy.
	for _, mode := range []string{"auto-number", "overwrite", "skip"} {
		if !strings.Contains(c.message, mode) {
			t.Errorf("message = %q, want it to offer --collision %s", c.message, mode)
		}
	}
	// Scripts read the exit code and the machine code; those match the sequential
	// pre-flight collision exactly.
	seq := classifyError(usagef("output file already exists: %s (set --collision to auto-number, overwrite, or skip)", "/out/race3.mp3"))
	if seq.exitCode != c.exitCode || seq.code != c.code {
		t.Errorf("concurrent loser = %+v, sequential = %+v; want the same exit code and machine code", c, seq)
	}
}

// TestFriendlyError_OutputStepScopesConcurrencyNote pins that the "another
// process" clause rides only on the publish steps. On a create, chmod, sync, or
// close failure it points away from the real cause.
func TestFriendlyError_OutputStepScopesConcurrencyNote(t *testing.T) {
	const clause = "another process may be writing"
	cases := []struct {
		op   string
		want bool
	}{
		{"publish", true},
		{"rename", true},
		{"create", false},
		{"chmod", false},
		{"sync", false},
		{"close", false},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			err := tempfile.WrapOutput(tc.op, &fs.PathError{Op: tc.op, Path: "/out/x.flac", Err: errFake("no space left on device")})
			msg := friendlyError(err)
			if got := strings.Contains(msg, clause); got != tc.want {
				t.Errorf("%s message = %q; concurrency clause present = %v, want %v", tc.op, msg, got, tc.want)
			}
			if !strings.Contains(msg, "no space left on device") {
				t.Errorf("%s message = %q, want it to keep the OS reason", tc.op, msg)
			}
		})
	}
}

// TestFriendlyError_OutputPublishFailure covers the other tempfile.OutputError
// branch: a real publish failure names the step, the destination, and the OS
// reason, and stays exit 10.
func TestFriendlyError_OutputPublishFailure(t *testing.T) {
	re := tempfile.WrapOutput("rename", &fs.PathError{Op: "rename", Path: "/out/race3.mp3", Err: errFake("Access is denied.")})

	c := classifyError(re)
	if c.exitCode != 10 || c.code != "io" {
		t.Errorf("publish failure = %+v, want io/10", c)
	}
	for _, want := range []string{"could not rename the finished file", "/out/race3.mp3", "Access is denied.", "another process may be writing the same output path"} {
		if !strings.Contains(c.message, want) {
			t.Errorf("message = %q, want it to contain %q", c.message, want)
		}
	}
	// The bare OS sentence is not what the user sees any more.
	if strings.HasPrefix(c.message, "rename ") {
		t.Errorf("message = %q, want the explained form, not the raw OS error", c.message)
	}
}

// Two providers reach the same exit class through *waxtap.ProviderError, but a
// SponsorBlock failure is not fixed by starting a sidecar, so the remedy has to
// follow the endpoint rather than being fixed to the sidecar text.
func TestClassifyError_ProviderHintPerEndpoint(t *testing.T) {
	sb := classifyError(&waxtap.ProviderError{Endpoint: "SponsorBlock", Cause: errFake("invalid character 'o'")})
	if sb.exitCode != 9 || sb.code != "network" {
		t.Errorf("SponsorBlock provider error = %+v, want network/9", sb)
	}
	if !strings.Contains(sb.hint, "SponsorBlock") || strings.Contains(sb.hint, "--player-context-url") {
		t.Errorf("SponsorBlock hint = %q, want a SponsorBlock-specific remedy", sb.hint)
	}
	pc := classifyError(&waxtap.ProviderError{Endpoint: "player-context", Cause: errFake("connection refused")})
	if !strings.Contains(pc.hint, "--player-context-url") {
		t.Errorf("player-context hint = %q, want the sidecar remedy", pc.hint)
	}
}

// Renumber exhaustion reaches the same ErrExist classification but must not
// advise --collision auto-number: it is the only mode that can produce it.
func TestClassifyError_RenumberExhausted(t *testing.T) {
	exhausted := tempfile.WrapOutput("publish", &fs.PathError{
		Op: "publish", Path: "/out/t.flac",
		Err: fmt.Errorf("%w: %w", tempfile.ErrRenumberExhausted, fs.ErrExist),
	})
	c := classifyError(exhausted)
	if c.exitCode != 2 || c.code != "usage" {
		t.Errorf("exhausted renumber = %+v, want usage/2", c)
	}
	if !strings.Contains(c.message, "every numbered variant") {
		t.Errorf("message = %q, want the exhaustion named", c.message)
	}
	if strings.Contains(c.message, "auto-number") {
		t.Errorf("message = %q, must not advise the mode that just failed", c.message)
	}
}

// A throttled enumeration entry classifies with the rate limiting (its
// error.code in --list and summary documents), not with the availability
// verdicts: the video is very likely fine and the answer is to come back.
func TestClassifyTemporarilyUnavailable(t *testing.T) {
	c := classifyError(fmt.Errorf("enrich abc: %w", waxtap.ErrTemporarilyUnavailable))
	if c.exitCode != 5 || c.code != "temporarily-unavailable" {
		t.Errorf("classify = %+v, want the rate-limit class and code temporarily-unavailable", c)
	}
}

func TestSidecarHint_StatedWait(t *testing.T) {
	sre := &waxtap.SidecarResponseError{Label: "player-context server", Endpoint: "http://127.0.0.1:4416/player-context", StatusCode: 502, Code: "player-context-failed", RetryAfter: 25 * time.Second}
	c := classifyError(&waxtap.ProviderError{Endpoint: "player-context", Cause: sre})
	if c.exitCode != 9 || c.code != "network" {
		t.Errorf("502 = %+v, want network/9", c)
	}
	if !strings.Contains(c.hint, "retry in 25s") {
		t.Errorf("hint = %q, want the stated wait", c.hint)
	}
	if !strings.Contains(c.message, "(player-context-failed)") {
		t.Errorf("message = %q, want the sidecar's code", c.message)
	}
	auth := &waxtap.SidecarResponseError{StatusCode: 401, RetryAfter: 5 * time.Second}
	if h := sidecarHint(auth); !strings.Contains(h, "--api-key") || !strings.Contains(h, "retry in 5s") {
		t.Errorf("hint = %q, want both parts joined", h)
	}
	moved := &waxtap.SidecarResponseError{StatusCode: 307, Reason: "redirected to http://127.0.0.1:4416/player-context/"}
	if h := sidecarHint(moved); !strings.Contains(h, "canonical URL") {
		t.Errorf("hint = %q, want the redirect explained", h)
	}
}

// A per-item record classifies its own error with no access to main's signal
// context, and a cancellation is the one class whose meaning depends on it. On
// a real Ctrl-C every item must read as canceled, not as a defect claiming no
// signal arrived beside a top-level exit 130.
func TestPerItemCancellationFollowsTheRunsSignal(t *testing.T) {
	err := fmt.Errorf("item 2: %w", context.Canceled)

	// No signal context at all, the state a test that drives a command
	// directly runs in: a cancellation from inside WaxTap is a defect, and says
	// so. The same state is put back for the tests that follow.
	noSignal := func() {
		runSignalMu.Lock()
		defer runSignalMu.Unlock()
		runSignal = nil
	}
	noSignal()
	t.Cleanup(noSignal)
	if c := classifyError(err); c.exitCode != 1 || c.code != "error" || !strings.Contains(c.message, "no signal") {
		t.Errorf("without a signal: classify = %+v, want exit 1 naming the absent signal", c)
	}

	// A signal fired: the same error is the interrupt it really was.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	setRunSignal(ctx)
	c := classifyError(err)
	if c.exitCode != 130 || c.code != "canceled" {
		t.Errorf("after a signal: classify = %+v, want canceled/130", c)
	}
	if c.message != "canceled" {
		t.Errorf("message = %q, want the plain canceled message", c.message)
	}

	// A live signal context is a run nobody interrupted.
	setRunSignal(t.Context())
	if c := classifyError(err); c.exitCode != 1 {
		t.Errorf("with a live signal context: classify = %+v, want exit 1", c)
	}
}
