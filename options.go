package waxtap

import (
	"log/slog"
	"net/http"
	"time"
)

// Options configures a Client. The zero value is usable; New fills in defaults
// for retry policy and limits. Timeouts has none, a zero field adds no deadline
// (the CLI supplies its own). All fields are read once during New.
type Options struct {
	// HTTPClient is used for all requests. It should set a DialContext and a
	// conservative Timeout, or rely on the per-operation context deadlines
	// WaxTap applies (see Timeouts). A no-timeout client on a dead proxy cannot
	// leak goroutines because WaxTap still bounds each operation by context. If
	// nil, a default client is used.
	HTTPClient *http.Client

	// Logger receives structured logs. If nil, logging is discarded; the CLI
	// installs its own handler.
	Logger *slog.Logger

	// Locale sets the InnerTube host language (hl) and content region (gl). The
	// zero value defaults to en / US.
	Locale Locale

	// CacheDir is the base directory for the on-disk player cache. Empty selects
	// os.UserCacheDir()/waxtap.
	CacheDir string
	// DisableDiskCache turns off on-disk player cache reads and writes.
	DisableDiskCache bool

	// TempDir is where intermediate/staging files are written; empty uses the OS
	// temp dir. MaxTempBytes optionally guards total staging size (0 =
	// unlimited). This is useful in constrained containers.
	TempDir string
	// MaxTempBytes limits temporary staging bytes. Zero disables the limit.
	MaxTempBytes int64

	Concurrency Concurrency // limits parallel network and audio-processing work
	Timeouts    Timeouts    // sets per-operation deadlines
	Retry       RetryPolicy // tunes HTTP retries and backoff
	Politeness  Politeness  // limits request rate and applies cooldowns

	// ProfileOverridePath points at a strict JSON file that replaces the built-in
	// YouTube client profile chain at startup. Use it to refresh client versions,
	// user agents, or device fingerprints without rebuilding.
	ProfileOverridePath string

	// ChromeMajor overrides the emulated Chrome major for the built-in WEB-family
	// client identities. Zero selects the built-in default.
	//
	// The value applies to the default profile chain and to built-in WEB requests
	// used for discovery and fallbacks. It does not modify profiles loaded from
	// ProfileOverridePath, so the two options cannot be combined. An adopted
	// session carrying its own UserAgent outranks it on the adopted chain,
	// watch-page fallback included. New rejects values outside 0..999.
	ChromeMajor int

	SponsorBlock SponsorBlockOptions // configures SponsorBlock API access

	// POTokenProvider supplies PO tokens for profiles that require them. WaxTap may
	// call it during extraction for a player-scope token and during resolution for
	// a GVS-scope stream token. When a download refresh follows a 403, WaxTap
	// passes the failure details in the request. Nil means no provider is
	// configured.
	POTokenProvider POTokenProvider

	// PlayerContextProvider enables the opt-in WEB SABR audio path: it supplies an
	// attested /player streaming context (from an external attesting browser such
	// as WaxSeal) that WaxTap streams Go-side. When set, WaxTap tries the WEB
	// context first (even over a forced Client, whose chain stays the fallback)
	// and falls back to the normal extraction chain on a context failure. Info
	// and InfoResult ask in the other order, the chain first. The
	// stream sends the context's own token; it needs a GVS PO-token provider too,
	// to mint one when a context carries none and to replace one YouTube rejects.
	// New rejects a configuration without one rather than failing each download.
	// Nil leaves WaxTap on its default chain.
	//
	// A provider that also implements [potoken.SessionInvalidator] is told when
	// its contexts keep delivering capped streams, so it can retire the session
	// behind them and mint later contexts from a fresh one.
	// [NewSidecarPlayerContextProvider] implements it.
	PlayerContextProvider PlayerContextProvider

	// Client, when non-empty, forces a single built-in client as the whole
	// strategy chain instead of the default multi-client fallback. Valid values
	// are "web", "ios", "android_vr", "visionos", and "web_embedded". It applies the built-in
	// WEB-family User-Agent / ChromeMajor treatment. It is mutually exclusive with
	// ProfileOverridePath. A configured PlayerContextProvider is tried before
	// this chain; the forced client serves as its fallback.
	Client string

	// Session is an externally supplied guest identity (visitorData + cookies,
	// with the browser identity fields, see [potoken.Session])
	// WaxTap adopts verbatim instead of bootstrapping its own, for byte-exact
	// session coherence with a PO-token minter. Session.VisitorData must be the
	// browser's exact X-Goog-Visitor-Id literal (the URL-escaped form in
	// ytcfg.VISITOR_DATA); it is re-sent with no escape/unescape.
	//
	// Adoption requires a uniform client chain (set Client, or a ProfileOverridePath
	// whose profiles are all one InnerTube client); the default multi-client chain
	// is rejected so an adopted session is never routed through a different client.
	// If resolution fails, extraction aborts rather than falling back to a random
	// synthetic visitorData. Adopted cookies need an HTTPClient with a cookie jar;
	// login cookies are dropped (adoption assumes a guest session). The adopted
	// session is resolved once per Client, so long-running services should recreate
	// the Client per task. It also cannot be replaced when googlevideo caps
	// delivery on it; use SessionProvider for that. Mutually exclusive with
	// SessionProvider.
	Session *POTokenSession

	// SessionProvider resolves the adopted guest identity lazily, at most once per
	// Client (cached on success), under Timeouts.WebContext (with the browser
	// identity fields, see [potoken.Session]). It is the pull-based form of
	// Session and shares its uniform-chain requirement. Mutually exclusive with
	// Session.
	//
	// A provider that also implements [potoken.SessionInvalidator] can replace its
	// session mid-download when googlevideo caps delivery on it; without that, a
	// capped session has no escape and the download fails.
	// [NewSidecarSessionProvider] implements it.
	SessionProvider POTokenSessionProvider
}

