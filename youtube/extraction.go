package youtube

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// AttemptID is a stable identifier for one extraction attempt within a client
// chain. It allows callers to repeat or skip an attempt without relying on
// non-unique profile names.
type AttemptID string

const (
	// AttemptWatchPage is the final watch-page scrape attempt.
	AttemptWatchPage AttemptID = "watch-page"
	// AttemptWebContext is the opt-in attested WEB /player-context attempt.
	AttemptWebContext AttemptID = "web-context"
)

// profileAttempt is the AttemptID for the profile at index i in the chain.
func profileAttempt(i int) AttemptID { return AttemptID("profile:" + strconv.Itoa(i)) }

// profileIndex parses a "profile:<index>" AttemptID.
func profileIndex(a AttemptID) (int, bool) {
	s, ok := strings.CutPrefix(string(a), "profile:")
	if !ok {
		return 0, false
	}
	i, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return i, true
}

// Extraction contains video metadata plus the client profile and session needed
// to resolve and download its formats with the same identity.
type Extraction struct {
	video   *Video
	profile ClientProfile
	session *session
	// attempt identifies the chain attempt that produced this extraction.
	attempt AttemptID
	// substitutedFrom names a forced non-WEB client replaced by the watch-page
	// WEB fallback.
	substitutedFrom string
	// fallbackCause is the failure the profile attempts left behind when the
	// watch page answered instead, so a caller can say why the fallback ran.
	// Nil on a profile extraction, and on a watch-page one no profile
	// preceded.
	fallbackCause error
	// rawAudio stores the resolver input for each public Format. It is kept in
	// the same order as Video.Formats because itag is not unique on videos with
	// multiple languages or DRC variants.
	rawAudio []rawFormat
	// expiresAt is the fallback expiry derived from
	// streamingData.expiresInSeconds. A signed URL's expire parameter takes
	// precedence during resolution.
	expiresAt time.Time
	// serverAbrURL and ustreamerConfig are retained for SABR-backed formats. They
	// are empty for direct streams and are not used until the SABR download path
	// is connected.
	serverAbrURL    string
	ustreamerConfig string
	// playerURL pins the base.js that solves this extraction's signatures and n.
	// YouTube serves more than one player version at a time, each transforming
	// differently, and a response is only coherent with the player it was issued
	// for: the one whose signature timestamp the /player request carried, the
	// one the watch page names, or the one a WEB context's /player referenced.
	// Empty means discover the player at resolve time, which is all a profile
	// that sends no timestamp has to go on.
	playerURL string
	// webContext marks an Extraction built from an attested WEB /player context
	// (see Client.ExtractWebContext) rather than the normal InnerTube chain. A
	// SABR reload must re-fetch the same kind of context to keep the URL,
	// session, and stream token coherent.
	webContext bool
	// contextToken is the stream token the attested context carried, sent in
	// place of a minted one. Empty off the web-context path and when the
	// provider sent none.
	contextToken string
	// identityGen is the identity generation this extraction was made under,
	// guest or adopted alike (see Client.RotateIdentity).
	identityGen uint64
	// contextGen is the provider-assigned session generation of an attested
	// context (see Client.ReportPlayerContext). Zero off the web-context path.
	contextGen uint64
}

// buildExtraction keeps the InnerTube and watch-page extraction paths in sync.
// The identity generation comes from the session, which captured it under the
// resolving lock, so a rotation that landed mid-extraction cannot mis-stamp
// this extraction with the replacement's generation.
func buildExtraction(video *Video, profile ClientProfile, sess *session, raw []rawFormat, pr *playerResponse, attempt AttemptID) *Extraction {
	return &Extraction{
		video:           video,
		profile:         profile,
		session:         sess,
		attempt:         attempt,
		rawAudio:        raw,
		expiresAt:       pr.expiresAt(time.Now()),
		serverAbrURL:    pr.serverAbrURL(),
		ustreamerConfig: pr.ustreamerConfig(),
		identityGen:     sess.identityGen,
	}
}

