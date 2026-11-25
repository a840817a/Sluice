// Pure formatting helpers. Nothing here touches the DOM or fetches anything, so
// each function can be reasoned about (and eyeballed in a console) on its own.

const NUM = new Intl.NumberFormat('zh-Hant');

/** Thousands-separated integer. */
export function int(n) {
  return NUM.format(Math.round(Number(n) || 0));
}

const BYTE_UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];

/** Human byte size, e.g. 34.2 GiB. */
export function bytes(n) {
  let v = Number(n) || 0;
  if (v < 1024) return `${Math.round(v)} B`;
  let i = 0;
  while (v >= 1024 && i < BYTE_UNITS.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v < 10 ? 1 : 0)} ${BYTE_UNITS[i]}`;
}

/** Throughput in segments per second, or '' when idle. */
export function segRate(segPerSec) {
  const v = Number(segPerSec) || 0;
  if (v <= 0) return '';
  return `${v < 10 ? v.toFixed(1) : Math.round(v)} 段/秒`;
}

/** Throughput in bytes per second, or '' when idle. */
export function byteRate(bps) {
  const v = Number(bps) || 0;
  if (v <= 0) return '';
  return `${bytes(v)}/秒`;
}

/**
 * Coarse duration in Traditional Chinese. Deliberately never more precise than
 * two units — an ETA good to the second implies confidence the estimate has not
 * earned.
 */
export function duration(totalSeconds) {
  let s = Math.max(0, Math.round(Number(totalSeconds) || 0));
  if (s < 60) return `${s} 秒`;
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (d > 0) return h > 0 ? `${d} 天 ${h} 小時` : `${d} 天`;
  if (h > 0) return m > 0 ? `${h} 小時 ${m} 分` : `${h} 小時`;
  return `${m} 分`;
}

/** Percentage of a/b as an integer, clamped to 0..100. */
export function pct(a, b) {
  const den = Number(b) || 0;
  if (den <= 0) return 0;
  const v = Math.round((Number(a) || 0) / den * 100);
  return Math.max(0, Math.min(100, v));
}

/** Elapsed time since an ISO timestamp, or '' if absent/unparseable. */
export function since(iso) {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  return duration((Date.now() - t) / 1000);
}

export const MODE_LABEL = {
  live: 'LIVE',
  vod: 'VOD',
  static_ingesting: 'INGEST',
  transitioning: 'TO VOD',
  vod_failed: 'VOD FAILED',
  degraded: 'DEGRADED',
  stopped: 'STOPPED',
};

export const MODE_CLASS = {
  live: 'live',
  vod: 'vod',
  static_ingesting: 'ingesting',
  transitioning: 'transition',
  vod_failed: 'degraded',
};

export function modeLabel(mode) {
  return MODE_LABEL[mode] || mode || '';
}

export function modeClass(mode) {
  return MODE_CLASS[mode] || '';
}

/**
 * Origin protocol label. An absent source_type means DASH, which is what every
 * channel created before HLS support has.
 */
export function sourceLabel(sourceType) {
  return sourceType === 'hls' ? 'HLS' : 'DASH';
}

export function sourceClass(sourceType) {
  return sourceType === 'hls' ? 'src-hls' : 'src-dash';
}

const MEDIA_LABEL = { video: '影像', audio: '音訊', subtitle: '字幕', text: '字幕' };

export function mediaLabel(mediaType) {
  return MEDIA_LABEL[mediaType] || mediaType || '—';
}

/**
 * One-line technical spec for a track: resolution, frame rate and bitrate as
 * available. Returns '—' when the manifest gave nothing to show.
 */
export function trackSpec(track) {
  const parts = [];
  if (track.width && track.height) parts.push(`${track.width}×${track.height}`);
  if (track.frame_rate) parts.push(`${Math.round(track.frame_rate)}fps`);
  if (track.bandwidth) parts.push(`${(track.bandwidth / 1_000_000).toFixed(2)} Mbps`);
  if (track.channels) parts.push(`${track.channels}ch`);
  if (!parts.length && track.codecs) parts.push(track.codecs);
  return parts.length ? parts.join(' · ') : '—';
}

// ── Exports ─────────────────────────────────────────────────────────────────

const REASON_TEXT = {
  not_vod: '頻道不是 VOD 模式',
  channel_not_running: '頻道未運行',
  rep_unknown: '找不到所選的 Representation',
  rep_missing_in_period: '所選的 Representation 不在這個 Period 內',
  rep_ambiguous: 'Representation ID 不唯一',
  missing_key: '缺少解密用的 content key',
  passthrough_encrypted: '維持加密的內容無法匯出',
  unsupported_scheme: '不支援的加密方式',
  hls_cenc: 'HLS fMP4 的 CENC 加密不支援匯出',
  ts_sample_aes: 'TS SAMPLE-AES 加密不支援匯出',
  unsupported_codec: '不支援的編碼',
  codec_params_differ: '各 Period 的編碼參數不同，無法接成一個檔案（可改選單一 Period）',
  discontinuity_mismatch: '影像與音訊的不連續點不一致',
  disk_insufficient: '磁碟可用空間不足',
  holes: '所選 Representation 缺少片段',
};

const FAILURE_TEXT = {
  disk_full: '磁碟已滿',
  gateway_restarted: 'Gateway 重啟，匯出中斷',
  file_missing: '檔案已不存在',
  channel_stopped: '頻道已停止',
  io_error: '讀寫錯誤',
  timeline_regression: '時間軸倒退，無法接合',
  missing_key: '缺少解密用的 content key',
  internal: '內部錯誤',
  malformed_media: '媒體片段格式損毀，無法讀取',
};

/** One Reason as text: the readable cause, then the server's detail and where. */
export function reasonText(r) {
  const base = REASON_TEXT[r.code] || r.code || '';
  const where = [r.rep_id && `Representation ${r.rep_id}`, r.period_id && `Period ${r.period_id}`].filter(Boolean).join('、');
  const bits = [where, r.detail].filter(Boolean);
  return bits.length ? `${base}（${bits.join('；')}）` : base;
}

/** Why a job produced no file, in one line. */
export function exportErrorText(err) {
  if (!err) return '';
  // A failure takes the code of the first Reason that stopped the job, so
  // the Reason texts apply too. A code neither table knows still reads as text.
  const known = FAILURE_TEXT[err.code] || REASON_TEXT[err.code];
  const base = known || (err.code ? `未知錯誤（${err.code}）` : '失敗');
  const reasons = (err.reasons || []).map(reasonText);
  const detail = reasons.length ? reasons.join('；') : err.detail;
  return detail ? `${base}：${detail}` : base;
}

const EXPORT_STATE_LABEL = {
  queued: '排隊中',
  running: '匯出中',
  completed: '已完成',
  failed: '失敗',
  canceled: '已取消',
};

export function exportStateLabel(state) {
  return EXPORT_STATE_LABEL[state] || state || '';
}

export function exportActive(job) {
  return !!job && (job.state === 'queued' || job.state === 'running');
}

/** Share of a running job's bytes written, 0..100, or null when it has no total. */
export function exportPercent(job) {
  const p = job && job.progress;
  if (!p || !(p.total_bytes > 0)) return null;
  return pct(p.done_bytes, p.total_bytes);
}

/** The one-line status of a job, as the card shows it. */
export function exportLine(job) {
  if (!job) return '';
  const label = exportStateLabel(job.state);
  if (job.state === 'running') {
    const p = job.progress;
    const pc = exportPercent(job);
    if (p && pc != null) return `匯出中 ${pc}% · ${bytes(p.done_bytes)} / ${bytes(p.total_bytes)}`;
    return label;
  }
  if (job.state === 'completed') return `匯出完成 · ${bytes(job.size_bytes)}`;
  if (job.state === 'failed') return `匯出失敗：${exportErrorText(job.error)}`;
  if (job.state === 'canceled') return '匯出已取消';
  return `匯出${label}`;
}

/** A timestamp as local "MM-DD HH:MM", or '' when absent or unparseable. */
export function shortTime(iso) {
  const t = Date.parse(iso);
  if (!t) return '';
  const d = new Date(t);
  const p = n => String(n).padStart(2, '0');
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

/** Missing segment numbers of one Hole, e.g. "#3–5, #9"; long lists end in "…". */
export function holeRanges(hole, limit = 6) {
  const r = (hole.ranges || []).map(x => (x.from === x.to ? `#${x.from}` : `#${x.from}–${x.to}`));
  return r.length > limit ? `${r.slice(0, limit).join('、')}…` : r.join('、');
}

