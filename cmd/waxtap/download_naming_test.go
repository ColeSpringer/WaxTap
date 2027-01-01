package main

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/potoken"
)

// A listing leaves an entry's author empty where YouTube does not name it, a
// one-channel playlist under another --hl for one. A template that prints the
// author then looks the video up, as one that prints the itag does, and any
// other template still costs no request.
func TestNamingDataLooksUpAMissingAuthor(t *testing.T) {
	for _, tc := range []struct {
		name, template, author string
		playerFails            bool
		want                   string
	}{
		{"missing and printed", "{author} - {id}.{ext}", "", false, "T - dummyVideo0.mp3"},
		{"missing and not printed", "{title}.{ext}", "", true, "Listed.mp3"},
		{"listed", "{author} - {id}.{ext}", "Listed Author", true, "Listed Author - dummyVideo0.mp3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := previewEnv(t, 0, 1, tc.playerFails)
			df := &downloadFlags{template: tc.template, format: "mp3"}
			td, err := env.namingData(context.Background(), "dummyVideo0", df, "Listed", tc.author, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got := expandTemplate(tc.template, td); got != tc.want {
				t.Errorf("name = %q, want %q", got, tc.want)
			}
		})
	}
}

// creditedPlayerJSON is previewPlayerJSON uploaded by an artist's VEVO channel.
var creditedPlayerJSON = strings.Replace(previewPlayerJSON, `"author": "T"`, `"author": "SmallArtistVEVO", "channelId": "UCvvvvvvvvvvvvvvvvvvvvvv"`, 1)

// creditedWatchPage is that video's page, which credits the artist's own channel.
var creditedWatchPage = `<script>var ytInitialPlayerResponse = ` + creditedPlayerJSON + `;</script><script>var ytInitialData = ` +
	`{"contents":{"twoColumnWatchNextResults":{"results":{"results":{"contents":[{"videoSecondaryInfoRenderer":{"owner":{"videoOwnerRenderer":` +
	`{"title":{"runs":[{"text":"Small Artist","navigationEndpoint":{"browseEndpoint":{"browseId":"UCaaaaaaaaaaaaaaaaaaaaaa"}}}]}}}}}]}}}}};</script>`

