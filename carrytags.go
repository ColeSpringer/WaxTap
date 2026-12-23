package waxtap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

// ownAudio says what a carry does with the tags that describe the source file
// rather than the work, which WaxLabel's transfer excludes: its audio
// (ReplayGain and R128 gains, encoder stamps and settings, an AcoustID
// fingerprint, mp3gain's record, a FLAC channel mask) and the container an
// earlier copy of it was in (ancestorStamp).
type ownAudio uint8

const (
	ownAudioDrop           ownAudio = iota // a re-encode or cut: the audio changed, the values no longer hold
	ownAudioRestore                        // a whole-file packet copy: every value still holds
	ownAudioRestoreButGain                 // packets copied, loudness moved by the Opus header gain: the gain tags are stale, the rest hold
)

// carryTags copies the input file's embedded metadata (tags, pictures,
// chapters, synced lyrics) onto a freshly written local output. WaxFlow
// rewrites carry no tags, so without this pass every local transcode, remux,
// or cut silently dropped whatever the source held. Like the embed pass it is
// best-effort: a failure warns and leaves valid audio, never failing the
// process; anything dropped or downgraded is reported, never silent.
//
// When a cut changed the timeline (cut non-nil), chapters are remapped onto
// it: shifted by the audio removed before them, dropped when their content was
// removed. Carrying them unmapped would point at removed audio.
//
// own says what to do with the tags that describe the source file, which
// WaxLabel's transfer excludes (ownAudio). Dropping them is right for a
// re-encode or a cut; a whole-file packet copy leaves the audio untouched, so
// the values that describe it still hold and are restored. The third case is
// a copy whose loudness moved anyway, through the Opus header gain: the gain
// family is dropped, since those values state a gain relative to a loudness
// the head no longer delivers and a player honoring them would land off
// target, and everything else of the audio's is restored, since it describes
// packets that did not change. What names a container stays off every output
// (ancestorStamp).
//
// dest is the path warnings name. It differs from outPath when the output is
// staged for an exclusive publish, where outPath is a temp name the user never
// asked for and will never see; "" falls back to outPath.
//
// The carry runs before the publish, so under a renumbering output dest is the
// requested base name and a warning can name it where the file landed one
// number over. Cosmetic, and the alternative is deferring the whole carry until
// after the path is known, which would mean publishing an untagged file first.
//
// joined is how many streams joined into the source hold tags nothing reads,
// as the engine's read of it counted them (media.Loss.JoinedTags). WaxLabel
// reads one stream's, so the output lacks theirs, and the carry says so.
//
// It returns the itemized report Result.TagCarry exposes, nil when no carry
// ran: the same facts the warning tells, one item per field and per set.
func (c *Client) carryTags(ctx context.Context, srcPath, outPath, dest string, cut *appliedCut, own ownAudio, joined int, em *emitter) *TagCarry {
	src, err := waxlabel.ParseFile(ctx, srcPath)
	if err != nil {
		// An unreadable source carried nothing before either, so there is no
		// demonstrable loss to warn about. WaxLabel identifies every format the
		// engine decodes (the APEv2 family, Musepack included, and WMA), so this
		// is a damaged file, not a format gap.
		c.log.Debug("tag carry: source not readable", "path", srcPath, "err", err)
		return nil
	}
	ends, another, err := closingTags(ctx, src, srcPath)
	if another && src.Tags().Len() > 0 {
		// The file opens with a tag, which is the one a reader takes, and the
		// tag it ends with is another recording's: flooring from it would give
		// the output one chapter's title and another's track number. WaxFlow's
		// own floor takes it all the same, the one place the two part.
		ends = &waxlabel.Document{}
	}
	floor := legacyFloorOf(src, ends, own)
	if err != nil && ctx.Err() == nil {
		floor.unread = err.Error()
	}
	out := warnName(dest, outPath)
	warn := func(detail string) { em.warn(WarnTagCarry, detail) }
	tc := &TagCarry{JoinedTags: max(joined, 0)}
	if src.Tags().Len() == 0 && len(src.Pictures()) == 0 && len(src.Chapters()) == 0 && len(src.SyncedLyrics()) == 0 && floor.empty() {
		if tc.JoinedTags == 0 {
			return nil
		}
		// The stream the tags are read from holds none, and others do.
		warn(fmt.Sprintf("no metadata carried to %s: %s", out, joinedTagsNote(tc.JoinedTags, cut != nil)))
		return tc
	}
	failed := func(err error) *TagCarry {
		tc.Error = fmt.Sprintf("could not carry metadata into %s: %v", out, err)
		warn(tc.Error)
		return tc
	}

	dst, err := waxlabel.ParseFile(ctx, outPath)
	if err != nil {
		return failed(err)
	}
	// A cut moved the timeline, so the source's chapters and synced lyrics
	// are remapped onto it ahead of the transfer and handed over as the lists
	// to write, in the same pass as the tags. Carried as they are they would
	// point at removed audio; rewriting them after the transfer, which is what
	// this did before WaxLabel's transfer took a replacement, cost a second
	// metadata write. A set the remap empties goes over as an explicit
	// nothing, which the transfer grades as no item at all.
	tr := src.Transfer()
	var chapters, lyrics *cutRemap
	var srcEnd time.Duration
	if cut == nil {
		if opened, ok := openedAtEnd(src.Chapters(), src.Properties().Duration()); ok {
			tr.SetChapters(opened...)
		}
	} else {
		srcEnd = cmp.Or(src.Properties().Duration(), cut.total)
		if chs := src.Chapters(); len(chs) > 0 {
			kept := remapChaptersOn(chs, cut, chapterDest{step: dst.Capabilities().Chapters.ChapterTimeUnit, srcEnd: srcEnd})
			tr.SetChapters(kept...)
			chapters = &cutRemap{kept: len(kept), removed: len(chs) - len(kept), input: len(chs)}
		}
		if sls := src.SyncedLyrics(); len(sls) > 0 {
			kept, dropped := remapSyncedLyrics(sls, cut)
			tr.SetSyncedLyrics(kept...)
			lyrics = &cutRemap{kept: len(kept), removed: dropped, input: lyricSets(sls)}
		}
	}
	// A source holding nothing this transfer would either carry or lose has
	// nothing to report, and running the write would report a failure about a
	// file nobody asked to tag. That is the shape an empty input leaves: its
	// only tag is an encoder stamp, which a re-encode excludes as its own.
	// Anything the destination would drop is a real loss and still goes
	// through, and a remux still runs whatever the report says, because it
	// restores the very values the transfer excludes.
	//
	// A cut that remapped a set has something to say whatever the report
	// holds, since an emptied replacement is not a report item at all; such a
	// run reports the lines the cut took. Damage the parse found in the source
	// is reported too, since it describes the input rather than the carry: a
	// malformed entry beside nothing but own-audio values would otherwise go
	// unsaid.
	//
	// The dry run costs no write: Transfer.Plan is a pure simulation. A legacy
	// floor is the carry's own write and report, so a source holding one
	// always runs.
	// The one value a re-encode puts back (channelMaskOn); a packet copy
	// puts it back with the rest (restoreOwnAudio).
	var mask []string
	maskStated := false
	if own == ownAudioDrop {
		mask, maskStated = channelMaskOn(src, dst)
	}
	if own == ownAudioDrop && chapters == nil && lyrics == nil && len(unprojectedSourceNotes(src)) == 0 && floor.empty() && tc.JoinedTags == 0 && mask == nil {
		if pre, perr := tr.Plan(dst.Capabilities().Format); perr == nil && nothingToSay(pre) {
			c.log.Debug("tag carry: nothing the output could hold", "from", srcPath, "to", outPath)
			return nil
		}
	}
	plan, report, err := tr.Prepare(dst)
	if err != nil {
		return failed(err)
	}
	postDoc, note, err := executeSaveBack(ctx, plan)
	if err != nil {
		return failed(err)
	}
	tc.Items = carryItems(report)
	notes := transferLosses(report)
	notes = append(notes, unprojectedSourceNotes(src)...)
	if note != "" {
		notes = append(notes, note)
	}

	switch {
	case cut != nil:
		// A plain lyrics field whose lines are LRC is a synced set stored as
		// text, so a cut moves it the same way. This runs after the transfer
		// wrote, re-editing the document it returned, the way restoreOwnAudio
		// does; a cut is always a drop of own-audio values, so the two arms
		// cannot both run and the pass belongs here and nowhere else.
		if dropped, lerr := c.remapLyricText(ctx, postDoc, outPath, src, cut, tc); lerr != nil {
			notes = append(notes, fmt.Sprintf("timed lyric lines could not be remapped: %v", lerr))
		} else if dropped > 0 {
			notes = append(notes, lyricTextDropNote(dropped))
		}
		if chapters != nil {
			tc.remapped(CarryChapters, *chapters, chaptersLanded(report))
		}
		if lyrics != nil {
			landed := lyricsLanded(report)
			tc.remapped(CarrySyncedLyrics, *lyrics, landed)
			// A line the cut took is worth a note where lines landed, and
			// where the cut emptied the set; a set the destination dropped
			// whole says so in its own item.
			if lyrics.removed > 0 && (landed || lyrics.kept == 0) {
				notes = append(notes, lyricsDropNote(lyrics.removed, lyrics.input-lyrics.kept, lyrics.input))
			}
		}
	case own != ownAudioDrop:
		// The one post-transfer fix-up left re-edits the document the
		// transfer returned, the blessed path for writing after an in-place
		// commit (and a no-op plan still returns the unchanged document).
		restored, lost, fixNote, ferr := restoreOwnAudio(ctx, postDoc, outPath, src, report, own == ownAudioRestoreButGain)
		if ferr != nil {
			notes = append(notes, fmt.Sprintf("own-audio tags (ReplayGain and similar) could not be restored: %v", ferr))
		} else {
			tc.restored(restored)
			for _, it := range lost {
				tc.replace(it)
				notes = append(notes, carryItemNote(it))
			}
			if fixNote != "" {
				notes = append(notes, fixNote)
			}
		}
	}

	// A re-encode or cut that kept the channels kept where they play, which a
	// FLAC states in a tag the transfer leaves off with the encoder's stamps.
	if mask != nil {
		held, merr := restoreChannelMask(ctx, outPath, mask)
		if merr != nil {
			notes = append(notes, fmt.Sprintf("the channel layout tag could not be restored: %v", merr))
		}
		maskStated = held
	}
	if maskStated {
		tc.restored([]string{string(channelMaskKey)})
	}

	// What the source's legacy blocks hold is written last, onto a document
	// the fix-ups above may have rewritten, so it reads the output afresh.
	lnotes, lerr := carryLegacy(ctx, outPath, floor, cut, srcEnd, tc)
	if lerr != nil {
		notes = append(notes, fmt.Sprintf("tags from the source's legacy tag block could not be carried: %v", lerr))
	}
	notes = append(notes, lnotes...)
	// A cut moved the timeline a rip's embedded cue sheet indexes, as it moved
	// the chapters'. Nothing here rewrites a sheet, so the tag stays off.
	if cut != nil && tc.holds(CarryField, string(cueSheetKey)) {
		if cerr := clearTag(ctx, outPath, cueSheetKey); cerr != nil {
			notes = append(notes, fmt.Sprintf("the rip's cue sheet tag could not be left off: %v", cerr))
		} else {
			tc.leftOff(string(cueSheetKey), cueSheetReason)
		}
	}
	if tc.JoinedTags > 0 {
		// First, so the cap on the list cannot drop the one line that says
		// whole streams' tags are missing.
		notes = append([]string{joinedTagsNote(tc.JoinedTags, cut != nil)}, notes...)
	}

	if len(notes) > 0 {
		lead := "metadata carried to %s with losses: %s"
		if !tc.landed() {
			// Nothing landed, so a "carried with losses" claim would be
			// false: a source whose only metadata is a chapter set, carried
			// into a format that stores none, or one the cut emptied.
			lead = "no metadata carried to %s: %s"
		}
		warn(fmt.Sprintf(lead, out, strings.Join(capNotes(notes), "; ")))
		return tc
	}
	c.log.Debug("tag carry: metadata carried", "from", srcPath, "to", outPath)
	return tc
}

