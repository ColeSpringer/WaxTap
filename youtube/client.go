package youtube

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/colespringer/waxtap/v3/internal/cache"
	"github.com/colespringer/waxtap/v3/internal/clientident"
	"github.com/colespringer/waxtap/v3/internal/diskcache"
	"github.com/colespringer/waxtap/v3/internal/httpx"
	"github.com/colespringer/waxtap/v3/potoken"
	"github.com/colespringer/waxtap/v3/waxerr"
	"github.com/colespringer/waxtap/v3/youtube/internal/resolver"
)

// Client performs YouTube extraction. It holds configuration and injected
// dependencies, while mutable per-attempt identity lives in session. It is safe
// for concurrent use after construction.
type Client struct {
	http        *httpx.Client
	log         *slog.Logger
	profiles    []ClientProfile
	webFallback ClientProfile                 // built-in WEB profile for ancillary requests
	resolver    resolver.Resolver             // stream-URL resolution
	inspector   resolver.PlayerInspector      // signature timestamp lookup; nil if unsupported
	potoken     potoken.Provider              // PO-token provider, when configured
	webContext  potoken.PlayerContextProvider // attested WEB player-context provider, when configured
	webCtxTO    time.Duration                 // per-call bound on the player-context provider; 0 = none
	stallTO     time.Duration                 // wait for the next byte of a SABR round; 0 = sabr default, <0 = none
	// The budget and backoff for SABR rounds cut short; 0 = sabr defaults.
	roundRetries                  int
	roundBackoff, roundMaxBackoff time.Duration
	visitors                      *cache.Store[string] // bootstrapped guest visitorData, singleflighted
	hl, gl                        string               // InnerTube host language / content region

	// Identity rotation: resetSeq counts completed rotations and stamps every
	// Extraction, so concurrent RotateIdentity calls collapse into one (see that
	// method). resetMu serializes guest wipes; the adopted arm uses adoptMu
	// instead. Only one arm runs per Client, since adoption is fixed at
	// construction.
	resetMu  sync.Mutex
	resetSeq atomic.Uint64

	// Web-context session reporting: ctxReported is the last generation
	// successfully reported through ReportPlayerContext, so concurrent
	// downloads capped on one session collapse into one report.
	ctxReportMu sync.Mutex
	ctxReported uint64

	// External session adoption. At most one of staticSession / sessionProvider
	// is set (the facade rejects both). When either is set, Extract adopts that
	// identity verbatim and skips the homepage bootstrap; a failed resolution is
	// fatal. The provider is resolved under adoptMu, at most once per identity
	// generation, caching only on success so a transient failure retries on the
	// next call.
	staticSession   *potoken.Session
	sessionProvider potoken.SessionProvider
	adoptMu         sync.Mutex
	adoptVD         string   // resolved adopted visitorData
	adoptUA         string   // attesting browser's user agent, empty when the session carried none
	adoptVersion    string   // attesting player's INNERTUBE_CLIENT_VERSION, empty when absent
	adoptGen        uint64   // provider-assigned generation of the adopted session, for invalidation
	adoptHosts      []string // hosts the adopted cookies were seeded on, for rotation
	adoptResolved   bool     // adoptVD is valid
	adoptErr        error    // construction-time adoption error, surfaced at resolve
	adoptSeeded     bool     // adopted cookies have been seeded into the jar
}

// Config configures a Client.
type Config struct {
	// HTTP is the retrying HTTP client. If nil, a default httpx.Client is used.
	HTTP *httpx.Client
	// Logger receives debug logs. If nil, logging is discarded.
	Logger *slog.Logger
	// Profiles overrides the client strategy chain. If empty, DefaultProfiles().
	Profiles []ClientProfile
	// ChromeMajor overrides the emulated Chrome major for built-in WEB-family
	// identities. It applies to the default profile chain and to built-in WEB
	// requests used for discovery and fallbacks. Zero selects the built-in
	// default. Caller-supplied Profiles are unchanged.
	ChromeMajor int
	// Resolver resolves candidate formats into playable URLs. If nil, New builds
	// a default base.js/goja resolver over the same HTTP client. Metadata
	// extraction does not need one; stream resolution (Resolve) does.
	Resolver resolver.Resolver
	// POTokenProvider supplies PO tokens when a profile requires one. WaxTap may
	// call it during extraction for a player-scope token and during resolution for
	// a GVS-scope stream token. Nil means no provider is configured.
	POTokenProvider potoken.Provider
	// PlayerContextProvider supplies an attested WEB /player streaming context,
	// enabling the opt-in WEB SABR audio path (see Client.ExtractWebContext). Nil
	// leaves WaxTap on its default extraction chain.
	PlayerContextProvider potoken.PlayerContextProvider
	// WebContextTimeout bounds each attested handoff: a PlayerContextProvider
	// call (both the initial extraction and a SABR reload's re-fetch) and a
	// SessionProvider resolution through PrepareAdoptedSession, so a hung sidecar
	// cannot hang a download or eat the extraction budget. Zero adds no bound.
	WebContextTimeout time.Duration
	// Session is an externally supplied guest identity the Client adopts verbatim,
	// skipping its own homepage bootstrap. It is pre-resolved: its cookies are
	// seeded at New and its visitorData is used for every extraction. Use it for
	// byte-exact session coherence with a PO-token minter. The caller must select
	// a uniform client chain (the facade enforces this); nil leaves the built-in
	// bootstrap in place.
	Session *potoken.Session
	// SessionProvider resolves an external guest identity lazily, at most once per
	// Client (cached on success). It is the pull-based form of Session. At most one
	// of Session / SessionProvider may be set.
	SessionProvider potoken.SessionProvider
	// ResolveTimeout bounds each cipher JS execution during resolution. Zero
	// uses the resolver default.
	ResolveTimeout time.Duration
	// StallTimeout bounds the wait for the next byte of a SABR round: a POST
	// whose response has not begun, or a body that has stopped arriving, within
	// the window ends the round. A POST never answered is retried by the HTTP
	// client; a body that stalled is cut and the stream resumes from the
	// segments it had delivered whole, under RoundRetries. Zero selects the
	// SABR default (30 s); a negative value disables the guard.
	StallTimeout time.Duration
	// RoundRetries is the budget of consecutive SABR rounds that may be cut
	// short, by a stall or a dropped connection part way through the body,
	// without adding media before the stream is given up; a cut round that adds
	// media refunds it. Zero selects the SABR default (3); a negative value
	// disables the retries.
	RoundRetries int
	// RoundBackoff is the base of the exponential wait before a cut round is
	// retried, and RoundMaxBackoff caps that wait. Zero selects the SABR
	// defaults (250 ms and 5 s).
	RoundBackoff    time.Duration
	RoundMaxBackoff time.Duration
	// CacheDir is the base directory for on-disk caches. When set, and when
	// DisableDiskCache is false, the default resolver stores base.js source under
	// CacheDir/players. Empty leaves the resolver memory-only. Ignored when a
	// Resolver is injected.
	CacheDir string
	// DisableDiskCache turns off the on-disk base.js source cache even when
	// CacheDir is set.
	DisableDiskCache bool
	// HL (host language, e.g. "en") and GL (content region, e.g. "US") set the
	// InnerTube locale. Empty defaults to en / US. These are localization hints:
	// geo-restricted availability is still governed by the request IP.
	HL string
	GL string // content-region hint
}

