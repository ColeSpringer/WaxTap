package youtube

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxtap/v3/waxerr"
)

// playlistMeta is the playlist-level metadata pulled from a browse response.
type playlistMeta struct {
	title       string
	author      string
	videoCount  int // the header's stated total; 0 when it states none
	visitorData string
}

// pageHeader is the playlist-level part of a browse page. The first page
// states all of it. A continuation states what it did when measured on WEB
// (2026-11): the title and the sidebar, with no header and no shell.
type pageHeader struct {
	ResponseContext struct {
		VisitorData string `json:"visitorData"`
	} `json:"responseContext"`
	Metadata struct {
		PlaylistMetadataRenderer struct {
			Title string `json:"title"`
		} `json:"playlistMetadataRenderer"`
	} `json:"metadata"`
	Header struct {
		PlaylistHeaderRenderer struct {
			Title     textRuns `json:"title"`
			OwnerText textRuns `json:"ownerText"`
			// NumVideosText is the count on an uploads feed or Shorts shelf.
			NumVideosText textRuns `json:"numVideosText"`
		} `json:"playlistHeaderRenderer"`
	} `json:"header"`
	Sidebar struct {
		PlaylistSidebarRenderer struct {
			Items []struct {
				// Stats lead with the count on an ordinary list, whose page
				// header has no playlistHeaderRenderer.
				PlaylistSidebarPrimaryInfoRenderer struct {
					Stats []textRuns `json:"stats"`
				} `json:"playlistSidebarPrimaryInfoRenderer"`
				PlaylistSidebarSecondaryInfoRenderer struct {
					VideoOwner struct {
						VideoOwnerRenderer struct {
							Title textRuns `json:"title"`
						} `json:"videoOwnerRenderer"`
					} `json:"videoOwner"`
				} `json:"playlistSidebarSecondaryInfoRenderer"`
			} `json:"items"`
		} `json:"playlistSidebarRenderer"`
	} `json:"sidebar"`
	Alerts []struct {
		AlertRenderer struct {
			Type string   `json:"type"`
			Text textRuns `json:"text"`
		} `json:"alertRenderer"`
	} `json:"alerts"`
	// Topbar is the page shell. A refused first page carries it unless it is
	// the unviewable one, in every locale, so only its presence is read.
	Topbar json.RawMessage `json:"topbar"`
}

// browseResponse is the subset of the InnerTube /browse response used to
// enumerate a playlist (web client shape).
type browseResponse struct {
	pageHeader
	Contents struct {
		TwoColumnBrowseResultsRenderer struct {
			Tabs []struct {
				TabRenderer struct {
					Content struct {
						SectionListRenderer struct {
							Contents []struct {
								ItemSectionRenderer struct {
									Contents []playlistItem `json:"contents"`
								} `json:"itemSectionRenderer"`
							} `json:"contents"`
						} `json:"sectionListRenderer"`
					} `json:"content"`
				} `json:"tabRenderer"`
			} `json:"tabs"`
		} `json:"twoColumnBrowseResultsRenderer"`
	} `json:"contents"`
}

// browseAlert is a browse page that answered with an ERROR alert instead of a
// listing. Enumerate classifies it into a PlaylistUnavailableError.
type browseAlert struct {
	reason string // YouTube's alert text, in the request's locale
	// bare marks a first page refused without its shell. A continuation never
	// has the shell, so its alert is never bare.
	bare bool
}

func (a *browseAlert) Error() string { return "waxtap: " + a.reason }

func (a *browseAlert) Unwrap() error { return waxerr.ErrPlaylistUnavailable }

// alert returns the page's ERROR alert, or nil when it has none.
func (h pageHeader) alert() *browseAlert {
	for _, a := range h.Alerts {
		if strings.EqualFold(a.AlertRenderer.Type, "ERROR") {
			return &browseAlert{reason: a.AlertRenderer.Text.String()}
		}
	}
	return nil
}

// meta reads the playlist-level metadata the page states.
func (h pageHeader) meta() playlistMeta {
	meta := playlistMeta{
		visitorData: h.ResponseContext.VisitorData,
		title:       h.Metadata.PlaylistMetadataRenderer.Title,
		author:      h.Header.PlaylistHeaderRenderer.OwnerText.String(),
	}
	if meta.title == "" {
		meta.title = h.Header.PlaylistHeaderRenderer.Title.String()
	}
	if meta.author == "" {
		for _, item := range h.Sidebar.PlaylistSidebarRenderer.Items {
			if a := item.PlaylistSidebarSecondaryInfoRenderer.VideoOwner.VideoOwnerRenderer.Title.String(); a != "" {
				meta.author = a
				break
			}
		}
	}
	// A channel's name can end in a space here, which the player leaves off.
	meta.title, meta.author = strings.TrimSpace(meta.title), strings.TrimSpace(meta.author)
	// The sidebar's first stat is the count wherever measured, its digits a run
	// of their own. The views stat beside it is served as one localized
	// string, as are the page header's parts ("14 videos"), and parseCount
	// reads no count from those.
	meta.videoCount = parseCount(h.Header.PlaylistHeaderRenderer.NumVideosText)
	for _, item := range h.Sidebar.PlaylistSidebarRenderer.Items {
		if stats := item.PlaylistSidebarPrimaryInfoRenderer.Stats; meta.videoCount == 0 && len(stats) > 0 {
			meta.videoCount = parseCount(stats[0])
		}
	}
	return meta
}

