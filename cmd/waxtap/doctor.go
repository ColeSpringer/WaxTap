package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/internal/media"
	"github.com/colespringer/waxtap/v3/potoken"
	"github.com/colespringer/waxtap/v3/youtube"
	"github.com/spf13/cobra"
)

// doctorCandidates are known public videos used for extraction checks. doctor
// tries them in order so one unavailable video does not decide the result.
var doctorCandidates = []string{
	"jNQXAC9IVRw", // "Me at the zoo", the first YouTube video
	"rFejpH_tAHM", // dotGo 2015, Rob Pike
	"aqz-KE-bpKQ", // Big Buck Bunny (Blender, CC-BY)
}

// doctorByteProbe is how many bytes the cheap check reads to prove byte delivery.
const doctorByteProbe = 64 << 10

// doctorFullMinBytes is the least a --full check may deliver while claiming
// full-delivery health: the field failures start just under 1 MiB, so the probe
// wants comfortable margin past that boundary.
const doctorFullMinBytes = 2 << 20

// doctorFullCandidates orders candidates for --full so the first try crosses
// doctorFullMinBytes. The 19-second clip stays last as a connectivity fallback
// that cannot by itself prove full delivery.
var doctorFullCandidates = []string{
	"aqz-KE-bpKQ", // Big Buck Bunny (Blender, CC-BY), ~10 min
	"rFejpH_tAHM", // dotGo 2015, Rob Pike
	"jNQXAC9IVRw", // "Me at the zoo", too short to prove full delivery
}

func newDoctorCmd() *cobra.Command {
	var (
		full    bool
		videoID string
	)
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check extraction health (extract + resolve + byte read)",
		Long: "Runs a quick end-to-end health check: extract a known-good video,\n" +
			"resolve its best audio, and read a few KiB to prove byte delivery.\n" +
			"Use --full to download a whole track instead of a small range.\n\n" +
			"A --session-url needs a uniform client chain: a single --client (of any\n" +
			"name), or a single-client --profile-override. The default chain tries\n" +
			"several clients, which an adopted session cannot span.\n\n" +
			"With sidecar URLs configured, the daemon behind them is asked for its\n" +
			"health first (WaxSeal's /ping, one round trip, shown with its reason),\n" +
			"then each endpoint is probed once (session, player-context, PO token),\n" +
			"so a cold daemon's first-call cost and any refusal code are visible.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := setup(cmd)
			if err != nil {
				return err
			}
			candidates := doctorCandidates
			if full {
				candidates = doctorFullCandidates
			}
			if videoID != "" {
				candidates = []string{videoID}
			}

			// Full describes the mode, set before any candidate runs: a --full
			// run whose candidates all fail must still report itself as one.
			rep := &doctorReport{Formats: media.OutputFormats(), Full: full, ForcedIOS: strings.EqualFold(env.cfg.client, "ios")}

			// Probe the sidecars first, on the candidate the check will use, so a
			// cold daemon's first-call cost lands here and the check that follows
			// runs warm. --video accepts a URL, but a sidecar is posted a bare
			// video ID, so the candidate is normalized first.
			probeID := candidates[0]
			if id, err := youtube.ExtractVideoID(probeID); err == nil {
				probeID = id
			}
			// The ping is set whenever any sidecar is; a daemon relaunching
			// its browser can hold this line for well over a minute.
			if env.sidecars.ping != nil {
				env.info("probing sidecars\n")
			}
			rep.Sidecars = probeSidecars(cmd.Context(), env.sidecars, probeID, env.cfg.webContextTimeout)
			noteSidecarKeying(env, rep.Sidecars)
			noteSidecarLaunchFailures(env, rep.Sidecars)
			noteSidecarRefusals(env, rep.Sidecars)
			noteSidecarContextFailures(env, rep.Sidecars)
			noteSidecarStreamToken(env, rep.Sidecars)

			var lastErr error
			for _, id := range candidates {
				env.info("checking %s\n", id)
				if err := runDoctorCheck(cmd.Context(), env, id, full, rep); err != nil {
					lastErr = err
					// A candidate that failed before a later one passed is the
					// signal --full is looking for: the run reports healthy, but
					// the long track did not deliver. Human mode prints the line
					// below; the record keeps it for --json too.
					rep.Attempts = append(rep.Attempts, doctorAttempt{VideoID: id, Error: *errorObject(err)})
					env.info("  %s: %s\n", id, friendlyError(err))
					continue
				}
				rep.Delivered = true
				rep.VideoID = id
				lastErr = nil
				break
			}
			// Healthy needs both halves. Delivered keeps the evidence apart so a
			// refusing sidecar does not erase a check that passed, and a probe
			// that refused decides the exit code once delivery itself succeeded.
			rep.Healthy = rep.Delivered && sidecarProbesHealthy(rep.Sidecars)
			if lastErr == nil {
				lastErr = firstSidecarProbeError(rep.Sidecars)
			}

			if env.jsonMode() {
				if err := emitDoctorJSON(env, rep, lastErr); err != nil {
					return err
				}
				// The JSON report already includes the failure. Preserve its exit
				// code without writing a second document.
				return alreadyRendered(lastErr)
			}
			renderDoctorHuman(env, rep, lastErr)
			return lastErr
		},
	}
	cmd.Flags().BoolVar(&full, "full", false, "download a complete track instead of a small byte range")
	cmd.Flags().StringVar(&videoID, "video", "", "check this specific video ID or URL instead of the built-in list")
	bindConfigFlags(cmd.Flags())
	bindNetworkFlags(cmd.Flags())
	bindPlayerExtractionFlags(cmd.Flags())
	return cmd
}

