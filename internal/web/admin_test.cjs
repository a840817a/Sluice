// Run with: node --test internal/web/admin_test.cjs
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const source = name => fs.readFileSync(`${__dirname}/static/admin/js/${name}.js`, 'utf8')
  .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
// Values built inside the vm context have another realm's prototypes.
const plain = v => JSON.parse(JSON.stringify(v));
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
function formsHarness({ FormData } = {}) {
  const nodes = new Map(), calls = [], messages = [];
  function node(id) {
    if (!nodes.has(id)) {
      const classes = new Set();
      const fields = new Proxy({}, { get: (target, key) => target[key] ||= { value: '', checked: false } });
      nodes.set(id, {
        elements: fields, listeners: {}, button: { disabled: false }, resets: 0,
        classList: { add: x => classes.add(x), remove: x => classes.delete(x), contains: x => classes.has(x) },
        addEventListener(type, fn) { this.listeners[type] = fn; },
        querySelector(selector) { return selector.includes('submit') ? this.button : null; },
        querySelectorAll() { return []; }, replaceChildren() {},
        reset() { this.resets++; }, setAttribute() {}, removeAttribute() {},
      });
    }
    return nodes.get(id);
  }
  function request(...args) { const d = deferred(); calls.push({ ...d, args }); return d.promise; }
  const ctx = vm.createContext({
    document: { getElementById: node },
    FormData: FormData || class { entries() { return [['title', 'draft']]; } },
    api: { createChannel: request, updateChannel: request, addKeys: request }, configFor: () => ({}),
    confirmAction: async () => true,
  });
  vm.runInContext('var fmt = globalThis;', ctx);
  vm.runInContext(source('format'), ctx);
  vm.runInContext(source('forms'), ctx);
  // Template mounting is unrelated to request ownership; keep real form handlers.
  vm.runInContext('mountFields = () => {}; bindVisibility = () => {};', ctx);
  ctx.configure({ message: (...args) => messages.push(args), changed() {} });
  ctx.initAddForm(); ctx.initEditModal();
  return { ctx, node, nodes, calls, messages, submit: id => node(id).listeners.submit({ preventDefault() {} }) };
}

test('add submission is single-flight and can retry after failure', async () => {
  const h = formsHarness(); h.ctx.openAdd();
  const pending = h.submit('addForm');
  h.submit('addForm');
  assert.equal(h.calls.length, 1);
  assert.equal(h.node('addForm').button.disabled, true);
  h.calls[0].reject(new Error('offline')); await pending;
  assert.equal(h.node('addForm').button.disabled, false);
  const retry = h.submit('addForm');
  assert.equal(h.calls.length, 2);
  h.calls[1].resolve({ id: 'created' }); await retry;
  assert.equal(h.node('addForm').resets, 1);
});

for (const nextID of ['b', 'a']) test(`saving A cannot close a new edit session for ${nextID}`, async () => {
  const h = formsHarness(); h.ctx.openEdit('a');
  const pending = h.submit('editForm');
  h.ctx.closeEdit(); h.ctx.openEdit(nextID);
  h.calls[0].resolve({ restarted: false }); await pending;
  assert.equal(h.node('editOverlay').classList.contains('open'), true);
  const next = h.submit('editForm');
  assert.equal(h.calls[1].args[0], nextID);
  h.calls[1].resolve({}); await next;
});

test('old create response does not reset or close a reopened add drawer', async () => {
  const h = formsHarness(); h.ctx.openAdd();
  const pending = h.submit('addForm');
  h.ctx.closeAdd(); h.ctx.openAdd();
  h.calls[0].resolve({ id: 'created' }); await pending;
  assert.equal(h.node('addOverlay').classList.contains('open'), true);
  assert.equal(h.node('addForm').resets, 0);
});

function pollHarness() {
  const timers = new Map(), requests = [], gateway = [], messages = [];
  let next = 0;
  const ctx = vm.createContext({
    AbortController, document: { hidden: false, getElementById: () => ({}) },
    forms: {}, exportsUI: { renderExports() {} }, api: { listExports: () => Promise.resolve(null), listChannels(signal) {
      const d = deferred(); requests.push({ ...d, signal });
      signal.addEventListener('abort', () => d.reject(Object.assign(new Error('aborted'), { name: 'AbortError' })));
      return d.promise;
    } },
    setTimeout(fn, delay) { timers.set(++next, { fn, delay }); return next; },
    clearTimeout(id) { timers.delete(id); }, renderCards() {}, summarize: () => ({}),
  });
  vm.runInContext(source('main').split('// ── boot')[0], ctx);
  ctx.setGateway = ok => gateway.push(ok);
  ctx.showMsg = text => messages.push(text);
  ctx.clearMsg = () => {};
  ctx.renderSummary = () => {}; ctx.applyFilter = () => {};
  const loadFailed = [];
  ctx.showLoadFailed = () => loadFailed.push(true);
  return { ctx, timers, requests, gateway, messages, loadFailed };
}

test('hung poll times out, reports outage, and resumes after retry', async () => {
  const h = pollHarness();
  const pending = h.ctx.poll();
  const deadline = [...h.timers.entries()].find(([, t]) => t.delay === 10000);
  assert.ok(deadline, 'poll must have a deadline');
  h.timers.delete(deadline[0]); deadline[1].fn(); await pending;
  assert.equal(h.requests[0].signal.aborted, true);
  assert.deepEqual(h.gateway, [false]);
  assert.match(h.messages[0], /逾時/);
  const retry = [...h.timers.entries()].find(([, t]) => t.delay === 5000);
  assert.ok(retry);
  h.timers.delete(retry[0]); const recovered = retry[1].fn();
  h.requests[1].resolve({}); await recovered;
  assert.deepEqual(h.gateway, [false, true]);
  assert.deepEqual([...h.timers.values()].map(t => t.delay), [2000]);
});

test('superseding a poll is silent and clears its deadline', async () => {
  const h = pollHarness();
  const old = h.ctx.poll(); const current = h.ctx.poll();
  await old;
  assert.equal(h.requests[0].signal.aborted, true);
  assert.deepEqual(h.gateway, []);
  h.requests[1].resolve({}); await current;
  assert.deepEqual(h.gateway, [true]);
  assert.deepEqual([...h.timers.values()].map(t => t.delay), [2000]);
});

