// Run with: node --test internal/web/player_test.cjs
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const playbackModule = import('./static/player/playback.mjs');
const settle = async () => { for (let i = 0; i < 30; i++) await Promise.resolve(); };
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

class Clock {
  time = 0;
  next = 0;
  timers = new Map();
  now() { return this.time; }
  setTimeout(fn, delay) { return this.add(fn, delay, false); }
  clearTimeout(id) { this.timers.delete(id); }
  setInterval(fn, delay) { return this.add(fn, delay, true); }
  clearInterval(id) { this.timers.delete(id); }
  add(fn, delay, repeat) {
    const id = ++this.next;
    this.timers.set(id, { fn, at: this.time + delay, delay, repeat });
    return id;
  }
  async advance(ms) {
    const until = this.time + ms;
    for (;;) {
      const next = [...this.timers.entries()].filter(([, t]) => t.at <= until)
        .sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
      if (!next) break;
      const [id, timer] = next;
      this.time = timer.at;
      if (timer.repeat) timer.at += timer.delay;
      else this.timers.delete(id);
      timer.fn();
      await settle();
    }
    this.time = until;
    await settle();
  }
}
class Events extends EventTarget {
  registrations = new Set();
  addEventListener(type, fn, options) {
    super.addEventListener(type, fn, options);
    this.registrations.add(fn);
  }
  removeEventListener(type, fn, options) {
    super.removeEventListener(type, fn, options);
    this.registrations.delete(fn);
  }
  emit(type, detail) {
    const event = new Event(type);
    event.detail = detail;
    this.dispatchEvent(event);
  }
}
class Video extends Events {
  paused = true;
  ended = false;
  seeking = false;
  muted = false;
  currentTime = 0;
  duration = 100;
  readyState = 4;
  played = [];
  playHandler = async () => {};
  async play() {
    await this.playHandler();
    this.paused = false;
    this.played.push({ time: this.currentTime, muted: this.muted });
    this.emit('play'); this.emit('playing');
  }
  pause() { this.paused = true; this.emit('pause'); }
}
class Player extends Events {
  loads = [];
  configs = [];
  unloads = 0;
  destroys = 0;
  live = false;
  range = { start: 10, end: 100 };
  attachHandler = async () => {};
  loadHandler = async () => {};
  async attach(video) { this.video = video; await this.attachHandler(); }
  configure(config) { this.configs.push(config); }
  tracks = [];
  selections = [];
  tracksError = null;
  getVariantTracks() { if (this.tracksError) throw this.tracksError; return this.tracks; }
  selectVariantTrack(track, clearBuffer, safeMargin) {
    this.selections.push({ track, clearBuffer, safeMargin });
  }
  isLive() { return this.live; }
  seekRange() { return this.range; }
  async load(url, start) {
    this.loads.push({ url, start });
    this.emit('manifestparsed');
    await this.loadHandler(this.loads.length);
    this.video.currentTime = start ?? 0;
  }
  async unload() { this.unloads++; this.video.pause(); }
  async destroy() { this.destroys++; }
}
async function harness(t, { live = false, source, onEvent } = {}) {
  const { createPlayback } = await playbackModule;
  t.mock.method(console, 'warn', () => {});
  t.mock.method(console, 'error', () => {});
  const clock = new Clock(), player = new Player(), video = new Video(), events = [];
  const context = { isDragging: false, isHidden: false,
    dragging() { return this.isDragging; }, hidden() { return this.isHidden; } };
  player.live = live;
  const playback = createPlayback({
    player, video, clock, context,
    source: source || (async () => ({ manifestURL: '/channel/master.m3u8', drmServers: {} })),
    onEvent: event => { events.push(event); if (onEvent) onEvent(event); },
  });
  t.after(() => playback.dispose());
  return { player, video, clock, context, events, playback,
    state: () => events.findLast(e => e.type === 'state').state };
}

// All lifecycle tests cross the same interface as the page, run the complete
// implementation, and control only its media/source/clock dependencies.
test('critical errors during initial load do not start a competing reconnect', async t => {
  const h = await harness(t), load = deferred();
  h.player.loadHandler = async () => {
    h.player.emit('error', { severity: 2 });
    await load.promise;
  };
  const started = h.playback.start();
  assert.equal(h.playback.start(), started, 'starting twice shares the same load');
  await settle(); await h.clock.advance(10000);
  assert.equal(h.player.unloads, 0);
  assert.equal(h.player.loads.length, 1);
  load.resolve(); await started;
  assert.equal(h.state().phase, 'ready');
  assert.equal(h.video.paused, false);
});

test('pause during retry delay is honored, including subsequent failed retries', async t => {
  const h = await harness(t);
  await h.playback.start(); h.video.currentTime = 42;
  h.player.loadHandler = async attempt => { if (attempt <= 6) throw new Error('offline'); };
  h.player.emit('error', { severity: 2 });
  h.video.pause();
  await h.clock.advance(18000); // 1s recovery + 15s load retries + 2s recovery.
  assert.equal(h.player.unloads, 2);
  assert.equal(h.player.loads.length, 7);
  assert.equal(h.video.paused, true);
  assert.equal(h.video.currentTime, 42);
  assert.equal(h.video.played.length, 1, 'recovery must not autoplay after user pause');
  assert.equal(h.state().phase, 'ready');
});

test('unload-induced pause does not cancel playback on a later retry', async t => {
  const h = await harness(t);
  await h.playback.start(); h.video.currentTime = 57;
  h.player.loadHandler = async attempt => { if (attempt <= 6) throw new Error('offline'); };
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(18000);
  assert.equal(h.player.unloads, 2);
  assert.equal(h.video.paused, false);
  assert.equal(h.video.played.length, 2);
  assert.equal(h.video.played[1].time, 57);
  assert.ok(h.player.loads.slice(1).every(load => load.start === 57), 'Shaka receives the VOD start position on every retry');
});

test('initial load retries with backoff and reports failure without reconnecting', async t => {
  const h = await harness(t);
  h.player.loadHandler = async () => { throw new Error('origin offline'); };
  const started = h.playback.start(); await settle();
  for (const delay of [1000, 2000, 4000, 8000]) {
    const before = h.player.loads.length;
    await h.clock.advance(delay - 1);
    assert.equal(h.player.loads.length, before);
    await h.clock.advance(1);
    assert.equal(h.player.loads.length, before + 1);
  }
  await started;
  assert.equal(h.state().phase, 'failed');
  assert.deepEqual(h.events.findLast(e => e.type === 'error'),
    { type: 'error', message: '影片載入失敗，請稍後再試。', detail: 'origin offline' });
  assert.equal(h.player.unloads, 0);
  assert.equal(h.clock.timers.size, 0);
});

test('the first load reports that it is loading, and that it is retrying once an attempt failed', async t => {
  const h = await harness(t), second = deferred();
  h.video.playHandler = () => new Promise(() => {}); // autoplay never settles: loading must end without it
  h.player.loadHandler = async attempt => { if (attempt === 1) throw new Error('offline'); await second.promise; };
  assert.equal(h.events.length, 0);
  h.playback.start(); await settle();
  // The first attempt failed and the second waits for its delay.
  assert.deepEqual([h.state().loading, h.state().retrying, h.state().busy], [true, true, false]);
  await h.clock.advance(1000);
  assert.deepEqual([h.state().loading, h.state().retrying], [true, true]);
  second.resolve(); await settle();
  assert.deepEqual([h.state().phase, h.state().loading, h.state().retrying], ['starting', false, false]);
  // A page that goes away between two attempts is no longer loading or retrying.
  const gone = await harness(t);
  gone.player.loadHandler = async () => { throw new Error('offline'); };
  gone.playback.start(); await settle();
  assert.equal(gone.state().retrying, true);
  await gone.playback.dispose();
  assert.deepEqual([gone.state().phase, gone.state().loading, gone.state().retrying], ['disposed', false, false]);
});

test('a load that needs no retry never says it is retrying', async t => {
  const h = await harness(t), load = deferred();
  h.player.loadHandler = () => load.promise;
  const started = h.playback.start(); await settle();
  assert.deepEqual([h.state().loading, h.state().retrying], [true, false]);
  load.resolve(); await started;
  assert.ok(h.events.filter(e => e.type === 'state').every(e => !e.state.retrying));
  assert.equal(h.state().loading, false);
});

test('a failed first load stops loading and retrying', async t => {
  const h = await harness(t);
  h.player.loadHandler = async () => { throw new Error('origin offline'); };
  const started = h.playback.start(); await settle(); await h.clock.advance(15000); await started;
  assert.deepEqual([h.state().phase, h.state().loading, h.state().retrying], ['failed', false, false]);
  // The error reaches the page after the state that takes the spinner away.
  const last = h.events.findLast(e => e.type === 'error');
  assert.equal(h.events.slice(0, h.events.indexOf(last)).findLast(e => e.type === 'state').state.loading, false);
});

