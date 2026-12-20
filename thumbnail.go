package waxtap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/colespringer/waxtap/v3/internal/coverart"
	"github.com/colespringer/waxtap/v3/internal/httpx"
	"github.com/colespringer/waxtap/v3/internal/iox"
	"github.com/colespringer/waxtap/v3/internal/ytimg"
	"github.com/colespringer/waxtap/v3/youtube"
)

// maxThumbnailBytes caps a fetched thumbnail. YouTube cover-art JPEGs are well
// under this; the cap guards against a hostile or mistaken response.
const maxThumbnailBytes = 16 << 20

// maxThumbnailAttempts caps the candidate walk at five requests: a probe for
// every standard rung a short ladder lacks, then the best rung it lists, which
// exists. The whole pass is best-effort and runs with the audio already on
// disk, so a miss costs a request, never the download.
const maxThumbnailAttempts = 5

// standardRungs are the renders i.ytimg.com keeps of each picture, best first,
// with the pixel area each is served at. hq720 exists for some videos that
// never got a maxres render, sddefault for most videos, and hqdefault for all
// of them, though a few early uploads keep it at 130x97.
var standardRungs = []struct {
	size ytimg.Size
	area int
}{
	{ytimg.Size{Name: "maxresdefault", Stem: "maxres"}, 1280 * 720},
	{ytimg.Size{Name: "hq720", Stem: "hq720_"}, 1280 * 720},
	{ytimg.Size{Name: "sddefault", Stem: "sd"}, 640 * 480},
	{ytimg.Size{Name: "hqdefault", Stem: "hq"}, 480 * 360},
}

// placeholderArea is the pixel area of the grey 120x90 image i.ytimg.com
// serves for a rung a video lacks. A probe must beat it even on an empty
// ladder, whose best listed area is 0: a player context from a provider that
// sends no ladder still yields a Video with an ID to probe from.
const placeholderArea = 120 * 90

// coverCandidate is one cover-art URL to try.
type coverCandidate struct {
	url string
	// probe marks a URL WaxTap synthesized rather than one YouTube listed. A
	// missing rung does not always 404: i.ytimg.com also answers 200 with the
	// grey placeholder, so a probe's response is only accepted when its header
	// dimensions beat minArea: the best listed area, which the probe was issued
	// to beat, or the placeholder's, whichever is larger. A real render can miss
	// it too: a few early uploads keep hqdefault at 130x97.
	probe   bool
	minArea int
}

// coverPicture fetches the cover art for v and shapes it per mode. It walks the
// candidates best-first and takes the first usable response, so a probe that
// misses costs one request rather than the picture.
//
// The returned note is non-empty when a picture was obtained but could not be
// shaped as asked; the bytes are still valid and still worth embedding. An error
// means no usable image was found at all.
func (c *Client) coverPicture(ctx context.Context, v *youtube.Video, mode CoverArtMode) ([]byte, string, error) {
	cands := thumbnailCandidates(v)
	if len(cands) == 0 {
		return nil, "", errors.New("the video carries no thumbnail")
	}

	var (
		img     []byte
		picked  coverCandidate
		lastErr error
		tried   int
	)
	for _, cand := range cands {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		tried++
		data, err := c.fetchThumbnail(ctx, cand.url)
		if err != nil {
			lastErr = err
			// The next candidate is the same host, so it would answer the same way
			// after another backoff, or hang for another whole window.
			if _, stalled := errors.AsType[*httpx.StallError](err); stalled || errors.Is(err, ErrRateLimited) {
				break
			}
			continue
		}
		// Anything else is a miss: the shaper reads no other format, and WaxLabel
		// refuses a WebP or AVIF cover in an MP4, tags and all.
		if !isJPEGOrPNG(data) {
			lastErr = fmt.Errorf("%s: not a JPEG or PNG", cand.url)
			continue
		}
		if cand.probe {
			w, h, derr := coverart.Dimensions(data)
			if derr != nil {
				lastErr = fmt.Errorf("%s: %w", cand.url, derr)
				continue
			}
			if w*h <= cand.minArea {
				lastErr = fmt.Errorf("%s: %dx%d is no larger than the listed ladder", cand.url, w, h)
				continue
			}
		}
		img, picked = data, cand
		break
	}
	if img == nil {
		// Report the last error, not the first: candidates are ordered best-first,
		// so the last one tried is the humblest and the most likely to exist.
		return nil, "", fmt.Errorf("tried %d thumbnail URLs, last: %w", tried, lastErr)
	}

	before := coverDims(img)
	note := ""
	if mode == CoverArtSquare {
		shaped, serr := coverart.Square(img)
		// Square never returns nil bytes: on failure it hands back its input along
		// with a report of the degraded result.
		img = shaped
		if serr != nil {
			note = fmt.Sprintf("embedded the cover art unshaped: %v", serr)
		}
	}
	c.log.DebugContext(ctx, "waxtap: embedding cover art",
		"url", picked.url, "probe", picked.probe, "before", before, "after", coverDims(img))
	return img, note, nil
}

