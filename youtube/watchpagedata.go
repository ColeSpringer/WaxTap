package youtube

import (
	"encoding/json"
	"errors"
	"time"
)

// ytInitialData is the subset of the watch page's ytInitialData that WaxTap
// reads: the chapter markers, nested under the decorated player bar (the
// renderer wraps a same-named renderer), the contents, which name the channel
// under the player, and the engagement panels, one of which is the
// description. The heatmap lives in a sibling markersMap entry whose value has
// no chapters array, so it is skipped by selection.
type ytInitialData struct {
	PlayerOverlays struct {
		PlayerOverlayRenderer struct {
			DecoratedPlayerBarRenderer struct {
				DecoratedPlayerBarRenderer struct {
					PlayerBar struct {
						MultiMarkersPlayerBarRenderer struct {
							MarkersMap []chapterMarkerEntry `json:"markersMap"`
						} `json:"multiMarkersPlayerBarRenderer"`
					} `json:"playerBar"`
				} `json:"decoratedPlayerBarRenderer"`
			} `json:"decoratedPlayerBarRenderer"`
		} `json:"playerOverlayRenderer"`
	} `json:"playerOverlays"`

	// Contents and EngagementPanels are held undecoded and read on their own
	// (see pageOwner and descriptionPanel), so a shape this reader does not
	// expect costs the credit or the Music card at most and never the chapters
	// decoded beside them.
	Contents         json.RawMessage `json:"contents"`
	EngagementPanels json.RawMessage `json:"engagementPanels"`
}

// pageOwner returns the channel the page names under the player, each part ""
// when raw, the page's contents, does not state it. A collaboration's block has
// no title and opens a dialog of its channels instead, whose first is taken.
func pageOwner(raw json.RawMessage) Credit {
	var contents struct {
		TwoColumnWatchNextResults struct {
			Results struct {
				Results struct {
					Contents []struct {
						VideoSecondaryInfoRenderer struct {
							Owner struct {
								VideoOwnerRenderer *struct {
									Title              bylineText      `json:"title"`
									NavigationEndpoint channelEndpoint `json:"navigationEndpoint"`
								} `json:"videoOwnerRenderer"`
							} `json:"owner"`
						} `json:"videoSecondaryInfoRenderer"`
					} `json:"contents"`
				} `json:"results"`
			} `json:"results"`
		} `json:"twoColumnWatchNextResults"`
	}
	// An error leaves what was decoded, which is what the page states in the
	// shape expected here.
	_ = json.Unmarshal(raw, &contents)
	for _, c := range contents.TwoColumnWatchNextResults.Results.Results.Contents {
		owner := c.VideoSecondaryInfoRenderer.Owner.VideoOwnerRenderer
		if owner == nil {
			continue
		}
		name, id := owner.NavigationEndpoint.lead()
		if name == "" {
			name, id = owner.Title.channel()
		}
		return Credit{Author: name, ChannelID: id}
	}
	return Credit{}
}

// engagementPanel is one of the page's side panels. Only the description's
// carries a structured description.
type engagementPanel struct {
	EngagementPanelSectionListRenderer struct {
		Content struct {
			StructuredDescriptionContentRenderer *structuredDescription `json:"structuredDescriptionContentRenderer"`
		} `json:"content"`
	} `json:"engagementPanelSectionListRenderer"`
}

// structuredDescription is the description panel: the description itself
// followed by what YouTube attaches to it. It lays that out in one of two ways
// on any given response, and the music is in both: as a shelf of cards, or as
// a row of a details list with the album on a card of its own (see
// musicCard).
type structuredDescription struct {
	Items []struct {
		HorizontalCardListRenderer *cardShelf          `json:"horizontalCardListRenderer"`
		ItemSectionRenderer        *descriptionSection `json:"itemSectionRenderer"`
	} `json:"items"`
}

// descriptionPanel returns the description among the page's engagement
// panels, or nil when raw holds none.
//
// A value of a type this reader does not expect is skipped and the rest is
// still decoded, which is what the shelves need: they are YouTube's to
// reshape one at a time, and one reshaped shelf must not hide the Music shelf
// beside it.
func descriptionPanel(raw json.RawMessage) *structuredDescription {
	var panels []engagementPanel
	if err := json.Unmarshal(raw, &panels); err != nil {
		if _, mistyped := errors.AsType[*json.UnmarshalTypeError](err); !mistyped {
			return nil
		}
	}
	for _, p := range panels {
		if sd := p.EngagementPanelSectionListRenderer.Content.StructuredDescriptionContentRenderer; sd != nil {
			return sd
		}
	}
	return nil
}

// initialDataMarkers precede the ytInitialData object in the two shapes a
// watch page states it in, and which one a response uses is YouTube's choice:
// assigned to the variable of that name, or as the text of a JSON script
// element that a bootstrap line parses into it.
var initialDataMarkers = []string{"ytInitialData", `id="yt-initial-data"`}

// parseWatchPageData reads what the watch page's ytInitialData adds to a
// player response: the chapters, bounded by duration as buildChapters
// describes, the credit, and the Music card, with hasCard false when the page
// shows no card for exactly one song. None is in the /player response, so all
// are reachable only when the watch page has been fetched.
//
// The credit is the channel the page names under the player, and zero when that
// is uploaderID's. The IDs decide it: the page translates a channel's name to
// the request's language, where the player states it as the channel does.
//
// It scans successive matches of each marker, since a match can be a decoy
// assignment or a mention followed by script rather than data, and takes each
// answer from the first object that carries its part of the page: the player
// bar for the chapters (possibly none, e.g. a heatmap-only bar), the owner for
// the credit, the description panel for the card. One object holds them all, so
// a real page is decoded once.
func parseWatchPageData(body []byte, duration time.Duration, uploaderID string) (chapters []Chapter, credit Credit, card musicCard, hasCard bool) {
	html := string(body)
	var items []chapterItem
	var owner Credit
	foundBar, foundDescription := false, false
	for _, marker := range initialDataMarkers {
		for start := 0; !foundBar || !foundDescription; {
			obj, end, ok := extractJSONObjectFrom(html, marker, start)
			if !ok {
				break
			}
			start = end
			var data ytInitialData
			if err := json.Unmarshal(obj, &data); err != nil {
				continue // a decoy or unrelated object; try the next match
			}
			markersMap := data.PlayerOverlays.PlayerOverlayRenderer.
				DecoratedPlayerBarRenderer.DecoratedPlayerBarRenderer.
				PlayerBar.MultiMarkersPlayerBarRenderer.MarkersMap
			if !foundBar && len(markersMap) > 0 {
				items, foundBar = selectChapterItems(markersMap), true
			}
			if owner == (Credit{}) {
				owner = pageOwner(data.Contents)
			}
			if foundDescription {
				continue
			}
			if sd := descriptionPanel(data.EngagementPanels); sd != nil {
				card, hasCard = sd.musicCard()
				foundDescription = true
			}
		}
	}
	if owner.Author != "" && owner.ChannelID != "" && uploaderID != "" && owner.ChannelID != uploaderID {
		credit = owner
	}
	return buildChapters(items, duration), credit, card, hasCard
}
