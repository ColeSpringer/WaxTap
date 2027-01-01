package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/internal/mediatest"
)

// runMain executes args the way main does: through the root command, then, for a
// terminal error, through report with the same writers. Commands that fail write
// their document from report rather than from their own RunE, so the --json
// contract can only be asserted through this seam.
func runMain(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	root := newRootCmd()
	root.SetArgs(args)
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	if err := root.Execute(); err != nil {
		code = report(&outBuf, &errBuf, args, outputFlags(root).json, normalizeExecuteError(err, args))
	}
	return outBuf.String(), errBuf.String(), code
}

// oneJSONDoc decodes stdout as exactly one JSON object, failing if a second
// document follows it.
func oneJSONDoc(t *testing.T, stdout string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("stdout is not a JSON object: %v\nstdout:\n%s", err, stdout)
	}
	if dec.More() {
		t.Fatalf("stdout carries more than one JSON document:\n%s", stdout)
	}
	return doc
}

// withArgs builds a fresh argument list, so a shared base slice cannot be aliased
// by two cases appending to it.
func withArgs(base []string, extra ...string) []string {
	out := make([]string, 0, len(base)+len(extra))
	return append(append(out, base...), extra...)
}

// TestJSONContractOneDocument pins the invariant behind F4, F5, and F6: every
// terminal outcome writes exactly one JSON document, and it writes it to stdout.
func TestJSONContractOneDocument(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.flac")
	synthAudio(t, in, "flac")

	for name, base := range map[string][]string{
		"transcode": {"transcode", in, "--format", "flac"},
		"normalize": {"normalize", in, "--format", "flac"},
		"cut":       {"cut", in, "--cut-range", "0-0.3", "--format", "flac"},
	} {
		t.Run(name, func(t *testing.T) {
			taken := filepath.Join(dir, name+"-taken.flac")
			if err := os.WriteFile(taken, []byte("present"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct {
				outcome  string
				args     []string
				wantCode int
			}{
				{"success", withArgs(base, "-o", filepath.Join(dir, name+"-ok.flac"), "--json"), 0},
				{"skip", withArgs(base, "-o", taken, "--collision", "skip", "--json"), 0},
				// Rejected inside RunE, after the flags parsed.
				{"usage error", withArgs(base, "-o", filepath.Join(dir, name+"-usage.flac"), "--itag", "0", "--json"), 2},
				// Rejected by the flag parser, which never reaches --json.
				{"flag-parse error", withArgs(base, "-o", filepath.Join(dir, name+"-parse.flac"), "--nope", "--json"), 2},
			} {
				t.Run(c.outcome, func(t *testing.T) {
					stdout, stderr, code := runMain(t, c.args...)
					if code != c.wantCode {
						t.Errorf("exit code = %d, want %d\nstderr:\n%s", code, c.wantCode, stderr)
					}
					oneJSONDoc(t, stdout)
					if strings.Contains(stderr, "schemaVersion") {
						t.Errorf("a JSON document reached stderr:\n%s", stderr)
					}
				})
			}
		})
	}
}

// TestSkipEmitsJSON: a run that wrote nothing because the output already existed
// is a terminal outcome and owes --json a document, the same as a write does.
func TestSkipEmitsJSON(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.flac")
	synthAudio(t, in, "flac")

	for name, base := range map[string][]string{
		"transcode": {"transcode", in, "--format", "flac"},
		"normalize": {"normalize", in, "--format", "flac"},
		"cut":       {"cut", in, "--cut-range", "0-0.3", "--format", "flac"},
	} {
		t.Run(name, func(t *testing.T) {
			taken := filepath.Join(dir, name+".flac")
			if err := os.WriteFile(taken, []byte("present"), 0o644); err != nil {
				t.Fatal(err)
			}
			stdout, _, code := runMain(t, withArgs(base, "-o", taken, "--collision", "skip", "--json")...)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0", code)
			}
			doc := oneJSONDoc(t, stdout)
			if doc["skipped"] != "exists" {
				t.Errorf(`skipped = %v, want "exists"`, doc["skipped"])
			}
			if doc["outputPath"] != displayPath(taken) {
				t.Errorf("outputPath = %v, want %q", doc["outputPath"], displayPath(taken))
			}
			if doc["schemaVersion"] != float64(schemaVersion) {
				t.Errorf("schemaVersion = %v, want %d", doc["schemaVersion"], schemaVersion)
			}
		})
	}

	// download shares the helper but keeps its existing pathless document: the
	// archive and collision skips it reports have no path to add.
	t.Run("download", func(t *testing.T) {
		taken := filepath.Join(dir, "dl.opus")
		if err := os.WriteFile(taken, []byte("present"), 0o644); err != nil {
			t.Fatal(err)
		}
		stdout, _, code := runMain(t, "download", "dummyVideo0", "-o", taken, "--collision", "skip", "--json")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		var want bytes.Buffer
		if err := writeJSON(&want, struct {
			SchemaVersion int    `json:"schemaVersion"`
			Skipped       string `json:"skipped"`
		}{schemaVersion, "exists"}); err != nil {
			t.Fatal(err)
		}
		if stdout != want.String() {
			t.Errorf("download skip document moved:\ngot:\n%s\nwant:\n%s", stdout, want.String())
		}
	})
}

// TestSkipQuietPrintsPath: --quiet promises the output path on stdout, and a skip
// leaves a usable file at that path, so `out=$(waxtap ... --quiet)` must not come
// back empty just because the file was already there.
func TestSkipQuietPrintsPath(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.flac")
	synthAudio(t, in, "flac")
	taken := filepath.Join(dir, "taken.flac")
	if err := os.WriteFile(taken, []byte("present"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runMain(t, "transcode", in, "--format", "flac", "-o", taken, "--collision", "skip", "--quiet")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", code, stderr)
	}
	if got := strings.TrimRight(stdout, "\n"); got != displayPath(taken) {
		t.Errorf("quiet stdout = %q, want the existing path %q", stdout, displayPath(taken))
	}
	if strings.Count(stdout, "\n") != 1 {
		t.Errorf("quiet stdout should be exactly one line, got %q", stdout)
	}
	if stderr != "" {
		t.Errorf("quiet stderr = %q, want nothing", stderr)
	}
}

// TestMeasureOnlyReportsNoOutputBytes: a measurement sinks to io.Discard, so the
// byte count it used to report belonged to a file it never wrote.
func TestMeasureOnlyReportsNoOutputBytes(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.flac")
	synthAudio(t, in, "flac")

	stdout, stderr, code := runMain(t, "normalize", in, "--measure-loudness", "--json")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", code, stderr)
	}
	doc := oneJSONDoc(t, stdout)
	if doc["outputBytes"] != float64(0) {
		t.Errorf("outputBytes = %v, want 0 (nothing was written)", doc["outputBytes"])
	}
	if _, ok := doc["outputPath"]; ok {
		t.Errorf("outputPath = %v, want the key omitted", doc["outputPath"])
	}
	if b, ok := doc["sourceBytes"].(float64); !ok || b <= 0 {
		t.Errorf("sourceBytes = %v, want the measured input's size", doc["sourceBytes"])
	}
}

func TestJSONRequested(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"info", "x", "--nope", "--json"}, true}, // parsing aborts at --nope
		{[]string{"--json", "info"}, true},
		{[]string{"info", "--", "--json"}, false}, // -- terminates flags
		{[]string{"info", "--json=false"}, false},
		{[]string{"info"}, false},
	} {
		if got := jsonRequested(c.args); got != c.want {
			t.Errorf("jsonRequested(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

// TestReportRendersJSONError: a flag the parser rejects aborts before --json is
// read, and the error still owes the contract a document on stdout.
func TestReportRendersJSONError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := report(&stdout, &stderr, []string{"info", "x", "--nope", "--json"}, false, unparsedFlagsError("unknown flag: --nope"))
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	doc := oneJSONDoc(t, stdout.String())
	errObj, ok := doc["error"].(map[string]any)
	if !ok {
		t.Fatalf("document has no error object:\n%s", stdout.String())
	}
	if errObj["code"] != "usage" {
		t.Errorf("error.code = %v, want \"usage\"", errObj["code"])
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing (the document went to stdout)", stderr.String())
	}
}

// TestReportIgnoresJSONAsAFlagValue: `--format --json` parses cleanly, with
// --json eaten as --format's value. The parsed flags are then the whole truth,
// and re-reading the args would turn a typo into a JSON document nobody asked
// for.
func TestReportIgnoresJSONAsAFlagValue(t *testing.T) {
	args := []string{"transcode", "nope.flac", "--format", "--json"}
	var stdout, stderr bytes.Buffer
	code := report(&stdout, &stderr, args, false, usagef("no such file and not a valid YouTube URL or ID: nope.flac"))
	if code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing: --json was a flag value, not a request", stdout.String())
	}
	if !strings.HasPrefix(stderr.String(), "waxtap: ") {
		t.Errorf("stderr = %q, want the human error line", stderr.String())
	}

	// An unknown command never reaches flag parsing either, so it keeps the probe.
	stdout.Reset()
	stderr.Reset()
	report(&stdout, &stderr, []string{"bogus", "--json"}, false, normalizeExecuteError(errors.New(`unknown command "bogus" for "waxtap"`), []string{"bogus", "--json"}))
	if stdout.Len() == 0 {
		t.Error("an unknown command with --json wrote no document; its flags were never parsed either")
	}
}

// Every document reports a failure the same way: {code, message}, from the one
// classifier the exit code also comes from. Before this, only the top-level
// envelope carried a code; a playlist item's error was a raw err.Error() string
// and a batch item's was friendlyError prose, so a consumer aggregating a run
// had to match text in two of the three shapes.
func TestErrorObjectsAreUniform(t *testing.T) {
	// The envelope, through the real seam a failing command uses.
	stdout, _, code := runMain(t, "info", "not a video id", "--json")
	if code == 0 {
		t.Fatal("a bad video ID succeeded")
	}
	doc := oneJSONDoc(t, stdout)
	envErr, ok := doc["error"].(map[string]any)
	if !ok {
		t.Fatalf("envelope error = %#v, want an object", doc["error"])
	}
	for _, k := range []string{"code", "message"} {
		if v, _ := envErr[k].(string); v == "" {
			t.Errorf("envelope error.%s is empty: %#v", k, envErr)
		}
	}

	// A batch item record, which now carries the same object.
	rec := itemRecord(batchOutcome{index: 0, input: "in.wav", output: "out.flac",
		status: statusError, err: waxtap.ErrNeedsPOToken}, false)
	if rec.Error == nil {
		t.Fatal("batch item carried no error object")
	}
	if rec.Error.Code != "needs-po-token" {
		t.Errorf("batch item error.code = %q, want the classifier's code", rec.Error.Code)
	}
	if rec.Error.Message == "" {
		t.Error("batch item error.message is empty")
	}
}

// A batch item that failed or never ran wrote nothing, so it must not name an
// output path. The human renderer has always left it out.
func TestFailedBatchItemsOmitOutput(t *testing.T) {
	for _, st := range []batchStatus{statusError, statusNotRun} {
		rec := itemRecord(batchOutcome{index: 0, input: "in.wav", output: "out.flac",
			status: st, err: errors.New("boom")}, false)
		if rec.Output != "" {
			t.Errorf("status %s named output %q, but nothing was written", st, rec.Output)
		}
	}
	ok := itemRecord(batchOutcome{index: 0, input: "in.wav", output: "out.flac", status: statusOK}, false)
	if ok.Output == "" {
		t.Error("a successful item lost its output path")
	}
}

// Batch summary counts are unconditional so a consumer never has to read an
// absent key as zero, and total lets a summary be checked without summing the
// other seven and hoping the set is complete.
func TestBatchSummaryCountsAreStable(t *testing.T) {
	var buf bytes.Buffer
	emitBatchSummaryJSON(&appEnv{out: &buf}, batchCounts{processed: 2, failed: 1})

	var doc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("summary is not JSON: %v (%s)", err, buf.String())
	}
	for _, k := range []string{"total", "processed", "copied", "unchanged", "skipped", "ignored", "failed", "notRun"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("summary omits %q; every count must be present, including the zeros", k)
		}
	}
	if got, _ := doc["total"].(float64); got != 3 {
		t.Errorf("total = %v, want 3 (2 processed + 1 failed)", got)
	}
}

