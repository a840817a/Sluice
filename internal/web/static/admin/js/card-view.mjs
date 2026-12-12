// What a channel card shows, decided from one poll's config and status.
//
// Nothing here touches the DOM. cardView returns, per data-f ref of the card
// template, the values to write; cards.js applies them. A ref the view leaves
// out, or a property a ref leaves out, keeps whatever the card already shows.

import * as fmt from './format.mjs';

/** Public player URL for a channel. */
function playerURL(id) {
  return `/player/${encodeURIComponent(id)}`;
}

/** One decrypt warning as text: kind, where, message, and the KIDs it names. */
function describeDecryptWarning(w) {
  const where = w.adaptation_set ? ` (Period ${w.period || '—'}, AdaptationSet ${w.adaptation_set})` : '';
  const kids = w.kids && w.kids.length ? ` [${w.kids.join(', ')}]` : '';
  return `${w.kind}${where}: ${w.message}${kids}`;
}

/** Renders the origin's end-of-stream signal, or '' when it has not said. */
export function sourceLabel(src) {
  if (!src) return '';
  if (src.origin_type) return `來源 ${src.origin_type}`;
  if (src.poll_targets) {
    return `已結束 ${fmt.int(src.ended_targets || 0)}/${fmt.int(src.poll_targets)} 個播放清單`;
  }
  return '';
}

/** Whether the server accepts action for this channel now (status.actions). */
function canDo(status, action) {
  return (status.actions || []).includes(action);
}

/**
 * Whether a channel is running but unwell: its VOD build failed, or its
 * origin reports a source error. A channel that is not running is not
 * degraded.
 */
export function isDegraded(status) {
  const mode = status.mode || 'live';
  return !!(status.running && (mode === 'vod_failed' || status.progress?.source_error));
}

/**
 * The groups the channel list is laid out in, in the order they are shown.
 * The first two are both running: the page summary's 運行中 counts them
 * together, so the second is named for what sets it apart.
 */
const GROUPS = [
  { key: 'attention', label: '需要處理' },
  { key: 'healthy', label: '正常' },
  { key: 'stopped', label: '已停止' },
];

/** The group a channel's card sits in. */
function groupOf(status) {
  if (!status.running) return 'stopped';
  return isDegraded(status) ? 'attention' : 'healthy';
}

/**
 * The channel list as groups, in display order: [{ key, label, ids }]. What
 * needs someone comes first, so a problem is on screen without scrolling or
 * filtering, and stopped channels come last. Ids are sorted within a group; a
 * group with no channel is left out.
 */
export function groupChannels(data) {
  const ids = Object.keys(data).sort();
  return GROUPS
    .map(g => ({ ...g, ids: ids.filter(id => groupOf(data[id].status || {}) === g.key) }))
    .filter(g => g.ids.length > 0);
}

/**
 * The one action a channel's state calls for, or null when it is fine as it is.
 * Restart doubles as "start" on a stopped channel; a failed rebuild retries
 * with the same stopped ingest and recorded files; only a running VOD channel
 * has stored segments to export. Every action must be one the server offers.
 * `remedy` marks an action that puts the channel right, which the card shows
 * solid; an export is a choice, and looks like any other button.
 */
function primaryAction(status, degraded) {
  if (!status.running) return canDo(status, 'restart') ? { action: 'restart', label: '啟動', remedy: true } : null;
  if (status.mode === 'vod_failed' && canDo(status, 'transition_to_vod')) return { action: 'vod', label: '重試 VOD', remedy: true };
  if (degraded && canDo(status, 'restart')) return { action: 'restart', label: '重啟', remedy: true };
  if (canDo(status, 'export')) return { action: 'export', label: '匯出', remedy: false };
  return null;
}

/**
 * The card for one channel: { refs, root }.
 *
 * refs maps a data-f name to what to write there: text, hidden, attrs (a null
 * value removes the attribute), variant (the variable class beside fixed
 * ones) and cls (the whole class name). root holds the card element's filter,
 * group and search keys and its state classes.
 *
 * exports is the channel's Exports, newest first, or undefined when the poll
 * brought no news of them (the fetch failed); the Exports box and its count are
 * then left as they are. The rows are filled in by cards.js.
 */
