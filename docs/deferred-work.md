# Deferred work

Tags:

- `[in-repo]` nothing blocks it; it was cut for scope and is ours to
  build when picked up.
- `[upstream]` needs sibling-repo work first; the ask is in
  upstream-requests.md.

## Open entries

- `[upstream]` **Chapters behind one that was cut short do not play.** The
  engine ends a joined MP3 at the lengths its files state, and WaxTap can
  only say so (`Loss.BehindNote` in `internal/media`; upstream-requests.md,
  WaxFlow). When the engine plays them, delete the note and its test.

- `[upstream]` **Container stamps are listed by name.** A packet copy puts
  back the excluded tags that describe the audio and leaves off those that
  name a container an earlier copy was in (`ancestorStamp` in
  `carrytags.go`), by a list that repeats WaxLabel's own
  (upstream-requests.md, WaxLabel). When WaxLabel exports the predicate, call
  it and delete the list.
