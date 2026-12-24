# Upstream requests

## WaxSeal

No open requests.

## WaxFlow

- **A joined MP3 loses what lies behind a file that was cut short.** A
  chapter book put together with `cat` or `copy /b` from downloads, one of
  which broke off, plays to the end of the broken chapter's stated length and
  stops: three 20 s chapters, the second a hundred bytes short or more, are
  40 s. The byte count in that chapter's Xing or Info frame ends inside the
  next file, so `mpegframes.Walker.joined` stops there and the frame counts
  it has added up stand for the whole run. The walk does meet the rest ("the
  run holds 756 frames past the 1535 the metadata frame declares"), as a
  remark on a sound file. Files with no such frame play whole, short or not.
  Wanted: a run that goes on past the last count that named a join is open
  from there, so every chapter plays and the damage is the broken one's.

  *Workaround WaxTap ships:* `input-damage` says that the rest did not play
  (`Loss.BehindNote` in `internal/media`), known by the last joined stream
  having no end met. A cut has only the walk's remark.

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
