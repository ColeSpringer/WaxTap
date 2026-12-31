package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/potoken"
)

func TestDoctorIOSBestEffortNote(t *testing.T) {
	cases := []struct {
		name string
		rep  doctorReport
		want bool
	}{
		{"forced ios range check healthy warns", doctorReport{Healthy: true, ForcedIOS: true}, true},
		{"forced ios full run already proved delivery", doctorReport{Healthy: true, Full: true, ForcedIOS: true}, false},
		{"forced ios unhealthy has its own error", doctorReport{Healthy: false, ForcedIOS: true}, false},
		{"not forced ios no note", doctorReport{Healthy: true, ForcedIOS: false}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			note := doctorIOSBestEffortNote(&tc.rep)
			if (note != "") != tc.want {
				t.Fatalf("note = %q, want non-empty=%v", note, tc.want)
			}
			if tc.want && !strings.Contains(note, "media delivery is unreliable") {
				t.Errorf("note = %q, want it to warn that iOS media delivery is unreliable", note)
			}
		})
	}
}

// A --full check that delivered a quarter of a megabyte proves the pipeline
// runs, not that a full-length delivery works: the field failures this check
// exists to catch begin just under a megabyte. Saying "healthy" on that sample
// is the wrong answer to the question --full was asked.
func TestDoctorFullSizeNote(t *testing.T) {
	for _, tc := range []struct {
		name string
		rep  doctorReport
		want bool
	}{
		{"full but undersized", doctorReport{Healthy: true, Full: true, Bytes: 246 << 10}, true},
		{"full and large enough", doctorReport{Healthy: true, Full: true, Bytes: 3 << 20}, false},
		{"range check is not full", doctorReport{Healthy: true, Bytes: 64 << 10}, false},
		{"unhealthy says nothing", doctorReport{Full: true, Bytes: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			note := doctorFullSizeNote(&tc.rep)
			if (note != "") != tc.want {
				t.Fatalf("doctorFullSizeNote = %q, want present=%v", note, tc.want)
			}
			if !tc.want {
				return
			}
			// Both sizes come from humanBytes, so the text cannot drift from the
			// constant it is enforcing.
			for _, want := range []string{humanBytes(tc.rep.Bytes), humanBytes(doctorFullMinBytes)} {
				if !strings.Contains(note, want) {
					t.Errorf("note = %q, want it to quote %q", note, want)
				}
			}
		})
	}

	// The two notes share one slot and must stay mutually exclusive: the iOS note
	// is range-check-only, this one is full-only.
	both := &doctorReport{Healthy: true, Full: true, Bytes: 1, ForcedIOS: true}
	if doctorIOSBestEffortNote(both) != "" {
		t.Error("the iOS note must stay silent on a --full run, or the two notes collide")
	}
}

// --full picks candidates that can actually exercise a full-length delivery.
func TestDoctorFullCandidateOrder(t *testing.T) {
	if len(doctorFullCandidates) == 0 {
		t.Fatal("doctorFullCandidates is empty")
	}
	// The small clip cannot prove full delivery, so it may only be the last
	// resort.
	const small = "jNQXAC9IVRw"
	if doctorFullCandidates[0] == small {
		t.Errorf("--full leads with %s, which is too short to cross %s", small, humanBytes(doctorFullMinBytes))
	}
	if last := doctorFullCandidates[len(doctorFullCandidates)-1]; last != small {
		t.Errorf("last --full candidate = %s, want %s as the connectivity fallback", last, small)
	}
	// Every candidate must be one the plain check already trusts, so --full adds
	// no unverified video IDs.
	for _, id := range doctorFullCandidates {
		if !slices.Contains(doctorCandidates, id) {
			t.Errorf("--full candidate %s is not in doctorCandidates", id)
		}
	}
}

// When the long candidate fails and the short one passes, the run is "healthy"
// but the failure is exactly the finding a full check is looking for. Human
// mode already prints those lines; JSON dropped them.
func TestDoctorJSONAttempts(t *testing.T) {
	decode := func(rep *doctorReport) map[string]any {
		t.Helper()
		var out bytes.Buffer
		env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{json: true}}
		if err := emitDoctorJSON(env, rep, nil); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("decode %q: %v", out.String(), err)
		}
		return m
	}

	rep := &doctorReport{Healthy: true, Full: true, VideoID: "jNQXAC9IVRw", Bytes: 1 << 20}
	rep.Attempts = append(rep.Attempts, doctorAttempt{VideoID: "aqz-KE-bpKQ", Error: *errorObject(waxtap.ErrIncompleteStream)})
	m := decode(rep)
	attempts, ok := m["attempts"].([]any)
	if !ok || len(attempts) != 1 {
		t.Fatalf("attempts = %v, want one recorded failure", m["attempts"])
	}
	first, _ := attempts[0].(map[string]any)
	aerr, _ := first["error"].(map[string]any)
	// The same {code, message} object every document reports failures as
	// since schemaVersion 3; a bare string here was the one holdout.
	if first["videoId"] != "aqz-KE-bpKQ" || aerr["code"] != "incomplete-stream" {
		t.Errorf("attempts[0] = %v, want the failed candidate and a coded error object", first)
	}

	if _, ok := decode(&doctorReport{Healthy: true, VideoID: "jNQXAC9IVRw"})["attempts"]; ok {
		t.Error("a clean run must omit attempts, keeping the key additive")
	}
}

// fullDownload describes what the check was asked to do, so a --full run whose
// every candidate failed must not report fullDownload:false as if a range check
// had run.
func TestDoctorFullFlagDescribesMode(t *testing.T) {
	rep := &doctorReport{Full: true} // as the command now sets before checking
	var out bytes.Buffer
	env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{json: true}}
	if err := emitDoctorJSON(env, rep, errFake("all candidates failed")); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m["fullDownload"] != true {
		t.Errorf("fullDownload = %v, want true on a failed --full run", m["fullDownload"])
	}
	// An unhealthy report carries no size note; the note gates on success.
	if doctorFullSizeNote(rep) != "" {
		t.Error("an unhealthy report must not carry the undersized note")
	}
}

type fakeSessionProvider struct {
	sess potoken.Session
	err  error
}

func (f fakeSessionProvider) ProvideSession(context.Context) (potoken.Session, error) {
	return f.sess, f.err
}

type fakeContextProvider struct {
	pc  potoken.PlayerContext
	err error
}

func (f fakeContextProvider) ProvidePlayerContext(context.Context, string) (potoken.PlayerContext, error) {
	return f.pc, f.err
}

type fakeTokenProvider struct {
	tok string
	err error
	req potoken.Request // the last request, so the probe's scope and binding can be checked
}

func (f *fakeTokenProvider) ProvidePOToken(_ context.Context, req potoken.Request) (potoken.Response, error) {
	f.req = req
	return potoken.Response{Token: f.tok}, f.err
}

