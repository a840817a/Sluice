// Boot and the poll loop.

import * as api from './api.js';
import { summarize } from './card-view.mjs';
import { fillError, renderCards } from './cards.js';
import * as fmt from './format.mjs';
import * as forms from './forms.js';
import * as exportsUI from './exports.js';
import { initMenus } from './menu.js';
import { initDialog } from './dialog.js';

/** How often the channel list is refreshed while the tab is visible. */
const POLL_INTERVAL = 2000;

/** Bound a stalled response, including a body that never finishes arriving. */
const POLL_TIMEOUT = 10000;

/** Delay after the first failed poll, before backoff starts widening it. */
const POLL_ERROR_INTERVAL = 5000;

/**
 * Ceiling for the retry backoff. It also bounds how long a recovered gateway
 * keeps showing an outage notice, which is why it is not larger: this is a
 * single admin page, so retrying every 15s costs nothing, while a longer ceiling
 * would leave a stale error on screen well after everything was working again.
 * Returning to the tab retries immediately regardless.
 */
const POLL_ERROR_MAX = 15000;

// ── messages ────────────────────────────────────────────────────────────────

let msgTimer = null;

/**
 * Shows a notification in the toast, which is fixed to the viewport so it is
 * seen wherever the page is scrolled.
 *
 * Success clears itself after a few seconds; the timer handle is kept so a new
 * message cancels the previous countdown, otherwise an older timeout fires and
 * wipes the newer message off the screen. An error is sticky by default: one
 * that vanished while the operator looked elsewhere would never be read, so it
 * stays until closed or replaced.
 */
function showMsg(text, type, { sticky = type === 'err', detail = '' } = {}) {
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

function clearMsg() {
  const el = document.getElementById('msg');
  el.hidden = true;
  document.getElementById('msgText').textContent = '';
  if (msgTimer) {
    clearTimeout(msgTimer);
    msgTimer = null;
  }
}

// ── poll loop ───────────────────────────────────────────────────────────────

let pollTimer = null;
let inFlight = null;
let stopped = false;

/** Consecutive failed polls. Drives both the message and the retry backoff. */
let pollFailures = 0;
/** The outage notice on screen, so recovery clears that one and no other. */
let outageText = null;
/** Whether any poll has succeeded; until then a failure replaces 「載入中」. */
let loadedOnce = false;

function schedule(delay) {
  if (pollTimer) clearTimeout(pollTimer);
  if (stopped) return;
  pollTimer = setTimeout(poll, delay);
}

/** Retry delay after n consecutive failures: 5s, 10s, then 15s forever. */
function retryDelay(n) {
  return Math.min(POLL_ERROR_INTERVAL * 2 ** (n - 1), POLL_ERROR_MAX);
}

/**
 * Turns a failed poll into something an operator can act on. A dropped
 * connection surfaces as the browser's bare "Failed to fetch", which says
 * nothing about which end is at fault.
 */
function pollErrorText(err, timedOut) {
  const reason = pollReason(err, timedOut);
  return err && err.status === 401 ? reason : `${reason}，將持續重試…`;
}

/** Why a poll failed, in a few words: the cause, without what happens next. */
function pollReason(err, timedOut) {
  if (timedOut) return '取得頻道狀態逾時';
  if (err instanceof TypeError) return '無法連線到 gateway（可能正在重啟或已停止）';
  if (err.status === 401) return '登入已失效，正在前往登入頁…';
  // A proxy in front of the gateway answers with a bare status and no JSON
  // body, which api.js reports as just "HTTP 502".
  if (/^HTTP \d+$/.test(err.message)) return `gateway 回應異常（${err.message}）`;
  return `無法取得頻道狀態：${err.message}`;
}

/**
 * Fetches the channel list and renders it.
 *
 * The loop is a chain of setTimeout calls rather than a setInterval: at a
 * 2-second cadence a slow response would otherwise let requests pile up on top of
 * each other. Each poll also aborts the one before it, so a delayed response can
 * never land after a newer one and show stale numbers.
 */
async function poll() {
  if (stopped) return;

  // Nothing is visible, so nothing needs refreshing. The visibilitychange
  // handler resumes immediately when the tab comes back.
  if (document.hidden) {
    schedule(POLL_INTERVAL);
    return;
  }

  if (inFlight) inFlight.abort();
  const controller = new AbortController();
  inFlight = controller;
  let timedOut = false;
  const deadline = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, POLL_TIMEOUT);

  try {
    // Exports ride along on the same tick. Their list failing must not take the
    // channel list down with it, so it degrades to "unchanged".
    const [data, exportList] = await Promise.all([
      api.listChannels(controller.signal),
      api.listExports(controller.signal).catch(() => null),
    ]);
    if (controller.signal.aborted) return;
    // Recovered: drop the outage notice as soon as one poll gets through, so the
    // operator does not have to wonder whether it is still current.
    if (pollFailures > 0) {
      pollFailures = 0;
      if (outageText && document.getElementById('msgText').textContent === outageText) clearMsg();
      outageText = null;
    }
    loadedOnce = true;
    renderCards(document.getElementById('channelList'), data || {});
    exportsUI.renderExports(exportList, data || {});
    renderSummary(summarize(data || {}));
    applyFilter();
    setGateway(true);
    schedule(POLL_INTERVAL);
  } catch (err) {
    if (inFlight !== controller) return; // superseded by a newer poll
    if (err.name === 'AbortError' && !timedOut) return;
    pollFailures++;
    // Announced once, on the transition from healthy to failing, and left on
    // screen until it recovers. Re-announcing every retry made the message
    // re-trigger every few seconds and never settle — the outage is one event,
    // not one per attempt.
    //
    // Before anything has loaded, the empty list says it instead: the same
    // news in a toast as well only repeated it.
    if (pollFailures === 1) {
      if (loadedOnce) {
        outageText = pollErrorText(err, timedOut);
        showMsg(outageText, 'err', { sticky: true });
      } else {
        showLoadFailed(pollReason(err, timedOut));
      }
    }
    setGateway(false);
    schedule(retryDelay(pollFailures));
  } finally {
    clearTimeout(deadline);
    if (inFlight === controller) inFlight = null;
  }
}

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
  schedule(0);
}