test('a source with nothing to play fails at once with its own words', async t => {
  const { SourceUnavailable } = await playbackModule;
  const h = await harness(t, { source: async () => { throw new SourceUnavailable('找不到這個頻道，或頻道已停止。'); } });
  await h.playback.start();
  assert.equal(h.player.loads.length, 0);
  assert.deepEqual(h.events.findLast(e => e.type === 'error'),
    { type: 'error', message: '找不到這個頻道，或頻道已停止。', detail: '' });
  assert.deepEqual([h.state().phase, h.state().loading], ['failed', false]);
  // Any other source failure is a load failure, with the cause as small print.
  const other = await harness(t, { source: async () => { throw new Error('health 回應沒有 manifest_url'); } });
  await other.playback.start();
  assert.deepEqual(other.events.findLast(e => e.type === 'error'),
    { type: 'error', message: '影片載入失敗，請稍後再試。', detail: 'health 回應沒有 manifest_url' });
});

test('a reload after an error counts as loading until it is over', async t => {
  const h = await harness(t), reload = deferred();
  await h.playback.start();
  assert.equal(h.state().loading, false);
  h.player.loadHandler = async attempt => { if (attempt === 2) throw new Error('offline'); await reload.promise; };
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(1000);
  assert.deepEqual([h.state().phase, h.state().loading, h.state().retrying], ['recovering', true, true]);
  await h.clock.advance(1000); reload.resolve(); await settle();
  assert.deepEqual([h.state().phase, h.state().loading, h.state().retrying], ['ready', false, false]);
});

test('runtime recovery stops after six attempts and shows a retryable error', async t => {
  const h = await harness(t);
  await h.playback.start();
  h.player.loadHandler = async () => { throw new Error('offline'); };
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(200000);
  assert.equal(h.player.unloads, 6);
  assert.equal(h.player.loads.length, 31);
  assert.equal(h.state().phase, 'failed');
  assert.match(h.events.findLast(e => e.type === 'error').message, /多次恢復失敗/);
  await h.clock.advance(60000);
  assert.equal(h.player.loads.length, 31);
});

for (const { time, expectedStart, expectedTime } of [
  { time: 45, expectedStart: 45, expectedTime: 45 },
  { time: 95, expectedStart: undefined, expectedTime: 99.5 },
]) test(`Live recovery at ${time}s preserves timeshift or returns to the guarded edge`, async t => {
  const h = await harness(t, { live: true });
  await h.playback.start(); h.video.currentTime = time;
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(1000);
  assert.equal(h.player.loads[1].start, expectedStart);
  assert.equal(h.video.currentTime, expectedTime);
  assert.equal(h.video.paused, false);
  assert.equal(h.state().live, true);
});

test('stall recovery waits eight seconds and respects dragging', async t => {
  const h = await harness(t);
  await h.playback.start(); h.video.currentTime = 35;
  h.video.emit('waiting');
  assert.equal(h.state().busy, true);
  await h.clock.advance(7999); assert.equal(h.player.unloads, 0);
  h.context.isDragging = true;
  await h.clock.advance(2001); assert.equal(h.player.unloads, 0);
  h.context.isDragging = false;
  await h.clock.advance(2000);
  assert.equal(h.player.unloads, 1);
  assert.equal(h.video.currentTime, 35);
  assert.equal(h.state().busy, false);
});

test('Live stall first seeks to the edge, then reloads if playback remains stuck', async t => {
  const h = await harness(t, { live: true });
  await h.playback.start(); h.video.currentTime = 95;
  h.video.emit('waiting');
  await h.clock.advance(8000);
  assert.equal(h.player.unloads, 0);
  assert.equal(h.video.currentTime, 99.5);
  await h.clock.advance(8000);
  assert.equal(h.player.unloads, 1);
});

test('autoplay falls back to muted playback and notifies the page', async t => {
  const h = await harness(t);
  h.video.playHandler = async () => { if (!h.video.muted) throw Object.assign(new Error('gesture required'), { name: 'NotAllowedError' }); };
  await h.playback.start();
  assert.equal(h.video.paused, false); assert.equal(h.video.muted, true);
  assert.deepEqual(h.events.findLast(e => e.type === 'autoplay'), { type: 'autoplay', started: true, muted: true });
  assert.equal(h.player.unloads, 0);
});

test('blocked muted autoplay waits for a gesture instead of reloading', async t => {
  const h = await harness(t);
  h.video.playHandler = async () => { throw Object.assign(new Error('gesture required'), { name: 'NotAllowedError' }); };
  await h.playback.start(); await h.clock.advance(60000);
  assert.equal(h.video.paused, true); assert.equal(h.video.muted, false);
  assert.equal(h.events.findLast(e => e.type === 'autoplay').blocked, true);
  assert.equal(h.player.unloads, 0);
  h.video.playHandler = async () => {};
  const result = await h.playback.play();
  assert.equal(result.ok, true); assert.equal(h.video.paused, false);
});

test('Live becoming VOD changes streaming config and stops Live timers', async t => {
  const h = await harness(t, { live: true });
  await h.playback.start(); await h.clock.advance(400);
  h.player.live = false;
  await h.clock.advance(4600);
  assert.equal(h.state().live, false);
  assert.equal(h.player.configs.findLast(c => c.streaming).streaming.liveSync.enabled, false);
  const progressCount = h.events.filter(e => e.type === 'progress').length;
  await h.clock.advance(5000);
  assert.equal(h.events.filter(e => e.type === 'progress').length, progressCount);
});

test('AV resync waits for a playback-ready event or a hidden video', async t => {
  const h = await harness(t, { live: true });
  await h.playback.start(); h.video.currentTime = 40;
  await h.clock.advance(400);
  assert.equal(h.video.currentTime, 40.001);
  await h.clock.advance(299600);
  assert.equal(h.video.currentTime, 40.001, 'visible playback is not nudged by the periodic timer');
  h.context.isHidden = true; h.playback.visibilityChanged();
  await h.clock.advance(0);
  assert.ok(Math.abs(h.video.currentTime - 40.002) < 1e-8);
});

for (const stage of ['source', 'attach', 'load', 'load retry delay', 'recovery delay', 'unload', 'recovery load', 'autoplay', 'running Live timers']) {
  test(`dispose during ${stage} stops all work and late completions`, { timeout: 2000 }, async t => {
    const pending = deferred();
    const h = await harness(t, { live: true, source: stage === 'source'
      ? () => pending.promise : undefined });
    if (stage === 'attach') h.player.attachHandler = () => pending.promise;
    if (stage === 'load') h.player.loadHandler = () => pending.promise;
    if (stage === 'load retry delay') h.player.loadHandler = async () => { throw new Error('offline'); };
    if (stage === 'autoplay') h.video.playHandler = () => pending.promise;
    const started = h.playback.start(); await settle();
    if (['recovery delay', 'unload', 'recovery load', 'running Live timers'].includes(stage)) {
      await started;
      if (stage !== 'running Live timers') {
        if (stage === 'unload') h.player.unload = async () => { h.player.unloads++; await pending.promise; };
        if (stage === 'recovery load') h.player.loadHandler = () => pending.promise;
        h.player.emit('error', { severity: 2 });
        if (stage !== 'recovery delay') await h.clock.advance(1000);
      }
    }
    const loads = h.player.loads.length, played = h.video.played.length;
    await h.playback.dispose();
    const count = h.events.length;
    assert.equal(h.player.loads.length, loads, 'dispose must not start another load');
    assert.equal(h.state().phase, 'disposed'); assert.equal(h.clock.timers.size, 0);
    assert.equal(h.player.destroys, 1);
    assert.equal(h.player.registrations.size, 0); assert.equal(h.video.registrations.size, 0);
    // A completed media call can settle, but the module cannot emit, reload,
    // recreate timers, or call play again after the page has gone away.
    pending.resolve({ manifestURL: '/late', drmServers: {} });
    await settle();
    assert.equal(h.player.loads.length, loads, 'late completion must not start another load');
    assert.equal(h.player.registrations.size, 0); assert.equal(h.video.registrations.size, 0);
    await started; await h.clock.advance(400000);
    h.player.emit('error', { severity: 2 }); h.video.emit('waiting');
    h.playback.visibilityChanged(); await h.playback.start(); await h.playback.dispose();
    assert.equal(h.events.length, count); assert.equal(h.player.loads.length, loads);
    assert.equal(h.clock.timers.size, 0); assert.equal(h.player.destroys, 1);
    assert.equal(h.video.played.length, played + (stage === 'autoplay' ? 1 : 0));
  });
}

