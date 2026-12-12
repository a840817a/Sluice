// The player page. It draws the controls from playback's events and turns the
// viewer's input into playback calls; media work belongs to playback.mjs.
import { createPlayback, SourceUnavailable } from './playback.mjs';
import { positionFraction, bufferFraction, timeAt, labelAt, timeDisplay } from './timeline.mjs';
import { createSurfaceTaps } from './taps.mjs';
import { createShortcuts } from './keys.mjs';
const channelID   = location.pathname.split('/').filter(Boolean).pop();
const prLicURL    = `/v1/channels/${channelID}/license/playready`;
const wvLicURL    = `/v1/channels/${channelID}/license/widevine`;

// DOM
const wrap       = document.getElementById('wrap');
const video      = document.getElementById('video');
const overlay    = document.getElementById('overlay');
const spinner    = document.getElementById('spinner');
const spinnerMsg = document.getElementById('spinner-msg');
const errorBox   = document.getElementById('error-box');
const errorMsg   = document.getElementById('error-msg');
const errorDetail = document.getElementById('error-detail');
const unmuteHint = document.getElementById('unmute-hint');
const btnRetry   = document.getElementById('btn-retry');
const chanTitle  = document.getElementById('channel-title');
const startOverlay = document.getElementById('start-overlay');
const seekToast  = document.getElementById('seek-toast');
const progWrap   = document.getElementById('prog-wrap');
const progFill   = document.getElementById('prog-fill');
const progBuf    = document.getElementById('prog-buf');
const progThumb  = document.getElementById('prog-thumb');
const progTip    = document.getElementById('prog-tip');
const btnPlay    = document.getElementById('btn-play');
const icoPlay    = document.getElementById('ico-play');
const icoPause   = document.getElementById('ico-pause');
const btnBack    = document.getElementById('btn-back');
const btnFwd     = document.getElementById('btn-fwd');
const timeDisp   = document.getElementById('time-disp');
const btnLive    = document.getElementById('btn-live');
const btnMute    = document.getElementById('btn-mute');
const icoVol     = document.getElementById('ico-vol');
const icoMuted   = document.getElementById('ico-muted');
const volSlider  = document.getElementById('vol-slider');
const volWrap    = document.getElementById('vol-wrap');
const qualBtn    = document.getElementById('qual-btn');
const qualBadge  = document.getElementById('qual-badge');
const qualMenu   = document.getElementById('qual-menu');
const trkWrap    = document.getElementById('trk-wrap');
const trkBtn     = document.getElementById('trk-btn');
const trkMenu    = document.getElementById('trk-menu');
const btnFs      = document.getElementById('btn-fs');
const btnPip     = document.getElementById('btn-pip');
const icoPipEnter = document.getElementById('ico-pip-enter');
const icoPipExit  = document.getElementById('ico-pip-exit');
const btnPipReturn = document.getElementById('btn-pip-return');
const icoExpand  = document.getElementById('ico-expand');
const icoShrink  = document.getElementById('ico-shrink');
const center     = document.getElementById('center');

let player         = null;
let isLive         = false;
let hideTimer      = null;
let toastTimer     = null;
let dragging       = false;
let activePointerId  = null;
let progressHoverX = null;
let progressHovering = false;
let pipReady = false;           // true once a manifest has loaded

// ── Channel info ──────────────────────────────────────────────────────────
let channelInfo = {};
const fetchHealth = () => fetch(`/v1/channels/${channelID}/health`)
  .then(r => r.json())
  .then(d => { channelInfo = d; return d; });
const channelInfoPromise = fetchHealth()
  .then(d => {
    const t = d.title || channelID;
    chanTitle.textContent = t;
    document.title = `${t} — Sluice`;
    return d;
  })
  .catch(() => {
    chanTitle.textContent = channelID;
    document.title = `${channelID} — Sluice`;
    return channelInfo;
  });

// The health response selects the Source's output protocol and DRM endpoints.
// The first load reads the response the page fetched for its title; a reload
// asks again, since the DRM systems a live channel serves can change. A reload
// whose answer gives no source (the request failed, or the channel is not
// running, as while it restarts) loads the last source instead: recovery then
// retries the manifest itself, and its attempts last as long as before.
let healthRead = false;
let lastSource = null;
function sourceOf(info) {
  // The gateway answers for any id, and says where it would play: one it is
  // not running has no manifest behind that URL.
  if (info.running === false) throw new SourceUnavailable('找不到這個頻道，或頻道已停止。');
  if (!info.manifest_url) throw new Error('health 回應沒有 manifest_url');
  const drmServers = {};
  if (info.drm.widevine) drmServers['com.widevine.alpha'] = wvLicURL;
  if (info.drm.playready) drmServers['com.microsoft.playready'] = prLicURL;
  return { manifestURL: info.manifest_url, drmServers };
}
async function playbackSource() {
  if (!healthRead) {
    healthRead = true;
    lastSource = sourceOf(await channelInfoPromise);
    return lastSource;
  }
  try {
    lastSource = sourceOf(await fetchHealth());
  } catch (err) {
    if (!lastSource) throw err;
  }
  return lastSource;
}

let playback = null;
let playbackState = { live: false, ready: false, busy: false, loading: false, retrying: false };

