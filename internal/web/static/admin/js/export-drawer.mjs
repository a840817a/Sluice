// What the Export drawer and the Exports lists decide: when to ask the server
// about the form, which answers still belong to the drawer that is open, when
// Start is allowed, and what a row of an Exports list shows. Nothing here
// touches the DOM; exports.js reads the form into plain values and draws the
// state this hands it.

import * as fmt from './format.mjs';

/**
 * A refused start as { text, detail }. 409 and 507 are explained here; the
 * re-check that follows lists the reasons. Anything else is a failure like
 * any other action's.
 */
function startFailure(err) {
  if (err.status === 507) return { text: '磁碟空間不足，無法開始匯出。', detail: '' };
  if (err.status === 409) return { text: '無法開始匯出：可以匯出的內容已經改變，請看重新檢查的結果。', detail: '' };
  return fmt.failureText('無法開始匯出', err);
}

/**
 * The drawer's state machine. `api` is { preflight(id, selection), start(id,
 * selection) }; `readSelection()` is the selection the form describes now, with
 * the keys the API takes (video_rep, audio_reps, period_id, allow_holes).
 * `render(state)` is called after every change:
 *
 *   { channelId, open, populated, checking, recheck, eligible, submitting,
 *     loading, canSubmit, error, answer, build }
 *
 * `error` is { text, source: 'preflight' | 'start', detail } or null. `answer`
 * is the last preflight answer for this opening, with `options` always a list.
 * `build` is set on the render that first carries an answer: null when the
 * controls are right as they are, otherwise { selection, initial } to rebuild
 * them keeping `selection`, and `initial` for the first answer, when the form
 * starts from the server's default. Controls are rebuilt while that render is
 * drawn, and canSubmit reads them, so it is sent again afterwards.
 *
 * One opening of the drawer is a `session`, bumped on every open and close, so
 * a response that arrives after the drawer was closed or reopened for another
 * channel is dropped instead of drawn over it.
 */
export function createExportDrawer({ api, readSelection, render, notify, changed }) {
  let session = 0;
  let channelId = null;
  let open = false;
  let populated = false; // the form took its first values from the server's default
  let optionsSig = '';   // what the option controls were last built from
  let checking = false;  // a preflight is in flight (single-flight)
  let recheck = false;   // the form changed while it was: run once more afterwards
  let eligible = false;  // the last answer for the current form says go
  let submitting = false;
  let error = null;      // a preflight answer replaces a preflight error, but must
                         // leave a refused start alone: the refusal is followed by
                         // a re-check at once, and clearing it there wiped the
                         // message before anyone read it
  let answer = null;

  function snapshot(build) {
    return {
      channelId, open, populated, checking, recheck, eligible, submitting,
      loading: checking || recheck,
      canSubmit: !submitting && !checking && !recheck && eligible && !!readSelection().video_rep,
      error, answer, build,
    };
  }

  function emit(build = null) {
    render(snapshot(build));
    if (build) render(snapshot(null));
  }

  /**
   * Asks the server about the form as it is now. One request at a time: a
   * change made while one is out only marks the form dirty, and one more
   * request, with the latest values, runs when the first lands. Its answer is
   * not drawn, since it describes a form that no longer exists.
   */
  async function runPreflight() {
    if (!channelId) return;
    if (checking) {
      recheck = true;
      emit();
      return;
    }
    const mine = session;
    const id = channelId;
    // The first call sends nothing, so the server picks its default selection.
    const sel = populated ? readSelection() : {};
    checking = true;
    recheck = false;
    eligible = false;
    emit();
    let result = null;
    try {
      result = await api.preflight(id, sel);
    } catch (err) {
      if (mine === session) {
        const failure = fmt.failureText('無法檢查可以匯出的內容', err);
        error = { text: failure.text, source: 'preflight', detail: failure.detail };
      }
    } finally {
      if (mine === session) checking = false;
    }
    if (mine !== session) return;
    if (recheck) {
      runPreflight();
      return;
    }
    if (result) applyAnswer(result);
    else emit();
  }

  function applyAnswer(p) {
    if (error && error.source === 'preflight') error = null;
    answer = { ...p, options: p.options || [] };
    const sig = JSON.stringify([
      answer.options.map(o => [o.rep_id, o.kind, o.selectable, o.segments, o.bytes, o.problem && o.problem.code, o.encrypted]),
      answer.periods,
    ]);
    let build = null;
    if (!populated) {
      // First answer: the form starts as the server's default selection.
      build = { selection: answer.default || answer.selection || {}, initial: true };
      populated = true;
      optionsSig = sig;
    } else if (sig !== optionsSig) {
      build = { selection: readSelection(), initial: false };
      optionsSig = sig;
    }
    eligible = !!answer.eligible;
    emit(build);
  }

  function close() {
    session++;
    channelId = null;
    open = false;
    emit();
  }

  return {
    open(id) {
      session++;
      channelId = id;
      open = true;
      populated = false;
      optionsSig = '';
      checking = false;
      recheck = false;
      eligible = false;
      submitting = false;
      error = null;
      answer = null;
      emit();
      runPreflight();
    },

    close,

    /** A control of the form changed: ask again. */
    formChanged() {
      eligible = false;
      emit();
      runPreflight();
    },

    async submit() {
      if (!channelId || submitting || checking || recheck || !eligible) return;
      const mine = session;
      const id = channelId;
      const sel = readSelection();
      submitting = true;
      error = null;
      emit();
      try {
        await api.start(id, sel);
        notify('已開始匯出', 'ok');
        if (mine === session) close();
        changed();
      } catch (err) {
        // 409 (no longer exportable) and 507 (disk). The error goes in the
        // drawer, where the operator is, and survives the re-check below; the
        // toast only when the drawer has since been closed or reopened.
        const failure = startFailure(err);
        if (mine !== session) notify(failure.text, 'err', { detail: failure.detail });
        if (mine === session) {
          error = { text: failure.text, source: 'start', detail: failure.detail };
          submitting = false;
          eligible = false;
          runPreflight();
        }
      } finally {
        submitting = false;
        if (mine === session) emit();
      }
    },
  };
}

