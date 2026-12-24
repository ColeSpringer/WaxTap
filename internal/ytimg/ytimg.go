// Package ytimg reads and builds the thumbnail URLs i.ytimg.com serves.
package ytimg

import (
	"net/url"
	"strings"
)

// Rung is one image i.ytimg.com serves for a video, such as "maxresdefault"
// or "hq720_2".
type Rung struct {
	ID   string // the video's ID
	Name string // the render's file name without its extension
	// Version is the URL's v parameter, or "": the picture's ETag in hex,
	// which YouTube puts on some ladders, a past livestream's among them.
	// i.ytimg.com serves the same bytes without it; keeping it moves the URL
	// when the picture changes.
	Version string
}

// Parse splits an i.ytimg.com thumbnail URL into its rung. Both the /vi/ and
// /vi_webp/ families are accepted, whatever the extension and query; ok is
// false for any other URL.
func Parse(raw string) (r Rung, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return Rung{}, false
	}
	host := strings.ToLower(u.Hostname())
	if host != "ytimg.com" && !strings.HasSuffix(host, ".ytimg.com") {
		return Rung{}, false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 3 || (parts[0] != "vi" && parts[0] != "vi_webp") || !IsVideoID(parts[1]) {
		return Rung{}, false
	}
	name, _, _ := strings.Cut(parts[2], ".")
	if name == "" {
		return Rung{}, false
	}
	return Rung{ID: parts[1], Name: name, Version: u.Query().Get("v")}, true
}

// Frame returns the picture the rung shows: "" for the video's thumbnail,
// whose renders take default names (hqdefault, hq720), or the number of a
// frame YouTube picked from the video (the 2 of hq2 and hq720_2). A Short's
// ladder can list frame 2, which need not match the thumbnail.
func (r Rung) Frame() string {
	if r.Name == "hq720" {
		return ""
	}
	i := len(r.Name)
	for i > 0 && r.Name[i-1] >= '0' && r.Name[i-1] <= '9' {
		i--
	}
	return r.Name[i:]
}

// Wide reports whether the rung is drawn on i.ytimg.com's 16:9 canvas. The
// other renders are 4:3, with bars around a widescreen picture.
func (r Rung) Wide() bool {
	return strings.HasPrefix(r.Name, "maxres") ||
		strings.HasPrefix(r.Name, "hq720") ||
		strings.HasPrefix(r.Name, "mq")
}

// Size is a render i.ytimg.com keeps of each picture, named after the picture
// it shows.
type Size struct {
	Name string // the render of the video's thumbnail, such as "hqdefault"
	Stem string // what a frame number follows, such as the "hq" of hq2
}

// MQDefault is the 320x180 render, the one 16:9 size every video has.
var MQDefault = Size{Name: "mqdefault", Stem: "mq"}

// At returns the rung of size s that shows r's picture.
func (r Rung) At(s Size) Rung {
	name := s.Name
	if f := r.Frame(); f != "" {
		name = s.Stem + f
	}
	return Rung{ID: r.ID, Name: name, Version: r.Version}
}

// URL returns the rung's plain JPEG: the /vi/ family with no signed resize
// query, which i.ytimg.com serves as a JPEG for every rung, whatever the
// request accepts.
func (r Rung) URL() string {
	u := "https://i.ytimg.com/vi/" + r.ID + "/" + r.Name + ".jpg"
	if r.Version != "" {
		u += "?v=" + url.QueryEscape(r.Version)
	}
	return u
}

// IsVideoID reports whether s is shaped like a YouTube video ID: exactly 11
// characters from the base64url alphabet.
func IsVideoID(s string) bool {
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