// playerCacheSchema namespaces the on-disk base.js source cache. Bump it if the
// persisted representation ever changes so older files are ignored.
const playerCacheSchema = 1

// New returns a Client, applying defaults for unset Config fields.
func New(cfg Config) *Client {
	c := &Client{
		http:            cfg.HTTP,
		log:             cfg.Logger,
		profiles:        cfg.Profiles,
		resolver:        cfg.Resolver,
		potoken:         cfg.POTokenProvider,
		webContext:      cfg.PlayerContextProvider,
		webCtxTO:        cfg.WebContextTimeout,
		stallTO:         cfg.StallTimeout,
		roundRetries:    cfg.RoundRetries,
		roundBackoff:    cfg.RoundBackoff,
		roundMaxBackoff: cfg.RoundMaxBackoff,
		hl:              cfg.HL,
		gl:              cfg.GL,
		staticSession:   cfg.Session,
		sessionProvider: cfg.SessionProvider,
	}
	// Use one built-in WEB User-Agent for default profiles and ancillary WEB
	// requests. Caller-supplied profiles retain their own user agents.
	webUA := clientident.UserAgent(cfg.ChromeMajor)
	web := profileWeb
	web.UserAgent = webUA
	c.webFallback = makeProfile(web)
	if c.http == nil {
		// The default client owns a cookie jar so guest-session cookies survive
		// the visitor bootstrap and later player requests. Per-request contexts,
		// not a global client timeout, bound operations.
		jar, _ := cookiejar.New(nil)
		c.http = httpx.New(httpx.Config{HTTPClient: &http.Client{Jar: jar}})
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	if len(c.profiles) == 0 {
		c.profiles = buildDefaultProfiles(webUA)
	}
	if c.resolver == nil {
		var source resolver.SourceCache
		if cfg.CacheDir != "" && !cfg.DisableDiskCache {
			source = diskcache.New(diskcache.Options{
				Dir:           filepath.Join(cfg.CacheDir, "players"),
				SchemaVersion: playerCacheSchema,
				Logger:        c.log,
			})
		}
		c.resolver = resolver.New(resolver.Config{
			HTTP:               c.http,
			Logger:             c.log,
			CipherTimeout:      cfg.ResolveTimeout,
			SourceCache:        source,
			DiscoveryUserAgent: webUA,
		})
	}
	// The default resolver supports player inspection. Injected resolvers may
	// implement only Resolver.
	if pi, ok := c.resolver.(resolver.PlayerInspector); ok {
		c.inspector = pi
	}
	if c.hl == "" {
		c.hl = "en"
	}
	if c.gl == "" {
		c.gl = "US"
	}
	c.visitors = cache.NewStore[string](cache.Options{TTL: visitorTTL, MaxEntries: 4})
	if jar := c.http.Jar(); jar != nil {
		seedConsentCookie(jar)
	}
	// A static session is already resolved, so seed its cookies and store its
	// visitorData now. New cannot return an error, so adoption failures are stored
	// in adoptErr and surfaced by Extract. An empty visitorData must fail because
	// it breaks coherence with the attesting browser and prevents learnVisitorData
	// from recovering after the source is marked as adopted.
	if c.staticSession != nil {
		if c.staticSession.VisitorData == "" {
			c.adoptErr = errors.New("adopted session has an empty visitorData")
		} else if err := c.seedAdoptedCookies(c.staticSession.Cookies); err != nil {
			c.adoptErr = err
		} else {
			c.adoptVD = c.staticSession.VisitorData
			c.adoptUA = c.staticSession.UserAgent
			c.adoptVersion = c.staticSession.ClientVersion
			c.adoptResolved = true
		}
	}
	return c
}

// adoptionConfigured reports whether an external session must be adopted.
func (c *Client) adoptionConfigured() bool {
	return c.staticSession != nil || c.sessionProvider != nil
}

// adoptedIdentity is the adopted session as one extraction sees it, read as a
// unit under adoptMu so a rotation cannot split the visitorData from the browser
// identity it was issued to.
type adoptedIdentity struct {
	visitorData   string
	rotationGen   uint64 // resetSeq at resolution (not the provider's Generation)
	userAgent     string
	clientVersion string
}

// resolveAdoptedSession returns the adopted identity and the rotation generation
// it belongs to (read under adoptMu, which rotations also hold, so they stay
// coherent), resolving a SessionProvider at most once per generation. The
// provider runs under the first caller's context while adoptMu is held, so
// concurrent extractions share one resolution; the result is cached only on
// success, so a transient provider failure is retried on the next call. A static
// session is already resolved at New.
func (c *Client) resolveAdoptedSession(ctx context.Context) (adoptedIdentity, error) {
	c.adoptMu.Lock()
	defer c.adoptMu.Unlock()
	if c.adoptErr != nil {
		return adoptedIdentity{}, c.adoptErr
	}
	if c.adoptResolved {
		return c.adoptedIdentityLocked(), nil
	}
	sess, err := c.sessionProvider.ProvideSession(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return adoptedIdentity{}, ctxErr
		}
		// Preserve provider failures so callers can classify their causes.
		return adoptedIdentity{}, &waxerr.ProviderError{Endpoint: "session", Cause: err}
	}
	if sess.VisitorData == "" {
		return adoptedIdentity{}, errors.New("adopted session provider returned an empty visitorData")
	}
	if err := c.seedAdoptedCookies(sess.Cookies); err != nil {
		// Cookies + no jar is a permanent configuration error, not a transient
		// provider failure: cache it so later Extracts short-circuit instead of
		// re-running the remote provider on every call.
		c.adoptErr = err
		return adoptedIdentity{}, err
	}
	c.adoptVD = sess.VisitorData
	c.adoptUA = sess.UserAgent
	c.adoptVersion = sess.ClientVersion
	c.adoptGen = sess.Generation
	c.adoptResolved = true
	return c.adoptedIdentityLocked(), nil
}

// PrepareAdoptedSession resolves a configured SessionProvider ahead of an
// extraction, under Config.WebContextTimeout as a /player-context fetch is, so
// the /session call and any wait the sidecar asks for are not charged to the
// extraction budget the player token mint and the /player call share.
//
// It is a no-op without adoption or once the session is resolved, and after a
// rotation it resolves the replacement. A failure is the fatal ProviderError
// Extract would return; the caller's own cancellation is returned unwrapped.
func (c *Client) PrepareAdoptedSession(ctx context.Context) error {
	if !c.adoptionConfigured() {
		return nil
	}
	rctx := ctx
	if c.webCtxTO > 0 {
		var cancel context.CancelFunc
		rctx, cancel = context.WithTimeout(ctx, c.webCtxTO)
		defer cancel()
	}
	_, err := c.resolveAdoptedSession(rctx)
	if err == nil {
		return nil
	}
	if perr := ctx.Err(); perr != nil {
		return perr // caller cancellation, not a provider failure
	}
	// Only the handoff budget cutting the provider needs naming here: it reads as
	// a bare deadline otherwise. Everything else already says what it is, a
	// ProviderError from the provider itself or the cached configuration error
	// (an empty visitorData, cookies with no jar), and calling those a provider
	// failure would classify a misconfiguration as a network one.
	if errors.Is(err, context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &waxerr.ProviderError{Endpoint: "session", Cause: err}
	}
	return err
}