test('the delete dialog starts on its safe choice and hands focus back on close', () => {
  const h = formsHarness();
  const focused = [];
  const cancel = { focus: () => focused.push('cancel') };
  const trigger = { isConnected: true, focus: () => focused.push('trigger') };
  h.node('deleteOverlay').querySelector = sel => (sel === '[data-autofocus]' ? cancel : null);
  h.ctx.document.activeElement = trigger;
  h.ctx.deleteChannel('c');
  assert.deepEqual(focused, ['cancel']);
  h.ctx.closeDelete();
  assert.deepEqual(focused, ['cancel', 'trigger']);

  // A trigger that left the page (its card was deleted) is not focused.
  trigger.isConnected = false;
  h.ctx.deleteChannel('c');
  h.ctx.closeDelete();
  assert.deepEqual(focused, ['cancel', 'trigger', 'cancel']);
});

test('the 需要處理 tile toggles the 異常 filter and stays in step with the pills', () => {
  const pills = ['all', 'live', 'degraded'].map(f => Object.assign(fakeEl('button'), { dataset: { filter: f } }));
  const chips = Object.assign(fakeEl(), { querySelectorAll: () => pills });
  const tile = fakeEl('button'), search = fakeEl('input');
  const nodes = { filters: chips, degradedTile: tile, search };
  const ctx = vm.createContext({ document: { hidden: false, getElementById: id => nodes[id] }, forms: {}, exportsUI: {} });
  vm.runInContext(source('main').split('// ── boot')[0], ctx);
  let applied = 0;
  ctx.applyFilter = () => { applied++; };
  ctx.initFilters();
  const on = () => pills.filter(p => p.classList.contains('on')).map(p => p.dataset.filter);
  const active = () => vm.runInContext('activeFilter', ctx);

  tile.listeners.click();
  assert.equal(active(), 'degraded');
  assert.deepEqual(on(), ['degraded']);
  assert.equal(tile.attrs['aria-pressed'], 'true');
  tile.listeners.click();
  assert.equal(active(), 'all', 'a second click goes back to all channels');
  assert.deepEqual(on(), ['all']);
  assert.equal(tile.attrs['aria-pressed'], 'false');
  tile.listeners.click();
  chips.listeners.click({ target: { closest: () => pills[1] } });
  assert.equal(active(), 'live');
  assert.equal(tile.attrs['aria-pressed'], 'false', 'choosing another pill releases the tile');
  assert.equal(applied, 4);
});

test('field visibility follows source type and key mode', () => {
  const h = formsHarness();
  const show = (type, mode) => {
    // Radio groups, read through the form as RadioNodeList values.
    h.node('addForm').elements.source_type.value = type; h.node('addForm').elements.key_mode.value = mode;
    h.ctx.applyVisibility('add');
    return {
      keys: !h.node('addKeysField').hidden, drm: !h.node('addDrmSection').hidden,
      placeholder: h.node('addSourceURL').placeholder,
    };
  };
  assert.deepEqual(plain(show('dash', 'decrypt')), { keys: true, drm: true, placeholder: 'https://cdn.example.com/stream.mpd' });
  assert.equal(show('dash', 'passthrough').keys, false);
  const hls = show('hls', 'decrypt');
  assert.equal(hls.keys, false); assert.equal(hls.drm, false);
  assert.equal(hls.placeholder, 'https://cdn.example.com/master.m3u8');
  assert.equal(show('dash', 'passthrough').drm, true);
});

// licenceHarness submits the add or edit form with every DRM field filled
// in and one licence header row, and returns the request body.
function licenceHarness() {
  const drm = ['enable_playready', 'playready_license_url', 'enable_widevine', 'widevine_license_url', 'forward_client_ip'];
  const h = formsHarness({
    // As a browser's: every enabled field, a checkbox only when checked.
    FormData: class {
      constructor(form) { this.form = form; }
      entries() {
        return Object.entries(this.form.elements)
          .filter(([, el]) => !el.disabled && (el.type !== 'checkbox' || el.checked))
          .map(([name, el]) => [name, el.type === 'checkbox' ? 'on' : el.value]);
      }
    },
  });
  const licenceRow = { querySelector: sel => ({ value: sel === '.hdr-name' ? 'X-Licence' : 'secret' }) };
  const send = async (prefix, type) => {
    const f = h.node(`${prefix}Form`).elements;
    // The source select the visibility rules read is the form's own field.
    h.nodes.set(`${prefix}SourceType`, f.source_type);
    h.node(`${prefix}DrmSection`).querySelectorAll = () => drm.map(name => f[name]);
    h.node(`${prefix}LicenseHeaders`).querySelectorAll = () => [licenceRow];
    f.mpd_url.value = 'https://origin.example/x';
    f.playready_license_url.value = 'https://pr.example'; f.widevine_license_url.value = 'https://wv.example';
    ['enable_playready', 'enable_widevine', 'forward_client_ip'].forEach(name => { f[name].type = 'checkbox'; f[name].checked = true; });
    if (prefix === 'add') {
      f.source_type.value = type; h.ctx.applyVisibility('add'); h.ctx.openAdd();
    } else {
      h.ctx.configFor = () => ({ source_type: type, forward_client_ip: true,
        playready_license_url: 'https://pr.example', widevine_license_url: 'https://wv.example' });
      h.ctx.openEdit('c');
    }
    const pending = h.submit(`${prefix}Form`);
    const call = h.calls[h.calls.length - 1];
    call.resolve({ id: 'c' }); await pending;
    return plain(prefix === 'add' ? call.args[0] : call.args[1]);
  };
  return { drm, send };
}

test('an HLS source submits no licence fields or headers', async () => {
  const { drm, send } = licenceHarness();
  for (const prefix of ['add', 'edit']) {
    const hls = await send(prefix, 'hls');
    for (const name of [...drm, 'license_headers']) assert.equal(name in hls, false, `${prefix}: HLS sent ${name}`);
    const dash = await send(prefix, 'dash');
    assert.equal(dash.playready_license_url, 'https://pr.example', `${prefix}: DASH after HLS lost its licence URL`);
    assert.deepEqual(dash.license_headers, [{ name: 'X-Licence', value: 'secret' }], `${prefix}: DASH after HLS lost its licence headers`);
  }
});

test('a DASH source submits every licence field and header', async () => {
  for (const prefix of ['add', 'edit']) {
    const dash = await licenceHarness().send(prefix, 'dash');
    assert.deepEqual({
      enable_playready: dash.enable_playready, enable_widevine: dash.enable_widevine,
      playready_license_url: dash.playready_license_url, widevine_license_url: dash.widevine_license_url,
      forward_client_ip: dash.forward_client_ip, license_headers: dash.license_headers,
    }, {
      enable_playready: true, enable_widevine: true,
      playready_license_url: 'https://pr.example', widevine_license_url: 'https://wv.example',
      forward_client_ip: true, license_headers: [{ name: 'X-Licence', value: 'secret' }],
    }, `${prefix}: DASH lost a licence field`);
  }
});