/**
 * Cancel and delete of one Export. `confirm(options)` resolves to whether the
 * operator agreed; `job` is the last-seen Job, for its file name.
 */
export function exportActions({ api, confirm, notify, changed }) {
  return {
    async cancel(id) {
      try {
        await api.cancel(id);
        notify('已要求取消匯出', 'ok');
      } catch (err) {
        const failure = fmt.failureText('無法取消匯出', err);
        notify(failure.text, 'err', { detail: failure.detail });
      }
      changed();
    },

    async remove(id, job) {
      const ok = await confirm({
        title: '刪除匯出檔？',
        body: [`「${(job && job.filename) || id}」會從磁碟移除，無法復原。`],
        confirmLabel: '刪除',
        destructive: true,
      });
      if (!ok) return;
      try {
        await api.remove(id);
        notify('已刪除匯出檔', 'ok');
      } catch (err) {
        const failure = fmt.failureText('無法刪除匯出檔', err);
        notify(failure.text, 'err', { detail: failure.detail });
      }
      changed();
    },
  };
}

/**
 * Splits one poll's Exports by where they are shown: a card's own list for a
 * channel that exists, and the page-level list for the Exports whose channel is
 * gone. `channels` is the /admin/api/channels payload, id → {config, status}.
 */
export function groupExports(list, channels) {
  const byChannel = new Map();
  const orphans = [];
  list.forEach(j => {
    if (j.channel_id in channels) {
      if (!byChannel.has(j.channel_id)) byChannel.set(j.channel_id, []);
      byChannel.get(j.channel_id).push(j);
    } else {
      orphans.push(j);
    }
  });
  return { byChannel, orphans };
}

/**
 * The drawer's size line for preflight answer p, as { text, over }, or null
 * without an answer. It is marked over when the server refused for disk
 * space: the server keeps a margin beyond the estimate, so comparing the
 * estimate with the free space here would leave some refusals unmarked.
 */
export function sizeView(p) {
  if (!p) return null;
  const free = p.free_bytes > 0 ? `可用空間 ${fmt.bytes(p.free_bytes)}` : '可用空間未知';
  return {
    text: `預估最多 ${fmt.bytes(p.estimated_bytes)} · ${free}`,
    over: (p.reasons || []).some(r => r.code === 'disk_insufficient'),
  };
}

/**
 * Whether the drawer's "export anyway" row is shown for preflight answer p.
 * Once the box is ticked, holes are no longer a reason, so `overridable`
 * turns false; the row stays for as long as there are holes to accept.
 * `allowed` is whether the box is ticked now.
 */
export function allowHolesRowVisible(p, allowed) {
  if (!p) return false;
  return !!p.overridable || (allowed && (p.holes || []).length > 0);
}

export const STATE_TAG = { queued: 'stopped', running: 'ingesting', completed: 'ok', failed: 'failed', canceled: 'stopped' };

/**
 * What one row of an Exports list shows, as { refs } over the data-f names of
 * the row template. `showChannel` is false where the row sits inside its
 * channel's own card, which then names no channel.
 */
export function exportRowView(job, showChannel) {
  let size = '';
  if (job.state === 'completed') size = fmt.bytes(job.size_bytes);
  else if (job.state === 'running' && job.progress && job.progress.total_bytes > 0) {
    size = `${fmt.bytes(job.progress.done_bytes)} / ${fmt.bytes(job.progress.total_bytes)}`;
  } else if (job.state === 'queued' || job.state === 'running') size = `預估最多 ${fmt.bytes(job.estimated_bytes)}`;

  const active = fmt.exportActive(job);
  const error = job.state === 'failed' ? fmt.exportErrorText(job.error) : '';
  return {
    refs: {
      state: { cls: `tag ${STATE_TAG[job.state] || ''}`, text: fmt.exportStateLabel(job.state) },
      name: { text: job.filename, attrs: { title: job.filename || '' } },
      channel: { hidden: !showChannel, text: showChannel ? job.channel_id : '' },
      size: { text: size },
      time: { text: fmt.shortTime(job.created_at) },
      error: { hidden: !error, text: error },
      download: { hidden: job.state !== 'completed' },
      cancel: { hidden: !active },
      del: { hidden: active },
    },
  };
}
