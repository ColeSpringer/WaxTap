package waxtap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxtap/v3/internal/coverart"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
	"github.com/colespringer/waxtap/v3/youtube"
)

const testVideoID = "dummyVideo0"

// coverRoundTrip answers each URL from a canned table and records the order in
// which they were requested.
type coverRoundTrip struct {
	// bodies maps a URL to the response it gets. A missing URL is a 404, which
	// httpx never retries, so a normal miss costs exactly one request.
	bodies map[string]coverResponse
	seen   []string
}

type coverResponse struct {
	status int
	body   []byte
}

func (rt *coverRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	url := r.URL.String()
	rt.seen = append(rt.seen, url)
	resp, ok := rt.bodies[url]
	if !ok {
		resp = coverResponse{status: http.StatusNotFound}
	}
	if resp.status == 0 {
		resp.status = http.StatusOK
	}
	return &http.Response{
		StatusCode: resp.status,
		Status:     http.StatusText(resp.status),
		Body:       io.NopCloser(strings.NewReader(string(resp.body))),
		Header:     make(http.Header),
	}, nil
}

// newCoverClient builds a Client whose HTTP transport is rt. MaxRetries of -1
// clamps httpx to exactly one attempt per URL, so a request count is exact.
func newCoverClient(t *testing.T, rt *coverRoundTrip) *Client {
	t.Helper()
	c, err := New(Options{
		HTTPClient: &http.Client{Transport: rt},
		Retry:      RetryPolicy{MaxRetries: -1},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// coverJPEG returns encoded bytes of the given size, as the CDN would serve.
func coverJPEG(w, h int) []byte {
	return mediatest.JPEGBytes(mediatest.SolidCover(w, h, color.RGBA{R: 128, G: 128, B: 128, A: 255}), 80)
}

// avifBytes opens an AVIF the way i.ytimg.com's do: an ftyp box branded avif.
var avifBytes = []byte("\x00\x00\x00\x20ftypavif\x00\x00\x00\x00avifmif1miafMA1B")

// webLadder is the ladder a WEB player response lists, as the WEB client, the
// watch page, and a WaxSeal player context deliver it: signed hqdefault
// resizes, which i.ytimg.com answers as WebP or AVIF whatever the request
// accepts, led for a video with a maxres render by that render under
// /vi_webp/, listed at 1920x1080 though it is 1280x720.
func webLadder(id string, maxres bool) []youtube.Thumbnail {
	var out []youtube.Thumbnail
	if maxres {
		out = append(out, youtube.Thumbnail{URL: "https://i.ytimg.com/vi_webp/" + id + "/maxresdefault.webp", Width: 1920, Height: 1080})
	}
	for _, s := range [][2]int{{336, 188}, {246, 138}, {196, 110}, {168, 94}} {
		out = append(out, youtube.Thumbnail{
			URL:    fmt.Sprintf("https://i.ytimg.com/vi/%s/hqdefault.jpg?sqp=-oaymwE%dx%d&rs=AOn4CLsigned", id, s[0], s[1]),
			Width:  s[0],
			Height: s[1],
		})
	}
	return out
}

func ladder(id string, sizes ...[2]int) []youtube.Thumbnail {
	names := map[int]string{120: "default.jpg", 320: "mqdefault.jpg", 480: "hqdefault.jpg", 640: "sddefault.jpg", 1280: "maxresdefault.jpg"}
	out := make([]youtube.Thumbnail, 0, len(sizes))
	for _, s := range sizes {
		out = append(out, youtube.Thumbnail{
			URL:    "https://i.ytimg.com/vi/" + id + "/" + names[s[0]],
			Width:  s[0],
			Height: s[1],
		})
	}
	return out
}

func TestThumbnailCandidatesProbeWhenTheLadderFallsShort(t *testing.T) {
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480}, [2]int{480, 360})}
	got := thumbnailCandidates(v)
	want := []string{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hqdefault.jpg",
	}
	assertCandidateURLs(t, got, want)
	for i, c := range got {
		wantProbe := i < 2
		if c.probe != wantProbe {
			t.Errorf("candidate %d probe = %v, want %v", i, c.probe, wantProbe)
		}
		if wantProbe && c.minArea != 640*480 {
			t.Errorf("candidate %d minArea = %d, want the best listed area %d", i, c.minArea, 640*480)
		}
	}
}