test('create form sends content keys as a list, only for dash decrypt', async () => {
  const h = formsHarness();
  const f = h.node('addForm').elements;
  const submit = async (type, mode, text) => {
    f.source_type.value = type; f.key_mode.value = mode; f.content_keys.value = text;
    h.ctx.openAdd();
    const pending = h.submit('addForm');
    const body = h.calls[h.calls.length - 1].args[0];
    h.calls[h.calls.length - 1].resolve({ id: 'x' }); await pending;
    return body;
  };
  assert.deepEqual(plain((await submit('dash', 'decrypt', ' k1:v1 \n\n k2:v2\n')).content_keys), ['k1:v1', 'k2:v2']);
  assert.equal('content_keys' in await submit('dash', 'decrypt', ''), false);
  assert.equal('content_keys' in await submit('dash', 'passthrough', 'k1:v1'), false);
  assert.equal('content_keys' in await submit('hls', 'decrypt', 'k1:v1'), false);
});

test('add-keys form posts the lines and shows the server error on the card', async () => {
  const h = formsHarness();
  const box = { textContent: '', hidden: true };
  const area = { value: 'k1:v1\nk2:v2' };
  const form = {
    dataset: {}, elements: { content_keys: area }, button: { disabled: false },
    closest: () => ({ dataset: { channelId: 'ch1' } }),
    querySelector(sel) { return sel.includes('submit') ? this.button : box; },
    setAttribute() {},
  };
  const first = h.ctx.submitKeys(form);
  assert.deepEqual(plain(h.calls[0].args), ['ch1', ['k1:v1', 'k2:v2']]);
  assert.equal(form.button.disabled, true);
  h.calls[0].reject(new Error('content key already exists: KID 00')); await first;
  assert.equal(box.hidden, false);
  assert.equal(box.textContent, 'KID 00 已經有 key，已存在的 KID 不能更改。', 'the server error, in words');
  assert.equal(area.value, 'k1:v1\nk2:v2', 'a rejected request keeps the text');
  assert.equal(form.button.disabled, false);

  const second = h.ctx.submitKeys(form);
  assert.equal(box.hidden, true);
  h.calls[1].resolve({ added_kids: ['a', 'b'] }); await second;
  assert.equal(area.value, '');

  area.value = '  \n';
  await h.ctx.submitKeys(form);
  assert.equal(h.calls.length, 2, 'blank input sends nothing');
  assert.equal(box.hidden, false);
});

function progressHarness() {
  const ctx = vm.createContext({ fmt: {}, playerURL: () => '' });
  vm.runInContext(source('cards'), ctx);
  const refs = new Proxy({}, {
    get: (target, key) => target[key] ||= { textContent: '', hidden: false, className: '', classList: { toggle() {} } },
  });
  return { ctx, refs };
}

test('decrypt warnings show on the card in every mode, and only while running', () => {
  const h = progressHarness();
  const warnings = [
    { period: '', adaptation_set: '1', kind: 'missing_key', kids: ['2020'], message: 'no content key held for these KIDs' },
    { period: '', kind: 'key_unmatched', kids: ['3030'], message: 'no init segment of this channel uses these keys' },
  ];
  h.ctx.renderProgress(h.refs, { running: true, mode: 'live', decrypt_warnings: warnings });
  assert.equal(h.refs.decryptWarning.hidden, false);
  assert.match(h.refs.decryptWarning.textContent, /missing_key \(Period —, AdaptationSet 1\): no content key held for these KIDs \[2020\]/);
  assert.match(h.refs.decryptWarning.textContent, /key_unmatched: .*\[3030\]/);
  assert.equal(h.refs.vodWarning.hidden, true, 'decrypt warnings are not VOD warnings');

  h.ctx.renderProgress(h.refs, { running: true, mode: 'vod', decrypt_warnings: [warnings[0]] });
  assert.equal(h.refs.decryptWarning.hidden, false);
  assert.doesNotMatch(h.refs.decryptWarning.textContent, /key_unmatched/);

  h.ctx.renderProgress(h.refs, { running: true, mode: 'live' });
  assert.equal(h.refs.decryptWarning.hidden, true);
  h.ctx.renderProgress(h.refs, { running: false, decrypt_warnings: warnings });
  assert.equal(h.refs.decryptWarning.hidden, true);
});

// ── Export ──────────────────────────────────────────────────────────────────

// A DOM just big enough for exports.js: elements are plain records, so a test
// can read back exactly what was written and where.
function fakeEl(tag = 'div') {
  const classes = new Set();
  const e = {
    tag, children: [], textContent: '', hidden: false, className: '', value: '', checked: false,
    disabled: false, type: '', dataset: {}, attrs: {}, listeners: {}, parent: null,
    classList: {
      add: x => classes.add(x), remove: x => classes.delete(x), contains: x => classes.has(x),
      toggle(x, on) { if (on === undefined ? !classes.has(x) : on) classes.add(x); else classes.delete(x); },
    },
    appendChild(c) { c.parent = e; e.children.push(c); return c; },
    append(...cs) { cs.forEach(c => e.appendChild(c)); },
    replaceChildren() { e.children = []; },
    insertBefore(n, ref) {
      if (n.parent) n.parent.children = n.parent.children.filter(x => x !== n);
      n.parent = e;
      const i = ref ? e.children.indexOf(ref) : -1;
      if (i < 0) e.children.push(n); else e.children.splice(i, 0, n);
    },
    remove() { if (e.parent) e.parent.children = e.parent.children.filter(x => x !== e); },
    setAttribute(k, v) { e.attrs[k] = String(v); },
    getAttribute: k => (k in e.attrs ? e.attrs[k] : null),
    addEventListener(type, fn) { e.listeners[type] = fn; },
    querySelectorAll(sel) {
      const out = [];
      const walk = n => n.children.forEach(c => {
        if (sel.includes('checkbox') ? c.type === 'checkbox' : false) out.push(c);
        walk(c);
      });
      walk(e);
      return out;
    },
  };
  return e;
}