// Notes used to live only in stderr prose, gated by --quiet, so --json --quiet
// (the combination a script actually uses) lost them entirely. They are now
// collected regardless of --quiet and carried as {code, detail}, the same shape
// warnings use, so a consumer matches a code instead of a sentence.
func TestNotesSurviveQuietAndCarryCodes(t *testing.T) {
	env := &appEnv{
		out: io.Discard, errOut: io.Discard,
		cfg: &appConfig{json: true, quiet: true}, notes: &noteCollector{},
	}
	env.note(noteContainerExtMismatch, "output path uses .%s", "mp3")

	got := env.notesJSON()
	if len(got) != 1 {
		t.Fatalf("notes = %+v, want one collected under --quiet", got)
	}
	if got[0].Code != "container-ext-mismatch" {
		t.Errorf("code = %q, want the stable kebab code", got[0].Code)
	}
	if got[0].Detail != "output path uses .mp3" {
		t.Errorf("detail = %q, want the formatted sentence with no note: prefix", got[0].Detail)
	}
}

// A note prints to stderr with its prefix when not quiet, and the prefix belongs
// to the helper so no call site can spell it differently.
func TestNotePrintsPrefixedLine(t *testing.T) {
	var errBuf bytes.Buffer
	env := &appEnv{out: io.Discard, errOut: &errBuf, cfg: &appConfig{}, notes: &noteCollector{}}
	env.note(noteConcurrencyClamped, "clamping to %d", 4)
	if got := errBuf.String(); got != "note: clamping to 4\n" {
		t.Errorf("stderr = %q, want a prefixed note line", got)
	}
}

