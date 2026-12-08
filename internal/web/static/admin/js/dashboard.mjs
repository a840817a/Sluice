// What the dashboard decides: when to poll and what a failure means, which
// cards a filter shows, and what the page summary says. Nothing here touches
// the DOM, except markFilter; main.js supplies the fetch and applies what these
// return.

import * as fmt from './format.mjs';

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

/** Retry delay after n consecutive failures: 5s, 10s, then 15s forever. */
export function retryDelay(n) {
  return Math.min(POLL_ERROR_INTERVAL * 2 ** (n - 1), POLL_ERROR_MAX);
}

/** Why a poll failed, in a few words: the cause, without what happens next. */
function pollReason(err, timedOut) {
  if (timedOut) return '取得頻道狀態逾時';
  if (err instanceof TypeError) return '無法連線到 gateway（可能正在重啟或已停止）';
  if (err.status === 401) return fmt.SESSION_ENDED_TEXT;
  // A proxy in front of the gateway answers with a bare status and no JSON
  // body, which api.js reports as just "HTTP 502".
  if (/^HTTP \d+$/.test(err.message)) return `gateway 回應異常（${err.message}）`;
  return `無法取得頻道狀態：${err.message}`;
}

/**
 * Turns a failed poll into something an operator can act on. A dropped
 * connection surfaces as the browser's bare "Failed to fetch", which says
 * nothing about which end is at fault.
 */
export function pollErrorText(err, timedOut) {
  const reason = pollReason(err, timedOut);
  return err && err.status === 401 ? reason : `${reason}，將持續重試…`;
}

/**
 * The poll loop. `fetch(signal)` resolves to what `render` draws; `onHealth`
 * hears whether the last poll got through.
 *
 * The loop is a chain of timeouts rather than an interval: at a 2-second
 * cadence a slow response would otherwise let requests pile up on top of each
 * other. Each poll also aborts the one before it, so a delayed response can
 * never land after a newer one and show stale numbers.
 *
 * An outage is announced once, on the transition from healthy to failing, and
 * left on screen until it recovers; re-announcing every retry made the message
 * re-trigger every few seconds and never settle. Before anything has loaded
 * the empty list says it instead, so `onOutage` gets kind 'load-failed' with
 * the bare reason; after, kind 'toast' with text that says it keeps retrying.
 * `onRecover` fires on the first success after a failure.
 */
export function createPoller({ fetch, render, onOutage, onRecover, onHealth, isHidden = () => false, clock = globalThis }) {
  let timer = null;
  let inFlight = null;
  let stopped = false;
  let failures = 0;
  let loadedOnce = false;

  function schedule(delay) {
    if (timer) clock.clearTimeout(timer);
    if (stopped) return;
    timer = clock.setTimeout(poll, delay);
  }

  async function poll() {
    if (stopped) return;

    // Nothing is visible, so nothing needs refreshing. The caller resumes
    // immediately with now() when the tab comes back.
    if (isHidden()) {
      schedule(POLL_INTERVAL);
      return;
    }

    if (inFlight) inFlight.abort();
    const controller = new AbortController();
    inFlight = controller;
    let timedOut = false;
    const deadline = clock.setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, POLL_TIMEOUT);

    try {
      const data = await fetch(controller.signal);
      if (controller.signal.aborted) return;
      // Recovered: drop the outage notice as soon as one poll gets through, so
      // the operator does not have to wonder whether it is still current.
      if (failures > 0) {
        failures = 0;
        onRecover();
      }
      loadedOnce = true;
      render(data);
      onHealth(true);
      schedule(POLL_INTERVAL);
    } catch (err) {
      if (inFlight !== controller) return; // superseded by a newer poll
      if (err.name === 'AbortError' && !timedOut) return;
      failures++;
      if (failures === 1) {
        if (loadedOnce) onOutage('toast', pollErrorText(err, timedOut));
        else onOutage('load-failed', pollReason(err, timedOut));
      }
      onHealth(false);
      schedule(retryDelay(failures));
    } finally {
      clock.clearTimeout(deadline);
      if (inFlight === controller) inFlight = null;
    }
  }

  return {
    start: poll,
    /** Stops polling and aborts the request in flight. */
    stop() {
      stopped = true;
      if (timer) clock.clearTimeout(timer);
      if (inFlight) inFlight.abort();
    },
    /** Polls at once, resetting the cadence. Used after a mutating action. */
    now: () => schedule(0),
  };
}

/** A chip's name → the card mode it shows. 'all' and 'degraded' are not modes. */
const FILTER_MODE = {
  live: 'live',
  ingesting: 'static_ingesting',
  vod: 'vod',
  stopped: 'stopped',
};

