package waxtap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/colespringer/waxtap/v3/internal/coverart"
	"github.com/colespringer/waxtap/v3/internal/httpx"
	"github.com/colespringer/waxtap/v3/internal/iox"
	"github.com/colespringer/waxtap/v3/youtube"
)

// maxThumbnailBytes caps a fetched thumbnail. YouTube cover-art JPEGs are well
// under this; the cap guards against a hostile or mistaken response.
const maxThumbnailBytes = 16 << 20

// maxThumbnailAttempts caps the candidate walk at four requests, enough for
// every standard rung a short ladder is probed for. The last of them exists for
// every video. The whole pass is best-effort and runs with the audio already on
// disk, so a miss costs a request, never the download.
const maxThumbnailAttempts = 4

// standardRungs are the renders i.ytimg.com keeps under fixed names, best
// first, with the pixel area each is served at. hq720 exists for some videos
// that never got a maxres render, sddefault for most videos, and hqdefault for
// all of them.
var standardRungs = []struct {
	name string
	area int
}{
	{"maxresdefault", 1280 * 720},
	{"hq720", 1280 * 720},
	{"sddefault", 640 * 480},
	{"hqdefault", 480 * 360},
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
	// to beat, or the placeholder's, whichever is larger.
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
// guarantees. A ladder short of hqdefault gets four probes and no listed rung,
// which loses nothing: every video has hqdefault, and it beats every rung that
// ladder lists.
func thumbnailCandidates(v *youtube.Video) []coverCandidate {
	best := bestListedArea(v.Thumbnails)
	out := probeRungs(v, best)
	for _, t := range v.Thumbnails {
		u := t.URL
		if id, name := ytimgRung(u); id != "" {
			u = rungURL(id, name)
		}
		// A probe can name a URL the ladder also lists, when a rung declares a size
		// smaller than the endpoint it points at, and a WEB ladder lists one rung
		// at four signed sizes. A repeat would spend an attempt to learn nothing.
		if containsURL(out, u) {
			continue
		}
		out = append(out, coverCandidate{url: u})
	}
	if len(out) > maxThumbnailAttempts {
		out = out[:maxThumbnailAttempts]
	}
	return out
}

// containsURL reports whether cs already names url. A linear scan beats a set for
// a list this short, capped at maxThumbnailAttempts plus the probes.
func containsURL(cs []coverCandidate, url string) bool {
	return slices.ContainsFunc(cs, func(c coverCandidate) bool { return c.url == url })
}

// probeRungs returns probes for the standard rungs that beat the best listed
// area, so a ladder short of them still reaches the best render the video has.
// hq720 costs nothing when maxres lands, because it is only reached on the 404.
//
// The probes deliberately do not go into Video.Thumbnails: that field is the
// record of what YouTube reported, and a library caller iterating it must not
// receive a URL WaxTap guessed.
func probeRungs(v *youtube.Video, listedArea int) []coverCandidate {
	id := coverVideoID(v)
	if id == "" {
		return nil
	}
	var out []coverCandidate
	for _, r := range standardRungs {
		if r.area <= listedArea {
			break
		}
		out = append(out, coverCandidate{
			url:     rungURL(id, r.name),
			probe:   true,
			minArea: max(listedArea, placeholderArea),
		})
	}
	return out
}

// coverVideoID returns the ID to build probe URLs from: the one a ytimg URL in
// the ladder already carries, else the video's own ID.
//
// Falling back to v.ID matters most where the probe is most valuable: an empty
// ladder otherwise yields "the video carries no thumbnail" and a guessed
// rung is pure upside. The context path fills the ladder when its provider
// sends one, so this covers the providers that do not. The "do not guess for a
// foreign ladder" worry only applies to a caller-fabricated Video, which cannot
// reach here, since the embed pass is called only from the YouTube source with
// its own extracted video.
func coverVideoID(v *youtube.Video) string {
	for _, t := range v.Thumbnails {
		if id, _ := ytimgRung(t.URL); id != "" {
			return id
		}
	}
	if looksLikeVideoID(v.ID) {
		return v.ID
	}
	return ""
}

// ytimgRung splits an i.ytimg.com thumbnail URL into its video ID and rung name
// ("maxresdefault", "hq720_2"), or returns two empty strings. Both the /vi/
// and /vi_webp/ families are accepted, whatever the extension and query.
func ytimgRung(raw string) (id, name string) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "ytimg.com" && !strings.HasSuffix(host, ".ytimg.com") {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 3 || (parts[0] != "vi" && parts[0] != "vi_webp") || !looksLikeVideoID(parts[1]) {
		return "", ""
	}
	name, _, _ = strings.Cut(parts[2], ".")
	if name == "" {
		return "", ""
	}
	return parts[1], name
}

// rungURL returns a rung's plain JPEG: the /vi/ family, with no signed resize
// query, which i.ytimg.com serves as a JPEG for every rung.
func rungURL(id, name string) string {
	return "https://i.ytimg.com/vi/" + id + "/" + name + ".jpg"
}

// looksLikeVideoID reports whether s is shaped like a YouTube video ID: exactly
// 11 characters from the base64url alphabet.
func looksLikeVideoID(s string) bool {
	if len(s) != 11 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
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