function exportsHarness() {
  const nodes = new Map(), calls = [], messages = [];
  const node = id => { if (!nodes.has(id)) nodes.set(id, fakeEl()); return nodes.get(id); };
  const request = name => (...args) => { const d = deferred(); calls.push({ name, args, ...d }); return d.promise; };
  // The row template: cloning it yields a fragment whose <li> holds the refs.
  const rowTpl = { content: { cloneNode() {
    const li = fakeEl('li'), refs = ['state', 'name', 'channel', 'size', 'time', 'error', 'download', 'cancel', 'del']
      .map(f => Object.assign(fakeEl(), { dataset: { f } }));
    li.querySelectorAll = () => refs;
    return { querySelector: () => li };
  } } };
  nodes.set('exportRowTpl', rowTpl);
  const cardsOnPage = [];
  const ctx = vm.createContext({
    document: {
      getElementById: node, createElement: fakeEl,
      querySelectorAll: () => cardsOnPage, addEventListener() {},
    },
    api: {
      preflightExport: request('preflight'), startExport: request('start'),
      cancelExport: request('cancel'), deleteExport: request('delete'),
      exportFileURL: id => `/admin/api/exports/${id}/file`,
    },
    configFor: id => ({ title: `<b>${id}</b>` }), confirmAction: async () => true,
  });
  vm.runInContext('var fmt = globalThis;', ctx);
  vm.runInContext(source('format'), ctx);
  const stubConfigFor = ctx.configFor;
  vm.runInContext(source('cards'), ctx); // the patch helpers exports.js shares
  ctx.configFor = stubConfigFor;
  vm.runInContext(source('exports'), ctx);
  ctx.configure({ message: (...a) => messages.push(a), changed() {} });
  ctx.initExports();
  const change = () => node('exportForm').listeners.change();
  return { ctx, node, calls, messages, change, cardsOnPage,
    submit: () => node('exportForm').listeners.submit({ preventDefault() {} }) };
}

const rep = (id, kind, extra = {}) => ({ rep_id: id, kind, format: 'fmp4', codec: 'avc1', bytes: 1000, segments: 4,
  periods: ['0'], selectable: true, ...extra });
const answer = (extra = {}) => ({
  eligible: true, overridable: false, reasons: [], options: [rep('v<img src=x>', 'video', { width: 160, height: 90 }), rep('v2', 'video'), rep('a1', 'audio')],
  periods: ['0'], default: { video_rep: 'v<img src=x>', audio_reps: ['a1'], allow_holes: false },
  selection: { video_rep: 'v<img src=x>', audio_reps: ['a1'], allow_holes: false },
  estimated_bytes: 3000, free_bytes: 1 << 30, ...extra,
});

test('the drawer starts from the default, writes Representation ids as text, and enables Start', async () => {
  const h = exportsHarness();
  h.ctx.openExport('ch');
  assert.equal(h.node('exportTitle').textContent, '<b>ch</b>');
  assert.deepEqual(plain(h.calls[0].args), ['ch', {}], 'the first preflight sends nothing');
  assert.equal(h.node('exportSubmit').disabled, true);
  h.calls[0].resolve(answer()); await h.calls[0].promise;
  await new Promise(r => setImmediate(r));
  const video = h.node('exportVideo');
  assert.deepEqual(video.children.map(o => o.tag), ['option', 'option']);
  assert.match(video.children[0].textContent, /^v<img src=x> · /);
  assert.equal(video.value, 'v<img src=x>');
  const audio = h.node('exportAudio').children[0];
  assert.equal(audio.children[0].checked, true);
  assert.equal(audio.children[0].value, 'a1');
  assert.equal(h.node('exportSubmit').disabled, false);
  assert.match(h.node('exportSize').textContent, /預估最多 2\.9 KiB · 可用空間 1\.0 GiB/);
  assert.equal(h.node('exportPeriodField').hidden, true, 'one Period needs no selector');
  assert.equal(h.node('exportProblems').hidden, true);
});

test('a muxed video says it carries audio, and the drawer lists what the file will hold, as text', async () => {
  const h = exportsHarness();
  h.ctx.openExport('ch');
  const muxed = rep('m<b>', 'video', { muxed: true, audio_codec: 'mp4a', width: 160, height: 90 });
  h.calls[0].resolve(answer({
    options: [muxed, rep('a1', 'audio')],
    default: { video_rep: 'm<b>', audio_reps: [], allow_holes: false },
    included: [
      { rep_id: 'm<b>', kind: 'video', codec: 'avc1' },
      { rep_id: 'm<b>', kind: 'audio', codec: 'mp4a', language: 'eng', embedded: true },
    ],
  }));
  await h.calls[0].promise;
  await new Promise(r => setImmediate(r));
  assert.match(h.node('exportVideo').children[0].textContent, /影音合封（內嵌音訊 mp4a）/);
  const lines = h.node('exportIncluded').children.map(li => li.textContent);
  assert.deepEqual(lines, ['影像：m<b> avc1', '音訊（內嵌於 m<b>） mp4a eng']);
  assert.equal(h.node('exportIncludedBox').hidden, false);
});

test('preflight is single-flight: changes made meanwhile cost one more request, with the latest form', async () => {
  const h = exportsHarness();
  h.ctx.openExport('ch');
  h.calls[0].resolve(answer()); await new Promise(r => setImmediate(r));
  h.change();
  assert.equal(h.calls.length, 2);
  assert.equal(h.node('exportSubmit').disabled, true, 'no Start while the answer is out');
  h.node('exportVideo').value = 'v2'; h.change(); h.change();
  assert.equal(h.calls.length, 2, 'no request piles up');
  h.calls[1].resolve(answer({ reasons: [{ code: 'holes' }], eligible: false })); await new Promise(r => setImmediate(r));
  assert.equal(h.calls.length, 3);
  assert.equal(plain(h.calls[2].args[1]).video_rep, 'v2');
  assert.equal(h.node('exportReasonBox').hidden, true, 'the answer to a form that no longer exists is not drawn');
  h.calls[2].resolve(answer({ reasons: [{ code: 'codec_params_differ', detail: 'x', rep_id: 'v2' }], eligible: false }));
  await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportReasonBox').hidden, false);
  assert.match(h.node('exportReasons').children[0].textContent, /編碼參數不同.*Representation v2；x/);
  assert.equal(h.node('exportSubmit').disabled, true);
});

test('an answer for a closed drawer is dropped', async () => {
  const h = exportsHarness();
  h.ctx.openExport('ch'); h.ctx.closeExport();
  h.calls[0].resolve(answer()); await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportVideo').children.length, 0);
  assert.equal(h.node('exportOverlay').classList.contains('open'), false);
});

