// The Track preference and the tracks menu: how a subtitle track is named for
// the viewer, which track a remembered choice means on a channel, and what the
// menu offers. Pure rules: tracks in (as Shaka describes them), names, a
// preference and a menu model out, with no DOM and no player.
//
// The preference is one value for every channel in one browser:
//   { text: 'off' | { language, role }, textOn?: { language, role }, audio?: { language, role } }
// text is what the viewer last chose, and textOn the last track they had on,
// which the C key turns back on after an off. audio is the later audio-track
// choice; it is read and written back untouched here.

const SECTION_TITLES = { text: '字幕' };
const UNKNOWN_LANGUAGE = '未知語言';
const ROLE_WORDS = { caption: '隱藏式字幕', captions: '隱藏式字幕', commentary: '解說', description: '口述影像', dub: '配音' };
const PLAIN_ROLES = new Set(['', 'subtitle', 'subtitles', 'main']);
const FORCED_ROLES = new Set(['forced', 'forced-subtitle', 'forced_subtitle']);

// A language tag as BCP 47 writes it: HLS playlists come back as zh-HANT.
function canonical(language) {
  const parts = String(language || '').trim().split(/[-_]/).filter(Boolean);
  return parts.map((part, i) => {
    if (i === 0) return part.toLowerCase();
    if (part.length === 4) return part[0].toUpperCase() + part.slice(1).toLowerCase();
    if (part.length === 2 || part.length === 3 && /^\d+$/.test(part)) return part.toUpperCase();
    return part.toLowerCase();
  }).join('-');
}
function baseLanguage(language) {
  return canonical(language).split('-')[0];
}
function unusable(language) {
  const base = baseLanguage(language);
  return !base || base === 'und';
}
// language is what the track says, 'und' when it says nothing.
function languageOf(track) {
  return unusable(track.language) ? 'und' : String(track.language).trim();
}

// What language `code` is called in the language `locale`, or null when
// Intl cannot say (missing, throwing, or handing the code back).
function nameIn(locale, code) {
  try {
    const name = new Intl.DisplayNames([locale], { type: 'language' }).of(code);
    return name && name.toLowerCase() !== code.toLowerCase() ? name : null;
  } catch (_) {
    return null;
  }
}

function languageName(language) {
  if (unusable(language)) return UNKNOWN_LANGUAGE;
  return nameIn('zh-Hant', canonical(language)) || String(language).trim();
}

// Every way a label can only repeat the language: its name in English, in
// Traditional Chinese and in itself, for the tag and for its base language,
// and the tag.
function restatements(language) {
  const out = new Set();
  const full = canonical(language);
  for (const code of new Set([full, baseLanguage(language)])) {
    out.add(code.toLowerCase());
    for (const locale of ['en', 'zh-Hant', code]) {
      const name = nameIn(locale, code);
      if (name) out.add(name.toLowerCase());
    }
  }
  out.add(String(language).trim().toLowerCase());
  return out;
}

function wordsOf(track) {
  const words = [];
  const values = [...(Array.isArray(track.roles) ? track.roles : []), track.kind];
  for (const raw of values) {
    if (typeof raw !== 'string') continue;
    const value = raw.trim();
    const key = value.toLowerCase();
    if (PLAIN_ROLES.has(key) || FORCED_ROLES.has(key)) continue;
    const word = ROLE_WORDS[key] || value;
    if (!words.includes(word)) words.push(word);
  }
  return words;
}
function isForced(track) {
  if (track.forced === true) return true;
  const values = [...(Array.isArray(track.roles) ? track.roles : []), track.kind];
  return values.some(v => typeof v === 'string' && FORCED_ROLES.has(v.trim().toLowerCase()));
}

function nameOfTrack(track) {
  const additions = [];
  const label = typeof track.label === 'string' ? track.label.trim() : '';
  if (label && !(!unusable(track.language) && restatements(track.language).has(label.toLowerCase()))) additions.push(label);
  for (const word of wordsOf(track)) if (!additions.includes(word)) additions.push(word);
  if (isForced(track)) additions.push('強制');
  const name = languageName(track.language);
  return additions.length ? `${name}（${additions.join('、')}）` : name;
}

// One name per track, in order. Names that come out the same are numbered.
export function trackNames(tracks) {
  const names = tracks.map(nameOfTrack);
  const total = new Map();
  for (const name of names) total.set(name, (total.get(name) || 0) + 1);
  const seen = new Map();
  return names.map(name => {
    if (total.get(name) === 1) return name;
    seen.set(name, (seen.get(name) || 0) + 1);
    return `${name} ${seen.get(name)}`;
  });
}

// ── The preference ──────────────────────────────────────────────────────────

export function wantOf(track) {
  let role = '';
  if (isForced(track)) role = 'forced';
  else {
    const values = [...(Array.isArray(track.roles) ? track.roles : []), track.kind];
    role = (values.find(v => typeof v === 'string' && v.trim()) || '').trim().toLowerCase();
  }
  return { language: languageOf(track), role };
}

function readWant(value) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return undefined;
  if (typeof value.language !== 'string' || !value.language.trim()) return undefined;
  if (value.role !== undefined && typeof value.role !== 'string') return undefined;
  return { language: value.language, role: value.role || '' };
}

// parsePreference reads what serialisePreference wrote. A value it cannot
// read, or a half of it that is malformed, is no preference: the result then
// lacks that key.
export function parsePreference(raw) {
  let value;
  try { value = JSON.parse(raw); } catch (_) { return {}; }
  if (!value || typeof value !== 'object' || Array.isArray(value)) return {};
  const pref = {};
  const text = value.text === 'off' ? 'off' : readWant(value.text);
  if (text) pref.text = text;
  const textOn = readWant(value.textOn);
  if (textOn) pref.textOn = textOn;
  const audio = readWant(value.audio);
  if (audio) pref.audio = audio;
  return pref;
}

export function serialisePreference(pref) {
  const out = {};
  for (const key of ['text', 'textOn', 'audio']) if (pref[key] !== undefined) out[key] = pref[key];
  return JSON.stringify(out);
}

// matchText is the track a remembered choice means among tracks: the same
// language and role, else the same language, else the same base language with
// the role and then without. Among several of the same language a plain
// track goes before a forced one, then the first.
export function matchText(tracks, want) {
  const wanted = { language: canonical(want.language), role: want.role || '' };
  const sameLanguage = (t, exact) => {
    const language = canonical(languageOf(t));
    return exact ? language === wanted.language : baseLanguage(language) === baseLanguage(wanted.language);
  };
  for (const exact of [true, false]) {
    const same = tracks.filter(t => sameLanguage(t, exact));
    const inRole = same.filter(t => wantOf(t).role === wanted.role);
    for (const candidates of [inRole, same]) {
      const best = candidates.find(t => !isForced(t)) || candidates[0];
      if (best) return best;
    }
  }
  return null;
}

// ── The menu ────────────────────────────────────────────────────────────────

// menuModel lists the sections the viewer has something to choose in. A
// section with nothing to choose is left out, and a menu with no section has
// no button.
export function menuModel({ text = [] } = {}) {
  const sections = [];
  if (text.length) {
    const names = trackNames(text);
    const current = text.find(t => t.active);
    sections.push({
      key: 'text', title: SECTION_TITLES.text,
      items: [{ label: '關閉', id: null, checked: !current },
        ...text.map((t, i) => ({ label: names[i], id: t.id, checked: t === current }))],
    });
  }
  return { sections };
}
