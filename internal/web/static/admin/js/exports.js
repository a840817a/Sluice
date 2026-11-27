// Export: the drawer that chooses what to package, and the lists of Exports.
//
// Every string from the server (channel titles, Representation IDs, file names,
// error details) is written with textContent or as an attribute value, never as
// markup. The lists are reconciled per Export id, like the channel cards.

import * as api from './api.js';
import { configFor, fillError, patchHidden, patchText } from './cards.js';
import { confirmAction } from './dialog.js';
import * as fmt from './format.mjs';

let showMsg = () => {};
let onChanged = () => {};

/** Wires in the toast function and the "reload now" callback from main.js. */
export function configure({ message, changed }) {
  showMsg = message;
  onChanged = changed;
}

const $ = id => document.getElementById(id);

// ── drawer ──────────────────────────────────────────────────────────────────

/**
 * One opening of the drawer. `session` is bumped on every open and close, so a
 * response that arrives after the drawer was closed or reopened for another
 * channel is dropped instead of drawn over it.
 */
let session = 0;
let channelId = null;
let populated = false; // the form took its first values from the server's default
let optionsSig = '';   // what the option controls were last built from
let checking = false;  // a preflight is in flight (single-flight)
let recheck = false;   // the form changed while it was: run once more afterwards
let eligible = false;  // the last answer for the current form says go
let submitting = false;

function isOpen() {
  return $('exportOverlay').classList.contains('open');
}

/** The selection the form currently describes. */
function currentSelection() {
  const audio = [];
  $('exportAudio').querySelectorAll('input[type="checkbox"]').forEach(box => {
    if (box.checked) audio.push(box.value);
  });
  return {
    video_rep: $('exportVideo').value,
    audio_reps: audio,
    period_id: $('exportPeriod').value,
    allow_holes: $('exportAllowHoles').checked,
  };
}

/**
 * Where the drawer's error came from. A preflight answer replaces a preflight
 * error, but must leave a refused start alone: the refusal is followed by a
 * re-check at once, and clearing it there wiped the message before anyone
 * read it.
 */
let errorSource = null;

function setError(text, source = 'preflight', detail = '') {
  const el = $('exportError');
  fillError(el, text || '', detail);
  el.hidden = !text;
  errorSource = text ? source : null;
}

/**
 * A refused start as { text, detail }. 409 and 507 are explained here; the
 * re-check that follows lists the reasons. Anything else is a failure like
 * any other action's.
 */
function startFailure(err) {
  if (err.status === 507) return { text: '磁碟空間不足，無法開始匯出。', detail: '' };
  if (err.status === 409) return { text: '無法開始匯出：可以匯出的內容已經改變，請看重新檢查的結果。', detail: '' };
  return fmt.failureText('無法開始匯出', err);
}

function refreshSubmit() {
  $('exportSubmit').disabled = submitting || checking || recheck || !eligible || !$('exportVideo').value;
  $('exportLoading').hidden = !(checking || recheck);
}

export function openExport(id) {
  if (!configFor(id)) {
    showMsg('找不到這個頻道，請重新載入頁面。', 'err');
    return;
  }
  session++;
  channelId = id;
  populated = false;
  optionsSig = '';
  checking = false;
  recheck = false;
  eligible = false;
  submitting = false;

  $('exportTitle').textContent = (configFor(id).title) || id;
  $('exportVideo').replaceChildren();
  $('exportAudio').replaceChildren();
  $('exportPeriod').replaceChildren();
  $('exportAllowHoles').checked = false;
  renderVerdict(null);
  setError('');
  $('exportOverlay').classList.add('open');
  refreshSubmit();
  runPreflight();
}

export function closeExport() {
  session++;
  channelId = null;
  $('exportOverlay').classList.remove('open');
}

/**
 * Asks the server about the form as it is now. One request at a time: a change
 * made while one is out only marks the form dirty, and one more request, with
 * the latest values, runs when the first lands. Its answer is not drawn, since
 * it describes a form that no longer exists.
 */