// adoptedIdentityLocked snapshots the resolved adoption fields. Caller holds
// adoptMu.
func (c *Client) adoptedIdentityLocked() adoptedIdentity {
	return adoptedIdentity{
		visitorData:   c.adoptVD,
		rotationGen:   c.resetSeq.Load(),
		userAgent:     c.adoptUA,
		clientVersion: c.adoptVersion,
	}
}

// invalidationReasonDeliveryCap is the cause reported to a session provider
// when googlevideo caps delivery on the adopted session.
const invalidationReasonDeliveryCap = "delivery-cap"

// invalidationReasonStreamCapped is the cause reported to a player-context
// provider when its attested contexts deliver capped streams.
const invalidationReasonStreamCapped = "stream-capped"

// ReportPlayerContext tells the player-context provider that the session behind
// generation gen (a capped stream's [SABRStream.ContextGeneration]) delivers
// capped streams, so it can retire that session and mint later contexts from a
// fresh one. Unlike RotateIdentity there is no client-side state to drop:
// contexts are fetched per extraction and never touch the cookie jar.
//
// It reports whether the session is reported (or already was, collapsing
// concurrent downloads capped on one session). False means no report went out:
// the provider does not implement [potoken.SessionInvalidator], the context
// carried no generation, or the provider rejected the report; a rejection is
// not cached, so a later cap on the same generation retries.
func (c *Client) ReportPlayerContext(ctx context.Context, gen uint64, videoID string) bool {
	inv, ok := c.webContext.(potoken.SessionInvalidator)
	if !ok || gen == 0 {
		return false
	}
	c.ctxReportMu.Lock()
	defer c.ctxReportMu.Unlock()
	if c.ctxReported == gen {
		return true
	}
	if err := inv.InvalidateSession(ctx, potoken.SessionInvalidation{
		Generation: gen,
		VideoID:    videoID,
		Reason:     invalidationReasonStreamCapped,
	}); err != nil {
		c.log.DebugContext(ctx, "player-context provider declined the capped-session report", "err", err)
		return false
	}
	c.ctxReported = gen
	return true
}

// rotateAdoptedSession is the adopted arm of RotateIdentity: report the session
// unusable, then drop the cached adoption so the next extraction resolves a
// replacement. It holds adoptMu, which resolveAdoptedSession also holds across
// its provider call, so concurrent 403s collapse into one report and no
// extraction observes a half-cleared adoption.
func (c *Client) rotateAdoptedSession(ctx context.Context, gen uint64, videoID string) bool {
	inv, ok := c.sessionProvider.(potoken.SessionInvalidator)
	if !ok {
		return false
	}
	c.adoptMu.Lock()
	defer c.adoptMu.Unlock()
	if c.resetSeq.Load() != gen {
		return true // that session was already replaced
	}
	if c.adoptGen == 0 {
		return false // the provider does not version its sessions; there is nothing to name in a report
	}
	if err := inv.InvalidateSession(ctx, potoken.SessionInvalidation{
		Generation: c.adoptGen,
		VideoID:    videoID,
		Reason:     invalidationReasonDeliveryCap,
	}); err != nil {
		c.log.DebugContext(ctx, "session provider declined to retire the adopted session; keeping it", "err", err)
		return false
	}
	c.clearAdoptedCookies()
	c.adoptVD = ""
	c.adoptUA = ""
	c.adoptVersion = ""
	c.adoptGen = 0
	c.adoptResolved = false
	c.adoptSeeded = false
	c.resetSeq.Add(1)
	return true
}

// clearAdoptedCookies removes the retired session's cookies. Expiring only what
// the adoption seeded is not enough: YouTube's own Set-Cookie on player and
// watch-page responses re-stores identity anchors (VISITOR_INFO1_LIVE and
// friends) under the youtube.com domain entry during use, and a visitorData-only
// adoption seeds nothing at all. So the youtube.com wipe the guest arm uses runs
// here too, then every other host the adoption seeded is expired, and CONSENT is
// re-seeded last so the wipe cannot take it with it. Caller holds adoptMu.
func (c *Client) clearAdoptedCookies() {
	jar := c.http.Jar()
	if jar == nil {
		return
	}
	clearYouTubeCookies(jar)
	for _, host := range c.adoptHosts {
		expireHostCookies(jar, host)
	}
	c.adoptHosts = nil
	seedConsentCookie(jar)
}

// seedAdoptedCookies installs an adopted session's cookies into the jar, once.
// Login cookies are dropped with a warning (adoption assumes a guest session),
// and supplying guest cookies without a jar is an error rather than a silent
// drop. visitorData-only adoption needs no jar and is fine. The caller holds
// adoptMu, or calls during New before any concurrency.
func (c *Client) seedAdoptedCookies(cookies []*http.Cookie) error {
	if c.adoptSeeded {
		return nil
	}
	safe, dropped := filterLoginCookies(cookies)
	for _, name := range dropped {
		c.log.Warn("dropping login cookie from adopted session; adoption assumes a logged-out guest session", "cookie", name)
	}
	if len(safe) > 0 && c.http.Jar() == nil {
		return errors.New("adopted session supplies cookies but the HTTP client has no cookie jar: pass an *http.Client with a jar, or supply visitorData only")
	}
	c.adoptHosts = seedExternalCookies(c.http.Jar(), safe)
	c.adoptSeeded = true
	return nil
}

// Extract fetches metadata and candidate audio formats for videoID, trying the
// client strategy chain in order until one succeeds. Each attempt uses an
// immutable profile and a shared per-extraction session; the winning profile and
// session are carried in the returned Extraction so stream resolution uses the
// same identity.
func (c *Client) Extract(ctx context.Context, videoID string) (*Extraction, error) {
	return c.ExtractExcluding(ctx, videoID, nil)
}

