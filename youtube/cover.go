package youtube

import "github.com/colespringer/waxtap/v3/internal/ytimg"

// CoverURL returns a URL that serves the video's thumbnail as a JPEG, or ""
// when the ladder lists no i.ytimg.com rung. It sends no request.
//
// It names the plain JPEG of the ladder's largest rung, the render
// Thumbnails[0].URL shows, which on a WEB ladder can serve WebP or AVIF
// whatever the request accepts. Without an HD render a WEB ladder lists
// hqdefault cropped to 16:9, so a widescreen video's plain hqdefault keeps
// the letterbox the crop took off. An embedded cover can be larger: the embed
// pass probes for renders the ladder leaves out.
func (v *Video) CoverURL() string {
	for _, t := range v.Thumbnails {
		if r, ok := ytimg.Parse(t.URL); ok {
			return r.URL()
		}
	}
	return ""
}
