package waxtap

import (
	"slices"

	"github.com/colespringer/waxlabel"
)

// TagCarry itemizes what carrying a local input's embedded metadata onto the
// output did with each piece: the facts the tag-carry-incomplete warning tells
// in prose, one item per field and per set, so a caller can ask whether the
// chapters landed without parsing a sentence. Result.TagCarry is nil when no
// carry ran: a YouTube source (the embed options write metadata instead), a
// measure-only run (the input is delivered as it is), an input carrying no
// metadata, or one WaxLabel cannot read.
type TagCarry struct {
	// Items lists every piece of the input's metadata with its fate, in the
	// transfer's order: the fields, then the picture, chapter, and
	// synced-lyrics sets. A set can appear twice, as its carried part and its
	// downgraded or dropped part, each item standing for the pieces its Count
	// states.
	Items []CarryItem
	// Error is set when the carry itself could not run: the output could not
	// be read back, or the transfer could not be prepared or written. Items is
	// then empty and the output holds none of the input's metadata. The same
	// text reaches Warnings under WarnTagCarry.
	//
	// An output holding no audio cannot be tagged, so an empty input whose
	// source carried tags reports its carry as failed here rather than
	// silently.
	Error string
	// JoinedTags counts the streams joined into the input whose tags the
	// carry did not read, so the output lacks them: the later songs of a
	// chained Ogg file, as a rip of a radio stream is, and the chapters behind
	// the first in MP3 or ADTS files joined end to end. Every stream plays,
	// and an output's tags are read from one: the one the file opens with, or
	// the APEv2 or ID3v1 tag it ends with where it opens with none.
	//
	// A cut, or a piece of a split, counts the streams it holds a real part of:
	// most of one, or a quarter as much as of any other. It is tagged from the
	// first it holds most of that has tags, passing over one as short beside the
	// rest as a station's ident, and a clip from the one most of it is. So a song
	// cut out of a recording carries its own tags. Of a book tagged once it was
	// joined, a cut that holds several files carries the book's, and one that holds
	// a single file that one's title and the book's album and cover.
	//
	// A stream whose tag says nothing of a recording (an encoder's stamp, a
	// level) is not counted, and neither is a closing tag that repeats the one
	// the file opens with. Zero is no promise that every stream's tags were
	// read. The same count is in the WarnTagCarry detail, and
	// [Result.JoinedStreams] lists the streams.
	JoinedTags int
}

// CarryKind names what a CarryItem describes.
type CarryKind uint8

const (
	CarryField        CarryKind = iota // one tag field, named by CarryItem.Key
	CarryPictures                      // the cover-art set
	CarryChapters                      // the chapter set
	CarrySyncedLyrics                  // the synced-lyrics sets
)

// String returns the kind's stable spelling, the one --json uses.
func (k CarryKind) String() string {
	switch k {
	case CarryField:
		return "field"
	case CarryPictures:
		return "pictures"
	case CarryChapters:
		return "chapters"
	case CarrySyncedLyrics:
		return "synced-lyrics"
	}
	return "unknown"
}

// CarryDisposition grades how a piece of metadata survived the carry.
type CarryDisposition uint8

const (
	// DispositionCarried means the output holds it as the input had it.
	DispositionCarried CarryDisposition = iota
	// DispositionDowngraded means the output holds it with reduced fidelity;
	// Reason says how.
	DispositionDowngraded
	// DispositionDropped means the output format cannot hold it; Reason says
	// why.
	DispositionDropped
	// DispositionExcluded means policy left it off: a value describing the
	// input file rather than the work. One describing its audio (ReplayGain,
	// an encoder stamp or its settings, mp3gain's record) is left off where a
	// re-encode or cut made it wrong; a pure remux keeps that audio and
	// restores such values, which then report DispositionCarried. One naming
	// the container an earlier copy of the audio was in (an MP4's brands, a
	// Matroska track's statistics, as ffmpeg carries them into what it
	// converts) is left off every output. A rip's embedded cue sheet is left
	// off a cut and off the pieces of a split, and so is each field of the
	// rip's that a split's piece takes from the cue sheet instead.
	DispositionExcluded
	// DispositionRemoved means a cut took every piece of a set along with the
	// audio it described, so the output holds none; Removed counts them. It
	// is the cut's doing, not a loss to the format, and a set the cut only
	// thinned stays DispositionCarried with its Removed count.
	DispositionRemoved
)