// Playlist items are written from concurrent, out-of-order handlers, so a shared
// collector would attribute one item's note to whichever record was written
// next. Each item collects in its own scope, and draining it leaves nothing for
// the following item to inherit.
func TestScopedNotesDoNotLeakBetweenItems(t *testing.T) {
	run := &appEnv{out: io.Discard, errOut: io.Discard, cfg: &appConfig{}, notes: &noteCollector{}}

	first := run.withScopedNotes()
	first.note(noteUnalteredCopy, "item one")
	if got := first.notes.drain(); len(got) != 1 || got[0].Detail != "item one" {
		t.Fatalf("first item drained %+v, want its own note", got)
	}

	second := run.withScopedNotes()
	if got := second.notes.drain(); len(got) != 0 {
		t.Errorf("second item inherited %+v", got)
	}
	// The run scope stays clean: item notes belong to item records.
	if got := run.notesJSON(); len(got) != 0 {
		t.Errorf("run scope collected item notes: %+v", got)
	}
}

// Concurrent items must not race the collector. Run with -race.
func TestScopedNotesConcurrent(t *testing.T) {
	run := &appEnv{out: io.Discard, errOut: io.Discard, cfg: &appConfig{quiet: true}, notes: &noteCollector{}}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			item := run.withScopedNotes()
			item.note(noteUnalteredCopy, "item %d", i)
			run.note(noteKeptOutput, "run note %d", i)
			if got := item.notes.drain(); len(got) != 1 {
				t.Errorf("item %d drained %d notes, want 1", i, len(got))
			}
		})
	}
	wg.Wait()
	if got := run.notesJSON(); len(got) != 8 {
		t.Errorf("run collected %d notes, want 8", len(got))
	}
}

// An Opus source normalized under cap is delivered as a packet copy whose head
// carries the gain, so the document is a remux document: no re-encode, no
// output format, and the gain reported under loudness.
func TestOpusHeaderGainDocument(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.opus")
	synthAudio(t, in, "libopus")
	out := filepath.Join(dir, "out.opus")

	stdout, stderr, code := runMain(t, "normalize", in, "-o", out, "--json")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", code, stderr)
	}
	doc := oneJSONDoc(t, stdout)
	if doc["schemaVersion"] != float64(schemaVersion) {
		t.Errorf("schemaVersion = %v, want %d", doc["schemaVersion"], schemaVersion)
	}
	if doc["transcoded"] != false {
		t.Errorf("transcoded = %v, want false: the packets were copied", doc["transcoded"])
	}
	if _, ok := doc["outputFormat"]; ok {
		t.Errorf("outputFormat = %v, want the key omitted for a local result that was not transcoded", doc["outputFormat"])
	}
	if doc["outputPath"] == nil {
		t.Error("outputPath missing")
	}
	l, ok := doc["loudness"].(map[string]any)
	if !ok {
		t.Fatalf("loudness = %v, want an object", doc["loudness"])
	}
	if l["headerGain"] != true {
		t.Errorf("loudness.headerGain = %v, want true", l["headerGain"])
	}
	if g, ok := l["gainDb"].(float64); !ok || g == 0 {
		t.Errorf("loudness.gainDb = %v, want the applied gain", l["gainDb"])
	}

	// A measurement applies nothing, so neither key is there to mislead.
	stdout, stderr, code = runMain(t, "normalize", in, "--measure-loudness", "--json")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0\nstderr:\n%s", code, stderr)
	}
	l, _ = oneJSONDoc(t, stdout)["loudness"].(map[string]any)
	if _, ok := l["gainDb"]; ok {
		t.Errorf("measure-only carries gainDb = %v", l["gainDb"])
	}
	if _, ok := l["headerGain"]; ok {
		t.Errorf("measure-only carries headerGain = %v", l["headerGain"])
	}
}

