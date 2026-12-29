import qrcode from '/assets/qrcode.mjs';
import { xSharePath } from './x-link.js';

export const POST_MARK_SIZE = 64;

const dateFormatter = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
});

export function formatDate(value) {
  if (!value) return '';
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? '' : dateFormatter.format(date);
}


export function safeHttpUrl(value) {
  try {
    const parsed = new URL(String(value ?? ''), location.href);
    return /^https?:$/.test(parsed.protocol) ? parsed.href : '';
  } catch { return ''; }
}

export function formatCount(value) {
  const n = Number(value) || 0;
  if (n >= 1_000_000_000) return `${(n / 1_000_000_000).toFixed(1).replace(/\.0$/, '')}B`;
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(1).replace(/\.0$/, '')}K`;
  return String(n);
}

export function authorDisplayName(author) {
  return String(author?.name || author?.screenName || '未知用户');
}

export function authorHandle(author) {
  const screenName = String(author?.screenName ?? '').trim();
  return screenName ? `@${screenName}` : '';
}

export function authorInitial(author) {
  return Array.from(authorDisplayName(author))[0] || '?';
}

export function tweetShareUrl(tweet) {
  const id = String(tweet?.id ?? '');
  const source = String(tweet?.url ?? '').trim();
  const path = /^https?:\/\//i.test(source) ? xSharePath(source) : '';
  if (/^\/[^/]+\/status\//.test(path) && path.endsWith('/' + id)) return 'https://x.com' + path;
  const handle = String(tweet?.author?.screenName ?? '').trim();
  const user = /^[a-z0-9_]{1,20}$/i.test(handle) ? handle : 'i';
  return `https://x.com/${user}/status/${encodeURIComponent(id)}`;
}

/** Same QR symbol as the export card: level M, light modules on a dark field. */
export function qrMatrix(value) {
  const qr = qrcode(0, 'M');
  qr.addData(String(value ?? ''));
  qr.make();
  const count = qr.getModuleCount();
  const rows = [];
  for (let row = 0; row < count; row++) {
    const line = [];
    for (let col = 0; col < count; col++) line.push(qr.isDark(row, col));
    rows.push(line);
  }
  return rows;
}

export function translationIsPartial(tweet) {
  return Boolean(tweet?.translationPartial || tweet?.translationPending);
}

export function pollStatusLabel(status) {
  const value = String(status ?? '').trim();
  const key = value.toLowerCase();
  if (!key) return '';
  if (key === 'open' || key === 'active' || key === '进行中') return '进行中';
  if (key === 'closed' || key === 'ended' || key === '已结束') return '已结束';
  return value;
}