func TestProbeSidecars(t *testing.T) {
	refusal := &waxtap.SidecarResponseError{Label: "player-context server", Endpoint: "http://127.0.0.1:4416/player-context", StatusCode: 502, Code: "player-context-failed", RetryAfter: 25 * time.Second, Reason: "proof cool-down"}
	tokenFake := &fakeTokenProvider{tok: "tok"}
	probes := probeSidecars(context.Background(), sidecarProviders{
		session:   fakeSessionProvider{sess: potoken.Session{VisitorData: "vd"}},
		context:   fakeContextProvider{err: refusal},
		token:     tokenFake,
		webStream: true,
	}, "dummyVideo0", time.Minute)
	if len(probes) != 3 || probes[0].Endpoint != "session" || !probes[0].OK || probes[2].Endpoint != "po-token" || !probes[2].OK {
		t.Fatalf("probes = %+v", probes)
	}
	pc := probes[1]
	if pc.Endpoint != "player-context" || pc.OK || pc.StatusCode != 502 || pc.Code != "player-context-failed" || pc.RetryAfterSeconds != 25 || pc.Error == nil || pc.Error.Code != "network" {
		t.Errorf("player-context probe = %+v", pc)
	}
	// The token probe asked for the stream token the adopted session's
	// download mints: GVS scope for the video, under the session's
	// visitorData. It runs after the context, whose token WaxSeal caches.
	if got := tokenFake.req; got.Scope != potoken.ScopeGVS || got.VideoID != "dummyVideo0" || got.VisitorData != "vd" {
		t.Errorf("token probe request = %+v, want GVS scope for dummyVideo0 under the session's visitorData", got)
	}
	if !sidecarProbesHealthy([]doctorSidecarProbe{probes[0], probes[2]}) || sidecarProbesHealthy(probes) {
		t.Error("a failed probe must make the report unhealthy")
	}
	if err := firstSidecarProbeError(probes); err != refusal {
		t.Errorf("firstSidecarProbeError = %v, want the refusal itself", err)
	}

	// Without a WEB stream to mint for, the token probe asks for a player-scope
	// token on the video ID, which proves the minter answers.
	lone := &fakeTokenProvider{tok: "tok"}
	probes = probeSidecars(context.Background(), sidecarProviders{token: lone}, "dummyVideo0", time.Minute)
	if len(probes) != 1 || probes[0].Endpoint != "po-token" {
		t.Fatalf("probes = %+v, want only the configured one", probes)
	}
	if lone.req.Scope != potoken.ScopePlayer || lone.req.VideoID != "dummyVideo0" {
		t.Errorf("token probe request = %+v, want a player-scope request on the video", lone.req)
	}

	// A run forced onto the WEB client mints the video's stream token even with
	// no session, so the probe asks for that.
	web := &fakeTokenProvider{tok: "tok"}
	probeSidecars(context.Background(), sidecarProviders{token: web, webStream: true}, "dummyVideo0", time.Minute)
	if web.req.Scope != potoken.ScopeGVS || web.req.VideoID != "dummyVideo0" || web.req.VisitorData != "" {
		t.Errorf("token probe request = %+v, want GVS scope for dummyVideo0", web.req)
	}

	// A session adopted for a native client streams no WEB, so its probe asks
	// for no stream token either.
	native := &fakeTokenProvider{tok: "tok"}
	probeSidecars(context.Background(), sidecarProviders{
		session: fakeSessionProvider{sess: potoken.Session{VisitorData: "vd"}},
		token:   native,
	}, "dummyVideo0", time.Minute)
	if native.req.Scope != potoken.ScopePlayer || native.req.VideoID != "dummyVideo0" {
		t.Errorf("token probe request = %+v, want a player-scope request on the video", native.req)
	}

	if got := probeSidecars(context.Background(), sidecarProviders{}, "dummyVideo0", time.Minute); len(got) != 0 {
		t.Errorf("no sidecars configured, got %+v", got)
	}
}

func TestDoctorJSONSidecars(t *testing.T) {
	decode := func(rep *doctorReport) map[string]any {
		t.Helper()
		var out bytes.Buffer
		env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{json: true}}
		if err := emitDoctorJSON(env, rep, nil); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("decode %q: %v", out.String(), err)
		}
		return m
	}

	refusal := &waxtap.SidecarResponseError{Label: "player-context server", Endpoint: "http://127.0.0.1:4416/player-context", StatusCode: 502, Code: "player-context-failed", RetryAfter: 25 * time.Second}
	probes := probeSidecars(context.Background(), sidecarProviders{
		session: fakeSessionProvider{sess: potoken.Session{VisitorData: "vd"}},
		context: fakeContextProvider{err: refusal},
	}, "dummyVideo0", time.Minute)
	rep := &doctorReport{Delivered: true, Healthy: sidecarProbesHealthy(probes), VideoID: "jNQXAC9IVRw", Sidecars: probes}
	m := decode(rep)
	if rep.Healthy {
		t.Error("a failed probe must make the report unhealthy")
	}
	arr, ok := m["sidecars"].([]any)
	if !ok || len(arr) != 2 {
		t.Fatalf("sidecars = %v, want two probes", m["sidecars"])
	}
	second, _ := arr[1].(map[string]any)
	if second["endpoint"] != "player-context" || second["code"] != "player-context-failed" || second["retryAfterSeconds"] != float64(25) {
		t.Errorf("sidecars[1] = %v, want the code and the stated wait", second)
	}

	if _, ok := decode(&doctorReport{Healthy: true, VideoID: "jNQXAC9IVRw"})["sidecars"]; ok {
		t.Error("a report without probes must omit sidecars, keeping the key additive")
	}
}

func TestDoctorHumanSidecarLines(t *testing.T) {
	var out bytes.Buffer
	env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{}}
	rep := &doctorReport{
		Formats: []string{"opus"},
		Sidecars: []doctorSidecarProbe{
			{Endpoint: "session", OK: true, LatencyMs: 312},
			{Endpoint: "po-token", OK: true, LatencyMs: 12400},
			{Endpoint: "player-context", StatusCode: 502, Code: "player-context-failed", RetryAfterSeconds: 25,
				Error: &errorJSON{Code: "network", Message: "player-context server at http://127.0.0.1:4416/player-context returned HTTP 502 (player-context-failed)"}},
		},
	}
	renderDoctorHuman(env, rep, errors.New("player-context refused"))
	got := out.String()
	for _, want := range []string{
		"sidecar:  session ok (312 ms)",
		"sidecar:  po-token ok (12.4 s)",
		"sidecar:  player-context FAILED:",
		"retry in 25s",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output = %q, want it to contain %q", got, want)
		}
	}
}

// TestProbeSidecarsVerdictIsNotASidecarFailure covers a probed video that is
// simply dead: the sidecar answered, so the probe passes and the run stays
// healthy while the delivery check moves to the next candidate.
func TestProbeSidecarsVerdictIsNotASidecarFailure(t *testing.T) {
	verdict := &waxtap.SidecarResponseError{
		Label: "player-context server", Endpoint: "http://127.0.0.1:4416/player-context",
		StatusCode: 422, Code: waxtap.SidecarCodeVideoUnavailable, Details: "ERROR",
		Reason: "video unplayable: Video unavailable",
	}
	probes := probeSidecars(context.Background(), sidecarProviders{
		context: fakeContextProvider{err: verdict},
	}, "dummyVideo0", time.Minute)
	if len(probes) != 1 {
		t.Fatalf("probes = %+v, want one", probes)
	}
	p := probes[0]
	if !p.OK {
		t.Error("a relayed playability verdict is the sidecar working, not failing")
	}
	if p.Verdict != "video-unavailable" || p.StatusCode != 422 || p.Code != waxtap.SidecarCodeVideoUnavailable {
		t.Errorf("probe = %+v, want the verdict recorded beside the code", p)
	}
	if p.Error != nil {
		t.Errorf("probe.Error = %+v, want none: the sidecar did not fail", p.Error)
	}
	if !sidecarProbesHealthy(probes) || firstSidecarProbeError(probes) != nil {
		t.Error("a verdict must not make the run unhealthy: one dead demo video is not a sick sidecar")
	}
}

// TestProbeSidecarsBounded pins the probe budget: a hung sidecar cannot hold the
// command open past the run's web-context timeout.
func TestProbeSidecarsBounded(t *testing.T) {
	hung := hangingContextProvider{}
	start := time.Now()
	probes := probeSidecars(context.Background(), sidecarProviders{context: hung}, "dummyVideo0", 20*time.Millisecond)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("probe took %v, want it cut by the 20ms budget", d)
	}
	if len(probes) != 1 || probes[0].OK {
		t.Fatalf("probes = %+v, want one failure", probes)
	}
}

type hangingContextProvider struct{}

func (hangingContextProvider) ProvidePlayerContext(ctx context.Context, _ string) (potoken.PlayerContext, error) {
	<-ctx.Done()
	return potoken.PlayerContext{}, ctx.Err()
}