// joinedTagsNote says the n streams joined into a source whose tags the output
// lacks, in WaxFlow's words for its own outputs. A cut says more: the count is
// the whole input's, since nothing states where a stream begins, and for the
// same reason the tags carried are the one stream's a file's are read from,
// though the cut may have kept another's audio.
func joinedTagsNote(n int, cut bool) string {
	streams := "a joined stream"
	if n > 1 {
		streams = fmt.Sprintf("%d joined streams", n)
	}
	if cut {
		return "the tags of " + streams + " of the input were not read, and those carried are one stream's whatever the cut kept"
	}
	return "the tags of " + streams + " were not read"
}

// cueSheetKey is the tag a ripper embeds a rip's cue sheet under (EAC,
// foobar2000 and CUETools do).
const cueSheetKey tag.Key = "CUESHEET"

// cueSheetReason is why a cut or a split leaves the tag off.
const cueSheetReason = "not carried; the cue sheet indexes the whole rip, and the output holds part of it"

// clearTag removes key from the file at path.
func clearTag(ctx context.Context, path string, key tag.Key) error {
	doc, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		return err
	}
	plan, err := doc.Edit().Clear(key).Prepare()
	if err != nil {
		return err
	}
	_, _, err = executeSaveBack(ctx, plan)
	return err
}