async function runPreflight() {
  if (!channelId) return;
  if (checking) {
    recheck = true;
    refreshSubmit();
    return;
  }
  const mine = session;
  const id = channelId;
  // The first call sends nothing, so the server picks its default selection.
  const sel = populated ? currentSelection() : {};
  checking = true;
  recheck = false;
  eligible = false;
  refreshSubmit();
  let answer = null;
  try {
    answer = await api.preflightExport(id, sel);
  } catch (err) {
    if (mine === session) {
      const failure = fmt.failureText('無法檢查可以匯出的內容', err);
      setError(failure.text, 'preflight', failure.detail);
    }
  } finally {
    if (mine === session) checking = false;
  }
  if (mine !== session) return;
  if (recheck) {
    runPreflight();
    return;
  }
  if (answer) {
    if (errorSource === 'preflight') setError('');
    applyPreflight(answer);
  }
  refreshSubmit();
}

/** Appends an <option>; the label is text, never markup. */
function addOption(select, value, label, { disabled = false } = {}) {
  const o = document.createElement('option');
  o.value = value;
  o.textContent = label;
  o.disabled = disabled;
  select.appendChild(o);
}

function optionLabel(o) {
  const base = fmt.repOptionLabel(o);
  return o.selectable || !o.problem ? base : `${base} — ${fmt.reasonText(o.problem)}`;
}

/** Rebuilds the three selectors from the server's options, keeping the choice. */
function buildControls(p, sel) {
  const video = $('exportVideo');
  video.replaceChildren();
  const videos = p.options.filter(o => o.kind === 'video');
  if (!videos.length) addOption(video, '', '沒有可匯出的影像 Representation', { disabled: true });
  videos.forEach(o => addOption(video, o.rep_id, optionLabel(o), { disabled: !o.selectable }));
  if (sel.video_rep) video.value = sel.video_rep;

  const audio = $('exportAudio');
  audio.replaceChildren();
  const audios = p.options.filter(o => o.kind === 'audio');
  if (!audios.length) {
    const none = document.createElement('span');
    none.className = 'hint';
    none.textContent = '沒有音訊 Representation';
    audio.appendChild(none);
  }
  audios.forEach(o => {
    const row = document.createElement('label');
    row.className = 'inline-checkbox top';
    const box = document.createElement('input');
    box.type = 'checkbox';
    box.value = o.rep_id;
    box.disabled = !o.selectable;
    box.checked = (sel.audio_reps || []).includes(o.rep_id);
    const text = document.createElement('span');
    text.textContent = optionLabel(o);
    row.append(box, text);
    audio.appendChild(row);
  });

  const period = $('exportPeriod');
  period.replaceChildren();
  addOption(period, '', '全部 Period（依序接成一個檔案）');
  (p.periods || []).forEach(id => addOption(period, id, id === '' ? '（未命名）' : id));
  period.value = sel.period_id || '';
  $('exportPeriodField').hidden = (p.periods || []).length <= 1;
}

function applyPreflight(p) {
  p.options = p.options || [];
  const sig = JSON.stringify([
    p.options.map(o => [o.rep_id, o.kind, o.selectable, o.segments, o.bytes, o.problem && o.problem.code, o.encrypted]),
    p.periods,
  ]);
  if (!populated) {
    // First answer: the form starts as the server's default selection.
    const d = p.default || p.selection || {};
    buildControls(p, d);
    $('exportAllowHoles').checked = !!d.allow_holes;
    populated = true;
    optionsSig = sig;
  } else if (sig !== optionsSig) {
    buildControls(p, currentSelection());
    optionsSig = sig;
  }
  renderVerdict(p);
  eligible = !!p.eligible;
}