func TestCeilSeconds(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int
	}{
		{0, 0},
		{-time.Second, 0},
		{400 * time.Millisecond, 1}, // a sub-second wait must not read as "none stated"
		{time.Second, 1},
		{1500 * time.Millisecond, 2},
		{25 * time.Second, 25},
	}
	for _, tc := range cases {
		if got := ceilSeconds(tc.in); got != tc.want {
			t.Errorf("ceilSeconds(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestDoctorHumanKeepsDeliveryEvidence covers a refusing sidecar beside a
// delivery check that passed: the run is unhealthy, but the extract/resolve/
// download lines still say what did work.
func TestDoctorHumanKeepsDeliveryEvidence(t *testing.T) {
	var out bytes.Buffer
	env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{}}
	rep := &doctorReport{
		Formats: []string{"opus"}, Delivered: true, Healthy: false,
		VideoID: "jNQXAC9IVRw", Itag: 251, Bytes: 65536,
		Sidecars: []doctorSidecarProbe{
			{Endpoint: "player-context", StatusCode: 502, Code: "player-context-failed",
				Error: &errorJSON{Code: "network", Message: "player-context server refused"}},
		},
	}
	renderDoctorHuman(env, rep, errors.New("player-context server refused"))
	got := out.String()
	for _, want := range []string{"extract:  ok (jNQXAC9IVRw)", "resolve:  ok (itag 251)", "download: ok", "UNHEALTHY"} {
		if !strings.Contains(got, want) {
			t.Errorf("output = %q, want it to contain %q", got, want)
		}
	}
}

// The doctor document carries its caveat as a note too, so a consumer reading
// notes[] across commands does not have to special-case one string key.
func TestDoctorJSONNotes(t *testing.T) {
	var out bytes.Buffer
	env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{json: true}, notes: &noteCollector{}}
	env.note(noteWebSources, "a run note")
	rep := &doctorReport{Healthy: true, ForcedIOS: true, VideoID: "jNQXAC9IVRw", Bytes: 1 << 20}
	if err := emitDoctorJSON(env, rep, nil); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	// note stays what it was: the key is in the schema and consumers read it.
	if s, _ := doc["note"].(string); !strings.Contains(s, "iOS media delivery") {
		t.Errorf("note = %v, want the caveat kept", doc["note"])
	}
	notes, ok := doc["notes"].([]any)
	if !ok || len(notes) != 2 {
		t.Fatalf("notes = %v, want the run note and the caveat", doc["notes"])
	}
	var codes []string
	for _, n := range notes {
		m, _ := n.(map[string]any)
		s, _ := m["code"].(string)
		codes = append(codes, s)
	}
	if !slices.Contains(codes, string(noteDoctorCaveat)) || !slices.Contains(codes, string(noteWebSources)) {
		t.Errorf("notes codes = %v, want both", codes)
	}

	// A clean report has no caveat, so the key stays absent.
	out.Reset()
	clean := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{json: true}, notes: &noteCollector{}}
	if err := emitDoctorJSON(clean, &doctorReport{Healthy: true, Full: true, VideoID: "jNQXAC9IVRw", Bytes: 8 << 20}, nil); err != nil {
		t.Fatal(err)
	}
	doc = nil
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["notes"]; ok {
		t.Errorf("notes = %v, want the key omitted on a clean run", doc["notes"])
	}
}