// gainFamily reports whether k states a gain or what it was computed toward:
// the ReplayGain and R128 gains and peaks, and the reference loudness
// metaflac and loudgain write beside them. A copy whose loudness moved leaves
// them all off, since a reference with no gain to read against says nothing.
func gainFamily(k tag.Key) bool {
	return tag.IsReplayGainKey(k) || tag.IsR128GainKey(k) || k == "REPLAYGAIN_REFERENCE_LOUDNESS"
}

// nothingToSay reports whether every piece of a transfer report is one the
// transfer itself declines to move (Excluded: the source's own-audio values,
// an encoder stamp among them). Such a report describes no carry to make and
// no loss to warn about. A Dropped item is a loss the destination imposed and
// is the user's to hear about, so it is not one of these.
func nothingToSay(report waxlabel.TransferReport) bool {
	for _, it := range report.Items {
		if it.Disposition != waxlabel.Excluded {
			return false
		}
	}
	return true
}

// cutRemap is what a cut's remap of one set produced: the pieces handed to
// the transfer (chapters, or lyric sets still holding a line), the pieces the
// cut took (chapters, or lyric lines), and the pieces the source had.
type cutRemap struct {
	kept, removed, input int
}

// lyricSets counts the sets that hold a line, the ones a transfer writes.
func lyricSets(sls []waxlabel.SyncedLyrics) int {
	n := 0
	for _, sl := range sls {
		if len(sl.Lines) > 0 {
			n++
		}
	}
	return n
}