/** Reasons, holes, the "export anyway" box and the size line. */
function renderVerdict(p) {
  const reasons = (p && p.reasons) || [];
  const holes = (p && p.holes) || [];

  const included = (p && p.included) || [];
  fillList($('exportIncluded'), included.map(fmt.includedText));
  $('exportIncludedBox').hidden = included.length === 0;

  fillList($('exportReasons'), reasons.map(fmt.reasonText));
  $('exportReasonBox').hidden = reasons.length === 0;
  fillList($('exportHoles'), holes.map(h =>
    `${h.rep_id}${h.period_id ? `，Period ${h.period_id}` : ''}：缺 ${fmt.int(h.count)} 段（${fmt.holeRanges(h)}）`));
  $('exportHoleBox').hidden = holes.length === 0;
  $('exportProblems').hidden = reasons.length === 0 && holes.length === 0;

  // Once allowed, holes are no longer a reason, so `overridable` turns false;
  // the box stays for as long as there are holes to accept.
  const allowed = $('exportAllowHoles').checked;
  $('exportAllowHolesRow').hidden = !(p && (p.overridable || (allowed && holes.length > 0)));

  const size = $('exportSize');
  if (!p) {
    size.textContent = '';
    size.classList.remove('over');
    return;
  }
  const free = p.free_bytes > 0 ? `可用空間 ${fmt.bytes(p.free_bytes)}` : '可用空間未知';
  size.textContent = `預估最多 ${fmt.bytes(p.estimated_bytes)} · ${free}`;
  size.classList.toggle('over', p.free_bytes > 0 && p.estimated_bytes > p.free_bytes);
}

function fillList(ul, lines) {
  ul.replaceChildren();
  lines.forEach(t => {
    const li = document.createElement('li');
    li.textContent = t;
    ul.appendChild(li);
  });
}

async function submitExport() {
  if (!channelId || submitting || checking || recheck || !eligible) return;
  const mine = session;
  const id = channelId;
  const sel = currentSelection();
  submitting = true;
  setError('');
  refreshSubmit();
  try {
    await api.startExport(id, sel);
    showMsg('已開始匯出', 'ok');
    if (mine === session) closeExport();
    onChanged();
  } catch (err) {
    // 409 (no longer exportable) and 507 (disk). The error goes in the drawer,
    // where the operator is, and survives the re-check below; the toast only
    // when the drawer has since been closed or reopened.
    const failure = startFailure(err);
    if (mine !== session) showMsg(failure.text, 'err', { detail: failure.detail });
    if (mine === session) {
      setError(failure.text, 'start', failure.detail);
      submitting = false;
      eligible = false;
      runPreflight();
    }
  } finally {
    submitting = false;
    if (mine === session) refreshSubmit();
  }
}

// ── actions on one Export ───────────────────────────────────────────────────

/** id → last-seen Job, so a button needs to carry only the id. */
const jobs = new Map();

export async function cancelExport(id) {
  try {
    await api.cancelExport(id);
    showMsg('已要求取消匯出', 'ok');
  } catch (err) {
    const failure = fmt.failureText('無法取消匯出', err);
    showMsg(failure.text, 'err', { detail: failure.detail });
  }
  onChanged();
}

export async function deleteExport(id) {
  const job = jobs.get(id);
  const ok = await confirmAction({
    title: '刪除匯出檔？',
    body: [`「${(job && job.filename) || id}」會從磁碟移除，無法復原。`],
    confirmLabel: '刪除',
    destructive: true,
  });
  if (!ok) return;
  try {
    await api.deleteExport(id);
    showMsg('已刪除匯出檔', 'ok');
  } catch (err) {
    const failure = fmt.failureText('無法刪除匯出檔', err);
    showMsg(failure.text, 'err', { detail: failure.detail });
  }
  onChanged();
}

// ── lists ───────────────────────────────────────────────────────────────────

/** ul element → (export id → { root, refs }). */
const lists = new WeakMap();

const STATE_TAG = { queued: 'stopped', running: 'ingesting', completed: 'ok', failed: 'failed', canceled: 'stopped' };

function newRow(job) {
  const frag = $('exportRowTpl').content.cloneNode(true);
  const root = frag.querySelector('li');
  const refs = {};
  root.querySelectorAll('[data-f]').forEach(el => { refs[el.dataset.f] = el; });
  refs.cancel.dataset.exportId = job.id;
  refs.del.dataset.exportId = job.id;
  refs.download.setAttribute('href', api.exportFileURL(job.id));
  return { root, refs };
}