func TestThumbnailCandidatesSkipProbesWhenTheLadderAlreadyReachesThem(t *testing.T) {
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{1280, 720}, [2]int{640, 480})}
	got := thumbnailCandidates(v)
	assertCandidateURLs(t, got, []string{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg",
	})
	for i, c := range got {
		if c.probe {
			t.Errorf("candidate %d should be a listed rung, not a probe", i)
		}
	}
}

func TestThumbnailCandidatesCapAttempts(t *testing.T) {
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID,
		[2]int{640, 480}, [2]int{480, 360}, [2]int{320, 180}, [2]int{120, 90})}
	// Assert which candidates survive, not just how many: the truncation keeps the
	// best rungs only because the ladder arrives largest-first, and a count alone
	// would pass just as happily with the wrong two.
	assertCandidateURLs(t, thumbnailCandidates(v), []string{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hqdefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/mqdefault.jpg",
	})
}

func TestThumbnailCandidatesTakeAListedProbeAtAnySize(t *testing.T) {
	// WEB lists hqdefault only as resizes, under the probe threshold, so the
	// hqdefault probe names a rung the ladder lists. The ladder proves it
	// exists: it is tried once, and not held to the size a probe must beat.
	got := thumbnailCandidates(&youtube.Video{ID: testVideoID, Thumbnails: webLadder(testVideoID, false)})
	if last := got[len(got)-1]; !strings.HasSuffix(last.url, "/hqdefault.jpg") || last.probe {
		t.Errorf("last candidate = %+v, want hqdefault as a listed rung", last)
	}
}

func TestThumbnailCandidatesProbeTheListedFrame(t *testing.T) {
	// ANDROID_VR lists a Short's frame 2, whose renders need not match the
	// default names, so the probes stay on frame 2.
	v := &youtube.Video{ID: testVideoID, Thumbnails: []youtube.Thumbnail{
		{URL: "https://i.ytimg.com/vi/" + testVideoID + "/sd2.jpg?sqp=-oaymwEsd&rs=AOn4CLsigned", Width: 640, Height: 480},
		{URL: "https://i.ytimg.com/vi/" + testVideoID + "/hq2.jpg?sqp=-oaymwEhq&rs=AOn4CLsigned", Width: 480, Height: 360},
		{URL: "https://i.ytimg.com/vi/" + testVideoID + "/mq2.jpg?sqp=-oaymwEmq&rs=AOn4CLsigned", Width: 320, Height: 180},
		{URL: "https://i.ytimg.com/vi/" + testVideoID + "/2.jpg?sqp=-oaymwEdf&rs=AOn4CLsigned", Width: 120, Height: 90},
	}}
	assertCandidateURLs(t, thumbnailCandidates(v), []string{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxres2.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720_2.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/sd2.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hq2.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/mq2.jpg",
	})
}

func TestThumbnailCandidatesTakeEachRungAsAPlainJPEG(t *testing.T) {
	// A WEB ladder's own URLs answer WebP or AVIF. The plain JPEG of each rung
	// is the same picture, and the four resizes are one rung.
	v := &youtube.Video{ID: testVideoID, Thumbnails: webLadder(testVideoID, true)}
	got := thumbnailCandidates(v)
	assertCandidateURLs(t, got, []string{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hqdefault.jpg",
	})
	for i, c := range got {
		if c.probe {
			t.Errorf("candidate %d is a probe, want the listed rung", i)
		}
	}
}

func TestThumbnailCandidatesProbeDownToHQDefault(t *testing.T) {
	probes := []string{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hqdefault.jpg",
	}
	// A WEB ladder for a video with no maxres render tops out at a 336x188
	// resize of hqdefault, the last probe.
	got := thumbnailCandidates(&youtube.Video{ID: testVideoID, Thumbnails: webLadder(testVideoID, false)})
	assertCandidateURLs(t, got, probes)

	// VISIONOS lists only mqdefault for one, which stays as the last resort.
	got = thumbnailCandidates(&youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{320, 180})})
	assertCandidateURLs(t, got, append(probes, "https://i.ytimg.com/vi/"+testVideoID+"/mqdefault.jpg"))
}

func TestThumbnailCandidatesFallBackToTheVideoID(t *testing.T) {
	// An empty ladder is exactly where the probe is most valuable: without it
	// coverPicture reports "the video carries no thumbnail" and embeds nothing.
	v := &youtube.Video{ID: testVideoID}
	got := thumbnailCandidates(v)
	assertCandidateURLs(t, got, []string{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hqdefault.jpg",
	})

	// A Video with neither a ytimg ladder nor an ID-shaped ID has nothing to
	// guess from.
	if got := thumbnailCandidates(&youtube.Video{ID: "not an id"}); len(got) != 0 {
		t.Errorf("candidates = %v, want none without an ID to build a probe from", got)
	}
}

