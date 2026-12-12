// The add form, the edit modal, and the header key/value editor.

import * as api from './api.js';
import { configFor, fillError, historyFor, isStopped, modeFor, restartFieldsFor } from './cards.js';
import {
  CHECKBOXES, FormSession, HISTORY_FIELDS, channelBody, drmHints, fieldError, fieldLabel, fieldVisibility,
  historyConfirm, keyModeDescription, parseKeyLines, restartFields, shownHistory, sourceURLPlaceholder,
} from './channel-form.mjs';
import { confirmAction } from './dialog.js';
import * as fmt from './format.mjs';
import { closeOverlay, openOverlay } from './overlay.js';

let showMsg = () => {};
let onChanged = () => {};

/** Wires in the toast function and the "reload now" callback from main.js. */
export function configure({ message, changed }) {
  showMsg = message;
  onChanged = changed;
}

// ── header rows ─────────────────────────────────────────────────────────────

function addHeaderRow(containerId, name = '', value = '') {
  const tpl = document.getElementById('headerRowTpl');
  const frag = tpl.content.cloneNode(true);
  const row = frag.querySelector('.header-row');
  row.querySelector('.hdr-name').value = name;
  row.querySelector('.hdr-value').value = value;
  row.querySelector('.btn-remove').addEventListener('click', () => row.remove());
  document.getElementById(containerId).appendChild(row);
}

function collectHeaders(containerId) {
  const rows = document.getElementById(containerId).querySelectorAll('.header-row');
  const result = [];
  rows.forEach(row => {
    const name = row.querySelector('.hdr-name').value.trim();
    const value = row.querySelector('.hdr-value').value.trim();
    if (name) result.push({ name, value });
  });
  return result;
}

function clearHeaders(containerId) {
  document.getElementById(containerId).replaceChildren();
}

function loadHeaders(containerId, headers) {
  clearHeaders(containerId);
  (headers || []).forEach(h => addHeaderRow(containerId, h.name, h.value));
}

/**
 * What the form with this prefix submits, as channelBody takes it: the fields
 * FormData gives, each enabled checkbox's state, the content key text and the
 * header lists.
 */
function formValues(form, prefix) {
  const values = Object.fromEntries(new FormData(form).entries());
  CHECKBOXES.forEach(name => {
    const el = form.elements[name];
    if (el && !el.disabled) values[name] = el.checked;
    else delete values[name];
  });
  const keys = form.elements['content_keys'];
  if (keys) values.content_keys = keys.value;
  values.fetch_headers = collectHeaders(`${prefix}FetchHeaders`);
  values.license_headers = collectHeaders(`${prefix}LicenseHeaders`);
  return values;
}

// ── shared fields ───────────────────────────────────────────────────────────

/**
 * Stamps the shared channel-fields template into a form. Both forms carry the
 * same sections, so the markup lives once in #channelFieldsTpl and the ids the
 * rest of this file relies on (`addFetchHeaders`, `editSourceType`, ...) are
 * derived here from the prefix.
 */