// continuationResponse is a paginated browse continuation. YouTube uses two
// shapes: the modern onResponseReceivedActions, and a legacy continuationContents
// form (still returned for some playlists/clients). Both are handled.
type continuationResponse struct {
	rawHeader
	OnResponseReceivedActions []struct {
		AppendContinuationItemsAction struct {
			ContinuationItems []playlistItem `json:"continuationItems"`
		} `json:"appendContinuationItemsAction"`
	} `json:"onResponseReceivedActions"`
	ContinuationContents *struct {
		PlaylistVideoListContinuation playlistVideoList `json:"playlistVideoListContinuation"`
	} `json:"continuationContents"`
}

// rawHeader holds a continuation's header undecoded. Its entries are what a
// continuation is read for, so a header field in a shape pageHeader does not
// expect costs that field and not the page.
type rawHeader struct {
	ResponseContext json.RawMessage `json:"responseContext"`
	Metadata        json.RawMessage `json:"metadata"`
	Header          json.RawMessage `json:"header"`
	Sidebar         json.RawMessage `json:"sidebar"`
	Alerts          json.RawMessage `json:"alerts"`
}

// decode reads what it can of the header and leaves the rest zero.
func (r rawHeader) decode() pageHeader {
	var h pageHeader
	for _, f := range []struct {
		raw json.RawMessage
		dst any
	}{
		{r.ResponseContext, &h.ResponseContext},
		{r.Metadata, &h.Metadata},
		{r.Header, &h.Header},
		{r.Sidebar, &h.Sidebar},
		{r.Alerts, &h.Alerts},
	} {
		if len(f.raw) > 0 {
			_ = json.Unmarshal(f.raw, f.dst)
		}
	}
	return h
}

// playlistVideoList is the contents+continuations container shared by the
// initial page (playlistVideoListRenderer) and the legacy continuation shape
// (playlistVideoListContinuation).
type playlistVideoList struct {
	Contents      []playlistItem `json:"contents"`
	Continuations []struct {
		NextContinuationData struct {
			Continuation string `json:"continuation"`
		} `json:"nextContinuationData"`
	} `json:"continuations"`
}

// legacyToken returns the pre-2020 continuation token, used as a fallback when
// no modern continuationItemRenderer token is present in the contents.
func (l playlistVideoList) legacyToken() string {
	if len(l.Continuations) > 0 {
		return l.Continuations[0].NextContinuationData.Continuation
	}
	return ""
}

// playlistItem is one entry of a playlist item list, in any of the shapes
// YouTube serves: a legacy video, a 2025 lockup view-model video, a
// continuation marker (legacy or view-model form), the legacy single-wrapper
// list (only on initial pages), or a "no videos" notice.
type playlistItem struct {
	PlaylistVideoRenderer     *playlistVideoRenderer `json:"playlistVideoRenderer"`
	LockupViewModel           *lockupViewModel       `json:"lockupViewModel"`
	ContinuationItemRenderer  *continuationMarker    `json:"continuationItemRenderer"`
	ContinuationItemViewModel *continuationMarker    `json:"continuationItemViewModel"`
	// PlaylistVideoListRenderer is the legacy wrapper that nests the items one
	// level deeper; it appears only among an initial page's section contents.
	PlaylistVideoListRenderer *playlistVideoList `json:"playlistVideoListRenderer"`
	// MessageRenderer is YouTube's "no videos in this playlist" notice. Its
	// presence confirms an empty playlist rather than a parse failure.
	MessageRenderer *struct {
		Text textRuns `json:"text"`
	} `json:"messageRenderer"`
}

// isItem reports whether the entry matches a known video or continuation
// shape, meaning the section entries are themselves the playlist items (the
// lockup layout) rather than a legacy wrapper.
func (it playlistItem) isItem() bool {
	return it.PlaylistVideoRenderer != nil || it.LockupViewModel != nil ||
		it.ContinuationItemRenderer != nil || it.ContinuationItemViewModel != nil
}

