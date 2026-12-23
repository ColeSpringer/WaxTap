# Deferred work

Tags:

- `[in-repo]` nothing blocks it; it was cut for scope and is ours to
  build when picked up.
- `[upstream]` needs sibling-repo work first; the ask is in
  upstream-requests.md.

## Open entries

- `[upstream]` **Container stamps are listed by name.** A packet copy puts
  back the excluded tags that describe the audio and leaves off those that
  name a container an earlier copy was in (`ancestorStamp` in
  `carrytags.go`), by a list that repeats WaxLabel's own
  (upstream-requests.md, WaxLabel). When WaxLabel exports the predicate, call
  it and delete the list.

- `[upstream]` **A cut's joined-stream and unplayed counts come from a
  measurement.** WaxFlow's Concat adds the joined streams of spans of one
  file up, and its packet cut states no unplayed stream
  (upstream-requests.md, WaxFlow), so `internal/pipeline` overwrites both on
  a cut's `SourceLoss` with what its measurement of the source counted. When
  the engine's results state them, delete the overwrite.

- `[upstream]` **A cut of a joined file carries one stream's tags.** Cutting
  a later song out of a chained Ogg rip, or a later chapter out of joined
  MP3s, tags the output with the stream a file's tags are read from, and the
  warning counts every unread stream of the input, the ones the cut removed
  included. WaxFlow states no stream's start or tags (upstream-requests.md,
  WaxFlow). When it does, carry the tags of the stream the kept spans hold,
  count only the streams they reach, and drop the cut wording from
  `joinedTagsNote`.