function mountFields(form, prefix, { showRestart, editing = false }) {
  const tpl = document.getElementById('channelFieldsTpl');
  const frag = tpl.content.cloneNode(true);

  const ids = {
    'source-type': `${prefix}SourceType`,
    'source-url': `${prefix}SourceURL`,
    'fetch-headers': `${prefix}FetchHeaders`,
    'license-headers': `${prefix}LicenseHeaders`,
    'key-mode': `${prefix}KeyMode`,
    'key-mode-hint': `${prefix}KeyModeHint`,
    'key-mode-desc': `${prefix}KeyModeDesc`,
    'keys-field': `${prefix}KeysField`,
    'drm-section': `${prefix}DrmSection`,
    'playready-hint': `${prefix}PlayReadyHint`,
    'widevine-hint': `${prefix}WidevineHint`,
    'history': `${prefix}History`,
    'history-limits': `${prefix}HistoryLimits`,
  };
  frag.querySelectorAll('[data-role]').forEach(el => {
    el.id = ids[el.dataset.role];
  });
  // Each "+ 新增" button targets the header list it sits under.
  frag.querySelectorAll('[data-add-header]').forEach(btn => {
    btn.dataset.addHeader = btn.previousElementSibling.id;
  });
  if (editing) {
    // The key mode is fixed at creation and keys are added from the channel
    // card, so an edit shows the mode read-only (a disabled field is not
    // submitted) and has no key input.
    frag.querySelectorAll('[data-role="key-mode"] input').forEach(el => { el.disabled = true; });
    frag.querySelector('[data-role="key-mode-hint"]').hidden = false;
    frag.querySelector('[data-role="keys-field"]').remove();
  }
  if (showRestart) {
    frag.querySelectorAll('[data-restart]').forEach(el => { el.hidden = false; });
  }

  // Prepend, so anything already in the container (the edit form's restart
  // note) stays below the fields.
  form.querySelector('[data-fields]').prepend(frag);
}

/**
 * Shows only the fields that apply to the chosen source and key mode
 * (fieldVisibility). The hidden DRM fields are disabled too, so the form does
 * not submit them.
 */
function applyVisibility(prefix) {
  // Read through the form: each is a radio group, whose RadioNodeList value is
  // the checked option's.
  const form = document.getElementById(`${prefix}Form`);
  const sourceType = form.elements['source_type'].value;
  const keyMode = form.elements['key_mode'].value;
  const history = form.elements['history'].value;
  const show = fieldVisibility({ source_type: sourceType, key_mode: keyMode, history });
  document.getElementById(`${prefix}SourceURL`).placeholder = sourceURLPlaceholder(sourceType);
  const drm = document.getElementById(`${prefix}DrmSection`);
  drm.hidden = !show['drm-section'];
  drm.querySelectorAll('input, select, textarea').forEach(el => { el.disabled = drm.hidden; });
  const keysField = document.getElementById(`${prefix}KeysField`);
  if (keysField) keysField.hidden = !show['keys-field'];
  // Limits that do not apply are disabled too, so the form does not submit them.
  const limits = document.getElementById(`${prefix}HistoryLimits`);
  limits.hidden = !show['history-limits'];
  limits.querySelectorAll('input').forEach(el => { el.disabled = limits.hidden; });
  const desc = document.getElementById(`${prefix}KeyModeDesc`);
  if (desc) desc.textContent = keyModeDescription(keyMode);
  applyDrmHints(prefix);
}

/**
 * Shows the hint under a licence URL that is filled in while its system's box
 * is unticked (drmHints). It is only a hint: the form still saves.
 */
function applyDrmHints(prefix) {
  const el = document.getElementById(`${prefix}Form`).elements;
  const hints = drmHints({
    source_type: el['source_type'].value,
    enable_playready: el['enable_playready'].checked,
    playready_license_url: el['playready_license_url'].value,
    enable_widevine: el['enable_widevine'].checked,
    widevine_license_url: el['widevine_license_url'].value,
  });
  for (const [role, id] of [['playready-hint', 'PlayReadyHint'], ['widevine-hint', 'WidevineHint']]) {
    document.getElementById(`${prefix}${id}`).hidden = !hints[role];
  }
}

function bindVisibility(prefix) {
  ['SourceType', 'KeyMode', 'History'].forEach(name => {
    document.getElementById(`${prefix}${name}`).addEventListener('change', () => {
      if (name === 'History') historyTouched[prefix] = true;
      applyVisibility(prefix);
    });
  });
  document.getElementById(`${prefix}HistoryLimits`).addEventListener('input', () => { historyTouched[prefix] = true; });
  // The hints follow what is typed and ticked as it happens.
  const form = document.getElementById(`${prefix}Form`);
  ['input', 'change'].forEach(type => form.addEventListener(type, () => applyDrmHints(prefix)));
  applyVisibility(prefix);
}