// continuationMarker is the continuation entry in either naming
// (continuationItemRenderer or continuationItemViewModel). The token has been
// observed in three homes, all covered by token(): directly under
// continuationEndpoint.continuationCommand, nested in the endpoint's
// commandExecutorCommand list, or (view-model pages) under
// continuationCommand.innertubeCommand.
type continuationMarker struct {
	ContinuationEndpoint continuationEndpoint `json:"continuationEndpoint"`
	ContinuationCommand  struct {
		InnertubeCommand continuationEndpoint `json:"innertubeCommand"`
	} `json:"continuationCommand"`
}

func (m continuationMarker) token() string {
	if t := m.ContinuationEndpoint.token(); t != "" {
		return t
	}
	return m.ContinuationCommand.InnertubeCommand.token()
}

// continuationEndpoint carries a continuation token either directly or inside
// a commandExecutorCommand list (live pages bundle the token with unrelated
// commands such as a voting-refresh popup).
type continuationEndpoint struct {
	ContinuationCommand struct {
		Token string `json:"token"`
	} `json:"continuationCommand"`
	CommandExecutorCommand struct {
		Commands []struct {
			ContinuationCommand struct {
				Token string `json:"token"`
			} `json:"continuationCommand"`
		} `json:"commands"`
	} `json:"commandExecutorCommand"`
}

func (e continuationEndpoint) token() string {
	if e.ContinuationCommand.Token != "" {
		return e.ContinuationCommand.Token
	}
	for _, c := range e.CommandExecutorCommand.Commands {
		if c.ContinuationCommand.Token != "" {
			return c.ContinuationCommand.Token
		}
	}
	return ""
}

// itemVideoID returns the entry's video ID for Skip/Stop predicates, without a
// full toEntry parse. It is empty for continuation markers and non-video shapes,
// so a playlist or mix lockup's non-video contentId never reaches the video-keyed
// predicates. It shares lockupViewModel.videoID with toEntry so the two cannot
// diverge.
func (it playlistItem) itemVideoID() string {
	if r := it.PlaylistVideoRenderer; r != nil {
		return r.VideoID
	}
	if l := it.LockupViewModel; l != nil {
		return l.videoID()
	}
	return ""
}

// toEntry builds the entry at playlist position index. now is when the page was
// read, which the age an item states counts back from.
func (it playlistItem) toEntry(index int, now time.Time) (PlaylistEntry, error) {
	if r := it.PlaylistVideoRenderer; r != nil && r.VideoID != "" {
		e := PlaylistEntry{
			VideoID:    r.VideoID,
			Title:      r.Title.String(),
			Duration:   time.Duration(max(0, atoi(r.LengthSeconds))) * time.Second,
			Index:      index,
			LiveStatus: r.liveStatus(),
		}
		e.Author, e.ChannelID = r.ShortByline.channel()
		e.PublishDate, e.PublishPrecision = publishDate(r.VideoInfo.texts(), now)
		return e, nil
	}
	if l := it.LockupViewModel; l != nil && l.ContentID != "" {
		// Only video lockups become entries: playlist, mix, and podcast lockups
		// share this view model and their contentId is not a video ID.
		if !l.isVideo() {
			return PlaylistEntry{}, fmt.Errorf("playlist item %d (lockup %s) is %s, not a video", index, l.ContentID, l.ContentType)
		}
		title := l.Metadata.LockupMetadataViewModel.Title.Content
		if title == "" {
			return PlaylistEntry{}, fmt.Errorf("playlist item %d (lockup %s) has no title", index, l.ContentID)
		}
		// The rest is best-effort: the lockup metadata rows carry the channel and
		// the age, and the thumbnail badge carries a clock string. Missing values
		// are left zero for the opt-in Enrich pass to fill.
		e := PlaylistEntry{
			VideoID:    l.ContentID,
			Title:      title,
			Duration:   l.duration(),
			Index:      index,
			LiveStatus: l.liveStatus(),
		}
		e.Author, e.ChannelID = l.channel()
		_, info := l.rows()
		e.PublishDate, e.PublishPrecision = publishDate(info, now)
		return e, nil
	}
	return PlaylistEntry{}, fmt.Errorf("playlist item %d has no video", index)
}

// playlistVideoRenderer is the legacy playlist item, which YouTube still serves
// for some playlists. lengthSeconds names a length; a live or upcoming item has
// none, and says so through its thumbnail overlay style, its badge, or its
// scheduled start.
type playlistVideoRenderer struct {
	VideoID           string     `json:"videoId"`
	Title             textRuns   `json:"title"`
	ShortByline       bylineText `json:"shortBylineText"`
	VideoInfo         textRuns   `json:"videoInfo"` // "1.1M views", " • ", "2 years ago"
	LengthSeconds     string     `json:"lengthSeconds"`
	ThumbnailOverlays []struct {
		TimeStatus *struct {
			Style string `json:"style"` // LIVE, UPCOMING, DEFAULT, SHORTS
		} `json:"thumbnailOverlayTimeStatusRenderer"`
	} `json:"thumbnailOverlays"`
	Badges []struct {
		MetadataBadgeRenderer struct {
			Style string `json:"style"` // BADGE_STYLE_TYPE_LIVE_NOW on a live item
		} `json:"metadataBadgeRenderer"`
	} `json:"badges"`
	UpcomingEventData *struct {
		StartTime string `json:"startTime"`
	} `json:"upcomingEventData"`
}

