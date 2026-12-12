# Testing procedures

Procedures too long for `AGENTS.md`. Each one exists because the obvious
approach gave a wrong answer here.

## Checking a multi-step refactor

Commit after each step. Before the first step, record three things, and diff
them after every step:

- the import graph: `go list -f '{{.ImportPath}} {{join .Imports " "}}' ./... | sort`
- the exported API: `for p in $(go list ./...); do go doc -all $p; done`
- the set of tests that ran, which catches a test whose subject a rename
  orphaned, so it silently stopped running:

```
go test ./... -count=1 -json | grep '"Action":"pass"' \
  | sed -E 's/.*"Package":"([^"]*)".*"Test":"([^"]*)".*/\1\t\2/' \
  | awk -F'\t' 'NF==2' | sort -u
```

`comm -23 before.txt after.txt` must print nothing. Keep the `awk NF==2`
filter: package-level events have no test name and carry a timestamp, so
without it every run reports phantom lost tests.

To show a refactor leaves HTTP responses unchanged, tap the handlers rather
than `NewRouter`: most httpapi tests build their own chi router, so a router
hook sees a fraction of the requests. Insert a body-recording
`ResponseWriter` at the top of each handler in an old worktree
(`git worktree add`) and in the new tree, run the httpapi tests twice in each,
normalise timestamps, origin ports and `/key/` IDs, and compare the union of
each side's runs. Polling tests capture ingest mid-way, so two runs of the
same code differ by about ten records; only a difference outside that noise
counts.

A regex rename also rewrites alias declarations and embedded-field selectors,
and a blind `ingest.` → `dashingest.` replace turns `hlsingest.` into
`hlsdashingest.`. Let `go build` list the fallout, and run gofmt: renames leave
import order and field alignment unformatted.

## Looking at the admin UI

The admin UI sits behind a login page, and an agent's browser must not enter a
password. Serve `internal/web/static` with a small static server on another
port that also answers `GET /admin/api/channels` with a hand-written
`{id: {config, status}}` payload covering every channel mode, plus a
`progress.source_error` for the degraded state, then open `/admin/`.

The page does not render while `document.hidden` is true, which it is in a
background tab. If it stays on 「載入中…」, run on the page:

```js
Object.defineProperty(document, 'hidden', {configurable: true, get: () => false});
Object.defineProperty(document, 'visibilityState', {configurable: true, get: () => 'visible'});
document.dispatchEvent(new Event('visibilitychange'));
```

and wait about three seconds for the next poll. Check states through the DOM
rather than screenshots, and find forms by id (`addForm`, `editForm`).

`admin_test.cjs` imports the DOM-free modules (`format.mjs`, `card-view.mjs`,
`channel-form.mjs`, `dashboard.mjs`, `export-drawer.mjs`) natively. The poll
loop runs on a fake clock and a fetch the test controls, and the Export
drawer on a `readSelection` the test edits. Code that touches the DOM runs
through `domHarness(file, {document, imports})` (the harness and `fakeEl` live in
`internal/web/domharness.cjs`, which `admin_test.cjs` and `player_test.cjs`
both use), which binds each import line
to the namespace given for its path and throws when one is missing. Do not fake a
module as `globalThis` or replace a function inside one; give a fake document
or a fake import instead. `cardView`, `exportRowView` and `trackRowView`
return plain refs, so the test `'every ref a view writes exists in its
template: card, export row and track row'` ties the refs a view writes to
`index.html`, and `'renderCards draws a card on the real templates, Exports rows
included'` clones the card, track row and export row templates from it, so a ref
the applier reads or writes that a template lacks fails there.
The export harness reads the row template and element ids from `index.html`,
and throws for an id the page does not declare.

`internal/httpapi/testdata/admin-names.json` lists the names the admin API and
the admin UI share: Channel modes, actions, Export states, reason, failure and
error codes, and the JSON fields of the types the UI's calls reach.
`TestAdminNames` owns it: it derives the list from the Go code and fails, with
a diff, when the file differs. After a rename or a new name, make the admin UI
handle it, then refresh the file with
`go test ./internal/httpapi -run TestAdminNames -update`. `admin_test.cjs`
reads that file instead of Go source, and fails for a name the UI has no
label, class or action for; an error code the UI deliberately has no text for
goes in its `NO_TEXT` table with the reason. The file's `types` also hold the
JSON field names of every request and answer, and test data that stands for Go
data goes through `named(type, value)` in that test: a fixture with a field Go
does not have, or code under test that reads one, fails. The entry points that
take Go data are wrapped once where the test binds them (`checkedNamespace`,
`DOM_ENTRIES`, the fake `api` of each DOM helper), so a new fixture passed to
one of them is checked without more work; wrap a new entry point the same way.
A name the UI itself adds to Go's data goes in `UI_ONLY` with the reason, and
fails the test once nothing uses it. Only names are checked, not values.