// ── summary, filters, gateway status ────────────────────────────────────────

function setSum(key, text) {
  const el = document.querySelector(`[data-sum="${key}"]`);
  if (el && el.textContent !== text) el.textContent = text;
}

function setCount(key, n) {
  const el = document.querySelector(`[data-count="${key}"]`);
  const s = fmt.int(n);
  if (el && el.textContent !== s) el.textContent = s;
}

/** Fills the four tiles and the filter-chip counts from one poll's summary. */
function renderSummary(s) {
  setSum('total', fmt.int(s.total));
  setSum('running', fmt.int(s.running));
  setSum('degraded', fmt.int(s.degraded));
  setSum('degradedNames', s.degradedNames.join('、'));
  document.querySelector('[data-sum-tile="degraded"]').classList.toggle('alert', s.degraded > 0);
  // Colour carries meaning only when there is something to see: a red 0 would
  // say "act on this" about nothing.
  document.querySelector('[data-sum="running"]').classList.toggle('ok', s.running > 0);
  document.querySelector('[data-sum="degraded"]').classList.toggle('err', s.degraded > 0);
  document.querySelector('[data-filter="degraded"]').classList.toggle('none', s.degraded === 0);

  const tp = document.querySelector('[data-sum="throughput"]');
  const rate = s.bytesPerSec > 0 ? fmt.bytes(s.bytesPerSec) : '—';
  // Split value and unit so the unit can be set small without markup in data.
  const [num, unit] = rate === '—' ? ['—', ''] : rate.split(' ');
  const want = unit ? `${num} ${unit}/s` : num;
  if (tp.dataset.v !== want) {
    tp.dataset.v = want;
    tp.textContent = '';
    tp.append(num);
    if (unit) {
      const u = document.createElement('span');
      u.className = 'unit';
      u.textContent = ` ${unit}/s`;
      tp.append(u);
    }
  }
  setSum('stored', s.segments ? `${fmt.int(s.segments)} 段 · ${fmt.bytes(s.bytes)}` : '');

  setCount('all', s.total);
  setCount('live', s.live);
  setCount('ingesting', s.ingesting);
  setCount('vod', s.vod);
  setCount('degraded', s.degraded);
  setCount('stopped', s.stopped);
}

let activeFilter = 'all';
let query = '';

const FILTER_MODE = {
  live: 'live',
  ingesting: 'static_ingesting',
  vod: 'vod',
  stopped: 'stopped',
};

/**
 * Hides cards that fail the active chip or the search box. Cards carry their
 * keys as data attributes, written by cards.js on every render, so this never
 * needs the payload and can run on every keystroke.
 */
function applyFilter() {
  const list = document.getElementById('channelList');
  let shown = 0;
  list.querySelectorAll('.ch-card').forEach(card => {
    let ok = true;
    if (activeFilter === 'degraded') ok = card.dataset.degraded === '1';
    else if (activeFilter !== 'all') ok = card.dataset.mode === FILTER_MODE[activeFilter];
    if (ok && query) ok = (card.dataset.search || '').includes(query);
    card.hidden = !ok;
    if (ok) shown++;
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
    chips.querySelectorAll('[data-filter]').forEach(b => {
      b.classList.toggle('on', b.dataset.filter === name);
    });
    tile.setAttribute('aria-pressed', String(name === 'degraded'));
    applyFilter();
  };
  chips.addEventListener('click', e => {
    const btn = e.target.closest('[data-filter]');
    if (btn) setFilter(btn.dataset.filter);
  });
  tile.addEventListener('click', () => {
    setFilter(activeFilter === 'degraded' ? 'all' : 'degraded');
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
  if (!document.hidden) refreshNow();
});

poll();