export function cardView(id, cfg, status, exports) {
  const refs = {};
  const set = (name, props) => {
    const prev = refs[name] || {};
    refs[name] = { ...prev, ...props, ...(props.attrs ? { attrs: { ...prev.attrs, ...props.attrs } } : {}) };
  };

  set('title', { text: cfg.title || id });
  // The line is too narrow for a whole URL: it shows the two parts that tell
  // sources apart, and the tooltip has the rest.
  const source = fmt.splitURL(cfg.source_url);
  set('url', { attrs: { title: cfg.source_url || '' } });
  set('urlHead', { text: source.head });
  set('urlTail', { text: source.tail });
  set('id', { text: id });

  set('sourceBadge', { variant: { fixed: 'tag src', cls: fmt.sourceClass(cfg.source_type) }, text: fmt.sourceLabel(cfg.source_type) });

  const mode = status.mode || 'live';
  const degraded = isDegraded(status);

  // One tag carries the whole state: a channel that is not running has no
  // mode worth showing, and a degraded one is still running, so the warning replaces the
  // mode rather than sitting beside it.
  let tagClass, tagText;
  if (!status.running) {
    // The operator's stop and a start that failed look alike on the list, but
    // only the first is something the operator did.
    tagClass = 'stopped'; tagText = fmt.modeLabel(status.stopped ? 'stopped' : 'not_running');
  } else if (degraded && mode !== 'vod_failed') {
    tagClass = 'degraded'; tagText = fmt.modeLabel('degraded');
  } else {
    tagClass = fmt.modeClass(mode); tagText = fmt.modeLabel(mode);
  }
  set('modeBadge', { variant: { fixed: 'tag', cls: tagClass }, text: tagText });

  // The green pulse says "healthy and live", so a degraded channel loses it.
  set('liveDot', { hidden: !(status.running && mode === 'live' && !degraded) });

  set('playLink', { attrs: { href: playerURL(id) } });

  // Play and edit are always on the card; the state may add one headline
  // action, and everything else lives in the "more" menu.
  const primary = primaryAction(status, degraded);
  // Stop is a card button of its own, not the headline: a running channel is
  // usually fine, and stopping it is an act, not a remedy.
  set('stopBtn', { hidden: !canDo(status, 'stop') });
  set('primaryBtn', { hidden: !primary, variant: { fixed: 'btn', cls: primary && primary.remedy ? 'btn-main' : '' } });
  if (primary) set('primaryBtn', { attrs: { 'data-action': primary.action }, text: primary.label });
  const inMenu = action => action !== (primary && primary.action);
  const showRestart = status.running && canDo(status, 'restart') && inMenu('restart');
  const showVod = canDo(status, 'transition_to_vod') && inMenu('vod');
  const showRestore = canDo(status, 'restore_to_live');
  // Export is a VOD channel's headline, unless a source error makes restart
  // the headline instead; then it must still be reachable here.
  const showExport = canDo(status, 'export') && inMenu('export');
  set('menuRestart', { hidden: !showRestart });
  set('menuVod', { hidden: !showVod });
  set('menuRestore', { hidden: !showRestore });
  set('menuExport', { hidden: !showExport });
  set('menuSep', { hidden: !(showRestart || showVod || showRestore || showExport) });

  // Keys can be added to a DASH channel that decrypts; the list shows KIDs only.
  const kids = cfg.content_key_ids || [];
  set('keysBox', { hidden: !canDo(status, 'add_keys') });
  set('keysSummary', { text: `Content keys（${kids.length}）` });
  set('keyIds', { text: kids.join('\n') });

  progressView(set, status);
  exportProgressView(set, status.export);
  diskUsageView(set, status.disk);
  set('historyLine', { text: status.history ? fmt.historyText(status.history) : '' });
  historyTrimView(set, status.history);
  ingestHoldView(set, status.ingest_hold);

  const tracks = status.tracks || [];
  set('tracksBox', { hidden: tracks.length === 0 });
  set('tracksSummary', { text: `每軌明細（${tracks.length}）` });

  if (exports) {
    set('exportsBox', { hidden: exports.length === 0 });
    set('exportsSummary', { text: `匯出檔案（${exports.length}）` });
  }

  return {
    refs,
    // Filter and search keys, read by main.js without re-parsing the payload.
    root: {
      mode: !status.running ? 'stopped' : mode,
      degraded: degraded ? '1' : '',
      group: groupOf(status),
      search: `${cfg.title || ''} ${cfg.source_url || ''} ${id}`.toLowerCase(),
      classes: { degraded, stopped: !status.running },
    },
  };
}