// thumbnailCandidates returns the cover-art URLs to try, best first: probes for
// the standard rungs the listed ladder falls short of, then the ladder itself.
//
// A listed i.ytimg.com rung is asked for as its plain JPEG, the same picture: a
// WEB ladder lists a /vi_webp/ render and signed resizes, which i.ytimg.com
// answers as WebP or AVIF whatever the request accepts.
//
// The ladder is taken in slice order, which is largest-area-first: extraction is
// the only thing that ever fills Video.Thumbnails and it sorts in place before
// returning. Truncating to maxThumbnailAttempts keeps the probes and then the
// listed rungs that fit, so that ordering is what keeps the best of them, and
// re-sorting here would only repeat work the field's contract already
// guarantees. The cap leaves room for the best listed rung after all four
// probes: hqdefault beats every rung a ladder short of it lists, except on a
// few early uploads that keep it at 130x97.
func thumbnailCandidates(v *youtube.Video) []coverCandidate {
	best := bestListedArea(v.Thumbnails)
	out := probeRungs(v, best)
	for _, t := range v.Thumbnails {
		u := t.URL
		if r, ok := ytimg.Parse(u); ok {
			u = r.URL()
		}
		// A probe can name a rung the ladder lists, when the ladder declares it
		// smaller than it is: WEB lists hqdefault only at resized sizes. The
		// ladder proves the rung exists, so it is taken at any size, and a
		// repeat would spend an attempt to learn nothing.
		if i := slices.IndexFunc(out, func(c coverCandidate) bool { return c.url == u }); i >= 0 {
			out[i].probe = false
			continue
		}
		out = append(out, coverCandidate{url: u})
	}
	if len(out) > maxThumbnailAttempts {
		out = out[:maxThumbnailAttempts]
	}
	return out
}

// probeRungs returns probes for the standard rungs that beat the best listed
// area, so a ladder short of them still reaches the best render the video has.
// hq720 costs nothing when maxres lands, because it is only reached on the 404.
//
// The probes deliberately do not go into Video.Thumbnails: that field is the
// record of what YouTube reported, and a library caller iterating it must not
// receive a URL WaxTap guessed.
func probeRungs(v *youtube.Video, listedArea int) []coverCandidate {
	pic, ok := probeFrom(v)
	if !ok {
		return nil
	}
	var out []coverCandidate
	for _, r := range standardRungs {
		if r.area <= listedArea {
			break
		}
		out = append(out, coverCandidate{
			url:     pic.At(r.size).URL(),
			probe:   true,
			minArea: max(listedArea, placeholderArea),
		})
	}
	return out
}

// probeFrom returns a rung of the picture to probe for: the ladder's first
// i.ytimg.com rung, else the video's thumbnail by its own ID. Probes keep its
// frame, since a Short that lists frame 2 can keep a different picture under
// the default names.
//
// Falling back to v.ID matters most where the probe is most valuable: an empty
// ladder otherwise yields "the video carries no thumbnail" and a guessed
// rung is pure upside. The context path fills the ladder when its provider
// sends one, so this covers the providers that do not. The "do not guess for a
// foreign ladder" worry only applies to a caller-fabricated Video, which cannot
// reach here, since the embed pass is called only from the YouTube source with
// its own extracted video.
func probeFrom(v *youtube.Video) (ytimg.Rung, bool) {
	for _, t := range v.Thumbnails {
		if r, ok := ytimg.Parse(t.URL); ok {
			return r, true
		}
	}
	if ytimg.IsVideoID(v.ID) {
		return ytimg.Rung{ID: v.ID}, true
	}
	return ytimg.Rung{}, false
}

// bestListedArea returns the largest pixel area YouTube listed, or 0 for an
// empty or sizeless ladder.
func bestListedArea(ts []youtube.Thumbnail) int {
	best := 0
	for _, t := range ts {
		if t.Width > 0 && t.Height > 0 {
			best = max(best, t.Width*t.Height)
		}
	}
	return best
}

// isJPEGOrPNG reports whether data opens with a JPEG or a PNG signature.
func isJPEGOrPNG(data []byte) bool {
	return bytes.HasPrefix(data, []byte{0xFF, 0xD8, 0xFF}) || bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
}

// coverDims renders an image's pixel size for a log line, or "unknown" for bytes
// the stdlib cannot read a header from.
func coverDims(data []byte) string {
	w, h, err := coverart.Dimensions(data)
	if err != nil {
		return "unknown"
	}
	return fmt.Sprintf("%dx%d", w, h)
}

// fetchThumbnail downloads a thumbnail image over the shared HTTP client, capped.
// It runs under the same stall guard as the media transfer: the walk's context
// is the job's, with no deadline of its own, so a host that answers and then
// sends nothing would otherwise hold the job until the caller gives up.
func (c *Client) fetchThumbnail(ctx context.Context, url string) ([]byte, error) {
	ctx, watch := httpx.WithStallWatch(ctx, httpx.StallTimeout(c.opts.Timeouts.Stall))
	defer watch.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// Every failure names the URL: the walk reports one cause for several
	// candidates, so a bare status or stall would not say which rung it was.
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, watch.Err(err))
	}
	resp.Body = watch.Body(resp.Body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	data, err := iox.ReadAllCapped(resp.Body, maxThumbnailBytes, "thumbnail")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	return data, nil
}
