// Export: the drawer that chooses what to package, and the lists of Exports.
// What each one decides is in export-drawer.mjs; this file reads the form into
// plain values and draws what that module hands back.
//
// Every string from the server (channel titles, Representation IDs, file names,
// error details) is written with textContent or as an attribute value, never as
// markup. The lists are reconciled per Export id, like the channel cards.

import * as api from './api.js';
import { configFor, fillError, patchHidden, patchText } from './cards.js';
import { confirmAction } from './dialog.js';
import { createExportDrawer, exportActions, exportRowView, groupExports } from './export-drawer.mjs';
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

function isOpen() {
  return $('exportOverlay').classList.contains('open');
}

/** The answer last drawn, so a render that repeats it redraws nothing. */
let drawn;

/** Draws a drawer state: the controls and verdict of a new answer, then the rest. */
function renderDrawer(state) {
  $('exportOverlay').classList.toggle('open', state.open);
  if (state.answer !== drawn) {
    drawn = state.answer;
    if (state.build) {
      buildControls(state.answer, state.build.selection);
      if (state.build.initial) $('exportAllowHoles').checked = !!state.build.selection.allow_holes;
    }
    renderVerdict(state.answer);
  }
  const err = $('exportError');
  fillError(err, state.error ? state.error.text : '', state.error ? state.error.detail : '');
  err.hidden = !state.error;
  $('exportSubmit').disabled = !state.canSubmit;
  $('exportLoading').hidden = !state.loading;
}

const drawer = createExportDrawer({
  api: {
    preflight: (id, selection) => api.preflightExport(id, selection),
    start: (id, selection) => api.startExport(id, selection),
  },
  readSelection: currentSelection,
  render: renderDrawer,
  notify: (...args) => showMsg(...args),
  changed: () => onChanged(),
});

export function openExport(id) {
  if (!configFor(id)) {
    showMsg('找不到這個頻道，請重新載入頁面。', 'err');
    return;
  }
  drawn = undefined;
  $('exportTitle').textContent = (configFor(id).title) || id;
  $('exportVideo').replaceChildren();
  $('exportAudio').replaceChildren();
  $('exportPeriod').replaceChildren();
  $('exportAllowHoles').checked = false;
  drawer.open(id);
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

// ── actions on one Export ───────────────────────────────────────────────────

/** id → last-seen Job, so a button needs to carry only the id. */
const jobs = new Map();

const actions = exportActions({
  api: { cancel: id => api.cancelExport(id), remove: id => api.deleteExport(id) },
  confirm: options => confirmAction(options),
  notify: (...args) => showMsg(...args),
  changed: () => onChanged(),
});

export function cancelExport(id) {
  return actions.cancel(id);
}

export function deleteExport(id) {
  return actions.remove(id, jobs.get(id));
}

// ── lists ───────────────────────────────────────────────────────────────────

/** ul element → (export id → { root, refs }). */
const lists = new WeakMap();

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
  const v = exportRowView(job, showChannel);
  if (r.state.className !== v.tag.cls) r.state.className = v.tag.cls;
  patchText(r.state, v.tag.text);
  patchText(r.name, v.name);
  r.name.setAttribute('title', v.name || '');

  patchHidden(r.channel, v.channel === null);
  patchText(r.channel, v.channel === null ? '' : v.channel);
  patchText(r.size, v.size);
  patchText(r.time, v.time);
  patchHidden(r.error, !v.error);
  patchText(r.error, v.error);

  patchHidden(r.download, !v.actions.download);
  patchHidden(r.cancel, !v.actions.cancel);
  patchHidden(r.del, !v.actions.delete);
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

  const { byChannel, orphans } = groupExports(all, channels);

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
    if (e.target === e.currentTarget) drawer.close();
  });
  document.addEventListener('click', e => {
    if (e.target.closest('[data-action="close-export"]')) drawer.close();
  });
  document.addEventListener('keydown', e => {
    if (e.key === 'Escape' && isOpen()) drawer.close();
  });

  // A change of any control asks again. `input` would fire on every keystroke of
  // nothing here: the controls are selects and checkboxes, so `change` suffices.
  form.addEventListener('change', () => drawer.formChanged());
  form.addEventListener('submit', e => {
    e.preventDefault();
    drawer.submit();
  });
}
