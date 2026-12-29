import { h } from './dom.js';

export function referenceValue(value) {
  // Opaque identifiers only. Never render an arbitrary proxy/header message.
  return typeof value === 'string' && /^[A-Za-z0-9_-]{1,128}$/.test(value) ? value : '';
}

export function responseReference(response) {
  return {
    traceId: referenceValue(response.headers.get('x-trace-id')),
    requestId: referenceValue(response.headers.get('x-request-id')),
  };
}

export async function copyText(text, within = document.body) {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(text);
    return;
  }
  const active = document.activeElement;
  const fallback = h('textarea', { readonly: '', class: 'clipboard-fallback', tabindex: '-1' });
  fallback.value = text;
  within.append(fallback);
  fallback.select();
  try {
    if (!document.execCommand?.('copy')) throw new Error('clipboard not available');
  } finally {
    fallback.remove();
    active?.focus({ preventScroll: true });
  }
}

function copyAction(label, value, feedback, onError) {
  return h('button', {
    type: 'button', class: 'btn btn-ghost diagnostic-copy', onClick: async (event) => {
      try {
        await copyText(value, event.currentTarget.closest('dialog') ?? document.body);
        feedback.textContent = '已复制';
      } catch {
        feedback.textContent = '复制失败，可选中文本手动复制。';
        onError?.();
      }
    },
  }, label);
}

export function showReference(target, reference = {}, { missing = false, onCopyError } = {}) {
  const { traceId, requestId } = reference;
  const restoreFocus = target.contains(document.activeElement);
  const feedback = h('span', { class: 'diagnostic-status', role: 'status' });
  const value = [traceId, requestId].filter(Boolean).join('\n');
  target.hidden = !value && !missing;
  target.replaceChildren(...[
    traceId ? h('span', { class: 'reference-value' }, `#${traceId}`) : null,
    requestId ? h('span', { class: 'reference-request' }, `请求 ${requestId}`) : null,
    !value && missing ? h('span', { class: 'reference-value' }, '未收到服务器编号。') : null,
    value ? copyAction('复制编号', value, feedback, onCopyError) : null,
    value ? h('span', { class: 'reference-help' }, '复制编号并提交给维护者或获授权的 AI。') : null,
    feedback,
  ].filter(Boolean));
  if (restoreFocus) target.querySelector('button')?.focus({ preventScroll: true });
}

const OPERATIONS = {
  'export-preview': '生成导出预览', 'export-render': '生成导出图片', 'export-save': '保存导出图片',
  'photo-load': '加载图片', 'photo-save': '保存图片', 'video-play': '播放视频',
  'copy-link': '复制原帖链接', 'copy-reference': '复制编号',
};
const OUTCOMES = { cancelled: '用户取消', browser: '浏览器限制或处理失败', network: '网络或资源读取失败', server: '服务端返回错误' };

export class LocalFailure extends Error {
  constructor(kind, reference = {}, message = '') {
    super(message);
    this.kind = kind;
    this.reference = reference;
  }
}

export function diagnosticPanel() {
  return h('div', { class: 'local-diagnostic', hidden: '' });
}

export function reportFailure(panel, operation, error, parseReference, hint = '') {
  const kind = error?.name === 'AbortError' ? 'cancelled' : error instanceof LocalFailure ? error.kind : 'browser';
  const reference = error instanceof LocalFailure ? error.reference : null;
  const yesNo = (ref) => ref?.traceId || ref?.requestId ? '有' : '无';
  const summary = [
    `操作码：${operation}/${kind}`,
    `时间：${new Date().toISOString()}`,
    `解析编号：${yesNo(parseReference)}`,
    `资源请求编号：${yesNo(reference)}`,
  ].join('\n');
  const feedback = h('span', { class: 'diagnostic-status', role: 'status' });
  panel.hidden = false;
  panel.replaceChildren(
    h('p', { role: 'status' }, `${OPERATIONS[operation]}：${OUTCOMES[kind]}。${hint}`),
    copyAction('复制诊断摘要', summary, feedback),
    h('span', { class: 'reference-help' }, '摘要仅在此浏览器生成，不会上传。解析编号不是此操作的日志。'),
    feedback,
  );
}

export function bindVideoFeedback(video, playButton, report) {
  let reportedLoadError = false;
  const loadFailure = () => {
    if (reportedLoadError) return;
    reportedLoadError = true;
    report('video-play', new LocalFailure(video.error?.code === MediaError.MEDIA_ERR_NETWORK ? 'network' : 'browser'));
  };
  video.addEventListener('error', loadFailure);
  (playButton ?? video).addEventListener('click', () => {
    if (!video.paused) return;
    video.play().catch((error) => {
      if (video.error) loadFailure(); else report('video-play', error);
    });
  });
}
