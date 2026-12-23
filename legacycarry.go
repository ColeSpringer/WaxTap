package waxtap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"
	wlerr "github.com/colespringer/waxlabel/waxerr"
)

// legacyFloor is what a source's legacy tag blocks hold that its own tags do
// not: an MP3 whose one tag is ID3v1, an APEv2 tag behind an MP3 or FLAC
// stream, a stray ID3v2 tag ahead of any file (mid3v2 pointed at an M4A,
// EAC's ID3 option on a FLAC), with that block's pictures, chapters and
// synced lyrics. WaxLabel's canonical view leaves them out, since a tagger
// editing in place keeps the block, so its transfer carries none of them; an
// output is a fresh file without the block, so the carry writes them after
// the transfer wherever the source's own tags lack them. The rules are
// WaxFlow's (cli/label's legacyFloor), so a file both tools convert comes
// out the same, but for joined files that open with a tag, where the tag
// they end with is another recording's and fills nothing here (carryTags).
type legacyFloor struct {
	keys   []tag.Key // floored keys, in floor order
	values map[tag.Key][]string
	// comments and lyrics are a floored COMMENT's or LYRICS's items, when
	// one has a description or a language to carry.
	comments []waxlabel.Comment
	lyrics   []waxlabel.Lyrics
	excluded []CarryItem // own-audio values the run's audio no longer matches
	pictures []waxlabel.Picture
	chapters []waxlabel.Chapter
	synced   []waxlabel.SyncedLyrics
	// uncarried is legacy content no accessor returns
	// (Document.HasUncarriedLegacyContent): a Lyrics3 block, a frame or item
	// no reader carries whole.
	uncarried bool
	// unread is why the tags the source ends with could not be read
	// (closingTags), "" where they were.
	unread string
}

// writes reports whether the floor has anything to write.
func (f legacyFloor) writes() bool {
	return len(f.keys) > 0 || len(f.pictures) > 0 || len(f.chapters) > 0 || len(f.synced) > 0
}

// empty reports whether the floor has nothing to write or report.
func (f legacyFloor) empty() bool {
	return !f.writes() && len(f.excluded) == 0 && !f.uncarried && f.unread == ""
}

