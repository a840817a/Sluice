// Run with: node --test internal/web/player_test.cjs
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const { domHarness, fakeEl, deferred } = require('./domharness.cjs');
const playbackModule = import('./static/player/playback.mjs');
const timelineModule = import('./static/player/timeline.mjs');
const settle = async () => { for (let i = 0; i < 30; i++) await Promise.resolve(); };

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
  configure(config) {
    this.configs.push(config);
    if (config.abr) this.abrEnabled = config.abr.enabled;
    if (config.preferredAudio) this.preferredAudio = config.preferredAudio;
  }
  tracks = [];
  selections = [];
  tracksError = null;
  getVariantTracks() { if (this.tracksError) throw this.tracksError; return this.tracks; }
  // Text tracks as Shaka lists them. Selecting one (or null) fires what Shaka
  // fires, and a load or an unload leaves the text off, as Shaka does.
  textTracks = [];
  textSelections = [];
  textError = null;
  getTextTracks() { if (this.textError) throw this.textError; return this.textTracks; }
  selectTextTrack(track) {
    this.textSelections.push(track ? track.id : null);
    for (const t of this.textTracks) t.active = !!track && t.id === track.id;
    this.emit('textchanged'); this.emit('trackschanged');
  }
  selectVariantTrack(track, clearBuffer, safeMargin) {
    this.selections.push({ track, clearBuffer, safeMargin });
    if (this.av) { this.activate(track); this.emit('variantchanged'); }
  }
  // Audio tracks as Shaka lists them. With av (see avStream) the audio and the
  // variants are one model, as in Shaka 5.3.7: a load starts on the audio the
  // preferred language and role mean, else the first, at the highest height,
  // and an audio switch keeps the playing height; audioResetsHeight makes it
  // drop to the lowest one instead, for a Shaka that did.
  audioTracks = [];
  audioSelections = [];
  audioError = null;
  av = false;
  abrEnabled = true;
  preferredAudio = null;
  audioResetsHeight = false;
  ignoresPreferredAudio = false;
  getAudioTracks() { if (this.audioError) throw this.audioError; return this.audioTracks; }
  selectAudioTrack(track) {
    const index = this.audioTracks.indexOf(track);
    if (index < 0) throw new Error('not a track of this player');
    this.audioSelections.push(index);
    if (!this.av) { this.audioTracks.forEach((a, i) => { a.active = i === index; }); this.emit('variantchanged'); this.emit('audiotrackschanged'); return; }
    const heights = this.tracks.map(v => v.height);
    const height = this.audioResetsHeight ? Math.min(...heights) : this.tracks.find(v => v.active).height;
    this.activate(this.tracks.find(v => v.audio === index && v.height === height));
    this.emit('variantchanged'); this.emit('audiotrackschanged');
  }
  activate(variant) {
    for (const v of this.tracks) v.active = v === variant;
    if (this.av) this.audioTracks.forEach((a, i) => { a.active = i === variant.audio; });
  }
  startVariants() {
    // Shaka takes the first preference that some track meets: its language and, when it names one, its role.
    let found = null;
    for (const want of this.ignoresPreferredAudio ? [] : this.preferredAudio || []) {
      found = this.audioTracks.find(a => (a.language || '').toLowerCase().split('-')[0] === want.language.toLowerCase().split('-')[0]
        && (!want.role || a.roles.includes(want.role)));
      if (found) break;
    }
    const audio = this.audioTracks.indexOf(found || this.audioTracks[0]);
    this.activate(this.tracks.find(v => v.audio === audio && v.height === Math.max(...this.tracks.map(x => x.height))));
  }
  isLive() { return this.live; }
  seekRange() { return this.range; }
  async load(url, start) {
    this.loads.push({ url, start });
    this.emit('manifestparsed');
    for (const t of this.textTracks) t.active = false;
    await this.loadHandler(this.loads.length);
    if (this.av) this.startVariants();
    this.video.currentTime = start ?? 0;
  }
  async unload() { this.unloads++; this.video.pause(); for (const t of this.textTracks) t.active = false; }
  async destroy() { this.destroys++; }
}
async function harness(t, { live = false, source, onEvent, tracks, quality } = {}) {
  const { createPlayback } = await playbackModule;
  t.mock.method(console, 'warn', () => {});
  t.mock.method(console, 'error', () => {});
  const clock = new Clock(), player = new Player(), video = new Video(), events = [];
  const context = { isDragging: false, isHidden: false,
    dragging() { return this.isDragging; }, hidden() { return this.isHidden; } };
  player.live = live;
  const playback = createPlayback({
    player, video, clock, context, ...(tracks && { tracks }), ...(quality && { quality }),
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
  assert.deepEqual([h.state().ready, h.state().loading], [true, false]);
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
  assert.deepEqual([h.state().ready, h.state().loading], [true, false]);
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
  assert.equal(h.state().loading, false);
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
  assert.deepEqual([h.state().ready, h.state().loading, h.state().retrying], [true, false, false]);
  // A page that goes away between two attempts is no longer loading or retrying.
  const gone = await harness(t);
  gone.player.loadHandler = async () => { throw new Error('offline'); };
  gone.playback.start(); await settle();
  assert.equal(gone.state().retrying, true);
  await gone.playback.dispose();
  assert.deepEqual([gone.state().loading, gone.state().retrying], [false, false]);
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
  assert.deepEqual([h.state().loading, h.state().retrying], [false, false]);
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
  assert.equal(h.state().loading, false);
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
  assert.deepEqual([h.state().loading, h.state().retrying], [true, true]);
  await h.clock.advance(1000); reload.resolve(); await settle();
  assert.deepEqual([h.state().ready, h.state().loading, h.state().retrying], [true, false, false]);
});

test('runtime recovery stops after six attempts and shows a retryable error', async t => {
  const h = await harness(t);
  await h.playback.start();
  h.player.loadHandler = async () => { throw new Error('offline'); };
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(200000);
  assert.equal(h.player.unloads, 6);
  assert.equal(h.player.loads.length, 31);
  assert.equal(h.state().loading, false);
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
    assert.deepEqual([h.state().loading, h.state().retrying, h.state().busy], [false, false, false]); assert.equal(h.clock.timers.size, 0);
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


// ── The player page, whole ──────────────────────────────────────────────────
// pageHarness runs all of static/player/page.js on a document built from
// player.html's own <body>, with a fake playback in place of playback.mjs (the
// real taps.mjs and keys.mjs). A test sends playback events in and reads the
// DOM, or sends DOM events in and reads the calls playback received. The page
// starts the way a browser starts it: the script runs, the health request is
// answered, DOMContentLoaded is dispatched. Nothing here calls a page function.
const PLAYER_HTML = fs.readFileSync(`${__dirname}/static/player.html`, 'utf8');
const PLAYER_BODY = PLAYER_HTML.slice(PLAYER_HTML.indexOf('<body>') + 6, PLAYER_HTML.indexOf('<script type="module"'));

// What the page's markup attributes set on an element, besides the attribute.
const MARKUP_PROPS = {
  id: (e, v) => { e.id = v; }, class: (e, v) => v.split(/\s+/).forEach(c => e.classList.add(c)),
  hidden: e => { e.hidden = true; }, title: (e, v) => { e.title = v; }, value: (e, v) => { e.value = v; },
  type: (e, v) => { e.type = v; }, tabindex: (e, v) => { e.tabIndex = Number(v); },
  style: (e, v) => v.split(';').filter(Boolean).forEach(d => { const [k, x] = d.split(':'); e.style[k.trim()] = x.trim(); }),
};
// Builds elements from markup: tag, attributes and nesting come from the text.
// Enough for player.html (no entities, no '>' inside an attribute); returns a
// root holding the top-level elements.
function parseMarkup(html, make) {
  const root = make('#root'), open = [root], VOID = new Set(['path', 'input']);
  for (const [, close, tag, attrs, selfClosed, text] of html.matchAll(/<!--[\s\S]*?-->|<(\/?)([a-z][\w-]*)([^>]*?)(\/?)>|([^<]+)/g)) {
    if (text !== undefined) { if (text.trim()) open.at(-1).textContent += text.trim(); continue; }
    if (!tag) continue; // a comment
    if (close) { open.pop(); continue; }
    const el = make(tag);
    for (const [, name, value = ''] of attrs.matchAll(/([\w-]+)(?:="([^"]*)")?/g)) {
      el.setAttribute(name, value);
      MARKUP_PROPS[name]?.(el, value);
    }
    open.at(-1).appendChild(el);
    if (!selfClosed && !VOID.has(tag)) open.push(el);
  }
  return root;
}

// An element matches a comma-separated list of #id, .class and tag selectors.
const matchesSelector = (el, selector) => selector.split(',').some(part => {
  const s = part.trim();
  return s[0] === '#' ? el.id === s.slice(1) : s[0] === '.' ? el.classList.contains(s.slice(1)) : el.tag === s;
});
const NO_BUBBLE = new Set(['pause', 'play', 'volumechange', 'webkitbeginfullscreen', 'webkitendfullscreen',
  'enterpictureinpicture', 'leavepictureinpicture', 'pointerenter', 'pointerleave', 'mouseleave']);
// What document and window are: handlers by type, the capture ones apart.
function eventTarget() {
  const target = { handlers: {}, captured: {} };
  target.addEventListener = (type, fn, options) => {
    const into = options === true || options?.capture ? target.captured : target.handlers;
    (into[type] ||= []).push(fn);
  };
  return target;
}

async function pageHarness(t, {
  health = { title: 'Channel One', running: true, manifest_url: '/v1/channels/c1/manifest.m3u8', drm: { playready: false, widevine: false } },
  healthFails = false, supported = true, pip = false, real = false, deferStart = false, refusePlay = false, liveSource = false,
  storage = mapStorage(), textTracks = () => [], audioTracks = () => [],
} = {}) {
  const { SourceUnavailable } = await playbackModule, timeline = await timelineModule;
  const { createSurfaceTaps } = await tapsModule, { createShortcuts } = await keysModule;
  const clock = new Clock(), frames = [], warnings = [], players = [], calls = [];
  const window = eventTarget(), document = eventTarget();
  Object.assign(document, { title: '', hidden: false, activeElement: null, fullscreenElement: null,
    pictureInPictureElement: null, pictureInPictureEnabled: pip });
  const ids = new Map();
  const pageEl = tag => {
    const e = fakeEl(tag), classes = new Set();
    let html = '';
    Object.assign(e, { isFakeEl: true, tagName: tag.toUpperCase(), style: {}, tabIndex: -1, id: '', title: '',
      isContentEditable: false, clientWidth: 0, rect: { left: 0, top: 0, width: 0, height: 0 }, captures: [],
      classList: { add: x => classes.add(x), remove: x => classes.delete(x), contains: x => classes.has(x),
        toggle(x, on) { if (on === undefined ? !classes.has(x) : on) classes.add(x); else classes.delete(x); } },
      focus() { document.activeElement = e; },
      contains(n) { for (let x = n; x; x = x.parent) if (x === e) return true; return false; },
      closest(selector) { for (let x = e; x && x.isFakeEl; x = x.parent) if (matchesSelector(x, selector)) return x; return null; },
      querySelectorAll(selector) {
        const out = [];
        const walk = n => n.children.forEach(c => { if (matchesSelector(c, selector)) out.push(c); walk(c); });
        walk(e);
        return out;
      },
      getBoundingClientRect: () => e.rect,
      setPointerCapture(id) { e.captures.push(['set', id]); },
      releasePointerCapture(id) { e.captures.push(['release', id]); },
      removeEventListener(type, fn) {
        e.handlers[type] = (e.handlers[type] || []).filter(x => x !== fn);
        e.listeners[type] = e.handlers[type].at(-1);
      },
    });
    Object.defineProperties(e, {
      className: { get: () => [...classes].join(' '), set: v => { classes.clear(); v.split(/\s+/).filter(Boolean).forEach(c => classes.add(c)); }, configurable: true },
      firstElementChild: { get: () => e.children[0] || null },
      innerHTML: { get: () => html, configurable: true,
        set(v) { html = v; e.children = []; if (v) parseMarkup(v, pageEl).children.forEach(c => e.appendChild(c)); } },
    });
    return e;
  };
  const body = parseMarkup(PLAYER_BODY, pageEl);
  const index = n => { if (n.id) ids.set(n.id, n); n.children.forEach(index); };
  index(body);
  body.parent = document;
  const el = id => {
    if (!ids.has(id)) throw new Error(`player.html declares no element with id ${id}`);
    return ids.get(id);
  };
  document.getElementById = el;
  document.createElement = pageEl;

  // Events go the way a browser sends them: capturing handlers of window and
  // document, then the target and its ancestors, then document and window.
  const fire = (target, type, init = {}) => {
    if (typeof target === 'string') target = el(target);
    const event = { type, target, defaultPrevented: false, stopped: false,
      preventDefault() { this.defaultPrevented = true; }, stopPropagation() { this.stopped = true; }, ...init };
    const chain = [];
    if (target !== window && target !== document) for (let n = target; n && n.isFakeEl; n = n.parent) chain.push(n);
    if (target !== window) chain.push(document);
    chain.push(window);
    for (const n of [window, document]) if (chain.includes(n)) for (const fn of [...(n.captured[type] || [])]) fn.call(n, event);
    for (const [i, n] of chain.entries()) {
      if (i && (NO_BUBBLE.has(type) || init.bubbles === false)) break;
      for (const fn of [...(n.handlers[type] || [])]) fn.call(n, event);
      if (event.stopped) break;
    }
    return event;
  };

  // The video: media properties and methods, and the events a real one sends.
  const video = el('video');
  let muted = false, volume = 1;
  Object.defineProperties(video, {
    muted: { get: () => muted, set(v) { if (v !== muted) { muted = v; fire(video, 'volumechange'); } }, configurable: true },
    volume: { get: () => volume, set(v) { if (v !== volume) { volume = v; fire(video, 'volumechange'); } }, configurable: true },
  });
  Object.assign(video, { paused: true, ended: false, seeking: false, readyState: 4, currentTime: 0, duration: 100, pauses: 0, buffered: { length: 0, end: () => 0 },
    async play() { video.paused = false; fire(video, 'play'); fire(video, 'playing'); },
    pause() { video.paused = true; video.pauses++; fire(video, 'pause'); },
  });
  if (pip) video.requestPictureInPicture = async () => { calls.push(['requestPictureInPicture']); };

  // The fake playback: it records what the page asks of it, and the test
  // sends it events through the page's own onEvent.
  let options = null, playbackLive = false;
  const playbackFake = {
    SourceUnavailable,
    createPlayback(o) {
      options = o;
      return {
        // Only the numbers the test set: the fake Shaka's range, the fake video
        // and the live flag of the last state event. No rule of the bar.
        timeline() {
          try {
            const range = playbackLive ? players[0].seekRange() : { start: 0, end: video.duration };
            const buffered = video.buffered;
            return { live: playbackLive, start: range.start, end: range.end, position: video.currentTime,
              bufferedEnd: buffered.length ? buffered.end(buffered.length - 1) : null };
          } catch (_) { return null; }
        },
        async start() { calls.push(['start']); },
        async play(hint) { calls.push(['play', hint]); if (!refusePlay) video.paused = false; return { ok: !refusePlay }; },
        seek(to) { calls.push(['seek', to]); video.currentTime = to; },
        chooseQuality(height) { calls.push(['chooseQuality', height]); },
        chooseText(id) { calls.push(['chooseText', id]); },
        chooseAudio(key) { calls.push(['chooseAudio', key]); },
        toggleText() { calls.push(['toggleText']); },
        visibilityChanged() { calls.push(['visibilityChanged']); },
        dispose() { calls.push(['dispose']); return Promise.resolve(); },
      };
    },
  };
  const playback = {
    calls,
    get options() { return options; },
    emit: event => { if (event.type === 'state') playbackLive = event.state.live; options.onEvent(event); },
    seeks: () => calls.filter(c => c[0] === 'seek').map(c => c[1]),
    plays: () => calls.filter(c => c[0] === 'play'),
  };

  const health$ = deferred(), fetched = [];
  // A later health request gets what answerHealth last set: null fails it.
  let laterHealth;
  const answerHealth = h => { laterHealth = h; };
  const shaka = { polyfill: { installAll() {} },
    Player: class extends Player { static isBrowserSupported() { return supported; } constructor() { super(); this.live = liveSource; players.push(this); this.textTracks = textTracks(); this.audioTracks = audioTracks(); } } };
  const navigator = { mediaSession: { handlers: {}, setActionHandler(action, fn) { this.handlers[action] = fn; } } };
  const location = { pathname: '/player/c1', reloads: 0, reload() { this.reloads++; } };
  domHarness('player/page.js', {
    document, window, location, navigator, shaka,
    imports: { './playback.mjs': real ? await playbackModule : playbackFake, './taps.mjs': { createSurfaceTaps }, './keys.mjs': { createShortcuts }, './timeline.mjs': timeline },
    fetch: url => {
      fetched.push(url);
      if (fetched.length === 1 || laterHealth === undefined) return health$.promise;
      return laterHealth === null ? Promise.reject(new Error('offline')) : Promise.resolve({ json: async () => laterHealth });
    },
    localStorage: storage, performance: { now: () => clock.now() },
    setTimeout: (fn, delay) => clock.setTimeout(fn, delay), clearTimeout: id => clock.clearTimeout(id),
    requestAnimationFrame: fn => frames.push(fn),
    console: { warn: (...a) => warnings.push(a), error() {}, log() {} },
    HTMLElement: { [Symbol.hasInstance]: x => !!x?.isFakeEl }, Element: { [Symbol.hasInstance]: x => !!x?.isFakeEl },
  });
  const pg = {
    el, fire, clock, document, window, location, navigator, video, storage, playback, fetched, warnings, answerHealth,
    get shakaPlayer() { return players[0]; },
    runFrames() { frames.splice(0).forEach(fn => fn(clock.now())); },
    async settle() { await settle(); if (real) for (let i = 0; i < 20; i++) await new Promise(r => setImmediate(r)); await settle(); },
    async start() {
      if (healthFails) health$.reject(new Error('offline')); else health$.resolve({ json: async () => health });
      fire(document, 'DOMContentLoaded');
      await pg.settle();
    },
  };
  t.after(() => fire(window, 'pagehide'));
  if (!deferStart) await pg.start();
  return pg;
}

// Every change of one class on an element, as true (added) or false (removed).
function watchClass(el, name) {
  const log = [], list = el.classList;
  for (const op of ['add', 'remove', 'toggle']) {
    const original = list[op];
    list[op] = (...args) => {
      const before = list.contains(name);
      const result = original(...args);
      if (list.contains(name) !== before) log.push(list.contains(name));
      return result;
    };
  }
  return log;
}
// Every write to a property of an element, in order.
function watchWrites(el, prop) {
  let value = el[prop];
  const writes = [];
  Object.defineProperty(el, prop, { get: () => value, set(v) { writes.push(v); value = v; }, configurable: true });
  return writes;
}
const LOADING = { live: false, ready: false, busy: false, loading: false, retrying: false };

// The control-row regression remains separate from playback's lifecycle seam.
test('pointer release applies its final position before a queued frame', async t => {
  const pg = await pageHarness(t);
  pg.el('prog-wrap').rect = { left: 0, width: 1000 };
  const pointer = more => ({ pointerId: 1, pointerType: 'mouse', ...more });
  pg.fire('prog-wrap', 'pointerdown', pointer({ button: 0, clientX: 100 }));
  pg.fire('prog-wrap', 'pointermove', pointer({ clientX: 800 }));
  pg.fire('prog-wrap', 'pointerup', pointer({ clientX: 900 }));
  pg.runFrames();
  assert.deepEqual(pg.playback.seeks(), [10, 90]);
});

test('the spinner shows while loading or stalled, with a line of text once a load is being retried', async t => {
  const pg = await pageHarness(t);
  const spinner = pg.el('spinner'), msg = pg.el('spinner-msg'), writes = watchWrites(msg, 'textContent');
  const state = more => pg.playback.emit({ type: 'state', state: { ...LOADING, ...more } });
  const seen = () => [spinner.classList.contains('show'), msg.textContent];
  state({ loading: true });
  assert.deepEqual(seen(), [true, '']);
  state({ loading: true, retrying: true });
  assert.deepEqual(seen(), [true, '正在重新連線…']);
  // The line is a live region: the same words are not written twice, or they
  // would be read out twice.
  state({ loading: true, retrying: true });
  assert.deepEqual(writes, ['正在重新連線…']);
  state({});
  assert.deepEqual(seen(), [false, '']);
  state({ busy: true });
  assert.deepEqual(seen(), [true, '']);
  // A pause leaves the spinner to the state that came with it: a reload goes on while paused.
  state({ loading: true });
  pg.playback.emit({ type: 'pause' });
  assert.equal(spinner.classList.contains('show'), true);
  assert.match(PLAYER_HTML, /<div id="spinner-msg" role="status"><\/div>/);
  assert.match(PLAYER_HTML, /#spinner-msg:empty \{ display: none; \}/);
});

test('an error shows its sentence, the cause as small print, and clears both when playback recovers', async t => {
  const pg = await pageHarness(t);
  const box = pg.el('error-box'), msg = pg.el('error-msg'), detail = pg.el('error-detail'), retry = pg.el('btn-retry');
  const shown = () => [msg.textContent, detail.textContent, retry.hidden, box.classList.contains('show')];
  pg.playback.emit({ type: 'error', message: '影片載入失敗，請稍後再試。', detail: 'Shaka Error 1001' });
  assert.deepEqual(shown(), ['影片載入失敗，請稍後再試。', 'Shaka Error 1001', false, true]);
  pg.playback.emit({ type: 'recovering' });
  assert.deepEqual(shown(), ['', '', false, false]);
  // An error with nothing to add leaves the small print empty, and CSS takes the empty line away.
  pg.playback.emit({ type: 'error', message: '連線中斷' });
  assert.deepEqual([detail.textContent, retry.hidden], ['', false]);
  // A browser Shaka does not support gets its sentence and no retry button.
  const unsupported = await pageHarness(t, { supported: false });
  assert.deepEqual([unsupported.el('error-msg').textContent, unsupported.el('error-detail').textContent,
    unsupported.el('btn-retry').hidden, unsupported.el('error-box').classList.contains('show')],
  ['此瀏覽器不支援 Shaka Player，請改用 Chrome 或 Edge。', '', true, true]);
  assert.match(PLAYER_HTML, /#error-detail:empty \{ display: none; \}/);
  assert.match(PLAYER_HTML, /<div id="error-msg"><\/div>\n    <div id="error-detail"><\/div>/);
});

test('a channel the gateway is not running is reported as such instead of being loaded', async t => {
  const { SourceUnavailable } = await playbackModule;
  const source = async more => (await pageHarness(t, more)).playback.options.source();
  // What the gateway answers for an id it does not run: where it would play, and running false.
  await assert.rejects(source({ health: { channel_id: 'nope', running: false, manifest_url: '/v1/channels/nope/manifest.mpd', drm: { playready: true, widevine: true } } }),
    err => err instanceof SourceUnavailable && err.message === '找不到這個頻道，或頻道已停止。');
  // Compared as JSON: the object comes from another realm.
  assert.equal(JSON.stringify(await source({ health: { running: true, manifest_url: '/m.mpd', drm: { playready: false, widevine: true } } })),
    JSON.stringify({ manifestURL: '/m.mpd', drmServers: { 'com.widevine.alpha': '/v1/channels/c1/license/widevine' } }));
  // No answer at all (the fetch failed) is a load failure, not a missing channel.
  await assert.rejects(source({ healthFails: true }), err => !(err instanceof SourceUnavailable) && /manifest_url/.test(err.message));
});

const tapsModule = import('./static/player/taps.mjs');

// Taps the video surface the way a device sends them, and reports what they
// did: the toggles (a play or a pause), the seeks, the toast texts, whether the
// unmute happened before any timer fired (browsers can refuse an unmute outside
// the gesture), and how the bars' tap-run class changed.
async function tapTheSurface(t, { hint, muted = hint, paused = false, reveal = false, clicks = 1, gap = 100, touch = false, xs = [] }) {
  const pg = await pageHarness(t), video = pg.video, overlay = pg.el('overlay');
  pg.el('wrap').clientWidth = 1000;
  video.paused = paused; video.currentTime = 100; video.muted = !!muted;
  if (hint) pg.playback.emit({ type: 'autoplay', started: true, muted: true });
  const tapRun = watchClass(overlay, 'tap-run'), toasts = watchWrites(pg.el('seek-toast'), 'textContent');
  const finger = touch || reveal;
  let unmutedInGesture = false;
  for (let i = 0; i < clicks; i++) {
    if (i) await pg.clock.advance(gap);
    if (reveal && i === 0) overlay.classList.add('hidden');
    pg.fire('wrap', 'pointerdown', { pointerType: finger ? 'touch' : 'mouse' });
    if (finger) pg.fire('wrap', 'touchstart');
    pg.fire(video, 'click', { clientX: xs[i] ?? 900 });
    if (i === 0) unmutedInGesture = !video.muted;
  }
  await pg.clock.advance(5000);
  let at = 100;
  const seeks = pg.playback.seeks().map(to => { const delta = to - at; at = to; return delta; });
  return { toggles: pg.playback.plays().length + video.pauses, seeks, toasts, muted: video.muted, unmutedInGesture, tapRun };
}

test('a surface click with the unmute hint up unmutes instead of pausing', async t => {
  const r = await tapTheSurface(t, { hint: true });
  assert.equal(r.muted, false); assert.equal(r.toggles, 0); assert.equal(r.unmutedInGesture, true);
});

test('a surface click leaves a mute the viewer chose alone', async t => {
  const r = await tapTheSurface(t, { hint: false, muted: true });
  assert.equal(r.muted, true); assert.equal(r.toggles, 1);
});

test('the tap that reveals hidden controls also unmutes while the hint is up', async t => {
  const r = await tapTheSurface(t, { hint: true, reveal: true });
  assert.equal(r.muted, false); assert.equal(r.toggles, 0);
});

test('a surface click on a paused video with the hint up resumes it with sound', async t => {
  for (const reveal of [false, true]) {
    const r = await tapTheSurface(t, { hint: true, paused: true, reveal });
    assert.equal(r.muted, false); assert.equal(r.toggles, 1);
  }
});

test('a double click with the hint up unmutes on the first click and seeks', async t => {
  const r = await tapTheSurface(t, { hint: true, clicks: 2 });
  assert.equal(r.muted, false); assert.deepEqual(r.seeks, [10]); assert.equal(r.toggles, 0);
  assert.equal(r.unmutedInGesture, true);
});

test('without the hint a tap that reveals controls still only reveals them', async t => {
  const r = await tapTheSurface(t, { hint: false, muted: false, reveal: true });
  assert.equal(r.toggles, 0);
});

test('every tap after a double tap skips ten more seconds and none of them pauses', async t => {
  for (const [clicks, toast] of [[2, '快轉 10 秒'], [3, '快轉 20 秒'], [4, '快轉 30 秒'], [5, '快轉 40 秒']]) {
    for (const reveal of [false, true]) {
      const r = await tapTheSurface(t, { hint: false, clicks, gap: 200, touch: true, reveal });
      assert.deepEqual(r.seeks, Array(clicks - 1).fill(10), `${clicks} taps`);
      assert.equal(r.toggles, 0, `${clicks} taps`);
      assert.equal(r.toasts.at(-1), toast);
    }
  }
  // The left half goes back, and says so.
  const back = await tapTheSurface(t, { hint: false, clicks: 3, gap: 200, touch: true, xs: [100, 100, 100] });
  assert.deepEqual(back.seeks, [-10, -10]); assert.equal(back.toasts.at(-1), '倒退 20 秒');
});

test('a finger gets longer than a mouse to make its second tap', async t => {
  const finger = await tapTheSurface(t, { hint: false, clicks: 4, gap: 300, touch: true });
  assert.deepEqual(finger.seeks, [10, 10, 10]); assert.equal(finger.toggles, 0);
  // Two mouse clicks that far apart are two clicks: pause, then play.
  const mouse = await tapTheSurface(t, { hint: false, clicks: 2, gap: 300 });
  assert.deepEqual(mouse.seeks, []); assert.equal(mouse.toggles, 2);
});

test("the bars let a finger's run of taps through, and take taps again once it is over", async t => {
  const run = await tapTheSurface(t, { hint: false, clicks: 3, gap: 200, touch: true, reveal: true });
  assert.equal(run.tapRun[0], true); assert.equal(run.tapRun.at(-1), false);
  assert.ok(!run.tapRun.slice(0, -1).includes(false), 'the bars come back only when the run is over');
  const mouse = await tapTheSurface(t, { hint: false, clicks: 3, gap: 100 });
  assert.ok(!mouse.tapRun.includes(true), 'a mouse can still reach the bars mid-run');
  const html = PLAYER_HTML;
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

test('a touch that reveals the controls keeps the bars out of its way until it turns out not to be a tap', async t => {
  // A fresh page, its controls hidden; the viewer touches (or clicks) the video.
  const hiddenPage = async () => {
    const pg = await pageHarness(t);
    pg.el('overlay').classList.add('hidden');
    pg.inert = () => pg.el('overlay').classList.contains('tap-run');
    pg.down = pointerType => pg.fire('wrap', 'pointerdown', { pointerType });
    pg.tap = () => pg.fire('video', 'click', { clientX: 900 });
    pg.toggles = () => pg.playback.plays().length + pg.video.pauses;
    return pg;
  };
  // A mouse reveals nothing special: its click is an ordinary tap that toggles.
  let pg = await hiddenPage();
  pg.down('mouse');
  assert.equal(pg.inert(), false);
  pg.tap(); await pg.clock.advance(5000);
  assert.equal(pg.toggles(), 1);
  // A touch on hidden controls only reveals them, and the bars stay inert
  // until its tap run is over.
  pg = await hiddenPage();
  pg.down('touch');
  assert.equal(pg.inert(), true);
  pg.tap(); await pg.clock.advance(5000);
  assert.equal(pg.toggles(), 0);
  assert.equal(pg.inert(), false);
  // A touch that never becomes a click gives the bars back, 300 ms after it ends.
  pg = await hiddenPage();
  pg.down('touch'); pg.fire(pg.window, 'pointerup', { pointerId: 1 });
  await pg.clock.advance(299);
  assert.equal(pg.inert(), true);
  await pg.clock.advance(1);
  assert.equal(pg.inert(), false);
  // While the tap run it started is open the bars stay inert; the run gives them back itself.
  pg = await hiddenPage();
  pg.down('touch'); pg.tap(); pg.fire(pg.window, 'pointerup', { pointerId: 1 });
  await pg.clock.advance(300);
  assert.equal(pg.inert(), true);
  await pg.clock.advance(100);
  assert.equal(pg.inert(), false);
  // With the controls already showing, a touch is aimed at what it lands on.
  pg = await hiddenPage();
  pg.el('overlay').classList.remove('hidden');
  pg.down('touch');
  assert.equal(pg.inert(), false);
  pg.tap(); await pg.clock.advance(5000);
  assert.equal(pg.toggles(), 1);
});


// timeline.mjs: the bar's rules, on its own.
test('the timeline rules: fractions, times, labels and the time text', async t => {
  const tl = await timelineModule;
  const live = (position, more) => ({ live: true, start: 300, end: 420, position, bufferedEnd: null, ...more });
  const vod = (position, end, more) => ({ live: false, start: 0, end, position, bufferedEnd: null, ...more });
  assert.equal(tl.LIVE_BEHIND_THRESHOLD, 10);
  assert.deepEqual([9.5, 10, 10.5].map(tl.atLiveEdge), [true, true, false]);
  // Position: from the start of the range, kept inside it when live.
  assert.deepEqual([300, 360, 420, 250, 500].map(p => tl.positionFraction(live(p))), [0, 0.5, 1, 0, 1]);
  assert.deepEqual([0, 30, 120, 200].map(p => tl.positionFraction(vod(p, 120))), [0, 0.25, 1, 1]);
  // A range or duration with no length has no fraction; neither has one that is not finite.
  assert.equal(tl.positionFraction(live(300, { end: 300 })), 0);
  assert.equal(tl.positionFraction(live(350, { end: 200 })), 0);
  assert.equal(tl.positionFraction(vod(30, 0)), 0);
  assert.equal(tl.positionFraction(vod(30, Infinity)), 0);
  // Buffer.
  assert.deepEqual([null, 300, 360, 420, 900, 100].map(b => tl.bufferFraction(live(350, { bufferedEnd: b }))), [0, 0, 0.5, 1, 1, 0]);
  assert.equal(tl.bufferFraction(vod(0, 100, { bufferedEnd: 25 })), 0.25);
  assert.equal(tl.bufferFraction(vod(0, 0, { bufferedEnd: 25 })), 0);
  assert.equal(tl.bufferFraction(live(350, { end: 300, bufferedEnd: 350 })), 0);
  // The media time a fraction means.
  assert.deepEqual([0, 0.5, 1].map(f => tl.timeAt(live(350), f)), [300, 360, 420]);
  assert.deepEqual([0, 0.5, 1].map(f => tl.timeAt(vod(0, 80), f)), [0, 40, 80]);
  // The tooltip: 9.5 seconds behind the edge is at it, 10.5 is not.
  const edge = f => tl.labelAt(live(350), f);
  assert.deepEqual([edge(1), edge(1 - 9.5 / 120), edge(1 - 10.5 / 120), edge(0)], ['LIVE', 'LIVE', '-0:11', '-2:00']);
  assert.equal(tl.labelAt(live(350, { end: 300 }), 0.5), 'LIVE');
  assert.deepEqual([0, 0.5, 1].map(f => tl.labelAt(vod(0, 3725), f)), ['0:00', '31:02', '1:02:05']);
  assert.equal(tl.labelAt(vod(0, 0), 0.5), '0:00');
  // The time text, and whether a live viewer is behind.
  assert.deepEqual(tl.timeDisplay(live(410.5)), { text: '', behind: false });
  assert.deepEqual(tl.timeDisplay(live(409.5)), { text: '-0:11', behind: true });
  assert.deepEqual(tl.timeDisplay(live(430)), { text: '', behind: false });
  assert.deepEqual(tl.timeDisplay(vod(65, 125)), { text: '1:05 / 2:05', behind: null });
  assert.deepEqual(tl.timeDisplay(vod(65, NaN)), { text: '1:05 / 0:00', behind: null });
  assert.deepEqual([0, 59.9, 60, 3600, NaN, Infinity].map(tl.fmt), ['0:00', '0:59', '1:00', '1:00:00', '0:00', '0:00']);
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
  for (const key of [' ', 'k', 'm', 'f', 'i', 'c', 'Escape', '5']) {
    assert.equal(runs(key, false), true, key); assert.equal(runs(key, true), false, key);
  }
  for (const key of ['ArrowUp', 'ArrowDown']) assert.equal(runs(key, true), true, key);
});

test('the shortcuts name their action, and leave keys with Ctrl, Meta or Alt to the browser', async () => {
  const { createShortcuts } = await keysModule;
  const shortcuts = createShortcuts({ now: () => 0 });
  const names = { ' ': 'toggle', k: 'toggle', K: 'toggle', ArrowLeft: 'back', J: 'back', ArrowRight: 'forward', l: 'forward',
    ArrowUp: 'louder', ArrowDown: 'quieter', M: 'mute', f: 'fullscreen', i: 'pip', C: 'subtitles', Escape: 'closeMenu' };
  for (const [key, action] of Object.entries(names)) {
    assert.equal(shortcuts.read(keydown(key), noFocus).action, action, key);
    for (const mod of ['ctrlKey', 'metaKey', 'altKey']) {
      assert.equal(shortcuts.read(keydown(key, { [mod]: true }), noFocus), null, `${mod}+${key}`);
    }
    // Shift only picks the capital letter, except on the arrows: see the long seeks below.
    if (!key.startsWith('ArrowL') && !key.startsWith('ArrowR')) {
      assert.equal(shortcuts.read(keydown(key, { shiftKey: true }), noFocus).action, action);
    }
  }
  for (let digit = 0; digit <= 9; digit++) {
    assert.deepEqual(shortcuts.read(keydown(String(digit)), noFocus), { action: 'seekTo', value: digit, run: true });
  }
  // '/' and ':' sit on either side of the digits.
  for (const key of ['Home', 'End', 'Enter', 'Tab', 'x', 'F5', '10', '/', ':', undefined]) {
    assert.equal(shortcuts.read(keydown(key), noFocus), null, String(key));
  }
});

test('Shift with a left or right arrow picks the long seek, and only Shift does', async () => {
  const { createShortcuts } = await keysModule;
  const shortcuts = createShortcuts({ now: () => 0 });
  const action = (key, mods) => shortcuts.read(keydown(key, mods), noFocus)?.action ?? null;
  assert.equal(action('ArrowLeft', { shiftKey: true }), 'backLong');
  assert.equal(action('ArrowRight', { shiftKey: true }), 'forwardLong');
  assert.equal(action('ArrowLeft'), 'back');
  assert.equal(action('ArrowRight'), 'forward');
  // Up and down keep the volume, and J and L stay the plain seek in either case.
  assert.equal(action('ArrowUp', { shiftKey: true }), 'louder');
  assert.equal(action('ArrowDown', { shiftKey: true }), 'quieter');
  assert.equal(action('J', { shiftKey: true }), 'back');
  assert.equal(action('L', { shiftKey: true }), 'forward');
  // Ctrl, Alt and Meta leave the arrows to the browser, with Shift or without.
  for (const key of ['ArrowLeft', 'ArrowRight']) {
    for (const mod of ['ctrlKey', 'altKey', 'metaKey']) {
      assert.equal(action(key, { [mod]: true }), null, `${mod}+${key}`);
      assert.equal(action(key, { [mod]: true, shiftKey: true }), null, `${mod}+Shift+${key}`);
    }
  }
});

test('a held Shift arrow is paced like the plain one, and the long seek keeps the rules of the focus', async () => {
  const { createShortcuts, HELD_SEEK_INTERVAL } = await keysModule;
  let now = 1000;
  const shortcuts = createShortcuts({ now: () => now });
  for (const key of ['ArrowRight', 'ArrowLeft']) {
    const runs = repeat => shortcuts.read(keydown(key, { repeat, shiftKey: true }), noFocus).run;
    assert.equal(runs(false), true);
    now += HELD_SEEK_INTERVAL - 1; assert.equal(runs(true), false, key);
    now += 1; assert.equal(runs(true), true, key);
    now += HELD_SEEK_INTERVAL;
  }
  const taken = (key, focus) => shortcuts.read(keydown(key, { shiftKey: true }), { ...noFocus, ...focus }) !== null;
  for (const focus of [{ tag: 'TEXTAREA' }, { tag: 'SELECT' }, { tag: 'INPUT', type: 'text' }, { editable: true },
    { tag: 'INPUT', type: 'range', tabbed: true }]) {
    assert.equal(taken('ArrowRight', focus), false, JSON.stringify(focus));
  }
  assert.equal(taken('ArrowRight', { tag: 'INPUT', type: 'range' }), true);
  assert.equal(taken('ArrowLeft', { tag: 'BUTTON', tabbed: true }), true);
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
// A page with the keyboard on it. press(key, ...) sends a keydown and reports
// what it did, read where the page leaves each effect, and whether the page
// kept the key from the browser. The shortcuts are the real keys.mjs.
async function keyboardPage(t, { live = false, tabbed = false, muted = false } = {}) {
  const pg = await pageHarness(t, { pip: true });
  const wrap = pg.el('wrap'), overlay = pg.el('overlay'), menu = pg.el('qual-menu'), video = pg.video;
  let fullscreens = 0;
  wrap.requestFullscreen = async () => { fullscreens++; };
  video.currentTime = 50; video.duration = 200; video.volume = 0.5; video.muted = muted;
  pg.playback.emit({ type: 'state', state: { ...LOADING, ready: true, live } });
  if (tabbed) pg.fire(wrap, 'keydown', keydown('Tab'));
  const toggles = () => pg.playback.plays().length + video.pauses;
  const pips = () => pg.playback.calls.filter(c => c[0] === 'requestPictureInPicture').length;
  pg.press = (key, { target = wrap, repeat = false, prevented = false, ...mods } = {}) => {
    overlay.classList.add('hidden');
    const was = { toggles: toggles(), seeks: pg.playback.seeks().length, time: video.currentTime, volume: video.volume,
      muted: video.muted, fullscreens, pips: pips(), menu: menu.classList.contains('open') };
    const e = pg.fire(target, 'keydown', { ...keydown(key, { repeat, ...mods }), defaultPrevented: prevented });
    const did = [];
    if (toggles() > was.toggles) did.push('togglePlay');
    let at = was.time;
    for (const to of pg.playback.seeks().slice(was.seeks)) { did.push(`seek ${to - at}`); at = to; }
    const louder = Math.round((video.volume - was.volume) * 100) / 100;
    if (louder) did.push(`volume ${louder}`);
    if (video.muted !== was.muted) did.push(`mute ${video.muted}`);
    if (fullscreens > was.fullscreens) did.push('fullscreen');
    if (pips() > was.pips) did.push('pip');
    if (was.menu && !menu.classList.contains('open')) did.push('menu closed');
    if (!overlay.classList.contains('hidden')) did.push('controls shown');
    return { did, prevented: !prevented && e.defaultPrevented };
  };
  return pg;
}

test('the page runs each shortcut once and keeps the key from the browser', async t => {
  const page = await keyboardPage(t);
  const expected = {
    ' ': ['togglePlay', 'controls shown'], k: ['togglePlay', 'controls shown'],
    ArrowLeft: ['seek -10', 'controls shown'], l: ['seek 10', 'controls shown'],
    ArrowUp: ['volume 0.05', 'controls shown'], ArrowDown: ['volume -0.05', 'controls shown'],
    m: ['mute true', 'controls shown'], f: ['fullscreen'], i: ['pip'],
    5: ['seek 50', 'controls shown'],
  };
  for (const [key, did] of Object.entries(expected)) {
    assert.deepEqual(page.press(key), { did, prevented: true }, key);
  }
  // Escape closes the menu and stays the browser's: it also leaves fullscreen.
  page.fire('qual-btn', 'click');
  assert.equal(page.el('qual-menu').classList.contains('open'), true);
  assert.deepEqual(page.press('Escape'), { did: ['menu closed', 'controls shown'], prevented: false });
  // A held Space does nothing more, and still must not scroll the page or click a button.
  assert.deepEqual(page.press(' ', { repeat: true }), { did: [], prevented: true });
  // A key the quality menu already handled, one with a modifier and one that is
  // not a shortcut are all left alone.
  assert.deepEqual(page.press('ArrowDown', { prevented: true }), { did: [], prevented: false });
  assert.deepEqual(page.press('f', { metaKey: true }), { did: [], prevented: false });
  assert.deepEqual(page.press('Home'), { did: [], prevented: false });
  // M flips the mute either way.
  assert.deepEqual((await keyboardPage(t, { muted: true })).press('m').did, ['mute false', 'controls shown']);
  // Text the viewer is editing keeps its keys.
  const editable = page.document.createElement('div');
  editable.isContentEditable = true;
  assert.deepEqual(page.press('k', { target: editable }), { did: [], prevented: false });
  // A live channel's tenths are of its seek range, as Home and End on the bar
  // are: 5 is the middle of 300 to 420.
  const live = await keyboardPage(t, { live: true });
  live.shakaPlayer.range = { start: 300, end: 420 };
  assert.deepEqual(live.press('5').did, ['seek 310', 'controls shown']);
  assert.deepEqual(live.playback.seeks(), [360]);
});

test('Shift with the left and right arrows seeks 60 seconds, shows it, and plain arrows keep their 10', async t => {
  const page = await keyboardPage(t);
  const toast = () => page.el('seek-toast').textContent;
  assert.deepEqual(page.press('ArrowRight', { shiftKey: true }), { did: ['seek 60', 'controls shown'], prevented: true });
  assert.equal(toast(), '快轉 60 秒');
  assert.deepEqual(page.press('ArrowLeft', { shiftKey: true }), { did: ['seek -60', 'controls shown'], prevented: true });
  assert.equal(toast(), '倒退 60 秒');
  assert.deepEqual(page.press('ArrowRight'), { did: ['seek 10', 'controls shown'], prevented: true });
  assert.equal(toast(), '快轉 10 秒');
  assert.deepEqual(page.press('ArrowLeft'), { did: ['seek -10', 'controls shown'], prevented: true });
  assert.equal(toast(), '倒退 10 秒');
  // Ctrl, Alt and Meta are the browser's whatever Shift does.
  for (const mod of ['ctrlKey', 'altKey', 'metaKey']) {
    for (const shiftKey of [false, true]) {
      for (const key of ['ArrowLeft', 'ArrowRight']) {
        assert.deepEqual(page.press(key, { [mod]: true, shiftKey }), { did: [], prevented: false }, `${mod} ${shiftKey} ${key}`);
      }
    }
  }
  // A held key repeats at the plain arrows' pace, and the volume keys ignore Shift.
  assert.deepEqual(page.press('ArrowRight', { shiftKey: true, repeat: true }), { did: [], prevented: true });
  page.clock.advance(200);
  assert.deepEqual(page.press('ArrowRight', { shiftKey: true, repeat: true }), { did: ['seek 60', 'controls shown'], prevented: true });
  assert.deepEqual(page.press('ArrowUp', { shiftKey: true }).did, ['volume 0.05', 'controls shown']);
  // A menu that took the key, and text being edited, keep it from the long seek too.
  assert.deepEqual(page.press('ArrowRight', { shiftKey: true, prevented: true }), { did: [], prevented: false });
  const field = page.document.createElement('input');
  field.type = 'text';
  assert.deepEqual(page.press('ArrowLeft', { shiftKey: true, target: field }), { did: [], prevented: false });
  const slider = page.document.createElement('input');
  slider.type = 'range';
  assert.deepEqual(page.press('ArrowLeft', { shiftKey: true, target: slider }).did, ['seek -60', 'controls shown']);
});

// The real playback on the fake Shaka: where a seek of the arrows lands.
async function arrowLanding(t, { live, at, key, shiftKey = false }) {
  const pg = await pageHarness(t, { real: true, liveSource: live });
  pg.shakaPlayer.range = { start: 300, end: 400 };
  pg.video.duration = 200;
  pg.video.currentTime = at;
  pg.fire(pg.el('wrap'), 'keydown', { ...keydown(key, { shiftKey }) });
  return pg.video.currentTime;
}

test('the long seek stops at the start and the end of what can be played, live and VOD', async t => {
  assert.equal(await arrowLanding(t, { live: false, at: 50, key: 'ArrowRight', shiftKey: true }), 110);
  assert.equal(await arrowLanding(t, { live: false, at: 50, key: 'ArrowLeft', shiftKey: true }), 0);
  assert.equal(await arrowLanding(t, { live: false, at: 170, key: 'ArrowRight', shiftKey: true }), 200);
  assert.equal(await arrowLanding(t, { live: false, at: 170, key: 'ArrowRight' }), 180);
  assert.equal(await arrowLanding(t, { live: false, at: 5, key: 'ArrowLeft' }), 0);
  assert.equal(await arrowLanding(t, { live: true, at: 340, key: 'ArrowLeft', shiftKey: true }), 300);
  assert.equal(await arrowLanding(t, { live: true, at: 320, key: 'ArrowRight', shiftKey: true }), 380);
  assert.equal(await arrowLanding(t, { live: true, at: 350, key: 'ArrowRight', shiftKey: true }), 399.5);
  assert.equal(await arrowLanding(t, { live: true, at: 380, key: 'ArrowRight' }), 390);
});

test('Space after a mouse click on a control pauses; after Tab it is the control\'s', async t => {
  for (const tabbed of [false, true]) {
    const page = await keyboardPage(t, { tabbed });
    const button = page.el('btn-play'), slider = page.el('vol-slider');
    assert.deepEqual(page.press(' ', { target: button }).did, tabbed ? [] : ['togglePlay', 'controls shown']);
    assert.equal(page.press(' ', { target: button }).prevented, !tabbed);
    assert.deepEqual(page.press('ArrowRight', { target: slider }), tabbed
      ? { did: [], prevented: false } : { did: ['seek 10', 'controls shown'], prevented: true });
    assert.deepEqual(page.press('k', { target: slider }).did, ['togglePlay', 'controls shown']);
    // A quality menu item is chosen with Space either way.
    page.playback.emit({ type: 'quality', view: { items: [{ label: '自動', height: null, checked: true }], badge: '', pinned: false, buttonLabel: 'x' } });
    assert.deepEqual(page.press(' ', { target: page.el('qual-menu').children[0] }), { did: [], prevented: false });
  }
  // The quality button opens its menu on Space only for a viewer who tabbed to it.
  for (const tabbed of [false, true]) {
    for (const key of [' ', 'Enter', 'ArrowDown']) {
      const page = await keyboardPage(t, { tabbed });
      const e = page.fire('qual-btn', 'keydown', keydown(key));
      const opens = key !== ' ' || tabbed;
      assert.equal(page.el('qual-menu').classList.contains('open'), opens, `${key} tabbed=${tabbed}`);
      if (opens) assert.equal(e.defaultPrevented, true, `${key} tabbed=${tabbed}`);
    }
  }
});

test('leaving PiP from the return button moves the focus to the PiP button', async t => {
  for (const onReturn of [true, false]) {
    const pg = await pageHarness(t, { pip: true });
    const wrap = pg.el('wrap'), back = pg.el('btn-pip-return'), other = pg.el('btn-fs');
    // The return button stops being displayed with the placeholder, and loses the focus with it.
    const remove = wrap.classList.remove;
    wrap.classList.remove = name => { remove(name); if (name === 'pip' && pg.document.activeElement === back) pg.document.activeElement = null; };
    wrap.classList.add('pip');
    (onReturn ? back : other).focus();
    pg.fire(pg.video, 'leavepictureinpicture');
    assert.equal(wrap.classList.contains('pip'), false);
    assert.equal(pg.document.activeElement, onReturn ? pg.el('btn-pip') : other);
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

// What a screen reader says and the tooltip shows, as the page has them.
const named = el => [el.getAttribute('aria-label'), el.title];

test('each control is named for what it does now, with its shortcut in the tooltip', async t => {
  const pg = await pageHarness(t, { pip: true });
  const { video, document: doc } = pg;
  const [btnPlay, btnMute, btnFs, btnPip, btnLive] = ['btn-play', 'btn-mute', 'btn-fs', 'btn-pip', 'btn-live'].map(pg.el);
  video.paused = true;
  pg.playback.emit({ type: 'play' }); assert.deepEqual(named(btnPlay), ['播放', '播放 (Space / K)']);
  video.paused = false;
  pg.playback.emit({ type: 'play' }); assert.deepEqual(named(btnPlay), ['暫停', '暫停 (Space / K)']);
  pg.fire(video, 'volumechange'); assert.deepEqual(named(btnMute), ['靜音', '靜音 (M)']);
  video.muted = true; assert.deepEqual(named(btnMute), ['取消靜音', '取消靜音 (M)']);
  // Volume zero shows the muted icon, so the name goes with it.
  video.muted = false; video.volume = 0; assert.deepEqual(named(btnMute), ['取消靜音', '取消靜音 (M)']);
  pg.fire(doc, 'fullscreenchange'); assert.deepEqual(named(btnFs), ['全螢幕', '全螢幕 (F)']);
  doc.fullscreenElement = pg.el('wrap');
  pg.fire(doc, 'fullscreenchange'); assert.deepEqual(named(btnFs), ['離開全螢幕', '離開全螢幕 (F)']);
  pg.fire(video, 'leavepictureinpicture'); assert.deepEqual(named(btnPip), ['子母畫面', '子母畫面 (I)']);
  doc.pictureInPictureElement = video;
  pg.fire(video, 'enterpictureinpicture'); assert.deepEqual(named(btnPip), ['結束子母畫面', '結束子母畫面 (I)']);
  // The live button has no shortcut: at the edge it is an indicator, behind it a way back.
  pg.shakaPlayer.range = { start: 0, end: 105 };
  pg.playback.emit({ type: 'state', state: { ...LOADING, live: true } });
  video.currentTime = 105 - 5;
  pg.playback.emit({ type: 'progress' }); assert.deepEqual(named(btnLive), ['直播中', '直播中']);
  video.currentTime = 50;
  pg.playback.emit({ type: 'progress' }); assert.deepEqual(named(btnLive), ['回到直播', '回到直播']);
});

test('the markup names every control before any script runs, and marks what is announced', async t => {
  const html = PLAYER_HTML;
  const buttons = [...html.matchAll(/<button class="ibtn" id="([\w-]+)"([^>]*)>/g)];
  assert.deepEqual(buttons.map(b => b[1]), ['btn-play', 'btn-back', 'btn-fwd', 'btn-live', 'btn-mute', 'trk-btn', 'qual-btn', 'btn-pip', 'btn-fs']);
  const names = {};
  for (const [, id, attrs] of buttons) {
    const label = attrs.match(/aria-label="([^"]+)"/), title = attrs.match(/title="([^"]+)"/);
    assert.ok(label && title, id);
    names[id] = [label[1], title[1]];
  }
  assert.deepEqual(names, {
    'btn-play': ['播放', '播放 (Space / K)'], 'btn-back': ['倒退 10 秒', '倒退 10 秒 (← / J)，倒退 60 秒 (Shift+←)'],
    'btn-fwd': ['快轉 10 秒', '快轉 10 秒 (→ / L)，快轉 60 秒 (Shift+→)'], 'btn-live': ['直播中', '直播中'],
    'btn-mute': ['靜音', '靜音 (M)'], 'trk-btn': ['字幕與音軌', '字幕與音軌'], 'qual-btn': ['畫質選單', '畫質'],
    'btn-pip': ['子母畫面', '子母畫面 (I)'], 'btn-fs': ['全螢幕', '全螢幕 (F)'],
  });
  // The seek buttons say what the seek toast says.
  const pg = await pageHarness(t);
  for (const id of ['btn-back', 'btn-fwd']) {
    pg.fire(id, 'click');
    assert.equal(pg.el('seek-toast').textContent, names[id][0], id);
  }
  // An error interrupts; the seek and volume toast and the retry line wait their turn.
  assert.match(html, /<div id="error-box" role="alert">/);
  assert.match(html, /<div id="seek-toast" role="status"><\/div>/);
  // The menu speaks the page's language.
  const script = fs.readFileSync(`${__dirname}/static/player/page.js`, 'utf8');
  const qualitySource = fs.readFileSync(`${__dirname}/static/player/quality.mjs`, 'utf8');
  assert.ok(qualitySource.includes("activeHeight ? `自動 (${activeHeight}p)` : '自動'"));
  assert.ok(qualitySource.includes('`畫質選單，已指定 ${pinned}p`'));
  assert.ok(!/['`]Auto\b/.test(script) && !/['`]Auto\b/.test(qualitySource));
});

test('Home and End on the progress bar go to the start and the end of what can be played', async t => {
  const pg = await pageHarness(t), bar = pg.el('prog-wrap'), overlay = pg.el('overlay');
  pg.video.duration = 120;
  const press = (key, mods = {}) => {
    overlay.classList.add('hidden');
    return pg.fire(bar, 'keydown', { key, ctrlKey: false, metaKey: false, altKey: false, ...mods }).defaultPrevented;
  };
  const shown = () => !overlay.classList.contains('hidden');
  let taken = 0;
  const take = () => { const all = pg.playback.seeks(), fresh = all.slice(taken); taken = all.length; return fresh; };
  assert.equal(press('Home'), true); assert.equal(shown(), true);
  assert.equal(press('End'), true); assert.equal(shown(), true);
  assert.deepEqual(take(), [0, 120]);
  // A live channel's bar spans its seek range; End is the live edge.
  pg.shakaPlayer.range = { start: 300, end: 420 };
  pg.playback.emit({ type: 'state', state: { ...LOADING, live: true } });
  press('Home'); press('End');
  assert.deepEqual(take(), [300, 420]);
  // Other keys and modified ones are not the bar's.
  for (const [key, mods] of [['PageUp', {}], ['Home', { metaKey: true }], ['End', { ctrlKey: true }], ['Home', { altKey: true }]]) {
    assert.equal(press(key, mods), false, key);
    assert.equal(shown(), false, key);
  }
  assert.deepEqual(take(), []);
  // ArrowLeft is the page's shortcut, ten seconds back: the bar does not also
  // take it for a jump of its own.
  pg.video.currentTime = 360;
  press('ArrowLeft');
  assert.deepEqual(take(), [350]);
  // ArrowRight is the page's, ten seconds forward, and not the bar's End.
  press('ArrowRight');
  assert.deepEqual(take(), [360]);
  // A seek range that cannot be read is a seek that did not happen.
  pg.shakaPlayer.seekRange = () => { throw new Error('no range'); };
  assert.equal(press('End'), true);
  assert.deepEqual([take(), shown()], [[], false]);
  // A seek playback cannot make is logged, and the controls stay as they were.
  const refused = await livePage(t, 50);
  Object.defineProperty(refused.video, 'currentTime', { get: () => 350, set() { throw new Error('refused'); } });
  refused.el('overlay').classList.add('hidden');
  assert.equal(refused.fire('prog-wrap', 'keydown', keydown('Home')).defaultPrevented, true);
  assert.equal(refused.el('overlay').classList.contains('hidden'), true);
  assert.deepEqual(refused.warnings.map(w => w[0]), ['[progress seek failed]']);
  // With nothing loaded the key is still the bar's, and nothing else happens.
  const none = await pageHarness(t, { supported: false });
  none.el('overlay').classList.add('hidden');
  assert.equal(none.fire('prog-wrap', 'keydown', keydown('Home')).defaultPrevented, true);
  assert.equal(none.el('overlay').classList.contains('hidden'), true);
  assert.deepEqual(none.playback.calls, []);
});

test('a drag on the progress bar still seeks to the fraction under the pointer', async t => {
  const pg = await pageHarness(t), bar = pg.el('prog-wrap');
  const fill = pg.el('prog-fill'), thumb = pg.el('prog-thumb'), tip = pg.el('prog-tip');
  pg.video.duration = 200; bar.rect = { left: 0, width: 1000 };
  const down = clientX => pg.fire(bar, 'pointerdown', { pointerId: 1, pointerType: 'mouse', button: 0, clientX });
  down(250);
  assert.deepEqual([pg.playback.seeks(), fill.style.width, thumb.style.left, tip.style.left, tip.classList.contains('show')],
    [[50], '25%', '25%', '25%', true]);
  // A bar that has no width has no fraction to seek to.
  bar.rect = { left: 0, width: 0 }; down(500);
  assert.deepEqual([pg.playback.seeks(), fill.style.width], [[50], '25%']);
  // Nothing loaded: nothing to seek.
  const none = await pageHarness(t, { supported: false });
  none.el('prog-wrap').rect = { left: 0, width: 1000 };
  none.fire('prog-wrap', 'pointerdown', { pointerId: 1, pointerType: 'mouse', button: 0, clientX: 500 });
  assert.deepEqual([none.playback.calls, none.el('prog-fill').style.width], [[], undefined]);
});

// The page's handling of iOS's own fullscreen player: the events a video and
// the document send, on a clock the test moves, with a playback whose play()
// succeeds or is refused. at(ms, type) moves the clock to ms and sends type.
async function iosFullscreen(t, { playback = true, refuse = false } = {}) {
  const pg = await pageHarness(t, { supported: playback, refusePlay: refuse });
  pg.video.paused = false;
  const overlay = pg.el('overlay');
  return {
    pg, overlay,
    get plays() {
      const plays = pg.playback.plays();
      assert.ok(plays.every(c => c[1] === false), 'a resume must not fall back to muted playback');
      return plays.length;
    },
    shown: () => !overlay.classList.contains('hidden'),
    async at(ms, type) {
      await pg.clock.advance(ms - pg.clock.now());
      if (type === 'pause') pg.video.pause();
      else if (type === 'play') pg.video.paused = false;
      else if (type === 'input') pg.fire(pg.document, 'pointerdown');
      else pg.fire(pg.video, type);
      await settle();
    },
  };
}
const NATIVE_EXIT_PAUSE_BEFORE = 500, NATIVE_EXIT_PAUSE_AFTER = 1500;

test('leaving the iPhone fullscreen player does not leave the video paused', async t => {
  const before = NATIVE_EXIT_PAUSE_BEFORE, after = NATIVE_EXIT_PAUSE_AFTER;
  let h = await iosFullscreen(t);
  h.overlay.classList.add('hidden');
  await h.at(0, 'webkitbeginfullscreen');
  // What iOS 18.5 does on ✕: a pause, the exit a few ms later, and a second
  // pause about 450 ms after it. Both pauses are undone.
  await h.at(5000, 'pause'); await h.at(5006, 'webkitendfullscreen');
  assert.equal(h.plays, 1);
  await h.at(5450, 'pause');
  assert.equal(h.plays, 2);
  assert.equal(h.shown(), true, 'the controls come back with the video');
  // After the exit has settled a pause is the viewer's.
  await h.at(5006 + after, 'pause');
  assert.equal(h.plays, 2);
  // A second visit to fullscreen, left just inside the limit; the pause that
  // follows is counted from the exit, not from the pause before it.
  await h.at(8000, 'play'); await h.at(9000, 'webkitbeginfullscreen');
  await h.at(10000, 'pause'); await h.at(10000 + before - 1, 'webkitendfullscreen');
  assert.equal(h.plays, 3);
  await h.at(10000 + before - 1 + after - 1, 'pause');
  assert.equal(h.plays, 4);
  // Swiped away: the exit comes first, while the video still plays, and the
  // pause about 250 ms later.
  h = await iosFullscreen(t);
  await h.at(100, 'webkitbeginfullscreen'); await h.at(300, 'webkitendfullscreen');
  assert.equal(h.plays, 0, 'nothing to resume while it plays');
  await h.at(560, 'pause');
  assert.equal(h.plays, 1);
  await h.at(300 + after, 'pause');
  assert.equal(h.plays, 1);
  // The same after a pause and a play inside fullscreen.
  h = await iosFullscreen(t);
  await h.at(0, 'webkitbeginfullscreen'); await h.at(1000, 'pause'); await h.at(1200, 'play'); await h.at(1300, 'webkitendfullscreen');
  assert.equal(h.plays, 0);
  await h.at(1560, 'pause');
  assert.equal(h.plays, 1);
  // The controls go back to hiding themselves once the viewer is watching again.
  h = await iosFullscreen(t);
  h.overlay.classList.add('hidden');
  await h.at(0, 'webkitbeginfullscreen'); await h.at(1000, 'pause'); await h.at(1004, 'webkitendfullscreen');
  assert.equal(h.shown(), true);
  await h.pg.clock.advance(3000);
  assert.equal(h.shown(), false);
});

test('a pause the viewer made stays: inside fullscreen, or on the page right after leaving it', async t => {
  // Paused in the system player, then closed later.
  let h = await iosFullscreen(t);
  await h.at(0, 'webkitbeginfullscreen'); await h.at(2000, 'pause'); await h.at(2000 + NATIVE_EXIT_PAUSE_BEFORE, 'webkitendfullscreen');
  assert.equal(h.plays, 0);
  await h.at(2600, 'play'); await h.at(2900, 'pause');
  assert.equal(h.plays, 0, 'nothing to undo after an exit that was not resumed');
  // Resumed after ✕, then the viewer touches the page and pauses within the window.
  h = await iosFullscreen(t);
  await h.at(0, 'webkitbeginfullscreen'); await h.at(3000, 'pause'); await h.at(3004, 'webkitendfullscreen');
  assert.equal(h.plays, 1);
  await h.at(3300, 'input'); await h.at(3350, 'pause');
  assert.equal(h.plays, 1);
  // Paused on the page, then into fullscreen and out: that pause was not the exit's.
  h = await iosFullscreen(t);
  await h.at(1000, 'pause'); assert.equal(h.plays, 0);
  await h.at(1100, 'webkitbeginfullscreen'); await h.at(1300, 'webkitendfullscreen');
  assert.equal(h.plays, 0);
  // The video ran out as fullscreen closed: playing it again would start it over.
  h = await iosFullscreen(t);
  await h.at(0, 'webkitbeginfullscreen'); await h.at(900, 'webkitendfullscreen');
  h.pg.video.ended = true; await h.at(1000, 'pause');
  assert.equal(h.plays, 0);
});

test('a refused resume after leaving fullscreen leaves the page as it was', async t => {
  const refused = await iosFullscreen(t, { refuse: true });
  refused.overlay.classList.add('hidden');
  await refused.at(0, 'webkitbeginfullscreen'); await refused.at(1000, 'pause'); await refused.at(1004, 'webkitendfullscreen');
  assert.deepEqual([refused.plays, refused.shown()], [1, false]);
  // Before anything is loaded there is nothing to resume.
  const unloaded = await iosFullscreen(t, { playback: false });
  await unloaded.at(0, 'webkitbeginfullscreen'); await unloaded.at(1000, 'pause'); await unloaded.at(1004, 'webkitendfullscreen');
  assert.equal(unloaded.plays, 0);
});


test('the page starts the real playback: the player loads the health response\'s manifest and the loaded state reaches the controls', async t => {
  const health = { title: 'Channel One', running: true, manifest_url: '/v1/channels/c1/manifest.mpd', drm: { playready: false, widevine: false } };
  const pg = await pageHarness(t, { real: true, deferStart: true, health });
  const spinner = watchClass(pg.el('spinner'), 'show');
  await pg.start();
  assert.deepEqual(pg.fetched, ['/v1/channels/c1/health']);
  assert.deepEqual(pg.shakaPlayer.loads.map(load => load.url), ['/v1/channels/c1/manifest.mpd']);
  assert.deepEqual(spinner, [true, false], 'the spinner shows while loading and goes when loaded');
  assert.equal(pg.el('error-box').classList.contains('show'), false);
  assert.equal(pg.document.title, 'Channel One — Sluice');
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
  assert.equal(h.state().loading, true);
  h.playback.chooseQuality(480);
  assert.deepEqual(h.player.selections, []);
  reload.resolve(); await settle(); await h.clock.advance(5000);
  assert.equal(h.state().loading, false);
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

// ── The player page: behaviour a viewer meets, each through the page's events ─

// A page whose video is playing. look() is what the viewer sees of the controls
// and the cursor; the page hides both 3 seconds after the last thing that
// showed them.
async function playingPage(t, more) {
  const pg = await pageHarness(t, more);
  pg.video.paused = false;
  pg.look = () => [!pg.el('overlay').classList.contains('hidden'), pg.el('wrap').style.cursor];
  pg.mouseMove = () => pg.fire('wrap', 'mousemove');
  return pg;
}
const SHOWN = [true, ''], HIDDEN = [false, 'none'];

test('while the video plays, the controls and the cursor go 3 seconds after the last mouse move; paused, they stay', async t => {
  const pg = await playingPage(t);
  pg.mouseMove();
  await pg.clock.advance(2999);
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(1);
  assert.deepEqual(pg.look(), HIDDEN);
  // A move brings them back, and the 3 seconds count from the last move.
  pg.mouseMove();
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(2000); pg.mouseMove();
  await pg.clock.advance(2999);
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(1);
  assert.deepEqual(pg.look(), HIDDEN);
  pg.video.paused = true;
  pg.mouseMove();
  await pg.clock.advance(60000);
  assert.deepEqual(pg.look(), SHOWN);
});

test('a hide timer that fires after the video was paused leaves the controls and the cursor; one that fires while it plays hides them', async t => {
  const pg = await playingPage(t);
  pg.mouseMove();
  await pg.clock.advance(1000);
  // The pause reaches the video without the page's pause event, so the 3 seconds still run out.
  pg.video.paused = true;
  await pg.clock.advance(2000);
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(60000);
  assert.deepEqual(pg.look(), SHOWN);
  // Playing again, the next move starts the 3 seconds and they hide.
  pg.video.paused = false;
  pg.mouseMove();
  await pg.clock.advance(3000);
  assert.deepEqual(pg.look(), HIDDEN);
});

// Pauses a playing page the way the playback reports it, then resumes it with
// run(pg) and lets the page's own timers go: look() is what the viewer sees
// once 3 seconds have passed with nothing else moved.
async function resumedLook(t, run) {
  const pg = await playingPage(t);
  pg.el('wrap').clientWidth = 1000;
  pg.video.pause();
  pg.playback.emit({ type: 'pause' });
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(10000);
  run(pg);
  await pg.clock.advance(400);
  assert.equal(pg.video.paused, false);
  await pg.clock.advance(2000);
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(1000);
  return pg.look();
}

test('after a pause, resuming with K, Space or a click on the surface hides the controls 3 seconds later without further activity', async t => {
  assert.deepEqual(await resumedLook(t, pg => pg.fire('wrap', 'keydown', keydown('k'))), HIDDEN, 'K');
  assert.deepEqual(await resumedLook(t, pg => pg.fire('wrap', 'keydown', keydown(' '))), HIDDEN, 'Space');
  assert.deepEqual(await resumedLook(t, pg => pg.fire(pg.video, 'click', { clientX: 900 })), HIDDEN, 'a click on the surface');
});

// The playback reports play when the video starts, whoever started it; the
// play button and the system's media controls tell the page nothing else.
test('after a pause, the controls hide 3 seconds after the playback reports play, when the play button or the system resumed it', async t => {
  assert.deepEqual(await resumedLook(t, pg => { pg.fire('btn-play', 'click'); pg.playback.emit({ type: 'play' }); }), HIDDEN, 'the play button');
  assert.deepEqual(await resumedLook(t, pg => { pg.video.paused = false; pg.playback.emit({ type: 'play' }); }), HIDDEN, 'the system media controls');
});

test('when the video starts by itself as the page loads, the controls hide 3 seconds later', async t => {
  const pg = await playingPage(t);
  pg.playback.emit({ type: 'play' });
  await pg.clock.advance(2999);
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(1);
  assert.deepEqual(pg.look(), HIDDEN);
});

test('the playback reporting play while the controls are hidden leaves them hidden', async t => {
  const pg = await playingPage(t);
  pg.mouseMove();
  await pg.clock.advance(3000);
  assert.deepEqual(pg.look(), HIDDEN);
  pg.playback.emit({ type: 'play' });
  assert.deepEqual(pg.look(), HIDDEN);
});

test('a mouse resting on the top or bottom bar keeps the controls, and leaving the bar starts the 3 seconds again', async t => {
  for (const id of ['top-bar', 'bottom-bar']) {
    const pg = await playingPage(t);
    pg.fire(id, 'pointerenter', { pointerType: 'mouse' });
    pg.mouseMove();
    await pg.clock.advance(10000);
    assert.deepEqual(pg.look(), SHOWN, id);
    pg.fire(id, 'pointerleave', { pointerType: 'mouse' });
    await pg.clock.advance(2999);
    assert.deepEqual(pg.look(), SHOWN, id);
    await pg.clock.advance(1);
    assert.deepEqual(pg.look(), HIDDEN, id);
  }
  // A finger on a bar is not a mouse resting there.
  const pg = await playingPage(t);
  pg.fire('bottom-bar', 'pointerenter', { pointerType: 'touch' });
  pg.mouseMove();
  await pg.clock.advance(3000);
  assert.deepEqual(pg.look(), HIDDEN);
});

test('an open quality menu keeps the controls, and closing it starts the 3 seconds again', async t => {
  const pg = await playingPage(t);
  pg.fire('qual-btn', 'click');
  assert.equal(pg.el('qual-menu').classList.contains('open'), true);
  pg.mouseMove();
  await pg.clock.advance(10000);
  assert.deepEqual(pg.look(), SHOWN);
  pg.fire(pg.document, 'click');
  assert.equal(pg.el('qual-menu').classList.contains('open'), false);
  await pg.clock.advance(2999);
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(1);
  assert.deepEqual(pg.look(), HIDDEN);
});

test('an open volume popup keeps the controls', async t => {
  const pg = await playingPage(t);
  pg.fire('btn-mute', 'touchstart');
  await pg.clock.advance(500);
  assert.equal(pg.el('vol-wrap').classList.contains('popup'), true);
  pg.mouseMove();
  await pg.clock.advance(10000);
  assert.deepEqual(pg.look(), SHOWN);
});

test('controls stay while the focus is inside them after Tab, and not once the viewer used the pointer', async t => {
  const pg = await playingPage(t);
  pg.fire('wrap', 'keydown', keydown('Tab'));
  pg.el('btn-play').focus();
  pg.fire('btn-play', 'focusin');
  await pg.clock.advance(10000);
  assert.deepEqual(pg.look(), SHOWN);
  // A click puts the Tab walk behind the viewer: the focus no longer holds the controls up.
  pg.fire('wrap', 'pointerdown', { pointerType: 'mouse' });
  pg.mouseMove();
  await pg.clock.advance(3000);
  assert.deepEqual(pg.look(), HIDDEN);
  // Tabbed, but with the focus out of the controls, they go as well.
  pg.fire('wrap', 'keydown', keydown('Tab'));
  pg.document.activeElement = null;
  pg.mouseMove();
  await pg.clock.advance(3000);
  assert.deepEqual(pg.look(), HIDDEN);
});

test('the controls stay while the video is in picture-in-picture', async t => {
  const pg = await playingPage(t);
  pg.document.pictureInPictureElement = pg.video;
  pg.mouseMove();
  await pg.clock.advance(10000);
  assert.deepEqual(pg.look(), SHOWN);
  pg.document.pictureInPictureElement = null;
  pg.mouseMove();
  await pg.clock.advance(3000);
  assert.deepEqual(pg.look(), HIDDEN);
});

test('what the page shows with a lock keeps the controls up past 3 seconds while playing', async t => {
  // Each starts the 3 seconds with a move and takes them away a second later.
  for (const [what, show] of [
    ['a blocked autoplay', pg => pg.playback.emit({ type: 'autoplay', started: false, blocked: true })],
    ['the video entering picture-in-picture', pg => pg.fire(pg.video, 'enterpictureinpicture')],
  ]) {
    const pg = await playingPage(t);
    pg.mouseMove();
    await pg.clock.advance(1000);
    show(pg);
    await pg.clock.advance(4500);
    assert.deepEqual(pg.look(), SHOWN, what);
  }
  // A long press on the mute button opens the volume popup; the controls are
  // held up for it, and once it is closed they are not on a timer from before.
  const pg = await playingPage(t);
  pg.fire('btn-mute', 'touchstart');
  await pg.clock.advance(500);
  assert.equal(pg.el('vol-wrap').classList.contains('popup'), true);
  await pg.clock.advance(2700);
  pg.fire(pg.document, 'click');
  assert.equal(pg.el('vol-wrap').classList.contains('popup'), false);
  await pg.clock.advance(1300);
  assert.deepEqual(pg.look(), SHOWN);
});

test('a click on the video with the quality menu or the volume popup open closes it and neither pauses nor seeks', async t => {
  const outcome = async open => {
    const pg = await playingPage(t);
    pg.el('wrap').clientWidth = 1000;
    await open(pg);
    pg.fire(pg.video, 'click', { clientX: 900 });
    await pg.clock.advance(5000);
    return pg;
  };
  const toggles = pg => pg.playback.plays().length + pg.video.pauses;
  const menu = await outcome(pg => pg.fire('qual-btn', 'click'));
  assert.equal(menu.el('qual-menu').classList.contains('open'), false);
  assert.deepEqual([toggles(menu), menu.playback.seeks()], [0, []]);
  const popup = await outcome(async pg => { pg.fire('btn-mute', 'touchstart'); await pg.clock.advance(500); });
  assert.equal(popup.el('vol-wrap').classList.contains('popup'), false);
  assert.deepEqual([toggles(popup), popup.playback.seeks()], [0, []]);
  // With nothing open the same click is a tap, so the checks above can fail.
  const plain = await outcome(() => {});
  assert.equal(toggles(plain), 1);
});

// playback.timeline() through the real createPlayback on the fake Shaka.
test('playback.timeline says what can be played, where playback is and how far it is buffered', async t => {
  const live = await harness(t, { live: true });
  live.player.range = { start: 300, end: 420 };
  live.video.currentTime = 350;
  live.video.buffered = { length: 2, end: i => [330, 380][i] };
  await live.playback.start();
  live.video.currentTime = 350;
  assert.deepEqual({ ...live.playback.timeline() }, { live: true, start: 300, end: 420, position: 350, bufferedEnd: 380 });
  live.video.buffered = { length: 0, end: () => 0 };
  assert.equal(live.playback.timeline().bufferedEnd, null);
  const vod = await harness(t);
  vod.player.range = { start: 10, end: 100 };
  vod.video.duration = 90; vod.video.currentTime = 12;
  await vod.playback.start();
  vod.video.currentTime = 12;
  assert.deepEqual({ ...vod.playback.timeline() }, { live: false, start: 0, end: 90, position: 12, bufferedEnd: null });
  vod.video.duration = Infinity;
  assert.equal(vod.playback.timeline().end, 0);
  vod.video.duration = NaN;
  assert.equal(vod.playback.timeline().end, 0);
});

test('a seek to the edge keeps liveSync pulling back, and a seek further behind than the threshold lets it go', async t => {
  const h = await harness(t, { live: true });
  h.player.range = { start: 300, end: 420 };
  await h.playback.start();
  const rate = () => h.player.configs.at(-1).streaming.liveSync.maxPlaybackRate;
  h.playback.seek(412);
  assert.equal(rate(), 1.1);
  h.playback.seek(380);
  assert.equal(rate(), 1.0);
});

test('playback.timeline is null when it cannot say: the seek range throws, or playback is disposed', async t => {
  const h = await harness(t, { live: true });
  await h.playback.start();
  assert.notEqual(h.playback.timeline(), null);
  const range = h.player.seekRange;
  h.player.seekRange = () => { throw new Error('no range'); };
  assert.equal(h.playback.timeline(), null);
  h.player.seekRange = range;
  await h.playback.dispose();
  assert.equal(h.playback.timeline(), null);
});

// A live channel whose seek range is 300 to 400 seconds, the video `at` seconds into it.
async function livePage(t, at, more) {
  const pg = await pageHarness(t, more);
  pg.shakaPlayer.range = { start: 300, end: 400 };
  pg.playback.emit({ type: 'state', state: { ...LOADING, ready: true, live: true } });
  pg.video.currentTime = 300 + at;
  pg.playback.emit({ type: 'progress' });
  return pg;
}

test('the Live button seeks to the end of the seek range and shows the controls when behind, and does nothing at the live edge', async t => {
  const behind = await livePage(t, 60);
  assert.equal(behind.el('btn-live').style.display, '');
  behind.el('overlay').classList.add('hidden');
  behind.fire('btn-live', 'click');
  assert.deepEqual(behind.playback.seeks(), [400]);
  assert.equal(behind.el('overlay').classList.contains('hidden'), false);
  const edge = await livePage(t, 95);
  edge.el('overlay').classList.add('hidden');
  edge.fire('btn-live', 'click');
  assert.deepEqual(edge.playback.seeks(), []);
  assert.equal(edge.el('overlay').classList.contains('hidden'), true);
  // A seek playback cannot make leaves the page as it was.
  const refused = await livePage(t, 60);
  Object.defineProperty(refused.video, 'currentTime', { get: () => 360, set() { throw new Error('refused'); } });
  refused.el('overlay').classList.add('hidden');
  refused.fire('btn-live', 'click');
  assert.equal(refused.el('overlay').classList.contains('hidden'), true);
  // On VOD the button is not displayed.
  const vod = await pageHarness(t);
  assert.equal(vod.el('btn-live').style.display, 'none');
  behind.playback.emit({ type: 'state', state: { ...LOADING, ready: true, live: false } });
  assert.equal(behind.el('btn-live').style.display, 'none');
  // The hidden button of a channel that became VOD seeks nowhere, whatever it last showed.
  assert.equal(behind.el('btn-live').classList.contains('behind'), true);
  behind.fire('btn-live', 'click');
  assert.deepEqual(behind.playback.seeks(), [400]);
});

test("a live channel's progress tooltip says LIVE near the edge and how far behind beyond it", async t => {
  const { LIVE_BEHIND_THRESHOLD } = await timelineModule;
  assert.equal(LIVE_BEHIND_THRESHOLD, 10);
  const pg = await livePage(t, 50), bar = pg.el('prog-wrap'), tip = pg.el('prog-tip');
  bar.rect = { left: 0, width: 1000 };
  const hover = clientX => {
    pg.fire(bar, 'pointermove', { pointerId: 1, pointerType: 'mouse', clientX });
    return [tip.textContent, tip.classList.contains('show')];
  };
  pg.fire(bar, 'pointerenter', { pointerType: 'mouse', clientX: 905 });
  // 9.5 seconds behind the edge is inside the threshold, 10.5 is beyond it.
  assert.deepEqual([tip.textContent, tip.classList.contains('show')], ['LIVE', true]);
  assert.deepEqual(hover(895), ['-0:11', true]);
  assert.deepEqual(hover(1000), ['LIVE', true]);
  assert.deepEqual(hover(0), ['-1:40', true]);
  // A seek range that cannot be read shows no tooltip.
  pg.fire(bar, 'pointerleave', { pointerType: 'mouse' });
  assert.equal(tip.classList.contains('show'), false);
  pg.shakaPlayer.seekRange = () => { throw new Error('no range'); };
  pg.fire(bar, 'pointerenter', { pointerType: 'mouse', clientX: 500 });
  assert.equal(tip.classList.contains('show'), false);
});

test("a live channel's bar is drawn from its seek range, which need not start at 0", async t => {
  const pg = await livePage(t, 25), video = pg.video;
  const drawn = () => [pg.el('prog-fill').style.width, pg.el('prog-thumb').style.left, pg.el('prog-buf').style.width,
    pg.el('time-disp').textContent, pg.el('prog-wrap').getAttribute('aria-valuenow'), pg.el('prog-wrap').getAttribute('aria-valuetext'),
    pg.el('btn-live').classList.contains('behind')];
  const progress = () => pg.playback.emit({ type: 'progress' });
  video.buffered = { length: 1, end: () => 380 };
  progress();
  assert.deepEqual(drawn(), ['25%', '25%', '80%', '-1:15', '25', '-1:15', true]);
  // Nothing buffered, a buffer beyond the end, and a position outside the range.
  video.buffered = { length: 0, end: () => 0 };
  progress();
  assert.equal(pg.el('prog-buf').style.width, '0%');
  video.buffered = { length: 1, end: () => 900 };
  video.currentTime = 500;
  progress();
  assert.deepEqual([pg.el('prog-buf').style.width, pg.el('prog-fill').style.width], ['100%', '100%']);
  video.currentTime = 200;
  progress();
  assert.equal(pg.el('prog-fill').style.width, '0%');
  // At the edge the time text is empty and the indicator says LIVE.
  video.currentTime = 395;
  progress();
  assert.deepEqual(drawn().slice(3), ['', '95', 'LIVE', false]);
  // A seek range that cannot be read leaves what is drawn.
  const before = drawn();
  pg.shakaPlayer.seekRange = () => { throw new Error('no range'); };
  video.currentTime = 310;
  progress();
  assert.deepEqual(drawn(), before);
});

test('the time text of a VOD is the position over the length', async t => {
  const pg = await pageHarness(t);
  pg.video.duration = 125; pg.video.currentTime = 65;
  pg.playback.emit({ type: 'progress' });
  assert.equal(pg.el('time-disp').textContent, '1:05 / 2:05');
  assert.equal(pg.el('prog-wrap').getAttribute('aria-valuetext'), '1:05 / 2:05');
  // A length that is not known reads 0:00.
  pg.video.duration = Infinity;
  pg.playback.emit({ type: 'progress' });
  assert.equal(pg.el('time-disp').textContent, '1:05 / 0:00');
});

test('the progress bar reports the position as a percentage', async t => {
  const pg = await pageHarness(t), bar = pg.el('prog-wrap');
  pg.video.duration = 100;
  for (const at of [0, 50, 100, 25]) {
    pg.video.currentTime = at;
    pg.playback.emit({ type: 'progress' });
    assert.equal(bar.getAttribute('aria-valuenow'), String(at), `${at}`);
  }
});

test('releasing a drag away from the progress bar hides its tooltip; releasing over it leaves it', async t => {
  const release = async over => {
    const pg = await pageHarness(t), bar = pg.el('prog-wrap'), tip = pg.el('prog-tip');
    bar.rect = { left: 0, width: 1000 };
    const pointer = more => ({ pointerId: 1, pointerType: 'mouse', ...more });
    pg.fire(bar, 'pointerenter', pointer({ clientX: 100 }));
    pg.fire(bar, 'pointerdown', pointer({ button: 0, clientX: 100 }));
    if (!over) pg.fire(bar, 'pointerleave', pointer({ clientX: 100 }));
    assert.equal(tip.classList.contains('show'), true, 'the tooltip follows the drag');
    pg.fire(bar, 'pointerup', pointer({ clientX: 300 }));
    return tip.classList.contains('show');
  };
  assert.equal(await release(false), false);
  assert.equal(await release(true), true);
});

const VOLUME_KEY = 'sluice.player.volume';
const savedVolume = pg => JSON.parse(pg.storage.getItem(VOLUME_KEY));

test('the volume the viewer sets is saved with its mute: slider, mute button, keyboard step', async t => {
  const pg = await pageHarness(t), slider = pg.el('vol-slider');
  assert.equal(pg.storage.getItem(VOLUME_KEY), null);
  slider.value = '0.4';
  pg.fire(slider, 'input');
  assert.deepEqual([pg.video.volume, pg.video.muted, savedVolume(pg)], [0.4, false, { volume: 0.4, muted: false }]);
  slider.value = '0';
  pg.fire(slider, 'input');
  assert.deepEqual([pg.video.muted, savedVolume(pg)], [true, { volume: 0, muted: true }]);
  slider.value = '0.5';
  pg.fire(slider, 'input');
  pg.fire('btn-mute', 'click');
  assert.deepEqual([pg.video.muted, savedVolume(pg)], [true, { volume: 0.5, muted: true }]);
  pg.fire('btn-mute', 'click');
  assert.deepEqual(savedVolume(pg), { volume: 0.5, muted: false });
  pg.fire('wrap', 'keydown', keydown('ArrowDown'));
  assert.deepEqual([pg.video.volume, savedVolume(pg)], [0.45, { volume: 0.45, muted: false }]);
  pg.fire('wrap', 'keydown', keydown('m'));
  assert.deepEqual(savedVolume(pg), { volume: 0.45, muted: true });
});

test('a later visit starts with the saved volume and mute, clamped to 0 to 1', async t => {
  const visit = async saved => (await pageHarness(t, { storage: mapStorage({ [VOLUME_KEY]: saved }) })).video;
  const video = await visit(JSON.stringify({ volume: 0.3, muted: true }));
  assert.deepEqual([video.volume, video.muted], [0.3, true]);
  const loud = await visit(JSON.stringify({ volume: 7, muted: false }));
  assert.deepEqual([loud.volume, loud.muted], [1, false]);
  const low = await visit(JSON.stringify({ volume: -2, muted: false }));
  assert.deepEqual([low.volume, low.muted], [0, false]);
});

test('a saved volume that is not JSON, or a storage that throws, leaves the defaults and the page still starts', async t => {
  const broken = { getItem() { throw new Error('blocked'); }, setItem() { throw new Error('blocked'); }, removeItem() { throw new Error('blocked'); } };
  for (const storage of [mapStorage({ [VOLUME_KEY]: 'not json' }), mapStorage({ [VOLUME_KEY]: 'null' }), broken]) {
    const pg = await pageHarness(t, { storage });
    assert.deepEqual([pg.video.volume, pg.video.muted], [1, false]);
    assert.deepEqual(pg.playback.calls, [['start']]);
    // Saving into it does not break the controls either.
    pg.el('vol-slider').value = '0.2';
    pg.fire('vol-slider', 'input');
    assert.equal(pg.video.volume, 0.2);
  }
});

test('a mute the viewer did not ask for is not saved', async t => {
  const pg = await pageHarness(t, { storage: mapStorage({ [VOLUME_KEY]: JSON.stringify({ volume: 0.8, muted: false }) }) });
  pg.video.muted = true;
  pg.playback.emit({ type: 'autoplay', started: true, muted: true });
  assert.deepEqual(savedVolume(pg), { volume: 0.8, muted: false });
  const fresh = await pageHarness(t);
  fresh.video.muted = true;
  assert.equal(fresh.storage.getItem(VOLUME_KEY), null);
});

test("PlayReady is offered at the channel's license URL, with Widevine when both are on", async t => {
  const servers = async drm => JSON.stringify((await (await pageHarness(t, { health: { running: true, manifest_url: '/m.mpd', drm } })).playback.options.source()).drmServers);
  assert.equal(await servers({ playready: true, widevine: false }), JSON.stringify({ 'com.microsoft.playready': '/v1/channels/c1/license/playready' }));
  assert.equal(await servers({ playready: true, widevine: true }), JSON.stringify({
    'com.widevine.alpha': '/v1/channels/c1/license/widevine', 'com.microsoft.playready': '/v1/channels/c1/license/playready' }));
});

test("the source's DRM servers reach the player's configuration before it loads", async t => {
  const drmServers = { 'com.widevine.alpha': '/lic/widevine', 'com.microsoft.playready': '/lic/playready' };
  const h = await harness(t, { source: async () => ({ manifestURL: '/channel/master.m3u8', drmServers }) });
  let configuredAtLoad = null;
  h.player.loadHandler = async () => { configuredAtLoad = h.player.configs.findLast(c => c.drm); };
  await h.playback.start();
  assert.equal(h.player.loads.length, 1);
  assert.deepEqual(configuredAtLoad?.drm.servers, drmServers);
});

// A live channel can start clear and become protected: health then reports
// the system it serves, and a recovery reload must configure its server.
test('a recovery reload reads the source again and configures its DRM servers before loading', async t => {
  const answers = [
    { manifestURL: '/channel/manifest.mpd', drmServers: {} },
    { manifestURL: '/channel/manifest.mpd', drmServers: { 'com.widevine.alpha': '/lic/widevine' } },
  ];
  let reads = 0;
  const h = await harness(t, { live: true, source: async () => answers[Math.min(reads++, answers.length - 1)] });
  const atLoad = [];
  h.player.loadHandler = async () => { atLoad.push(h.player.configs.findLast(c => c.drm)?.drm.servers); };
  await h.playback.start();
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(1000);
  assert.equal(reads, 2);
  assert.equal(h.player.loads.length, 2);
  assert.deepEqual(atLoad, [{}, { 'com.widevine.alpha': '/lic/widevine' }]);
});

test('the page asks for health again for each source it hands playback, and keeps the last answer if that fails', async t => {
  const pg = await pageHarness(t, { health: { running: true, manifest_url: '/m.mpd', drm: { playready: false, widevine: false } } });
  const first = await pg.playback.options.source();
  assert.equal(JSON.stringify(first.drmServers), '{}');
  pg.answerHealth({ running: true, manifest_url: '/m.mpd', drm: { playready: true, widevine: false } });
  const second = await pg.playback.options.source();
  assert.equal(JSON.stringify(second.drmServers), JSON.stringify({ 'com.microsoft.playready': '/v1/channels/c1/license/playready' }));
  pg.answerHealth(null);
  const third = await pg.playback.options.source();
  assert.equal(JSON.stringify(third.drmServers), JSON.stringify(second.drmServers));
  assert.deepEqual(pg.fetched, ['/v1/channels/c1/health', '/v1/channels/c1/health', '/v1/channels/c1/health']);
});

// An outage: from a critical error on, the channel answers health with
// running:false and no manifest, and every load fails, for ms (Infinity:
// it never comes back). What is returned is when, after the error, each
// load was tried, and when the page gave up (null: it did not).
async function outage(t, ms, { watchFor = 400000 } = {}) {
  t.mock.method(console, 'warn', () => {});
  t.mock.method(console, 'error', () => {});
  // The real playback keeps time with the global clock: mocked here.
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'], now: 0 });
  const pg = await pageHarness(t, { real: true });
  const now = () => Date.now();
  const p = pg.shakaPlayer, t0 = now(), up = () => now() - t0 >= ms;
  const loads = [];
  p.loadHandler = async () => { loads.push(now() - t0); if (!up()) throw new Error('offline'); };
  if (pg.answerHealth) pg.answerHealth({ title: 'Channel One', get running() { return up(); },
    get manifest_url() { return up() ? '/v1/channels/c1/manifest.m3u8' : undefined; },
    get drm() { return up() ? { playready: false, widevine: false } : undefined; } });
  p.emit('error', { severity: 2 });
  let gaveUpAt = null;
  for (let at = 0; at < watchFor && gaveUpAt === null; at += 250) {
    t.mock.timers.tick(250); await pg.clock.advance(250); await pg.settle();
    if (pg.el('error-box').classList.contains('show')) gaveUpAt = now() - t0;
  }
  return { loads, gaveUpAt, playing: !pg.video.paused && gaveUpAt === null };
}

// What recovery does through an outage is what it did before the page asked
// for health again on each reload (6718f9a, which reused its first answer):
// a running:false answer must not end an attempt before its loads are tried.
// The times are those that commit's page and playback give for the same
// outage, in milliseconds after the error.
const BASE_LOADS = [1000, 2000, 4000, 8000, 16000, 18000, 19000, 21000, 25000, 33000, 37000, 38000, 40000, 44000,
  52000, 60000, 61000, 63000, 67000, 75000, 91000, 92000, 94000, 98000, 106000, 136000, 137000, 139000, 143000, 151000];
const baseLoadsUntil = ms => [...BASE_LOADS.filter(at => at < ms), BASE_LOADS.find(at => at >= ms)];

test('through a 5 s outage recovery loads the manifest at the times it did before', async t => {
  assert.deepEqual(await outage(t, 5000), { loads: baseLoadsUntil(5000), gaveUpAt: null, playing: true });
});

test('a 90 s outage, longer than six quick recovery attempts, still recovers', async t => {
  assert.deepEqual(await outage(t, 90000), { loads: baseLoadsUntil(90000), gaveUpAt: null, playing: true });
});

test('a channel that never comes back is given up on when it was before', async t => {
  assert.deepEqual(await outage(t, Infinity), { loads: BASE_LOADS, gaveUpAt: 151000, playing: false });
});

test('the fullscreen button leaves picture-in-picture and asks for fullscreen in one click; in fullscreen it leaves', async t => {
  const pg = await pageHarness(t, { pip: true }), wrap = pg.el('wrap'), doc = pg.document, done = [];
  wrap.requestFullscreen = async () => { done.push('enter fullscreen'); };
  doc.exitPictureInPicture = async () => { done.push('leave picture-in-picture'); };
  doc.exitFullscreen = async () => { done.push('leave fullscreen'); };
  const click = () => { done.length = 0; pg.fire('btn-fs', 'click'); return [...done]; };
  doc.pictureInPictureElement = pg.video;
  assert.deepEqual(click(), ['leave picture-in-picture', 'enter fullscreen']);
  doc.pictureInPictureElement = null;
  assert.deepEqual(click(), ['enter fullscreen']);
  doc.fullscreenElement = wrap;
  assert.deepEqual(click(), ['leave fullscreen']);
});

test('the Media Session seeks ten seconds either way for VOD and has no seek handlers for a live channel', async t => {
  const pg = await pageHarness(t), handlers = pg.navigator.mediaSession.handlers;
  pg.video.currentTime = 50;
  pg.playback.emit({ type: 'state', state: { ...LOADING, ready: true } });
  handlers.seekbackward();
  pg.video.currentTime = 50;
  handlers.seekforward();
  assert.deepEqual(pg.playback.seeks(), [40, 60]);
  pg.playback.emit({ type: 'state', state: { ...LOADING, ready: true, live: true } });
  assert.deepEqual([handlers.seekbackward, handlers.seekforward], [null, null]);
  pg.playback.emit({ type: 'state', state: { ...LOADING, ready: true, live: false } });
  assert.deepEqual([typeof handlers.seekbackward, typeof handlers.seekforward], ['function', 'function']);
});

test('the quality menu moves its focus with the arrow keys and wraps, and Escape and Tab close it', async t => {
  const pg = await pageHarness(t), menu = pg.el('qual-menu'), button = pg.el('qual-btn');
  const items = () => menu.children;
  pg.playback.emit({ type: 'quality', view: { badge: '1080', pinned: true, buttonLabel: '畫質', items: [
    { label: '自動', height: null, checked: false }, { label: '1080p', height: 1080, checked: true }, { label: '720p', height: 720, checked: false }] } });
  const at = () => items().indexOf(pg.document.activeElement);
  const key = (name, target = pg.document.activeElement) => pg.fire(target, 'keydown', keydown(name));
  // Opened from the keyboard, the focus lands on the checked item once a frame has run.
  const opened = pg.fire(button, 'keydown', keydown('ArrowDown'));
  assert.equal(opened.defaultPrevented, true);
  assert.equal(menu.classList.contains('open'), true);
  assert.equal(at(), -1);
  pg.runFrames();
  assert.equal(at(), 1);
  assert.equal(key('ArrowDown').defaultPrevented, true);
  assert.equal(at(), 2);
  key('ArrowDown'); assert.equal(at(), 0, 'down from the last wraps to the first');
  key('ArrowUp'); assert.equal(at(), 2, 'up from the first wraps to the last');
  key('ArrowUp'); assert.equal(at(), 1);
  key('Home'); assert.equal(at(), 0);
  key('End'); assert.equal(at(), 2);
  key('Escape');
  assert.deepEqual([menu.classList.contains('open'), pg.document.activeElement], [false, button]);
  // Tab closes the menu and leaves the focus where Tab will take it from.
  pg.fire(button, 'keydown', keydown('Enter'));
  pg.runFrames();
  const item = pg.document.activeElement;
  assert.equal(at(), 1);
  const tab = key('Tab');
  assert.deepEqual([menu.classList.contains('open'), tab.defaultPrevented, pg.document.activeElement], [false, false, item]);
});

// ── Subtitles: the Track preference and the tracks menu ─────────────────────
// tracks.mjs is pure: tracks in, names, preference and menu out.
const tracksModule = import('./static/player/tracks.mjs');
const textTrack = (id, language, more = {}) => ({
  id, language, label: null, kind: 'subtitle', roles: ['subtitle'], forced: false, active: false,
  primary: false, mimeType: 'text/vtt', codecs: null, ...more,
});
const namesOf = async (...tracks) => (await tracksModule).trackNames(tracks);
const nameOf = async track => (await namesOf(track))[0];

test('a track is named by its language in Traditional Chinese, with what the origin adds in full-width parentheses', async () => {
  // The language alone: a plain subtitle or main role, and an empty label, add nothing.
  assert.equal(await nameOf(textTrack(1, 'en')), '英文');
  assert.equal(await nameOf(textTrack(1, 'ja', { roles: ['main'], kind: '' })), '日文');
  assert.equal(await nameOf(textTrack(1, 'ja', { roles: [], kind: null, label: '' })), '日文');
  assert.equal(await nameOf(textTrack(1, 'en-US')), '英文（美國）');
  // Odd casing is the playlist's, not the viewer's.
  for (const code of ['zh-HANT', 'zh-hant', 'zh-Hant']) assert.equal(await nameOf(textTrack(1, code)), '繁體中文', code);
  // A label that only restates the language adds nothing: its English name, its
  // Traditional Chinese name, its own name, or the code, in any case.
  for (const [language, label] of [['en', 'English'], ['en', ' english '], ['en', '英文'], ['ja', 'Japanese'], ['ja', '日本語'],
    ['zh-HANT', 'Traditional Chinese'], ['zh-HANT', '繁體中文'], ['en', 'EN'], ['en-US', 'en-us'], ['en-US', 'English'], ['ja', 'ja']]) {
    assert.equal(await nameOf(textTrack(1, language, { label })), (await nameOf(textTrack(1, language))), `${language} / ${label}`);
  }
  // One that says more is shown.
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'English (Commentary)' })), '英文（English (Commentary)）');
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'Director\'s cut' })), '英文（Director\'s cut）');
  // Roles and kinds, in the viewer's words; a role the table lacks is shown as it came.
  for (const [role, said] of [['caption', '隱藏式字幕'], ['commentary', '解說'], ['description', '口述影像'], ['dub', '配音'], ['alternate', 'alternate']]) {
    assert.equal(await nameOf(textTrack(1, 'en', { roles: [role] })), `英文（${said}）`, role);
  }
  assert.equal(await nameOf(textTrack(1, 'en', { roles: [], kind: 'caption' })), '英文（隱藏式字幕）', 'the kind says it when no role does');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: ['subtitle', 'caption'], kind: 'caption' })), '英文（隱藏式字幕）', 'said once');
  // Several additions share one pair of parentheses; the label comes first.
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'Kids', roles: ['subtitle', 'caption', 'commentary'] })), '英文（Kids、隱藏式字幕、解說）');
  // Forced comes last, from the flag or from the role or kind.
  assert.equal(await nameOf(textTrack(1, 'en', { forced: true })), '英文（強制）');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: ['forced-subtitle'] })), '英文（強制）');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: [], kind: 'forced' })), '英文（強制）');
  assert.equal(await nameOf(textTrack(1, 'en', { forced: true, label: 'Kids', roles: ['caption', 'forced-subtitle'] })), '英文（Kids、隱藏式字幕、強制）');
  // No usable language.
  for (const language of [undefined, null, '', 'und', 'UND']) {
    assert.equal(await nameOf(textTrack(1, language)), '未知語言', String(language));
  }
  assert.equal(await nameOf(textTrack(1, 'und', { roles: ['commentary'] })), '未知語言（解說）');
  // Without a name for the code, the code itself.
  assert.equal(await nameOf(textTrack(1, 'xx')), 'xx');
});

test('the underscore and plural spellings of a role or kind are named like the ones with a hyphen or in the singular', async () => {
  assert.equal(await nameOf(textTrack(1, 'en', { roles: ['forced_subtitle'] })), '英文（強制）');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: [], kind: 'forced_subtitle' })), '英文（強制）');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: ['forced-subtitle', 'forced_subtitle'] })), '英文（強制）', 'said once');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: [], kind: 'captions' })), '英文（隱藏式字幕）');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: ['captions'] })), '英文（隱藏式字幕）');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: [], kind: 'subtitles' })), '英文');
  assert.equal(await nameOf(textTrack(1, 'en', { roles: ['subtitles'], kind: 'subtitles' })), '英文');
  const { wantOf, matchText } = await tracksModule;
  assert.deepEqual(wantOf(textTrack(1, 'en', { roles: ['forced_subtitle'] })), { language: 'en', role: 'forced' });
  const forced = textTrack(1, 'en', { roles: ['forced_subtitle'] }), plain = textTrack(2, 'en');
  assert.equal(matchText([forced, plain], { language: 'en', role: 'caption' }).id, 2, 'a forced track is not the first choice');
});

test('tracks whose names come out the same are numbered in order, and the others are not', async () => {
  assert.deepEqual(await namesOf(textTrack(1, 'ja'), textTrack(2, 'en'), textTrack(3, 'ja')), ['日文 1', '英文', '日文 2']);
  assert.deepEqual(await namesOf(textTrack(1, 'ja'), textTrack(2, 'ja', { roles: ['commentary'] })), ['日文', '日文（解說）']);
  assert.deepEqual(await namesOf(textTrack(1, 'ja', { roles: ['commentary'] }), textTrack(2, 'ja', { roles: ['commentary'] }), textTrack(3, 'ja', { roles: ['commentary'] })),
    ['日文（解說） 1', '日文（解說） 2', '日文（解說） 3']);
  assert.deepEqual(await namesOf(textTrack(1, null), textTrack(2, 'und')), ['未知語言 1', '未知語言 2']);
  assert.deepEqual(await namesOf(), []);
});

test('a subtitle label that already mentions its role or its forced flag is not followed by the word for it', async () => {
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'English (forced)', forced: true })), '英文（English (forced)）');
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'English CC', roles: [], kind: 'caption' })), '英文（English CC）');
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'English captions', roles: ['captions'] })), '英文（English captions）');
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'Kids 強制', roles: ['caption'], forced: true })), '英文（Kids 強制、隱藏式字幕）');
  // A label that says something else is followed by the word, and "access" is no "cc".
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'Easy access', roles: [], kind: 'caption' })), '英文（Easy access、隱藏式字幕）');
  assert.equal(await nameOf(textTrack(1, 'en', { label: 'Kids', forced: true })), '英文（Kids、強制）');
});

test('without Intl.DisplayNames, or when it only hands the code back, the code is shown', async t => {
  const real = Intl.DisplayNames;
  t.after(() => { Intl.DisplayNames = real; });
  Intl.DisplayNames = undefined;
  assert.equal(await nameOf(textTrack(1, 'en')), 'en');
  assert.equal(await nameOf(textTrack(1, 'zh-HANT', { label: 'Traditional Chinese' })), 'zh-HANT（Traditional Chinese）');
  Intl.DisplayNames = class { of(code) { return code; } };
  assert.equal(await nameOf(textTrack(1, 'ja')), 'ja');
  Intl.DisplayNames = class { of() { throw new RangeError('invalid_argument'); } };
  assert.equal(await nameOf(textTrack(1, 'ja')), 'ja');
});

test('the Track preference reads and writes one JSON value, and anything it cannot read is no preference', async () => {
  const { parsePreference, serialisePreference } = await tracksModule;
  const en = { language: 'en', role: 'subtitle' };
  assert.deepEqual(parsePreference('{"text":{"language":"en","role":"subtitle"}}'), { text: en });
  assert.deepEqual(parsePreference('{"text":"off","textOn":{"language":"ja","role":"subtitle"}}'),
    { text: 'off', textOn: { language: 'ja', role: 'subtitle' } });
  // The audio half belongs to a later piece; it is read and handed back untouched.
  assert.deepEqual(parsePreference('{"text":"off","audio":{"language":"ja","role":"alternate"}}'),
    { text: 'off', audio: { language: 'ja', role: 'alternate' } });
  assert.deepEqual(parsePreference('{"audio":{"language":"ja","role":""}}'), { audio: { language: 'ja', role: '' } });
  // A missing role is an empty one; unknown keys are ignored.
  assert.deepEqual(parsePreference('{"text":{"language":"en"},"other":1}'), { text: { language: 'en', role: '' } });
  // No preference, or one that cannot be read: nothing, and never an exception.
  for (const raw of [null, undefined, '', 'not json', '{', 'null', '[]', '"off"', '7', 'true', '{}',
    '{"text":7}', '{"text":"on"}', '{"text":null}', '{"text":[]}', '{"text":{}}', '{"text":{"language":""}}',
    '{"text":{"language":7,"role":"x"}}', '{"text":{"language":"en","role":7}}', '{"audio":"off"}', '{"audio":{"language":""}}']) {
    assert.deepEqual(parsePreference(raw), {}, String(raw));
  }
  // A bad half does not spoil the good one.
  assert.deepEqual(parsePreference('{"text":7,"audio":{"language":"ja","role":"alternate"}}'), { audio: { language: 'ja', role: 'alternate' } });
  // Writing gives back what reading takes, and leaves out what is not set.
  for (const pref of [{ text: en }, { text: 'off' }, { text: 'off', textOn: en }, { text: en, textOn: en, audio: { language: 'ja', role: '' } }, {}]) {
    assert.deepEqual(parsePreference(serialisePreference(pref)), pref);
  }
  assert.equal(serialisePreference({ text: 'off' }), '{"text":"off"}');
  assert.equal(serialisePreference({ text: undefined, textOn: en }), '{"textOn":{"language":"en","role":"subtitle"}}');
});

test('a Track preference means the track with its language and role, else its language, else its base language', async () => {
  const { matchText, wantOf } = await tracksModule;
  const find = (tracks, want) => matchText(tracks, want)?.id ?? null;
  const want = (language, role = 'subtitle') => ({ language, role });
  const en = textTrack(1, 'en'), ja = textTrack(2, 'ja'), enCommentary = textTrack(3, 'en', { roles: ['commentary'] });
  // Language and role come first, whatever the order.
  assert.equal(find([en, enCommentary], want('en', 'commentary')), 3);
  assert.equal(find([enCommentary, en], want('en', 'subtitle')), 1);
  // Else the language alone: the first, and a plain one before a forced one.
  assert.equal(find([ja, en, enCommentary], want('en', 'caption')), 1);
  const forced = textTrack(4, 'en', { forced: true });
  assert.equal(find([forced, enCommentary], want('en', 'caption')), 3, 'not the forced one while another will do');
  assert.equal(find([forced], want('en', 'caption')), 4, 'the forced one when it is all there is');
  assert.equal(find([forced, en], want('en', 'forced')), 4);
  // Case does not matter, and neither does how the playlist wrote the script.
  assert.equal(find([textTrack(5, 'zh-HANT')], want('zh-Hant')), 5);
  assert.equal(find([textTrack(5, 'zh-Hant')], want('ZH-hant')), 5);
  // An exact language beats a base one, in either direction.
  const enUS = textTrack(6, 'en-US');
  assert.equal(find([enUS, en], want('en')), 1);
  assert.equal(find([en, enUS], want('en-US')), 6);
  // A base language is used when there is no exact one: en-US finds a stored en and the reverse.
  assert.equal(find([ja, enUS], want('en')), 6);
  assert.equal(find([ja, en], want('en-GB')), 1);
  assert.equal(find([textTrack(7, 'en-GB'), textTrack(8, 'en-US', { roles: ['commentary'] })], want('en-AU', 'commentary')), 8, 'role still counts among the base matches');
  // Another language, or none: nothing.
  assert.equal(find([ja, en], want('fr')), null);
  assert.equal(find([ja, en], want('zh-Hant')), null);
  assert.equal(find([], want('en')), null);
  assert.equal(find([textTrack(9, null)], want('en')), null);
  assert.equal(find([textTrack(9, null)], want('und')), 9, 'a track with no language is und');
  // What a track is remembered as.
  assert.deepEqual(wantOf(textTrack(1, 'zh-HANT')), { language: 'zh-HANT', role: 'subtitle' });
  assert.deepEqual(wantOf(textTrack(1, 'en', { roles: ['commentary', 'subtitle'] })), { language: 'en', role: 'commentary' });
  assert.deepEqual(wantOf(textTrack(1, 'en', { roles: [], kind: 'caption' })), { language: 'en', role: 'caption' });
  assert.deepEqual(wantOf(textTrack(1, 'en', { roles: [], kind: null })), { language: 'en', role: '' });
  assert.deepEqual(wantOf(textTrack(1, 'en', { forced: true })), { language: 'en', role: 'forced' });
  assert.deepEqual(wantOf(textTrack(1, null)), { language: 'und', role: 'subtitle' });
});

test('the exact-language step of a Track preference ignores case, so the exact track beats a base-language one', async () => {
  const { matchText } = await tracksModule;
  const find = (tracks, language) => matchText(tracks, { language, role: 'subtitle' })?.id ?? null;
  // zh-Hans comes first: only an exact match that ignores case reaches zh-HANT.
  assert.equal(find([textTrack(1, 'zh-Hans'), textTrack(2, 'zh-HANT')], 'zh-Hant'), 2);
  assert.equal(find([textTrack(1, 'en-GB'), textTrack(2, 'en-US')], 'en-us'), 2);
  assert.equal(find([textTrack(1, 'en-GB'), textTrack(2, 'en-US')], 'EN-gb'), 1);
});

test('the tracks menu has a 字幕 section with 關閉 first and the current track checked, and no section with nothing to choose', async () => {
  const { menuModel } = await tracksModule;
  assert.deepEqual(menuModel({ text: [] }), { sections: [] });
  assert.deepEqual(menuModel({}), { sections: [] });
  const tracks = [textTrack(10, 'en'), textTrack(12, 'ja', { roles: ['commentary'] }), textTrack(14, 'zh-HANT', { forced: true })];
  assert.deepEqual(menuModel({ text: tracks }), { sections: [{ key: 'text', title: '字幕', items: [
    { label: '關閉', id: null, checked: true },
    { label: '英文', id: 10, checked: false },
    { label: '日文（解說）', id: 12, checked: false },
    { label: '繁體中文（強制）', id: 14, checked: false },
  ] }] });
  const second = tracks.map(t => ({ ...t, active: t.id === 12 }));
  assert.deepEqual(menuModel({ text: second }).sections[0].items.map(i => i.checked), [false, false, true, false]);
  // One track is still a choice: it or off.
  assert.equal(menuModel({ text: [textTrack(1, 'en')] }).sections[0].items.length, 2);
  // Names are numbered across the section.
  assert.deepEqual(menuModel({ text: [textTrack(1, 'ja'), textTrack(2, 'ja')] }).sections[0].items.map(i => i.label), ['關閉', '日文 1', '日文 2']);
});

// ── Audio: names, the audio half of the preference, the menu's second section ──
// An audio track as Shaka lists it: no id, and what the gateway serves may lack
// the label, the channels and the codec.
const audioTrack = (language, more = {}) => ({
  language, label: null, roles: [], channelsCount: null, codecs: 'mp4a.40.2', mimeType: 'audio/mp4',
  audioSamplingRate: null, active: false, primary: false, ...more,
});
const audioNamesOf = async (...tracks) => (await tracksModule).audioNames(tracks);
const audioNameOf = async track => (await audioNamesOf(track))[0];

test('an audio track is named by its language, with what the origin adds in full-width parentheses', async () => {
  // Main, alternate and no role add nothing.
  assert.equal(await audioNameOf(audioTrack('en', { roles: ['main'] })), '英文');
  assert.equal(await audioNameOf(audioTrack('ja', { roles: ['alternate'] })), '日文');
  assert.equal(await audioNameOf(audioTrack('ja', { roles: [] })), '日文');
  assert.equal(await audioNameOf(audioTrack('ja', { roles: undefined })), '日文');
  assert.equal(await audioNameOf(audioTrack('en-US')), '英文（美國）');
  // Roles in the viewer's words; one the table lacks is shown as it came.
  for (const [role, said] of [['commentary', '解說'], ['description', '口述影像'], ['dub', '配音'], ['karaoke', 'karaoke'], ['Commentary', '解說']]) {
    assert.equal(await audioNameOf(audioTrack('en', { roles: [role] })), `英文（${said}）`, role);
  }
  assert.equal(await audioNameOf(audioTrack('en', { roles: ['main', 'commentary'] })), '英文（解說）');
  // Odd casing is the playlist's, not the viewer's; no language is unknown.
  for (const code of ['zh-HANT', 'zh-hant', 'zh-Hant']) assert.equal(await audioNameOf(audioTrack(code)), '繁體中文', code);
  for (const language of [undefined, null, '', 'und']) assert.equal(await audioNameOf(audioTrack(language)), '未知語言', String(language));
  assert.equal(await audioNameOf(audioTrack(null, { roles: ['dub'] })), '未知語言（配音）');
  // A label that only restates the language adds nothing; one that says more is shown, before the roles.
  for (const [language, label] of [['en', 'English'], ['ja', 'Japanese'], ['ja', '日本語'], ['en', 'EN'], ['en', ' english ']]) {
    assert.equal(await audioNameOf(audioTrack(language, { label })), await audioNameOf(audioTrack(language)), `${language} / ${label}`);
  }
  assert.equal(await audioNameOf(audioTrack('en', { label: 'Director' })), '英文（Director）');
  assert.equal(await audioNameOf(audioTrack('en', { label: 'Director', roles: ['commentary'] })), '英文（Director、解說）');
  // The channel layout and the codec say nothing while the names differ already.
  assert.deepEqual(await audioNamesOf(audioTrack('en', { channelsCount: 6 }), audioTrack('ja', { channelsCount: 2, codecs: 'ac-3' })), ['英文', '日文']);
  assert.deepEqual(await audioNamesOf(), []);
});

test('an audio label that already mentions the role is not followed by the word for it', async () => {
  const name = (label, roles) => audioNameOf(audioTrack('en', { label, roles }));
  assert.equal(await name('English commentary', ['commentary']), '英文（English commentary）');
  assert.equal(await name('Stereo', ['commentary']), '英文（Stereo、解說）');
  assert.equal(await name(null, ['commentary']), '英文（解說）');
  // A label that only restates the language is dropped, so it mentions nothing.
  assert.equal(await name('English', ['commentary']), '英文（解說）');
  assert.equal(await name('Commentary', ['commentary']), '英文（Commentary）');
  assert.equal(await name('解說', ['commentary']), '英文（解說）');
  assert.equal(await name('Audio description', ['description', 'commentary']), '英文（Audio description、解說）');
  assert.equal(await name('Director\'s cut', ['commentary']), '英文（Director\'s cut、解說）');
  // Case does not matter, and a stem is enough.
  assert.equal(await name('COMMENTARY by the cast', ['Commentary']), '英文（COMMENTARY by the cast）');
  assert.equal(await name('Spanish dubbed', ['dub']), '英文（Spanish dubbed）');
  assert.equal(await name('Descriptive audio', ['description']), '英文（Descriptive audio）');
  assert.equal(await name('導演評論', ['commentary']), '英文（導演評論）');
  assert.equal(await name('國語配音', ['dub']), '英文（國語配音）');
  // A role the table lacks is not repeated by a label that holds it, and not hidden by one that does not.
  assert.equal(await name('Karaoke mix', ['karaoke']), '英文（Karaoke mix）');
  assert.equal(await name('Sing along', ['karaoke']), '英文（Sing along、karaoke）');
  // Only the role it mentions is left out.
  assert.equal(await name('Commentary', ['commentary', 'dub']), '英文（Commentary、配音）');
  // A label dropped for restating the language holds no role, even a raw one that spells the same.
  assert.equal(await name('English', ['english']), '英文（english）');
});

test('names that collide once the role word is left out are told apart as any tied names are', async () => {
  const track = more => audioTrack('en', { label: 'Commentary', ...more });
  assert.deepEqual(await audioNamesOf(track({ roles: ['commentary'], channelsCount: 2 }), track({ channelsCount: 6 })),
    ['英文（Commentary、立體聲）', '英文（Commentary、5.1 聲道）']);
  assert.deepEqual(await audioNamesOf(track({ roles: ['commentary'] }), track({})), ['英文（Commentary） 1', '英文（Commentary） 2']);
});

test('audio tracks with the same name get the channel layout, else the codec family, and are numbered only when nothing tells them apart', async () => {
  const en = more => audioTrack('en', more);
  // The channel layout first.
  assert.deepEqual(await audioNamesOf(en({ channelsCount: 2 }), en({ channelsCount: 6 })), ['英文（立體聲）', '英文（5.1 聲道）']);
  assert.deepEqual(await audioNamesOf(en({ channelsCount: 1 }), en({ channelsCount: 8 }), en({ channelsCount: 4 })),
    ['英文（單聲道）', '英文（7.1 聲道）', '英文（4 聲道）']);
  // Even when the codecs differ as well.
  assert.deepEqual(await audioNamesOf(en({ channelsCount: 2, codecs: 'mp4a.40.2' }), en({ channelsCount: 6, codecs: 'ec-3' })), ['英文（立體聲）', '英文（5.1 聲道）']);
  // Else the codec family.
  assert.deepEqual(await audioNamesOf(en({ codecs: 'mp4a.40.2' }), en({ codecs: 'ac-3' }), en({ codecs: 'ec-3' }), en({ codecs: 'opus' })),
    ['英文（AAC）', '英文（Dolby Digital）', '英文（Dolby Digital Plus）', '英文（Opus）']);
  assert.deepEqual(await audioNamesOf(en({ codecs: 'xyz.1.2' }), en({ codecs: 'mp4a.40.5' })), ['英文（xyz）', '英文（AAC）']);
  // It goes inside the parentheses the name already has.
  assert.deepEqual(await audioNamesOf(en({ roles: ['commentary'], channelsCount: 2 }), en({ roles: ['commentary'], channelsCount: 6 })),
    ['英文（解說、立體聲）', '英文（解說、5.1 聲道）']);
  // A track that does not say gets nothing, and still differs from one that does.
  assert.deepEqual(await audioNamesOf(en({ channelsCount: 2 }), en({ channelsCount: null })), ['英文（立體聲）', '英文']);
  // Only the tracks that tie get a detail.
  assert.deepEqual(await audioNamesOf(en({ channelsCount: 2 }), audioTrack('ja', { channelsCount: 2 }), en({ channelsCount: 6 })),
    ['英文（立體聲）', '日文', '英文（5.1 聲道）']);
  // What the channels leave tied, the codec separates.
  assert.deepEqual(await audioNamesOf(en({ channelsCount: 2, codecs: 'mp4a.40.2' }), en({ channelsCount: 2, codecs: 'ac-3' }), en({ channelsCount: 6, codecs: 'ac-3' })),
    ['英文（立體聲、AAC）', '英文（立體聲、Dolby Digital）', '英文（5.1 聲道）']);
  // Nothing tells them apart: numbered in order, the same family does not count as a difference.
  assert.deepEqual(await audioNamesOf(audioTrack('ja'), en(), audioTrack('ja')), ['日文 1', '英文', '日文 2']);
  assert.deepEqual(await audioNamesOf(en({ codecs: 'mp4a.40.2' }), en({ codecs: 'mp4a.40.5' })), ['英文 1', '英文 2']);
  assert.deepEqual(await audioNamesOf(en({ channelsCount: 2 }), en({ channelsCount: 2 }), en({ channelsCount: 6 })),
    ['英文（立體聲） 1', '英文（立體聲） 2', '英文（5.1 聲道）']);
  assert.deepEqual(await audioNamesOf(en({ codecs: null }), en({ codecs: null })), ['英文 1', '英文 2']);
});

test('an audio track has a row key that holds across a new list of the same tracks and tells identical tracks apart by position', async () => {
  const { audioKeys } = await tracksModule;
  const list = () => [audioTrack('en', { roles: ['main'], active: true }), audioTrack('ja', { roles: ['alternate'] }), audioTrack('en', { roles: ['commentary'] })];
  const keys = audioKeys(list());
  assert.equal(new Set(keys).size, 3);
  assert.deepEqual(audioKeys(list().map(t => ({ ...t, active: !t.active }))), keys, 'which one plays is not part of it');
  assert.deepEqual(audioKeys(list().reverse()), [...keys].reverse(), 'it follows the track, not the place');
  assert.deepEqual(audioKeys([audioTrack('zh-HANT'), audioTrack('zh-hant')]).length, 2);
  assert.equal(new Set(audioKeys([audioTrack('ja'), audioTrack('ja'), audioTrack('ja')])).size, 3, 'identical tracks get one key each');
  assert.deepEqual(audioKeys([audioTrack('ja'), audioTrack('ja')]), audioKeys([audioTrack('ja'), audioTrack('ja')]));
  assert.notDeepEqual(audioKeys([audioTrack('en', { channelsCount: 2 })]), audioKeys([audioTrack('en', { channelsCount: 6 })]));
});

test('the audio half of the Track preference is the track language and role, and unknown keys are dropped', async () => {
  const { parsePreference, serialisePreference, wantOf } = await tracksModule;
  assert.deepEqual(wantOf(audioTrack('en', { roles: ['main'] })), { language: 'en', role: 'main' });
  assert.deepEqual(wantOf(audioTrack('ja', { roles: ['alternate'] })), { language: 'ja', role: 'alternate' });
  assert.deepEqual(wantOf(audioTrack('en', { roles: ['Commentary'] })), { language: 'en', role: 'commentary' });
  assert.deepEqual(wantOf(audioTrack('en', { roles: [] })), { language: 'en', role: '' });
  assert.deepEqual(wantOf(audioTrack('zh-HANT')), { language: 'zh-HANT', role: '' });
  assert.deepEqual(wantOf(audioTrack(null)), { language: 'und', role: '' });
  assert.deepEqual(parsePreference('{"audio":{"language":"ja","role":"alternate","label":"x","other":1},"extra":2}'), { audio: { language: 'ja', role: 'alternate' } });
  assert.deepEqual(parsePreference('{"audio":{"language":"ja"}}'), { audio: { language: 'ja', role: '' } });
  const text = { language: 'en', role: 'subtitle' }, audio = { language: 'ja', role: 'alternate' };
  assert.equal(serialisePreference({ text, textOn: text, audio }), '{"text":{"language":"en","role":"subtitle"},"textOn":{"language":"en","role":"subtitle"},"audio":{"language":"ja","role":"alternate"}}');
  assert.equal(serialisePreference({ audio }), '{"audio":{"language":"ja","role":"alternate"}}');
  assert.deepEqual(parsePreference(serialisePreference({ audio })), { audio });
});

test('a remembered audio choice means the track with its language and role, else its language, else its base language, in any case', async () => {
  const { matchText } = await tracksModule;
  const find = (tracks, language, role = '') => { const m = matchText(tracks, { language, role }); return m ? tracks.indexOf(m) : null; };
  const enMain = audioTrack('en', { roles: ['main'] }), ja = audioTrack('ja', { roles: ['alternate'] }), enCom = audioTrack('en', { roles: ['commentary'] });
  const tracks = [enMain, ja, enCom];
  // The role tells the two English tracks apart, whatever the order.
  assert.equal(find(tracks, 'en', 'commentary'), 2);
  assert.equal(find(tracks, 'en', 'main'), 0);
  assert.equal(find([enCom, enMain], 'en', 'main'), 1);
  assert.equal(find(tracks, 'ja', 'alternate'), 1);
  // The language alone when the role is not there: the first of the language.
  assert.equal(find(tracks, 'ja', 'main'), 1);
  assert.equal(find(tracks, 'en', 'dub'), 0);
  assert.equal(find(tracks, 'en', ''), 0);
  // An HLS channel has no roles: a role remembered from DASH still finds its language.
  const hls = [audioTrack('en'), audioTrack('ja')];
  assert.equal(find(hls, 'ja', 'alternate'), 1);
  assert.equal(find(hls, 'en', 'commentary'), 0);
  // Case, and the script's spelling; an exact language beats a base one; a base one is used when that is all there is.
  assert.equal(find([audioTrack('zh-Hans'), audioTrack('zh-HANT')], 'zh-hant'), 1);
  assert.equal(find([audioTrack('en-GB'), audioTrack('en-US')], 'EN-us'), 1);
  assert.equal(find([audioTrack('en-US'), audioTrack('en')], 'en'), 1);
  assert.equal(find([ja, audioTrack('en-US')], 'en'), 1);
  assert.equal(find([ja, audioTrack('en')], 'en-GB'), 1);
  // No such language: nothing, so the stream's own default plays.
  assert.equal(find(tracks, 'fr'), null);
  assert.equal(find([], 'en'), null);
});

test('the tracks menu has a 音軌 section below 字幕, only when the stream has more than one audio track', async () => {
  const { menuModel, audioKeys } = await tracksModule;
  const audio = [audioTrack('en', { roles: ['main'], active: true }), audioTrack('ja', { roles: ['alternate'] }), audioTrack('en', { roles: ['commentary'] })];
  const keys = audioKeys(audio);
  const section = { key: 'audio', title: '音軌', items: [
    { label: '英文', id: keys[0], checked: true }, { label: '日文', id: keys[1], checked: false }, { label: '英文（解說）', id: keys[2], checked: false }] };
  // Only audio.
  assert.deepEqual(menuModel({ audio }), { sections: [section] });
  assert.deepEqual(menuModel({ text: [], audio }), { sections: [section] });
  // Both, text first.
  const text = [textTrack(10, 'en')];
  assert.deepEqual(menuModel({ text, audio }).sections.map(s => s.key), ['text', 'audio']);
  assert.deepEqual(menuModel({ text, audio }).sections[1], section);
  // Only text, and nothing at all: one audio track or none is no choice.
  for (const few of [[], [audioTrack('en', { active: true })]]) {
    assert.deepEqual(menuModel({ text, audio: few }).sections.map(s => s.key), ['text']);
    assert.deepEqual(menuModel({ audio: few }), { sections: [] });
    assert.deepEqual(menuModel({ text: [], audio: few }), { sections: [] });
  }
  // Which one is checked follows the active track, and the list under another Period keeps its keys.
  const second = audio.map((t, i) => ({ ...t, active: i === 2 }));
  assert.deepEqual(menuModel({ audio: second }).sections[0].items.map(i => i.checked), [false, false, true]);
  assert.deepEqual(menuModel({ audio: second.map(t => ({ ...t })) }).sections[0].items.map(i => i.id), keys);
  assert.deepEqual(menuModel({ audio: audio.map(t => ({ ...t, active: false })) }).sections[0].items.map(i => i.checked), [false, false, false]);
  // Names are the audio names: the channels tell two English tracks apart.
  const two = [audioTrack('en', { channelsCount: 2, active: true }), audioTrack('en', { channelsCount: 6 })];
  assert.deepEqual(menuModel({ audio: two }).sections[0].items.map(i => i.label), ['英文（立體聲）', '英文（5.1 聲道）']);
});

// Through createPlayback on the fake Shaka: the choice is Playback's, kept
// across reloads and Period changes, and the page gets a view of the menu.
const TKEY = 'sluice.player.tracks';
const EN = { language: 'en', role: 'subtitle' }, JA = { language: 'ja', role: 'subtitle' };
const subtitleTracks = () => [textTrack(10, 'en', { primary: true }), textTrack(12, 'ja'), textTrack(14, 'zh-HANT', { forced: true })];
// Shaka 5.3.7 streams HLS text only if a track was on when the load began: one
// chosen later gets no cues. A load that ends with the text off therefore turns the
// first track on and off again in the same tick.
const PRIMED = [10, null];
const trackEvents = h => h.events.filter(e => e.type === 'tracks');
const activeText = h => h.player.textTracks.find(t => t.active)?.id ?? null;
const storedTracks = storage => JSON.parse(storage.getItem(TKEY));
async function textHarness(t, { tracks = subtitleTracks(), stored, storage = mapStorage(stored === undefined ? {} : { [TKEY]: stored }) } = {}) {
  const h = await harness(t, { tracks: { storage, key: TKEY } });
  h.player.textTracks = tracks;
  h.storage = storage;
  return h;
}

test('subtitles are off by default, also when the origin marks a track as the default or forced one', async t => {
  const h = await textHarness(t);
  await h.playback.start();
  assert.equal(activeText(h), null);
  assert.deepEqual(h.player.textSelections, PRIMED);
  const view = trackEvents(h).at(-1).view;
  assert.deepEqual(view.sections[0].items.map(i => [i.label, i.checked]), [['關閉', true], ['英文', false], ['日文', false], ['繁體中文（強制）', false]]);
  // The view reaches the page before loaded does.
  const types = h.events.map(e => e.type);
  assert.ok(types.indexOf('tracks') >= 0 && types.indexOf('tracks') < types.indexOf('loaded'));
  assert.equal(h.storage.map.size, 0, 'nothing is saved before the viewer chooses');
});

test('a channel without subtitles gives an empty view and nothing else', async t => {
  const h = await textHarness(t, { tracks: [] });
  await h.playback.start();
  assert.deepEqual(trackEvents(h).at(-1).view, { sections: [] });
  assert.deepEqual(h.player.textSelections, []);
});

test('choosing a track or off selects it and remembers the language, the role, and the last track on', async t => {
  const h = await textHarness(t);
  await h.playback.start();
  h.playback.chooseText(12);
  assert.deepEqual([activeText(h), h.player.textSelections], [12, [...PRIMED, 12]]);
  assert.deepEqual(storedTracks(h.storage), { text: JA, textOn: JA });
  assert.deepEqual(trackEvents(h).at(-1).view.sections[0].items.map(i => i.checked), [false, false, true, false]);
  h.playback.chooseText(null);
  assert.deepEqual([activeText(h), h.player.textSelections], [null, [...PRIMED, 12, null]]);
  assert.deepEqual(storedTracks(h.storage), { text: 'off', textOn: JA }, 'off is remembered, and so is what was on');
  assert.deepEqual(trackEvents(h).at(-1).view.sections[0].items.map(i => i.checked), [true, false, false, false]);
  // A track that is gone is not chosen.
  h.playback.chooseText(99);
  assert.deepEqual(h.player.textSelections, [...PRIMED, 12, null]);
  assert.deepEqual(storedTracks(h.storage), { text: 'off', textOn: JA });
});

test('a remembered choice is applied when the first load is over, and a remembered off keeps everything off', async t => {
  const h = await textHarness(t, { stored: JSON.stringify({ text: EN }) });
  await h.playback.start();
  assert.equal(activeText(h), 10);
  assert.equal(trackEvents(h).at(-1).view.sections[0].items[1].checked, true);
  const types = h.events.map(e => e.type);
  assert.ok(types.indexOf('tracks') < types.indexOf('loaded'));
  const off = await textHarness(t, { stored: JSON.stringify({ text: 'off', textOn: EN }) });
  await off.playback.start();
  assert.deepEqual([activeText(off), off.player.textSelections], [null, PRIMED]);
  // zh-Hant is what the viewer chose elsewhere; this channel calls it zh-HANT.
  const casing = await textHarness(t, { stored: JSON.stringify({ text: { language: 'zh-Hant', role: 'subtitle' } }) });
  await casing.playback.start();
  assert.equal(activeText(casing), 14);
});

test('a remembered language this channel lacks leaves subtitles off and the stored choice as it was', async t => {
  const stored = JSON.stringify({ text: { language: 'fr', role: 'subtitle' }, textOn: { language: 'fr', role: 'subtitle' } });
  const h = await textHarness(t, { stored });
  const writes = [];
  const setItem = h.storage.setItem;
  h.storage.setItem = (k, v) => { writes.push(k); setItem(k, v); };
  await h.playback.start();
  h.player.emit('trackschanged');
  assert.deepEqual([activeText(h), h.player.textSelections, writes, h.storage.getItem(TKEY)], [null, PRIMED, [], stored]);
});

test('the choice survives a recovery reload, and the reload does not select anything before it is loaded', async t => {
  const h = await textHarness(t);
  await h.playback.start();
  h.playback.chooseText(12);
  const during = [];
  // Shaka announces the tracks while the load is still under way.
  h.player.loadHandler = async () => { h.player.emit('trackschanged'); during.push([activeText(h), h.player.textSelections.length]); };
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(1000);
  assert.equal(h.player.loads.length, 2);
  assert.deepEqual(during, [[null, 3]]);
  assert.deepEqual([activeText(h), h.player.textSelections], [12, [...PRIMED, 12, 12]]);
  assert.equal(trackEvents(h).at(-1).view.sections[0].items[2].checked, true);
  // Off survives it too, even though Shaka's own state after a load is off.
  h.playback.chooseText(null);
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(1000);
  assert.deepEqual([h.player.loads.length, activeText(h)], [3, null]);
  assert.deepEqual(h.player.textSelections.slice(-2), PRIMED, 'the new load is primed again');
});

test('the choice follows a Period change to tracks with other ids, and returns when the language does', async t => {
  const h = await textHarness(t);
  await h.playback.start();
  h.playback.chooseText(12);
  // The new Period: the same languages, new ids, and the text is off again.
  h.player.textTracks = [textTrack(20, 'en'), textTrack(22, 'ja'), textTrack(24, 'zh-HANT')];
  h.player.emit('trackschanged');
  assert.equal(activeText(h), 22);
  assert.equal(trackEvents(h).at(-1).view.sections[0].items[2].checked, true);
  // A Period without subtitles: no section, nothing selected, the choice kept.
  h.player.textTracks = [];
  h.player.emit('trackschanged');
  assert.deepEqual(trackEvents(h).at(-1).view, { sections: [] });
  assert.deepEqual(storedTracks(h.storage), { text: JA, textOn: JA });
  h.player.textTracks = [textTrack(30, 'ja')];
  h.player.emit('trackschanged');
  assert.equal(activeText(h), 30);
  // Shaka turning something on by itself is undone: off is the default and the choice.
  const off = await textHarness(t);
  await off.playback.start();
  off.player.textTracks = [textTrack(40, 'en', { active: true })];
  off.player.emit('trackschanged');
  assert.deepEqual([activeText(off), off.player.textSelections], [null, [...PRIMED, null]]);
});

test('a quality change leaves the subtitles alone', async t => {
  const h = await textHarness(t);
  h.player.tracks = ladder();
  await h.playback.start();
  h.playback.chooseText(10);
  h.playback.chooseQuality(1080);
  h.player.emit('variantchanged'); h.player.emit('adaptation');
  assert.deepEqual([activeText(h), h.player.textSelections], [10, [...PRIMED, 10]]);
});

test('C turns subtitles on with the remembered language, else the first track, and off again; it says what it did', async t => {
  const toasts = h => h.events.filter(e => e.type === 'toast').map(e => e.message);
  const h = await textHarness(t, { stored: JSON.stringify({ text: 'off', textOn: JA }) });
  await h.playback.start();
  h.playback.toggleText();
  assert.equal(activeText(h), 12, 'the language that was last on');
  h.playback.toggleText();
  assert.equal(activeText(h), null);
  assert.deepEqual(storedTracks(h.storage), { text: 'off', textOn: JA });
  h.playback.toggleText();
  assert.equal(activeText(h), 12);
  assert.deepEqual(toasts(h), ['字幕：日文', '字幕：關閉', '字幕：日文']);
  // No remembered language: the first track, which is then the choice.
  for (const stored of [undefined, 'not json']) {
    const g = await textHarness(t, { stored });
    await g.playback.start();
    g.playback.toggleText();
    assert.equal(activeText(g), 10, String(stored));
    assert.deepEqual(storedTracks(g.storage), { text: EN, textOn: EN });
  }
  // Pressing C while a track is on turns it off, whichever track it is.
  const on = await textHarness(t, { stored: JSON.stringify({ text: EN }) });
  await on.playback.start();
  on.playback.toggleText();
  assert.equal(activeText(on), null);
});

test('C on a channel that lacks the remembered language shows the first track and leaves what is remembered alone', async t => {
  const toasts = h => h.events.filter(e => e.type === 'toast').map(e => e.message);
  const ZH = { language: 'zh-Hant', role: 'subtitle' };
  for (const stored of [JSON.stringify({ text: ZH, textOn: ZH }), JSON.stringify({ text: 'off', textOn: ZH }),
    JSON.stringify({ text: { language: 'fr', role: '' } })]) {
    const h = await textHarness(t, { stored, tracks: [textTrack(10, 'en'), textTrack(12, 'ja')] });
    await h.playback.start();
    h.playback.toggleText();
    assert.equal(activeText(h), 10, stored);
    assert.equal(h.storage.getItem(TKEY), stored, 'nothing is written');
    assert.equal(toasts(h).at(-1), '字幕：英文');
    assert.equal(trackEvents(h).at(-1).view.sections[0].items[1].checked, true);
    // It stays on through a recovery reload of the same visit, and through a Period change.
    h.player.emit('error', { severity: 2 });
    await h.clock.advance(1000);
    assert.deepEqual([h.player.loads.length, activeText(h)], [2, 10]);
    h.player.textTracks = [textTrack(20, 'en'), textTrack(22, 'ja')];
    h.player.emit('trackschanged');
    assert.equal(activeText(h), 20);
    h.playback.toggleText();
    assert.equal(activeText(h), null);
    assert.equal(h.storage.getItem(TKEY), stored, 'off is not written either');
    assert.equal(toasts(h).at(-1), '字幕：關閉');
    // Off, it stays off through a reload: what is remembered is not on this channel.
    h.player.emit('error', { severity: 2 });
    await h.clock.advance(1000);
    assert.equal(activeText(h), null);
    // A menu choice is a choice: it is remembered, and replaces the temporary track.
    h.playback.toggleText();
    h.playback.chooseText(22);
    assert.deepEqual(storedTracks(h.storage), { text: JA, textOn: JA });
    h.player.emit('error', { severity: 2 });
    await h.clock.advance(3000);
    assert.equal(activeText(h), 22);
    // And off from the menu replaces it too.
    const g = await textHarness(t, { stored, tracks: [textTrack(10, 'en')] });
    await g.playback.start();
    g.playback.toggleText();
    g.playback.chooseText(null);
    g.player.emit('error', { severity: 2 });
    await g.clock.advance(1000);
    assert.equal(activeText(g), null);
    assert.equal(storedTracks(g.storage).text, 'off');
  }
  // The visit after: the channel that has the language shows it, and C turns it off and on again.
  const stored = JSON.stringify({ text: ZH, textOn: ZH });
  const later = await textHarness(t, { stored, tracks: [textTrack(10, 'en'), textTrack(14, 'zh-HANT')] });
  await later.playback.start();
  assert.equal(activeText(later), 14);
  later.playback.toggleText(); later.playback.toggleText();
  assert.equal(activeText(later), 14);
});

test('C on a channel without subtitles says so, and does nothing before the channel has loaded or after the page is gone', async t => {
  const h = await textHarness(t, { tracks: [] });
  const started = h.playback.start();
  h.playback.toggleText();
  await started;
  assert.deepEqual(h.events.filter(e => e.type === 'toast'), [], 'not loaded yet: nothing to say');
  h.playback.toggleText();
  assert.equal(h.events.findLast(e => e.type === 'toast').message, '此頻道沒有字幕');
  assert.deepEqual(h.player.textSelections, []);
  await h.playback.dispose();
  const count = h.events.length;
  h.playback.toggleText(); h.playback.chooseText(null);
  assert.equal(h.events.length, count);
});

test('a storage that throws, or none, still lets the choice live through a reload', async t => {
  const broken = { getItem() { throw new Error('blocked'); }, setItem() { throw new Error('full'); }, removeItem() { throw new Error('blocked'); } };
  for (const storage of [broken, null]) {
    const h = await textHarness(t, { storage });
    await h.playback.start();
    h.playback.chooseText(12);
    h.player.emit('error', { severity: 2 });
    await h.clock.advance(1000);
    assert.equal(activeText(h), 12);
  }
  // No tracks option at all: the choice still works.
  const bare = await harness(t);
  bare.player.textTracks = subtitleTracks();
  await bare.playback.start();
  bare.playback.chooseText(10);
  assert.equal(activeText(bare), 10);
});

test('the audio half of the Track preference is kept when the text choice is saved', async t => {
  const audio = { language: 'ja', role: 'alternate' };
  const h = await textHarness(t, { stored: JSON.stringify({ text: EN, audio }) });
  await h.playback.start();
  h.playback.chooseText(12);
  assert.deepEqual(storedTracks(h.storage), { text: JA, textOn: JA, audio });
});

test('a subtitle save keeps a canonical audio half byte for byte and drops one that is malformed or carries other keys', async t => {
  const canonical = '{"text":{"language":"en","role":"subtitle"},"textOn":{"language":"en","role":"subtitle"},"audio":{"language":"ja","role":"alternate"}}';
  const h = await textHarness(t, { stored: canonical });
  await h.playback.start();
  h.playback.chooseText(10);
  assert.equal(h.storage.getItem(TKEY), canonical);
  for (const audio of ['"ja"', '{"language":7,"role":"x"}', '{"language":""}', 'null']) {
    const g = await textHarness(t, { stored: `{"text":"off","audio":${audio}}` });
    await g.playback.start();
    g.playback.chooseText(10);
    assert.equal(g.storage.getItem(TKEY), '{"text":{"language":"en","role":"subtitle"},"textOn":{"language":"en","role":"subtitle"}}', audio);
  }
  const extra = await textHarness(t, { stored: '{"text":"off","audio":{"language":"ja","role":"alternate","label":"x"}}' });
  await extra.playback.start();
  extra.playback.chooseText(10);
  assert.deepEqual(storedTracks(extra.storage).audio, { language: 'ja', role: 'alternate' });
});

test('text tracks that cannot be read give no view and no exception, and the player events that change the view produce one, until dispose', async t => {
  const h = await textHarness(t);
  await h.playback.start();
  for (const type of ['trackschanged', 'textchanged']) {
    const before = trackEvents(h).length;
    h.player.emit(type);
    assert.equal(trackEvents(h).length, before + 1, type);
  }
  h.player.textError = new Error('no manifest');
  const before = h.events.length;
  h.player.emit('trackschanged'); h.playback.toggleText(); h.playback.chooseText(10);
  assert.equal(h.events.filter(e => e.type === 'tracks').length, trackEvents(h).length);
  assert.deepEqual(h.events.slice(before).filter(e => e.type === 'tracks'), []);
  h.player.textError = null;
  await h.playback.dispose();
  const after = trackEvents(h).length;
  h.player.emit('trackschanged'); h.player.emit('textchanged');
  assert.equal(trackEvents(h).length, after);
});

// ── Audio through createPlayback ────────────────────────────────────────────
// avStream gives the fake Shaka the DASH test stream's audio (en main, ja
// alternate, en commentary) in two heights, as one model: see Player.
const DASH_AUDIO = () => [audioTrack('en', { roles: ['main'], primary: true }), audioTrack('ja', { roles: ['alternate'] }), audioTrack('en', { roles: ['commentary'] })];
function avStream(player, { audio = DASH_AUDIO(), heights = [54, 90] } = {}) {
  player.av = true;
  player.audioTracks = audio;
  player.tracks = audio.flatMap((a, i) => heights.map(height => ({
    id: i * 10 + height, height, bandwidth: height * 1000 + i, language: a.language, audioRoles: a.roles,
    label: a.label, channelsCount: a.channelsCount, audio: i, active: false })));
  player.startVariants();
}
async function audioHarness(t, { stored, storage = mapStorage(stored === undefined ? {} : { [TKEY]: stored }), audio, pinned, text = [], flags = {} } = {}) {
  const quality = { storage, key: QKEY };
  if (pinned) storage.setItem(QKEY, String(pinned));
  const h = await harness(t, { tracks: { storage, key: TKEY }, quality });
  avStream(h.player, { audio });
  h.player.textTracks = text;
  Object.assign(h.player, flags);
  h.storage = storage;
  return h;
}
const audioView = h => trackEvents(h).at(-1).view.sections.find(section => section.key === 'audio');
const idOf = (h, label) => audioView(h).items.find(item => item.label === label).id;
const playing = h => { const v = h.player.tracks.find(x => x.active); return [v.audio, v.height]; };
const preferred = h => h.player.configs.filter(c => c.preferredAudio).map(c => c.preferredAudio);
const JA_AUDIO = { language: 'ja', role: 'alternate' };

test('with no audio choice stored the stream plays its own audio: nothing is selected and no language is configured', async t => {
  for (const stored of [undefined, JSON.stringify({ text: EN, textOn: EN }), 'not json']) {
    const h = await audioHarness(t, { stored, text: subtitleTracks() });
    await h.playback.start();
    assert.deepEqual([playing(h), h.player.audioSelections, preferred(h)], [[0, 90], [], []], String(stored));
    assert.deepEqual(audioView(h).items.map(i => [i.label, i.checked]), [['英文', true], ['日文', false], ['英文（解說）', false]]);
    assert.deepEqual(trackEvents(h).at(-1).view.sections.map(s => s.key), ['text', 'audio']);
    // A reload and a Period change leave it alone too.
    h.player.emit('error', { severity: 2 });
    await h.clock.advance(1000);
    avStream(h.player);
    h.player.emit('trackschanged');
    assert.deepEqual([playing(h), h.player.audioSelections, preferred(h)], [[0, 90], [], []]);
    assert.equal(h.storage.getItem(TKEY), stored === undefined ? null : stored, 'nothing is saved');
  }
  // One audio track is no menu section, and nothing else changes.
  const one = await audioHarness(t, { audio: [audioTrack('en', { roles: ['main'] })] });
  await one.playback.start();
  assert.deepEqual(trackEvents(one).at(-1).view, { sections: [] });
});

test('choosing an audio row selects the track and remembers its language and role', async t => {
  const h = await audioHarness(t);
  const early = h.playback.start();
  h.playback.chooseAudio('x');
  await early;
  assert.deepEqual(h.player.audioSelections, [], 'not before the load is over');
  h.playback.chooseAudio(idOf(h, '日文'));
  assert.deepEqual([playing(h), h.player.audioSelections, storedTracks(h.storage)], [[1, 90], [1], { audio: JA_AUDIO }]);
  assert.deepEqual(audioView(h).items.map(i => i.checked), [false, true, false]);
  assert.deepEqual(preferred(h), [[{ language: 'ja', role: 'alternate' }, { language: 'ja' }]], 'the next load starts on it');
  h.playback.chooseAudio(idOf(h, '英文（解說）'));
  assert.deepEqual([playing(h), storedTracks(h.storage)], [[2, 90], { audio: { language: 'en', role: 'commentary' } }]);
  // The track that plays is not selected again; one that is gone is not chosen.
  const before = h.player.audioSelections.length;
  h.playback.chooseAudio(idOf(h, '英文（解說）'));
  h.playback.chooseAudio('no|such|track#1');
  assert.equal(h.player.audioSelections.length, before);
  assert.deepEqual(storedTracks(h.storage), { audio: { language: 'en', role: 'commentary' } });
  await h.playback.dispose();
  h.playback.chooseAudio(idOf(h, '日文'));
  assert.equal(h.player.audioSelections.length, before);
});

test('an audio choice leaves the text half of the Track preference as it was, and a subtitle choice leaves the audio half', async t => {
  const text = `{"text":${JSON.stringify(EN)},"textOn":${JSON.stringify(EN)}}`;
  const h = await audioHarness(t, { stored: text, text: subtitleTracks() });
  await h.playback.start();
  h.playback.chooseAudio(idOf(h, '日文'));
  assert.equal(h.storage.getItem(TKEY), `${text.slice(0, -1)},"audio":${JSON.stringify(JA_AUDIO)}}`, 'the text half byte for byte');
  h.playback.chooseText(12);
  assert.deepEqual(storedTracks(h.storage), { text: JA, textOn: JA, audio: JA_AUDIO });
  h.playback.chooseText(null);
  assert.deepEqual(storedTracks(h.storage), { text: 'off', textOn: JA, audio: JA_AUDIO });
  assert.equal(h.player.textTracks.find(x => x.active), undefined);
});

test('a remembered audio choice is told to Shaka before the first load and plays from the start; a role it does not honour is corrected after the load', async t => {
  const h = await audioHarness(t, { stored: JSON.stringify({ audio: JA_AUDIO }) });
  const seen = [];
  h.player.loadHandler = async () => { seen.push(preferred(h)); };
  await h.playback.start();
  assert.deepEqual(seen, [[[{ language: 'ja', role: 'alternate' }, { language: 'ja' }]]], 'configured before load');
  assert.deepEqual([playing(h), h.player.audioSelections], [[1, 90], []], 'Shaka started on it: nothing to correct');
  assert.deepEqual(audioView(h).items.map(i => i.checked), [false, true, false]);
  // Shaka that does not honour the preference: corrected once, after the load.
  const late = await audioHarness(t, { stored: JSON.stringify({ audio: { language: 'en', role: 'commentary' } }), flags: { ignoresPreferredAudio: true } });
  const during = [];
  late.player.loadHandler = async () => { late.player.emit('trackschanged'); during.push(late.player.audioSelections.length); };
  await late.playback.start();
  assert.deepEqual([during, late.player.audioSelections, playing(late)], [[0], [2], [2, 90]]);
  assert.equal(audioView(late).items[2].checked, true);
  // A stream without roles (HLS) starts on the language, the role being only the first choice.
  const hls = await audioHarness(t, { stored: JSON.stringify({ audio: JA_AUDIO }), audio: [audioTrack('en'), audioTrack('ja')] });
  await hls.playback.start();
  assert.deepEqual([playing(hls), hls.player.audioSelections], [[1, 90], []]);
  const bare = await audioHarness(t, { stored: JSON.stringify({ audio: { language: 'ja', role: '' } }) });
  await bare.playback.start();
  assert.deepEqual(preferred(bare), [[{ language: 'ja' }]]);
  // 'und' is no language to tell Shaka.
  const und = await audioHarness(t, { stored: JSON.stringify({ audio: { language: 'und', role: '' } }) });
  await und.playback.start();
  assert.deepEqual(preferred(und), []);
});

test('the audio choice survives a recovery reload, also when Shaka does not honour the preference', async t => {
  for (const flags of [{}, { ignoresPreferredAudio: true }]) {
    const h = await audioHarness(t, { flags });
    await h.playback.start();
    h.playback.chooseAudio(idOf(h, '日文'));
    const during = [];
    h.player.loadHandler = async () => { h.player.emit('trackschanged'); during.push(h.player.audioSelections.length); };
    h.player.emit('error', { severity: 2 });
    await h.clock.advance(1000);
    assert.equal(h.player.loads.length, 2);
    assert.deepEqual(during, [1], 'nothing is selected before the load is over');
    assert.deepEqual(playing(h), [1, 90], JSON.stringify(flags));
    assert.equal(audioView(h).items[1].checked, true);
    h.player.emit('error', { severity: 2 });
    await h.clock.advance(3000);
    assert.deepEqual([h.player.loads.length, playing(h)], [3, [1, 90]]);
  }
});

test('the audio choice follows a Period change to new track objects, and a role the channel lacks falls back to the language', async t => {
  const h = await audioHarness(t, { flags: { ignoresPreferredAudio: true } });
  await h.playback.start();
  h.playback.chooseAudio(idOf(h, '英文（解說）'));
  // The new Period: the same languages as new objects, and Shaka back on its own.
  avStream(h.player);
  assert.deepEqual(playing(h), [0, 90]);
  h.player.emit('trackschanged');
  assert.deepEqual(playing(h), [2, 90]);
  assert.equal(audioView(h).items[2].checked, true);
  // The event that announces audio alone does it too.
  avStream(h.player);
  h.player.emit('audiotrackschanged');
  assert.deepEqual(playing(h), [2, 90]);
  // A Period without that role: the language. Without the language: Shaka's own pick, and the choice is kept.
  avStream(h.player, { audio: [audioTrack('ja', { roles: ['alternate'] }), audioTrack('en', { roles: ['main'] })] });
  h.player.emit('trackschanged');
  assert.deepEqual(playing(h), [1, 90], 'the English that is there');
  avStream(h.player, { audio: [audioTrack('fr'), audioTrack('ja', { roles: ['alternate'] })] });
  h.playback.chooseAudio(idOf(h, '日文'));
  avStream(h.player, { audio: [audioTrack('fr'), audioTrack('de')] });
  h.player.emit('trackschanged');
  assert.deepEqual(playing(h), [0, 90]);
  assert.deepEqual(storedTracks(h.storage), { audio: JA_AUDIO });
  // A Period with one track has no section, and the choice is kept.
  avStream(h.player, { audio: [audioTrack('ja')] });
  h.player.emit('trackschanged');
  assert.deepEqual(trackEvents(h).at(-1).view, { sections: [] });
});

test('a remembered language the channel lacks leaves its own audio playing and the stored choice as it was', async t => {
  const stored = JSON.stringify({ text: EN, audio: { language: 'fr', role: 'dub' } });
  const h = await audioHarness(t, { stored });
  const writes = [];
  const setItem = h.storage.setItem;
  h.storage.setItem = (k, v) => { writes.push(k); setItem(k, v); };
  await h.playback.start();
  h.player.emit('trackschanged'); h.player.emit('audiotrackschanged');
  h.player.emit('error', { severity: 2 });
  await h.clock.advance(1000);
  assert.deepEqual([playing(h), h.player.audioSelections, writes, h.storage.getItem(TKEY)], [[0, 90], [], [], stored]);
  // Choosing replaces it.
  h.playback.chooseAudio(idOf(h, '日文'));
  assert.deepEqual(storedTracks(h.storage), { text: EN, audio: JA_AUDIO });
});

test('a remembered audio choice means the language and role first, then the language alone', async t => {
  const cases = [[{ language: 'en', role: 'commentary' }, 2], [{ language: 'en', role: 'main' }, 0], [{ language: 'ja', role: 'main' }, 1],
    [{ language: 'en', role: '' }, 0], [{ language: 'EN', role: 'COMMENTARY' }, 2], [{ language: 'ja-JP', role: '' }, 1]];
  for (const [audio, index] of cases) {
    const h = await audioHarness(t, { stored: JSON.stringify({ audio }), flags: { ignoresPreferredAudio: true } });
    await h.playback.start();
    assert.equal(playing(h)[0], index, JSON.stringify(audio));
  }
  // HLS has no roles: a role remembered from DASH finds the language.
  const hls = await audioHarness(t, { stored: JSON.stringify({ audio: { language: 'en', role: 'commentary' } }), audio: [audioTrack('ja'), audioTrack('en')], flags: { ignoresPreferredAudio: true } });
  await hls.playback.start();
  assert.equal(playing(hls)[0], 1);
  // Two tracks that are the same to the choice: the one that plays stays, and a menu pick of the other holds.
  const twins = await audioHarness(t, { audio: [audioTrack('ja'), audioTrack('ja', { channelsCount: 6 })] });
  await twins.playback.start();
  twins.playback.chooseAudio(audioView(twins).items[1].id);
  assert.equal(playing(twins)[0], 1);
  twins.player.emit('trackschanged'); twins.player.emit('audiotrackschanged');
  assert.deepEqual([playing(twins)[0], twins.player.audioSelections], [1, [1]]);
});

test('the Quality preference and the audio choice both hold, in every order', async t => {
  const qualityOf = h => h.player.abrEnabled;
  for (const flags of [{}, { audioResetsHeight: true }]) {
    const label = JSON.stringify(flags);
    // Pin, then audio; then another height; then automatic.
    const h = await audioHarness(t, { flags });
    await h.playback.start();
    h.playback.chooseQuality(54);
    h.playback.chooseAudio(idOf(h, '日文'));
    assert.deepEqual([playing(h), qualityOf(h)], [[1, 54], false], label);
    h.playback.chooseQuality(90);
    assert.deepEqual([playing(h), qualityOf(h)], [[1, 90], false], label);
    h.playback.chooseAudio(idOf(h, '英文（解說）'));
    assert.deepEqual([playing(h), qualityOf(h)], [[2, 90], false], label);
    h.playback.chooseQuality(null);
    assert.deepEqual([playing(h)[0], qualityOf(h)], [2, true], label);
    // Audio, then quality.
    const g = await audioHarness(t, { flags });
    await g.playback.start();
    g.playback.chooseAudio(idOf(g, '日文'));
    g.playback.chooseQuality(54);
    assert.deepEqual([playing(g), qualityOf(g)], [[1, 54], false], label);
    // Both stored: the first load, a recovery, and a Period change keep both.
    for (const honours of [{}, { ignoresPreferredAudio: true }]) {
      const r = await audioHarness(t, { stored: JSON.stringify({ audio: JA_AUDIO }), pinned: 54, flags: { ...flags, ...honours } });
      await r.playback.start();
      assert.deepEqual([playing(r), qualityOf(r)], [[1, 54], false], label + JSON.stringify(honours));
      r.player.emit('error', { severity: 2 });
      await r.clock.advance(1000);
      assert.deepEqual([r.player.loads.length, playing(r), qualityOf(r)], [2, [1, 54], false], label + JSON.stringify(honours));
      avStream(r.player, { audio: DASH_AUDIO() });
      r.player.emit('trackschanged');
      assert.deepEqual(playing(r), [1, 54], label + JSON.stringify(honours));
    }
  }
});

test('the audio choice survives a reload on a storage that throws, or none, and tracks that cannot be read leave the text menu alone', async t => {
  const broken = { getItem() { throw new Error('blocked'); }, setItem() { throw new Error('full'); }, removeItem() { throw new Error('blocked'); } };
  for (const storage of [broken, null]) {
    const h = await audioHarness(t, { storage, flags: { ignoresPreferredAudio: true } });
    await h.playback.start();
    h.playback.chooseAudio(idOf(h, '日文'));
    h.player.emit('error', { severity: 2 });
    await h.clock.advance(1000);
    assert.deepEqual(playing(h), [1, 90]);
  }
  const h = await audioHarness(t, { text: subtitleTracks() });
  await h.playback.start();
  h.player.audioError = new Error('no manifest');
  h.player.emit('trackschanged');
  assert.deepEqual(trackEvents(h).at(-1).view.sections.map(s => s.key), ['text']);
  h.playback.chooseAudio('x');
  h.player.audioError = null;
  const count = trackEvents(h).length;
  h.player.emit('variantchanged');
  h.player.emit('audiotrackschanged');
  assert.equal(trackEvents(h).length, count + 2, 'a change of variant or of audio publishes the menu');
  await h.playback.dispose();
  h.player.emit('variantchanged'); h.player.emit('audiotrackschanged');
  assert.equal(trackEvents(h).length, count + 2);
});

// ── The page: the tracks button and menu, and the C key ─────────────────────
const tracksView = items => ({ sections: [{ key: 'text', title: '字幕', items }] });
const SUBS = [{ label: '關閉', id: null, checked: true }, { label: '英文', id: 10, checked: false }, { label: '日文', id: 12, checked: false }];
const rowsOf = pg => pg.el('trk-menu').querySelectorAll('.qi');
const trackPage = async (t, more) => {
  const pg = await pageHarness(t, more);
  pg.playback.emit({ type: 'tracks', view: tracksView(SUBS) });
  return pg;
};
const isOpen = (pg, id) => pg.el(id).classList.contains('open');

test('the tracks button is there only while the stream has a track to choose, and the menu lists 關閉 and the tracks with the current one checked', async t => {
  const pg = await pageHarness(t);
  const wrap = pg.el('trk-wrap'), button = pg.el('trk-btn');
  assert.equal(wrap.style.display, 'none', 'hidden before any track is known');
  pg.playback.emit({ type: 'tracks', view: { sections: [] } });
  assert.equal(wrap.style.display, 'none');
  pg.playback.emit({ type: 'tracks', view: tracksView(SUBS) });
  assert.equal(wrap.style.display, '');
  assert.deepEqual([button.getAttribute('aria-haspopup'), button.getAttribute('aria-expanded')], ['menu', 'false']);
  assert.equal(pg.el('trk-menu').getAttribute('role'), 'menu');
  const rows = rowsOf(pg);
  assert.deepEqual(rows.map(r => r.firstElementChild.textContent), ['關閉', '英文', '日文']);
  assert.deepEqual(rows.map(r => r.getAttribute('role')), Array(3).fill('menuitemradio'));
  assert.deepEqual(rows.map(r => r.getAttribute('aria-checked')), ['true', 'false', 'false']);
  assert.deepEqual(rows.map(r => r.classList.contains('active')), [true, false, false]);
  assert.deepEqual(rows.map(r => r.tabIndex), [0, -1, -1]);
  // The section has its title, and its rows are in a group of that name.
  const group = pg.el('trk-menu').children[0];
  assert.deepEqual([group.getAttribute('role'), group.getAttribute('aria-label')], ['group', '字幕']);
  // Choosing another track checks it.
  pg.playback.emit({ type: 'tracks', view: tracksView(SUBS.map(i => ({ ...i, checked: i.id === 12 }))) });
  assert.deepEqual(rowsOf(pg).map(r => r.getAttribute('aria-checked')), ['false', 'false', 'true']);
  assert.equal(rowsOf(pg)[2], rows[2], 'the same buttons, so the focus is not lost');
  // The names are the origin's words: shown as text, never as markup.
  pg.playback.emit({ type: 'tracks', view: tracksView([SUBS[0], { label: '<img src=x onerror=alert(1)>', id: 3, checked: false }]) });
  assert.equal(rowsOf(pg)[1].firstElementChild.textContent, '<img src=x onerror=alert(1)>');
  assert.equal(rowsOf(pg)[1].children.length, 2);
  assert.equal(rowsOf(pg)[1].firstElementChild.children.length, 0, 'no element came out of the name');
  // Gone again: the button goes, and with a channel that has none nothing was ever there.
  pg.playback.emit({ type: 'tracks', view: { sections: [] } });
  assert.equal(wrap.style.display, 'none');
});

test('choosing a row asks playback for that track or for off, closes the menu, and puts the focus back on the button', async t => {
  const pg = await trackPage(t), button = pg.el('trk-btn');
  for (const [index, id] of [[1, 10], [0, null], [2, 12]]) {
    pg.fire(button, 'click');
    assert.equal(isOpen(pg, 'trk-menu'), true);
    assert.equal(button.getAttribute('aria-expanded'), 'true');
    assert.equal(pg.el('trk-menu').getAttribute('aria-hidden'), 'false');
    pg.fire(rowsOf(pg)[index], 'click');
    assert.deepEqual(pg.playback.calls.filter(c => c[0] === 'chooseText').at(-1), ['chooseText', id]);
    assert.deepEqual([isOpen(pg, 'trk-menu'), button.getAttribute('aria-expanded'), pg.el('trk-menu').getAttribute('aria-hidden'), pg.document.activeElement], [false, 'false', 'true', button]);
  }
  assert.equal(pg.playback.calls.filter(c => c[0] === 'chooseText').length, 3);
});

test('the tracks menu moves its focus with the arrow keys and wraps, and Escape and Tab close it', async t => {
  const pg = await trackPage(t), menu = pg.el('trk-menu'), button = pg.el('trk-btn');
  pg.playback.emit({ type: 'tracks', view: tracksView(SUBS.map(i => ({ ...i, checked: i.id === 10 }))) });
  const at = () => rowsOf(pg).indexOf(pg.document.activeElement);
  const key = (name, target = pg.document.activeElement) => pg.fire(target, 'keydown', keydown(name));
  assert.equal(pg.fire(button, 'keydown', keydown('ArrowDown')).defaultPrevented, true);
  assert.equal(isOpen(pg, 'trk-menu'), true);
  pg.runFrames();
  assert.equal(at(), 1, 'the checked row');
  key('ArrowDown'); assert.equal(at(), 2);
  key('ArrowDown'); assert.equal(at(), 0);
  key('ArrowUp'); assert.equal(at(), 2);
  key('Home'); assert.equal(at(), 0);
  key('End'); assert.equal(at(), 2);
  key('Escape');
  assert.deepEqual([isOpen(pg, 'trk-menu'), pg.document.activeElement], [false, button]);
  for (const open of ['Enter', 'ArrowUp']) {
    pg.fire(button, 'keydown', keydown(open));
    assert.equal(isOpen(pg, 'trk-menu'), true, open);
    pg.fire(button, 'keydown', keydown('Escape'));
    assert.equal(isOpen(pg, 'trk-menu'), false, open);
  }
  pg.fire(button, 'keydown', keydown('Enter')); pg.runFrames();
  const row = pg.document.activeElement;
  const tab = key('Tab');
  assert.deepEqual([isOpen(pg, 'trk-menu'), tab.defaultPrevented, pg.document.activeElement], [false, false, row]);
  // Space opens it for a viewer who walked to the button with Tab, and not after a mouse click.
  for (const tabbed of [false, true]) {
    const p = await trackPage(t);
    if (tabbed) p.fire(p.el('wrap'), 'keydown', keydown('Tab'));
    p.fire('trk-btn', 'keydown', keydown(' '));
    assert.equal(isOpen(p, 'trk-menu'), tabbed);
  }
  // A row is chosen with Space however the menu was opened.
  const p = await trackPage(t);
  p.fire('trk-btn', 'click');
  const space = p.fire(rowsOf(p)[1], 'keydown', keydown(' '));
  assert.equal(space.defaultPrevented, false);
  assert.deepEqual(p.playback.calls.filter(c => c[0] === 'play' || c[0] === 'toggleText'), []);
});

test('the quality menu and the tracks menu are never open together, and a click anywhere else closes either', async t => {
  const pg = await trackPage(t);
  pg.fire('qual-btn', 'click');
  assert.deepEqual([isOpen(pg, 'qual-menu'), isOpen(pg, 'trk-menu')], [true, false]);
  pg.fire('trk-btn', 'click');
  assert.deepEqual([isOpen(pg, 'qual-menu'), isOpen(pg, 'trk-menu')], [false, true]);
  assert.equal(pg.el('qual-btn').getAttribute('aria-expanded'), 'false');
  pg.fire('qual-btn', 'keydown', keydown('Enter'));
  assert.deepEqual([isOpen(pg, 'qual-menu'), isOpen(pg, 'trk-menu')], [true, false]);
  assert.equal(pg.el('trk-btn').getAttribute('aria-expanded'), 'false');
  pg.fire('trk-btn', 'keydown', keydown('ArrowDown'));
  assert.deepEqual([isOpen(pg, 'qual-menu'), isOpen(pg, 'trk-menu')], [false, true]);
  // A click inside the menu is not a click outside it.
  pg.fire(pg.el('trk-menu'), 'click');
  assert.equal(isOpen(pg, 'trk-menu'), true);
  pg.fire(pg.document, 'click');
  assert.equal(isOpen(pg, 'trk-menu'), false);
  // Escape from anywhere closes whichever is open.
  pg.fire('trk-btn', 'click');
  pg.fire(pg.el('wrap'), 'keydown', keydown('Escape'));
  assert.equal(isOpen(pg, 'trk-menu'), false);
  // A recovery closes it too.
  pg.fire('trk-btn', 'click');
  pg.playback.emit({ type: 'recovering' });
  assert.equal(isOpen(pg, 'trk-menu'), false);
});

test('an open tracks menu keeps the controls, closing it starts the 3 seconds again, and a click on the video only closes it', async t => {
  const pg = await playingPage(t);
  pg.playback.emit({ type: 'tracks', view: tracksView(SUBS) });
  pg.el('wrap').clientWidth = 1000;
  pg.fire('trk-btn', 'click');
  pg.mouseMove();
  await pg.clock.advance(10000);
  assert.deepEqual(pg.look(), SHOWN);
  pg.fire(pg.document, 'click');
  await pg.clock.advance(2999);
  assert.deepEqual(pg.look(), SHOWN);
  await pg.clock.advance(1);
  assert.deepEqual(pg.look(), HIDDEN);
  pg.mouseMove();
  pg.fire('trk-btn', 'click');
  pg.fire(pg.video, 'click', { clientX: 900 });
  await pg.clock.advance(5000);
  assert.equal(isOpen(pg, 'trk-menu'), false);
  assert.deepEqual([pg.playback.plays().length + pg.video.pauses, pg.playback.seeks()], [0, []]);
});

test('tracks that go away close an open menu and take the button with them; the same ones coming back keep the focus in the menu', async t => {
  const pg = await trackPage(t), button = pg.el('trk-btn');
  pg.fire(button, 'click');
  pg.fire(button, 'keydown', keydown('ArrowDown')); pg.runFrames();
  assert.ok(rowsOf(pg).includes(pg.document.activeElement));
  // Another list in the open menu: rows rebuilt, the focus goes back inside it.
  pg.playback.emit({ type: 'tracks', view: tracksView([SUBS[0], { label: '法文', id: 20, checked: false }]) });
  assert.equal(isOpen(pg, 'trk-menu'), true);
  assert.ok(rowsOf(pg).includes(pg.document.activeElement), 'the focus is on a row of the new list');
  // The Period has no subtitles: the menu closes, the button goes, and the focus is not left on it.
  pg.playback.emit({ type: 'tracks', view: { sections: [] } });
  assert.deepEqual([isOpen(pg, 'trk-menu'), pg.el('trk-wrap').style.display, button.getAttribute('aria-expanded')], [false, 'none', 'false']);
  assert.equal(pg.document.activeElement, pg.el('qual-btn'));
  // Without the focus in the menu, the focus is not touched.
  pg.playback.emit({ type: 'tracks', view: tracksView(SUBS) });
  pg.el('btn-fs').focus();
  pg.playback.emit({ type: 'tracks', view: { sections: [] } });
  assert.equal(pg.document.activeElement, pg.el('btn-fs'));
});

const AUDIO_ROWS = [{ label: '英文', id: 'a0', checked: true }, { label: '日文', id: 'a1', checked: false }, { label: '英文（解說）', id: 'a2', checked: false }];
const bothView = (text = SUBS, audio = AUDIO_ROWS) => ({ sections: [{ key: 'text', title: '字幕', items: text }, { key: 'audio', title: '音軌', items: audio }] });
const dashAudio = () => [audioTrack('en', { roles: ['main'], active: true }), audioTrack('ja', { roles: ['alternate'] }), audioTrack('en', { roles: ['commentary'] })];

test('the tracks button and the 字幕 and 音軌 sections show for each combination of subtitles and audio tracks', async t => {
  const cases = [[false, 1, false, []], [true, 1, true, ['字幕']], [false, 2, true, ['音軌']], [true, 2, true, ['字幕', '音軌']]];
  for (const [subs, audios, button, sections] of cases) {
    const pg = await pageHarness(t, { real: true, textTracks: () => (subs ? subtitleTracks() : []), audioTracks: () => dashAudio().slice(0, audios) });
    assert.equal(pg.el('trk-wrap').style.display, button ? '' : 'none', `${subs} / ${audios}`);
    assert.deepEqual(pg.el('trk-menu').children.map(g => g.getAttribute('aria-label')), sections);
  }
  const pg = await pageHarness(t, { real: true, textTracks: subtitleTracks, audioTracks: dashAudio });
  assert.deepEqual(rowsOf(pg).map(r => r.firstElementChild.textContent), ['關閉', '英文', '日文', '繁體中文（強制）', '英文', '日文', '英文（解說）']);
  assert.deepEqual(rowsOf(pg).map(r => r.getAttribute('aria-checked')), ['true', 'false', 'false', 'false', 'true', 'false', 'false']);
});

test('each section is a radio group of its own, with the group named by its title and one row checked in each', async t => {
  const pg = await trackPage(t);
  pg.playback.emit({ type: 'tracks', view: bothView() });
  const groups = pg.el('trk-menu').children;
  assert.deepEqual(groups.map(g => [g.getAttribute('role'), g.getAttribute('aria-label')]), [['group', '字幕'], ['group', '音軌']]);
  assert.deepEqual(groups.map(g => g.querySelectorAll('.qi').map(r => r.getAttribute('role'))), [Array(3).fill('menuitemradio'), Array(3).fill('menuitemradio')]);
  assert.deepEqual(groups.map(g => g.querySelectorAll('.qi').filter(r => r.getAttribute('aria-checked') === 'true').length), [1, 1]);
  // The title is seen, not read twice.
  assert.deepEqual(groups.map(g => [g.children[0].textContent, g.children[0].getAttribute('aria-hidden')]), [['字幕', 'true'], ['音軌', 'true']]);
  // One tab stop in the menu, on the first checked row.
  assert.deepEqual(rowsOf(pg).map(r => r.tabIndex), [0, -1, -1, -1, -1, -1]);
});

test('the keys walk through both sections in order, wrapping, and Home and End go to the first and the last row', async t => {
  const pg = await trackPage(t), button = pg.el('trk-btn');
  pg.playback.emit({ type: 'tracks', view: bothView() });
  const names = () => rowsOf(pg).indexOf(pg.document.activeElement);
  const key = name => pg.fire(pg.document.activeElement, 'keydown', keydown(name));
  pg.fire(button, 'keydown', keydown('ArrowDown')); pg.runFrames();
  assert.equal(names(), 0);
  for (const expected of [1, 2, 3, 4, 5, 0]) { key('ArrowDown'); assert.equal(names(), expected); }
  key('ArrowUp'); assert.equal(names(), 5);
  key('End'); assert.equal(names(), 5);
  key('ArrowUp'); key('ArrowUp'); key('ArrowUp'); assert.equal(names(), 2);
  key('ArrowDown'); assert.equal(names(), 3, 'across the border of the sections');
  key('Home'); assert.equal(names(), 0);
  key('Escape');
  assert.deepEqual([isOpen(pg, 'trk-menu'), pg.document.activeElement], [false, button]);
});

test('choosing an audio row asks playback for that track by its key, and the menu closes and gives the focus back like for a subtitle row', async t => {
  const pg = await trackPage(t), button = pg.el('trk-btn');
  pg.playback.emit({ type: 'tracks', view: bothView() });
  for (const [index, call] of [[4, ['chooseAudio', 'a1']], [3, ['chooseAudio', 'a0']], [1, ['chooseText', 10]]]) {
    pg.fire(button, 'click');
    pg.fire(rowsOf(pg)[index], 'click');
    assert.deepEqual(pg.playback.calls.filter(c => c[0] === call[0]).at(-1), call);
    assert.deepEqual([isOpen(pg, 'trk-menu'), button.getAttribute('aria-expanded'), pg.document.activeElement], [false, 'false', button]);
  }
  assert.equal(pg.playback.calls.filter(c => c[0] === 'chooseAudio').length, 2);
  // Space on an audio row is the row's, as on a subtitle row.
  pg.fire(button, 'click');
  assert.equal(pg.fire(rowsOf(pg)[5], 'keydown', keydown(' ')).defaultPrevented, false);
});

test('on the real playback an audio row switches the audio, and the checked row follows what Shaka reports', async t => {
  const pg = await pageHarness(t, { real: true, textTracks: subtitleTracks, audioTracks: dashAudio });
  const checked = () => rowsOf(pg).slice(4).map(r => r.getAttribute('aria-checked'));
  assert.deepEqual(checked(), ['true', 'false', 'false']);
  pg.fire('trk-btn', 'click');
  pg.fire(rowsOf(pg)[5], 'click');
  assert.deepEqual(pg.shakaPlayer.audioSelections, [1]);
  assert.deepEqual(checked(), ['false', 'true', 'false']);
  assert.deepEqual(JSON.parse(pg.storage.getItem(TKEY)), { audio: { language: 'ja', role: 'alternate' } });
  // Where nothing is remembered Shaka moves the audio by itself (a Period change): the check follows it.
  const free = await pageHarness(t, { real: true, audioTracks: dashAudio });
  const freeChecked = () => rowsOf(free).map(r => r.getAttribute('aria-checked'));
  free.shakaPlayer.audioTracks.forEach((a, i) => { a.active = i === 2; });
  free.shakaPlayer.emit('audiotrackschanged');
  assert.deepEqual(freeChecked(), ['false', 'false', 'true']);
  free.shakaPlayer.audioTracks.forEach((a, i) => { a.active = i === 0; });
  free.shakaPlayer.emit('variantchanged');
  assert.deepEqual(freeChecked(), ['true', 'false', 'false']);
  // The subtitle choice and C are as before.
  pg.fire(pg.el('wrap'), 'keydown', keydown('c'));
  assert.equal(pg.shakaPlayer.textTracks.find(x => x.active)?.id, 10);
  assert.equal(pg.el('seek-toast').textContent, '字幕：英文');
});

test('a track list that changes under the open menu rebuilds it and keeps the focus in the section it was in', async t => {
  const pg = await trackPage(t), button = pg.el('trk-btn');
  pg.playback.emit({ type: 'tracks', view: bothView() });
  pg.fire(button, 'click');
  const groupOf = el => pg.el('trk-menu').children.findIndex(g => g.contains(el));
  rowsOf(pg)[5].focus();
  // The same tracks again, another one checked (ABR changes the variant): nothing is rebuilt and the focus stays.
  const before = rowsOf(pg);
  pg.playback.emit({ type: 'tracks', view: bothView(SUBS, AUDIO_ROWS.map(i => ({ ...i, checked: i.id === 'a1' }))) });
  assert.deepEqual(rowsOf(pg).map((r, i) => r === before[i]), Array(6).fill(true));
  assert.equal(pg.document.activeElement, before[5]);
  // New audio tracks (another Period): rebuilt, and the focus is on the checked row of the audio section.
  pg.playback.emit({ type: 'tracks', view: bothView(SUBS, [{ label: '日文', id: 'b0', checked: false }, { label: '法文', id: 'b1', checked: true }]) });
  assert.equal(isOpen(pg, 'trk-menu'), true);
  assert.deepEqual([groupOf(pg.document.activeElement), pg.document.activeElement.firstElementChild.textContent], [1, '法文']);
  // The audio section goes away with the focus in it: the focus goes to the text section.
  rowsOf(pg)[4].focus();
  pg.playback.emit({ type: 'tracks', view: tracksView(SUBS) });
  assert.equal(isOpen(pg, 'trk-menu'), true);
  assert.equal(groupOf(pg.document.activeElement), 0);
  // The subtitles go with the focus in them: the audio is all there is.
  pg.playback.emit({ type: 'tracks', view: bothView() });
  rowsOf(pg)[1].focus();
  pg.playback.emit({ type: 'tracks', view: { sections: [bothView().sections[1]] } });
  assert.deepEqual(rowsOf(pg).map(r => r.firstElementChild.textContent), ['英文', '日文', '英文（解說）']);
  assert.ok(rowsOf(pg).includes(pg.document.activeElement));
  // Nothing left: the menu goes and the focus is not left on it.
  pg.playback.emit({ type: 'tracks', view: { sections: [] } });
  assert.deepEqual([isOpen(pg, 'trk-menu'), pg.el('trk-wrap').style.display], [false, 'none']);
});

test('C asks playback to toggle the subtitles and shows the controls, and leaves the key alone with a modifier, in a text field, or held down', async t => {
  const pg = await keyboardPage(t);
  const toggles = () => pg.playback.calls.filter(c => c[0] === 'toggleText').length;
  const first = pg.press('c');
  assert.deepEqual([first.did, first.prevented, toggles()], [['controls shown'], true, 1]);
  pg.press('C'); assert.equal(toggles(), 2);
  for (const mods of [{ ctrlKey: true }, { metaKey: true }, { altKey: true }]) {
    assert.deepEqual(pg.press('c', mods), { did: [], prevented: false });
  }
  assert.deepEqual(pg.press('c', { repeat: true }), { did: [], prevented: true });
  const field = pg.document.createElement('input');
  field.type = 'text';
  assert.deepEqual(pg.press('c', { target: field }), { did: [], prevented: false });
  assert.equal(toggles(), 2);
  // A key the open menu's own handler took is not the player's.
  assert.deepEqual(pg.press('c', { prevented: true }), { did: [], prevented: false });
  // Clicked on a button with the mouse, the key still reaches the player.
  pg.press('c', { target: pg.el('btn-mute') }); assert.equal(toggles(), 3);
});

test('through the page, C on a channel without the remembered language leaves the storage alone, and the next channel with it shows it', async t => {
  const stored = JSON.stringify({ text: { language: 'zh-Hant', role: 'subtitle' }, textOn: { language: 'zh-Hant', role: 'subtitle' } });
  const storage = mapStorage({ [TKEY]: stored });
  const first = await pageHarness(t, { real: true, storage, textTracks: () => [textTrack(10, 'en'), textTrack(12, 'ja')] });
  assert.equal(first.shakaPlayer.textTracks.find(x => x.active), undefined);
  first.fire(first.el('wrap'), 'keydown', keydown('c'));
  assert.equal(first.shakaPlayer.textTracks.find(x => x.active)?.id, 10);
  assert.equal(first.el('seek-toast').textContent, '字幕：英文');
  first.fire(first.el('wrap'), 'keydown', keydown('c'));
  assert.equal(first.shakaPlayer.textTracks.find(x => x.active), undefined);
  assert.equal(storage.getItem(TKEY), stored);
  const second = await pageHarness(t, { real: true, storage, textTracks: () => [textTrack(10, 'en'), textTrack(14, 'zh-HANT')] });
  assert.equal(second.shakaPlayer.textTracks.find(x => x.active)?.id, 14);
});

test('on the real playback, C says so on a channel without subtitles and toggles one with, through the page', async t => {
  const none = await pageHarness(t, { real: true });
  none.fire(none.el('wrap'), 'keydown', keydown('c'));
  assert.equal(none.el('seek-toast').textContent, '此頻道沒有字幕');
  assert.equal(none.el('seek-toast').classList.contains('show'), true);
  assert.equal(none.el('trk-wrap').style.display, 'none', 'nothing of the new control on that channel');
  const some = await pageHarness(t, { real: true, textTracks: subtitleTracks });
  assert.equal(some.el('trk-wrap').style.display, '');
  some.fire(some.el('wrap'), 'keydown', keydown('c'));
  assert.equal(some.shakaPlayer.textTracks.find(t => t.active)?.id, 10);
  assert.equal(some.el('seek-toast').textContent, '字幕：英文');
  assert.deepEqual(rowsOf(some).map(r => r.getAttribute('aria-checked')), ['false', 'true', 'false', 'false']);
  // Through the menu, on a storage that throws: playback still works.
  const broken = { getItem() { throw new Error('blocked'); }, setItem() { throw new Error('full'); }, removeItem() {} };
  const pg = await pageHarness(t, { real: true, storage: broken, textTracks: subtitleTracks });
  pg.fire('trk-btn', 'click');
  pg.fire(rowsOf(pg)[2], 'click');
  assert.equal(pg.shakaPlayer.textTracks.find(t => t.active)?.id, 12);
});

test('the cues are lifted above the control bar while it shows, and come down when it hides', async t => {
  const pg = await playingPage(t), wrap = pg.el('wrap');
  const lifted = () => wrap.classList.contains('cues-up');
  assert.equal(lifted(), true, 'the bar shows when the page opens');
  pg.mouseMove();
  await pg.clock.advance(3000);
  assert.deepEqual([pg.look(), lifted()], [HIDDEN, false]);
  pg.mouseMove();
  assert.deepEqual([pg.look(), lifted()], [SHOWN, true]);
  await pg.clock.advance(3000);
  assert.equal(lifted(), false);
  pg.playback.emit({ type: 'pause' });
  assert.equal(lifted(), true);
  // The rule that moves them is Chrome's, on the text track container of the video.
  const css = PLAYER_HTML.match(/<style>([\s\S]*?)<\/style>/)[1];
  assert.match(css, /#video::-webkit-media-text-track-container \{[^}]*transform: translateY\(calc\(-1 \* var\(--cue-lift\)\)\);/);
  assert.match(css, /#wrap\.cues-up \{ --cue-lift: \d+px; \}/);
});