// ExtractExcluding behaves like Extract but skips the specified attempts. It
// returns the highest-precedence error when all remaining attempts fail.
// Cancellation and rate limiting stop the chain immediately.
func (c *Client) ExtractExcluding(ctx context.Context, videoID string, skip map[AttemptID]bool) (*Extraction, error) {
	sess, err := c.newBootstrappedSession(ctx)
	if err != nil {
		return nil, err // fatal under adoption or a dead proxy; otherwise the bootstrap never errors
	}
	var bestErr error

	for i, profile := range c.profiles {
		if skip[profileAttempt(i)] {
			continue
		}
		// A failed profile must not carry its PO-token binding into the next
		// attempt. The winning attempt returns with its binding intact.
		sess.resetPOBinding()

		ext, perr := c.extractProfile(ctx, sess, profile, videoID, i)
		if perr == nil {
			msg := "extraction succeeded"
			if i > 0 {
				msg = "extraction succeeded via fallback client"
			}
			c.log.DebugContext(ctx, msg, "client", profile.Name, "attempt", i)
			return ext, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			// The same policy httpx.Do applies to its own retry loop: a
			// cancellation is the caller giving up and outranks the cause, while
			// an expired budget is the case the cause exists to explain. A dead
			// proxy reads exactly this way, and "context deadline exceeded" names
			// nothing the user can act on.
			if !errors.Is(ctxErr, context.DeadlineExceeded) {
				return nil, ctxErr
			}
			// The interrupted attempt's own error is the report. An earlier
			// profile's error steps in only when this attempt says nothing beyond
			// the deadline and the earlier one named a transport cause: a domain
			// verdict ("video unavailable") from a profile the chain would have
			// moved past must not become the story of a run the budget killed.
			cause := perr
			if !httpx.NamesTransportCause(cause) && errors.Is(cause, context.DeadlineExceeded) &&
				bestErr != nil && httpx.NamesTransportCause(bestErr) {
				cause = bestErr
			}
			return nil, explainBareDeadline(cause, sess)
		}
		if errors.Is(perr, waxerr.ErrRateLimited) {
			return nil, perr // throttling won't differ across clients; surface it
		}
		if httpx.IsProxyConnect(perr) {
			// The proxy is a fixed setting, so every remaining client dials
			// the same unreachable address. Without this a dead proxy costs
			// one dial timeout per profile and the run reports the budget
			// rather than the proxy.
			return nil, perr
		}
		bestErr = waxerr.PreferErr(bestErr, perr)
	}

	// The watch page is a separate fallback attempt and participates in error
	// precedence like the profile attempts.
	if !skip[AttemptWatchPage] && ctx.Err() == nil && !errors.Is(bestErr, waxerr.ErrRateLimited) {
		// The watch page runs as WEB. Record and report any substitution for a
		// forced non-WEB client.
		substituting := c.forcedNonWebSingle()
		if substituting {
			// Keep this at Debug. Public warnings such as warnClientSubstitution and
			// noteForcedIOSIncomplete already report the substitution; a Warn log here
			// would print a second, unformatted line in the CLI.
			c.log.DebugContext(ctx, "forced client failed; trying watch-page WEB fallback", "client", c.profiles[0].Name)
		}
		ext, ferr := c.extractFromWatchPage(ctx, videoID)
		if ferr == nil {
			if substituting {
				ext.substitutedFrom = c.profiles[0].Name
			}
			// What the profiles left behind, so a caller can say why the
			// fallback ran. Nil when no profile ran at all.
			ext.fallbackCause = bestErr
			c.log.DebugContext(ctx, "extracted via watch-page fallback")
			return ext, nil
		}
		bestErr = waxerr.PreferErr(bestErr, ferr)
		if substituting {
			bestErr = fmt.Errorf("forced client %s failed and the WEB watch-page fallback also failed: %w", c.profiles[0].Name, bestErr)
		}
	}

	if bestErr == nil {
		// Every attempt was excluded.
		bestErr = waxerr.ErrChainExhausted
	}
	return nil, bestErr
}

// ExtractAttempt repeats one profile or watch-page attempt. Refresh and SABR
// reload paths use it to remain on the client that produced the original stream.
// Use ExtractWebContext to repeat the web-context attempt.
func (c *Client) ExtractAttempt(ctx context.Context, videoID string, a AttemptID) (*Extraction, error) {
	if a == AttemptWatchPage {
		return c.extractFromWatchPage(ctx, videoID)
	}
	i, ok := profileIndex(a)
	if !ok || i < 0 || i >= len(c.profiles) {
		return nil, fmt.Errorf("%w: cannot re-extract attempt %q", waxerr.ErrExtractionFailed, a)
	}
	sess, err := c.newBootstrappedSession(ctx)
	if err != nil {
		return nil, err
	}
	sess.resetPOBinding()
	ext, perr := c.extractProfile(ctx, sess, c.profiles[i], videoID, i)
	if perr != nil {
		return nil, explainBareDeadline(perr, sess)
	}
	return ext, nil
}

// explainBareDeadline folds the session's swallowed bootstrap failure into an
// error that is nothing but an expired deadline. net/http reports the context
// error verbatim when the deadline fires mid-request, so when an earlier
// request consumed the budget and was worked around, the failure that finally
// surfaces can name no cause at all; the swallowed one is the explanation.
//
// An error that names its own transport cause, or that is not a deadline at
// all (a parse failure, a playability error), is returned unchanged: it tells
// its own story, and the bootstrap's would only muddy it.
func explainBareDeadline(err error, sess *session) error {
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || httpx.NamesTransportCause(err) {
		return err
	}
	if berr := sess.bootstrapErr; berr != nil && httpx.NamesTransportCause(berr) {
		return fmt.Errorf("%w; an earlier request in this session failed first: %w", err, berr)
	}
	return err
}

