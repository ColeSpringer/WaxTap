package media

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// memberPrefixRe matches the member index a concatenated timeline puts before
// each finding, "member 2: ", one or more deep. The shape is WaxFlow's
// documented contract for a timeline's Warnings (format.Media's doc and the
// merge job in its docs/api.md), not a private detail read off its source;
// TestCutWarningsCarryNoMemberPrefix holds the two to each other on a real
// timeline.
var memberPrefixRe = regexp.MustCompile(`^(member \d+: )+`)

// sourceWarnings turns an engine result's damage list into the source's own:
// every line once, without the member index a timeline prefixes. A cut of
// several spans opens the one source once per span, and the timeline reports
// each span's findings under its member number, so the same damage would
// otherwise arrive once per span under different names. Nothing else reaches
// here with a timeline: an album writes its tracks one at a time. Nil for a
// clean read.
func sourceWarnings(found []string) []string {
	var out []string
	for _, w := range found {
		w = memberPrefixRe.ReplaceAllString(w, "")
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

// Two of WaxFlow's remarks on files joined end to end, which it marks no other
// way, so TestMeasureLengthSortsItsRemarks holds the wording to real files:
// convertedMark is in the one on a stream that plays converted to the format the
// file opens in ("the stream goes on at 44100 Hz stereo, which plays converted to
// 22050 Hz mono"), and joinedMark in the one on where a file joined on begins
// ("99 bytes of tags between frames, where another stream was joined on").
const (
	convertedMark = ", which plays converted to "
	joinedMark    = ", where another stream was joined on"
)

// countMark is in WaxFlow's finding on an MP3 that ends short of the frames its head
// states ("the metadata frame declares 127 frames but its file holds 84"), which
// TestDamageAtTheEndOfAPart holds to a file it reads.
const countMark = "the metadata frame declares "

// sortNotes parts the remarks on converted streams from the rest, each in order.
// Those on where a file begins are left out where listed says that the streams
// are: a book has one for every chapter, and they tell nothing else.
func sortNotes(notes []string, listed bool) (converted, rest []string) {
	for _, n := range notes {
		switch {
		case strings.Contains(n, convertedMark):
			converted = append(converted, n)
		case !listed || !strings.Contains(n, joinedMark):
			rest = append(rest, n)
		}
	}
	return converted, rest
}

// offsetRe matches the place WaxFlow puts behind a finding, "(offset 2464)".
var offsetRe = regexp.MustCompile(`\(offset (\d+)\)$`)

// offsetOf is the place WaxFlow puts behind a finding; ok is false for one of no
// place.
func offsetOf(found string) (at int64, ok bool) {
	m := offsetRe.FindStringSubmatch(found)
	if m == nil {
		return 0, false
	}
	at, err := strconv.ParseInt(m[1], 10, 64)
	return at, err == nil
}

// Placed is converted, a walk's remarks on streams joined into a file
// (Length.Converted), with when each plays put to its offset, from streams, the
// file's list of them: a cut that is to leave one out needs the time.
func Placed(converted []string, streams []JoinedStream) []string {
	var out []string
	for _, w := range converted {
		if at, ok := offsetOf(w); ok {
			if i := slices.IndexFunc(streams, func(s JoinedStream) bool { return s.Offset <= at && (at < s.End || s.End < 0) }); i >= 0 {
				w = offsetRe.ReplaceAllString(w, fmt.Sprintf("(from %.3f s, offset %d)", streams[i].Start.Seconds(), at))
			}
		}
		out = append(out, w)
	}
	return out
}

// offsetBy is findings of bytes that lie at byte at of a file, told at their
// place in the file. found is not modified.
func offsetBy(found []string, at int64) []string {
	if len(found) == 0 || at == 0 {
		return found
	}
	out := make([]string, len(found))
	for i, w := range found {
		out[i] = w
		if n, ok := offsetOf(w); ok {
			out[i] = offsetRe.ReplaceAllString(w, fmt.Sprintf("(offset %d)", at+n))
		}
	}
	return out
}