// Playback owns media work; this is the one place that maps its events onto
// controls. The Quality preference is playback's too: it arrives as a view.
function renderPlaybackEvent(event) {
  switch (event.type) {
    case 'state': {
      const previous = playbackState;
      playbackState = event.state;
      isLive = playbackState.live;
      if (pipReady !== playbackState.ready) {
        pipReady = playbackState.ready;
        refreshPipButton();
      }
      if (previous.live !== isLive || previous.ready !== playbackState.ready) {
        btnLive.style.display = isLive ? '' : 'none';
        refreshMediaSessionActions();
      }
      spinner.classList.toggle('show', playbackState.busy || playbackState.loading);
      // Written only when it changes: the line is a live region, and writing
      // the same words again would have them read out again.
      const retryText = playbackState.retrying ? '正在重新連線…' : '';
      if (spinnerMsg.textContent !== retryText) spinnerMsg.textContent = retryText;
      break;
    }
    case 'loaded':
      hideError();
      break;
    case 'quality':
      renderQuality(event.view);
      break;
    case 'tracks':
      renderTracks(event.view);
      break;
    case 'recovering':
      hideError();
      closeAllMenus();
      volWrap.classList.remove('popup');
      break;
    case 'progress':
      refreshProgress();
      refreshProgressTooltip();
      break;
    case 'play':
      refreshPlayIcon();
      // Controls a pause left showing start their 3 seconds when the video
      // plays, whoever resumed it: the play button and the system's media
      // controls call nothing else here. Hidden controls stay hidden.
      if (!overlay.classList.contains('hidden')) showControls(false);
      break;
    case 'pause':
      refreshPlayIcon();
      showControls(true);
      break;
    case 'autoplay':
      if (event.started) {
        setStartOverlayVisible(false);
        if (event.muted) setUnmuteHintVisible(true);
      } else {
        if (event.blocked) {
          showControls(true);
          setStartOverlayVisible(true);
        }
        refreshPlayIcon();
      }
      break;
    case 'toast':
      showToast(event.message, event.duration);
      break;
    case 'error':
      showError(event.message, { detail: event.detail });
      break;
  }
}

function hideError() {
  errorBox.classList.remove('show');
  errorMsg.textContent = '';
  errorDetail.textContent = '';
}

// The Track preference is one value for every channel.
const TRACKS_KEY = 'sluice.player.tracks';

// Reading the property can itself throw (storage blocked), and then there is
// simply no saved preference.
function qualityStorage() {
  try { return localStorage; } catch (_) { return null; }
}

async function init() {
  shaka.polyfill.installAll();
  if (!shaka.Player.isBrowserSupported()) {
    showError('此瀏覽器不支援 Shaka Player，請改用 Chrome 或 Edge。', { retry: false });
    return;
  }
  restoreVolume();
  refreshVolumeUI();
  player = new shaka.Player();
  playback = createPlayback({
    player, video, source: playbackSource, onEvent: renderPlaybackEvent,
    context: { dragging: () => dragging, hidden: videoHidden },
    quality: { storage: qualityStorage(), key: `sluice.player.quality.${channelID}` },
    tracks: { storage: qualityStorage(), key: TRACKS_KEY },
  });
  video.addEventListener('volumechange', refreshVolumeUI);
  document.addEventListener('visibilitychange', () => playback.visibilityChanged());
  video.addEventListener('enterpictureinpicture', handleEnterPip);
  video.addEventListener('leavepictureinpicture', handleLeavePip);
  registerAutoPip();
  await playback.start();
}

// ── Auto-hide controls + cursor ───────────────────────────────────────────
function showControls(lock) {
  overlay.classList.remove('hidden');
  wrap.classList.add('cues-up');
  wrap.style.cursor = '';
  clearTimeout(hideTimer);
  if (!lock && !video.paused) {
    hideTimer = setTimeout(hideControls, 3000);
  }
}

function hideControls() {
  // In PiP the page shows no video, so the controls have nothing to get out of the way of.
  if (video.paused || inPip()) return;
  // An open menu or a mouse resting on a bar means the viewer is using the controls.
  if (anyMenuOpen() || volWrap.classList.contains('popup')) return;
  if (mouseOnBar) return;
  if (tabbedIntoControls && overlay.contains(document.activeElement)) return;
  overlay.classList.add('hidden');
  wrap.classList.remove('cues-up');
  wrap.style.cursor = 'none';
}

// Tracked by pointer events rather than :hover, which sticks after a tap.
let mouseOnBar = false;
for (const bar of [document.getElementById('top-bar'), document.getElementById('bottom-bar')]) {
  bar.addEventListener('pointerenter', e => { if (e.pointerType === 'mouse') mouseOnBar = true; });
  bar.addEventListener('pointerleave', e => {
    if (e.pointerType !== 'mouse') return;
    mouseOnBar = false;
    showControls(false);
  });
}

