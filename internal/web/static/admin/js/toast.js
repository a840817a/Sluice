// The toast: one message fixed to the viewport, so it is seen wherever the page
// is scrolled.

let msgTimer = null;

/**
 * Shows a notification in the toast.
 *
 * Success clears itself after a few seconds; the timer handle is kept so a new
 * message cancels the previous countdown, otherwise an older timeout fires and
 * wipes the newer message off the screen. An error is sticky by default: one
 * that vanished while the operator looked elsewhere would never be read, so it
 * stays until closed or replaced.
 */
export function showMsg(text, type, { sticky = type === 'err', detail = '' } = {}) {
  const el = document.getElementById('msg');
  document.getElementById('msgText').textContent = text;
  // The server's own words, when this page could not translate them.
  const more = document.getElementById('msgDetail');
  more.textContent = detail ? `詳細資訊：${detail}` : '';
  more.hidden = !detail;
  el.className = `toast ${type}`;
  el.setAttribute('aria-live', type === 'err' ? 'assertive' : 'polite');
  el.hidden = false;
  if (msgTimer) {
    clearTimeout(msgTimer);
    msgTimer = null;
  }
  if (!sticky) {
    msgTimer = setTimeout(clearMsg, 4000);
  }
}

export function clearMsg() {
  const el = document.getElementById('msg');
  el.hidden = true;
  document.getElementById('msgText').textContent = '';
  if (msgTimer) {
    clearTimeout(msgTimer);
    msgTimer = null;
  }
}

/**
 * Clears the toast only if it still shows `text`, so the notice that went away
 * is the one meant and not a message the operator has not read yet.
 */
export function clearMsgIf(text) {
  if (document.getElementById('msgText').textContent === text) clearMsg();
}
