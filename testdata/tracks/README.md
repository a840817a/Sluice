# Multi-track test streams

Two small VOD sources with several audio languages and several subtitle
languages, for tests of the track menus and for looking at how a player
treats such a channel. Both are 10 s long with a burnt-in clock (ffmpeg's
`testsrc`), 8 fps, GOP of 2 s, in two sizes (160x90 and 96x54). Every audio
track is digital silence (`anullsrc`, AAC mono 16 kHz, about -91 dB), so
nothing a test plays is audible. The whole directory is about 450 KB.

## Cues

Every text track has one cue per second, k = 1 to 9: cue k is on screen from
k s to k + 0.8 s and reads `<LANG> <k>` (`EN 3`, `JA 3`, `ZH 3`). At 3.5 s the
text on screen is therefore `<LANG> 3`, and the clock in the picture shows 3.
Segments are 2 s: the nth segment holds cues 2n-2 and 2n-1 (the first one
only cue 1), so DASH `seg-5-3.m4s` and HLS `sub-en-2.vtt` hold cues 4 and 5.
A cue never crosses a segment boundary. The 0.2 s between cues is an empty
`vtte` sample in `wvtt`.

## A. `dash/`: a static DASH source (`$Number$` with a SegmentTimeline)

`manifest.mpd` is hand-written (`src/dash.mpd`, copied as it is).

| AdaptationSet | Representation | What | `lang`, `Role` | Segments |
|---|---|---|---|---|
| 0 video | 0, 1 | H.264 baseline, 160x90 (40 kb/s, `avc1.42d00b`) and 96x54 (20 kb/s, `avc1.42c00a`) | | 5 x 2 s (`seg-0-N.m4s`, `seg-1-N.m4s`) |
| 1 audio | 2 | AAC silence, mono | `en`, `main`, label "English" | 5 (2.048, 2.048, 1.984, 1.984, 2.048 s) |
| 2 audio | 3 | AAC silence, mono | `ja`, `alternate`, label "Japanese" | the same |
| 3 audio | 4 | AAC silence, mono | `en`, `commentary`, label "English commentary" | the same |
| 4 text | 5 | fMP4 `wvtt` (`codecs="wvtt"`) | `en`, `subtitle`, label "English", cues `EN k` | 5 x 2 s |
| 5 text | 6 | fMP4 `stpp` (`codecs="stpp.ttml.im1t"`), one TTML document per segment, times on the media timeline | `ja`, `subtitle`, label "Japanese", cues `JA k` | 5 x 2 s |

Each audio Representation carries an `AudioChannelConfiguration` of its own
(`urn:mpeg:dash:23003:3:audio_channel_configuration:2011`, value `1`: mono, as
the media is), and each AdaptationSet but the video one a `Label`.

Each Representation has `init-R.m4s` and `seg-R-N.m4s` (N from 1). The text
init has a `wvtt` (with `vttC`) or `stpp` sample entry on a 1000 Hz timescale; a
`wvtt` sample is a `vttc` box holding a `payl` box, or a `vtte` box for a gap.

## B. `hls/`: an HLS VOD source (fMP4, `EXT-X-MAP`, `EXT-X-ENDLIST`)

fMP4 is what the gateway ingests most simply for a source it may also serve as
DASH (ADR-0002); MPEG-TS would do too.

| File | What |
|---|---|
| `master.m3u8` | hand-written (`src/hls-master.m3u8`): two variants (`video.m3u8` 160x90, `video_low.m3u8` 96x54), `AUDIO` group `aud` (`en` "English" DEFAULT, `ja` "Japanese"), `SUBTITLES` group `subs` (`en` "English", `zh-Hant` "Traditional Chinese"), no subtitle DEFAULT or FORCED |
| `master_default.m3u8` | the same, the `en` subtitles `DEFAULT=YES,AUTOSELECT=YES` |
| `master_forced.m3u8` | the same, the `zh-Hant` subtitles `DEFAULT=YES,AUTOSELECT=YES,FORCED=YES` |
| `video.m3u8`, `video_low.m3u8`, `en.m3u8`, `ja.m3u8` | ffmpeg's media playlists, `init-NAME.mp4` and `NAME-N.m4s` (N from 0); the audio ones have six segments, the last 64 ms |
| `sub-en.m3u8`, `sub-zh.m3u8` | segmented WebVTT, five 2 s segments `sub-NAME-N.vtt` (N from 0), each with `X-TIMESTAMP-MAP=MPEGTS:0,LOCAL:00:00:00.000`; cues `EN k` and `ZH k` |