// A tap on a touch screen while the controls are hidden only reveals them;
// set on pointerdown, before touchstart shows the controls. The bars it is
// about to reveal are not what it was aimed at, so they stay out of the way of
// that tap and of the run it may start.
let tapRevealsControls = false;
let tapIsTouch = false;
let tapRunOpen = false;
function noteSurfacePointerDown(pointerType) {
  tapIsTouch = pointerType !== 'mouse';
  tapRevealsControls = tapIsTouch && overlay.classList.contains('hidden');
  if (tapRevealsControls) overlay.classList.add('tap-run');
}
// A touch that never becomes a click (a drag, a long press) must not leave the
// bars dead; a click hands them to the tap run, which gives them back itself.
function releaseBarsAfterTouch() {
  if (!tapRunOpen) overlay.classList.remove('tap-run');
}
wrap.addEventListener('pointerdown', e => noteSurfacePointerDown(e.pointerType));
for (const type of ['pointerup', 'pointercancel']) {
  window.addEventListener(type, () => setTimeout(releaseBarsAfterTouch, 300));
}

// Tabbing into hidden controls reveals them, and they stay while the keyboard
// is on them. Not :focus-visible: Chrome grants it to a clicked button as soon
// as any key is pressed, which would keep the controls up for good.
let tabbedIntoControls = false;
document.addEventListener('keydown', e => { if (e.key === 'Tab') tabbedIntoControls = true; }, true);
document.addEventListener('pointerdown', () => { tabbedIntoControls = false; }, true);
overlay.addEventListener('focusin', () => showControls(false));
overlay.addEventListener('focusout', () => showControls(false));

wrap.addEventListener('mousemove', () => showControls(false));
wrap.addEventListener('mouseleave', () => { if (!video.paused) hideControls(); });
wrap.addEventListener('touchstart', () => showControls(false), { passive: true });

// ── Play / Pause ──────────────────────────────────────────────────────────
async function togglePlay() {
  if (video.paused) {
    if (!playback) return;
    const result = await playback.play(true);
    if (result.ok) showCenterIcon('play');
  } else {
    video.pause();
    showCenterIcon('pause');
  }
}

// A control's name is what it does now: a screen reader says it, and the
// tooltip adds the shortcut.
function nameControl(button, name, keys = '') {
  button.setAttribute('aria-label', name);
  button.title = keys ? `${name} (${keys})` : name;
}

function refreshPlayIcon() {
  icoPlay.style.display  = video.paused ? '' : 'none';
  icoPause.style.display = video.paused ? 'none' : '';
  nameControl(btnPlay, video.paused ? '播放' : '暫停', 'Space / K');
  if (!video.paused) setStartOverlayVisible(false);
}

btnPlay.addEventListener('click', togglePlay);

function isInteractiveTarget(target) {
  return !!(target && target.closest('#top-bar, #bottom-bar, #error-box, button, input, select, textarea, a'));
}

const surfaceTaps = createSurfaceTaps({
  setTimeout: (callback, delay) => setTimeout(callback, delay),
  clearTimeout: id => clearTimeout(id),
  onToggle() { togglePlay(); showControls(false); },
  onSkip(side, count) { seek(side * 10, side * 10 * count); },
  onBusy(busy, touch) {
    tapRunOpen = busy && touch;
    overlay.classList.toggle('tap-run', tapRunOpen);
  },
});

function handleSurfaceClick(e) {
  const target = e.target instanceof Element ? e.target : null;
  if (isInteractiveTarget(target)) return;
  if (anyMenuOpen()) {
    closeAllMenus();
    return;
  }
  if (volWrap.classList.contains('popup')) {
    volWrap.classList.remove('popup');
    return;
  }
  // While the unmute hint is up, a click asks for sound: a playing video keeps
  // playing, and a paused one resumes. Unmute here, inside the gesture, not in
  // the timer below: browsers can refuse to unmute outside one.
  const unmuting = !unmuteHint.hidden;
  if (unmuting) setMuted(false);
  const skipToggle = unmuting ? !video.paused : tapRevealsControls;
  tapRevealsControls = false;
  // The half of the surface under the tap decides which way a run skips.
  surfaceTaps.tap({ side: e.clientX < wrap.clientWidth / 2 ? -1 : 1, touch: tapIsTouch, toggles: !skipToggle });
}

wrap.addEventListener('click', handleSurfaceClick);

// ── Seek ──────────────────────────────────────────────────────────────────
// The keyboard's seek steps, in seconds: the arrows, and the arrows with Shift.
const SEEK_STEP = 10;
const LONG_SEEK_STEP = 60;

// total is what the toast reports: a run of taps adds its skips up.
function seek(delta, total = delta) {
  if (!playback) return;
  try {
    playback.seek(video.currentTime + delta);
    showToast(total < 0 ? `倒退 ${-total} 秒` : `快轉 ${total} 秒`);
  } catch (err) {
    console.warn('[seek failed]', err);
    refreshProgress();
  }
}

function showToast(msg, duration = 800) {
  seekToast.classList.remove('icon');
  seekToast.textContent = msg;
  seekToast.classList.add('show');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => seekToast.classList.remove('show'), duration);
}

const CENTER_ICONS = {
  play: '<svg viewBox="0 0 24 24"><path d="M8 5v14l11-7z"/></svg>',
  pause: '<svg viewBox="0 0 24 24"><path d="M6 19h4V5H6v14zm8-14v14h4V5h-4z"/></svg>',
};

function showCenterIcon(kind, duration = 520) {
  const icon = CENTER_ICONS[kind];
  if (!icon) return;
  seekToast.classList.add('icon');
  seekToast.innerHTML = icon;
  seekToast.classList.add('show');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => seekToast.classList.remove('show'), duration);
}