// TestProbeSidecarsPing covers the health question doctor asks before it pays
// for a proof: it runs first, its entry carries what the daemon said, a loss
// the daemon confirmed makes the run unhealthy on that error, and a daemon
// with no /ping is not a sick one.
func TestProbeSidecarsPing(t *testing.T) {
	pingWith := func(h waxtap.SidecarHealth, err error) func(context.Context) (waxtap.SidecarHealth, error) {
		return func(context.Context) (waxtap.SidecarHealth, error) { return h, err }
	}

	t.Run("live tenant answers first", func(t *testing.T) {
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping:    pingWith(waxtap.SidecarHealth{OK: true, Probe: "tenant", Reason: "ok"}, nil),
			session: fakeSessionProvider{sess: potoken.Session{VisitorData: "vd"}},
		}, "dummyVideo0", time.Minute)
		if len(probes) != 2 || probes[0].Endpoint != "ping" || probes[1].Endpoint != "session" {
			t.Fatalf("probes = %+v, want the ping ahead of the session probe", probes)
		}
		p := probes[0]
		if !p.OK || p.Probe != "tenant" || p.Reason != "ok" || p.BrowserRelaunched || p.Error != nil {
			t.Errorf("ping = %+v, want ok with the daemon's scope and reason", p)
		}
	})

	// WaxSeal serves through a failed launch and keeps the ping at 200 under
	// the word a daemon between sessions answers, so the entry carries what
	// tells the two apart:
	// the count, the daemon's account of the last failure, and its wait.
	t.Run("no-session behind failed launches stays healthy and says so", func(t *testing.T) {
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping: pingWith(waxtap.SidecarHealth{Probe: "tenant", Reason: "no-session", Error: "youtube refused attestation", LaunchFailures: 3, RetryAfter: 41500 * time.Millisecond}, nil),
		}, "dummyVideo0", time.Minute)
		if len(probes) != 1 {
			t.Fatalf("probes = %+v, want the ping alone", probes)
		}
		p := probes[0]
		if !p.OK || p.Status != "healthy" || p.Error != nil {
			t.Errorf("ping = %+v, want the daemon's own verdict kept: healthy", p)
		}
		if p.LaunchFailures != 3 || p.ReasonDetail != "youtube refused attestation" || p.RetryAfterSeconds != 42 {
			t.Errorf("ping = %+v, want 3 failed launches, the daemon's account, and the wait rounded up to 42s", p)
		}
	})

	// YouTube refusing the sessions a daemon launched is a run of its own
	// beside the launch count. The ping stays healthy, and the entry carries
	// the count, the wait the run opened though no launch failed, and the
	// daemon's account of the refusal that retired its last session.
	t.Run("no-session behind refused sessions stays healthy and says so", func(t *testing.T) {
		const refusal = "no attested session: the last session was retired: YouTube refused this browser session's attestation"
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping: pingWith(waxtap.SidecarHealth{Probe: "tenant", Reason: "no-session", Error: refusal, AttestationRefusals: 4, RetryAfter: 14200 * time.Millisecond}, nil),
		}, "dummyVideo0", time.Minute)
		p := probes[0]
		if !p.OK || p.Status != "healthy" || p.Error != nil {
			t.Errorf("ping = %+v, want the daemon's own verdict kept: healthy", p)
		}
		if p.AttestationRefusals != 4 || p.RetryAfterSeconds != 15 || p.ReasonDetail != refusal {
			t.Errorf("ping = %+v, want 4 refused sessions, the wait rounded up to 15s, and the daemon's account", p)
		}
		if p.LaunchFailures != 0 {
			t.Errorf("ping = %+v, want no failed launch: every launch succeeded", p)
		}
	})

	// The refused run outlives its wait and stands beside a session launched
	// since, which has not passed its streaming proof.
	t.Run("a live session after refused sessions keeps the count", func(t *testing.T) {
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping: pingWith(waxtap.SidecarHealth{OK: true, Probe: "tenant", Reason: "ok", AttestationRefusals: 4}, nil),
		}, "dummyVideo0", time.Minute)
		if p := probes[0]; !p.OK || p.Status != "healthy" || p.AttestationRefusals != 4 || p.RetryAfterSeconds != 0 {
			t.Errorf("ping = %+v, want healthy with 4 refused sessions and no wait", p)
		}
	})

	// A session that answers the ping can still be refusing every video.
	t.Run("a live session that serves no video keeps the count", func(t *testing.T) {
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping: pingWith(waxtap.SidecarHealth{OK: true, Probe: "tenant", Reason: "ok", ContextFailures: 3}, nil),
		}, "dummyVideo0", time.Minute)
		if p := probes[0]; !p.OK || p.Status != "healthy" || p.ContextFailures != 3 {
			t.Errorf("ping = %+v, want healthy with 3 refused contexts", p)
		}
	})

	// A ping that failed on a tenant whose launches were already failing
	// states the probe's failure in the one account the body has. The entry
	// keeps the counts, takes the wait from the refusal so the line and the
	// run's error agree, and leaves the probe's account to the entry's error.
	t.Run("a failed ping behind failed launches", func(t *testing.T) {
		refusal := &waxtap.SidecarResponseError{Label: "sidecar health endpoint", Endpoint: "http://127.0.0.1:4416/ping",
			StatusCode: 503, Code: "probe-failed", Reason: "page crashed", RetryAfter: 120 * time.Second}
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping: pingWith(waxtap.SidecarHealth{Probe: "tenant", Reason: "probe-failed", Error: "page crashed", LaunchFailures: 2, AttestationRefusals: 1, RetryAfter: 120 * time.Second}, refusal),
		}, "dummyVideo0", time.Minute)
		p := probes[0]
		if p.OK || p.Status != "failed" || p.Error == nil {
			t.Fatalf("ping = %+v, want the failure it is", p)
		}
		if p.LaunchFailures != 2 || p.AttestationRefusals != 1 || p.ReasonDetail != "" {
			t.Errorf("ping = %+v, want both counts kept and no reasonDetail: the account is the probe's, in the error", p)
		}
		if sre, _ := errors.AsType[*waxtap.SidecarResponseError](firstSidecarProbeError(probes)); sre == nil || p.RetryAfterSeconds != ceilSeconds(sre.RetryAfter) || p.RetryAfterSeconds != 120 {
			t.Errorf("entry waits %ds and the run's error %v; want one wait, the refusal's", p.RetryAfterSeconds, sre)
		}
		// With no wait on the refusal the entry states none either, whatever
		// the health says: a line that printed one the error lacks would
		// disagree with the hint under it.
		bare := *refusal
		bare.RetryAfter = 0
		probes = probeSidecars(context.Background(), sidecarProviders{
			ping: pingWith(waxtap.SidecarHealth{Probe: "tenant", Reason: "probe-failed", Error: "page crashed", LaunchFailures: 2, RetryAfter: 120 * time.Second}, &bare),
		}, "dummyVideo0", time.Minute)
		if probes[0].RetryAfterSeconds != 0 {
			t.Errorf("entry waits %ds beside an error that states none", probes[0].RetryAfterSeconds)
		}
	})

	// The account rides whatever the reason: a daemon between sessions
	// answers no-session in its own words, and they name no launch.
	t.Run("a no-session between sessions keeps the daemon's words", func(t *testing.T) {
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping: pingWith(waxtap.SidecarHealth{Probe: "tenant", Reason: "no-session", Error: "no attested session"}, nil),
		}, "dummyVideo0", time.Minute)
		if p := probes[0]; p.ReasonDetail != "no attested session" || p.LaunchFailures != 0 || p.RetryAfterSeconds != 0 || p.BrowserIdle {
			t.Errorf("ping = %+v, want the daemon's words, no failed launch, no wait, and no idle browser", p)
		}
	})

	// A daemon whose browser the idle timeout closed is healthy, and its
	// entry says which no-session this is. The session probe after it still
	// runs: it is the request that wakes the daemon.
	t.Run("a daemon asleep stays healthy and says so", func(t *testing.T) {
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping:    pingWith(waxtap.SidecarHealth{Probe: "tenant", Reason: "no-session", Error: "no attested session", BrowserIdle: true}, nil),
			session: fakeSessionProvider{sess: potoken.Session{VisitorData: "vd"}},
		}, "dummyVideo0", time.Minute)
		if len(probes) != 2 || probes[1].Endpoint != "session" || !probes[1].OK {
			t.Fatalf("probes = %+v, want the session probe run after the ping", probes)
		}
		p := probes[0]
		if !p.OK || p.Status != "healthy" || p.Error != nil || !p.BrowserIdle {
			t.Errorf("ping = %+v, want healthy and browserIdle", p)
		}
		if p.LaunchFailures != 0 || p.ReasonDetail != "no attested session" {
			t.Errorf("ping = %+v, want no failed launch and the daemon's own words: nothing failed", p)
		}
		if !sidecarProbesHealthy(probes) {
			t.Error("a daemon asleep is the daemon's own 200 under strict; the run stays healthy")
		}
	})

	t.Run("benign window with a relaunch stays healthy", func(t *testing.T) {
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping: pingWith(waxtap.SidecarHealth{Probe: "tenant", Reason: "no-session", Error: "no attested session", BrowserRelaunched: true}, nil),
		}, "dummyVideo0", time.Minute)
		if len(probes) != 1 || !probes[0].OK || probes[0].Reason != "no-session" || !probes[0].BrowserRelaunched {
			t.Fatalf("probes = %+v, want an ok ping carrying no-session and the relaunch", probes)
		}
		if !sidecarProbesHealthy(probes) {
			t.Error("a benign window is the daemon's own 200 under strict; the run stays healthy")
		}
	})

	t.Run("an endpoint probe's failure names the run's error ahead of the ping's", func(t *testing.T) {
		loss := &waxtap.SidecarResponseError{Label: "sidecar health endpoint", Endpoint: "http://127.0.0.1:4416/ping?strict=true", StatusCode: 503, Code: "probe-failed"}
		refused := &waxtap.SidecarResponseError{Label: "session endpoint", Endpoint: "http://127.0.0.1:4416/session", StatusCode: 401, Code: "unauthorized"}
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping:    pingWith(waxtap.SidecarHealth{Reason: "probe-failed"}, loss),
			session: fakeSessionProvider{err: refused},
		}, "dummyVideo0", time.Minute)
		if len(probes) != 2 || probes[0].OK || probes[1].OK {
			t.Fatalf("probes = %+v, want both failed", probes)
		}
		// The session endpoint is what a download hits, so its refusal, and
		// its exit code, is the run's; the ping line above already shows the
		// ping's own.
		if err := firstSidecarProbeError(probes); err != refused {
			t.Errorf("firstSidecarProbeError = %v, want the session probe's refusal ahead of the ping's", err)
		}
	})

	t.Run("confirmed loss fails the run on its error", func(t *testing.T) {
		loss := &waxtap.SidecarResponseError{Label: "sidecar health endpoint", Endpoint: "http://127.0.0.1:4416/ping?strict=true", StatusCode: 503, Code: "probe-failed", Reason: "no browser answers and none could be launched"}
		probes := probeSidecars(context.Background(), sidecarProviders{
			ping:    pingWith(waxtap.SidecarHealth{Probe: "daemon", Reason: "probe-failed", Error: "no browser answers and none could be launched"}, loss),
			session: fakeSessionProvider{sess: potoken.Session{VisitorData: "vd"}},
		}, "dummyVideo0", time.Minute)
		if len(probes) != 2 {
			t.Fatalf("probes = %+v, want the ping and the session probe", probes)
		}
		p := probes[0]
		if p.OK || p.StatusCode != 503 || p.Code != "probe-failed" || p.Probe != "daemon" || p.Reason != "probe-failed" || p.Error == nil || p.Error.Code != "network" {
			t.Errorf("ping = %+v, want the 503 with its reason and a network-class error", p)
		}
		if sidecarProbesHealthy(probes) {
			t.Error("a loss the daemon confirmed must make the run unhealthy")
		}
		if err := firstSidecarProbeError(probes); err != loss {
			t.Errorf("firstSidecarProbeError = %v, want the ping's refusal, which decides the exit code", err)
		}
	})

	t.Run("no /ping is not a failure", func(t *testing.T) {
		// Every answer that says "no such route here", with a wait a proxy
		// might tack on, which a route that does not exist cannot mean.
		for _, status := range []int{404, 405, 410, 501} {
			missing := &waxtap.SidecarResponseError{Label: "sidecar health endpoint", Endpoint: "http://127.0.0.1:4416/ping?strict=true", StatusCode: status, Code: "not-found", RetryAfter: 5 * time.Second}
			probes := probeSidecars(context.Background(), sidecarProviders{
				ping:    pingWith(waxtap.SidecarHealth{}, missing),
				pingVia: "po-token",
				token:   &fakeTokenProvider{tok: "tok"},
			}, "dummyVideo0", time.Minute)
			if len(probes) != 2 {
				t.Fatalf("probes = %+v, want the ping and the token probe", probes)
			}
			p := probes[0]
			if !p.OK || p.StatusCode != status || p.Error != nil || p.err != nil || p.RetryAfterSeconds != 0 {
				t.Errorf("HTTP %d: ping = %+v, want it recorded ok with the status, no error, and no wait: the daemon offers no /ping, and the token probe asks what it does offer", status, p)
			}
			if p.Via != "po-token" {
				t.Errorf("ping via = %q, want the sidecar whose URL it was derived from", p.Via)
			}
			if !sidecarProbesHealthy(probes) || firstSidecarProbeError(probes) != nil {
				t.Errorf("HTTP %d: a daemon without /ping must not fail the run", status)
			}
		}
	})

	t.Run("a 403 on /ping is still a failure", func(t *testing.T) {
		walled := &waxtap.SidecarResponseError{Label: "sidecar health endpoint", Endpoint: "http://127.0.0.1:4416/ping?strict=true", StatusCode: 403, Code: "forbidden"}
		probes := probeSidecars(context.Background(), sidecarProviders{ping: pingWith(waxtap.SidecarHealth{}, walled)}, "dummyVideo0", time.Minute)
		if len(probes) != 1 || probes[0].OK {
			t.Fatalf("probes = %+v, want a failure: a 403 can mean a wrong key, which only the ping said cheaply", probes)
		}
	})

	t.Run("unreachable daemon fails the run", func(t *testing.T) {
		down := &waxtap.SidecarError{Label: "sidecar health endpoint", Endpoint: "http://127.0.0.1:4416/ping?strict=true", Err: errors.New("connection refused")}
		probes := probeSidecars(context.Background(), sidecarProviders{ping: pingWith(waxtap.SidecarHealth{}, down)}, "dummyVideo0", time.Minute)
		if len(probes) != 1 || probes[0].OK || probes[0].Error == nil || probes[0].Error.Code != "network" {
			t.Fatalf("probes = %+v, want one network-class failure", probes)
		}
	})
}

