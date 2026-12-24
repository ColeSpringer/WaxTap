package waxtap

import "github.com/colespringer/waxtap/v3/waxerr"

// Re-exported sentinel errors. The canonical definitions live in package waxerr;
// match them with errors.Is.
var (
	// YouTube extraction maintenance signals.
	ErrExtractionFailed = waxerr.ErrExtractionFailed
	ErrCipherSolve      = waxerr.ErrCipherSolve
	ErrNeedsPOToken     = waxerr.ErrNeedsPOToken
	ErrURLExpired       = waxerr.ErrURLExpired
	// ErrIncompleteStream indicates that a client returned a detectably truncated
	// stream. Another client may still deliver the complete stream.
	ErrIncompleteStream = waxerr.ErrIncompleteStream

	// Availability failures.
	ErrVideoUnavailable = waxerr.ErrVideoUnavailable
	ErrVideoRestricted  = waxerr.ErrVideoRestricted
	// ErrLoginRequired indicates a video that wants a sign-in or an interactive
	// confirmation, or a bot check, which can pass later.
	ErrLoginRequired = waxerr.ErrLoginRequired
	// ErrLiveContent indicates a stream that is currently live; ErrLiveNotStarted
	// indicates an upcoming/premiere or offline stream that may become available.
	ErrLiveContent    = waxerr.ErrLiveContent
	ErrLiveNotStarted = waxerr.ErrLiveNotStarted
	// ErrAgeRestricted, ErrMembersOnly, and ErrGeoBlocked are specific availability
	// verdicts. YouTube age-gates a video on every client, so forcing another one
	// does not help.
	ErrAgeRestricted  = waxerr.ErrAgeRestricted
	ErrMembersOnly    = waxerr.ErrMembersOnly
	ErrGeoBlocked     = waxerr.ErrGeoBlocked
	ErrNoAudioFormats = waxerr.ErrNoAudioFormats
	// ErrRequestedFormatUnavailable indicates an explicit itag/codec selector
	// matched none of the available audio formats. It is distinct from
	// ErrNoAudioFormats, which means no usable audio formats exist.
	ErrRequestedFormatUnavailable = waxerr.ErrRequestedFormatUnavailable

	// Throttling.
	ErrRateLimited = waxerr.ErrRateLimited
	// ErrTemporarilyUnavailable marks a playlist entry the metadata throttle
	// refused and the rotation-and-retry escape could not settle before its
	// budget ran out. It is not an availability verdict: skipping on it
	// permanently drops videos that are very likely fine; retry in a later run.
	ErrTemporarilyUnavailable = waxerr.ErrTemporarilyUnavailable

	// Input / routing.
	ErrIsPlaylist = waxerr.ErrIsPlaylist
	// ErrIsChannel indicates a channel URL was passed where a single video is
	// required.
	ErrIsChannel      = waxerr.ErrIsChannel
	ErrInvalidVideoID = waxerr.ErrInvalidVideoID
	// ErrVideoIDTooShort and ErrVideoIDTooLong indicate an all-ID-character token
	// of the wrong length (a video ID is exactly 11 characters).
	ErrVideoIDTooShort   = waxerr.ErrVideoIDTooShort
	ErrVideoIDTooLong    = waxerr.ErrVideoIDTooLong
	ErrInvalidPlaylistID = waxerr.ErrInvalidPlaylistID
	// ErrInvalidContinuation indicates an EnumerateOptions.Continuation that
	// Enumerate did not return for this playlist, or that YouTube no longer
	// reads. List from the start.
	ErrInvalidContinuation = waxerr.ErrInvalidContinuation
	// ErrPlaylistParse is a maintenance signal, not a bad input: the playlist
	// response parsed but matched no known shape.
	ErrPlaylistParse = waxerr.ErrPlaylistParse
	// ErrPlaylistUnavailable indicates that YouTube refused to list a playlist.
	// [PlaylistUnavailableError] carries the reason and the kind of refusal.
	ErrPlaylistUnavailable = waxerr.ErrPlaylistUnavailable
	// ErrPlaylistEmpty indicates that a valid playlist contains no videos.
	ErrPlaylistEmpty = waxerr.ErrPlaylistEmpty
	// ErrShortsPlaylist indicates that WaxTap cannot enumerate a channel's Shorts
	// shelf playlist. It wraps [ErrUnsupportedInput].
	ErrShortsPlaylist = waxerr.ErrShortsPlaylist

	// Processing / local files.
	ErrIncompatibleSpec = waxerr.ErrIncompatibleSpec
	ErrUnsupportedInput = waxerr.ErrUnsupportedInput

	// ErrInvalidConfig indicates invalid or conflicting library configuration.
	ErrInvalidConfig = waxerr.ErrInvalidConfig
)

// Re-exported structured error types. Each satisfies error on its pointer type
// (like *os.PathError), so ask for the pointer:
//
//	if pe, ok := errors.AsType[*PlayabilityError](err); ok { /* pe.Status, pe.Reason */ }
//
// With errors.As that means a double-pointer target (var pe *PlayabilityError;
// errors.As(err, &pe)). The value form errors.As(err, &PlayabilityError{}) panics.
type (
	RateLimitError   = waxerr.RateLimitError
	ExtractionError  = waxerr.ExtractionError
	PlayabilityError = waxerr.PlayabilityError
	HTTPStatusError  = waxerr.HTTPStatusError
	// ProviderError reports a failed player-context or session provider call.
	ProviderError = waxerr.ProviderError
	// RequestedFormatError reports that an explicit itag/codec selector matched no
	// available audio format and lists the available alternatives.
	RequestedFormatError = waxerr.RequestedFormatError
	// PlaylistUnavailableError reports why YouTube considers a playlist
	// inaccessible.
	PlaylistUnavailableError = waxerr.PlaylistUnavailableError
)

// PlaylistUnavailableKind is why YouTube refused a playlist, as far as a
// signed-out guest can tell.
type PlaylistUnavailableKind = waxerr.PlaylistUnavailableKind

// PlaylistUnavailableKind values.
const (
	// PlaylistUnavailableUnknown means the refusal was not classified. A
	// channel's uploads feed is always this: a channel with no uploads answers
	// exactly as a deleted one.
	PlaylistUnavailableUnknown = waxerr.PlaylistUnavailableUnknown
	// PlaylistUnavailableNotFound means YouTube reports no such playlist to a
	// guest, which is not proof of deletion.
	PlaylistUnavailableNotFound = waxerr.PlaylistUnavailableNotFound
	// PlaylistUnavailablePrivate means the playlist exists but is hidden from
	// this session. Watch Later and the Liked lists always are.
	PlaylistUnavailablePrivate = waxerr.PlaylistUnavailablePrivate
	// PlaylistUnavailableUnviewable means the ID names no type YouTube serves a
	// listing for, such as a mix or radio, or is not a playlist ID at all.
	PlaylistUnavailableUnviewable = waxerr.PlaylistUnavailableUnviewable
)
