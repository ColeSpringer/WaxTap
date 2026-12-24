package waxtap

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/colespringer/waxlabel"
	"github.com/colespringer/waxlabel/tag"

	"github.com/colespringer/waxtap/v3/internal/cutrange"
	"github.com/colespringer/waxtap/v3/internal/media"
)

// JoinedStream is one of the streams joined end to end in a local input, where
// the output plays it: a song of a chained Ogg recording of a radio stream, or
// one of the MP3 or ADTS files an input was joined from.
type JoinedStream struct {
	// Start is where the output plays it, and Duration for how long, all the
	// spans a cut keeps of it together. A crossfade overlaps the two streams it
	// blends.
	Start, Duration time.Duration
	// ByteStart and ByteEnd bound its bytes in the input, [ByteStart,
	// ByteEnd): a file of its own, tags and all.
	ByteStart, ByteEnd int64
	// TagsUnread says it holds tags the output was not given.
	// [TagCarry.JoinedTags] counts such streams, leaving out those a cut keeps
	// little of.
	TagsUnread bool
}

// tagSource is what a carry reads an input's metadata from.
type tagSource struct {
	path string
	size int64 // of the file at path
	// src holds the tags, pictures, chapters and synced lyrics to carry, and
	// ends the legacy tag blocks that go with them (legacyFloorOf). src is nil
	// for an input WaxLabel cannot read.
	src, ends *waxlabel.Document
	// cut is the cut as src's own timeline sees it, nil for an uncut output.
	cut *appliedCut
	// book is the input where src is one of the files joined into it, and what
	// the tag in front says is of them all: its fields, which go with the file's
	// own (bookFloor), where bookTags says so, and where bookChapters does its
	// chapters, which go in place of the file's. bookCut is the cut on its
	// timeline.
	book                   *waxlabel.Document
	bookCut                *appliedCut
	bookTags, bookChapters bool
	// joined is the streams joined into the input, Unread saying of each that
	// it holds tags src lacks, and unread how many of those the output holds a
	// real part of (TagCarry.JoinedTags).
	joined []media.JoinedStream
	unread int
	// several says that a stream joined into the input holds tags of its own, so
	// what the tag behind one says of its audio, a level, is not true of the
	// others'.
	several bool
	// own says the output is one of the joined streams, whose own tags src's
	// are.
	own bool
	// err is why ends could not be read, nil where it was.
	err error
}

// joinedStreams is played, an output's joined streams, as its result lists them,
// each once. Under a millisecond of one is what a cut point read off a rounded
// position leaves, and no stream of the output's.
func (ts tagSource) joinedStreams(played []media.JoinedStream) []JoinedStream {
	var out []JoinedStream
	for i := 0; i < len(played); {
		s := played[i]
		end := s.Start + s.Duration
		for i++; i < len(played) && played[i].Offset == s.Offset; i++ {
			end = max(end, played[i].Start+played[i].Duration)
		}
		if end-s.Start < time.Millisecond {
			continue
		}
		if s.End < 0 { // no read met it
			s.End = ts.size
		}
		out = append(out, JoinedStream{Start: s.Start, Duration: end - s.Start, ByteStart: s.Offset, ByteEnd: s.End,
			TagsUnread: slices.ContainsFunc(ts.joined, func(j media.JoinedStream) bool { return j.Offset == s.Offset && j.Unread })})
	}
	return out
}

// readTagSource reads what a carry takes of the input at path. joined is the
// streams joined into it, whole, on the input's timeline, nil for a file of one.
//
// An output that holds most of every one is tagged as the file is: from the tag
// it opens with, or, of MP3 or ADTS files joined, the APEv2 or ID3v1 one it ends
// with where it opens with none. Any other cut is tagged from the stream it is
// of (taggingStream), read as the file its bytes are.
//
// The tag in front of joined MP3 or ADTS files may be the whole's, given to it
// once it was joined, as a book of chapters is tagged. A cut that still holds
// several of them carries it then, and so does one of a file that has none of its
// own. One of a file that has is that file by its title, and of the book by the
// rest (bookFloor).
func (c *Client) readTagSource(ctx context.Context, path string, joined []media.JoinedStream, cut *appliedCut) tagSource {
	ts, err := readTags(ctx, path, joined, cut)
	if err != nil {
		// An unreadable source carried nothing before either, so there is no
		// demonstrable loss to warn about. WaxLabel identifies every format the
		// engine decodes (the APEv2 family, Musepack included, and WMA), so this
		// is a damaged file, not a format gap.
		c.log.Debug("tag carry: source not readable", "from", path, "err", err)
		return tagSource{path: path, size: fileSize(path), joined: joined, cut: cut}
	}
	return ts
}