export function imageFilename(tweet) {
  const name = String(tweet.author?.name ?? '').replace(/[\\/:*?"<>|#\s]+/g, '-').replace(/^-+|-+$/g, '') || tweet.author?.screenName || tweet.id;
  const screenName = String(tweet.author?.screenName ?? '').replace(/[^A-Za-z0-9_]/g, '') || 'X';
  const raw = String(tweet.text ?? '').split('\n')[0]
    .replace(/https?:\/\/\S+/g, ' ')
    .replace(/@[A-Za-z0-9_]+/g, ' ')
    .replace(/[\\/:*?"<>|#]/g, ' ')
    .replace(/\s+/g, '-')
    .replace(/^-+|-+$/g, '');
  const title = [...raw].slice(0, 40).join('').replace(/-+$/g, '');
  return `${['X', name, screenName, title || tweet.id].filter(Boolean).join('-').slice(0, 120).replace(/-+$/g, '')}.png`;
}

export function videoFilename(tweet) {
  return imageFilename(tweet).replace(/\.png$/, '.mp4');
}

export function linkCardDomain(card) {
  const domain = String(card?.domain ?? '').trim();
  if (domain) return domain;
  try { return new URL(String(card?.url ?? '')).hostname; } catch { return ''; }
}

// Mirrors Go model.isPlayerLink: only video paths, not a whole video host.
function isPlayerLink(value) {
  let parsed;
  try { parsed = new URL(String(value ?? '')); } catch { return false; }
  const host = parsed.hostname.toLowerCase().replace(/^www\./, '');
  const path = parsed.pathname.toLowerCase();
  const nonEmpty = path.replace(/^\/+|\/+$/g, '') !== '';
  switch (host) {
    case 'youtu.be': return nonEmpty;
    case 'youtube.com': return path === '/watch' || /^\/(shorts|live|embed)\//.test(path);
    case 'vimeo.com': return /^\d+$/.test(path.replace(/^\/+|\/+$/g, ''));
    case 'bilibili.com': return path.startsWith('/video/');
    case 'b23.tv': return nonEmpty;
    case 'twitch.tv': return path.startsWith('/videos/') || path.includes('/clip/');
    case 'dailymotion.com': return path.startsWith('/video/');
    case 'nicovideo.jp': return path.startsWith('/watch/');
    default: return false;
  }
}

/** Backend kind wins; old payloads fall back to host and thumbnail ratio. */
export function linkCardKind(card) {
  const kind = String(card?.kind ?? '').trim();
  if (kind === 'summary' || kind === 'summary_large_image' || kind === 'player') return kind;
  if (isPlayerLink(card?.url)) return 'player';
  const width = Number(card?.imageWidth);
  const height = Number(card?.imageHeight);
  if (width > 0 && height > 0) return width / height >= 1.7 ? 'summary_large_image' : 'summary';
  if (width > 0) return 'summary_large_image';
  return 'summary';
}

export function linkCardDuration(card) {
  const raw = card?.duration;
  if (typeof raw === 'string') {
    const value = raw.trim();
    if (!value) return '';
    if (value.includes(':')) return value;
    const seconds = Number(value);
    return seconds > 0 ? formatDuration(seconds) : '';
  }
  const seconds = Number(raw);
  return seconds > 0 ? formatDuration(seconds) : '';
}

export function canvasMediaKind(item) {
  const type = String(item?.type ?? '').toLowerCase();
  if (type === 'video') return 'video';
  if (type === 'gif') return 'gif';
  return 'photo';
}

export function mediaImageUrl(item) {
  if (!item) return '';
  const raw = item.type === 'photo'
    ? (item.url || item.thumb || '')
    : (item.thumb || item.url || '');
  if (!raw || item.type !== 'photo') return raw;
  try {
    const url = new URL(raw, location.href);
    if (url.hostname === 'pbs.twimg.com' || url.hostname.endsWith('.pbs.twimg.com')) url.searchParams.set('name', 'large');
    return url.href;
  } catch {
    return raw;
  }
}

export function formatDuration(seconds) {
  const total = Math.max(0, Math.round(Number(seconds) || 0));
  const minutes = Math.floor(total / 60);
  return `${minutes}:${String(total % 60).padStart(2, '0')}`;
}

export const X_ICONS = {
  heart: 'M12 21.35C10.7 20.2 2 15.1 2 9.5 2 6 4.7 3.5 8 3.5c1.9 0 3.2.9 4 2 .8-1.1 2.1-2 4-2 3.3 0 6 2.5 6 6 0 5.6-8.7 10.7-10 11.85Z',
  retweet: ['m2 9 3-3 3 3', 'M13 18H7a2 2 0 0 1-2-2V6', 'm22 15-3 3-3-3', 'M11 6h6a2 2 0 0 1 2 2v10'],
  reply: 'M12 2.2C6.6 2.2 2.2 6.2 2.2 11.1c0 2.7 1.3 5.1 3.4 6.8v3.9l3.7-2.1c.9.2 1.8.3 2.7.3 5.4 0 9.8-4 9.8-8.9S17.4 2.2 12 2.2Z',
  views: 'M3 21h2.5v-8H3v8Zm5.4 0h2.5V3H8.4v18Zm5.5 0h2.5V9h-2.5v12Zm5.6 0H22V5.5h-2.5V21Z',
  bookmark: 'm19 21-7-4-7 4V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2v16z',
};
export const STROKE_ICONS = new Set(['retweet', 'bookmark']);