// unprojectedSourceNotes relays the source's read warnings about tag content
// no reader can project (a native key the canonical vocabulary cannot
// represent, a malformed entry): such an item never enters the canonical set,
// so the transfer report cannot account for it and it stays behind on the
// source. iTunes' machine tags are left out (iTunesMachineKeys).
func unprojectedSourceNotes(src *waxlabel.Document) []string {
	var notes []string
	for _, w := range src.Warnings() {
		if w.Code == waxlabel.WarnMalformedTagEntry || (w.Code == waxlabel.WarnInvalidTagKey && !iTunesMachineKeys(w)) {
			notes = append(notes, w.Message)
		}
	}
	return notes
}

// iTunesMachineKeys reports an invalid-tag-key warning about iTunes' encode
// tags alone: iTunSMPB (the gapless trim), iTunNORM (the Sound Check level)
// and iTunPGAP (gapless playback). An MP4 freeform keeps their mixed-case
// names, which fail the canonical key syntax, so every AAC file iTunes,
// fdkaac or WaxFlow writes draws one. They state the source's own encode,
// which an output's encoder states afresh, so they are no loss to report.
// iTunes' content tags (iTunes_CDDB_*, iTunEXTC, iTunMOVI) are a loss no
// encoder restates, so a warning that names one still counts.
func iTunesMachineKeys(w waxlabel.Warning) bool {
	return len(w.NativeNames) > 0 && !slices.ContainsFunc(w.NativeNames, func(n string) bool {
		return n != "iTunSMPB" && n != "iTunNORM" && n != "iTunPGAP"
	})
}