type doctorReport struct {
	Formats []string // audio formats the in-process engine can produce
	// Sidecars holds one probe per configured sidecar, run before the checks.
	Sidecars []doctorSidecarProbe
	// Delivered reports that a candidate extracted, resolved, and delivered
	// bytes. Healthy is that and every sidecar probe, so a refusing sidecar
	// makes the run unhealthy without erasing the delivery evidence.
	Delivered bool
	Healthy   bool
	VideoID   string
	Itag      int
	Bytes     int64
	Full      bool
	ForcedIOS bool
	// Attempts records candidates that failed before one succeeded. A run can be
	// healthy and still hold a failure worth reading.
	Attempts []doctorAttempt
}

// doctorAttempt is one candidate that failed during a check. Error is the
// {code, message} object every document reports failures as since
// schemaVersion 3.
type doctorAttempt struct {
	VideoID string    `json:"videoId"`
	Error   errorJSON `json:"error"`
}

// runDoctorCheck performs one candidate's check, filling rep on success.
func runDoctorCheck(ctx context.Context, env *appEnv, id string, full bool, rep *doctorReport) error {
	if full {
		// Stage the track in --temp-dir so the full check exercises cross-client
		// fallback and uses the configured filesystem.
		if base := env.cfg.tempDir; base != "" {
			if err := os.MkdirAll(base, 0o700); err != nil {
				return err
			}
		}
		dir, err := os.MkdirTemp(env.cfg.tempDir, "waxtap-doctor-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		res, err := env.client.Download(ctx, waxtap.Request{
			URL:         id,
			ProcessSpec: waxtap.ProcessSpec{Output: waxtap.ToFile(filepath.Join(dir, "track"))},
		})
		if err != nil {
			return err
		}
		rep.Itag = res.SourceFormat.Itag
		rep.Bytes = res.OutputBytes
		return nil
	}

	rc, info, err := env.client.Stream(ctx, waxtap.Request{URL: id})
	if err != nil {
		return err
	}
	defer rc.Close()
	n, err := io.CopyN(io.Discard, rc, doctorByteProbe)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	rep.Itag = info.Format.Itag
	rep.Bytes = n
	return nil
}

func renderDoctorHuman(env *appEnv, rep *doctorReport, lastErr error) {
	renderSidecarProbes(env, rep.Sidecars)
	env.printf("engine:   pure-Go (formats: %s)\n", strings.Join(rep.Formats, ", "))
	if rep.Delivered {
		mode := "range read"
		if rep.Full {
			mode = "full download"
		}
		env.printf("extract:  ok (%s)\n", rep.VideoID)
		env.printf("resolve:  ok (itag %d)\n", rep.Itag)
		env.printf("download: ok (%s, %s)\n", mode, humanBytes(rep.Bytes))
	}
	if rep.Healthy {
		env.printf("\nhealthy\n")
		if note := doctorNote(rep); note != "" {
			env.printf("note: %s\n", note)
		}
		return
	}
	env.printf("\nUNHEALTHY: %s\n", friendlyError(lastErr))
}