func assertCandidateURLs(t *testing.T, got []coverCandidate, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("candidates = %d (%v), want %d", len(got), candidateURLs(got), len(want))
	}
	for i := range want {
		if got[i].url != want[i] {
			t.Errorf("candidate %d = %q, want %q", i, got[i].url, want[i])
		}
	}
}

func candidateURLs(cs []coverCandidate) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.url
	}
	return out
}

// A thumbnail host that answers and then sends nothing is abandoned after the
// stall window, and the walk stops there: the remaining candidates sit on the
// same host, so each would hang for another whole window. The failure names
// the rung that stalled.
func TestCoverPictureStopsOnAHungHost(t *testing.T) {
	big := coverJPEG(1280, 720)
	inner := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg": {body: big},
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720.jpg":         {body: big},
	}}
	rt := rotationRT(func(r *http.Request) (*http.Response, error) {
		resp, err := inner.RoundTrip(r)
		if err == nil {
			resp.Body = hungMediaBody{r.Context()} // answers, then sends nothing
		}
		return resp, err
	})
	c, err := New(Options{
		HTTPClient: &http.Client{Transport: rt},
		Retry:      RetryPolicy{MaxRetries: -1},
		Timeouts:   Timeouts{Stall: 100 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480})}

	// Without the guard the hung body blocks until this deadline, which is the
	// failure the test exists to catch.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err = c.coverPicture(ctx, v, CoverArtFrame)
	if err == nil {
		t.Fatal("coverPicture succeeded, want the stall reported")
	}
	if !strings.Contains(err.Error(), "maxresdefault.jpg") || !strings.Contains(err.Error(), "sent nothing") {
		t.Errorf("err = %q, want the stalled rung named with the stall", err)
	}
	if len(inner.seen) != 1 {
		t.Errorf("requests = %v, want the walk to stop at the first stall", inner.seen)
	}
}

func TestCoverPictureWalksPastAMiss(t *testing.T) {
	big := coverJPEG(1280, 720)
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720.jpg": {body: big},
	}}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480})}

	img, note, err := c.coverPicture(context.Background(), v, CoverArtFrame)
	if err != nil {
		t.Fatalf("coverPicture: %v", err)
	}
	if note != "" {
		t.Errorf("note = %q, want empty", note)
	}
	if len(img) != len(big) {
		t.Errorf("got %d bytes, want the hq720 body (%d)", len(img), len(big))
	}
	// The maxres 404 plus the hq720 hit: a miss is not retried.
	if len(rt.seen) != 2 {
		t.Errorf("requests = %v, want exactly 2", rt.seen)
	}
}

func TestCoverPictureDiscardsThePlaceholder(t *testing.T) {
	// i.ytimg.com answers a missing rung with 200 and a small grey placeholder,
	// so status alone is not proof the probe landed.
	listed := coverJPEG(640, 480)
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg": {body: coverJPEG(120, 90)},
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720.jpg":         {body: coverJPEG(120, 90)},
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg":     {body: listed},
	}}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480})}

	img, _, err := c.coverPicture(context.Background(), v, CoverArtFrame)
	if err != nil {
		t.Fatalf("coverPicture: %v", err)
	}
	if len(img) != len(listed) {
		t.Errorf("got %d bytes, want the ladder's own sddefault (%d)", len(img), len(listed))
	}
}

func TestCoverPictureDiscardsThePlaceholderWithNoLadder(t *testing.T) {
	// A player-context provider that sends no ladder leaves every probe a guess
	// with nothing to compare against. A guard keyed only to the best listed area
	// would be "beat zero" and would embed the grey placeholder as front cover
	// art, which is worse than embedding nothing.
	rt := &coverRoundTrip{bodies: map[string]coverResponse{}}
	for _, name := range []string{"maxresdefault", "hq720", "sddefault", "hqdefault"} {
		rt.bodies["https://i.ytimg.com/vi/"+testVideoID+"/"+name+".jpg"] = coverResponse{body: coverJPEG(120, 90)}
	}
	c := newCoverClient(t, rt)

	if _, _, err := c.coverPicture(context.Background(), &youtube.Video{ID: testVideoID}, CoverArtFrame); err == nil {
		t.Fatal("a placeholder must not be accepted as cover art on an empty ladder")
	}
}