## Looking at the player

`make verify` runs the Node front-end tests as well as the Go checks and the
deploy settings test. For a
focused run, use `node --test internal/web/player_test.cjs`. Playback tests
import `static/player/playback.mjs` and exercise its complete lifecycle through
`createPlayback`, with controllable media and clock adapters. They must not
extract lifecycle functions from HTML or replace the recovery implementation.
After adding a test, break the protected behavior, confirm it fails, and restore.
Quality preference rules are tested through `createQuality` in
`static/player/quality.mjs`, with the fake `Player` and a Map-backed storage;
the hand-check stub below must also serve `/player-assets/player/quality.mjs`
(it is already under the same static directory).

`player_test.cjs` fakes Shaka with `Player`. For audio tests
`avStream(player)` makes it keep audio tracks and variants as one model, as
Shaka 5.3.7 does: a load starts on the preferred language and an audio switch
keeps the playing height. Set `ignoresPreferredAudio` to test the correction
made after a load, and `audioResetsHeight` for a Shaka that drops the height.

The page script is `static/player/page.js`. Page tests load all of it with
`pageHarness` in `player_test.cjs`, which builds the fake document from
`player.html`'s own `<body>` (an id the markup lacks throws), gives the page a
fake playback (events go in through the `onEvent` it was given, and the calls it
received are read back; one test uses the real `playback.mjs` on a fake Shaka),
the real `taps.mjs`, `keys.mjs` and `timeline.mjs`, and a clock the test moves.
The fake's `timeline()` reports only numbers the test set (the fake Shaka's
`range`, the video, the live flag of the last state event); the bar's rules are
`timeline.mjs`'s and have their own table test. Start-up is the
page's own: the health fetch is answered and `DOMContentLoaded` is dispatched.
Send DOM events with `fire` and read the DOM. Do not cut functions out of
`page.js` or compare its text; a test that needs a page function by name means
the behaviour is not observable at the page's edge.

To check the player by hand, serve a stub rather than a gateway: answer
`/player/{id}` with `internal/web/static/player.html`,
`/player-assets/*` from `internal/web/static/` (that includes
`/player-assets/player/page.js`, which the page loads), and
`/v1/channels/{id}/health` with `{"manifest_url": ..., "drm": {"playready":
false, "widevine": false}}` pointing at an HLS stream from ffmpeg (`-f lavfi
-i testsrc2` plus `anullsrc`, since a browser plays a `sine` tone out loud; add
`-re` and `-hls_flags delete_segments` for a live one). For a channel that does
not exist, answer as the gateway does: 200 with `"running": false` and a
`manifest_url` that returns 404, not a 404 health. `page.js` imports
its lifecycle module as `./playback.mjs`, next to it; serve `page.js` and the
`.mjs` files with a JavaScript MIME type.
Use the controls to check pause/play, seek, Live position and quality selection.
The page uses an ES module, so its lifecycle functions are not window globals.
For recovery checks, the stub can insert a test-only button and capture the
constructed Shaka Player before the page module runs; have the button dispatch a
critical Shaka error. Use a VOD fixture with two qualities to verify that position,
paused state and the selected quality survive the real unload/load path.
For cleanup, navigate away during a pending load and check that no later load or
retry appears. The deterministic tests cover disposal at each async stage.

Taps, held keys and picture-in-picture need real input events. Drive a headless
Chrome over `--remote-debugging-port`: `Emulation.setTouchEmulationEnabled` with
`Input.dispatchTouchEvent` gives the tap, click and double-click sequence a
phone sends, and `Input.dispatchKeyEvent` takes `modifiers` and `autoRepeat`.
Tap two to five times at 120 to 300 ms apart, with the controls shown and
hidden, in the middle of the screen and low enough to land on the bars. The
iOS Simulator's Safari opens the stub at `127.0.0.1` and shows what an iPhone
does differently, such as its native fullscreen. Leaving that fullscreen pauses
the video, and the order of events depends on how: ✕ sends `pause`, then
`webkitendfullscreen` a few ms later, then a second `pause` about 400 ms on; a
swipe down sends `webkitendfullscreen` first and `pause` about 250 ms on. Check
both, and that a pause made inside fullscreen is still a pause after leaving.
In the simulator a tap on hidden controls only shows them, so tap the page's
fullscreen button within three seconds of a load or while the video is paused.