// doctorIOSBestEffortNote warns when a forced-iOS range check passes without
// verifying a complete download.
func doctorIOSBestEffortNote(rep *doctorReport) string {
	if !rep.Healthy || rep.Full || !rep.ForcedIOS {
		return ""
	}
	return "iOS media delivery is unreliable in current testing, even on short clips. Omit --client for reliable audio. This range check passed, but a full download may still fail. Verify with `doctor --client ios --full --video <long-id>`"
}

// doctorFullSizeNote reports a --full check that passed on a track too small to
// have exercised a full-length delivery. Both sizes are rendered by humanBytes,
// so the sentence cannot drift from the constant it enforces.
func doctorFullSizeNote(rep *doctorReport) string {
	if !rep.Healthy || !rep.Full || rep.Bytes >= doctorFullMinBytes {
		return ""
	}
	return "the delivered stream is only " + humanBytes(rep.Bytes) + ", under the " + humanBytes(doctorFullMinBytes) +
		" this check wants; it did not exercise a full-length delivery, so larger downloads may still fail. Retry, or use --video with a longer video"
}

// doctorNote picks the single note the report carries. The two notes are
// mutually exclusive on rep.Full: the iOS caveat is for range checks, the size
// caveat for --full runs.
func doctorNote(rep *doctorReport) string {
	if note := doctorIOSBestEffortNote(rep); note != "" {
		return note
	}
	return doctorFullSizeNote(rep)
}

func emitDoctorJSON(env *appEnv, rep *doctorReport, lastErr error) error {
	// The caveat is recorded as a note as well as kept under its own key: note
	// is in the schema and consumers read it, and notes[] is what every other
	// document carries, so a reader of notes[] needs no special case here.
	if note := doctorNote(rep); note != "" {
		env.note(noteDoctorCaveat, "%s", note)
	}
	out := struct {
		SchemaVersion int                  `json:"schemaVersion"`
		Healthy       bool                 `json:"healthy"`
		Engine        string               `json:"engine"`
		Formats       []string             `json:"formats"`
		VideoID       string               `json:"videoId,omitempty"`
		Itag          int                  `json:"itag,omitempty"`
		Bytes         int64                `json:"bytes,omitempty"`
		FullDownload  bool                 `json:"fullDownload"`
		Note          string               `json:"note,omitempty"`
		Attempts      []doctorAttempt      `json:"attempts,omitempty"`
		Sidecars      []doctorSidecarProbe `json:"sidecars,omitempty"`
		Error         *errorJSON           `json:"error,omitempty"`
		Notes         []noteJSON           `json:"notes,omitempty"`
	}{
		SchemaVersion: schemaVersion,
		Healthy:       rep.Healthy,
		Engine:        "waxflow",
		Formats:       rep.Formats,
		VideoID:       rep.VideoID,
		Itag:          rep.Itag,
		Bytes:         rep.Bytes,
		FullDownload:  rep.Full,
		Note:          doctorNote(rep),
		Attempts:      rep.Attempts,
		Sidecars:      rep.Sidecars,
		Notes:         env.notesJSON(),
	}
	if lastErr != nil {
		out.Error = errorObject(lastErr)
	}
	return env.emitJSON(out)
}

// doctorProbePing names the ping's entry; the endpoint probes are named by
// their endpoint.
const doctorProbePing = "ping"

