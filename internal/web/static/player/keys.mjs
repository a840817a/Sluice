// Keyboard shortcuts of the player page: which key does what, when a key is
// left to the browser or to the control that has the focus, and what a held
// key repeats.
export const HELD_SEEK_INTERVAL = 200;

const ACTIONS = {
  ' ': 'toggle', k: 'toggle',
  arrowleft: 'back', j: 'back',
  arrowright: 'forward', l: 'forward',
  arrowup: 'louder', arrowdown: 'quieter',
  m: 'mute', f: 'fullscreen', i: 'pip', c: 'subtitles', escape: 'closeMenu',
};
// Shift turns the left and right arrows into the long seeks.
const LONG_ACTIONS = { arrowleft: 'backLong', arrowright: 'forwardLong' };
const ARROWS = new Set(['arrowleft', 'arrowright', 'arrowup', 'arrowdown']);
const SEEKS = new Set(['back', 'forward', 'backLong', 'forwardLong']);
const VOLUME = new Set(['louder', 'quieter']);

// focusKeepsKey reports whether the focused control gets this key instead of
// the player. A control the viewer walked to with Tab is being operated from
// the keyboard and keeps its own keys. One that only has the focus because the
// mouse clicked it does not: the viewer who clicks the mute button and then
// presses Space wants to pause.
function focusKeepsKey(focus, key) {
  if (focus.editable || focus.tag === 'TEXTAREA' || focus.tag === 'SELECT') return true;
  if (focus.tag === 'INPUT') return focus.type !== 'range' || (focus.tabbed && ARROWS.has(key));
  if (focus.tag === 'BUTTON' && key === ' ') return focus.tabbed || focus.menuItem;
  return false;
}

export function createShortcuts({ now }) {
  let lastSeek = -Infinity;
  return {
    // e is the keydown. focus describes the element that has the keyboard:
    // { tag, type, editable, tabbed, menuItem }. Returns null when the key is
    // not the player's. Otherwise { action, value, run }: value is the digit of
    // a number key, and run is false for a repeat of a held key that does
    // nothing more.
    read(e, focus) {
      // Chrome's autofill sends keydowns that carry no key at all.
      if (typeof e.key !== 'string' || e.ctrlKey || e.metaKey || e.altKey) return null;
      const key = e.key.toLowerCase();
      const digit = key.length === 1 && key >= '0' && key <= '9';
      const action = digit ? 'seekTo' : (e.shiftKey && LONG_ACTIONS[key]) || ACTIONS[key];
      if (!action || focusKeepsKey(focus, key)) return null;
      const hit = { action, value: digit ? Number(key) : null, run: true };
      // Held down, a seek key keeps seeking at a pace the viewer can stop in
      // time, the volume keys keep stepping, and the rest act once. Separate
      // presses always count, however fast.
      if (SEEKS.has(action)) {
        const t = now();
        if (e.repeat && t - lastSeek < HELD_SEEK_INTERVAL) hit.run = false;
        else lastSeek = t;
      } else if (e.repeat) {
        hit.run = VOLUME.has(action);
      }
      return hit;
    },
  };
}