/** A Representation as one option label: id, codec and size, what it costs. */
export function repOptionLabel(o) {
  const spec = [o.codec, o.width && o.height ? `${o.width}×${o.height}` : '', o.language].filter(Boolean).join(' ');
  const parts = [o.rep_id, spec, `${int(o.segments)} 段`, bytes(o.bytes)];
  if (o.muxed) parts.push(`影音合封（內嵌音訊${o.audio_codec ? ` ${o.audio_codec}` : ''}）`);
  if (o.encrypted) parts.push('加密');
  return parts.filter(Boolean).join(' · ');
}

/** One track the file will hold, as a line: where it comes from and what it is. */
export function includedText(t) {
  const kind = t.kind === 'audio' ? '音訊' : t.kind === 'video' ? '影像' : 'Representation';
  const head = t.embedded ? `${kind}（內嵌於 ${t.rep_id}）` : `${kind}：${t.rep_id}`;
  return [head, t.codec, t.language].filter(Boolean).join(' ');
}

// ── API errors ──────────────────────────────────────────────────────────────

/**
 * The admin API's validation errors, as text an operator can read and the form
 * field each one is about. The server's strings are a documented contract
 * (internal/channel/validate.go: clients key on prefixes such as "source_url: "),
 * so matching on them is stable. content_keys[i] counts keys from 0, not text
 * lines (blank lines are dropped before sending), hence 「第 N 組」. The add-keys
 * endpoint prefixes the same per-key errors with "invalid content keys: ".
 */
