package main

import (
	"fmt"
	"path/filepath"
	"text/tabwriter"
)

// batchCounts contains the totals reported after a batch.
type batchCounts struct {
	processed int
	copied    int
	unchanged int
	skipped   int
	ignored   int
	failed    int
	notRun    int
}

func countBatch(outcomes []batchOutcome, ignored int) batchCounts {
	c := batchCounts{ignored: ignored}
	for _, o := range outcomes {
		switch o.status {
		case statusOK:
			c.processed++
		case statusCopied:
			c.copied++
		case statusUnchanged:
			c.unchanged++
		case statusSkipped:
			c.skipped++
		case statusError:
			c.failed++
		case statusNotRun:
			c.notRun++
		}
	}
	return c
}

// batchItemRecord is the NDJSON representation of one batch item.
type batchItemRecord struct {
	SchemaVersion  int        `json:"schemaVersion"`
	Type           string     `json:"type"`
	Index          int        `json:"index"`
	Input          string     `json:"input"`
	Output         string     `json:"output,omitempty"`
	Status         string     `json:"status"`
	IntegratedLUFS *jsonFloat `json:"integratedLufs,omitempty"`
	Error          *errorJSON `json:"error,omitempty"`
	// TagCarry itemizes the item's metadata carry; see tagCarryJSON.
	TagCarry *tagCarryJSON `json:"tagCarry,omitempty"`
	// InputLoss counts what the item's input lost; see inputLossJSON.
	InputLoss *inputLossJSON `json:"inputLoss,omitempty"`
	// UnplayedBytes is as resultJSON's.
	UnplayedBytes int64 `json:"unplayedBytes,omitempty"`
	// JoinedStreams lists the streams joined into the item's input; see
	// joinedStreamJSON.
	JoinedStreams []joinedStreamJSON `json:"joinedStreams,omitempty"`
	Warnings      []warningJSON      `json:"warnings,omitempty"`
}

// itemRecord builds an item record. Measure records contain loudness instead of
// an output path.
func itemRecord(o batchOutcome, measure bool) batchItemRecord {
	rec := batchItemRecord{SchemaVersion: schemaVersion, Type: "item", Index: o.index + 1, Input: displayPath(o.input), Status: o.status.String()}
	if o.err != nil {
		// friendlyError produced prose only; the code is what a consumer
		// aggregating a run actually needs, and it is the same classification the
		// process exit code comes from.
		rec.Error = errorObject(o.err)
	}
	if measure {
		if o.result != nil && o.result.Loudness != nil && o.result.Loudness.Input != nil {
			lufs := jsonFloat(o.result.Loudness.Input.IntegratedLUFS)
			rec.IntegratedLUFS = &lufs
		}
	} else if o.status != statusUnchanged && o.status != statusError && o.status != statusNotRun {
		// An item that failed or never ran wrote nothing, so naming the path it
		// would have written asserts a file that is not there. The human renderer
		// has always left it out; this is the JSON catching up.
		rec.Output = displayPath(o.output)
	}
	if o.result != nil {
		rec.TagCarry = tagCarryToJSON(o.result.TagCarry)
		rec.InputLoss = inputLossToJSON(o.result.InputLoss)
		rec.UnplayedBytes = o.result.UnplayedBytes
		rec.JoinedStreams = joinedStreamsToJSON(o.result.JoinedStreams)
		for _, w := range o.result.Warnings {
			rec.Warnings = append(rec.Warnings, warningJSON{Code: w.Code.String(), Detail: w.Detail})
		}
	}
	return rec
}

// emitBatchJSON writes the NDJSON item records and final summary. Measurement
// records report loudness instead of an output path.
func emitBatchJSON(env *appEnv, outcomes []batchOutcome, ignored int, measure bool) {
	for _, o := range outcomes {
		writeBatchJSON(env, itemRecord(o, measure))
	}
	emitBatchSummaryJSON(env, countBatch(outcomes, ignored))
}

// emitBatchProcess writes per-file results and a summary. JSON mode uses NDJSON.
func emitBatchProcess(env *appEnv, outcomes []batchOutcome, ignored int, fmtName string) {
	if env.jsonMode() {
		emitBatchJSON(env, outcomes, ignored, false)
		return
	}
	for _, o := range outcomes {
		in, out := displayPath(o.input), displayPath(o.output)
		switch o.status {
		case statusOK:
			env.printf("ok:        %s -> %s\n", in, out)
		case statusCopied:
			env.printf("copied:    %s -> %s (already %s)\n", in, out, fmtName)
		case statusUnchanged:
			env.printf("unchanged: %s\n", in)
		case statusSkipped:
			env.printf("skip:      %s (exists)\n", out)
		case statusNotRun:
			env.printf("not run:   %s\n", in)
		case statusError:
			env.printf("FAIL:      %s: %s\n", in, friendlyError(o.err))
		}
	}
	emitBatchSummaryHuman(env, countBatch(outcomes, ignored), "encoded")
	emitBatchWarningsHuman(env, outcomes)
}

