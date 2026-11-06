# MPEG-TS test fixtures

Small HLS clips (2 s, 160x90, 0.5 s segments, GOP 12, so four segments each) in
MPEG-TS, one directory per case. Each directory has the segments (`seg-N.ts`), the
playlist ffmpeg wrote (`playlist.m3u8`), and, where the case exports, `ref.mp4`: what
`ffmpeg -c copy` makes of the playlist. The Go tests (`internal/tsdemux`,
`internal/export`, `internal/httpapi`) compare the access units of an export with
`ref.mp4` byte for byte, after dropping the parameter sets and delimiters (H.264 NAL
types 7, 8, 9; H.265 32..35) that ffmpeg keeps in the `avcC`/`hvcC` instead, and the
presentation time differences within a tolerance of a tick or two.

| Directory | What it is | Expected |
|---|---|---|
| `h264_aac` | H.264 main with `-bf 2` (B-frames) + AAC, muxed | exports |
| `hevc_aac` | H.265 with B-frames + AAC | exports |
| `h264_mp3` | H.264 + MP3 | exports |
| `h264_ac3` | H.264 + AC-3 (stream type 0x81) | exports |
| `h264_eac3` | H.264 + E-AC-3 (stream type 0x87) | exports |
| `two_audio` | H.264 + two AAC streams (`eng`, `fra`) | exports the first audio; `ref.mp4` holds both |
| `demuxed` | `video-N.ts` and `audio-N.ts` of `h264_aac`, as separate renditions (five audio segments) | exports; its reference is `h264_aac/ref.mp4` |
| `mpeg2` | MPEG-2 video + AAC | refused, `unsupported_codec` |
| `wrap` | `h264_aac` with timestamps that cross 2^33 in the first segment | exports |
| `disc_b` | another clip whose timestamps start at 50 s; the tests store it after `h264_aac` with a discontinuity before it | exports as a second stretch |
| `aes128` | `h264_aac` re-cut as HLS AES-128 ciphertext; key in `aes128.key`, IV `00112233445566778899aabbccddeeff` | exports with the key; samples equal `aes128_clear` |
| `aes128_clear` | the same cut without encryption | exports |
| `sample_aes` | Bento4 `mp42hls` SAMPLE-AES, H.264 + AAC; the PMT lists stream types 0xdb and 0xcf | refused, `ts_sample_aes` |

The keys are test keys only. The output is not byte-stable across tool versions; the tests
only compare the fixtures with their own references.

## Regenerating

ffmpeg 9.0.2 (libx264, libx265, libmp3lame), Bento4 1.6.0-641 `mp42hls`. Run in an empty
directory, with bash (it uses arrays):