const API_ERRORS = [
  [/^source_url: .*must use http or https/, 'source_url', () => '來源 URL 必須以 http:// 或 https:// 開頭。'],
  [/^source_url: .*must include a host/, 'source_url', () => '來源 URL 缺少主機名稱。'],
  [/^source_url: /, 'source_url', () => '來源 URL 的格式不正確。'],
  [/^source_type must be/, 'source_type', () => '來源類型只能是 DASH 或 HLS。'],
  [/^key_mode cannot be changed/, 'key_mode', () => '加密內容處理在頻道建立後就不能更改。'],
  [/^key_mode /, 'key_mode', () => '加密內容處理的選項不正確。'],
  [/^content_keys are only allowed/, 'content_keys', () => '只有 DASH 來源選擇「入庫時解密」時，才能填 content key。'],
  [/^content_keys: .*at least one key/, 'content_keys', () => '入庫時解密至少需要一組 content key。'],
  [/^(?:invalid content keys: )?content_keys\[(\d+)\]: duplicate KID/, 'content_keys', m => `第 ${+m[1] + 1} 組 key 的 KID 和前面重複。`],
  [/^(?:invalid content keys: )?content_keys\[(\d+)\]: /, 'content_keys', m => `第 ${+m[1] + 1} 組 key 格式不正確：每行一組 kid:key，各 32 位十六進位。`],
  [/^invalid content keys: no keys given/, 'content_keys', () => '請輸入至少一組 kid:key。'],
  [/^invalid content keys/, 'content_keys', () => '格式不正確：每行一組 kid:key，各 32 位十六進位。'],
  [/^content key already exists: KID (\S+)/, 'content_keys', m => `KID ${m[1]} 已經有 key，已存在的 KID 不能更改。`],
  [/^content keys can only be added/, 'content_keys', () => '只有 DASH 來源選擇「入庫時解密」的頻道才能補 key。'],
  [/^invalid channel configuration: key_mode and content_keys are fixed/, 'source_type',
    () => '入庫時解密的頻道不能改來源類型：加密設定和 key 在建立時就固定了。要換來源類型，請刪除頻道後重新建立。'],
  [/^invalid channel configuration/, null, () => '這個修改會讓頻道設定前後矛盾，沒有儲存。'],
  [/^an export is queued or running/, null, () => '這個頻道有匯出正在排隊或進行中；需要重啟的修改要等匯出結束才能儲存。'],
  [/^(channel )?id must match/, null, () => '頻道 ID 只能用英數字、- 和 _，最多 64 個字。'],
  [/^channel already exists/, null, () => '已經有相同 ID 的頻道。'],
  [/^channel not found/, null, () => '找不到這個頻道，可能已經被刪除。'],
];

/**
 * An action's failure, for a form band or the toast: { text, field, detail }.
 *
 * text is always Chinese and starts with what failed (lead), e.g.
 * 「重啟失敗：找不到這個頻道…」. field is the form control the error is about,
 * or null. detail is the server's own words when this page cannot translate
 * them, shown on a second, smaller line rather than run into the sentence,
 * so nothing is hidden and the main line stays readable.
 */
export function failureText(lead, err) {
  const msg = String((err && err.message) || '').trim();
  for (const [re, field, text] of API_ERRORS) {
    const m = msg.match(re);
    if (m) return { text: lead ? `${lead}：${text(m)}` : text(m), field, detail: '' };
  }
  return { text: lead ? `${lead}。` : '操作失敗。', field: null, detail: msg };
}

/**
 * Writes a failure into an element: the Chinese sentence, then the server's
 * untranslated words, if any, on a smaller second line. textContent only.
 */
export function fillError(el, text, detail = '') {
  el.textContent = text;
  if (!detail) return;
  const d = document.createElement('span');
  d.className = 'error-detail';
  d.textContent = `詳細資訊：${detail}`;
  el.append(d);
}
