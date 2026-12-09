#!/bin/bash
# Regenerates testdata/tracks (or another directory) from nothing. See README.md.
#   bash testdata/tracks/generate.sh [OUTDIR]     (default: the directory of this script)
# Needs ffmpeg 9 and Go (for gen/); it writes only below OUTDIR/dash and OUTDIR/hls.
set -eu
export PATH=/opt/homebrew/bin:$PATH
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../.." && pwd)
OUT=${1:-$HERE}
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
rm -rf "$OUT/dash" "$OUT/hls"
mkdir -p "$OUT/dash" "$OUT/hls"

# 10 s, 8 fps, testsrc (its burnt-in clock names the frame), in two sizes (160x90 and 96x54, so a
# player has a quality to choose), GOP of 16 frames = 2 s, no B-frames so media time starts at 0.
# Audio is digital silence, AAC mono 16 kHz.
VSRC=(-f lavfi -i testsrc=size=160x90:rate=8:duration=10)
ASRC=(-f lavfi -i anullsrc=r=16000:cl=mono)
ENC=(-c:v libx264 -profile:v baseline -preset veryfast -b:v:0 40k -b:v:1 20k -g 16 -keyint_min 16 -sc_threshold 0 -pix_fmt yuv420p -bf 0
     -c:a aac -b:a 16k -flags:v +bitexact -flags:a +bitexact -fflags +bitexact -map_metadata -1 -t 10)

gen() { (cd "$ROOT" && go run ./testdata/tracks/gen "$@"); }

# ---- A. DASH: video + three audio AdaptationSets, from ffmpeg's dash muxer -------------------
ffmpeg -v error -y "${VSRC[@]}" "${ASRC[@]}" "${ASRC[@]}" "${ASRC[@]}" \
  -filter_complex '[0:v]split=2[hi][lo];[lo]scale=96:54[lo]' -map '[hi]' -map '[lo]' -map 1:a -map 2:a -map 3:a "${ENC[@]}" \
  -metadata:s:a:0 language=eng -metadata:s:a:1 language=jpn -metadata:s:a:2 language=eng \
  -f dash -dash_segment_type mp4 -seg_duration 2 -use_timeline 1 -use_template 1 \
  -init_seg_name 'init-$RepresentationID$.m4s' -media_seg_name 'seg-$RepresentationID$-$Number$.m4s' \
  -adaptation_sets "id=0,streams=0,1 id=1,streams=2 id=2,streams=3 id=3,streams=4" "$OUT/dash/ffmpeg.mpd"

# Text: wvtt (English, Representation 5) and stpp (Japanese, Representation 6).
gen -kind wvtt -label EN -iso eng -dir "$OUT/dash" -id 5
gen -kind stpp -label JA -iso jpn -xmllang ja -dir "$OUT/dash" -id 6

# The MPD is hand-written (src/dash.mpd, copied as it is). ffmpeg's own MPD is not used: its audio
# timeline is one AAC frame off. Check that the segments start where the timelines in it say.
rm "$OUT/dash/ffmpeg.mpd"
tfdt() { mp4dump "$OUT/dash/seg-$1-$2.m4s" | grep 'base media decode time' | sed 's/.*= //'; }
for rep in 0 1 2 3 4 5 6; do
  case $rep in [01]) want="0 32768 65536 98304 131072";; [234]) want="0 32768 65536 97280 129024";; *) want="0 2000 4000 6000 8000";; esac
  got=$(for n in 1 2 3 4 5; do tfdt $rep $n; done | tr '\n' ' ')
  [ "$got" = "$want " ] || { echo "Representation $rep: tfdt $got, expected $want" >&2; exit 1; }
done
cp "$HERE/src/dash.mpd" "$OUT/dash/manifest.mpd"

# ---- B. HLS: fMP4 video + two demuxed audio renditions (ffmpeg's hls muxer), WebVTT subtitles ---
ffmpeg -v error -y "${VSRC[@]}" "${ASRC[@]}" "${ASRC[@]}" \
  -filter_complex '[0:v]split=2[hi][lo];[lo]scale=96:54[lo]' -map '[hi]' -map '[lo]' -map 1:a -map 2:a "${ENC[@]}" \
  -f hls -hls_time 2 -hls_list_size 0 -hls_playlist_type vod -hls_segment_type fmp4 \
  -hls_flags independent_segments \
  -master_pl_name ffmpeg-master.m3u8 \
  -var_stream_map "v:0,agroup:aud,name:video v:1,agroup:aud,name:video_low a:0,agroup:aud,language:en,name:en,default:yes a:1,agroup:aud,language:ja,name:ja" \
  -hls_fmp4_init_filename 'init-%v.mp4' -hls_segment_filename "$OUT/hls/%v-%d.m4s" "$OUT/hls/%v.m3u8"
rm "$OUT/hls/ffmpeg-master.m3u8"
gen -kind vtt -label EN -dir "$OUT/hls" -id sub-en
gen -kind vtt -label ZH -dir "$OUT/hls" -id sub-zh
for m in master master_default master_forced; do cp "$HERE/src/hls-$m.m3u8" "$OUT/hls/$m.m3u8"; done
