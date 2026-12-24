package youtube

import "github.com/colespringer/waxtap/v3/internal/ytimg"

// CoverURL returns a URL that serves the video's thumbnail as a widescreen
// JPEG, or "" for a Video without a YouTube ID. It sends no request.
//
// It names the largest 16:9 render the ladder lists, else mqdefault, the 16:9
// render every video has: the others are 4:3, with bars around a widescreen
// picture. So the cover is 320x180 for a video with no HD thumbnail, and for
// any video on an ANDROID_VR or IOS ladder, which does not say when an HD one
// exists. A 4:3 video's cover is the middle of its frame, or for a few early
// uploads the whole frame between pillars. The 4:3 renders a client lists are
// in Thumbnails. An embedded cover can be larger: the embed pass probes for
// renders the ladder leaves out.
func (v *Video) CoverURL() string {
	picture := ytimg.Rung{ID: v.ID}
	for _, t := range v.Thumbnails {
		r, ok := ytimg.Parse(t.URL)
		if !ok {
			continue
		}
		if r.Wide() {
			return r.URL()
		}
		if picture.Name == "" {
			picture = r // the first listed, whose frame mqdefault keeps
		}
	}
	if !ytimg.IsVideoID(picture.ID) {
		return ""
	}
	return picture.At(ytimg.MQDefault).URL()
}
