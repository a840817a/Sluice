// The add form, the edit modal, and the header key/value editor.

import * as api from './api.js';
import { configFor } from './cards.js';
import { confirmAction } from './dialog.js';
import * as fmt from './format.js';

// Checkbox fields, which FormData omits entirely when unchecked and so must be
// read from the elements rather than from the form data.
const CHECKBOXES = [
  'enable_playready',
  'enable_widevine',
  'keep_all_segments',
  'forward_client_ip',
];

// Fields the gateway freezes at channel start; changing one forces a restart.
// A VOD channel is more permissive, but the modal has no reliable mode at hand,
// so it warns conservatively and the server decides.
const RESTART_FIELDS = {
  source_type: '來源類型',
  source_url: '來源 URL',
  keep_all_segments: '保留所有片段',
};

let showMsg = () => {};
let onChanged = () => {};

/** Wires in the toast function and the "reload now" callback from main.js. */
export function configure({ message, changed }) {
  showMsg = message;
  onChanged = changed;
}

// ── header rows ─────────────────────────────────────────────────────────────

export function addHeaderRow(containerId, name = '', value = '') {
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

/** Splits a textarea of one key per line into a list, dropping blank lines. */
function parseKeyLines(text) {
  return String(text || '').split('\n').map(l => l.trim()).filter(Boolean);
}

/**
 * Licence headers to submit from the form with this prefix, or null when its
 * DRM section is hidden (applyVisibility): they belong to the same licence
 * servers as the DRM fields, so they follow the same rule.
 */
function licenceHeaders(prefix) {
  if (document.getElementById(`${prefix}DrmSection`).hidden) return null;
  return collectHeaders(`${prefix}LicenseHeaders`);
}

/** Whether the form's source and key mode are the ones that take content keys. */
function takesKeys(form) {
  return form.elements['source_type'].value === 'dash' && form.elements['key_mode'].value === 'decrypt';
}

/** Builds the request body shared by the add and edit forms. */
function formBody(form, { keepEmptyHeaders }) {
  const body = {};
  for (const [k, v] of new FormData(form).entries()) {
    if (keepEmptyHeaders || v) body[k] = v;
  }
  body.enabled = true;
  // The textarea holds one kid:key per line and the API wants a list. Keys only
  // apply to a DASH source that decrypts, so text left in a hidden box is dropped.
  delete body.content_keys;
  const keys = parseKeyLines(form.elements['content_keys'] && form.elements['content_keys'].value);
  if (keys.length && takesKeys(form)) body.content_keys = keys;
  // A disabled checkbox belongs to a section that does not apply, like any
  // other disabled field FormData leaves out.
  CHECKBOXES.forEach(name => {
    const el = form.elements[name];
    if (el && !el.disabled) body[name] = el.checked;
  });
  return body;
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
 * Shows only the fields that apply to the chosen source and key mode: the URL
 * hint follows the protocol, DRM licence servers are meaningless for HLS, and
 * content keys exist only for DASH that decrypts. The hidden DRM fields are
 * disabled too, so the form does not submit them, and licenceHeaders submits
 * no licence headers while the section is hidden.
 */
function applyVisibility(prefix) {
  // Read through the form: each is a radio group, whose RadioNodeList value is
  // the checked option's.
  const form = document.getElementById(`${prefix}Form`);
  const sourceType = form.elements['source_type'].value;
  const keyMode = form.elements['key_mode'].value;
  document.getElementById(`${prefix}SourceURL`).placeholder = sourceType === 'hls'
    ? 'https://cdn.example.com/master.m3u8'
    : 'https://cdn.example.com/stream.mpd';
  const drm = document.getElementById(`${prefix}DrmSection`);
  drm.hidden = sourceType === 'hls';
  drm.querySelectorAll('input, select, textarea').forEach(el => { el.disabled = drm.hidden; });
  const keysField = document.getElementById(`${prefix}KeysField`);
  if (keysField) keysField.hidden = !(sourceType === 'dash' && keyMode === 'decrypt');
  const desc = document.getElementById(`${prefix}KeyModeDesc`);
  if (desc) desc.textContent = KEY_MODE_DESC[keyMode] || '';
}

// What each key mode does, under its segmented control: the options themselves
// stay short enough to fit side by side in a half-width field.
const KEY_MODE_DESC = {
  passthrough: '內容維持加密：HLS 由 gateway 代理金鑰，DASH 由 gateway 代理授權請求。',
  decrypt: '入庫時用 content key 解密，以明文重新發布；需要填 content key。',
};

function bindVisibility(prefix) {
  ['SourceType', 'KeyMode'].forEach(name => {
    document.getElementById(`${prefix}${name}`).addEventListener('change', () => applyVisibility(prefix));
  });
  applyVisibility(prefix);
}

// ── drawers ─────────────────────────────────────────────────────────────────

/** What had focus before a drawer opened, so closing it can hand focus back. */
let returnFocus = null;

function openDrawer(id) {
  const el = document.getElementById(id);
  returnFocus = document.activeElement || null;
  el.classList.add('open');
  // A form starts on its first field; a confirmation marks its safe choice
  // with data-autofocus. Without either, focus would stay behind the overlay.
  const first = el.querySelector('[data-autofocus]') || el.querySelector('input:not([type="checkbox"])');
  if (first) first.focus();
}

function closeDrawer(id) {
  document.getElementById(id).classList.remove('open');
  const back = returnFocus;
  returnFocus = null;
  // The trigger may be gone: a deleted channel's card leaves the page.
  if (back && back.isConnected && typeof back.focus === 'function') back.focus();
}

function isOpen(id) {
  return document.getElementById(id).classList.contains('open');
}

// Each opening owns its completion effects, even when the same channel is
// reopened before an earlier save returns. Pending requests still finish.
let addSession = 0;
let editSession = 0;
let adding = false;
let saving = false;

/** Field names as the form labels them, for the band beside the buttons. */
const FIELD_LABELS = {
  source_url: '來源 URL',
  source_type: '來源類型',
  key_mode: '加密內容處理',
  content_keys: 'Content keys',
};

/**
 * Shows a failed submit inside the form that caused it, rather than in the
 * toast behind the overlay. lead names the action (「無法儲存」).
 *
 * An error about one field is written under that field, which is marked
 * invalid and takes focus (scrolling it into view); the band above the footer
 * then only names the field, for an operator looking at the buttons. Any
 * other error goes in the band in full.
 */
function showFormError(form, err, lead) {
  const failure = fmt.failureText(lead, err);
  const box = form.querySelector('[data-form-error]');
  if (!box) { showMsg(failure.text, 'err', { detail: failure.detail }); return; }
  clearFormError(form);
  const target = fieldTarget(failure.field && form.elements[failure.field]);
  if (target) {
    const note = document.createElement('p');
    note.className = 'field-error';
    note.id = `${form.id}-${failure.field}-error`;
    note.textContent = fmt.failureText('', err).text;
    target.mark.insertAdjacentElement('afterend', note);
    target.mark.setAttribute('aria-invalid', 'true');
    target.focus.setAttribute('aria-describedby', note.id);
    fmt.fillError(box, `${lead}：請修正「${FIELD_LABELS[failure.field] || failure.field}」。`);
    box.hidden = false;
    target.focus.focus();
    return;
  }
  fmt.fillError(box, failure.text, failure.detail);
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
  addSession++;
  clearFormError(document.getElementById('addForm'));
  openDrawer('addOverlay');
}

export function closeAdd() {
  addSession++;
  closeDrawer('addOverlay');
}

function initAddForm() {
  const form = document.getElementById('addForm');
  mountFields(form, 'add', { showRestart: false });
  bindVisibility('add');

  document.getElementById('openAdd').addEventListener('click', openAdd);
  document.getElementById('addOverlay').addEventListener('click', e => {
    if (e.target === e.currentTarget) closeAdd();
  });

  form.addEventListener('submit', async e => {
    e.preventDefault();
    if (adding) return;
    const session = addSession;
    const body = formBody(form, { keepEmptyHeaders: false });

    const fetchHeaders = collectHeaders('addFetchHeaders');
    if (fetchHeaders.length) body.fetch_headers = fetchHeaders;
    const licenseHeaders = licenceHeaders('add');
    if (licenseHeaders && licenseHeaders.length) body.license_headers = licenseHeaders;

    adding = true;
    clearFormError(form);
    setSubmitting(form, true);
    try {
      const d = await api.createChannel(body);
      showMsg(`頻道「${(d && (d.title || d.id)) || ''}」已建立`, 'ok');
      if (session === addSession) {
        form.reset();
        applyVisibility('add');
        clearHeaders('addFetchHeaders');
        clearHeaders('addLicenseHeaders');
        closeAdd();
      }
      onChanged();
    } catch (err) {
      if (session === addSession) showFormError(form, err, '無法新增頻道');
      else toastFailure('無法新增頻道', err);
    } finally {
      adding = false;
      setSubmitting(form, false);
    }
  });
}

// ── edit modal ──────────────────────────────────────────────────────────────

let editingID = null;
// editingCfg is the config as loaded, so the form can tell which restart-forcing
// fields the operator has actually changed. Mirrors channel.RestartRequired on
// the server, which remains the authority — this is only a preview.
let editingCfg = null;

function currentEditValues() {
  const f = document.getElementById('editForm');
  return {
    source_type: f.elements['source_type'].value,
    source_url: f.elements['source_url'].value,
    keep_all_segments: f.elements['keep_all_segments'].checked,
  };
}

function refreshRestartNote() {
  if (!editingCfg) return;
  const now = currentEditValues();
  const orig = {
    source_type: editingCfg.source_type || 'dash',
    source_url: editingCfg.source_url || '',
    // Absent means "keep": the same default the gateway applies, so merely
    // opening the modal must not read as a change.
    keep_all_segments: editingCfg.keep_all_segments !== false,
  };
  const changed = Object.keys(RESTART_FIELDS).filter(k => now[k] !== orig[k]);
  const note = document.getElementById('editRestartNote');
  if (changed.length) {
    note.textContent = `儲存後會重啟此頻道（${changed.map(k => RESTART_FIELDS[k]).join('、')} 已變更），播放會短暫中斷。`;
    note.classList.add('on');
  } else {
    note.classList.remove('on');
  }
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
  editSession++;
  editingID = id;
  editingCfg = cfg;

  document.getElementById('editTitle').textContent = cfg.title || id;
  const f = document.getElementById('editForm');
  ['title', 'source_url', 'playready_license_url', 'widevine_license_url'].forEach(k => {
    if (f.elements[k]) f.elements[k].value = cfg[k] || '';
  });
  // Configs written before HLS support have no source_type and mean DASH.
  f.elements['source_type'].value = cfg.source_type || 'dash';
  f.elements['key_mode'].value = cfg.key_mode || 'passthrough';
  f.elements['keep_all_segments'].checked = cfg.keep_all_segments !== false;
  f.elements['enable_playready'].checked = cfg.enable_playready !== false;
  f.elements['enable_widevine'].checked = cfg.enable_widevine !== false;
  f.elements['forward_client_ip'].checked = !!cfg.forward_client_ip;
  loadHeaders('editFetchHeaders', cfg.fetch_headers);
  loadHeaders('editLicenseHeaders', cfg.license_headers);

  applyVisibility('edit');
  refreshRestartNote();
  clearFormError(f);
  openDrawer('editOverlay');
}

export function closeEdit() {
  editSession++;
  editingID = null;
  editingCfg = null;
  document.getElementById('editRestartNote').classList.remove('on');
  closeDrawer('editOverlay');
}

function initEditModal() {
  const overlay = document.getElementById('editOverlay');
  const form = document.getElementById('editForm');
  mountFields(form, 'edit', { showRestart: true, editing: true });
  bindVisibility('edit');

  overlay.addEventListener('click', e => {
    if (e.target === e.currentTarget) closeEdit();
  });

  // Re-evaluate on every edit so the warning appears the moment a restart-forcing
  // field diverges, rather than only on submit.
  form.addEventListener('input', refreshRestartNote);
  form.addEventListener('change', refreshRestartNote);

  form.addEventListener('submit', async e => {
    e.preventDefault();
    if (!editingID || saving) return;
    const session = editSession;
    const id = editingID;

    const body = formBody(form, { keepEmptyHeaders: true });
    // Sent even when empty: an omitted list would leave the old headers in place,
    // making it impossible to remove the last one. A source without licence
    // servers sends no licence headers.
    body.fetch_headers = collectHeaders('editFetchHeaders');
    const licenseHeaders = licenceHeaders('edit');
    if (licenseHeaders) body.license_headers = licenseHeaders;

    saving = true;
    clearFormError(form);
    setSubmitting(form, true);
    try {
      const d = await api.updateChannel(id, body);
      // Report what the server actually did: most edits no longer interrupt the
      // channel, and claiming a restart that did not happen is misleading.
      const fields = ((d && d.restart_fields) || []).map(k => RESTART_FIELDS[k] || k);
      showMsg(d && d.restarted
        ? (fields.length ? `已更新並重啟（${fields.join('、')} 已變更）` : '已更新並重啟')
        : '已更新（即時套用，未中斷）', 'ok');
      if (session === editSession) closeEdit();
      onChanged();
    } catch (err) {
      if (session === editSession) showFormError(form, err, '無法儲存');
      else toastFailure('無法儲存', err);
    } finally {
      saving = false;
      setSubmitting(form, false);
    }
  });
}

// ── channel actions ─────────────────────────────────────────────────────────

// The channel the delete modal is open for, or null.
let deletingID = null;
let deleting = false;

export function deleteChannel(id) {
  const cfg = configFor(id);
  deletingID = id;
  document.getElementById('deleteTitle').textContent = (cfg && cfg.title) || id;
  document.getElementById('deletePurge').checked = false;
  refreshPurgeWarning();
  clearFormError(document.getElementById('deleteForm'));
  openDrawer('deleteOverlay');
}

// Ticking the purge box makes what the button will do impossible to miss.
function refreshPurgeWarning() {
  const purge = document.getElementById('deletePurge').checked;
  document.getElementById('deletePurgeWarning').hidden = !purge;
  document.getElementById('deleteSubmit').textContent = purge ? '永久刪除頻道和資料' : '刪除';
}

function closeDelete() {
  deletingID = null;
  closeDrawer('deleteOverlay');
}

function initDeleteModal() {
  const overlay = document.getElementById('deleteOverlay');
  overlay.addEventListener('click', e => {
    if (e.target === e.currentTarget) closeDelete();
  });
  document.getElementById('deletePurge').addEventListener('change', refreshPurgeWarning);
  document.getElementById('deleteForm').addEventListener('submit', async e => {
    e.preventDefault();
    if (!deletingID || deleting) return;
    const id = deletingID;
    const purge = document.getElementById('deletePurge').checked;
    deleting = true;
    clearFormError(document.getElementById('deleteForm'));
    try {
      await api.deleteChannel(id, { purge });
      closeDelete();
      showMsg(purge ? '已刪除頻道和它的資料' : '已刪除', 'ok');
    } catch (err) {
      // A failed purge still deleted the channel, so the list must refresh
      // either way. The dialog stays open with the reason in it.
      showFormError(document.getElementById('deleteForm'), err, '無法刪除頻道');
    } finally {
      deleting = false;
      onChanged();
    }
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
  const ok = await confirmAction({
    title: `重啟「${channelName(id)}」？`,
    body: ['播放會短暫中斷，頻道會重新連上來源。'],
    confirmLabel: '重啟',
  });
  if (!ok) return;
  try {
    await api.restartChannel(id);
    showMsg('已重啟', 'ok');
    onChanged();
  } catch (err) {
    toastFailure('重啟失敗', err);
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
  const cfg = configFor(id);
  // A keep-all channel resumes with its whole history; one that asked for the
  // sliding window comes back with a window's worth, and the gateway may start
  // deleting what falls out (channel.Manager.RestoreToLive).
  const windowOnly = cfg && cfg.keep_all_segments === false;
  const ok = await confirmAction({
    title: `把「${channelName(id)}」還原成直播？`,
    body: ['頻道會重新開始擷取直播，已錄下的片段不會刪除。'],
    warning: windowOnly
      ? '這個頻道沒有勾選「保留所有片段」：還原後只會用到最近一段時間的片段；如果 gateway 設定成片段過期就清除（store.cleanup: on_expire），較舊的片段會開始被刪除。'
      : '',
    confirmLabel: '還原成直播',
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
  const fail = (text, detail) => { fmt.fillError(box, text, detail); box.hidden = false; };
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

  document.addEventListener('keydown', e => {
    if (e.key !== 'Escape') return;
    if (isOpen('deleteOverlay')) closeDelete();
    else if (isOpen('editOverlay')) closeEdit();
    else if (isOpen('addOverlay')) closeAdd();
  });
}
