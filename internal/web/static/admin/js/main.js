// Boot: wires the poll loop, the summary and the filters to the page.

import * as api from './api.js';
import { summarize } from './card-view.mjs';
import { fillError, patchText, renderCards } from './cards.js';
import { createPoller, markFilter, matchesFilter, summaryView } from './dashboard.mjs';
import * as forms from './forms.js';
import * as exportsUI from './exports.js';
import { initMenus } from './menu.js';
import { initDialog } from './dialog.js';
import { renderDisk } from './disk.js';
import { clearMsg, clearMsgIf, showMsg } from './toast.js';

// ── poll loop ───────────────────────────────────────────────────────────────

/** The outage notice on screen, so recovery clears that one and no other. */
let outageText = null;

const poller = createPoller({
  // Exports ride along on the same tick. Their list failing must not take the
  // channel list down with it, so it degrades to "unchanged". The disk's
  // answer degrades to "unknown": the page then says so rather than show
  // figures it can no longer vouch for.
  fetch: async signal => {
    const [channels, exports, disk] = await Promise.all([
      api.listChannels(signal),
      api.listExports(signal).catch(() => null),
      api.getDisk(signal).catch(() => null),
    ]);
    return { channels, exports, disk };
  },
  render({ channels, exports, disk }) {
    renderCards(document.getElementById('channelList'), channels || {}, exports);
    exportsUI.renderExports(exports, channels || {});
    renderDisk(disk);
    if (disk && disk.history_default) forms.setHistoryDefault(disk.history_default, disk.cleanup);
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
  box.className = 'empty state failed';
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

/**
 * Writes "figure unit" text with the unit in its own element, so it can be set
 * small without markup in the data.
 */
function setFigure(key, text) {
  const el = document.querySelector(`[data-sum="${key}"]`);
  if (el.dataset.v === text) return;
  el.dataset.v = text;
  const [num, unit] = text.split(' ');
  el.textContent = '';
  el.append(num);
  if (unit) {
    const u = document.createElement('span');
    u.className = 'unit';
    u.textContent = ` ${unit}`;
    el.append(u);
  }
}

/** Fills the summary and the filter-chip counts from one poll's summary. */
function renderSummary(s) {
  const v = summaryView(s);
  setSum('total', v.total.text);
  setSum('running', v.running.text);
  document.querySelector('[data-sum="running"]').classList.toggle('ok', v.running.hot);
  document.querySelector('[data-filter="degraded"]').classList.toggle('none', !v['count.degraded'].hot);
  setFigure('throughput', v.throughput.text);
  setFigure('stored', v.stored.text);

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
  chips.addEventListener('click', e => {
    const btn = e.target.closest('[data-filter]');
    if (!btn) return;
    activeFilter = btn.dataset.filter;
    markFilter(chips.querySelectorAll('[data-filter]'), activeFilter);
    applyFilter();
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
  stop: forms.stopChannel,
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
