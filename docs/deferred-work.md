# Deferred work

Tags:

- `[in-repo]` nothing blocks it; it was cut for scope and is ours to
  build when picked up.
- `[upstream]` needs sibling-repo work first; the ask is in
  upstream-requests.md.

## Open entries

- `[upstream]` **mp3gain's tags ride a re-encode.** An mp3gain'd MP3
  re-encoded carries `MP3GAIN_MINMAX`, `MP3GAIN_ALBUM_MINMAX` and
  `MP3GAIN_UNDO` to the output, stale there, because WaxLabel does not count
  them as the file's own audio (upstream-requests.md, WaxLabel). When it
  does, the carry leaves them off with no change here; add a test that an
  mp3gain'd MP3 re-encoded holds none of them.