// The ping runs without the handoff deadline the three probes share. It
// neither retries nor sleeps, so the library's own request bound, sized for
// WaxSeal's probe worst case, covers the whole call, where the 60 s handoff
// budget would cut a wedged daemon's answer short and lose the verdict.
func TestProbeSidecarsPingOutlivesTheHandoffBudget(t *testing.T) {
	var pingBounded, sessionBounded bool
	probes := probeSidecars(context.Background(), sidecarProviders{
		ping: func(ctx context.Context) (waxtap.SidecarHealth, error) {
			_, pingBounded = ctx.Deadline()
			return waxtap.SidecarHealth{OK: true, Probe: "tenant", Reason: "ok"}, nil
		},
		session: deadlineSessionProvider{bounded: &sessionBounded},
	}, "dummyVideo0", 20*time.Millisecond)
	if len(probes) != 2 || !probes[0].OK || !probes[1].OK {
		t.Fatalf("probes = %+v, want both ok", probes)
	}
	if pingBounded {
		t.Error("the ping ran under the handoff deadline, which cuts WaxSeal's worst-case probe short")
	}
	if !sessionBounded {
		t.Error("the session probe must keep the handoff deadline")
	}
}

// deadlineSessionProvider records whether its context carried a deadline.
type deadlineSessionProvider struct{ bounded *bool }

func (d deadlineSessionProvider) ProvideSession(ctx context.Context) (potoken.Session, error) {
	_, *d.bounded = ctx.Deadline()
	return potoken.Session{VisitorData: "vd"}, nil
}

// TestDoctorHumanPingLines pins the one line each ping outcome renders as.
func TestDoctorHumanPingLines(t *testing.T) {
	cases := []struct {
		name  string
		probe doctorSidecarProbe
		want  string
	}{
		{"tenant ok", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "ok"}, "sidecar:  ping ok (12 ms, tenant ok)"},
		{"daemon scope", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 9, Probe: "daemon", Reason: "ok"}, "sidecar:  ping ok (9 ms, daemon ok)"},
		{"benign with a relaunch", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 2300, Probe: "tenant", Reason: "no-session", BrowserRelaunched: true}, "sidecar:  ping ok (2.3 s, tenant no-session, browser relaunched)"},
		{"older daemon without a probe scope", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Reason: "busy"}, "sidecar:  ping ok (12 ms, reason busy)"},
		// The launches that failed sit beside the reason they explain; the
		// daemon's account and the wait are the caveat note's.
		{"no-session behind one failed launch", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "no-session", LaunchFailures: 1, ReasonDetail: "E", RetryAfterSeconds: 15}, "sidecar:  ping ok (12 ms, tenant no-session, 1 launch failed)"},
		{"no-session behind failed launches, keyed", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "no-session", LaunchFailures: 4, Keyed: true}, "sidecar:  ping ok (12 ms, tenant no-session, 4 launches failed, keyed)"},
		// A closed browser explains the reason like a failed launch does, so
		// it sits beside it, and after the launch that came first.
		{"asleep", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 4, Probe: "tenant", Reason: "no-session", BrowserIdle: true}, "sidecar:  ping ok (4 ms, tenant no-session, browser idle)"},
		{"asleep at daemon scope", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 4, Probe: "daemon", Reason: "no-session", BrowserIdle: true, Keyed: true}, "sidecar:  ping ok (4 ms, daemon no-session, browser idle, keyed)"},
		{"asleep behind a failed launch", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 4, Probe: "tenant", Reason: "no-session", LaunchFailures: 1, ReasonDetail: "E", BrowserIdle: true}, "sidecar:  ping ok (4 ms, tenant no-session, 1 launch failed, browser idle)"},
		// Refused sessions explain the reason too, after the launches, in the
		// order WaxSeal's own ping prints the two counts. Beside an ok they say
		// the session has not passed its proof; the wait is the note's.
		{"no-session behind refused sessions", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "no-session", AttestationRefusals: 4, RetryAfterSeconds: 15}, "sidecar:  ping ok (12 ms, tenant no-session, 4 sessions refused)"},
		{"a live session after one refused", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "ok", AttestationRefusals: 1}, "sidecar:  ping ok (12 ms, tenant ok, 1 session refused)"},
		{"asleep behind both runs", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 4, Probe: "tenant", Reason: "no-session", LaunchFailures: 1, AttestationRefusals: 4, BrowserIdle: true}, "sidecar:  ping ok (4 ms, tenant no-session, 1 launch failed, 4 sessions refused, browser idle)"},
		// Refused videos follow the refused sessions, as WaxSeal's ping has them.
		{"a live session that refused a video", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "ok", ContextFailures: 1}, "sidecar:  ping ok (12 ms, tenant ok, 1 context refused)"},
		{"refused sessions and videos", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "ok", AttestationRefusals: 1, ContextFailures: 4}, "sidecar:  ping ok (12 ms, tenant ok, 1 session refused, 4 contexts refused)"},
		{"answered without a health body", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 3}, "sidecar:  ping ok (3 ms)"},
		{"probe scope without a reason word", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant"}, "sidecar:  ping ok (12 ms, tenant probe)"},
		{"not offered", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 2, StatusCode: 404, Code: "not-found"}, "sidecar:  ping not offered (HTTP 404, 2 ms)"},
		{"not offered as a method", doctorSidecarProbe{Endpoint: "ping", OK: true, LatencyMs: 2, StatusCode: 405}, "sidecar:  ping not offered (HTTP 405, 2 ms)"},
		// A verdict probe keeps its own line whatever status it carries.
		{"verdict", doctorSidecarProbe{Endpoint: "player-context", OK: true, LatencyMs: 5, StatusCode: 422, Code: "video-unavailable", Verdict: "video-unavailable"}, "sidecar:  player-context ok (5 ms, reported video-unavailable for the probed video)"},
		{"confirmed loss", doctorSidecarProbe{Endpoint: "ping", LatencyMs: 40000, StatusCode: 503, Code: "probe-failed", Probe: "tenant", Reason: "probe-failed",
			Error: &errorJSON{Code: "network", Message: "sidecar health endpoint at http://127.0.0.1:4416/ping returned HTTP 503 (probe-failed): no browser answers and none could be launched"}},
			"sidecar:  ping FAILED: sidecar health endpoint at http://127.0.0.1:4416/ping returned HTTP 503 (probe-failed): no browser answers and none could be launched (tenant probe)"},
		// What the daemon checked and whether it relaunched the browser matter
		// most on a failure, and go after the message, ahead of a stated wait.
		{"confirmed loss after a relaunch, with a wait", doctorSidecarProbe{Endpoint: "ping", LatencyMs: 40000, StatusCode: 503, Code: "probe-failed", Probe: "daemon", Reason: "probe-failed", BrowserRelaunched: true, RetryAfterSeconds: 5,
			Error: &errorJSON{Code: "network", Message: "M"}},
			"sidecar:  ping FAILED: M (daemon probe, browser relaunched); retry in 5s"},
		// A failed ping still says how many launches had failed before it.
		{"confirmed loss behind failed launches", doctorSidecarProbe{Endpoint: "ping", LatencyMs: 40000, StatusCode: 503, Code: "probe-failed", Probe: "tenant", Reason: "probe-failed", LaunchFailures: 2, BrowserRelaunched: true, RetryAfterSeconds: 120,
			Error: &errorJSON{Code: "network", Message: "M"}},
			"sidecar:  ping FAILED: M (tenant probe, 2 launches failed, browser relaunched); retry in 120s"},
		// A probe can confirm a tenant's loss and then find the browser
		// closed for idleness. Rare, and the line still says none is running.
		{"confirmed loss beside a closed browser", doctorSidecarProbe{Endpoint: "ping", LatencyMs: 9000, StatusCode: 503, Code: "probe-failed", Probe: "tenant", Reason: "probe-failed", BrowserIdle: true,
			Error: &errorJSON{Code: "network", Message: "M"}},
			"sidecar:  ping FAILED: M (tenant probe, browser idle)"},
		{"confirmed loss behind refused sessions", doctorSidecarProbe{Endpoint: "ping", LatencyMs: 9000, StatusCode: 503, Code: "probe-failed", Probe: "tenant", Reason: "probe-failed", AttestationRefusals: 2,
			Error: &errorJSON{Code: "network", Message: "M"}},
			"sidecar:  ping FAILED: M (tenant probe, 2 sessions refused)"},
		{"unreachable, nothing decoded", doctorSidecarProbe{Endpoint: "ping", LatencyMs: 3, Error: &errorJSON{Code: "network", Message: "M"}}, "sidecar:  ping FAILED: M"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{}}
			renderSidecarProbes(env, []doctorSidecarProbe{tc.probe})
			if got := strings.TrimSuffix(out.String(), "\n"); got != tc.want {
				t.Errorf("line = %q\nwant   %q", got, tc.want)
			}
		})
	}
}

