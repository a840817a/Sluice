// The confirmation dialog for actions that used window.confirm: restart,
// convert to VOD, restore live, and deleting an Export.
//
// A native confirm cannot be styled, shows the page's address as its title,
// and only offers 確定／取消. This one matches the delete-channel dialog, names
// the action on its button, and resolves a promise with the operator's choice.

/** The pending answer: resolves with true (confirmed) or false (cancelled). */
let settle = null;
/** What had focus before the dialog opened, handed back when it closes. */
let returnFocus = null;

const $ = id => document.getElementById(id);

/**
 * Asks the operator to confirm an action.
 *
 * @param {object} o
 * @param {string} o.title   the question, e.g. 重啟「體育台」？
 * @param {string[]} o.body  paragraphs of plain text (never markup)
 * @param {string} [o.warning] a paragraph shown as a warning box
 * @param {string} o.confirmLabel  the confirm button's text: the action itself
 * @param {boolean} [o.destructive] colours the confirm button red
 * @returns {Promise<boolean>}
 */
export function confirmAction({ title, body = [], warning = '', confirmLabel, destructive = false }) {
  if (settle) settle(false); // a second request replaces an unanswered one
  $('confirmHeading').textContent = title;
  const box = $('confirmBody');
  box.textContent = '';
  body.forEach(text => {
    const p = document.createElement('p');
    p.textContent = text;
    box.append(p);
  });
  if (warning) {
    const p = document.createElement('p');
    p.className = 'note warn';
    p.textContent = warning;
    box.append(p);
  }
  const ok = $('confirmOk');
  ok.textContent = confirmLabel;
  ok.classList.toggle('btn-destructive', destructive);

  returnFocus = document.activeElement || null;
  $('confirmOverlay').classList.add('open');
  // Cancel is the safe choice, so it takes focus: Enter does not destroy.
  const cancel = $('confirmOverlay').querySelector('[data-autofocus]');
  if (cancel) cancel.focus();
  return new Promise(resolve => { settle = resolve; });
}

function close(answer) {
  if (!settle) return;
  const done = settle;
  settle = null;
  $('confirmOverlay').classList.remove('open');
  const back = returnFocus;
  returnFocus = null;
  if (back && back.isConnected && typeof back.focus === 'function') back.focus();
  done(answer);
}

export function initDialog() {
  const overlay = $('confirmOverlay');
  overlay.addEventListener('click', e => {
    if (e.target === overlay) { close(false); return; }
    const btn = e.target.closest('[data-confirm]');
    if (btn) close(btn.dataset.confirm === 'ok');
  });
  document.addEventListener('keydown', e => {
    if (e.key === 'Escape' && settle) {
      e.stopPropagation();
      close(false);
    }
  }, true);
}