// split takes neither -o nor --collision skip, so it pins the one-document
// invariant on its own shapes: a written set, a refusal inside RunE, and one
// the flag parser makes before --json is ever read.
func TestJSONContractOneDocumentSplit(t *testing.T) {
	dir := t.TempDir()
	rip := filepath.Join(dir, "rip.wav")
	synthAudio(t, rip, "wav")
	cue := filepath.Join(dir, "rip.cue")
	if err := os.WriteFile(cue, []byte("FILE \"rip.wav\" WAVE\n  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:00:37\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		outcome  string
		args     []string
		wantCode int
	}{
		{"success", []string{"split", rip, "--cue", cue, "-f", "flac", "-d", filepath.Join(dir, "ok"), "--json"}, 0},
		{"usage error", []string{"split", rip, "--cue", cue, "-f", "copy", "--json"}, 2},
		{"flag-parse error", []string{"split", rip, "--nope", "--json"}, 2},
	} {
		t.Run(c.outcome, func(t *testing.T) {
			stdout, stderr, code := runMain(t, c.args...)
			if code != c.wantCode {
				t.Errorf("exit code = %d, want %d\nstderr:\n%s", code, c.wantCode, stderr)
			}
			oneJSONDoc(t, stdout)
			if strings.Contains(stderr, "schemaVersion") {
				t.Errorf("a JSON document reached stderr:\n%s", stderr)
			}
		})
	}
}

// badRecord marshals as a failure, standing in for a record whose contents the
// encoder refuses (a non-finite float reached through an any field).
type badRecord struct{}

func (badRecord) MarshalJSON() ([]byte, error) { return nil, errors.New("boom") }

// An NDJSON stream promises one record per item. A record the encoder refuses
// used to vanish, leaving a consumer counting a shorter stream with no sign
// anything was lost.
func TestWriteRecordKeepsTheCountHonest(t *testing.T) {
	var out bytes.Buffer
	writeRecord(&out, struct {
		SchemaVersion int `json:"schemaVersion"`
		Payload       any `json:"payload"`
	}{schemaVersion, badRecord{}})

	line := strings.TrimRight(out.String(), "\n")
	if line == "" || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("output = %q, want exactly one line", out.String())
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(line), &doc); err != nil {
		t.Fatalf("the replacement record is not JSON: %v (%q)", err, line)
	}
	if doc["schemaVersion"] != float64(schemaVersion) || doc["type"] != "error" {
		t.Errorf("record = %v, want the error envelope", doc)
	}
	e, _ := doc["error"].(map[string]any)
	if msg, _ := e["message"].(string); !strings.Contains(msg, "encode record") {
		t.Errorf("error = %v, want it to name the encode failure", doc["error"])
	}

	// A record that marshals is written as itself.
	out.Reset()
	writeRecord(&out, map[string]any{"ok": true})
	if got := strings.TrimRight(out.String(), "\n"); got != `{"ok":true}` {
		t.Errorf("record = %q", got)
	}
}

// TestSubcommandOutputModeIsItsOwn pins the order dependence the output flags
// used to carry: they lived in a package-level value that only newRootCmd
// rebound, so a subcommand a test built on its own inherited whatever the last
// root run had asked for and printed NDJSON at a human assertion. The failure
// needed a shuffle to show; this runs the two in order on purpose.
func TestSubcommandOutputModeIsItsOwn(t *testing.T) {
	root := newRootCmd()
	root.SetArgs([]string{"version", "--json"})
	var rootOut bytes.Buffer
	root.SetOut(&rootOut)
	root.SetErr(&rootOut)
	if err := root.Execute(); err != nil {
		t.Fatalf("version --json: %v\n%s", err, rootOut.String())
	}
	if !strings.HasPrefix(strings.TrimSpace(rootOut.String()), "{") {
		t.Fatalf("version --json wrote no document:\n%s", rootOut.String())
	}

	dir := t.TempDir()
	in := filepath.Join(dir, "a.flac")
	synthAudio(t, in, "flac")

	for _, c := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		{"normalize", newNormalizeCmd(), []string{in, "--measure-loudness"}},
		{"transcode", newTranscodeCmd(), []string{in, "--format", "mp3", "-o", filepath.Join(dir, "a.mp3")}},
	} {
		c.cmd.SetArgs(c.args)
		var buf bytes.Buffer
		c.cmd.SetOut(&buf)
		c.cmd.SetErr(&buf)
		if err := c.cmd.Execute(); err != nil {
			t.Fatalf("%s: %v\n%s", c.name, err, buf.String())
		}
		if got := buf.String(); strings.Contains(got, `"schemaVersion"`) {
			t.Errorf("%s built on its own printed JSON; --json belongs to the root run that asked for it:\n%s", c.name, got)
		}
	}
}