// liveStatus classifies the item the way the player response would
// (liveStatusFrom): scheduled first, since a premiere is both.
func (r *playlistVideoRenderer) liveStatus() LiveStatus {
	upcoming := r.UpcomingEventData != nil
	live := false
	for _, ov := range r.ThumbnailOverlays {
		if ov.TimeStatus == nil {
			continue
		}
		switch ov.TimeStatus.Style {
		case "UPCOMING":
			upcoming = true
		case "LIVE":
			live = true
		}
	}
	for _, b := range r.Badges {
		if b.MetadataBadgeRenderer.Style == "BADGE_STYLE_TYPE_LIVE_NOW" {
			live = true
		}
	}
	return liveStatusFrom(upcoming, live, false)
}

// lockupViewModel is the view-model item shape YouTube A/B-serves in place of
// playlistVideoRenderer since 2025. Text nodes here are {content} strings, not
// the runs/simpleText form.
type lockupViewModel struct {
	ContentID   string `json:"contentId"`
	ContentType string `json:"contentType"` // e.g. LOCKUP_CONTENT_TYPE_VIDEO
	Metadata    struct {
		LockupMetadataViewModel struct {
			Title struct {
				Content string `json:"content"`
			} `json:"title"`
			// Image is the channel's avatar, or a collaboration's stack of them.
			Image struct {
				DecoratedAvatarViewModel struct {
					A11yLabel       string     `json:"a11yLabel"` // "Go to channel NAME", worded in HL
					RendererContext tapContext `json:"rendererContext"`
				} `json:"decoratedAvatarViewModel"`
				AvatarStackViewModel struct {
					RendererContext tapContext `json:"rendererContext"`
				} `json:"avatarStackViewModel"`
			} `json:"image"`
			Metadata struct {
				ContentMetadataViewModel struct {
					MetadataRows []struct {
						MetadataParts []struct {
							Text linkedText `json:"text"`
						} `json:"metadataParts"`
					} `json:"metadataRows"`
				} `json:"contentMetadataViewModel"`
			} `json:"metadata"`
		} `json:"lockupMetadataViewModel"`
	} `json:"metadata"`
	ContentImage struct {
		lockupThumbnail
		// CollectionThumbnailViewModel holds a station's picture.
		CollectionThumbnailViewModel struct {
			PrimaryThumbnail lockupThumbnail `json:"primaryThumbnail"`
		} `json:"collectionThumbnailViewModel"`
	} `json:"contentImage"`
}

// lockupThumbnail is a lockup's picture with the badges over it.
type lockupThumbnail struct {
	ThumbnailViewModel struct {
		Overlays []struct {
			ThumbnailOverlayBadgeViewModel struct {
				ThumbnailBadges []thumbnailBadge `json:"thumbnailBadges"`
			} `json:"thumbnailOverlayBadgeViewModel"`
			ThumbnailBottomOverlayViewModel struct {
				Badges []thumbnailBadge `json:"badges"`
			} `json:"thumbnailBottomOverlayViewModel"`
		} `json:"overlays"`
	} `json:"thumbnailViewModel"`
}

// linkedText is the view-model form of bylineText: a string whose runs carry
// the channel's browse navigation.
type linkedText struct {
	Content     string `json:"content"`
	CommandRuns []struct {
		OnTap tapAction `json:"onTap"`
	} `json:"commandRuns"`
}

// channelID returns the first channel the text links, or "" when it links none.
func (t linkedText) channelID() string {
	for _, r := range t.CommandRuns {
		if id := r.OnTap.InnertubeCommand.channelID(); id != "" {
			return id
		}
	}
	return ""
}

// tapContext is how an avatar or a dialog's list item carries its tapAction.
type tapContext struct {
	CommandContext struct {
		OnTap tapAction `json:"onTap"`
	} `json:"commandContext"`
}

// tapAction is where tapping a view model leads.
type tapAction struct {
	InnertubeCommand channelEndpoint `json:"innertubeCommand"`
}

// channelEndpoint is where a channel's name or avatar leads: to the channel, or
// for a collaboration to a dialog that lists its channels.
type channelEndpoint struct {
	BrowseEndpoint struct {
		BrowseID string `json:"browseId"`
	} `json:"browseEndpoint"`
	// ShowDialogCommand is held undecoded and read on its own (see lead), so a
	// shape this reader does not expect costs a collaboration its channel and
	// not the page.
	ShowDialogCommand json.RawMessage `json:"showDialogCommand"`
}