// doctorSidecarProbe is one configured sidecar's probe.
type doctorSidecarProbe struct {
	Endpoint string `json:"endpoint"` // "ping", "session", "po-token", "player-context"
	// Via, on the ping, names the sidecar whose URL it was derived from
	// ("session", "po-token", "player-context"), since the ping goes to one of
	// the three by preference where the other entries' names say which.
	Via               string `json:"via,omitempty"`
	OK                bool   `json:"ok"`
	LatencyMs         int64  `json:"latencyMs"`
	StatusCode        int    `json:"statusCode,omitempty"`
	Code              string `json:"code,omitempty"`
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
	// Verdict names the availability class a refusal relayed about the video
	// (for example "video-unavailable"). It is set only on a probe that is OK:
	// the sidecar answered, the video is what refused.
	Verdict string `json:"verdict,omitempty"`
	// Probe, Reason, and BrowserRelaunched are what the ping's health body
	// said, in WaxSeal's words: the scope the daemon checked ("tenant" or
	// "daemon"), its reason ("ok", "no-session", "busy", "probe-failed"), and
	// whether the probe found the browser gone and relaunched it. Only the
	// ping sets them, and a daemon that answered without a health body leaves
	// them empty.
	Probe  string `json:"probe,omitempty"`
	Reason string `json:"reason,omitempty"`
	// ReasonDetail is the daemon's own account beside its reason, set on a
	// ping that did not fail whenever the daemon gave one: why it has no
	// session (the last failed launch while launches are failing, else the
	// refusal that retired its last session, else just that it has none), or
	// why the probe was busy. A failed ping's account is of the probe, and is
	// the entry's error. Only the ping sets it.
	ReasonDetail      string `json:"reasonDetail,omitempty"`
	BrowserRelaunched bool   `json:"browserRelaunched,omitempty"`
	// BrowserIdle reports a daemon asleep: its idle timeout closed the shared
	// browser, the ping left it closed, and the first endpoint probe that
	// needs a session starts it again, in that probe's latency. Only the
	// ping sets it.
	BrowserIdle bool `json:"browserIdle,omitempty"`
	// Keyed reports that the daemon requires an API key, which the ping says
	// whatever scope it answered at. Only the ping sets it.
	Keyed bool `json:"keyed,omitempty"`
	// LaunchFailures counts the daemon's session launches in a row that
	// failed, and AttestationRefusals the sessions YouTube refused since one
	// last passed the daemon's streaming proof, both whatever the ping's own
	// verdict. Above 0 either one makes a "no-session" a daemon that could
	// not get a session that holds, not one only between sessions or
	// asleep. The refused run also outlives its wait and a session launched
	// since, so it can stand beside an "ok" whose session has not passed the
	// proof yet. On a ping that did not fail RetryAfterSeconds is what is
	// left of the cool-down, opened by either run, in which the daemon
	// refuses without launching again; a failed ping's wait is its error's.
	// Only the ping sets them.
	LaunchFailures      int `json:"launchFailures,omitempty"`
	AttestationRefusals int `json:"attestationRefusals,omitempty"`
	// ContextFailures counts the requests in a row the daemon refused a video's
	// player context or stream token, which a session that answers the ping can
	// still do. Only the ping sets it.
	ContextFailures int `json:"contextFailures,omitempty"`
	// Status is the ping's verdict in one word, so a consumer reads it
	// instead of deriving it from ok, statusCode, and the health fields:
	// "healthy" (a health body whose reason is ok or a benign window),
	// "answered" (200 with no health body: a daemon that is not WaxSeal),
	// "not-offered" (a status naming a missing route), or "failed". Only the
	// ping sets it.
	Status string     `json:"status,omitempty"`
	Error  *errorJSON `json:"error,omitempty"`
	// err is the failure Error renders, kept so the command can return the
	// refusal itself and let it decide the exit code.
	err error
	// noStreamToken marks a player context that carried no po_token. Only the
	// player-context probe sets it.
	noStreamToken bool
}