// ── drawers ─────────────────────────────────────────────────────────────────

// The add, edit and delete drawers' submits (FormSession).
const addSession = new FormSession();
const editSession = new FormSession();
const deleteSession = new FormSession();

/**
 * Shows a failed submit inside the form that caused it, rather than in the
 * toast behind the overlay (fieldError). lead names the action (「無法儲存」).
 * The field an error is about is marked invalid and takes focus (scrolling it
 * into view).
 */
function showFormError(form, err, lead) {
  const failure = fieldError(err, lead);
  const box = form.querySelector('[data-form-error]');
  if (!box) { showMsg(failure.text, 'err', { detail: failure.detail }); return; }
  clearFormError(form);
  const target = fieldTarget(failure.field && form.elements[failure.field]);
  if (target) {
    const note = document.createElement('p');
    note.className = 'field-error';
    note.id = `${form.id}-${failure.field}-error`;
    note.textContent = failure.note;
    target.mark.insertAdjacentElement('afterend', note);
    target.mark.setAttribute('aria-invalid', 'true');
    target.focus.setAttribute('aria-describedby', note.id);
    fillError(box, failure.named);
    box.hidden = false;
    target.focus.focus();
    return;
  }
  fillError(box, failure.text, failure.detail);
  box.hidden = false;
}

/**
 * Where to show that a field is invalid and what to focus. A radio group comes
 * back from form.elements as a RadioNodeList: the outline goes on its
 * segmented box and focus on the checked option, as Tab would land there.
 */
function fieldTarget(el) {
  if (!el) return null;
  if (typeof el.setAttribute === 'function') return el.disabled ? null : { mark: el, focus: el };
  const radios = el.length != null ? Array.from(el).filter(r => !r.disabled) : [];
  if (!radios.length) return null;
  const box = radios[0].closest('.segmented');
  return box ? { mark: box, focus: radios.find(r => r.checked) || radios[0] } : null;
}

function clearFormError(form) {
  const box = form.querySelector('[data-form-error]');
  if (box) { box.hidden = true; box.textContent = ''; }
  form.querySelectorAll('.field-error').forEach(el => el.remove());
  form.querySelectorAll('[aria-invalid="true"]').forEach(el => el.removeAttribute('aria-invalid'));
  form.querySelectorAll('[aria-describedby]').forEach(el => el.removeAttribute('aria-describedby'));
}

function setSubmitting(form, pending) {
  form.querySelector('button[type="submit"]').disabled = pending;
  form.setAttribute('aria-busy', String(pending));
}

// ── add form ────────────────────────────────────────────────────────────────

export function openAdd() {
  addSession.open();
  clearFormError(document.getElementById('addForm'));
  openOverlay(document.getElementById('addOverlay'), { dismiss: closeAdd });
}

/**
 * Closing keeps what was typed, on purpose: Escape or a click outside the
 * drawer must not throw away a half-filled channel. Only a channel that was
 * created empties the form.
 */
function closeAdd() {
  addSession.close();
  closeOverlay(document.getElementById('addOverlay'));
}

function initAddForm() {
  const form = document.getElementById('addForm');
  mountFields(form, 'add', { showRestart: false });
  showHistory('add', null);
  bindVisibility('add');

  document.getElementById('openAdd').addEventListener('click', openAdd);

  form.addEventListener('submit', async e => {
    e.preventDefault();
    if (addSession.busy) return;
    const body = channelBody(formValues(form, 'add'), { keepEmptyHeaders: false });
    const r = await addSession.submit(() => {
      clearFormError(form);
      setSubmitting(form, true);
      return api.createChannel(body);
    });
    setSubmitting(form, false);
    if (r.status === 'ok') {
      const d = r.value;
      showMsg(`頻道「${(d && (d.title || d.id)) || ''}」已建立`, 'ok');
      if (r.current) {
        form.reset();
        showHistory('add', null);
        applyVisibility('add');
        clearHeaders('addFetchHeaders');
        clearHeaders('addLicenseHeaders');
        closeAdd();
      }
      onChanged();
    } else if (r.current) {
      showFormError(form, r.error, '無法新增頻道');
    } else {
      toastFailure('無法新增頻道', r.error);
    }
  });
}

