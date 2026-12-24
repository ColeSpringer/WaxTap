package youtube

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxtap/v3/waxerr"
)

// listedAt is when the parser tests read their page.
var listedAt = time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC)

// TestParseBrowseInitial_LockupShape covers the 2025 A/B layout: items served
// directly in the item section as lockupViewModel, one level shallower than
// the legacy playlistVideoListRenderer wrapper.
func TestParseBrowseInitial_LockupShape(t *testing.T) {
	meta, items, token, err := parseBrowseInitial(readFixture(t, "playlist_browse_lockup.json"))
	if err != nil {
		t.Fatal(err)
	}
	if meta.title != "Lockup Playlist" {
		t.Errorf("title = %q", meta.title)
	}
	if meta.author != "Owner Name" {
		t.Errorf("author = %q", meta.author)
	}
	if token != "LOCKUP_CONT_1" {
		t.Errorf("token = %q, want LOCKUP_CONT_1", token)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}

	e0, err := items[0].toEntry(0, listedAt)
	if err != nil {
		t.Fatal(err)
	}
	want := PlaylistEntry{VideoID: "dummyVideo0", Title: "Song A", Author: "Artist A", Duration: 3 * time.Minute, Index: 0,
		PublishDate: listedAt.AddDate(-1, 0, 0), PublishPrecision: PrecisionYear}
	if e0 != want {
		t.Errorf("entry0 = %+v, want %+v", e0, want)
	}

	// The second lockup has no metadata rows or badge: author and duration are
	// best-effort and stay zero rather than failing the entry.
	e1, err := items[1].toEntry(1, listedAt)
	if err != nil {
		t.Fatal(err)
	}
	if e1.VideoID != "dummyVideo1" || e1.Title != "Song B" {
		t.Errorf("entry1 = %+v", e1)
	}
	if e1.Author != "" || e1.Duration != time.Hour+2*time.Minute+3*time.Second {
		t.Errorf("entry1 author/duration = %q/%v", e1.Author, e1.Duration)
	}
}

// An uploads feed as YouTube lists it. Every entry links its channel and says
// how old it is, except a live or scheduled one. A collaboration joins its
// channels' names with no link, and the dialog behind their avatars lists them
// apart, the uploader first. A 360° badge is a third row with no parts. A
// station, a channel's round-the-clock stream, has a content type of its own and
// an ordinary video ID.
func TestParseBrowseInitial_UploadsFeed(t *testing.T) {
	_, items, token, err := parseBrowseInitial(readFixture(t, "playlist_browse_lockup_uploads.json"))
	if err != nil {
		t.Fatal(err)
	}
	if token != "UPLOADS_CONT_1" {
		t.Errorf("token = %q, want UPLOADS_CONT_1", token)
	}
	at := func(m time.Month, d, h int) time.Time { return time.Date(2026, m, d, h, 30, 0, 0, time.UTC) }
	want := []PlaylistEntry{
		{VideoID: "dummyVideo0", Title: "Video A", Duration: 100 * time.Second, PublishDate: at(12, 23, 21), PublishPrecision: PrecisionHour},
		{VideoID: "dummyVideo1", Title: "Stream B", Duration: 4881 * time.Second, PublishDate: at(12, 22, 15), PublishPrecision: PrecisionDay},
		{VideoID: "dummyVideo2", Title: "Live C", LiveStatus: LiveNow},
		{VideoID: "dummyVideo3", Title: "Upcoming D", LiveStatus: LiveUpcoming},
		{VideoID: "dummyVideo4", Title: "Collaboration E", Duration: 166 * time.Second, PublishDate: at(11, 24, 15), PublishPrecision: PrecisionMonth},
		{VideoID: "dummyVideo5", Title: "Spherical F", Duration: 86 * time.Second, PublishDate: at(4, 24, 15), PublishPrecision: PrecisionMonth},
		{VideoID: "dummyVideo6", Title: "Station G", LiveStatus: LiveNow},
	}
	if len(items) != len(want) {
		t.Fatalf("items = %d, want %d", len(items), len(want))
	}
	for i, w := range want {
		w.Index, w.Author, w.ChannelID = i, "Channel A", "UCaaaaaaaaaaaaaaaaaaaaaa"
		got, err := items[i].toEntry(i, listedAt)
		if err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Errorf("entry %d = %+v\nwant %+v", i, got, w)
		}
	}
}