// transferLosses lists a transfer's dropped or downgraded items, one note per
// item. Carried items need no note, and Excluded ones are WaxLabel policy
// (own-audio values whose remux case restoreOwnAudio handles), so both stay
// silent. The caller caps the merged note list (capNotes).
func transferLosses(r waxlabel.TransferReport) []string {
	var notes []string
	for _, it := range r.Items {
		if it.Disposition != waxlabel.Dropped && it.Disposition != waxlabel.Lossy {
			continue
		}
		notes = append(notes, transferItemNote(it))
	}
	return notes
}

// capNotes bounds a note list so a tag-heavy source cannot balloon one warning.
func capNotes(notes []string) []string {
	const maxNotes = 6
	if len(notes) > maxNotes {
		more := len(notes) - (maxNotes - 1)
		notes = append(notes[:maxNotes-1], fmt.Sprintf("and %d more", more))
	}
	return notes
}

func transferItemNote(it waxlabel.TransferItem) string {
	verb := "dropped"
	if it.Disposition == waxlabel.Lossy {
		verb = "downgraded"
	}
	var what string
	switch it.Kind {
	case waxlabel.TransferField:
		what = string(it.Key)
	case waxlabel.TransferPicture:
		what = "1 picture"
		if it.Count != 1 {
			what = fmt.Sprintf("%d pictures", it.Count)
		}
	case waxlabel.TransferChapter:
		what = "chapters"
	default:
		what = "synced lyrics"
	}
	if it.Reason != "" {
		return fmt.Sprintf("%s %s (%s)", what, verb, it.Reason)
	}
	return what + " " + verb
}

// chaptersLanded reports whether the transfer wrote a chapter set (carried or
// downgraded), so a cut's remap has an item on the output to describe; a
// dropped set, or one the cut emptied ahead of the transfer, has none.
func chaptersLanded(r waxlabel.TransferReport) bool {
	for _, it := range r.Items {
		if it.Kind == waxlabel.TransferChapter &&
			(it.Disposition == waxlabel.Carried || it.Disposition == waxlabel.Lossy) {
			return true
		}
	}
	return false
}

// docOrParse returns d, re-parsing path only when the transfer returned no
// document. The contract says that cannot happen on the paths that reach here;
// the parse is the safety net that keeps a fix-up from being skipped.
func docOrParse(ctx context.Context, d *waxlabel.Document, path string) (*waxlabel.Document, error) {
	if d != nil {
		return d, nil
	}
	return waxlabel.ParseFile(ctx, path)
}

// lyricsLanded reports whether the transfer wrote a synced-lyrics set (carried
// or downgraded), for the reason chaptersLanded gives.
func lyricsLanded(r waxlabel.TransferReport) bool {
	for _, it := range r.Items {
		if it.Kind == waxlabel.TransferSyncedLyric &&
			(it.Disposition == waxlabel.Carried || it.Disposition == waxlabel.Lossy) {
			return true
		}
	}
	return false
}

// lyricsDropNote reports lines whose instants the cut removed. setsDropped of
// origSets is how many whole sets were emptied and removed with them: "1 line
// dropped" reads very differently when it was the only line a language had,
// and a document with several languages must say which fraction of them went.
func lyricsDropNote(dropped, setsDropped, origSets int) string {
	note := fmt.Sprintf("%d synced lyric lines pointed at removed audio and were dropped", dropped)
	if dropped == 1 {
		note = "1 synced lyric line pointed at removed audio and was dropped"
	}
	switch {
	case setsDropped == 0:
	case setsDropped == origSets && origSets == 1:
		note += "; the set was dropped"
	case setsDropped == origSets:
		note += fmt.Sprintf("; all %d sets were dropped", origSets)
	default:
		note += fmt.Sprintf("; %d of %d sets were dropped", setsDropped, origSets)
	}
	return note
}

