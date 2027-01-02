import { h } from './dom.js';

const clamp = (value) => Math.max(0, Math.min(100, Number(value) || 0));

/**
 * Compact dark progress panel inspired by the reference progress-bar study:
 * title + percentage, a segmented glowing track, and a quiet status line.
 */
export function createParseProgress({ label = '正在解析', detail = '正在读取原帖', compact = false } = {}) {
  const valueNode = h('span', { class: 'parse-progress-value' }, '2%');
  const fill = h('span', { class: 'parse-progress-fill' });
  const head = h('span', { class: 'parse-progress-head-dot', 'aria-hidden': 'true' });
  const track = h('div', {
    class: 'parse-progress-track',
    role: 'progressbar',
    'aria-label': label,
    'aria-valuemin': '0',
    'aria-valuemax': '100',
    'aria-valuenow': '2',
  }, fill, head);
  const detailNode = compact ? null : h('span', { class: 'parse-progress-detail' }, detail);
  const element = h('section', { class: `parse-progress${compact ? ' is-compact' : ''}`, 'aria-label': label },
    h('div', { class: 'parse-progress-head' },
      h('span', { class: 'parse-progress-title' }, label),
      valueNode,
    ),
    track,
    compact ? null : h('div', { class: 'parse-progress-foot' },
      detailNode,
      h('span', { class: 'parse-progress-brand', 'aria-hidden': 'true' }, 'XPost'),
    ),
  );

  const reducedMotion = Boolean(window.matchMedia?.('(prefers-reduced-motion: reduce)')?.matches);
  let current = reducedMotion ? 12 : 2;
  let target = current;
  let stopped = false;
  let frame = 0;
  const started = performance.now();

  const paint = () => {
    const rounded = Math.round(current);
    element.style.setProperty('--parse-progress', `${current.toFixed(2)}%`);
    valueNode.textContent = `${rounded}%`;
    track.setAttribute('aria-valuenow', String(rounded));
  };

  const stop = () => {
    if (stopped) return;
    stopped = true;
    if (frame) cancelAnimationFrame(frame);
    frame = 0;
  };

  const tick = (now) => {
    if (stopped) return;
    const elapsed = Math.max(0, now - started);
    // Ease toward 88% while the request is in flight; the real response replaces the card.
    const drift = 10 + 78 * (1 - Math.exp(-elapsed / 6500));
    target = Math.max(target, Math.min(88, drift));
    current += (target - current) * 0.08;
    if (target - current < 0.05) current = target;
    paint();
    if (current < 88) frame = requestAnimationFrame(tick);
  };

  const set = (value, nextDetail) => {
    if (stopped) return;
    current = Math.max(current, clamp(value));
    target = Math.max(target, current);
    if (nextDetail && detailNode) detailNode.textContent = nextDetail;
    paint();
    if (current >= 100) stop();
  };

  const finish = () => {
    if (stopped) return;
    current = 100;
    target = 100;
    paint();
  };

  paint();
  if (!reducedMotion) frame = requestAnimationFrame(tick);
  return { element, set, finish, stop };
}