// extractProfile performs one profile's /player extraction. The caller resets the
// session PO binding and decides whether to continue the profile chain.
func (c *Client) extractProfile(ctx context.Context, sess *session, profile ClientProfile, videoID string, i int) (*Extraction, error) {
	// Derive before anything reads the profile, so the /player call, the token
	// requests, the stream headers, and the SABR client_info all follow.
	profile = adoptedProfile(profile, sess)

	// WEB-family profiles need a player-scope PO token in the /player body before
	// YouTube returns usable stream URLs. Profiles that do not list ScopePlayer
	// skip the provider lookup.
	playerResp, err := c.fetchPOToken(ctx, profile, sess, videoID, potoken.ScopePlayer, nil)
	if err != nil {
		c.log.DebugContext(ctx, "player PO token unavailable; trying next attempt", "client", profile.Name, "err", err)
		return nil, err
	}
	var playerTok string
	if playerResp != nil {
		playerTok = playerResp.Token
	}

	// WEB-family clients require the base.js signature timestamp in the /player
	// body. If lookup fails, this attempt proceeds without it.
	sts, playerURL := c.signatureTimestamp(ctx, profile, videoID)

	body, err := c.innertubePost(ctx, profile, sess, playerEndpoint, c.newPlayerRequest(profile, sess, playerRequestOpts{VideoID: videoID, POToken: playerTok, STS: sts}))
	if err != nil {
		c.log.DebugContext(ctx, "player request failed; trying next attempt", "client", profile.Name, "err", err)
		return nil, err
	}

	pr, err := parsePlayerResponse(body)
	if err != nil {
		c.dumpArtifact(ctx, "playerresponse-"+profile.Name+"-"+videoID+".json", body)
		c.log.DebugContext(ctx, "player-response parse failed; trying next attempt", "client", profile.Name, "err", err)
		return nil, &waxerr.ExtractionError{Stage: "player-response", Cause: err}
	}
	sess.learnVisitorData(pr.ResponseContext.VisitorData)

	if perr := pr.playabilityError(); perr != nil {
		// Playability failures can be client-specific: stale versions, sparse
		// context, and bot checks often report generic ERROR or UNPLAYABLE.
		result := perr
		switch {
		// Preserve an embed restriction before considering a missing signature
		// timestamp, which can fail during the same attempt.
		case isWebEmbedded(profile):
			if annotated := annotateEmbedError(perr); annotated != perr {
				result = annotated
			} else if profile.NeedsSignatureTimestamp && sts == 0 {
				result = missingTimestampError(perr)
			}
		// sts==0 here means the timestamp lookup failed, so the resulting
		// UNPLAYABLE is a maintenance problem, not an unavailable video. Reclassify
		// it so the terminal error names that cause instead of a generic
		// ErrVideoUnavailable.
		case profile.NeedsSignatureTimestamp && sts == 0:
			result = missingTimestampError(perr)
		}
		c.dumpArtifact(ctx, "playerresponse-"+profile.Name+"-"+videoID+".json", body)
		c.log.DebugContext(ctx, "playability failure; trying next attempt", "client", profile.Name, "err", result)
		return nil, result
	}

	video, raw, err := pr.toVideo(videoID)
	if err != nil {
		c.dumpArtifact(ctx, "playerresponse-"+profile.Name+"-"+videoID+".json", body)
		c.log.DebugContext(ctx, "no usable formats; trying next attempt", "client", profile.Name, "err", err)
		return nil, err
	}

	ext := buildExtraction(video, profile, sess, raw, pr, profileAttempt(i))
	ext.playerURL = playerURL
	return ext, nil
}

// signatureTimestamp returns the base.js signature timestamp required by
// profile, and the URL of the player it was read from. The response to a
// request carrying that timestamp is issued for that player, so the caller pins
// the extraction to it. Both are zero when the profile does not require a
// timestamp, the resolver cannot inspect players, or lookup fails. Player
// discovery starts with videoID, and the resolver caches fetched player
// JavaScript for reuse by later profiles and extractions.
func (c *Client) signatureTimestamp(ctx context.Context, profile ClientProfile, videoID string) (int, string) {
	if !profile.NeedsSignatureTimestamp || c.inspector == nil {
		return 0, "" // not needed for this profile (the zeros below are failures)
	}
	// A missing timestamp can make /player return UNPLAYABLE. Keep the lookup
	// details at debug level because the terminal error already reports the result.
	playerURL, err := c.inspector.PlayerURL(ctx, resolver.Context{VideoID: videoID})
	var sts int
	if err == nil {
		sts, err = c.inspector.SignatureTimestamp(ctx, resolver.Context{VideoID: videoID, PlayerURL: playerURL})
	}
	if err != nil {
		c.log.DebugContext(ctx, "signature timestamp lookup failed; omitting field (expect UNPLAYABLE)", "client", profile.Name, "err", err)
		return 0, ""
	}
	if sts == 0 {
		c.log.DebugContext(ctx, "signature timestamp resolved to zero; omitting field (expect UNPLAYABLE)", "client", profile.Name)
	}
	return sts, playerURL
}

// isWebEmbedded reports whether profile is the WEB_EMBEDDED_PLAYER client.
func isWebEmbedded(p ClientProfile) bool {
	return p.InnerTubeName == profileWebEmbedded.InnerTubeName
}

// annotateEmbedError marks a generic web_embedded error so callers can provide
// fallback guidance without changing YouTube's reason or the error
// classification.
func annotateEmbedError(perr error) error {
	pe, ok := errors.AsType[*waxerr.PlayabilityError](perr)
	if !ok || pe.Status != "ERROR" {
		return perr
	}
	return &waxerr.PlayabilityError{Status: pe.Status, Reason: pe.Reason, Sentinel: pe.Sentinel, Embed: true}
}

// missingTimestampError turns an sts=0 UNPLAYABLE into an ExtractionError
// (ErrExtractionFailed) that names the timestamp as the cause. perr's status is
// copied into the message as text, not wrapped, so the result does not also
// match errors.Is(err, ErrVideoUnavailable).
func missingTimestampError(perr error) error {
	status := "UNPLAYABLE"
	if pe, ok := errors.AsType[*waxerr.PlayabilityError](perr); ok && pe.Status != "" {
		status = pe.Status
	}
	return &waxerr.ExtractionError{
		Stage: "signature-timestamp",
		Cause: fmt.Errorf("WEB signature timestamp unavailable (sts=0): player returned %s", status),
	}
}

// fetchWatchPage GETs the consent-bypassed watch page for videoID through the
// built-in WEB profile and a bootstrapped session. It is the shared fetch path
// for the watch-page extraction fallback and the WatchPageMetadata enrichment
// pass, so both go through the same rate-limit and cooldown machinery.
func (c *Client) fetchWatchPage(ctx context.Context, videoID string) ([]byte, *session, error) {
	sess, err := c.newBootstrappedSession(ctx)
	if err != nil {
		return nil, nil, err
	}
	body, err := c.httpGet(ctx, adoptedProfile(c.webFallback, sess), sess, "https://www.youtube.com/watch?v="+videoID+"&bpctr=9999999999&has_verified=1")
	if err != nil {
		return nil, nil, explainBareDeadline(err, sess)
	}
	return body, sess, nil
}

// extractFromWatchPage fetches the watch page and parses the embedded
// ytInitialPlayerResponse, as a fallback when the InnerTube clients fail.
func (c *Client) extractFromWatchPage(ctx context.Context, videoID string) (*Extraction, error) {
	body, sess, err := c.fetchWatchPage(ctx, videoID)
	if err != nil {
		return nil, err
	}
	profile := adoptedProfile(c.webFallback, sess)
	pr, err := parseWatchPage(body)
	if err != nil {
		c.dumpArtifact(ctx, "watchpage-"+videoID+".html", body)
		return nil, &waxerr.ExtractionError{Stage: "watch-page", Cause: err}
	}
	sess.learnVisitorData(pr.ResponseContext.VisitorData)
	if perr := pr.playabilityError(); perr != nil {
		return nil, perr
	}
	video, raw, err := pr.toVideo(videoID)
	if err != nil {
		return nil, err
	}
	// The watch page carries chapters, the credit, and the Music card (in
	// ytInitialData) and the availability microformat, so fill them now rather
	// than re-fetching for WithFullMetadata.
	fillWatchPageEnrichment(video, body, pr)
	ext := buildExtraction(video, profile, sess, raw, pr, AttemptWatchPage)
	// The embedded response was issued for the player this page names, which
	// need not be the one a separate discovery fetch is served.
	ext.playerURL = resolver.PlayerURLInPage(body)
	return ext, nil
}

