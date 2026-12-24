package youtube

import (
	"fmt"
	"testing"
)

// webResizes is the tail of a WEB ladder, as the WEB client, the watch page,
// and a WaxSeal player context list it: four signed resizes of one rung, which
// i.ytimg.com answers as WebP or AVIF.
func webResizes(rung string) []Thumbnail {
	var out []Thumbnail
	for _, s := range [][2]int{{336, 188}, {246, 138}, {196, 110}, {168, 94}} {
		out = append(out, Thumbnail{
			URL:    fmt.Sprintf("https://i.ytimg.com/vi/dummyVideo0/%s.jpg?sqp=-oaymwE%dx%d&rs=AOn4CLsigned", rung, s[0], s[1]),
			Width:  s[0],
			Height: s[1],
		})
	}
	return out
}

func plainRung(name string, w, h int, query string) Thumbnail {
	return Thumbnail{URL: "https://i.ytimg.com/vi/dummyVideo0/" + name + ".jpg" + query, Width: w, Height: h}
}

// The ladders are the shapes each client lists, live on 2026-12-24. Only the
// 16:9 renders are free of the bars a widescreen picture has on a 4:3 canvas.
func TestCoverURL(t *testing.T) {
	const base = "https://i.ytimg.com/vi/dummyVideo0/"
	cases := []struct {
		name   string
		ladder []Thumbnail
		want   string
	}{
		{
			"web with maxres",
			append([]Thumbnail{{URL: "https://i.ytimg.com/vi_webp/dummyVideo0/maxresdefault.webp", Width: 1920, Height: 1080}}, webResizes("hqdefault")...),
			base + "maxresdefault.jpg",
		},
		{"web without hd", webResizes("hqdefault"), base + "mqdefault.jpg"},
		// A Short that lists frame 2 keeps it: the default names can hold
		// another picture.
		{
			"web short",
			append([]Thumbnail{plainRung("maxres2", 1920, 1080, "?sqp=-oaymwEmaxres&rs=AOn4CLsigned")}, webResizes("hq2")...),
			base + "maxres2.jpg",
		},
		{"web short without hd", webResizes("hq2"), base + "mq2.jpg"},
		{"visionos short", []Thumbnail{plainRung("hq720_2", 1280, 720, ""), plainRung("mq2", 320, 180, "")}, base + "hq720_2.jpg"},
		{"visionos hd", []Thumbnail{plainRung("hq720", 1280, 720, ""), plainRung("mqdefault", 320, 180, "")}, base + "hq720.jpg"},
		{"visionos without hd", []Thumbnail{plainRung("mqdefault", 320, 180, "")}, base + "mqdefault.jpg"},
		{
			"android_vr",
			[]Thumbnail{plainRung("sddefault", 640, 480, ""), plainRung("hqdefault", 480, 360, ""), plainRung("mqdefault", 320, 180, ""), plainRung("default", 120, 90, "")},
			base + "mqdefault.jpg",
		},
		{"ios", []Thumbnail{plainRung("sddefault", 640, 480, ""), plainRung("hqdefault", 480, 360, "")}, base + "mqdefault.jpg"},
		{"ios without sddefault", []Thumbnail{plainRung("hqdefault", 480, 360, "?sqp=-oaymwEhq&rs=AOn4CLsigned")}, base + "mqdefault.jpg"},
		{
			"ios short",
			[]Thumbnail{plainRung("sd2", 640, 480, "?sqp=-oaymwEsd&rs=AOn4CLsigned"), plainRung("hq2", 480, 360, "?sqp=-oaymwEhq&rs=AOn4CLsigned")},
			base + "mq2.jpg",
		},
		// About one WEB answer in 650 came without a ladder.
		{"no ladder", nil, base + "mqdefault.jpg"},
		// A replaced thumbnail's revision moves the URL when the picture changes.
		{
			"replaced thumbnail",
			[]Thumbnail{plainRung("hq720", 1280, 720, "?v=6ae4fb55"), plainRung("mqdefault", 320, 180, "?v=6ae4fb55")},
			base + "hq720.jpg?v=6ae4fb55",
		},
		{
			"replaced thumbnail, ios",
			[]Thumbnail{plainRung("sddefault", 640, 480, "?v=6ae4fb55"), plainRung("hqdefault", 480, 360, "?v=6ae4fb55")},
			base + "mqdefault.jpg?v=6ae4fb55",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := &Video{ID: "dummyVideo0", Thumbnails: tc.ladder}
			if got := v.CoverURL(); got != tc.want {
				t.Errorf("CoverURL() = %q, want %q", got, tc.want)
			}
		})
	}

	if got := (&Video{}).CoverURL(); got != "" {
		t.Errorf("CoverURL() of a video with no ID = %q, want none", got)
	}
}