func TestCoverPictureAcceptsARealRenderWithNoLadder(t *testing.T) {
	// The floor must not reject a genuine render. Some videos carry 1278x720
	// rather than a full 1280, so it cannot key off the probe's nominal size.
	real := coverJPEG(1278, 720)
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg": {body: real},
	}}
	c := newCoverClient(t, rt)

	img, _, err := c.coverPicture(context.Background(), &youtube.Video{ID: testVideoID}, CoverArtFrame)
	if err != nil {
		t.Fatalf("coverPicture: %v", err)
	}
	if len(img) != len(real) {
		t.Errorf("got %d bytes, want the probed render (%d)", len(img), len(real))
	}
}

func TestCoverPictureTakesSDDefaultOverTheResizes(t *testing.T) {
	// A WEB ladder for a video with no maxres render lists only resizes that
	// answer AVIF. The walk takes the plain sddefault JPEG and never asks for one.
	sd := coverJPEG(640, 480)
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg": {body: sd},
		"https://i.ytimg.com/vi/" + testVideoID + "/hqdefault.jpg": {body: coverJPEG(480, 360)},
	}}
	for _, r := range webLadder(testVideoID, false) {
		rt.bodies[r.URL] = coverResponse{body: avifBytes}
	}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: webLadder(testVideoID, false)}

	img, note, err := c.coverPicture(context.Background(), v, CoverArtFrame)
	if err != nil || note != "" {
		t.Fatalf("coverPicture = %v, %q; want no error and no note", err, note)
	}
	if !bytes.Equal(img, sd) {
		t.Errorf("got %d bytes, want the sddefault JPEG (%d)", len(img), len(sd))
	}
	want := []string{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/hq720.jpg",
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg",
	}
	if !slices.Equal(rt.seen, want) {
		t.Errorf("requests = %v, want %v", rt.seen, want)
	}
}

func TestCoverPictureFallsToHQDefault(t *testing.T) {
	// VISIONOS lists only mqdefault for a video with no sddefault either.
	// hqdefault, which every video has, still beats it.
	hq := coverJPEG(480, 360)
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/hqdefault.jpg": {body: hq},
		"https://i.ytimg.com/vi/" + testVideoID + "/mqdefault.jpg": {body: coverJPEG(320, 180)},
	}}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{320, 180})}

	img, _, err := c.coverPicture(context.Background(), v, CoverArtFrame)
	if err != nil {
		t.Fatalf("coverPicture: %v", err)
	}
	if !bytes.Equal(img, hq) {
		t.Errorf("got %d bytes, want the hqdefault JPEG (%d)", len(img), len(hq))
	}
}

func TestCoverPictureKeepsTheLadderOverATinyHQDefault(t *testing.T) {
	// A few early uploads keep hqdefault at 130x97, under the mqdefault
	// VISIONOS lists and under the resizes WEB lists of hqdefault itself. The
	// probes miss, and the ladder's own rung is still embedded.
	tiny := coverJPEG(130, 97)
	mq := coverJPEG(320, 180)
	for name, tc := range map[string]struct {
		ladder []youtube.Thumbnail
		want   []byte
	}{
		"visionos": {ladder(testVideoID, [2]int{320, 180}), mq},
		"web":      {webLadder(testVideoID, false), tiny},
	} {
		t.Run(name, func(t *testing.T) {
			rt := &coverRoundTrip{bodies: map[string]coverResponse{
				"https://i.ytimg.com/vi/" + testVideoID + "/hqdefault.jpg": {body: tiny},
				"https://i.ytimg.com/vi/" + testVideoID + "/mqdefault.jpg": {body: mq},
			}}
			c := newCoverClient(t, rt)
			img, _, err := c.coverPicture(context.Background(), &youtube.Video{ID: testVideoID, Thumbnails: tc.ladder}, CoverArtFrame)
			if err != nil {
				t.Fatalf("coverPicture: %v", err)
			}
			if !bytes.Equal(img, tc.want) {
				t.Errorf("got %s, want %s", coverDims(img), coverDims(tc.want))
			}
		})
	}
}

