// What the add and edit forms decide: which fields apply, what a submit sends,
// which edits restart the channel, how a failure reads, and whether a
// response still belongs to the drawer that is open. Nothing here touches the
// DOM; forms.js reads the form into plain values and applies the answers.

import { failureText } from './format.mjs';

// Checkbox fields, which FormData omits entirely when unchecked and so must be
// read from the elements rather than from the form data.
export const CHECKBOXES = [
  'enable_playready',
  'enable_widevine',
  'forward_client_ip',
];

// The fields of the DRM section: licence servers, which an HLS source has none
// of. The section's licence headers go to the same servers.
const DRM_FIELDS = [
  'enable_playready',
  'playready_license_url',
  'enable_widevine',
  'widevine_license_url',
  'forward_client_ip',
];

// The DRM section's settings other than its licence headers, as an edit
// carries them where the section does not apply: the switches and the box are
// booleans, the licence servers strings.
const DRM_SWITCHES = ['enable_playready', 'enable_widevine'];
const DRM_SERVERS = ['playready_license_url', 'widevine_license_url'];

// The values channelBody takes as lists rather than as form fields.
const LISTS = ['content_keys', 'fetch_headers', 'license_headers'];

/** Field names as the form labels them, for the band beside the buttons. */
const FIELD_LABELS = {
  source_url: '來源 URL',
  source_type: '來源類型',
  key_mode: '加密內容處理',
  content_keys: 'Content keys',
  history: '片段保留',
  history_max_age: '最長保存時間',
  history_max_bytes: '容量上限',
};

/** A field as the form labels it, or its name when it has no label here. */
export function fieldLabel(name) {
  return FIELD_LABELS[name] || name;
}

// What each key mode does, under its segmented control: the options themselves
// stay short enough to fit side by side in a half-width field.
const KEY_MODE_DESC = {
  passthrough: '內容維持加密：HLS 由 gateway 代理金鑰，DASH 由 gateway 代理授權請求。',
  decrypt: '入庫時用 content key 解密，以明文重新發布；需要填 content key。',
};

/** The description under the key mode control. */
export function keyModeDescription(keyMode) {
  return KEY_MODE_DESC[keyMode] || '';
}

/** The source URL's placeholder, which follows the protocol. */
export function sourceURLPlaceholder(sourceType) {
  return sourceType === 'hls'
    ? 'https://cdn.example.com/master.m3u8'
    : 'https://cdn.example.com/stream.mpd';
}

/**
 * The history option and limits a form shows, as {history, history_max_age,
 * history_max_bytes} strings. cfg is the channel's config (null for a new
 * channel): its own setting if it has a mode, else the gateway default def
 * (history_default of /admin/api/disk, as written in the config) that an
 * inheriting channel runs under, limits copied as spelled so the server parses
 * them exactly as it does for inheriting. A default that is not known yet
 * shows the empty choice, which sends nothing.
 */
export function shownHistory(cfg, def) {
  const from = cfg && cfg.history ? cfg : def && def.history ? def : {};
  const limited = from.history === 'limited' || from === cfg;
  return {
    history: from.history || '',
    history_max_age: (limited && from.history_max_age) || '',
    history_max_bytes: (limited && from.history_max_bytes) || '',
  };
}

/** Splits a textarea of one key per line into a list, dropping blank lines. */
export function parseKeyLines(text) {
  return String(text || '').split('\n').map(l => l.trim()).filter(Boolean);
}

/**
 * Which blocks of the form apply to the chosen source and key mode, by their
 * data-role: DRM licence servers are meaningless for HLS, and content keys
 * exist only for DASH that decrypts.
 */
export function fieldVisibility({ source_type, key_mode, history }) {
  return {
    'drm-section': source_type !== 'hls',
    'keys-field': source_type === 'dash' && key_mode === 'decrypt',
    // The limits belong to history limited alone; under any other choice the
    // server rejects them, so they are neither shown nor sent.
    'history-limits': history === 'limited',
  };
}

/**
 * Which hints under the licence URLs show, by their data-role: one shows when
 * its URL is filled in while its system's box is unticked, which the server
 * saves but never signals in the manifest, and whose licence requests it
 * refuses. A source without a DRM section has none. values holds what
 * channelBody takes.
 */
export function drmHints(values) {
  const drm = fieldVisibility(values)['drm-section'];
  const unlit = (box, url) => drm && !values[box] && String(values[url] || '').trim() !== '';
  return {
    'playready-hint': unlit('enable_playready', 'playready_license_url'),
    'widevine-hint': unlit('enable_widevine', 'widevine_license_url'),
  };
}

// The fields of the history-limits block.
const HISTORY_LIMITS = ['history_max_age', 'history_max_bytes'];