// String returns the disposition's stable spelling, the one --json uses.
func (d CarryDisposition) String() string {
	switch d {
	case DispositionCarried:
		return "carried"
	case DispositionDowngraded:
		return "downgraded"
	case DispositionDropped:
		return "dropped"
	case DispositionExcluded:
		return "excluded"
	case DispositionRemoved:
		return "removed"
	}
	return "unknown"
}

// CarryItem is one piece of metadata's fate.
type CarryItem struct {
	Kind CarryKind
	// Key is the tag key of a CarryField item ("TITLE"); empty for the sets.
	Key string
	// Count is what the item stands for: a field's values, or the pictures,
	// chapters, or synced-lyrics sets in a set. For a set that landed it is
	// the output's count, a cut's removals taken out; for one that did not,
	// what the carry would have written: the input's, or after a cut the
	// remap's, with Removed the rest.
	Count       int
	Disposition CarryDisposition
	// Reason says why, for anything but DispositionCarried and
	// DispositionRemoved, in the words the warning uses.
	Reason string
	// Removed counts what a cut took along with the audio it described:
	// chapters whose whole span was removed, synced-lyric lines whose instants
	// were, or the timed lines of a LYRICS text field whose lines are LRC.
	// They are not carry losses (the output has no audio for them), so a set
	// that kept any piece stays DispositionCarried; one the cut emptied
	// reports DispositionRemoved with Count 0.
	Removed int
}

// carryItems maps a transfer report onto CarryItems, one for one.
func carryItems(r waxlabel.TransferReport) []CarryItem {
	items := make([]CarryItem, 0, len(r.Items))
	for _, it := range r.Items {
		items = append(items, CarryItem{
			Kind:        carryKind(it.Kind),
			Key:         string(it.Key),
			Count:       it.Count,
			Disposition: carryDisposition(it.Disposition),
			Reason:      it.Reason,
		})
	}
	return items
}

func carryKind(k waxlabel.TransferKind) CarryKind {
	switch k {
	case waxlabel.TransferPicture:
		return CarryPictures
	case waxlabel.TransferChapter:
		return CarryChapters
	case waxlabel.TransferSyncedLyric:
		return CarrySyncedLyrics
	}
	return CarryField
}

func carryDisposition(d waxlabel.Disposition) CarryDisposition {
	switch d {
	case waxlabel.Lossy:
		return DispositionDowngraded
	case waxlabel.Dropped:
		return DispositionDropped
	case waxlabel.Excluded:
		return DispositionExcluded
	}
	return DispositionCarried
}

// remapped records a cut's remap of a set. Where the set landed, its carried
// and downgraded items fold into one that states what the output holds and
// what the cut removed, downgraded if any part was. A set the cut emptied
// never entered the transfer and has no item, so one is added, in the
// transfer's place for it, reporting it removed outright. A set the
// destination dropped keeps its item, whose Count is the remap's (the list
// the transfer graded), and takes what the cut removed beside it.
func (tc *TagCarry) remapped(kind CarryKind, r cutRemap, landed bool) {
	if !landed {
		if r.kept == 0 && r.removed > 0 {
			tc.insert(CarryItem{Kind: kind, Disposition: DispositionRemoved, Removed: r.removed})
			return
		}
		for i, it := range tc.Items {
			if it.Kind == kind {
				tc.Items[i].Removed = r.removed
				break
			}
		}
		return
	}
	isLanded := func(it CarryItem) bool {
		return it.Kind == kind && (it.Disposition == DispositionCarried || it.Disposition == DispositionDowngraded)
	}
	merged := CarryItem{Kind: kind, Count: r.kept, Removed: r.removed}
	for _, it := range tc.Items {
		if isLanded(it) && it.Disposition == DispositionDowngraded {
			merged.Disposition, merged.Reason = DispositionDowngraded, it.Reason
		}
	}
	out := make([]CarryItem, 0, len(tc.Items))
	placed := false
	for _, it := range tc.Items {
		switch {
		case !isLanded(it):
			out = append(out, it)
		case !placed:
			out = append(out, merged)
			placed = true
		}
	}
	tc.Items = out
}