function setStartOverlayVisible(visible) {
  startOverlay.classList.toggle('show', visible);
  startOverlay.setAttribute('aria-hidden', String(!visible));
}

btnBack.addEventListener('click', () => seek(-10));
btnFwd.addEventListener('click',  () => seek(+10));

btnLive.addEventListener('click', () => {
  // At the live edge the button is only an indicator.
  if (!playback || !btnLive.classList.contains('behind')) return;
  const tl = playback.timeline();
  if (!tl || !tl.live) return;
  try {
    playback.seek(tl.end);
    showControls(false);
  } catch (_) {}
});

// ── Progress ──────────────────────────────────────────────────────────────
function refreshProgress() {
  if (dragging) return;
  const tl = playback && playback.timeline();
  if (!tl) return;
  const pct = positionFraction(tl);
  progFill.style.width  = `${pct * 100}%`;
  progThumb.style.left  = `${pct * 100}%`;
  progBuf.style.width = `${bufferFraction(tl) * 100}%`;
  const display = timeDisplay(tl);
  if (display.behind !== null) {
    btnLive.classList.toggle('behind', display.behind);
    nameControl(btnLive, display.behind ? '回到直播' : '直播中');
  }
  timeDisp.textContent = display.text;
  progWrap.setAttribute('aria-valuenow', String(Math.round(pct * 100)));
  // At the live edge the time display is empty; the indicator says LIVE.
  progWrap.setAttribute('aria-valuetext', timeDisp.textContent || 'LIVE');
}

function progressPoint(clientX) {
  const rect = progWrap.getBoundingClientRect();
  if (rect.width <= 0) return null;
  const pct = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
  return { pct, rect };
}

function updateProgressTooltip(clientX) {
  const point = progressPoint(clientX);
  if (!point) return;
  const tl = playback && playback.timeline();
  if (!tl) return;
  progressHoverX = clientX;
  progTip.textContent = labelAt(tl, point.pct);
  progTip.style.left = `${point.pct * 100}%`;
  progTip.classList.add('show');
}

function refreshProgressTooltip() {
  if (progressHoverX !== null) updateProgressTooltip(progressHoverX);
}

function hideProgressTooltip() {
  progressHoverX = null;
  progTip.classList.remove('show');
}

// Seeks to a fraction of what can be played: the seek range of a live channel,
// the duration of a VOD. Reports whether it could.
function seekToFraction(pct) {
  const tl = playback && playback.timeline();
  if (!tl) return false;
  try {
    playback.seek(timeAt(tl, pct));
  } catch (err) {
    console.warn('[progress seek failed]', err);
    return false;
  }
  return true;
}

function seekFromPointer(clientX) {
  const point = progressPoint(clientX);
  if (!point || !seekToFraction(point.pct)) return;
  progFill.style.width = `${point.pct * 100}%`;
  progThumb.style.left = `${point.pct * 100}%`;
  updateProgressTooltip(clientX);
}

// Home and End are a slider's own keys: the start and the end of what can be
// played. Only on the bar itself; elsewhere they stay the browser's.
progWrap.addEventListener('keydown', e => {
  if ((e.key !== 'Home' && e.key !== 'End') || e.ctrlKey || e.metaKey || e.altKey) return;
  e.preventDefault();
  if (seekToFraction(e.key === 'Home' ? 0 : 1)) showControls(false);
});

// rAF-throttled seek during drag to avoid setting currentTime per mousemove
let pendingSeekX = null, rafSeekPending = false;
function scheduleSeek(x) {
  pendingSeekX = x;
  if (rafSeekPending) return;
  rafSeekPending = true;
  requestAnimationFrame(() => {
    rafSeekPending = false;
    if (pendingSeekX !== null) {
      seekFromPointer(pendingSeekX);
      pendingSeekX = null;
    }
  });
}

function beginProgressDrag(pointerId, clientX) {
  dragging = true;
  activePointerId = pointerId;
  progWrap.classList.add('dragging');
  updateProgressTooltip(clientX);
  if (typeof progWrap.setPointerCapture === 'function') {
    try { progWrap.setPointerCapture(pointerId); } catch (_) {}
  }
  seekFromPointer(clientX);
}

function endProgressDrag(pointerId, clientX = null) {
  if (!dragging) return;
  if (pointerId !== null && activePointerId !== null && pointerId !== activePointerId) return;
  // Commit the release position before releasing capture (which can dispatch
  // lostpointercapture) or discarding the pending animation frame.
  if (clientX !== null) seekFromPointer(clientX);
  pendingSeekX = null;
  if (activePointerId !== null && typeof progWrap.releasePointerCapture === 'function') {
    try { progWrap.releasePointerCapture(activePointerId); } catch (_) {}
  }
  if (!dragging) return;
  dragging = false;
  activePointerId = null;
  pendingSeekX = null;
  progWrap.classList.remove('dragging');
  if (!progressHovering) hideProgressTooltip();
  refreshProgress();
}

