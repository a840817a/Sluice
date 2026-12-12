// Admin REST calls. Every request funnels through request(), so there is exactly
// one place that decides what an error looks like.

const BASE = '/admin/api/channels';

/**
 * Thrown for any non-2xx response, carrying the server's own error message when
 * it sent one so callers never have to re-parse the body. code is the server's
 * stable error name; field and item name the form field and 1-based list
 * position at fault, when the server said.
 */
class ApiError extends Error {
  constructor(message, status, body) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = body.code;
    this.field = body.field;
    this.item = body.item;
  }
}

async function request(path, { method = 'GET', body, signal } = {}) {
  const init = { method, signal, headers: { Accept: 'application/json' } };
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }

  const res = await fetch(path, init);

  // 204 and empty bodies are legal; treat an unparseable body as no data rather
  // than as a failure, so a successful action is never reported as an error.
  let data = null;
  const text = await res.text();
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }

  // The session expired or was ended elsewhere: go log in again.
  if (res.status === 401) {
    window.location.assign('/admin/login');
  }

  if (!res.ok) {
    throw new ApiError((data && data.error) || `HTTP ${res.status}`, res.status, data || {});
  }
  return data;
}

/** Lists every configured channel with its config and live status. */
export function listChannels(signal) {
  return request(BASE, { signal });
}

export function createChannel(cfg) {
  return request(BASE, { method: 'POST', body: cfg });
}

export function updateChannel(id, cfg) {
  return request(`${BASE}/${encodeURIComponent(id)}`, { method: 'PUT', body: cfg });
}

export function deleteChannel(id, { purge = false } = {}) {
  const query = purge ? '?purge=true' : '';
  return request(`${BASE}/${encodeURIComponent(id)}${query}`, { method: 'DELETE' });
}

export function restartChannel(id) {
  return request(`${BASE}/${encodeURIComponent(id)}/restart`, { method: 'POST' });
}

export function stopChannel(id) {
  return request(`${BASE}/${encodeURIComponent(id)}/stop`, { method: 'POST' });
}

export function transitionToVOD(id) {
  return request(`${BASE}/${encodeURIComponent(id)}/transition-to-vod`, { method: 'POST' });
}

export function restoreToLive(id) {
  return request(`${BASE}/${encodeURIComponent(id)}/restore-to-live`, { method: 'POST' });
}

/** Adds "kid:key" strings to a DASH decrypt channel; resolves to {added_kids}. */
export function addKeys(id, keys) {
  return request(`${BASE}/${encodeURIComponent(id)}/keys`, { method: 'POST', body: { content_keys: keys } });
}

/** The disk's free space, what the gateway's directories hold, and the directories no channel owns. */
export function getDisk(signal) {
  return request('/admin/api/disk', { signal });
}

// ── Exports ─────────────────────────────────────────────────────────────────

const EXPORTS = '/admin/api/exports';

/**
 * Asks whether a selection can be exported. Always resolves for a known channel,
 * eligible or not; an empty selection evaluates the default.
 */
export function preflightExport(channelId, selection, signal) {
  return request(`${BASE}/${encodeURIComponent(channelId)}/exports/preflight`,
    { method: 'POST', body: selection || {}, signal });
}

/** Queues an Export. A refusal (409, 507) rejects with the server's message. */
export function startExport(channelId, selection) {
  return request(`${BASE}/${encodeURIComponent(channelId)}/exports`, { method: 'POST', body: selection });
}

/** Lists Exports, newest first; every channel's when no channel is given. */
export function listExports(signal) {
  return request(EXPORTS, { signal });
}

export function cancelExport(id) {
  return request(`${EXPORTS}/${encodeURIComponent(id)}/cancel`, { method: 'POST' });
}

export function deleteExport(id) {
  return request(`${EXPORTS}/${encodeURIComponent(id)}`, { method: 'DELETE' });
}

/** Download URL of a completed Export. A plain link: the browser sends the session cookie with it. */
export function exportFileURL(id) {
  return `${EXPORTS}/${encodeURIComponent(id)}/file`;
}
