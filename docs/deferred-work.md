# Deferred work

Tags:

- `[in-repo]` nothing blocks it; it was cut for scope and is ours to
  build when picked up.
- `[upstream]` needs sibling-repo work first; the ask is in
  upstream-requests.md.

## Open entries

- `[upstream]` **A cut that begins with a broken-off MP3 can come in the wrong
  format.** Read alone, the files it keeps are one stream cut short, so `partOf`
  in `internal/media/joined.go` gives them up and the cut is made of the whole
  file, in the format that one opens in (upstream-requests.md, WaxFlow). When the
  engine plays past the break, drop that check, and `ranOver` and `counts` with
  it if the walk then puts the shortfall on the file that broke off.
  `TestPartBehindABrokenFileIsReadWithTheWhole` and
  `TestABrokenFileCountsItsOwnLoss` fail when it does.
