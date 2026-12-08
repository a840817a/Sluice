// Shared by the page script tests (admin_test.cjs and player_test.cjs): the
// harness that runs a page script in vm, and the fake elements it runs on.
// Not a *_test.cjs file, so node --test does not run it as a test.
const fs = require('node:fs');
const vm = require('node:vm');

// Values built inside the vm context have another realm's prototypes.
const plain = v => JSON.parse(JSON.stringify(v));
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
// Runs a page script (its path under static/) that touches the DOM in vm, on the
// given document and
// globals. Each of its imports is bound, under the name its import line
// declares, from imports[path]: a namespace imported natively or a fake. An
// import the test gives no module or name for is an error.
const IMPORT = /^import ([^;]+?) from '([^']+)';\n/gm;
function domHarness(file, { document, imports = {}, ...globals } = {}) {
  const text = fs.readFileSync(`${__dirname}/static/${file}`, 'utf8');
  const ctx = vm.createContext({ document, ...globals });
  for (const [, what, from] of text.matchAll(IMPORT)) {
    const ns = imports[from];
    if (!ns) throw new Error(`${file} imports ${from}, which the test does not give`);
    if (what.startsWith('* as ')) { ctx[what.slice(5)] = ns; continue; }
    for (const name of what.replace(/[{}]/g, '').split(',').map(n => n.trim()).filter(Boolean)) {
      if (!(name in ns)) throw new Error(`${file} imports ${name} from ${from}, which the test does not give`);
      ctx[name] = ns[name];
    }
  }
  vm.runInContext(text.replace(IMPORT, '').replace(/^export /gm, ''), ctx);
  return ctx;
}

// A DOM just big enough for exports.js: elements are plain records, so a test
// can read back exactly what was written and where.
function fakeEl(tag = 'div') {
  const classes = new Set();
  const e = {
    tag, children: [], textContent: '', hidden: false, className: '', value: '', checked: false,
    disabled: false, type: '', dataset: {}, attrs: {}, listeners: {}, handlers: {}, parent: null,
    classList: {
      add: x => classes.add(x), remove: x => classes.delete(x), contains: x => classes.has(x),
      toggle(x, on) { if (on === undefined ? !classes.has(x) : on) classes.add(x); else classes.delete(x); },
    },
    appendChild(c) { c.parent = e; e.children.push(c); return c; },
    append(...cs) { cs.forEach(c => e.appendChild(typeof c === 'string' ? Object.assign(fakeEl('#text'), { textContent: c }) : c)); },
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
    removeAttribute(k) { delete e.attrs[k]; },
    // listeners[type] is the last handler added; handlers[type] holds all of
    // them, and dispatch calls each in order.
    addEventListener(type, fn) { e.listeners[type] = fn; (e.handlers[type] ||= []).push(fn); },
    dispatch(type, event) { for (const fn of [...(e.handlers[type] || [])]) fn(event); },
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

module.exports = { domHarness, fakeEl, deferred, plain };
