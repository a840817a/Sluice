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

import { cardView, groupChannels, trackRowView } from './card-view.mjs';
import * as fmt from './format.mjs';

/** id → { root, refs, trackRows } for every card currently in the DOM. */
const cards = new Map();

/** group key → the heading its cards sit under. A heading is made once and kept. */
const groupHeads = new Map();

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

function patchHidden(el, hidden) {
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

// ── track rows ──────────────────────────────────────────────────────────────

const trackRowTpl = () => document.getElementById('trackRowTpl');

/**
 * Reconciles the per-track table for one card, keyed on the track's identity.
 * A track is a <tbody> of two rows. The server sorts tracks stably, so they
 * keep their positions across polls.
 */
function renderTracks(card, tracks) {
  const list = tracks || [];
  const seen = new Set();
  list.forEach(t => {
    const key = `${t.period_id}/${t.as_id}/${t.rep_id}`;
    seen.add(key);

    let row = card.trackRows.get(key);
    if (!row) {
      const frag = trackRowTpl().content.cloneNode(true);
      const root = frag.querySelector('tbody');
      row = { root, refs: collectRefs(root) };
      card.trackRows.set(key, row);
      card.refs.tracksTable.appendChild(root);
    }

    applyRefs(row.refs, trackRowView(t).refs, 'track row');
  });

  card.trackRows.forEach((row, key) => {
    if (!seen.has(key)) {
      row.root.remove();
      card.trackRows.delete(key);
    }
  });
}

// ── card rendering ──────────────────────────────────────────────────────────

/**
 * Writes a view's refs into the elements of one template instance. Every ref
 * the view names must be in the template: a missing one is a bug, not a value
 * to skip. `what` names the template in that error.
 */
export function applyRefs(refs, viewRefs, what) {
  Object.entries(viewRefs).forEach(([name, v]) => {
    const el = refs[name];
    if (!el) throw new Error(`${what} ref missing: ${name}`);
    if ('text' in v) patchText(el, v.text);
    if ('hidden' in v) patchHidden(el, v.hidden);
    Object.entries(v.attrs || {}).forEach(([k, value]) => {
      if (value == null) el.removeAttribute(k);
      else patchAttr(el, k, value);
    });
    if (v.variant) patchVariantClass(el, v.variant.fixed, v.variant.cls);
    if ('cls' in v && el.className !== v.cls) el.className = v.cls;
  });
}

/** Writes a cardView into a card: its refs, then the card element's own keys. */
function applyView(card, view) {
  applyRefs(card.refs, view.refs, 'card');

  const root = card.root;
  if (root.dataset.mode !== view.root.mode) root.dataset.mode = view.root.mode;
  if (root.dataset.degraded !== view.root.degraded) root.dataset.degraded = view.root.degraded;
  if (root.dataset.group !== view.root.group) root.dataset.group = view.root.group;
  if (root.dataset.search !== view.root.search) root.dataset.search = view.root.search;
  Object.entries(view.root.classes).forEach(([cls, on]) => root.classList.toggle(cls, on));
}

function renderCard(card, id, cfg, status) {
  applyView(card, cardView(id, cfg, status));
  renderTracks(card, status.tracks);
}

/**
 * The heading of one group. Its count is the number of cards showing under it,
 * which depends on the filter, so main.js writes it (and hides a heading with
 * none) each time it filters.
 */
function groupHead(group) {
  let head = groupHeads.get(group.key);
  if (!head) {
    head = document.createElement('h2');
    head.className = `ch-group ${group.key}`;
    head.dataset.group = group.key;
    const count = document.createElement('span');
    count.className = 'n';
    head.append(group.label, count);
    groupHeads.set(group.key, head);
  }
  return head;
}

/**
 * Puts nodes at the start of container in the order given, moving only the
 * ones that changed place: a card that stays where it is keeps its focus, its
 * open menu and its text selection. Any other child ends up after them.
 *
 * When the wanted node sits right behind the one in its place, that one is
 * what moved (a card leaving for a later group), so it steps out to the end
 * and is put in its own place when its turn comes. Pulling the wanted node
 * forward instead would move every card the leaving one sat ahead of. A node
 * that stepped out is the one to move when its turn comes, whatever it is
 * behind by then.
 */
export function placeInOrder(container, nodes) {
  const steppedOut = new Set();
  nodes.forEach((node, i) => {
    while (container.children[i] !== node) {
      const at = container.children[i];
      if (at && !steppedOut.has(node) && container.children[i + 1] === node) {
        steppedOut.add(at);
        container.insertBefore(at, null);
      } else {
        container.insertBefore(node, at || null);
      }
    }
  });
}

/**
 * Renders the whole channel list from one poll response: a heading per group
 * (see groupChannels), each followed by its cards. Headings and cards are all
 * children of the one grid, so a card changes group by moving, not by being
 * rebuilt.
 *
 * @param {HTMLElement} container the #channelList element
 * @param {Object} data the /admin/api/channels payload: id → {config, status}
 */
export function renderCards(container, data) {
  const groups = groupChannels(data);
  const ids = groups.flatMap(g => g.ids);

  configs.clear();
  restartFields.clear();
  ids.forEach(id => {
    configs.set(id, data[id].config || {});
    restartFields.set(id, data[id].restart_fields || []);
  });

  if (!ids.length) {
    cards.forEach(card => card.root.remove());
    cards.clear();
    groupHeads.clear();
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

  // Drop the heading of a group that has emptied.
  groupHeads.forEach((head, key) => {
    if (!groups.some(g => g.key === key)) {
      head.remove();
      groupHeads.delete(key);
    }
  });

  placeInOrder(container, groups.flatMap(g => [groupHead(g), ...g.ids.map(id => cards.get(id).root)]));
}
