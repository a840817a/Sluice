// The confirmation dialog for actions that used window.confirm: restart,
// convert to VOD, restore live, and deleting an Export.
//
// A native confirm cannot be styled, shows the page's address as its title,
// and only offers 確定／取消. This one matches the delete-channel dialog, names
// the action on its button, and resolves a promise with the operator's choice.

import { closeOverlay, openOverlay } from './overlay.js';

/** The pending answer: resolves with true (confirmed) or false (cancelled). */
let settle = null;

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

  // Cancel is the safe choice and carries data-autofocus, so it takes focus:
  // Enter does not destroy. Escape and the backdrop answer no.
  openOverlay($('confirmOverlay'), { dismiss: () => close(false) });
  return new Promise(resolve => { settle = resolve; });
}

function close(answer) {
  if (!settle) return;
  const done = settle;
  settle = null;
  closeOverlay($('confirmOverlay'));
  done(answer);
}

export function initDialog() {
  $('confirmOverlay').addEventListener('click', e => {
    const btn = e.target.closest('[data-confirm]');
    if (btn) close(btn.dataset.confirm === 'ok');
  });
}