progWrap.addEventListener('pointerenter', e => {
  if (e.pointerType === 'touch') return;
  progressHovering = true;
  updateProgressTooltip(e.clientX);
});
progWrap.addEventListener('pointerdown', e => {
  if (e.pointerType === 'mouse' && e.button !== 0) return;
  e.preventDefault();
  beginProgressDrag(e.pointerId, e.clientX);
});
progWrap.addEventListener('pointermove', e => {
  if (dragging && e.pointerId === activePointerId) {
    updateProgressTooltip(e.clientX);
    scheduleSeek(e.clientX);
    return;
  }
  if (progressHovering) updateProgressTooltip(e.clientX);
});
progWrap.addEventListener('pointerleave', () => {
  progressHovering = false;
  if (!dragging) hideProgressTooltip();
});
progWrap.addEventListener('pointerup', e => endProgressDrag(e.pointerId, e.clientX));
progWrap.addEventListener('pointercancel', e => endProgressDrag(e.pointerId));
progWrap.addEventListener('lostpointercapture', () => endProgressDrag(null));
window.addEventListener('pointerup', e => endProgressDrag(e.pointerId, e.clientX));

// ── Volume ────────────────────────────────────────────────────────────────
function refreshVolumeUI() {
  const muted = video.muted || video.volume === 0;
  icoVol.style.display   = muted ? 'none' : '';
  icoMuted.style.display = muted ? '' : 'none';
  nameControl(btnMute, muted ? '取消靜音' : '靜音', 'M');
  if (!video.muted) volSlider.value = video.volume;
  if (!video.muted) setUnmuteHintVisible(false);
}

// The viewer's volume is remembered across visits. Only the viewer's own changes
// are saved: the muted autoplay fallback mutes without asking, and must not
// leave the next visit muted.
const VOLUME_KEY = 'sluice.player.volume';

function saveVolume() {
  try {
    localStorage.setItem(VOLUME_KEY, JSON.stringify({ volume: video.volume, muted: video.muted }));
  } catch (_) {}
}

function restoreVolume() {
  try {
    const saved = JSON.parse(localStorage.getItem(VOLUME_KEY));
    if (!saved) return;
    if (Number.isFinite(saved.volume)) video.volume = Math.max(0, Math.min(1, saved.volume));
    video.muted = saved.muted === true;
  } catch (_) {}
}

function setMuted(muted) {
  video.muted = muted;
  saveVolume();
}

// changeVolume is the keyboard's volume step; it shows where the volume landed.
function changeVolume(delta) {
  if (delta > 0) video.muted = false;
  video.volume = Math.max(0, Math.min(1, video.volume + delta));
  saveVolume();
  showToast(video.muted || video.volume === 0 ? '靜音' : `音量 ${Math.round(video.volume * 100)}%`);
}

btnMute.addEventListener('click', () => setMuted(!video.muted));
unmuteHint.addEventListener('click', () => setMuted(false));
volSlider.addEventListener('input', () => {
  video.volume = parseFloat(volSlider.value);
  video.muted  = video.volume === 0;
  saveVolume();
});

// Mobile: long-press mute button to reveal volume slider popup
let volPressTimer = null, volLongPressed = false;
btnMute.addEventListener('touchstart', () => {
  volLongPressed = false;
  volPressTimer = setTimeout(() => {
    volLongPressed = true;
    volWrap.classList.add('popup');
    showControls(true);
  }, 500);
}, { passive: true });
btnMute.addEventListener('touchend', e => {
  if (volPressTimer) { clearTimeout(volPressTimer); volPressTimer = null; }
  if (volLongPressed) e.preventDefault();
});
btnMute.addEventListener('touchcancel', () => {
  if (volPressTimer) { clearTimeout(volPressTimer); volPressTimer = null; }
});
document.addEventListener('click', e => {
  if (!volWrap.contains(e.target)) volWrap.classList.remove('popup');
});

function setUnmuteHintVisible(visible) {
  unmuteHint.hidden = !visible;
}

// ── Popup menus ───────────────────────────────────────────────────────────
// The quality menu and the tracks menu are radio menus above their buttons:
// rows are .qi buttons with role menuitemradio, however a menu groups them.
// One is open at a time. They behave alike with the mouse and the keyboard.
const popupMenus = [];