// fillWatchPageEnrichment fills chapters, availability, the credit, and the
// Music card into v from already-fetched watch-page HTML and its parsed player
// response. The watch page is a WEB response, so its microformat determines
// availability; publishDate was already set by toVideo from the same
// microformat, and so was Music when the description states it, which the card
// never replaces.
func fillWatchPageEnrichment(v *Video, body []byte, pr *playerResponse) {
	chapters, credit, card, hasCard := parseWatchPageData(body, v.Duration, v.ChannelID)
	v.Chapters = chapters
	v.Credit = credit
	v.Availability = AvailabilityFromUnlisted(pr.Microformat.PlayerMicroformatRenderer.IsUnlisted)
	if v.Music == nil && hasCard {
		v.Music = card.music(v.Title, v.Author, credit.Author)
	}
}

// WatchPageMeta is the metadata a watch-page fetch adds beyond a /player
// response: the publish date and unlisted state from the WEB microformat, and the
// chapters, credit, and Music card from ytInitialData.
type WatchPageMeta struct {
	PublishDate time.Time // zero when the page carried none
	Chapters    []Chapter // nil when the video has no chapters
	// Unlisted says the video is unlisted (link-only). The page states it beside
	// PublishDate, so false with no date is not an answer.
	Unlisted bool
	// Credit is the channel the page names under the player, zero when that is
	// the one that uploaded the video or the page names none.
	Credit Credit
	// Music is the page's Music card, already held against the page's own
	// title, channel, and credit, or nil when the page has no card for one
	// song or the card is not borne out. It never restates the description: a
	// caller keeps a Music the video already carries.
	Music *Music
}

// WatchPageMetadata fetches the watch page for videoID and returns the metadata
// only the WEB watch page carries: publish date, chapters, unlisted state, the
// credit, and the Music card. It is the token-free enrichment behind
// waxtap.WithFullMetadata for extractions that did not already scrape the
// watch page.
//
// Context cancellation is returned as a fatal error. A fetch or parse failure is
// also returned, but callers treating enrichment as best-effort should keep the
// base metadata when the context was not canceled.
func (c *Client) WatchPageMetadata(ctx context.Context, videoID string) (WatchPageMeta, error) {
	return c.WatchPageMetadataFor(ctx, &Video{ID: videoID})
}

// WatchPageMetadataFor is WatchPageMetadata for a video already extracted.
//
// YouTube can put the page's player response behind a bot check and serve the
// rest of the page, which then states no publish date, title, channel, or
// length of its own. The chapters, the credit, and the Music card are read
// against v's there, and v is not changed.
func (c *Client) WatchPageMetadataFor(ctx context.Context, v *Video) (WatchPageMeta, error) {
	// The session is not reused after this one-shot fetch, so its visitorData is not
	// learned back (unlike extractFromWatchPage, which resolves streams next).
	body, _, err := c.fetchWatchPage(ctx, v.ID)
	if err != nil {
		return WatchPageMeta{}, err
	}
	pr, err := parseWatchPage(body)
	if err != nil {
		c.dumpArtifact(ctx, "watchpage-"+v.ID+".html", body)
		return WatchPageMeta{}, &waxerr.ExtractionError{Stage: "watch-page-metadata", Cause: err}
	}
	meta := WatchPageMeta{
		PublishDate: parseDate(pr.Microformat.PlayerMicroformatRenderer.PublishDate),
		Unlisted:    pr.Microformat.PlayerMicroformatRenderer.IsUnlisted,
	}
	page := pr.VideoDetails
	chapters, credit, card, hasCard := parseWatchPageData(body, cmp.Or(pr.duration(), v.Duration), cmp.Or(page.ChannelID, v.ChannelID))
	meta.Chapters, meta.Credit = chapters, credit
	if hasCard {
		meta.Music = card.music(cmp.Or(page.Title, v.Title), cmp.Or(page.Author, v.Author), credit.Author)
	}
	return meta, nil
}

// Info returns video metadata and candidate formats.
func (c *Client) Info(ctx context.Context, videoID string) (*Video, error) {
	ext, err := c.Extract(ctx, videoID)
	if err != nil {
		return nil, err
	}
	return ext.video, nil
}

// Bounds for retrying a call's first browse page. The pages after it
// soft-fail per page instead.
const (
	browseRetries    = 2 // extra attempts after the first
	browseRetryDelay = 500 * time.Millisecond
)

// oembedTimeout bounds the oEmbed GET that classifies a refused playlist, its
// retries and any Retry-After wait included. It is a var so a test can lower
// it; nothing sets it at runtime.
var oembedTimeout = 5 * time.Second

// EnumOptions configures Client.Enumerate. The facade builds one from its own
// EnumerateOptions plus any resolved channel ID.
type EnumOptions struct {
	// MaxItems caps the returned entries; <= 0 lists every entry.
	MaxItems int
	// OnPage reports the running entry count after each successfully appended page.
	OnPage func(count int)
	// Skip omits matching entries but keeps paging, for an archive cursor over an
	// arbitrary playlist. It is applied before the MaxItems cap so the cap counts
	// unseen entries, and skipped entries still advance the index so
	// PlaylistEntry.Index stays the true playlist position.
	Skip func(id string) bool
	// Stop halts pagination at the first matching entry (excluding it and every
	// entry after it) and leaves Playlist.Continuation empty. It is only correct on
	// an append-only newest-first feed (a channel uploads playlist); a curated PL
	// can insert entries anywhere, so Stop on one would drop items. Use Skip for the
	// general case. Stop is checked before Skip.
	Stop func(id string) bool
	// ChannelID, when set, is stamped onto every entry. It is the channel whose
	// feed is listed, and an artist's feed includes what the artist's VEVO
	// channel uploaded.
	ChannelID string
	// Continuation is an earlier call's Playlist.Continuation for the same
	// playlist. The listing picks up there, with MaxItems counting from it.
	Continuation string
}