/**
 * The request body shared by the add and edit forms.
 *
 * values holds what the form submits, keyed by input name: the fields FormData
 * gives (strings), each enabled checkbox in CHECKBOXES as a boolean,
 * content_keys as the textarea's text, and fetch_headers and license_headers
 * as [{name, value}]. keepEmptyHeaders keeps empty fields and lists, as an edit
 * must: an omitted list would leave the old headers in place, making it
 * impossible to remove the last one. stored is the channel an edit is for, as
 * loaded: where the DRM section does not apply, an edit sends the section's
 * settings as stored (switches, licence servers, licence headers and
 * forward_client_ip), since the request replaces the config and anything left
 * out would be cleared or take the default.
 */
export function channelBody(values, { keepEmptyHeaders, stored = null }) {
  const show = fieldVisibility(values);
  const applies = name => (show['drm-section'] || !DRM_FIELDS.includes(name))
    && (show['history-limits'] || !HISTORY_LIMITS.includes(name));
  const body = {};
  Object.entries(values).forEach(([k, v]) => {
    if (LISTS.includes(k) || CHECKBOXES.includes(k) || !applies(k)) return;
    if (keepEmptyHeaders || v) body[k] = v;
  });
  body.enabled = true;
  // The textarea holds one kid:key per line and the API wants a list. Keys only
  // apply to a DASH source that decrypts, so text left in a hidden box is dropped.
  const keys = parseKeyLines(values.content_keys);
  if (keys.length && show['keys-field']) body.content_keys = keys;
  // A disabled checkbox belongs to a section that does not apply, like any
  // other disabled field FormData leaves out.
  CHECKBOXES.forEach(name => {
    if (typeof values[name] === 'boolean' && applies(name)) body[name] = values[name];
  });
  if (stored && !show['drm-section']) {
    for (const name of [...DRM_SWITCHES, 'forward_client_ip']) if (typeof stored[name] === 'boolean') body[name] = stored[name];
    for (const name of DRM_SERVERS) if (stored[name]) body[name] = stored[name];
    if (stored.license_headers && stored.license_headers.length) body.license_headers = stored.license_headers;
  }
  // A source without licence servers sends no licence headers.
  [['fetch_headers', true], ['license_headers', show['drm-section']]].forEach(([name, send]) => {
    const list = values[name];
    if (send && list && (keepEmptyHeaders || list.length)) body[name] = list;
  });
  return body;
}

// ── History ─────────────────────────────────────────────────────────────────

/** The three fields that make up a channel's history setting. */
export const HISTORY_FIELDS = ['history', 'history_max_age', 'history_max_bytes'];

// The three fields that make up a channel's history setting.
const DURATION_UNITS = { ns: 1e-9, us: 1e-6, 'µs': 1e-6, 'μs': 1e-6, ms: 1e-3, s: 1, m: 60, h: 3600 };
const SIZE_UNITS = { B: 1n, KiB: 1n << 10n, MiB: 1n << 20n, GiB: 1n << 30n, TiB: 1n << 40n };

/**
 * A Go duration (168h, 90m, 1h30m, 0) in seconds, as the server reads it; ''
 * is 0, a value that does not parse or is negative is null.
 */
function parseAge(text) {
  const s = String(text ?? '').trim();
  if (s === '' || s === '0') return 0;
  if (!/^(\d+(\.\d*)?|\.\d+)(ns|us|µs|μs|ms|s|m|h)((\d+(\.\d*)?|\.\d+)(ns|us|µs|μs|ms|s|m|h))*$/.test(s)) return null;
  let total = 0;
  for (const [, n, unit] of s.matchAll(/(\d+(?:\.\d*)?|\.\d+)(ns|us|µs|μs|ms|s|m|h)/g)) total += Number(n) * DURATION_UNITS[unit];
  return Math.round(total * 1e6) / 1e6;
}

/** A size such as 500GiB or 0 in bytes, as the server reads it; '' is 0, anything else is null. */
function parseSize(text) {
  const s = String(text ?? '').trim();
  if (s === '' || s === '0') return 0n;
  const m = /^(\d+)(B|KiB|MiB|GiB|TiB)$/.exec(s);
  return m ? BigInt(m[1]) * SIZE_UNITS[m[2]] : null;
}

/**
 * A history setting as the channel runs under it: {mode, age, bytes}, with the
 * limits 0 when unset and only for limited. An empty mode is the gateway
 * default def (history_default of /admin/api/disk; unknown reads as all, as
 * the server's unset default does). Null for a setting the server would
 * reject, which the server's validation then answers.
 */
function resolveHistory(setting, def) {
  const own = setting || {};
  const from = own.history ? own : (def && def.history ? def : { history: 'all' });
  if (!['all', 'limited', 'window'].includes(from.history)) return null;
  if (from.history !== 'limited') return { mode: from.history, age: 0, bytes: 0n };
  const age = parseAge(from.history_max_age);
  const bytes = parseSize(from.history_max_bytes);
  if (age === null || bytes === null || (age === 0 && bytes === 0n)) return null;
  return { mode: 'limited', age, bytes };
}

// A limit that is new or lower than before deletes more: 0 is no limit.
const tighter = (before, after) => after !== 0 && after !== 0n && (before === 0 || before === 0n || after < before);