// legacyFloorOf reads src's legacy floor. A value the source's own tags hold
// wins, and of the legacy blocks the first kind to hold a key gives every
// value it has of it (legacyRank); a track or disc total goes only beside the
// number it counts (totalAgrees). own says which own-audio values still hold,
// as for the transfer's (ownAudio). ends is the document the legacy blocks
// are read from (closingTags): src itself for any file but MP3 or ADTS files
// joined end to end.
func legacyFloorOf(src, ends *waxlabel.Document, own ownAudio) legacyFloor {
	f := legacyFloor{values: map[tag.Key][]string{}, uncarried: ends.HasUncarriedLegacyContent()}
	fams := ends.Families()
	if !ends.HasOpaqueLegacyContent() && !slices.ContainsFunc(fams, func(v waxlabel.FamilyValue) bool { return v.Legacy }) {
		return f
	}
	canonical := src.Tags()
	held := func(k tag.Key) []string {
		if vs, ok := f.values[k]; ok {
			return vs
		}
		vs, _ := canonical.Get(k)
		return vs
	}
	from := map[tag.Key]waxlabel.Family{}
	ranked := slices.Clone(fams)
	slices.SortStableFunc(ranked, func(a, b waxlabel.FamilyValue) int { return legacyRank(a.Family) - legacyRank(b.Family) })
	// Totals after the numbers, so each is held to the number it sits beside.
	for _, totals := range [2]bool{false, true} {
		for _, v := range ranked {
			if !v.Legacy || v.Targeted || len(v.Values) == 0 || (numberOf(v.Key) != "") != totals {
				continue
			}
			k := v.Key
			if fam, floored := from[k]; floored {
				if fam != v.Family {
					continue
				}
			} else {
				if canonical.Has(k) || !totalAgrees(held, from, fams, v) {
					continue
				}
				if ownAudioLeftOff(k, own) {
					if !slices.ContainsFunc(f.excluded, func(it CarryItem) bool { return it.Key == string(k) }) {
						f.excluded = append(f.excluded, CarryItem{Kind: CarryField, Key: string(k), Count: len(distinct(v.Values)),
							Disposition: DispositionExcluded, Reason: ownAudioLegacyReason})
					}
					continue
				}
				from[k] = v.Family
				f.keys = append(f.keys, k)
			}
			for _, val := range v.Values {
				if !slices.Contains(f.values[k], val) {
					f.values[k] = append(f.values[k], val)
				}
			}
		}
	}

	legacy := ends.LegacyContent()
	if fam, ok := from[tag.Comment]; ok {
		f.comments = qualifiedItems(legacyItems(legacy, fam, func(l waxlabel.LegacyContent) []waxlabel.Comment { return l.Comments }), legacyFiller(fam))
	}
	if fam, ok := from[tag.Lyrics]; ok {
		f.lyrics = qualifiedItems(legacyItems(legacy, fam, func(l waxlabel.LegacyContent) []waxlabel.Lyrics { return l.Lyrics }), legacyFiller(fam))
	}
	// Each picture role the source's own pictures lack, from the first block
	// in file order to hold it, every picture of it that block has.
	roles := map[waxlabel.PictureType]bool{}
	for _, p := range src.Pictures() {
		roles[p.Type] = true
	}
	for _, l := range legacy {
		given := map[waxlabel.PictureType]bool{}
		for _, p := range l.Pictures {
			if !roles[p.Type] || given[p.Type] {
				given[p.Type] = true
				f.pictures = append(f.pictures, p)
			}
		}
		for t := range given {
			roles[t] = true
		}
	}
	// A list is read whole from one block, the first to hold one.
	if len(src.Chapters()) == 0 {
		f.chapters = firstLegacy(legacy, func(l waxlabel.LegacyContent) []waxlabel.Chapter { return l.Chapters })
	}
	if len(src.SyncedLyrics()) == 0 {
		f.synced = firstLegacy(legacy, func(l waxlabel.LegacyContent) []waxlabel.SyncedLyrics { return l.SyncedLyrics })
	}
	return f
}

// stretch is one of the stretches WaxLabel reads an MP3 or ADTS file as, and
// where in the file it begins: a tag, the audio, or bytes it knows for
// neither.
type stretch struct {
	waxlabel.NativeEntry
	at int64
}

func (s stretch) end() int64  { return s.at + int64(s.Size) }
func (s stretch) ape() bool   { return strings.HasPrefix(s.Kind, "APEv") }
func (s stretch) audio() bool { return strings.HasSuffix(s.Kind, " audio") }
func (s stretch) bytes() bool { return s.Kind == "trailing bytes" }

// stretchesOf is the stretches of an MP3 or ADTS file size bytes long. Both
// are a run of frames and no more, so files of one joined end to end play on,
// and WaxLabel, which looks for one stream and its tags, tells what lies
// between two as best it can.
func stretchesOf(doc *waxlabel.Document, size int64) []stretch {
	native := doc.Native()
	if native == nil {
		return nil
	}
	var out []stretch
	for _, e := range slices.Backward(native.Describe()) {
		if strings.HasPrefix(e.Kind, " ") {
			continue // a part of the entry above it
		}
		size -= int64(e.Size)
		out = append(out, stretch{e, size})
	}
	slices.Reverse(out)
	return out
}

const (
	// lastFrames is how much of a joined file's audio closingTags reads,
	// enough for the four frames in a row WaxLabel knows a stream cut out of a
	// file by.
	lastFrames = 8 << 10
	// maxClosings bounds the stretches closingTags tries for the last audio.
	maxClosings = 4
)