// remapLyricText moves the timed lines of a plain lyrics field through a cut,
// the way a synced set is moved. Some taggers store LRC in the ordinary
// LYRICS/UNSYNCEDLYRICS field rather than in a synced-lyrics structure, and
// carried verbatim those timestamps point at audio the cut removed.
//
// Prose stays verbatim: a value whose lines do not parse as LRC has no
// timestamps to move. It reports how many timed lines the cut dropped.
func (c *Client) remapLyricText(ctx context.Context, postDoc *waxlabel.Document, outPath string, src *waxlabel.Document, cut *appliedCut, tc *TagCarry) (int, error) {
	values, ok := src.Get(tag.Lyrics)
	if !ok {
		return 0, nil
	}
	out, kept, dropped, changed, skippedOffset := remapLyricTexts(values, cut)
	if skippedOffset {
		return dropped, errLyricOffset
	}
	var texts []string
	for i, t := range out {
		if kept[i] {
			texts = append(texts, t)
		}
	}
	// Whether anything moved, not whether anything went: a cut that removes
	// audio before every line drops none of them and shifts all of them, and
	// leaving that value alone would point each timestamp past its own words.
	if !changed {
		return 0, nil
	}
	d, err := docOrParse(ctx, postDoc, outPath)
	if err != nil {
		return dropped, err
	}
	ed := d.Edit()
	if len(texts) == 0 {
		ed.Clear(tag.Lyrics)
	} else {
		ed.Set(tag.Lyrics, texts...)
	}
	plan, err := ed.Prepare()
	if err != nil {
		return dropped, err
	}
	if _, _, err := executeSaveBack(ctx, plan); err != nil {
		return dropped, err
	}
	if dropped > 0 {
		tc.countRemoved(CarryField, string(tag.Lyrics), dropped)
	}
	return dropped, nil
}

// remapLyricTexts moves the timed lines of each lyrics text through a cut
// (remapLRCLines): out[i] is texts[i] rewritten, kept[i] false where the cut
// took every line of it, dropped the timed lines it took, and changed whether
// anything moved. A sheet with an [offset:] tag is left as it is and
// reported: the tag shifts every timestamp and the parser applies it, so
// rewriting the times would bake it in while the tag stayed, and the next
// reader would apply it twice.
func remapLyricTexts(texts []string, cut *appliedCut) (out []string, kept []bool, dropped int, changed, offset bool) {
	out, kept = make([]string, len(texts)), make([]bool, len(texts))
	for i, v := range texts {
		out[i], kept[i] = v, true
		if lrcHasOffset(v) {
			offset = true
			continue
		}
		rewritten, gone, moved := remapLRCLines(v, cut)
		dropped += gone
		changed = changed || moved
		out[i], kept[i] = rewritten, rewritten != "" || !moved
	}
	return out, kept, dropped, changed, offset
}

// errLyricOffset reports a sheet this pass will not touch; see remapLyricText.
var errLyricOffset = errors.New("the sheet carries an [offset:] tag, which shifts every timestamp; its lines were left as they are")

// remapLRCLines moves the timed lines of one LRC sheet through a cut, line by
// line, and returns the rewritten sheet, how many timed lines the cut took,
// and whether anything moved at all.
//
// Everything that is not a timed line is passed through untouched: ID tags
// ([ar:], [ti:]), section headers ([Verse 1]), prose, and blanks all parse to
// no timed line and are kept where they are. Rebuilding the sheet from
// FormatLRC alone would delete every one of them.
//
// Parsing a line at a time is equivalent to parsing the sheet for the values
// here, since the only document-scoped effect is [offset:], which the caller
// has already excluded, and sorting, which does not change a timestamp.
func remapLRCLines(text string, cut *appliedCut) (out string, dropped int, moved bool) {
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, ln := range lines {
		parsed := waxlabel.ParseLRCFull(ln)
		if len(parsed) == 0 {
			kept = append(kept, ln) // not a timed line: leave it exactly as it is
			continue
		}
		remapped, gone := remapSyncedLyrics([]waxlabel.SyncedLyrics{{Lines: parsed}}, cut)
		dropped += gone
		if len(remapped) == 0 {
			moved = true // the cut took the whole line
			continue
		}
		// Compared by time rather than by text: FormatLRC has its own
		// spelling, so a sheet nothing moved would otherwise look rewritten
		// and be written back reformatted for no reason.
		if remapped[0].Lines[0].Time != parsed[0].Time || len(remapped[0].Lines) != len(parsed) {
			moved = true
		}
		kept = append(kept, waxlabel.FormatLRC(remapped[0].Lines))
	}
	if !moved {
		return text, dropped, false
	}
	return strings.Join(kept, "\n"), dropped, true
}