// The ping's entry carries the daemon's words under their own keys, and only
// when the daemon said them, so the other probes' entries are unchanged.
func TestDoctorJSONPingEntry(t *testing.T) {
	decode := func(rep *doctorReport) []any {
		t.Helper()
		var out bytes.Buffer
		env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{json: true}}
		if err := emitDoctorJSON(env, rep, nil); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(out.Bytes(), &m); err != nil {
			t.Fatalf("decode %q: %v", out.String(), err)
		}
		arr, _ := m["sidecars"].([]any)
		return arr
	}
	arr := decode(&doctorReport{Healthy: true, Sidecars: []doctorSidecarProbe{
		{Endpoint: "ping", OK: true, LatencyMs: 12, Via: "session", Probe: "tenant", Reason: "no-session", BrowserRelaunched: true, Keyed: true},
		{Endpoint: "ping", OK: true, LatencyMs: 3},
		{Endpoint: "session", OK: true, LatencyMs: 300},
	}})
	if len(arr) != 3 {
		t.Fatalf("sidecars = %v, want three entries", arr)
	}
	first, _ := arr[0].(map[string]any)
	if first["via"] != "session" || first["probe"] != "tenant" || first["reason"] != "no-session" || first["browserRelaunched"] != true || first["keyed"] != true {
		t.Errorf("sidecars[0] = %v, want via, probe, reason, browserRelaunched, and keyed", first)
	}
	// The launch fields ride under their own keys, and only on a ping that
	// reported failed launches.
	if _, ok := first["launchFailures"]; ok {
		t.Errorf("sidecars[0] = %v, want no launchFailures from a daemon that reported none", first)
	}
	refused := decode(&doctorReport{Healthy: true, Sidecars: []doctorSidecarProbe{
		{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "no-session", LaunchFailures: 3, ReasonDetail: "youtube refused attestation", RetryAfterSeconds: 42},
	}})
	if entry, _ := refused[0].(map[string]any); entry["launchFailures"] != float64(3) || entry["reasonDetail"] != "youtube refused attestation" || entry["retryAfterSeconds"] != float64(42) {
		t.Errorf("sidecars[0] = %v, want launchFailures, reasonDetail, and retryAfterSeconds", entry)
	}
	// So does the refused run, and only from a daemon that reported one.
	if _, ok := first["attestationRefusals"]; ok {
		t.Errorf("sidecars[0] = %v, want no attestationRefusals from a daemon that reported none", first)
	}
	refusedRun := decode(&doctorReport{Healthy: true, Sidecars: []doctorSidecarProbe{
		{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "no-session", ReasonDetail: "no attested session: the last session was retired: YouTube refused this browser session's attestation", AttestationRefusals: 4, RetryAfterSeconds: 15},
	}})
	if entry, _ := refusedRun[0].(map[string]any); entry["attestationRefusals"] != float64(4) || entry["retryAfterSeconds"] != float64(15) || entry["reasonDetail"] != "no attested session: the last session was retired: YouTube refused this browser session's attestation" {
		t.Errorf("sidecars[0] = %v, want attestationRefusals, retryAfterSeconds, and reasonDetail", entry)
	}
	// So do the refused videos.
	if _, ok := first["contextFailures"]; ok {
		t.Errorf("sidecars[0] = %v, want no contextFailures from a daemon that reported none", first)
	}
	noVideo := decode(&doctorReport{Healthy: true, Sidecars: []doctorSidecarProbe{{Endpoint: "ping", OK: true, LatencyMs: 12, Probe: "tenant", Reason: "ok", ContextFailures: 3}}})
	if entry, _ := noVideo[0].(map[string]any); entry["contextFailures"] != float64(3) {
		t.Errorf("sidecars[0] = %v, want contextFailures", entry)
	}
	// So does the closed browser, and only from a daemon that is asleep.
	if _, ok := first["browserIdle"]; ok {
		t.Errorf("sidecars[0] = %v, want no browserIdle from a daemon whose browser runs", first)
	}
	// This entry comes from the probe itself, so the status beside the flag
	// is the one pingStatus gives a daemon asleep, not one written here.
	asleep := decode(&doctorReport{Healthy: true, Sidecars: probeSidecars(context.Background(), sidecarProviders{
		ping: func(context.Context) (waxtap.SidecarHealth, error) {
			return waxtap.SidecarHealth{Probe: "tenant", Reason: "no-session", Error: "no attested session", BrowserIdle: true}, nil
		},
	}, "dummyVideo0", time.Minute)})
	if len(asleep) != 1 {
		t.Fatalf("sidecars = %v, want the ping alone", asleep)
	}
	if entry, _ := asleep[0].(map[string]any); entry["browserIdle"] != true || entry["reason"] != "no-session" || entry["reasonDetail"] != "no attested session" || entry["status"] != "healthy" || entry["ok"] != true {
		t.Errorf("sidecars[0] = %v, want browserIdle and the daemon's words beside a healthy no-session", entry)
	}
	for i := 1; i < 3; i++ {
		entry, _ := arr[i].(map[string]any)
		for _, key := range []string{"via", "probe", "reason", "reasonDetail", "browserRelaunched", "browserIdle", "keyed", "launchFailures", "attestationRefusals", "contextFailures"} {
			if _, ok := entry[key]; ok {
				t.Errorf("sidecars[%d] = %v, want %q omitted when the daemon said nothing", i, entry, key)
			}
		}
	}
}

