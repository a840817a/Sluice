// What the page says about the disk: the used and free figures in the page
// head, the low-space notice under it, and the list of directories no channel
// owns. What to say is
// dashboard.mjs's diskView; this file writes it.
//
// Directory names come from the disk and reach this page unescaped, so they
// are written exclusively via textContent, as everything else here is.

import { applyRefs, collectRefs, patchText, placeInOrder } from './cards.js';
import { diskView } from './dashboard.mjs';

/** directory name → { root, refs } for every row currently in the list. */
const rows = new Map();

/**
 * Draws one /admin/api/disk answer, or null for a call that failed. The list is
 * reconciled like the Exports lists: a row is made once and rewritten in place.
 */
export function renderDisk(disk) {
  const view = diskView(disk);
  patchText(document.getElementById('diskUsed'), view.used.text);
  patchText(document.getElementById('diskFree'), view.free.text);
  applyRefs({ note: document.getElementById('lowSpaceNote') }, { note: view.lowSpace }, 'low-space notice');
  document.getElementById('leftovers').hidden = view.leftovers.length === 0;

  const ul = document.getElementById('leftoverList');
  const seen = new Set();
  view.leftovers.forEach(({ key, refs }) => {
    seen.add(key);
    let row = rows.get(key);
    if (!row) {
      const root = document.getElementById('leftoverRowTpl').content.cloneNode(true).querySelector('li');
      row = { root, refs: collectRefs(root) };
      rows.set(key, row);
    }
    applyRefs(row.refs, refs, 'leftover row');
  });
  rows.forEach((row, key) => {
    if (!seen.has(key)) {
      row.root.remove();
      rows.delete(key);
    }
  });
  placeInOrder(ul, view.leftovers.map(l => rows.get(l.key).root));
}
