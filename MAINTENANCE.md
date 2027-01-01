# Maintaining WaxTap

YouTube's player, client profiles, and anti-bot behavior change without notice.
This runbook covers diagnosis, runtime recovery, fixtures, and releases. Work
cut from a change is tracked in [docs/deferred-work.md](docs/deferred-work.md)
and asks of the sibling Wax repos in
[docs/upstream-requests.md](docs/upstream-requests.md); add to both in the
same change that defers the work.

## Breakage response

### 1. Confirm the failure

```sh
waxtap doctor                         # extract, resolve, and read a small range
waxtap doctor --full                  # also download a complete track
waxtap doctor --video <id-or-url>     # check a specific video
```

`doctor` tries several known-good videos so one removed video does not determine
the result. `--full` reorders that list to lead with a ~10-minute track, since a
short clip proves the pipeline runs but not that a full-length delivery works;
it warns when the track it did deliver came in under 2 MiB, and `--json` records
every candidate that failed before one passed.

| Exit | Interpretation |
|---|---|
| 3 | unavailable/restricted content; usually not a maintenance issue |
| 4 | extraction, cipher, or playlist parsing failure; likely a maintenance issue |
| 5 | rate limiting; often environmental |
| 7 | incomplete delivery or expired URL; try another client |
| 8 | missing or rejected PO token |
| 9 | network, proxy, or sidecar failure |
| 10 | local I/O failure |