function patchRow(row, job, showChannel) {
  const r = row.refs;
  const tagClass = `tag ${STATE_TAG[job.state] || ''}`;
  if (r.state.className !== tagClass) r.state.className = tagClass;
  patchText(r.state, fmt.exportStateLabel(job.state));
  patchText(r.name, job.filename);
  r.name.setAttribute('title', job.filename || '');

  patchHidden(r.channel, !showChannel);
  patchText(r.channel, showChannel ? job.channel_id : '');

  let size = '';
  if (job.state === 'completed') size = fmt.bytes(job.size_bytes);
  else if (job.state === 'running' && job.progress && job.progress.total_bytes > 0) {
    size = `${fmt.bytes(job.progress.done_bytes)} / ${fmt.bytes(job.progress.total_bytes)}`;
  } else if (job.state === 'queued' || job.state === 'running') size = `預估最多 ${fmt.bytes(job.estimated_bytes)}`;
  patchText(r.size, size);
  patchText(r.time, fmt.shortTime(job.created_at));

  const err = job.state === 'failed' ? fmt.exportErrorText(job.error) : '';
  patchHidden(r.error, !err);
  patchText(r.error, err);

  const active = fmt.exportActive(job);
  patchHidden(r.download, job.state !== 'completed');
  patchHidden(r.cancel, !active);
  patchHidden(r.del, active);
}

function reconcile(ul, list, showChannel) {
  let rows = lists.get(ul);
  if (!rows) {
    rows = new Map();
    lists.set(ul, rows);
  }
  const seen = new Set();
  list.forEach((job, i) => {
    seen.add(job.id);
    let row = rows.get(job.id);
    if (!row) {
      row = newRow(job);
      rows.set(job.id, row);
    }
    patchRow(row, job, showChannel);
    if (ul.children[i] !== row.root) ul.insertBefore(row.root, ul.children[i] || null);
  });
  rows.forEach((row, id) => {
    if (!seen.has(id)) {
      row.root.remove();
      rows.delete(id);
    }
  });
}

/**
 * Draws every Exports list from one poll: a card's own list inside its card, and
 * the Exports whose channel is gone in the page-level list. A failed fetch
 * (`null`) leaves what is on screen alone.
 *
 * @param {Array|null} all the /admin/api/exports payload, newest first
 * @param {Object} channels the /admin/api/channels payload, id → {config, status}
 */
export function renderExports(all, channels) {
  if (!all) return;
  jobs.clear();
  all.forEach(j => jobs.set(j.id, j));

  const byChannel = new Map();
  const orphans = [];
  all.forEach(j => {
    if (j.channel_id in channels) {
      if (!byChannel.has(j.channel_id)) byChannel.set(j.channel_id, []);
      byChannel.get(j.channel_id).push(j);
    } else {
      orphans.push(j);
    }
  });

  document.querySelectorAll('#channelList .ch-card').forEach(card => {
    const list = byChannel.get(card.dataset.channelId) || [];
    const box = card.querySelector('.ch-exports');
    if (!box) return;
    box.hidden = list.length === 0;
    patchText(box.querySelector('summary'), `匯出檔案（${list.length}）`);
    reconcile(box.querySelector('.export-list'), list, false);
  });

  $('orphanExports').hidden = orphans.length === 0;
  reconcile($('orphanExportList'), orphans, true);
}

// ── init ────────────────────────────────────────────────────────────────────

export function initExports() {
  const overlay = $('exportOverlay');
  const form = $('exportForm');

  overlay.addEventListener('click', e => {
    if (e.target === e.currentTarget) closeExport();
  });
  document.addEventListener('click', e => {
    if (e.target.closest('[data-action="close-export"]')) closeExport();
  });
  document.addEventListener('keydown', e => {
    if (e.key === 'Escape' && isOpen()) closeExport();
  });

  // A change of any control asks again. `input` would fire on every keystroke of
  // nothing here: the controls are selects and checkboxes, so `change` suffices.
  form.addEventListener('change', () => {
    eligible = false;
    refreshSubmit();
    runPreflight();
  });
  form.addEventListener('submit', e => {
    e.preventDefault();
    submitExport();
  });
}