// emitBatchWarningsHuman prints each distinct warning code with its count and
// one representative detail.
//
// Nothing in the batch path sets ProcessSpec.Events, so live per-item warnings
// never reach a directory run and --json item records were the only place they
// showed up. Aggregating after the summary is deliberate: wiring Events into
// batch specs would interleave warnings across concurrent jobs.
//
// The detail is not decoration. A code names the defect but not the remedy, and
// for loudness-target-missed the remedy (--peak-mode limit) is the whole reason
// the warning exists. It is the first occurrence, labelled with its file, since
// per-file figures differ across a library.
func emitBatchWarningsHuman(env *appEnv, outcomes []batchOutcome) {
	type agg struct {
		count  int
		input  string // the file the sample detail came from
		detail string
	}
	seen := map[string]*agg{}
	var order []string
	for _, o := range outcomes {
		if o.result == nil {
			continue
		}
		for _, w := range o.result.Warnings {
			code := w.Code.String()
			a, ok := seen[code]
			if !ok {
				a = &agg{input: o.input, detail: w.Detail}
				seen[code] = a
				order = append(order, code)
			}
			a.count++
		}
	}
	if len(order) == 0 {
		return
	}
	env.printf("warnings:\n")
	for _, code := range order {
		a := seen[code]
		line := fmt.Sprintf("  %s (%d)", code, a.count)
		if a.detail != "" {
			// Name the file the numbers belong to when they cannot describe every hit.
			if a.count > 1 {
				line += fmt.Sprintf(" e.g. %s", filepath.Base(a.input))
			}
			line += ": " + a.detail
		}
		env.printf("%s\n", line)
	}
}

// emitBatchMeasure writes a loudness table or NDJSON item records and a summary.
func emitBatchMeasure(env *appEnv, outcomes []batchOutcome, ignored int) error {
	if env.jsonMode() {
		emitBatchJSON(env, outcomes, ignored, true)
		return nil
	}
	tw := tabwriter.NewWriter(env.out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "#\tLUFS\tFILE")
	for _, o := range outcomes {
		if o.status != statusOK {
			continue
		}
		lufs := "n/a"
		if o.result != nil && o.result.Loudness != nil && o.result.Loudness.Input != nil {
			lufs = humanLUFS(o.result.Loudness.Input.IntegratedLUFS)
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\n", o.index+1, lufs, filepath.Base(o.input))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, o := range outcomes {
		if o.status == statusError {
			env.printf("FAIL: %s: %s\n", displayPath(o.input), friendlyError(o.err))
		}
	}
	emitBatchSummaryHuman(env, countBatch(outcomes, ignored), "measured")
	return nil
}

// emitBatchSummaryHuman prints one summary line. The leading total includes every
// terminal state; c.processed names only files that were encoded or measured.
// verb is the word shown for statusOK entries. Zero-value optional states are
// omitted.
func emitBatchSummaryHuman(env *appEnv, c batchCounts, verb string) {
	total := c.processed + c.copied + c.unchanged + c.ignored + c.failed + c.skipped + c.notRun
	line := fmt.Sprintf("%s: %d %s, %d copied, %d unchanged, %d failed",
		countOf(total, "file"), c.processed, verb, c.copied, c.unchanged, c.failed)
	if c.ignored > 0 {
		line += fmt.Sprintf(", %d ignored", c.ignored)
	}
	if c.skipped > 0 {
		line += fmt.Sprintf(", %d skipped", c.skipped)
	}
	if c.notRun > 0 {
		line += fmt.Sprintf(", %d not run", c.notRun)
	}
	env.printf("%s\n", line)
}

// emitBatchSummaryJSON writes the final summary NDJSON record.
//
// Every count is unconditional. Omitting the zeros made a consumer read an
// absent key as zero, which is the same thing an older schema or a renamed field
// looks like, and it meant "failed" appeared only on runs that had failures: the
// key you most want to test for was the one you could not rely on. total is
// added for the same reason, so a summary can be checked without summing seven
// fields and hoping the set is complete.
func emitBatchSummaryJSON(env *appEnv, c batchCounts) {
	writeBatchJSON(env, struct {
		SchemaVersion int    `json:"schemaVersion"`
		Type          string `json:"type"`
		Total         int    `json:"total"`
		Processed     int    `json:"processed"`
		Copied        int    `json:"copied"`
		Unchanged     int    `json:"unchanged"`
		Skipped       int    `json:"skipped"`
		Ignored       int    `json:"ignored"`
		Failed        int    `json:"failed"`
		NotRun        int    `json:"notRun"`
		// Notes hang off the summary alone. No note site fires inside a batch
		// worker today, so per-item note fields would be dead weight on every
		// record of every batch run.
		Notes []noteJSON `json:"notes,omitempty"`
	}{schemaVersion, "summary",
		c.processed + c.copied + c.unchanged + c.skipped + c.ignored + c.failed + c.notRun,
		c.processed, c.copied, c.unchanged, c.skipped, c.ignored, c.failed, c.notRun,
		env.notesJSON()})
}

// writeBatchJSON writes one compact NDJSON record followed by a newline.
func writeBatchJSON(env *appEnv, rec any) { writeRecord(env.out, rec) }

// batchProgress returns a per-item progress reporter that writes to stderr and
// honors --quiet, leaving stdout for final results.
func batchProgress(env *appEnv, total int) func(batchOutcome) {
	done := 0
	return func(o batchOutcome) {
		done++
		env.info("[%d/%d] %s (%s)\n", done, total, filepath.Base(o.input), o.status)
	}
}