// The ping's verdict is one word, so a consumer reads it instead of deriving
// it from ok, statusCode, and the health fields.
func TestDoctorPingStatus(t *testing.T) {
	cases := []struct {
		name  string
		probe doctorSidecarProbe
		want  string
	}{
		{"health body", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "ok"}, "healthy"},
		{"benign window", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "busy"}, "healthy"},
		{"asleep", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "daemon", Reason: "no-session", BrowserIdle: true}, "healthy"},
		{"no health body", doctorSidecarProbe{Endpoint: "ping", OK: true}, "answered"},
		{"missing route", doctorSidecarProbe{Endpoint: "ping", OK: true, StatusCode: 404}, "not-offered"},
		{"failed", doctorSidecarProbe{Endpoint: "ping", Probe: "tenant", Reason: "probe-failed"}, "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pingStatus(tc.probe); got != tc.want {
				t.Errorf("pingStatus = %q, want %q", got, tc.want)
			}
		})
	}
	// Only the ping carries one: an endpoint probe's entry is unchanged.
	var out bytes.Buffer
	env := &appEnv{out: &out, errOut: io.Discard, cfg: &appConfig{json: true}}
	if err := emitDoctorJSON(env, &doctorReport{Healthy: true, Sidecars: []doctorSidecarProbe{
		{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "ok", Status: "healthy"},
		{Endpoint: "session", OK: true},
	}}, nil); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	arr, _ := m["sidecars"].([]any)
	if first, _ := arr[0].(map[string]any); first["status"] != "healthy" {
		t.Errorf("ping status = %v, want healthy", arr[0])
	}
	if second, _ := arr[1].(map[string]any); second["status"] != nil {
		t.Errorf("session entry = %v, want no status", arr[1])
	}
}

// The run's --api-key and the daemon's own keying are reported when they
// disagree, in either direction, and a daemon that said nothing about its
// keying produces neither caveat.
func TestDoctorKeyingCaveats(t *testing.T) {
	cases := []struct {
		name   string
		apiKey string
		probe  doctorSidecarProbe
		want   string
	}{
		{"keyed daemon, no key", "", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "daemon", Keyed: true}, "no --api-key was given"},
		{"keyless daemon, a key", "bogus", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant"}, "not checked"},
		{"keyed daemon with a key", "k", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Keyed: true}, ""},
		{"no health body", "k", doctorSidecarProbe{Endpoint: "ping", OK: true}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errOut bytes.Buffer
			env := &appEnv{out: io.Discard, errOut: &errOut, cfg: &appConfig{apiKey: tc.apiKey}, notes: &noteCollector{}}
			noteSidecarKeying(env, []doctorSidecarProbe{tc.probe})
			notes := env.notesJSON()
			if tc.want == "" {
				if len(notes) != 0 {
					t.Fatalf("notes = %v, want none", notes)
				}
				return
			}
			if len(notes) != 1 || notes[0].Code != string(noteDoctorCaveat) || !strings.Contains(notes[0].Detail, tc.want) {
				t.Fatalf("notes = %v, want one doctor-caveat containing %q", notes, tc.want)
			}
		})
	}
}

// A context with no po_token streams with a token from --potoken-url, which a
// WaxSeal that sends none mints itself and YouTube caps on long videos. The
// short check video cannot show that, so doctor says it.
func TestDoctorStreamTokenCaveat(t *testing.T) {
	const want = "the player context carried no po_token; WaxSeal 1.6.1 and earlier send none, and their stream tokens get long WEB streams capped at the one-minute preview, so update it"
	for _, tc := range []struct {
		name string
		pc   fakeContextProvider
		want string
	}{
		{"context without po_token", fakeContextProvider{}, want},
		{"context with po_token", fakeContextProvider{pc: potoken.PlayerContext{POToken: "Q1RYVE9L"}}, ""},
		// A refusal is its own failure line; it says nothing about the token.
		{"refused context", fakeContextProvider{err: &waxtap.SidecarResponseError{StatusCode: 502, Code: "player-context-failed"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes := probeSidecars(context.Background(), sidecarProviders{context: tc.pc}, "dummyVideo0", time.Minute)
			env := &appEnv{out: io.Discard, errOut: io.Discard, cfg: &appConfig{}, notes: &noteCollector{}}
			noteSidecarStreamToken(env, probes)
			notes := env.notesJSON()
			if tc.want == "" {
				if len(notes) != 0 {
					t.Fatalf("notes = %v, want none", notes)
				}
				return
			}
			if len(notes) != 1 || notes[0].Code != string(noteDoctorCaveat) || notes[0].Detail != tc.want {
				t.Fatalf("notes = %v, want one doctor-caveat reading %q", notes, tc.want)
			}
		})
	}
}

// A healthy ping that says no-session reads as a daemon between sessions.
// When the daemon reported failed launches behind it, a caveat says what the
// line cannot: that it has no session because it could not get one, in its
// own account, and how long it refuses before it tries again. A daemon asleep
// earns none: nothing failed, and the line already says the browser is idle.
func TestDoctorLaunchFailureCaveat(t *testing.T) {
	cases := []struct {
		name  string
		probe doctorSidecarProbe
		want  string // "" for no note
	}{
		{"one failed launch inside its cool-down",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", LaunchFailures: 1, ReasonDetail: "youtube refused attestation", RetryAfterSeconds: 15},
			"the daemon's last launch failed, and it refuses requests for another 15s before launching again: youtube refused attestation"},
		{"several, with the cool-down over",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", LaunchFailures: 4, ReasonDetail: "E"},
			"the daemon's last 4 launches failed: E"},
		{"a count with no account",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", LaunchFailures: 2},
			"the daemon's last 2 launches failed"},
		// The daemon's words ride every no-session; only a count earns a note.
		{"a no-session between sessions", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", ReasonDetail: "no attested session"}, ""},
		{"a daemon asleep", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", ReasonDetail: "no attested session", BrowserIdle: true}, ""},
		// Asleep changes nothing about a launch that failed before it.
		{"asleep behind a failed launch",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", LaunchFailures: 1, ReasonDetail: "E", BrowserIdle: true},
			"the daemon's last launch failed: E"},
		{"a live session", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "ok"}, ""},
		// A failed ping already prints its own failure.
		{"a confirmed loss", doctorSidecarProbe{Endpoint: "ping", Probe: "tenant", Reason: "probe-failed", LaunchFailures: 2}, ""},
		{"an endpoint probe", doctorSidecarProbe{Endpoint: "session", OK: true, LaunchFailures: 2}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &appEnv{out: io.Discard, errOut: io.Discard, cfg: &appConfig{}, notes: &noteCollector{}}
			noteSidecarLaunchFailures(env, []doctorSidecarProbe{tc.probe})
			notes := env.notesJSON()
			if tc.want == "" {
				if len(notes) != 0 {
					t.Fatalf("notes = %v, want none", notes)
				}
				return
			}
			if len(notes) != 1 || notes[0].Code != string(noteDoctorCaveat) || notes[0].Detail != tc.want {
				t.Fatalf("notes = %v, want one doctor-caveat reading %q", notes, tc.want)
			}
		})
	}
}

// A ping that counts sessions YouTube refused stays healthy, an ok beside a
// session launched since included, so a caveat says what the line cannot: that
// YouTube refused them, how long the daemon refuses before it launches again
// or that the current session has not passed its proof, and what to check.
// The count already says what failed, so the daemon's account stays in
// reasonDetail, where a launch's is quoted because only it says where a
// launch failed. Beside failed launches the launch caveat states the wait,
// which is the longer of the two runs', so this one does not repeat it.
func TestDoctorRefusalCaveat(t *testing.T) {
	const check = "; check the daemon's timezone against its IP's location"
	cases := []struct {
		name  string
		probe doctorSidecarProbe
		want  []string
	}{
		{"inside the wait",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", ReasonDetail: "no attested session: the last session was retired: YouTube refused this browser session's attestation", AttestationRefusals: 4, RetryAfterSeconds: 15},
			[]string{"YouTube refused 4 of the daemon's sessions in a row, and it refuses requests for another 15s before launching again" + check}},
		{"after the wait",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", AttestationRefusals: 4},
			[]string{"YouTube refused 4 of the daemon's sessions in a row" + check}},
		{"beside a session launched since",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "ok", AttestationRefusals: 4},
			[]string{"YouTube refused 4 of the daemon's sessions in a row, and the current one has not passed its streaming proof yet" + check}},
		{"beside a session a request holds",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "busy", ReasonDetail: "the page is held by a request", AttestationRefusals: 1},
			[]string{"YouTube refused one of the daemon's sessions, and the current one has not passed its streaming proof yet" + check}},
		{"asleep after the wait",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", ReasonDetail: "no attested session", AttestationRefusals: 1, BrowserIdle: true},
			[]string{"YouTube refused one of the daemon's sessions" + check}},
		{"behind a failed launch",
			doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", LaunchFailures: 1, ReasonDetail: "E", AttestationRefusals: 4, RetryAfterSeconds: 30},
			[]string{"the daemon's last launch failed, and it refuses requests for another 30s before launching again: E", "YouTube refused 4 of the daemon's sessions in a row" + check}},
		{"none refused", doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "ok"}, nil},
		// A failed ping already prints its own failure.
		{"a confirmed loss", doctorSidecarProbe{Endpoint: "ping", Probe: "tenant", Reason: "probe-failed", AttestationRefusals: 2}, nil},
		{"an endpoint probe", doctorSidecarProbe{Endpoint: "session", OK: true, AttestationRefusals: 2}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &appEnv{out: io.Discard, errOut: io.Discard, cfg: &appConfig{}, notes: &noteCollector{}}
			noteSidecarLaunchFailures(env, []doctorSidecarProbe{tc.probe})
			noteSidecarRefusals(env, []doctorSidecarProbe{tc.probe})
			var got []string
			for _, n := range env.notesJSON() {
				if n.Code != string(noteDoctorCaveat) {
					t.Errorf("note %v, want a doctor-caveat", n)
				}
				got = append(got, n.Detail)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("notes = %q\nwant    %q", got, tc.want)
			}
		})
	}
}