// closingTags is the document a source's legacy blocks are read from: doc, the
// file at path as parsed, or, where MP3 or ADTS files joined end to end left
// an APEv2 tag between them, the file's last frames and what is behind them.
// mp3gain and other taggers put such a tag behind each file. WaxLabel lists
// every one it finds as a tag behind the audio and does not say which a value
// is of, so the floor would give a chapter book every chapter's title at once,
// where a player takes the one the file ends with. The rule is WaxFlow's
// (cli/label's closing). another reports that the document returned is not
// doc: the tags are another stream's than the one the file opens with. With an
// error the document is empty.
func closingTags(ctx context.Context, doc *waxlabel.Document, path string) (ends *waxlabel.Document, another bool, err error) {
	warned := func(code waxlabel.WarningCode) bool {
		return slices.ContainsFunc(doc.Warnings(), func(w waxlabel.Warning) bool { return w.Code == code })
	}
	if f := doc.Format(); f != waxlabel.FormatMP3 && f != waxlabel.FormatAAC || !warned(waxlabel.WarnLegacyAPE) && !warned(waxlabel.WarnTrailingBytes) {
		return doc, false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return &waxlabel.Document{}, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return &waxlabel.Document{}, false, err
	}
	all := stretchesOf(doc, fi.Size())
	to := fi.Size()
	for i, tries := len(all)-1, 0; i > 0 && tries < maxClosings; i-- {
		s := all[i]
		if !s.audio() && !s.bytes() {
			continue
		}
		if !slices.ContainsFunc(all[:i], stretch.ape) {
			break
		}
		tries++
		at := max(s.at, s.end()-lastFrames)
		last, err := waxlabel.Parse(ctx, io.NewSectionReader(f, at, to-at), waxlabel.WithUnmeasuredAudio())
		switch {
		case err == nil && !slices.ContainsFunc(last.Warnings(), func(w waxlabel.Warning) bool { return w.Code == waxlabel.WarnNoAudioFrames }):
			return last, true, nil
		case err != nil && !errors.Is(err, wlerr.ErrUnsupportedFormat) && !errors.Is(err, wlerr.ErrInvalidData):
			return &waxlabel.Document{}, false, err
		}
		// No stream: bytes behind the tags the file ends with, or a tag
		// WaxLabel does not look for there. It knows no cut stream in front
		// of such bytes, so the next try leaves them out.
		if to == s.end() {
			to = s.at
		}
	}
	return doc, false, nil
}

