// The owner of the page's overlays: the add, edit and delete drawers, the
// confirmation dialog and the Export drawer. Each is a .drawer-overlay beside
// .shell in index.html. A user (forms.js, dialog.js, exports.js) opens and
// closes its overlay through here and says what dismissing it means; this file
// decides where focus goes, what the page behind can reach, and which overlay
// Escape and a click on the backdrop act on.

/**
 * The open overlays, the oldest first; the last one is on top. Each entry holds
 * the overlay, what dismisses it, and what had focus before it opened.
 */
const open = [];

const top = () => (open.length ? open[open.length - 1] : null);

/**
 * Makes the page behind the top overlay unreachable. An inert element takes no
 * focus, Tab skips it and a click does not land on it; so while any overlay is
 * open the page and every overlay but the top one are inert. The toast is a
 * sibling of both and stays usable.
 */
function refreshInert() {
  const on = top();
  const shell = document.querySelector('.shell');
  if (shell) shell.inert = on !== null;
  document.querySelectorAll('.drawer-overlay').forEach(el => {
    el.inert = on !== null && el !== on.el;
  });
}

/**
 * Opens an overlay on top of the others and moves focus into it: to its
 * [data-autofocus] element, else its first field. Opening one that is already
 * open changes nothing.
 *
 * @param {Element} el the .drawer-overlay
 * @param {object} o
 * @param {() => void} o.dismiss what Escape and a click on the backdrop do; the
 *   user's own close, which ends in closeOverlay
 */
export function openOverlay(el, { dismiss }) {
  if (open.some(o => o.el === el)) return;
  open.push({ el, dismiss, back: document.activeElement || null });
  el.classList.add('open');
  refreshInert();
  const first = el.querySelector('[data-autofocus]') || el.querySelector('input:not([type="checkbox"])');
  if (first) first.focus();
}

/**
 * Closes an overlay. If it was the top one, focus goes back to what had it
 * before the overlay opened, once the page behind is usable again. Closing one
 * that is not open does nothing.
 */
export function closeOverlay(el) {
  const i = open.findIndex(o => o.el === el);
  if (i < 0) return;
  const wasTop = i === open.length - 1;
  const [{ back }] = open.splice(i, 1);
  el.classList.remove('open');
  refreshInert();
  // The element may be gone: a deleted channel's card leaves the page.
  if (wasTop && back && back.isConnected && typeof back.focus === 'function') back.focus();
}

// Escape and a click on the backdrop act on the top overlay and no other. The
// listeners are added when this file loads, which the first user's import
// does: there is nothing to call, so nothing to forget or to call twice.
document.addEventListener('keydown', e => {
  const on = top();
  if (e.key === 'Escape' && on) on.dismiss();
});
document.addEventListener('click', e => {
  const on = top();
  if (on && e.target === on.el) on.dismiss();
});
