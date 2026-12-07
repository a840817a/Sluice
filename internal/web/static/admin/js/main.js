// Boot: wires the poll loop, the summary and the filters to the page.

import * as api from './api.js';
import { summarize } from './card-view.mjs';
import { fillError, patchText, renderCards } from './cards.js';
import { createPoller, markFilter, matchesFilter, nextFilter, summaryView } from './dashboard.mjs';
import * as forms from './forms.js';
import * as exportsUI from './exports.js';
import { initMenus } from './menu.js';
import { initDialog } from './dialog.js';
import { clearMsg, clearMsgIf, showMsg } from './toast.js';

// ── poll loop ───────────────────────────────────────────────────────────────

/** The outage notice on screen, so recovery clears that one and no other. */
let outageText = null;

const poller = createPoller({
  // Exports ride along on the same tick. Their list failing must not take the
  // channel list down with it, so it degrades to "unchanged".
  fetch: async signal => {
    const [channels, exports] = await Promise.all([
      api.listChannels(signal),
      api.listExports(signal).catch(() => null),
    ]);
    return { channels, exports };
  },
  render({ channels, exports }) {
    renderCards(document.getElementById('channelList'), channels || {});
    exportsUI.renderExports(exports, channels || {});
    renderSummary(summarize(channels || {}));
    applyFilter();
  },
  onOutage(kind, text) {
    if (kind === 'toast') {
      outageText = text;
      showMsg(text, 'err', { sticky: true });
    } else {
      showLoadFailed(text);
    }
  },
  onRecover() {
    if (outageText) clearMsgIf(outageText);
    outageText = null;
  },
  onHealth: setGateway,
  isHidden: () => document.hidden,
});

/**
 * Replaces the 「載入中…」 placeholder when the very first poll fails: the page
 * has nothing to show, and saying it is loading would be untrue. The first
 * successful render removes it like any .empty placeholder.
 */
function showLoadFailed(reason) {
  const list = document.getElementById('channelList');
  list.textContent = '';
  const box = document.createElement('div');
  box.className = 'empty empty-state failed';
  const p = document.createElement('p');
  fillError(p, '還拿不到頻道資料。gateway 恢復後會自動載入。', reason);
  const retry = document.createElement('button');
  retry.type = 'button';
  retry.className = 'btn';
  retry.textContent = '立即重試';
  retry.addEventListener('click', refreshNow);
  box.append(p, retry);
  list.append(box);
}

/** Refreshes now, resetting the cadence. Used after a mutating action. */
function refreshNow() {
  poller.now();
}

// ── summary, filters, gateway status ────────────────────────────────────────

function setSum(key, text) {
  const el = document.querySelector(`[data-sum="${key}"]`);
  if (el && el.textContent !== text) el.textContent = text;
}

function setCount(key, text) {
  const el = document.querySelector(`[data-count="${key}"]`);
  if (el && el.textContent !== text) el.textContent = text;
}

/** Fills the four tiles and the filter-chip counts from one poll's summary. */
function renderSummary(s) {
  const v = summaryView(s);
  setSum('total', v.total.text);
  setSum('running', v.running.text);
  setSum('degraded', v.degraded.text);
  setSum('degradedNames', v.degradedNames.text);
  document.querySelector('[data-sum-tile="degraded"]').classList.toggle('alert', v.degraded.hot);
  document.querySelector('[data-sum="running"]').classList.toggle('ok', v.running.hot);
  document.querySelector('[data-sum="degraded"]').classList.toggle('err', v.degraded.hot);
  document.querySelector('[data-filter="degraded"]').classList.toggle('none', !v['count.degraded'].hot);

  const tp = document.querySelector('[data-sum="throughput"]');
  // Split value and unit so the unit can be set small without markup in data.
  const [num, unit] = v.throughput.text.split(' ');
  if (tp.dataset.v !== v.throughput.text) {
    tp.dataset.v = v.throughput.text;
    tp.textContent = '';
    tp.append(num);
    if (unit) {
      const u = document.createElement('span');
      u.className = 'unit';
      u.textContent = ` ${unit}`;
      tp.append(u);
    }
  }
  setSum('stored', v.stored.text);

  for (const chip of ['all', 'live', 'ingesting', 'vod', 'degraded', 'stopped']) {
    setCount(chip, v[`count.${chip}`].text);
  }
}