// ── edit modal ──────────────────────────────────────────────────────────────

let editingID = null;
// editingCfg is the config as loaded, so the form can tell which of the fields
// the server lists in restart_fields the operator has actually changed. The
// server decides whether a save restarts; this is only a preview.
let editingCfg = null;

// What the page knows of the gateway, from /admin/api/disk: its history
// default (null until the first answer) and store.cleanup ('' until then).
let historyDef = null;
let gwCleanup = '';

// Whether the operator has changed a form's history controls since they were
// filled: what a default that arrives late must not overwrite.
const historyTouched = { add: false, edit: false };
// The select's 「依 gateway 預設」 option while the default is not known.
const fallbackOption = {};

/**
 * Fills a form's history controls with what cfg runs under (shownHistory;
 * null for the add form), and untouched.
 */
function showHistory(prefix, cfg) {
  syncFallback(prefix);
  const el = document.getElementById(`${prefix}Form`).elements;
  const shown = shownHistory(cfg, historyDef);
  HISTORY_FIELDS.forEach(k => { el[k].value = shown[k]; });
  historyTouched[prefix] = false;
}

/**
 * The select offers 「依 gateway 預設」, which sends no history, only while the
 * gateway default is not known: a form must not claim a mode it cannot know.
 */
function syncFallback(prefix) {
  const select = document.getElementById(`${prefix}History`);
  if (!historyDef && !fallbackOption[prefix]) {
    const option = document.createElement('option');
    option.value = '';
    option.textContent = '依 gateway 預設';
    select.prepend(option);
    fallbackOption[prefix] = option;
  } else if (historyDef && fallbackOption[prefix]) {
    fallbackOption[prefix].remove();
    delete fallbackOption[prefix];
  }
}

/** The history fields of a config or of the form's values. */
function historyOf(src) {
  return Object.fromEntries(HISTORY_FIELDS.map(k => [k, src[k] || '']));
}

/** A field's value in a form: a checkbox's state, any other control's value. */
function formValue(form, name) {
  return CHECKBOXES.includes(name) ? form.elements[name].checked : form.elements[name].value;
}

function refreshRestartNote() {
  if (!editingCfg) return;
  const f = document.getElementById('editForm');
  const fields = restartFieldsFor(editingID);
  // The history fields are compared resolved and parsed, as the server does,
  // so they are read whether or not the server listed them.
  const read = [...new Set([...fields, ...HISTORY_FIELDS])];
  const changed = restartFields(fields, editingCfg, Object.fromEntries(read.map(k => [k, formValue(f, k)])), historyDef);
  const note = document.getElementById('editRestartNote');
  if (changed.length) {
    note.textContent = `儲存後會重啟此頻道（${changed.map(fieldLabel).join('、')} 已變更），播放會短暫中斷。`;
  }
  note.hidden = changed.length === 0;
}

/**
 * Opens the edit modal for a channel. The config comes from the last poll's data
 * held in cards.js — it is never round-tripped through a DOM attribute, which is
 * both an escaping hazard and pointless work on every tick.
 */
