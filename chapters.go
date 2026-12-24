package waxtap

import (
	"cmp"
	"slices"
	"time"

	"github.com/colespringer/waxlabel"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/pipeline"
)

// appliedCut describes a rendered timeline cut, for remapping source-timeline
// metadata (chapter marks) onto the delivered audio.
type appliedCut struct {
	keeps     []cutrange.Range
	crossfade time.Duration
	total     time.Duration // source duration, resolving until-next chapter ends
}

// removed reports whether the cut took the source instant t: inside the
// source, [0, total), and in no keep. An instant at or past the end marks no
// removed audio whatever the cut did.
func (c *appliedCut) removed(t time.Duration) bool {
	if t < 0 || t >= c.total {
		return false
	}
	for _, k := range c.keeps {
		if t >= k.Start && t < k.End {
			return false
		}
	}
	return true
}

// kept is how much of the source span r the cut keeps.
func (c *appliedCut) kept(r cutrange.Range) time.Duration {
	var n time.Duration
	for _, k := range c.keeps {
		n += cutrange.Range{Start: max(k.Start, r.Start), End: min(k.End, r.End)}.Duration()
	}
	return n
}

// on is the cut as the timeline of r sees it, a stream of the source whose own
// metadata counts from its first sample. A keep ahead of the stream lands below
// zero, where it still moves what follows it. One that starts within a
// millisecond of the stream starts with it, since a cut point may be read off
// where a result says the stream starts, rounded, and a line at 0:00 is not lost
// to that.
func (c *appliedCut) on(r cutrange.Range) *appliedCut {
	keeps := slices.Clone(c.keeps)
	for i := range keeps {
		keeps[i].Start -= r.Start
		keeps[i].End -= r.Start
		if keeps[i].Start > 0 && keeps[i].Start < time.Millisecond {
			keeps[i].Start = 0
		}
	}
	return &appliedCut{keeps: keeps, crossfade: c.crossfade, total: r.Duration()}
}

// appliedCutFrom extracts the cut a pipeline run applied, or nil when the
// delivered timeline matches the source.
func appliedCutFrom(pres pipeline.Result) *appliedCut {
	if !pres.Cut || len(pres.Keeps) == 0 {
		return nil
	}
	return &appliedCut{keeps: pres.Keeps, crossfade: pres.Crossfade, total: pres.SourceDuration}
}

// remapChapters maps chapters from the source timeline onto a cut's output
// timeline. A chapter whose content was entirely removed is dropped; the rest
// shift by the audio removed before them.
//
// A zero End means "until the next chapter" and stays zero: after the shift
// the next surviving chapter still starts exactly where this one's content
// ends, so the convention remaps itself. The span is still resolved (against
// the next chapter, or total for the last) to decide whether any content
// survived. A chapter with no content of its own inside the source, one that
// shares its start with the next or sits at or past the end (forms the
// Musepack and ASF readers keep), is a point mark and follows the rule
// remapSyncedLyrics applies to a line: dropped when the cut took its instant,
// otherwise shifted with the audio around it.
func remapChapters(chs []waxlabel.Chapter, cut *appliedCut) []waxlabel.Chapter {
	return remapChaptersOn(chs, cut, chapterDest{})
}

// chapterDest is what a carry's destination asks of the chapters a cut
// remaps for it. The zero value asks nothing.
type chapterDest struct {
	// step is the step the destination counts chapter times in. A cut's
	// shift is its own arithmetic, and a packet copy's joins sit on the
	// codec's grid (an AAC frame is 1024/44100 s), so a mapped time keeps
	// the precision its source time was stated in rather than reaching
	// WaxLabel a few nanoseconds off it, graded as a time the format cannot
	// store: a whole millisecond, which every format holds exactly (an MP4
	// chapter track's 90 kHz clock included), or else the destination's
	// step. A finer source time keeps its precision, and its real rounding
	// is still reported.
	step time.Duration
	// srcEnd is the source's length (0 for none). A last chapter that runs
	// to the end of the file is opened (End zero) for the output to end at
	// its own end, as WaxLabel's transfer opens one for a destination
	// shorter than its source. Kept, its End is a time the format may store
	// only on its own clock (an MP4 chapter track) or not at all (Vorbis
	// comments), and the carry would grade the list stored with another end.
	srcEnd time.Duration
}

