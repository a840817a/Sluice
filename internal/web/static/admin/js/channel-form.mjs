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
 * The text of the form's first history option, 「依 gateway 預設」, with what
 * the default is when /admin/api/disk said (history_default, as written in the
 * gateway's config: duration and size are spelled, not parsed).
 */
export function historyDefaultLabel(def) {
  if (!def || !def.history) return '依 gateway 預設';
  const mode = def.history;
  const limits = [def.history_max_age, def.history_max_bytes].filter(v => v && v !== '0');
  const what = mode === 'window' ? '只保留滑動視窗'
    : mode === 'limited' ? `上限 ${limits.join('・')}`
      : '全部保留';
  return `依 gateway 預設（${what}）`;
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
 * impossible to remove the last one.
 */
export function channelBody(values, { keepEmptyHeaders }) {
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
  // A source without licence servers sends no licence headers.
  [['fetch_headers', true], ['license_headers', show['drm-section']]].forEach(([name, send]) => {
    const list = values[name];
    if (send && list && (keepEmptyHeaders || list.length)) body[name] = list;
  });
  return body;
}

/**
 * The fields of restart_fields (the server's list of what an edit would
 * restart the channel to apply) whose value in the form differs from cfg, the
 * config as loaded. The server decides whether a save restarts; this is only
 * a preview.
 */
export function restartFields(fields, cfg, values) {
  // A field the config leaves out (history is omitted when empty) is the
  // form's empty string.
  return (fields || []).filter(k => (values[k] ?? '') !== (cfg[k] ?? ''));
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