// channelID returns the channel the endpoint opens, or "" when it opens
// something else, such as a hashtag or a topic. The full isChannelID check keeps
// a malformed or truncated UC value out of the entry.
func (e channelEndpoint) channelID() string {
	if id := e.BrowseEndpoint.BrowseID; isChannelID(id) {
		return id
	}
	return ""
}

// lead returns the name and ID of the first channel the endpoint's dialog
// lists, or "" when it opens no such dialog. That is a collaboration's
// uploader, or the artist's own channel where a VEVO one uploaded. A listing's
// dialog links the channel from the whole item, a watch page's from its title.
func (e channelEndpoint) lead() (name, channelID string) {
	if len(e.ShowDialogCommand) == 0 {
		return "", ""
	}
	var dialog struct {
		PanelLoadingStrategy struct {
			InlineContent struct {
				DialogViewModel struct {
					CustomContent struct {
						ListViewModel struct {
							ListItems []struct {
								ListItemViewModel struct {
									Title           linkedText `json:"title"`
									RendererContext tapContext `json:"rendererContext"`
								} `json:"listItemViewModel"`
							} `json:"listItems"`
						} `json:"listViewModel"`
					} `json:"customContent"`
				} `json:"dialogViewModel"`
			} `json:"inlineContent"`
		} `json:"panelLoadingStrategy"`
	}
	_ = json.Unmarshal(e.ShowDialogCommand, &dialog)
	channels := dialog.PanelLoadingStrategy.InlineContent.DialogViewModel.CustomContent.ListViewModel.ListItems
	if len(channels) == 0 {
		return "", ""
	}
	first := channels[0].ListItemViewModel
	return strings.TrimSpace(first.Title.Content),
		cmp.Or(first.RendererContext.CommandContext.OnTap.InnertubeCommand.channelID(), first.Title.channelID())
}

// thumbnailBadge is one badge of a thumbnail overlay; the duration badge's
// Text is a clock string. Both observed overlay forms
// (thumbnailOverlayBadgeViewModel and thumbnailBottomOverlayViewModel) nest
// the same badge type.
type thumbnailBadge struct {
	ThumbnailBadgeViewModel struct {
		Text string `json:"text"`
		// BadgeStyle names what the badge is: a duration badge is DEFAULT, a
		// live one THUMBNAIL_OVERLAY_BADGE_STYLE_LIVE.
		BadgeStyle string `json:"badgeStyle"`
	} `json:"thumbnailBadgeViewModel"`
}

// isVideo reports whether the lockup is a video, not a playlist/mix/podcast that
// shares this view model. A station is a channel's round-the-clock live stream
// under an ordinary video ID, and a TV episode has no contentType.
func (l *lockupViewModel) isVideo() bool {
	switch l.ContentType {
	case "", "LOCKUP_CONTENT_TYPE_VIDEO", "LOCKUP_CONTENT_TYPE_STATION":
		return true
	}
	return false
}

// videoID returns the lockup's video ID, or "" when it is not a video lockup.
func (l *lockupViewModel) videoID() string {
	if l.isVideo() {
		return l.ContentID
	}
	return ""
}

// rows returns the text under the title: the channel's row, and what the others
// say, the views and the age on an ordinary entry. YouTube leaves the channel's
// row off some entries, so a lone row is the channel's only when it links one.
// A row of badges has no text and does not count.
func (l *lockupViewModel) rows() (channel linkedText, info []string) {
	var rows [][]linkedText
	for _, row := range l.Metadata.LockupMetadataViewModel.Metadata.ContentMetadataViewModel.MetadataRows {
		var texts []linkedText
		for _, part := range row.MetadataParts {
			if part.Text.Content != "" {
				texts = append(texts, part.Text)
			}
		}
		if len(texts) > 0 {
			rows = append(rows, texts)
		}
	}
	if len(rows) > 1 || len(rows) == 1 && rows[0][0].channelID() != "" {
		channel, rows = rows[0][0], rows[1:]
	}
	for _, row := range rows {
		for _, text := range row {
			info = append(info, text.Content)
		}
	}
	return channel, info
}

