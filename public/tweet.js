// Result page state: actions stay mounted while the post is enriched.
import { mountActionDock } from './action-dock.js';
import { copyText, diagnosticPanel, reportFailure, showReference } from './diagnostics.js';
import { copyIcon, downloadIcon, h, linkIcon } from './dom.js';
import { tweetShareUrl } from './post-data.js';
import { openExportDialog, showViewer } from './post-dialogs.js';
import { createParseProgress } from './parse-progress.js';
import { renderPost } from './post-view.js';
import { consumeRefresh, removeViewFlag, tweetRequests, TweetError, viewState } from './tweet-request.js';
import { bindXLinkForm, fitLinkInput } from './x-link.js';

function viewToolbar(state) {
  const toggles = [
    ['noFather', 'f', '无上文', '不显示父帖（-F）', 'F'],
    ['noSon', 's', '无引用', '不显示引用子帖（-S）', 'S'],
    ['translationOnly', 't', '仅译文', '只显示译文，方便存档（-T）', 'T'],
  ];
  const toggle = (key, alias) => {
    const next = new URLSearchParams(location.search);
    const active = state[key];
    next.delete(key);
    next.delete(alias);
    removeViewFlag(next, alias);
    if (!active) next.set(key, '1');
    const query = next.toString();
    location.href = location.pathname + (query ? `?${query}` : '');
  };
  const chips = toggles.map(([key, alias, label, title, flag]) => h('button', {
    type: 'button',
    class: `view-chip${state[key] ? ' is-active' : ''}`,
    title,
    'aria-label': `${label}（-${flag}）`,
    'aria-pressed': state[key] ? 'true' : 'false',
    onClick: () => toggle(key, alias),
  }, label, h('span', { class: 'view-key' }, `-${flag}`)));
  chips.push(h('button', {
    type: 'button',
    class: 'view-chip view-chip--refresh',
    title: '跳过缓存，重新解析这条帖子（-R）',
    'aria-label': '重新解析（-R）',
    onClick: () => {
      const next = new URLSearchParams(location.search);
      next.set('refresh', '1');
      location.href = location.pathname + '?' + next.toString();
    },
  }, '重新解析', h('span', { class: 'view-key' }, '-R')));
  return h('div', { class: 'view-bar', role: 'group', 'aria-label': '视图选项' }, ...chips);
}

function sideParsePanel() {
  const input = h('textarea', {
    class: 'side-parse-input', rows: '1', inputmode: 'url', dir: 'ltr',
    autocapitalize: 'off', autocorrect: 'off', spellcheck: 'false',
    placeholder: 'https://x.com/...', 'aria-label': '解析新链接',
  });
  const error = h('div', { id: 'side-parse-error', class: 'input-error side-parse-error', role: 'alert' });
  const form = h('form', { class: 'side-parse', autocomplete: 'off' },
    input, h('button', { class: 'btn btn-primary side-parse-submit', type: 'submit' }, '解析'), error);
  const fit = () => fitLinkInput(input, matchMedia('(max-width: 960px)').matches
    ? Math.min(120, (window.visualViewport?.height ?? innerHeight) * 0.24) : 120);
  bindXLinkForm(form, input, error, fit);
  return { form, input, fit };
}

function errorDetails(error, onCopyError) {
  const reference = h('div', { class: 'response-reference' });
  showReference(reference, error.reference, { missing: true, onCopyError });
  return [h('p', { class: 'muted', role: 'status' }, error.message, ' ', h('code', {}, error.code)), reference];
}

function updatePost(content, tweet, handlers, notice) {
  const before = content.querySelector('.card-main')?.getBoundingClientRect();
  const active = document.activeElement;
  const photoIndex = content.contains(active) && active.matches('.card-main .media-item')
    ? [...content.querySelectorAll('.card-main .media-item')].indexOf(active) : -1;
  content.replaceChildren(...renderPost(tweet, handlers));
  notice.hidden = true;
  notice.replaceChildren();
  // If enrichment inserts parents above a visible root, keep the root at
  // the same reading position. Do not skip new context at the top of a page.
  if (before && scrollY > 0 && before.bottom > 0 && before.top < innerHeight) {
    const top = content.querySelector('.card-main').getBoundingClientRect().top;
    if (Math.abs(top - before.top) >= 1) scrollBy(0, top - before.top);
  }
  if (photoIndex >= 0) content.querySelectorAll('.card-main .media-item')[photoIndex]?.focus({ preventScroll: true });
}