// YouTube leaves the channel's row off some entries, so the views and the age
// come first, and off a TV episode, which says which one it is and no age. The
// avatar still names and links the channel.
func TestParseBrowseInitial_EntriesWithoutAChannelRow(t *testing.T) {
	body := readFixture(t, "playlist_browse_lockup_channelless.json")
	meta, items, _, err := parseBrowseInitial(body)
	if err != nil {
		t.Fatal(err)
	}
	if meta.author != "Owner Name" {
		t.Errorf("author = %q, want the sidebar's owner", meta.author)
	}
	const channelA, showB = "UCaaaaaaaaaaaaaaaaaaaaaa", "UCbbbbbbbbbbbbbbbbbbbbbb"
	age := listedAt.AddDate(-17, 0, 0)
	want := []PlaylistEntry{
		{VideoID: "dummyVideo0", Title: "Lecture 1", Author: "Channel A", ChannelID: channelA, Duration: 2862 * time.Second, Index: 0, PublishDate: age, PublishPrecision: PrecisionYear},
		{VideoID: "dummyVideo1", Title: "Lecture 2", Author: "Channel A", ChannelID: channelA, Duration: 2389 * time.Second, Index: 1, PublishDate: age, PublishPrecision: PrecisionYear},
		{VideoID: "dummyVideo2", Title: "Episode 2", Author: "Show B", ChannelID: showB, Duration: 3544 * time.Second, Index: 2},
	}
	if len(items) != len(want) {
		t.Fatalf("items = %d, want %d", len(items), len(want))
	}
	for i, w := range want {
		if got, err := items[i].toEntry(i, listedAt); err != nil || got != w {
			t.Errorf("entry %d = %+v, %v\nwant %+v", i, got, err, w)
		}
	}

	// The avatar's label is worded in HL. Read in English alone, it leaves the
	// name empty rather than wrong.
	_, items, _, err = parseBrowseInitial(bytes.ReplaceAll(body, []byte("Go to channel Channel A"), []byte("Zu Kanal „Channel A“")))
	if err != nil {
		t.Fatal(err)
	}
	if e, err := items[0].toEntry(0, listedAt); err != nil || e.Author != "" || e.ChannelID != channelA {
		t.Errorf("in German: channel = %q (%s), %v; want the ID alone", e.Author, e.ChannelID, err)
	}
}

// YouTube still lays some playlists out as a playlistVideoListRenderer. An item
// there states its age in videoInfo, a collaboration's byline opens the same
// dialog a lockup's avatars do, and the page words its owner "by NAME".
func TestParseBrowseInitial_VideoListLayout(t *testing.T) {
	meta, items, token, err := parseBrowseInitial(readFixture(t, "playlist_browse_videolist.json"))
	if err != nil {
		t.Fatal(err)
	}
	if meta.author != "Owner Name" || token != "OLD_CONT_1" {
		t.Errorf("author = %q, token = %q, want the bare name and OLD_CONT_1", meta.author, token)
	}
	want := []PlaylistEntry{
		{VideoID: "dummyVideo0", Title: "Song A", Duration: 217 * time.Second, PublishDate: listedAt.AddDate(-9, 0, 0)},
		{VideoID: "dummyVideo1", Title: "Collaboration B", Duration: 232 * time.Second, PublishDate: listedAt.AddDate(-4, 0, 0)},
	}
	if len(items) != len(want) {
		t.Fatalf("items = %d, want %d", len(items), len(want))
	}
	for i, w := range want {
		w.Index, w.Author, w.ChannelID, w.PublishPrecision = i, "Channel A", "UCaaaaaaaaaaaaaaaaaaaaaa", PrecisionYear
		if got, err := items[i].toEntry(i, listedAt); err != nil || got != w {
			t.Errorf("entry %d = %+v, %v\nwant %+v", i, got, err, w)
		}
	}
}

// A listing resumed on a later page of that layout reads the owner there.
func TestParseBrowseContinuation_VideoListOwner(t *testing.T) {
	page := func(item string) []byte {
		return []byte(`{"metadata": {"playlistMetadataRenderer": {"title": "List"}},
			"sidebar": {"playlistSidebarRenderer": {"items": [{"playlistSidebarSecondaryInfoRenderer": {"videoOwner": {"videoOwnerRenderer": {"title": {"runs": [{"text": "by Owner Name"}]}}}}}]}},
			"onResponseReceivedActions": [{"appendContinuationItemsAction": {"continuationItems": [` + item + `]}}]}`)
	}
	for _, tc := range []struct{ name, item, want string }{
		{"video list", `{"playlistVideoRenderer": {"videoId": "ccccccccccc", "title": {"runs": [{"text": "Song C"}]}, "lengthSeconds": "300"}}`, "Owner Name"},
		// The lockup layout states the bare name, so there it is the channel's own.
		{"lockups", `{"lockupViewModel": {"contentId": "dummyVideo2", "metadata": {"lockupMetadataViewModel": {"title": {"content": "Song C"}}}}}`, "by Owner Name"},
	} {
		meta, _, _, err := parseBrowseContinuation(page(tc.item))
		if err != nil {
			t.Fatal(err)
		}
		if meta.author != tc.want {
			t.Errorf("%s: author = %q, want %q", tc.name, meta.author, tc.want)
		}
	}
}