To time a start, poll until `video.currentTime` advances. `playing` is no
measure: Shaka buffers by setting the playback rate to 0, so `playing` fires
within milliseconds whatever the buffering goal.

Picture-in-picture and fullscreen need a real user gesture: press the key or
click the button through the browser tool, then script the rest. The built-in
browser pane never enters fullscreen, and the PiP window's own ✕ is outside
the page, so fake a close as `video.pause()` next to
`document.exitPictureInPicture()`.

## Checking a built gateway end to end

Run the gateway on its own port with a scratch `data_dir`; restarting it on
the same `data_dir` exercises the rebuild path. It serves `/player/{id}`
itself, so no stub is needed here.

- DASH origins: ffmpeg's DASH muxer (SegmentTemplate; add `-use_timeline 0`
  or `-single_file 1` for the other addressing forms) and Bento4 `mp4dash`
  (on-demand profile for SegmentBase). Serve them with a Go `http.FileServer`:
  python's `http.server` ignores Range, which SegmentBase needs.
- HLS AES-128 sources: ffmpeg `-hls_key_info_file`. Decrypt sources: the
  `testdata/cenc` fixtures.
- Only an fMP4 HLS source gets DASH output; a TS HLS channel answers 404 for
  `manifest.mpd`. To check cross output, make the origin with
  `-hls_segment_type fmp4` and point a `shaka.Player` on `/player/<id>` at
  `/v1/channels/<id>/manifest.mpd`.
- Subtitles: `mp4dash` writes only a sidecar `.vtt`, so a segmented `wvtt`
  track has to be built by hand. Shaka 5 has no `setTextTrackVisibility`;
  check `video.textTracks[i].activeCues` instead.

## Reproducing a race in channel Stop

"Stop mid-ingest, then assert no segment file appears" passes even when Stop
does not wait for its goroutines: segment fetches observe cancellation, and the
window after it is microseconds. `TestStopLeavesNoWritesBehind` is kept only as
an upper bound.

What reproduces a non-draining Stop is work that does not observe the channel's
context. `TestStopCancelsInFlightKeyFetch` (`internal/channel/drain_test.go`)
is the pattern: an origin whose key handler blocks until its request is
cancelled, a passthrough channel, Stop once the key request arrives, and an
assertion that cancellation arrives well inside the fetch timeout.

When changing Stop, enumerate every `go` statement in `internal/channel`:
each goroutine must be counted in the runtime's WaitGroup, and Stop must
release the manager lock before waiting, or every HTTP handler stalls.

## Media fixtures

- CENC fixtures in `testdata/cenc` come from Bento4 (its README has the
  commands). Decrypt tests must compare against the `clear/` variant, because
  a wrong key decrypts without error.
- MPEG-TS export fixtures are in `testdata/ts` (commands in its README).
  Compare an export with `ref.mp4` by access units after dropping
  parameter-set NALs, or by decoded frames: `framemd5 -c copy` packets differ
  because ffmpeg keeps SPS/PPS in band. Two-input ffmpeg refs get a one-tick
  first audio sample; use a muxed ref.
- Streams with several audio languages and subtitle tracks (DASH with `wvtt`
  and `stpp`, HLS with WebVTT renditions; silent, cue `EN 3` at 3 s) are in
  `testdata/tracks` (`generate.sh` and its README). ffmpeg and Bento4 cannot
  write the text tracks, so `testdata/tracks/gen` does.

## Fixtures and flakes

- A channel test gets its runtime from `completeRuntime`
  (`internal/channel/manager_test_helpers_test.go`; options replace the one
  piece the test is about) or, for the real thing, from `startForTest`. Do not
  hand-build an `ingestPipeline`: production code does not nil-check a
  runtime's source, counters, broker or lifecycle context, so a half-made
  runtime panics.
- The DASH origin fixtures (`startClearDASHOrigin` and friends) exist twice, in
  `internal/httpapi` and `cmd/gateway`, because test files cannot be imported.
  A wire-format change must update both.
- Segments publish out of order. After waiting for a playlist, request a
  segment it actually lists (`firstSegmentFile`), never a fixed number.
  Segment N being served says nothing about the ones before it: wait for each
  segment you assert. To reproduce such a flake, build `go test -race -c` and
  run 16 copies of the one test at once; a lone run rarely fails.
- `http.FileServer` redirects `/admin/index.html` to `/admin/`; request the
  directory in router tests.
