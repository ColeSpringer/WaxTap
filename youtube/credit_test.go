package youtube

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	artistChannel = "UCaaaaaaaaaaaaaaaaaaaaaa"
	vevoChannel   = "UCvvvvvvvvvvvvvvvvvvvvvv"
	guestChannel  = "UCgggggggggggggggggggggg"
)

// ownedPage gives a watchPageWith page the block under its player: owner, a
// videoOwnerRenderer, and uploaderID as the player response's channel ID.
func ownedPage(page []byte, uploaderID, owner string) []byte {
	s := string(page)
	for _, r := range [][2]string{
		{`"engagementPanels":`, `"contents":{"twoColumnWatchNextResults":{"results":{"results":{"contents":[{"videoPrimaryInfoRenderer":{}},` +
			`{"videoSecondaryInfoRenderer":{"owner":{"videoOwnerRenderer":` + owner + `}}}]}}}},"engagementPanels":`},
		{`"videoDetails":{`, `"videoDetails":{"channelId":"` + uploaderID + `",`},
	} {
		if strings.Count(s, r[0]) != 1 {
			panic("ownedPage: not a watchPageWith page")
		}
		s = strings.Replace(s, r[0], r[1], 1)
	}
	return []byte(s)
}

// ownerBlock renders the owner of an ordinary page.
func ownerBlock(c Credit) string {
	name, _ := json.Marshal(c.Author)
	open := `"navigationEndpoint":{"browseEndpoint":{"browseId":"` + c.ChannelID + `"}}`
	return `{"title":{"runs":[{"text":` + string(name) + `,` + open + `}]},` + open + `}`
}

// collaborationBlock renders the owner of a collaboration: no title, and a
// dialog of the channels whose items link them from the name alone.
func collaborationBlock(channels ...Credit) string {
	var items []string
	for _, c := range channels {
		name, _ := json.Marshal(c.Author)
		items = append(items, `{"listItemViewModel":{"title":{"content":`+string(name)+`,"commandRuns":[{"startIndex":0,"onTap":{"innertubeCommand":`+
			`{"browseEndpoint":{"browseId":"`+c.ChannelID+`"}}}}]},"rendererContext":{"accessibilityContext":{"label":"Go to channel"}}}}`)
	}
	open := `{"showDialogCommand":{"panelLoadingStrategy":{"inlineContent":{"dialogViewModel":{"customContent":{"listViewModel":{"listItems":[` +
		strings.Join(items, ",") + `]}}}}}}}`
	return `{"attributedTitle":{"content":"A and B","commandRuns":[{"onTap":{"innertubeCommand":` + open + `}}]},"navigationEndpoint":` + open + `}`
}

// The page names the channel YouTube credits under the player. It is a credit
// only where it is not the channel that uploaded, told by ID: the page
// translates a channel's name, so the same channel can go by two.
func TestWatchPageMetadataReadsTheCredit(t *testing.T) {
	artist := Credit{Author: "Small Artist", ChannelID: artistChannel}
	guest := Credit{Author: "Guest Artist", ChannelID: guestChannel}
	plain := watchPageWith("Night Drive", "SmallArtistVEVO", "Out now.")

	for _, tc := range []struct {
		name string
		page []byte
		want Credit
	}{
		{"a VEVO upload", ownedPage(plain, vevoChannel, ownerBlock(artist)), artist},
		{"a name that ends in a space", ownedPage(plain, vevoChannel, ownerBlock(Credit{"Small Artist ", artistChannel})), artist},
		{"the uploader under a translated name", ownedPage(plain, artistChannel, ownerBlock(artist)), Credit{}},
		{"a collaboration a VEVO channel uploaded", ownedPage(plain, vevoChannel, collaborationBlock(artist, guest)), artist},
		{"a collaboration led by its uploader", ownedPage(plain, artistChannel, collaborationBlock(artist, guest)), Credit{}},
		{"an owner with no channel ID", ownedPage(plain, vevoChannel, ownerBlock(Credit{Author: "Small Artist"})), Credit{}},
		{"an owner with no name", ownedPage(plain, vevoChannel, ownerBlock(Credit{ChannelID: artistChannel})), Credit{}},
		{"an uploader the page does not identify", ownedPage(plain, "", ownerBlock(artist)), Credit{}},
		{"no owner", plain, Credit{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
				return fixtureResp(http.StatusOK, tc.page), nil
			}))
			meta, err := c.WatchPageMetadata(context.Background(), "dummyVideo0")
			if err != nil {
				t.Fatal(err)
			}
			if meta.Credit != tc.want {
				t.Errorf("Credit = %+v, want %+v", meta.Credit, tc.want)
			}
		})
	}
}