// probeSidecars asks each configured sidecar once, in the order ping, session,
// player-context, po-token, the three endpoint probes each bounded by budget
// (the run's web-context timeout, the same budget the library gives one
// attested handoff).
//
// The ping is the cheap question first. WaxSeal answers GET /ping?strict=true
// from one page round trip without attesting or minting, and says why when it
// is not live (no-session, busy, or a loss the probe confirmed), where the
// browser-backed probes that follow can only relay a refusal. A keyed daemon
// answers a keyless ping at daemon scope, so a missing key shows there as
// "daemon" ahead of the 401 the others report. A daemon with no /ping is not a
// sick one: its answer is recorded and the probes that follow ask it what it
// does offer. The ping runs under no handoff deadline: it neither retries nor
// sleeps, so the library's own request bound covers the whole call, and that
// bound is sized for WaxSeal's probe worst case, a wedged browser found, torn
// down, and relaunched, which the handoff budget would cut short and so lose
// the verdict the ping exists to fetch.
//
// When the run forces a WEB-family client, the token probe asks for the mint
// that check's stream needs, a GVS token for the video, which WaxSeal answers
// with the token its browser streams the video with; otherwise it asks for a
// player-scope token on the video ID, which proves the minter answers. It runs
// last because a served context leaves that stream token in WaxSeal's cache,
// so the browser plays the video once, not twice. The probe latencies, not the
// download, then carry the first-call cost.
//
// A daemon asleep under WaxSeal's idle timeout answers the ping without
// waking and says so (browser idle). The first probe that needs a session is
// then the request that wakes it, and its latency carries the browser launch
// and the attestation as well, which is again the cost a first download
// would pay.
func probeSidecars(ctx context.Context, s sidecarProviders, videoID string, budget time.Duration) []doctorSidecarProbe {
	var probes []doctorSidecarProbe
	var visitorData string

	// probe runs one check under bound and returns its entry, classified.
	// Bounding an endpoint probe the way the library bounds one attested
	// handoff means wedged sidecars cannot hold the command open for minutes.
	// The wait a refusal asks for is paid inside this bound, which is why the
	// latency is reported: it is the cost a first download would pay.
	probe := func(endpoint string, bound time.Duration, run func(context.Context) error) doctorSidecarProbe {
		pctx, cancel := withBudget(ctx, bound)
		defer cancel()
		start := time.Now()
		err := run(pctx)
		p := doctorSidecarProbe{Endpoint: endpoint, LatencyMs: time.Since(start).Milliseconds()}
		if err == nil {
			p.OK = true
			return p
		}
		if sre, ok := errors.AsType[*waxtap.SidecarResponseError](err); ok {
			p.StatusCode = sre.StatusCode
			p.Code = sre.Code
			p.RetryAfterSeconds = ceilSeconds(sre.RetryAfter)
		}
		// A relayed playability verdict is the sidecar working: its browser
		// reached YouTube and reported what the video is. Only the video is
		// unusable, and the check below moves on to the next candidate, so the
		// probe records the verdict without condemning the sidecar.
		if exitCodeFor(err) == 3 {
			p.OK = true
			p.Verdict = errorObject(err).Code
			return p
		}
		p.Error = errorObject(err)
		p.err = err
		return p
	}

	if s.ping != nil {
		var health waxtap.SidecarHealth
		p := probe(doctorProbePing, 0, func(ctx context.Context) error {
			h, err := s.ping(ctx)
			health = h
			return err
		})
		p.Via = s.pingVia
		// What the health body said, one field a line in the entry's order,
		// so a field the health has and the entry lacks is easy to see.
		p.Probe = health.Probe
		p.Reason = health.Reason
		p.BrowserRelaunched = health.BrowserRelaunched
		p.BrowserIdle = health.BrowserIdle
		p.Keyed = health.Keyed
		p.LaunchFailures = health.LaunchFailures
		p.AttestationRefusals = health.AttestationRefusals
		p.ContextFailures = health.ContextFailures
		if p.OK {
			// A healthy ping has no refusal to carry the daemon's account of
			// its reason or its wait, which failed launches and refused
			// sessions both open. A ping that failed states both on its error:
			// the account is the probe's, and the wait is already the entry's,
			// taken from the refusal above.
			p.ReasonDetail = health.Error
			p.RetryAfterSeconds = ceilSeconds(health.RetryAfter)
		}
		// A daemon that offers no /ping, or a proxy in front of one that routes
		// only the endpoints, says so with a status that names a missing route.
		// That says nothing about its health, so the entry keeps the status and
		// the code and drops the failure, and drops the wait a proxy may have
		// tacked on, which a route that does not exist cannot mean.
		if pingNotOffered(p.StatusCode) {
			p.OK, p.Error, p.err, p.RetryAfterSeconds = true, nil, nil, 0
		}
		p.Status = pingStatus(p)
		probes = append(probes, p)
	}
	if s.session != nil {
		probes = append(probes, probe("session", budget, func(ctx context.Context) error {
			sess, err := s.session.ProvideSession(ctx)
			if err != nil {
				return err
			}
			if sess.VisitorData == "" {
				return errors.New("session endpoint returned an empty visitorData")
			}
			visitorData = sess.VisitorData
			return nil
		}))
	}
	if s.context != nil {
		var noToken bool
		p := probe("player-context", budget, func(ctx context.Context) error {
			pc, err := s.context.ProvidePlayerContext(ctx, videoID)
			noToken = err == nil && pc.POToken == ""
			return err
		})
		p.noStreamToken = noToken
		probes = append(probes, p)
	}
	if s.token != nil {
		probes = append(probes, probe("po-token", budget, func(ctx context.Context) error {
			req := potoken.Request{Scope: potoken.ScopePlayer, VideoID: videoID}
			if s.webStream {
				req = potoken.Request{Scope: potoken.ScopeGVS, VideoID: videoID, VisitorData: visitorData}
			}
			resp, err := s.token.ProvidePOToken(ctx, req)
			if err != nil {
				return err
			}
			if resp.Token == "" {
				return errors.New("PO-token server returned an empty token")
			}
			return nil
		}))
	}
	return probes
}