// countRemoved records on an existing item what a cut took from it, for a
// piece the transfer graded on its own (a field whose text a cut rewrote).
// An item the report never produced gets none: there is nothing the output
// holds to attach the count to.
func (tc *TagCarry) countRemoved(kind CarryKind, key string, removed int) {
	for i, it := range tc.Items {
		if it.Kind == kind && it.Key == key {
			tc.Items[i].Removed = removed
			return
		}
	}
}

// insert places it before the first item of a later kind, so Items keeps the
// transfer's order (fields, then pictures, chapters, synced lyrics), which is
// the order CarryKind's values run in.
func (tc *TagCarry) insert(it CarryItem) {
	at := len(tc.Items)
	for i, have := range tc.Items {
		if have.Kind > it.Kind {
			at = i
			break
		}
	}
	tc.Items = slices.Insert(tc.Items, at, it)
}

// put records it in place of what the report says of the same field, or, where
// it says nothing, as insert does.
func (tc *TagCarry) put(it CarryItem) {
	same := func(have CarryItem) bool {
		return it.Kind == CarryField && have.Kind == CarryField && have.Key == it.Key
	}
	if i := slices.IndexFunc(tc.Items, same); i >= 0 {
		tc.Items[i] = it
		return
	}
	tc.insert(it)
}

// landed reports whether the carry wrote anything (carried or downgraded;
// excluded, dropped and removed items move nothing). A set the cut emptied
// never entered the transfer, so it cannot count.
func (tc *TagCarry) landed() bool {
	return slices.ContainsFunc(tc.Items, func(it CarryItem) bool {
		return it.Disposition == DispositionCarried || it.Disposition == DispositionDowngraded
	})
}

// restored marks the excluded fields a remux put back as carried.
func (tc *TagCarry) restored(keys []string) {
	for i, it := range tc.Items {
		if it.Kind == CarryField && it.Disposition == DispositionExcluded && slices.Contains(keys, it.Key) {
			tc.Items[i].Disposition, tc.Items[i].Reason = DispositionCarried, ""
		}
	}
}

// holds reports whether the carry landed an item of kind and key.
func (tc *TagCarry) holds(kind CarryKind, key string) bool {
	return slices.ContainsFunc(tc.Items, func(it CarryItem) bool {
		return it.Kind == kind && it.Key == key && (it.Disposition == DispositionCarried || it.Disposition == DispositionDowngraded)
	})
}

// leftOff marks the field of key as left off by policy for reason, where the
// carry wrote it and the caller then took it back off the output.
func (tc *TagCarry) leftOff(key, reason string) {
	if tc == nil {
		return
	}
	for i, it := range tc.Items {
		if it.Kind == CarryField && it.Key == key && (it.Disposition == DispositionCarried || it.Disposition == DispositionDowngraded) {
			tc.Items[i].Disposition, tc.Items[i].Reason = DispositionExcluded, reason
		}
	}
}

// replace puts it in the place of the excluded field of its key: one a remux
// tried to put back and the output did not take.
func (tc *TagCarry) replace(it CarryItem) {
	for i, have := range tc.Items {
		if have.Kind == CarryField && have.Disposition == DispositionExcluded && have.Key == it.Key {
			tc.Items[i] = it
			return
		}
	}
}