func readTags(ctx context.Context, path string, joined []media.JoinedStream, cut *appliedCut) (tagSource, error) {
	file, err := waxlabel.ParseFile(ctx, path)
	if err != nil {
		return tagSource{}, err
	}
	ts := tagSource{path: path, size: fileSize(path), src: file, ends: file, cut: cut, joined: slices.Clone(joined)}
	if len(joined) == 0 {
		ts.ends, ts.err = closingTags(ctx, path, file, 0, ts.size)
		return ts, nil
	}
	// part reads one stream, doc nil where it cannot, and the tags it ends with.
	part := func(i int) (doc, ends *waxlabel.Document, err error) {
		from, to := joined[i].Offset, joined[i].End
		if to < 0 { // no read met it: the file's last
			to = ts.size
		}
		if doc, err = parsePart(ctx, path, from, to); err != nil {
			return nil, &waxlabel.Document{}, err
		}
		ends, err = closingTags(ctx, path, doc, from, to)
		return doc, ends, err
	}

	// An Ogg link's tags are always its own. The tag in front of MP3 or ADTS files
	// is the whole's where no file has one of its own, and where the first still
	// ends with a tag of another recording, or the chapters in front go on behind
	// that file, or the title there is the album's, or the tag at the end of the
	// input repeats it, as a tagger writes both, and the last file's own does not.
	front, bare, last := speaks(file), ofFrames(file), len(joined)-1
	repeated := func() bool {
		doc, ends, err := part(last)
		return err == nil && endsWithTitleOf(file, ends) && !sameTitle(file, doc)
	}
	ts.several = slices.ContainsFunc(joined, func(s media.JoinedStream) bool { return s.Unread })
	listed := bare && runsPast(file.Chapters(), joined[0].Duration)
	whole := bare && (!ts.several || front && (joined[0].Unread || listed || titledAsAlbum(file) || repeated()))

	// reads is the stream whose tags a reader of the whole file takes, -1 for
	// none. The tag the input ends with goes with the one in front where no file
	// has any of its own. Else it is the last file's, or repeats the one in front.
	reads := -1
	switch {
	case !bare:
		if front {
			reads = 0
		}
	case !front:
		if _, ts.ends, ts.err = part(last); ts.several && legacySpeaks(ts.ends) {
			reads = last
		}
	case !ts.several:
		if playedEnd(ctx, path, file, ts.size) < ts.size {
			ts.ends = &waxlabel.Document{}
		}
	case joined[0].Unread:
		ts.ends = &waxlabel.Document{}
	default:
		if _, ts.ends, ts.err = part(0); !whole {
			reads = 0
		}
	}

	from, held, own := taggingStream(joined, cut, reads, whole)
	if from >= 0 {
		s := joined[from]
		if ts.src, ts.ends, ts.err = part(from); ts.src == nil {
			return tagSource{}, ts.err
		}
		ts.cut, ts.own = cut.on(cutrange.Range{Start: s.Start, End: s.Start + s.Duration}), own
		ts.book, ts.bookCut, ts.bookTags, ts.bookChapters = file, cut, whole, listed
	} else {
		from = reads
	}
	for i := range ts.joined {
		ts.joined[i].Unread = i != from && (joined[i].Unread || i == reads)
	}
	for _, i := range held {
		if ts.joined[i].Unread {
			ts.unread++
		}
	}
	return ts, nil
}