export function openEdit(id) {
  const cfg = configFor(id);
  if (!cfg) {
    showMsg('找不到這個頻道的設定，請重新載入頁面。', 'err');
    return;
  }
  editSession.open();
  editingID = id;
  editingCfg = cfg;

  document.getElementById('editTitle').textContent = cfg.title || id;
  const f = document.getElementById('editForm');
  ['title', 'source_url', 'playready_license_url', 'widevine_license_url'].forEach(k => {
    if (f.elements[k]) f.elements[k].value = cfg[k] || '';
  });
  f.elements['source_type'].value = cfg.source_type;
  f.elements['key_mode'].value = cfg.key_mode;
  showHistory('edit', cfg);
  f.elements['enable_playready'].checked = cfg.enable_playready;
  f.elements['enable_widevine'].checked = cfg.enable_widevine;
  f.elements['forward_client_ip'].checked = !!cfg.forward_client_ip;
  loadHeaders('editFetchHeaders', cfg.fetch_headers);
  loadHeaders('editLicenseHeaders', cfg.license_headers);

  applyVisibility('edit');
  refreshRestartNote();
  clearFormError(f);
  openOverlay(document.getElementById('editOverlay'), { dismiss: closeEdit });
}

function closeEdit() {
  editSession.close();
  editingID = null;
  editingCfg = null;
  document.getElementById('editRestartNote').hidden = true;
  closeOverlay(document.getElementById('editOverlay'));
}

function initEditModal() {
  const form = document.getElementById('editForm');
  mountFields(form, 'edit', { showRestart: true, editing: true });
  syncFallback('edit');
  bindVisibility('edit');

  // Re-evaluate on every edit so the warning appears the moment a restart-forcing
  // field diverges, rather than only on submit.
  form.addEventListener('input', refreshRestartNote);
  form.addEventListener('change', refreshRestartNote);

  form.addEventListener('submit', async e => {
    e.preventDefault();
    if (!editingID || editSession.busy) return;
    const id = editingID;
    const values = formValues(form, 'edit');
    const body = channelBody(values, { keepEmptyHeaders: true, stored: editingCfg });
    // A save that deletes more than the channel's history does today asks
    // first; declining leaves the form as it is and sends nothing.
    const ask = historyConfirm(historyOf(editingCfg), historyOf(values), historyDef, gwCleanup, {
      name: channelName(id), vod: modeFor(id) === 'vod',
    });
    if (ask && !(await confirmAction(ask))) return;
    if (editingID !== id || editSession.busy) return;
    const r = await editSession.submit(() => {
      clearFormError(form);
      setSubmitting(form, true);
      return api.updateChannel(id, body);
    });
    setSubmitting(form, false);
    if (r.status === 'ok') {
      const d = r.value;
      // Report what the server actually did: most edits no longer interrupt the
      // channel, and claiming a restart that did not happen is misleading.
      const fields = ((d && d.restart_fields) || []).map(fieldLabel);
      // A channel the operator stopped stays stopped: the edit is only stored.
      showMsg(d && d.restarted
        ? (fields.length ? `已更新並重啟（${fields.join('、')} 已變更）` : '已更新並重啟')
        : isStopped(id) ? '已更新（頻道仍是停止狀態，按「啟動」才會開始執行）' : '已更新（即時套用，未中斷）', 'ok');
      if (r.current) closeEdit();
      onChanged();
    } else if (r.current) {
      showFormError(form, r.error, '無法儲存');
    } else {
      toastFailure('無法儲存', r.error);
    }
  });
}

/**
 * Takes the gateway's default history (history_default of /admin/api/disk)
 * and store.cleanup, which the confirmations and the restart note use. A form
 * whose history controls the operator has not touched (or left on the
 * fallback) is filled from the default; one they changed keeps its choice and
 * only loses the fallback option.
 */
export function setHistoryDefault(def, cleanup = '') {
  historyDef = def || null;
  gwCleanup = cleanup;
  for (const prefix of ['add', 'edit']) {
    const cfg = prefix === 'edit' ? editingCfg : null;
    const open = prefix === 'add' || cfg;
    const el = document.getElementById(`${prefix}Form`).elements;
    if (open && (!historyTouched[prefix] || el.history.value === '')) {
      showHistory(prefix, cfg);
      applyVisibility(prefix);
    } else {
      syncFallback(prefix);
    }
  }
  refreshRestartNote();
}

