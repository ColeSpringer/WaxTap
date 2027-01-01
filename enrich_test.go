package waxtap

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/colespringer/waxtap/v3/youtube"
)

func TestMergeWatchPageMeta(t *testing.T) {
	published := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	chapters := []youtube.Chapter{{Title: "Intro"}}

	t.Run("fills what the client omitted", func(t *testing.T) {
		v := &youtube.Video{Author: "ArtistVEVO", ChannelID: "UCvevo"}
		credit := Credit{Author: "Artist", ChannelID: "UCartist"}
		mergeWatchPageMeta(v, youtube.WatchPageMeta{PublishDate: published, Chapters: chapters, Unlisted: true, Credit: credit})
		if v.Credit != credit || v.Author != "ArtistVEVO" || v.ChannelID != "UCvevo" {
			t.Errorf("Credit = %+v, channel = %q (%s); want the page's credit beside the uploader", v.Credit, v.Author, v.ChannelID)
		}
		if !v.PublishDate.Equal(published) {
			t.Errorf("PublishDate = %v, want %v", v.PublishDate, published)
		}
		if len(v.Chapters) != 1 {
			t.Errorf("Chapters = %v, want the watch-page chapters", v.Chapters)
		}
		if v.Availability != youtube.AvailabilityUnlisted {
			t.Errorf("Availability = %v, want unlisted", v.Availability)
		}
	})

	// The pass backfills and never replaces, so what extraction supplied survives
	// whether or not the watch page found its own.
	t.Run("keeps existing values", func(t *testing.T) {
		earlier := published.AddDate(-1, 0, 0)
		for name, meta := range map[string]youtube.WatchPageMeta{
			"watch page has none": {PublishDate: published},
			"watch page has its own": {
				PublishDate: published,
				Chapters:    []youtube.Chapter{{Title: "Sponsor"}, {Title: "Outro"}},
			},
		} {
			t.Run(name, func(t *testing.T) {
				v := &youtube.Video{PublishDate: earlier, Chapters: chapters}
				mergeWatchPageMeta(v, meta)
				if !v.PublishDate.Equal(earlier) {
					t.Errorf("PublishDate = %v, want the client's %v preserved", v.PublishDate, earlier)
				}
				if len(v.Chapters) != 1 || v.Chapters[0].Title != "Intro" {
					t.Errorf("Chapters = %v, want the client's chapters preserved", v.Chapters)
				}
			})
		}
	})
}

// TestEnrichEntriesCancellation covers the pre-canceled path: return
// context.Canceled without making per-entry calls.
func TestEnrichEntriesCancellation(t *testing.T) {
	c, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	pl := &Playlist{Entries: []PlaylistEntry{{VideoID: "testVideo01"}, {VideoID: "testVideo02"}}}
	if err := c.enrichEntries(ctx, pl, EnumerateOptions{Enrich: true}, false); !errors.Is(err, context.Canceled) {
		t.Errorf("enrichEntries(canceled) = %v, want context.Canceled", err)
	}
	if len(pl.Errors) != 0 {
		t.Errorf("a canceled enrich should make no per-entry calls; got errors %v", pl.Errors)
	}
}

// TestEnrichEntriesProgressReachesTotal verifies that OnEnrichProgress fires once
// per entry and reaches (total, total). Invalid IDs make each Info call fail
// before network access, so the test exercises progress on item failures.
func TestEnrichEntriesProgressReachesTotal(t *testing.T) {
	c, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	pl := &Playlist{Entries: []PlaylistEntry{
		{VideoID: "!bad1"}, {VideoID: "!bad2"}, {VideoID: "!bad3"}, {VideoID: "!bad4"}, {VideoID: "!bad5"},
	}}
	total := len(pl.Entries)

	var mu sync.Mutex
	calls, maxDone, lastTotal := 0, 0, 0
	onProgress := func(done, tot int) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if done > maxDone {
			maxDone = done
		}
		lastTotal = tot
	}
	// Item failures are expected (invalid IDs); only progress accounting matters.
	_ = c.enrichEntries(context.Background(), pl, EnumerateOptions{Enrich: true, OnEnrichProgress: onProgress}, false)

	if calls != total {
		t.Errorf("onProgress called %d times, want %d (once per entry)", calls, total)
	}
	if maxDone != total || lastTotal != total {
		t.Errorf("progress reached (%d, %d), want (%d, %d)", maxDone, lastTotal, total, total)
	}
}

// TestEnrichEntriesBoundedProgress pins the bound at the loop: with MaxEnrich
// set, only the leading entries are attempted, each failure names its entry,
// progress ends at (MaxEnrich, MaxEnrich), and the entries past the bound are
// neither asked about nor reported.
func TestEnrichEntriesBoundedProgress(t *testing.T) {
	c, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	pl := &Playlist{Entries: []PlaylistEntry{
		{VideoID: "!bad1", Index: 3}, {VideoID: "!bad2", Index: 4}, {VideoID: "!bad3", Index: 5}, {VideoID: "!bad4", Index: 6},
	}}

	var mu sync.Mutex
	var last [2]int
	calls := 0
	onProgress := func(done, tot int) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		last = [2]int{done, tot}
	}
	_ = c.enrichEntries(context.Background(), pl, EnumerateOptions{Enrich: true, MaxEnrich: 2, OnEnrichProgress: onProgress}, false)

	if calls != 2 || last != [2]int{2, 2} {
		t.Errorf("progress: %d calls ending at %v, want 2 ending at (2, 2)", calls, last)
	}
	if len(pl.Errors) != 2 {
		t.Fatalf("Errors = %v, want one per attempted entry", pl.Errors)
	}
	var indexes []int
	for _, perr := range pl.Errors {
		ee, ok := errors.AsType[*EnrichError](perr)
		if !ok {
			t.Fatalf("error %v is a %T, want *EnrichError", perr, perr)
		}
		indexes = append(indexes, ee.Index)
	}
	slices.Sort(indexes)
	if !slices.Equal(indexes, []int{3, 4}) {
		t.Errorf("failed entry indexes = %v, want the playlist positions of the two attempted entries", indexes)
	}
}