## Regenerating

ffmpeg 9.1 (libx264, aac, the `dash` and `hls` muxers), Go (the module's own
toolchain) and Bento4 `mp4dump`. From the repository root, with bash:

```sh
bash testdata/tracks/generate.sh               # rewrites testdata/tracks/dash and hls
bash testdata/tracks/generate.sh /some/dir     # the same elsewhere
```

The output is byte-identical from run to run (`-fflags +bitexact`, no
timestamps in the muxers; checked by generating twice and `diff -r`).

- ffmpeg makes the video, the audio and their segments (`generate.sh`).
- ffmpeg 9.1 cannot write `wvtt` or `stpp` into MP4 (`Could not find tag for
  codec webvtt`; its `dash` muxer takes `ttml` but writes one segment and no
  `stpp` sample entry) and Bento4 has no tool for them, so `gen/main.go`
  writes the text init and media segments box by box (and the segmented WebVTT
  with its playlists). It only needs the standard library.
  `go vet ./testdata/tracks/gen` checks it; `./...` skips `testdata`.
- ffmpeg's own MPD is not used: its audio timeline is one AAC frame off (the
  first segment is 31 744 ticks long, the real one 32 768). `generate.sh`
  checks the segments' `tfdt` against the start times in `src/dash.mpd`.

## Using them

```sh
cd testdata/tracks && python3 -m http.server 18091 --bind 127.0.0.1
# source_url: http://127.0.0.1:18091/dash/manifest.mpd   (source_type dash)
#             http://127.0.0.1:18091/hls/master.m3u8     (source_type hls)
```

Both are VOD sources, so a channel ingests them and becomes VOD within a few
seconds. What the gateway serves for them:

- DASH source, `manifest.mpd`: all six AdaptationSets, with `lang`, `Role`,
  `Label`, `contentType`, the `wvtt` and `stpp` codecs and the timelines, and
  each audio Representation's `AudioChannelConfiguration`. `audioSamplingRate`
  is dropped. Its
  `master.m3u8` lists the three audio tracks (`NAME` is the language, so the
  commentary has the same NAME as the main track) and no subtitles.
- HLS source, `master.m3u8`: audio and subtitle renditions with `NAME`,
  `LANGUAGE`, `DEFAULT`, `FORCED`; `AUTOSELECT` only on a `DEFAULT` rendition.
  Its `manifest.mpd` has the video and audio sets without `lang` or `Role`, and
  no text set.

## What Shaka Player 5.3.7 (the vendored build) does with them

Observed in headless Chrome; the details, JSON and screenshots were kept by whoever generated
these fixtures, the facts that matter for a track menu are:

- `getTextTracks()` and `getAudioTracks()` list them (`language`, `label`, `roles`, `forced`, `active`). Nothing
  is shown by default, also for `DEFAULT` and `FORCED` renditions (they only set `primary` and `forced`).
  `isTextTrackVisible` and `setTextTrackVisibility` do not exist in this build.
- On: `player.selectTextTrack(track)`. Off: `player.selectTextTrack(null)`. Read back:
  `getTextTracks().find(t => t.active)`. Audio: `player.selectAudioTrack(track)`; playback goes on without a stall
  and a pinned height stays.
- Without `setVideoContainer` before `attach()` the displayer is the native one: cues are `video.textTracks[i]`
  `VTTCue`s drawn by Chrome at the bottom of the video, movable with
  `video::-webkit-media-text-track-container { transform: translateY(-80px); }`.
- `unload()` + `load()` resets audio, text and height to the defaults; `configure({preferredAudio, preferredText})`
  survives it.
- Cue times are exact for `wvtt`, `stpp` and HLS WebVTT (no offset).