// lrcHasOffset reports an [offset:] tag, which applies to the whole sheet.
func lrcHasOffset(text string) bool {
	for ln := range strings.SplitSeq(text, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "[") && strings.HasPrefix(strings.ToLower(strings.TrimPrefix(t, "[")), "offset:") {
			return true
		}
	}
	return false
}

// lyricTextDropNote is lyricsDropNote for lines stored as LRC in a plain
// lyrics field, where there is no set to report dropped alongside them.
func lyricTextDropNote(dropped int) string {
	if dropped == 1 {
		return "1 timed lyric line in LYRICS pointed at removed audio and was dropped"
	}
	return fmt.Sprintf("%d timed lyric lines in LYRICS pointed at removed audio and were dropped", dropped)
}

// restoreOwnAudio writes back the tags the transfer excluded that describe the
// source's audio. It exists for the whole-file packet copy, where the output's
// packets are the input's and those values still describe them exactly.
// dropGains leaves the gain family out (gainFamily), for a copy whose
// loudness the Opus header gain moved. What names a container is never put
// back (ancestorStamp) and keeps the transfer's exclusion.
//
// It returns the keys the written file holds (restored) and an item for each
// it does not (lost), dropped for the reason the write gave: the output is
// read back, since a writer can take an edit and store none of it.
func restoreOwnAudio(ctx context.Context, doc *waxlabel.Document, path string, src *waxlabel.Document, report waxlabel.TransferReport, dropGains bool) (restored []string, lost []CarryItem, note string, err error) {
	var keys []tag.Key
	for _, it := range report.Items {
		if it.Kind != waxlabel.TransferField || it.Disposition != waxlabel.Excluded || ancestorStamp(it.Key) {
			continue
		}
		if dropGains && gainFamily(it.Key) {
			continue
		}
		keys = append(keys, it.Key)
	}
	if len(keys) == 0 {
		return nil, nil, "", nil
	}
	d, err := docOrParse(ctx, doc, path)
	if err != nil {
		return nil, nil, "", err
	}
	ed := d.Edit()
	counts := map[tag.Key]int{}
	for _, k := range keys {
		if vals, ok := src.Get(k); ok {
			ed.Set(k, vals...)
			counts[k] = len(vals)
		}
	}
	plan, err := ed.Prepare()
	if err != nil {
		return nil, nil, "", err
	}
	out, sr, err := plan.Execute(ctx, waxlabel.SaveBack())
	if err != nil && !sr.Committed {
		return nil, nil, "", err
	}
	// A commit whose later step failed left the bytes in place
	// (executeSaveBack), so the file is graded all the same.
	if err != nil {
		note = "a post-write step failed: " + err.Error()
	}
	if out, err = docOrParse(ctx, out, path); err != nil {
		return nil, nil, "", err
	}
	why := map[tag.Key]string{} // each key the output lacks, and the write's reason once found
	for _, k := range keys {
		if _, asked := counts[k]; !asked {
			continue
		}
		if _, held := out.Get(k); held {
			restored = append(restored, string(k))
		} else {
			why[k] = ""
		}
	}
	// A discard that names lost keys alone is told by their items; any other
	// stays in the note.
	var other []waxlabel.Warning
	for _, w := range plan.Report().Warnings {
		told := waxlabel.IsDiscardWarning(w.Code) && len(w.Keys) > 0 && !slices.ContainsFunc(w.Keys, func(k tag.Key) bool {
			_, lost := why[k]
			return !lost
		})
		if !told {
			other = append(other, w)
			continue
		}
		for _, k := range w.Keys {
			why[k] = w.Message
		}
	}
	for _, k := range keys {
		if reason, gone := why[k]; gone {
			lost = append(lost, CarryItem{Kind: CarryField, Key: string(k), Count: counts[k], Disposition: DispositionDropped,
				Reason: cmp.Or(reason, "the output format has no place for it")})
		}
	}
	return restored, lost, joinSkip(discardNotes(other), note), nil
}