async function boot() {
  const path = location.pathname;
  const view = viewState();
  const container = document.getElementById('view');
  const lifetime = new AbortController();
  // Keep the page usable when restored from the back/forward cache.
  window.addEventListener('pagehide', (event) => { if (!event.persisted) lifetime.abort(); });
  const signal = lifetime.signal;
  const requests = tweetRequests(path, view, signal);
  const progress = createParseProgress({ label: '正在解析', detail: '正在读取原帖' });
  container.append(h('div', { class: 'parse-stage' }, progress.element));
  let snapshot;
  try {
    snapshot = await requests.quick();
    progress.set(92, '正在整理帖子内容');
    const requested = /\/status\/(\d+)\/?$/.exec(path)?.[1];
    if (requested && snapshot.tweet.id !== requested) {
      throw new TweetError('解析结果与请求的原帖不一致。', 'POST_MISMATCH', snapshot.reference);
    }
    consumeRefresh();
  } catch (error) {
    progress.stop();
    if (signal.aborted) return;
    const diagnostics = diagnosticPanel();
    container.replaceChildren(h('div', { class: 'error-state' }, h('h2', {}, '解析失败'),
      ...errorDetails(error, () => reportFailure(diagnostics, 'copy-reference', null, error.reference)),
      h('button', { class: 'btn', type: 'button', onClick: () => location.reload() }, '重试'), diagnostics));
    return;
  }
  progress.finish();
  progress.stop();

  const notice = h('div', { class: 'enrichment-status', hidden: '' });
  const content = h('div', { class: 'post-content' });
  const main = h('div', { class: 'main-col' }, notice, content);
  const trace = h('div', { class: 'card-trace' });
  const diagnostics = diagnosticPanel();
  const share = h('a', { class: 'btn btn-ghost fab', target: '_blank', rel: 'noreferrer noopener',
    title: '查看原帖', 'aria-label': '查看原帖' }, linkIcon(), h('span', { class: 'action-label' }, '查看原帖'));
  const copyLabel = h('span', { class: 'action-label' }, '复制链接');
  let copyTimer;
  const copy = h('button', { class: 'btn btn-ghost fab js-copy', type: 'button', 'aria-label': '复制原帖链接',
    onClick: async () => {
      try {
        await copyText(share.href);
        copyLabel.textContent = '已复制';
      } catch (error) {
        copyLabel.textContent = '复制失败';
        report('copy-link', error);
      }
      clearTimeout(copyTimer);
      copyTimer = setTimeout(() => { copyLabel.textContent = '复制链接'; }, 1600);
    },
  }, copyIcon(), copyLabel);
  let pendingFull;
  let opening = false;
  const archive = h('button', {
    class: 'btn btn-primary fab js-export', type: 'button', title: '图片存档（-P）', 'aria-label': '图片存档（-P）',
    onClick: () => {
      if (opening) return;
      opening = true;
      // Join enrichment already in flight. After a failure, export the current
      // snapshot immediately; retry is explicit and independent of the export.
      openExportDialog(async () => {
        await pendingFull;
        return snapshot;
      }, archive, () => { opening = false; });
    },
  }, downloadIcon(), h('span', { class: 'action-label' }, '图片存档'), h('span', { class: 'action-key' }, '-P'));

  const { form, input, fit } = sideParsePanel();
  const actions = h('div', { class: 'side-actions' }, viewToolbar(view), form, archive, share, copy, trace);
  const rail = h('aside', { class: 'side-rail', 'aria-label': '帖子操作' }, actions);
  container.replaceChildren(h('div', { class: 'thread-wrap' }, h('div', { class: 'content-grid' }, main, rail)));
  mountActionDock(actions, input, fit);

  function report(operation, error, reference = snapshot.reference, panel = diagnostics) {
    if (panel === diagnostics && !panel.isConnected) trace.before(panel);
    reportFailure(panel, operation, error, reference);
    if (panel === diagnostics && matchMedia('(max-width: 960px)').matches) {
      actions.scrollTop += Math.max(0, panel.getBoundingClientRect().bottom - actions.getBoundingClientRect().bottom + 8);
    }
  }
  const onCopyError = () => report('copy-reference', null);
  function display(next) {
    snapshot = next;
    const { tweet, reference } = next;
    share.href = tweetShareUrl(tweet);
    showReference(trace, reference, { onCopyError });
    updatePost(content, tweet, {
      onPhoto: (photos, index, trigger) => showViewer(photos, index, next, trigger,
        () => content.querySelectorAll('.card-main .media-item')[index] ?? archive),
      onMediaFailure: (operation, error, panel) => report(operation, error, reference, panel),
    }, notice);
    document.title = `${tweet.author?.name ?? ''} (@${tweet.author?.screenName ?? ''})`;
  }

  const fullDiagnostics = diagnosticPanel();
  const status = h('p', { class: 'pending muted small', role: 'status' }, '译文补全中…');
  const retry = h('button', { class: 'btn', type: 'button', onClick: complete }, '重试补全');
  let enrichmentProgress;
  function stopEnrichmentProgress() {
    enrichmentProgress?.stop();
    enrichmentProgress = null;
  }
  function complete() {
    if (pendingFull || signal.aborted) return;
    notice.hidden = false;
    status.textContent = '译文补全中…';
    stopEnrichmentProgress();
    enrichmentProgress = createParseProgress({ label: '译文补全', detail: '正在补全翻译', compact: true });
    notice.replaceChildren(status, enrichmentProgress.element);
    retry.setAttribute('aria-disabled', 'true');
    pendingFull = requests.full().then((full) => {
      if (signal.aborted) {
        stopEnrichmentProgress();
        return;
      }
      if (full.tweet.id !== snapshot.tweet.id || full.tweet.translationPending) {
        throw new TweetError('未收到完整的原帖结果。', 'FULL_INCOMPLETE', full.reference);
      }
      stopEnrichmentProgress();
      const retryFocused = notice.contains(document.activeElement);
      display(full);
      if (retryFocused) archive.focus({ preventScroll: true });
    }).catch((error) => {
      stopEnrichmentProgress();
      if (signal.aborted) return;
      const retryFocused = document.activeElement === retry;
      retry.removeAttribute('aria-disabled');
      status.textContent = '补全失败，仍可导出当前结果。';
      fullDiagnostics.hidden = true;
      notice.replaceChildren(status, ...errorDetails(error, () => reportFailure(fullDiagnostics, 'copy-reference', null, error.reference)), retry, fullDiagnostics);
      if (retryFocused) retry.focus({ preventScroll: true });
    }).finally(() => { pendingFull = null; });
  }
  display(snapshot);
  if (snapshot.tweet.translationPending) complete();
}

boot();