test('holes offer 仍要匯出 only when overridable, and the box stays once ticked', async () => {
  const h = exportsHarness();
  const holes = [{ rep_id: 'v2', period_id: '0', count: 3, ranges: [{ from: 3, to: 4 }, { from: 9, to: 9 }] }];
  h.ctx.openExport('ch');
  h.calls[0].resolve(answer({ eligible: false, overridable: true, reasons: [{ code: 'holes' }], holes }));
  await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportAllowHolesRow').hidden, false);
  assert.equal(h.node('exportSubmit').disabled, true);
  assert.match(h.node('exportHoles').children[0].textContent, /v2，Period 0：缺 3 段（#3–4、#9）/);

  h.node('exportAllowHoles').checked = true; h.change();
  assert.equal(plain(h.calls[1].args[1]).allow_holes, true);
  h.calls[1].resolve(answer({ eligible: true, overridable: false, reasons: [], holes }));
  await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportAllowHolesRow').hidden, false, 'allowed holes are still holes');
  assert.equal(h.node('exportSubmit').disabled, false);

  h.submit();
  assert.equal(h.calls[2].name, 'start');
  assert.equal(plain(h.calls[2].args[1]).allow_holes, true);
  h.submit();
  assert.equal(h.calls.length, 3, 'a second submit is ignored while one is out');
  h.calls[2].resolve({ id: 'e1' }); await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportOverlay').classList.contains('open'), false);

  const ok = exportsHarness();
  ok.ctx.openExport('ch');
  ok.calls[0].resolve(answer({ overridable: false })); await new Promise(r => setImmediate(r));
  assert.equal(ok.node('exportAllowHolesRow').hidden, true);
});

test('a refused start says why in the drawer, and the re-check that follows keeps it', async () => {
  const tick = () => new Promise(r => setImmediate(r));
  const h = exportsHarness();
  h.ctx.openExport('ch');
  h.calls[0].resolve(answer()); await tick();
  h.submit();
  h.calls[1].reject(Object.assign(new Error('export refused: not enough free space'), { status: 507 })); await tick();
  const band = h.node('exportError');
  assert.equal(band.textContent, '磁碟空間不足，無法開始匯出。');
  assert.equal(band.hidden, false);
  assert.equal(h.node('exportOverlay').classList.contains('open'), true);
  assert.equal(h.calls[2].name, 'preflight');
  assert.equal(h.node('exportSubmit').disabled, true);
  assert.equal(h.messages.length, 0, 'nothing goes to the toast behind the drawer');

  // The re-check succeeds. It used to clear every error, so the refusal
  // vanished before anyone read it.
  h.calls[2].resolve(answer()); await tick();
  assert.equal(band.hidden, false, 'the re-check does not wipe the refusal');
  assert.equal(band.textContent, '磁碟空間不足，無法開始匯出。');

  // The next attempt starts clean.
  h.submit();
  assert.equal(band.hidden, true);
});

function exportCard(id) {
  const box = fakeEl(), summary = fakeEl(), ul = fakeEl('ul');
  box.querySelector = sel => (sel === 'summary' ? summary : ul);
  const card = fakeEl(); card.dataset.channelId = id;
  card.querySelector = () => box;
  return { card, box, summary, ul };
}

const job = (id, state, extra = {}) => ({ id, channel_id: 'ch', state, filename: `<img src=x ${id}>.mp4`, estimated_bytes: 5000,
  size_bytes: 4096, created_at: '2026-11-01T10:00:00Z', ...extra });

test('Export lists: per-card rows, orphan list, buttons by state, all text', () => {
  const h = exportsHarness();
  const c = exportCard('ch'); h.cardsOnPage.push(c.card);
  const jobs = [
    job('e3', 'running', { progress: { done_bytes: 1024, total_bytes: 4096 } }),
    job('e2', 'failed', { error: { code: 'disk_full', detail: '<script>' } }),
    job('e1', 'completed'),
    job('o1', 'completed', { channel_id: 'gone' }),
  ];
  h.ctx.renderExports(plain(jobs), { ch: {} });
  assert.equal(c.box.hidden, false);
  assert.equal(c.summary.textContent, '匯出檔案（3）');
  const rows = c.ul.children.map(li => Object.fromEntries(li.querySelectorAll().map(r => [r.dataset.f, r])));
  assert.equal(rows.length, 3);
  assert.equal(rows[0].name.textContent, '<img src=x e3>.mp4');
  assert.equal(rows[0].cancel.hidden, false); assert.equal(rows[0].del.hidden, true); assert.equal(rows[0].download.hidden, true);
  assert.equal(rows[0].size.textContent, '1.0 KiB / 4.0 KiB');
  assert.equal(rows[1].error.hidden, false); assert.match(rows[1].error.textContent, /^磁碟已滿：<script>$/);
  assert.equal(rows[1].del.hidden, false); assert.equal(rows[1].cancel.hidden, true);
  assert.equal(rows[2].download.hidden, false);
  assert.equal(rows[2].download.attrs.href, '/admin/api/exports/e1/file');
  assert.equal(rows[2].del.dataset.exportId, 'e1');
  assert.equal(h.node('orphanExports').hidden, false);
  assert.equal(h.node('orphanExportList').children.length, 1);

  // The running one finishes, one row goes, and the same <li> is reused.
  const li = c.ul.children[0];
  h.ctx.renderExports(plain([job('e3', 'completed', { size_bytes: 8192 }), job('e1', 'completed')]), { ch: {} });
  assert.equal(c.ul.children.length, 2);
  assert.equal(c.ul.children[0], li);
  assert.equal(h.node('orphanExports').hidden, true);

  h.ctx.renderExports(null, { ch: {} });
  assert.equal(c.ul.children.length, 2, 'a failed fetch changes nothing');
  h.ctx.renderExports([], { ch: {} });
  assert.equal(c.box.hidden, true);
});

test('deleting an Export asks first and cancel/delete report the server message', async () => {
  const h = exportsHarness();
  h.ctx.renderExports(plain([job('e1', 'completed')]), { ch: {} });
  let asked = null;
  h.ctx.confirmAction = async o => { asked = o; return false; };
  await h.ctx.deleteExport('e1');
  assert.match(asked.body.join(''), /<img src=x e1>\.mp4/);
  assert.equal(asked.destructive, true, 'deleting a file is shown as destructive');
  assert.equal(h.calls.length, 0, 'declining sends nothing');
  h.ctx.confirmAction = async () => true;
  const del = h.ctx.deleteExport('e1');
  await new Promise(r => setImmediate(r)); // the request follows the awaited answer
  h.calls[0].reject(new Error('export is still running')); await del;
  assert.deepEqual(h.messages.pop(), ['export is still running', 'err']);
  const cancel = h.ctx.cancelExport('e1');
  assert.equal(h.calls[1].name, 'cancel');
  h.calls[1].resolve({}); await cancel;
});

test('the card shows Export only for a running VOD channel, and its progress as text', () => {
  const ctx = vm.createContext({ playerURL: () => '' });
  vm.runInContext('var fmt = globalThis;', ctx);
  vm.runInContext(source('format'), ctx);
  vm.runInContext(source('cards'), ctx);
  const mk = () => new Proxy({}, { get: (t, k) => t[k] ||= Object.assign(fakeEl(), { dataset: {} }) });
  const render = status => {
    const refs = mk();
    ctx.renderCard({ root: fakeEl(), refs, trackRows: new Map() }, 'c', { title: 'T' }, status);
    return refs;
  };
  const exports = refs => !refs.primaryBtn.hidden && refs.primaryBtn.attrs['data-action'] === 'export';
  assert.equal(exports(render({ running: true, mode: 'vod' })), true);
  assert.equal(exports(render({ running: true, mode: 'live' })), false);
  assert.equal(exports(render({ running: false, mode: 'vod' })), false);
  assert.equal(render({ running: true, mode: 'vod' }).exportBox.hidden, true);

  const running = render({ running: true, mode: 'vod', export: { state: 'running', progress: { done_bytes: 25, total_bytes: 100 } } });
  assert.equal(running.exportBox.hidden, false);
  assert.equal(running.exportLine.textContent, '匯出中 25% · 25 B / 100 B');
  assert.equal(running.exportBar.hidden, false);
  assert.equal(running.exportBar.attrs.value, '25');
  const queued = render({ running: true, mode: 'vod', export: { state: 'queued' } });
  assert.equal(queued.exportLine.textContent, '匯出排隊中');
  assert.equal(queued.exportBar.hidden, true);
  const failed = render({ running: true, mode: 'vod', export: { state: 'failed', error: { code: 'x', detail: '<img src=x>' } } });
  assert.equal(failed.exportLine.textContent, '匯出失敗：未知錯誤（x）：<img src=x>');
  assert.equal(render({ running: true, mode: 'vod', export: { state: 'completed', size_bytes: 2048 } }).exportLine.textContent, '匯出完成 · 2.0 KiB');
});

function cardHarness() {
  const ctx = vm.createContext({ playerURL: () => '' });
  vm.runInContext('var fmt = globalThis;', ctx);
  vm.runInContext(source('format'), ctx);
  vm.runInContext(source('cards'), ctx);
  const el = () => {
    const e = Object.assign(fakeEl(), { dataset: {} });
    e.removeAttribute = k => { delete e.attrs[k]; };
    return e;
  };
  const mk = () => new Proxy({}, { get: (t, k) => t[k] ||= el() });
  return status => {
    const refs = mk();
    ctx.renderCard({ root: fakeEl(), refs, trackRows: new Map() }, 'c', { title: 'T' }, status);
    return refs;
  };
}

test('each state shows at most one headline action and keeps every other action in the menu', () => {
  const render = cardHarness();
  const progress = { segments_stored: 1 };
  const cases = [
    // status, headline as "action label" or null, menu items shown
    [{ running: false, mode: 'live' }, 'restart 啟動', []],
    [{ running: true, mode: 'live', progress }, null, ['restart', 'vod']],
    [{ running: true, mode: 'live', progress: { ...progress, source_error: { stage: 's', message: 'm' } } }, 'restart 重啟', ['vod']],
    [{ running: true, mode: 'static_ingesting', progress }, null, ['restart']],
    [{ running: true, mode: 'transitioning', progress }, null, ['restart']],
    [{ running: true, mode: 'vod', progress }, 'export 匯出', ['restart', 'restore']],
    [{ running: true, mode: 'vod', progress: { ...progress, source_error: { stage: 's', message: 'm' } } }, 'restart 重啟', ['restore', 'export']],
    [{ running: true, mode: 'vod_failed', progress }, 'vod 重試 VOD', ['restart']],
  ];
  for (const [status, headline, menu] of cases) {
    const refs = render(status);
    const got = refs.primaryBtn.hidden ? null : `${refs.primaryBtn.attrs['data-action']} ${refs.primaryBtn.textContent}`;
    const name = `${status.running ? status.mode : 'stopped'}${status.progress?.source_error ? ' degraded' : ''}`;
    assert.equal(got, headline, name);
    const shown = [['restart', refs.menuRestart], ['vod', refs.menuVod], ['restore', refs.menuRestore], ['export', refs.menuExport]]
      .filter(([, el]) => !el.hidden).map(([k]) => k);
    assert.deepEqual(shown, menu, name);
    assert.equal(refs.menuSep.hidden, menu.length === 0, `${name}: separator`);
  }
});

test('a live card leads with its rate; an ingest without a total keeps the cumulative count', () => {
  const render = cardHarness();
  const p = { segments_stored: 48213, bytes_stored: 2048, segments_per_sec: 2, bytes_per_sec: 0 };

  const live = render({ running: true, mode: 'live', progress: p });
  assert.equal(live.liveStats.hidden, false);
  assert.equal(live.progPrimary.hidden, true);
  assert.equal(`${live.statRate.textContent} ${live.statRateU.textContent}`, '2.0 段/秒');
  assert.equal(live.statBw.textContent, '—', 'an idle rate is a dash');
  assert.equal(live.statSegs.textContent, '48,213');
  assert.equal(`${live.statBytes.textContent} ${live.statBytesU.textContent}`, '2.0 KiB');
  assert.equal(live.metaRate.textContent, '', 'the rate is not repeated below');

  const ingest = render({ running: true, mode: 'static_ingesting', progress: p });
  assert.equal(ingest.liveStats.hidden, true);
  assert.equal(ingest.progPrimary.hidden, false);
  assert.equal(ingest.progMain.textContent, '已處理 48,213');

  const stopped = render({ running: false, mode: 'live' });
  assert.equal(stopped.liveStats.hidden, true);
  assert.equal(stopped.progPrimary.hidden, false);
});

test('every failure code the Go side defines reads as text, not as the raw code', () => {
  const ctx = vm.createContext({});
  vm.runInContext(source('format'), ctx);
  const codes = [...fs.readFileSync(`${__dirname}/../export/types.go`, 'utf8').matchAll(/^\tCode\w+\s*=\s*"([a-z_]+)"$/gm)].map(m => m[1]);
  assert.ok(codes.length >= 20, `found only ${codes.length} codes in types.go`);
  for (const code of codes) {
    // With no reasons, as a job fails before it has any (disk_full) or after
    // its first Reason (the other codes), and with a detail.
    for (const err of [{ code }, { code, detail: 'd' }]) {
      const text = ctx.exportErrorText(err);
      assert.ok(text && !text.includes(code), `${code} renders as ${JSON.stringify(text)}`);
    }
  }
  assert.equal(ctx.exportErrorText({ code: 'unsupported_codec', detail: 'hev1' }), '不支援的編碼：hev1');
  assert.equal(ctx.exportErrorText({ code: 'brand_new' }), '未知錯誤（brand_new）');
});

test('API validation errors read as Chinese and name their form field', () => {
  const ctx = vm.createContext({});
  vm.runInContext(source('format'), ctx);
  const go = ['channel/validate.go', 'channel/content_keys.go', 'channel/config_update.go', 'channel/export.go', 'cenc/key.go']
    .map(f => fs.readFileSync(`${__dirname}/../${f}`, 'utf8')).join('\n');
  // Each row: a message exactly as the server words it, the phrase in the Go
  // source it comes from (so a reworded server string fails here first), and
  // the field and text the page shows.
  const rows = [
    ['mpd_url: mpd_url must use http or https scheme', 'must use http or https scheme', 'mpd_url', '來源 URL 必須以 http:// 或 https:// 開頭。'],
    ['mpd_url: mpd_url must include a host', 'must include a host', 'mpd_url', '來源 URL 缺少主機名稱。'],
    ['mpd_url: invalid URL: parse "::": missing protocol scheme', 'invalid URL', 'mpd_url', '來源 URL 的格式不正確。'],
    ['source_type must be "dash" or "hls"', 'source_type must be', 'source_type', '來源類型只能是 DASH 或 HLS。'],
    ['key_mode must be "passthrough" or "decrypt"', 'key_mode must be', 'key_mode', '加密內容處理的選項不正確。'],
    ['key_mode cannot be changed after the channel is created; delete it', 'key_mode cannot be changed', 'key_mode', '加密內容處理在頻道建立後就不能更改。'],
    ['content_keys are only allowed for a dash source with key_mode decrypt', 'content_keys are only allowed', 'content_keys', '只有 DASH 來源選擇「入庫時解密」時，才能填 content key。'],
    ['content_keys: a dash source with key_mode decrypt needs at least one key', 'needs at least one key', 'content_keys', '入庫時解密至少需要一組 content key。'],
    ['content_keys[2]: duplicate KID 0123', 'duplicate KID', 'content_keys', '第 3 組 key 的 KID 和前面重複。'],
    ['content_keys[0]: content key must be kid:key', 'content key must be kid:key', 'content_keys', '第 1 組 key 格式不正確：每行一組 kid:key，各 32 位十六進位。'],
    // The add-keys endpoint wraps the same per-key errors (content_keys.go).
    ['invalid content keys: content_keys[1]: duplicate KID 0123', 'invalid content keys', 'content_keys', '第 2 組 key 的 KID 和前面重複。'],
    ['invalid content keys: content_keys[0]: content key kid: want 32 hex digits, got 4 characters', 'want 32 hex digits', 'content_keys', '第 1 組 key 格式不正確：每行一組 kid:key，各 32 位十六進位。'],
    // An edit that would strand a decrypt channel's keys (config_update.go).
    ['invalid channel configuration: key_mode and content_keys are fixed when the channel is created, so to change the source type of a channel in decrypt mode, delete the channel and create it again (content_keys are only allowed for a dash source with key_mode decrypt)',
      'key_mode and content_keys are fixed', 'source_type', '入庫時解密的頻道不能改來源類型：加密設定和 key 在建立時就固定了。要換來源類型，請刪除頻道後重新建立。'],
    ['invalid content keys: no keys given', 'no keys given', 'content_keys', '請輸入至少一組 kid:key。'],
    ['content key already exists: KID 00ff', 'content key already exists', 'content_keys', 'KID 00ff 已經有 key，已存在的 KID 不能更改。'],
    ['channel already exists', 'channel already exists', null, '已經有相同 ID 的頻道。'],
    // An edit that needs a restart is refused while an Export runs (export.go).
    ['an export is queued or running for this channel', 'an export is queued or running', null, '這個頻道有匯出正在排隊或進行中；需要重啟的修改要等匯出結束才能儲存。'],
    ['channel not found', 'channel not found', null, '找不到這個頻道，可能已經被刪除。'],
  ];
  for (const [msg, phrase, field, text] of rows) {
    assert.ok(go.includes(phrase), `the Go source no longer says "${phrase}"`);
    assert.deepEqual(plain(ctx.apiErrorText(msg)), { text, field }, msg);
  }
  assert.deepEqual(plain(ctx.apiErrorText('disk on fire')), { text: '伺服器回應：disk on fire', field: null },
    'an unknown error is shown as the server wrote it');
  assert.equal(ctx.apiErrorText('').text, '操作失敗，請再試一次。');
});

test('a failed create shows its error in the drawer, on the field it names', async () => {
  const h = formsHarness();
  const form = h.node('addForm');
  const band = { textContent: '', hidden: true };
  form.querySelector = sel => (sel === '[data-form-error]' ? band : sel.includes('submit') ? form.button : null);
  const invalid = [];
  form.querySelectorAll = () => invalid.map(name => ({ removeAttribute: () => invalid.splice(invalid.indexOf(name), 1) }));
  let focused = null;
  form.elements.mpd_url = { disabled: false, setAttribute: (k, v) => k === 'aria-invalid' && v === 'true' && invalid.push('mpd_url'), focus: () => { focused = 'mpd_url'; } };
  h.ctx.openAdd();

  const first = h.submit('addForm');
  h.calls[0].reject(new Error('mpd_url: mpd_url must use http or https scheme')); await first;
  assert.equal(band.hidden, false);
  assert.equal(band.textContent, '來源 URL 必須以 http:// 或 https:// 開頭。');
  assert.deepEqual(invalid, ['mpd_url']);
  assert.equal(focused, 'mpd_url');
  assert.equal(h.node('addOverlay').classList.contains('open'), true, 'the drawer stays open');
  assert.equal(h.messages.length, 0, 'nothing goes to the toast behind the overlay');

  const second = h.submit('addForm');
  assert.equal(band.hidden, true, 'a new attempt clears the old error');
  assert.deepEqual(invalid, []);
  h.calls[1].resolve({ id: 'x' }); await second;
});

test('confirmations name the channel by title and warn before a window-only restore', async () => {
  const h = formsHarness();
  const asked = [];
  h.ctx.confirmAction = async o => { asked.push(o); return false; };
  h.ctx.configFor = () => ({ title: '體育台', keep_all_segments: false });
  let called = 0;
  h.ctx.api.restartChannel = async () => { called++; };
  h.ctx.api.restoreToLive = h.ctx.api.restartChannel;
  h.ctx.api.transitionToVOD = h.ctx.api.restartChannel;
  await h.ctx.restartChannel('ch1');
  await h.ctx.restoreToLive('ch1');
  await h.ctx.transitionToVOD('ch1');
  assert.equal(called, 0, 'a declined confirmation sends nothing');
  asked.splice(2);
  assert.equal(asked[0].title, '重啟「體育台」？');
  assert.equal(asked[0].confirmLabel, '重啟');
  assert.match(asked[1].warning, /保留所有片段/);
  h.ctx.configFor = () => ({ title: '', keep_all_segments: true });
  await h.ctx.restoreToLive('ch1');
  assert.equal(asked[2].title, '把「ch1」還原成直播？', 'no title: the ID');
  assert.equal(asked[2].warning, '', 'a keep-all channel keeps its history');
});

test('the very first failed poll replaces the loading placeholder; later ones do not', async () => {
  const h = pollHarness();
  const first = h.ctx.poll();
  h.requests[0].reject(new Error('HTTP 502')); await first;
  assert.deepEqual(h.loadFailed, [true]);
  assert.match(h.messages[0], /gateway 回應異常（HTTP 502）/);
  assert.doesNotMatch(h.messages[0], /channel/);

  const ok = h.ctx.poll();
  h.requests[1].resolve({}); await ok;
  const again = h.ctx.poll();
  h.requests[2].reject(new Error('HTTP 502')); await again;
  assert.deepEqual(h.loadFailed, [true], 'once something has loaded, the list stays');
});

test('summary colours appear only above zero', () => {
  const els = new Map();
  const el = sel => { if (!els.has(sel)) els.set(sel, Object.assign(fakeEl(), { dataset: {} })); return els.get(sel); };
  const ctx = vm.createContext({ document: { querySelector: el, getElementById: () => ({}) }, forms: {}, exportsUI: {} });
  vm.runInContext('var fmt = globalThis;', ctx);
  vm.runInContext(source('format'), ctx);
  vm.runInContext(source('main').split('// ── boot')[0], ctx);
  const sum = (running, degraded) => ctx.renderSummary({
    total: 2, running, degraded, degradedNames: [], bytesPerSec: 0, segments: 0, bytes: 0,
    live: 0, ingesting: 0, vod: 0, stopped: 0,
  });
  const has = (sel, c) => el(sel).classList.contains(c);
  sum(0, 0);
  assert.equal(has('[data-sum="running"]', 'ok'), false);
  assert.equal(has('[data-sum="degraded"]', 'err'), false);
  assert.equal(has('[data-filter="degraded"]', 'none'), true);
  sum(2, 1);
  assert.equal(has('[data-sum="running"]', 'ok'), true);
  assert.equal(has('[data-sum="degraded"]', 'err'), true);
  assert.equal(has('[data-filter="degraded"]', 'none'), false);
});

test('the confirm dialog resolves on its buttons, Escape and the overlay, and hands focus back', async () => {
  const els = {};
  const el = id => (els[id] ||= Object.assign(fakeEl(), { dataset: {}, id }));
  const cancel = Object.assign(fakeEl('button'), { focused: 0, focus() { this.focused++; } });
  el('confirmOverlay').querySelector = sel => (sel === '[data-autofocus]' ? cancel : null);
  const docListeners = {};
  const trigger = { isConnected: true, focused: 0, focus() { this.focused++; } };
  const ctx = vm.createContext({
    document: {
      getElementById: el, createElement: fakeEl, activeElement: trigger,
      addEventListener(type, fn) { docListeners[type] = fn; },
    },
  });
  vm.runInContext(source('dialog'), ctx);
  ctx.initDialog();
  const click = target => el('confirmOverlay').listeners.click({ target });
  const button = kind => ({ closest: sel => (sel === '[data-confirm]' ? { dataset: { confirm: kind } } : null) });
  const ask = () => ctx.confirmAction({ title: 'T', body: ['a', 'b'], warning: 'w', confirmLabel: '重啟', destructive: true });

  let answer = ask();
  assert.equal(el('confirmOverlay').classList.contains('open'), true);
  assert.equal(cancel.focused, 1, 'the safe choice takes focus');
  assert.equal(el('confirmOk').textContent, '重啟');
  assert.equal(el('confirmOk').classList.contains('btn-destructive'), true);
  assert.deepEqual(el('confirmBody').children.map(p => p.textContent), ['a', 'b', 'w']);
  click(button('ok'));
  assert.equal(await answer, true);
  assert.equal(el('confirmOverlay').classList.contains('open'), false);
  assert.equal(trigger.focused, 1, 'focus goes back to what opened it');

  answer = ask();
  let stopped = false;
  docListeners.keydown({ key: 'Escape', stopPropagation: () => { stopped = true; } });
  assert.equal(await answer, false);
  assert.equal(stopped, true, 'Escape is not also handled by the drawers');

  answer = ask();
  click(el('confirmOverlay'));
  assert.equal(await answer, false, 'a click on the backdrop cancels');

  answer = ask();
  click(button('cancel'));
  assert.equal(await answer, false);
});

test('a field error on a radio group marks its segmented box and focuses the checked option', () => {
  const h = formsHarness();
  const box = { setAttribute() {} };
  const radio = (checked, disabled = false) => ({ checked, disabled, closest: sel => (sel === '.segmented' ? box : null), focus() {} });
  const dash = radio(false), hls = radio(true);
  const t = h.ctx.fieldTarget([dash, hls]);
  assert.equal(t.mark, box, 'the outline goes on the whole group');
  assert.equal(t.focus, hls, 'focus lands on the checked option');
  assert.equal(h.ctx.fieldTarget([radio(true, true), radio(false, true)]), null, 'a disabled group (key mode in edit) is left alone');
  const input = { disabled: false, setAttribute() {}, focus() {} };
  assert.deepEqual(Object.keys(h.ctx.fieldTarget(input)), ['mark', 'focus']);
  assert.equal(h.ctx.fieldTarget(input).mark, input);
  assert.equal(h.ctx.fieldTarget(undefined), null);
});
