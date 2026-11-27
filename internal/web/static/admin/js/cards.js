// Channel card rendering.
//
// The list is reconciled, not rebuilt. The previous implementation reassigned
// innerHTML on the whole table every tick, which threw away hover, focus, text
// selection and scroll position, and — at a 2-second poll — would make the page
// unusable. Here each channel owns a persistent element, and a tick only writes
// the individual text nodes whose values actually changed.
//
// Nothing in this file ever assigns innerHTML or interpolates server data into
// markup. Channel titles and URLs are operator-supplied strings that reach this
// page unescaped, so they are written exclusively via textContent.

import * as fmt from './format.mjs';
import { playerURL } from './api.js';

/** id → { root, refs, trackRows } for every card currently in the DOM. */
const cards = new Map();

/** id → config, as of the last poll. The edit modal reads from here rather than
 *  from a serialised copy stashed in the DOM. */
const configs = new Map();

/** id → the fields an edit would restart the channel to apply, as of the last
 *  poll (the server's restart_fields; none while the channel is stopped). */
const restartFields = new Map();

/** Returns the last-seen config for a channel, or null. */
export function configFor(id) {
  return configs.get(id) || null;
}

/** Returns the fields an edit of a channel would restart it to apply. */
export function restartFieldsFor(id) {
  return restartFields.get(id) || [];
}

// ── patch helpers ───────────────────────────────────────────────────────────

export function patchText(el, value) {
  if (!el) return;
  const s = value == null ? '' : String(value);
  if (el.textContent !== s) el.textContent = s;
}

function patchAttr(el, name, value) {
  if (!el) return;
  const s = value == null ? '' : String(value);
  if (el.getAttribute(name) !== s) el.setAttribute(name, s);
}

export function patchHidden(el, hidden) {
  if (!el) return;
  if (el.hidden !== hidden) el.hidden = hidden;
}