// ── channel actions ─────────────────────────────────────────────────────────

// The channel the delete modal is open for, or null.
let deletingID = null;

export function deleteChannel(id) {
  const cfg = configFor(id);
  deletingID = id;
  document.getElementById('deleteTitle').textContent = (cfg && cfg.title) || id;
  document.getElementById('deletePurge').checked = false;
  refreshPurgeWarning();
  clearFormError(document.getElementById('deleteForm'));
  openOverlay(document.getElementById('deleteOverlay'), { dismiss: closeDelete });
}

// Ticking the purge box makes what the button will do impossible to miss.
function refreshPurgeWarning() {
  const purge = document.getElementById('deletePurge').checked;
  document.getElementById('deletePurgeWarning').hidden = !purge;
  document.getElementById('deleteSubmit').textContent = purge ? '永久刪除頻道和資料' : '刪除';
}

function closeDelete() {
  deletingID = null;
  closeOverlay(document.getElementById('deleteOverlay'));
}

function initDeleteModal() {
  document.getElementById('deletePurge').addEventListener('change', refreshPurgeWarning);
  document.getElementById('deleteForm').addEventListener('submit', async e => {
    e.preventDefault();
    if (!deletingID || deleteSession.busy) return;
    const id = deletingID;
    const purge = document.getElementById('deletePurge').checked;
    const r = await deleteSession.submit(() => {
      clearFormError(document.getElementById('deleteForm'));
      return api.deleteChannel(id, { purge });
    });
    if (r.status === 'ok') {
      closeDelete();
      showMsg(purge ? '已刪除頻道和它的資料' : '已刪除', 'ok');
    } else {
      // A failed purge still deleted the channel, so the list must refresh
      // either way. The dialog stays open with the reason in it.
      showFormError(document.getElementById('deleteForm'), r.error, '無法刪除頻道');
    }
    onChanged();
  });
}

/** An action's failure in the toast, with any untranslated server words below. */
function toastFailure(lead, err) {
  const failure = fmt.failureText(lead, err);
  showMsg(failure.text, 'err', { detail: failure.detail });
}

/** A channel as the operator knows it: its title, or its ID when it has none. */
function channelName(id) {
  const cfg = configFor(id);
  return (cfg && cfg.title) || id;
}

export async function restartChannel(id) {
  // The restart action is also how a channel that is not running starts; the
  // status has no mode for one, and nothing is interrupted by starting it.
  const starting = !modeFor(id);
  const ok = await confirmAction(starting
    ? {
      title: `啟動「${channelName(id)}」？`,
      body: ['頻道會開始擷取來源，之後 gateway 重新啟動時也會自動啟動它。'],
      confirmLabel: '啟動',
    }
    : {
      title: `重啟「${channelName(id)}」？`,
      body: ['播放會短暫中斷，頻道會重新連上來源。'],
      confirmLabel: '重啟',
    });
  if (!ok) return;
  try {
    await api.restartChannel(id);
    showMsg(starting ? '已啟動' : '已重啟', 'ok');
    onChanged();
  } catch (err) {
    toastFailure('重啟失敗', err);
  }
}

export async function stopChannel(id) {
  const ok = await confirmAction({
    title: `停止「${channelName(id)}」？`,
    body: ['停止後觀眾無法播放這個頻道。頻道的設定和已錄下的資料都會保留，之後可以按「啟動」重新開始。'],
    confirmLabel: '停止',
  });
  if (!ok) return;
  try {
    await api.stopChannel(id);
    showMsg('已停止', 'ok');
    onChanged();
  } catch (err) {
    toastFailure('停止失敗', err);
  }
}