// A cut document names the mode that rendered it, and carries the joins a
// packet copy moved. A re-encoded cut names accurate and omits the figures.
func TestJSONCutDocumentCarriesTheCutMode(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.opus")
	synthChannels(t, in, "libopus", 2)

	stdout, stderr, code := runMain(t, "cut", in, filepath.Join(dir, "copy.opus"),
		"--cut-range", "0.21-0.41", "--cut-range", "0.61-0.81", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	doc := oneJSONDoc(t, stdout)
	if doc["cutMode"] != "copy" {
		t.Errorf("cutMode = %v, want copy", doc["cutMode"])
	}
	snaps, _ := doc["cutSnaps"].(float64)
	if snaps < 1 {
		t.Errorf("cutSnaps = %v, want the interior joins the copy moved", doc["cutSnaps"])
	}
	if _, ok := doc["cutSnapMaxMs"]; !ok {
		t.Errorf("cutSnapMaxMs missing from a document that snapped: %v", doc)
	}

	stdout, stderr, code = runMain(t, "cut", in, filepath.Join(dir, "acc.flac"),
		"--cut-range", "0.21-0.41", "--cut-mode", "accurate", "--format", "flac", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	doc = oneJSONDoc(t, stdout)
	if doc["cutMode"] != "accurate" {
		t.Errorf("cutMode = %v, want accurate", doc["cutMode"])
	}
	if _, ok := doc["cutSnaps"]; ok {
		t.Errorf("cutSnaps = %v, want the key omitted when nothing moved", doc["cutSnaps"])
	}
}

// `cache clean` reports truthfully in --json: a directory holding nothing of
// WaxTap's is left alone and says so, and the file that shares its name
// survives.
func TestJSONCacheCleanReportsWhatItRemoved(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "notacache")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "sub", "data.bin")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runMain(t, "cache", "clean", "--cache-dir", dir, "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	doc := oneJSONDoc(t, stdout)
	if doc["removed"] != false {
		t.Errorf("removed = %v, want false", doc["removed"])
	}
	if _, serr := os.Stat(keep); serr != nil {
		t.Fatalf("cache clean removed a file it did not write: %v", serr)
	}
}

// assertJSONCodec checks the codec a result document reports: outputFormat's
// when the run transcoded, sourceFormat's when it did not (a copy leaves both
// describing the same audio).
func assertJSONCodec(t *testing.T, doc map[string]any, wantCodec string, wantTranscoded bool) {
	t.Helper()
	if got, _ := doc["transcoded"].(bool); got != wantTranscoded {
		t.Errorf("transcoded = %v, want %v", doc["transcoded"], wantTranscoded)
	}
	key := "sourceFormat"
	if wantTranscoded {
		key = "outputFormat"
	}
	f, _ := doc[key].(map[string]any)
	if got, _ := f["codec"].(string); got != wantCodec {
		t.Errorf("%s.codec = %v, want %q", key, f["codec"], wantCodec)
	}
}

// assertJSONWarning checks a document's warnings for one code. An empty want
// asserts that implicit-lossy is absent, which is the one the container rule
// can raise by accident.
func assertJSONWarning(t *testing.T, doc map[string]any, want string) {
	t.Helper()
	ws, _ := doc["warnings"].([]any)
	var codes []string
	for _, w := range ws {
		m, _ := w.(map[string]any)
		c, _ := m["code"].(string)
		codes = append(codes, c)
	}
	if want == "" {
		if slices.Contains(codes, "implicit-lossy") {
			t.Errorf("warnings = %v, want no implicit-lossy", codes)
		}
		return
	}
	if !slices.Contains(codes, want) {
		t.Errorf("warnings = %v, want %q", codes, want)
	}
}

// D1: an extension names a container. With no --format the source codec is
// kept when the container holds it, else the container's usual encoder runs
// and says so. The same rule on every command.
func TestExtensionNamesAContainer(t *testing.T) {
	dir := t.TempDir()
	opus := filepath.Join(dir, "in.opus")
	mp3 := filepath.Join(dir, "in.mp3")
	synthChannels(t, opus, "libopus", 2)
	synthChannels(t, mp3, "libmp3lame", 2)
	cases := []struct {
		name       string
		args       []string
		wantCodec  string // outputFormat.codec, or sourceFormat.codec when transcoded is false
		transcoded bool
		wantWarn   string
	}{
		{"transcode opus to ogg keeps opus", []string{"transcode", opus, filepath.Join(dir, "a.ogg")}, "opus", false, ""},
		{"transcode opus to mka keeps opus", []string{"transcode", opus, filepath.Join(dir, "b.mka")}, "opus", false, ""},
		{"transcode mp3 to mka takes the container's encoder and says so", []string{"transcode", mp3, filepath.Join(dir, "c.mka")}, "opus", true, "implicit-lossy"},
		{"cut mp3 to mka says so", []string{"cut", mp3, filepath.Join(dir, "d.mka"), "--cut-range", "0-0.5"}, "opus", true, "implicit-lossy"},
		{"normalize opus to ogg takes the header gain", []string{"normalize", opus, filepath.Join(dir, "e.ogg")}, "opus", false, ""},
		{"normalize opus to webm takes the header gain", []string{"normalize", opus, filepath.Join(dir, "f.webm")}, "opus", false, ""},
		{"explicit --format ogg still means vorbis", []string{"transcode", opus, filepath.Join(dir, "g.ogg"), "--format", "ogg"}, "vorbis", true, ""},
		// --force names the container's encoder on the user's behalf, so the
		// encode is theirs and implicit-lossy stays quiet.
		{"--force names the container's encoder", []string{"transcode", mp3, filepath.Join(dir, "h.mka"), "--force"}, "opus", true, ""},
		// A format-named extension, or --format, names the codec to deliver:
		// a source already in it is kept, and --force is the request to
		// encode it anyway. The third row is the one that proves the bit
		// reaches the pipeline, the local shortcut being skipped under
		// --force.
		{"a named format keeps a matching local source", []string{"transcode", opus, filepath.Join(dir, "i.opus")}, "opus", false, ""},
		{"--force on a named format encodes", []string{"transcode", opus, filepath.Join(dir, "j.opus"), "--force"}, "opus", true, ""},
		{"--format opus --force encodes an opus source", []string{"transcode", opus, filepath.Join(dir, "k.mka"), "--format", "opus", "--force"}, "opus", true, ""},
		{"an accurate cut on a matching format decodes", []string{"cut", opus, filepath.Join(dir, "m.opus"), "--cut-range", "0-0.5", "--cut-mode", "accurate"}, "opus", true, ""},
		// A smart cut copies packets where it can, and one that could not says
		// so, whether the format came from the extension or from --format.
		{"cut mp3 to mp3 copies one span", []string{"cut", mp3, filepath.Join(dir, "o.mp3"), "--cut-range", "0-0.5"}, "mp3", false, ""},
		{"cut mp3 --format mp3 copies one span", []string{"cut", mp3, filepath.Join(dir, "p.mp3"), "--cut-range", "0-0.5", "--format", "mp3"}, "mp3", false, ""},
		{"cut mp3 to mp3 says two spans decoded", []string{"cut", mp3, filepath.Join(dir, "l.mp3"), "--cut-range", "0.3-0.5"}, "mp3", true, "cut-decoded"},
		{"cut mp3 --format mp3 to two spans is kept, declined, and says so", []string{"cut", mp3, filepath.Join(dir, "n.mp3"), "--cut-range", "0.3-0.5", "--format", "mp3"}, "mp3", true, "cut-decoded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runMain(t, append(tc.args, "--json")...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			doc := oneJSONDoc(t, stdout)
			assertJSONCodec(t, doc, tc.wantCodec, tc.transcoded)
			assertJSONWarning(t, doc, tc.wantWarn)
			if tc.name == "an accurate cut on a matching format decodes" {
				if got, _ := doc["cutMode"].(string); got != "accurate" {
					t.Errorf("cutMode = %q, want accurate", got)
				}
			}
		})
	}
}

