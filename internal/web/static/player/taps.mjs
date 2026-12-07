// Taps on the video surface. One tap plays or pauses, after a short wait that
// tells it apart from the start of a double tap. Two taps skip ten seconds, and
// every further tap of the run skips ten more: a viewer who wants to go further
// keeps tapping, so a tap that follows a skip is never a play or a pause.
export const DOUBLE_TAP_MOUSE = 250;
// A finger is slower than a mouse button, and a touch tap that only reveals the
// controls costs nothing by waiting.
export const DOUBLE_TAP_TOUCH = 350;
export const RUN_WINDOW = 600;

// onToggle() plays or pauses. onSkip(side, count) skips once more: side is -1
// (back) or +1 (forward), count is how many skips this run has made on that
// side. onBusy(busy, touch) reports whether a tap is being waited on or a run
// is open, and whether a finger started it.
export function createSurfaceTaps({ setTimeout, clearTimeout, onToggle, onSkip, onBusy = () => {} }) {
  let waiting = null; // timer of a first tap that may yet become a double tap
  let run = null;     // { side, count, timer } while a run of skips is open
  let byTouch = false;
  const report = () => onBusy(waiting !== null || run !== null, byTouch);

  function skip(side, count) {
    run = { side, count, timer: setTimeout(() => { run = null; report(); }, RUN_WINDOW) };
    report();
    onSkip(side, count);
  }

  return {
    // toggles says whether this tap, left alone, plays or pauses: a tap that
    // only revealed the controls does not.
    tap({ side, touch, toggles }) {
      if (run) {
        clearTimeout(run.timer);
        skip(side, side === run.side ? run.count + 1 : 1);
        return;
      }
      if (waiting !== null) {
        clearTimeout(waiting);
        waiting = null;
        skip(side, 1);
        return;
      }
      byTouch = touch;
      waiting = setTimeout(() => {
        waiting = null;
        report();
        if (toggles) onToggle();
      }, touch ? DOUBLE_TAP_TOUCH : DOUBLE_TAP_MOUSE);
      report();
    },
  };
}