// pingNotOffered reports a status that says the route is not served here: not
// found, the method not allowed, gone, or not implemented. None can mean the
// daemon is unhealthy or the key wrong, which a 401 or 403 can, so those stay
// failures.
func pingNotOffered(status int) bool {
	switch status {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusGone, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

// notOffered reports a ping the daemon answered with a status pingNotOffered
// names, recorded ok for it.
func (p doctorSidecarProbe) notOffered() bool {
	return p.Endpoint == doctorProbePing && p.OK && pingNotOffered(p.StatusCode)
}

// withBudget bounds one probe. A non-positive budget adds no deadline, matching
// how a zero Timeouts field behaves everywhere else.
func withBudget(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// ceilSeconds renders a wait as whole seconds, rounding a positive sub-second
// wait up to 1 rather than down to 0, which both renderers read as "no wait was
// stated".
func ceilSeconds(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}

// sidecarProbesHealthy reports whether every probe succeeded.
func sidecarProbesHealthy(probes []doctorSidecarProbe) bool {
	for _, p := range probes {
		if !p.OK {
			return false
		}
	}
	return true
}

// firstSidecarProbeError returns the error the run reports for a failed probe,
// so a run whose delivery succeeded still exits on the refusal that made it
// unhealthy. An endpoint probe's failure outranks the ping's: the endpoints are
// what a download hits, and the ping line already shows its own, so the run's
// error and exit code name what a download would meet.
func firstSidecarProbeError(probes []doctorSidecarProbe) error {
	var ping error
	for _, p := range probes {
		switch {
		case p.OK:
		case p.Endpoint == doctorProbePing:
			ping = p.err
		default:
			return p.err
		}
	}
	return ping
}

// humanLatency renders a probe latency: milliseconds under a second, seconds
// above. humanDuration is not reused; it renders track lengths as m:ss.
func humanLatency(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%d ms", ms)
	}
	return fmt.Sprintf("%.1f s", float64(ms)/1000)
}

// renderSidecarProbes prints one line per probe, before the engine line.
func renderSidecarProbes(env *appEnv, probes []doctorSidecarProbe) {
	for _, p := range probes {
		switch {
		case !p.OK:
			line := fmt.Sprintf("sidecar:  %s FAILED: %s", p.Endpoint, p.Error.Message)
			if detail := pingFailureDetail(p); detail != "" {
				line += " (" + detail + ")"
			}
			if p.RetryAfterSeconds > 0 {
				line += fmt.Sprintf("; retry in %ds", p.RetryAfterSeconds)
			}
			env.printf("%s\n", line)
		case p.Verdict != "":
			env.printf("sidecar:  %s ok (%s, reported %s for the probed video)\n", p.Endpoint, humanLatency(p.LatencyMs), p.Verdict)
		case p.notOffered():
			env.printf("sidecar:  %s not offered (HTTP %d, %s)\n", p.Endpoint, p.StatusCode, humanLatency(p.LatencyMs))
		default:
			env.printf("sidecar:  %s ok (%s%s)\n", p.Endpoint, humanLatency(p.LatencyMs), healthDetail(p))
		}
	}
}

// noteSidecarKeying reports the two ways the run's --api-key and the daemon's
// own keying disagree. Neither is a failure: a keyless daemon ignores the key
// it was given (so a wrong one passes silently), and a keyed daemon answers a
// keyless ping at daemon scope, where the endpoint probes that follow ask
// about the shared browser rather than about the tenant a key would select.
func noteSidecarKeying(env *appEnv, probes []doctorSidecarProbe) {
	for _, p := range probes {
		// A health body arrived, by either field: healthDetail prints "keyed"
		// off the same data, and gating on the scope alone left a daemon that
		// reports a reason and no scope printing the flag with no caveat.
		if p.Endpoint != doctorProbePing || (p.Probe == "" && p.Reason == "") {
			continue
		}
		switch {
		case p.Keyed && env.cfg.apiKey == "":
			env.note(noteDoctorCaveat, "the daemon is keyed and no --api-key was given; the endpoint probes answer at daemon scope")
		case !p.Keyed && env.cfg.apiKey != "":
			env.note(noteDoctorCaveat, "the daemon is keyless, so --api-key is not checked")
		}
		return
	}
}

// noteSidecarLaunchFailures says what a healthy "no-session" ping does not: the
// daemon has no session because the launches it tried failed, in its own
// account of the last one, and how long it goes on refusing without trying
// again. WaxSeal serves through a failed launch and keeps the ping at 200, so
// without this the line reads as the daemon between sessions the same word
// names, and the endpoint probes below it fail with nothing above them to say
// why. A daemon asleep gets no note of its own: nothing failed, and its line
// already says the browser is idle. Nor does one whose session or context
// probe then succeeded (see sessionProved).
func noteSidecarLaunchFailures(env *appEnv, probes []doctorSidecarProbe) {
	if sessionProved(probes) {
		return
	}
	for _, p := range probes {
		if p.Endpoint != doctorProbePing || p.LaunchFailures == 0 || !p.OK {
			continue
		}
		note := "the daemon's last launch failed"
		if p.LaunchFailures > 1 {
			note = fmt.Sprintf("the daemon's last %d launches failed", p.LaunchFailures)
		}
		if p.RetryAfterSeconds > 0 {
			note += fmt.Sprintf(", and it refuses requests for another %ds before launching again", p.RetryAfterSeconds)
		}
		// The account goes last and whole: in the daemon's words it says
		// there is no session and where the last launch failed, which the
		// count cannot.
		if p.ReasonDetail != "" {
			note += ": " + p.ReasonDetail
		}
		env.note(noteDoctorCaveat, "%s", note)
		return
	}
}

// noteSidecarRefusals says what a healthy ping that counts sessions YouTube
// refused does not: that YouTube refused them, and then how long the daemon
// goes on refusing before it launches again, or, beside a session it holds,
// that the session has not passed its streaming proof yet. WaxSeal counts the
// run until a session passes and keeps the ping at 200 throughout, so without
// this a daemon YouTube keeps refusing reads as ready once its wait is over.
// Beside failed launches the launch note states the wait, which is the longer
// of the two runs', so this one does not repeat it. The count already says
// what failed, so the daemon's account of the refusal stays in the entry's
// reasonDetail, unlike a launch's. The note ends on WaxSeal's first advice:
// YouTube refuses a browser whose timezone is far from where the daemon's IP
// appears to be. A session or context probe that then succeeded ended the
// run, so it drops the note (see sessionProved).
func noteSidecarRefusals(env *appEnv, probes []doctorSidecarProbe) {
	if sessionProved(probes) {
		return
	}
	for _, p := range probes {
		if p.Endpoint != doctorProbePing || p.AttestationRefusals == 0 || !p.OK {
			continue
		}
		note := "YouTube refused one of the daemon's sessions"
		if p.AttestationRefusals > 1 {
			note = fmt.Sprintf("YouTube refused %d of the daemon's sessions in a row", p.AttestationRefusals)
		}
		switch {
		case p.Reason == "ok" || p.Reason == "busy":
			note += ", and the current one has not passed its streaming proof yet"
		case p.RetryAfterSeconds > 0 && p.LaunchFailures == 0:
			note += fmt.Sprintf(", and it refuses requests for another %ds before launching again", p.RetryAfterSeconds)
		}
		env.note(noteDoctorCaveat, "%s; check the daemon's timezone against its IP's location", note)
		return
	}
}

// noteSidecarContextFailures says what a healthy ping that counts refused videos
// does not: that its session answers and serves none. WaxSeal counts the requests
// in a row it refused a video's context or token and gives no other sign here. A
// context it then served ended the run and drops the note. A session, a token,
// which its cache can hold, and a verdict on the video end nothing. Beside failed
// launches or refused sessions the note on those already says why no video is
// served, so this one is left out unless a session since then dropped that one.
func noteSidecarContextFailures(env *appEnv, probes []doctorSidecarProbe) {
	for _, p := range probes {
		if p.Endpoint == "player-context" && p.OK && p.Verdict == "" {
			return
		}
	}
	for _, p := range probes {
		if p.Endpoint != doctorProbePing || p.ContextFailures == 0 || !p.OK {
			continue
		}
		if (p.LaunchFailures > 0 || p.AttestationRefusals > 0) && !sessionProved(probes) {
			return
		}
		last := "last request"
		if p.ContextFailures > 1 {
			last = fmt.Sprintf("last %d requests", p.ContextFailures)
		}
		env.note(noteDoctorCaveat, "the daemon refused its %s for a video's context or stream token; a session can answer the ping and still serve no video, so see the daemon's log if the count keeps growing", last)
		return
	}
}

// sessionProved reports whether an endpoint probe after the ping got a session
// or a context. WaxSeal serves either only from a session that passed its
// streaming proof, which ends a run of failed launches and one of refused
// sessions alike, so the daemon recovered during the check and the notes on
// those runs would tell of a state already over. A token proves nothing:
// minting runs no proof, and a cached one needs no session. Neither does a
// relayed verdict, which WaxSeal can answer from its negative cache first.
func sessionProved(probes []doctorSidecarProbe) bool {
	for _, p := range probes {
		if (p.Endpoint == "session" || p.Endpoint == "player-context") && p.OK && p.Verdict == "" {
			return true
		}
	}
	return false
}

// noteSidecarStreamToken reports a player context that carried no po_token. Its
// stream token then comes from --potoken-url, and WaxSeal 1.6.1 and earlier
// answer that with a token of their own attestation, which YouTube caps at the
// one-minute preview on a long video. The short check video cannot show it.
func noteSidecarStreamToken(env *appEnv, probes []doctorSidecarProbe) {
	for _, p := range probes {
		if p.Endpoint == "player-context" && p.noStreamToken {
			env.note(noteDoctorCaveat, "the player context carried no po_token; WaxSeal 1.6.1 and earlier send none, and their stream tokens get long WEB streams capped at the one-minute preview, so update it")
			return
		}
	}
}

// pingStatus is the ping's verdict in one word; see
// doctorSidecarProbe.Status.
func pingStatus(p doctorSidecarProbe) string {
	switch {
	case !p.OK:
		return "failed"
	case p.notOffered():
		return "not-offered"
	case p.Probe == "" && p.Reason == "":
		// No health body: the daemon answered, and that is all it said.
		return "answered"
	default:
		return "healthy"
	}
}

// healthDetail renders what a ping's health body said, after the latency: the
// daemon's scope and reason in its own words ("tenant ok", "daemon ok",
// "tenant no-session"), a reason alone as "reason busy" (a daemon that
// predates the scope field), a scope alone as "tenant probe", then what
// pingStateParts adds, the keying included. A daemon that answered without a
// health body adds nothing.
func healthDetail(p doctorSidecarProbe) string {
	var parts []string
	switch {
	case p.Probe != "" && p.Reason != "":
		parts = append(parts, p.Probe+" "+p.Reason)
	case p.Reason != "":
		parts = append(parts, "reason "+p.Reason)
	case p.Probe != "":
		parts = append(parts, p.Probe+" probe")
	}
	parts = append(parts, pingStateParts(p, true)...)
	if len(parts) == 0 {
		return ""
	}
	return ", " + strings.Join(parts, ", ")
}

// pingFailureDetail is what a failed ping's health body adds after its
// message: the scope the daemon checked, then what pingStateParts adds,
// without the keying. None of it need be in the daemon's own account, and the
// reason is already the message's code.
func pingFailureDetail(p doctorSidecarProbe) string {
	var parts []string
	if p.Probe != "" {
		parts = append(parts, p.Probe+" probe")
	}
	return strings.Join(append(parts, pingStateParts(p, false)...), ", ")
}

// pingStateParts words what a ping's health body said beyond its scope and
// reason, in the one order both line shapes print it: the launches that had
// failed, the sessions YouTube refused and the videos the daemon did, in the
// order WaxSeal's own ping command prints the counts, a browser closed for
// idleness (worded as that command words it), the daemon's keying where the
// line states it, which the healthy one does, and a relaunch the probe made.
// The counts and the browser explain a reason, so they sit nearest it.
func pingStateParts(p doctorSidecarProbe, keyed bool) []string {
	var parts []string
	if n := countPart(p.LaunchFailures, "launch failed", "launches failed"); n != "" {
		parts = append(parts, n)
	}
	if n := countPart(p.AttestationRefusals, "session refused", "sessions refused"); n != "" {
		parts = append(parts, n)
	}
	if n := countPart(p.ContextFailures, "context refused", "contexts refused"); n != "" {
		parts = append(parts, n)
	}
	if p.BrowserIdle {
		parts = append(parts, "browser idle")
	}
	if keyed && p.Keyed {
		parts = append(parts, "keyed")
	}
	if p.BrowserRelaunched {
		parts = append(parts, "browser relaunched")
	}
	return parts
}

// countPart words one of a ping's counts for its line, "" for none: one
// reads "1 launch failed", more "4 sessions refused".
func countPart(n int, one, many string) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
