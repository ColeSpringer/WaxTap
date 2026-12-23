# Upstream requests

## WaxSeal

No open requests.

## WaxFlow

- **A Concat of spans of one file counts its joined streams once a span.**
  `concat.Info` adds up its members' `JoinedTags`, and a span states the
  count its read has met from the file's start. That is right for members
  that are files of their own; a cut of a chained Ogg rip or of MP3 chapters
  joined end to end is spans of one file, so the four spans three cuts leave
  of a rip with two unread streams read up to 8. Wanted: members that share
  a source counted once.

  *Workaround WaxTap ships:* a cut takes the count from its measurement of
  the source (`internal/pipeline`, beside `SourceLoss`).

- **A packet cut's result states no unplayed stream.** `cutDemuxer` forwards
  `TruncatedSamples` and `JoinedTagCount` and not `UnplayedBytes`, so a cut
  of a chained Ogg file that runs to the end of its track, in front of a link
  of another codec, returns `UnplayedBytes` 0 where a decoded cut of the same
  spans returns the count. Wanted: the count forwarded for a cut that keeps
  the end of the track.

  *Workaround WaxTap ships:* the same measurement supplies it.

- **Where each joined stream begins, and its tags.** A cut that keeps one
  song of a chained Ogg rip, or one chapter of MP3s joined end to end, comes
  out tagged as the stream a file's tags are read from, whichever it kept:
  `JoinedTags` counts the other streams and nothing says where one begins or
  what its tags hold. Wanted: the joined streams on `format.Info`, each with
  its first sample and its tags, so a cut can carry the tags of what it
  keeps and count the streams its spans reach.

  *Workaround WaxTap ships:* a cut's `tag-carry-incomplete` detail counts the
  whole input's streams and says the tags carried are one stream's whatever
  the cut kept.

## WaxLabel

- **A predicate for the tags that name a container.** `Key.DescribesOwnAudio`
  now covers two kinds of value: what describes the file's audio (gains,
  encoder stamps and settings, mp3gain's record, a FLAC channel mask), and
  what names the container an earlier copy of it was in (an MP4's brands,
  handler and vendor, Android's muxer version, a Matroska track's statistics,
  all as ffmpeg writes them into what it converts). A packet copy keeps the
  first, since the packets are the same, and has no use for the second.
  Wanted: an exported predicate for the second kind (`fileStampKeys`'
  container names and `isTrackStatistic`), so a caller can tell them apart.

  *Workaround WaxTap ships:* `ancestorStamp` in `carrytags.go` lists the
  names itself.