// The control-row regression remains separate from playback's lifecycle seam.
test('pointer release applies its final position before a queued frame', () => {
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8').replace(/^import .*;\n/gm, '');
  new vm.Script(script);
  const seeks = [], listeners = {};
  let frame;
  const context = vm.createContext({
    pendingSeekX: null, rafSeekPending: false, dragging: true, activePointerId: 1,
    progressHovering: true, progWrap: { classList: { remove() {} },
      addEventListener: (type, callback) => { listeners[type] = callback; } },
    refreshProgress() {}, seekFromPointer: x => seeks.push(x),
    requestAnimationFrame: callback => { frame = callback; },
  });
  for (const name of ['scheduleSeek', 'endProgressDrag']) {
    const match = script.match(new RegExp(`function ${name}\\(`));
    vm.runInContext(script.slice(match.index, script.indexOf('\n}\n', match.index) + 3), context);
  }
  vm.runInContext(script.match(/^progWrap.addEventListener\('pointerup'.*$/m)[0], context);
  context.scheduleSeek(800);
  listeners.pointerup({ pointerId: 1, clientX: 900 }); frame();
  assert.deepEqual(seeks, [900]);
});

// Runs functions of the page by name against fakes of what they touch.
function pageFunctions(names, globals) {
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  const context = vm.createContext(globals);
  for (const name of names) {
    const at = script.match(new RegExp(`\\n(async )?function ${name}\\(`)).index;
    vm.runInContext(script.slice(at, script.indexOf('\n}\n', at) + 3), context);
  }
  return context;
}
const classList = () => {
  const set = new Set();
  return { set, add: n => set.add(n), remove: n => set.delete(n), contains: n => set.has(n),
    toggle: (n, on) => { on ? set.add(n) : set.delete(n); } };
};

test('the spinner shows while loading or stalled, with a line of text once a load is being retried', () => {
  const spinner = { classList: classList() };
  const writes = [];
  const spinnerMsg = { text: '', get textContent() { return this.text; }, set textContent(v) { writes.push(v); this.text = v; } };
  const page = pageFunctions(['renderPlaybackEvent'], {
    spinner, spinnerMsg, playbackState: {}, isLive: false, pipReady: false, btnLive: { style: {} },
    refreshPipButton() {}, refreshMediaSessionActions() {}, refreshPlayIcon() {}, showControls() {},
  });
  const state = more => page.renderPlaybackEvent({ type: 'state', state: { live: false, ready: false, busy: false, loading: false, retrying: false, ...more } });
  state({ loading: true });
  assert.deepEqual([[...spinner.classList.set], spinnerMsg.text], [['show'], '']);
  state({ loading: true, retrying: true });
  assert.deepEqual([[...spinner.classList.set], spinnerMsg.text], [['show'], '正在重新連線…']);
  // The line is a live region: the same words are not written twice, or they
  // would be read out twice.
  state({ loading: true, retrying: true });
  assert.deepEqual(writes, ['正在重新連線…']);
  state({});
  assert.deepEqual([[...spinner.classList.set], spinnerMsg.text], [[], '']);
  state({ busy: true });
  assert.deepEqual([...spinner.classList.set], ['show']);
  // A pause leaves the spinner to the state that came with it: a reload goes on while paused.
  state({ loading: true });
  page.renderPlaybackEvent({ type: 'pause' });
  assert.deepEqual([...spinner.classList.set], ['show']);
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  assert.match(html, /<div id="spinner-msg" role="status"><\/div>/);
  assert.match(html, /#spinner-msg:empty \{ display: none; \}/);
});

test('an error shows its sentence, the cause as small print, and clears both when playback recovers', () => {
  const errorBox = { classList: classList() }, errorMsg = {}, errorDetail = {}, btnRetry = {};
  const page = pageFunctions(['renderPlaybackEvent', 'showError', 'hideError'], {
    errorBox, errorMsg, errorDetail, btnRetry, setStartOverlayVisible() {},
    setQualityMenuOpen() {}, volWrap: { classList: classList() },
  });
  page.renderPlaybackEvent({ type: 'error', message: '影片載入失敗，請稍後再試。', detail: 'Shaka Error 1001' });
  assert.deepEqual([errorMsg.textContent, errorDetail.textContent, btnRetry.hidden, errorBox.classList.contains('show')],
    ['影片載入失敗，請稍後再試。', 'Shaka Error 1001', false, true]);
  page.renderPlaybackEvent({ type: 'recovering' });
  assert.deepEqual([errorMsg.textContent, errorDetail.textContent, errorBox.classList.contains('show')], ['', '', false]);
  // An error with nothing to add leaves the small print empty, and CSS takes the empty line away.
  page.showError('此瀏覽器不支援', { retry: false });
  assert.deepEqual([errorDetail.textContent, btnRetry.hidden], ['', true]);
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  assert.match(html, /#error-detail:empty \{ display: none; \}/);
  assert.match(html, /<div id="error-msg"><\/div>\n    <div id="error-detail"><\/div>/);
});

test('a channel the gateway is not running is reported as such instead of being loaded', async () => {
  const { SourceUnavailable } = await playbackModule;
  const source = info => pageFunctions(['playbackSource'], {
    channelInfoPromise: Promise.resolve(info), SourceUnavailable, wvLicURL: '/wv', prLicURL: '/pr',
  }).playbackSource();
  // What the gateway answers for an id it does not run: where it would play, and running false.
  await assert.rejects(source({ channel_id: 'nope', running: false, manifest_url: '/v1/channels/nope/manifest.mpd', drm: { playready: true, widevine: true } }),
    err => err instanceof SourceUnavailable && err.message === '找不到這個頻道，或頻道已停止。');
  // Compared as JSON: the object comes from another realm.
  assert.equal(JSON.stringify(await source({ running: true, manifest_url: '/m.mpd', drm: { playready: false, widevine: true } })),
    JSON.stringify({ manifestURL: '/m.mpd', drmServers: { 'com.widevine.alpha': '/wv' } }));
  // No answer at all (the fetch failed) is a load failure, not a missing channel.
  await assert.rejects(source({}), err => !(err instanceof SourceUnavailable) && /manifest_url/.test(err.message));
});

const tapsModule = import('./static/player/taps.mjs');

// Runs the page's real handleSurfaceClick, wired to the real tap runs, against
// fakes. It reports what the clicks did, and whether the unmute happened before
// any timer fired: browsers can refuse an unmute outside the gesture.
async function surfaceClicks({ hint, muted = hint, paused = false, reveal = false, clicks = 1, gap = 100, touch = false, xs = [] }) {
  const { createSurfaceTaps } = await tapsModule;
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  const start = script.match(/function handleSurfaceClick\(/).index;
  const wiring = script.match(/const surfaceTaps = createSurfaceTaps\(\{[\s\S]*?\n\}\);\n/)[0];
  const closed = { classList: { contains: () => false } };
  const clock = new Clock();
  let fired = 0;
  const result = { toggles: 0, seeks: [], toasts: [], muted, unmutedInGesture: false, tapRun: [] };
  const context = vm.createContext({
    Element: class {}, isInteractiveTarget: () => false, qualMenu: closed, volWrap: closed,
    wrap: { clientWidth: 1000 }, tapRevealsControls: reveal, tapIsTouch: touch,
    unmuteHint: { hidden: !hint }, video: { paused, currentTime: 100 }, createSurfaceTaps,
    overlay: { classList: { toggle: (name, on) => { if (name === 'tap-run') result.tapRun.push(on); } } },
    setMuted: value => {
      result.muted = value; result.unmutedInGesture = fired === 0;
      context.unmuteHint.hidden = true; // the page hides it on volumechange
    },
    togglePlay: () => { result.toggles++; }, showControls() {},
    playback: { seek: to => { result.seeks.push(to - context.video.currentTime); context.video.currentTime = to; } },
    showToast: text => result.toasts.push(text), refreshProgress() {}, console,
    setTimeout: (callback, delay) => clock.setTimeout(() => { fired++; callback(); }, delay),
    clearTimeout: id => clock.clearTimeout(id),
  });
  const seek = script.match(/\nfunction seek\(/).index;
  vm.runInContext(script.slice(seek, script.indexOf('\n}\n', seek) + 3), context);
  vm.runInContext(wiring + script.slice(start, script.indexOf('\n}\n', start) + 3), context);
  for (let i = 0; i < clicks; i++) {
    if (i) await clock.advance(gap);
    context.tapRevealsControls = reveal && i === 0;
    context.handleSurfaceClick({ target: null, clientX: xs[i] ?? 900 });
  }
  await clock.advance(5000);
  return result;
}

test('a surface click with the unmute hint up unmutes instead of pausing', async () => {
  const r = await surfaceClicks({ hint: true });
  assert.equal(r.muted, false); assert.equal(r.toggles, 0); assert.equal(r.unmutedInGesture, true);
});

test('a surface click leaves a mute the viewer chose alone', async () => {
  const r = await surfaceClicks({ hint: false, muted: true });
  assert.equal(r.muted, true); assert.equal(r.toggles, 1);
});

test('the tap that reveals hidden controls also unmutes while the hint is up', async () => {
  const r = await surfaceClicks({ hint: true, reveal: true });
  assert.equal(r.muted, false); assert.equal(r.toggles, 0);
});

test('a surface click on a paused video with the hint up resumes it with sound', async () => {
  for (const reveal of [false, true]) {
    const r = await surfaceClicks({ hint: true, paused: true, reveal });
    assert.equal(r.muted, false); assert.equal(r.toggles, 1);
  }
});

test('a double click with the hint up unmutes on the first click and seeks', async () => {
  const r = await surfaceClicks({ hint: true, clicks: 2 });
  assert.equal(r.muted, false); assert.deepEqual(r.seeks, [10]); assert.equal(r.toggles, 0);
  assert.equal(r.unmutedInGesture, true);
});

test('without the hint a tap that reveals controls still only reveals them', async () => {
  const r = await surfaceClicks({ hint: false, muted: false, reveal: true });
  assert.equal(r.toggles, 0);
});

test('every tap after a double tap skips ten more seconds and none of them pauses', async () => {
  for (const [clicks, toast] of [[2, '快轉 10 秒'], [3, '快轉 20 秒'], [4, '快轉 30 秒'], [5, '快轉 40 秒']]) {
    for (const reveal of [false, true]) {
      const r = await surfaceClicks({ hint: false, clicks, gap: 200, touch: true, reveal });
      assert.deepEqual(r.seeks, Array(clicks - 1).fill(10), `${clicks} taps`);
      assert.equal(r.toggles, 0, `${clicks} taps`);
      assert.equal(r.toasts.at(-1), toast);
    }
  }
  // The left half goes back, and says so.
  const back = await surfaceClicks({ hint: false, clicks: 3, gap: 200, touch: true, xs: [100, 100, 100] });
  assert.deepEqual(back.seeks, [-10, -10]); assert.equal(back.toasts.at(-1), '倒退 20 秒');
});

test('a finger gets longer than a mouse to make its second tap', async () => {
  const finger = await surfaceClicks({ hint: false, clicks: 4, gap: 300, touch: true });
  assert.deepEqual(finger.seeks, [10, 10, 10]); assert.equal(finger.toggles, 0);
  // Two mouse clicks that far apart are two clicks: pause, then play.
  const mouse = await surfaceClicks({ hint: false, clicks: 2, gap: 300 });
  assert.deepEqual(mouse.seeks, []); assert.equal(mouse.toggles, 2);
});

test("the bars let a finger's run of taps through, and take taps again once it is over", async () => {
  const run = await surfaceClicks({ hint: false, clicks: 3, gap: 200, touch: true, reveal: true });
  assert.equal(run.tapRun[0], true); assert.equal(run.tapRun.at(-1), false);
  assert.ok(!run.tapRun.slice(0, -1).includes(false), 'the bars come back only when the run is over');
  const mouse = await surfaceClicks({ hint: false, clicks: 3, gap: 100 });
  assert.ok(!mouse.tapRun.includes(true), 'a mouse can still reach the bars mid-run');
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  assert.match(html, /#overlay\.tap-run #top-bar,\n#overlay\.tap-run #bottom-bar \{ pointer-events: none; \}/);
  // A finger also gets a taller progress strip that keeps the track in place.
  const coarse = html.match(/@media \(pointer: coarse\) \{\n  #prog-wrap \{([^}]*)\}/)[1];
  assert.match(coarse, /height: 44px;/); assert.match(coarse, /margin-top: -24px;/);
  // #center is positioned and would otherwise cover the part that reaches above the bar.
  assert.match(coarse, /position: relative;/);
});

test('a tap run: one tap toggles after its wait, a run ends, and the other side starts over', async () => {
  const { createSurfaceTaps, DOUBLE_TAP_MOUSE, DOUBLE_TAP_TOUCH, RUN_WINDOW } = await tapsModule;
  const clock = new Clock();
  const log = [];
  const taps = createSurfaceTaps({
    setTimeout: (fn, delay) => clock.setTimeout(fn, delay), clearTimeout: id => clock.clearTimeout(id),
    onToggle: () => log.push('toggle'), onSkip: (side, count) => log.push(`skip ${side} x${count}`),
  });
  for (const [touch, wait] of [[false, DOUBLE_TAP_MOUSE], [true, DOUBLE_TAP_TOUCH]]) {
    taps.tap({ side: 1, touch, toggles: true });
    await clock.advance(wait - 1); assert.deepEqual(log, []);
    await clock.advance(1); assert.deepEqual(log.splice(0), ['toggle']);
  }
  // A tap that only revealed the controls does not toggle, and can still start a run.
  taps.tap({ side: 1, touch: true, toggles: false });
  await clock.advance(DOUBLE_TAP_TOUCH); assert.deepEqual(log, []);
  taps.tap({ side: 1, touch: true, toggles: false });
  taps.tap({ side: 1, touch: true, toggles: true });
  assert.deepEqual(log.splice(0), ['skip 1 x1']);
  // The run stays open for RUN_WINDOW after its last tap; the other side starts at one.
  await clock.advance(RUN_WINDOW - 1);
  taps.tap({ side: 1, touch: true, toggles: true });
  taps.tap({ side: -1, touch: true, toggles: true });
  taps.tap({ side: -1, touch: true, toggles: true });
  assert.deepEqual(log.splice(0), ['skip 1 x2', 'skip -1 x1', 'skip -1 x2']);
  // Once it has closed, a tap is a tap again.
  await clock.advance(RUN_WINDOW);
  taps.tap({ side: 1, touch: true, toggles: true });
  await clock.advance(DOUBLE_TAP_TOUCH);
  assert.deepEqual(log, ['toggle']);
});

test('a touch that reveals the controls keeps the bars out of its way until it turns out not to be a tap', () => {
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  const classes = new Set(['hidden']);
  const context = vm.createContext({
    tapRevealsControls: false, tapIsTouch: false, tapRunOpen: false,
    overlay: { classList: { contains: name => classes.has(name), add: name => classes.add(name), remove: name => classes.delete(name) } },
  });
  for (const name of ['noteSurfacePointerDown', 'releaseBarsAfterTouch']) {
    const at = script.match(new RegExp(`\\nfunction ${name}\\(`)).index;
    vm.runInContext(script.slice(at, script.indexOf('\n}\n', at) + 3), context);
  }
  context.noteSurfacePointerDown('mouse');
  assert.equal(classes.has('tap-run'), false); assert.equal(context.tapRevealsControls, false);
  context.noteSurfacePointerDown('touch');
  assert.equal(classes.has('tap-run'), true); assert.equal(context.tapRevealsControls, true);
  // While the tap run it started is open the bars stay inert; a touch that
  // started nothing gives them back.
  context.tapRunOpen = true; context.releaseBarsAfterTouch();
  assert.equal(classes.has('tap-run'), true);
  context.tapRunOpen = false; context.releaseBarsAfterTouch();
  assert.equal(classes.has('tap-run'), false);
  // With the controls already showing, a touch is aimed at what it lands on.
  classes.delete('hidden'); context.noteSurfacePointerDown('touch');
  assert.equal(classes.has('tap-run'), false); assert.equal(context.tapRevealsControls, false);
  assert.match(script, /wrap\.addEventListener\('pointerdown', e => noteSurfacePointerDown\(e\.pointerType\)\);/);
  assert.match(script, /for \(const type of \['pointerup', 'pointercancel'\]\) \{\n  window\.addEventListener\(type, \(\) => setTimeout\(releaseBarsAfterTouch, 300\)\);/);
});

const keysModule = import('./static/player/keys.mjs');
const noFocus = { tag: '', type: '', editable: false, tabbed: false, menuItem: false };
const keydown = (key, more = {}) => ({ key, repeat: false, ctrlKey: false, metaKey: false, altKey: false, ...more });

test('a held key: seeks pace themselves, the volume keeps stepping, the rest act once', async () => {
  const { createShortcuts, HELD_SEEK_INTERVAL } = await keysModule;
  let now = 1000;
  const shortcuts = createShortcuts({ now: () => now });
  const runs = (key, repeat) => shortcuts.read(keydown(key, { repeat }), noFocus).run;
  // The press seeks; its repeats seek again only once the interval has passed
  // since the last seek, and a held J or L is paced like the arrows.
  for (const key of ['ArrowRight', 'ArrowLeft', 'j', 'L']) {
    assert.equal(runs(key, false), true);
    now += HELD_SEEK_INTERVAL - 1; assert.equal(runs(key, true), false, key);
    now += 1; assert.equal(runs(key, true), true, key);
    now += HELD_SEEK_INTERVAL - 1; assert.equal(runs(key, true), false, key);
    now += HELD_SEEK_INTERVAL;
  }
  // Separate presses are never dropped, however fast.
  assert.equal(runs('ArrowRight', false), true); assert.equal(runs('ArrowRight', false), true);
  for (const key of [' ', 'k', 'm', 'f', 'i', 'Escape', '5']) {
    assert.equal(runs(key, false), true, key); assert.equal(runs(key, true), false, key);
  }
  for (const key of ['ArrowUp', 'ArrowDown']) assert.equal(runs(key, true), true, key);
});

test('the shortcuts name their action, and leave keys with Ctrl, Meta or Alt to the browser', async () => {
  const { createShortcuts } = await keysModule;
  const shortcuts = createShortcuts({ now: () => 0 });
  const names = { ' ': 'toggle', k: 'toggle', K: 'toggle', ArrowLeft: 'back', J: 'back', ArrowRight: 'forward', l: 'forward',
    ArrowUp: 'louder', ArrowDown: 'quieter', M: 'mute', f: 'fullscreen', i: 'pip', Escape: 'closeMenu' };
  for (const [key, action] of Object.entries(names)) {
    assert.equal(shortcuts.read(keydown(key), noFocus).action, action, key);
    for (const mod of ['ctrlKey', 'metaKey', 'altKey']) {
      assert.equal(shortcuts.read(keydown(key, { [mod]: true }), noFocus), null, `${mod}+${key}`);
    }
    // Shift only picks the capital letter.
    assert.equal(shortcuts.read(keydown(key, { shiftKey: true }), noFocus).action, action);
  }
  for (let digit = 0; digit <= 9; digit++) {
    assert.deepEqual(shortcuts.read(keydown(String(digit)), noFocus), { action: 'seekTo', value: digit, run: true });
  }
  // '/' and ':' sit on either side of the digits.
  for (const key of ['Home', 'End', 'Enter', 'Tab', 'x', 'F5', '10', '/', ':', undefined]) {
    assert.equal(shortcuts.read(keydown(key), noFocus), null, String(key));
  }
});

test('a control keeps its keys only when the viewer walked to it with Tab', async () => {
  const { createShortcuts } = await keysModule;
  const shortcuts = createShortcuts({ now: () => 0 });
  const taken = (key, focus) => shortcuts.read(keydown(key), { ...noFocus, ...focus }) !== null;
  const button = { tag: 'BUTTON', type: 'button' }, slider = { tag: 'INPUT', type: 'range' };
  // Clicked with the mouse, a button or the volume slider is not in the way.
  for (const key of [' ', 'k', 'm', 'ArrowLeft', 'ArrowUp', '5']) {
    assert.equal(taken(key, button), true, key); assert.equal(taken(key, slider), true, key);
  }
  // Reached with Tab, a button keeps Space and the slider its arrows; the rest
  // still work.
  assert.equal(taken(' ', { ...button, tabbed: true }), false);
  assert.equal(taken('k', { ...button, tabbed: true }), true);
  assert.equal(taken('ArrowRight', { ...button, tabbed: true }), true);
  for (const key of ['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown']) assert.equal(taken(key, { ...slider, tabbed: true }), false, key);
  for (const key of [' ', 'k', 'm']) assert.equal(taken(key, { ...slider, tabbed: true }), true, key);
  // An item of the open quality menu is chosen with Space however the menu was opened.
  assert.equal(taken(' ', { ...button, menuItem: true }), false);
  assert.equal(taken('k', { ...button, menuItem: true }), true);
  // Anything the viewer types into keeps every key.
  for (const focus of [{ tag: 'INPUT', type: 'text' }, { tag: 'TEXTAREA' }, { tag: 'SELECT' }, { tag: 'DIV', editable: true }]) {
    for (const key of [' ', 'k', 'ArrowLeft', '5']) assert.equal(taken(key, focus), false, `${focus.tag} ${key}`);
  }
});

// Runs the page's own keydown handler, its focus description and its action
// table against the real shortcuts and fakes of everything they call.
async function pageKeys({ live = false, tabbed = false, muted = false } = {}) {
  const { createShortcuts } = await keysModule;
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  const from = script.indexOf('const shortcuts = createShortcuts(');
  const to = script.indexOf("document.addEventListener('keydown', handleShortcutKey);");
  assert.ok(from > 0 && to > from);
  const log = [];
  class HTMLElement {
    constructor(tagName, type = '', inMenu = false, isContentEditable = false) { Object.assign(this, { tagName, type, inMenu, isContentEditable }); }
  }
  const context = vm.createContext({
    createShortcuts, performance: { now: () => 0 }, HTMLElement, isLive: live, tabbedIntoControls: tabbed,
    video: { muted, duration: 200 }, qualMenu: { contains: el => el.inMenu },
    togglePlay: () => log.push('togglePlay'), showControls: lock => log.push(`showControls ${lock}`),
    seek: delta => log.push(`seek ${delta}`), changeVolume: delta => log.push(`volume ${delta}`),
    setMuted: muted => log.push(`mute ${muted}`), toggleFullscreen: () => log.push('fullscreen'),
    togglePip: () => log.push('pip'), setQualityMenuOpen: open => log.push(`menu ${open}`),
    playback: { seek: to => log.push(`seekTo ${to}`) },
  });
  vm.runInContext(script.slice(from, to), context);
  return {
    HTMLElement,
    press(key, { target = null, repeat = false, prevented = false, ...mods } = {}) {
      const e = { ...keydown(key, { repeat, ...mods }), target, defaultPrevented: prevented, preventDefault() { e.defaultPrevented = true; } };
      const before = e.defaultPrevented;
      context.handleShortcutKey(e);
      return { did: log.splice(0), prevented: !before && e.defaultPrevented };
    },
  };
}

test('the page runs each shortcut once and keeps the key from the browser', async () => {
  const page = await pageKeys();
  const expected = {
    ' ': ['togglePlay', 'showControls false'], k: ['togglePlay', 'showControls false'],
    ArrowLeft: ['seek -10', 'showControls false'], l: ['seek 10', 'showControls false'],
    ArrowUp: ['volume 0.05', 'showControls false'], ArrowDown: ['volume -0.05', 'showControls false'],
    m: ['mute true', 'showControls false'], f: ['fullscreen'], i: ['pip'],
    5: ['seekTo 100', 'showControls false'],
  };
  for (const [key, did] of Object.entries(expected)) {
    assert.deepEqual(page.press(key), { did, prevented: true }, key);
  }
  // Escape closes the menu and stays the browser's: it also leaves fullscreen.
  assert.deepEqual(page.press('Escape'), { did: ['menu false'], prevented: false });
  // A held Space does nothing more, and still must not scroll the page or click a button.
  assert.deepEqual(page.press(' ', { repeat: true }), { did: [], prevented: true });
  // A key the quality menu already handled, one with a modifier and one that is
  // not a shortcut are all left alone.
  assert.deepEqual(page.press('ArrowDown', { prevented: true }), { did: [], prevented: false });
  assert.deepEqual(page.press('f', { metaKey: true }), { did: [], prevented: false });
  assert.deepEqual(page.press('Home'), { did: [], prevented: false });
  // M flips the mute either way.
  assert.deepEqual((await pageKeys({ muted: true })).press('m').did, ['mute false', 'showControls false']);
  // Text the viewer is editing keeps its keys.
  assert.deepEqual(page.press('k', { target: new page.HTMLElement('DIV', '', false, true) }), { did: [], prevented: false });
  // A live channel has no tenths to jump to.
  const live = await pageKeys({ live: true });
  assert.deepEqual(live.press('5').did, []);
});

test('Space after a mouse click on a control pauses; after Tab it is the control\'s', async () => {
  for (const tabbed of [false, true]) {
    const page = await pageKeys({ tabbed });
    const button = new page.HTMLElement('BUTTON', 'button'), slider = new page.HTMLElement('INPUT', 'range');
    assert.deepEqual(page.press(' ', { target: button }).did, tabbed ? [] : ['togglePlay', 'showControls false']);
    assert.equal(page.press(' ', { target: button }).prevented, !tabbed);
    assert.deepEqual(page.press('ArrowRight', { target: slider }), tabbed
      ? { did: [], prevented: false } : { did: ['seek 10', 'showControls false'], prevented: true });
    assert.deepEqual(page.press('k', { target: slider }).did, ['togglePlay', 'showControls false']);
    // A quality menu item is chosen with Space either way.
    assert.deepEqual(page.press(' ', { target: new page.HTMLElement('BUTTON', 'button', true) }), { did: [], prevented: false });
  }
  // The quality button opens its menu on Space only for a viewer who tabbed to it.
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  const listener = script.match(/qualBtn\.addEventListener\('keydown', e => \{[\s\S]*?\n\}\);\n/)[0];
  for (const tabbed of [false, true]) {
    const opened = [];
    let handler;
    vm.runInContext(listener, vm.createContext({
      tabbedIntoControls: tabbed, qualBtn: { addEventListener: (type, fn) => { handler = fn; } },
      setQualityMenuOpen: open => opened.push(open),
    }));
    for (const key of [' ', 'Enter', 'ArrowDown']) {
      let prevented = false;
      handler({ key, preventDefault() { prevented = true; } });
      const opens = key !== ' ' || tabbed;
      assert.deepEqual(opened.splice(0), opens ? [true] : [], `${key} tabbed=${tabbed}`);
      assert.equal(prevented, opens, `${key} tabbed=${tabbed}`);
    }
  }
});

test('leaving PiP from the return button moves the focus to the PiP button', () => {
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  const at = script.match(/\nfunction handleLeavePip\(/).index;
  for (const onReturn of [true, false]) {
    const log = [];
    const btnPipReturn = {}, btnPip = { focus: () => log.push('focus') };
    const context = vm.createContext({
      btnPipReturn, btnPip, document: { activeElement: onReturn ? btnPipReturn : {}, hidden: false },
      // The return button stops being displayed here, and loses the focus with it.
      wrap: { classList: { remove: () => { log.push('placeholder gone'); context.document.activeElement = {}; } } },
      refreshPipButton: () => log.push('button refreshed'), showControls() {}, playback: null,
    });
    vm.runInContext(script.slice(at, script.indexOf('\n}\n', at) + 3), context);
    context.handleLeavePip();
    assert.deepEqual(log, onReturn ? ['placeholder gone', 'button refreshed', 'focus'] : ['placeholder gone', 'button refreshed']);
  }
});

test('the controls stay readable on a bright frame and share one focus ring', () => {
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const css = html.match(/<style>([\s\S]*?)<\/style>/)[1];
  const rule = selector => {
    const at = css.indexOf(`\n${selector} {`);
    assert.ok(at >= 0, selector);
    return css.slice(at, css.indexOf('}', at));
  };
  // The shade is taller than the bar and darker at the bottom, without growing
  // the bar or taking the clicks above it.
  const shade = rule('#bottom-bar::before');
  for (const part of ['content: "";', 'position: absolute;', 'left: 0; right: 0; bottom: 0;', 'height: 120px;',
    'linear-gradient(to top, rgba(0,0,0,.85) 0%, transparent 100%)', 'pointer-events: none;', 'z-index: -1;']) {
    assert.ok(shade.includes(part), part);
  }
  const bar = rule('#bottom-bar');
  assert.ok(bar.includes('position: relative;') && bar.includes('z-index: 0;'), 'the shade must stay behind the bar\'s own controls');
  assert.ok(!bar.includes('background'), 'one shade, not two');
  assert.match(rule('#time-disp'), /\n  color: #fff;/);
  const track = rule('#prog-track');
  assert.ok(track.includes('background: rgba(255,255,255,.35);') && track.includes('box-shadow: 0 0 0 1px rgba(0,0,0,.35);'));
  // One ring, white between two dark edges, and nothing that takes it away.
  const ring = rule('#wrap :focus-visible');
  for (const part of ['outline: 2px solid #fff;', 'outline-offset: 2px;', 'box-shadow: 0 0 0 5px rgba(0,0,0,.65);']) assert.ok(ring.includes(part), part);
  assert.ok(!/outline:\s*(none|0)/.test(css), 'no control may drop the focus ring');
  assert.equal(css.match(/:focus-visible/g).length, 3, 'the ring, the menu item\'s inset and its highlight');
  assert.match(css, /\n#wrap \.qi:focus-visible \{ outline-offset: -2px; box-shadow: none; \}\n/);
  // Every control is inside #wrap, where the ring applies.
  const body = html.slice(html.indexOf('<body'));
  assert.ok(body.search(/<(button|input|a) |tabindex=/) > body.indexOf('<div id="wrap">'));
  // The quality menu fits "自動 (1080p)" on one line, and a finger gets full rows.
  assert.ok(rule('#qual-menu').includes('min-width: 150px;'));
  assert.ok(rule('.qi').includes('white-space: nowrap;'));
  assert.match(css, /@media \(pointer: coarse\) \{\n  \.qi \{ min-height: 44px; \}\n\}/);
});

// A fake button that records the name a screen reader and the tooltip would give.
const namedButton = () => ({ label: null, title: null, style: {}, setAttribute(name, value) { if (name === 'aria-label') this.label = value; } });
const named = b => [b.label, b.title];

test('each control is named for what it does now, with its shortcut in the tooltip', () => {
  const [btnPlay, btnMute, btnFs, btnPip, btnLive] = [0, 0, 0, 0, 0].map(namedButton);
  btnLive.classList = classList();
  const icon = () => ({ style: {} });
  const now = { fullscreen: null, pip: false };
  const page = pageFunctions(['nameControl', 'refreshPlayIcon', 'refreshVolumeUI', 'refreshFullscreenIcon', 'refreshPipButton', 'refreshTimeDisplay'], {
    btnPlay, btnMute, btnFs, btnPip, btnLive, icoPlay: icon(), icoPause: icon(), icoVol: icon(), icoMuted: icon(),
    icoExpand: icon(), icoShrink: icon(), icoPipEnter: icon(), icoPipExit: icon(), volSlider: {}, timeDisp: {},
    video: { paused: true, muted: false, volume: 1, currentTime: 100 }, isLive: true, LIVE_BEHIND_THRESHOLD: 10,
    player: { seekRange: () => ({ start: 0, end: 105 }) }, fmt: String,
    setStartOverlayVisible() {}, setUnmuteHintVisible() {},
    fullscreenElement: () => now.fullscreen, pipAvailable: () => true, inPip: () => now.pip,
  });
  page.refreshPlayIcon(); assert.deepEqual(named(btnPlay), ['播放', '播放 (Space / K)']);
  page.video.paused = false;
  page.refreshPlayIcon(); assert.deepEqual(named(btnPlay), ['暫停', '暫停 (Space / K)']);
  page.refreshVolumeUI(); assert.deepEqual(named(btnMute), ['靜音', '靜音 (M)']);
  page.video.muted = true;
  page.refreshVolumeUI(); assert.deepEqual(named(btnMute), ['取消靜音', '取消靜音 (M)']);
  // Volume zero shows the muted icon, so the name goes with it.
  page.video.muted = false; page.video.volume = 0;
  page.refreshVolumeUI(); assert.deepEqual(named(btnMute), ['取消靜音', '取消靜音 (M)']);
  page.refreshFullscreenIcon(); assert.deepEqual(named(btnFs), ['全螢幕', '全螢幕 (F)']);
  now.fullscreen = {};
  page.refreshFullscreenIcon(); assert.deepEqual(named(btnFs), ['離開全螢幕', '離開全螢幕 (F)']);
  page.refreshPipButton(); assert.deepEqual(named(btnPip), ['子母畫面', '子母畫面 (I)']);
  now.pip = true;
  page.refreshPipButton(); assert.deepEqual(named(btnPip), ['結束子母畫面', '結束子母畫面 (I)']);
  // The live button has no shortcut: at the edge it is an indicator, behind it a way back.
  page.refreshTimeDisplay(0, 0); assert.deepEqual(named(btnLive), ['直播中', '直播中']);
  page.video.currentTime = 50;
  page.refreshTimeDisplay(0, 0); assert.deepEqual(named(btnLive), ['回到直播', '回到直播']);
});

test('the markup names every control before any script runs, and marks what is announced', () => {
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const buttons = [...html.matchAll(/<button class="ibtn" id="([\w-]+)"([^>]*)>/g)];
  assert.deepEqual(buttons.map(b => b[1]), ['btn-play', 'btn-back', 'btn-fwd', 'btn-live', 'btn-mute', 'qual-btn', 'btn-pip', 'btn-fs']);
  const names = {};
  for (const [, id, attrs] of buttons) {
    const label = attrs.match(/aria-label="([^"]+)"/), title = attrs.match(/title="([^"]+)"/);
    assert.ok(label && title, id);
    names[id] = [label[1], title[1]];
  }
  assert.deepEqual(names, {
    'btn-play': ['播放', '播放 (Space / K)'], 'btn-back': ['倒退 10 秒', '倒退 10 秒 (← / J)'],
    'btn-fwd': ['快轉 10 秒', '快轉 10 秒 (→ / L)'], 'btn-live': ['直播中', '直播中'],
    'btn-mute': ['靜音', '靜音 (M)'], 'qual-btn': ['畫質選單', '畫質'],
    'btn-pip': ['子母畫面', '子母畫面 (I)'], 'btn-fs': ['全螢幕', '全螢幕 (F)'],
  });
  // The seek buttons say what the seek toast says.
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  assert.ok(script.includes('`倒退 ${-total} 秒`') && script.includes('`快轉 ${total} 秒`'));
  // An error interrupts; the seek and volume toast and the retry line wait their turn.
  assert.match(html, /<div id="error-box" role="alert">/);
  assert.match(html, /<div id="seek-toast" role="status"><\/div>/);
  // The menu speaks the page's language.
  const qualitySource = fs.readFileSync(`${__dirname}/static/player/quality.mjs`, 'utf8');
  assert.ok(qualitySource.includes("activeHeight ? `自動 (${activeHeight}p)` : '自動'"));
  assert.ok(qualitySource.includes('`畫質選單，已指定 ${pinned}p`'));
  assert.ok(!/['`]Auto\b/.test(script) && !/['`]Auto\b/.test(qualitySource));
});

test('Home and End on the progress bar go to the start and the end of what can be played', () => {
  let handler;
  const seeks = [], shown = [];
  const page = pageFunctions(['seekToFraction'], {
    isLive: false, video: { duration: 120 }, player: { seekRange: () => ({ start: 300, end: 420 }) },
    playback: { seek: to => seeks.push(to) }, console: { warn() {} },
    progWrap: { addEventListener: (type, fn) => { assert.equal(type, 'keydown'); handler = fn; } },
    showControls: lock => shown.push(lock),
  });
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  vm.runInContext(script.match(/progWrap\.addEventListener\('keydown', e => \{[\s\S]*?\n\}\);\n/)[0], page);
  const press = (key, mods = {}) => {
    let prevented = false;
    handler({ key, ctrlKey: false, metaKey: false, altKey: false, ...mods, preventDefault() { prevented = true; } });
    return prevented;
  };
  assert.equal(press('Home'), true); assert.equal(press('End'), true);
  assert.deepEqual(seeks.splice(0), [0, 120]); assert.deepEqual(shown.splice(0), [false, false]);
  // A live channel's bar spans its seek range; End is the live edge.
  page.isLive = true;
  press('Home'); press('End');
  assert.deepEqual(seeks.splice(0), [300, 420]); shown.length = 0;
  // Other keys and modified ones are not the bar's.
  for (const [key, mods] of [['ArrowLeft', {}], ['PageUp', {}], ['Home', { metaKey: true }], ['End', { ctrlKey: true }], ['Home', { altKey: true }]]) {
    assert.equal(press(key, mods), false, key);
  }
  assert.deepEqual(seeks, []);
  // A seek range that cannot be read is a seek that did not happen.
  page.player = { seekRange() { throw new Error('no range'); } };
  assert.equal(press('End'), true); assert.deepEqual([seeks, shown], [[], []]);
  // With nothing loaded the key is still the bar's, and nothing else happens.
  page.playback = null;
  assert.equal(press('Home'), true); assert.deepEqual(shown, []);
});

test('a drag on the progress bar still seeks to the fraction under the pointer', () => {
  const seeks = [], tips = [];
  const progFill = { style: {} }, progThumb = { style: {} };
  const page = pageFunctions(['seekToFraction', 'seekFromPointer'], {
    isLive: false, video: { duration: 200 }, playback: { seek: to => seeks.push(to) }, progFill, progThumb,
    progressPoint: x => (x < 0 ? null : { pct: x / 1000 }), updateProgressTooltip: x => tips.push(x),
  });
  page.seekFromPointer(250);
  assert.deepEqual([seeks, progFill.style.width, progThumb.style.left, tips], [[50], '25%', '25%', [250]]);
  page.seekFromPointer(-1);
  page.playback = null; page.seekFromPointer(500);
  assert.deepEqual([seeks, progFill.style.width, tips], [[50], '25%', [250]]);
});

// The page's handling of iOS's own fullscreen player, with a clock and a video
// whose play() succeeds or is refused.
function nativeFullscreen({ playback = true, refuse = false } = {}) {
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  const state = script.match(/const NATIVE_EXIT_PAUSE_BEFORE = \d+;\nconst NATIVE_EXIT_PAUSE_AFTER = \d+;\nlet lastPausedAt = -Infinity;[^\n]*\nlet undoPausesUntil = 0;[^\n]*\n/)[0];
  // The clock starts near zero: a page can be this young.
  const h = { now: 0, plays: 0, shown: [], video: { paused: false, ended: false } };
  const page = pageFunctions(['resumeAfterNativeExit', 'handleNativeFullscreen'], {
    performance: { now: () => h.now }, video: h.video, showControls: lock => h.shown.push(lock),
    playback: playback ? { play(hint) {
      assert.equal(hint, false, 'a resume must not fall back to muted playback');
      h.plays++;
      if (!refuse) h.video.paused = false;
      return Promise.resolve({ ok: !refuse });
    } } : null,
  });
  // The page declares these with let and const; var makes them the context's.
  vm.runInContext(state.replace(/^(const|let) /gm, 'var '), page);
  h.page = page;
  h.at = (ms, type) => {
    h.now = ms;
    if (type === 'pause') h.video.paused = true;
    if (type === 'play') h.video.paused = false;
    else page.handleNativeFullscreen(type);
  };
  return h;
}

test('leaving the iPhone fullscreen player does not leave the video paused', async () => {
  let h = nativeFullscreen();
  const before = h.page.NATIVE_EXIT_PAUSE_BEFORE, after = h.page.NATIVE_EXIT_PAUSE_AFTER;
  assert.deepEqual([before, after], [500, 1500]);
  h.at(0, 'webkitbeginfullscreen');
  // What iOS 18.5 does on ✕: a pause, the exit a few ms later, and a second
  // pause about 450 ms after it. Both pauses are undone.
  h.at(5000, 'pause'); h.at(5006, 'webkitendfullscreen');
  assert.equal(h.plays, 1);
  h.at(5450, 'pause');
  assert.equal(h.plays, 2);
  await settle();
  assert.deepEqual(h.shown, [false, false], 'the controls go back to hiding themselves');
  // After the exit has settled a pause is the viewer's.
  h.at(5006 + after, 'pause');
  assert.equal(h.plays, 2);
  // A second visit to fullscreen, left just inside the limit; the pause that
  // follows is counted from the exit, not from the pause before it.
  h.at(8000, 'play'); h.at(9000, 'webkitbeginfullscreen');
  h.at(10000, 'pause'); h.at(10000 + before - 1, 'webkitendfullscreen');
  assert.equal(h.plays, 3);
  h.at(10000 + before - 1 + after - 1, 'pause');
  assert.equal(h.plays, 4);
  // Swiped away: the exit comes first, while the video still plays, and the
  // pause about 250 ms later.
  h = nativeFullscreen();
  h.at(100, 'webkitbeginfullscreen'); h.at(300, 'webkitendfullscreen');
  assert.equal(h.plays, 0, 'nothing to resume while it plays');
  h.at(560, 'pause');
  assert.equal(h.plays, 1);
  h.at(300 + after, 'pause');
  assert.equal(h.plays, 1);
  // The same after a pause and a play inside fullscreen.
  h = nativeFullscreen();
  h.at(0, 'webkitbeginfullscreen'); h.at(1000, 'pause'); h.at(1200, 'play'); h.at(1300, 'webkitendfullscreen');
  assert.equal(h.plays, 0);
  h.at(1560, 'pause');
  assert.equal(h.plays, 1);
});

test('a pause the viewer made stays: inside fullscreen, or on the page right after leaving it', () => {
  // Paused in the system player, then closed later.
  let h = nativeFullscreen();
  h.at(0, 'webkitbeginfullscreen'); h.at(2000, 'pause'); h.at(2000 + h.page.NATIVE_EXIT_PAUSE_BEFORE, 'webkitendfullscreen');
  assert.equal(h.plays, 0);
  h.at(2600, 'play'); h.at(2900, 'pause');
  assert.equal(h.plays, 0, 'nothing to undo after an exit that was not resumed');
  // Resumed after ✕, then the viewer touches the page and pauses within the window.
  h = nativeFullscreen();
  h.at(0, 'webkitbeginfullscreen'); h.at(3000, 'pause'); h.at(3004, 'webkitendfullscreen');
  assert.equal(h.plays, 1);
  h.at(3300, 'input'); h.at(3350, 'pause');
  assert.equal(h.plays, 1);
  // Paused on the page, then into fullscreen and out: that pause was not the exit's.
  h = nativeFullscreen();
  h.at(1000, 'pause'); assert.equal(h.plays, 0);
  h.at(1100, 'webkitbeginfullscreen'); h.at(1300, 'webkitendfullscreen');
  assert.equal(h.plays, 0);
  // The video ran out as fullscreen closed: playing it again would start it over.
  h = nativeFullscreen();
  h.at(0, 'webkitbeginfullscreen'); h.at(900, 'webkitendfullscreen');
  h.video.ended = true; h.at(1000, 'pause');
  assert.equal(h.plays, 0);
});

test('a refused resume after leaving fullscreen leaves the page as it was', async () => {
  const refused = nativeFullscreen({ refuse: true });
  refused.at(0, 'webkitbeginfullscreen'); refused.at(1000, 'pause'); refused.at(1004, 'webkitendfullscreen');
  await settle();
  assert.deepEqual([refused.plays, refused.shown], [1, []]);
  const unloaded = nativeFullscreen({ playback: false });
  unloaded.at(0, 'webkitbeginfullscreen'); unloaded.at(1000, 'pause'); unloaded.at(1004, 'webkitendfullscreen');
  // The page listens for exactly what the handler understands.
  const html = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  assert.ok(html.includes(`for (const type of ['webkitbeginfullscreen', 'webkitendfullscreen', 'pause']) {\n  video.addEventListener(type, () => handleNativeFullscreen(type));\n}`));
  assert.ok(html.includes(`for (const type of ['pointerdown', 'keydown']) {\n  document.addEventListener(type, () => handleNativeFullscreen('input'), true);\n}`));
});

test("the player sets its text in the admin UI's font stack", () => {
  const css = fs.readFileSync(`${__dirname}/static/admin/admin.css`, 'utf8');
  const html = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
  const stack = css.match(/--font:\s*([^;]+);/)[1];
  const body = html.match(/html, body \{[^}]*font-family:\s*([^;]+);/)[1];
  assert.equal(body, stack);
  // Its buttons carry words too, and a button does not inherit a font.
  assert.match(html, /\nbutton \{ font-family: inherit; \}\n/);
});

const qualityModule = import('./static/player/quality.mjs');
const variant = (id, height, more = {}) =>
  ({ id, height, bandwidth: height * 1000, language: 'en', active: false, ...more });
const mapStorage = (initial = {}) => {
  const map = new Map(Object.entries(initial));
  return { map, getItem: k => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => { map.set(k, v); }, removeItem: k => { map.delete(k); } };
};
const QKEY = 'sluice.player.quality.c1';
async function qualityHarness(t, { tracks = [], storage = mapStorage() } = {}) {
  const { createQuality } = await qualityModule;
  t.mock.method(console, 'warn', () => {});
  const player = new Player();
  player.tracks = tracks;
  const quality = createQuality({ player, storage, key: QKEY });
  return { player, storage, quality, abr: () => player.configs.map(c => c.abr.enabled) };
}
const ladder = () => [variant(1, 480), variant(2, 720, { active: true }), variant(3, 1080)];

test('Quality preference: automatic by default, and the view says what is playing', async t => {
  const h = await qualityHarness(t, { tracks: ladder() });
  h.quality.loaded(true);
  assert.deepEqual(h.abr(), [true]);
  assert.deepEqual(h.player.selections, []);
  assert.deepEqual(h.quality.view(), {
    items: [
      { label: '自動 (720p)', height: null, checked: true },
      { label: '1080p', height: 1080, checked: false },
      { label: '720p', height: 720, checked: false },
      { label: '480p', height: 480, checked: false },
    ],
    badge: '720', pinned: false, buttonLabel: '畫質選單，自動，目前 720p',
  });
  const idle = await qualityHarness(t, { tracks: [variant(1, 480)] });
  idle.quality.loaded(true);
  const view = idle.quality.view();
  assert.deepEqual([view.items[0].label, view.badge, view.buttonLabel], ['自動', '', '畫質選單，自動']);
});

test('Quality preference: choosing a height turns ABR off and selects it, keeping the choice', async t => {
  const h = await qualityHarness(t, { tracks: ladder() });
  h.quality.loaded(true);
  h.quality.choose(1080);
  assert.deepEqual(h.abr(), [true, false]);
  assert.deepEqual(h.player.selections.map(s => [s.track.id, s.clearBuffer, s.safeMargin]), [[3, true, 3]]);
  assert.equal(h.storage.map.get(QKEY), '1080');
  const view = h.quality.view();
  assert.equal(view.badge, '1080');
  assert.equal(view.pinned, true);
  assert.equal(view.buttonLabel, '畫質選單，已指定 1080p');
  assert.deepEqual(view.items.map(i => i.checked), [false, true, false, false]);
});

test('Quality preference: a height means the variant with the audio being heard', async t => {
  const tracks = [
    variant(1, 720, { language: 'fr', active: true }),
    variant(2, 1080, { language: 'en', bandwidth: 9000 }),
    variant(3, 1080, { language: 'fr', bandwidth: 2000 }),
    variant(4, 1080, { language: 'fr', bandwidth: 3000 }),
  ];
  const h = await qualityHarness(t, { tracks });
  h.quality.choose(1080);
  assert.deepEqual(h.player.selections.map(s => s.track.id), [4]);
});

test('Quality preference: a saved height comes back on the first load only', async t => {
  const h = await qualityHarness(t, { tracks: ladder(), storage: mapStorage({ [QKEY]: '720' }) });
  h.quality.loaded(true);
  assert.deepEqual(h.abr(), [false]);
  assert.deepEqual(h.player.selections.map(s => [s.track.id, s.clearBuffer, s.safeMargin]), [[2, false, undefined]]);
  h.storage.map.set(QKEY, '480');
  h.quality.loaded(false);
  assert.deepEqual(h.player.selections.map(s => s.track.id), [2, 2]);
});

test('Quality preference: a saved height the channel does not offer is dropped', async t => {
  const h = await qualityHarness(t, { tracks: ladder(), storage: mapStorage({ [QKEY]: '2160' }) });
  h.quality.loaded(true);
  assert.equal(h.storage.map.has(QKEY), false);
  assert.deepEqual(h.abr(), [true]);
  assert.equal(h.quality.view().pinned, false);
  for (const bad of ['abc', '0', '-720']) {
    const g = await qualityHarness(t, { tracks: ladder(), storage: mapStorage({ [QKEY]: bad }) });
    g.quality.loaded(true);
    assert.deepEqual(g.abr(), [true], bad);
  }
});

test('Quality preference: a pinned height survives its own disappearance', async t => {
  const h = await qualityHarness(t, { tracks: ladder() });
  h.quality.loaded(true);
  h.quality.choose(1080);
  h.player.selections.length = 0;
  h.player.tracks = [variant(1, 480), variant(2, 720, { active: true })];
  h.quality.tracksChanged();
  assert.equal(h.abr().at(-1), false);
  assert.deepEqual(h.player.selections, []);
  const view = h.quality.view();
  assert.deepEqual(view.items.map(i => i.checked), [false, false, false]);
  assert.equal(view.badge, '1080');
  h.player.tracks = ladder();
  h.quality.tracksChanged();
  assert.deepEqual(h.player.selections.map(s => [s.track.id, s.clearBuffer]), [[3, false]]);
});

test('Quality preference: a choice made while reconnecting is recorded and applied after the load', async t => {
  const h = await qualityHarness(t, { tracks: ladder() });
  h.quality.loaded(true);
  h.player.configs.length = 0;
  h.quality.unloaded();
  h.player.tracks = [];
  h.quality.choose(720);
  assert.deepEqual(h.player.configs, []);
  assert.deepEqual(h.player.selections, []);
  assert.equal(h.storage.map.get(QKEY), '720');
  const view = h.quality.view();
  assert.deepEqual(view.items.map(i => [i.height, i.checked]), [[null, false], [1080, false], [720, true], [480, false]]);
  h.player.tracks = ladder();
  h.quality.loaded(false);
  assert.deepEqual(h.player.selections.map(s => [s.track.id, s.clearBuffer]), [[2, false]]);
});

test('Quality preference: choosing automatic after a height turns ABR on and forgets the saved height', async t => {
  const h = await qualityHarness(t, { tracks: ladder() });
  h.quality.loaded(true);
  h.quality.choose(1080);
  assert.equal(h.storage.map.get(QKEY), '1080');
  h.quality.choose(null);
  assert.equal(h.abr().at(-1), true);
  assert.equal(h.storage.map.has(QKEY), false);
  assert.equal(h.quality.view().pinned, false);
});

test('Quality preference: a storage that throws, or none, never stops the preference', async t => {
  const boom = () => { throw new Error('storage'); };
  for (const storage of [{ getItem: boom, setItem: boom, removeItem: boom }, null]) {
    const h = await qualityHarness(t, { tracks: ladder(), storage });
    h.quality.loaded(true);
    h.quality.choose(1080);
    assert.deepEqual(h.player.selections.map(s => s.track.id), [3]);
    assert.equal(h.quality.view().pinned, true);
    h.quality.choose(null);
    assert.equal(h.abr().at(-1), true);
    assert.equal(h.quality.view().pinned, false);
  }
});

test('Quality preference: tracks that cannot be read give no view and no exception', async t => {
  const h = await qualityHarness(t, { tracks: ladder() });
  h.quality.loaded(true);
  h.player.tracksError = new Error('unloaded');
  h.player.configs.length = 0;
  assert.equal(h.quality.view(), null);
  assert.doesNotThrow(() => h.quality.choose(1080));
  assert.doesNotThrow(() => h.quality.tracksChanged());
  assert.deepEqual(h.player.configs, []);
  assert.deepEqual(h.player.selections, []);
});

test('Quality preference: a height the current tracks do not offer turns ABR off and selects nothing', async t => {
  const h = await qualityHarness(t, { tracks: [variant(1, 480), variant(2, 720, { active: true })] });
  h.quality.loaded(true);
  h.quality.choose(1080);
  assert.equal(h.abr().at(-1), false);
  assert.deepEqual(h.player.selections, []);
  assert.equal(h.quality.view().pinned, true);
  assert.equal(h.storage.map.get(QKEY), '1080');
});

// Through createPlayback: the module is wired to the lifecycle, not just correct.
const qualityEvents = h => h.events.filter(e => e.type === 'quality');

test('playback emits the quality view before loaded, and restores a saved height', async t => {
  const { createPlayback } = await playbackModule;
  t.mock.method(console, 'warn', () => {});
  t.mock.method(console, 'error', () => {});
  const clock = new Clock(), player = new Player(), video = new Video(), events = [];
  player.tracks = ladder();
  const storage = mapStorage({ [QKEY]: '1080' });
  const playback = createPlayback({
    player, video, clock, quality: { storage, key: QKEY },
    context: { dragging: () => false, hidden: () => false },
    source: async () => ({ manifestURL: '/channel/master.m3u8', drmServers: {} }),
    onEvent: event => events.push(event),
  });
  t.after(() => playback.dispose());
  await playback.start();
  const types = events.map(e => e.type);
  assert.ok(types.indexOf('quality') >= 0 && types.indexOf('quality') < types.indexOf('loaded'));
  assert.deepEqual(player.selections.map(s => [s.track.id, s.clearBuffer]), [[3, false]]);
  const view = events.findLast(e => e.type === 'quality').view;
  assert.equal(view.pinned, true);
  assert.equal(view.badge, '1080');
});

test('chooseQuality waits for a reconnect to finish loading, and applies at once otherwise', async t => {
  const h = await harness(t);
  h.player.tracks = ladder();
  await h.playback.start();
  h.playback.chooseQuality(1080);
  assert.deepEqual(h.player.selections.map(s => [s.track.id, s.clearBuffer, s.safeMargin]), [[3, true, 3]]);
  assert.equal(qualityEvents(h).at(-1).view.badge, '1080');
  h.player.selections.length = 0;
  const reload = deferred();
  h.player.loadHandler = async () => { await reload.promise; };
  h.player.emit('error', { severity: 2, code: 1001 });
  await settle(); await h.clock.advance(5000);
  assert.equal(h.state().phase, 'recovering');
  h.playback.chooseQuality(480);
  assert.deepEqual(h.player.selections, []);
  reload.resolve(); await settle(); await h.clock.advance(5000);
  assert.equal(h.state().phase, 'ready');
  assert.deepEqual(h.player.selections.map(s => [s.track.id, s.clearBuffer]), [[1, false]]);
});

test('the player events that change the quality view produce one, until dispose', async t => {
  const h = await harness(t);
  h.player.tracks = ladder();
  await h.playback.start();
  for (const type of ['trackschanged', 'adaptation', 'variantchanged']) {
    const before = qualityEvents(h).length;
    h.player.emit(type);
    assert.equal(qualityEvents(h).length, before + 1, type);
  }
  await h.playback.dispose();
  const after = qualityEvents(h).length;
  for (const type of ['trackschanged', 'adaptation', 'variantchanged']) h.player.emit(type);
  h.playback.chooseQuality(720);
  assert.equal(qualityEvents(h).length, after);
});