```sh
export PATH=/opt/homebrew/bin:$PATH

VSRC=(-f lavfi -i testsrc=size=160x90:rate=24:duration=2)
ASRC=(-f lavfi -i sine=frequency=440:sample_rate=48000:duration=2)
H264=(-c:v libx264 -profile:v main -bf 2 -preset veryfast -b:v 40k -g 12 -keyint_min 12 -sc_threshold 0 -pix_fmt yuv420p)
HEVC=(-c:v libx265 -preset veryfast -b:v 40k -g 12 -keyint_min 12 -pix_fmt yuv420p -x265-params bframes=2:scenecut=0:keyint=12:min-keyint=12:log-level=error)
HLS=(-f hls -hls_time 0.5 -hls_list_size 0 -hls_playlist_type vod)

# seg NAME [ffmpeg args...]: segments into NAME/seg-N.ts plus a reference NAME/ref.mp4
seg() {
  local name=$1; shift
  mkdir -p "$name"
  ffmpeg -v error -y "$@" "${HLS[@]}" -hls_segment_filename "$name/seg-%d.ts" "$name/playlist.m3u8"
}
ref() { ffmpeg -v error -y -i "$1/playlist.m3u8" -map 0 -c copy -movflags +faststart "$1/ref.mp4"; }

seg h264_aac "${VSRC[@]}" "${ASRC[@]}" "${H264[@]}" -c:a aac -b:a 32k -ac 1 -shortest; ref h264_aac
seg hevc_aac "${VSRC[@]}" "${ASRC[@]}" "${HEVC[@]}" -tag:v hvc1 -c:a aac -b:a 32k -ac 1 -shortest; ref hevc_aac
seg h264_mp3 "${VSRC[@]}" "${ASRC[@]}" "${H264[@]}" -c:a libmp3lame -b:a 48k -ac 1 -shortest; ref h264_mp3
seg h264_ac3 "${VSRC[@]}" "${ASRC[@]}" "${H264[@]}" -c:a ac3 -b:a 64k -ac 1 -shortest; ref h264_ac3
seg h264_eac3 "${VSRC[@]}" "${ASRC[@]}" "${H264[@]}" -c:a eac3 -b:a 64k -ac 1 -shortest; ref h264_eac3
seg two_audio "${VSRC[@]}" "${ASRC[@]}" -f lavfi -i sine=frequency=880:sample_rate=44100:duration=2 \
    -map 0:v -map 1:a -map 2:a "${H264[@]}" -c:a aac -b:a 32k -ac 1 -metadata:s:a:0 language=eng -metadata:s:a:1 language=fra -shortest; ref two_audio
seg mpeg2 "${VSRC[@]}" "${ASRC[@]}" -c:v mpeg2video -b:v 100k -g 12 -c:a aac -b:a 32k -ac 1 -shortest

# Demuxed: the video-only and the audio-only variants of h264_aac, from the same encode
# (their samples are h264_aac's, so h264_aac/ref.mp4 is their reference).
mkdir -p demuxed
ffmpeg -v error -y -i h264_aac/playlist.m3u8 -map 0:v -c copy "${HLS[@]}" -hls_segment_filename demuxed/video-%d.ts demuxed/video.m3u8
ffmpeg -v error -y -i h264_aac/playlist.m3u8 -map 0:a -c copy "${HLS[@]}" -hls_segment_filename demuxed/audio-%d.ts demuxed/audio.m3u8

# PTS wrap: 2^33 ticks is 95443.7 s, so a start at 95442 s (plus ffmpeg's 1.48 s initial delay) wraps 0.23 s into the first segment.
seg wrap "${VSRC[@]}" "${ASRC[@]}" "${H264[@]}" -c:a aac -b:a 32k -ac 1 -shortest -output_ts_offset 95442
ref wrap

# Discontinuity: a second clip (other picture, other tone) whose timestamps start elsewhere.
seg disc_b -f lavfi -i testsrc2=size=160x90:rate=24:duration=2 -f lavfi -i sine=frequency=660:sample_rate=48000:duration=2 \
    "${H264[@]}" -c:a aac -b:a 32k -ac 1 -shortest -output_ts_offset 50
ref disc_b

# AES-128: the segments of h264_aac re-cut with a key, and the same cut without one.
printf 'KKKKKKKKKKKKKKKK' > aes128.key
printf 'http://origin.test/key\naes128.key\n00112233445566778899aabbccddeeff\n' > aes.keyinfo
mkdir -p aes128 aes128_clear
ffmpeg -v error -y -i h264_aac/playlist.m3u8 -c copy "${HLS[@]}" -hls_key_info_file aes.keyinfo -hls_segment_filename aes128/seg-%d.ts aes128/playlist.m3u8
ffmpeg -v error -y -i h264_aac/playlist.m3u8 -c copy "${HLS[@]}" -hls_segment_filename aes128_clear/seg-%d.ts aes128_clear/playlist.m3u8
ref aes128_clear
rm aes.keyinfo

# SAMPLE-AES (Bento4): H.264 + AAC, PMT stream types 0xdb and 0xcf.
mkdir -p sample_aes
mp42hls --segment-duration 1 --encryption-mode SAMPLE-AES --encryption-key 00112233445566778899aabbccddeeff \
  --encryption-key-uri key.bin --index-filename sample_aes/playlist.m3u8 \
  --segment-filename-template 'sample_aes/seg-%d.ts' h264_aac/ref.mp4
rm -f iframes.m3u8
```
