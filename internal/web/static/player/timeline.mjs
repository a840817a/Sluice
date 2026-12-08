// The progress bar's rules, pure: what a fraction of the bar means as a media
// time, how far along and how far buffered the bar is, and the words it shows.
// A timeline is what playback.timeline() returns, in media seconds:
// { live, start, end, position, bufferedEnd }. Live: start and end are the
// seek range. VOD: start is 0 and end the duration (0 when it is not finite).

// How far behind the live edge still counts as at it. The same threshold
// decides whether liveSync may pull playback back to the edge, so "behind" on
// screen means liveSync has let go.
export const LIVE_BEHIND_THRESHOLD = 10;

// Whether `behind` seconds behind the live edge is at the edge.
export function atLiveEdge(behind) {
  return behind <= LIVE_BEHIND_THRESHOLD;
}

const clamp = (x, low, high) => Math.max(low, Math.min(high, x));
const behindEdge = (tl, time) => Math.max(0, tl.end - time);

export function fmt(s) {
  if (!Number.isFinite(s)) return '0:00';
  s = Math.floor(s);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  return h > 0
    ? `${h}:${String(m).padStart(2, '0')}:${String(sec).padStart(2, '0')}`
    : `${m}:${String(sec).padStart(2, '0')}`;
}

// The length of what can be played.
function total(tl) {
  return Math.max(0, tl.end - tl.start);
}

// How far along the bar is: seconds from its start, which may lie outside it
// (the fraction keeps it in), and the length.
function along(tl) {
  return { pos: tl.position - tl.start, total: total(tl) };
}

// The fraction of the bar the position is at, 0 to 1.
export function positionFraction(tl) {
  const { pos, total: length } = along(tl);
  return length > 0 ? clamp(pos / length, 0, 1) : 0;
}

// The fraction of the bar that is buffered, 0 to 1.
export function bufferFraction(tl) {
  const length = total(tl);
  if (tl.bufferedEnd === null || length <= 0) return 0;
  return clamp((tl.bufferedEnd - tl.start) / length, 0, 1);
}

// The media time a fraction of the bar means.
export function timeAt(tl, fraction) {
  return tl.start + fraction * (tl.end - tl.start);
}

// The tooltip over a fraction of the bar.
export function labelAt(tl, fraction) {
  if (!tl.live) return fmt(fraction * total(tl));
  const behind = behindEdge(tl, timeAt(tl, fraction));
  return atLiveEdge(behind) ? 'LIVE' : `-${fmt(Math.round(behind))}`;
}

// The time text, and for a live channel whether the viewer is behind the edge
// (null for VOD, which has no Live button to say so).
export function timeDisplay(tl) {
  if (!tl.live) {
    const { pos, total: length } = along(tl);
    return { text: `${fmt(pos)} / ${fmt(length)}`, behind: null };
  }
  const behind = behindEdge(tl, tl.position);
  const atEdge = atLiveEdge(behind);
  return { text: atEdge ? '' : `-${fmt(Math.round(behind))}`, behind: !atEdge };
}