// creditedEnv builds an appEnv whose /player answers player and whose watch
// page is creditedWatchPage, and counts that page's fetches.
func creditedEnv(t *testing.T, player string) (env *appEnv, pages *int) {
	t.Helper()
	pages = new(int)
	client, err := waxtap.New(waxtap.Options{HTTPClient: &http.Client{Transport: previewRoundTrip(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusNotFound, ""
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/player"):
			status, body = http.StatusOK, player
		case r.URL.Path == "/watch":
			*pages++
			status, body = http.StatusOK, creditedWatchPage
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	return &appEnv{client: client, cfg: &appConfig{}, out: io.Discard, errOut: io.Discard, notes: &noteCollector{}}, pages
}

// A listing names the channel YouTube credits, so a video downloaded on its own
// is named for that one too. Only its page says which it is, and the page is
// fetched only to print an {author} nothing else named, never under
// --no-fallback.
func TestNamingDataNamesTheCreditedChannel(t *testing.T) {
	for _, tc := range []struct {
		name, template, author string
		noFallback             bool
		want                   string
		pages                  int
	}{
		{"alone", "{author} - {id}.{ext}", "", false, "Small Artist - dummyVideo0.mp3", 1},
		{"alone under --no-fallback", "{author} - {id}.{ext}", "", true, "SmallArtistVEVO - dummyVideo0.mp3", 0},
		{"from a listing", "{author} - {itag}.{ext}", "Small Artist", false, "Small Artist - 251.mp3", 0},
		{"with no author printed", "{title} - {itag}.{ext}", "", false, "Listed - 251.mp3", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, pages := creditedEnv(t, creditedPlayerJSON)
			df := &downloadFlags{template: tc.template, format: "mp3", noFallback: tc.noFallback}
			td, err := env.namingData(context.Background(), "dummyVideo0", df, "Listed", tc.author, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := expandTemplate(tc.template, td); got != tc.want {
				t.Errorf("name = %q, want %q", got, tc.want)
			}
			if *pages != tc.pages {
				t.Errorf("watch-page fetches = %d, want %d", *pages, tc.pages)
			}
		})
	}
}

// The lookup that names a download reads under the download's own
// --no-fallback: a video the clients refuse is not looked up on its page.
func TestNamingDataHonorsNoFallback(t *testing.T) {
	for _, noFallback := range []bool{false, true} {
		env, pages := creditedEnv(t, `{"playabilityStatus": {"status": "ERROR", "reason": "Video unavailable"}}`)
		df := &downloadFlags{template: "{title}.{ext}", format: "mp3", noFallback: noFallback}
		_, err := env.namingData(context.Background(), "dummyVideo0", df, "", "", 0)
		if refused := err != nil; refused != noFallback {
			t.Errorf("noFallback %v: err = %v", noFallback, err)
		}
		if fetched := *pages > 0; fetched == noFallback {
			t.Errorf("noFallback %v: watch-page fetches = %d", noFallback, *pages)
		}
	}
}

// A video the clients and the page both refuse is one the configured player
// context still delivers, so the context names it too: the run must not end
// before the download it would have made.
func TestNamingDataAsksThePlayerContext(t *testing.T) {
	const refused = `{"playabilityStatus": {"status": "LOGIN_REQUIRED", "reason": "Sign in to confirm you\u2019re not a bot"}}`
	for _, noFallback := range []bool{false, true} {
		client, err := waxtap.New(waxtap.Options{
			HTTPClient: &http.Client{Transport: previewRoundTrip(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusNotFound, ""
				switch {
				case strings.HasSuffix(r.URL.Path, "/v1/player"):
					status, body = http.StatusOK, refused
				case r.URL.Path == "/watch":
					status, body = http.StatusOK, "<script>var ytInitialPlayerResponse = "+refused+";</script>"
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})},
			POTokenProvider: potoken.ProviderFunc(func(context.Context, potoken.Request) (potoken.Response, error) {
				return potoken.Response{Token: "t"}, nil
			}),
			PlayerContextProvider: potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
				return potoken.PlayerContext{
					ServerAbrURL: "https://r1.googlevideo.com/videoplayback?expire=9999999999", UstreamerConfig: "Q0FFU0FnZ0I=", VisitorData: "CgtWSVNJVE9SXzAh",
					Title: "Night Drive", Author: "Small Artist", ChannelID: "UCaaaaaaaaaaaaaaaaaaaaaa", LengthSeconds: 100,
					AudioFormats: []potoken.PlayerContextFormat{{Itag: 251, LMT: "1", MimeType: `audio/webm; codecs="opus"`, Bitrate: 130000, AudioChannels: 2}},
				}, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		env := &appEnv{client: client, cfg: &appConfig{}, out: io.Discard, errOut: io.Discard, notes: &noteCollector{}}
		df := &downloadFlags{template: "{author} - {title} [{itag}].{ext}", noFallback: noFallback}
		td, err := env.namingData(context.Background(), "dummyVideo0", df, "", "", 0)
		if err != nil {
			t.Errorf("noFallback %v: %v", noFallback, err)
			continue
		}
		if got, want := expandTemplate(df.template, td), "Small Artist - Night Drive [251].webm"; got != want {
			t.Errorf("noFallback %v: name = %q, want %q", noFallback, got, want)
		}
	}
}

// A page that could not be read leaves the credit unknown, so the file is named
// for the uploader and the run says so: the next one may name it otherwise.
func TestNamingDataNotesAnUnreadCredit(t *testing.T) {
	for _, tc := range []struct {
		name, author string
		noFallback   bool
		want         []string
	}{
		{"alone", "", false, []string{string(noteCreditUnchecked)}},
		{"alone under --no-fallback", "", true, nil},
		{"from a listing", "Small Artist", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := previewEnv(t, 0, 1, false) // serves no watch page
			df := &downloadFlags{template: "{author} - {itag}.{ext}", format: "mp3", noFallback: tc.noFallback}
			if _, err := env.namingData(context.Background(), "dummyVideo0", df, "Listed", tc.author, 0); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, n := range env.notesJSON() {
				got = append(got, n.Code)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("notes = %v, want %v", got, tc.want)
			}
		})
	}
}