/**
 * One track of the per-track table: { refs } over the track row template.
 * detail says what the track is, in one line: its type, its spec and its
 * language or name, leaving out what the manifest did not give.
 */
export function trackRowView(t) {
  const spec = fmt.trackSpec(t);
  return {
    refs: {
      repId: { text: t.rep_id },
      detail: { text: [fmt.mediaLabel(t.media_type), spec === '—' ? '' : spec, t.language || t.name].filter(Boolean).join(' · ') },
      published: { text: fmt.int(t.published) },
      committed: { text: fmt.int(t.committed) },
      expired: { text: fmt.int(t.expired) },
      maxSegNo: { text: fmt.int(t.max_seg_no) },
    },
  };
}

/**
 * The progress block for one channel.
 *
 * The mode decides the shape, and the important case is `live`: it gets a
 * cumulative count and no bar at all. A live stream has no total, and the bug
 * this replaces came from inventing a denominator for it — so the fix is to stop
 * dividing rather than to divide more carefully.
 */
function progressView(set, status) {
  const p = status.progress;
  const mode = status.mode || 'live';

  // A VOD completes even when a restart-safety step fails; say what a restart
  // may lose rather than hiding it behind a finished progress line. A failed
  // attempt keeps its warnings too, since they may explain the failure.
  const vodWarnings = status.running ? status.vod_warnings || [] : [];
  set('vodWarning', { hidden: vodWarnings.length === 0 });
  if (vodWarnings.length) {
    const lead = mode === 'vod_failed'
      ? 'VOD 建立失敗，過程中的問題'
      : 'VOD 已完成，但重啟後可能缺少部分資料';
    set('vodWarning', { text: `${lead}：${vodWarnings.join('；')}` });
  }

  // A DASH decrypt channel says what it keeps encrypted, and why it is not
  // served as HLS, in every mode.
  const decryptWarnings = status.running ? status.decrypt_warnings || [] : [];
  set('decryptWarning', { hidden: decryptWarnings.length === 0 });
  if (decryptWarnings.length) {
    set('decryptWarning', { text: `解密警告：${decryptWarnings.map(describeDecryptWarning).join('；')}` });
  }

  const live = mode === 'live' && status.running && !!p;
  set('liveStats', { hidden: !live });
  set('progPrimary', { hidden: live });

  if (!status.running || !p) {
    set('progMain', { cls: 'prog-idle', text: '—' });
    set('progUnit', { text: '' });
    set('progBar', { hidden: true });
    ['metaRate', 'metaEta', 'metaQueue', 'metaUptime', 'metaSource', 'metaExtra']
      .forEach(k => set(k, { text: '' }));
    return;
  }

  const stored = p.segments_stored || 0;
  const total = p.total_segments || 0;
  const hasTotal = !!p.total_known && total > 0 && !p.total_capped;

  set('progMain', {
    cls: mode === 'vod' ? 'prog-done' : mode === 'transitioning' || mode === 'vod_failed' ? 'prog-text' : '',
  });

  if (mode === 'static_ingesting' && p.total_known && total > 0) {
    // A capped total is a floor, so it is shown with a ≥ and drives no bar.
    if (p.total_capped) {
      set('progMain', { text: `${fmt.int(stored)} / ≥${fmt.int(total)}` });
      set('progUnit', { text: '段（來源數量過大，總數為下限）' });
      set('progBar', { hidden: true });
    } else {
      set('progMain', { text: `${fmt.int(stored)} / ${fmt.int(total)}` });
      set('progUnit', { text: `段（${fmt.pct(stored, total)}%）` });
      set('progBar', {
        hidden: false,
        attrs: { max: String(total), value: String(Math.min(stored, total)) },
        variant: { fixed: 'prog-bar', cls: stored >= total ? 'done' : '' },
      });
    }
  } else if (mode === 'vod_failed') {
    set('progMain', { text: 'VOD 建立失敗，可重試' });
    set('progUnit', { text: '' });
    set('progBar', { hidden: true });
  } else if (mode === 'transitioning') {
    set('progMain', { text: '正在完成 VOD…' });
    set('progUnit', { text: '' });
    // Completion includes draining downloads and rebuilding the index; there
    // is no reliable percentage for the whole operation.
    set('progBar', { hidden: false, attrs: { value: null }, variant: { fixed: 'prog-bar', cls: '' } });
  } else if (mode === 'vod') {
    set('progMain', { text: `完成 · ${fmt.int(stored)}` });
    set('progUnit', {
      text: hasTotal && total !== stored
        ? `/ ${fmt.int(total)} 段`
        : '段',
    });
    set('progBar', { hidden: true });
  } else if (!live) {
    // An ingest whose total is not known yet: a cumulative count, no bar.
    set('progMain', { text: `已處理 ${fmt.int(stored)}` });
    set('progUnit', { text: `段 · ${fmt.bytes(p.bytes_stored || 0)}` });
    set('progBar', { hidden: true });
  } else {
    // live: no denominator and no bar. The rate leads, because a cumulative
    // count only ever grows and says nothing about whether the channel is well.
    stat(set, 'statRate', 'statRateU', fmt.segRate(p.segments_per_sec));
    stat(set, 'statBw', 'statBwU', fmt.byteRate(p.bytes_per_sec));
    set('statSegs', { text: fmt.int(stored) });
    stat(set, 'statBytes', 'statBytesU', fmt.bytes(p.bytes_stored || 0));
    set('progBar', { hidden: true });
  }

  // ── secondary line ──
  // A live card shows the rate in its stats, so the line leaves it out.
  const rate = live ? '' : fmt.segRate(p.segments_per_sec);
  const bps = fmt.byteRate(p.bytes_per_sec);
  set('metaRate', { text: rate ? (bps ? `${rate}（${bps}）` : rate) : '' });

  set('metaEta', { text: p.eta_seconds != null ? `剩餘約 ${fmt.duration(p.eta_seconds)}` : '' });

  set('metaQueue', { text: p.queue_depth ? `佇列 ${fmt.int(p.queue_depth)}` : '' });

  const up = fmt.since(p.started_at);
  set('metaUptime', { text: up ? `已運行 ${up}` : '' });

  // Why the channel has or has not settled into VOD: the origin's own
  // end-of-stream signal. A single playlist that never reaches ENDLIST holds
  // the whole channel in live, and this line is what names it.
  set('metaSource', { text: sourceLabel(status.source_status) });

  // Only surface failures and drops when there are some: a permanent "0 失敗"
  // is noise that trains the eye to skip the line where it matters.
  const extra = [];
  if (p.segments_dropped) extra.push(`已放棄 ${fmt.int(p.segments_dropped)} 段`);
  if (p.segments_failed) extra.push(`失敗 ${fmt.int(p.segments_failed)} 次`);
  set('metaExtra', { text: extra.join(' · ') });

  // ── errors ──
  const srcErr = p.source_error;
  set('sourceError', { hidden: !srcErr });
  if (srcErr) {
    set('sourceError', { text: `來源異常（${srcErr.stage}）：${srcErr.message}` });
  }

  const segErr = p.last_segment_error;
  set('segError', { hidden: !segErr });
  if (segErr) {
    const where = segErr.rep_id ? ` ${segErr.rep_id}#${segErr.seg_no}` : '';
    set('segError', { text: `最後一次分段錯誤（${segErr.stage}${where}）：${segErr.message}` });
  }
}