func TestCoverPicturePassesOverAnImageTheEmbedCannotUse(t *testing.T) {
	// i.ytimg.com picks a resize's format from its signed directive, whatever
	// the URL's extension. The shaper reads neither AVIF nor WebP and an MP4
	// cannot label either, so such an answer counts as a miss.
	for name, body := range map[string][]byte{"avif": avifBytes, "webp": webpBytes} {
		t.Run(name, func(t *testing.T) {
			sd := coverJPEG(640, 480)
			rt := &coverRoundTrip{bodies: map[string]coverResponse{
				"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg": {body: body},
				"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg":     {body: sd},
			}}
			c := newCoverClient(t, rt)
			v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{1280, 720}, [2]int{640, 480})}

			img, note, err := c.coverPicture(context.Background(), v, CoverArtFrame)
			if err != nil || note != "" {
				t.Fatalf("coverPicture = %v, %q; want no error and no note", err, note)
			}
			if !bytes.Equal(img, sd) {
				t.Errorf("got %d bytes, want the sddefault JPEG (%d)", len(img), len(sd))
			}
		})
	}
}

func TestCoverPictureSkipsANonImageBody(t *testing.T) {
	listed := coverJPEG(640, 480)
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg": {body: []byte("<html>nope</html>")},
		"https://i.ytimg.com/vi/" + testVideoID + "/sddefault.jpg":     {body: listed},
	}}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480})}

	img, _, err := c.coverPicture(context.Background(), v, CoverArtFrame)
	if err != nil {
		t.Fatalf("coverPicture: %v", err)
	}
	if len(img) != len(listed) {
		t.Errorf("got %d bytes, want the sddefault body (%d)", len(img), len(listed))
	}
}

func TestCoverPictureReportsTheLastCause(t *testing.T) {
	rt := &coverRoundTrip{}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480}, [2]int{480, 360})}

	_, _, err := c.coverPicture(context.Background(), v, CoverArtFrame)
	if err == nil {
		t.Fatal("want an error when every candidate misses")
	}
	if !strings.Contains(err.Error(), "tried 4") {
		t.Errorf("error = %q, want it to name the attempt count", err)
	}
	// Candidates run best-first, so the last one is the humblest and the most
	// likely to exist; naming it is more useful than naming the first guess.
	if !strings.Contains(err.Error(), "hqdefault.jpg") {
		t.Errorf("error = %q, want the last candidate as the cause", err)
	}
}

func TestCoverPictureStopsOnRateLimit(t *testing.T) {
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg": {status: http.StatusTooManyRequests},
	}}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480})}

	_, _, err := c.coverPicture(context.Background(), v, CoverArtFrame)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("coverPicture = %v, want ErrRateLimited", err)
	}
	// The next candidate is the same host, so it would answer the same way.
	if len(rt.seen) != 1 {
		t.Errorf("requests = %v, want exactly 1", rt.seen)
	}
}

func TestCoverPictureHonorsACanceledContext(t *testing.T) {
	rt := &coverRoundTrip{}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := c.coverPicture(ctx, v, CoverArtFrame)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("coverPicture = %v, want context.Canceled", err)
	}
	if len(rt.seen) != 0 {
		t.Errorf("requests = %v, want none", rt.seen)
	}
}

func TestCoverPictureSquares(t *testing.T) {
	art := mediatest.JPEGBytes(mediatest.ArtTrackCover(1280, 720, 720, color.RGBA{A: 255}), 90)
	rt := &coverRoundTrip{bodies: map[string]coverResponse{
		"https://i.ytimg.com/vi/" + testVideoID + "/maxresdefault.jpg": {body: art},
	}}
	c := newCoverClient(t, rt)
	v := &youtube.Video{ID: testVideoID, Thumbnails: ladder(testVideoID, [2]int{640, 480})}

	img, note, err := c.coverPicture(context.Background(), v, CoverArtSquare)
	if err != nil || note != "" {
		t.Fatalf("coverPicture = %v, %q; want no error and no note", err, note)
	}
	w, h, derr := coverart.Dimensions(img)
	if derr != nil {
		t.Fatal(derr)
	}
	if w != h {
		t.Errorf("shaped cover = %dx%d, want a square", w, h)
	}
	if w < 716 || w > 724 {
		t.Errorf("shaped cover side = %d, want within 4px of the 720px art", w)
	}
}

func TestBestListedArea(t *testing.T) {
	// Area, not width: a square candidate can hold more pixels than a wider one.
	ts := []youtube.Thumbnail{{Width: 1280, Height: 720}, {Width: 1000, Height: 1000}, {Width: 0, Height: 0}}
	if got := bestListedArea(ts); got != 1000*1000 {
		t.Errorf("bestListedArea = %d, want %d", got, 1000*1000)
	}
	if got := bestListedArea(nil); got != 0 {
		t.Errorf("bestListedArea(nil) = %d, want 0", got)
	}
}
