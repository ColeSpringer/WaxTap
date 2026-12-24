package youtube

import (
	"time"

	"github.com/colespringer/waxtap/v3/format"
)

// Video is the extracted metadata model. YouTube exposes channel metadata rather
// than authoritative artist tags, so WaxTap returns the raw fields and leaves
// tagging policy to the caller.
type Video struct {
	ID        string        // YouTube video ID (canonical, stable identity anchor)
	URL       string        // canonical watch URL (https://www.youtube.com/watch?v=<ID>)
	Title     string        // video title
	Author    string        // channel / uploader name
	ChannelID string        // YouTube channel ID (canonical UC identity anchor)
	Duration  time.Duration // video duration, or 0 when unknown
	// PublishDate is when the video was published, or zero when unknown. It is
	// in the zone YouTube states it in, so its calendar date is the one the
	// watch page shows; call UTC for the instant in UTC.
	PublishDate time.Time
	Description string // video description

	// Thumbnails is the thumbnail ladder as YouTube lists it, largest listed
	// area first. A WEB ladder's URLs can serve WebP or AVIF;
	// [Video.CoverURL] names the video's thumbnail as a widescreen JPEG.
	Thumbnails []Thumbnail
	Chapters   []Chapter // chapter markers in playback order

	// Music is what the video states about the one recording it carries, or
	// nil when it states none. An Art Track states it in its description,
	// which every client returns. Another video can state it on the watch
	// page's Music card, read only where a watch-page pass ran and only when
	// the video's title and channel bear the card out; see [Music].
	Music *Music

	Formats []format.Format // candidate audio (and incidental video) formats

	// LiveStatus reports the broadcast state. On a Video returned by extraction it
	// is LiveNone or LiveWasLive (a completed VOD): currently-live and upcoming
	// videos are rejected earlier and surface as ErrLiveContent / ErrLiveNotStarted
	// sentinels instead of a Video. A listing entry is the other way round: it
	// carries LiveNow or LiveUpcoming where the badge said so, and never
	// LiveWasLive, since a finished stream lists as an ordinary video (see
	// PlaylistEntry.LiveStatus).
	LiveStatus LiveStatus
	// Availability reports whether the video is publicly listed. It is set to
	// AvailabilityPublic or AvailabilityUnlisted only on a watch-page metadata pass
	// (the microformat that carries it is WEB-only); otherwise it is
	// AvailabilityUnknown. Restricted states (private, members-only, geo-blocked,
	// removed, age-gated) surface as availability sentinels, not a Video.
	Availability Availability
}

// watchURL is the canonical watch URL for a video ID, what Video.URL carries on
// every extraction path.
func watchURL(id string) string { return "https://www.youtube.com/watch?v=" + id }

// LiveStatus reports a video's live-broadcast state.
type LiveStatus uint8

const (
	// LiveNone marks a normal, non-live video.
	LiveNone LiveStatus = iota
	// LiveUpcoming marks a scheduled premiere or upcoming stream.
	LiveUpcoming
	// LiveNow marks a currently-live stream.
	LiveNow
	// LiveWasLive marks a completed livestream VOD.
	LiveWasLive
)

func (s LiveStatus) String() string {
	switch s {
	case LiveUpcoming:
		return "upcoming"
	case LiveNow:
		return "live"
	case LiveWasLive:
		return "was_live"
	default:
		return "none"
	}
}

// Availability reports whether a video is publicly listed. It is a tri-state so a
// caller can distinguish a public video from one whose listing state was never
// determined (no watch-page pass ran).
type Availability uint8

const (
	// AvailabilityUnknown means the listing state was not determined.
	AvailabilityUnknown Availability = iota
	// AvailabilityPublic marks a public, listed video.
	AvailabilityPublic
	// AvailabilityUnlisted marks an unlisted (link-only) video.
	AvailabilityUnlisted
)

func (a Availability) String() string {
	switch a {
	case AvailabilityPublic:
		return "public"
	case AvailabilityUnlisted:
		return "unlisted"
	default:
		return "unknown"
	}
}

// AvailabilityFromUnlisted maps a watch-page microformat isUnlisted flag to the
// listing state. It is called only after a watch-page pass has run, so the state
// is determined (Public or Unlisted), never Unknown.
func AvailabilityFromUnlisted(unlisted bool) Availability {
	if unlisted {
		return AvailabilityUnlisted
	}
	return AvailabilityPublic
}

// Thumbnail is one rung of a video's thumbnail ladder, as YouTube lists it.
type Thumbnail struct {
	URL    string // image URL
	Width  int    // listed pixel width, or 0 when unknown
	Height int    // listed pixel height, or 0 when unknown
}

// Chapter marks a titled section within the video.
type Chapter struct {
	Title string        // chapter title
	Start time.Duration // chapter start offset
	// End is the chapter's end offset, derived from the next chapter's start (or
	// the video duration for the last chapter). It is zero when the chapter is
	// open-ended: the last chapter of a video whose duration is unknown or not
	// past the chapter start.
	End time.Duration
}
