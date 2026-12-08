Shaka Player vendored asset

File:
- shaka-player.5.3.7.compiled.js
  sha256 c32ed678dafc01e7b548951d6477a999c6ca6399c2dc547aeafe8b5336b6b7c0

Source:
- https://cdn.jsdelivr.net/npm/shaka-player@5.3.7/dist/shaka-player.compiled.js
  (the npm package's build, 893,986 bytes). It is byte-identical to
  dist/shaka-player.compiled.js in the npm tarball shaka-player-5.3.7.tgz
  (registry shasum 8d258721757b3b05aedc931f9a1411825acc5b10). On 2026-12-08
  https://ajax.googleapis.com/ajax/libs/shaka-player/5.3.7/ answered 404, so
  that copy was not compared.

Project:
- https://github.com/shaka-project/shaka-player

Notes:
- Vendored to avoid runtime dependency on the external CDN.
- Everything under static/ is compiled into the gateway binary by go:embed and
  served publicly under /player-assets/, so only files actually referenced by a
  player page belong here.
- The v4.16.28 build was kept during the v5 upgrade for rollback and was removed
  on 2026-07-24 once both player pages had moved to 5.0.12. Re-download it from
  the same CDN path if a rollback is ever needed.
- 5.2.12 was replaced by 5.3.6 on 2026-12-03 and removed at once. Its sha256
  was b22dfdba631104c48a654cb623b08b0f79e2d52c83c0e9b4b7cff54730b55894;
  re-download it from the same jsDelivr path to roll back.
- 5.3.6 was replaced by 5.3.7 (bug fixes only) on 2026-12-08 and removed at
  once. Its sha256 was
  9e8560c7265b520ab9d08e6bc2f946f7c22bebc3c6b77ec860541c670093cc0b;
  re-download it from the same jsDelivr path to roll back.
- Do not go back to 5.0.12 for HLS sources. Its TS transmuxer
  (H264.getVideoSamples) reads slice_type one byte too late, so a non-IDR
  I-frame that carries its own SPS and is coded as several slices can be split
  into two samples. Chrome then raises PIPELINE_ERROR_DECODE, and Shaka's
  MediaSource recovery restarts playback from 0 with a black screen.
  ExpGolomb.readSliceType is fixed in 5.2.12.