// An owner block of another shape costs the credit, never the chapters or the
// card read from other parts of the same object.
func TestParseWatchPageDataKeepsTheRestWhenTheOwnerChangesShape(t *testing.T) {
	artist := Credit{Author: "Small Artist", ChannelID: artistChannel}
	card := musicCard{song: "Night Drive", artist: "Small Artist", album: "Night Drive EP"}
	page := string(ownedPage(withChapters(watchPageWith("t", "a", "", musicShelf(card))), vevoChannel, ownerBlock(artist)))

	for name, r := range map[string][2]string{
		"as it is":            {`"contents":`, `"contents":`},
		"a name that is text": {`{"title":{"runs":[`, `{"title":"Small Artist","was":{"runs":[`},
		"a list of contents":  {`"contents":{"twoColumnWatchNextResults":`, `"contents":[],"was":{"twoColumnWatchNextResults":`},
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(page, r[0]) {
				t.Fatalf("fixture: no %s", r[0])
			}
			chapters, credit, got, ok := parseWatchPageData([]byte(strings.Replace(page, r[0], r[1], 1)), time.Minute, vevoChannel)
			if len(chapters) != 1 {
				t.Errorf("chapters = %+v, want the page's one chapter", chapters)
			}
			if !ok || got != card {
				t.Errorf("card = %+v, %v; want %+v", got, ok, card)
			}
			want := Credit{}
			if r[0] == r[1] {
				want = artist
			}
			if credit != want {
				t.Errorf("credit = %+v, want %+v", credit, want)
			}
		})
	}
}

// Both readers of the page carry the credit and hold the Music card against
// it: this one is by an artist only the credit names.
func TestTheCreditBearsOutTheMusicCard(t *testing.T) {
	artist := Credit{Author: "Ártist", ChannelID: artistChannel}
	body := ownedPage(watchPageWith("Artist - Night Drive", "ArtistVEVO", "Out now.", musicShelf(musicCard{song: "Night Drive", artist: "Ártist"})),
		vevoChannel, ownerBlock(artist))
	want := &Music{Title: "Night Drive", Artists: []string{"Ártist"}, Source: MusicFromWatchPage}

	t.Run("the metadata pass", func(t *testing.T) {
		c := newTestClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return fixtureResp(http.StatusOK, body), nil
		}))
		meta, err := c.WatchPageMetadata(context.Background(), "dummyVideo0")
		if err != nil {
			t.Fatal(err)
		}
		if meta.Credit != artist || !reflect.DeepEqual(meta.Music, want) {
			t.Errorf("Credit = %+v, Music = %+v; want %+v, %+v", meta.Credit, meta.Music, artist, want)
		}
	})

	t.Run("the extraction fallback", func(t *testing.T) {
		pr, err := parseWatchPage(body)
		if err != nil {
			t.Fatal(err)
		}
		v, _, err := pr.toVideo("dummyVideo0")
		if err != nil {
			t.Fatal(err)
		}
		fillWatchPageEnrichment(v, body, pr)
		if v.Credit != artist || !reflect.DeepEqual(v.Music, want) {
			t.Errorf("Credit = %+v, Music = %+v; want %+v, %+v", v.Credit, v.Music, artist, want)
		}
		if v.Author != "ArtistVEVO" || v.ChannelID != vevoChannel {
			t.Errorf("channel = %q (%s), want the uploader's", v.Author, v.ChannelID)
		}
	})
}

// walled replaces a page's player response with what YouTube serves once it
// wants a bot check: a refusal with no title, channel, length, or microformat,
// the rest of the page as it was.
func walled(page []byte) []byte {
	const assign = `var ytInitialPlayerResponse = `
	before, _, ok := strings.Cut(string(page), assign)
	if !ok {
		panic("walled: not a watchPageWith page")
	}
	return []byte(before + assign + `{"playabilityStatus":{"status":"LOGIN_REQUIRED","reason":"Sign in to confirm you\u2019re not a bot"}};</script></html>`)
}

// A page behind a bot check is read against what the player said of the video.
func TestWatchPageMetadataForAPageBehindABotCheck(t *testing.T) {
	artist := Credit{Author: "Small Artist", ChannelID: artistChannel}
	card := musicCard{song: "Night Drive", artist: "Small Artist", album: "Night Drive EP"}
	page := walled(ownedPage(withChapters(watchPageWith("t", "a", "", musicShelf(card))), vevoChannel, ownerBlock(artist)))
	c := newTestClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return fixtureResp(http.StatusOK, page), nil
	}))
	music := &Music{Title: "Night Drive", Artists: []string{"Small Artist"}, Album: "Night Drive EP", Source: MusicFromWatchPage}

	for _, tc := range []struct {
		name string
		v    Video
		want WatchPageMeta
	}{
		{
			name: "a VEVO upload",
			v:    Video{ID: "dummyVideo0", Title: "Night Drive", Author: "SmallArtistVEVO", ChannelID: vevoChannel, Duration: time.Minute},
			want: WatchPageMeta{Chapters: []Chapter{{Title: "A", End: time.Minute}}, Credit: artist, Music: music},
		},
		{
			name: "the artist's own upload",
			v:    Video{ID: "dummyVideo0", Title: "Night Drive", Author: "Small Artist", ChannelID: artistChannel, Duration: time.Minute},
			want: WatchPageMeta{Chapters: []Chapter{{Title: "A", End: time.Minute}}, Music: music},
		},
		{
			name: "nothing known but the ID",
			v:    Video{ID: "dummyVideo0"},
			want: WatchPageMeta{Chapters: []Chapter{{Title: "A"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := c.WatchPageMetadataFor(context.Background(), &tc.v)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(meta, tc.want) {
				t.Errorf("meta = %+v, want %+v", meta, tc.want)
			}
		})
	}
}
