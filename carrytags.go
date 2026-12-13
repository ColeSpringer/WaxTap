package waxtap

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
)

// ownAudio says what a carry does with the tags that describe the source's own
// audio (ReplayGain and R128 gains, encoder stamps, an AcoustID fingerprint),
// which WaxLabel's transfer excludes.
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
// own says what to do with the tags that describe the source's own audio,
// which WaxLabel's transfer excludes (ReplayGain and R128 gains, encoder
// stamps, an AcoustID fingerprint). Dropping them is right for a re-encode or
// a cut; a whole-file packet copy leaves the audio untouched, so those values
// still hold and are restored. The third case is a copy whose loudness moved
// anyway, through the Opus header gain: the gain family is dropped, since
// those values state a gain relative to a loudness the head no longer
// delivers and a player honoring them would land off target, and everything
// else is restored, since it describes packets that did not change.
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
// It returns the itemized report Result.TagCarry exposes, nil when no carry
// ran: the same facts the warning tells, one item per field and per set.
func (c *Client) carryTags(ctx context.Context, srcPath, outPath, dest string, cut *appliedCut, own ownAudio, em *emitter) *TagCarry {
	src, err := waxlabel.ParseFile(ctx, srcPath)
	if err != nil {
		// An unreadable source carried nothing before either, so there is no
		// demonstrable loss to warn about. WaxLabel identifies every format the
		// engine decodes (the APEv2 family, Musepack included, and WMA), so this
		// is a damaged file, not a format gap.
		c.log.Debug("tag carry: source not readable", "path", srcPath, "err", err)
		return nil
	}
	floor := legacyFloorOf(src, own)
	if src.Tags().Len() == 0 && len(src.Pictures()) == 0 && len(src.Chapters()) == 0 && len(src.SyncedLyrics()) == 0 && floor.empty() {
		return nil
	}
	out := warnName(dest, outPath)
	warn := func(detail string) { em.warn(WarnTagCarry, detail) }
	tc := &TagCarry{}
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
	if own == ownAudioDrop && chapters == nil && lyrics == nil && len(unprojectedSourceNotes(src)) == 0 && floor.empty() {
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
		restored, fixNote, ferr := restoreOwnAudio(ctx, postDoc, outPath, src, report, own == ownAudioRestoreButGain)
		if ferr != nil {
			notes = append(notes, fmt.Sprintf("own-audio tags (ReplayGain and similar) could not be restored: %v", ferr))
		} else {
			tc.restored(restored)
			if fixNote != "" {
				notes = append(notes, fixNote)
			}
		}
	}

	// What the source's legacy blocks hold is written last, onto a document
	// the fix-ups above may have rewritten, so it reads the output afresh.
	lnotes, lerr := carryLegacy(ctx, outPath, floor, cut, srcEnd, tc)
	if lerr != nil {
		notes = append(notes, fmt.Sprintf("tags from the source's legacy tag block could not be carried: %v", lerr))
	}
	notes = append(notes, lnotes...)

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

// restoreOwnAudio writes back the own-audio tags the transfer excluded. It
// exists for the whole-file packet copy, where the output's packets are the
// input's and the excluded values still describe them exactly. dropGains
// leaves the ReplayGain and R128 families out, for a copy whose loudness the
// Opus header gain moved. It returns the keys it put back.
func restoreOwnAudio(ctx context.Context, doc *waxlabel.Document, path string, src *waxlabel.Document, report waxlabel.TransferReport, dropGains bool) ([]string, string, error) {
	var keys []tag.Key
	for _, it := range report.Items {
		if it.Kind != waxlabel.TransferField || it.Disposition != waxlabel.Excluded {
			continue
		}
		// WaxLabel's own predicates, the ones DescribesOwnAudio is built
		// from, so the gain family cannot drift apart from the set the
		// transfer excluded.
		if dropGains && (tag.IsReplayGainKey(it.Key) || tag.IsR128GainKey(it.Key)) {
			continue
		}
		keys = append(keys, it.Key)
	}
	if len(keys) == 0 {
		return nil, "", nil
	}
	d, err := docOrParse(ctx, doc, path)
	if err != nil {
		return nil, "", err
	}
	ed := d.Edit()
	var restored []string
	for _, k := range keys {
		if vals, ok := src.Get(k); ok {
			ed.Set(k, vals...)
			restored = append(restored, string(k))
		}
	}
	plan, err := ed.Prepare()
	if err != nil {
		return nil, "", err
	}
	_, note, err := executeSaveBack(ctx, plan)
	if err != nil {
		return nil, "", err
	}
	return restored, note, nil
}