export async function transitionToVOD(id) {
  const ok = await confirmAction({
    title: `把「${channelName(id)}」轉成 VOD？`,
    body: ['頻道會停止擷取直播，用已錄下的片段建立 VOD。之後可以從「更多」還原直播。'],
    confirmLabel: '轉成 VOD',
  });
  if (!ok) return;
  try {
    await api.transitionToVOD(id);
    showMsg('已開始轉成 VOD', 'ok');
    onChanged();
  } catch (err) {
    toastFailure('轉成 VOD 失敗', err);
  }
}

export async function restoreToLive(id) {
  // The channel comes back under the history its status reports: a channel
  // that keeps everything resumes with all of it; a limited one is trimmed to
  // its limits by its first pass, about a minute after it starts; a window
  // deletes what falls out of it, when the channel stores its next segment,
  // only under store.cleanup on_expire (channel.Manager.RestoreToLive). A
  // cleanup the page has not heard of is asked about as on_expire, the safe
  // side.
  const mode = (historyFor(id) || {}).mode;
  const limited = mode === 'limited';
  const trims = mode === 'window' && gwCleanup !== 'disabled';
  const ok = await confirmAction({
    title: `把「${channelName(id)}」還原成直播？`,
    body: [limited || trims
      ? '頻道會重新開始擷取直播。'
      : '頻道會重新開始擷取直播，已錄下的片段不會刪除。'],
    warning: limited
      ? '這個頻道設定為「有上限」：還原後約一分鐘內，超過上限的舊片段就會被刪除，無法復原。'
      : trims ? '還原後，頻道一存入新片段，滑動視窗以外的舊片段就會被刪除，無法復原。' : '',
    confirmLabel: '還原成直播',
    destructive: limited || trims,
  });
  if (!ok) return;
  try {
    await api.restoreToLive(id);
    showMsg('已還原成直播', 'ok');
    onChanged();
  } catch (err) {
    toastFailure('還原直播失敗', err);
  }
}

/**
 * Submits the card's "add keys" form. Failures (a KID already stored is a 409)
 * are shown on the card, next to the rejected text the operator is looking at.
 */
async function submitKeys(form) {
  const card = form.closest('[data-channel-id]');
  if (!card || form.dataset.busy) return;
  const id = card.dataset.channelId;
  const box = form.querySelector('[data-f="keysError"]');
  const keys = parseKeyLines(form.elements['content_keys'].value);
  const fail = (text, detail) => { fillError(box, text, detail); box.hidden = false; };
  if (!keys.length) { fail('請輸入至少一組 kid:key'); return; }

  box.hidden = true;
  form.dataset.busy = '1';
  setSubmitting(form, true);
  try {
    const d = await api.addKeys(id, keys);
    form.elements['content_keys'].value = '';
    showMsg(`已新增 ${((d && d.added_kids) || keys).length} 把 key`, 'ok');
    onChanged();
  } catch (err) {
    const failure = fmt.failureText('補 key 失敗', err);
    fail(failure.text, failure.detail);
  } finally {
    delete form.dataset.busy;
    setSubmitting(form, false);
  }
}

// ── init ────────────────────────────────────────────────────────────────────

export function initForms() {
  initAddForm();
  initEditModal();
  initDeleteModal();

  // One delegated handler for every "+ 新增" button, in both the add form and the
  // modal, so no markup needs an inline onclick (which a module cannot provide).
  document.addEventListener('click', e => {
    const btn = e.target.closest('[data-add-header]');
    if (btn) addHeaderRow(btn.dataset.addHeader);
    // The empty channel list offers its own 新增頻道 button.
    if (e.target.closest('[data-open-add]')) openAdd();
  });

  document.addEventListener('click', e => {
    if (e.target.closest('[data-action="close-edit"]')) closeEdit();
    if (e.target.closest('[data-action="close-add"]')) closeAdd();
    if (e.target.closest('[data-action="close-delete"]')) closeDelete();
  });

  document.addEventListener('submit', e => {
    const form = e.target.closest && e.target.closest('[data-keys-form]');
    if (!form) return;
    e.preventDefault();
    submitKeys(form);
  });
}