/** Replaces the variable part of an element's class list, keeping fixed classes. */
function patchVariantClass(el, fixed, variant) {
  if (!el) return;
  const next = variant ? `${fixed} ${variant}` : fixed;
  if (el.className !== next) el.className = next;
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

/** Collects every [data-f] descendant into a lookup, done once per cloned node. */
function collectRefs(root) {
  const refs = {};
  root.querySelectorAll('[data-f]').forEach(el => {
    refs[el.dataset.f] = el;
  });
  return refs;
}

// ── progress rendering ──────────────────────────────────────────────────────

/** One decrypt warning as text: kind, where, message, and the KIDs it names. */
function describeDecryptWarning(w) {
  const where = w.adaptation_set ? ` (Period ${w.period || '—'}, AdaptationSet ${w.adaptation_set})` : '';
  const kids = w.kids && w.kids.length ? ` [${w.kids.join(', ')}]` : '';
  return `${w.kind}${where}: ${w.message}${kids}`;
}

/**
 * Fills the progress block for one channel.
 *
 * The mode decides the shape, and the important case is `live`: it gets a
 * cumulative count and no bar at all. A live stream has no total, and the bug
 * this replaces came from inventing a denominator for it — so the fix is to stop
 * dividing rather than to divide more carefully.
 */
function renderProgress(refs, status) {
  const p = status.progress;
  const mode = status.mode || 'live';

  // A VOD completes even when a restart-safety step fails; say what a restart
  // may lose rather than hiding it behind a finished progress line. A failed
  // attempt keeps its warnings too, since they may explain the failure.
  const vodWarnings = status.running ? status.vod_warnings || [] : [];
  patchHidden(refs.vodWarning, vodWarnings.length === 0);
  if (vodWarnings.length) {
    const lead = mode === 'vod_failed'
      ? 'VOD 建立失敗，過程中的問題'
      : 'VOD 已完成，但重啟後可能缺少部分資料';
    patchText(refs.vodWarning, `${lead}：${vodWarnings.join('；')}`);
  }

  // A DASH decrypt channel says what it keeps encrypted, and why it is not
  // served as HLS, in every mode.
  const decryptWarnings = status.running ? status.decrypt_warnings || [] : [];
  patchHidden(refs.decryptWarning, decryptWarnings.length === 0);
  if (decryptWarnings.length) {
    patchText(refs.decryptWarning, `解密警告：${decryptWarnings.map(describeDecryptWarning).join('；')}`);
  }

  const live = mode === 'live' && status.running && !!p;
  patchHidden(refs.liveStats, !live);
  patchHidden(refs.progPrimary, live);

  if (!status.running || !p) {
    refs.progMain.className = 'prog-idle';
    patchText(refs.progMain, '—');
    patchText(refs.progUnit, '');
    patchHidden(refs.progBar, true);
    ['metaRate', 'metaEta', 'metaQueue', 'metaUptime', 'metaSource', 'metaExtra']
      .forEach(k => patchText(refs[k], ''));
    return;
  }

  const stored = p.segments_stored || 0;
  const total = p.total_segments || 0;
  const hasTotal = !!p.total_known && total > 0 && !p.total_capped;

  refs.progMain.classList.toggle('prog-done', mode === 'vod');
  refs.progMain.classList.toggle('prog-idle', false);
  refs.progMain.classList.toggle('prog-text', mode === 'transitioning' || mode === 'vod_failed');

  if (mode === 'static_ingesting' && p.total_known && total > 0) {
    // A capped total is a floor, so it is shown with a ≥ and drives no bar.
    if (p.total_capped) {
      patchText(refs.progMain, `${fmt.int(stored)} / ≥${fmt.int(total)}`);
      patchText(refs.progUnit, '段（上游數量過大，總數為下限）');
      patchHidden(refs.progBar, true);
    } else {
      patchText(refs.progMain, `${fmt.int(stored)} / ${fmt.int(total)}`);
      patchText(refs.progUnit, `段（${fmt.pct(stored, total)}%）`);
      patchHidden(refs.progBar, false);
      patchAttr(refs.progBar, 'max', total);
      patchAttr(refs.progBar, 'value', Math.min(stored, total));
      refs.progBar.classList.toggle('done', stored >= total);
    }
  } else if (mode === 'vod_failed') {
    patchText(refs.progMain, 'VOD 建立失敗，可重試');
    patchText(refs.progUnit, '');
    patchHidden(refs.progBar, true);
  } else if (mode === 'transitioning') {
    patchText(refs.progMain, '正在完成 VOD…');
    patchText(refs.progUnit, '');
    // Completion includes draining downloads and rebuilding the index; there
    // is no reliable percentage for the whole operation.
    patchHidden(refs.progBar, false);
    refs.progBar.removeAttribute('value');
    refs.progBar.classList.remove('done');
  } else if (mode === 'vod') {
    patchText(refs.progMain, `完成 · ${fmt.int(stored)}`);
    patchText(refs.progUnit, hasTotal && total !== stored
      ? `/ ${fmt.int(total)} 段`
      : '段');
    patchHidden(refs.progBar, true);
  } else if (!live) {
    // An ingest whose total is not known yet: a cumulative count, no bar.
    patchText(refs.progMain, `已處理 ${fmt.int(stored)}`);
    patchText(refs.progUnit, `段 · ${fmt.bytes(p.bytes_stored || 0)}`);
    patchHidden(refs.progBar, true);
  } else {
    // live: no denominator and no bar. The rate leads, because a cumulative
    // count only ever grows and says nothing about whether the channel is well.
    patchStat(refs.statRate, refs.statRateU, fmt.segRate(p.segments_per_sec));
    patchStat(refs.statBw, refs.statBwU, fmt.byteRate(p.bytes_per_sec));
    patchText(refs.statSegs, fmt.int(stored));
    patchStat(refs.statBytes, refs.statBytesU, fmt.bytes(p.bytes_stored || 0));
    patchHidden(refs.progBar, true);
  }

  // ── secondary line ──
  // A live card shows the rate in its stats, so the line leaves it out.
  const rate = live ? '' : fmt.segRate(p.segments_per_sec);
  const bps = fmt.byteRate(p.bytes_per_sec);
  patchText(refs.metaRate, rate ? (bps ? `${rate}（${bps}）` : rate) : '');

  patchText(refs.metaEta,
    p.eta_seconds != null ? `剩餘約 ${fmt.duration(p.eta_seconds)}` : '');

  patchText(refs.metaQueue, p.queue_depth ? `佇列 ${fmt.int(p.queue_depth)}` : '');

  const up = fmt.since(p.started_at);
  patchText(refs.metaUptime, up ? `已運行 ${up}` : '');

  // Why the channel has or has not settled into VOD: the origin's own
  // end-of-stream signal. A single playlist that never reaches ENDLIST holds
  // the whole channel in live, and this line is what names it.
  patchText(refs.metaSource, sourceLabel(status.source_status));

  // Only surface failures and drops when there are some: a permanent "0 失敗"
  // is noise that trains the eye to skip the line where it matters.
  const extra = [];
  if (p.segments_dropped) extra.push(`已放棄 ${fmt.int(p.segments_dropped)} 段`);
  if (p.segments_failed) extra.push(`失敗 ${fmt.int(p.segments_failed)} 次`);
  patchText(refs.metaExtra, extra.join(' · '));

  // ── errors ──
  const srcErr = p.source_error;
  patchHidden(refs.sourceError, !srcErr);
  if (srcErr) {
    patchText(refs.sourceError,
      `上游異常（${srcErr.stage}）：${srcErr.message}`);
  }

  const segErr = p.last_segment_error;
  patchHidden(refs.segError, !segErr);
  if (segErr) {
    const where = segErr.rep_id ? ` ${segErr.rep_id}#${segErr.seg_no}` : '';
    patchText(refs.segError,
      `最後一次分段錯誤（${segErr.stage}${where}）：${segErr.message}`);
  }
}

/**
 * Writes a formatted quantity such as "1.3 MiB/秒" as a figure and a smaller
 * unit. An idle rate formats as '' and shows as a dash.
 */
function patchStat(numEl, unitEl, formatted) {
  const at = formatted.lastIndexOf(' ');
  patchText(numEl, formatted ? formatted.slice(0, at) : '—');
  patchText(unitEl, formatted ? formatted.slice(at + 1) : '');
}

/** Renders the origin's end-of-stream signal, or '' when it has not said. */
function sourceLabel(src) {
  if (!src) return '';
  if (src.upstream_type) return `上游 ${src.upstream_type}`;
  if (src.poll_targets) {
    return `已結束 ${fmt.int(src.ended_targets || 0)}/${fmt.int(src.poll_targets)} 個播放清單`;
  }
  return '';
}

/**
 * The newest Export of the channel, in any state, as one line and a bar. The
 * bar is determinate only while a running Export reports a total; its list of
 * files and their buttons live in exports.js.
 */
function renderExportProgress(refs, job) {
  patchHidden(refs.exportBox, !job);
  if (!job) return;
  patchText(refs.exportLine, fmt.exportLine(job));
  const running = job.state === 'running';
  patchHidden(refs.exportBar, !running);
  if (!running) return;
  const pc = fmt.exportPercent(job);
  if (pc == null) {
    refs.exportBar.removeAttribute('value');
  } else {
    patchAttr(refs.exportBar, 'max', 100);
    patchAttr(refs.exportBar, 'value', pc);
  }
}

// ── track rows ──────────────────────────────────────────────────────────────

const trackRowTpl = () => document.getElementById('trackRowTpl');

/**
 * Reconciles the per-track table for one card, keyed on the track's identity.
 * The server sorts tracks stably, so rows keep their positions across polls.
 */
function renderTracks(card, tracks) {
  const list = tracks || [];
  patchHidden(card.refs.tracksBox, list.length === 0);
  if (!list.length) {
    card.trackRows.forEach(row => row.root.remove());
    card.trackRows.clear();
    return;
  }

  patchText(card.refs.tracksSummary, `每軌明細（${list.length}）`);

  const seen = new Set();
  list.forEach(t => {
    const key = `${t.period_id}/${t.as_id}/${t.rep_id}`;
    seen.add(key);

    let row = card.trackRows.get(key);
    if (!row) {
      const frag = trackRowTpl().content.cloneNode(true);
      const root = frag.querySelector('tr');
      row = { root, refs: collectRefs(root) };
      card.trackRows.set(key, row);
      card.refs.tracksBody.appendChild(root);
    }

    patchText(row.refs.repId, t.rep_id);
    patchText(row.refs.mediaType, fmt.mediaLabel(t.media_type));
    patchText(row.refs.spec, fmt.trackSpec(t));
    patchText(row.refs.language, t.language || t.name || '—');
    patchText(row.refs.published, fmt.int(t.published));
    patchText(row.refs.committed, fmt.int(t.committed));
    patchText(row.refs.expired, fmt.int(t.expired));
    patchText(row.refs.maxSegNo, fmt.int(t.max_seg_no));
  });

  card.trackRows.forEach((row, key) => {
    if (!seen.has(key)) {
      row.root.remove();
      card.trackRows.delete(key);
    }
  });
}

// ── card rendering ──────────────────────────────────────────────────────────

/** Whether the server accepts action for this channel now (status.actions). */
function canDo(status, action) {
  return (status.actions || []).includes(action);
}

/**
 * The one action a channel's state calls for, or null when it is fine as it is.
 * Restart doubles as "start" on a stopped channel; a failed rebuild retries
 * with the same stopped ingest and recorded files; only a running VOD channel
 * has stored segments to export. Every action must be one the server offers.
 */
function primaryAction(status, degraded) {
  if (!status.running) return canDo(status, 'restart') ? { action: 'restart', label: '啟動' } : null;
  if (status.mode === 'vod_failed' && canDo(status, 'transition_to_vod')) return { action: 'vod', label: '重試 VOD' };
  if (degraded && canDo(status, 'restart')) return { action: 'restart', label: '重啟' };
  if (canDo(status, 'export')) return { action: 'export', label: '匯出' };
  return null;
}

function renderCard(card, id, cfg, status) {
  const refs = card.refs;

  patchText(refs.title, cfg.title || id);
  patchText(refs.url, cfg.source_url || '');
  patchAttr(refs.url, 'title', cfg.source_url || '');
  patchText(refs.id, id);

  patchVariantClass(refs.sourceBadge, 'tag src', fmt.sourceClass(cfg.source_type));
  patchText(refs.sourceBadge, fmt.sourceLabel(cfg.source_type));

  const mode = status.mode || 'live';
  const degraded = !!(status.running && (mode === 'vod_failed' || status.progress?.source_error));

  // One tag carries the whole state: a stopped channel has no mode worth
  // showing, and a degraded one is still running, so the warning replaces the
  // mode rather than sitting beside it.
  let tagClass, tagText;
  if (!status.running) {
    tagClass = 'stopped'; tagText = fmt.modeLabel('stopped');
  } else if (degraded && mode !== 'vod_failed') {
    tagClass = 'degraded'; tagText = fmt.modeLabel('degraded');
  } else {
    tagClass = fmt.modeClass(mode); tagText = fmt.modeLabel(mode);
  }
  patchVariantClass(refs.modeBadge, 'tag', tagClass);
  patchText(refs.modeBadge, tagText);

  // The green pulse says "healthy and live", so a degraded channel loses it.
  patchHidden(refs.liveDot, !(status.running && mode === 'live' && !degraded));

  // Filter and search keys, read by main.js without re-parsing the payload.
  const root = card.root;
  const state = !status.running ? 'stopped' : mode;
  if (root.dataset.mode !== state) root.dataset.mode = state;
  const deg = degraded ? '1' : '';
  if (root.dataset.degraded !== deg) root.dataset.degraded = deg;
  const key = `${cfg.title || ''} ${cfg.source_url || ''} ${id}`.toLowerCase();
  if (root.dataset.search !== key) root.dataset.search = key;
  root.classList.toggle('degraded', degraded);
  root.classList.toggle('stopped', !status.running);

  patchAttr(refs.playLink, 'href', playerURL(id));

  // Play and edit are always on the card; the state may add one headline
  // action, and everything else lives in the "more" menu.
  const primary = primaryAction(status, degraded);
  patchHidden(refs.primaryBtn, !primary);
  if (primary) {
    patchAttr(refs.primaryBtn, 'data-action', primary.action);
    patchText(refs.primaryBtn, primary.label);
  }
  const inMenu = action => action !== (primary && primary.action);
  const showRestart = status.running && canDo(status, 'restart') && inMenu('restart');
  const showVod = canDo(status, 'transition_to_vod') && inMenu('vod');
  const showRestore = canDo(status, 'restore_to_live');
  // Export is a VOD channel's headline, unless a source error makes restart
  // the headline instead; then it must still be reachable here.
  const showExport = canDo(status, 'export') && inMenu('export');
  patchHidden(refs.menuRestart, !showRestart);
  patchHidden(refs.menuVod, !showVod);
  patchHidden(refs.menuRestore, !showRestore);
  patchHidden(refs.menuExport, !showExport);
  patchHidden(refs.menuSep, !(showRestart || showVod || showRestore || showExport));

  // Keys can be added to a DASH channel that decrypts; the list shows KIDs only.
  const kids = cfg.content_key_ids || [];
  patchHidden(refs.keysBox, !canDo(status, 'add_keys'));
  patchText(refs.keysSummary, `Content keys（${kids.length}）`);
  patchText(refs.keyIds, kids.join('\n'));

  renderProgress(refs, status);
  renderExportProgress(refs, status.export);
  renderTracks(card, status.tracks);
}

/**
 * Aggregates one poll response for the summary tiles and filter counts.
 * Pure: reads the payload only, so main.js can render it however it likes.
 */
export function summarize(data) {
  const s = {
    total: 0, running: 0, degraded: 0, degradedNames: [],
    live: 0, ingesting: 0, vod: 0, transition: 0, stopped: 0,
    bytesPerSec: 0, segments: 0, bytes: 0,
  };
  Object.keys(data).forEach(id => {
    const cfg = data[id].config || {};
    const st = data[id].status || {};
    const p = st.progress || {};
    s.total++;
    if (!st.running) { s.stopped++; return; }
    s.running++;
    const mode = st.mode || 'live';
    if (mode === 'live') s.live++;
    else if (mode === 'static_ingesting') s.ingesting++;
    else if (mode === 'vod') s.vod++;
    else if (mode === 'transitioning') s.transition++;
    if (p.source_error || mode === 'vod_failed') {
      s.degraded++;
      s.degradedNames.push(cfg.title || id);
    }
    s.bytesPerSec += Number(p.bytes_per_sec) || 0;
    s.segments += Number(p.segments_stored) || 0;
    s.bytes += Number(p.bytes_stored) || 0;
  });
  return s;
}

/**
 * Renders the whole channel list from one poll response.
 *
 * @param {HTMLElement} container the #channelList element
 * @param {Object} data the /admin/api/channels payload: id → {config, status}
 */
export function renderCards(container, data) {
  const ids = Object.keys(data).sort();

  configs.clear();
  restartFields.clear();
  ids.forEach(id => {
    configs.set(id, data[id].config || {});
    restartFields.set(id, data[id].restart_fields || []);
  });

  if (!ids.length) {
    cards.forEach(card => card.root.remove());
    cards.clear();
    container.textContent = '';
    // Still .empty, so the first render with channels removes it.
    const box = document.createElement('div');
    box.className = 'empty empty-state';
    const p = document.createElement('p');
    p.textContent = '還沒有頻道。新增一個 DASH 或 HLS 來源，gateway 就會開始擷取。';
    const add = document.createElement('button');
    add.type = 'button';
    add.className = 'btn btn-primary btn-lg';
    add.dataset.openAdd = '';
    add.textContent = '新增頻道';
    box.append(p, add);
    container.appendChild(box);
    return;
  }

  // Drop the placeholder/empty paragraph once there is something to show.
  container.querySelectorAll('.empty').forEach(el => el.remove());

  const tpl = document.getElementById('channelCardTpl');

  ids.forEach(id => {
    let card = cards.get(id);
    if (!card) {
      const frag = tpl.content.cloneNode(true);
      const root = frag.querySelector('.ch-card');
      root.dataset.channelId = id;
      card = { root, refs: collectRefs(root), trackRows: new Map() };
      cards.set(id, card);
      container.appendChild(root);
    }
    renderCard(card, id, data[id].config || {}, data[id].status || {});
  });

  // Remove cards for channels that are gone.
  cards.forEach((card, id) => {
    if (!(id in data)) {
      card.root.remove();
      cards.delete(id);
    }
  });

  // Re-assert order only when it actually changed. Appending an element that is
  // already in the DOM moves it rather than recreating it, so this keeps focus
  // and selection intact even when it does run.
  const domOrder = Array.from(container.children)
    .filter(el => el.dataset && el.dataset.channelId)
    .map(el => el.dataset.channelId);
  if (domOrder.join('\0') !== ids.join('\0')) {
    ids.forEach(id => container.appendChild(cards.get(id).root));
  }
}