// --force runs the target's encoder, and --format copy runs none; asking for
// both is a usage error that names them.
func TestTranscodeForceWithCopyIsAUsageError(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.flac")
	synthChannels(t, in, "flac", 2)
	_, stderr, code := runMain(t, "transcode", in, "--format", "copy", "--force", "-o", filepath.Join(dir, "out.flac"))
	if code != 2 {
		t.Fatalf("exit %d, want 2: %s", code, stderr)
	}
	if !strings.Contains(stderr, "--force") || !strings.Contains(stderr, "--format copy") {
		t.Errorf("stderr = %q, want it to name both flags", stderr)
	}
}

// A copy cut with a crossfade is refused on the contradiction it really is,
// not on a missing --format: the crossfade decodes, which is what copy forbids.
func TestCutCopyModeNamesTheRealConflict(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.wav")
	synthChannels(t, in, "pcm_s16le", 2)
	_, stderr, code := runMain(t, "cut", in, filepath.Join(dir, "out.wav"),
		"--cut-range", "0.1-0.5", "--crossfade", "10ms", "--cut-mode", "copy")
	if code != 2 {
		t.Fatalf("exit %d, want 2: %s", code, stderr)
	}
	if !strings.Contains(stderr, "--crossfade") {
		t.Errorf("stderr = %q, want it to name --crossfade", stderr)
	}
	if strings.Contains(stderr, "--format") {
		t.Errorf("stderr = %q, want it not to blame --format", stderr)
	}
}

// truncatedCopy writes the first 60% of src's bytes to a file named name
// beside it: a file cut short of the length its header still declares.
func truncatedCopy(t *testing.T, src, name string) string {
	t.Helper()
	whole, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(filepath.Dir(src), name)
	if err := os.WriteFile(cut, whole[:len(whole)*6/10], 0o644); err != nil {
		t.Fatal(err)
	}
	return cut
}

// chainedRip writes a chained Ogg file at dir/rip.ogg of the links given, each
// a 1 s tone in the codec its encoder names with a title of its own: a
// recording of a stream. It returns the path and the links' bytes.
func chainedRip(t *testing.T, dir string, encoders ...string) (string, [][]byte) {
	t.Helper()
	var links [][]byte
	for i, enc := range encoders {
		p := filepath.Join(dir, "link"+string(rune('a'+i))+".ogg")
		synthAudio(t, p, enc)
		if err := mediatest.TagFile(t.Context(), p, "TITLE", "Song "+string(rune('A'+i))); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		links = append(links, b)
	}
	chain, err := mediatest.ChainOgg(links...)
	if err != nil {
		t.Fatal(err)
	}
	rip := filepath.Join(dir, "rip.ogg")
	if err := os.WriteFile(rip, chain, 0o644); err != nil {
		t.Fatal(err)
	}
	return rip, links
}

// warningCodes lists the codes of a document's warnings, in order.
func warningCodes(doc map[string]any) []string {
	ws, _ := doc["warnings"].([]any)
	var codes []string
	for _, w := range ws {
		m, _ := w.(map[string]any)
		c, _ := m["code"].(string)
		codes = append(codes, c)
	}
	return codes
}

