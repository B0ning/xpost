// XPost 帖子页：秒开基础数据，翻译/引用/父帖后台补全，查看器/下载/渲染成图片/二维码。
import qrcode from '/assets/qrcode.mjs';

const state = { tweet: null, photos: [] };

function decodeEntities(value) {
  const area = document.createElement('textarea');
  area.innerHTML = value ?? '';
  return area.value;
}
const dateFormatter = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false,
});

function formatDate(value) {
  if (!value) return '';
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? '' : dateFormatter.format(date);
}


function proxy(url) {
  return `/api/img?u=${encodeURIComponent(url)}`;
}

function videoProxy(url) {
  return `/api/video?u=${encodeURIComponent(url)}`;
}

function formatCount(value) {
  const n = Number(value) ?? 0;
  if (n >= 10_000) return `${(n / 10_000).toFixed(1).replace(/\.0$/, '')}万`;
  return String(n ?? 0);
}


function h(tag, props = {}, ...children) {
  const el = document.createElement(tag);
  for (const [key, value] of Object.entries(props ?? {})) {
    if (value == null || value === false) continue;
    if (key === 'class') el.className = value;
    else if (key.startsWith('on') && typeof value === 'function') el.addEventListener(key.slice(2).toLowerCase(), value);
    else if (key === 'style' && typeof value === 'object') Object.assign(el.style, value);
    else if (key === 'text') el.textContent = value;
    else el.setAttribute(key, value);
  }
  for (const child of children.flat(4)) {
    if (child == null || child === false) continue;
    el.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return el;
}

function imageFilename(tweet) {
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

function videoFilename(tweet) {
  return imageFilename(tweet).replace(/\.png$/, '.mp4');
}


function renderQuoteCard(quote) {
  if (!quote?.id) return null;
  const author = quote.author ?? {};
  return h('a', { class: 'quote-card', href: `/${author.screenName ?? 'i'}/status/${quote.id}` },
    h('span', { class: 'quote-tag' }, '引用'),
    h('div', { class: 'quote-head' },
      author.avatar ? h('img', { class: 'quote-avatar', src: proxy(author.avatar), alt: '' }) : h('span', { class: 'quote-avatar' }, (author.name ?? '?').slice(0, 1)),
      h('div', { class: 'quote-author' },
        h('div', { class: 'quote-name' }, author.name ?? '', author.verified ? h('span', { class: 'verified' }, '✔') : null),
      ),
    ),
    quote.text ? h('div', { class: 'quote-text' }, decodeEntities(quote.text)) : null,
    quote.translation ? h('div', { class: 'quote-translation muted' }, decodeEntities(quote.translation)) : null,
    (quote.media ?? []).slice(0, 1).map((media) => {
      if ((media.type === 'video' || media.type === 'gif') && media.videoUrl) {
        return renderVideoMedia(media, 'quote-media');
      }
      return media.thumb || media.url ? h('img', { class: 'quote-media', src: proxy(media.url || media.thumb), alt: '', loading: 'lazy' }) : null;
    }),
  );
}

function linkifyText(value) {
  const text = String(value ?? '');
  const nodes = [];
  const regex = /https?:\/\/[^\s<>"']+/g;
  let last = 0;
  for (const match of text.matchAll(regex)) {
    const start = match.index ?? 0;
    const url = match[0].replace(/[。，、；：！？）】》]+$/, '');
    if (start > last) nodes.push(text.slice(last, start));
    const articleLink = /^https?:\/\/(?:x|twitter)\.com\/i\/article\/(\d+)/.exec(url);
    nodes.push(h('a', { href: articleLink ? `/i/article/${articleLink[1]}` : url, target: '_blank', rel: 'noreferrer noopener' }, url));
    last = start + url.length;
  }
  if (last < text.length) nodes.push(text.slice(last));
  return nodes;
}

function renderArticle(article) {
  if (!article?.title) return null;
  const blocks = Array.isArray(article.body) ? article.body : [];
  const body = blocks.length
    ? blocks.map((block) => {
        const content = linkifyText(decodeEntities(block.text));
        if (block.type === 'quote') return h('blockquote', { class: 'article-quote' }, ...content);
        if (block.type === 'heading') return h('h3', { class: 'article-subhead' }, ...content);
        if (block.type === 'list') return h('p', { class: 'article-list' }, '• ', ...content);
        return h('p', {}, ...content);
      })
    : article.previewText
      ? [h('p', {}, ...linkifyText(decodeEntities(article.previewText)))]
      : [];
  return h('section', { class: 'article-reader' },
    h('div', { class: 'article-kicker' }, '长文章'),
    h('h2', { class: 'article-heading' }, decodeEntities(article.title)),
    article.url ? h('a', { class: 'article-source', href: article.url, target: '_blank', rel: 'noreferrer' }, '在 X 打开全文 ↗') : null,
    h('div', { class: 'article-body' }, ...body),
  );
}

function statsFooter(item) {
  const date = formatDate(item.createdAt);
  const stat = (type, value) => h('span', { class: 'stat', title: type }, iconSvg(type), h('span', {}, formatCount(value)));
  return h('footer', { class: 'stats' },
    stat('heart', item.likes ?? 0), stat('retweet', item.retweets ?? 0), stat('reply', item.replies ?? 0),
    stat('views', item.views ?? 0), stat('bookmark', item.bookmarks ?? 0),
    date ? h('span', { class: 'stat-date muted' }, date) : null,
  );
}

function renderParentChain(parent, depth = 0) {
  const chain = [];
  let current = parent;
  const seen = new Set();
  while (current?.id && !seen.has(current.id) && depth < 6) {
    seen.add(current.id);
    const author = current.author ?? {};
    chain.unshift(h('article', { class: 'card card-parent' },
      h('header', { class: 'head' },
        author.avatar ? h('img', { class: 'avatar avatar-sm', src: proxy(author.avatar), alt: author.name ?? '' })
          : h('div', { class: 'avatar avatar-fallback avatar-sm' }, (author.name ?? '?').slice(0, 1)),
        h('div', { class: 'author' },
          h('div', { class: 'name' }, author.name ?? '', author.verified ? h('span', { class: 'verified' }, '✔') : null),
          h('div', { class: 'handle muted' }, `@${author.screenName ?? ''}`),
        ),
      ),
      current.text ? h('div', { class: 'text' }, ...linkifyText(decodeEntities(current.text))) : null,
      current.translation ? h('div', { class: 'translation' },
        h('div', { class: 'translation-label' }, '翻译'),
        h('div', { class: 'translation-text' }, decodeEntities(current.translation))) : null,
      (current.media ?? []).length ? h('div', { class: 'media' }, ...(current.media ?? []).map((media) =>
        media.thumb || media.url ? h('img', { src: proxy(media.url || media.thumb), alt: '', loading: 'lazy', class: 'parent-media' }) : null)) : null,
      statsFooter(current),
    ));
    current = current.parent;
    depth++;
  }
  return chain;
}

function formatStat(value) {
  const n = Number(value ?? 0);
  if (n >= 10000) return `${(n / 10000).toFixed(1).replace(/\.0$/, '')}万`;
  return String(n ?? 0);
}


function wrapText(ctx, text, maxWidth) {
  const lines = [];
  for (const paragraph of String(text).split('\n')) {
    if (!paragraph) { lines.push(''); continue; }
    let line = '';
    for (const char of paragraph) {
      if (ctx.measureText(line + char).width > maxWidth && line) { lines.push(line); line = char; }
      else line += char;
    }
    lines.push(line);
  }
  return lines;
}

/** 两端对齐绘制多行文本：仅对接近整行且每字间距增量 ≤0.6px 的行生效，避免中文字间距被拉大。 */
function drawJustifiedLines(ctx, lines, x, y, maxWidth, lineHeight) {
  const paragraphEnd = new Set();
  for (let i = 0; i < lines.length; i++) {
    if (i === lines.length - 1 || !lines[i + 1]) paragraphEnd.add(i);
  }
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const width = ctx.measureText(line).width;
    const chars = Array.from(line);
    const gap = chars.length > 1 ? (maxWidth - width) / (chars.length - 1) : Infinity;
    if (!paragraphEnd.has(i) && chars.length > 1 && width > maxWidth * 0.72 && gap > 0 && gap <= 0.6) {
      let cx = x;
      for (const char of chars) {
        ctx.fillText(char, cx, y);
        cx += ctx.measureText(char).width + gap;
      }
    } else {
      ctx.fillText(line, x, y);
    }
    y += lineHeight;
  }
  return y;
}

function roundRect(ctx, x, y, w, h, r) {
  ctx.beginPath();
  ctx.moveTo(x + r, y);
  ctx.arcTo(x + w, y, x + w, y + h, r);
  ctx.arcTo(x + w, y + h, x, y + h, r);
  ctx.arcTo(x, y + h, x, y, r);
  ctx.arcTo(x, y, x + w, y, r);
  ctx.closePath();
}
function drawImageContained(ctx, image, x, y, width, height) {
  if (!image) return;
  const fit = Math.min(width / image.width, height / image.height);
  const drawWidth = image.width * fit;
  const drawHeight = image.height * fit;
  ctx.drawImage(image, x + (width - drawWidth) / 2, y + (height - drawHeight) / 2, drawWidth, drawHeight);
}

const IMAGE_CACHE_MAX = 16;
const imageCache = new Map();

function loadImage(src) {
  if (!src) return Promise.resolve(null);
  const cached = imageCache.get(src);
  if (cached) {
    imageCache.delete(src);
    imageCache.set(src, cached);
    return cached;
  }
  let promise;
  promise = new Promise((resolve) => {
    const img = new Image();
    let timer;
    const finish = (image) => {
      clearTimeout(timer);
      img.onload = null;
      img.onerror = null;
      if (!image && imageCache.get(src) === promise) imageCache.delete(src);
      resolve(image);
    };
    img.onload = () => finish(img);
    img.onerror = () => finish(null);
    timer = setTimeout(() => finish(null), 4000);
    img.src = src;
  });
  imageCache.set(src, promise);
  while (imageCache.size > IMAGE_CACHE_MAX) imageCache.delete(imageCache.keys().next().value);
  return promise;
}

function mediaImageUrl(item) {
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

function drawAvatar(ctx, image, author, x, y, size) {
  const radius = size / 2;
  if (image) {
    ctx.save();
    ctx.beginPath(); ctx.arc(x + radius, y + radius, radius, 0, Math.PI * 2); ctx.clip();
    const fit = Math.max(size / image.width, size / image.height);
    ctx.drawImage(image, x + (size - image.width * fit) / 2, y + (size - image.height * fit) / 2, image.width * fit, image.height * fit);
    ctx.restore();
    return;
  }
  ctx.fillStyle = '#1d9bf0';
  ctx.beginPath(); ctx.arc(x + radius, y + radius, radius, 0, Math.PI * 2); ctx.fill();
  ctx.fillStyle = '#fff';
  ctx.font = `600 ${Math.round(size * 0.42)}px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif`;
  ctx.textAlign = 'center';
  ctx.textBaseline = 'middle';
  ctx.fillText(String(author?.name ?? '?').trim().slice(0, 1) || '?', x + radius, y + radius + 1);
  ctx.textAlign = 'left';
  ctx.textBaseline = 'alphabetic';
}

/** 父子帖统一头部：头像 + 用户名在上、@ID 在下。 */
function drawSubPostHeader(ctx, author, avatar, x, y, size = 30) {
  drawAvatar(ctx, avatar, author, x, y, size);
  const textX = x + size + 10;
  ctx.textAlign = 'left';
  ctx.textBaseline = 'alphabetic';
  ctx.font = '600 14px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  ctx.fillStyle = '#e7e9ea';
  ctx.fillText(author?.name ?? '', textX, y + 13);
  ctx.font = '13px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  ctx.fillStyle = '#71767b';
  ctx.fillText(`@${author?.screenName ?? ''}`, textX, y + 29);
  return size;
}

function drawPlayBadge(ctx, cx, cy, radius = 32) {
  ctx.fillStyle = 'rgba(0,0,0,0.58)';
  ctx.beginPath(); ctx.arc(cx, cy, radius, 0, Math.PI * 2); ctx.fill();
  ctx.strokeStyle = 'rgba(255,255,255,0.9)';
  ctx.lineWidth = 2;
  ctx.beginPath(); ctx.arc(cx, cy, radius, 0, Math.PI * 2); ctx.stroke();
  const size = radius * 0.42;
  ctx.fillStyle = '#fff';
  ctx.beginPath();
  ctx.moveTo(cx - size * 0.62, cy - size);
  ctx.lineTo(cx + size * 1.15, cy);
  ctx.lineTo(cx - size * 0.62, cy + size);
  ctx.closePath();
  ctx.fill();
}

function formatDuration(seconds) {
  const total = Math.max(0, Math.round(Number(seconds) || 0));
  const minutes = Math.floor(total / 60);
  return `${minutes}:${String(total % 60).padStart(2, '0')}`;
}

function drawDurationBadge(ctx, x, y, seconds) {
  if (!seconds) return;
  const label = formatDuration(seconds);
  ctx.font = '600 12px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  const width = ctx.measureText(label).width + 12;
  roundRect(ctx, x - width, y - 20, width, 20, 6);
  ctx.fillStyle = 'rgba(0,0,0,0.72)';
  ctx.fill();
  ctx.fillStyle = '#fff';
  ctx.textAlign = 'center';
  ctx.fillText(label, x - width / 2, y - 5);
  ctx.textAlign = 'left';
}

const X_ICONS = {
  heart: 'M12 21.35C10.7 20.2 2 15.1 2 9.5 2 6 4.7 3.5 8 3.5c1.9 0 3.2.9 4 2 .8-1.1 2.1-2 4-2 3.3 0 6 2.5 6 6 0 5.6-8.7 10.7-10 11.85Z',
  retweet: ['m2 9 3-3 3 3', 'M13 18H7a2 2 0 0 1-2-2V6', 'm22 15-3 3-3-3', 'M11 6h6a2 2 0 0 1 2 2v10'],
  reply: 'M12 2.2C6.6 2.2 2.2 6.2 2.2 11.1c0 2.7 1.3 5.1 3.4 6.8v3.9l3.7-2.1c.9.2 1.8.3 2.7.3 5.4 0 9.8-4 9.8-8.9S17.4 2.2 12 2.2Z',
  views: 'M3 21h2.5v-8H3v8Zm5.4 0h2.5V3H8.4v18Zm5.5 0h2.5V9h-2.5v12Zm5.6 0H22V5.5h-2.5V21Z',
  bookmark: 'm19 21-7-4-7 4V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2v16z',
};
const STROKE_ICONS = new Set(['retweet', 'bookmark']);

function drawXIcon(ctx, type, x, y, size, color) {
  ctx.save();
  ctx.translate(x, y);
  ctx.scale(size / 24, size / 24);
  const paths = [].concat(X_ICONS[type] ?? []);
  if (STROKE_ICONS.has(type)) {
    ctx.strokeStyle = color; ctx.lineWidth = 2; ctx.lineCap = 'round'; ctx.lineJoin = 'round';
    for (const d of paths) ctx.stroke(new Path2D(d));
  } else {
    ctx.fillStyle = color;
    for (const d of paths) ctx.fill(new Path2D(d));
  }
  ctx.restore();
}

function iconSvg(type) {
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('class', 'stat-icon');
  svg.setAttribute('aria-hidden', 'true');
  const stroke = STROKE_ICONS.has(type);
  for (const d of [].concat(X_ICONS[type] ?? [])) {
    const path = document.createElementNS(NS, 'path');
    path.setAttribute('d', d);
    if (stroke) {
      path.setAttribute('fill', 'none');
      path.setAttribute('stroke', 'currentColor');
      path.setAttribute('stroke-width', '2');
      path.setAttribute('stroke-linecap', 'round');
      path.setAttribute('stroke-linejoin', 'round');
    } else {
      path.setAttribute('fill', 'currentColor');
    }
    svg.append(path);
  }
  return svg;
}

function iconSvgPath(paths, stroke) {
  const NS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('width', '20');
  svg.setAttribute('height', '20');
  svg.setAttribute('aria-hidden', 'true');
  for (const d of [].concat(paths)) {
    const path = document.createElementNS(NS, 'path');
    path.setAttribute('d', d);
    if (stroke) {
      path.setAttribute('fill', 'none');
      path.setAttribute('stroke', 'currentColor');
      path.setAttribute('stroke-width', '2');
      path.setAttribute('stroke-linecap', 'round');
      path.setAttribute('stroke-linejoin', 'round');
    } else {
      path.setAttribute('fill', 'currentColor');
    }
    svg.append(path);
  }
  return svg;
}

function downloadIcon() {
  return iconSvgPath(['M12 3v12', 'm7 10 5 5 5-5', 'M5 21h14'], true);
}

function linkIcon() {
  return iconSvgPath(['M10 14a5 5 0 0 0 7.07 0l3.18-3.18a5 5 0 0 0-7.07-7.07L11.75 5.18', 'M14 10a5 5 0 0 0-7.07 0l-3.18 3.18a5 5 0 0 0 7.07 7.07l1.43-1.42'], true);
}
const renderCache = new WeakMap();

export function renderImage(tweet, options = {}) {
  const mime = options.mime ?? 'image/png';
  const quality = options.quality ?? 0.94;
  const paginate = options.paginate ?? false;
  const sliceHeight = options.sliceHeight ?? 1600;
  const scale = options.scale ?? 3;
  const cacheable = mime === 'image/png' && quality === 0.94 && !paginate && sliceHeight === 1600 && scale === 3;
  if (!cacheable || !tweet || typeof tweet !== 'object') {
    return renderImageUncached(tweet, { mime, quality, paginate, sliceHeight, scale });
  }
  const cached = renderCache.get(tweet);
  if (cached) return cached;
  const job = renderImageUncached(tweet, { mime, quality, paginate, sliceHeight, scale });
  renderCache.set(tweet, job);
  job.catch(() => {
    if (renderCache.get(tweet) === job) renderCache.delete(tweet);
  });
  return job;
}

async function renderImageUncached(tweet, { mime = 'image/png', quality = 0.94, paginate = false, sliceHeight = 1600, scale = 3 } = {}) {
  const width = 540;
  const padding = 18;
  const chain = [];
  let parent = tweet.parent;
  const seen = new Set([tweet.id]);
  while (parent?.id && !seen.has(parent.id)) {
    seen.add(parent.id);
    chain.unshift(parent);
    parent = parent.parent;
  }

  // 发起所有图片请求后再等待，父帖和引用不再逐张阻塞。
  const assets = new Map();
  const imageFor = (url) => {
    if (!url) return Promise.resolve(null);
    if (!assets.has(url)) assets.set(url, loadImage(proxy(url)));
    return assets.get(url);
  };
  for (const item of [tweet, ...chain, tweet.quote].filter(Boolean)) {
    imageFor(item.author?.avatar);
    for (const media of (item.media ?? []).slice(0, item === tweet ? 4 : 1)) imageFor(mediaImageUrl(media));
  }

  const canvas = document.createElement('canvas');
  const measure = canvas.getContext('2d');
  const font = '17px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  const parentFont = '15px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';

  measure.font = font;
  const text = decodeEntities(tweet.text);
  const originalLines = wrapText(measure, text, width - padding * 2);
  const translation = tweet.translation ? decodeEntities(tweet.translation) : '';
  const translationLines = translation ? wrapText(measure, translation, width - padding * 2) : [];

  const [images, avatar] = await Promise.all([
    Promise.all((tweet.media ?? []).slice(0, 4).map(async (item) => ({ item, image: await imageFor(mediaImageUrl(item)) }))),
    imageFor(tweet.author?.avatar),
  ]);
  const usable = images.filter((entry) => entry.image || entry.item.type === 'video' || entry.item.type === 'gif');
  let parentContextH = 0;
  const parentContext = [];
  const parentCardW = width - padding * 2;
  const parentInner = parentCardW - 28;
  for (const item of chain) {
    measure.font = parentFont;
    const lines = wrapText(measure, decodeEntities(item.text ?? ''), parentInner).slice(0, 3);
    const transLines = item.translation ? wrapText(measure, decodeEntities(item.translation), parentInner).slice(0, 2) : [];
    const pMediaItem = (item.media ?? []).find((media) => mediaImageUrl(media));
    const [pAvatar, pMediaImage] = await Promise.all([
      imageFor(item.author?.avatar), imageFor(mediaImageUrl(pMediaItem)),
    ]);
    const pMediaH = pMediaImage
      ? Math.round(Math.min(240, parentInner * (pMediaImage.height / pMediaImage.width || 0.56)))
      : pMediaItem && (pMediaItem.type === 'video' || pMediaItem.type === 'gif') ? 180 : 0;
    const cardH = 12 + 50 + lines.length * 20 + (transLines.length ? 4 + transLines.length * 18 : 0)
      + (pMediaH ? 10 + pMediaH : 0) + 8 + 22 + 12;
    parentContext.push({ author: item.author ?? {}, avatar: pAvatar, lines, transLines, mediaImage: pMediaImage, mediaType: pMediaItem?.type, mediaDuration: pMediaItem?.duration, mediaH: pMediaH, cardH, createdAt: item.createdAt ?? '', likes: item.likes ?? 0, retweets: item.retweets ?? 0, replies: item.replies ?? 0, views: item.views ?? 0, bookmarks: item.bookmarks ?? 0 });
    parentContextH += cardH + 10;
  }
  if (parentContextH) parentContextH += 14;
  const avatarSize = 56;
  const qrSize = 64;
  const headerBottom = padding + Math.max(avatarSize, qrSize);
  const contentTop = headerBottom + 34;
  const textBlockEnd = contentTop + parentContextH + originalLines.length * 24
    + (translationLines.length ? 50 + translationLines.length * 22 : 0);
  const contentBottom = textBlockEnd - (translationLines.length ? 16 : 18);
  const mediaTop = contentBottom + 14;
  // 引用 / 投票 / 文章 / 社区笔记
  const quote = tweet.quote ?? null;
  const quoteAuthor = quote?.author ?? {};
  const quoteText = quote ? String(quote.translation || quote.text || '').trim() : '';
  const quoteCardW = width - padding * 2;
  const quoteInner = quoteCardW - 28;
  measure.font = '15px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  const quoteLines = quote && quoteText ? wrapText(measure, quoteText, quoteInner) : [];
  const quoteAvatar = quote && quote.author?.avatar
    ? await loadImage(proxy(quote.author.avatar))
    : null;
  const quoteMediaItem = (quote?.media ?? []).find((item) => item.thumb || item.type === 'photo' || item.type === 'video' || item.type === 'gif');
  const quoteMediaSrc = quoteMediaItem ? (quoteMediaItem.thumb || (quoteMediaItem.type === 'photo' ? quoteMediaItem.url : '')) : '';
  const quoteImage = quoteMediaSrc ? await loadImage(proxy(quoteMediaSrc)) : null;
  const quoteMediaH = quoteImage
    ? Math.round(Math.min(520, quoteInner * (quoteImage.height / quoteImage.width || 0.56)))
    : quoteMediaItem && (quoteMediaItem.type === 'video' || quoteMediaItem.type === 'gif') ? 200 : 0;
  const quoteTextStart = 62;
  const quoteMediaOffset = quoteTextStart + quoteLines.length * 20 + 10;
  const quoteH = quote
    ? quoteTextStart + quoteLines.length * 20 + (quoteMediaH ? 10 + quoteMediaH : 0) + 12
    : 0;
  const poll = tweet.poll?.options?.length ? tweet.poll : null;
  const pollH = poll ? 14 + poll.options.length * 28 + 18 : 0;
  const article = tweet.article?.title ? tweet.article : null;
  measure.font = '13.5px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  const articlePreviewLines = article?.previewText ? wrapText(measure, article.previewText, width - padding * 2 - 24).slice(0, 2) : [];
  const articleH = article ? 30 + articlePreviewLines.length * 18 + 22 : 0;
  const noteText = String(tweet.communityNote?.text ?? '').trim();
  measure.font = '14px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  const noteLines = noteText ? wrapText(measure, noteText, width - padding * 2 - 24) : [];
  const noteH = noteText ? 26 + noteLines.length * 20 + 14 : 0;
  const mediaWidth = width - padding * 2;
  const gap = 12;
  let mediaH = 0;
  const cells = [];
  if (usable.length <= 1) {
    const entry = usable[0];
    if (entry) {
      const ratio = entry.image ? (entry.image.height / entry.image.width || 0.56) : (entry.item.height / entry.item.width || 0.56);
      const h = Math.round(Math.min(1400, mediaWidth * ratio));
      cells.push({ image: entry.image, type: entry.item.type, duration: entry.item.duration, x: padding, y: 0, w: mediaWidth, h });
      mediaH = h;
    }
  } else {
    // 多图使用两列网格，减少无意义的超长卡片并保留原图比例。
    for (let i = 0; i < usable.length; i += 2) {
      const row = usable.slice(i, i + 2);
      const cellW = row.length === 1 ? mediaWidth : (mediaWidth - gap) / 2;
      const rowH = Math.round(Math.min(520, Math.max(180, ...row.map((entry) => {
        const ratio = entry.image ? (entry.image.height / entry.image.width || 0.56) : (entry.item.height / entry.item.width || 0.56);
        return cellW * ratio;
      }))));
      if (i) mediaH += gap;
      row.forEach((entry, column) => cells.push({
        image: entry.image, type: entry.item.type, duration: entry.item.duration,
        x: padding + (row.length === 1 ? 0 : column * (cellW + gap)), y: mediaH, w: cellW, h: rowH,
      }));
      mediaH += rowH;
    }
  }
  const extras = [
    quote ? { type: 'quote', h: quoteH } : null,
    poll ? { type: 'poll', h: pollH } : null,
    article ? { type: 'article', h: articleH } : null,
    noteText ? { type: 'note', h: noteH } : null,
  ].filter(Boolean);
  const extrasHeight = extras.reduce((sum, block, index) => sum + block.h + (index ? 12 : 0), 0);
  const bodyEnd = mediaH ? mediaTop + mediaH : contentBottom;
  const extrasTop = bodyEnd + 14;
  const footerDividerY = extrasHeight ? extrasTop + extrasHeight + 18 : bodyEnd + 18;
  const statsH = 36;
  const height = footerDividerY + statsH + padding - 6;

  canvas.width = width * scale;
  canvas.height = height * scale;
  const ctx = canvas.getContext('2d');
  ctx.scale(scale, scale);
  ctx.imageSmoothingEnabled = true;
  ctx.imageSmoothingQuality = 'high';
  ctx.fillStyle = '#161616';
  ctx.fillRect(0, 0, width, height);
  // 头部
  ctx.textAlign = 'left';
  ctx.textBaseline = 'alphabetic';
  drawAvatar(ctx, avatar, tweet.author, padding, padding, avatarSize);
  const nameX = padding + avatarSize + 14;
  const nameY = padding + 24;
  ctx.font = '600 21px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  ctx.fillStyle = '#e7e9ea';
  ctx.fillText(tweet.author?.name ?? '', nameX, nameY);
  let badgeX = nameX + ctx.measureText(tweet.author?.name ?? '').width + 6;
  if (tweet.author?.verified) {
    const badgeCy = nameY - 7.5;
    ctx.beginPath(); ctx.arc(badgeX + 9, badgeCy, 9, 0, Math.PI * 2); ctx.fillStyle = '#1d9bf0'; ctx.fill();
    ctx.beginPath(); ctx.moveTo(badgeX + 4.5, badgeCy + 0.4); ctx.lineTo(badgeX + 8, badgeCy + 4); ctx.lineTo(badgeX + 14, badgeCy - 3.4);
    ctx.strokeStyle = '#fff'; ctx.lineWidth = 2; ctx.lineCap = 'round'; ctx.lineJoin = 'round'; ctx.stroke();
  }
  ctx.font = '16px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  ctx.fillStyle = '#71767b';
  ctx.fillText(`@${tweet.author?.screenName ?? ''}`, nameX, nameY + 22);

  // 父帖上下文
  let py = contentTop;
  for (const context of parentContext) {
    roundRect(ctx, padding, py, parentCardW, context.cardH, 14);
    ctx.fillStyle = '#0e0e0e'; ctx.fill();
    ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1; ctx.stroke();
    const cx = padding + 14;
    let iy = py + 12;
    drawSubPostHeader(ctx, context.author, context.avatar, cx, iy, 30);
    iy += 50;
    ctx.font = parentFont; ctx.fillStyle = '#c7c9cc';
    iy = drawJustifiedLines(ctx, context.lines, cx, iy, parentInner, 20);
    if (context.transLines.length) {
      iy += 4; ctx.font = '13.5px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif'; ctx.fillStyle = '#8b9096';
      iy = drawJustifiedLines(ctx, context.transLines, cx, iy, parentInner, 18);
    }
    if (context.mediaH) {
      iy += 10;
      ctx.save();
      roundRect(ctx, cx, iy, parentInner, context.mediaH, 12); ctx.clip();
      if (context.mediaImage) {
        const fit = Math.max(parentInner / context.mediaImage.width, context.mediaH / context.mediaImage.height);
        ctx.drawImage(context.mediaImage, cx + (parentInner - context.mediaImage.width * fit) / 2, iy + (context.mediaH - context.mediaImage.height * fit) / 2, context.mediaImage.width * fit, context.mediaImage.height * fit);
      } else {
        ctx.fillStyle = '#0f172a';
        ctx.fillRect(cx, iy, parentInner, context.mediaH);
      }
      ctx.restore();
      ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1;
      roundRect(ctx, cx + 0.5, iy + 0.5, parentInner - 1, context.mediaH - 1, 12); ctx.stroke();
      if (context.mediaType === 'video' || context.mediaType === 'gif') {
        const pcx = cx + parentInner / 2;
        const pcy = iy + context.mediaH / 2;
        drawPlayBadge(ctx, pcx, pcy, 26);
        drawDurationBadge(ctx, cx + parentInner - 10, iy + context.mediaH - 10, context.mediaDuration);
      }
      iy += context.mediaH;
    }
    iy += 8;
    const pStats = [['heart', context.likes], ['retweet', context.retweets], ['reply', context.replies], ['views', context.views], ['bookmark', context.bookmarks]];
    let psx = cx;
    ctx.font = '12px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
    for (const [type, value] of pStats) {
      drawXIcon(ctx, type, psx, iy, 12, '#71767b');
      ctx.fillStyle = '#71767b';
      const label = formatStat(value);
      ctx.fillText(label, psx + 12 + 5, iy + 10);
      psx += 12 + 5 + ctx.measureText(label).width + 18;
    }
    const pDate = formatDate(context.createdAt);
    if (pDate) {
      ctx.font = '12px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      ctx.fillStyle = '#71767b';
      ctx.textAlign = 'right';
      ctx.fillText(pDate, padding + parentCardW - 14, iy + 10);
      ctx.textAlign = 'left';
    }
    py += context.cardH + 10;
  }

  // 正文与译文（两端对齐）
  ctx.font = font; ctx.fillStyle = '#e7e9ea';
  let textY = contentTop + parentContextH;
  textY = drawJustifiedLines(ctx, originalLines, padding, textY, width - padding * 2, 24);
  if (translationLines.length) {
    textY += 10;
    ctx.strokeStyle = '#2f3336'; ctx.beginPath(); ctx.moveTo(padding, textY); ctx.lineTo(width - padding, textY); ctx.stroke();
    textY += 20;
    ctx.font = '600 12px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif'; ctx.fillStyle = '#1d9bf0';
    ctx.fillText('翻译', padding, textY); textY += 20;
    ctx.font = '15px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif'; ctx.fillStyle = '#c7c9cc';
    textY = drawJustifiedLines(ctx, translationLines, padding, textY, width - padding * 2, 22);
  }

  // 媒体
  for (const cell of cells) {
    const cy = mediaTop + cell.y;
    ctx.save();
    roundRect(ctx, cell.x, cy, cell.w, cell.h, 16); ctx.clip();
    if (cell.image) {
      drawImageContained(ctx, cell.image, cell.x, cy, cell.w, cell.h);
    } else {
      ctx.fillStyle = '#0f172a';
      ctx.fillRect(cell.x, cy, cell.w, cell.h);
    }
    ctx.restore();
    ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1;
    roundRect(ctx, cell.x + 0.5, cy + 0.5, cell.w - 1, cell.h - 1, 16); ctx.stroke();
    if (cell.type === 'video' || cell.type === 'gif') {
      const pcx = cell.x + cell.w / 2;
      const pcy = cy + cell.h / 2;
      drawPlayBadge(ctx, pcx, pcy, 34);
      if (!cell.image) {
        ctx.font = '600 14px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
        ctx.fillStyle = '#94a3b8';
        ctx.textAlign = 'center';
        ctx.fillText('视频', pcx, pcy + 60);
        ctx.textAlign = 'left';
      }
      drawDurationBadge(ctx, cell.x + cell.w - 14, cy + cell.h - 12, cell.duration);
    }
  }

  // 引用 / 投票 / 文章 / 社区笔记
  let blockY = extrasTop;
  for (const [index, block] of extras.entries()) {
    if (index) blockY += 12;
    const bx = padding;
    const bw = width - padding * 2;
    if (block.type === 'quote') {
      roundRect(ctx, bx, blockY, bw, block.h, 14);
      ctx.fillStyle = '#0e0e0e'; ctx.fill();
      ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1; ctx.stroke();
      drawSubPostHeader(ctx, quoteAuthor, quoteAvatar, bx + 14, blockY + 12, 30);
      ctx.textAlign = 'right';
      ctx.font = '12px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      ctx.fillStyle = '#1d9bf0'; ctx.fillText('引用', bx + bw - 12, blockY + 20);
      ctx.textAlign = 'left';
      ctx.font = '15px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      ctx.fillStyle = '#c7c9cc';
      let qy = blockY + quoteTextStart;
      for (const line of quoteLines) {
        if (qy > blockY + block.h - 6) break;
        ctx.fillText(line, bx + 14, qy);
        qy += 20;
      }
      if (quoteMediaH) {
        const qx = bx + 14;
        const qw = quoteInner;
        const qyMedia = blockY + quoteMediaOffset;
        ctx.save();
        roundRect(ctx, qx, qyMedia, qw, quoteMediaH, 12); ctx.clip();
        if (quoteImage) {
          const fit = Math.min(qw / quoteImage.width, quoteMediaH / quoteImage.height);
          const drawW = quoteImage.width * fit;
          const drawH = quoteImage.height * fit;
          ctx.drawImage(quoteImage, qx + (qw - drawW) / 2, qyMedia + (quoteMediaH - drawH) / 2, drawW, drawH);
        } else {
          ctx.fillStyle = '#0f172a';
          ctx.fillRect(qx, qyMedia, qw, quoteMediaH);
        }
        ctx.restore();
        ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1;
        roundRect(ctx, qx + 0.5, qyMedia + 0.5, qw - 1, quoteMediaH - 1, 12); ctx.stroke();
        if (quoteMediaItem.type === 'video' || quoteMediaItem.type === 'gif') {
          const pcx = qx + qw / 2;
          const pcy = qyMedia + quoteMediaH / 2;
          drawPlayBadge(ctx, pcx, pcy, 30);
          if (!quoteImage) {
            ctx.font = '600 13px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
            ctx.fillStyle = '#94a3b8';
            ctx.textAlign = 'center';
            ctx.fillText('视频', pcx, pcy + 54);
            ctx.textAlign = 'left';
          }
          drawDurationBadge(ctx, qx + qw - 10, qyMedia + quoteMediaH - 10, quoteMediaItem.duration);
        }
      }
    } else if (block.type === 'poll') {
      roundRect(ctx, bx, blockY, bw, block.h, 14);
      ctx.fillStyle = '#0e0e0e'; ctx.fill();
      ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1; ctx.stroke();
      ctx.font = '13px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      poll.options.forEach((option, i) => {
        const rowY = blockY + 14 + i * 28;
        const pct = Math.max(0, Math.min(100, Number(option.percentage) || 0));
        roundRect(ctx, bx + 14, rowY, bw - 28, 22, 6);
        ctx.fillStyle = '#16181c'; ctx.fill();
        if (pct > 0) {
          ctx.save(); roundRect(ctx, bx + 14, rowY, bw - 28, 22, 6); ctx.clip();
          ctx.fillStyle = 'rgba(29,155,240,0.25)';
          ctx.fillRect(bx + 14, rowY, (bw - 28) * pct / 100, 22);
          ctx.restore();
        }
        ctx.fillStyle = '#e7e9ea';
        ctx.fillText(String(option.label ?? ''), bx + 22, rowY + 15, bw - 90);
        ctx.textAlign = 'right'; ctx.fillStyle = '#71767b';
        ctx.fillText(`${Math.round(pct)}%`, bx + bw - 22, rowY + 15);
        ctx.textAlign = 'left';
      });
    } else if (block.type === 'article') {
      roundRect(ctx, bx, blockY, bw, block.h, 14);
      ctx.fillStyle = '#0e0e0e'; ctx.fill();
      ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1; ctx.stroke();
      ctx.font = '12px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      ctx.fillStyle = '#1d9bf0'; ctx.fillText('文章', bx + 14, blockY + 20);
      ctx.font = '600 16px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      ctx.fillStyle = '#e7e9ea';
      ctx.fillText(article.title, bx + 14, blockY + 42, bw - 28);
      ctx.font = '13.5px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      ctx.fillStyle = '#71767b';
      articlePreviewLines.forEach((line, i) => ctx.fillText(line, bx + 14, blockY + 62 + i * 18, bw - 28));
    } else if (block.type === 'note') {
      roundRect(ctx, bx, blockY, bw, block.h, 14);
      ctx.fillStyle = '#0e0e0e'; ctx.fill();
      ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1; ctx.stroke();
      ctx.font = '600 12px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      ctx.fillStyle = '#1d9bf0'; ctx.fillText('社区笔记', bx + 14, blockY + 20);
      ctx.font = '14px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
      ctx.fillStyle = '#c7c9cc';
      noteLines.forEach((line, i) => ctx.fillText(line, bx + 14, blockY + 42 + i * 20, bw - 28));
    }
    blockY += block.h;
  }

  // 二维码：保留标准静区，模块按像素对齐，缩放后更清晰。
  const qrModules = (() => { const qr = qrcode(0, 'M'); qr.addData(tweet.url || `https://x.com/${tweet.author?.screenName ?? 'i'}/status/${tweet.id}`); qr.make(); const m = []; for (let r = 0; r < qr.getModuleCount(); r++) { const row = []; for (let c = 0; c < qr.getModuleCount(); c++) row.push(qr.isDark(r, c)); m.push(row); } return m; })();
  const qrX = width - padding - qrSize;
  const qrY = padding;
  const qrQuiet = 2;
  const qrCell = qrSize / (qrModules.length + qrQuiet * 2);
  ctx.fillStyle = '#161616';
  ctx.fillRect(qrX, qrY, qrSize, qrSize);
  ctx.fillStyle = '#fff';
  for (let row = 0; row < qrModules.length; row++) {
    for (let col = 0; col < qrModules.length; col++) {
      if (!qrModules[row][col]) continue;
      const x = qrX + (col + qrQuiet) * qrCell;
      const y = qrY + (row + qrQuiet) * qrCell;
      ctx.fillRect(x, y, Math.ceil(qrCell), Math.ceil(qrCell));
    }
  }

  // 分隔线（帖子本体与互动数据之间）
  ctx.strokeStyle = '#2f3336'; ctx.lineWidth = 1;
  ctx.beginPath(); ctx.moveTo(padding, footerDividerY); ctx.lineTo(width - padding, footerDividerY); ctx.stroke();

  const bottomY = footerDividerY + 26;
  const statsData = [['heart', tweet.likes], ['retweet', tweet.retweets], ['reply', tweet.replies], ['views', tweet.views ?? 0], ['bookmark', tweet.bookmarks ?? 0]];
  const iconSize = 16;
  ctx.font = '14px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
  let sx = padding;
  for (const [type, value] of statsData) {
    const label = formatStat(value);
    drawXIcon(ctx, type, sx, bottomY - iconSize, iconSize, '#71767b');
    ctx.fillStyle = '#71767b';
    ctx.fillText(label, sx + iconSize + 6, bottomY - 2);
    sx += iconSize + 6 + ctx.measureText(label).width + 20;
  }
  const dateText = formatDate(tweet.createdAt);
  if (dateText) {
    ctx.font = '14px -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif';
    ctx.fillStyle = '#71767b';
    ctx.textAlign = 'right';
    ctx.fillText(dateText, width - padding, bottomY - 2);
    ctx.textAlign = 'left';
  }

  const toBlob = (target) => new Promise((resolve, reject) => {
    target.toBlob((blob) => (blob ? resolve(blob) : reject(new Error('生成图片失败'))), mime, quality);
  });
  if (!paginate || height <= sliceHeight) return toBlob(canvas);
  const blobs = [];
  for (let y = 0; y < height; y += sliceHeight) {
    const partH = Math.min(sliceHeight, height - y);
    const part = document.createElement('canvas');
    part.width = width * scale;
    part.height = Math.round(partH * scale);
    part.getContext('2d').drawImage(canvas, 0, Math.round(y * scale), width * scale, Math.round(partH * scale), 0, 0, width * scale, Math.round(partH * scale));
    blobs.push(await toBlob(part));
  }
  return blobs;
}

function loadTweet() {
  const path = location.pathname;
  return fetch(`/api/tweet?quick=1&url=${encodeURIComponent(path)}`).then(async (response) => {
    const data = await response.json();
    if (!response.ok) throw new Error(data?.error?.message ?? `HTTP ${response.status}`);
    return data;
  });
}

function fetchFull(path) {
  return fetch(`/api/tweet?url=${encodeURIComponent(path)}`).then(async (response) => {
    const data = await response.json();
    if (!response.ok) throw new Error(data?.error?.message ?? `HTTP ${response.status}`);
    return data;
  });
}

// ---- 导出预览 ----
function showExportPreview(tweet, previewBlob, { onConfirm, onError }) {
  const url = URL.createObjectURL(previewBlob);
  let done = false;
  const cleanup = () => {
    document.removeEventListener('keydown', onKey);
    if (!done) URL.revokeObjectURL(url);
    overlay.remove();
    document.body.style.overflow = '';
  };
  const close = () => cleanup();
  const onKey = (e) => { if (e.key === 'Escape') close(); };
  const format = h('select', { class: 'export-format', 'aria-label': '导出格式' },
    h('option', { value: 'image/png' }, 'PNG'),
    h('option', { value: 'image/jpeg' }, 'JPEG'),
  );
  const paginate = h('input', { type: 'checkbox', class: 'export-paginate', id: 'export-paginate' });
  const saveBtn = h('button', { class: 'btn btn-primary', onClick: async () => {
    if (saveBtn.disabled) return;
    saveBtn.disabled = true;
    const label = saveBtn.textContent;
    saveBtn.textContent = '生成中…';
    try {
      const output = await renderImage(tweet, { mime: format.value, quality: 0.94, paginate: paginate.checked });
      const blobs = Array.isArray(output) ? output : [output];
      done = true;
      await onConfirm(blobs);
      cleanup();
    } catch (e) {
      saveBtn.disabled = false;
      saveBtn.textContent = label;
      if (onError) onError(e); else alert(`生成图片失败：${e.message}`);
    }
  } }, '确认导出');
  const coarse = matchMedia('(pointer: coarse)').matches;
  const overlay = h('div', { class: 'viewer-overlay export-overlay', onClick: (e) => { if (e.target === overlay) close(); } },
    h('div', { class: 'viewer-bar' }, h('span', { class: 'viewer-counter' }, coarse ? '导出预览 · 点击图片放大' : '导出预览 · 点击图片放大'), h('button', { class: 'viewer-close', onClick: close, 'aria-label': '关闭预览' }, '×')),
    h('div', { class: 'viewer-stage' }, h('img', { class: 'viewer-image', src: url, alt: '导出图片预览', title: '点击放大 / 还原', onClick: () => overlay.classList.toggle('zoomed') })),
    h('div', { class: 'viewer-actions' },
      h('label', { class: 'export-option' }, '格式', format),
      h('label', { class: 'export-option', for: 'export-paginate' }, paginate, ' 分页（长图切块）'),
      h('button', { class: 'btn btn-ghost', onClick: close }, '取消'),
      saveBtn,
    ),
  );
  document.body.append(overlay);
  document.body.style.overflow = 'hidden';
  document.addEventListener('keydown', onKey);
}

function showViewer(photos, startIndex, tweet) {
  let index = Math.max(0, Math.min(startIndex, photos.length - 1));
  const counter = h('span', { class: 'viewer-counter' });
  const image = h('img', { class: 'viewer-image', alt: '帖子图片' });
  const prevBtn = h('button', { class: 'viewer-nav viewer-prev', onClick: () => go(-1) }, '‹');
  const nextBtn = h('button', { class: 'viewer-nav viewer-next', onClick: () => go(1) }, '›');
  const saveBtn = h('button', { class: 'btn btn-primary' }, '保存 / 分享');

  const go = (step) => {
    index = (index + step + photos.length) % photos.length;
    counter.textContent = `${index + 1} / ${photos.length}`;
    const photo = photos[index];
    image.src = proxy(photo.url || photo.thumb);
  };
  const save = async () => {
    const photo = photos[index];
    try {
      const response = await fetch(proxy(photo.url || photo.thumb));
      const blob = await response.blob();
      const filename = imageFilename(tweet).replace(/\.png$/, '') + `-${index + 1}.jpg`;
      const file = new File([blob], filename, { type: blob.type || 'image/jpeg' });
      if (navigator.canShare && navigator.canShare({ files: [file] })) {
        await navigator.share({ files: [file] });
        return;
      }
      const link = h('a', { href: URL.createObjectURL(blob), download: filename });
      link.click();
      URL.revokeObjectURL(link.href);
    } catch (e) {
      alert(`保存失败：${e.message}`);
    }
  };
  saveBtn.addEventListener('click', save);
  const onKey = (e) => {
    if (e.key === 'Escape') close();
    if (e.key === 'ArrowLeft') go(-1);
    if (e.key === 'ArrowRight') go(1);
  };
  const close = () => {
    document.removeEventListener('keydown', onKey);
    overlay.remove();
    document.body.style.overflow = '';
  };
  const overlay = h('div', { class: 'viewer-overlay', onClick: (e) => { if (e.target === overlay) close(); } },
    h('div', { class: 'viewer-bar' }, counter, h('button', { class: 'viewer-close', onClick: close }, '×')),
    h('div', { class: 'viewer-stage' }, photos.length > 1 ? prevBtn : null, image, photos.length > 1 ? nextBtn : null),
    h('div', { class: 'viewer-actions' }, saveBtn),
  );
  document.body.append(overlay);
  document.body.style.overflow = 'hidden';
  document.addEventListener('keydown', onKey);
  go(0);
}

/** 服务端代理优先；15s 未出画面或请求失败时回退 CDN 直连。 */
function renderVideoMedia(media, className = '') {
  const direct = media.videoUrl;
  const video = h('video', {
    class: className,
    controls: '',
    playsinline: '',
    preload: 'metadata',
    loop: media.type === 'gif',
    poster: media.thumb ? proxy(media.thumb) : undefined,
    src: videoProxy(direct),
  });
  let fallbackUsed = false;
  const fallback = () => {
    if (fallbackUsed) return;
    fallbackUsed = true;
    video.src = direct;
    video.load();
  };
  video.addEventListener('error', fallback);
  const timer = setTimeout(() => {
    if (video.readyState < 2) fallback();
  }, 15000);
  const ready = () => clearTimeout(timer);
  video.addEventListener('loadedmetadata', ready, { once: true });
  video.addEventListener('playing', ready, { once: true });
  return video;
}

// ---- 帖子渲染 ----
function renderTweet(tweet) {
  const text = decodeEntities(tweet.text);
  const translation = tweet.translation ? decodeEntities(tweet.translation) : '';
  const author = tweet.author ?? {};
  const photos = (tweet.media ?? []).filter((item) => item.type === 'photo');
  state.photos = photos;
  let photoIndex = 0;

  const mediaNodes = (tweet.media ?? []).map((media) => {
    if ((media.type === 'video' || media.type === 'gif') && media.videoUrl) {
      return h('div', { class: 'video-item' },
        renderVideoMedia(media),
        h('a', { class: 'video-download', href: `/api/video?u=${encodeURIComponent(media.downloadUrl || media.videoUrl)}&download=1&name=${encodeURIComponent(videoFilename(tweet))}`, download: videoFilename(tweet) }, '下载视频'),
      );
    }
    const index = photoIndex++;
    return h('button', { class: 'media-item', type: 'button', onClick: () => showViewer(photos, index, tweet) },
      h('img', { src: proxy(media.url || media.thumb), alt: media.alt || '', loading: 'lazy' }));
  });

  const stats = statsFooter(tweet);

  const chain = renderParentChain(tweet.parent);
  return h('div', { class: 'thread-wrap' },
    chain.length ? h('div', { class: 'thread' }, ...chain) : null,
    h('article', { class: 'card card-main' },
    h('header', { class: 'head' },
      author.avatar ? h('img', { class: 'avatar', src: proxy(author.avatar), alt: author.name ?? '' })
        : h('div', { class: 'avatar avatar-fallback' }, (author.name ?? '?').slice(0, 1)),
      h('div', { class: 'author' },
        h('div', { class: 'name' }, author.name ?? '', author.verified ? h('span', { class: 'verified', title: '已认证' }, '✔') : null),
        h('div', { class: 'handle muted' }, `@${author.screenName ?? ''}`),
      ),
    ),
    text ? h('div', { class: 'text' }, ...linkifyText(text)) : null,
    tweet.translationPending ? h('div', { class: 'pending muted small' }, '译文补全中…') : null,
    translation ? h('div', { class: 'translation' },
      h('div', { class: 'translation-label' }, '翻译'),
      h('div', { class: 'translation-text' }, translation)) : null,
    mediaNodes.length ? h('div', { class: 'media' }, ...mediaNodes) : null,
    renderArticle(tweet.article),
    tweet.poll?.options?.length ? h('div', { class: 'poll' },
      ...tweet.poll.options.map((option) => h('div', { class: 'poll-option' },
        h('div', { class: 'poll-row' }, h('span', {}, option.label), h('span', { class: 'muted' }, `${option.percentage}%`)),
        h('div', { class: 'poll-bar' }, h('span', { style: { width: `${Math.min(100, option.percentage)}%` } })),
      )),
      h('div', { class: 'muted small poll-foot' }, `${formatCount(tweet.poll.totalVotes)} 人参与`)) : null,
    renderQuoteCard(tweet.quote),
    tweet.communityNote?.text ? h('div', { class: 'community-note' },
      h('div', { class: 'note-title' }, '社区笔记'),
      h('div', { class: 'note-text' }, tweet.communityNote.text)) : null,
      stats,
      h('div', { class: 'float-actions' },
        h('button', { class: 'btn btn-primary fab', title: '导出成图片', 'aria-label': '导出成图片', onClick: async () => {
          try {
            let current = window.tweet ?? tweet;
            if (current.translationPending) {
              current = await fetchFull(location.pathname).catch(() => current);
              window.tweet = current;
            }
            const previewBlob = await renderImage(current);
            showExportPreview(current, previewBlob, {
              onConfirm: async (blobs) => {
                const ext = blobs[0].type === 'image/jpeg' ? '.jpg' : '.png';
                const base = imageFilename(current).replace(/\.png$/, '');
                if (blobs.length === 1 && matchMedia('(pointer: coarse)').matches) {
                  const file = new File([blobs[0]], `${base}${ext}`, { type: blobs[0].type });
                  if (navigator.canShare?.({ files: [file] })) {
                    try {
                      await navigator.share({ files: [file] });
                      return;
                    } catch (error) {
                      if (error?.name === 'AbortError') return;
                    }
                  }
                }
                for (const [index, blob] of blobs.entries()) {
                  const filename = `${base}${blobs.length > 1 ? `-${index + 1}` : ''}${ext}`;
                  const href = URL.createObjectURL(blob);
                  const link = h('a', { href, download: filename });
                  document.body.append(link);
                  link.click();
                  link.remove();
                  setTimeout(() => URL.revokeObjectURL(href), 1000);
                }
              },
              onError: (e) => alert(`生成图片失败：${e.message}`),
            });
          } catch (e) {
            alert(`生成图片失败：${e.message}`);
          }
        } }, downloadIcon()),
        h('a', { class: 'btn btn-ghost fab', href: tweet.url, target: '_blank', rel: 'noreferrer', title: '查看原帖', 'aria-label': '查看原帖' }, linkIcon()),
      ),
    ),
  );
}
let cardRevision = 0;

/** 生成导出图并缓存到服务端，供 OG/聊天预览卡片直接使用；文本内容不变。 */
async function publishCard(tweet) {
  try {
    const hasPostImage = (tweet.media ?? []).some((item) => item.type === 'photo'
      || ((item.type === 'video' || item.type === 'gif') && item.thumb));
    if (hasPostImage) {
      window.__cardPublished = false;
      return;
    }
    const revision = ++cardRevision;
    const payload = await renderImage(tweet, { mime: 'image/jpeg', quality: 0.92, scale: 2 });
    if (!payload || payload.size > 8 * 1024 * 1024) return;
    const bitmap = await createImageBitmap(payload);
    if (revision !== cardRevision) return;
    const response = await fetch(`/api/card/${tweet.id}?w=${bitmap.width}&h=${bitmap.height}`, {
      method: 'POST',
      headers: { 'content-type': payload.type },
      body: payload,
    });
    window.__cardPublished = response.ok;
  } catch {
    window.__cardPublished = false;
  }
}

async function boot() {
  const path = location.pathname;
  const container = document.getElementById('view');
  container.append(h('div', { class: 'loading muted' }, '正在解析…'));
  let tweet;
  try {
    tweet = await loadTweet();
  } catch (e) {
    container.replaceChildren(h('div', { class: 'error-state' }, h('h2', {}, '解析失败'), h('p', { class: 'muted' }, e.message),
      h('button', { class: 'btn', onClick: () => location.reload() }, '重试')));
    return;
  }
  container.replaceChildren(renderTweet(tweet));
  window.tweet = tweet;
  window.renderImage = renderImage;
  document.title = `${tweet.author?.name ?? ''} (@${tweet.author?.screenName ?? ''})`;
  window.__cardPublished = false;
  publishCard(tweet);

  if (tweet.translationPending) {
    fetchFull(path)
      .then((full) => {
        if (!container.isConnected) return;
        window.tweet = full;
        container.replaceChildren(renderTweet(full));
        publishCard(full);
      })
      .catch(() => { /* 保留基础渲染 */ });
  }
}

boot();