// taggingStream picks the stream of joined, by index, whose own bytes an output
// is tagged from, -1 for the file's tags as they are. held is the streams the
// output holds a real part of: most of the stream, or a quarter as much as of any
// other, so that cut points a little off the joins make none of the few seconds
// they leave of a neighbor. own says that the output is one of them, or most of
// it, and no other.
//
// A cut is tagged from the first stream it keeps most of that has tags, passing
// over one under half as long as another, as a station's ident is, or, where
// there is no such stream, from the one it keeps the most of. reads is the
// stream whose tags a reader of the whole file takes, -1 for none, and whole says
// the file's tags are no stream's but the whole's.
func taggingStream(joined []media.JoinedStream, cut *appliedCut, reads int, whole bool) (from int, held []int, own bool) {
	if cut == nil {
		for i := range joined {
			held = append(held, i)
		}
		return -1, held, false
	}
	kept := make([]time.Duration, len(joined))
	for i, s := range joined {
		kept[i] = cut.kept(cutrange.Range{Start: s.Start, End: s.Start + s.Duration})
	}
	longest, all := slices.Max(kept), true
	var most []int
	for i, s := range joined {
		mostly := 2*kept[i] > s.Duration
		all = all && mostly
		if mostly || 4*kept[i] >= longest {
			held = append(held, i)
		}
		if mostly && 2*kept[i] >= longest {
			most = append(most, i)
		}
	}
	if own = len(held) == 1 && len(most) == 1; len(most) == 0 {
		most = []int{slices.Index(kept, longest)}
	}
	tagged := slices.IndexFunc(most, func(i int) bool { return i == reads || joined[i].Unread && !(whole && i == 0) })
	switch {
	case all || whole && (len(held) > 1 || tagged < 0):
		return -1, held, false
	case tagged < 0:
		return most[0], held, own
	}
	return most[tagged], held, own
}

// runsPast reports whether chapters listed in front of joined files go on behind
// the first of them, first long. A list of that file's own may state its end a
// second late, rounded up.
func runsPast(chs []waxlabel.Chapter, first time.Duration) bool {
	return slices.ContainsFunc(chs, func(ch waxlabel.Chapter) bool { return max(ch.Start, ch.End) > first+time.Second })
}

// titledAsAlbum reports whether doc's title is its album's, as the tag of a book
// in one file has it and that of one of its chapters does not.
func titledAsAlbum(doc *waxlabel.Document) bool {
	title, _ := doc.Get(tag.Title)
	album, _ := doc.Get(tag.Album)
	return len(title) > 0 && slices.Equal(title, album)
}

// sameTitle reports whether a and b are tagged with the same title.
func sameTitle(a, b *waxlabel.Document) bool {
	x, _ := a.Get(tag.Title)
	y, _ := b.Get(tag.Title)
	return slices.Equal(x, y)
}

// endsWithTitleOf reports whether the legacy blocks of ends give doc's title, or
// what an ID3v1 field keeps of it.
func endsWithTitleOf(doc, ends *waxlabel.Document) bool {
	title, _ := doc.Get(tag.Title)
	return len(title) > 0 && slices.ContainsFunc(ends.Families(), func(v waxlabel.FamilyValue) bool {
		return v.Legacy && v.Key == tag.Title && slices.ContainsFunc(v.Values, func(s string) bool { return s == title[0] || id3v1Keeps(s, title[0]) })
	})
}

// id3v1Keeps reports whether field is what an ID3v1 field keeps of the longer s,
// its first 30 characters.
func id3v1Keeps(field, s string) bool {
	r := []rune(s)
	return len(r) > 30 && field == strings.TrimRight(string(r[:30]), " ")
}

// fileKeys are the tags that tell a file from the others it was joined with, and
// albumKeys those a tagger sets alike for all of an album.
var (
	fileKeys  = []tag.Key{tag.Title, tag.TitleSort, tag.TrackNumber, tag.TrackTotal, tag.DiscNumber, tag.DiscTotal, tag.ISRC, tag.Lyrics}
	albumKeys = []tag.Key{tag.Album, tag.AlbumArtist, tag.RecordingDate, tag.Genre}
)

// bookFloor is what the tag in front of book, which is of all the files joined
// into it, gives an output of one of them on top of that file's own tags, those
// of doc and the floor behind it: the album's fields and the cover in place of
// the file's, and whatever else it says that the file's lack, but for what tells
// the file from the others. A name the file's ID3v1 tag cut short gives way too.
func bookFloor(book, doc *waxlabel.Document, floor legacyFloor) legacyFloor {
	f := legacyFloor{values: map[tag.Key][]string{}, pictures: book.Pictures(), over: true}
	for k, vs := range book.Tags().All() {
		if slices.Contains(fileKeys, k) || k.DescribesOwnAudio() {
			continue
		}
		have, ok := doc.Get(k)
		if !ok {
			have, ok = floor.values[k]
		}
		if ok && !slices.Contains(albumKeys, k) && !(len(have) == 1 && len(vs) == 1 && id3v1Keeps(have[0], vs[0])) {
			continue
		}
		f.keys, f.values[k] = append(f.keys, k), vs
	}
	return f
}