let activeFilter = 'all';
let query = '';

/**
 * Hides cards that fail the active chip or the search box. Cards carry their
 * keys as data attributes, written by cards.js on every render, so this never
 * needs the payload and can run on every keystroke. A group's heading counts
 * the cards showing under it, and hides when there are none.
 */
function applyFilter() {
  const list = document.getElementById('channelList');
  let shown = 0;
  const shownIn = {};
  list.querySelectorAll('.ch-card').forEach(card => {
    const ok = matchesFilter({
      mode: card.dataset.mode,
      degraded: card.dataset.degraded === '1',
      search: card.dataset.search || '',
    }, activeFilter, query);
    card.hidden = !ok;
    if (!ok) return;
    shown++;
    shownIn[card.dataset.group] = (shownIn[card.dataset.group] || 0) + 1;
  });
  list.querySelectorAll('.ch-group').forEach(head => {
    const n = shownIn[head.dataset.group] || 0;
    head.hidden = n === 0;
    patchText(head.querySelector('.n'), n);
  });

  // "No match" is distinct from "no channels": the latter is rendered by
  // cards.js and must not be duplicated here.
  let note = list.querySelector('.empty.filtered');
  const hasCards = list.querySelector('.ch-card') !== null;
  if (hasCards && shown === 0) {
    if (!note) {
      note = document.createElement('p');
      note.className = 'empty filtered';
      note.textContent = '沒有符合條件的頻道。';
      list.appendChild(note);
    }
  } else if (note) {
    note.remove();
  }
}

function initFilters() {
  const chips = document.getElementById('filters');
  const tile = document.getElementById('degradedTile');
  const setFilter = name => {
    activeFilter = name;
    markFilter(chips.querySelectorAll('[data-filter]'), tile, name);
    applyFilter();
  };
  chips.addEventListener('click', e => {
    const btn = e.target.closest('[data-filter]');
    if (btn) setFilter(nextFilter(activeFilter, btn.dataset.filter));
  });
  tile.addEventListener('click', () => {
    setFilter(nextFilter(activeFilter, 'tile'));
  });

  const search = document.getElementById('search');
  search.addEventListener('input', () => {
    query = search.value.trim().toLowerCase();
    applyFilter();
  });
}

function setGateway(ok) {
  const box = document.getElementById('gwStatus');
  const state = ok ? 'ok' : 'err';
  if (box.dataset.state !== state) {
    box.dataset.state = state;
    document.getElementById('gwText').textContent = ok ? '已連線' : '無回應';
  }
}

// ── card actions ────────────────────────────────────────────────────────────

const ACTIONS = {
  edit: forms.openEdit,
  restart: forms.restartChannel,
  delete: forms.deleteChannel,
  vod: forms.transitionToVOD,
  'restore-live': forms.restoreToLive,
  export: exportsUI.openExport,
  // These two sit on a row of an Exports list, which names its Export by id.
  'export-cancel': exportsUI.cancelExport,
  'export-delete': exportsUI.deleteExport,
};

/**
 * One delegated listener for every card button, attached to the container rather
 * than to the buttons. Cards are reconciled in place and can be added or removed
 * on any tick, so per-button handlers would need re-binding constantly; this one
 * survives every update. The page-level Exports list is handled by the same
 * function: a button naming an Export (`data-export-id`) acts on that Export,
 * any other acts on the channel of the card it sits in.
 */
function initCardActions() {
  const onClick = e => {
    const btn = e.target.closest('[data-action]');
    if (!btn) return;
    const card = btn.closest('[data-channel-id]');
    const id = btn.dataset.exportId || (card && card.dataset.channelId);
    if (!id) return;
    const fn = ACTIONS[btn.dataset.action];
    if (fn) fn(id);
  };
  document.getElementById('channelList').addEventListener('click', onClick);
  document.getElementById('orphanExports').addEventListener('click', onClick);
}

// ── boot ────────────────────────────────────────────────────────────────────

forms.configure({ message: showMsg, changed: refreshNow });
forms.initForms();
exportsUI.configure({ message: showMsg, changed: refreshNow });
exportsUI.initExports();
initCardActions();
initMenus();
initDialog();
document.getElementById('msgClose').addEventListener('click', clearMsg);
initFilters();

document.addEventListener('visibilitychange', () => {
  if (!document.hidden) poller.now();
});

poller.start();