// The launch and refusal notes explain why the daemon had no session it could
// serve when pinged. WaxSeal serves a session or a context only from a session
// that passed its streaming proof, which ends both runs, so an endpoint probe
// that got one shows the daemon recovered during the check, and neither note is
// printed; the ping line keeps the counts it saw. A token proves nothing, since
// minting runs no proof and a cached one needs no session, and neither does a
// relayed verdict, which the daemon can answer from its negative cache.
func TestDoctorSessionNotesYieldToAProvedSession(t *testing.T) {
	stuck := doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "no-session", ReasonDetail: "E", LaunchFailures: 1, AttestationRefusals: 4, RetryAfterSeconds: 15}
	unproven := doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "ok", AttestationRefusals: 1}
	cases := []struct {
		name   string
		probes []doctorSidecarProbe
		notes  int
	}{
		{"the current session proves", []doctorSidecarProbe{unproven, {Endpoint: "player-context", OK: true}}, 0},
		{"a context after the wait", []doctorSidecarProbe{stuck, {Endpoint: "player-context", OK: true}}, 0},
		{"a session after the wait", []doctorSidecarProbe{stuck, {Endpoint: "session", OK: true}}, 0},
		{"a token", []doctorSidecarProbe{stuck, {Endpoint: "po-token", OK: true}}, 2},
		{"a relayed verdict", []doctorSidecarProbe{stuck, {Endpoint: "player-context", OK: true, StatusCode: 422, Verdict: "video-unavailable"}}, 2},
		{"a refused context", []doctorSidecarProbe{stuck, {Endpoint: "player-context", StatusCode: 502, Error: &errorJSON{Code: "network", Message: "M"}}}, 2},
		{"a refused context beside an unproven session", []doctorSidecarProbe{unproven, {Endpoint: "player-context", StatusCode: 502, Error: &errorJSON{Code: "network", Message: "M"}}}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &appEnv{out: io.Discard, errOut: io.Discard, cfg: &appConfig{}, notes: &noteCollector{}}
			noteSidecarLaunchFailures(env, tc.probes)
			noteSidecarRefusals(env, tc.probes)
			if notes := env.notesJSON(); len(notes) != tc.notes {
				t.Errorf("notes = %v, want %d", notes, tc.notes)
			}
		})
	}
}

// A daemon whose session answers the ping can still be refusing every video, so a
// caveat says how many requests in a row it refused. A context it then serves ends
// the run and the caveat with it. A session does not, and neither does a token,
// which its cache can hold, nor a verdict on the video.
func TestDoctorContextFailureCaveat(t *testing.T) {
	const tail = "; a session can answer the ping and still serve no video, so see the daemon's log if the count keeps growing"
	ping := func(n int) doctorSidecarProbe {
		return doctorSidecarProbe{Endpoint: "ping", OK: true, Probe: "tenant", Reason: "ok", ContextFailures: n}
	}
	// A daemon with no session, or none YouTube passed, serves no video for the
	// reason its own note gives.
	launches, refused := ping(3), ping(3)
	launches.Reason, launches.LaunchFailures = "no-session", 1
	refused.AttestationRefusals = 2
	cases := []struct {
		name   string
		probes []doctorSidecarProbe
		want   []string
	}{
		{"failed launches", []doctorSidecarProbe{launches, {Endpoint: "player-context", StatusCode: 502, Error: &errorJSON{Code: "network", Message: "M"}}}, nil},
		{"refused sessions", []doctorSidecarProbe{refused}, nil},
		{"failed launches, and a session since", []doctorSidecarProbe{launches, {Endpoint: "session", OK: true}}, []string{"the daemon refused its last 3 requests for a video's context or stream token" + tail}},
		{"one", []doctorSidecarProbe{ping(1)}, []string{"the daemon refused its last request for a video's context or stream token" + tail}},
		{"several", []doctorSidecarProbe{ping(3)}, []string{"the daemon refused its last 3 requests for a video's context or stream token" + tail}},
		{"none", []doctorSidecarProbe{ping(0)}, nil},
		{"a context served since", []doctorSidecarProbe{ping(3), {Endpoint: "player-context", OK: true}}, nil},
		{"a context refused since", []doctorSidecarProbe{ping(3), {Endpoint: "player-context", StatusCode: 502, Error: &errorJSON{Code: "network", Message: "M"}}}, []string{"the daemon refused its last 3 requests for a video's context or stream token" + tail}},
		{"a session and a token since", []doctorSidecarProbe{ping(3), {Endpoint: "session", OK: true}, {Endpoint: "po-token", OK: true}}, []string{"the daemon refused its last 3 requests for a video's context or stream token" + tail}},
		{"a verdict since", []doctorSidecarProbe{ping(3), {Endpoint: "player-context", OK: true, StatusCode: 422, Verdict: "video-unavailable"}}, []string{"the daemon refused its last 3 requests for a video's context or stream token" + tail}},
		{"a confirmed loss", []doctorSidecarProbe{{Endpoint: "ping", Probe: "tenant", Reason: "probe-failed", ContextFailures: 3}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &appEnv{out: io.Discard, errOut: io.Discard, cfg: &appConfig{}, notes: &noteCollector{}}
			noteSidecarContextFailures(env, tc.probes)
			var got []string
			for _, n := range env.notesJSON() {
				got = append(got, n.Detail)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("notes = %q\nwant    %q", got, tc.want)
			}
		})
	}
}
