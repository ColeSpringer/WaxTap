# Upstream requests

## WaxSeal

No open requests.

## WaxFlow

No open requests.

## WaxLabel

- **mp3gain's own tags describe the file's own audio.** mp3gain writes
  `MP3GAIN_MINMAX`, `MP3GAIN_ALBUM_MINMAX` and `MP3GAIN_UNDO` beside its
  ReplayGain values (into APEv2 on an MP3), and all three describe that
  MP3's frames: `MP3GAIN_UNDO` is the gain change `mp3gain -u` takes back.
  `Key.DescribesOwnAudio` lists the ReplayGain keys but not these, so a
  transfer carries them onto a re-encode, where they are stale, and an MP3
  re-encoded to MP3 hands `mp3gain -u` an undo for a change its frames
  never had. Wanted: the three keys in `DescribesOwnAudio`, so a transfer
  excludes them as it excludes `REPLAYGAIN_*`.

  *Workaround WaxTap ships:* none. The carry, the legacy-tag carry
  included, leaves off what `DescribesOwnAudio` names and nothing else.