/**
 * A formatted quantity such as "1.3 MiB/秒" as a figure and a smaller unit. An
 * idle rate formats as '' and shows as a dash.
 */
function stat(set, numRef, unitRef, formatted) {
  const at = formatted.lastIndexOf(' ');
  set(numRef, { text: formatted ? formatted.slice(0, at) : '—' });
  set(unitRef, { text: formatted ? formatted.slice(at + 1) : '' });
}

/**
 * The newest Export of the channel, in any state, as one line and a bar. The
 * bar is determinate only while a running Export reports a total; its list of
 * files and their buttons are the card's Exports box, drawn by cards.js.
 */
function exportProgressView(set, job) {
  set('exportBox', { hidden: !job });
  if (!job) return;
  set('exportLine', { text: fmt.exportLine(job) });
  const running = job.state === 'running';
  set('exportBar', { hidden: !running });
  if (!running) return;
  const pc = fmt.exportPercent(job);
  if (pc == null) {
    set('exportBar', { attrs: { value: null } });
  } else {
    set('exportBar', { attrs: { max: '100', value: String(pc) } });
  }
}

/**
 * What a limited channel has deleted since it started, and, when it is over
 * its limit, that the live window keeps it there. Other modes, and a limited
 * channel that has deleted nothing, show neither.
 */