// remapChaptersOn is remapChapters for a carry onto a destination dst
// describes.
func remapChaptersOn(chs []waxlabel.Chapter, cut *appliedCut, dst chapterDest) []waxlabel.Chapter {
	// Sort a copy by start first: until-next resolution reads the following
	// chapter, and containers do not promise file order is timeline order. An
	// out-of-order list would resolve inverted spans and drop live chapters.
	chs = slices.Clone(chs)
	slices.SortStableFunc(chs, func(a, b waxlabel.Chapter) int { return cmp.Compare(a.Start, b.Start) })
	out := make([]waxlabel.Chapter, 0, len(chs))
	outEnd := cutrange.OutputDuration(cut.keeps, cut.crossfade)
	// Where the output leaves what the chapters are of: at its own end, but for
	// a joined file with another behind it (appliedCut.on).
	left := cutrange.MapTime(cut.keeps, cut.crossfade, cut.total)
	lastRuns := false
	for i, ch := range chs {
		end := ch.End
		if end == 0 {
			if i+1 < len(chs) {
				end = chs[i+1].Start
			} else {
				end = cut.total
			}
		}
		ms := cutrange.MapTime(cut.keeps, cut.crossfade, ch.Start)
		me := min(cutrange.MapTime(cut.keeps, cut.crossfade, end), left)
		// Only content inside the source is the cut's to remove: a span that
		// maps to nothing was removed; a point mark went with its instant.
		content := min(end, cut.total) > ch.Start
		if (content && me <= ms) || (!content && cut.removed(ch.Start)) {
			continue
		}
		nc := waxlabel.Chapter{Start: onStep(ch.Start, ms, dst.step), Title: ch.Title}
		if ch.End > 0 {
			nc.End = onStep(ch.End, me, dst.step)
		}
		out = append(out, nc)
		// The end of the file: its own source end, or every chapter after
		// it gone with the audio between it and the end.
		lastRuns = ch.End > 0 && dst.srcEnd > 0 && (runsToEnd(ch.End, dst.srcEnd) || runsToEnd(me, outEnd))
	}
	switch n := len(out) - 1; {
	case n >= 0 && outEnd-left >= time.Millisecond:
		// Open, it would run on over the file behind.
		out[n].End = cmp.Or(out[n].End, left)
	case lastRuns:
		out[n].End = 0
	}
	return out
}

// runsToEnd reports whether a chapter End reaches the end of a file of length
// length: at or past the length truncated to the millisecond, as WaxLabel
// opens one (core.OpenRunToEOFEnd), or on a whole second under a second short
// of it, the length stated in whole seconds, as YouTube states a video's and
// WaxTap's embeds wrote it as the last chapter's end before they left that
// one open (toWaxlabelChapters).
func runsToEnd(end, length time.Duration) bool {
	eof := length.Truncate(time.Millisecond)
	if eof <= 0 || end <= 0 {
		return false
	}
	return end >= eof || (end%time.Second == 0 && length-end < time.Second)
}

// openedAtEnd is chs with its last chapter opened (End zero) when that End
// runs to the end of a file of length length on the whole-second rule alone
// (runsToEnd), which WaxLabel's own transfer does not apply, and whether it
// opened one. An uncut carry hands such a list to the transfer, so a format
// that stores starts alone does not report the list stopped short of the
// file.
func openedAtEnd(chs []waxlabel.Chapter, length time.Duration) ([]waxlabel.Chapter, bool) {
	last := -1
	for i, ch := range chs {
		if last < 0 || ch.Start >= chs[last].Start {
			last = i
		}
	}
	if last < 0 {
		return chs, false
	}
	end := chs[last].End
	if !runsToEnd(end, length) || end >= length.Truncate(time.Millisecond) {
		return chs, false
	}
	out := slices.Clone(chs)
	out[last].End = 0
	return out, true
}

// onStep is mapped, where a cut moved the source time src, on the nearest
// whole millisecond when src was on one, or else on the nearest multiple of
// step when src was on that (chapterDest.step). A step of 0 leaves mapped as
// computed.
func onStep(src, mapped, step time.Duration) time.Duration {
	if step <= 0 {
		return mapped
	}
	for _, s := range []time.Duration{time.Millisecond, step} {
		if src%s == 0 {
			return mapped.Round(s)
		}
	}
	return mapped
}

// remapSyncedLyrics maps lyric sets from the source timeline onto a cut's
// output timeline. A line whose instant lies in a removed span is dropped,
// because its timestamp would otherwise point at audio that is no longer there;
// the rest shift by the audio removed before them. Sets left with no lines are
// removed, and dropped counts every line that went.
//
// The rule is the line's instant, not a span, because a lyric line has no
// duration of its own: it is the moment its text appears. That makes one case
// worth stating plainly: a cut starting at zero removes a line at 0:00, since
// the instant it marks is exactly the audio the cut took.
//
// Only instants inside the source ([0, total)) are the cut's to judge. A line
// at or past the declared end marks no removed audio whatever the cut did, so
// it survives and shifts like everything after the removals, which lands it at
// the output's end.
func remapSyncedLyrics(sls []waxlabel.SyncedLyrics, cut *appliedCut) (out []waxlabel.SyncedLyrics, dropped int) {
	for _, sl := range sls {
		lines := make([]waxlabel.SyncedLine, 0, len(sl.Lines))
		for _, l := range sl.Lines {
			if cut.removed(l.Time) {
				dropped++
				continue
			}
			l.Time = cutrange.MapTime(cut.keeps, cut.crossfade, l.Time)
			lines = append(lines, l)
		}
		if len(lines) == 0 {
			// WaxLabel's SetSyncedLyrics silently skips an empty set, so an
			// emptied one is dropped here where its lines can still be counted.
			continue
		}
		sl.Lines = lines
		out = append(out, sl)
	}
	return out, dropped
}