// Enumerate expands a playlist into lightweight entries without downloading. It
// pages through continuations until exhausted, MaxItems is reached, or Stop halts
// paging. Per-page failures after the call's first page are collected in
// Playlist.Errors rather than discarding the entries already gathered, a
// context deadline that runs out there among them. A cancellation is the
// call's error.
//
// A listing that MaxItems or a failed page ended short returns
// Playlist.Continuation, and a call given it back as o.Continuation lists on
// from there: a point at a page's edge fetches the next page, and one inside a
// page reads that page again and lists on after the last entry listed.
func (c *Client) Enumerate(ctx context.Context, playlistID string, o EnumOptions) (*Playlist, error) {
	// Reject negative caps instead of treating them as an unlimited request.
	if o.MaxItems < 0 {
		return nil, fmt.Errorf("%w: maxItems must be >= 0, got %d", waxerr.ErrInvalidConfig, o.MaxItems)
	}
	var from resumePoint
	if o.Continuation != "" {
		var err error
		if from, err = parseResumePoint(o.Continuation, playlistID); err != nil {
			return nil, err
		}
	}
	sess, err := c.newBootstrappedSession(ctx)
	if err != nil {
		return nil, err
	}
	profile := adoptedProfile(c.playlistProfile(), sess)
	pl := &Playlist{ID: playlistID}

	// page is the token that fetched the page in hand, "" for the first page,
	// and next the token of the page after it.
	page := from.Token
	meta, items, next, err := c.browseFirst(ctx, profile, sess, playlistID, page)
	if err != nil {
		if alert, refused := pageRefusal(err); refused {
			c.log.DebugContext(ctx, "playlist browse refused", "playlist", playlistID, "resumed", page != "", "err", err)
			return nil, c.refusedPlaylist(ctx, sess, profile, playlistID, o.ChannelID, alert)
		}
		// Map YouTube's browse status to a user-facing playlist error. The raw error
		// carries the internal endpoint URL, so keep it on the debug log for
		// --verbose diagnosis and leave the CLI to render a clean message.
		if hse, ok := errors.AsType[*waxerr.HTTPStatusError](err); ok {
			c.log.DebugContext(ctx, "initial playlist browse failed", "playlist", playlistID, "status", hse.StatusCode, "resumed", page != "", "err", err)
			// A 400 is what YouTube answers an ID, or a token, it cannot read.
			// Its other 400 refuses the client context whatever the ID or token
			// beside it (measured 2026-11), and stays an HTTP error. So does a
			// 403, an anti-bot or attestation block.
			ie, _ := errors.AsType[*innertubeError](err)
			if hse.StatusCode == http.StatusBadRequest && (ie == nil || ie.apiStatus != "FAILED_PRECONDITION") {
				if page != "" {
					return nil, fmt.Errorf("%w: %v", waxerr.ErrInvalidContinuation, err)
				}
				return nil, fmt.Errorf("%w: %v", waxerr.ErrInvalidPlaylistID, err)
			}
		}
		return nil, explainBareDeadline(err, sess)
	}
	sess.learnVisitorData(meta.visitorData)
	pl.Title = meta.title
	pl.Author = meta.author
	pl.VideoCount = meta.videoCount

	// A resume point inside a page: drop the items an earlier call listed.
	dropped := from.cut(items)
	items = items[dropped:]

	// rawPos is the true playlist position, advanced for every video entry (kept or
	// skipped) so PlaylistEntry.Index survives Skip. It lives here, not in
	// appendPlaylistItems, so it persists across pages.
	rawPos := from.Index
	used, halted := c.appendPlaylistItems(pl, items, time.Now(), o, &rawPos)
	if o.OnPage != nil {
		o.OnPage(len(pl.Entries))
	}

	for next != "" && !halted && !reachedLimit(pl, o.MaxItems) {
		var more []playlistItem
		var after string
		err := ctx.Err()
		if err == nil {
			_, more, after, err = c.browseContinuation(ctx, profile, sess, next)
		}
		if err != nil {
			if alert, refused := pageRefusal(err); refused {
				err = c.refusedPlaylist(ctx, sess, profile, playlistID, o.ChannelID, alert)
			}
			// A cancellation is the call's error. Any other failure is the
			// page's, an expired deadline included: the entries gathered are
			// kept, and the listing resumes at this page.
			if cerr := ctx.Err(); errors.Is(cerr, context.Canceled) {
				return pl, cerr
			}
			pl.Errors = append(pl.Errors, err)
			break
		}
		page, items, next, dropped = next, more, after, 0
		used, halted = c.appendPlaylistItems(pl, items, time.Now(), o, &rawPos)
		if o.OnPage != nil {
			o.OnPage(len(pl.Entries))
		}
	}

	// Stop leaves no point to resume from. Otherwise the listing resumes inside
	// the page in hand when the cap cut it with a video still unlisted, after
	// the last entry it listed, or at the next page when the cap or a failure
	// kept that page from being read.
	switch {
	case halted:
	case slices.ContainsFunc(items[used:], func(it playlistItem) bool { return it.itemVideoID() != "" }):
		pl.Continuation = resumePoint{Playlist: playlistID, Token: page, Offset: dropped + used, After: lastListed(pl), Index: rawPos}.String()
	case next != "":
		pl.Continuation = resumePoint{Playlist: playlistID, Token: next, Index: rawPos}.String()
	}
	return pl, nil
}

// lastListed is the video ID of the last entry in pl, "" when it has none.
func lastListed(pl *Playlist) string {
	if n := len(pl.Entries); n > 0 {
		return pl.Entries[n-1].VideoID
	}
	return ""
}

// pageRefusal reports whether a page's failure is YouTube refusing the
// playlist: an alert, which it returns, or an HTTP 404, which has none.
func pageRefusal(err error) (*browseAlert, bool) {
	if alert, ok := errors.AsType[*browseAlert](err); ok {
		return alert, true
	}
	hse, ok := errors.AsType[*waxerr.HTTPStatusError](err)
	return nil, ok && hse.StatusCode == http.StatusNotFound
}

// browseContinuation fetches and parses the page a continuation token names.
func (c *Client) browseContinuation(ctx context.Context, profile ClientProfile, sess *session, token string) (playlistMeta, []playlistItem, string, error) {
	body, err := c.innertubePost(ctx, profile, sess, browseEndpoint, c.newPlaylistRequest(profile, sess, "", token))
	if err != nil {
		return playlistMeta{}, nil, "", err
	}
	return parseBrowseContinuation(body)
}

// refusedPlaylist builds the error for a playlist browse refused, with an alert
// or (alert nil) an HTTP 404. A channel's uploads feed, resolved from the
// channel or named by its UU-family ID, is left unclassified: a channel with
// no uploads answers exactly as a deleted one.
func (c *Client) refusedPlaylist(ctx context.Context, sess *session, profile ClientProfile, playlistID, channelID string, alert *browseAlert) error {
	pu := &waxerr.PlaylistUnavailableError{}
	if alert != nil {
		pu.Reason = alert.reason
	}
	if channelID == "" && !strings.HasPrefix(playlistID, "UU") {
		pu.Kind = c.refusalKind(ctx, sess, profile, playlistID, alert)
	}
	c.log.DebugContext(ctx, "playlist refused", "playlist", playlistID, "kind", pu.Kind.String(), "reason", pu.Reason)
	// A cancellation outranks the refusal, whose kind it may have cut short; an
	// expired deadline does not, as in httpx.PauseBlocked.
	if err := ctx.Err(); errors.Is(err, context.Canceled) {
		return err
	}
	return pu
}