// distinct is vs with each value once, in order.
func distinct(vs []string) []string {
	var out []string
	for _, v := range vs {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// ownAudioLeftOff reports whether a legacy value of key k stays off the
// output under own, as the transfer's own-audio exclusion and
// restoreOwnAudio decide for the source's own tags.
func ownAudioLeftOff(k tag.Key, own ownAudio) bool {
	if !k.DescribesOwnAudio() {
		return false
	}
	switch own {
	case ownAudioRestore:
		return ancestorStamp(k)
	case ownAudioRestoreButGain:
		return ancestorStamp(k) || gainFamily(k)
	}
	return true
}

// legacyRank orders the kinds of legacy block: a stray ID3v2 tag ahead of
// the stream, then an APEv2 tag behind it, then ID3v1, whose 30-byte fields
// cut what the others hold whole. That is file order in every layout taggers
// write, the order LegacyContent gives pictures in, so a file's values and
// pictures come from the same block.
func legacyRank(f waxlabel.Family) int {
	switch f {
	case waxlabel.FamilyID3v2:
		return 0
	case waxlabel.FamilyAPEv2:
		return 1
	case waxlabel.FamilyID3v1:
		return 3
	}
	return 2
}

// numberOf is the number key a track or disc total counts, "" for any other
// key.
func numberOf(total tag.Key) tag.Key {
	switch total {
	case tag.TrackTotal:
		return tag.TrackNumber
	case tag.DiscTotal:
		return tag.DiscNumber
	}
	return ""
}

// totalAgrees reports whether a legacy block's track or disc total may sit
// beside the number the output will hold (held). A block stating a number of
// its own counts that numbering, so one of its numbers must be the one held;
// a block stating none may stand beside the source's own number, but not
// beside one floored from another block (from), which nothing ties it to.
// Any other key agrees.
func totalAgrees(held func(tag.Key) []string, from map[tag.Key]waxlabel.Family, fams []waxlabel.FamilyValue, v waxlabel.FamilyValue) bool {
	number := numberOf(v.Key)
	have := held(number)
	if number == "" || len(have) == 0 {
		return true
	}
	stated := false
	for _, g := range fams {
		if !g.Legacy || g.Family != v.Family || g.Key != number {
			continue
		}
		stated = true
		for _, n := range g.Values {
			if slices.ContainsFunc(have, func(h string) bool { return sameNumber(h, n) }) {
				return true
			}
		}
	}
	_, floored := from[number]
	return !stated && !floored
}

// sameNumber compares two track or disc numbers as numbers, "03" being 3.
func sameNumber(a, b string) bool {
	x, errA := strconv.Atoi(strings.TrimSpace(a))
	y, errB := strconv.Atoi(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return a == b
	}
	return x == y
}

// firstLegacy is the list of the first legacy block in file order to hold
// one.
func firstLegacy[T any](legacy []waxlabel.LegacyContent, list func(waxlabel.LegacyContent) []T) []T {
	for _, l := range legacy {
		if items := list(l); len(items) > 0 {
			return items
		}
	}
	return nil
}

// legacyItems is the items the legacy blocks of family fam hold, in file
// order: the blocks a floored value came from.
func legacyItems[T any](legacy []waxlabel.LegacyContent, fam waxlabel.Family, list func(waxlabel.LegacyContent) []T) []T {
	var out []T
	for _, l := range legacy {
		if l.Family == fam {
			out = append(out, list(l)...)
		}
	}
	return out
}

// legacyFiller is the language a legacy block's format writes for a text
// given none (ID3's eng); read back, it says nothing about the text. Only an
// ID3v2 block holds text items.
func legacyFiller(fam waxlabel.Family) string {
	if fam == waxlabel.FamilyID3v2 {
		return waxlabel.CapabilitiesFor(waxlabel.FormatMP3).TextDefaultLanguage()
	}
	return ""
}

// qualifiedItems is items with a filler language cleared, or nil when none
// then has a description or a language to carry, so a plain value is set as
// one.
func qualifiedItems[T ~struct{ Text, Description, Language string }](items []T, filler string) []T {
	type item = struct{ Text, Description, Language string }
	out := make([]T, len(items))
	qualified := false
	for i, it := range items {
		x := item(it)
		if filler != "" && strings.EqualFold(x.Language, filler) {
			x.Language = ""
		}
		qualified = qualified || x.Description != "" || x.Language != ""
		out[i] = T(x)
	}
	if !qualified {
		return nil
	}
	return out
}

// legacyUncarriedNote is the note for legacy content no accessor returns.
const legacyUncarriedNote = "a legacy tag block holds content that is not carried (a Lyrics3 block, or a frame or item no reader carries whole)"

// ownAudioLegacyReason is the reason an own-audio legacy value stays off,
// in the transfer's words for its own.
const ownAudioLegacyReason = "not transferred; describes this file, not the work, so the destination keeps whatever it already had for this key"

// carryLegacy writes the floor onto the output at outPath after the transfer
// and records each piece's fate on tc, graded by what the output holds once
// written. A cut remaps the floor's chapters, synced lyrics and LRC-timed
// LYRICS as it remaps the source's own; srcEnd is the source's length. It
// returns the notes the carry warning tells.
func carryLegacy(ctx context.Context, outPath string, floor legacyFloor, cut *appliedCut, srcEnd time.Duration, tc *TagCarry) ([]string, error) {
	var notes []string
	for _, it := range floor.excluded {
		tc.insert(it)
	}
	if floor.uncarried {
		notes = append(notes, legacyUncarriedNote)
	}
	if floor.unread != "" {
		notes = append(notes, "the tags the file ends with were not read: "+floor.unread)
	}
	if !floor.writes() {
		return notes, nil
	}
	doc, err := waxlabel.ParseFile(ctx, outPath)
	if err != nil {
		return notes, err
	}
	values := maps.Clone(floor.values)
	lyrics := floor.lyrics
	chapters, synced := floor.chapters, floor.synced
	lyricsRemoved := 0
	if cut != nil {
		chapters = remapChaptersOn(chapters, cut, chapterDest{step: doc.Capabilities().Chapters.ChapterTimeUnit, srcEnd: srcEnd})
		synced, _ = remapSyncedLyrics(synced, cut)
		if vs, ok := values[tag.Lyrics]; ok {
			texts := vs
			if lyrics != nil {
				texts = textsOf(lyrics)
			}
			out, kept, gone, changed, offset := remapLyricTexts(texts, cut)
			switch {
			case offset:
				notes = append(notes, "timed lyric lines from a legacy tag could not be remapped: "+errLyricOffset.Error())
			case changed:
				values[tag.Lyrics], lyrics = keptTexts(out, kept), keptItems(lyrics, out, kept)
				lyricsRemoved = gone
				if gone > 0 {
					notes = append(notes, lyricTextDropNote(gone))
				}
			}
		}
	}
	before := doc.Pictures()
	ed := doc.Edit()
	for _, k := range floor.keys {
		switch {
		case len(values[k]) == 0:
			// A cut took every timed line of it; nothing is written.
		case k == tag.Comment && floor.comments != nil:
			ed.SetComments(floor.comments...)
		case k == tag.Lyrics && lyrics != nil:
			ed.SetLyrics(lyrics...)
		default:
			ed.Set(k, values[k]...)
		}
	}
	for _, p := range floor.pictures {
		ed.AddPicture(p)
	}
	if len(chapters) > 0 {
		ed.SetChapters(chapters...)
	}
	if len(synced) > 0 {
		ed.SetSyncedLyrics(synced...)
	}
	// The items came off the source, so a field or picture the output cannot
	// take is dropped and reported rather than failing the carry, as the
	// transfer drops one.
	plan, err := ed.Prepare(waxlabel.WithAllowUnsupportedDrop(), waxlabel.WithUnrecognizedPictures(), waxlabel.WithAllowUnwritableDrop())
	if err != nil {
		return notes, err
	}
	out, note, err := executeSaveBack(ctx, plan)
	if err != nil {
		return notes, err
	}
	if out, err = docOrParse(ctx, out, outPath); err != nil {
		return notes, err
	}
	dropped := func(k tag.Key) string {
		for _, w := range plan.Report().Warnings {
			if waxlabel.IsDiscardWarning(w.Code) && (k == "" || slices.Contains(w.Keys, k)) {
				return w.Message
			}
		}
		return "the output format has no place for it"
	}
	var items []CarryItem
	for _, k := range floor.keys {
		want := values[k]
		it := CarryItem{Kind: CarryField, Key: string(k), Count: len(want)}
		if k == tag.Lyrics && lyricsRemoved > 0 {
			it.Removed = lyricsRemoved
		}
		switch got, ok := out.Get(k); {
		case len(want) == 0:
			it.Count, it.Disposition = len(floor.values[k]), DispositionRemoved
		case !ok:
			it.Disposition, it.Reason = DispositionDropped, dropped(k)
		case !sameValues(k, got, want):
			it.Disposition, it.Reason = DispositionDowngraded, "stored with another value than the source's legacy tag gives"
		}
		items = append(items, it)
	}
	items = append(items, gradePictures(floor.pictures, before, out.Pictures(), dropped(""))...)
	for _, set := range []struct {
		kind   CarryKind
		n      int
		landed bool
	}{
		{CarryChapters, len(chapters), len(out.Chapters()) > 0},
		{CarrySyncedLyrics, len(synced), len(out.SyncedLyrics()) > 0},
	} {
		switch {
		case set.n == 0:
		case set.landed:
			items = append(items, CarryItem{Kind: set.kind, Count: set.n})
		default:
			items = append(items, CarryItem{Kind: set.kind, Count: set.n, Disposition: DispositionDropped, Reason: dropped("")})
		}
	}
	for _, it := range items {
		tc.insert(it)
		if it.Disposition == DispositionDowngraded || it.Disposition == DispositionDropped {
			notes = append(notes, carryItemNote(it))
		}
	}
	if note != "" {
		notes = append(notes, note)
	}
	return notes, nil
}

// sameValues reports whether the output holds a field as the legacy tag gave
// it: the same values, a number compared as a number (an MP4 trkn reads "03"
// back as "3").
func sameValues(k tag.Key, got, want []string) bool {
	if !tag.IsNumericKey(k) {
		return slices.Equal(got, want)
	}
	return slices.EqualFunc(got, want, sameNumber)
}

// gradePictures grades the floor's pictures by the output's: each is found
// by its bytes among the pictures the write added (those of after not in
// before), carried where its role and description came through, downgraded
// where the output stored another (MP4 keeps no roles), and dropped where it
// is not there.
func gradePictures(floor, before, after []waxlabel.Picture, why string) []CarryItem {
	if len(floor) == 0 {
		return nil
	}
	added := slices.Clone(after)
	for _, p := range before {
		if i := slices.IndexFunc(added, func(q waxlabel.Picture) bool { return bytes.Equal(q.Data, p.Data) && q.Type == p.Type }); i >= 0 {
			added = slices.Delete(added, i, i+1)
		}
	}
	var carried, downgraded, missing int
	for _, p := range floor {
		exact := slices.IndexFunc(added, func(q waxlabel.Picture) bool {
			return bytes.Equal(q.Data, p.Data) && q.Type == p.Type && q.Description == p.Description
		})
		if exact >= 0 {
			carried++
			added = slices.Delete(added, exact, exact+1)
			continue
		}
		if i := slices.IndexFunc(added, func(q waxlabel.Picture) bool { return bytes.Equal(q.Data, p.Data) }); i >= 0 {
			downgraded++
			added = slices.Delete(added, i, i+1)
			continue
		}
		missing++
	}
	var items []CarryItem
	if carried > 0 {
		items = append(items, CarryItem{Kind: CarryPictures, Count: carried})
	}
	if downgraded > 0 {
		items = append(items, CarryItem{Kind: CarryPictures, Count: downgraded, Disposition: DispositionDowngraded,
			Reason: "stored with another role or description than the source's legacy tag gives"})
	}
	if missing > 0 {
		items = append(items, CarryItem{Kind: CarryPictures, Count: missing, Disposition: DispositionDropped, Reason: why})
	}
	return items
}

// textsOf is the texts of items.
func textsOf[T ~struct{ Text, Description, Language string }](items []T) []string {
	type item = struct{ Text, Description, Language string }
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = item(it).Text
	}
	return out
}

// keptTexts is texts where kept.
func keptTexts(texts []string, kept []bool) []string {
	var out []string
	for i, t := range texts {
		if kept[i] {
			out = append(out, t)
		}
	}
	return out
}

// keptItems is items with each text replaced by texts[i], those kept alone;
// nil items stay nil.
func keptItems(items []waxlabel.Lyrics, texts []string, kept []bool) []waxlabel.Lyrics {
	if items == nil {
		return nil
	}
	var out []waxlabel.Lyrics
	for i, it := range items {
		if kept[i] {
			it.Text = texts[i]
			out = append(out, it)
		}
	}
	return out
}

// carryItemNote is transferItemNote for an item the carry graded itself.
func carryItemNote(it CarryItem) string {
	verb := "dropped"
	if it.Disposition == DispositionDowngraded {
		verb = "downgraded"
	}
	what := it.Key
	switch it.Kind {
	case CarryPictures:
		what = "1 picture"
		if it.Count != 1 {
			what = fmt.Sprintf("%d pictures", it.Count)
		}
	case CarryChapters:
		what = "chapters"
	case CarrySyncedLyrics:
		what = "synced lyrics"
	}
	if it.Reason != "" {
		return fmt.Sprintf("%s %s (%s)", what, verb, it.Reason)
	}
	return what + " " + verb
}