function createPopupMenu({ button, menu }) {
  const rows = () => Array.from(menu.querySelectorAll('.qi'));
  const checkedRow = () => rows().find(el => el.classList.contains('active')) || rows()[0] || null;

  function moveFocus(delta) {
    const all = rows();
    if (!all.length) return;
    const current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const index = Math.max(0, all.indexOf(current));
    all[(index + delta + all.length) % all.length].focus();
  }

  const popup = {
    menu, rows, checkedRow,
    isOpen: () => menu.classList.contains('open'),
    setOpen(open, opts = {}) {
      const { focusActive = false, restoreFocus = false } = opts;
      const wasOpen = popup.isOpen();
      if (open) for (const other of popupMenus) if (other !== popup) other.setOpen(false);
      menu.classList.toggle('open', open);
      // hideControls skipped the controls while the menu was open; start the timer over.
      if (wasOpen && !open) showControls(false);
      button.setAttribute('aria-expanded', String(open));
      menu.setAttribute('aria-hidden', String(!open));
      if (open && focusActive) {
        requestAnimationFrame(() => {
          const target = checkedRow();
          if (target) target.focus();
        });
      } else if (!open && restoreFocus) {
        button.focus();
      }
    },
    // A row's own keys.
    handleKeydown(e) {
      switch (e.key) {
        case 'ArrowDown':
          e.preventDefault();
          moveFocus(1);
          break;
        case 'ArrowUp':
          e.preventDefault();
          moveFocus(-1);
          break;
        case 'Home':
          e.preventDefault();
          rows()[0]?.focus();
          break;
        case 'End': {
          e.preventDefault();
          const all = rows();
          all[all.length - 1]?.focus();
          break;
        }
        case 'Escape':
          e.preventDefault();
          popup.setOpen(false, { restoreFocus: true });
          break;
        case 'Tab':
          popup.setOpen(false);
          break;
      }
    },
    // A row that chooses something with onChoose and closes the menu.
    makeRow(label, onChoose) {
      const el = document.createElement('button');
      el.type = 'button';
      el.className = 'qi';
      el.setAttribute('role', 'menuitemradio');
      el.setAttribute('aria-checked', 'false');
      const name = document.createElement('span');
      name.textContent = label;
      const check = document.createElement('span');
      check.className = 'ck';
      check.textContent = '✓';
      el.append(name, check);
      el.addEventListener('keydown', popup.handleKeydown);
      el.addEventListener('click', () => {
        onChoose();
        popup.setOpen(false, { restoreFocus: true });
      });
      return el;
    },
    // Shows which row is checked: the label, the mark and the one tab stop.
    markRows(items) {
      let stop = true;
      rows().forEach((el, i) => {
        const item = items[i];
        el.firstElementChild.textContent = item.label;
        el.classList.toggle('active', item.checked);
        el.setAttribute('aria-checked', item.checked ? 'true' : 'false');
        el.tabIndex = item.checked && stop ? 0 : -1;
        if (item.checked) stop = false;
      });
    },
  };

  button.addEventListener('click', e => {
    e.stopPropagation();
    popup.setOpen(!popup.isOpen(), { focusActive: true });
  });
  button.addEventListener('keydown', e => {
    // Space opens the menu for a viewer who walked here with Tab; after a mouse
    // click on the button it is the player's, like on every other button.
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp' || e.key === 'Enter' || (e.key === ' ' && tabbedIntoControls)) {
      e.preventDefault();
      popup.setOpen(true, { focusActive: true });
    } else if (e.key === 'Escape') {
      popup.setOpen(false);
    }
  });
  document.addEventListener('click', () => popup.setOpen(false));
  menu.addEventListener('click', e => e.stopPropagation());
  popupMenus.push(popup);
  return popup;
}

function anyMenuOpen() { return popupMenus.some(popup => popup.isOpen()); }
function closeAllMenus() { for (const popup of popupMenus) popup.setOpen(false); }

// ── Quality selector ──────────────────────────────────────────────────────
// The rules live in playback's Quality preference; the page draws the view it
// emits. The buttons are rebuilt only when the list of heights changes, so
// keyboard focus inside the open menu survives an update that offers the same.
const qualityMenu = createPopupMenu({ button: qualBtn, menu: qualMenu });

function makeQI(label, height) {
  const el = qualityMenu.makeRow(label, () => playback.chooseQuality(height));
  if (height !== null) el.dataset.height = String(height);
  return el;
}

function renderQuality(view) {
  const heights = view.items.map(item => item.height);
  const rendered = qualityMenu.rows().map(el => el.dataset.height ? Number(el.dataset.height) : null);
  if (heights.length !== rendered.length || heights.some((h, i) => h !== rendered[i])) {
    qualMenu.innerHTML = '';
    for (const item of view.items) qualMenu.appendChild(makeQI(item.label, item.height));
  }
  qualityMenu.markRows(view.items);
  // The button is a gear with the playing height as a badge; the words for it
  // live in its aria-label and on the menu's Auto item.
  qualBadge.textContent = view.badge;
  qualBtn.classList.toggle('pinned', view.pinned);
  qualBtn.setAttribute('aria-label', view.buttonLabel);
}

// ── Subtitles and tracks ──────────────────────────────────────────────────
// One button and one menu for the tracks the viewer can choose; each section
// of the view is a group of rows. Playback owns the choice and its rules. The
// rows are rebuilt only when the sections or their tracks change.
const tracksMenu = createPopupMenu({ button: trkBtn, menu: trkMenu });
const CHOOSE_TRACK = { text: id => playback.chooseText(id), audio: key => playback.chooseAudio(key) };