// refusalKind classifies a playlist the profile's browse refused. Browse words
// a private list and a missing one alike, in the request's locale, so the kind
// comes from the ID, the English unviewable wording, oEmbed's status, and the
// page shell, first match winning.
func (c *Client) refusalKind(ctx context.Context, sess *session, profile ClientProfile, playlistID string, alert *browseAlert) waxerr.PlaylistUnavailableKind {
	switch playlistID {
	case "WL", "LL", "LM":
		// Watch Later and the Liked lists belong to a signed-in account, and
		// oEmbed words them as nonexistent too.
		return waxerr.PlaylistUnavailablePrivate
	}
	if alert != nil && strings.Contains(strings.ToLower(alert.reason), "unviewable") {
		return waxerr.PlaylistUnavailableUnviewable
	}
	status := c.oembedStatus(ctx, sess, playlistID)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return waxerr.PlaylistUnavailablePrivate
	}
	// On WEB, the client it was measured on, the unviewable answer alone comes
	// without the page shell. This is the wording check above for any locale,
	// read after the GET so that a change to the shell cannot hide a private
	// list.
	if alert != nil && alert.bare && IsWebClient(profile.InnerTubeName) {
		return waxerr.PlaylistUnavailableUnviewable
	}
	if status == http.StatusNotFound {
		return waxerr.PlaylistUnavailableNotFound
	}
	return waxerr.PlaylistUnavailableUnknown
}

// oembedStatus asks oEmbed about a playlist and returns the HTTP status, or 0
// when the GET failed. oEmbed answers 403 for a private list and 404 for one
// that does not exist, where browse answers both alike.
func (c *Client) oembedStatus(ctx context.Context, sess *session, playlistID string) int {
	ctx, cancel := context.WithTimeout(ctx, oembedTimeout)
	defer cancel()
	target := "https://www.youtube.com/playlist?list=" + url.QueryEscape(playlistID)
	_, err := c.httpGet(ctx, adoptedProfile(c.webFallback, sess), sess, "https://www.youtube.com/oembed?url="+url.QueryEscape(target))
	if err == nil {
		return http.StatusOK
	}
	if hse, ok := errors.AsType[*waxerr.HTTPStatusError](err); ok {
		return hse.StatusCode
	}
	c.log.DebugContext(ctx, "oEmbed probe of a refused playlist failed", "playlist", playlistID, "err", err)
	return 0
}

// browseFirst fetches and parses a call's first page: the playlist's own, or
// on a resumed call the one token names. It retries transient failures a
// bounded number of times so a single flaky page does not fail the whole
// enumeration.
func (c *Client) browseFirst(ctx context.Context, profile ClientProfile, sess *session, playlistID, token string) (playlistMeta, []playlistItem, string, error) {
	for attempt := 0; ; attempt++ {
		meta, items, next, err := c.browsePage(ctx, profile, sess, playlistID, token)
		if err == nil {
			return meta, items, next, nil
		}
		if attempt >= browseRetries || !retryableBrowse(err) {
			return playlistMeta{}, nil, "", err
		}
		c.log.DebugContext(ctx, "initial browse failed; retrying", "attempt", attempt+1, "playlist", playlistID, "resumed", token != "", "err", err)
		if err := httpx.Sleep(ctx, browseRetryDelay); err != nil {
			return playlistMeta{}, nil, "", err
		}
	}
}

// browsePage fetches and parses one page: the playlist's first when token is
// empty, else the one token names.
func (c *Client) browsePage(ctx context.Context, profile ClientProfile, sess *session, playlistID, token string) (playlistMeta, []playlistItem, string, error) {
	if token != "" {
		return c.browseContinuation(ctx, profile, sess, token)
	}
	body, err := c.innertubePost(ctx, profile, sess, browseEndpoint, c.newPlaylistRequest(profile, sess, playlistID, ""))
	if err != nil {
		return playlistMeta{}, nil, "", err
	}
	meta, items, next, err := parseBrowseInitial(body)
	// Shorts shelf responses use a known unsupported shape. Reclassify the
	// parse error so it is not reported or retried as an unrecognized shape.
	return meta, items, next, shortsOrParseError(playlistID, err)
}

// retryableBrowse reports whether an initial-browse failure is worth another
// same-session attempt: only an unrecognized page shape (A/B experiments can
// be per-request). Transient HTTP statuses are not re-retried here: httpx
// already retried them with backoff, so a surfaced status error is exhausted.
// Context errors and hard bad-id failures are surfaced as-is.
func retryableBrowse(err error) bool {
	return errors.Is(err, waxerr.ErrPlaylistParse)
}

// shortsOrParseError maps parse failures for Shorts shelf playlists to
// ErrShortsPlaylist. Other playlist IDs and non-parse errors pass through.
func shortsOrParseError(playlistID string, perr error) error {
	if errors.Is(perr, waxerr.ErrPlaylistParse) && isShortsPlaylistID(playlistID) {
		return waxerr.ErrShortsPlaylist
	}
	return perr
}

// forcedNonWebSingle reports whether the chain contains one non-WEB client.
func (c *Client) forcedNonWebSingle() bool {
	return len(c.profiles) == 1 && c.profiles[0].InnerTubeName != profileWeb.InnerTubeName
}

// ForcedSingleClient returns the InnerTube name when exactly one client profile
// is configured. It also returns true for a single profile override.
func (c *Client) ForcedSingleClient() (string, bool) {
	if len(c.profiles) != 1 {
		return "", false
	}
	return c.profiles[0].InnerTubeName, true
}

// IsWebClient reports whether name is the built-in WEB InnerTube client name.
// It does not match WEB_EMBEDDED.
func IsWebClient(name string) bool { return name == profileWeb.InnerTubeName }

// playlistProfile returns the first configured profile that supports browse
// requests, falling back to the built-in WEB profile.
func (c *Client) playlistProfile() ClientProfile {
	for _, p := range c.profiles {
		if p.SupportsPlaylists {
			return p
		}
	}
	return c.webFallback
}

// appendPlaylistItems adds entries up to MaxItems, applying the Skip/Stop
// predicates and the channel stamp. readAt is when the page arrived, which its
// entries' ages count back from. rawPos advances for every video entry (kept
// or skipped) so PlaylistEntry.Index stays the true playlist position. used is
// how many items it consumed, short of len(items) when the MaxItems cap or Stop
// cut the page, and halted reports that Stop did.
func (c *Client) appendPlaylistItems(pl *Playlist, items []playlistItem, readAt time.Time, o EnumOptions, rawPos *int) (used int, halted bool) {
	for i, it := range items {
		if reachedLimit(pl, o.MaxItems) {
			return i, false
		}
		id := it.itemVideoID()
		if o.Stop != nil && id != "" && o.Stop(id) {
			return i, true
		}
		if o.Skip != nil && id != "" && o.Skip(id) {
			*rawPos++ // a skipped entry still consumes a playlist position
			continue
		}
		entry, err := it.toEntry(*rawPos, readAt)
		if err != nil {
			pl.Errors = append(pl.Errors, err) // partial enumeration is not fatal
			// A video item that failed to parse still occupied a playlist position,
			// so advance the index to keep later entries at their true position. A
			// non-video shape (id == "") occupies none.
			if id != "" {
				*rawPos++
			}
			continue
		}
		if o.ChannelID != "" {
			entry.ChannelID = o.ChannelID
		}
		pl.Entries = append(pl.Entries, entry)
		*rawPos++
	}
	return len(items), false
}

func reachedLimit(pl *Playlist, maxItems int) bool {
	return maxItems > 0 && len(pl.Entries) >= maxItems
}