const DELETE_WARNING = '刪除後無法復原。直播視窗內的片段、金鑰與 Export 不會刪除。';
const SAVE_AND_DELETE = '儲存並刪除';

/**
 * The dialog an edit of the history setting calls for, or null when none is
 * due. old and next are {history, history_max_age, history_max_bytes} (the
 * config as loaded and the form); def is the gateway's default, cleanup its
 * store.cleanup (disabled or on_expire; anything else is asked about as
 * on_expire, the safe side). name is the channel's name for the title; vod says
 * the channel is a VOD, where the setting is stored and takes effect when it
 * is restored to live.
 *
 * Both settings are resolved first, so inherit and the same explicit value
 * are no change. It asks when the resolved setting deletes more than it did:
 * limited from all or window, a limit added or lowered, window from all or
 * limited under on_expire. A value that does not parse asks nothing; the
 * server rejects it.
 */
export function historyConfirm(old, next, def, cleanup, { name = '', vod = false } = {}) {
  const before = resolveHistory(old, def), after = resolveHistory(next, def);
  if (!before || !after) return null;
  // When the deletion comes: a limited channel's first trimming pass runs
  // about a minute after it starts, and a window under on_expire deletes its
  // surplus when the channel stores its next segment. A VOD does neither
  // until it is restored to live.
  const later = kind => {
    const when = kind === 'window' ? '一存入新片段就會刪除' : '約一分鐘內就會刪除';
    return vod ? `這個設定會在頻道還原成直播後生效，之後${when}` : `頻道重新啟動後，${when}`;
  };
  const dialog = (body, warning = DELETE_WARNING) => ({
    title: `儲存「${name}」並刪除舊片段？`,
    body: [body],
    warning,
    confirmLabel: SAVE_AND_DELETE,
    destructive: true,
  });
  if (after.mode === 'limited') {
    if (before.mode !== 'limited') return dialog(`「片段保留」改為「有上限」：${later('limited')}超過上限的舊片段。`);
    if (tighter(before.age, after.age) || tighter(before.bytes, after.bytes)) {
      return dialog(`降低上限：${later('limited')}超過新上限的舊片段。`);
    }
    return null;
  }
  if (after.mode === 'window' && before.mode !== 'window' && cleanup !== 'disabled') {
    return dialog(`「片段保留」改為「只保留滑動視窗」：${later('window')}滑動視窗以外的舊片段。`, '刪除後無法復原。金鑰與 Export 不會刪除。');
  }
  return null;
}

/**
 * The fields of restart_fields (the server's list of what an edit would
 * restart the channel to apply) whose value in the form differs from cfg, the
 * config as loaded. The server decides whether a save restarts; this is only
 * a preview. The history fields are compared as the server does, resolved
 * against the gateway default def and parsed: 60m and 1h, or inherit and the
 * default spelled out, are no change. values must hold all three history
 * fields.
 */
export function restartFields(fields, cfg, values, def = null) {
  const before = resolveHistory(cfg, def), after = resolveHistory(values, def);
  const same = {
    history: () => before.mode === after.mode,
    history_max_age: () => before.age === after.age,
    history_max_bytes: () => before.bytes === after.bytes,
  };
  // A field the config leaves out (history is omitted when empty) is the
  // form's empty string.
  return (fields || []).filter(k => (before && after && k in same
    ? !same[k]()
    : (values[k] ?? '') !== (cfg[k] ?? '')));
}

/**
 * How a failed submit shows in its form. lead names the action (「無法儲存」).
 *
 * An error about one field (field) is written under that field (note), and
 * the band above the footer then only names the field (named), for an
 * operator looking at the buttons. Any other error, or one whose field the
 * form cannot mark, goes in the band in full (text, then detail).
 */
export function fieldError(err, lead) {
  const failure = failureText(lead, err);
  return {
    field: failure.field,
    text: failure.text,
    detail: failure.detail,
    note: failure.field ? failureText('', err).text : '',
    named: failure.field ? `${lead}：請修正「${fieldLabel(failure.field)}」。` : '',
  };
}

/**
 * One drawer's submits. Each opening owns its completion effects, even when the
 * same channel is reopened before an earlier save returns; pending requests
 * still finish. A submit while one is in flight runs nothing.
 */
export class FormSession {
  #opened = 0;
  #busy = false;

  /** Starts a new opening of the drawer; returns its number. */
  open() {
    return ++this.#opened;
  }

  /** Ends the current opening. */
  close() {
    this.#opened++;
  }

  get busy() {
    return this.#busy;
  }

  /**
   * Runs run unless a submit is in flight. current says whether the drawer
   * was neither opened nor closed from the start of the submit to its end.
   */
  async submit(run) {
    if (this.#busy) return { status: 'busy' };
    const opening = this.#opened;
    this.#busy = true;
    try {
      const value = await run();
      return { status: 'ok', value, current: opening === this.#opened };
    } catch (error) {
      return { status: 'error', error, current: opening === this.#opened };
    } finally {
      this.#busy = false;
    }
  }
}