// A rip whose later songs' tags go unread says how many under
// tagCarry.joinedTags, and one that goes on in a stream of another codec
// counts its bytes under unplayedBytes, beside the warnings that word them.
// The rip is whole, so no inputLoss says it was damaged. The human receipt
// says the first too.
func TestJSONDocumentCountsWhatARipsOutputLacks(t *testing.T) {
	t.Run("joined tags", func(t *testing.T) {
		dir := t.TempDir()
		rip, links := chainedRip(t, dir, "libvorbis", "libvorbis")
		stdout, stderr, code := runMain(t, "transcode", rip, filepath.Join(dir, "out.flac"), "--json")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, stderr)
		}
		doc := oneJSONDoc(t, stdout)
		carry, _ := doc["tagCarry"].(map[string]any)
		if carry["joinedTags"] != float64(1) {
			t.Errorf("tagCarry = %v, want joinedTags 1", carry)
		}
		if _, ok := doc["inputLoss"]; ok {
			t.Errorf("inputLoss = %v, want none: every link played", doc["inputLoss"])
		}
		// Where each song plays, and the bytes it is in the rip.
		first, second := float64(len(links[0])), float64(len(links[1]))
		want := []any{
			map[string]any{"startSeconds": 0.0, "durationSeconds": 1.0, "byteStart": 0.0, "byteEnd": first, "tagsUnread": false},
			map[string]any{"startSeconds": 1.0, "durationSeconds": 1.0, "byteStart": first, "byteEnd": first + second, "tagsUnread": true},
		}
		if !reflect.DeepEqual(doc["joinedStreams"], want) {
			t.Errorf("joinedStreams = %v, want %v", doc["joinedStreams"], want)
		}
		stdout, stderr, code = runMain(t, "transcode", rip, filepath.Join(dir, "human.flac"))
		if code != 0 {
			t.Fatalf("exit %d: %s", code, stderr)
		}
		if out := stdout + stderr; !strings.Contains(out, "the tags of 1 joined stream not read") {
			t.Errorf("human output lacks the unread stream:\n%s", out)
		}
		if !strings.Contains(stdout, "Joined:   2 streams, at 0:00, 0:01\n") {
			t.Errorf("human output does not say where the streams start:\n%s", stdout)
		}
	})
	t.Run("unplayed bytes", func(t *testing.T) {
		dir := t.TempDir()
		rip, links := chainedRip(t, dir, "libvorbis", "libopus")
		for name, args := range map[string][]string{
			"transcode":    {"transcode", rip, filepath.Join(dir, "out.flac"), "--json"},
			"measure-only": {"normalize", rip, "--measure-loudness", "--json"},
		} {
			t.Run(name, func(t *testing.T) {
				stdout, stderr, code := runMain(t, args...)
				if code != 0 {
					t.Fatalf("exit %d: %s", code, stderr)
				}
				doc := oneJSONDoc(t, stdout)
				if doc["unplayedBytes"] != float64(len(links[1])) {
					t.Errorf("unplayedBytes = %v, want the second link's %d", doc["unplayedBytes"], len(links[1]))
				}
				if _, ok := doc["inputLoss"]; ok {
					t.Errorf("inputLoss = %v on an undamaged rip", doc["inputLoss"])
				}
				codes := warningCodes(doc)
				if !slices.Contains(codes, "input-note") || slices.Contains(codes, "input-damage") {
					t.Errorf("warnings = %v, want input-note and no input-damage", codes)
				}
			})
		}
	})
}