// Locale sets InnerTube localization hints. The zero value uses en / US.
//
// HL affects localized UI text YouTube returns, including some error reasons.
// Availability classification of members-only and geo-blocked videos matches
// those reason strings and is tuned for English, so a non-English HL may report
// [ErrVideoUnavailable] instead of [ErrMembersOnly] or [ErrGeoBlocked] (both are
// still skip-class verdicts). A playlist listing is worded in HL too: under one
// other than English its entries carry no PublishDate, an upcoming one is not
// marked, and one that YouTube lists without a channel row has its ChannelID but
// no Author. GL is a content-region hint; it does not change the request IP or
// bypass geo restrictions. Titles and descriptions are usually returned
// as-authored.
type Locale struct {
	HL string // host language, e.g. "en", "de", "ja"
	GL string // content region, e.g. "US", "DE", "JP"
}

// Concurrency bounds parallel work. Zero values select conservative defaults at
// New time.
type Concurrency struct {
	// Downloads is the max simultaneous downloads (e.g. across a playlist run).
	// It must be >= 0; zero selects the default. A negative value is
	// ErrInvalidConfig, not a request to disable the bound.
	Downloads int
	// Chunks is the max parallel ranged chunks within a single download. Kept
	// low by default, especially for CLI playlist runs. It must be >= 0; zero
	// selects the default.
	Chunks int
	// Procs limits concurrent in-process audio operations (transcode, remux,
	// analyze), guarding local CPU independently from network parallelism. Each
	// operation is one goroutine, so this bounds CPU and peak memory. Zero selects
	// a conservative default (GOMAXPROCS); a negative value disables the limit.
	Procs int
}

// Timeouts are per-operation deadlines applied through context. There is no
// single global download cap; each operation gets its own budget. A zero field
// means WaxTap adds no extra deadline for that operation, except Stall, which
// is a liveness bound rather than a budget and has a default.
type Timeouts struct {
	Extraction time.Duration // player-response fetch + parse
	// Resolve bounds stream-URL resolution (including the cipher JS). A plain
	// URL does no I/O, so the deadline is checked on entry: an expired budget
	// is reported there rather than passing through unobserved.
	Resolve time.Duration
	// WebContext bounds one attested handoff, including the wait the sidecar
	// asks for and the one retry: a /player-context call (mid-stream re-fetches
	// included), the /session resolution an extraction runs ahead of its own
	// budget, or the GVS token a SABR stream mints before it opens, which can
	// cost the sidecar the same page play. Enumeration resolves its session
	// inline instead and is bounded only by the caller's context.
	WebContext   time.Duration
	SponsorBlock time.Duration // SponsorBlock fetch (see also SponsorBlock.Timeout)
	// Stall bounds the wait for the next byte of a transfer: a request whose
	// response has not begun, or a body that has stopped arriving, within the
	// window is abandoned. It is an idle bound, not a deadline on the transfer,
	// so a slow link finishes while a hung connection fails fast. A request that
	// was never answered is retried; a chunk, sequential stream, or probe block
	// whose body stalled is resumed after the bytes already received; a SABR
	// round whose body stalled is resumed from the segments it had delivered
	// whole; a cover-art fetch that stalled gives up on the picture. Resumes
	// draw on the Retry budget (see RetryPolicy). Zero selects the default
	// (30 s); a negative value disables the guard, leaving the caller's context
	// as the only bound on a connection that stops delivering.
	Stall time.Duration
}

// RetryPolicy tunes retry and backoff: the HTTP client's attempts at one
// request, and the budget a chunk, sequential stream, probe block, or SABR
// stream has for resuming after its body ended early. A resume that delivered
// something refunds the budget, where for a SABR stream only a whole segment
// counts, since a partial one is dropped and sent again; a resume that added
// nothing spends it. A spent budget, like a request the HTTP client gave up
// on, is an incomplete delivery once anything has been delivered, which the
// fallback chain may finish through another client.
type RetryPolicy struct {
	MaxRetries  int           // additional attempts after the first
	BaseBackoff time.Duration // base of the exponential backoff
	MaxBackoff  time.Duration // cap on a single backoff sleep

	// MaxRetryWait caps an honored Retry-After. Beyond it WaxTap fails fast with
	// a *RateLimitError instead of sleeping a goroutine. Some Retry-After values
	// can be hours long.
	MaxRetryWait time.Duration

	// MaxStreamRefreshes bounds how many times one download may re-resolve its
	// signed stream URL. Each re-resolve is effectively a fresh delivery session,
	// so this is how many sessions a download tries before giving up and letting
	// the caller fall back to another client. Zero selects the default (3); a
	// negative value disables stream refresh entirely.
	MaxStreamRefreshes int
}

// Politeness governs request volume and backoff. The posture is to be a
// well-behaved client (reduce load, honor backoff, stop when limited), not to
// evade detection.
type Politeness struct {
	// PerHostQPS throttles requests per host (0 = unlimited). youtube.com and
	// googlevideo.com are limited independently.
	PerHostQPS float64
	// Cooldown pauses requests to a host after HTTP 429, or after HTTP 503/403
	// with a Retry-After header. A longer Retry-After value takes precedence, up
	// to RetryPolicy.MaxRetryWait. Zero disables the cooldown.
	Cooldown time.Duration
}

// SponsorBlockOptions configures the SponsorBlock client.
type SponsorBlockOptions struct {
	// BaseURL overrides the SponsorBlock API base URL (empty = public default).
	BaseURL string
	// Timeout is a strict per-fetch timeout; if set it takes precedence over
	// Timeouts.SponsorBlock.
	Timeout time.Duration
}