// channel returns the name and ID of the channel the lockup credits: its row's,
// or where YouTube left the row off, its avatar's. A collaboration's row joins
// its channels' names in the request's locale ("A and B") with no link, so the
// first of them is read from the avatars' dialog. Names are trimmed, as the
// player states them. Best-effort: what the lockup lacks is "", and so is a name only
// the avatar has under an HL other than English.
func (l *lockupViewModel) channel() (name, channelID string) {
	image := l.Metadata.LockupMetadataViewModel.Image
	if name, id := image.AvatarStackViewModel.RendererContext.CommandContext.OnTap.InnertubeCommand.lead(); name != "" {
		return name, id
	}
	avatar := image.DecoratedAvatarViewModel
	row, _ := l.rows()
	name = row.Content
	if label, ok := strings.CutPrefix(avatar.A11yLabel, "Go to channel "); ok && name == "" {
		name = label
	}
	return strings.TrimSpace(name), cmp.Or(row.channelID(), avatar.RendererContext.CommandContext.OnTap.InnertubeCommand.channelID())
}

// eachBadge visits every thumbnail badge in either overlay form, the walk
// duration and liveStatus share.
func (l *lockupViewModel) eachBadge(visit func(thumbnailBadge)) {
	for _, picture := range []lockupThumbnail{l.ContentImage.lockupThumbnail, l.ContentImage.CollectionThumbnailViewModel.PrimaryThumbnail} {
		for _, ov := range picture.ThumbnailViewModel.Overlays {
			for _, b := range ov.ThumbnailOverlayBadgeViewModel.ThumbnailBadges {
				visit(b)
			}
			for _, b := range ov.ThumbnailBottomOverlayViewModel.Badges {
				visit(b)
			}
		}
	}
}

// duration returns the clock duration from the thumbnail overlay badge, the
// only place a lockup carries one. Best-effort: no parseable badge yields 0.
func (l *lockupViewModel) duration() time.Duration {
	var d time.Duration
	l.eachBadge(func(b thumbnailBadge) {
		if d > 0 {
			return
		}
		if parsed, ok := parseBadgeDuration(b.ThumbnailBadgeViewModel.Text); ok {
			d = parsed
		}
	})
	return d
}

// liveStatus reads the badge the duration would have come from: a live item
// carries the LIVE badge style, an upcoming one the text UPCOMING (yt-dlp
// reads the same two signals).
func (l *lockupViewModel) liveStatus() LiveStatus {
	upcoming, live := false, false
	l.eachBadge(func(b thumbnailBadge) {
		v := b.ThumbnailBadgeViewModel
		if strings.EqualFold(strings.TrimSpace(v.Text), "UPCOMING") {
			upcoming = true
		}
		if v.BadgeStyle == "THUMBNAIL_OVERLAY_BADGE_STYLE_LIVE" || strings.EqualFold(strings.TrimSpace(v.Text), "LIVE") {
			live = true
		}
	})
	return liveStatusFrom(upcoming, live, false)
}

// publishDate returns the date the first age among an item's texts gives, and
// the unit it is known to. A live or scheduled item states no age.
func publishDate(texts []string, now time.Time) (time.Time, DatePrecision) {
	for _, text := range texts {
		if t, p := relativeAge(text, now); p != PrecisionUnknown {
			return t, p
		}
	}
	return time.Time{}, PrecisionUnknown
}

// relativeAge reads an age as a listing words it in English, "8 months ago" or
// "Streamed 2 weeks ago", and returns the time that long before now, in UTC,
// with the unit the age is in. YouTube rounds an age down in calendar units, so
// the video is that old or up to one unit older. Any other text is no date.
func relativeAge(text string, now time.Time) (time.Time, DatePrecision) {
	words := strings.Fields(text)
	if len(words) < 3 {
		return time.Time{}, PrecisionUnknown
	}
	words = words[len(words)-3:]
	n, err := strconv.Atoi(words[0])
	if err != nil || words[2] != "ago" {
		return time.Time{}, PrecisionUnknown
	}
	now = now.UTC().Truncate(time.Second)
	switch strings.TrimSuffix(words[1], "s") {
	case "second":
		return now.Add(-time.Duration(n) * time.Second), PrecisionSecond
	case "minute":
		return now.Add(-time.Duration(n) * time.Minute), PrecisionMinute
	case "hour":
		return now.Add(-time.Duration(n) * time.Hour), PrecisionHour
	case "day":
		return now.AddDate(0, 0, -n), PrecisionDay
	case "week":
		return now.AddDate(0, 0, -7*n), PrecisionWeek
	case "month":
		return monthsBefore(now, n), PrecisionMonth
	case "year":
		return monthsBefore(now, 12*n), PrecisionYear
	}
	return time.Time{}, PrecisionUnknown
}

// monthsBefore returns t less n calendar months, on the month's last day when it
// is too short for t's: March 31 less one month is February 28, where AddDate
// runs over into March 3.
func monthsBefore(t time.Time, n int) time.Time {
	back := t.AddDate(0, -n, 0)
	if back.Day() != t.Day() {
		back = back.AddDate(0, 0, -back.Day())
	}
	return back
}