function renderTracks(view) {
  const shape = JSON.stringify(view.sections.map(section => [section.key, section.items.map(item => item.id)]));
  const hadFocus = trkMenu.contains(document.activeElement);
  // The section the focus was in: it goes back to that one when the rows are rebuilt.
  const focusSection = hadFocus ? view.sections.findIndex((_, i) => trkMenu.children[i]?.contains(document.activeElement)) : -1;
  trkWrap.style.display = view.sections.length ? '' : 'none';
  if (!view.sections.length) {
    tracksMenu.setOpen(false);
    trkMenu.innerHTML = '';
    trkMenu.dataset.shape = '';
    // The focus was on a row of a menu that is gone.
    if (hadFocus) qualBtn.focus();
    return;
  }
  const rebuilt = trkMenu.dataset.shape !== shape;
  if (rebuilt) {
    trkMenu.dataset.shape = shape;
    trkMenu.innerHTML = '';
    for (const section of view.sections) {
      const group = document.createElement('div');
      group.className = 'pgroup';
      group.setAttribute('role', 'group');
      group.setAttribute('aria-label', section.title);
      const heading = document.createElement('div');
      heading.className = 'mh';
      heading.setAttribute('aria-hidden', 'true');
      heading.textContent = section.title;
      group.appendChild(heading);
      for (const item of section.items) group.appendChild(tracksMenu.makeRow(item.label, () => CHOOSE_TRACK[section.key](item.id)));
      trkMenu.appendChild(group);
    }
  }
  tracksMenu.markRows(view.sections.flatMap(section => section.items));
  // An update that only moves a check (ABR changes the variant while the viewer
  // walks the menu) leaves the focus where the viewer put it.
  if (hadFocus && rebuilt) {
    const rows = Array.from(trkMenu.children[focusSection]?.querySelectorAll('.qi') || []);
    (rows.find(el => el.classList.contains('active')) || rows[0] || tracksMenu.checkedRow())?.focus();
  }
}

// ── Fullscreen ────────────────────────────────────────────────────────────
function fullscreenElement() {
  return document.fullscreenElement || document.webkitFullscreenElement || null;
}

function toggleFullscreen() {
  if (fullscreenElement()) {
    if (document.exitFullscreen) {
      document.exitFullscreen().catch(() => {});
    } else if (document.webkitExitFullscreen) {
      document.webkitExitFullscreen();
    }
  } else {
    // A fullscreen page with the video still in the PiP window would be empty.
    // Not awaited: requestFullscreen must run while the click still counts
    // as a user gesture.
    if (inPip()) document.exitPictureInPicture().catch(() => {});
    enterFullscreen();
  }
}

function enterFullscreen() {
  if (wrap.requestFullscreen) {
    wrap.requestFullscreen().catch(() => {});
  } else if (wrap.webkitRequestFullscreen) {
    wrap.webkitRequestFullscreen();
  } else if (video.webkitEnterFullscreen) {
    video.webkitEnterFullscreen();
  }
}

function refreshFullscreenIcon() {
  const fs = !!fullscreenElement();
  icoExpand.style.display = fs ? 'none' : '';
  icoShrink.style.display = fs ? '' : 'none';
  nameControl(btnFs, fs ? '離開全螢幕' : '全螢幕', 'F');
}

document.addEventListener('fullscreenchange', refreshFullscreenIcon);
document.addEventListener('webkitfullscreenchange', refreshFullscreenIcon);
video.addEventListener('webkitbeginfullscreen', refreshFullscreenIcon);
video.addEventListener('webkitendfullscreen', refreshFullscreenIcon);

btnFs.addEventListener('click', toggleFullscreen);

// iOS Safari on a phone has no element fullscreen: the video goes into the
// system's own player, and leaving that player pauses the video. Closed with
// ✕, it pauses a few ms before the exit is reported and again some 400 ms
// after; swiped away, it pauses some 250 ms after. The viewer asked to leave
// fullscreen, not to pause, so these pauses are undone. A pause the viewer
// made inside fullscreen came well before the exit and stays. So does one made
// on the page afterwards: a touch or a key there ends the watch.
const NATIVE_EXIT_PAUSE_BEFORE = 500;
const NATIVE_EXIT_PAUSE_AFTER = 1500;
let lastPausedAt = -Infinity;  // forgotten on entering the system player
let undoPausesUntil = 0;       // a pause before this time belongs to the exit

function resumeAfterNativeExit() {
  if (!playback || video.ended) return;
  // No muted fallback: if the browser refuses, the video stays paused as before.
  playback.play(false).then(result => { if (result.ok) showControls(false); });
}

function handleNativeFullscreen(type) {
  const now = performance.now();
  switch (type) {
    case 'webkitbeginfullscreen':
      lastPausedAt = -Infinity;
      break;
    case 'pause':
      lastPausedAt = now;
      if (now < undoPausesUntil) resumeAfterNativeExit();
      break;
    case 'webkitendfullscreen':
      // Paused well before the exit: the viewer's own pause.
      if (video.paused && now - lastPausedAt >= NATIVE_EXIT_PAUSE_BEFORE) break;
      undoPausesUntil = now + NATIVE_EXIT_PAUSE_AFTER;
      if (video.paused) resumeAfterNativeExit();
      break;
    case 'input':
      undoPausesUntil = 0;
      break;
  }
}

for (const type of ['webkitbeginfullscreen', 'webkitendfullscreen', 'pause']) {
  video.addEventListener(type, () => handleNativeFullscreen(type));
}
for (const type of ['pointerdown', 'keydown']) {
  document.addEventListener(type, () => handleNativeFullscreen('input'), true);
}

// ── Picture-in-picture ────────────────────────────────────────────────────
const pipSupported = !!(document.pictureInPictureEnabled &&
  video.requestPictureInPicture && !video.disablePictureInPicture);

function inPip() {
  return !!document.pictureInPictureElement && document.pictureInPictureElement === video;
}

// videoHidden reports whether nobody can see the video: a hidden tab hides it
// unless it is playing in the PiP window.
function videoHidden() {
  return document.hidden && !inPip();
}

function pipAvailable() {
  return pipSupported && pipReady;
}