// parsePart reads the bytes [from, to) of the file at path as a file of its own.
func parsePart(ctx context.Context, path string, from, to int64, opts ...waxlabel.ParseOption) (*waxlabel.Document, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return waxlabel.Parse(ctx, io.NewSectionReader(f, from, to-from), opts...)
}

// ofFrames reports whether doc is of an MP3 or ADTS file: a run of frames and no
// more, so that files of one joined end to end play on.
func ofFrames(doc *waxlabel.Document) bool {
	return doc.Format() == waxlabel.FormatMP3 || doc.Format() == waxlabel.FormatAAC
}

// closingTags is the document to read a stream's legacy blocks from: doc, the
// stream's own, which lies at [from, to) of the file at path, or, where audio
// follows the tags its own ends with, the stream up to there. That audio does
// not play, and WaxLabel lists the tags behind it beside the stream's. With an
// error the document is empty.
func closingTags(ctx context.Context, path string, doc *waxlabel.Document, from, to int64) (*waxlabel.Document, error) {
	end := playedEnd(ctx, path, doc, to)
	if end == to {
		return doc, nil
	}
	ends, err := parsePart(ctx, path, from, end, waxlabel.WithUnmeasuredAudio())
	if err != nil {
		return &waxlabel.Document{}, err
	}
	return ends, nil
}

// playedEnd is where the first audio behind a tag of doc begins, an MP3 or ADTS
// stream that ends at to in the file at path, or to where there is none. WaxLabel
// calls it audio in the stream's own layout and trailing bytes in another, as it
// does padding, so those are asked whether they hold frames. doc is parsed with
// its audio measured, which is what finds them.
func playedEnd(ctx context.Context, path string, doc *waxlabel.Document, to int64) int64 {
	if !ofFrames(doc) {
		return to
	}
	entries := slices.DeleteFunc(doc.Native().Describe(), func(e waxlabel.NativeEntry) bool { return strings.HasPrefix(e.Kind, " ") }) // a part of the one above it
	isAudio := func(e waxlabel.NativeEntry) bool { return strings.HasSuffix(e.Kind, " audio") }
	first := slices.IndexFunc(entries, isAudio)
	end, at := to, to
	for i := len(entries) - 1; i > first+1; i-- {
		next := at
		at -= int64(entries[i].Size)
		if isAudio(entries[i]) || entries[i].Kind == "trailing bytes" && holdsFrames(ctx, path, at, next) {
			end = at
		}
	}
	return end
}

// holdsFrames reports whether the bytes [from, to) of the file at path are an
// MP3 or ADTS stream.
func holdsFrames(ctx context.Context, path string, from, to int64) bool {
	doc, err := parsePart(ctx, path, from, to, waxlabel.WithUnmeasuredAudio())
	return err == nil && ofFrames(doc) && !slices.ContainsFunc(doc.Warnings(), func(w waxlabel.Warning) bool { return w.Code == waxlabel.WarnNoAudioFrames })
}

// speaks reports whether doc's own tags say anything of a recording. Text alone
// does, as the engine has it for the streams it calls unread.
func speaks(doc *waxlabel.Document) bool {
	for k := range doc.Tags().All() {
		if keySpeaks(k) {
			return true
		}
	}
	return false
}

// legacySpeaks is speaks for the values of doc's legacy blocks.
func legacySpeaks(doc *waxlabel.Document) bool {
	return slices.ContainsFunc(doc.Families(), func(v waxlabel.FamilyValue) bool { return v.Legacy && keySpeaks(v.Key) })
}

// keySpeaks reports whether a tag says something of a recording. An encoder's
// stamp and a level do not, which a muxer and mp3gain leave on a file nobody
// tagged, nor does a genre, which an ID3v1 tag has whether it was given one or
// not.
func keySpeaks(k tag.Key) bool { return k != tag.Genre && !k.DescribesOwnAudio() }