/**
 * Whether a card passes the active chip and the search box. `card` is what
 * cards.js wrote on it as data attributes; `query` is already trimmed and
 * lower-cased.
 */
export function matchesFilter({ mode, degraded, search }, filter, query) {
  let ok = true;
  if (filter === 'degraded') ok = degraded;
  else if (filter !== 'all') ok = mode === FILTER_MODE[filter];
  if (ok && query) ok = (search || '').includes(query);
  return ok;
}

/**
 * Shows which filter is active: the chip named `name` is the pressed one, to
 * the stylesheet and to a screen reader alike. `pills` are the elements
 * carrying data-filter. The only function here that writes the DOM.
 */
export function markFilter(pills, name) {
  for (const b of pills) b.setAttribute('aria-pressed', String(b.dataset.filter === name));
}

/**
 * What the summary beside the page heading and the filter-chip counts say,
 * from one poll's summary. `hot` marks a value that deserves colour: it is
 * true only above zero, since a red 0 would say "act on this" about nothing.
 * Chip counts are keyed 'count.<chip>'. The throughput and stored texts are a
 * figure, a space and its unit, or a dash when there is nothing to count.
 */
export function summaryView(s) {
  const rate = s.bytesPerSec > 0 ? fmt.bytes(s.bytesPerSec) : '—';
  const [num, unit] = rate === '—' ? ['—', ''] : rate.split(' ');
  const view = {
    total: { text: fmt.int(s.total), hot: false },
    running: { text: fmt.int(s.running), hot: s.running > 0 },
    throughput: { text: unit ? `${num} ${unit}/s` : num, hot: false },
    stored: { text: s.bytes > 0 ? fmt.bytes(s.bytes) : '—', hot: false },
  };
  const counts = { all: s.total, live: s.live, ingesting: s.ingesting, vod: s.vod, degraded: s.degraded, stopped: s.stopped };
  for (const [key, n] of Object.entries(counts)) view[`count.${key}`] = { text: fmt.int(n), hot: n > 0 };
  return view;
}

/** What a directory no channel owns holds, as the part that is not zero says. */
function leftoverSize(l) {
  const data = Number(l.data_bytes) || 0;
  const exported = Number(l.export_bytes) || 0;
  if (data && exported) return `資料 ${fmt.bytes(data)} · Export ${fmt.bytes(exported)}`;
  if (exported) return `Export ${fmt.bytes(exported)}`;
  return fmt.bytes(data);
}

/**
 * The notice under the page head about low free space: hidden until the free
 * space is below a level, then the warning, or the louder 暫停擷取 once ingest
 * is held. Free space is left out of the wording where the host cannot say.
 */
function lowSpaceView(disk) {
  const low = disk && disk.low_space;
  if (!low || (low.state !== 'warn' && low.state !== 'held')) return { hidden: true };
  const free = disk.free_bytes != null ? `剩餘 ${fmt.bytes(disk.free_bytes)}` : '';
  if (low.state === 'warn') {
    return { hidden: false, cls: 'note warn', text: `磁碟空間偏低：${free ? `${free}，` : ''}低於警告門檻 ${fmt.bytes(low.warn_bytes)}` };
  }
  return {
    hidden: false,
    cls: 'note err',
    text: `磁碟空間不足${free ? `（${free}）` : ''}，所有頻道已暫停擷取。已存內容仍可播放，不會刪除任何資料。` +
      `剩餘空間回到 ${fmt.bytes(low.resume_at_bytes)} 後自動恢復。`,
  };
}

/**
 * What the page says about the disk, from the /admin/api/disk answer, or from
 * null when the call failed: 已用 and 剩餘 then read 未知, no leftovers are
 * listed and no low-space notice is shown. Free space is unknown too where the
 * host cannot report it. Each leftover is { key, refs } over the leftover row
 * template.
 */
export function diskView(disk) {
  const unknown = '未知';
  if (!disk) return { used: { text: unknown }, free: { text: unknown }, lowSpace: { hidden: true }, leftovers: [] };
  const known = disk.free_bytes != null && disk.total_bytes != null;
  return {
    used: { text: fmt.bytes(disk.used_bytes) },
    free: { text: known ? `${fmt.bytes(disk.free_bytes)} / ${fmt.bytes(disk.total_bytes)}` : unknown },
    lowSpace: lowSpaceView(disk),
    leftovers: (disk.leftovers || []).map(l => ({
      key: l.name,
      refs: { name: { text: l.name }, size: { text: leftoverSize(l) } },
    })),
  };
}