// parseBadgeDuration parses a thumbnail badge clock string ("3:05" or
// "1:02:03"). Non-clock badges such as "LIVE" report false.
func parseBadgeDuration(s string) (time.Duration, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	total := 0
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		// Every part after the first is a sexagesimal digit: "99:99" and
		// "1:200:03" are not clocks, and reading them as one would report a
		// duration for a badge that says something else.
		if err != nil || n < 0 || (i > 0 && n > 59) {
			return 0, false
		}
		total = total*60 + n
	}
	return time.Duration(total) * time.Second, true
}

// countSeparators are the group separators YouTube's locales put in a count:
// comma, period, space, NBSP, narrow NBSP, apostrophe, right single quote.
const countSeparators = ",. \u00a0\u202f'\u2019"

// parseCount reads a localized count such as "6,131 videos" or "동영상 6,131개"
// from the one run made only of ASCII digits and group separators, wherever
// the locale puts it. Anything it cannot read exactly is 0, which beats a
// wrong count.
func parseCount(t textRuns) int {
	n := -1
	for _, r := range t.Runs {
		v, ok := countRun(r.Text)
		if !ok {
			continue
		}
		if n >= 0 {
			return 0 // two numbers, and which one counts would be a guess
		}
		n = v
	}
	return max(n, 0)
}

// countRun parses one run as a count: ungrouped digits, or groups of exactly
// three after a first of one to three under a single separator. So "1.2" is no
// count, and neither is a lakh grouping; an uploads feed states at most 20,000.
func countRun(s string) (int, bool) {
	s = strings.Trim(s, " \u00a0\u202f")
	var sep rune
	var digits strings.Builder
	group, groups := 0, 0 // digits in the open group, and groups closed
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
			group++
		case strings.ContainsRune(countSeparators, r):
			if sep != 0 && r != sep {
				return 0, false
			}
			sep = r
			if (groups == 0 && (group < 1 || group > 3)) || (groups > 0 && group != 3) {
				return 0, false
			}
			group, groups = 0, groups+1
		default:
			return 0, false
		}
	}
	if group == 0 || (groups > 0 && group != 3) {
		return 0, false
	}
	n, err := strconv.Atoi(digits.String())
	return n, err == nil
}

// textRuns models YouTube's {runs:[{text}]} or {simpleText} text nodes.
type textRuns struct {
	SimpleText string `json:"simpleText"`
	Runs       []struct {
		Text string `json:"text"`
	} `json:"runs"`
}

// texts returns the runs' text one by one, for a node whose runs are separate
// facts, as videoInfo's are.
func (t textRuns) texts() []string {
	out := make([]string, len(t.Runs))
	for i, r := range t.Runs {
		out[i] = r.Text
	}
	return out
}

// bylineText is a channel byline: a text node whose runs also carry the channel's
// browse navigation, so its UC channel ID can be read at enumerate time without a
// per-video Enrich.
type bylineText struct {
	SimpleText string `json:"simpleText"`
	Runs       []struct {
		Text               string          `json:"text"`
		NavigationEndpoint channelEndpoint `json:"navigationEndpoint"`
	} `json:"runs"`
}

// channel returns the name and ID of the channel the byline credits, each ""
// when it states none. A collaboration's byline joins its channels' names and
// opens their dialog instead of a channel, so the first is read from there.
func (b bylineText) channel() (name, channelID string) {
	name = b.SimpleText
	for _, r := range b.Runs {
		if first, id := r.NavigationEndpoint.lead(); first != "" {
			return first, id
		}
		name += r.Text
		channelID = cmp.Or(channelID, r.NavigationEndpoint.channelID())
	}
	return strings.TrimSpace(name), channelID
}

func (t textRuns) String() string {
	if t.SimpleText != "" {
		return t.SimpleText
	}
	var b strings.Builder
	for _, r := range t.Runs {
		b.WriteString(r.Text)
	}
	return b.String()
}

// parseBrowseInitial parses the first browse page: playlist metadata, the first
// batch of video items, and the continuation token (if any).
func parseBrowseInitial(body []byte) (playlistMeta, []playlistItem, string, error) {
	var br browseResponse
	if err := json.Unmarshal(body, &br); err != nil {
		return playlistMeta{}, nil, "", fmt.Errorf("decode browse response: %w", err)
	}

	if a := br.alert(); a != nil {
		a.bare = len(br.Topbar) == 0 || string(br.Topbar) == "null"
		return playlistMeta{}, nil, "", a
	}
	meta := br.meta()

	isr := firstItemSection(br)
	list := playlistListFrom(isr)
	if len(list.Contents) == 0 {
		return meta, nil, "", zeroItemsError(isr)
	}
	entries, token := splitItems(list.Contents)
	if token == "" {
		token = list.legacyToken()
	}
	meta.author = bareOwner(meta.author, entries)
	return meta, entries, token, nil
}

