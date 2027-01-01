package tests

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/potoken"
)

// What YouTube answers when it refuses the client that asked, not the video: a
// bot check, and the throttle on a session that has asked about too many.
const (
	botCheckJSON = `{"playabilityStatus": {"status": "LOGIN_REQUIRED", "reason": "Sign in to confirm you\u2019re not a bot"}}`
	throttleJSON = `{"playabilityStatus": {"status": "UNPLAYABLE", "reason": "Video unavailable"}}`
)

// refusedWorld is a client whose every /player request and watch page answer
// refusal, with a player context beside it, and counts what each was asked.
type refusedWorld struct {
	client          *waxtap.Client
	contexts, pages atomic.Int32
}

func newRefusedWorld(t *testing.T, refusal string, provide func() (potoken.PlayerContext, error)) *refusedWorld {
	t.Helper()
	w := &refusedWorld{}
	page := []byte("<html><script>var ytInitialPlayerResponse = " + refusal + ";</script></html>")
	c, err := waxtap.New(waxtap.Options{
		HTTPClient: &http.Client{Transport: roundTripFn(func(r *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/v1/player"):
				return resp(http.StatusOK, []byte(refusal)), nil
			case r.URL.Path == "/watch":
				w.pages.Add(1)
				return resp(http.StatusOK, page), nil
			}
			return resp(http.StatusNotFound, nil), nil
		})},
		Client:          "android_vr",
		POTokenProvider: fProvider{},
		PlayerContextProvider: potoken.PlayerContextProviderFunc(func(context.Context, string) (potoken.PlayerContext, error) {
			w.contexts.Add(1)
			return provide()
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.client = c
	return w
}

func servedContext() (potoken.PlayerContext, error) { return iosPlayerContext(), nil }

// A download streams through the configured player context whatever the client
// chain would have answered, so Info reads a video through it too once the
// chain has been refused.
func TestInfo_AsksThePlayerContextWhenTheClientsAreRefused(t *testing.T) {
	for name, refusal := range map[string]string{"bot check": botCheckJSON, "throttle": throttleJSON} {
		for _, noFallback := range []bool{false, true} {
			w := newRefusedWorld(t, refusal, servedContext)
			var opts []waxtap.ReadOption
			if noFallback {
				opts = append(opts, waxtap.WithNoFallback())
			}
			info, err := w.client.InfoResult(context.Background(), "dummyVideo0", waxtap.InfoResolved, opts...)
			if err != nil {
				t.Errorf("%s, noFallback %v: %v", name, noFallback, err)
				continue
			}
			if info.Client != "WEB_CONTEXT" || info.Video.Title != "Forced iOS via WEB context" || info.BestIndex != 0 {
				t.Errorf("%s, noFallback %v: client %q, title %q, best %d; want the context's video and its stream resolved",
					name, noFallback, info.Client, info.Video.Title, info.BestIndex)
			}
			if got := w.contexts.Load(); got != 1 {
				t.Errorf("%s, noFallback %v: contexts asked for = %d, want 1", name, noFallback, got)
			}
			if fetched := w.pages.Load() > 0; fetched == noFallback {
				t.Errorf("%s, noFallback %v: watch pages fetched = %d", name, noFallback, w.pages.Load())
			}
		}
	}
}

// A context costs the sidecar a page play, so it is not asked for a video the
// chain answered, nor for one YouTube refuses to everyone.
func TestInfo_LeavesThePlayerContextAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		player string
		want   error
	}{
		"answered": {sabrPlayerJSONFor("android"), nil},
		"removed":  {`{"playabilityStatus": {"status": "ERROR", "reason": "Video unavailable"}}`, waxtap.ErrVideoUnavailable},
		"private":  {`{"playabilityStatus": {"status": "LOGIN_REQUIRED", "reason": "This is a private video"}}`, waxtap.ErrVideoRestricted},
		"age":      {`{"playabilityStatus": {"status": "LOGIN_REQUIRED", "reason": "Sign in to confirm your age"}}`, waxtap.ErrAgeRestricted},
		"members":  {`{"playabilityStatus": {"status": "UNPLAYABLE", "reason": "Join this channel to get access to members-only content"}}`, waxtap.ErrMembersOnly},
	} {
		w := newRefusedWorld(t, tc.player, servedContext)
		_, err := w.client.Info(context.Background(), "dummyVideo0", waxtap.InfoBasic)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		if got := w.contexts.Load(); got != 0 {
			t.Errorf("%s: contexts asked for = %d, want none", name, got)
		}
	}
}

// When the context fails as well, the error is the one a download reports: the
// chain's, or under WithNoFallback the context's. Either way the sidecar's
// failure is in the message, and it is not asked again while it cools down.
func TestInfo_ReportsAFailedPlayerContext(t *testing.T) {
	down := errors.New("sidecar is down")
	for _, noFallback := range []bool{false, true} {
		w := newRefusedWorld(t, botCheckJSON, func() (potoken.PlayerContext, error) { return potoken.PlayerContext{}, down })
		var opts []waxtap.ReadOption
		if noFallback {
			opts = append(opts, waxtap.WithNoFallback())
		}
		_, err := w.client.Info(context.Background(), "dummyVideo0", waxtap.InfoBasic, opts...)
		if err == nil || !strings.Contains(err.Error(), down.Error()) {
			t.Errorf("noFallback %v: err = %v, want the sidecar's failure named", noFallback, err)
		}
		if chain := errors.Is(err, waxtap.ErrLoginRequired); chain == noFallback {
			t.Errorf("noFallback %v: err = %v, the chain's %v", noFallback, err, chain)
		}
		if _, err := w.client.Info(context.Background(), "dummyVideo1", waxtap.InfoBasic, opts...); !errors.Is(err, waxtap.ErrLoginRequired) {
			t.Errorf("noFallback %v: second err = %v, want the chain's", noFallback, err)
		}
		if got := w.contexts.Load(); got != 1 {
			t.Errorf("noFallback %v: contexts asked for = %d, want 1: the provider is cooling down", noFallback, got)
		}
	}
}

// A verdict the context relays says more of the video than a bot check does.
func TestInfo_PrefersThePlayerContextsVerdict(t *testing.T) {
	w := newRefusedWorld(t, botCheckJSON, func() (potoken.PlayerContext, error) {
		pc := iosPlayerContext()
		pc.IsLiveNow = true
		return pc, nil
	})
	if _, err := w.client.Info(context.Background(), "dummyVideo0", waxtap.InfoBasic); !errors.Is(err, waxtap.ErrLiveContent) {
		t.Errorf("err = %v, want the context's ErrLiveContent", err)
	}
}