// What an input lost reaches --json as numbers under inputLoss, beside the
// input-damage warning that words it, for a write and for a measurement. A
// whole input's document has no such key.
func TestJSONDocumentCarriesInputLoss(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.flac")
	synthAudio(t, in, "flac")
	short := truncatedCopy(t, in, "short.flac")

	for name, args := range map[string][]string{
		"transcode":    {"transcode", short, filepath.Join(dir, "t.wav"), "--format", "wav", "--json"},
		"measure-only": {"normalize", short, "--measure-loudness", "--json"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, code := runMain(t, args...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			doc := oneJSONDoc(t, stdout)
			loss, ok := doc["inputLoss"].(map[string]any)
			if !ok {
				t.Fatalf("inputLoss = %v, want the object; document: %v", doc["inputLoss"], doc)
			}
			if n, _ := loss["truncatedSamples"].(float64); n <= 0 {
				t.Errorf("truncatedSamples = %v, want what the file ends short by", loss["truncatedSamples"])
			}
			// Every field is there once the object is, the zero one included.
			if loss["lostSamples"] != float64(0) || loss["sampleRate"] != float64(44100) || len(loss) != 3 {
				t.Errorf("inputLoss = %v, want lostSamples 0, sampleRate 44100, and nothing else", loss)
			}
			if _, ok := doc["unplayedBytes"]; ok {
				t.Errorf("unplayedBytes = %v on a file with no stream behind its track", doc["unplayedBytes"])
			}
			warns, _ := doc["warnings"].([]any)
			if len(warns) == 0 {
				t.Errorf("the count came with no warning to word it: %v", doc)
			}
		})
	}

	stdout, stderr, code := runMain(t, "transcode", in, filepath.Join(dir, "whole.wav"), "--format", "wav", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if doc := oneJSONDoc(t, stdout); doc["inputLoss"] != nil {
		t.Errorf("inputLoss = %v on a whole input, want the key omitted", doc["inputLoss"])
	}
}

// A split's document counts each piece's own loss: a rip cut short inside its
// last track puts the number on that piece and on no other.
func TestJSONSplitDocumentCarriesInputLossPerPiece(t *testing.T) {
	dir := t.TempDir()
	whole := filepath.Join(dir, "whole.flac")
	synthAudio(t, whole, "flac") // 1 s
	rip := truncatedCopy(t, whole, "rip.flac")
	cue := filepath.Join(dir, "rip.cue")
	if err := os.WriteFile(cue, []byte("FILE \"rip.flac\" WAVE\n  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:00:20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runMain(t, "split", rip, "--cue", cue, "-f", "flac", "-d", filepath.Join(dir, "out"), "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	pieces, _ := oneJSONDoc(t, stdout)["pieces"].([]any)
	if len(pieces) != 2 {
		t.Fatalf("pieces = %v, want two", pieces)
	}
	if first, _ := pieces[0].(map[string]any); first["inputLoss"] != nil {
		t.Errorf("pieces[0] = %v, want no inputLoss: its span is whole", first)
	}
	last, _ := pieces[1].(map[string]any)
	loss, _ := last["inputLoss"].(map[string]any)
	if n, _ := loss["truncatedSamples"].(float64); n <= 0 || loss["lostSamples"] != float64(0) || loss["sampleRate"] != float64(44100) {
		t.Errorf("pieces[1].inputLoss = %v, want what the rip's last track ends short by", last["inputLoss"])
	}
}

// A split's pieces and an album's tracks each list the joined streams they are
// of, as a single file's document does.
func TestJSONTracksAndPiecesListJoinedStreams(t *testing.T) {
	dir := t.TempDir()
	rip, _ := chainedRip(t, dir, "libvorbis", "libvorbis")
	cue := filepath.Join(dir, "rip.cue")
	if err := os.WriteFile(cue, []byte("FILE \"rip.ogg\" WAVE\n  TRACK 01 AUDIO\n    TITLE \"One\"\n    INDEX 01 00:00:00\n  TRACK 02 AUDIO\n    TITLE \"Two\"\n    INDEX 01 00:01:00\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, rows string
		args       []string
		want       []int // streams a row
	}{
		{"split", "pieces", []string{"split", rip, "--cue", cue, "-f", "flac", "-d", filepath.Join(dir, "pieces"), "--json"}, []int{1, 1}},
		{"album", "tracks", []string{"normalize", rip, filepath.Join(dir, "linka.ogg"), "--album", "-f", "flac", "-d", filepath.Join(dir, "album"), "--json"}, []int{2, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runMain(t, tc.args...)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			rows, _ := oneJSONDoc(t, stdout)[tc.rows].([]any)
			if len(rows) != len(tc.want) {
				t.Fatalf("%s = %v, want %d", tc.rows, rows, len(tc.want))
			}
			for i, n := range tc.want {
				row, _ := rows[i].(map[string]any)
				list, _ := row["joinedStreams"].([]any)
				if _, has := row["joinedStreams"]; len(list) != n || has != (n > 0) {
					t.Errorf("%s[%d].joinedStreams = %v, want %d", tc.rows, i, row["joinedStreams"], n)
				}
			}
		})
	}
}

// A directory run's item record itemizes the item's metadata carry, counts a
// stream that did not play and lists the joined ones, as a single file's
// document does; a record with none has none of the keys.
func TestBatchItemRecordCarriesTagCarryAndUnplayedBytes(t *testing.T) {
	keys := func(res *waxtap.Result) map[string]any {
		t.Helper()
		raw, err := json.Marshal(itemRecord(batchOutcome{input: "rip.ogg", output: "out/rip.flac", status: statusOK, result: res}, false))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	rec := keys(&waxtap.Result{
		TagCarry:      &waxtap.TagCarry{Items: []waxtap.CarryItem{{Kind: waxtap.CarryField, Key: "TITLE", Count: 1}}, JoinedTags: 2},
		UnplayedBytes: 4096,
		JoinedStreams: []waxtap.JoinedStream{{ByteEnd: 10}, {ByteStart: 10, ByteEnd: 20}},
	})
	carry, _ := rec["tagCarry"].(map[string]any)
	if items, _ := carry["items"].([]any); len(items) != 1 || carry["joinedTags"] != float64(2) {
		t.Errorf("tagCarry = %v, want the item and joinedTags 2", rec["tagCarry"])
	}
	if rec["unplayedBytes"] != float64(4096) {
		t.Errorf("unplayedBytes = %v, want 4096", rec["unplayedBytes"])
	}
	if list, _ := rec["joinedStreams"].([]any); len(list) != 2 {
		t.Errorf("joinedStreams = %v, want the two", rec["joinedStreams"])
	}
	plain := keys(&waxtap.Result{})
	for _, k := range []string{"tagCarry", "unplayedBytes", "joinedStreams"} {
		if _, ok := plain[k]; ok {
			t.Errorf("%s = %v on an item with none", k, plain[k])
		}
	}
}

// A batch item's record carries its own count, and one for an item that lost
// nothing, or that never ran, has no such key.
func TestBatchItemRecordCarriesInputLoss(t *testing.T) {
	keys := func(o batchOutcome) map[string]any {
		t.Helper()
		raw, err := json.Marshal(itemRecord(o, false))
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	lossy := keys(batchOutcome{input: "a.flac", output: "out/a.mp3", status: statusOK,
		result: &waxtap.Result{InputLoss: &waxtap.InputLoss{LostSamples: 4096, SampleRate: 44100}}})
	loss, _ := lossy["inputLoss"].(map[string]any)
	if loss["lostSamples"] != float64(4096) || loss["truncatedSamples"] != float64(0) || loss["sampleRate"] != float64(44100) {
		t.Errorf("inputLoss = %v, want the item's three numbers", lossy["inputLoss"])
	}
	for name, o := range map[string]batchOutcome{
		"whole input": {input: "b.flac", output: "out/b.mp3", status: statusOK, result: &waxtap.Result{}},
		"never ran":   {input: "c.flac", status: statusNotRun},
	} {
		if m := keys(o); m["inputLoss"] != nil {
			t.Errorf("%s: record = %v, want no inputLoss key", name, m)
		}
	}
}

// credit has one shape in info --json and the .info.json sidecar, beside the
// uploader's author and channelId, and is absent from both where YouTube
// credits the uploader.
func TestJSONContractCredit(t *testing.T) {
	credit := waxtap.Credit{Author: "Small Artist", ChannelID: "UCartist"}
	docs := func(c waxtap.Credit) map[string]map[string]any {
		return map[string]map[string]any{
			"info":    infoJSON(t, &waxtap.Video{ID: "dummyVideo0", Author: "SmallArtistVEVO", ChannelID: "UCvevo", Credit: c}),
			"sidecar": sidecarJSON(t, &waxtap.VideoMetadata{Author: "SmallArtistVEVO", ChannelID: "UCvevo", Credit: c}),
		}
	}
	for name, doc := range docs(credit) {
		if want := map[string]any{"author": "Small Artist", "channelId": "UCartist"}; !reflect.DeepEqual(doc["credit"], want) {
			t.Errorf("%s: credit = %v, want %v", name, doc["credit"], want)
		}
		if doc["author"] != "SmallArtistVEVO" || doc["channelId"] != "UCvevo" {
			t.Errorf("%s: channel = %v (%v), want the uploader's", name, doc["author"], doc["channelId"])
		}
	}
	for name, doc := range docs(waxtap.Credit{}) {
		if c, ok := doc["credit"]; ok {
			t.Errorf("%s: credit = %v, want the key omitted", name, c)
		}
	}
}
