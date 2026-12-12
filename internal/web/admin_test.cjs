// Run with: node --test internal/web/admin_test.cjs
const { afterEach, before, test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
// The names the Go side defines and this page must handle: modes, actions,
// Export states, reason and failure codes, error codes and JSON fields. The Go
// test TestAdminNames derives the file from the code; refresh it with the
// command that test prints.
const names = JSON.parse(fs.readFileSync(`${__dirname}/../httpapi/testdata/admin-names.json`, 'utf8'));
// ── Data that stands for what the Go side sends or receives ─────────────────
//
// named(type, value) holds test data to the JSON field names the names file
// lists under `types`. A type word is a struct's name, `[]T` or `map[string]T`.
//
//  - Every key of a struct value, at any depth, must be a field of its type:
//    a fixture cannot invent a name.
//  - Reading a key that is not a field of the type throws: code under test
//    cannot read a name Go does not send. A struct, list or map that a field
//    holds comes back wrapped the same way, so the check follows nesting.
//
// Only names are checked, not the types or values of fields. A failure is also
// recorded in `violations`, and the afterEach below fails the test for it:
// the UI catches errors in places (a submit, a preflight), and one of them
// would otherwise vanish into an error message the test does not look at.
const violations = [];
// What the UI itself adds to a type's data, which Go does not send: type →
// { name: why }. Every entry must be read or present in test data at least
// once, and must not be a field Go has (the last test of this file).
const UI_ONLY = {
  errorBody: {
    status: 'api.js puts the HTTP status on the Error it throws for an error body (ApiError.status); startFailure and pollReason read it',
  },
};
const uiOnlyUsed = new Set();
const namedProxies = new WeakMap(); // proxy → the type word it checks
const fail = message => { violations.push(message); throw new Error(message); };
// Keys any object answers (constructor, toString...) and the ones the runtime
// asks of anything it awaits or serialises.
const passesCheck = key => typeof key === 'symbol' || key in Object.prototype || key === 'then' || key === 'toJSON';
const structFields = type => {
  const fields = names.types[type];
  if (!fields) throw new Error(`the names file has no type ${type}`);
  return fields;
};
const isStruct = type => !(type === 'string' || type === 'number' || type === 'bool' || type.startsWith('[]') || type.startsWith('map[string]'));
// An allowed UI-only name of a struct type, noted as used.
const uiOnly = (type, key) => {
  if (!UI_ONLY[type] || !(key in UI_ONLY[type])) return false;
  uiOnlyUsed.add(`${type}.${key}`);
  return true;
};

// Checks every key of value, to any depth, against type.
function validate(type, value) {
  if (value === null || typeof value !== 'object') return;
  if (type.startsWith('[]')) {
    if (!Array.isArray(value)) fail(`${type} is not a list`);
    value.forEach(item => validate(type.slice(2), item));
  } else if (type.startsWith('map[string]')) {
    Object.keys(value).forEach(key => validate(type.slice(11), value[key]));
  } else if (isStruct(type)) {
    const fields = structFields(type);
    for (const key of Object.keys(value)) {
      if (key in fields) validate(fields[key], value[key]);
      else if (!uiOnly(type, key)) fail(`${type} has no field ${key}`);
    }
  }
}

function named(type, value) {
  if (value === null || typeof value !== 'object') return value;
  if (namedProxies.get(value) === type) return value;
  validate(type, value);
  let proxy;
  if (type.startsWith('[]')) {
    const elem = type.slice(2);
    proxy = new Proxy(value, {
      get: (target, key) => (typeof key === 'string' && /^\d+$/.test(key) ? named(elem, target[key]) : Reflect.get(target, key)),
    });
  } else if (type.startsWith('map[string]')) {
    const elem = type.slice(11);
    proxy = new Proxy(value, {
      get: (target, key) => (typeof key === 'string' && !passesCheck(key) ? named(elem, target[key]) : Reflect.get(target, key)),
    });
  } else if (isStruct(type)) {
    const fields = structFields(type);
    proxy = new Proxy(value, {
      get(target, key) {
        if (passesCheck(key)) return Reflect.get(target, key);
        if (key in fields) return named(fields[key], target[key]);
        if (uiOnly(type, key)) return target[key];
        return fail(`${type} has no field ${key}`);
      },
    });
  } else {
    return value;
  }
  namedProxies.set(proxy, type);
  return proxy;
}

// A function that holds its arguments (a type word each, or null for one that
// is not Go data) and its answer to named().
const checked = (fn, argTypes, ret) => (...args) => {
  const answer = fn(...args.map((a, i) => (argTypes[i] ? named(argTypes[i], a) : a)));
  return ret ? named(ret, answer) : answer;
};
// A copy of a module namespace in which the listed functions are checked.
// spec: name → [argument types, answer type], or name → fn => replacement.
function checkedNamespace(ns, spec) {
  const out = { ...ns };
  for (const [name, how] of Object.entries(spec)) {
    if (typeof ns[name] !== 'function') throw new Error(`${name} is not a function of the module`);
    out[name] = typeof how === 'function' ? how(ns[name]) : checked(ns[name], how[0], how[1]);
  }
  return out;
}

// The names an api.js call rejects with: the error body's code, field and
// item, and the status api.js adds. The fake api's rejections stand for them.
const checkError = err => {
  const props = {};
  for (const key of Object.keys(err)) props[key] = err[key];
  named('errorBody', props);
};
// The promise a fake api call gives the code under test: the answer or the
// rejection of promise, checked as the call's answer type.
function answerOf(promise, type) {
  return promise.then(value => named(type, value), err => { checkError(err); throw err; });
}
// A body the UI sent, checked against the call's request type. The call is
// made inside the UI's own try/catch, so a failure is left to afterEach.
function bodyOf(type, body) {
  try { named(type, body); } catch { /* recorded in violations */ }
}
// The request and answer types the names file gives an admin API call.
const endpoint = (method, path) => {
  const row = names.endpoints.find(e => e.method === method && e.path === path);
  if (!row) throw new Error(`the names file has no endpoint ${method} ${path}`);
  return row;
};
const PREFLIGHT = endpoint('POST', '/admin/api/channels/{channelID}/exports/preflight');
const START = endpoint('POST', '/admin/api/channels/{channelID}/exports');
const CANCEL = endpoint('POST', '/admin/api/exports/{exportID}/cancel');
const CREATE = endpoint('POST', '/admin/api/channels');
const UPDATE = endpoint('PUT', '/admin/api/channels/{channelID}');
const KEYS = endpoint('POST', '/admin/api/channels/{channelID}/keys');

afterEach(() => {
  const found = violations.splice(0);
  assert.deepEqual(found, [], 'test data or code under test used a name the Go side does not have');
});

// The modules tests import natively, loaded once before any test runs, with
// the entry points that take Go data checked (checkedNamespace). The real
// modules hand each other what they were given, so the data stays checked as
// it travels down.
// What cards.js imports: the real view modules (set below, once loaded), and a
// fake api for the file URL.
const cardsImports = { './api.js': { exportFileURL: id => `/admin/api/exports/${id}/file` } };
let fmt, cardViewModule, cardView, channelForm, dashboard, exportDrawer;
before(async () => {
  fmt = checkedNamespace(await import('./static/admin/js/format.mjs'), {
    trackSpec: [['TrackStats']], reasonText: [['Reason']], exportErrorText: [['Failure']],
    exportActive: [['Job']], exportPercent: [['Job']], exportLine: [['Job']], holeRanges: [['Hole']],
    repOptionLabel: [['RepOption']], includedText: [['IncludedTrack']],
  });
  cardViewModule = checkedNamespace(await import('./static/admin/js/card-view.mjs'), {
    cardView: [[null, 'PublicConfig', 'ChannelStatus', '[]Job']], trackRowView: [['TrackStats']],
    isDegraded: [['ChannelStatus']], groupChannels: [['map[string]ChannelInfo']],
    summarize: [['map[string]ChannelInfo']], sourceLabel: [['SourceStatus']],
  });
  ({ cardView } = cardViewModule);
  channelForm = checkedNamespace(await import('./static/admin/js/channel-form.mjs'), {
    // What an add or an edit sends: a Config (an add may also send an id,
    // which the form does not).
    channelBody: [[], 'Config'], restartFields: [[null, 'PublicConfig']],
  });
  dashboard = checkedNamespace(await import('./static/admin/js/dashboard.mjs'), { diskView: [['diskResponse']] });
  exportDrawer = checkedNamespace(await import('./static/admin/js/export-drawer.mjs'), {
    groupExports: [['[]Job', 'map[string]ChannelInfo']], sizeView: [['Preflight']],
    allowHolesRowVisible: [['Preflight']], exportRowView: [['Job']],
    // What the drawer asks the server and is told, and what it draws from.
    createExportDrawer: create => opts => create({
      ...opts,
      readSelection: () => named('Selection', opts.readSelection()),
      api: {
        preflight: (id, selection) => { bodyOf(PREFLIGHT.request, selection); return answerOf(opts.api.preflight(id, selection), PREFLIGHT.response); },
        start: (id, selection) => { bodyOf(START.request, selection); return answerOf(opts.api.start(id, selection), START.response); },
      },
    }),
    exportActions: actions => opts => {
      const made = actions({ ...opts, api: { ...opts.api, cancel: id => answerOf(opts.api.cancel(id), CANCEL.response) } });
      return { ...made, remove: (id, job) => made.remove(id, named('Job', job)) };
    },
  });
  Object.assign(cardsImports, {
    './card-view.mjs': cardViewModule, './export-drawer.mjs': exportDrawer, './format.mjs': fmt,
  });
});
// What cardView writes to each ref of channel c, titled T.
const view = status => cardView('c', { title: 'T' }, status).refs;
// What the page scripts' tests share: the harness, fakeEl, deferred and plain.
const { domHarness: harness, fakeEl, deferred, plain } = require('./domharness.cjs');
// The page scripts' entry points that take Go data, checked as the view modules
// are (checkedNamespace): what each is given, as its types. The scripts call
// each other through these names too, which only repeats the check.
const DOM_ENTRIES = {
  'cards.js': {
    renderCards: [[null, 'map[string]ChannelInfo', '[]Job']], renderExportRows: [[null, '[]Job']], renderTracks: [[null, '[]TrackStats']],
  },
  'exports.js': { renderExports: [['[]Job', 'map[string]ChannelInfo']] },
};
function domHarness(file, opts) {
  const ctx = harness(`admin/js/${file}`, opts);
  for (const [name, how] of Object.entries(DOM_ENTRIES[file] || {})) {
    if (typeof ctx[name] !== 'function') throw new Error(`${file} has no function ${name}`);
    ctx[name] = checked(ctx[name], how[0], how[1]);
  }
  return ctx;
}

// The page the overlays share: .shell, the toast, and the five .drawer-overlay
// elements, with the document-level listeners overlay.js registers. The real
// overlay.js runs on it; each user (forms.js, dialog.js, exports.js) is
// loaded on a document that inherits from it, so they all see one focus, one
// stack and one set of listeners. An element that is inert, or sits inside
// one, takes no focus (as in a browser).
function overlayPage() {
  const log = [], listeners = {};
  let active = null;
  const base = {
    get activeElement() { return active; },
    set activeElement(el) { active = el; },
    addEventListener(type, fn) { (listeners[type] ||= []).push(fn); },
  };
  const shell = Object.assign(fakeEl(), { id: 'shell', inert: false });
  const msg = Object.assign(fakeEl(), { id: 'msg', inert: false });
  const overlays = {};
  const match = {
    '.shell': () => [shell], '.drawer-overlay': () => Object.values(overlays), '#msg': () => [msg],
  };
  base.querySelector = sel => (match[sel] ? match[sel]()[0] || null : null);
  base.querySelectorAll = sel => sel.split(',').map(s => s.trim()).flatMap(s => (match[s] ? match[s]() : []));
  const document = Object.create(base);
  // Makes el take focus as a browser does: not while it is inert or inside an
  // inert container. A name for the log.
  const focusable = (el, name, within) => Object.assign(el, {
    name, within, isConnected: true,
    focus() {
      if (within && within.inert) { log.push(`${name}: blocked`); return; }
      active = el; log.push(name);
    },
  });
  // A control on the page behind the overlays, such as a card's button.
  const onPage = name => focusable(Object.assign(fakeEl('button'), { closest: () => null }), name, shell);
  const overlay = (id, { safe = false, field = false } = {}) => {
    const el = Object.assign(fakeEl(), { id, inert: false, closest: () => null });
    el.safe = safe ? focusable(fakeEl('button'), `${id}.safe`, el) : null;
    el.field = field ? focusable(fakeEl('input'), `${id}.field`, el) : null;
    el.querySelector = sel => (sel === '[data-autofocus]' ? el.safe : sel.startsWith('input') ? el.field : null);
    // What the click on the card inside the overlay targets.
    el.drawer = Object.assign(fakeEl(), { closest: () => null });
    overlays[id] = el;
    return el;
  };
  [['addOverlay', { field: true }], ['editOverlay', { field: true }], ['deleteOverlay', { safe: true }],
    ['confirmOverlay', { safe: true }], ['exportOverlay', {}]].forEach(([id, o]) => overlay(id, o));
  // Loading the file adds its document listeners.
  const overlayNs = domHarness('overlay.js', { document });
  const dispatch = (type, event) => (listeners[type] || []).forEach(fn => fn(event));
  return {
    document, shell, msg, overlays, overlay, onPage, focusable, log, listeners, overlayNs,
    // The keys and clicks, as the document's listeners see them.
    press: key => dispatch('keydown', { key }),
    click: target => dispatch('click', { target }),
    // The elements that are open, by id, in the order of the page.
    openIds: () => Object.values(overlays).filter(o => o.classList.contains('open')).map(o => o.id),
    inertIds: () => [shell, ...Object.values(overlays)].filter(o => o.inert).map(o => o.id),
    // What is inert while `id` is the top overlay: the page and every other overlay, open or not.
    inertExcept: id => ['shell', ...Object.keys(overlays).filter(k => k !== id)],
  };
}

// forms.js, initialised, on a fake document that holds just the elements it
// looks up by id; channel-form.mjs and format.mjs are the real modules.
function formsDom({ FormData, config = {}, restartFields = [], history = null, page = overlayPage() } = {}) {
  let historyNow = history, modeNow = '', stoppedNow = false;
  const nodes = new Map(), calls = [], messages = [];
  const add = (id, props = {}) => {
    const el = Object.assign(fakeEl(), { id, querySelector: () => null }, props);
    nodes.set(id, el);
    return el;
  };
  const fields = ['title', 'source_type', 'key_mode', 'source_url', 'enable_playready', 'playready_license_url',
    'enable_widevine', 'widevine_license_url', 'forward_client_ip', 'history', 'history_max_age', 'history_max_bytes'];
  const form = (id, extra = []) => {
    const f = add(id, { button: { disabled: false }, resets: 0, querySelectorAll: () => [], removeAttribute() {} });
    f.elements = Object.fromEntries([...fields, ...extra].map(name => [name, { value: '', checked: false, disabled: false }]));
    f.querySelector = sel => (sel.includes('submit') ? f.button : sel === '[data-fields]' ? { prepend() {} } : null);
    f.reset = () => { f.resets++; };
    return f;
  };
  form('addForm', ['content_keys']);
  form('editForm'); // an edit has no key input
  form('deleteForm');
  ['addOverlay', 'editOverlay', 'deleteOverlay'].forEach(id => nodes.set(id, page.overlays[id]));
  ['openAdd', 'editTitle', 'editRestartNote', 'deleteTitle',
    'deletePurge', 'deletePurgeWarning', 'deleteSubmit', 'addKeysField'].forEach(id => add(id));
  for (const prefix of ['add', 'edit']) {
    ['SourceType', 'KeyMode', 'SourceURL', 'DrmSection', 'KeyModeDesc', 'FetchHeaders', 'LicenseHeaders']
      .forEach(name => add(`${prefix}${name}`));
    ['PlayReadyHint', 'WidevineHint'].forEach(name => add(`${prefix}${name}`, { hidden: true }));
    // The history select with the three explicit options the template has
    // (the fallback option is the page's to add), and the block of limit
    // inputs that only history limited shows.
    const select = add(`${prefix}History`, { prepend(o) { o.parent = select; select.children.unshift(o); } });
    for (const [value, textContent] of [['all', '全部保留'], ['limited', '有上限'], ['window', '只保留滑動視窗']]) {
      select.appendChild(Object.assign(fakeEl('option'), { value, textContent }));
    }
    Object.defineProperty(select, 'options', { get: () => select.children });
    const limits = [nodes.get(`${prefix}Form`).elements.history_max_age, nodes.get(`${prefix}Form`).elements.history_max_bytes];
    add(`${prefix}HistoryLimits`, { hidden: true, querySelectorAll: () => limits });
  }
  const fragment = { querySelectorAll: () => [], querySelector: () => ({ hidden: true, remove() {} }) };
  add('channelFieldsTpl', { content: { cloneNode: () => fragment } });
  // A header row, as loadHeaders stamps it. The fake lists no rows back, so a
  // header the body carries came from the stored config, not from the form.
  const row = () => {
    const r = fakeEl(), parts = { '.hdr-name': fakeEl('input'), '.hdr-value': fakeEl('input'), '.btn-remove': fakeEl('button') };
    r.querySelector = sel => parts[sel] || null;
    return r;
  };
  add('headerRowTpl', { content: { cloneNode: () => ({ querySelector: () => row() }) } });
  const document = Object.assign(Object.create(page.document), { getElementById: id => nodes.get(id) || null, createElement: fakeEl });
  const cards = domHarness('cards.js', { document, imports: cardsImports });
  // The api's answer is given by the type the names file gives the call, and
  // the body the UI sends is held to the call's request type.
  const request = (call, bodyAt) => (...args) => {
    const d = deferred();
    calls.push({ ...d, args });
    // addKeys is given the keys; api.js builds its body, which no test sees.
    if (bodyAt !== undefined) bodyOf(call.request, args[bodyAt]);
    return answerOf(d.promise, call.response);
  };
  const ctx = domHarness('forms.js', {
    document,
    FormData: FormData || class { entries() { return [['title', 'draft']]; } },
    imports: {
      './api.js': { createChannel: request(CREATE, 0), updateChannel: request(UPDATE, 1), addKeys: request(KEYS) },
      './cards.js': { configFor: () => named('PublicConfig', config), restartFieldsFor: () => restartFields, historyFor: () => (historyNow && named('HistoryStatus', historyNow)), modeFor: () => modeNow, isStopped: () => stoppedNow, fillError: cards.fillError },
      './channel-form.mjs': channelForm,
      './dialog.js': { confirmAction: async () => true },
      './format.mjs': fmt,
      './overlay.js': page.overlayNs,
    },
  });
  // A test may replace configFor; what it answers is a PublicConfig too.
  let configFor = ctx.configFor;
  Object.defineProperty(ctx, 'configFor', { get: () => id => named('PublicConfig', configFor(id)), set: fn => { configFor = fn; }, configurable: true });
  ctx.configure({ message: (...args) => messages.push(args), changed() {} });
  ctx.initForms();
  return { ctx, page, node: id => nodes.get(id), setHistory: v => { historyNow = v; }, setMode: v => { modeNow = v; }, setStopped: v => { stoppedNow = v; }, calls, messages, submit: id => nodes.get(id).listeners.submit({ preventDefault() {} }) };
}

test('busy while in flight', async () => {
  const session = new channelForm.FormSession();
  session.open();
  const d = deferred();
  const first = session.submit(() => d.promise);
  assert.equal(session.busy, true);
  let ran = false;
  assert.deepEqual(await session.submit(() => { ran = true; }), { status: 'busy' });
  assert.equal(ran, false, 'a submit while one is in flight runs nothing');
  d.resolve('saved');
  assert.deepEqual(await first, { status: 'ok', value: 'saved', current: true });
  assert.equal(session.busy, false);
  const failure = new Error('offline');
  assert.deepEqual(await session.submit(() => Promise.reject(failure)), { status: 'error', error: failure, current: true });
  assert.equal(session.busy, false, 'a failure frees the session too');
});

test('current is false after close/open', async () => {
  const reopenings = { close: s => s.close(), 'close, open': s => { s.close(); s.open(); }, open: s => s.open() };
  for (const [name, reopen] of Object.entries(reopenings)) {
    for (const settle of ['resolve', 'reject']) {
      const session = new channelForm.FormSession();
      session.open();
      const d = deferred();
      const pending = session.submit(() => d.promise);
      reopen(session);
      d[settle](new Error('late'));
      assert.equal((await pending).current, false, `${name}, then ${settle}`);
    }
  }
});

test('add submission is single-flight and can retry after failure', async () => {
  const h = formsDom(); h.ctx.openAdd();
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
  const h = formsDom(); h.ctx.openEdit('a');
  const pending = h.submit('editForm');
  h.ctx.closeEdit(); h.ctx.openEdit(nextID);
  h.calls[0].resolve({ restarted: false }); await pending;
  assert.equal(h.node('editOverlay').classList.contains('open'), true);
  const next = h.submit('editForm');
  assert.equal(h.calls[1].args[0], nextID);
  h.calls[1].resolve({}); await next;
});

test('closing the add drawer keeps its draft; only a created channel empties the form', async () => {
  const h = formsDom(); h.ctx.openAdd();
  h.ctx.closeAdd();
  assert.equal(h.node('addOverlay').classList.contains('open'), false);
  assert.equal(h.node('addForm').resets, 0, 'closed: what was typed is still there');
  h.ctx.openAdd();
  assert.equal(h.node('addForm').resets, 0, 'and reopening does not clear it either');
  const pending = h.submit('addForm');
  h.calls[0].resolve({ id: 'created' }); await pending;
  assert.equal(h.node('addForm').resets, 1);
});

test('old create response does not reset or close a reopened add drawer', async () => {
  const h = formsDom(); h.ctx.openAdd();
  const pending = h.submit('addForm');
  h.ctx.closeAdd(); h.ctx.openAdd();
  h.calls[0].resolve({ id: 'created' }); await pending;
  assert.equal(h.node('addOverlay').classList.contains('open'), true);
  assert.equal(h.node('addForm').resets, 0);
});

// A poller on a clock and a fetch the test controls. fire(delay) runs the timer
// set for that delay and returns what it returns.
function pollerRig({ hidden = false } = {}) {
  const timers = new Map(), requests = [], gateway = [], outages = [], renders = [];
  const rig = { hidden, recovers: 0 };
  let next = 0;
  const clock = {
    setTimeout(fn, delay) { timers.set(++next, { fn, delay }); return next; },
    clearTimeout(id) { timers.delete(id); },
  };
  const poller = dashboard.createPoller({
    fetch(signal) {
      const d = deferred(); requests.push({ ...d, signal });
      signal.addEventListener('abort', () => d.reject(Object.assign(new Error('aborted'), { name: 'AbortError' })));
      return d.promise;
    },
    render: data => renders.push(data),
    onOutage: (kind, text) => outages.push([kind, text]),
    onRecover: () => { rig.recovers++; },
    onHealth: ok => gateway.push(ok),
    isHidden: () => rig.hidden,
    clock,
  });
  const delays = () => [...timers.values()].map(t => t.delay);
  const fire = delay => {
    const [id, t] = [...timers.entries()].find(([, x]) => x.delay === delay);
    timers.delete(id);
    return t.fn();
  };
  return Object.assign(rig, { poller, requests, gateway, outages, renders, delays, fire });
}
const polled = { channels: {}, exports: null };

test('hung poll times out, reports outage, and resumes after retry', async () => {
  const h = pollerRig();
  const pending = h.poller.start();
  assert.ok(h.delays().includes(10000), 'poll must have a deadline');
  h.fire(10000); await pending;
  assert.equal(h.requests[0].signal.aborted, true);
  assert.deepEqual(h.gateway, [false]);
  assert.deepEqual(h.outages, [['load-failed', '取得頻道狀態逾時']], 'the list says why, and the toast does not repeat it');
  assert.deepEqual(h.delays(), [5000]);
  const recovered = h.fire(5000);
  h.requests[1].resolve(polled); await recovered;
  assert.deepEqual(h.gateway, [false, true]);
  assert.deepEqual(h.delays(), [2000]);
  assert.deepEqual(h.renders, [polled]);
});

test('superseding a poll is silent and clears its deadline', async () => {
  const h = pollerRig();
  const old = h.poller.start();
  h.poller.now();
  const current = h.fire(0);
  await old;
  assert.equal(h.requests[0].signal.aborted, true);
  assert.deepEqual(h.gateway, []);
  h.requests[1].resolve(polled); await current;
  assert.deepEqual(h.gateway, [true]);
  assert.deepEqual(h.delays(), [2000]);
});

test('retryDelay is 5s, 10s, then 15s', () => {
  assert.deepEqual([1, 2, 3, 4, 10].map(dashboard.retryDelay), [5000, 10000, 15000, 15000, 15000]);
});

test('an outage is announced once and recovery once, with the backoff widening meanwhile', async () => {
  const h = pollerRig();
  const first = h.poller.start();
  h.requests[0].resolve(polled); await first;
  const failing = [];
  let wait = 2000;
  for (let i = 1; i <= 3; i++) {
    const next = h.fire(wait);
    h.requests[i].reject(new Error('HTTP 502')); await next;
    wait = h.delays()[0];
    failing.push(wait);
  }
  assert.deepEqual(failing, [5000, 10000, 15000]);
  assert.deepEqual(h.outages, [['toast', 'gateway 回應異常（HTTP 502），將持續重試…']], 'one notice for the whole outage');
  assert.equal(h.recovers, 0);
  const back = h.fire(15000);
  h.requests[4].resolve(polled); await back;
  assert.equal(h.recovers, 1);
  const again = h.fire(2000);
  h.requests[5].resolve(polled); await again;
  assert.equal(h.recovers, 1, 'an ordinary success is not a recovery');
  const down = h.fire(2000);
  h.requests[6].reject(new Error('HTTP 502')); await down;
  assert.equal(h.outages.length, 2, 'the next outage is announced again');
});

test('a hidden tab sends no request, and the next tick after it returns does', async () => {
  const h = pollerRig({ hidden: true });
  await h.poller.start();
  assert.equal(h.requests.length, 0);
  assert.deepEqual(h.delays(), [2000]);
  h.hidden = false;
  h.fire(2000);
  assert.equal(h.requests.length, 1);
});

test('stopping aborts the request in flight and schedules nothing more', async () => {
  const h = pollerRig();
  const pending = h.poller.start();
  h.poller.stop(); await pending;
  assert.equal(h.requests[0].signal.aborted, true);
  assert.deepEqual(h.delays(), []);
  assert.deepEqual(h.gateway, []);
});

// ── overlay.js ──────────────────────────────────────────────────────────────

// An overlay whose dismiss closes it, as every user's does, and counts the calls.
function dismissing(page, id, { safe = false, field = false } = {}) {
  const el = page.overlays[id] || page.overlay(id, { safe, field });
  const o = { el, dismissed: 0 };
  o.open = () => page.overlayNs.openOverlay(el, { dismiss: () => { o.dismissed++; page.overlayNs.closeOverlay(el); } });
  o.close = () => page.overlayNs.closeOverlay(el);
  return o;
}

test('an overlay takes focus on open: its safe choice, else its first field, else focus stays', () => {
  const page = overlayPage();
  const trigger = page.onPage('trigger');
  const set = () => { page.document.activeElement = trigger; };

  set(); const del = dismissing(page, 'deleteOverlay'); del.open();
  assert.equal(del.el.classList.contains('open'), true);
  assert.equal(page.document.activeElement, del.el.safe, 'the safe choice takes focus');
  del.close();

  set(); const add = dismissing(page, 'addOverlay'); add.open();
  assert.equal(page.document.activeElement, add.el.field, 'a form starts on its first field');
  add.close();

  const both = dismissing(page, 'both', { safe: true, field: true });
  set(); both.open();
  assert.equal(page.document.activeElement, both.el.safe, 'the safe choice wins over a field');
  both.close();

  set(); const none = dismissing(page, 'exportOverlay'); none.open();
  assert.equal(none.el.classList.contains('open'), true);
  assert.equal(page.document.activeElement, trigger, 'with nothing to focus, focus stays where it was');
});

test('closing the top overlay hands focus back to what had it, after the page is usable again, unless that left the page', () => {
  const page = overlayPage();
  const trigger = page.onPage('trigger');
  page.document.activeElement = trigger;
  const del = dismissing(page, 'deleteOverlay'); del.open();
  del.close();
  assert.equal(del.el.classList.contains('open'), false);
  assert.equal(page.document.activeElement, trigger, 'an inert page takes no focus, so inert must be cleared first');
  assert.deepEqual(page.log.filter(l => l.endsWith('blocked')), []);

  // A trigger that left the page (its card was deleted) is not focused.
  const gone = page.onPage('gone');
  page.document.activeElement = gone;
  del.open(); gone.isConnected = false;
  del.close();
  assert.equal(page.document.activeElement, del.el.safe, 'focus is not moved to a disconnected element');
  assert.equal(page.log.includes('gone: blocked'), false);
  assert.equal(page.log.filter(l => l === 'gone').length, 0);

  // Closing an overlay that is not open does nothing.
  page.document.activeElement = trigger;
  const before = page.log.length;
  del.close();
  assert.equal(page.log.length, before);
  assert.deepEqual(page.inertIds(), []);
});

test('closing an overlay that is not on top moves no focus, and the one on top gives back what it remembered', () => {
  const page = overlayPage();
  const trigger = page.onPage('trigger');
  page.document.activeElement = trigger;
  const edit = dismissing(page, 'editOverlay'); edit.open();
  const confirm = dismissing(page, 'confirmOverlay'); confirm.open();
  const before = page.log.length;
  edit.close();
  assert.equal(page.log.length, before, 'no focus moved');
  assert.equal(page.document.activeElement, confirm.el.safe);
  assert.deepEqual(page.openIds(), ['confirmOverlay']);
  assert.deepEqual(page.inertIds(), page.inertExcept('confirmOverlay'), 'the page stays behind the one still open');
  confirm.close();
  assert.equal(page.document.activeElement, edit.el.field, 'it remembered the field that had focus when it opened');
});

test('Escape dismisses the top overlay only, and does nothing when none is open', () => {
  const page = overlayPage();
  page.press('Escape');
  const add = dismissing(page, 'addOverlay'); add.open();
  const del = dismissing(page, 'deleteOverlay'); del.open();
  page.press('a'); page.press('Enter');
  assert.deepEqual([add.dismissed, del.dismissed], [0, 0], 'other keys do nothing');
  page.press('Escape');
  assert.deepEqual([add.dismissed, del.dismissed], [0, 1]);
  assert.deepEqual(page.openIds(), ['addOverlay']);
  page.press('Escape');
  assert.deepEqual([add.dismissed, del.dismissed], [1, 1]);
  page.press('Escape');
  assert.deepEqual([add.dismissed, del.dismissed], [1, 1]);
});

test('a click on the top overlay\'s backdrop dismisses it; one inside its drawer or on a lower backdrop does not', () => {
  const page = overlayPage();
  const add = dismissing(page, 'addOverlay'); add.open();
  const del = dismissing(page, 'deleteOverlay'); del.open();
  page.click(add.el);
  assert.equal(add.dismissed, 0, 'the backdrop of an overlay that is not on top');
  page.click(del.el.drawer);
  page.click(page.shell);
  assert.equal(del.dismissed, 0, 'a click inside the drawer is not outside it');
  page.click(del.el);
  assert.equal(del.dismissed, 1);
  assert.deepEqual(page.openIds(), ['addOverlay']);
  page.click(add.el);
  assert.equal(add.dismissed, 1);
  page.click(add.el);
  assert.equal(add.dismissed, 1, 'nothing is open any more');
});

test('while an overlay is open the page and every overlay below the top are inert, and the toast never is', () => {
  const page = overlayPage();
  assert.deepEqual(page.inertIds(), []);
  const add = dismissing(page, 'addOverlay'); add.open();
  assert.deepEqual(page.inertIds(), page.inertExcept('addOverlay'));
  const del = dismissing(page, 'deleteOverlay'); del.open();
  assert.deepEqual(page.inertIds(), page.inertExcept('deleteOverlay'));
  assert.equal(page.msg.inert, false, 'the toast stays usable over a drawer');
  del.close();
  assert.deepEqual(page.inertIds(), page.inertExcept('addOverlay'));
  add.close();
  assert.deepEqual(page.inertIds(), [], 'the last close makes the page usable again');
  assert.equal(page.msg.inert, false);
});

test('opening an overlay that is open changes nothing: its place, its remembered focus, its focus', () => {
  const page = overlayPage();
  const trigger = page.onPage('trigger');
  page.document.activeElement = trigger;
  const add = dismissing(page, 'addOverlay'); add.open();
  const del = dismissing(page, 'deleteOverlay'); del.open();
  const logged = page.log.length;
  add.open(); del.open();
  assert.equal(page.log.length, logged, 'no refocus');
  assert.equal(page.document.activeElement, del.el.safe);
  page.press('Escape');
  assert.deepEqual([add.dismissed, del.dismissed], [0, 1], 'the order did not change');
  add.close();
  assert.equal(page.document.activeElement, trigger, 'the remembered focus is still the first one');
});

test('markFilter presses the active pill only, and 異常 comes right after 全部', () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const markup = [...html.matchAll(/class="pill[^"]*" data-filter="(\w+)" aria-pressed="(\w+)"/g)];
  const names = markup.map(m => m[1]);
  // 異常 is second, so it is on screen on a phone, where the row scrolls sideways.
  assert.deepEqual(names, ['all', 'degraded', 'live', 'ingesting', 'vod', 'stopped']);
  // The page starts on 全部, and says so the way markFilter does.
  assert.deepEqual(markup.map(m => m[2]), ['true', 'false', 'false', 'false', 'false', 'false']);
  for (const active of names) {
    const pills = names.map(n => {
      const el = { attrs: {}, dataset: { filter: n } };
      el.setAttribute = (name, value) => { el.attrs[name] = value; };
      return el;
    });
    dashboard.markFilter(pills, active);
    assert.deepEqual(pills.map(p => p.attrs), names.map(n => ({ 'aria-pressed': n === active ? 'true' : 'false' })));
  }
});

test('the edit drawer warns of a restart only while a restart-forcing field differs', () => {
  const h = formsDom({ config: { title: '舊標題', source_url: 'https://a.example/x.mpd' }, restartFields: ['source_url'] });
  const note = h.node('editRestartNote'), form = h.node('editForm');
  h.ctx.openEdit('a');
  assert.equal(note.hidden, true, 'nothing changed yet');
  form.elements.title.value = '新標題';
  form.listeners.input();
  assert.equal(note.hidden, true, 'a title change restarts nothing');
  form.elements.source_url.value = 'https://b.example/x.mpd';
  form.listeners.input();
  assert.equal(note.hidden, false);
  assert.match(note.textContent, /^儲存後會重啟此頻道（.+ 已變更），播放會短暫中斷。$/);
  form.elements.source_url.value = 'https://a.example/x.mpd';
  form.listeners.change();
  assert.equal(note.hidden, true, 'put back, the save restarts nothing');
  form.elements.source_url.value = 'https://b.example/x.mpd';
  form.listeners.input();
  h.ctx.closeEdit();
  assert.equal(note.hidden, true, 'a closed drawer leaves no warning for the next channel');
});

test('the stylesheet has one rule each for a message box, the focus ring and a list placeholder, and takes heights and corners from tokens', () => {
  const dir = `${__dirname}/static/admin`;
  const css = fs.readFileSync(`${dir}/admin.css`, 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
  const rules = [...css.matchAll(/([^{}]+)\{([^{}]*)\}/g)].map(([, sel, body]) => [sel.trim().replace(/\s+/g, ' '), body]);

  // Every boxed message, on the page, in a dialog and on the login page, is
  // a .note in a tone the stylesheet colours.
  const users = ['static/admin/index.html', 'static/admin/js/dialog.js', '../httpapi/adminauth.go'];
  const tones = users.map(f => [...fs.readFileSync(`${__dirname}/${f}`, 'utf8').matchAll(/(?:class="|className = ')note ?([\w-]*)/g)].map(m => m[1]));
  tones.forEach((found, i) => assert.ok(found.length > 0, `${users[i]} shows a note`));
  assert.deepEqual([...new Set(tones.flat())].sort(), ['err', 'warn']);
  for (const tone of ['err', 'warn']) assert.equal(rules.filter(([sel]) => sel === `.note.${tone}`).length, 1);

  // One ring for whatever has the focus. Only the search box's own input
  // drops it, because the box around it draws the ring.
  const outlines = rules.filter(([, body]) => /(^|[;\s])outline:/.test(body)).map(([sel, body]) => [sel, body.match(/(?:^|[;\s])outline:\s*([^;]+)/)[1].trim()]);
  assert.deepEqual(outlines, [
    [':focus-visible, .search:focus-within, .segmented input:focus-visible + span', '2px solid var(--accent)'],
    ['.search input', 'none'],
  ]);

  // Controls take their height from a token; what still has a literal height
  // of a control's size is not a control.
  assert.match(css, /--h-sm: 28px;\s*--h-md: 32px;\s*--h-lg: 36px;\s*--h-touch: 44px;/);
  const literal = rules.flatMap(([sel, body]) => [...body.matchAll(/(?:^|[;\s])(?:min-)?height:\s*(\d+)px/g)]
    .filter(m => Number(m[1]) >= 24).map(m => `${sel} ${m[1]}`));
  assert.deepEqual(literal, ['.topbar 56', '.brand-mark 28']);

  // Corners come from the radius tokens; only a dot is rounded by a literal.
  const radii = rules.flatMap(([, body]) => [...body.matchAll(/border-radius:\s*([^;}]+)/g)].map(m => m[1].trim()));
  assert.ok(radii.length > 20);
  assert.deepEqual([...new Set(radii.filter(r => !/^var\(--radius-(sm|md|lg|pill)\)$/.test(r)))], ['50%']);

  // A disabled button does not light up under the pointer.
  assert.deepEqual(rules.filter(([, body]) => /filter:\s*brightness/.test(body)).map(([sel]) => sel), ['.btn:hover:not(:disabled)']);

  // What stands in for the cards is .empty, alone or as .empty.state, and
  // every class a script or the page gives one has its rule, written once.
  const sources = ['index.html', 'js/cards.js', 'js/main.js'].map(f => fs.readFileSync(`${dir}/${f}`, 'utf8')).join('\n');
  const placeholders = [...sources.matchAll(/(?:class="|className = ')(empty[^"']*)["']/g)].map(m => m[1]).sort();
  assert.deepEqual(placeholders, ['empty', 'empty filtered', 'empty state', 'empty state failed']);
  for (const sel of ['.empty', '.empty.state', '.empty.state p', '.empty.state.failed p']) {
    assert.equal(rules.filter(([s]) => s === sel).length, 1, `${sel} has one rule`);
  }
  assert.equal(rules.filter(([s]) => /empty-state/.test(s)).length, 0);
});

test('a card shows when it passes the chip and the search', () => {
  const { matchesFilter } = dashboard;
  const card = { mode: 'static_ingesting', degraded: false, search: 'sports 體育台' };
  assert.equal(matchesFilter(card, 'all', ''), true);
  assert.equal(matchesFilter(card, 'ingesting', ''), true);
  assert.equal(matchesFilter(card, 'live', ''), false);
  assert.equal(matchesFilter(card, 'degraded', ''), false);
  assert.equal(matchesFilter({ ...card, degraded: true }, 'degraded', ''), true);
  assert.equal(matchesFilter(card, 'all', 'sport'), true);
  assert.equal(matchesFilter(card, 'all', 'news'), false);
  assert.equal(matchesFilter(card, 'live', 'sport'), false, 'both must pass');
  assert.equal(matchesFilter({ ...card, search: undefined }, 'all', 'x'), false);
});

test('field visibility follows source type and key mode', () => {
  const show = (type, mode) => {
    const v = channelForm.fieldVisibility({ source_type: type, key_mode: mode });
    return { keys: v['keys-field'], drm: v['drm-section'], placeholder: channelForm.sourceURLPlaceholder(type) };
  };
  assert.deepEqual(show('dash', 'decrypt'), { keys: true, drm: true, placeholder: 'https://cdn.example.com/stream.mpd' });
  assert.equal(show('dash', 'passthrough').keys, false);
  const hls = show('hls', 'decrypt');
  assert.equal(hls.keys, false); assert.equal(hls.drm, false);
  assert.equal(hls.placeholder, 'https://cdn.example.com/master.m3u8');
  assert.equal(show('dash', 'passthrough').drm, true);
});

// What the add or edit form submits with every DRM field filled in and one
// licence header row, as the request body.
const licenceFields = ['enable_playready', 'playready_license_url', 'enable_widevine', 'widevine_license_url', 'forward_client_ip'];
function licenceBody(prefix, type) {
  return channelForm.channelBody({
    source_type: type, source_url: 'https://origin.example/x',
    playready_license_url: 'https://pr.example', widevine_license_url: 'https://wv.example',
    enable_playready: true, enable_widevine: true, forward_client_ip: true, history: 'limited', history_max_age: '168h', history_max_bytes: '500GiB',
    fetch_headers: [], license_headers: [{ name: 'X-Licence', value: 'secret' }],
  }, { keepEmptyHeaders: prefix === 'edit' });
}

test('an HLS source submits no licence fields or headers', () => {
  for (const prefix of ['add', 'edit']) {
    const hls = licenceBody(prefix, 'hls');
    for (const name of [...licenceFields, 'license_headers']) assert.equal(name in hls, false, `${prefix}: HLS sent ${name}`);
    const dash = licenceBody(prefix, 'dash');
    assert.equal(dash.playready_license_url, 'https://pr.example', `${prefix}: DASH after HLS lost its licence URL`);
    assert.deepEqual(dash.license_headers, [{ name: 'X-Licence', value: 'secret' }], `${prefix}: DASH after HLS lost its licence headers`);
  }
});

test('a DASH source submits every licence field and header', () => {
  for (const prefix of ['add', 'edit']) {
    const dash = licenceBody(prefix, 'dash');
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

// A new channel signals no DRM system unless the operator ticks it, and the
// request says so rather than leaving the switches to the server's default.
test('the DRM boxes start unticked, and an unticked box is sent as false', () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  for (const name of ['enable_playready', 'enable_widevine']) {
    const input = html.match(new RegExp(`<input[^>]*name="${name}"[^>]*>`));
    assert.ok(input, `index.html has no ${name} box`);
    assert.doesNotMatch(input[0], /\bchecked\b/, `${name} starts ticked`);
  }
  for (const prefix of ['add', 'edit']) {
    const body = channelForm.channelBody({ source_type: 'dash', source_url: 'https://origin.example/x',
      enable_playready: false, enable_widevine: false, forward_client_ip: false, fetch_headers: [], license_headers: [] },
    { keepEmptyHeaders: prefix === 'edit' });
    assert.deepEqual([body.enable_playready, body.enable_widevine], [false, false], `${prefix}: unticked boxes not sent as false`);
  }
});

// An edit replaces the channel's config. Where the DRM section does not apply
// (an HLS source) the form has no say in the switches, so an edit sends them
// as the channel has them: a save never changes them unless the operator did.
test('an edit of an HLS channel sends its stored DRM switches; a DASH edit sends the boxes', () => {
  const values = type => ({ source_type: type, source_url: 'https://origin.example/x', enable_playready: false,
    enable_widevine: true, fetch_headers: [], license_headers: [] });
  const switches = b => [b.enable_playready, b.enable_widevine];
  for (const stored of [{ enable_playready: true, enable_widevine: true }, { enable_playready: false, enable_widevine: false }]) {
    const hls = channelForm.channelBody(values('hls'), { keepEmptyHeaders: true, stored });
    assert.deepEqual(switches(hls), [stored.enable_playready, stored.enable_widevine]);
    const dash = channelForm.channelBody(values('dash'), { keepEmptyHeaders: true, stored });
    assert.deepEqual(switches(dash), [false, true], 'a DASH edit sends what the boxes say');
  }
  // A create has no stored channel: an HLS source sends neither (the default, off).
  const create = channelForm.channelBody(values('hls'), { keepEmptyHeaders: false });
  assert.equal('enable_playready' in create || 'enable_widevine' in create, false);
});

test('saving the edit form of an HLS channel sends the switches it was loaded with', async () => {
  const FormData = class { constructor(f) { this.f = f; } entries() { return Object.entries(this.f.elements).filter(([, e]) => !e.disabled && typeof e.value === 'string').map(([k, e]) => [k, e.value]); } };
  for (const on of [true, false]) {
    const h = formsDom({ FormData, config: { source_type: 'hls', key_mode: 'passthrough', source_url: 'https://origin.example/x.m3u8', enable_playready: on, enable_widevine: on } });
    h.ctx.openEdit('a');
    const saved = h.submit('editForm');
    const body = h.calls[0].args[1];
    assert.deepEqual([body.enable_playready, body.enable_widevine], [on, on]);
    h.calls[0].resolve({}); await saved;
  }
});

// The same goes for the rest of the DRM section: an HLS edit cannot see the
// licence URLs, headers or forward-client-IP box, so it sends them as stored
// rather than leaving them out, which would clear them.
const STORED_DRM = {
  enable_playready: true, enable_widevine: false,
  playready_license_url: 'https://pr.example/license', widevine_license_url: 'https://wv.example/license',
  license_headers: [{ name: 'X-Licence', value: 'secret' }], forward_client_ip: true,
};
const DRM_REST = ['playready_license_url', 'widevine_license_url', 'license_headers', 'forward_client_ip'];

test('an edit of an HLS channel sends its stored licence URLs, headers and forward_client_ip', () => {
  const values = type => ({ source_type: type, source_url: 'https://origin.example/x', fetch_headers: [], license_headers: [] });
  const hls = channelForm.channelBody(values('hls'), { keepEmptyHeaders: true, stored: STORED_DRM });
  assert.deepEqual(DRM_REST.map(k => hls[k]), DRM_REST.map(k => STORED_DRM[k]));
  // Nothing stored: nothing sent, and an empty list or URL is nothing.
  for (const stored of [{}, { playready_license_url: '', widevine_license_url: '', license_headers: [] }]) {
    const none = channelForm.channelBody(values('hls'), { keepEmptyHeaders: true, stored });
    for (const k of ['playready_license_url', 'widevine_license_url', 'license_headers']) assert.equal(k in none, false, `sent ${k}`);
    assert.equal('forward_client_ip' in none, false);
  }
  // A DASH edit sends what the form says, whatever is stored; an HLS create has no stored channel.
  const dash = channelForm.channelBody({ ...values('dash'), playready_license_url: 'https://new.example', forward_client_ip: false },
    { keepEmptyHeaders: true, stored: STORED_DRM });
  assert.deepEqual([dash.playready_license_url, dash.forward_client_ip, 'widevine_license_url' in dash, 'license_headers' in dash],
    ['https://new.example', false, false, true]);
  assert.deepEqual(dash.license_headers, []);
  const create = channelForm.channelBody(values('hls'), { keepEmptyHeaders: false });
  for (const k of DRM_REST) assert.equal(k in create, false, `an HLS create sent ${k}`);
});

test('saving the edit form of an HLS channel sends the licence settings it was loaded with', async () => {
  const FormData = class { constructor(f) { this.f = f; } entries() { return Object.entries(this.f.elements).filter(([, e]) => !e.disabled && typeof e.value === 'string').map(([k, e]) => [k, e.value]); } };
  const h = formsDom({ FormData, config: { source_type: 'hls', key_mode: 'passthrough', source_url: 'https://origin.example/x.m3u8', ...STORED_DRM } });
  h.ctx.openEdit('a');
  const saved = h.submit('editForm');
  const body = h.calls[0].args[1];
  assert.deepEqual(DRM_REST.map(k => body[k]), DRM_REST.map(k => STORED_DRM[k]));
  h.calls[0].resolve({}); await saved;
});

// A licence URL typed while its system's box is unticked is saved all the same,
// but the manifest then does not signal that system and the licence proxy
// refuses it. The form says so next to the field.
test('a licence URL typed while its system is unticked earns a hint; nothing else does', () => {
  const hints = v => channelForm.drmHints({ source_type: 'dash', enable_playready: false, enable_widevine: false,
    playready_license_url: '', widevine_license_url: '', ...v });
  const none = { 'playready-hint': false, 'widevine-hint': false };
  assert.deepEqual(hints({}), none);
  assert.deepEqual(hints({ playready_license_url: 'https://pr.example' }), { ...none, 'playready-hint': true });
  assert.deepEqual(hints({ widevine_license_url: 'https://wv.example' }), { ...none, 'widevine-hint': true });
  assert.deepEqual(hints({ playready_license_url: 'https://pr.example', widevine_license_url: 'https://wv.example' }),
    { 'playready-hint': true, 'widevine-hint': true });
  assert.deepEqual(hints({ playready_license_url: 'https://pr.example', enable_playready: true }), none, 'a ticked box needs no hint');
  assert.deepEqual(hints({ widevine_license_url: 'https://wv.example', enable_playready: true }), { ...none, 'widevine-hint': true },
    'each system has its own box');
  assert.deepEqual(hints({ playready_license_url: '  ', widevine_license_url: '' }), none, 'a blank URL is no URL');
  assert.deepEqual(hints({ source_type: 'hls', playready_license_url: 'https://pr.example', widevine_license_url: 'https://wv.example' }),
    none, 'an HLS source has no DRM section');
});

test('each licence URL has a hidden hint beside it in the shared fields', () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const fields = templateHTML(html, 'channelFieldsTpl');
  for (const [role, input, system] of [['playready-hint', 'playready_license_url', 'PlayReady'], ['widevine-hint', 'widevine_license_url', 'Widevine']]) {
    const field = fields.match(new RegExp(`<input name="${input}"[^>]*>\\s*<span class="hint" data-role="${role}" hidden>([^<]*)</span>\\s*</div>`));
    assert.ok(field, `${input} is followed by a hidden ${role} in its field`);
    assert.equal(field[1], `${system} 尚未啟用：manifest 不會標示它，授權請求也會被拒絕。勾選上方的 ${system} 即可啟用。`);
  }
});

for (const prefix of ['add', 'edit']) test(`the ${prefix} form shows the licence hint live, and not for an HLS source`, () => {
  const h = formsDom({ config: { source_type: 'dash', key_mode: 'passthrough', source_url: 'https://o.example/x.mpd' } });
  if (prefix === 'add') h.ctx.openAdd(); else h.ctx.openEdit('a');
  const form = h.node(`${prefix}Form`), el = form.elements;
  const shown = () => ['PlayReady', 'Widevine'].map(n => !h.node(`${prefix}${n}Hint`).hidden);
  const touch = type => form.dispatch(type, {});
  assert.deepEqual(shown(), [false, false], 'nothing typed');
  el.widevine_license_url.value = 'https://wv.example'; touch('input');
  assert.deepEqual(shown(), [false, true], 'typed with the box unticked');
  el.enable_widevine.checked = true; touch('change');
  assert.deepEqual(shown(), [false, false], 'ticking the box hides it');
  el.enable_widevine.checked = false; touch('change');
  assert.deepEqual(shown(), [false, true], 'unticking brings it back');
  el.playready_license_url.value = 'https://pr.example'; touch('input');
  assert.deepEqual(shown(), [true, true]);
  el.widevine_license_url.value = ''; touch('input');
  assert.deepEqual(shown(), [true, false], 'clearing the URL hides it');
  el.source_type.value = 'hls'; h.node(`${prefix}SourceType`).dispatch('change', {});
  assert.deepEqual(shown(), [false, false], 'an HLS source has no DRM section');
  el.source_type.value = 'dash'; h.node(`${prefix}SourceType`).dispatch('change', {});
  assert.deepEqual(shown(), [true, false], 'and DASH has it again');
});

test('the licence hint is right when a form opens: an edit on a stored channel, an add drawer with a draft', () => {
  const stored = (type, on) => formsDom({ config: { source_type: type, key_mode: 'passthrough', source_url: 'https://o.example/x',
    playready_license_url: 'https://pr.example', widevine_license_url: 'https://wv.example', enable_playready: on, enable_widevine: false } });
  const shown = h => ['PlayReady', 'Widevine'].map(name => !h.node(`edit${name}Hint`).hidden);
  const open = (type, on) => { const h = stored(type, on); h.ctx.openEdit('a'); return shown(h); };
  assert.deepEqual(open('dash', false), [true, true], 'DASH, both URLs, both boxes off');
  assert.deepEqual(open('dash', true), [false, true], 'PlayReady ticked');
  assert.deepEqual(open('hls', false), [false, false], 'an HLS channel keeps its URLs unseen and unhinted');
  const h = formsDom();
  h.ctx.openAdd();
  h.node('addForm').elements.widevine_license_url.value = 'https://wv.example'; h.node('addForm').dispatch('input', {});
  h.ctx.closeAdd(); h.ctx.openAdd();
  assert.equal(h.node('addWidevineHint').hidden, false, 'the kept draft still shows it');
});

test('a licence URL with its box unticked is still saved as typed', async () => {
  const FormData = class { constructor(f) { this.f = f; } entries() { return Object.entries(this.f.elements).filter(([, e]) => !e.disabled && typeof e.value === 'string').map(([k, e]) => [k, e.value]); } };
  const h = formsDom({ FormData });
  h.ctx.openAdd();
  const el = h.node('addForm').elements;
  el.source_url.value = 'https://o.example/x.mpd'; el.widevine_license_url.value = 'https://wv.example'; h.node('addForm').dispatch('input', {});
  assert.equal(h.node('addWidevineHint').hidden, false);
  const saved = h.submit('addForm');
  const body = h.calls[0].args[0];
  assert.deepEqual([body.widevine_license_url, body.enable_widevine], ['https://wv.example', false]);
  h.calls[0].resolve({ id: 'c' }); await saved;
});

test('create form sends content keys as a list, only for dash decrypt', () => {
  const submit = (type, mode, text) => channelForm.channelBody(
    { source_type: type, key_mode: mode, content_keys: text, fetch_headers: [], license_headers: [] },
    { keepEmptyHeaders: false });
  assert.deepEqual(submit('dash', 'decrypt', ' k1:v1 \n\n k2:v2\n').content_keys, ['k1:v1', 'k2:v2']);
  assert.equal('content_keys' in submit('dash', 'decrypt', ''), false);
  assert.equal('content_keys' in submit('dash', 'passthrough', 'k1:v1'), false);
  assert.equal('content_keys' in submit('hls', 'decrypt', 'k1:v1'), false);
});

test('add-keys form posts the lines and shows the server error on the card', async () => {
  const h = formsDom();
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
  h.calls[0].reject(Object.assign(new Error('content key already exists: KID 00'), { code: 'key_exists', field: 'content_keys', item: 1 })); await first;
  assert.equal(box.hidden, false);
  assert.equal(box.textContent, '補 key 失敗：第 1 組 key 的 KID 已經有 key，已存在的 KID 不能更改。', 'the server error, in words');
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

test('decrypt warnings show on the card in every mode, and only while running', () => {
  let refs;
  const warnings = [
    { period: '', adaptation_set: '1', kind: 'missing_key', kids: ['2020'], message: 'no content key held for these KIDs' },
    { period: '', kind: 'key_unmatched', kids: ['3030'], message: 'no init segment of this channel uses these keys' },
  ];
  refs = view({ running: true, mode: 'live', decrypt_warnings: warnings });
  assert.equal(refs.decryptWarning.hidden, false);
  assert.match(refs.decryptWarning.text, /missing_key \(Period —, AdaptationSet 1\): no content key held for these KIDs \[2020\]/);
  assert.match(refs.decryptWarning.text, /key_unmatched: .*\[3030\]/);
  assert.equal(refs.vodWarning.hidden, true, 'decrypt warnings are not VOD warnings');

  refs = view({ running: true, mode: 'vod', decrypt_warnings: [warnings[0]] });
  assert.equal(refs.decryptWarning.hidden, false);
  assert.doesNotMatch(refs.decryptWarning.text, /key_unmatched/);

  refs = view({ running: true, mode: 'live' });
  assert.equal(refs.decryptWarning.hidden, true);
  refs = view({ running: false, decrypt_warnings: warnings });
  assert.equal(refs.decryptWarning.hidden, true);
});

// ── Export ──────────────────────────────────────────────────────────────────

// The inside of one <template id="..."> of index.html.
function templateHTML(html, id) {
  const m = html.match(new RegExp(`<template id="${id}">([\\s\\S]*?)</template>`));
  assert.ok(m, `index.html has no ${id}`);
  return m[1];
}

// The card, track row and export row templates as the page has them: cloning
// one yields a root element (found by the selector cards.js asks for) whose
// [data-f] descendants are fake elements named exactly as index.html names them.
function cardTemplates(html) {
  const tpl = (id, rootSel, tag) => {
    const names = [...templateHTML(html, id).matchAll(/data-f="([^"]+)"/g)].map(m => m[1]);
    return { content: { cloneNode() {
      const root = fakeEl(tag);
      const refs = names.map(f => Object.assign(fakeEl(), { dataset: { f } }));
      root.querySelectorAll = () => refs;
      return { querySelector: sel => (sel === rootSel ? root : null) };
    } } };
  };
  return {
    channelCardTpl: tpl('channelCardTpl', '.ch-card', 'article'),
    trackRowTpl: tpl('trackRowTpl', 'tbody', 'tbody'),
    exportRowTpl: tpl('exportRowTpl', 'li', 'li'),
    leftoverRowTpl: tpl('leftoverRowTpl', 'li', 'li'),
  };
}

// exports.js on a fake document that holds the elements it looks up by id, with
// the real export-drawer.mjs, cards.js and format.mjs. The api and the confirm
// dialog are fakes the test answers.
function exportsDom({ page = overlayPage() } = {}) {
  const nodes = new Map(), calls = [], messages = [];
  // The page's markup: an id index.html does not declare is an error, and the
  // row template's refs are the data-f names it declares.
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const declared = new Set([...html.matchAll(/\bid="([^"]+)"/g)].map(m => m[1]));
  const node = id => {
    if (!declared.has(id)) throw new Error(`index.html declares no element with id ${id}`);
    if (!nodes.has(id)) nodes.set(id, fakeEl());
    return nodes.get(id);
  };
  const request = name => (...args) => { const d = deferred(); calls.push({ name, args, ...d }); return d.promise; };
  Object.entries(cardTemplates(html)).forEach(([id, tpl]) => nodes.set(id, tpl));
  nodes.set('exportOverlay', page.overlays.exportOverlay);
  // The drawer opens on its close button, which index.html marks with
  // data-autofocus, and not on a control of the form: Enter on the 影像
  // select submits the form, so a second Enter after the one that opened the
  // drawer would start an Export.
  const exportMarkup = html.slice(html.indexOf('id="exportOverlay"'), html.indexOf('</form>', html.indexOf('id="exportForm"')));
  assert.deepEqual([...exportMarkup.matchAll(/<(\w+)\b[^>]*\bdata-autofocus/g)].map(m => m[0].replace(/\s+/g, ' ')),
    ['<button type="button" class="btn btn-icon" data-action="close-export" title="關閉" aria-label="關閉" data-autofocus']);
  assert.ok(exportMarkup.indexOf('data-autofocus') < exportMarkup.indexOf('id="exportForm"'), 'the focused control is outside the form');
  const closeButton = page.focusable(fakeEl('button'), 'exportClose', page.overlays.exportOverlay);
  page.overlays.exportOverlay.safe = closeButton;
  const document = Object.assign(Object.create(page.document), { getElementById: node, createElement: fakeEl });
  const api = {
    preflightExport: request('preflight'), startExport: request('start'),
    cancelExport: request('cancel'), deleteExport: request('delete'),
    exportFileURL: id => `/admin/api/exports/${id}/file`,
  };
  const cards = domHarness('cards.js', { document, imports: cardsImports });
  const list = fakeEl(); // #channelList
  const dialog = { confirmAction: o => dialog.answer(o), answer: async () => true };
  const ctx = domHarness('exports.js', {
    document,
    imports: {
      './api.js': api,
      './cards.js': { configFor: id => named('PublicConfig', { title: `<b>${id}</b>` }), renderExportRows: cards.renderExportRows, fillError: cards.fillError },
      './dialog.js': dialog,
      './export-drawer.mjs': exportDrawer,
      './format.mjs': fmt,
      './overlay.js': page.overlayNs,
    },
  });
  ctx.configure({ message: (...a) => messages.push(a), changed() {} });
  ctx.initExports();
  const change = () => node('exportForm').listeners.change();
  return { ctx, page, cards, list, node, calls, messages, change, dialog, closeButton,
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

test('a subtitle option (kind text) is listed in neither the video selector nor the audio list', async () => {
  const h = exportsDom();
  h.ctx.openExport('ch');
  const sub = rep('s1', 'text', { format: 'text', selectable: false, problem: { code: 'unsupported_codec' } });
  h.calls[0].resolve(answer({ options: [...answer().options, sub] })); await h.calls[0].promise;
  await new Promise(r => setImmediate(r));
  const ids = list => list.children.map(c => c.value || (c.children && c.children[0] && c.children[0].value));
  assert.equal(h.node('exportVideo').children.length, 2);
  assert.ok(!ids(h.node('exportVideo')).includes('s1'));
  assert.deepEqual(h.node('exportAudio').children.map(r => r.children[0].value), ['a1']);
  assert.equal(h.node('exportSubmit').disabled, false, 'a subtitle option does not make the export ineligible');
});

test('the drawer starts from the default, writes Representation ids as text, and enables Start', async () => {
  const h = exportsDom();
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

test('the first answer sets the allow-holes box from the default, and later answers leave it to the form', async () => {
  const h = exportsDom();
  h.ctx.openExport('ch');
  h.calls[0].resolve(answer({ default: { video_rep: 'v2', audio_reps: [], allow_holes: true } })); await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportAllowHoles').checked, true);
  assert.equal(h.node('exportVideo').value, 'v2');
  h.node('exportAllowHoles').checked = false; h.change();
  h.calls[1].resolve(answer({ default: { allow_holes: true } })); await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportAllowHoles').checked, false, 'only the first answer is the default');
});

test('a muxed video says it carries audio, and the drawer lists what the file will hold, as text', async () => {
  const h = exportsDom();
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

// The drawer state machine on a form the test edits: rig.selection is what the
// form describes, states every render the drawer asked for.
const tick = () => new Promise(r => setImmediate(r));
function drawerRig() {
  const calls = [], states = [], notices = [], changes = [];
  const request = name => (...args) => { const d = deferred(); calls.push({ name, args, ...d }); return d.promise; };
  const rig = { selection: { video_rep: 'v<img src=x>', audio_reps: ['a1'], period_id: '', allow_holes: false } };
  const drawer = exportDrawer.createExportDrawer({
    api: { preflight: request('preflight'), start: request('start') },
    readSelection: () => rig.selection,
    render: state => states.push(state),
    notify: (...args) => notices.push(args),
    changed: () => changes.push(1),
  });
  return Object.assign(rig, { drawer, calls, states, notices, changes, last: () => states[states.length - 1] });
}

test('preflight is single-flight: changes made meanwhile cost one more request, with the latest form', async () => {
  const h = drawerRig();
  h.drawer.open('ch');
  h.calls[0].resolve(answer()); await tick();
  h.drawer.formChanged();
  assert.equal(h.calls.length, 2);
  assert.equal(h.last().canSubmit, false, 'no Start while the answer is out');
  h.selection = { ...h.selection, video_rep: 'v2' }; h.drawer.formChanged(); h.drawer.formChanged();
  assert.equal(h.calls.length, 2, 'no request piles up');
  h.calls[1].resolve(answer({ reasons: [{ code: 'holes' }], eligible: false })); await tick();
  assert.equal(h.calls.length, 3);
  assert.equal(plain(h.calls[2].args[1]).video_rep, 'v2');
  assert.deepEqual(h.last().answer.reasons, [], 'the answer to a form that no longer exists is not drawn');
  h.calls[2].resolve(answer({ reasons: [{ code: 'codec_params_differ', detail: 'x', rep_id: 'v2' }], eligible: false }));
  await tick();
  assert.match(fmt.reasonText(h.last().answer.reasons[0]), /編碼參數不同.*Representation v2；x/);
  assert.equal(h.last().canSubmit, false);
});

test('an answer for a closed drawer is dropped', async () => {
  const h = drawerRig();
  h.drawer.open('ch'); h.drawer.close();
  const drawn = h.states.length;
  h.calls[0].resolve(answer()); await tick();
  assert.equal(h.states.length, drawn, 'nothing is drawn after the drawer closed');
  assert.equal(h.last().answer, null);
  assert.equal(h.last().open, false);
});

test('an answer for a drawer that was reopened for another channel is dropped', async () => {
  const h = drawerRig();
  h.drawer.open('a');
  h.drawer.open('b');
  assert.deepEqual(h.calls.map(c => c.args[0]), ['a', 'b']);
  h.calls[0].resolve(answer()); await tick();
  assert.equal(h.last().answer, null, 'the answer about a does not land on b');
  assert.equal(h.last().checking, true, 'b is still waiting for its own');
  h.calls[1].resolve(answer({ options: [rep('b1', 'video')], default: { video_rep: 'b1' } })); await tick();
  assert.equal(h.last().answer.options[0].rep_id, 'b1');
});

test('the first preflight sends nothing, and an answer decides how the controls are built', async () => {
  const h = drawerRig();
  h.drawer.open('ch');
  assert.deepEqual(plain(h.calls[0].args), ['ch', {}], 'the server picks its default selection');
  assert.equal(h.last().loading, true);
  h.calls[0].resolve(answer()); await tick();
  const first = h.states.filter(s => s.build);
  assert.equal(first.length, 1, 'the controls are built once for the first answer');
  assert.equal(first[0].build.initial, true);
  assert.equal(first[0].build.selection.video_rep, 'v<img src=x>', 'from the default selection');
  assert.equal(h.last().build, null);

  h.drawer.formChanged();
  assert.deepEqual(plain(h.calls[1].args[1]), plain(h.selection), 'later requests carry the form');
  h.calls[1].resolve(answer()); await tick();
  assert.equal(h.states.filter(s => s.build).length, 1, 'the same options leave the controls alone');
  h.drawer.formChanged();
  h.selection = { ...h.selection, video_rep: 'v2' };
  h.calls[2].resolve(answer({ options: [rep('v2', 'video'), rep('a1', 'audio')] })); await tick();
  const rebuilt = h.states.filter(s => s.build);
  assert.equal(rebuilt.length, 2, 'other options rebuild them');
  assert.deepEqual(plain(rebuilt[1].build), { selection: plain(h.selection), initial: false }, 'keeping what the form says');
});

test('Start needs a go, a video, and no request in flight', async () => {
  const h = drawerRig();
  h.drawer.open('ch');
  assert.equal(h.last().canSubmit, false);
  h.calls[0].resolve(answer({ eligible: false })); await tick();
  assert.equal(h.last().canSubmit, false, 'the answer says no');
  h.drawer.submit();
  assert.equal(h.calls.length, 1, 'and a submit without a go sends nothing');
  h.drawer.formChanged();
  h.calls[1].resolve(answer()); await tick();
  assert.equal(h.last().canSubmit, true);
  h.selection = { ...h.selection, video_rep: '' };
  h.drawer.formChanged();
  h.calls[2].resolve(answer()); await tick();
  assert.equal(h.last().canSubmit, false, 'no video chosen');
});

test('a refused start says why in the drawer, and the re-check that follows keeps it', async () => {
  const h = drawerRig();
  h.drawer.open('ch');
  h.calls[0].resolve(answer()); await tick();
  h.drawer.submit();
  assert.equal(h.last().submitting, true);
  assert.equal(h.last().canSubmit, false);
  h.calls[1].reject(Object.assign(new Error('export refused: not enough free space'), { status: 507 })); await tick();
  assert.deepEqual(plain(h.last().error), { text: '磁碟空間不足，無法開始匯出。', source: 'start', detail: '' });
  assert.equal(h.last().open, true);
  assert.equal(h.calls[2].name, 'preflight');
  assert.equal(h.last().canSubmit, false);
  assert.equal(h.notices.length, 0, 'nothing goes to the toast behind the drawer');

  // The re-check succeeds. It used to clear every error, so the refusal
  // vanished before anyone read it.
  h.calls[2].resolve(answer()); await tick();
  assert.equal(h.last().error.text, '磁碟空間不足，無法開始匯出。', 'the re-check does not wipe the refusal');

  // The next attempt starts clean.
  h.drawer.submit();
  assert.equal(h.last().error, null);
});

test('a refused start that lands after the drawer closed goes to the toast', async () => {
  const h = drawerRig();
  h.drawer.open('ch');
  h.calls[0].resolve(answer()); await tick();
  h.drawer.submit();
  h.drawer.close();
  h.calls[1].reject(Object.assign(new Error('export refused: the selection changed'), { status: 409 })); await tick();
  assert.deepEqual(plain(h.notices), [['無法開始匯出：可以匯出的內容已經改變，請看重新檢查的結果。', 'err', { detail: '' }]]);
  assert.equal(h.calls.length, 2, 'and no re-check is sent for a drawer nobody sees');
  assert.equal(h.last().error, null);
});

test('a failed preflight shows its error, and the next answer clears it', async () => {
  const h = drawerRig();
  h.drawer.open('ch');
  h.calls[0].reject(new Error('boom')); await tick();
  assert.equal(h.last().error.source, 'preflight');
  assert.match(h.last().error.text, /^無法檢查可以匯出的內容/);
  assert.equal(h.last().checking, false);
  h.drawer.formChanged();
  h.calls[1].resolve(answer()); await tick();
  assert.equal(h.last().error, null);
});

test('holes offer 仍要匯出 only when overridable, and the box stays once ticked', async () => {
  const h = exportsDom();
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

  const ok = exportsDom();
  ok.ctx.openExport('ch');
  ok.calls[0].resolve(answer({ overridable: false })); await new Promise(r => setImmediate(r));
  assert.equal(ok.node('exportAllowHolesRow').hidden, true);
});

test('the drawer draws its state: overlay, loading, error and Start', async () => {
  const h = exportsDom();
  h.ctx.openExport('ch');
  assert.equal(h.node('exportOverlay').classList.contains('open'), true);
  assert.equal(h.node('exportLoading').hidden, false);
  h.calls[0].reject(new Error('boom')); await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportError').hidden, false);
  assert.match(h.node('exportError').textContent, /^無法檢查可以匯出的內容/);
  assert.equal(h.node('exportLoading').hidden, true);
  assert.equal(h.node('exportSubmit').disabled, true);

  h.change();
  h.calls[1].resolve(answer()); await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportError').hidden, true, 'an answer clears a preflight error');
  assert.equal(h.node('exportSubmit').disabled, false);

  h.submit();
  h.calls[2].reject(Object.assign(new Error('export refused: not enough free space'), { status: 507 })); await new Promise(r => setImmediate(r));
  assert.equal(h.node('exportError').textContent, '磁碟空間不足，無法開始匯出。');
  assert.equal(h.node('exportError').hidden, false);
  assert.equal(h.node('exportOverlay').classList.contains('open'), true);
  assert.equal(h.messages.length, 0, 'nothing goes to the toast behind the drawer');
  h.page.click(h.node('exportOverlay'));
  assert.equal(h.node('exportOverlay').classList.contains('open'), false, 'a click on the backdrop closes it');
});

const job = (id, state, extra = {}) => ({ id, channel_id: 'ch', state, filename: `<img src=x ${id}>.mp4`, estimated_bytes: 5000,
  size_bytes: 4096, created_at: '2026-11-01T10:00:00Z', ...extra });

// A channel the card list can draw: a running VOD channel offering Export.
const vodChannel = (extra = {}) => ({ config: { title: 'T' }, status: { running: true, mode: 'vod', actions: ['export'], ...extra } });

test('Export lists: per-card rows, orphan list, buttons by state, all text', async () => {
  const h = exportsDom();
  const data = { ch: vodChannel() };
  const draw = exports => {
    h.cards.renderCards(h.list, plain(data), exports && plain(exports));
    h.ctx.renderExports(exports && plain(exports), data);
  };
  const jobs = [
    job('e3', 'running', { progress: { done_bytes: 1024, total_bytes: 4096 } }),
    job('e2', 'failed', { error: { code: 'disk_full', detail: '<script>' } }),
    job('e1', 'completed'),
    job('o1', 'completed', { channel_id: 'gone' }),
  ];
  draw(jobs);
  const card = h.list.children.find(c => c.dataset.channelId === 'ch');
  const ref = name => card.querySelectorAll().find(r => r.dataset.f === name);
  const box = ref('exportsBox'), summary = ref('exportsSummary'), ul = ref('exportsList');
  let asked = null;
  h.dialog.answer = async o => { asked = o; return false; };
  await h.ctx.deleteExport('e1');
  assert.match(asked.body.join(''), /<img src=x e1>\.mp4/, 'a delete button finds its Export by id');
  assert.equal(box.hidden, false);
  assert.equal(summary.textContent, '匯出檔案（3）');
  const rows = ul.children.map(li => Object.fromEntries(li.querySelectorAll().map(r => [r.dataset.f, r])));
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
  // Only the page-level list names the channel: a card's rows are already in it.
  const channelOf = li => li.querySelectorAll().find(r => r.dataset.f === 'channel');
  assert.equal(channelOf(h.node('orphanExportList').children[0]).hidden, false);
  assert.equal(rows[0].channel.hidden, true);

  // The running one finishes, one row goes, and the same <li> is reused.
  const li = ul.children[0];
  draw([job('e3', 'completed', { size_bytes: 8192 }), job('e1', 'completed')]);
  assert.equal(ul.children.length, 2);
  assert.equal(ul.children[0], li);
  assert.equal(h.node('orphanExports').hidden, true);

  draw(null);
  assert.equal(ul.children.length, 2, 'a failed fetch changes nothing');
  draw([]);
  assert.equal(box.hidden, true);
});

test('renderCards draws a card on the real templates, Exports rows included', () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const nodes = cardTemplates(html);
  const document = { getElementById: id => nodes[id] || null, createElement: fakeEl };
  const cards = domHarness('cards.js', { document, imports: cardsImports });
  const list = fakeEl();
  const track = { period_id: '0', as_id: '1', rep_id: 'v1', media_type: 'video', published: 5, committed: 4, expired: 1, max_seg_no: 9 };
  const data = {
    vod: vodChannel({ tracks: [track] }),
    live: { config: { title: 'L' }, status: { running: true, mode: 'live' } },
  };
  const exports = [job('e2', 'running', { channel_id: 'vod' }), job('e1', 'completed', { channel_id: 'vod' })];
  const draw = e => cards.renderCards(list, plain(data), e && plain(e));
  const cardOf = id => list.children.find(c => c.dataset.channelId === id);
  const refOf = (id, name) => cardOf(id).querySelectorAll().find(r => r.dataset.f === name);
  const names = id => refOf(id, 'exportsList').children.map(li => li.querySelectorAll().find(r => r.dataset.f === 'name').textContent);

  // 1. Each card shows its own Exports, and its root carries what cardView says.
  draw(exports);
  assert.equal(refOf('vod', 'exportsBox').hidden, false);
  assert.equal(refOf('vod', 'exportsSummary').textContent, '匯出檔案（2）');
  assert.deepEqual(names('vod'), ['<img src=x e2>.mp4', '<img src=x e1>.mp4']);
  for (const li of refOf('vod', 'exportsList').children) {
    assert.equal(li.querySelectorAll().find(r => r.dataset.f === 'channel').hidden, true, 'a card row does not name its channel');
  }
  assert.equal(refOf('vod', 'tracksTable').children.length, 1);
  assert.equal(refOf('live', 'exportsBox').hidden, true);
  assert.equal(refOf('live', 'exportsList').children.length, 0);
  for (const id of ['vod', 'live']) {
    const want = cardView(id, data[id].config, data[id].status).root;
    for (const k of ['group', 'mode', 'degraded', 'search']) {
      assert.equal(cardOf(id).dataset[k], want[k], `${id} dataset.${k}`);
    }
  }
  assert.equal(cardOf('vod').dataset.group, 'healthy');

  // 2. A failed fetch (null) leaves every list and box as it is.
  const rows = refOf('vod', 'exportsList').children.slice();
  draw(null);
  assert.deepEqual(refOf('vod', 'exportsList').children, rows);
  assert.equal(refOf('vod', 'exportsBox').hidden, false);
  assert.equal(refOf('vod', 'exportsSummary').textContent, '匯出檔案（2）');
  assert.equal(refOf('live', 'exportsBox').hidden, true);

  // 4. An Export finishing keeps its <li>.
  draw([job('e2', 'completed', { channel_id: 'vod' }), exports[1]]);
  assert.deepEqual(refOf('vod', 'exportsList').children, rows);

  // 3. An empty list hides the box and clears the rows.
  draw([]);
  assert.equal(refOf('vod', 'exportsBox').hidden, true);
  assert.equal(refOf('vod', 'exportsList').children.length, 0);
});

test('deleting an Export asks first and cancel/delete report the server message', async () => {
  const calls = [], messages = [];
  let asked = null, agree = false;
  const request = name => (...args) => { const d = deferred(); calls.push({ name, args, ...d }); return d.promise; };
  const actions = exportDrawer.exportActions({
    api: { cancel: request('cancel'), remove: request('delete') },
    confirm: async o => { asked = o; return agree; },
    notify: (...a) => messages.push(a),
    changed() {},
  });
  await actions.remove('e1', job('e1', 'completed'));
  assert.match(asked.body.join(''), /<img src=x e1>\.mp4/);
  assert.equal(asked.destructive, true, 'deleting a file is shown as destructive');
  assert.equal(calls.length, 0, 'declining sends nothing');
  agree = true;
  const del = actions.remove('e1', job('e1', 'completed'));
  await new Promise(r => setImmediate(r)); // the request follows the awaited answer
  calls[0].reject(new Error('export is still running')); await del;
  assert.deepEqual(plain(messages.pop()), ['無法刪除匯出檔。', 'err', { detail: 'export is still running' }],
    'what failed in Chinese; the untranslated server words go on their own line');
  const cancel = actions.cancel('e1');
  assert.equal(calls[1].name, 'cancel');
  calls[1].resolve({}); await cancel;
  assert.deepEqual(plain(messages.pop()), ['已要求取消匯出', 'ok']);
});

test('Exports are grouped by their channel, and a row shows only what its state allows', () => {
  const { groupExports, exportRowView } = exportDrawer;
  const list = [job('e3', 'running'), job('o1', 'completed', { channel_id: 'gone' }), job('e1', 'completed')];
  const { byChannel, orphans } = groupExports(list, { ch: {} });
  assert.deepEqual([...byChannel.keys()], ['ch']);
  assert.deepEqual(byChannel.get('ch').map(j => j.id), ['e3', 'e1']);
  assert.deepEqual(orphans.map(j => j.id), ['o1']);

  const running = exportRowView(job('e3', 'running', { progress: { done_bytes: 1024, total_bytes: 4096 } }), false).refs;
  assert.deepEqual([running.cancel.hidden, running.del.hidden, running.download.hidden], [false, true, true]);
  assert.equal(running.size.text, '1.0 KiB / 4.0 KiB');
  assert.equal(running.channel.hidden, true, 'inside its own card the row names no channel');
  assert.equal(running.state.cls, 'tag ingesting');
  const done = exportRowView(job('e1', 'completed'), true).refs;
  assert.deepEqual([done.cancel.hidden, done.del.hidden, done.download.hidden], [true, false, false]);
  assert.deepEqual([done.channel.hidden, done.channel.text], [false, 'ch']);
  assert.equal(done.size.text, '4.0 KiB');
  assert.equal(done.name.attrs.title, '<img src=x e1>.mp4');
  const failed = exportRowView(job('e2', 'failed', { error: { code: 'disk_full', detail: '<script>' } }), false).refs;
  assert.deepEqual([failed.error.hidden, failed.error.text], [false, '磁碟已滿：<script>']);
  assert.equal(failed.state.cls, 'tag failed');
  assert.equal(exportRowView(job('e4', 'queued'), false).refs.size.text, '預估最多 4.9 KiB');
  assert.equal(exportRowView(job('e4', 'queued'), false).refs.error.hidden, true);
});

test('the size line is marked over exactly when the server refuses for disk space', () => {
  const { sizeView } = exportDrawer;
  assert.equal(sizeView(null), null);
  const MiB = 1 << 20;
  // Under the free space, but short of the server's margin: refused, so marked.
  const short = sizeView({ estimated_bytes: 100 * MiB, free_bytes: 120 * MiB,
    reasons: [{ code: 'disk_insufficient', detail: 'x' }] });
  assert.equal(short.over, true);
  assert.equal(short.text, '預估最多 100 MiB · 可用空間 120 MiB');
  // Over the free space but not refused for it (no such reason): not marked.
  assert.equal(sizeView({ estimated_bytes: 200 * MiB, free_bytes: 120 * MiB, reasons: [] }).over, false);
  assert.equal(sizeView({ estimated_bytes: MiB, free_bytes: 0 }).text, '預估最多 1.0 MiB · 可用空間未知');
});

test('the card shows Export only for a running VOD channel, and its progress as text', () => {
  const exports = refs => !refs.primaryBtn.hidden && refs.primaryBtn.attrs['data-action'] === 'export';
  assert.equal(exports(view({ running: true, mode: 'vod', actions: ['export'] })), true);
  assert.equal(exports(view({ running: true, mode: 'live', actions: ['restart'] })), false);
  assert.equal(exports(view({ running: false, mode: 'vod', actions: ['restart'] })), false);
  assert.equal(view({ running: true, mode: 'vod', actions: ['export'] }).exportBox.hidden, true);

  const running = view({ running: true, mode: 'vod', export: { state: 'running', progress: { done_bytes: 25, total_bytes: 100 } } });
  assert.equal(running.exportBox.hidden, false);
  assert.equal(running.exportLine.text, '匯出中 25% · 25 B / 100 B');
  assert.equal(running.exportBar.hidden, false);
  assert.equal(running.exportBar.attrs.value, '25');
  const queued = view({ running: true, mode: 'vod', export: { state: 'queued' } });
  assert.equal(queued.exportLine.text, '匯出排隊中');
  assert.equal(queued.exportBar.hidden, true);
  const failed = view({ running: true, mode: 'vod', export: { state: 'failed', error: { code: 'x', detail: '<img src=x>' } } });
  assert.equal(failed.exportLine.text, '匯出失敗：未知錯誤（x）：<img src=x>');
  assert.equal(view({ running: true, mode: 'vod', export: { state: 'completed', size_bytes: 2048 } }).exportLine.text, '匯出完成 · 2.0 KiB');
});

test("a card's tag names its state in the filter pills' words", () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const pill = name => html.match(new RegExp(`data-filter="${name}"[^>]*>([^<]+?) <span`))[1];
  const tag = status => view(status).modeBadge.text;
  const err = { source_error: { stage: 's', message: 'm' } };
  assert.equal(tag({ running: true, mode: 'live' }), pill('live'));
  assert.equal(tag({ running: true, mode: 'static_ingesting' }), pill('ingesting'));
  assert.equal(tag({ running: true, mode: 'vod' }), pill('vod'));
  assert.equal(tag({ running: true, mode: 'live', progress: err }), pill('degraded'));
  assert.equal(tag({ running: false, stopped: true }), pill('stopped'));
  // A channel that is not running and was not stopped failed to start: it
  // sits under the same pill and says so.
  assert.equal(tag({ running: false, stopped: false }), '未執行');
  // Two states have no pill of their own.
  assert.equal(tag({ running: true, mode: 'transitioning' }), '轉 VOD 中');
  assert.equal(tag({ running: true, mode: 'vod_failed' }), 'VOD 失敗');
});

test('a source URL splits into a part that may be cut short and the file name that may not', () => {
  const cases = [
    ['https://cdn.example.com/live/news-hd/manifest.mpd', 'cdn.example.com/live/news-hd', '/manifest.mpd'],
    ['http://10.0.0.5:8080/master.m3u8', '10.0.0.5:8080', '/master.m3u8'],
    // The query is not shown, and a slash inside it is not a path separator.
    ['https://a.example/x/y.mpd?token=abc/def#t', 'a.example/x', '/y.mpd'],
    ['https://a.example?x=1/2', 'a.example', ''],
    ['https://a.example/dir/', 'a.example/dir/', ''],
    ['https://a.example', 'a.example', ''],
    ['not a url', 'not a url', ''],
    ['', '', ''],
  ];
  for (const [url, head, tail] of cases) assert.deepEqual(fmt.splitURL(url), { head, tail }, url);
});

test('the card shows the source without its scheme and keeps the whole URL as its tooltip', () => {
  const url = 'https://cdn.example.com/live/a.mpd?t=1';
  const refs = cardView('c', { source_url: url }, { running: true, mode: 'live' }).refs;
  assert.equal(refs.urlHead.text, 'cdn.example.com/live');
  assert.equal(refs.urlTail.text, '/a.mpd');
  assert.equal(refs.url.attrs.title, url);
  const none = cardView('c', {}, { running: true, mode: 'live' }).refs;
  assert.deepEqual([none.urlHead.text, none.urlTail.text, none.url.attrs.title], ['', '', '']);
});

test('each state shows at most one headline action, solid only for a remedy, and keeps every other action in the menu', () => {
  const progress = { segments_stored: 1 };
  const err = { stage: 's', message: 'm' };
  // What the server offers in each state (channel/actions.go), written out.
  const A = (...a) => a;
  const cases = [
    // status, headline as "action label" or null, menu items shown
    [{ running: false, mode: 'live', actions: A('restart') }, 'restart 啟動', []],
    [{ running: false, mode: 'live', actions: A() }, null, []],
    [{ running: false, mode: 'live', actions: A('restart', 'restore_to_live') }, 'restart 啟動', ['restore']],
    [{ running: true, mode: 'live', progress, actions: A('restart', 'transition_to_vod') }, null, ['restart', 'vod']],
    [{ running: true, mode: 'live', progress: { ...progress, source_error: err }, actions: A('restart', 'transition_to_vod') }, 'restart 重啟', ['vod']],
    [{ running: true, mode: 'static_ingesting', progress, actions: A('restart', 'transition_to_vod') }, null, ['restart', 'vod']],
    [{ running: true, mode: 'transitioning', progress, actions: A('restart') }, null, ['restart']],
    [{ running: true, mode: 'vod', progress, actions: A('restart', 'restore_to_live', 'export') }, 'export 匯出', ['restart', 'restore']],
    [{ running: true, mode: 'vod', progress, actions: A('export') }, 'export 匯出', []],
    [{ running: true, mode: 'vod', progress: { ...progress, source_error: err }, actions: A('restart', 'restore_to_live', 'export') }, 'restart 重啟', ['restore', 'export']],
    [{ running: true, mode: 'vod_failed', progress, actions: A('restart', 'transition_to_vod') }, 'vod 重試 VOD', ['restart']],
    // An action the server does not offer is not shown, whatever the mode says.
    [{ running: true, mode: 'vod', progress, actions: A('restart', 'restore_to_live') }, null, ['restart', 'restore']],
    [{ running: true, mode: 'vod', progress: { ...progress, source_error: err }, actions: A('restore_to_live') }, null, ['restore']],
    [{ running: true, mode: 'vod_failed', progress, actions: A('restart') }, 'restart 重啟', []],
    [{ running: true, mode: 'live', progress: { ...progress, source_error: err }, actions: A() }, null, []],
  ];
  for (const [status, headline, menu] of cases) {
    const refs = view(status);
    const got = refs.primaryBtn.hidden ? null : `${refs.primaryBtn.attrs['data-action']} ${refs.primaryBtn.text}`;
    const name = `${status.running ? status.mode : 'stopped'}${status.progress?.source_error ? ' degraded' : ''} [${status.actions}]`;
    assert.equal(got, headline, name);
    // Solid white is for what puts a channel right. An export is a choice.
    assert.equal(refs.primaryBtn.variant.cls, headline && !headline.startsWith('export') ? 'btn-main' : '', `${name}: solid`);
    const shown = [['restart', refs.menuRestart], ['vod', refs.menuVod], ['restore', refs.menuRestore], ['export', refs.menuExport]]
      .filter(([, el]) => !el.hidden).map(([k]) => k);
    assert.deepEqual(shown, menu, name);
    assert.equal(refs.menuSep.hidden, menu.length === 0, `${name}: separator`);
  }
});

test('the stop button follows the stop action, and the tag tells an operator stop from a failed start', () => {
  const progress = { segments_stored: 1 };
  const shown = status => !view(status).stopBtn.hidden;
  assert.equal(shown({ running: true, mode: 'live', progress, actions: ['restart', 'stop', 'transition_to_vod'] }), true);
  assert.equal(shown({ running: true, mode: 'vod', progress, actions: ['restart', 'stop', 'export'] }), true);
  // Not offered: during a transition, an export, or while not running.
  assert.equal(shown({ running: true, mode: 'transitioning', progress, actions: ['restart'] }), false);
  assert.equal(shown({ running: true, mode: 'vod', progress, actions: ['export'] }), false);
  assert.equal(shown({ running: false, stopped: true, actions: ['restart'] }), false);
  assert.equal(shown({ running: false, stopped: false, actions: ['restart'] }), false);
  // The button is the stop action of its card, and not the headline.
  const refs = view({ running: true, mode: 'live', progress, actions: ['restart', 'stop'] });
  assert.equal(refs.primaryBtn.hidden, true);
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  assert.match(html, /<button class="btn" data-action="stop" data-f="stopBtn" hidden>停止<\/button>/);
  // Both kinds of channel that are not running offer 啟動 and sit in the stopped group and pill.
  for (const stopped of [true, false]) {
    const st = { running: false, stopped, actions: ['restart'] };
    const v = view(st);
    assert.equal(`${v.primaryBtn.attrs['data-action']} ${v.primaryBtn.text}`, 'restart 啟動');
    assert.equal(v.modeBadge.text, stopped ? '已停止' : '未執行');
    assert.equal(cardView('c', {}, st).root.group, 'stopped');
    assert.equal(cardView('c', {}, st).root.mode, 'stopped');
  }
});

test('every ref a view writes exists in its template: card, export row and track row', () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const fieldsOf = id => new Set([...templateHTML(html, id).matchAll(/data-f="([^"]+)"/g)].map(m => m[1]));
  const check = (tpl, minRefs, views) => {
    const inTemplate = fieldsOf(tpl);
    const written = new Set(views.flatMap(v => Object.keys(v)));
    assert.ok(written.size >= minRefs, `views of ${tpl} wrote only ${written.size} refs`);
    for (const name of written) assert.ok(inTemplate.has(name), `a view writes ${name}, which ${tpl} lacks`);
  };

  const all = ['restart', 'transition_to_vod', 'restore_to_live', 'export', 'add_keys'];
  const track = { period_id: '0', as_id: '1', rep_id: 'v1', media_type: 'video', width: 160, height: 90, codecs: 'avc1',
    published: 5, committed: 4, expired: 1, max_seg_no: 9 };
  const progress = {
    segments_stored: 5, total_segments: 10, total_known: true, bytes_stored: 2048, segments_per_sec: 2,
    bytes_per_sec: 100, eta_seconds: 60, queue_depth: 3, started_at: '2026-11-01T10:00:00Z',
    segments_dropped: 1, segments_failed: 2, last_segment_error: { stage: 's', rep_id: 'v', seg_no: 4, message: 'm' },
  };
  const statuses = [
    { running: false, mode: 'live', actions: ['restart'] },
    { running: true, mode: 'live', actions: all },
    { running: true, mode: 'live', progress, actions: all, source_status: { origin_type: 'dynamic' } },
    { running: true, mode: 'live', progress: { ...progress, source_error: { stage: 's', message: 'm' } }, actions: all },
    { running: true, mode: 'static_ingesting', progress, actions: all, source_status: { poll_targets: 2, ended_targets: 1 } },
    { running: true, mode: 'static_ingesting', progress: { ...progress, total_capped: true }, actions: all },
    { running: true, mode: 'static_ingesting', progress: { ...progress, total_known: false }, actions: all },
    { running: true, mode: 'transitioning', progress, actions: all },
    { running: true, mode: 'vod', progress, actions: all, vod_warnings: ['w'], decrypt_warnings: [{ kind: 'k', message: 'm' }],
      export: { state: 'running', progress: { done_bytes: 1, total_bytes: 4 } } },
    { running: true, mode: 'vod', progress, actions: all, export: { state: 'running' } },
    { running: true, mode: 'vod', progress, actions: all, export: { state: 'queued' } },
    { running: true, mode: 'vod_failed', progress, actions: all, vod_warnings: ['w'] },
    { running: true, mode: 'vod', progress, actions: all, tracks: [track] },
    { running: true, mode: 'vod', progress, actions: all, disk: { data_bytes: 5, export_bytes: 0 } },
    { running: true, mode: 'live', progress, actions: all, ingest_hold: { reason: 'low_disk_space', since: '2026-12-08T10:15:00Z', free_bytes: 1, resume_at_bytes: 2 } },
  ];
  const cfg = { title: 'T', source_url: 'u', content_key_ids: ['k'] };
  check('channelCardTpl', 45, [
    ...statuses.map(status => cardView('c', cfg, status).refs),
    ...[[], [job('e', 'completed')]].map(exports => cardView('c', cfg, statuses[1], exports).refs),
  ]);
  const withExports = cardView('c', cfg, statuses[1], [job('e', 'completed')]).refs;
  assert.deepEqual([withExports.exportsBox, withExports.exportsSummary], [{ hidden: false }, { text: '匯出檔案（1）' }]);
  assert.deepEqual(cardView('c', cfg, statuses[1], []).refs.exportsBox, { hidden: true });
  assert.equal('exportsBox' in cardView('c', cfg, statuses[1]).refs, false, 'no Export news writes neither ref');
  assert.equal('exportsSummary' in cardView('c', cfg, statuses[1]).refs, false);

  const { exportRowView } = exportDrawer;
  const jobs = ['queued', 'running', 'completed', 'failed', 'canceled'].map(state =>
    job('e', state, state === 'failed' ? { error: { code: 'disk_full', detail: 'd' } } : { progress: { done_bytes: 1, total_bytes: 2 } }));
  check('exportRowTpl', 9, jobs.flatMap(j => [true, false].map(showChannel => exportRowView(j, showChannel).refs)));

  const { diskView } = dashboard;
  const leftover = (name, data_bytes, export_bytes) => ({ name, data_bytes, export_bytes });
  check('leftoverRowTpl', 2, [{ used_bytes: 1, leftovers: [leftover('a', 1, 2), leftover('b', 0, 0)] }, null]
    .flatMap(d => diskView(d).leftovers.map(l => l.refs)));
  assert.deepEqual([...fieldsOf('leftoverRowTpl')].sort(), ['name', 'size']);

  const { trackRowView } = cardViewModule;
  check('trackRowTpl', 6, [trackRowView(track).refs, trackRowView({ ...track, language: 'en', media_type: 'audio' }).refs]);
  // A track's two rows hold nothing the view leaves empty, and the row of
  // counts has a cell under each of the table's headings.
  assert.deepEqual([...fieldsOf('trackRowTpl')].sort(), Object.keys(trackRowView(track).refs).sort());
  const heads = templateHTML(html, 'channelCardTpl').match(/<table class="tracks"[\s\S]*?<\/table>/)[0].match(/<th /g).length;
  const [counts, detail] = templateHTML(html, 'trackRowTpl').split('</tr>');
  assert.equal(counts.match(/<t[hd] /g).length, heads);
  assert.match(detail, new RegExp(`colspan="${heads}" data-f="detail"`));
});

test('a track row shows its identity and counts as text; a card hides its track box without tracks', () => {
  const { trackRowView } = cardViewModule;
  const t = { period_id: '0', as_id: '1', rep_id: 'v<b>', media_type: 'video', width: 160, height: 90, codecs: 'avc1',
    published: 1500, committed: 4, expired: 1, max_seg_no: 9 };
  const r = trackRowView(t).refs;
  assert.equal(r.repId.text, 'v<b>');
  assert.equal(r.published.text, fmt.int(1500));
  assert.equal(r.maxSegNo.text, fmt.int(9));
  // What the track is, on one line: type, spec, then language or name.
  const detail = track => trackRowView(track).refs.detail.text;
  assert.equal(detail(t), '影像 · 160×90', 'no language and no name');
  assert.equal(detail({ ...t, name: 'Main' }), '影像 · 160×90 · Main');
  assert.equal(detail({ ...t, name: 'Main', language: 'en' }), '影像 · 160×90 · en');
  assert.equal(detail({ rep_id: 'a', media_type: 'audio', language: 'zh' }), '音訊 · zh', 'a track without a spec shows no dash for it');

  const none = view({ running: true, mode: 'vod', actions: [] });
  assert.equal(none.tracksBox.hidden, true);
  const two = view({ running: true, mode: 'vod', actions: [], tracks: [t, { ...t, rep_id: 'v2' }] });
  assert.equal(two.tracksBox.hidden, false);
  assert.equal(two.tracksSummary.text, '每軌明細（2）');
});

test("a card's track table holds one tbody per track, and drops a track that is gone", () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const names = [...templateHTML(html, 'trackRowTpl').matchAll(/data-f="([^"]+)"/g)].map(m => m[1]);
  // The template as the page has it: a <tbody> that holds every ref.
  const clone = () => {
    const body = fakeEl('tbody');
    const cells = names.map(f => Object.assign(fakeEl('td'), { dataset: { f } }));
    body.querySelectorAll = sel => (sel === '[data-f]' ? cells : []);
    return { querySelector: sel => (sel === 'tbody' ? body : null) };
  };
  const document = { getElementById: id => (id === 'trackRowTpl' ? { content: { cloneNode: clone } } : null) };
  const cards = domHarness('cards.js', { document, imports: cardsImports });
  const table = fakeEl('table');
  const card = { refs: { tracksTable: table }, trackRows: new Map() };
  const track = (rep_id, published) => ({ period_id: '0', as_id: '1', rep_id, media_type: 'video', published, committed: 0, expired: 0, max_seg_no: published });
  const shown = () => table.children.map(b => `${b.tag} ${b.querySelectorAll('[data-f]').map(c => c.textContent).join('|')}`);

  cards.renderTracks(card, [track('v1', 5), track('v2', 7)]);
  assert.deepEqual(shown(), ['tbody v1|5|0|0|5|影像', 'tbody v2|7|0|0|7|影像']);
  const [first, second] = table.children;
  cards.renderTracks(card, [track('v1', 6), track('v2', 7)]);
  assert.deepEqual(shown(), ['tbody v1|6|0|0|6|影像', 'tbody v2|7|0|0|7|影像']);
  assert.deepEqual(table.children, [first, second], 'a poll rewrites the rows it has, and makes none');
  cards.renderTracks(card, [track('v2', 8)]);
  assert.deepEqual(table.children, [second]);
  assert.deepEqual(shown(), ['tbody v2|8|0|0|8|影像']);
});

test('a channel is degraded only while running, in a failed VOD build or with a source error', () => {
  const { isDegraded, summarize } = cardViewModule;
  const err = { source_error: { stage: 's', message: 'm' } };
  const cases = [
    [{ running: true, mode: 'live' }, false],
    [{ running: true }, false],
    [{ running: true, mode: 'live', progress: err }, true],
    [{ running: true, mode: 'vod', progress: err }, true],
    [{ running: true, mode: 'vod_failed' }, true],
    [{ running: true, mode: 'vod_failed', progress: err }, true],
    [{ running: false, mode: 'live' }, false],
    [{ running: false, mode: 'live', progress: err }, false],
    [{ running: false, mode: 'vod_failed' }, false],
  ];
  for (const [status, want] of cases) {
    assert.equal(isDegraded(status), want, JSON.stringify(status));
    assert.equal(summarize({ c: { config: {}, status } }).degraded, want ? 1 : 0, `summary: ${JSON.stringify(status)}`);
    assert.equal(cardView('c', {}, status).root.degraded, want ? '1' : '', `card: ${JSON.stringify(status)}`);
  }
});

test('the summary adds up what running channels move and hold', () => {
  const { summarize } = cardViewModule;
  const s = summarize({
    a: { status: { running: true, mode: 'live', progress: { bytes_per_sec: 1000, bytes_stored: 4096 } } },
    b: { status: { running: true, mode: 'vod', progress: { bytes_stored: 1024 } } },
    c: { status: { running: true, mode: 'static_ingesting' } },
    d: { status: { running: false, mode: 'live' } },
  });
  assert.deepEqual(
    [s.total, s.running, s.stopped, s.bytesPerSec, s.bytes],
    [4, 3, 1, 1000, 5120],
  );
});

test('channels are grouped: needing attention first, then healthy, then stopped, each by id', () => {
  const { groupChannels } = cardViewModule;
  const err = { source_error: { stage: 's', message: 'm' } };
  const ch = status => ({ config: {}, status });
  const data = {
    z: ch({ running: true, mode: 'live' }),
    b: ch({ running: false, mode: 'live', progress: err }),
    m: ch({ running: true, mode: 'vod_failed' }),
    a: ch({ running: true, mode: 'vod' }),
    c: ch({ running: true, mode: 'live', progress: err }),
    y: ch({ running: false }),
  };
  const groups = groupChannels(data);
  assert.deepEqual(plain(groups), [
    { key: 'attention', label: '需要處理', ids: ['c', 'm'] },
    { key: 'healthy', label: '正常', ids: ['a', 'z'] },
    { key: 'stopped', label: '已停止', ids: ['b', 'y'] },
  ]);

  // A group with no channel is left out, so no heading stands over nothing.
  assert.deepEqual(groupChannels({ a: data.a, y: data.y }).map(g => g.key), ['healthy', 'stopped']);
  assert.deepEqual(groupChannels({}), []);

  // Each card carries its group's key, which the filter counts headings by.
  for (const g of groups) {
    for (const id of g.ids) assert.equal(cardView(id, {}, data[id].status).root.group, g.key, id);
  }
});

test('placing the list moves only what is out of place, and leaves other children after it', () => {
  const list = fakeEl();
  const cards = domHarness('cards.js', { document: {}, imports: cardsImports });
  const [head, a, b, c, note] = ['head', 'a', 'b', 'c', 'note'].map(name => Object.assign(fakeEl(), { name }));
  const names = () => list.children.map(e => e.name);
  let moves = [];
  const insert = list.insertBefore;
  list.insertBefore = (n, ref) => { moves.push(n.name); insert(n, ref); };

  // The first placing puts in everything, ahead of a child it does not manage.
  list.appendChild(note);
  cards.placeInOrder(list, [head, a, b, c]);
  assert.deepEqual(names(), ['head', 'a', 'b', 'c', 'note']);

  // Nothing changed: nothing moves, so a focused button keeps its focus.
  moves = [];
  cards.placeInOrder(list, [head, a, b, c]);
  assert.deepEqual(moves, []);

  // One card goes to the front: that card moves and no other.
  cards.placeInOrder(list, [head, c, a, b]);
  assert.deepEqual(names(), ['head', 'c', 'a', 'b', 'note']);
  assert.deepEqual(moves, ['c']);

  // That card goes back down: again it alone moves, neither the cards it
  // passes nor the child it lands in front of.
  moves = [];
  cards.placeInOrder(list, [head, a, b, c]);
  assert.deepEqual(names(), ['head', 'a', 'b', 'c', 'note']);
  assert.deepEqual([...new Set(moves)], ['c']);

  // The same when it lands in front of a placed card rather than at the end.
  cards.placeInOrder(list, [head, c, a, b]);
  moves = [];
  cards.placeInOrder(list, [head, a, c, b]);
  assert.deepEqual(names(), ['head', 'a', 'c', 'b', 'note']);
  assert.deepEqual([...new Set(moves)], ['c']);

  // A node no longer placed ends up after the ones that are.
  cards.placeInOrder(list, [a, b]);
  assert.deepEqual(names().slice(0, 2), ['a', 'b']);
});

test('the allow-holes row shows when holes can be overridden, and stays while allowed holes remain', () => {
  const { allowHolesRowVisible } = exportDrawer;
  const holes = [{ rep_id: 'v', count: 1 }];
  assert.equal(allowHolesRowVisible(null, true), false, 'no answer');
  assert.equal(allowHolesRowVisible(undefined, false), false);
  assert.equal(allowHolesRowVisible({ overridable: true, holes }, false), true);
  assert.equal(allowHolesRowVisible({ overridable: true }, false), true);
  assert.equal(allowHolesRowVisible({ overridable: false, holes }, true), true, 'allowed holes are still holes');
  assert.equal(allowHolesRowVisible({ overridable: false, holes }, false), false);
  assert.equal(allowHolesRowVisible({ overridable: false, holes: [] }, true), false);
  assert.equal(allowHolesRowVisible({ overridable: false }, true), false);
});

test('the content keys box follows the add_keys action', () => {
  assert.equal(view({ running: true, mode: 'live', actions: ['restart', 'add_keys'] }).keysBox.hidden, false);
  assert.equal(view({ running: true, mode: 'live', actions: ['restart'] }).keysBox.hidden, true);
});

test('a live card leads with its rate; an ingest without a total keeps the cumulative count', () => {
  const p = { segments_stored: 48213, bytes_stored: 2048, segments_per_sec: 2, bytes_per_sec: 0 };

  const live = view({ running: true, mode: 'live', progress: p });
  assert.equal(live.liveStats.hidden, false);
  assert.equal(live.progPrimary.hidden, true);
  assert.equal(`${live.statRate.text} ${live.statRateU.text}`, '2.0 段/秒');
  assert.equal(live.statBw.text, '—', 'an idle rate is a dash');
  assert.equal(live.statSegs.text, '48,213');
  assert.equal(`${live.statBytes.text} ${live.statBytesU.text}`, '2.0 KiB');
  assert.equal(live.metaRate.text, '', 'the rate is not repeated below');

  const ingest = view({ running: true, mode: 'static_ingesting', progress: p });
  assert.equal(ingest.liveStats.hidden, true);
  assert.equal(ingest.progPrimary.hidden, false);
  assert.equal(ingest.progMain.text, '已處理 48,213');

  const stopped = view({ running: false, mode: 'live' });
  assert.equal(stopped.liveStats.hidden, true);
  assert.equal(stopped.progPrimary.hidden, false);
});

test('every failure code the Go side defines reads as text, not as the raw code', () => {
  const codes = [...names.export_reason_codes, ...names.export_failure_codes];
  assert.ok(codes.length >= 20, `found only ${codes.length} codes in admin-names.json`);
  for (const code of codes) {
    // With no reasons, as a job fails before it has any (disk_full) or after
    // its first Reason (the other codes), and with a detail.
    for (const err of [{ code }, { code, detail: 'd' }]) {
      const text = fmt.exportErrorText(err);
      assert.ok(text && !text.includes(code), `${code} renders as ${JSON.stringify(text)}`);
    }
  }
  assert.equal(fmt.exportErrorText({ code: 'unsupported_codec', detail: 'hev1' }), '不支援的編碼：hev1');
  assert.equal(fmt.exportErrorText({ code: 'brand_new' }), '未知錯誤（brand_new）');
});

test('API errors read as Chinese by field and code, and name their form field', () => {
  const rows = [
    [{ code: 'required', field: 'source_url' }, 'source_url', '請填寫來源 URL。'],
    [{ code: 'unsupported_scheme', field: 'source_url' }, 'source_url', '來源 URL 必須以 http:// 或 https:// 開頭。'],
    [{ code: 'invalid_value', field: 'source_type' }, 'source_type', '來源類型只能是 DASH 或 HLS。'],
    [{ code: 'invalid_value', field: 'key_mode' }, 'key_mode', '加密內容處理的選項不正確。'],
    [{ code: 'malformed_key', field: 'content_keys', item: 1 }, 'content_keys', '第 1 組 key 格式不正確：每行一組 kid:key，各 32 位十六進位。'],
    [{ code: 'duplicate_kid', field: 'content_keys', item: 3 }, 'content_keys', '第 3 組 key 的 KID 和前面重複。'],
    [{ code: 'strands_keys', field: 'source_type' }, 'source_type', '入庫時解密的頻道不能改來源類型：加密設定和 key 在建立時就固定了。要換來源類型，請刪除頻道後重新建立。'],
    [{ code: 'channel_exists' }, null, '已經有相同 ID 的頻道。'],
  ];
  for (const [err, field, text] of rows) {
    assert.deepEqual(plain(fmt.failureText('', { message: 'server words', ...err })), { text, field, detail: '' }, JSON.stringify(err));
  }
  assert.deepEqual(plain(fmt.failureText('重啟失敗', { message: 'disk on fire', code: 'internal_error' })),
    { text: '重啟失敗。', field: null, detail: 'disk on fire' },
    'an unknown error: what failed in Chinese, and the server words kept as detail');
  assert.equal(fmt.failureText('', { message: 'm', code: 'invalid_value', field: 'title' }).detail, 'm',
    'a code is translated only for the field it was written for');
  assert.equal(fmt.failureText('重啟失敗', { message: 'channel not found', code: 'channel_not_found' }).text, '重啟失敗：找不到這個頻道，可能已經被刪除。');
  // An action answered 401 says what the poll says, while the login page loads.
  assert.deepEqual(plain(fmt.failureText('重啟失敗', { message: 'unauthorized', status: 401, code: 'unauthorized' })),
    { text: '重啟失敗：登入已失效，正在前往登入頁…', field: null, detail: '' });
  assert.deepEqual(plain(fmt.failureText('', {})), { text: '操作失敗。', field: null, detail: '' });
});

// Errors the admin API can answer that this page has no text for, and why the
// operator does not meet them in ordinary use. Each is checked below: an entry
// the page does have text for, or one the Go side no longer has, fails.
const NO_TEXT = {
  invalid_request: 'a body that does not parse, purge that is not true/false, or no video_rep: the page sends JSON.stringify output, ?purge=true or nothing, and keeps Start off without a video',
  export_file_missing: 'only the download answers it, which is a plain link the browser follows, not an api.js call',
  export_rejected: 'only a refused start answers it (409, 507), which export-drawer words by status and the re-check explains with the reasons',
  internal: 'an error that carries no code at all (a server fault such as a failed write); the page shows what failed and the server words as detail',
};
const errorKey = e => (e.field ? `${e.field}/${e.code}` : e.code);

test('every admin error code the Go side defines reads as text, unless it is listed as one the operator does not meet', () => {
  assert.ok(names.errors.length >= 20, `found only ${names.errors.length} errors in admin-names.json`);
  for (const err of names.errors) {
    const key = errorKey(err);
    const f = fmt.failureText('', { message: 'server words', code: err.code, field: err.field, item: 1 });
    if (NO_TEXT[key]) {
      assert.equal(f.detail, 'server words', `${key} has text now; remove it from NO_TEXT`);
      continue;
    }
    assert.equal(f.detail, '', `${key} has no text`);
    assert.equal(f.field, err.field || null);
  }
  const defined = new Set(names.errors.map(errorKey));
  for (const key of Object.keys(NO_TEXT)) assert.ok(defined.has(key), `NO_TEXT lists ${key}, which the Go side no longer defines`);
});

// A running channel of each kind the names file lists, one card per mode.
test('every Channel mode the Go side defines has a label, a class and no raw name on its card', () => {
  assert.ok(names.modes.length >= 5, `found only ${names.modes.length} modes`);
  for (const mode of names.modes) {
    assert.notEqual(fmt.modeLabel(mode), mode, `${mode} has no label`);
    assert.ok(fmt.modeClass(mode), `${mode} has no class`);
    const refs = plain(view({ running: true, mode, progress: { segments_stored: 1 }, actions: ['restart'] }));
    for (const [ref, v] of Object.entries(refs)) {
      assert.ok(!(v.text || '').includes(mode), `the card writes ${mode} as text in ${ref}: ${JSON.stringify(v.text)}`);
    }
  }
});

test('every Export state the Go side defines has a label and a tag class, and no raw name in a row or a card line', () => {
  assert.ok(names.export_states.length >= 5, `found only ${names.export_states.length} states`);
  for (const state of names.export_states) {
    assert.notEqual(fmt.exportStateLabel(state), state, `${state} has no label`);
    const row = plain(exportDrawer.exportRowView(job('e', state), true)).refs.state;
    assert.match(row.cls, /^tag \S/, `${state}: the tag has no class of its own: ${JSON.stringify(row.cls)}`);
    assert.ok(!row.text.includes(state), `the row writes ${state} as text: ${JSON.stringify(row.text)}`);
    const line = fmt.exportLine(job('e', state));
    assert.ok(!line.includes(state), `the card line writes ${state}: ${JSON.stringify(line)}`);
  }
});

test('every action the Go side defines changes the card when it alone is offered', () => {
  // A status in which the page can show the action; the card of that status
  // with no actions offered is what it must differ from.
  const statusFor = {
    restart: { running: true, mode: 'live' },
    stop: { running: true, mode: 'live' },
    transition_to_vod: { running: true, mode: 'live' },
    restore_to_live: { running: true, mode: 'vod' },
    export: { running: true, mode: 'vod' },
    add_keys: { running: true, mode: 'live' },
  };
  assert.ok(names.actions.length >= 5, `found only ${names.actions.length} actions`);
  for (const action of names.actions) {
    const base = statusFor[action];
    assert.ok(base, `no status is chosen for action ${action}; the page may not know it`);
    const progress = { segments_stored: 1 };
    assert.notDeepEqual(plain(view({ ...base, progress, actions: [action] })), plain(view({ ...base, progress, actions: [] })),
      `offering ${action} changes nothing on the card`);
  }
  for (const action of Object.keys(statusFor)) assert.ok(names.actions.includes(action), `statusFor lists ${action}, which the Go side no longer defines`);
});

test('a failed create shows its error under the field it names, and names the field by the buttons', async () => {
  const h = formsDom();
  const form = h.node('addForm');
  form.id = 'addForm';
  const band = Object.assign(fakeEl('p'), { hidden: true });
  form.querySelector = sel => (sel === '[data-form-error]' ? band : sel.includes('submit') ? form.button : null);
  // Whatever showFormError added, so clearFormError can be checked.
  const notes = [], invalid = [], described = [];
  form.querySelectorAll = sel => ({
    '.field-error': notes.map(n => ({ remove: () => notes.splice(notes.indexOf(n), 1) })),
    '[aria-invalid="true"]': invalid.map(n => ({ removeAttribute: () => invalid.splice(invalid.indexOf(n), 1) })),
    '[aria-describedby]': described.map(n => ({ removeAttribute: () => described.splice(described.indexOf(n), 1) })),
  }[sel] || []);
  let focused = null;
  form.elements.source_url = {
    disabled: false,
    setAttribute: (k, v) => { if (k === 'aria-invalid' && v === 'true') invalid.push('source_url'); if (k === 'aria-describedby') described.push(v); },
    insertAdjacentElement: (where, el) => { assert.equal(where, 'afterend'); notes.push(el); },
    focus: () => { focused = 'source_url'; },
  };
  h.ctx.openAdd();

  const first = h.submit('addForm');
  h.calls[0].reject(Object.assign(new Error('source_url: source_url must use http or https scheme'), { code: 'unsupported_scheme', field: 'source_url' })); await first;
  assert.equal(notes.length, 1);
  assert.equal(notes[0].textContent, '來源 URL 必須以 http:// 或 https:// 開頭。', 'the message sits under the field');
  assert.deepEqual(described, [notes[0].id], 'and the field is described by it');
  assert.equal(band.hidden, false);
  assert.equal(band.textContent, '無法新增頻道：請修正「來源 URL」。', 'the band by the buttons names the field');
  assert.deepEqual(invalid, ['source_url']);
  assert.equal(focused, 'source_url');
  assert.equal(h.node('addOverlay').classList.contains('open'), true, 'the drawer stays open');
  assert.equal(h.messages.length, 0, 'nothing goes to the toast behind the overlay');

  const second = h.submit('addForm');
  assert.equal(band.hidden, true, 'a new attempt clears the old error');
  assert.deepEqual([notes.length, invalid.length, described.length], [0, 0, 0], 'and every mark it left');
  h.calls[1].reject(new Error('store error: disk full')); await second;
  assert.equal(band.textContent, '無法新增頻道。', 'an error about no field goes in the band');
  assert.equal(band.children[0].textContent, '詳細資訊：store error: disk full', 'with the server words on their own line');
  assert.equal(notes.length, 0);
});

test('stopping asks first, says what stays, and sends the stop only once confirmed', async () => {
  const h = formsDom();
  const asked = [], stopped = [];
  h.ctx.configFor = () => ({ title: '體育台' });
  h.ctx.api.stopChannel = async id => { stopped.push(id); };
  h.ctx.confirmAction = async o => { asked.push(o); return false; };
  await h.ctx.stopChannel('ch1');
  assert.deepEqual(stopped, [], 'declining sends nothing');
  assert.equal(asked[0].title, '停止「體育台」？');
  assert.equal(asked[0].confirmLabel, '停止');
  assert.match(asked[0].body.join(''), /觀眾無法播放/);
  assert.match(asked[0].body.join(''), /設定和已錄下的資料都會保留/);

  h.ctx.confirmAction = async () => true;
  await h.ctx.stopChannel('ch1');
  assert.deepEqual(stopped, ['ch1']);
  assert.deepEqual(h.messages.at(-1), ['已停止', 'ok']);
});

test('the restart action starts a channel that is not running, and says so', async () => {
  const h = formsDom();
  const asked = [], sent = [];
  h.ctx.configFor = () => ({ title: '體育台' });
  h.ctx.api.restartChannel = async id => { sent.push(id); };
  h.ctx.confirmAction = async o => { asked.push(o); return true; };
  // The status of a channel with no runtime has no mode.
  h.setMode('');
  await h.ctx.restartChannel('ch1');
  assert.equal(asked[0].title, '啟動「體育台」？');
  assert.equal(asked[0].confirmLabel, '啟動');
  assert.ok(!asked[0].body.join('').includes('中斷'), 'nothing is interrupted by a start');
  assert.deepEqual(sent, ['ch1']);
  assert.deepEqual(h.messages.at(-1), ['已啟動', 'ok']);
  h.setMode('live');
  await h.ctx.restartChannel('ch1');
  assert.equal(asked[1].title, '重啟「體育台」？');
  assert.deepEqual(h.messages.at(-1), ['已重啟', 'ok']);
});

test('a refused stop says why in the words of its error code', async () => {
  for (const [code, text] of [
    ['wrong_mode', /不能做這個操作/], ['export_active', /匯出/], ['channel_not_running', /沒有在執行/],
  ]) {
    const h = formsDom();
    h.ctx.configFor = () => ({ title: 'x' });
    h.ctx.api.stopChannel = async () => { throw Object.assign(new Error('server words'), { code, status: 409 }); };
    await h.ctx.stopChannel('ch1');
    const [message, kind] = h.messages.at(-1);
    assert.equal(kind, 'err');
    assert.match(message, /^停止失敗：/);
    assert.match(message, text, code);
    assert.ok(!message.includes('server words'), `${code} has text of its own`);
  }
});

test('saving an edit of a stopped channel does not say it was restarted or applied live', async () => {
  for (const [stopped, want] of [
    [true, '已更新（頻道仍是停止狀態，按「啟動」才會開始執行）'],
    [false, '已更新（即時套用，未中斷）'],
  ]) {
    const h = formsDom({ config: { source_type: 'hls', key_mode: 'passthrough', source_url: 'https://origin.example/x.m3u8' } });
    h.setStopped(stopped);
    h.ctx.openEdit('a');
    const saved = h.submit('editForm');
    h.calls[0].resolve({ id: 'a', restarted: false });
    await saved;
    assert.deepEqual(h.messages.at(-1), [want, 'ok']);
  }
});

test('confirmations name the channel by title, and a restore says what its resolved history does', async () => {
  const h = formsDom();
  const asked = [];
  h.ctx.confirmAction = async o => { asked.push(o); return false; };
  h.ctx.configFor = () => ({ title: '體育台' });
  let called = 0;
  h.ctx.api.restartChannel = async () => { called++; };
  h.ctx.api.restoreToLive = h.ctx.api.restartChannel;
  h.ctx.api.transitionToVOD = h.ctx.api.restartChannel;
  h.setHistory({ mode: 'window' });
  h.setMode('live'); // a running channel: restart, not start
  await h.ctx.restartChannel('ch1');
  await h.ctx.restoreToLive('ch1');
  await h.ctx.transitionToVOD('ch1');
  assert.equal(called, 0, 'a declined confirmation sends nothing');
  assert.equal(asked[0].title, '重啟「體育台」？');
  assert.equal(asked[0].confirmLabel, '重啟');
  assert.equal(asked[1].title, '把「體育台」還原成直播？');
  asked.length = 0;

  // The mode is the resolved one the status reports, not the config's own
  // setting, which is empty for a channel that inherits the gateway's.
  h.ctx.configFor = () => ({ title: '' });
  const restore = async history => { h.setHistory(history); await h.ctx.restoreToLive('ch1'); return asked.pop(); };

  const all = await restore({ mode: 'all' });
  assert.equal(all.title, '把「ch1」還原成直播？', 'no title: the ID');
  assert.deepEqual([all.warning, all.destructive], ['', false], 'a keep-all channel keeps its history');
  assert.deepEqual(plain(all.body), ['頻道會重新開始擷取直播，已錄下的片段不會刪除。']);
  const none = await restore(null);
  assert.deepEqual(plain([none.warning, none.destructive, none.body]), ['', false, plain(all.body)], 'a status without history reads as today');

  const limited = await restore({ mode: 'limited', max_age_seconds: 3600 });
  assert.equal(limited.destructive, true);
  assert.equal(limited.warning, '這個頻道設定為「有上限」：還原後約一分鐘內，超過上限的舊片段就會被刪除，無法復原。');
  assert.deepEqual(plain(limited.body), ['頻道會重新開始擷取直播。'], 'no promise that recordings are kept');

  // Before the disk answer the page does not know store.cleanup and asks as
  // under on_expire; the answers per mode and cleanup are in their own test.
  const win = await restore({ mode: 'window' });
  assert.deepEqual(plain(win.body), ['頻道會重新開始擷取直播。'], 'no promise that recordings are kept');
  assert.equal(win.warning, '還原後，頻道一存入新片段，滑動視窗以外的舊片段就會被刪除，無法復原。');
  assert.doesNotMatch(win.warning, /保留所有片段/, 'the retired checkbox is not named');
});

// ── History ─────────────────────────────────────────────────────────────────

test('the form offers all, limited and window, with the limits under limited alone', () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const fields = templateHTML(html, 'channelFieldsTpl');
  assert.equal(/name="keep_all_segments"/.test(html), false, 'the retired checkbox is gone');
  const select = fields.match(/<select name="history"[^>]*>([\s\S]*?)<\/select>/);
  assert.ok(select, 'a history select');
  const options = [...select[1].matchAll(/<option value="([^"]*)">([^<]*)<\/option>/g)].map(m => [m[1], m[2]]);
  assert.deepEqual(options, [['all', '全部保留'], ['limited', '有上限'], ['window', '只保留滑動視窗']], 'no inherit option in the template');
  const limits = fields.match(/data-role="history-limits"[^>]*>([\s\S]*?)<span class="hint">([^<]*)<\/span>/);
  assert.ok(limits, 'a limits block');
  assert.match(limits[1], /<label>最長保存時間<[\s\S]*name="history_max_age"[^>]*placeholder="例如 168h"/);
  assert.match(limits[1], /<label>容量上限<[\s\S]*name="history_max_bytes"[^>]*placeholder="例如 500GiB"/);
  assert.equal(limits[2], '超過保存時間或容量（先到者為準）的舊片段會被刪除；直播視窗內的片段一律保留。');
  assert.match(fields, /data-role="history-limits" hidden/, 'hidden until limited is chosen');
});

test('the history limits are shown and sent for limited alone', () => {
  const show = history => channelForm.fieldVisibility({ source_type: 'dash', key_mode: 'passthrough', history })['history-limits'];
  assert.deepEqual(['', 'all', 'window', 'limited'].map(show), [false, false, false, true]);

  const body = (history, prefix = 'add') => plain(channelForm.channelBody({
    source_type: 'dash', source_url: 'https://o.example/x', history,
    history_max_age: '168h', history_max_bytes: '500GiB', fetch_headers: [], license_headers: [],
  }, { keepEmptyHeaders: prefix === 'edit' }));
  for (const prefix of ['add', 'edit']) {
    for (const history of ['', 'all', 'window']) {
      const b = body(history, prefix);
      assert.equal('history_max_age' in b || 'history_max_bytes' in b, false, `${prefix} ${history || 'inherit'}: hidden limits were sent`);
    }
    const limited = body('limited', prefix);
    assert.deepEqual([limited.history, limited.history_max_age, limited.history_max_bytes], ['limited', '168h', '500GiB']);
  }
  // An edit names an inherited history with an empty one, so that it can go back.
  assert.equal(body('', 'edit').history, '');
  assert.equal('history' in body('', 'add'), false, 'an add leaves inherit out');
});

test('the edit form fills and shows the history fields, and only a changed history restarts', () => {
  const h = formsDom({
    config: { title: 'T', history: 'limited', history_max_age: '168h' },
    restartFields: ['history', 'history_max_age', 'history_max_bytes'],
  });
  const form = h.node('editForm'), limits = h.node('editHistoryLimits'), note = h.node('editRestartNote');
  h.ctx.openEdit('a');
  assert.deepEqual([form.elements.history.value, form.elements.history_max_age.value, form.elements.history_max_bytes.value], ['limited', '168h', '']);
  assert.equal(limits.hidden, false, 'limited shows its limits');
  assert.deepEqual([form.elements.history_max_age.disabled, form.elements.history_max_bytes.disabled], [false, false]);
  assert.equal(note.hidden, true, 'a config that leaves a limit out matches an empty input');

  form.elements.history.value = 'window';
  form.listeners.change();
  h.node('editHistory').listeners.change();
  assert.equal(limits.hidden, true);
  assert.deepEqual([form.elements.history_max_age.disabled, form.elements.history_max_bytes.disabled], [true, true], 'hidden limits are disabled, so the form does not send them');
  assert.equal(note.hidden, false);
  assert.match(note.textContent, /片段保留.*已變更/);
  h.ctx.closeEdit();

  const inherits = formsDom({ config: { title: 'T' }, restartFields: ['history'] });
  inherits.ctx.openEdit('a');
  assert.equal(inherits.node('editForm').elements.history.value, '');
  assert.equal(inherits.node('editHistoryLimits').hidden, true);
  assert.equal(inherits.node('editRestartNote').hidden, true, 'no history in the config is the empty choice');
});

test('shownHistory: the option and limits a form shows, the default spelled as the config has it', () => {
  const show = (cfg, def) => plain(channelForm.shownHistory(cfg, def));
  const none = { history: '', history_max_age: '', history_max_bytes: '' };
  assert.deepEqual(show(null, null), none, 'a default not known: the fallback, which sends nothing');
  assert.deepEqual(show(null, { history: '' }), none, 'a default with no mode is not known either');
  assert.deepEqual(show(null, { history: 'all', history_max_age: '', history_max_bytes: '' }), { ...none, history: 'all' });
  assert.deepEqual(show(null, { history: 'window' }), { ...none, history: 'window' });
  assert.deepEqual(show(null, { history: 'limited', history_max_age: '168h', history_max_bytes: '500GiB' }),
    { history: 'limited', history_max_age: '168h', history_max_bytes: '500GiB' });
  assert.deepEqual(show(null, { history: 'limited', history_max_age: '90m', history_max_bytes: '' }),
    { history: 'limited', history_max_age: '90m', history_max_bytes: '' });
  assert.deepEqual(show(null, { history: 'limited', history_max_age: '', history_max_bytes: '1536MiB' }),
    { history: 'limited', history_max_age: '', history_max_bytes: '1536MiB' });
  // An inheriting channel shows the default; a channel with its own setting shows that, whatever the default is.
  const own = { history: 'limited', history_max_age: '2h' };
  assert.deepEqual(show({ title: 'T' }, { history: 'window' }), { ...none, history: 'window' });
  assert.deepEqual(show({ title: 'T' }, null), none);
  assert.deepEqual(show(own, { history: 'window' }), { history: 'limited', history_max_age: '2h', history_max_bytes: '' });
  assert.deepEqual(show({ history: 'all' }, { history: 'limited', history_max_age: '1h' }), { ...none, history: 'all' }, 'an own mode owns its limits: none of the default\'s');
});

test('the card says what history the channel runs under, one limit alone shown alone', () => {
  const line = history => view(diskStatus({ history })).historyLine;
  assert.deepEqual(line({ mode: 'all' }), { text: '全部保留' });
  assert.deepEqual(line({ mode: 'window' }), { text: '滑動視窗' });
  assert.deepEqual(line({ mode: 'limited', max_age_seconds: 7 * 86400, max_bytes: 500 * 2 ** 30 }), { text: '上限 7 天・500 GiB' });
  assert.deepEqual(line({ mode: 'limited', max_age_seconds: 7 * 86400 }), { text: '上限 7 天' });
  assert.deepEqual(line({ mode: 'limited', max_bytes: 500 * 2 ** 30 }), { text: '上限 500 GiB' });
  assert.deepEqual(line({ mode: 'limited', max_age_seconds: 5400 }), { text: '上限 1 小時 30 分' });
  assert.deepEqual(view(diskStatus()).historyLine, { text: '' }, 'a status without history writes nothing');

  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  assert.match(templateHTML(html, 'channelCardTpl'), /片段保留<\/span>\s*<span data-f="historyLine">/);
});

test('the restart preview and the error band label the history fields', () => {
  assert.deepEqual(['history', 'history_max_age', 'history_max_bytes'].map(channelForm.fieldLabel), ['片段保留', '最長保存時間', '容量上限']);
  for (const [field, code] of [['history', 'invalid_value'], ['history', 'required'], ['history_max_age', 'invalid_value'],
    ['history_max_age', 'not_applicable'], ['history_max_bytes', 'invalid_value'], ['history_max_bytes', 'not_applicable']]) {
    const e = channelForm.fieldError({ message: 'server words', code, field }, '無法儲存');
    assert.equal(e.field, field);
    assert.notEqual(e.note, 'server words', `${field}/${code} reads as text`);
    assert.match(e.named, new RegExp(`請修正「${channelForm.fieldLabel(field)}」`));
  }
});

// ── History confirmations ──────────────────────────────────────────────────

const H = (history = '', history_max_age = '', history_max_bytes = '') => ({ history, history_max_age, history_max_bytes });
const DEF_ALL = H('all'), DEF_LIMITED = H('limited', '168h', '500GiB');
const LIMITED_BODY = '「片段保留」改為「有上限」：頻道重新啟動後，約一分鐘內就會刪除超過上限的舊片段。';
const LOWERED_BODY = '降低上限：頻道重新啟動後，約一分鐘內就會刪除超過新上限的舊片段。';
const WINDOW_BODY = '「片段保留」改為「只保留滑動視窗」：頻道重新啟動後，一存入新片段就會刪除滑動視窗以外的舊片段。';
const LIMITED_WARNING = '刪除後無法復原。直播視窗內的片段、金鑰與 Export 不會刪除。';
const WINDOW_WARNING = '刪除後無法復原。金鑰與 Export 不會刪除。';

test('historyConfirm asks only when the resolved history comes to delete more', () => {
  const cases = [
    // [what, old, next, def, cleanup, asks: null | 'limited' | 'lowered' | 'window']
    ['all to limited', H('all'), H('limited', '1h'), DEF_ALL, 'disabled', 'limited'],
    ['zero limits under all are no limit', H('all', '0', '0'), H('all'), DEF_ALL, 'disabled', null],
    ['zero limits under window to all', H('window', '0s', '0B'), H('all', '0'), DEF_ALL, 'on_expire', null],
    ['window to limited', H('window'), H('limited', '1h'), DEF_ALL, 'disabled', 'limited'],
    ['window to limited, on_expire', H('window'), H('limited', '', '1GiB'), DEF_ALL, 'on_expire', 'limited'],
    ['inherit (all) to limited', H(), H('limited', '1h'), DEF_ALL, 'disabled', 'limited'],
    ['inherit (window) to limited', H(), H('limited', '1h'), H('window'), 'disabled', 'limited'],
    ['all to inherit, where the default is limited', H('all'), H(), DEF_LIMITED, 'disabled', 'limited'],
    ['window to inherit, where the default is limited', H('window'), H(), DEF_LIMITED, 'on_expire', 'limited'],
    ['inherit, where the default is limited, to a lower limit', H(), H('limited', '24h', '500GiB'), DEF_LIMITED, 'disabled', 'lowered'],
    ['inherit, where the default is limited, to a lower size', H(), H('limited', '168h', '100GiB'), DEF_LIMITED, 'disabled', 'lowered'],
    ['inherit (all) to explicit limited: the default does not lend its limits', H(), H('limited', '1h'), DEF_ALL, 'disabled', 'limited'],

    ['limit added: a size beside the age', H('limited', '168h'), H('limited', '168h', '500GiB'), DEF_ALL, 'disabled', 'lowered'],
    ['limit added: an age beside the size', H('limited', '', '1GiB'), H('limited', '1h', '1GiB'), DEF_ALL, 'disabled', 'lowered'],
    ['age lowered', H('limited', '168h'), H('limited', '24h'), DEF_ALL, 'disabled', 'lowered'],
    ['age lowered across spellings', H('limited', '1h'), H('limited', '30m'), DEF_ALL, 'disabled', 'lowered'],
    ['age lowered, compound', H('limited', '2h'), H('limited', '1h30m'), DEF_ALL, 'disabled', 'lowered'],
    ['size lowered', H('limited', '', '500GiB'), H('limited', '', '400GiB'), DEF_ALL, 'disabled', 'lowered'],
    ['size lowered across units', H('limited', '', '1GiB'), H('limited', '', '1000MiB'), DEF_ALL, 'disabled', 'lowered'],
    ['one limit lowered while the other is removed', H('limited', '2h', '1GiB'), H('limited', '1h', ''), DEF_ALL, 'disabled', 'lowered'],
    ['an age swapped for a size', H('limited', '1h'), H('limited', '', '1GiB'), DEF_ALL, 'disabled', 'lowered'],
    ['all to window, on_expire', H('all'), H('window'), DEF_ALL, 'on_expire', 'window'],
    ['limited to window, on_expire', H('limited', '1h'), H('window'), DEF_ALL, 'on_expire', 'window'],
    ['inherit (all) to window, on_expire', H(), H('window'), DEF_ALL, 'on_expire', 'window'],
    ['window to inherit, where the default is all: nothing resolved changes', H('window'), H(), DEF_ALL, 'on_expire', null],
    ['all to window, cleanup unknown asks on the safe side', H('all'), H('window'), DEF_ALL, undefined, 'window'],
    ['all to window, no default known yet', H('all'), H('window'), null, 'on_expire', 'window'],

    // Nothing more is deleted.
    ['unchanged', H('limited', '1h', '1GiB'), H('limited', '1h', '1GiB'), DEF_ALL, 'on_expire', null],
    ['unchanged all', H('all'), H('all'), DEF_ALL, 'on_expire', null],
    ['unchanged window', H('window'), H('window'), DEF_ALL, 'on_expire', null],
    ['inherit to the same explicit value (limited)', H(), H('limited', '168h', '500GiB'), DEF_LIMITED, 'on_expire', null],
    ['inherit to the same explicit value, respelled in Go durations', H(), H('limited', '10080m', '512000MiB'), DEF_LIMITED, 'on_expire', null],
    ['explicit to inherit of the same value', H('limited', '168h', '500GiB'), H(), DEF_LIMITED, 'on_expire', null],
    ['inherit to explicit all', H(), H('all'), DEF_ALL, 'on_expire', null],
    ['explicit all to inherit', H('all'), H(), DEF_ALL, 'on_expire', null],
    ['inherit to explicit window', H(), H('window'), H('window'), 'on_expire', null],
    ['explicit window to inherit', H('window'), H(), H('window'), 'on_expire', null],
    ['an unset default reads as all', H(), H('all'), H(''), 'on_expire', null],
    ['limit raised', H('limited', '24h'), H('limited', '168h'), DEF_ALL, 'disabled', null],
    ['size raised across units', H('limited', '', '1GiB'), H('limited', '', '2000MiB'), DEF_ALL, 'disabled', null],
    ['limit removed', H('limited', '24h', '1GiB'), H('limited', '24h'), DEF_ALL, 'disabled', null],
    ['limit respelled: 60m is 1h', H('limited', '60m'), H('limited', '1h'), DEF_ALL, 'disabled', null],
    ['limit respelled: 0 and empty alike', H('limited', '1h', '0'), H('limited', '1h', ''), DEF_ALL, 'disabled', null],
    ['limited to all', H('limited', '1h'), H('all'), DEF_ALL, 'on_expire', null],
    ['window to all', H('window'), H('all'), DEF_ALL, 'on_expire', null],
    ['window under cleanup disabled', H('all'), H('window'), DEF_ALL, 'disabled', null],
    ['limited to window under cleanup disabled', H('limited', '1h'), H('window'), DEF_ALL, 'disabled', null],
    ['hidden limits of a mode that has none are ignored', H('window', '1h', '1GiB'), H('window', '9h', ''), DEF_ALL, 'on_expire', null],
    ['hidden limits left in the form when going to all', H('limited', '1h'), H('all', '1h'), DEF_ALL, 'on_expire', null],

    // What the server's validation answers is not decided here.
    ['an age with a day unit', H('all'), H('limited', '7d'), DEF_ALL, 'on_expire', null],
    ['a negative age', H('all'), H('limited', '-1h'), DEF_ALL, 'on_expire', null],
    ['a size without a unit', H('all'), H('limited', '', '500'), DEF_ALL, 'on_expire', null],
    ['a size in GB', H('all'), H('limited', '', '500GB'), DEF_ALL, 'on_expire', null],
    ['limited with no limit', H('all'), H('limited'), DEF_ALL, 'on_expire', null],
    ['limited with zero limits', H('all'), H('limited', '0', '0'), DEF_ALL, 'on_expire', null],
    ['an unknown mode', H('all'), H('forever'), DEF_ALL, 'on_expire', null],
    ['a stored value that does not parse', H('limited', 'banana'), H('limited', '1h'), DEF_ALL, 'on_expire', null],
    ['a default that does not parse', H(), H('limited', '1h'), H('limited', 'banana'), 'on_expire', null],
  ];
  const wording = { limited: [LIMITED_BODY, LIMITED_WARNING], lowered: [LOWERED_BODY, LIMITED_WARNING], window: [WINDOW_BODY, WINDOW_WARNING] };
  for (const [what, old, next, def, cleanup, asks] of cases) {
    const got = channelForm.historyConfirm(old, next, def, cleanup, { name: '體育台' });
    if (!asks) { assert.equal(got, null, `${what}: no dialog`); continue; }
    assert.deepEqual(plain(got), {
      title: '儲存「體育台」並刪除舊片段？', body: [wording[asks][0]], warning: wording[asks][1],
      confirmLabel: '儲存並刪除', destructive: true,
    }, what);
  }
});

test('historyConfirm says when a VOD edit takes effect', () => {
  const vod = (old, next, def = DEF_ALL, cleanup = 'on_expire') => plain(channelForm.historyConfirm(old, next, def, cleanup, { name: 'V', vod: true }));
  assert.deepEqual(vod(H('all'), H('limited', '1h')).body, ['「片段保留」改為「有上限」：這個設定會在頻道還原成直播後生效，之後約一分鐘內就會刪除超過上限的舊片段。']);
  assert.deepEqual(vod(H('limited', '2h'), H('limited', '1h')).body, ['降低上限：這個設定會在頻道還原成直播後生效，之後約一分鐘內就會刪除超過新上限的舊片段。']);
  assert.deepEqual(vod(H('all'), H('window')).body, ['「片段保留」改為「只保留滑動視窗」：這個設定會在頻道還原成直播後生效，之後一存入新片段就會刪除滑動視窗以外的舊片段。']);
  const live = plain(channelForm.historyConfirm(H('all'), H('limited', '1h'), DEF_ALL, 'on_expire', { name: 'V' }));
  assert.deepEqual([vod(H('all'), H('limited', '1h')).title, vod(H('all'), H('limited', '1h')).warning, vod(H('all'), H('limited', '1h')).destructive],
    [live.title, live.warning, true], 'only the body differs');
  assert.equal(vod(H('limited', '1h'), H('limited', '2h')), null, 'a VOD asks nothing for what a live channel would not');
});

// An edit form on a channel whose config is cfg, with the gateway's answers in.
function editHistory({ cfg, def = DEF_ALL, cleanup = 'on_expire', mode = 'live', answer = true }) {
  const h = formsDom({
    config: { title: '體育台', source_url: 'https://o.example/x.mpd', ...cfg },
    FormData: class { constructor(f) { this.f = f; } entries() { return Object.entries(this.f.elements).filter(([, e]) => !e.disabled && typeof e.value === 'string').map(([k, e]) => [k, e.value]); } },
  });
  const asked = [];
  h.ctx.confirmAction = async o => { asked.push(o); return answer; };
  h.ctx.setHistoryDefault(named('historyDefault', def), cleanup);
  h.setMode(mode);
  h.ctx.openEdit('a');
  const form = h.node('editForm');
  // Choosing a history runs the select's change handler, which enables the limits it shows.
  const set = (name, value) => {
    form.elements[name].value = value;
    if (name === 'history') { form.listeners.change(); h.node('editHistory').listeners.change(); }
  };
  return { h, form, asked, set, save: () => h.submit('editForm') };
}

test('saving a history that deletes more asks first; declining sends nothing and keeps the form, confirming sends once', async () => {
  const declined = editHistory({ cfg: { history: 'all' }, answer: false });
  declined.set('history', 'limited'); declined.set('history_max_age', '1h');
  await declined.save();
  assert.equal(declined.asked.length, 1);
  assert.equal(declined.asked[0].title, '儲存「體育台」並刪除舊片段？');
  assert.equal(declined.h.calls.length, 0, 'declined: no request');
  assert.equal(declined.h.node('editOverlay').classList.contains('open'), true, 'the form stays open');
  assert.deepEqual([declined.form.elements.history.value, declined.form.elements.history_max_age.value], ['limited', '1h'], 'with what was typed');
  assert.equal(declined.h.node('editForm').button.disabled, false);

  const confirmed = editHistory({ cfg: { history: 'all' } });
  confirmed.set('history', 'limited'); confirmed.set('history_max_age', '1h');
  const pending = confirmed.save();
  assert.equal(confirmed.asked.length, 1);
  assert.equal(confirmed.h.calls.length, 0, 'nothing is sent while the dialog is open');
  await new Promise(r => setImmediate(r));
  assert.equal(confirmed.h.calls.length, 1, 'confirmed: exactly one request');
  assert.deepEqual([confirmed.h.calls[0].args[0], confirmed.h.calls[0].args[1].history, confirmed.h.calls[0].args[1].history_max_age], ['a', 'limited', '1h']);
  confirmed.h.calls[0].resolve({ restarted: true, restart_fields: ['history'] }); await pending;
  assert.equal(confirmed.h.calls.length, 1);
  assert.equal(confirmed.h.node('editOverlay').classList.contains('open'), false);
});

test('a save asks nothing when no more is deleted, and nothing for a new channel', async () => {
  const quiet = [
    [{ history: 'limited', history_max_age: '1h' }, { history_max_age: '2h' }],
    [{ history: 'limited', history_max_age: '60m' }, { history_max_age: '1h' }],
    [{ history: 'limited', history_max_age: '1h' }, { history: 'all' }],
    [{ history: 'all' }, { history: 'all', title: 'x' }],
  ];
  for (const [cfg, edit] of quiet) {
    const t = editHistory({ cfg });
    Object.entries(edit).forEach(([k, v]) => t.set(k, v));
    const p = t.save();
    assert.equal(t.asked.length, 0, JSON.stringify(edit));
    assert.equal(t.h.calls.length, 1, 'the request goes at once');
    t.h.calls[0].resolve({}); await p;
  }
  // Under cleanup disabled, window deletes nothing.
  const disabled = editHistory({ cfg: { history: 'all' }, cleanup: 'disabled' });
  disabled.set('history', 'window');
  const p = disabled.save();
  assert.deepEqual([disabled.asked.length, disabled.h.calls.length], [0, 1]);
  disabled.h.calls[0].resolve({}); await p;

  // The add form is not asked: a new channel has nothing to delete (R5).
  const h = formsDom({ FormData: class { entries() { return [['title', 't'], ['history', 'limited'], ['history_max_age', '1h']]; } } });
  const asked = [];
  h.ctx.confirmAction = async o => { asked.push(o); return false; };
  h.ctx.setHistoryDefault(named('historyDefault', DEF_ALL), 'on_expire');
  h.ctx.openAdd();
  const add = h.submit('addForm');
  assert.deepEqual([asked.length, h.calls.length], [0, 1]);
  h.calls[0].resolve({ id: 'n' }); await add;
});

test('a VOD edit asks with the wording of a restore, a live one with the live wording', async () => {
  const vod = editHistory({ cfg: { history: 'all' }, mode: 'vod', answer: false });
  vod.set('history', 'window');
  await vod.save();
  assert.deepEqual(plain(vod.asked[0].body), ['「片段保留」改為「只保留滑動視窗」：這個設定會在頻道還原成直播後生效，之後一存入新片段就會刪除滑動視窗以外的舊片段。']);
  const live = editHistory({ cfg: { history: 'all' }, mode: 'live', answer: false });
  live.set('history', 'window');
  await live.save();
  assert.deepEqual(plain(live.asked[0].body), [WINDOW_BODY]);
});

test('restoring to live asks as the channel runs: a window deletes only under on_expire', async () => {
  const ask = async (history, cleanup) => {
    const h = formsDom();
    const asked = [];
    h.ctx.confirmAction = async o => { asked.push(o); return false; };
    h.ctx.configFor = () => ({ title: '體育台' });
    h.ctx.setHistoryDefault(named('historyDefault', DEF_ALL), cleanup);
    h.setHistory(history);
    await h.ctx.restoreToLive('ch1');
    return plain(asked[0]);
  };
  const KEPT = ['頻道會重新開始擷取直播，已錄下的片段不會刪除。'], PLAIN = ['頻道會重新開始擷取直播。'];
  const shape = d => [d.body, d.warning, d.destructive];
  const WIN_WARNING = '還原後，頻道一存入新片段，滑動視窗以外的舊片段就會被刪除，無法復原。';
  const LIM_WARNING = '這個頻道設定為「有上限」：還原後約一分鐘內，超過上限的舊片段就會被刪除，無法復原。';
  for (const cleanup of ['disabled', 'on_expire']) {
    assert.deepEqual(shape(await ask({ mode: 'all' }, cleanup)), [KEPT, '', false], `all, ${cleanup}`);
    assert.deepEqual(shape(await ask({ mode: 'limited', max_age_seconds: 3600 }, cleanup)), [PLAIN, LIM_WARNING, true], `limited, ${cleanup}`);
  }
  assert.deepEqual(shape(await ask({ mode: 'window' }, 'on_expire')), [PLAIN, WIN_WARNING, true], 'window deletes under on_expire');
  assert.deepEqual(shape(await ask({ mode: 'window' }, 'disabled')), [KEPT, '', false], 'window under disabled reads as all');
  const d = await ask({ mode: 'window' }, 'on_expire');
  assert.equal(d.title, '把「體育台」還原成直播？');
  assert.equal(d.confirmLabel, '還原成直播');
});

test('the card says what a limited channel has trimmed, and when it is over its limit', () => {
  const lines = history => { const r = view(diskStatus({ history })); return [r.historyTrimmed, r.historyOver]; };
  const HIDDEN = { hidden: true, text: '' };
  assert.deepEqual(lines({ mode: 'limited', max_age_seconds: 3600, trimmed_files: 1234, trimmed_bytes: 5 * 2 ** 30 }),
    [{ hidden: false, text: '已刪除 1,234 個舊片段（5.0 GiB）' }, HIDDEN]);
  assert.deepEqual(lines({ mode: 'limited', max_bytes: 2 ** 30, over_limit: true }),
    [HIDDEN, { hidden: false, text: '容量超過上限，直播視窗內的片段不會刪除' }]);
  assert.deepEqual(lines({ mode: 'limited', max_bytes: 2 ** 30, trimmed_files: 3, trimmed_bytes: 300, over_limit: true }).map(r => r.hidden), [false, false]);
  assert.deepEqual(lines({ mode: 'limited', max_bytes: 2 ** 30, trimmed_files: 0, trimmed_bytes: 0 }), [HIDDEN, HIDDEN], 'zero counters show nothing');
  assert.deepEqual(lines({ mode: 'limited', max_bytes: 2 ** 30 }), [HIDDEN, HIDDEN], 'no counters yet');
  for (const mode of ['all', 'window']) {
    assert.deepEqual(lines({ mode, trimmed_files: 9, trimmed_bytes: 9, over_limit: true }), [HIDDEN, HIDDEN], `${mode} shows neither`);
  }
  assert.deepEqual(view(diskStatus()).historyTrimmed, HIDDEN, 'a status without history');
  assert.deepEqual(view(diskStatus()).historyOver, HIDDEN);

  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  assert.match(templateHTML(html, 'channelCardTpl'), /data-f="historyTrimmed"[^>]*>.*\n\s*<\/div>\s*<p class="note warn" data-f="historyOver"/);
});

// What the forms submit: every enabled text control, as FormData gives them.
const ELEMENT_FORM_DATA = class {
  constructor(f) { this.f = f; }
  entries() { return Object.entries(this.f.elements).filter(([, e]) => !e.disabled && typeof e.value === 'string').map(([k, e]) => [k, e.value]); }
};
const historyOfForm = (h, prefix) => {
  const el = h.node(`${prefix}Form`).elements;
  return [el.history.value, el.history_max_age.value, el.history_max_bytes.value];
};
const optionValues = (h, prefix) => h.node(`${prefix}History`).options.map(o => o.value);
// An add form for a gateway whose default is def (null: the disk answer is not in), opened.
function addHistory(def) {
  const h = formsDom({ FormData: ELEMENT_FORM_DATA });
  if (def) h.ctx.setHistoryDefault(named('historyDefault', def), 'disabled');
  h.ctx.openAdd();
  h.node('addForm').elements.title.value = 'T';
  const choose = (name, value) => {
    h.node('addForm').elements[name].value = value;
    if (name === 'history') h.node('addHistory').listeners.change();
    else h.node('addHistoryLimits').listeners.input();
  };
  return { h, choose, body: () => plain(h.calls.at(-1).args[0]) };
}

test('the add form starts on the explicit option the gateway default amounts to, and sends it', () => {
  const cases = [
    [DEF_ALL, ['all', '', ''], true],
    [DEF_LIMITED, ['limited', '168h', '500GiB'], false],
    [H('limited', '90m'), ['limited', '90m', ''], false],
    [H('limited', '', '1536MiB'), ['limited', '', '1536MiB'], false],
    [H('window'), ['window', '', ''], true],
  ];
  for (const [def, want, hidden] of cases) {
    const { h, body } = addHistory(def);
    const name = JSON.stringify(def);
    assert.deepEqual(historyOfForm(h, 'add'), want, name);
    assert.equal(h.node('addHistoryLimits').hidden, hidden, `${name}: limits shown for limited alone`);
    assert.deepEqual(optionValues(h, 'add'), ['all', 'limited', 'window'], `${name}: no inherit option once the default is known`);
    h.submit('addForm');
    const sent = body();
    assert.deepEqual([sent.history, sent.history_max_age, sent.history_max_bytes], want.map(v => v || undefined), `${name}: the body names the choice`);
  }
});

test('an add form opened before the gateway default is known offers the fallback, then follows the default until the operator chooses', () => {
  const { h, choose, body } = addHistory(null);
  assert.deepEqual(optionValues(h, 'add'), ['', 'all', 'limited', 'window']);
  assert.equal(h.node('addHistory').options[0].textContent, '依 gateway 預設');
  assert.deepEqual(historyOfForm(h, 'add'), ['', '', ''], 'it claims no mode');
  h.submit('addForm');
  assert.equal('history' in body(), false, 'and sends none');
  h.calls[0].reject(new Error('offline'));

  h.ctx.setHistoryDefault(named('historyDefault', DEF_LIMITED), 'disabled');
  assert.deepEqual(historyOfForm(h, 'add'), ['limited', '168h', '500GiB'], 'untouched: the default arrives into the form');
  assert.deepEqual(optionValues(h, 'add'), ['all', 'limited', 'window'], 'and the fallback goes');
  assert.equal(h.node('addHistoryLimits').hidden, false);

  // An operator who chose keeps the choice; only the fallback goes.
  const chosen = addHistory(null);
  chosen.choose('history', 'window');
  chosen.h.ctx.setHistoryDefault(named('historyDefault', DEF_LIMITED), 'disabled');
  assert.deepEqual(historyOfForm(chosen.h, 'add'), ['window', '', '']);
  assert.deepEqual(optionValues(chosen.h, 'add'), ['all', 'limited', 'window']);
  // One who went back to the fallback has chosen nothing.
  const back = addHistory(null);
  back.choose('history', 'window'); back.choose('history', '');
  back.h.ctx.setHistoryDefault(named('historyDefault', DEF_ALL), 'disabled');
  assert.deepEqual(historyOfForm(back.h, 'add'), ['all', '', '']);
  const typed = addHistory(null);
  typed.choose('history', 'limited'); typed.choose('history_max_age', '2h');
  typed.h.ctx.setHistoryDefault(named('historyDefault', DEF_ALL), 'disabled');
  assert.deepEqual(historyOfForm(typed.h, 'add'), ['limited', '2h', '']);
  // Same mode as the default, limits typed over its: the typing stays.
  const retyped = addHistory(DEF_LIMITED);
  retyped.choose('history_max_age', '3h');
  retyped.h.ctx.setHistoryDefault(named('historyDefault', DEF_LIMITED), 'disabled');
  assert.deepEqual(historyOfForm(retyped.h, 'add'), ['limited', '3h', '500GiB'], 'a limit typed counts as choosing');
});

test('a kept add draft keeps its choice across a refresh of the default; a created channel starts the next form from the default', async () => {
  const { h, choose } = addHistory(DEF_ALL);
  choose('history', 'limited'); choose('history_max_age', '2h');
  h.ctx.closeAdd();
  h.ctx.openAdd();
  assert.deepEqual(historyOfForm(h, 'add'), ['limited', '2h', ''], 'the draft');
  h.ctx.setHistoryDefault(named('historyDefault', H('window')), 'disabled');
  assert.deepEqual(historyOfForm(h, 'add'), ['limited', '2h', ''], 'a refresh of the default does not overwrite it');
  assert.equal(h.node('addHistoryLimits').hidden, false);

  const p = h.submit('addForm');
  h.calls[0].resolve({ id: 'n', title: 'T' }); await p;
  assert.deepEqual(historyOfForm(h, 'add'), ['window', '', ''], 'after a create the next form starts from the default');
  assert.equal(h.node('addHistoryLimits').hidden, true);
  assert.deepEqual([h.node('addForm').elements.history_max_age.disabled, h.node('addForm').elements.history_max_bytes.disabled], [true, true]);
});

test('the edit form of an inheriting channel shows what is in effect, and an untouched save asks nothing and sends it explicitly', async () => {
  for (const [def, want] of [[DEF_ALL, ['all', '', '']], [DEF_LIMITED, ['limited', '168h', '500GiB']], [H('limited', '90m'), ['limited', '90m', '']], [H('window'), ['window', '', '']]]) {
    const t = editHistory({ cfg: {}, def });
    const name = JSON.stringify(def);
    assert.deepEqual(historyOfForm(t.h, 'edit'), want, name);
    assert.equal(t.h.node('editHistoryLimits').hidden, want[0] !== 'limited', name);
    assert.equal(t.h.node('editRestartNote').hidden, true, `${name}: no restart for what is in effect already`);
    assert.deepEqual(optionValues(t.h, 'edit'), ['all', 'limited', 'window'], name);
    const p = t.save();
    assert.equal(t.asked.length, 0, `${name}: no confirmation`);
    assert.equal(t.h.calls.length, 1, 'the request goes at once');
    const sent = plain(t.h.calls[0].args[1]);
    assert.deepEqual([sent.history, sent.history_max_age || '', sent.history_max_bytes || ''], want, `${name}: saved explicitly`);
    t.h.calls[0].resolve({}); await p;
  }
  // Changing the mode still asks, as for an explicit channel.
  const t = editHistory({ cfg: {}, def: DEF_ALL, answer: false });
  t.set('history', 'limited'); t.set('history_max_age', '1h');
  await t.save();
  assert.equal(t.asked.length, 1);
  assert.equal(t.asked[0].title, '儲存「體育台」並刪除舊片段？');
  // A channel with its own setting shows it, whatever the default is.
  const own = editHistory({ cfg: { history: 'window' }, def: DEF_LIMITED });
  assert.deepEqual(historyOfForm(own.h, 'edit'), ['window', '', '']);
  const lim = editHistory({ cfg: { history: 'limited', history_max_bytes: '1GiB' }, def: DEF_ALL });
  assert.deepEqual(historyOfForm(lim.h, 'edit'), ['limited', '', '1GiB']);
});

test('an edit form opened before the default is known keeps the fallback and sends no mode, then shows the default once it arrives', async () => {
  const h = formsDom({ config: { title: 'T' }, FormData: ELEMENT_FORM_DATA });
  h.ctx.openEdit('a');
  assert.deepEqual(optionValues(h, 'edit'), ['', 'all', 'limited', 'window']);
  assert.deepEqual(historyOfForm(h, 'edit'), ['', '', '']);
  h.ctx.setHistoryDefault(named('historyDefault', DEF_LIMITED), 'disabled');
  assert.deepEqual(historyOfForm(h, 'edit'), ['limited', '168h', '500GiB']);
  assert.equal(h.node('editHistoryLimits').hidden, false);
  assert.deepEqual(optionValues(h, 'edit'), ['all', 'limited', 'window']);
  assert.equal(h.node('editRestartNote').hidden, true);
  h.ctx.closeEdit();

  // Chosen before the answer: the choice stays.
  const c = formsDom({ config: { title: 'T' }, FormData: ELEMENT_FORM_DATA });
  c.ctx.openEdit('a');
  c.node('editForm').elements.history.value = 'window';
  c.node('editHistory').listeners.change();
  c.ctx.setHistoryDefault(named('historyDefault', DEF_LIMITED), 'disabled');
  assert.deepEqual(historyOfForm(c, 'edit'), ['window', '', '']);
  assert.deepEqual(optionValues(c, 'edit'), ['all', 'limited', 'window']);

  // Saved before the answer: nothing is claimed.
  const s = formsDom({ config: { title: 'T' }, FormData: ELEMENT_FORM_DATA });
  s.ctx.openEdit('a');
  const p = s.submit('editForm');
  assert.equal(plain(s.calls[0].args[1]).history, '', 'inherit, as before');
  s.calls[0].resolve({}); await p;
});

test('the touched flag is cleared when the next edit form opens and after a create, so a changed default reaches them', async () => {
  // With the default unknown the select reads empty and a late default fills it
  // whatever the flag says, so the flag shows only when the default changes
  // under a form that holds a value.
  const all = named('historyDefault', DEF_ALL), limited = named('historyDefault', DEF_LIMITED);
  const h = formsDom({ config: { title: 'T' }, FormData: ELEMENT_FORM_DATA });
  h.ctx.setHistoryDefault(all, 'disabled');
  h.ctx.openEdit('a');
  h.node('editForm').elements.history.value = 'window';
  h.node('editHistory').listeners.change(); // A is touched
  h.ctx.closeEdit();
  h.ctx.openEdit('b'); // inheriting too, nothing touched
  assert.deepEqual(historyOfForm(h, 'edit'), ['all', '', '']);
  h.ctx.setHistoryDefault(limited, 'disabled');
  assert.deepEqual(historyOfForm(h, 'edit'), ['limited', '168h', '500GiB'], 'B is not treated as touched');
  h.ctx.closeEdit();

  // The add form: chosen and created, then the default changes under the fresh form.
  const a = addHistory(DEF_ALL);
  a.choose('history', 'window');
  const p = a.h.submit('addForm');
  a.h.calls[0].resolve({ id: 'n', title: 'T' }); await p;
  assert.deepEqual(historyOfForm(a.h, 'add'), ['all', '', '']);
  a.h.ctx.setHistoryDefault(limited, 'disabled');
  assert.deepEqual(historyOfForm(a.h, 'add'), ['limited', '168h', '500GiB'], 'the new add form is untouched');
});

test('the restart note compares the history as the server does: parsed, and against the default', () => {
  const note = (cfg, edit, def = DEF_ALL) => {
    const h = formsDom({
      config: { title: 'T', ...cfg },
      restartFields: ['history', 'history_max_age', 'history_max_bytes'],
    });
    h.ctx.setHistoryDefault(named('historyDefault', def), 'disabled');
    h.ctx.openEdit('a');
    const form = h.node('editForm');
    Object.entries(edit).forEach(([k, v]) => { form.elements[k].value = v; });
    form.listeners.input();
    const n = h.node('editRestartNote');
    return n.hidden ? null : n.textContent;
  };
  assert.equal(note({ history: 'limited', history_max_age: '60m' }, { history_max_age: '1h' }), null, '60m is 1h');
  assert.equal(note({ history: 'limited', history_max_bytes: '1GiB' }, { history_max_bytes: '1024MiB' }), null, 'sizes parse too');
  assert.equal(note({ history: 'limited', history_max_age: '1h', history_max_bytes: '0' }, { history_max_bytes: '' }), null, '0 and empty alike');
  assert.equal(note({}, { history: 'all' }), null, 'inherit to the default spelled out');
  assert.equal(note({ history: 'all' }, { history: '' }), null, 'and back');
  assert.equal(note({}, { history: 'limited', history_max_age: '168h', history_max_bytes: '500GiB' }, DEF_LIMITED), null, 'inherit to the same limited default');
  assert.equal(note({ history: 'limited', history_max_age: '168h', history_max_bytes: '500GiB' }, { history: '' }, DEF_LIMITED), null);
  assert.match(note({ history: 'limited', history_max_age: '1h' }, { history_max_age: '2h' }), /^儲存後會重啟此頻道（最長保存時間 已變更），播放會短暫中斷。$/);
  assert.match(note({ history: 'limited', history_max_bytes: '1GiB' }, { history_max_bytes: '2GiB' }), /容量上限/);
  assert.match(note({}, { history: 'window' }), /片段保留 已變更/);
  assert.match(note({}, { history: '' }, DEF_ALL) || 'none', /none/);
  assert.match(note({ history: 'all' }, { history: '' }, DEF_LIMITED), /片段保留/, 'inherit that resolves to another mode is a change');
  assert.equal(note({ history: 'all', history_max_age: '0', history_max_bytes: '0' }, { history_max_age: '' }), null, 'a zero limit under all is no limit');
  assert.equal(note({ history: 'all' }, { history_max_age: '0s', history_max_bytes: '0B' }), null, 'and a limit typed under all is hidden, not a change');
  assert.match(note({ history: 'limited', history_max_age: 'banana' }, { history_max_age: '1h' }), /最長保存時間/, 'unparsable falls back to the spellings, as the server does');
});

test('a confirmation paints above the drawers, which the edit form opens it over', () => {
  const css = fs.readFileSync(`${__dirname}/static/admin/admin.css`, 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
  const z = sel => Number(new RegExp(`${sel.replace(/\./g, '\\.')}\\s*\\{[^}]*z-index:\\s*(\\d+)`).exec(css)?.[1]);
  assert.ok(z('.drawer-overlay.dialog') > z('.drawer-overlay'), 'same height, the drawer after it in the page would cover the question');
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  assert.match(html, /class="drawer-overlay dialog" id="confirmOverlay"/);
});

test('the very first failed poll replaces the loading placeholder; later ones do not', async () => {
  const h = pollerRig();
  const first = h.poller.start();
  h.requests[0].reject(new Error('HTTP 502')); await first;
  assert.deepEqual(h.outages, [['load-failed', 'gateway 回應異常（HTTP 502）']], 'before anything loaded, the list alone says it');

  const ok = h.fire(5000);
  h.requests[1].resolve(polled); await ok;
  const again = h.fire(2000);
  h.requests[2].reject(new Error('HTTP 502')); await again;
  assert.equal(h.outages.filter(([kind]) => kind === 'load-failed').length, 1, 'once something has loaded, the list stays');
  assert.deepEqual(h.outages.slice(1), [['toast', 'gateway 回應異常（HTTP 502），將持續重試…']], 'and the outage goes to the toast');
});

test('summary colours appear only above zero', () => {
  const sum = (running, degraded) => dashboard.summaryView({
    total: 2, running, degraded, bytesPerSec: 0, bytes: 0,
    live: 0, ingesting: 0, vod: 0, stopped: 0,
  });
  const idle = sum(0, 0);
  assert.equal(idle.running.hot, false);
  assert.equal(idle['count.degraded'].hot, false);
  const busy = sum(2, 1);
  assert.equal(busy.running.hot, true);
  assert.equal(busy['count.degraded'].hot, true);
});

test('the summary says counts, rate and storage as text, each a figure and its unit', () => {
  const v = dashboard.summaryView({
    total: 1234, running: 2, degraded: 2, bytesPerSec: 2048, bytes: 1024,
    live: 1, ingesting: 0, vod: 1, stopped: 0,
  });
  assert.deepEqual([v.total.text, v.running.text, v.throughput.text, v.stored.text], ['1,234', '2', '2.0 KiB/s', '1.0 KiB']);
  assert.equal(v['count.live'].text, '1');
  assert.equal(v['count.stopped'].text, '0');
  const none = dashboard.summaryView({ total: 0, running: 0, degraded: 0, bytesPerSec: 0, bytes: 0, live: 0, ingesting: 0, vod: 0, stopped: 0 });
  assert.equal(none.throughput.text, '—');
  assert.equal(none.stored.text, '—');
});

test('the page leaves validation to the server, labels briefly, and stacks a header row on a phone', () => {
  const dir = `${__dirname}/static/admin`;
  const html = fs.readFileSync(`${dir}/index.html`, 'utf8');
  // A field the browser checks itself reports in the browser's own bubble;
  // an empty source URL has to read like any other error from the server.
  assert.doesNotMatch(html, /\s(required|pattern|minlength|maxlength)[\s=>]/);
  assert.match(html, /name="source_url"[^>]* aria-required="true"/);
  // A label names its field; what the field does is the hint under it.
  const labels = [...html.matchAll(/<label[^>]*>([^<]*)/g)].map(m => m[1].trim()).filter(Boolean);
  assert.ok(labels.includes('音訊'));
  for (const label of labels) assert.ok(label.length <= 16, `the label ${JSON.stringify(label)} is a sentence`);
  assert.match(html, /id="exportAudio"><\/div>\s*<span class="hint">[^<]*內嵌音訊/);
  // On a phone a header's name has the row to itself.
  const css = fs.readFileSync(`${dir}/admin.css`, 'utf8');
  const phone = css.slice(css.indexOf('@media (max-width: 760px)'), css.indexOf('@media (max-width: 360px)'));
  assert.match(phone, /\.header-row \{ grid-template-columns: minmax\(0, 1fr\) var\(--h-touch\);/);
  assert.match(phone, /\.header-row \.hdr-name \{ grid-column: 1 \/ -1; \}/);
});

test('the page has a place for every summary figure and filter count, and no other', () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const keys = Object.keys(dashboard.summaryView(cardViewModule.summarize({})));
  const sums = [...html.matchAll(/data-sum="([\w.]+)"/g)].map(m => m[1]);
  const counts = [...html.matchAll(/data-count="(\w+)"/g)].map(m => `count.${m[1]}`);
  assert.deepEqual([...sums, ...counts].sort(), keys.sort());
  // What needs attention is the list's first group, not a figure up here.
  assert.equal(/data-sum-tile|degradedTile/.test(html), false);
});

// dialog.js on a page it shares with the other users, with the real overlay.js.
function dialogDom(page = overlayPage()) {
  const els = {};
  const el = id => (els[id] ||= page.overlays[id] || Object.assign(fakeEl(), { dataset: {}, id }));
  const document = Object.assign(Object.create(page.document), { getElementById: el, createElement: fakeEl });
  const ctx = domHarness('dialog.js', { document, imports: { './overlay.js': page.overlayNs } });
  ctx.initDialog();
  return {
    ctx, el, page,
    ask: () => ctx.confirmAction({ title: 'T', body: ['a', 'b'], warning: 'w', confirmLabel: '重啟', destructive: true }),
    click: target => el('confirmOverlay').listeners.click({ target }),
    button: kind => ({ closest: sel => (sel === '[data-confirm]' ? { dataset: { confirm: kind } } : null) }),
  };
}

test('each overlay opens on top with focus in place, and Escape and a click on its backdrop run its own close', async () => {
  const page = overlayPage();
  const forms = formsDom({ page }), exp = exportsDom({ page }), dialog = dialogDom(page);
  let pending;
  const cases = {
    addOverlay: {
      open: () => forms.ctx.openAdd(), focus: () => page.overlays.addOverlay.field,
      after: () => { assert.equal(forms.node('addForm').resets, 0, 'closing the add drawer keeps what was typed'); },
    },
    editOverlay: {
      open: () => forms.ctx.openEdit('a'), focus: () => page.overlays.editOverlay.field,
      after: async () => { await forms.submit('editForm'); assert.equal(forms.calls.length, 0, 'closeEdit ran: nothing is being edited'); },
    },
    deleteOverlay: {
      open: () => forms.ctx.deleteChannel('c'), focus: () => page.overlays.deleteOverlay.safe,
      after: async () => { await forms.submit('deleteForm'); assert.equal(forms.calls.length, 0, 'closeDelete ran: nothing is being deleted'); },
    },
    confirmOverlay: {
      open: () => { pending = dialog.ask(); }, focus: () => page.overlays.confirmOverlay.safe,
      after: async () => { assert.equal(await pending, false, 'the dialog answers no'); },
    },
    exportOverlay: {
      open: () => exp.ctx.openExport('ch'), focus: () => exp.closeButton,
      after: async () => {
        exp.calls[exp.calls.length - 1].resolve(answer());
        await new Promise(r => setImmediate(r));
        assert.equal(page.overlays.exportOverlay.classList.contains('open'), false, 'drawer.close() ran: a late answer does not reopen it');
      },
    },
  };
  for (const [id, c] of Object.entries(cases)) {
    for (const way of ['Escape', 'a click on the backdrop']) {
      const trigger = page.onPage('trigger');
      page.document.activeElement = trigger;
      c.open();
      assert.deepEqual(page.openIds(), [id], `${id} is the top overlay`);
      assert.deepEqual(page.inertIds(), page.inertExcept(id), `${id}: the page behind is inert`);
      assert.equal(page.document.activeElement, c.focus(), `${id} takes focus`);
      if (way === 'Escape') page.press('Escape'); else page.click(page.overlays[id]);
      assert.deepEqual(page.openIds(), [], `${id} closes on ${way}`);
      assert.deepEqual(page.inertIds(), []);
      assert.equal(page.document.activeElement, trigger, `${id} gives focus back`);
      await c.after();
    }
  }
});

test('Escape closes one overlay at a time, the Export drawer under an edit drawer last', () => {
  const page = overlayPage();
  const edit = formsDom({ page }), exp = exportsDom({ page });
  exp.ctx.openExport('ch');
  edit.ctx.openEdit('a');
  assert.deepEqual(page.openIds(), ['editOverlay', 'exportOverlay']);
  page.press('Escape');
  assert.deepEqual(page.openIds(), ['exportOverlay'], 'one Escape closes only the edit drawer');
  assert.equal(page.document.activeElement, exp.closeButton, 'and the Export drawer has focus again');
  page.press('Escape');
  assert.deepEqual(page.openIds(), []);
});

test('the confirm dialog resolves on its buttons, and a second request answers the first with no', async () => {
  const d = dialogDom();
  const { el, ask, click, button, page } = d;
  const trigger = page.onPage('trigger');
  page.document.activeElement = trigger;

  let answer = ask();
  assert.equal(el('confirmOverlay').classList.contains('open'), true);
  assert.equal(el('confirmOk').textContent, '重啟');
  assert.equal(el('confirmOk').classList.contains('btn-destructive'), true);
  assert.deepEqual(el('confirmBody').children.map(p => p.textContent), ['a', 'b', 'w']);
  assert.deepEqual(el('confirmBody').children.map(p => p.className), ['', '', 'note warn'], 'the warning is the boxed one');
  click(button('ok'));
  assert.equal(await answer, true);
  assert.equal(el('confirmOverlay').classList.contains('open'), false);

  answer = ask();
  click(button('cancel'));
  assert.equal(await answer, false);

  // A request while one is unanswered answers it no and reuses the dialog;
  // focus still goes back to what had it before the first.
  page.document.activeElement = trigger;
  const first = ask();
  const second = ask();
  assert.equal(await first, false);
  assert.deepEqual(page.openIds(), ['confirmOverlay']);
  click(button('ok'));
  assert.equal(await second, true);
  assert.equal(page.document.activeElement, trigger);
});

test('a field error on a radio group marks its segmented box and focuses the checked option', () => {
  const h = formsDom();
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

// toast.js on a fake document, with the timers it sets recorded.
function toastDom() {
  const els = {};
  const el = id => (els[id] ||= Object.assign(fakeEl(), { id, dataset: {} }));
  el('msg').hidden = true;
  const timers = new Map();
  let next = 0;
  const ctx = domHarness('toast.js', {
    document: { getElementById: el },
    setTimeout(fn, delay) { timers.set(++next, { fn, delay }); return next; },
    clearTimeout(id) { timers.delete(id); },
  });
  return { ctx, el, timers };
}

test('the toast shows untranslated server words on their own line, and errors stay until closed', () => {
  const h = toastDom();
  h.ctx.showMsg('還原直播失敗。', 'err', { detail: 'channel is not in VOD mode' });
  assert.equal(h.el('msg').hidden, false);
  assert.equal(h.el('msgText').textContent, '還原直播失敗。');
  assert.equal(h.el('msgDetail').textContent, '詳細資訊：channel is not in VOD mode');
  assert.equal(h.el('msgDetail').hidden, false);
  assert.equal(h.timers.size, 0, 'an error has no timer: it stays until closed');

  h.ctx.showMsg('已重啟', 'ok');
  assert.equal(h.el('msgDetail').hidden, true, 'a message without detail hides the old detail line');
  assert.deepEqual([...h.timers.values()].map(t => t.delay), [4000], 'success clears itself');
});

test('poll failures read as causes, and recovery clears only the outage notice', () => {
  const reason = (err, timedOut = false) => dashboard.pollErrorText(err, timedOut);
  assert.equal(reason(new Error('x'), true), '取得頻道狀態逾時，將持續重試…');
  assert.equal(reason(new TypeError('Failed to fetch')), '無法連線到 gateway（可能正在重啟或已停止），將持續重試…');
  assert.equal(reason(Object.assign(new Error('unauthorized'), { status: 401 })), '登入已失效，正在前往登入頁…',
    'no "retrying" when the page is leaving for the login page');
  assert.equal(reason(new Error('HTTP 502')), 'gateway 回應異常（HTTP 502），將持續重試…');
  assert.equal(reason(new Error('disk on fire')), '無法取得頻道狀態：disk on fire，將持續重試…');

  const h = toastDom();
  const outage = reason(new Error('HTTP 502'));
  h.ctx.showMsg(outage, 'err', { sticky: true });
  h.ctx.clearMsgIf(outage);
  assert.equal(h.el('msg').hidden, true, 'recovery clears the outage notice');

  h.ctx.showMsg(outage, 'err', { sticky: true });
  h.ctx.showMsg('重啟失敗。', 'err', { detail: 'boom' }); // the operator acts meanwhile
  h.ctx.clearMsgIf(outage);
  assert.equal(h.el('msg').hidden, false, 'an unrelated error the operator has not read stays');
  assert.equal(h.el('msgText').textContent, '重啟失敗。');
});

test('a field error on a radio group goes after its segmented box', async () => {
  const h = formsDom();
  const form = h.node('editForm');
  form.id = 'editForm';
  const band = Object.assign(fakeEl('p'), { hidden: true });
  form.querySelector = sel => (sel === '[data-form-error]' ? band : sel.includes('submit') ? form.button : null);
  form.querySelectorAll = () => [];
  const placed = [];
  const box = { setAttribute() {}, insertAdjacentElement: (where, el) => placed.push([where, el]) };
  const described = [];
  const radio = checked => ({ checked, disabled: false, closest: () => box, focus() {}, setAttribute: (k, v) => k === 'aria-describedby' && described.push(v) });
  form.elements.source_type = [radio(true), radio(false)];
  h.ctx.showFormError(form, Object.assign(new Error('invalid channel configuration: key_mode and content_keys are fixed when'), { code: 'strands_keys', field: 'source_type' }), '無法儲存');
  assert.equal(placed.length, 1);
  assert.equal(placed[0][0], 'afterend', 'under the whole group, not inside it');
  assert.match(placed[0][1].textContent, /^入庫時解密的頻道不能改來源類型/);
  assert.deepEqual(described, ['editForm-source_type-error'], 'the checked option is described by it');
  assert.equal(band.textContent, '無法儲存：請修正「來源類型」。');
});

// ── The check on field names ────────────────────────────────────────────────

// An error named() raised on purpose is not a finding of the test around it:
// the message is taken out of violations.
const refused = fn => {
  assert.throws(fn, /has no field/);
  return violations.splice(0)[0];
};

test('named refuses a field Go does not have, in a fixture and in a read, at any depth', () => {
  assert.equal(refused(() => named('Job', { id: 'e', bogus_field: 1 })), 'Job has no field bogus_field');
  assert.equal(refused(() => named('Job', { error: { code: 'x', nope: 1 } })), 'Failure has no field nope', 'a nested struct');
  assert.equal(refused(() => named('[]Job', [{ id: 'e' }, { sized: 1 }])), 'Job has no field sized', 'a list');
  assert.equal(refused(() => named('map[string]ChannelInfo', { c: { status: { runing: true } } })), 'ChannelStatus has no field runing', 'a map, then two levels');
  const job = named('Job', { id: 'e', error: { code: 'x' }, state: 'queued' });
  assert.equal(job.id, 'e');
  assert.equal(job.error.code, 'x');
  assert.equal(refused(() => job.error.codee), 'Failure has no field codee', 'a read');
  assert.equal(refused(() => job.size), 'Job has no field size');
  const channels = named('map[string]ChannelInfo', { c: { status: { running: true, actions: ['restart'], progress: {} } } });
  assert.equal(channels.c.status.actions.includes('restart'), true, 'a list answers its own methods');
  assert.equal(refused(() => channels.c.status.progress.segments_stored_), 'ProgressStats has no field segments_stored_');
});

test('named passes null, scalars, symbols and what every object answers', () => {
  assert.equal(named('Job', null), null);
  assert.equal(named('Job', undefined), undefined);
  assert.equal(named('string', 'x'), 'x');
  const job = named('Job', { id: 'e' });
  assert.equal(job.state, undefined, 'a field Go has, absent from this value');
  assert.equal(typeof job.toString, 'function');
  assert.equal(job.constructor, Object);
  assert.equal(job.then, undefined, 'awaiting a value does not trip it');
  assert.equal(JSON.stringify(job), '{"id":"e"}');
  assert.equal(job[Symbol.toStringTag], undefined);
  assert.deepEqual([...named('[]Job', [{ id: 'a' }, { id: 'b' }])].map(j => j.id), ['a', 'b']);
});

test('the entry points the tests use hold what they are given to the names file', () => {
  const bogus = { running: true, mode: 'live', segments_stored_total: 1 };
  assert.equal(refused(() => cardView('c', {}, bogus)), 'ChannelStatus has no field segments_stored_total');
  assert.equal(refused(() => cardView('c', { sourceUrl: 'x' }, { running: true })), 'PublicConfig has no field sourceUrl');
  assert.equal(refused(() => exportDrawer.exportRowView({ id: 'e', bogus_field: 1 }, false)), 'Job has no field bogus_field');
  assert.equal(refused(() => cardViewModule.trackRowView({ rep_id: 'v', repId: 'v' })), 'TrackStats has no field repId');
  assert.equal(refused(() => cardViewModule.summarize({ c: { config: {}, status: bogus } })), 'ChannelStatus has no field segments_stored_total');
  assert.equal(refused(() => fmt.reasonText({ code: 'holes', rep: 'v' })), 'Reason has no field rep');
  assert.equal(refused(() => channelForm.channelBody({ source_type: 'dash', sourceUrl: 'x', fetch_headers: [], license_headers: [] }, { keepEmptyHeaders: false })), 'Config has no field sourceUrl');
  const cards = domHarness('cards.js', { document: {}, imports: cardsImports });
  assert.equal(refused(() => cards.renderCards(fakeEl(), { c: { config: { title: 'T' }, status: { running: true, bogus_field: 1 } } }, null)), 'ChannelStatus has no field bogus_field');
  assert.equal(refused(() => cards.renderExportRows(fakeEl(), [{ id: 'e', bogus_field: 1 }], false)), 'Job has no field bogus_field');
});

test('an answer the fake api gives is held to the call\'s answer type, even where the UI would swallow the failure', async () => {
  const calls = [];
  const request = () => { const d = deferred(); calls.push(d); return d.promise; };
  const drawer = exportDrawer.createExportDrawer({
    api: { preflight: request, start: request },
    readSelection: () => ({ video_rep: 'v' }), render() {}, notify() {}, changed() {},
  });
  drawer.open('ch');
  calls[0].resolve({ eligible: true, bogus_field: 1 });
  await tick();
  assert.deepEqual(violations.splice(0), ['Preflight has no field bogus_field']);
});

test('the add form sends a body whose names are the Config\'s', async () => {
  const bad = formsDom({ FormData: class { entries() { return [['title', 'x'], ['sourceUrl', 'y']]; } } });
  bad.ctx.openAdd();
  await assert.rejects(bad.submit('addForm'), /Config has no field sourceUrl/);
  assert.deepEqual(violations.splice(0), ['Config has no field sourceUrl']);
});

// api.js is where the page's requests are spelled and where an error body
// becomes the Error the rest of the page reads.
test('api.js calls only endpoints the Go side serves, sends each its names, and reads an error body by its names', async () => {
  const sent = [], went = [];
  let reply = { status: 200, text: '' }, parseAs = null;
  const api = domHarness('api.js', {
    window: { location: { assign: url => went.push(url) } },
    fetch: async (url, init) => {
      sent.push({ method: init.method, url, body: init.body });
      return { status: reply.status, ok: reply.status >= 200 && reply.status < 300, text: async () => reply.text };
    },
    // What api.js parses out of an answer is Go data.
    JSON: { stringify: JSON.stringify, parse: text => (parseAs ? named(parseAs, JSON.parse(text)) : JSON.parse(text)) },
  });
  const selection = { video_rep: 'v', audio_reps: ['a'], allow_holes: false };
  await api.listChannels();
  await api.createChannel({ source_url: 'u', title: 't' });
  await api.updateChannel('ch id', { source_url: 'u' });
  await api.deleteChannel('ch id');
  await api.deleteChannel('ch id', { purge: true });
  await api.restartChannel('ch id');
  await api.stopChannel('ch id');
  await api.transitionToVOD('ch id');
  await api.restoreToLive('ch id');
  await api.addKeys('ch id', ['kid:key']);
  await api.preflightExport('ch id');
  await api.startExport('ch id', selection);
  await api.listExports();
  await api.getDisk();
  await api.cancelExport('ex id');
  await api.deleteExport('ex id');
  sent.push({ method: 'GET', url: api.exportFileURL('ex id') });

  const rowOf = ({ method, url }) => names.endpoints.find(e => e.method === method
    && e.path.replace('{channelID}', 'ch%20id').replace('{exportID}', 'ex%20id') === url.split('?')[0]);
  const called = new Set();
  for (const call of sent) {
    const row = rowOf(call);
    assert.ok(row, `${call.method} ${call.url} is not an endpoint in the names file`);
    called.add(row);
    if (call.body === undefined) continue;
    assert.ok(row.request, `${call.method} ${row.path} takes no body, and api.js sends one`);
    named(row.request, JSON.parse(call.body));
  }
  assert.deepEqual(names.endpoints.filter(e => !called.has(e)).map(e => `${e.method} ${e.path}`), [],
    'endpoints the names file lists that api.js never calls');
  assert.deepEqual(JSON.parse(sent.find(c => c.url.endsWith('/keys')).body), { content_keys: ['kid:key'] });

  // An error body becomes an Error with the body's code, field and item, and
  // the HTTP status.
  parseAs = 'errorBody';
  reply = { status: 409, text: JSON.stringify({ error: 'server words', code: 'wrong_mode', field: 'source_url', item: 2 }) };
  const err = await api.restartChannel('ch id').then(() => null, e => e);
  assert.deepEqual({ message: err.message, status: err.status, code: err.code, field: err.field, item: err.item },
    { message: 'server words', status: 409, code: 'wrong_mode', field: 'source_url', item: 2 });
  // An answer that is not JSON still fails, by its status.
  parseAs = null;
  reply = { status: 502, text: '<html>' };
  assert.equal((await api.listChannels().then(() => null, e => e)).message, 'HTTP 502');
  assert.deepEqual(went, []);
  // An ended session sends the page to log in.
  reply = { status: 401, text: '' };
  await api.listChannels().then(() => null, () => null);
  assert.deepEqual(went, ['/admin/login']);
});

// The disk: what a card says its directory holds, what the page head and the
// list of leftover directories say, and how a failed call reads.
const diskStatus = (extra = {}) => ({ running: true, mode: 'live', actions: [], ...extra });

test('a card shows what its directory holds, 計算中 until it is measured, and 0 B for no Exports', () => {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const card = templateHTML(html, 'channelCardTpl');
  assert.match(card, /磁碟用量/);
  assert.match(card, /<span data-f="diskMeasuring">計算中<\/span>/);
  assert.match(card, /頻道資料 <span class="mono" data-f="diskData">/);
  assert.match(card, /Export <span class="mono" data-f="diskExport">/);

  const measured = view(diskStatus({ disk: { data_bytes: 1572864, export_bytes: 2048 } }));
  assert.deepEqual([measured.diskMeasuring, measured.diskFigures], [{ hidden: true }, { hidden: false }]);
  assert.deepEqual([measured.diskData, measured.diskExport], [{ text: '1.5 MiB' }, { text: '2.0 KiB' }]);

  const unmeasured = view(diskStatus());
  assert.deepEqual([unmeasured.diskMeasuring, unmeasured.diskFigures], [{ hidden: false }, { hidden: true }]);
  assert.equal('diskData' in unmeasured || 'diskExport' in unmeasured, false, 'no figure is written before there is one');

  const noExports = view(diskStatus({ disk: { data_bytes: 0, export_bytes: 0 } }));
  assert.deepEqual([noExports.diskMeasuring, noExports.diskData, noExports.diskExport], [{ hidden: true }, { text: '0 B' }, { text: '0 B' }]);

  // 已存 is what the channel wrote since it started, and keeps its own place.
  const both = view(diskStatus({ progress: { segments_stored: 1, bytes_stored: 5000 }, disk: { data_bytes: 900000, export_bytes: 0 } }));
  assert.deepEqual([both.statBytes, both.diskData], [{ text: '4.9' }, { text: '879 KiB' }]);

  // On the page's own templates: measuring becomes the figures, and back.
  const nodes = cardTemplates(html);
  const cards = domHarness('cards.js', { document: { getElementById: id => nodes[id], createElement: fakeEl }, imports: cardsImports });
  const list = fakeEl();
  const draw = status => cards.renderCards(list, plain({ c: { config: { title: 'T' }, status } }), null);
  const ref = name => list.children.find(c => c.dataset && c.dataset.channelId === 'c').querySelectorAll().find(r => r.dataset.f === name);
  draw(diskStatus());
  assert.deepEqual([ref('diskMeasuring').hidden, ref('diskFigures').hidden], [false, true]);
  draw(diskStatus({ disk: { data_bytes: 2048, export_bytes: 0 } }));
  assert.deepEqual([ref('diskMeasuring').hidden, ref('diskFigures').hidden, ref('diskData').textContent, ref('diskExport').textContent],
    [true, false, '2.0 KiB', '0 B']);
});

test('the page head says what the disk holds and has free, and 未知 where it cannot say', () => {
  const { diskView } = dashboard;
  const known = diskView({ free_bytes: 120 * 2 ** 30, total_bytes: 500 * 2 ** 30, used_bytes: 3 * 2 ** 30, leftovers: [] });
  assert.deepEqual([known.used.text, known.free.text, known.leftovers], ['3.0 GiB', '120 GiB / 500 GiB', []]);
  // A host that cannot report its filesystem still has the gateway's own figure.
  const noFree = diskView({ used_bytes: 1024, leftovers: [] });
  assert.deepEqual([noFree.used.text, noFree.free.text], ['1.0 KiB', '未知']);
  // A full disk is a figure, not an unknown one.
  assert.equal(diskView({ free_bytes: 0, total_bytes: 1024, used_bytes: 0, leftovers: [] }).free.text, '0 B / 1.0 KiB');
  // A failed call knows neither.
  const failed = diskView(null);
  assert.deepEqual([failed.used.text, failed.free.text, failed.leftovers], ['未知', '未知', []]);

  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  assert.match(html, /id="diskUsed">–<\/span>磁碟已用/);
  assert.match(html, /id="diskFree">–<\/span>磁碟剩餘/);
});

function diskDom() {
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  const declared = new Set([...html.matchAll(/\bid="([^"]+)"/g)].map(m => m[1]));
  const nodes = new Map(Object.entries(cardTemplates(html)));
  const node = id => {
    if (!declared.has(id)) throw new Error(`index.html declares no element with id ${id}`);
    if (!nodes.has(id)) nodes.set(id, fakeEl());
    return nodes.get(id);
  };
  const document = { getElementById: node, createElement: fakeEl };
  const cards = domHarness('cards.js', { document, imports: cardsImports });
  const disk = domHarness('disk.js', { document, imports: { './cards.js': cards, './dashboard.mjs': dashboard } });
  const rowsOf = () => node('leftoverList').children.map(li => Object.fromEntries(li.querySelectorAll().map(r => [r.dataset.f, r.textContent])));
  return { disk, node, rowsOf, rowEls: () => node('leftoverList').children };
}
const diskAnswer = (leftovers, extra = {}) => ({ free_bytes: 2048, total_bytes: 4096, used_bytes: 1024, leftovers, ...extra });

test('the leftover list is hidden when empty, and shows each directory with its data and Export apart only when both exist', () => {
  const h = diskDom();
  h.disk.renderDisk(diskAnswer([]));
  assert.equal(h.node('leftovers').hidden, true);
  assert.deepEqual([h.node('diskUsed').textContent, h.node('diskFree').textContent], ['1.0 KiB', '2.0 KiB / 4.0 KiB']);

  h.disk.renderDisk(diskAnswer([
    { name: 'old-a', data_bytes: 1048576, export_bytes: 0 },
    { name: 'old-b', data_bytes: 0, export_bytes: 2048 },
    { name: 'old-c', data_bytes: 1536, export_bytes: 1048576 },
    { name: 'old-d', data_bytes: 0, export_bytes: 0 },
  ]));
  assert.equal(h.node('leftovers').hidden, false);
  assert.deepEqual(h.rowsOf(), [
    { name: 'old-a', size: '1.0 MiB' },
    { name: 'old-b', size: 'Export 2.0 KiB' },
    { name: 'old-c', size: '資料 1.5 KiB · Export 1.0 MiB' },
    { name: 'old-d', size: '0 B' },
  ]);
  assert.match(fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8'), /<h2>已刪除頻道留下的資料<\/h2>/);
});

test('a leftover directory name is shown as text, and a row is reused while its directory stays', () => {
  const h = diskDom();
  const hostile = '<b>&"';
  h.disk.renderDisk(diskAnswer([{ name: hostile, data_bytes: 10, export_bytes: 0 }, { name: 'z', data_bytes: 1, export_bytes: 0 }]));
  const [first] = h.rowEls();
  const name = first.querySelectorAll().find(r => r.dataset.f === 'name');
  assert.equal(name.textContent, hostile);
  assert.equal(name.children.length, 0, 'no markup was made from the name');

  h.disk.renderDisk(diskAnswer([{ name: hostile, data_bytes: 2048, export_bytes: 0 }]));
  assert.equal(h.rowEls().length, 1, 'a directory that is gone loses its row');
  assert.equal(h.rowEls()[0], first);
  assert.deepEqual(h.rowsOf(), [{ name: hostile, size: '2.0 KiB' }]);
});

test('a failed disk call reads 未知 and hides the leftovers, and does not touch the channel cards', () => {
  const h = diskDom();
  h.disk.renderDisk(diskAnswer([{ name: 'old', data_bytes: 1, export_bytes: 0 }]));
  h.disk.renderDisk(null);
  assert.deepEqual([h.node('diskUsed').textContent, h.node('diskFree').textContent, h.node('leftovers').hidden], ['未知', '未知', true]);
  assert.equal(h.rowEls().length, 0);
  // The next good answer brings it all back.
  h.disk.renderDisk(diskAnswer([{ name: 'old', data_bytes: 1, export_bytes: 0 }]));
  assert.deepEqual([h.node('diskUsed').textContent, h.node('leftovers').hidden, h.rowEls().length], ['1.0 KiB', false, 1]);
});

// Low free space: the notice under the page head, and the card of a channel
// whose ingest is held.
const lowSpace = (state, extra = {}) => ({ state, warn_bytes: 10 * 2 ** 30, stop_bytes: 2 * 2 ** 30, resume_at_bytes: 4 * 2 ** 30,
  ...(state === 'ok' ? {} : { since: '2026-12-08T10:15:00Z' }), ...extra });
const lowNote = (disk) => {
  const h = diskDom();
  h.disk.renderDisk(disk);
  return { shown: !h.node('lowSpaceNote').hidden, text: h.node('lowSpaceNote').textContent, cls: h.node('lowSpaceNote').className };
};

test('the low-space notice is hidden while the space is fine, absent, or the disk call failed', () => {
  const { diskView } = dashboard;
  assert.deepEqual(diskView(diskAnswer([], { low_space: lowSpace('ok') })).lowSpace, { hidden: true });
  assert.deepEqual(diskView(diskAnswer([])).lowSpace, { hidden: true }, 'an answer without low_space');
  assert.deepEqual(diskView(null).lowSpace, { hidden: true });
  assert.match(fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8'), /<p class="note warn" id="lowSpaceNote" role="status" hidden><\/p>/);
  assert.equal(lowNote(diskAnswer([], { low_space: lowSpace('ok') })).shown, false);
  assert.equal(lowNote(diskAnswer([])).shown, false);
  assert.equal(lowNote(null).shown, false);
});

test('below the warn level the notice warns with the free space and the level, in the warning tone', () => {
  const GiB = 2 ** 30;
  const warn = lowNote(diskAnswer([], { free_bytes: 6 * GiB, total_bytes: 100 * GiB, low_space: lowSpace('warn') }));
  assert.deepEqual(warn, { shown: true, text: '磁碟空間偏低：剩餘 6.0 GiB，低於警告門檻 10 GiB', cls: 'note warn' });
  // The stop level being off does not change it.
  assert.equal(lowNote(diskAnswer([], { free_bytes: 6 * GiB, low_space: lowSpace('warn', { stop_bytes: 0, resume_at_bytes: 0 }) })).text,
    '磁碟空間偏低：剩餘 6.0 GiB，低於警告門檻 10 GiB');
  // A host that cannot say what is free leaves that part out.
  assert.equal(lowNote({ used_bytes: 1, leftovers: [], low_space: lowSpace('warn') }).text, '磁碟空間偏低：低於警告門檻 10 GiB');
});

test('with ingest held the notice says so, that content stays and nothing is deleted, and when it resumes, in the error tone', () => {
  const GiB = 2 ** 30;
  const held = lowNote(diskAnswer([], { free_bytes: 1.5 * GiB, total_bytes: 100 * GiB, low_space: lowSpace('held') }));
  assert.deepEqual(held, {
    shown: true, cls: 'note err',
    text: '磁碟空間不足（剩餘 1.5 GiB），所有頻道已暫停擷取。已存內容仍可播放，不會刪除任何資料。剩餘空間回到 4.0 GiB 後自動恢復。',
  });
  // The warn level being off does not change it.
  assert.equal(lowNote(diskAnswer([], { free_bytes: 1.5 * GiB, low_space: lowSpace('held', { warn_bytes: 0 }) })).text, held.text);

  // The notice follows the state: held, back to warn, then gone, and a failed call hides it.
  const h = diskDom();
  const note = h.node('lowSpaceNote');
  const draw = (state, free) => h.disk.renderDisk(diskAnswer([], { free_bytes: free * GiB, low_space: lowSpace(state) }));
  draw('held', 1);
  assert.deepEqual([note.hidden, note.className], [false, 'note err']);
  draw('warn', 6);
  assert.deepEqual([note.hidden, note.className, /^磁碟空間偏低/.test(note.textContent)], [false, 'note warn', true]);
  draw('ok', 50);
  assert.equal(note.hidden, true);
  draw('held', 1);
  h.disk.renderDisk(null);
  assert.equal(note.hidden, true);
});

test('a card says its ingest is held for low disk space and since when, and keeps its mode badge and group', () => {
  const since = '2026-12-08T10:15:00Z';
  const hold = (extra = {}) => ({ reason: 'low_disk_space', since, free_bytes: 1, resume_at_bytes: 2, ...extra });
  const html = fs.readFileSync(`${__dirname}/static/admin/index.html`, 'utf8');
  assert.match(templateHTML(html, 'channelCardTpl'), /<p class="note warn" data-f="ingestHold" hidden><\/p>/);

  const plainCard = view(diskStatus());
  assert.deepEqual(plainCard.ingestHold, { hidden: true }, 'no hold, nothing shown');

  const when = fmt.shortTime(since);
  assert.match(when, /^\d\d-\d\d \d\d:\d\d$/);
  const held = view(diskStatus({ ingest_hold: hold() }));
  assert.deepEqual(held.ingestHold, { hidden: false, text: `擷取暫停：磁碟空間不足（自 ${when} 起）` });
  assert.deepEqual([held.modeBadge.text, held.liveDot.hidden], ['直播', false], 'the mode is still shown');
  const ingesting = view(diskStatus({ mode: 'static_ingesting', ingest_hold: hold() }));
  assert.deepEqual([ingesting.modeBadge.text, ingesting.ingestHold.hidden], ['下載中', false]);

  // A reason the page has no words for still reads as held; a missing since is left out.
  assert.equal(view(diskStatus({ ingest_hold: hold({ reason: 'something_new' }) })).ingestHold.text, `擷取暫停（自 ${when} 起）`);
  assert.equal(view(diskStatus({ ingest_hold: hold({ since: undefined }) })).ingestHold.text, '擷取暫停：磁碟空間不足');

  // It is not a fault of the channel: not degraded, not in 需要處理, not counted as 異常.
  const status = diskStatus({ ingest_hold: hold() });
  assert.equal(cardViewModule.isDegraded(status), false);
  assert.equal(cardView('c', {}, status).root.degraded, '');
  assert.deepEqual(plain(cardViewModule.groupChannels({ c: { config: {}, status } })).map(g => g.key), ['healthy']);
  assert.equal(cardViewModule.summarize({ c: { config: {}, status } }).degraded, 0);

  // On the page's own templates: the box shows while the hold lasts and goes after.
  const nodes = cardTemplates(html);
  const cards = domHarness('cards.js', { document: { getElementById: id => nodes[id], createElement: fakeEl }, imports: cardsImports });
  const list = fakeEl();
  const draw = s => cards.renderCards(list, plain({ c: { config: { title: 'T' }, status: s } }), null);
  const ref = name => list.children.find(c => c.dataset && c.dataset.channelId === 'c').querySelectorAll().find(r => r.dataset.f === name);
  draw(status);
  assert.deepEqual([ref('ingestHold').hidden, ref('ingestHold').textContent], [false, `擷取暫停：磁碟空間不足（自 ${when} 起）`]);
  draw(diskStatus());
  assert.equal(ref('ingestHold').hidden, true);
});

test('the poll fetches the disk beside the channels, and a disk call that fails still lets the channels draw', async () => {
  const drawn = [], disks = [], seen = {};
  let opts = null, diskCall = async () => diskAnswer([]);
  const node = () => Object.assign(fakeEl(), { querySelector: () => null });
  const document = { getElementById: node, querySelector: node, hidden: false, addEventListener() {} };
  const noop = () => {};
  harness('admin/js/main.js', {
    document,
    imports: {
      './api.js': {
        listChannels: async signal => { seen.channels = signal; return { c: { config: {}, status: { running: false } } }; },
        listExports: async () => [],
        getDisk: signal => { seen.disk = signal; return diskCall(); },
      },
      './card-view.mjs': cardViewModule,
      './cards.js': { fillError: noop, patchText: noop, renderCards: (...a) => drawn.push(a) },
      './dashboard.mjs': { ...dashboard, createPoller: o => { opts = o; return { start: noop, now: noop }; } },
      './forms.js': { configure: noop, initForms: noop },
      './exports.js': { configure: noop, initExports: noop, renderExports: noop },
      './menu.js': { initMenus: noop },
      './dialog.js': { initDialog: noop },
      './disk.js': { renderDisk: d => disks.push(d) },
      './toast.js': { clearMsg: noop, clearMsgIf: noop, showMsg: noop },
    },
  });
  const signal = {};
  const good = await opts.fetch(signal);
  assert.deepEqual([seen.channels, seen.disk], [signal, signal]);
  opts.render(good);
  assert.deepEqual(plain(disks), [diskAnswer([])]);

  diskCall = async () => { throw new Error('HTTP 500'); };
  const bad = await opts.fetch(signal);
  assert.equal(bad.disk, null);
  assert.deepEqual(Object.keys(bad.channels), ['c'], 'the channel list still arrives');
  opts.render(bad);
  assert.equal(drawn.length, 2, 'the channels are drawn');
  assert.equal(disks[1], null, 'and the disk is told it is unknown');
});

// Last: each UI-only name was read or present somewhere above, and is not a
// name Go has since taken, so the table cannot rot.
test('every UI_ONLY entry is used, and none is a field the Go side has', () => {
  for (const [type, entries] of Object.entries(UI_ONLY)) {
    assert.ok(names.types[type], `UI_ONLY lists ${type}, which the names file does not have`);
    for (const name of Object.keys(entries)) {
      assert.equal(name in names.types[type], false, `${type}.${name} is a field now; remove it from UI_ONLY`);
      assert.ok(uiOnlyUsed.has(`${type}.${name}`), `no test data or read uses ${type}.${name}; remove it from UI_ONLY`);
    }
  }
});