function refreshPipButton() {
  btnPip.style.display = pipAvailable() ? '' : 'none';
  const active = inPip();
  icoPipEnter.style.display = active ? 'none' : '';
  icoPipExit.style.display  = active ? '' : 'none';
  nameControl(btnPip, active ? '結束子母畫面' : '子母畫面', 'I');
}

async function togglePip() {
  if (!pipAvailable()) return;
  try {
    if (inPip()) {
      await document.exitPictureInPicture();
    } else {
      await video.requestPictureInPicture();
    }
  } catch (err) {
    console.warn('[pip failed]', err);
  }
}

function handleEnterPip() {
  wrap.classList.add('pip');
  refreshPipButton();
  showControls(true);
}

// Chrome's "back to tab" keeps playing and its ✕ pauses; both are left as is.
function handleLeavePip() {
  // The return button goes away with the placeholder; the keyboard moves to
  // the button that starts PiP again instead of falling back to the page.
  const returnHadFocus = document.activeElement === btnPipReturn;
  wrap.classList.remove('pip');
  refreshPipButton();
  if (returnHadFocus) btnPip.focus();
  showControls(false);
  if (document.hidden && playback) playback.visibilityChanged();
}

// Media Session actions show up as buttons in the PiP window. Seeking only
// makes sense for VOD; a live channel keeps just play and pause.
function setMediaSessionAction(action, handler) {
  try {
    navigator.mediaSession.setActionHandler(action, handler);
  } catch (_) {
    // The browser does not know this action.
  }
}

function refreshMediaSessionActions() {
  if (!('mediaSession' in navigator)) return;
  setMediaSessionAction('seekbackward', isLive ? null : () => seek(-10));
  setMediaSessionAction('seekforward',  isLive ? null : () => seek(+10));
}

// Lets Chrome move a playing video into PiP when the viewer switches tabs;
// whether it does is the browser's call.
function registerAutoPip() {
  if (!pipSupported || !('mediaSession' in navigator)) return;
  setMediaSessionAction('enterpictureinpicture', () => {
    if (pipReady && !inPip()) {
      video.requestPictureInPicture().catch(err => console.warn('[auto pip failed]', err));
    }
  });
}

btnPip.addEventListener('click', togglePip);
btnPipReturn.addEventListener('click', () => {
  if (inPip()) document.exitPictureInPicture().catch(() => {});
});

// ── Keyboard shortcuts ────────────────────────────────────────────────────
const shortcuts = createShortcuts({ now: () => performance.now() });

const SHORTCUT_ACTIONS = {
  toggle() { togglePlay(); showControls(false); },
  back() { seek(-SEEK_STEP); showControls(false); },
  forward() { seek(+SEEK_STEP); showControls(false); },
  backLong() { seek(-LONG_SEEK_STEP); showControls(false); },
  forwardLong() { seek(+LONG_SEEK_STEP); showControls(false); },
  louder() { changeVolume(+0.05); showControls(false); },
  quieter() { changeVolume(-0.05); showControls(false); },
  mute() { setMuted(!video.muted); showControls(false); },
  fullscreen() { toggleFullscreen(); },
  pip() { togglePip(); },
  subtitles() { if (playback) playback.toggleText(); showControls(false); },
  closeMenu() { closeAllMenus(); },
  seekTo(tenths) {
    seekToFraction(tenths / 10);
    showControls(false);
  },
};

// What has the keyboard, as the shortcuts need to know it.
function keyboardFocus(target) {
  const el = target instanceof HTMLElement ? target : null;
  return {
    tag: el ? el.tagName : '', type: el ? el.type : '',
    editable: !!el && el.isContentEditable,
    tabbed: tabbedIntoControls, menuItem: !!el && popupMenus.some(popup => popup.menu.contains(el)),
  };
}

function handleShortcutKey(e) {
  // The quality menu handles its own arrow keys and prevents their default.
  if (e.defaultPrevented) return;
  const hit = shortcuts.read(e, keyboardFocus(e.target));
  if (!hit) return;
  // Escape stays the browser's too: it is also how a viewer leaves fullscreen.
  if (hit.action !== 'closeMenu') e.preventDefault();
  if (hit.run) SHORTCUT_ACTIONS[hit.action](hit.value);
}

document.addEventListener('keydown', handleShortcutKey);

// ── Error ─────────────────────────────────────────────────────────────────
// retry offers a button that reloads the page; an unsupported browser gets none.
function showError(msg, { retry = true, detail = '' } = {}) {
  errorMsg.textContent = msg;
  errorDetail.textContent = detail;
  btnRetry.hidden = !retry;
  errorBox.classList.add('show');
  setStartOverlayVisible(false);
}

// A reload starts over from init: every error shown here either stopped init
// or came after recovery gave up, so there is no player state worth keeping.
btnRetry.addEventListener('click', () => location.reload());

document.addEventListener('DOMContentLoaded', init);

// ── Cleanup on page unload (mobile-Safari friendly) ──────────────────────
window.addEventListener('pagehide', () => {
  if (playback) playback.dispose();
});

// pagehide also fires when the page enters the back/forward cache, so a page
// restored from it has a destroyed player: load it again.
window.addEventListener('pageshow', e => {
  if (e.persisted) location.reload();
});
