package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxtap/v3"
)

// The human summary says where each stream of a joined input starts, finely
// enough to cut by, and cuts a long recording's list short. An output of one
// stream has no join to speak of.
func TestSummaryListsWhereJoinedStreamsStart(t *testing.T) {
	line := func(starts ...time.Duration) string {
		t.Helper()
		res := &waxtap.Result{SourceKind: waxtap.SourceLocalFile, InputPath: "rip.ogg", OutputPath: "out.flac"}
		for _, s := range starts {
			res.JoinedStreams = append(res.JoinedStreams, waxtap.JoinedStream{Start: s})
		}
		var out bytes.Buffer
		renderResultHuman(&appEnv{out: &out, errOut: &out, cfg: &appConfig{}}, res)
		for l := range strings.SplitSeq(out.String(), "\n") {
			if rest, ok := strings.CutPrefix(l, "Joined:"); ok {
				return strings.TrimSpace(rest)
			}
		}
		return ""
	}
	const ms = time.Millisecond
	if got, want := line(0, 192480*ms+400*time.Microsecond, 3605*time.Second+999600*time.Microsecond), "3 streams, at 0:00, 3:12.480, 1:00:06"; got != want {
		t.Errorf("Joined: %q, want %q", got, want)
	}
	if got := line(0); got != "" {
		t.Errorf("an output of one stream says Joined: %q", got)
	}
	var many []time.Duration
	for i := range 50 {
		many = append(many, time.Duration(i)*time.Minute)
	}
	if got := line(many...); !strings.HasPrefix(got, "50 streams, at 0:00, 1:00, ") || !strings.HasSuffix(got, "7:00 and 42 more") {
		t.Errorf("Joined: %q, want the first eight and a count", got)
	}
}