// bareOwner takes the "by" off the owner a page of playlistVideoRenderer items
// states as "by NAME". The wording follows HL, and any but English stays.
func bareOwner(author string, items []playlistItem) string {
	if slices.ContainsFunc(items, func(it playlistItem) bool { return it.PlaylistVideoRenderer != nil }) {
		return strings.TrimPrefix(author, "by ")
	}
	return author
}

// zeroItemsError classifies an alert-free page with no parsed items. An empty
// legacy wrapper or a "no videos" notice confirms an empty playlist. Any other
// shape indicates that the parser may be stale.
func zeroItemsError(isr []playlistItem) error {
	for _, it := range isr {
		if it.PlaylistVideoListRenderer != nil || it.MessageRenderer != nil {
			return waxerr.ErrPlaylistEmpty
		}
	}
	return fmt.Errorf("no recognized playlist contents: %w", waxerr.ErrPlaylistParse)
}

// parseBrowseContinuation parses a continuation page, handling both the modern
// onResponseReceivedActions shape and the legacy continuationContents shape. A
// page that parses to neither entries nor a further token is classified as a
// stale parser, the same signal parseBrowseInitial gives for page one:
// returning success would silently truncate the enumeration when YouTube
// renames the action or marker shapes. (A marker rename on a page that still
// yields entries is indistinguishable from the legitimate final page and
// cannot be detected here.)
//
// Two such pages are answers and not shapes (both measured 2026-11). A
// playlist made private or deleted since the token was issued answers with
// the alert a first page gives, returned as a browseAlert. A token at or past
// the end of a playlist, one that shrank since, answers with the header and
// no action or contents at all: the end of the listing, returned as no
// entries and no token.
func parseBrowseContinuation(body []byte) (playlistMeta, []playlistItem, string, error) {
	var cr continuationResponse
	if err := json.Unmarshal(body, &cr); err != nil {
		return playlistMeta{}, nil, "", fmt.Errorf("decode continuation: %w", err)
	}
	var entries []playlistItem
	var token string
	if len(cr.OnResponseReceivedActions) > 0 {
		// The first action only. Every continuation observed carries its items
		// there, and an action of another shape leaves entries and token empty,
		// which reports as ErrPlaylistParse below: a page WaxTap cannot read is
		// a parser change to make deliberately, not a shape to guess at.
		entries, token = splitItems(cr.OnResponseReceivedActions[0].AppendContinuationItemsAction.ContinuationItems)
	} else if cr.ContinuationContents != nil {
		// Legacy shape.
		list := cr.ContinuationContents.PlaylistVideoListContinuation
		entries, token = splitItems(list.Contents)
		if token == "" {
			token = list.legacyToken()
		}
	}
	h := cr.decode()
	if len(entries) == 0 && token == "" {
		if a := h.alert(); a != nil {
			return playlistMeta{}, nil, "", a
		}
		pastEnd := len(cr.OnResponseReceivedActions) == 0 && cr.ContinuationContents == nil
		if !pastEnd || h.Metadata.PlaylistMetadataRenderer.Title == "" {
			return playlistMeta{}, nil, "", fmt.Errorf("no recognized continuation contents: %w", waxerr.ErrPlaylistParse)
		}
	}
	meta := h.meta()
	meta.author = bareOwner(meta.author, entries)
	return meta, entries, token, nil
}

// firstItemSection returns the contents of the first item section, the level
// at which both playlist layouts carry their items.
func firstItemSection(br browseResponse) []playlistItem {
	tabs := br.Contents.TwoColumnBrowseResultsRenderer.Tabs
	if len(tabs) == 0 {
		return nil
	}
	sections := tabs[0].TabRenderer.Content.SectionListRenderer.Contents
	if len(sections) == 0 {
		return nil
	}
	return sections[0].ItemSectionRenderer.Contents
}

// playlistListFrom extracts the item list from a section's contents. The
// legacy layout nests the items one level deeper in a single
// playlistVideoListRenderer wrapper; the lockup layout serves the items
// directly as section entries.
func playlistListFrom(isr []playlistItem) playlistVideoList {
	for _, it := range isr {
		if it.PlaylistVideoListRenderer != nil {
			return *it.PlaylistVideoListRenderer
		}
	}
	for _, it := range isr {
		if it.isItem() {
			return playlistVideoList{Contents: isr}
		}
	}
	return playlistVideoList{}
}

// splitItems separates video entries from the continuation marker, which may
// arrive in the legacy renderer or the view-model form (lockup pages have been
// seen with either).
func splitItems(items []playlistItem) (entries []playlistItem, token string) {
	for _, it := range items {
		if m := cmp.Or(it.ContinuationItemRenderer, it.ContinuationItemViewModel); m != nil {
			if t := m.token(); t != "" {
				token = t
			}
			continue
		}
		entries = append(entries, it)
	}
	return entries, token
}