// IdentityGeneration reports the identity generation this extraction was made
// under. Pass it to [Client.RotateIdentity] so a rotation provoked by this
// extraction's URLs discards only the identity that minted them.
func (e *Extraction) IdentityGeneration() uint64 {
	return e.identityGen
}

// Video returns the extracted metadata and candidate formats.
func (e *Extraction) Video() *Video {
	if e == nil {
		return nil
	}
	return e.video
}

// Attempt returns the chain attempt that produced this Extraction.
func (e *Extraction) Attempt() AttemptID {
	if e == nil {
		return ""
	}
	return e.attempt
}

// ClientName returns the winning client's display name. Use Attempt when a
// unique attempt identifier is required.
func (e *Extraction) ClientName() string {
	if e == nil {
		return ""
	}
	return e.profile.Name
}

// SubstitutedFrom returns the name of a forced non-WEB client replaced by the
// watch-page WEB fallback. It returns an empty string when no substitution
// occurred.
func (e *Extraction) SubstitutedFrom() string {
	if e == nil {
		return ""
	}
	return e.substitutedFrom
}

// FallbackCause is the failure the profile attempts left behind when the watch
// page answered instead. It is nil on a profile extraction, and on a
// watch-page one no profile preceded.
//
// A caller reports it to explain why a configured PO token was never
// exercised: the watch page needs none, so a run that fell back to it minted a
// token nothing used.
func (e *Extraction) FallbackCause() error {
	if e == nil {
		return nil
	}
	return e.fallbackCause
}

// rawFormatByIndex returns the raw resolver input for Video.Formats[i]. A nil
// Extraction holds none.
func (e *Extraction) rawFormatByIndex(i int) (rawFormat, bool) {
	if e == nil || i < 0 || i >= len(e.rawAudio) {
		return rawFormat{}, false
	}
	return e.rawAudio[i], true
}

// FindEncoding returns the index in e of the encoding prev's Video().Formats[i]
// names: the same (itag, lastModified, xtags) triple. It reports false when e
// does not carry it, as after a re-encode. A refresh that resumes a byte range
// must land on this encoding; an itag alone can name a re-encode, a dub, or a
// DRC variant.
func (e *Extraction) FindEncoding(prev *Extraction, i int) (int, bool) {
	want, ok := prev.rawFormatByIndex(i)
	if !ok {
		return -1, false
	}
	idx := findEncoding(e.rawAudio, want)
	return idx, idx >= 0
}

// ResolvedStream contains the metadata available after resolution. Direct
// streams include a URL and request headers; SABR streams set IsSABR and leave
// URL empty.
type ResolvedStream struct {
	URL           string      // signed media URL; empty for SABR streams
	ExpiresAt     time.Time   // URL expiry, or zero when unknown
	ContentLength int64       // bytes, or 0 when unknown
	Headers       http.Header // headers required when fetching URL
	// IsSABR reports whether the stream must be fetched through SABR.
	IsSABR bool
}

// Probeable reports whether the stream has a direct URL suitable for a local probe.
func (rs ResolvedStream) Probeable() bool {
	return rs.URL != "" && !rs.IsSABR
}

// MediaPlan describes how to fetch a selected format. Exactly one of Direct or
// SABR is non-nil.
type MediaPlan struct {
	Direct *ResolvedStream // direct signed-URL stream
	SABR   *SABRStream     // SABR-backed stream
}

// Diagnostic returns the metadata available without opening the stream.
func (m MediaPlan) Diagnostic() ResolvedStream {
	switch {
	case m.SABR != nil:
		rs := ResolvedStream{IsSABR: true, ContentLength: m.SABR.Format().ContentLength}
		if m.SABR.ext != nil {
			rs.ExpiresAt = m.SABR.ext.expiresAt
		}
		return rs
	case m.Direct != nil:
		return *m.Direct
	default:
		return ResolvedStream{}
	}
}