// channelMaskKey is the tag a FLAC states its speaker layout under where the
// layout is not the one its channel count reads as. ffmpeg writes it on a 5.1
// file with back speakers, and reads one without it as having side speakers.
const channelMaskKey tag.Key = "WAVEFORMATEXTENSIBLE_CHANNEL_MASK"

// channelMaskOn says what becomes of the source's channel mask tag on dst, an
// output re-encoded or cut from it, where dst has the source's channel count:
// restore is the tag to put back where dst states none, and stated reports
// that dst already states the source's layout. An encode that folds the
// channels down made the mask wrong, and WaxFlow's FLAC encoder writes one
// itself for a layout that needs it; what is left to put back is a layout
// FLAC takes for its own, 5.1 with back speakers, which the tag alone tells
// from the side pair. WaxFlow's own outputs keep the tag by the same rule.
func channelMaskOn(src, dst *waxlabel.Document) (restore []string, stated bool) {
	vals, ok := src.Get(channelMaskKey)
	if !ok || dst.Properties().First().Channels != src.Properties().First().Channels {
		return nil, false
	}
	if have, has := dst.Get(channelMaskKey); has {
		return nil, slices.EqualFunc(have, vals, sameMask)
	}
	return vals, false
}

// sameMask compares two channel masks as the numbers they spell: ffmpeg
// writes 0xb where WaxFlow writes 0x000B.
func sameMask(a, b string) bool {
	parse := func(s string) (uint64, error) {
		return strconv.ParseUint(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "0x"), 16, 64)
	}
	x, errA := parse(a)
	y, errB := parse(b)
	return errA == nil && errB == nil && x == y
}

// restoreChannelMask writes mask (channelMaskOn), which the transfer
// excluded, onto the output at outPath, and reports whether the output holds
// it once written.
func restoreChannelMask(ctx context.Context, outPath string, mask []string) (bool, error) {
	doc, err := waxlabel.ParseFile(ctx, outPath)
	if err != nil {
		return false, err
	}
	plan, err := doc.Edit().Set(channelMaskKey, mask...).Prepare()
	if err != nil {
		return false, err
	}
	out, _, err := executeSaveBack(ctx, plan)
	if err != nil {
		return false, err
	}
	if out, err = docOrParse(ctx, out, outPath); err != nil {
		return false, err
	}
	_, held := out.Get(channelMaskKey)
	return held, nil
}

// ancestorStamp reports whether k, a key the transfer excludes, names the
// container an earlier copy of the audio was in rather than the audio: an
// MP4's brands, handler and vendor, Android's muxer version, and the
// statistics mkvmerge and MakeMKV keep of a Matroska track. No container
// stores them as tags of its own; ffmpeg writes them into whatever it converts
// such a file to, so on the source they already describe a file that is gone,
// and a packet copy into yet another container has nothing to restore them
// for. WaxLabel exports no predicate that tells them from the stamps of the
// audio, so the names are its own, listed (tag.Key.DescribesOwnAudio's
// container and statistics names).
func ancestorStamp(k tag.Key) bool {
	switch k {
	case "MAJOR_BRAND", "MINOR_VERSION", "COMPATIBLE_BRANDS", "HANDLER_NAME", "VENDOR_ID", "COM.ANDROID.VERSION":
		return true
	}
	name, eng := strings.CutSuffix(string(k), "-ENG")
	switch name {
	case "BPS", "DURATION", "NUMBER_OF_FRAMES", "NUMBER_OF_BYTES":
		return true
	case "SOURCE_ID":
		return eng
	}
	return strings.HasPrefix(name, "_STATISTICS_")
}