Forced iOS delivery is best-effort: a small range can pass while a longer
download later fails with exit 7. Full WEB delivery requires the stream token
the attesting browser plays the video with (see
[PO tokens and sidecars](#po-tokens-and-sidecars)).

### 2. Capture artifacts

```sh
WAXTAP_DUMP_DIR=./dump waxtap info <url>
```

On extraction failure, WaxTap writes unusable player responses and failed watch
pages to the dump directory. Dumps never change behavior.

For cipher work, capture the current player locally:

```sh
curl -s 'https://www.youtube.com/s/player/<hash>/player_ias.vflset/en_US/base.js' \
  -o base.real.js
```

Take the build the failure names (`[player <url> sts=...]` in a solve error):
each variant (`player_es6`, `player_ias`, and their `_tcl` forms) is a
different file. `-v` logs the URL only when the player is fetched, which a
cached one is not; add `--no-cache` to see it there.

Raw YouTube artifacts are git-ignored for licensing reasons. Use them to create
an authored, minimized fixture; never commit them.

### 3. Fix the smallest surface

| Symptom | Start here |
|---|---|
| Bot wall, stale client, playability `ERROR` | `internal/clientident`, `youtube/profile.go` |
| Signature or `n` solve failure | `youtube/internal/resolver/solver.go`, `env.js`; `keyed.go` for a `_tcl` player |
| WEB `/player` is `UNPLAYABLE` while mobile works | `youtube/internal/resolver/cipher.go`, player discovery |
| Player response shape changed | `youtube/playerresponse.go` |
| Chapters missing under `--full` | `youtube/watchpagedata.go`, `youtube/chapters.go` |
| An Art Track tagged with its artist alone (no album, copyright, or release year), or `music` gone from `info --json` | `youtube/music.go`: the description layout in `parseArtTrack` |
| A music video's `music` gone from `info --json --full`, or there on some runs only | `youtube/music.go` `musicCard`: YouTube serves the description in two layouts (a card shelf, a details list) and each has its own reader. The shelf is told by its cards' square `imageStyle`, which a places shelf's cards, the same type, do not have. `music` then drops a card the title, the channel, and the credit do not bear out; `youtube/watchpagedata.go` for where the page states `ytInitialData` |
| A tag's artist, or `{author}` for a video on its own, reads "ArtistVEVO", or `credit` is gone from `info --json --full` | `pageOwner` in `youtube/watchpagedata.go`: the channel the page names under the player (`videoOwnerRenderer`), or the first in the dialog a collaboration opens (`lead` in `youtube/playlist_parse.go`). It is a credit only when its ID is not the uploader's, since the page translates channel names |
| `publishDate` gone from `info --json --full` while `chapterCount` and `credit` are there | YouTube's bot check on the watch page: its player response reads `LOGIN_REQUIRED` and states no title, channel, date, or listing state, while the rest of the page is whole. `WatchPageMetadataFor` in `youtube/client.go` reads that rest against what `/player` said. 170 pages in 20 s, eight at a time, brought it on for some minutes on 2026-12-31; 100 at the default four did not |
| An enriched entry's `Author` or `ChannelID` is not the uploader's | Intended: `refreshEntry` in `waxtap.go` keeps the channel the listing credits and takes one from the fetch only where the listing gave no name or no ID. The uploader is on the entry's `Video`. Where the two IDs match, the name is the player's: a listing can translate it ("t.A.T.u." for `tatu` under `--hl ja`) |
| WEB audio stalls, truncates, or misdecodes | `youtube/internal/sabr` |
| Cover art missing, small, or reported by `metadata-embed-failed` | `thumbnailCandidates` in `thumbnail.go`: the walk asks for each rung's plain `/vi/<id>/<name>.jpg` (keeping a listed `?v=`), since i.ytimg.com answers a signed resize or a `/vi_webp/` render as WebP or AVIF, and takes only a JPEG or PNG. Probes keep the listed frame (`sd2` for a Short whose ladder lists frame 2). `-v` logs the URL it embedded |
| `Video.CoverURL` names a URL that is missing, not a JPEG, or shows bars | `youtube/cover.go`, and `internal/ytimg` for how a ladder URL maps to its plain rung and which rungs are 16:9. It trusts a listed rung's plain URL to exist, and `mqdefault` to exist for every video, which held for all 178 checked on four clients on 2026-12-24 |
| An age-restricted video reads as `login-required` | `ClassifyPlayability` in `youtube/playerresponse.go` matches YouTube's two English phrases for the gate, which is also how a sidecar relays it; `playabilityError` reads `desktopLegacyAgeGateReason`, which holds in any locale |
| A resumed listing repeats or drops entries, or fails as `invalid-continuation` | `Enumerate` in `youtube/client.go`, `resumePoint` in `youtube/playlist.go`. A continuation wraps YouTube's own page token, which answers HTTP 400 once unreadable |
| `publishDate` or `channelId` gone from `--list --json`, or an `author` that is a view count | `youtube/playlist_parse.go`: `relativeAge` for the wording of an age; `rows` and `channel` on `lockupViewModel` for which row is what, since about one entry in twelve had no channel row on 2026-12-24 and is read from its avatar; `playlistVideoRenderer` for the old layout, still served for 4 of 155 playlists that day. Sample playlists of several kinds: a channel's own feed shows none of this. Capture the page as in the row below |
| A playlist refused with the wrong `error.kind`, or `videoCount` gone from `--list --json` | `youtube/playlist_parse.go`, `refusalKind` in `youtube/client.go`. Capture the page WaxTap gets with `WAXTAP_TEST_PLAYLIST=<id> go test -tags=integration -run TestLive_BrowseCapture ./youtube/` (`WAXTAP_TEST_HL` sets the locale); it writes `youtube/browse-<id>.real.json` |

The cipher solver executes the whole player in goja, fingerprints descrambler
candidates, and requires consensus. Common failures:

- `X is not defined`: add the missing explicit browser global to `env.js`.
- `sts=0` or `UNPLAYABLE`: inspect the discovered player URL and response before
  changing `stsPatterns`.
- Parse/compile failure: check whether the current player uses JavaScript syntax
  unsupported by goja.
- `no descrambler candidates` or `0 distinct valid result(s)` on a `_tcl` player
  (its `sts` ends in `001`): `keyed.go` finds that build's descrambler through
  its keyed string table. Check that `findStringPool` finds the table, that the
  `x[d[k^C]](d[k^C],d[k^C])` call matches `fingerprint`, and that `planCall`
  reads how the key variable is initialized (a state slot in ES6 builds, `b^a`
  with a branch selector in ES5 ones). A `_tcl` build never solves with the
  regular build of its hash.

Update this runbook when a recovery path or runtime control changes.

## Verification

```sh
go test ./...
go test -race ./...
go test -tags=integration ./...
go mod tidy -diff
goreleaser release --snapshot --clean
```

Live tests can be rate-limited or bot-walled from CI or datacenter IPs. A skip is
expected; a cipher failure is not.

The root package's slower audio tests call `t.Parallel()`. One after another
they ran past `go test`'s 10-minute limit under `-race` in CI, so give a new one
the call too, unless it swaps a package variable (`probeRangeBudget`,
`sidecarSleep`) or checks timing.

On Windows the suite can fail across every httptest-backed package at once with
`connectex: Only one usage of each socket address`. That is ephemeral-port
exhaustion, not a code failure: the default pool is 16384 ports and each is held
for 120s after close. A full run costs about 135, so this only bites when
something else on the box is already consuming the pool, and the retry tests in
`internal/httpx` and `download` amplify it once dials start failing. Confirm with
`netstat -an | grep -c TIME_WAIT`, work around it with `go test -p 1 ./...`, and
remove the ceiling with `netsh int ipv4 set dynamicport tcp start=16384
num=49151` (admin). Linux and macOS CI are unaffected, and the Windows leg
starts on a fresh runner with an empty pool.

CI runs gofmt, vet, and a `go mod tidy` check, the race tests on Linux, macOS,
and Windows (shuffled), and a GoReleaser snapshot of every release target.
`vulncheck` runs govulncheck against each release target on every change and
weekly. GitHub switches a schedule off after 60 days without a commit and emails
the owner; re-enable it from the Actions tab. Every workflow installs the newest
patch of go.mod's release line through `.github/actions/setup-go`; setup-go
reading go.mod itself would take a patched go line (`go 1.N.0`) as an exact
version, and without `check-latest` it uses the runner's cached patch.

Live extraction health is not checked from CI. A GitHub-hosted address is
bot-walled in the player response, before the cipher path runs, so a scheduled
`doctor` could never observe the exit-4 alarm it existed for: all 105 scheduled
runs from 2026-06-04 to 2026-09-17 refused with `login-required` on every
candidate and none reached YouTube. Run `waxtap doctor` from a served address
before a release.

## Client identity

### Chrome identity

`internal/clientident` owns the built-in WEB-family Chrome major, reduced
User-Agent, and InnerTube versions. Keep them reasonably current and update them
together when rebuilding. Chrome stable versions are available from
`versionhistory.googleapis.com`.

To test a Chrome major without rebuilding:

```sh
waxtap info <url> --chrome-major 151
# Also: WAXTAP_CHROME_MAJOR=151 or {"chromeMajor":151}
```

The valid range is `0..999`; `0` selects the built-in default.
`--chrome-major` cannot be combined with `--profile-override`. An adopted
session that carries its own `user_agent` outranks both on the adopted chain,
including a WEB profile loaded from `--profile-override`: the cookies, the
visitor id, and the PO token all belong to that browser, so the requests
carrying them present it too.

### Profile overrides

`--profile-override` replaces the complete ordered client chain, allowing
client-version, User-Agent, or device-identity updates without rebuilding:

```sh
waxtap info <url> --profile-override ./profiles.json
# Also: WAXTAP_PROFILE_OVERRIDE=./profiles.json
```

Use the current defaults in `youtube/profile.go` as the template. A minimal
single-client file looks like:

```json
{
  "profiles": [
    {
      "name": "VISIONOS",
      "innerTubeName": "VISIONOS",
      "innerTubeId": 101,
      "version": "1.02",
      "userAgent": "Mozilla/5.0 (Macintosh; Intel Mac OS X 15_7_3) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15",
      "deviceMake": "Apple",
      "deviceModel": "RealityDevice17,1",
      "osName": "visionOS",
      "osVersion": "26.5.23O471"
    }
  ]
}
```

Required fields are `name`, `innerTubeName`, `innerTubeId`, and `version`.
The loader rejects unknown fields, trailing data, empty chains, and unsupported
PO-token scopes.

When refreshing profiles:

- Verify the name, numeric ID, version, User-Agent, device fields, and host.
- Recheck `requiresPoTokens`; supported scopes are `player` and `gvs`.
- Set `needsSignatureTimestamp` for WEB-family profiles.
- Set a third-party `embedUrl` for `WEB_EMBEDDED_PLAYER`.
- Keep a playlist-capable profile if playlist support is required.
- Add or update a minimized fixture before changing parser logic.

An override affects only the primary extraction chain. Discovery, watch-page
scraping, and playlist fallback still use the built-in WEB identity.

## Player-JS cache

WaxTap persists `base.js` under `waxtap cache dir` so new processes can reuse a
compiled player.

- The cache is size-capped, schema-versioned, atomically written, and
  best-effort. Filesystem failures fall back to the network.
- Responses without a usable cipher transform are not cached.
- Entry directories are marked with a `CACHEDIR.TAG` on the first write, in
  the Cache Directory Tagging Specification's form, so backup tools skip them
  and `cache clean` can tell WaxTap's cache from a directory that shares its
  name.
- Use `waxtap cache clean` when corruption is suspected. It removes only the
  entry directories WaxTap wrote, then the cache directory when that empties
  it; a `--cache-dir` that is not a directory is a usage error and one holding
  nothing of WaxTap's is left alone.
- Use `--no-cache` or `WAXTAP_NO_CACHE` to disable it.

## PO tokens and sidecars

WaxTap does not ship a PO-token generator. Library users supply
`Options.POTokenProvider`; the CLI uses a bgutil-compatible `--potoken-url`. The
request carries `content_binding` and `scope` (`player` or `gvs`); bgutil
ignores the scope.

Supported scopes:

- `player`: sent in the `/player` request, bound to the video ID.
- `gvs`: sent for stream delivery, also bound to the video ID. WaxSeal answers
  it with the token its browser streams the video with, and plays the video to
  mint one it does not hold. Measured December 2026, that token streams in
  full where a token from the sidecar's own attestation gets the status-2
  preview.

A refresh after YouTube rejects a stream token (HTTP 401 or 403, or SABR
status 3) sends `bypass_cache: true`, so the sidecar mints a new token instead
of returning the cached one that failed. A bad token draws no rejection, only
the preview (see [Stall diagnosis](#stall-diagnosis)).

Library providers should share WaxTap's HTTP client and cookie jar, mint with
`potoken.Request.UserAgent`, and cache by scope and binding. A request that
carries `potoken.Request.Failure` is such a refresh and must not be answered
from the cache; `ResolveWithFailure` passes the triggering HTTP failure back
the same way.

### CLI sidecars

`--potoken-url`, `--player-context-url`, and `--session-url` accept a base URL
or full endpoint. They preserve query parameters, bypass `--proxy`, and do not
follow redirects. Use HTTPS remotely. `--api-key` sends `X-API-Key` to every
configured sidecar.

Sidecar response classification:

| Failure | Exit |
|---|---|
| HTTP 422 `video-unavailable` | 3 (the playability verdict's class) |
| HTTP 3xx (never followed) | 2 |
| HTTP 4xx except 408/422/429 | 2 |
| HTTP 429 | 5 |
| Connection failure, HTTP 408/5xx, or invalid response | 9 |

A refusal is retried once. A transport failure or an HTTP 408/5xx earns it after
the wait the sidecar stated (`Retry-After` or `retry_after_seconds`), else after
500 ms; a 429 earns it only with a stated wait, since a bare 429 says back off.
Any other refusal, including a playability verdict, does not. A stated wait over
60 s is reported rather than slept through. The decision is exported as
`waxtap.SidecarRetryWait`, and the pause policy around the wait as
`waxtap.PauseBlocked` (whether the caller's budget can fit it: a cancellation
outranks the refusal, a deadline that cannot fit the wait plus a second of
headroom returns the refusal now) and `waxtap.PauseInterrupted` (a deadline
expiring mid-sleep reports the refusal, a cancellation itself), so an in-process
adapter translating another client's failures into
`SidecarError`/`SidecarResponseError` runs WaxTap's rule instead of a second one
that drifts from it.

Every sidecar request is bounded by `WithSidecarTimeout` (CLI
`sidecarTimeoutSeconds`), 60 s by default. A `/session` resolution, ahead of the
extraction budget, and the stream-token mint before a SABR stream opens run under
`Timeouts.WebContext` like a `/player-context` call, since WaxSeal plays the video
for a stream token it does not hold.

`doctor` asks the daemon for its health before it pays for a proof: one
`GET /ping?strict=true` on the `/ping` sibling of the most WaxSeal-specific URL
configured (`--session-url`, else `--player-context-url`, else
`--potoken-url`; the `--json` entry's `via` names which), with `--api-key` in
the header, sent once. The `ping` line reports the daemon's own words: the
scope it checked (`tenant`, or `daemon` when a keyed daemon got no key), its
reason (`ok`, `no-session`, `busy`, `probe-failed`), how many launches failed,
how many sessions YouTube refused, and whether the browser is closed for
idleness (all below), whether the daemon is `keyed`, and a browser relaunch
when the probe made one. The `--json` ping entry also carries
`status`: healthy, answered, not-offered, or failed, and, on a ping that did
not fail, `reasonDetail`: the daemon's own account beside its reason (its
`error`), such as why it has no session. `no-session` names three
daemons: one between sessions, whose next request establishes one; one asleep,
whose idle timeout (WaxSeal's `--idle-timeout`) closed every tenant's session
and then the browser; and one that cannot get a session, because its launches
fail or YouTube refuses the sessions it launches, which WaxSeal serves
through instead of exiting and keeps at 200 under the same word. The ping
tells them apart, and the last two can both hold: a daemon whose launches
fail goes to sleep like any other and keeps its counts. A daemon asleep says
`browser_idle`: the line adds `browser idle`, the `--json` entry carries
`browserIdle`, and a keyless ping of a keyed daemon reads
`daemon no-session`, the one answer at that scope that is neither `ok` nor
`probe-failed`. The ping does not wake it, so it cannot say whether a browser
would start. The first endpoint probe that needs a session is the wake, and
its latency carries the launch and the attestation. `browser_idle` describes
the browser, not the tenant: a tenant whose session the timeout closed while
another kept the browser up reads as a plain `no-session`. Nor is it a
verdict: a tenant probe that confirmed a loss and then found the browser
closed still answers `probe-failed`, and the run fails on it with
`browser idle` on the `FAILED` line. Failed launches
show as `consecutive_launch_failures`: above 0 the line adds the count
(`2 launches failed`), the `--json` entry carries `launchFailures` and
`retryAfterSeconds` (what is left of the cool-down in which it refuses without
launching again), its `reasonDetail` is the daemon's account of the last
failed launch, and a `doctor-caveat` note says all three. The verdict stays the daemon's, so
the ping is still healthy; the endpoint probes after it are what fail, with
the refusal and its `Retry-After`. A probe can also fail on such a tenant (the
browser check that follows a `no-session` finds it wedged): the body's one
`error` is then the probe's, so the entry keeps `launchFailures`, sets no
`reasonDetail`, names the count on the `FAILED` line, and its wait is the
refusal's own, a `Retry-After` header or else the body's
`retry_after_seconds`. Refused sessions show as
`consecutive_attestation_refusals`, in every tenant answer: the sessions
YouTube refused since one last passed the daemon's streaming proof, counted
apart from failed launches. Unlike the launch count it outlives the wait and a
session launched since, so it can stand beside `ok`, whose session has then
not passed the proof yet. The line adds it (`4 sessions refused`), the
`--json` entry carries `attestationRefusals` and, inside the wait,
`retryAfterSeconds`, its `reasonDetail` quotes the refusal while the refused
session is the daemon's last, and a `doctor-caveat` note says the count, then
the wait or that the current session has not passed its proof, and to check
the daemon's timezone against its IP's location. The count already says what
failed, so the note leaves the refusal's account to `reasonDetail`. Beside
failed launches the launch note states the wait. Refused videos show as
`consecutive_player_context_failures`, in every tenant answer from WaxSeal
v1.7.3 on: the requests in a row the daemon refused a video's player context or
stream token, a video's own verdict aside, 0 once one is served. A session can
answer the ping, and hold its proof, and still serve no video, so the ping is
healthy and this count is the one sign of it. The line adds it (`26 contexts
refused`), the `--json` entry carries `contextFailures`, and a `doctor-caveat`
note says to look at the daemon's log if it keeps growing, unless the
player-context probe was then served one or one of the other two notes already
says why no video is. Neither of those two is printed when a session or
player-context probe then succeeds: WaxSeal serves those only from a session
that passed its proof, which ends both runs, so the daemon recovered during the
check, and the line keeps the counts the ping saw. A token probe is not that
evidence, since minting runs no proof. The run's `--api-key` and the daemon's
keying are compared: a key given to a keyless daemon is not checked, and a
keyed daemon asked without one answers the endpoint probes at daemon scope.
Either mismatch is a `doctor-caveat` note. A 200 is healthy or a benign window
and keeps the run healthy. A 503 is a loss the daemon confirmed: it fails the
run as exit 9 with the reason as the entry's code, as does a 200 that says
`probe-failed`, which a daemon predating `?strict` sends; an endpoint probe
that also failed names the run's error ahead of it, since the endpoints are
what a download hits. A 200 whose JSON carries no health body (bgutil's `/ping`
reports its uptime and version) counts as answered, and a status that names a
missing route (404, 405, 410, 501) from a daemon with no `/ping` is recorded as
not offered without failing the run. Unless `sidecarTimeoutSeconds` is set, the
ping is allowed 110 s, WaxSeal's own healthcheck allowance for a probe that
finds the browser wedged and tears it down and relaunches it (102 s, 105 on
Windows), rather than the 60 s the other requests default to: a healthy daemon
answers in one round trip, and the answer that runs long is the verdict the
ping exists to fetch. A set `sidecarTimeoutSeconds` bounds the ping like every
other request. Library callers ask the same question with `waxtap.PingSidecar`,
bounded the same way and by their context.

`player-context-failed` (HTTP 502) comes in two shapes. A bot check the
sidecar's browser hits ("Sign in to confirm you're not a bot") buys a fresh
identity once every 10 minutes; past that WaxSeal refuses the video with a
2 minute `Retry-After`. That wait is past the 60 s cap, so WaxTap reports it
rather than sleeping through it: the context arm is parked for the stated wait
(capped at 5 minutes) and the native chain serves the rest of the batch
meanwhile. With nothing delivering, it is exit 9 with the wait in the hint. The
other shape is the daemon's confirmation budget running out, which carries no
`Retry-After`; WaxTap retries it once after 500 ms as it does any 5xx.

A daemon whose session launch failed (YouTube unreachable or refusing, or its
browser unable to set the session up) keeps serving and refuses what needs a
session as `mint-failed`, `player-context-failed`, or `no-session`, with a
`Retry-After` of 15 s that doubles per consecutive failure up to 5 minutes. No
code here is specific to it: a wait inside the 60 s cap is slept through and
the one retry is the request that launches again, and a longer one is reported
with the wait in the hint and parks the context arm for it, as the bot check's
does. `doctor`'s ping is what names the state (above).

YouTube refuses a WaxSeal session whose browser timezone is far from where the
daemon's IP appears to be, and a refused session streams only the first
minute of a video. WaxSeal retires each one and launches another, at once for
the first three in a row and then on the failed-launch schedule, refusing
what needs a session meanwhile: a context as `player-context-failed` with the
`Retry-After`. WaxTap takes that wait as it takes a failed launch's, and no
code here is specific to it either. The run counts apart from failed launches
and lasts until a session passes its streaming proof, past the wait.
`doctor`'s ping names it (above), and library callers read it from
`SidecarHealth.AttestationRefusals`.

A daemon run with `--idle-timeout` closes its browser once nothing has needed
it for that long and launches it again for the next request that does: a
token its cache does not hold, a context, or a session export, from any
client or tenant. No code here is specific to that either. WaxSeal documents
the wake at about 4 s for a token and about 8 s for a context or a video's
stream token, inside the 60 s request bound, and serves cached tokens without
one. The session behind
a wake is a new one, as after any recycle, so a client can still hold a
context or an adoption from the closed one. A `/report` naming that one is
not accepted: as already retired while the tenant has no session, and as
stale once a later request has launched its next. Neither answer states a
wait and WaxTap does not read `accepted`, so both are the retirement it asked
for. `doctor`'s ping names this state too (`browser idle`, above), and
library callers read it from `SidecarHealth.BrowserIdle`.

Error precedence across a download's attempts: `waxerr.PreferErr` ranks
availability verdicts above everything else, but an attempt that reached the
transfer proves the video is there (a `/player` response carried playable
formats and a signed URL resolved). Once one attempt has, a verdict from an
attempt that never got that far is dropped from the choice, so a bot-checked
sidecar or a token-less WEB client cannot make a video that demonstrably
streams report exit 3. A verdict hit by the attempt that was itself delivering
still stands, since that is the video refusing mid-download. Every dropped
cause stays in the per-attempt detail `IncompleteDeliveryError.Attempts`
renders.

Player-context failures and GVS-token failures detected before delivery may
fall back to the configured client chain. After delivery starts, token-refresh
failures are terminal.

`Info`, which `info`, `formats`, and a download's naming lookup read through,
asks in the other order: the chain, then the player context, since a context
costs the sidecar a page play (`extractForInfo` in `waxtap.go`). It asks only
when the client was refused (a bot check, a token failure, the throttle's
UNPLAYABLE "Video unavailable"), not for a video that is private, removed, or
age-restricted, which a guest browser cannot open either. A failed context is
named in the error and starts the cool-down a download's does. Enrichment never
asks one: that would be a page play for every entry the throttle refuses.

### Player-context contract

The CLI posts `{"video_id":"..."}` to `/player-context`. A usable snake_case
response must include:

- `server_abr_streaming_url`
- `visitor_data`
- `video_playback_ustreamer_config`
- non-empty `audio_formats`

If present, `playability_status` must be `OK`. A non-200 answer carries
`{"error","code"}` and, for `video-unavailable`, `details` holding the
playability status; the status is classified as a `/player` status would be. A
refusal that states a wait carries `retry_after_seconds` beside the
`Retry-After` header; a `video-unavailable` never does, since it is the video's
verdict and no wait changes it. A redirect is not followed and is reported as a
configuration error. `player_url` is needed when the streaming URL's `n`
parameter must be descrambled. Format entries require enough identity to select
and request the audio, especially `itag`, `lmt`, `xtags`, and `mime_type`;
richer quality, duration, DRC, and track fields are optional. `xtags` must be
the player response's value verbatim (unpadded base64url protobuf): WaxTap
reads the audio role (`acont`) from it to rank the original track, and any
rewrite also breaks SABR format selection. `audio_is_default`, the player's
`audioTrack.audioIsDefault`, is that ranking's fallback when `xtags` carries no
role, read only beside an `audio_track_id`; the player marks every track of a
multi-track video, so a false there is a stated false and ranks that track
below the default, while an absent key states nothing and leaves the verdict
unknown. An optional `session_generation` names the daemon session behind the
context. An optional `po_token` is the token the sidecar's browser streamed the
video with: WaxTap sends it with every SABR request on the context's URL and
asks `--potoken-url` only to replace one YouTube rejects. A context without it
gets the video's `gvs` token from `--potoken-url`, which only a sidecar that
serves its browser's token answers with one that streams in full. WaxSeal 1.6.1
and earlier send no `po_token` and answer with a token of their own
attestation, so long WEB streams cap at the preview; `doctor` says so in a
`doctor-caveat` note, since its short check video cannot show it.

Optional identity keys: `user_agent` and `client_version`, the exact
`navigator.userAgent` and InnerTube client version the context was minted under.
When set, the WEB requests under the context (the SABR stream, and a GVS token
request when one is made) carry that browser's identity in place of WaxTap's
own, so `--chrome-major` does not apply there; a context that states neither
leaves them to WaxTap's own WEB identity. This is the `/session` contract's
pair, on the per-video call.

Optional metadata keys: `title`, `author`, `length_seconds`, `channel_id`,
`description`, `thumbnails` (`url`, `width`, `height`, in the player response's
order), `is_live_content`, `is_live_now`, `is_upcoming`, and `publish_date`
(RFC 3339 or `2006-01-02`). They fill the delivered `Video` as a `/player`
response would; a live or upcoming flag refuses the context with the same
sentinels.

`--player-context-url` requires `--potoken-url`, which mints the stream token for
a context without one and replaces a token YouTube rejects. The context mint and
download must share an egress IP because the signed URL is IP-bound. A delivery
on this path reports its client as `WEB_CONTEXT`; the session and static
adoption paths report `WEB`.

When an attested stream caps and the once-retried fresh context caps too, the
session itself is suspect: WaxTap POSTs
`{"session_generation","video_id","reason":"stream-capped"}` to the `/report`
sibling of the player-context endpoint, then continues down the fallback chain.
WaxSeal drops the reported generation's tokens the moment the report arrives and
defers the retirement itself, which the next request of any kind consumes, token
requests included. So nothing WaxTap asks for next is served from the degraded
session, and the first request after a `/report` can be slow: it pays for the
retirement. The `/report` response contract is the one in the session-adoption
section: 200 with a JSON object, and `retry_after_seconds` refuses the report. A
context without `session_generation` is never reported; an endpoint without
`/report` fails each report (404) and the session stays.

### Session adoption

Session adoption lets WEB delivery use the exact guest identity attested by a
token minter. The CLI accepts either:

```sh
waxtap download <url> --client web \
  --session-url http://127.0.0.1:4416/session \
  --potoken-url http://127.0.0.1:4416

waxtap download <url> --client web \
  --visitor-data 'Cgt...%3D%3D' --cookies ./cookies.txt \
  --potoken-url http://127.0.0.1:4416
```

The `/session` response contains the exact `visitor_data` literal, optional
cookies, an optional `session_generation` naming the session, and optional
`user_agent` and `client_version` (the attesting browser's identity, applied to
WEB requests under the session; WEB_EMBEDDED_PLAYER takes only the user agent).
`cookie_header` and `same_site` are ignored: the cookies array carries the same
information. The camelCase keys `visitorData`, `sessionGeneration`, `userAgent`,
and `clientVersion` are also accepted. Adoption requires a single-client chain
and drops login cookies. Adoption failures are fatal. A `/session` runs the
same streaming proof as `/player-context`, with the same cool-downs: a bot
check on the sidecar's browser is refused as `no-session` (HTTP 503) with a
2 minute `Retry-After`, past the 60 s cap, so WaxTap reports it with the wait
in the hint rather than sleeping through it. The minter and download must share
an egress IP. The stream token is requested by video ID, so WaxSeal plays the
video to mint it.

When googlevideo caps delivery on the adopted session (empty-body 403 past
roughly 1 MB, well before the URL expires), WaxTap POSTs
`{"session_generation","video_id","reason"}` to the `/report` sibling of the
session endpoint, then re-resolves `/session` for the replacement. `/report`
must answer 200 with a JSON object; an empty body, a 204, or a response
carrying `retry_after_seconds` counts as a refusal and the session is kept. A
minter that omits `session_generation` is never reported; one without `/report`
fails each report (404). Either way a capped session cannot be rotated and the
download fails. On arrival WaxSeal drops the reported generation's tokens and
defers the retirement for the next request of any kind to consume, so a
re-resolve cannot be handed the degraded session's leftovers and the first call
after a report pays the retirement.

## Cut precision

A packet-level copy cut never delivers audio from outside the request, and each
interior edge lands within one packet inside it (WaxFlow's `CutVersion` is
`cut-4`). The first span's head and the last span's tail are exact: their slop
rides in the synthesized gapless trims rather than being delivered. Every
interior join snaps inward instead, because no per-splice trim exists to hide a
pre-roll in and delivering one would mean handing back 20 ms of Opus, 21 ms of
AAC-LC, or 512 ms of HE-AAC from the span the caller asked to remove, audible at
each join and shifting everything after it. WaxFlow reports where the spans fell
in `CutPlan.Landed`, which WaxTap carries as `media.CutResult.Keeps` through
`pipeline.Result.Keeps` to the `cut-snapped` warning and `--json`'s `cutSnaps`.

Everything derived from a cut follows the landed spans, not the request: the
removed duration, the short-decode check, and the chapter and lyric remaps. A
span that keeps no whole packet declines to the re-encode rung, which cuts it
exactly.

An MP3 frame can start in the bytes of the frames ahead of it, so an MP3 cut
opens on a silent frame that holds what the first kept ones reach back into,
and its length joins the trim at the head. Such a cut decodes to the very
samples the file does. It keeps one span: a second would need a silent frame
between the two, and no MP3 states a trim there, so WaxFlow declines it to the
re-encode rung.

No packet copy carries the headers of two streams, or the encoder's trims where
two MP3s meet, and a decode of files joined end to end plays them all in the
first one's format. So a cut of such a file (chained Ogg links, MP3s, ADTS
files of several formats) is made of the ones from the first it keeps audio of
to the last, their bytes being a file of their own (`narrowed` in
`internal/media/joined.go`). It comes in the format of the first it keeps, and
copies where it keeps only one, or where what is left has neither obstacle
(ADTS files of one format).

What the walk of the whole file found stands over what is read off such a part
alone. ffmpeg's concat writes one head for all it joins, so its first file read
alone seems cut short, and its last has no trim at its end. A part in which the
walk finds other streams than the whole file has there, as behind an MP3 that
broke off, is not used, and the cut is made of the whole file
(docs/upstream-requests.md).

A split that copies plans every piece before it writes one, so a rip no copy
divides leaves none behind; one that encodes renders piece by piece, and a
later failure leaves the earlier pieces. Either way they are cut on one
measurement of the rip, each of one span, so they are exact at both ends. A CUE
sheet states a position to 1/75 s, so a mark less than that from where two
joined files meet is moved onto the join. An Opus or AAC decoder settles over
the first tenth of a second of a copied piece, as it does after a seek.

`--cut-mode copy-exact` sets WaxFlow's `TranscodeOptions.SpliceTrims`: the
pre-roll packets ahead of each interior head are walked and carry a
full-duration discard, so each interior tail is exact and the decoder has
converged where the kept audio starts. Only Matroska states a trim per packet,
so the output must be `.mka`, `.mkv`, or `.webm`, and Firefox rejects a file
carrying more than one discard. Interior heads still snap, since no container
states a front trim.

## SABR audio

VISIONOS, ANDROID_VR, and IOS use direct signed URLs. WEB-family clients expose URL-less audio over
SABR/UMP, implemented in `youtube/internal/sabr`. SABR is sequential and cannot
use the parallel chunk downloader.

Important invariants:

- WEB `/player` needs a signature timestamp from the regular player build.
- SABR audio selection uses `selected_audio_format_ids` so the server sends a
  WebM initialization segment.
- `STREAM_PROTECTION_STATUS=2` is pending and may deliver a roughly one-minute
  preview; status `3` is terminal and maps to `ErrNeedsPOToken`.
- A complete WEB stream needs the stream token the attesting browser's own
  player minted for the video: a context's `po_token`, or WaxSeal's answer to a
  `gvs` request bound to the video ID. Measured December 2026, that token
  streamed in full on the context, session, and plain `--client web` paths,
  while a token from the sidecar's own attestation got the preview.
- Reassembly must write the initialization segment first and never return a
  headerless partial file as complete.
- A segment is kept only when it arrived whole: its bytes match the header's
  `content_length`, or, without one, its MEDIA_END arrived. Anything else is
  dropped unacknowledged for the server to send again, in a round the server
  finished as in one cut short, since a body can end at a part boundary with
  no error at all.

### Protocol changes

`youtube/internal/sabr/proto.go` contains hand-encoded protobuf field numbers
and records the pinned LuanRT/googlevideo revision as `upstreamCommit`.
`youtube/internal/sabr/ump.go` contains UMP part IDs and its custom varint.

When decoding breaks:

1. Compare field numbers and part IDs with the pinned upstream revision.
2. Verify UMP varint byte order against the upstream reader and writer code and
   literal wire-vector tests.
3. Bump `upstreamCommit` with any protocol update.
4. Prefer skipping unknown fields/parts over rejecting additive changes.

### Stall diagnosis

A status-2 stream that delivers about one minute and then stops returning media
has reached the attestation-pending preview cap. Since December 2026 the stream
token decides it: check that the sidecar serves its browser's own token
(`po_token` on a context, or the answer to a `gvs` request bound to the video
ID), since a token from its own attestation, or a bad one, gets the preview. A
session YouTube refuses caps the same way whatever the token; WaxSeal replaces
those itself, and WaxTap reports a session whose fresh context capped twice.
`doctor`'s ping counts the sessions YouTube refused since one last passed
(`4 sessions refused`).

A round whose response stops arriving part way is a different thing: the stall
timeout (`stallTimeoutSeconds`, 30 s) cuts it, and the stream resumes. The
segments the round delivered whole (closed by a MEDIA_END part, or matching
their header's `content_length`) are kept and acknowledged; the segment the
cut fell inside is dropped unacknowledged, and the next round asks the server
to go on, which re-sends what was never acknowledged. This is what the
reference client does on any mid-body failure, and a dropped connection takes
the same path as a stall. Consecutive cut rounds that add no media spend the
retry budget (`Retry.MaxRetries`, 3, with the download layer's backoff); a cut
round that adds media refunds it. A spent budget is an incomplete delivery
(exit 7) once bytes were delivered, so the fallback chain may finish the
stream, and the cut itself (a stall is exit 9 `timeout`) before that. A
withheld stream is neither: it answers its rounds, just without media, and
reports as incomplete (exit 7). With `-v`, a cut round logs "sabr: round cut
short; resuming" with its cause. Confirmed live on 2026-11-01 over the
attested WEB path: a round cut inside a segment, by a dropped connection or a
stall, was followed by the server re-sending that segment, and the stream
completed byte-identical to an uncut download.

For other stalls:

```sh
WAXTAP_SABR_DUMP_DIR=/tmp/sabr waxtap download -v --client web \
  --potoken-url http://127.0.0.1:4416 \
  --session-url http://127.0.0.1:4416/session \
  --dir /tmp/out "https://www.youtube.com/watch?v=VIDEO_ID"

WAXTAP_SABR_DUMP_DECODE=/tmp/sabr go test -tags=integration \
  -run TestDecodeSABRDumps ./youtube/internal/sabr/ -v
```

Inspect `player_time_ms`, effective duration/range values, media-part counts,
repeated sequence numbers, and mid-stream format changes. Dumps are best-effort
and do not alter streaming.

## Fixtures

Commit only authored, minimized fixtures under `youtube/testdata/` and
`youtube/internal/resolver/testdata/`. Never commit real `base.js` or player
responses. `.gitignore` excludes `testdata/real/`, `*.real.js`, and
`*.real.json`.

Audio fixtures are synthesized by the engine at test time (`internal/mediatest`
writes WAV, the tests encode from it). The exceptions are files nothing here
can write, the formats WaxFlow only decodes, a chained Ogg stream and another
muxer's WebM: `internal/mediatest/testdata/` holds WaxFlow's own synthetic
fixtures for them. `tagged.mpc` and `chapters.mpc` are reference-encoder
renders of a generated seed, the second with chapters the reference chapter
editor wrote; `chapters.wma` is an ffmpeg render of a generated sine with a
chapter list; `lossless.wma` is a synthesized signal written by Windows' own
WMA Lossless encoder; `alaw.wav` is an ffmpeg G.711 render of a generated sine,
and `mp3.wav` the frames of a generated MP3 wrapped in a WAV by ffmpeg's muxer,
the two codec-in-a-writable-container cases. `chained.opus` is liquidsoap's
file output over two generated sines, a chained Ogg Opus as a stream recording
is, and `ffmpeg-opus.webm` ffmpeg's libopus WebM of a generated sine, a WebM
whose bytes WaxFlow's own muxer does not reproduce. `concat-rates.mp3` is two
generated sines at 44.1 and 24 kHz joined by ffmpeg's concat demuxer, under one
head that counts both files' frames as if they were of one length,
`broken-chapter.mp3` the first bytes of an ffmpeg MP3 of one, as a download
that broke off leaves them, with two more behind it, and `rip-intro.aac` a
generated tone in 22.05 kHz mono ADTS ahead of one in 44.1 kHz stereo, as a
station's announcement sits ahead of its stream. Nothing under `testdata/` is a
real recording.

## Releasing

```sh
git tag vX.Y.Z
git push origin vX.Y.Z
```

The release workflow runs GoReleaser, creates a draft GitHub release, and
attests the archives; for a release cut after 2026-09-17, `gh attestation
verify <archive> --repo ColeSpringer/WaxTap` ties a download to the workflow
run and the tagged commit. A re-run for the same tag fills the existing draft
and replaces its assets, keeping the notes. CI runs the same GoReleaser
configuration as a snapshot on every push. Use `goreleaser release --snapshot
--clean` for a local dry run or `goreleaser check` for configuration
validation.

Every archive carries `THIRD-PARTY-NOTICES.md` beside `LICENSE`: the license
and notice files of each module compiled into the binary, at the module root
and beside each linked package, WaxFlow's ported-code attributions included.
It is generated from the module cache, so regenerate it after any dependency
change:

```sh
go run ./internal/notices/gen
```

`TestCheckedInFileIsCurrent` in `internal/notices` fails while the file is
stale. It reads `go.mod` and `go.sum`, so a bump invalidates its cached result;
CI runs it, and the GoReleaser before-hook runs it again, so a stale file fails
the release instead of shipping under the tag. The generator runs `go list` with
`GOWORK=off`: a local workspace over the Wax repos does not change what the
release build links.