// Under another HL the ages and the upcoming badge are words the parser does
// not read, so the entries come back undated and unmarked. The channels do not
// depend on the wording, a collaboration's included.
func TestParseBrowseInitial_UploadsFeedInGerman(t *testing.T) {
	body := strings.NewReplacer(
		"18 hours ago", "vor 18 Stunden",
		"Streamed 2 days ago", "vor 2 Tagen gestreamt",
		"3.5K watching", "3518 aktive Zuschauer",
		"8 waiting", "8 warten",
		`Scheduled for 12/28/26, 11:00\u202fAM`, "Geplant für: 28.12.26, 11:00",
		`"Upcoming"`, `"Anstehend"`,
		"Channel A and Channel B", "Channel A und Channel B",
		"1 month ago", "vor 1 Monat",
		"8 months ago", "vor 8 Monaten",
	).Replace(string(readFixture(t, "playlist_browse_lockup_uploads.json")))
	_, items, _, err := parseBrowseInitial([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	for i, it := range items {
		e, err := it.toEntry(i, listedAt)
		if err != nil {
			t.Fatal(err)
		}
		if !e.PublishDate.IsZero() || e.PublishPrecision != PrecisionUnknown || e.LiveStatus == LiveUpcoming {
			t.Errorf("entry %d = %v (%v), live status %v; want no date and no upcoming mark", i, e.PublishDate, e.PublishPrecision, e.LiveStatus)
		}
		if e.Author != "Channel A" || e.ChannelID != "UCaaaaaaaaaaaaaaaaaaaaaa" {
			t.Errorf("entry %d channel = %q (%s), want Channel A's", i, e.Author, e.ChannelID)
		}
	}
}

// Some channels' names end in a space on a listing, where the player trims them:
// in the page's header, and in its title, as much as on an entry.
func TestParseBrowseInitial_NamesAreTrimmed(t *testing.T) {
	body := strings.ReplaceAll(string(readFixture(t, "playlist_browse_lockup_uploads.json")), `Channel A"`, `Channel A "`)
	meta, items, _, err := parseBrowseInitial([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if meta.author != "Channel A" || meta.title != "Uploads from Channel A" {
		t.Errorf("playlist = %q by %q, want no space at the end", meta.title, meta.author)
	}
	for _, i := range []int{0, 4} { // an ordinary entry and the collaboration
		if e, err := items[i].toEntry(i, listedAt); err != nil || e.Author != "Channel A" {
			t.Errorf("entry %d Author = %q, %v; want %q", i, e.Author, err, "Channel A")
		}
	}
}

// Only a canonical channel ID is reported as one, from either place a lockup
// links a channel.
func TestToEntry_LockupChannelIDIsChecked(t *testing.T) {
	fixture := string(readFixture(t, "playlist_browse_lockup_uploads.json"))
	for _, bad := range []string{"FEwhat_to_watch", "UCtruncated"} {
		_, items, _, err := parseBrowseInitial([]byte(strings.ReplaceAll(fixture, "UCaaaaaaaaaaaaaaaaaaaaaa", bad)))
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range []int{0, 4} { // an ordinary entry and the collaboration
			e, err := items[i].toEntry(i, listedAt)
			if err != nil {
				t.Fatal(err)
			}
			if e.ChannelID != "" || e.Author != "Channel A" {
				t.Errorf("entry %d linked to %s: channel = %q (%q), want the name and no ID", i, bad, e.Author, e.ChannelID)
			}
		}
	}
}

// TestParseBrowseContinuation_LockupShape covers lockup items and the
// view-model continuation marker on a continuation page.
func TestParseBrowseContinuation_LockupShape(t *testing.T) {
	_, items, token, err := parseBrowseContinuation(readFixture(t, "playlist_continuation_lockup.json"))
	if err != nil {
		t.Fatal(err)
	}
	if token != "LOCKUP_CONT_2" {
		t.Errorf("token = %q, want LOCKUP_CONT_2 (continuationItemViewModel)", token)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	e, err := items[0].toEntry(0, listedAt)
	if err != nil {
		t.Fatal(err)
	}
	if e.VideoID != "dummyVideo2" || e.Title != "Song C" || e.Author != "Artist C" {
		t.Errorf("entry = %+v", e)
	}
}

// TestParseBrowseInitial_UnknownShapeIsParseError is the Finding 3 case: a
// valid playlist (header parses) whose items use a renderer WaxTap has never
// seen must read as a stale parser, not as a bad or empty playlist id.
func TestParseBrowseInitial_UnknownShapeIsParseError(t *testing.T) {
	_, _, _, err := parseBrowseInitial(readFixture(t, "playlist_browse_unknown.json"))
	if !errors.Is(err, waxerr.ErrPlaylistParse) {
		t.Fatalf("err = %v, want ErrPlaylistParse", err)
	}
	if errors.Is(err, waxerr.ErrInvalidPlaylistID) {
		t.Error("an unrecognized shape must not read as an invalid playlist id")
	}
}

// TestParseBrowseInitial_EmptyPlaylist is the opposite misreport: a valid but
// empty playlist (recognized container, zero items) must not read as a stale
// parser.
func TestParseBrowseInitial_EmptyPlaylist(t *testing.T) {
	_, _, _, err := parseBrowseInitial(readFixture(t, "playlist_browse_empty.json"))
	if !errors.Is(err, waxerr.ErrPlaylistEmpty) {
		t.Fatalf("err = %v, want ErrPlaylistEmpty", err)
	}
	if errors.Is(err, waxerr.ErrPlaylistParse) {
		t.Error("an empty playlist must not read as a stale parser")
	}
	if errors.Is(err, waxerr.ErrInvalidPlaylistID) {
		t.Error("an empty playlist must not read as an invalid playlist id")
	}
}

// TestParseBrowseInitial_MessageOnlyIsEmpty covers the "no videos" notice
// shape: a messageRenderer in place of items marks an empty playlist.
func TestParseBrowseInitial_MessageOnlyIsEmpty(t *testing.T) {
	body := []byte(`{
		"metadata": {"playlistMetadataRenderer": {"title": "Empty Playlist"}},
		"contents": {"twoColumnBrowseResultsRenderer": {"tabs": [{"tabRenderer": {"content": {"sectionListRenderer": {"contents": [
			{"itemSectionRenderer": {"contents": [
				{"messageRenderer": {"text": {"simpleText": "No videos in this playlist yet"}}}
			]}}
		]}}}}]}}
	}`)
	_, _, _, err := parseBrowseInitial(body)
	if !errors.Is(err, waxerr.ErrPlaylistEmpty) || errors.Is(err, waxerr.ErrPlaylistParse) {
		t.Fatalf("err = %v, want ErrPlaylistEmpty without ErrPlaylistParse", err)
	}
}

// An ERROR alert is a refusal. It reaches Enumerate with YouTube's reason and
// whether the page shell came with it, which every refusal but the unviewable
// one carries; the kind is decided there. The bodies are the live shapes.
func TestParseBrowseInitial_ErrorAlertIsUnavailable(t *testing.T) {
	cases := []struct {
		name, body, reason string
		topbar             bool
	}{
		{
			"does not exist",
			`{"alerts":[{"alertRenderer":{"type":"ERROR","text":{"runs":[{"text":"The playlist does not exist."}]}}}],"topbar":{"desktopTopbarRenderer":{}},"microformat":{"microformatDataRenderer":{"noindex":true}}}`,
			"The playlist does not exist.", true,
		},
		{
			"unviewable",
			`{"alerts":[{"alertRenderer":{"type":"ERROR","text":{"runs":[{"text":"This playlist type is unviewable."}]}}}],"microformat":{"microformatDataRenderer":{"noindex":true}}}`,
			"This playlist type is unviewable.", false,
		},
		{
			"localized, simpleText",
			`{"alerts":[{"alertRenderer":{"type":"ERROR","text":{"simpleText":"Die Playlist ist nicht vorhanden."}}}],"topbar":{"desktopTopbarRenderer":{}}}`,
			"Die Playlist ist nicht vorhanden.", true,
		},
		{
			"null topbar is no topbar",
			`{"alerts":[{"alertRenderer":{"type":"ERROR","text":{"runs":[{"text":"x"}]}}}],"topbar":null}`,
			"x", false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := parseBrowseInitial([]byte(tc.body))
			if !errors.Is(err, waxerr.ErrPlaylistUnavailable) {
				t.Fatalf("err = %v, want ErrPlaylistUnavailable", err)
			}
			if errors.Is(err, waxerr.ErrInvalidPlaylistID) || errors.Is(err, waxerr.ErrPlaylistEmpty) {
				t.Error("a refused playlist must not read as an invalid or empty ID")
			}
			a, ok := errors.AsType[*browseAlert](err)
			if !ok {
				t.Fatalf("err = %#v, want *browseAlert", err)
			}
			if a.reason != tc.reason || a.bare == tc.topbar {
				t.Errorf("alert = {reason:%q bare:%v}, want {%q %v}", a.reason, a.bare, tc.reason, !tc.topbar)
			}
		})
	}
}

// parseCount reads the one run of ASCII digits and group separators, wherever
// the locale puts it, and refuses what it cannot read exactly.
func TestParseCount(t *testing.T) {
	runs := func(parts ...string) textRuns {
		var tr textRuns
		for _, p := range parts {
			tr.Runs = append(tr.Runs, struct {
				Text string `json:"text"`
			}{p})
		}
		return tr
	}
	cases := []struct {
		name string
		text textRuns
		want int
	}{
		{"en", runs("6,131", " videos"), 6131},
		{"de", runs("6.131", " Videos"), 6131},
		{"fr", runs("6\u202f131", "\u00a0vidéos"), 6131},
		{"ko", runs("동영상 ", "6,131", "개"), 6131},
		{"th", runs("วิดีโอ ", "6,131", " รายการ"), 6131},
		{"sw", runs("Video ", "6,131"), 6131},
		{"es ungrouped", runs("6131", " vídeos"), 6131},
		{"NBSP", runs("6\u00a0131", " videos"), 6131},
		{"space", runs("6 131", " videos"), 6131},
		{"apostrophe", runs("6'131", " Videos"), 6131},
		{"right single quote", runs("6\u2019131", " Videos"), 6131},
		{"small", runs("14", " videos"), 14},
		{"ceiling", runs("20,000", " videos"), 20000},
		{"millions", runs("1,234,567", " views"), 1234567},
		{"abbreviated", runs("1.2", "K videos"), 0},
		{"abbreviated in one run", runs("1.2K", " videos"), 0},
		{"lakh", runs("1,80,202", " views"), 0},
		{"long first group", runs("6131,000", " videos"), 0},
		{"mixed separators", runs("1,234.567", " videos"), 0},
		{"two counts", runs("6", " of ", "14"), 0},
		{"words only", runs("No videos"), 0},
		{"simpleText", textRuns{SimpleText: "14 videos"}, 0},
		{"empty", textRuns{}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseCount(tc.text); got != tc.want {
				t.Errorf("parseCount(%q) = %d, want %d", tc.text.String(), got, tc.want)
			}
		})
	}
}

// The count comes from the header on an uploads feed and from the sidebar on
// an ordinary list, whose page header holds only localized text.
func TestParseBrowseInitial_VideoCount(t *testing.T) {
	cases := []struct {
		fixture string
		want    int
	}{
		{"playlist_browse.json", 6131},
		{"playlist_browse_pageheader.json", 14},
		{"playlist_browse_lockup.json", 0},
	}
	for _, tc := range cases {
		meta, _, _, err := parseBrowseInitial(readFixture(t, tc.fixture))
		if err != nil {
			t.Fatalf("%s: %v", tc.fixture, err)
		}
		if meta.videoCount != tc.want {
			t.Errorf("%s: videoCount = %d, want %d", tc.fixture, meta.videoCount, tc.want)
		}
	}
}

// The page header's own row ("Playlist", "14 videos", "62,115 views") is not
// read: choosing a part by position over localized words could misread one.
func TestParseBrowseInitial_PageHeaderTextIsNotACount(t *testing.T) {
	body := []byte(`{
		"header": {"pageHeaderRenderer": {"content": {"pageHeaderViewModel": {"metadata": {"contentMetadataViewModel": {"metadataRows": [
			{"metadataParts": [{"text": {"content": "Playlist"}}, {"text": {"content": "14 videos"}}, {"text": {"content": "62,115 views"}}]}
		]}}}}}},
		"contents": {"twoColumnBrowseResultsRenderer": {"tabs": [{"tabRenderer": {"content": {"sectionListRenderer": {"contents": [{"itemSectionRenderer": {"contents": [
			{"lockupViewModel": {"contentId": "dummyVideo0", "metadata": {"lockupMetadataViewModel": {"title": {"content": "Talk A"}}}}}
		]}}]}}}}]}}
	}`)
	meta, _, _, err := parseBrowseInitial(body)
	if err != nil {
		t.Fatal(err)
	}
	if meta.videoCount != 0 {
		t.Errorf("videoCount = %d, want 0 without a header or sidebar count", meta.videoCount)
	}
}

// An ordinary PL list serves the page-header layout, whose owner is one
// localized "by X" span, so the sidebar's owner is its only author source.
func TestParseBrowseInitial_PageHeaderLayout(t *testing.T) {
	meta, items, token, err := parseBrowseInitial(readFixture(t, "playlist_browse_pageheader.json"))
	if err != nil {
		t.Fatal(err)
	}
	if meta.title != "Page Header Playlist" || meta.author != "Owner Name" {
		t.Errorf("meta = {title:%q author:%q}, want the playlist title and the sidebar owner", meta.title, meta.author)
	}
	if len(items) != 2 || token != "" {
		t.Errorf("items = %d, token = %q, want 2 and none", len(items), token)
	}
}

// TestParseBrowseInitial_NothingRecognizedIsParseError covers a response with
// no header and no known container at all.
func TestParseBrowseInitial_NothingRecognizedIsParseError(t *testing.T) {
	_, _, _, err := parseBrowseInitial([]byte(`{"contents": {}}`))
	if !errors.Is(err, waxerr.ErrPlaylistParse) {
		t.Fatalf("err = %v, want ErrPlaylistParse", err)
	}
}

// TestParseBrowseInitial_TitleWithoutSectionsIsParseError covers a renamed or
// relocated item container: the playlist header still parses but no item
// section is found. That is indistinguishable from layout drift, so it must
// read as a stale parser (retried, maintainer-visible), never as "playlist is
// empty": emptiness needs explicit evidence (a notice or an empty wrapper).
func TestParseBrowseInitial_TitleWithoutSectionsIsParseError(t *testing.T) {
	body := []byte(`{
		"metadata": {"playlistMetadataRenderer": {"title": "Real Playlist"}},
		"contents": {"someNewLayoutRenderer": {"items": [{"videoId": "dummyVideo0"}]}}
	}`)
	_, _, _, err := parseBrowseInitial(body)
	if !errors.Is(err, waxerr.ErrPlaylistParse) {
		t.Fatalf("err = %v, want ErrPlaylistParse", err)
	}
	if errors.Is(err, waxerr.ErrInvalidPlaylistID) {
		t.Error("a relocated container must not read as an empty/invalid playlist")
	}
}

// TestParseBrowseContinuation_UnrecognizedIsParseError covers continuation
// pages whose shape drifted: parsing to zero entries and no token must surface
// ErrPlaylistParse, not silently end the enumeration as if exhausted.
func TestParseBrowseContinuation_UnrecognizedIsParseError(t *testing.T) {
	bodies := map[string]string{
		"unknown action":  `{"onResponseReceivedActions": [{"reloadContinuationItemsCommand": {"slot": "RELOAD_CONTINUATION_SLOT_BODY"}}]}`,
		"nothing at all":  `{}`,
		"renamed wrapper": `{"continuationContents": {"someNewContinuation": {"contents": []}}}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := parseBrowseContinuation([]byte(body))
			if !errors.Is(err, waxerr.ErrPlaylistParse) {
				t.Fatalf("err = %v, want ErrPlaylistParse", err)
			}
		})
	}
}

// TestToEntry_NonVideoLockupIsError keeps playlist/mix/podcast lockups (which
// share the lockupViewModel but whose contentId is not a video ID) out of the
// entry list; they soft-fail into Playlist.Errors instead.
func TestToEntry_NonVideoLockupIsError(t *testing.T) {
	var it playlistItem
	body := `{"lockupViewModel": {
		"contentId": "PLdummyPlaylist000000000000000000",
		"contentType": "LOCKUP_CONTENT_TYPE_PLAYLIST",
		"metadata": {"lockupMetadataViewModel": {"title": {"content": "A nested playlist"}}}
	}}`
	if err := json.Unmarshal([]byte(body), &it); err != nil {
		t.Fatal(err)
	}
	if _, err := it.toEntry(0, listedAt); err == nil || !strings.Contains(err.Error(), "not a video") {
		t.Fatalf("err = %v, want a not-a-video error", err)
	}
}

// TestItemVideoIDGatesNonVideoLockup verifies itemVideoID only exposes a video
// lockup's contentId to the Skip/Stop predicates, mirroring toEntry's gate.
func TestItemVideoIDGatesNonVideoLockup(t *testing.T) {
	video := playlistItem{LockupViewModel: &lockupViewModel{ContentID: "vidvidvid00", ContentType: "LOCKUP_CONTENT_TYPE_VIDEO"}}
	if got := video.itemVideoID(); got != "vidvidvid00" {
		t.Errorf("video lockup itemVideoID = %q, want vidvidvid00", got)
	}
	playlist := playlistItem{LockupViewModel: &lockupViewModel{ContentID: "PLnotavideo0", ContentType: "LOCKUP_CONTENT_TYPE_PLAYLIST"}}
	if got := playlist.itemVideoID(); got != "" {
		t.Errorf("playlist lockup itemVideoID = %q, want empty (gated)", got)
	}
	legacy := playlistItem{LockupViewModel: &lockupViewModel{ContentID: "oldvidvid00"}} // no ContentType
	if got := legacy.itemVideoID(); got != "oldvidvid00" {
		t.Errorf("typeless lockup itemVideoID = %q, want oldvidvid00 (accepted)", got)
	}
}

// TestSplitItems_ContinuationMarkerVariants covers every observed home of the
// continuation token: the legacy direct endpoint, the live
// commandExecutorCommand nesting, and the view-model innertubeCommand form
// (plus the endpoint form on a view model, in case YouTube mixes them).
func TestSplitItems_ContinuationMarkerVariants(t *testing.T) {
	variants := []struct {
		name string
		json string
	}{
		{"renderer direct", `{"continuationItemRenderer": {"continuationEndpoint": {"continuationCommand": {"token": "TOK"}}}}`},
		{"renderer command executor", `{"continuationItemRenderer": {"continuationEndpoint": {"commandExecutorCommand": {"commands": [
			{"playlistVotingRefreshPopupCommand": {}},
			{"continuationCommand": {"token": "TOK"}}
		]}}}}`},
		{"view model innertube command", `{"continuationItemViewModel": {"continuationCommand": {"innertubeCommand": {"continuationCommand": {"token": "TOK"}}}}}`},
		{"view model endpoint", `{"continuationItemViewModel": {"continuationEndpoint": {"continuationCommand": {"token": "TOK"}}}}`},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			var it playlistItem
			if err := json.Unmarshal([]byte(v.json), &it); err != nil {
				t.Fatal(err)
			}
			entries, token := splitItems([]playlistItem{it})
			if token != "TOK" {
				t.Errorf("token = %q, want TOK", token)
			}
			if len(entries) != 0 {
				t.Errorf("entries = %d, want 0 (marker is not an entry)", len(entries))
			}
		})
	}
}

// The wordings are the ones 1,500 entries of an uploads feed and an ordinary
// list held. YouTube floors, so the result is the latest the video can be.
func TestRelativeAge(t *testing.T) {
	at := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 15, 30, 0, 0, time.UTC) }
	ago := func(d time.Duration) time.Time { return listedAt.Add(-d) }
	cases := []struct {
		text string
		want time.Time
		unit DatePrecision
	}{
		{"1 second ago", ago(time.Second), PrecisionSecond},
		{"45 seconds ago", ago(45 * time.Second), PrecisionSecond},
		{"1 minute ago", ago(time.Minute), PrecisionMinute},
		{"59 minutes ago", ago(59 * time.Minute), PrecisionMinute},
		{"1 hour ago", ago(time.Hour), PrecisionHour},
		{"18 hours ago", ago(18 * time.Hour), PrecisionHour},
		{"1 day ago", at(2026, 12, 23), PrecisionDay},
		{"6 days ago", at(2026, 12, 18), PrecisionDay},
		{"1 week ago", at(2026, 12, 17), PrecisionWeek},
		{"4 weeks ago", at(2026, 11, 26), PrecisionWeek},
		{"1 month ago", at(2026, 11, 24), PrecisionMonth},
		{"11 months ago", at(2026, 1, 24), PrecisionMonth},
		{"1 year ago", at(2025, 12, 24), PrecisionYear},
		{"14 years ago", at(2012, 12, 24), PrecisionYear},
		{"Streamed 7 hours ago", ago(7 * time.Hour), PrecisionHour},
		{"Streamed 1 day ago", at(2026, 12, 23), PrecisionDay},
		{"Streamed 2 weeks ago", at(2026, 12, 10), PrecisionWeek},
		{"Streamed 8 months ago", at(2026, 4, 24), PrecisionMonth},
		// The other things the same row says.
		{"46K views", time.Time{}, PrecisionUnknown},
		{"3.5K watching", time.Time{}, PrecisionUnknown},
		{"8 waiting", time.Time{}, PrecisionUnknown},
		{"Scheduled for 12/28/26, 11:00\u202fAM", time.Time{}, PrecisionUnknown},
		{"vor 18 Stunden", time.Time{}, PrecisionUnknown},
		{"vor 2 Tagen gestreamt", time.Time{}, PrecisionUnknown},
		{"", time.Time{}, PrecisionUnknown},
	}
	for _, tc := range cases {
		if got, unit := relativeAge(tc.text, listedAt); !got.Equal(tc.want) || unit != tc.unit {
			t.Errorf("relativeAge(%q) = %v (%v), want %v (%v)", tc.text, got, unit, tc.want, tc.unit)
		}
	}
}

// A month or a year back lands on the same day, or on the month's last when it
// has no such day.
func TestRelativeAge_MonthEnd(t *testing.T) {
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 9, 0, 0, 0, time.UTC) }
	cases := []struct {
		now  time.Time
		text string
		want time.Time
	}{
		{day(2026, 3, 31), "1 month ago", day(2026, 2, 28)},
		{day(2028, 3, 31), "1 month ago", day(2028, 2, 29)},
		{day(2026, 12, 31), "1 month ago", day(2026, 11, 30)},
		{day(2026, 12, 31), "10 months ago", day(2026, 2, 28)},
		{day(2028, 2, 29), "1 year ago", day(2027, 2, 28)},
		{day(2028, 2, 29), "4 years ago", day(2024, 2, 29)},
	}
	for _, tc := range cases {
		if got, _ := relativeAge(tc.text, tc.now); !got.Equal(tc.want) {
			t.Errorf("on %s, %q = %s, want %s", tc.now.Format("2006-01-02"), tc.text, got.Format("2006-01-02"), tc.want.Format("2006-01-02"))
		}
	}
}

func TestDatePrecision(t *testing.T) {
	order := []DatePrecision{PrecisionUnknown, PrecisionYear, PrecisionMonth, PrecisionWeek, PrecisionDay, PrecisionHour, PrecisionMinute, PrecisionSecond}
	names := []string{"unknown", "year", "month", "week", "day", "hour", "minute", "second"}
	for i, p := range order {
		if p.String() != names[i] {
			t.Errorf("DatePrecision(%d) = %q, want %q", p, p, names[i])
		}
		if i > 0 && p <= order[i-1] {
			t.Errorf("%v does not order after %v", p, order[i-1])
		}
	}
}

func TestParseBadgeDuration(t *testing.T) {
	tests := []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"3:05", 3*time.Minute + 5*time.Second, true},
		{"1:02:03", time.Hour + 2*time.Minute + 3*time.Second, true},
		{"0:59", 59 * time.Second, true},
		{" 10:00 ", 10 * time.Minute, true},
		{"LIVE", 0, false},
		{"SHORTS", 0, false},
		{"12", 0, false},
		{"1:2:3:4", 0, false},
		{"99:99", 0, false},
		{"1:200:03", 0, false},
		{"1:-2", 0, false},
		{"", 0, false},
	}
	for _, tc := range tests {
		got, ok := parseBadgeDuration(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseBadgeDuration(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestShortsOrParseError(t *testing.T) {
	const (
		shortsID  = "UUSHabcdefghijklmnopqrstuv" // UUSH + 22-char body (26 chars)
		uploadsID = "UUabcdefghijklmnopqrstuv"   // UU + 22-char body (24 chars)
	)
	parseErr := func() error {
		return fmt.Errorf("no recognized playlist contents: %w", waxerr.ErrPlaylistParse)
	}

	// Parse failures for Shorts shelf IDs map to ErrShortsPlaylist and are not
	// retried.
	got := shortsOrParseError(shortsID, parseErr())
	if !errors.Is(got, waxerr.ErrShortsPlaylist) {
		t.Fatalf("shortsOrParseError(shorts, parse) = %v, want ErrShortsPlaylist", got)
	}
	if !errors.Is(got, waxerr.ErrUnsupportedInput) {
		t.Errorf("ErrShortsPlaylist must unwrap to ErrUnsupportedInput")
	}
	if retryableBrowse(got) {
		t.Errorf("a Shorts playlist error must not be retried")
	}

	// Other playlist IDs retain ErrPlaylistParse and remain retryable.
	if got := shortsOrParseError(uploadsID, parseErr()); !errors.Is(got, waxerr.ErrPlaylistParse) || errors.Is(got, waxerr.ErrShortsPlaylist) {
		t.Errorf("shortsOrParseError(uploads, parse) = %v, want unchanged ErrPlaylistParse", got)
	}

	// Non-parse errors pass through unchanged, even for a Shorts shelf ID.
	other := fmt.Errorf("boom: %w", waxerr.ErrPlaylistUnavailable)
	if got := shortsOrParseError(shortsID, other); !errors.Is(got, waxerr.ErrPlaylistUnavailable) || errors.Is(got, waxerr.ErrShortsPlaylist) {
		t.Errorf("shortsOrParseError(shorts, unavailable) = %v, want unchanged", got)
	}
}

// A listing says whether an entry is live or scheduled, in both item shapes:
// the legacy time-status overlay and badge, and the lockup's thumbnail badge.
// Neither carries a length, which is what makes the marker the only way to
// tell such an entry from a video of unknown duration without a fetch.
func TestParseBrowseInitial_LiveMarkers(t *testing.T) {
	for _, fixture := range []string{"playlist_browse_live.json", "playlist_browse_lockup_live.json"} {
		_, items, _, err := parseBrowseInitial(readFixture(t, fixture))
		if err != nil {
			t.Fatal(err)
		}
		want := []LiveStatus{LiveNow, LiveUpcoming, LiveNone}
		for i, w := range want {
			e, err := items[i].toEntry(i, listedAt)
			if err != nil {
				t.Fatal(err)
			}
			if e.LiveStatus != w {
				t.Errorf("%s item %d LiveStatus = %v, want %v", fixture, i, e.LiveStatus, w)
			}
			if w != LiveNone && e.Duration != 0 {
				t.Errorf("%s item %d Duration = %v, want 0 on a live/upcoming item", fixture, i, e.Duration)
			}
			if w == LiveNone && e.Duration != 3*time.Minute {
				t.Errorf("%s item %d Duration = %v, want the listed 3m", fixture, i, e.Duration)
			}
		}
	}
}

// A continuation's header is extra: one of its fields in a shape the parser
// does not expect costs the header, not the entries beside it.
func TestParseBrowseContinuation_HeaderShapeDoesNotFailThePage(t *testing.T) {
	body := `{"metadata": "moved", "sidebar": [], "alerts": {}, "responseContext": 7,
		"onResponseReceivedActions": [{"appendContinuationItemsAction": {"continuationItems": [
			{"playlistVideoRenderer": {"videoId": "ccccccccccc", "title": {"runs": [{"text": "Song C"}]}, "lengthSeconds": "300"}}
		]}}]}`
	meta, items, _, err := parseBrowseContinuation([]byte(body))
	if err != nil {
		t.Fatalf("err = %v, want the page parsed", err)
	}
	if len(items) != 1 || meta.title != "" {
		t.Errorf("got %d items and title %q, want 1 and no title", len(items), meta.title)
	}
}