// TestRefreshEntryOverlaysListing pins the refresh as an overlay: a fetched
// field replaces the listing's, a field the fetch left empty keeps it, and the
// channel the listing names stands. Video holds the fetch verbatim, so a caller
// can tell the two apart.
func TestRefreshEntryOverlaysListing(t *testing.T) {
	listed := PlaylistEntry{VideoID: "dummyVideo0", Title: "Listed", Author: "Listed Author", ChannelID: "UClisted", Duration: 240 * time.Second, Index: 4,
		PublishDate: time.Date(2026, 4, 24, 15, 30, 0, 0, time.UTC), PublishPrecision: PrecisionMonth}
	bare := PlaylistEntry{VideoID: "dummyVideo0", Title: "Listed", Index: 4}
	fetched := youtube.Video{Title: "Fetched", Author: "Fetched Author", ChannelID: "UCfetched", Duration: 212 * time.Second,
		PublishDate: time.Date(2026, 4, 2, 9, 0, 12, 0, time.FixedZone("", -7*60*60))}
	credited := fetched
	credited.Credit = Credit{Author: "Credited Author", ChannelID: "UCcredited"}

	// named returns e credited to author and id.
	named := func(e PlaylistEntry, author, id string) PlaylistEntry {
		e.Author, e.ChannelID = author, id
		return e
	}
	// refreshed is the entry with all but its channel taken from the fetch.
	refreshed := func(author, id string) PlaylistEntry {
		return PlaylistEntry{VideoID: "dummyVideo0", Title: "Fetched", Author: author, ChannelID: id, Duration: 212 * time.Second, Index: 4,
			PublishDate: fetched.PublishDate, PublishPrecision: PrecisionSecond}
	}
	streamed := listed
	streamed.LiveStatus = LiveWasLive

	cases := map[string]struct {
		listed      PlaylistEntry
		fetched     youtube.Video
		channelFeed bool
		want        PlaylistEntry
	}{
		"fetched values replace the listing's":     {listed: listed, fetched: fetched, want: refreshed("Listed Author", "UClisted")},
		"fetched values fill what it left out":     {listed: bare, fetched: fetched, want: refreshed("Fetched Author", "UCfetched")},
		"empty fetched fields keep the listing's":  {listed: listed, fetched: youtube.Video{LiveStatus: LiveWasLive}, want: streamed},
		"a name with no ID gives way to the pair":  {listed: named(bare, "Listed Author", ""), fetched: fetched, want: refreshed("Fetched Author", "UCfetched")},
		"an ID with no name gives way to the pair": {listed: named(bare, "", "UClisted"), fetched: fetched, want: refreshed("Fetched Author", "UCfetched")},
		"half a channel stands over none":          {listed: named(bare, "Listed Author", ""), fetched: youtube.Video{Title: "Listed"}, want: named(bare, "Listed Author", "")},
		"the credit fills before the uploader":     {listed: bare, fetched: credited, want: refreshed("Credited Author", "UCcredited")},
		"the listing's channel over the credit":    {listed: listed, fetched: credited, want: refreshed("Listed Author", "UClisted")},
		// A listing can state a channel's name in the request's language.
		"the uploader's own name over a translation": {listed: named(listed, "Translated Author", "UCfetched"), fetched: fetched, want: refreshed("Fetched Author", "UCfetched")},
		"the uploader's own name in a channel feed":  {listed: named(listed, "Translated Author", "UCfetched"), fetched: fetched, channelFeed: true, want: refreshed("Fetched Author", "UCfetched")},
		"a listed uploader the fetch does not name":  {listed: named(listed, "Listed Author", "UCfetched"), fetched: youtube.Video{ChannelID: "UCfetched"}, want: named(listed, "Listed Author", "UCfetched")},
		"a channel feed keeps its channel":           {listed: listed, fetched: fetched, channelFeed: true, want: refreshed("Listed Author", "UClisted")},
		"a channel feed keeps its ID unnamed":        {listed: named(bare, "", "UClisted"), fetched: fetched, channelFeed: true, want: refreshed("Fetched Author", "UClisted")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e, v := tc.listed, tc.fetched
			refreshEntry(&e, &v, tc.channelFeed)
			if e.Video != &v {
				t.Fatalf("Video = %+v, want the fetched Video attached as is", e.Video)
			}
			if v.Author != tc.fetched.Author || v.ChannelID != tc.fetched.ChannelID {
				t.Errorf("Video's channel = %q (%s), want the fetch's", v.Author, v.ChannelID)
			}
			e.Video = nil // compared above
			if e != tc.want {
				t.Errorf("entry = %+v, want %+v", e, tc.want)
			}
		})
	}
}
