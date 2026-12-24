// Package waxtap provides the public WaxTap API for acquiring and processing
// audio.
//
// WaxTap can take audio from YouTube or from a local file. Processing stages
// such as transcoding, cutting, SponsorBlock removal, loudness measurement, and
// loudness normalization are opt-in. By default, downloads keep the selected
// source stream and do not re-encode it.
//
// [Classify] tells a video link from a playlist or channel link without a
// request. [Client.Download] and [Client.Stream] handle one video.
// [Client.DownloadPlaylist] downloads playlist entries with bounded concurrency,
// optional pacing, and an optional limit on download attempts. [Options]
// configures per-host request rates and post-rate-limit cooldowns.
//
// On local files, [Client.Process] runs one file through the same stages, and
// [Client.PlanSplit] and [Client.Split] divide a single-file rip by its CUE
// sheet: PlanSplit reads the sheet against the rip and reports where the
// pieces fall, Split writes them and tags each from the sheet.
//
// The default client chain returns playable audio for public videos with no PO
// token. WEB-family clients need a [POTokenProvider] and remain experimental. For
// byte-exact session coherence with a token minter, [Options.Session] /
// [Options.SessionProvider] adopt an externally supplied guest visitorData,
// cookies, and, when the provider exports them, the browser's user agent and
// client version verbatim instead of bootstrapping; adoption requires a uniform client
// chain ([Options.Client] or a single-family profile override) and resolves once
// per Client.
//
// This top-level package is the stable public surface. The youtube package and
// packages below it are YouTube-specific implementation surfaces; they are
// exported where the facade needs them, but external callers should prefer this
// package.
//
// # Type ownership
//
// To keep the dependency graph acyclic, contract types are defined in the
// package that owns the behavior and re-exported here for convenience:
//   - audio formats and selectors: package format
//   - the PO-token provider contract: package potoken
//   - the SponsorBlock category vocabulary: package sponsorblock
//   - the error taxonomy: package waxerr
//   - extraction models (Video, Playlist): package youtube
//
// Callers can work entirely through waxtap, using names such as
// [BestAudio], [ErrVideoUnavailable], and [POTokenProvider].
//
// # Identity anchors
//
// [Video.ID] (the 11-character video ID) and [Video.ChannelID] (the UC channel
// ID) are the canonical, stable YouTube identifiers. Callers that persist or
// deduplicate should key on these rather than on titles or URLs. [Video.URL] is
// the canonical watch URL derived from [Video.ID].
//
// # Availability errors: skip vs. fail
//
// Info and Download return typed availability sentinels for videos that exist but
// cannot be delivered. A consumer iterating a feed should treat these as "skip
// this item and continue," not as a hard failure, because retrying or updating
// the tool will not help:
//
//   - [ErrLiveContent]: the stream is currently live (retry after it ends)
//   - [ErrLiveNotStarted]: an upcoming premiere or offline stream (retry later)
//   - [ErrLoginRequired]: sign-in, an interactive confirm gate, or a bot check
//     (which can pass later)
//   - [ErrAgeRestricted]: age-gated, whichever client asks
//   - [ErrVideoRestricted]: private (maps a consumer's ErrPrivate)
//   - [ErrMembersOnly]: for a channel's members only, or YouTube Premium's
//   - [ErrGeoBlocked]: blocked in the request IP's region
//   - [ErrVideoUnavailable]: removed or generic-unavailable (maps a consumer's ErrRemoved)
//   - [ErrNoAudioFormats]: no audio rendition exists
//
// One sentinel sits in neither group. [ErrTemporarilyUnavailable] means the
// player refused to describe the video right now and expects to later, which is
// what bulk enumeration draws once a session has asked about enough videos. It
// is not a skip: the video is very likely fine, and a consumer that drops it
// loses a real item. Retry it, in a later run or a fresh session. Enumerate's
// Enrich escapes that throttle by retiring the guest identity and re-asking,
// which a lone Info call cannot do; spend a per-entry budget through
// [EnumerateOptions.MaxEnrich] rather than on Info calls, and read each entry's
// failure from the [EnrichError] that names it.
//
// Enumerate reports a playlist YouTube will not list as [ErrPlaylistUnavailable].
// Its [PlaylistUnavailableError] says why in Kind (not-found, private,
// unviewable, or unknown), read from the ID, an oEmbed lookup, and the layout
// of the refusal page, so it comes out the same in any locale; in English the
// page's wording settles unviewable without the lookup. Not-found is YouTube's
// answer to a guest, not proof of deletion.
//
// A listing that [EnumerateOptions.MaxItems] capped, or that a page failed
// under, returns [Playlist.Continuation], and a later call given it as
// [EnumerateOptions.Continuation] lists on from that entry. It holds no
// session state, so it can be stored and used by another process. One that is
// not this playlist's, or that YouTube no longer reads, is
// [ErrInvalidContinuation]: list from the start.
//
// Everything else is a hard error the consumer should surface: extraction and
// cipher maintenance signals ([ErrExtractionFailed], [ErrCipherSolve],
// [ErrPlaylistParse]), rate limiting ([ErrRateLimited]), incomplete delivery
// ([ErrIncompleteStream], [ErrURLExpired]), token preconditions ([ErrNeedsPOToken]),
// and network or I/O failures. Match sentinels with errors.Is; a [PlayabilityError]
// (via errors.As / errors.AsType) carries YouTube's Status and Reason for finer
// classification. Members-only and geo-blocked matching is best-effort under the
// default en/US locale.
package waxtap
