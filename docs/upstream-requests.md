# Upstream requests

## WaxSeal

No open requests.

## WaxFlow

- **A broken-off MP3 joined ahead of one at a lower bit rate ends at its own
  stated length.** Two chapters put together with `cat`, from sources of
  different bit rates, the first a download that broke off: 60 s at 192 kb/s cut
  at 37 s, then 50 s at 64 kb/s, plays 60.0 s of 87.4. The two together are fewer
  bytes than the first one's Xing or Info frame states, so
  `mpegframes.Walker.cutShort` takes the file for one stream cut short and that
  frame's count ends the run, with "133 unparsable bytes skipped" as the only
  remark. Where the second is of another sample rate as well, all of it is
  dropped as "trailing bytes". At one bit rate the same pair plays whole. Wanted:
  frames that go on past the break play, as they do where the bytes run past the
  stated count.

  *Workaround WaxTap ships:* none for the lost audio, since the walk lists no
  joined stream to tell it by. A cut reads the files it keeps as one of their
  own and meets the same there, so one that begins with a broken-off file is
  made of the whole file instead (`partOf` in `internal/media/joined.go`), in
  the format that one opens in. Where the file goes on in another format, the
  walk puts how short the first one is at the end of the file, so WaxTap tells
  by the next file's head whose count it is (`counts`, `ranOver`).

## WaxLabel

No open requests.
