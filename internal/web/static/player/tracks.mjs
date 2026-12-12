// The Track preference and the tracks menu: how a subtitle or an audio track
// is named for the viewer, which track a remembered choice means on a channel,
// and what the menu offers. Pure rules: tracks in (as Shaka describes them), names, a
// preference and a menu model out, with no DOM and no player.
//
// The preference is one value for every channel in one browser:
//   { text: 'off' | { language, role }, textOn?: { language, role }, audio?: { language, role } }
// text is what the viewer last chose, and textOn the last track they had on,
// which the C key turns back on after an off. audio is the last audio track
// the viewer chose.

const SECTION_TITLES = { text: '字幕', audio: '音軌' };
const UNKNOWN_LANGUAGE = '未知語言';
const ROLE_WORDS = { caption: '隱藏式字幕', captions: '隱藏式字幕', commentary: '解說', description: '口述影像', dub: '配音' };
// What a label says when it already names a role: the English stems and the
// words of the viewer's language. A role the table lacks is its own term.
const ROLE_TERMS = {
  caption: ['caption', '隱藏式字幕'],
  commentary: ['commentary', '解說', '解说', '評論'],
  description: ['description', 'descriptive', 'described', '口述影像'],
  dub: ['dub', '配音'],
  forced: ['forced', '強制'],
};
const FORCED_ROLES = new Set(['forced', 'forced-subtitle', 'forced_subtitle']);
// Roles that add nothing to a track's name. Forced is said by its own word.
const TEXT_QUIET_ROLES = new Set(['', 'subtitle', 'subtitles', 'main', ...FORCED_ROLES]);
const AUDIO_QUIET_ROLES = new Set(['', 'main', 'alternate']);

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

// Whether a label already says the role `key`. "cc" counts only as a word.
function mentions(label, key) {
  const text = label.toLowerCase();
  const group = key === 'captions' ? 'caption' : FORCED_ROLES.has(key) ? 'forced' : key;
  return (ROLE_TERMS[group] || [key]).some(term => text.includes(term)) || group === 'caption' && /\bcc\b/.test(text);
}