function historyTrimView(set, history) {
  const limited = !!history && history.mode === 'limited';
  const files = limited ? Number(history.trimmed_files) || 0 : 0;
  set('historyTrimmed', {
    hidden: files <= 0,
    text: files > 0 ? `已刪除 ${fmt.int(files)} 個舊片段（${fmt.bytes(history.trimmed_bytes)}）` : '',
  });
  const over = limited && !!history.over_limit;
  set('historyOver', { hidden: !over, text: over ? '容量超過上限，直播視窗內的片段不會刪除' : '' });
}

/** Why a channel's ingest is held, by the reason the status gives. */
const HOLD_REASON = { low_disk_space: '磁碟空間不足' };

/**
 * A held ingest is the gateway's doing, not a fault of the channel: the card
 * says so in the warning box and keeps its mode badge and its group. A reason
 * this page has no words for still reads as held.
 */
function ingestHoldView(set, hold) {
  set('ingestHold', { hidden: !hold });
  if (!hold) return;
  const reason = HOLD_REASON[hold.reason];
  const when = fmt.shortTime(hold.since);
  set('ingestHold', { text: `擷取暫停${reason ? `：${reason}` : ''}${when ? `（自 ${when} 起）` : ''}` });
}

/**
 * What the channel's directory holds on disk, its Exports apart. Unlike 已存
 * (bytes written since the channel last started) it counts what is there now,
 * and it is absent from the status until the first measurement has finished:
 * that says 計算中, never 0.
 */
function diskUsageView(set, disk) {
  set('diskMeasuring', { hidden: !!disk });
  set('diskFigures', { hidden: !disk });
  if (!disk) return;
  set('diskData', { text: fmt.bytes(disk.data_bytes) });
  set('diskExport', { text: fmt.bytes(disk.export_bytes) });
}

/**
 * Aggregates one poll response for the page summary and filter counts.
 * Pure: reads the payload only, so main.js can render it however it likes.
 */
export function summarize(data) {
  const s = {
    total: 0, running: 0, degraded: 0,
    live: 0, ingesting: 0, vod: 0, transition: 0, stopped: 0,
    bytesPerSec: 0, bytes: 0,
  };
  Object.keys(data).forEach(id => {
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
    if (isDegraded(st)) s.degraded++;
    s.bytesPerSec += Number(p.bytes_per_sec) || 0;
    s.bytes += Number(p.bytes_stored) || 0;
  });
  return s;
}