// The words the origin's roles add, but not for a role the label says already.
function wordsOf(track, quiet, label) {
  const words = [];
  const values = [...(Array.isArray(track.roles) ? track.roles : []), track.kind];
  for (const raw of values) {
    if (typeof raw !== 'string') continue;
    const value = raw.trim();
    const key = value.toLowerCase();
    if (quiet.has(key) || mentions(label, key)) continue;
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

// What a track's name says: its language and what the origin adds to it.
function describe(track, quiet) {
  const additions = [];
  let label = typeof track.label === 'string' ? track.label.trim() : '';
  if (label && !unusable(track.language) && restatements(track.language).has(label.toLowerCase())) label = '';
  if (label) additions.push(label);
  for (const word of wordsOf(track, quiet, label)) if (!additions.includes(word)) additions.push(word);
  return { language: languageName(track.language), label, additions };
}
const written = ({ language, additions }) => additions.length ? `${language}（${additions.join('、')}）` : language;

// Names that come out the same are numbered, in order.
function numbered(names) {
  const total = new Map();
  for (const name of names) total.set(name, (total.get(name) || 0) + 1);
  const seen = new Map();
  return names.map(name => {
    if (total.get(name) === 1) return name;
    seen.set(name, (seen.get(name) || 0) + 1);
    return `${name} ${seen.get(name)}`;
  });
}

// One name per subtitle track, in order.
export function trackNames(tracks) {
  return numbered(tracks.map(track => {
    const parts = describe(track, TEXT_QUIET_ROLES);
    if (isForced(track) && !mentions(parts.label, 'forced')) parts.additions.push('強制');
    return written(parts);
  }));
}

const CHANNEL_NAMES = { 1: '單聲道', 2: '立體聲', 6: '5.1 聲道', 8: '7.1 聲道' };
function channelDetail(track) {
  const n = track.channelsCount;
  return Number.isInteger(n) && n > 0 ? CHANNEL_NAMES[n] || `${n} 聲道` : '';
}
const CODEC_FAMILIES = [[/^mp4a\.40\./, 'AAC'], [/^mp4a\.(69|6b)$/, 'MP3'], [/^ac-3$/, 'Dolby Digital'],
  [/^ec-3$/, 'Dolby Digital Plus'], [/^ac-4(\.|$)/, 'Dolby AC-4'], [/^opus$/, 'Opus'], [/^flac$/, 'FLAC'], [/^vorbis$/, 'Vorbis']];
function codecDetail(track) {
  const codec = typeof track.codecs === 'string' ? track.codecs.split(',')[0].trim().toLowerCase() : '';
  if (!codec) return '';
  const family = CODEC_FAMILIES.find(([pattern]) => pattern.test(codec));
  return family ? family[1] : codec.split('.')[0];
}

// One name per audio track, in order. Names that come out the same get what
// tells the tracks apart, if Shaka reports it: the channel layout, then the
// codec family. Only what is still the same is numbered.
export function audioNames(tracks) {
  const parts = tracks.map(track => describe(track, AUDIO_QUIET_ROLES));
  for (const detail of [channelDetail, codecDetail]) {
    const groups = new Map();
    parts.forEach((part, i) => {
      const name = written(part);
      groups.set(name, [...(groups.get(name) || []), i]);
    });
    for (const group of groups.values()) {
      const details = group.map(i => detail(tracks[i]));
      if (group.length < 2 || new Set(details).size < 2) continue;
      group.forEach((i, k) => { if (details[k]) parts[i].additions.push(details[k]); });
    }
  }
  return numbered(parts.map(written));
}

// A row key for each audio track, in order. Shaka gives an audio track no id,
// so the key is what the track says about itself, and a count among tracks
// that say the same: it survives a new list of the same tracks, and which one
// plays is not part of it.
export function audioKeys(tracks) {
  const seen = new Map();
  return tracks.map(track => {
    const roles = Array.isArray(track.roles) ? track.roles.map(String).sort().join(',') : '';
    const key = [canonical(languageOf(track)), track.label || '', roles, track.channelsCount || '', track.codecs || ''].join('|');
    seen.set(key, (seen.get(key) || 0) + 1);
    return `${key}#${seen.get(key)}`;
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

// matchTier is the tracks a remembered choice means among tracks: the best
// tier of these that has any. The same language and role, else the same
// language, else the same base language with the role and then without.
export function matchTier(tracks, want) {
  const wanted = { language: canonical(want.language), role: (want.role || '').toLowerCase() };
  const sameLanguage = (t, exact) => {
    const language = canonical(languageOf(t));
    return exact ? language === wanted.language : baseLanguage(language) === baseLanguage(wanted.language);
  };
  for (const exact of [true, false]) {
    const same = tracks.filter(t => sameLanguage(t, exact));
    const inRole = same.filter(t => wantOf(t).role === wanted.role);
    for (const candidates of [inRole, same]) if (candidates.length) return candidates;
  }
  return [];
}

// matchText is the one track of that tier a viewer gets. Among several a plain
// track goes before a forced one, then the first. Audio tracks are chosen by
// the same rules.
export function matchText(tracks, want) {
  const candidates = matchTier(tracks, want);
  return candidates.find(t => !isForced(t)) || candidates[0] || null;
}

// ── The menu ────────────────────────────────────────────────────────────────

// menuModel lists the sections the viewer has something to choose in. A
// section with nothing to choose is left out (one audio track is no choice),
// and a menu with no section has no button.
export function menuModel({ text = [], audio = [] } = {}) {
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
  if (audio.length > 1) {
    const names = audioNames(audio), keys = audioKeys(audio);
    sections.push({
      key: 'audio', title: SECTION_TITLES.audio,
      items: audio.map((t, i) => ({ label: names[i], id: keys[i], checked: t.active === true })),
    });
  }
  return { sections };
}
