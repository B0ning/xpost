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


function safeHttpUrl(value) {
  try {
    const parsed = new URL(String(value ?? ''), location.href);
    return /^https?:$/.test(parsed.protocol) ? parsed.href : '';
  } catch { return ''; }
}

function proxy(url) {
  return `/api/img?u=${encodeURIComponent(url)}`;
}

function videoProxy(url) {
  return `/api/video?u=${encodeURIComponent(url)}`;
}

function formatCount(value) {
  const n = Number(value) || 0;
  if (n >= 1_000_000_000) return `${(n / 1_000_000_000).toFixed(1).replace(/\.0$/, '')}B`;
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(1).replace(/\.0$/, '')}K`;
  return String(n);
}

function authorDisplayName(author) {
  return String(author?.name || author?.screenName || '未知用户');
}

function authorHandle(author) {
  const screenName = String(author?.screenName ?? '').trim();
  return screenName ? `@${screenName}` : '';
}

function authorInitial(author) {
  return Array.from(authorDisplayName(author))[0] || '?';
}

function tweetShareUrl(tweet) {
  return safeHttpUrl(tweet?.url) ||
    `https://x.com/${tweet?.author?.screenName ?? 'i'}/status/${tweet?.id ?? ''}`;
}

/** Same QR symbol as the export card: level M, light modules on a dark field. */
function qrMatrix(value) {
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

function renderQrCanvas(tweet) {
  const url = tweetShareUrl(tweet);
  if (!url) return null;
  let matrix;
  try {
    matrix = qrMatrix(url);
  } catch {
    return null;
  }
  const quiet = 2; // matches the export card QR quiet zone
  const total = matrix.length + quiet * 2;
  const cell = Math.max(1, Math.floor(512 / total));
  const size = cell * total;
  const canvas = h('canvas', {
    class: 'qr-canvas',
    role: 'img',
    'aria-label': `原帖二维码：${url}`,
    'data-qr-url': url,
  });
  canvas.width = size;
  canvas.height = size;
  const ctx = canvas.getContext('2d');
  ctx.fillStyle = COLORS.bg;
  ctx.fillRect(0, 0, size, size);
  ctx.fillStyle = '#ffffff';
  for (let row = 0; row < matrix.length; row++) {
    for (let col = 0; col < matrix.length; col++) {
      if (!matrix[row][col]) continue;
      ctx.fillRect((col + quiet) * cell, (row + quiet) * cell, cell, cell);
    }
  }
  return canvas;
}

function renderQrCard(tweet) {
  const url = tweetShareUrl(tweet);
  const canvas = renderQrCanvas(tweet);
  const display = String(url).replace(/^https?:\/\//, '');
  return h('section', { class: 'qr-card', 'aria-label': '原帖二维码' },
    canvas ? h('div', { class: 'qr-frame' }, canvas) : null,
    h('div', { class: 'qr-info' },
      h('div', { class: 'qr-title' }, '扫码打开原帖'),
      display ? h('div', { class: 'qr-url muted small', title: url }, display) : null,
      h('div', { class: 'qr-hint muted small' }, '手机扫描二维码或在浏览器打开'),
    ),
  );
}

function mediaSummaryText(items) {
  const counts = { photo: 0, video: 0, gif: 0 };
  for (const item of items ?? []) counts[canvasMediaKind(item)] += 1;
  const parts = [];
  if (counts.photo) parts.push(`${counts.photo} 张图片`);
  if (counts.video) parts.push(`${counts.video} 个视频`);
  if (counts.gif) parts.push(`${counts.gif} 个 GIF`);
  return parts.join(' · ');
}

function mediaLayoutClass(items) {
  const list = items ?? [];
  if (list.length <= 1) return 'media--single';
  const photoCount = list.filter((item) => canvasMediaKind(item) === 'photo').length;
  const cols = photoCount <= 1 ? 1 : (photoCount === 3 || photoCount >= 5 ? 3 : 2);
  return `media--cols-${cols}`;
}

/** Web media stays complete: every item is rendered, never export-card omitted. */
function renderMediaBlock(items, nodes, extraClass = '') {
  const list = (items ?? []).filter(Boolean);
  if (!nodes.length) return null;
  const summary = mediaSummaryText(list);
  const photoCount = list.filter((item) => canvasMediaKind(item) === 'photo').length;
  const mixed = photoCount > 0 && photoCount < list.length;
  const classes = ['media', mediaLayoutClass(list), mixed ? 'media--mixed' : '', extraClass].filter(Boolean).join(' ');
  return h('div', { class: classes, 'aria-label': summary ? `媒体：${summary}` : '媒体' },
    summary ? h('div', { class: 'media-summary muted small' }, summary) : null,
    ...nodes);
}

// Design v2 semantic tokens. Canvas uses the 0.5 scale of the 1080 export card;
// the DOM shares the same colours but keeps its own body size.
const COLORS = Object.freeze({
  bg: '#000000',
  panel: '#16181C',
  track: '#1D1F23',
  border: '#2F3336',
  text: '#E7E9EA',
  text2: '#C4C8CC',
  rail: '#5A626A',
  meta: '#8A9199',
  accent: '#1D9BF0',
  warn: '#E3B341',
});

function translationIsPartial(tweet) {
  return Boolean(tweet?.translationPartial || tweet?.translationPending);
}

function pollStatusLabel(status) {
  const value = String(status ?? '').trim();
  const key = value.toLowerCase();
  if (!key) return '';
  if (key === 'open' || key === 'active' || key === '进行中') return '进行中';
  if (key === 'closed' || key === 'ended' || key === '已结束') return '已结束';
  return value;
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

function translationBlock(value, partial, className = 'translation') {
  if (!value) return null;
  return h('div', { class: className },
    h('div', { class: `translation-label${partial ? ' is-partial' : ''}` }, partial ? '译文 · 可能不完整' : '译文'),
    h('div', { class: 'translation-text' }, value));
}

// originalBlock prints the source text under its own 原文 label when a
// translation exists; without one it stays the plain body, unchanged.
function originalBlock(value, translated, textClass = 'text', wrapperClass = 'translation original') {
  if (!value) return null;
  if (!translated) return h('div', { class: textClass }, ...linkifyText(value));
  return h('div', { class: wrapperClass },
    h('div', { class: 'translation-label original-label' }, '原文'),
    h('div', { class: textClass }, ...linkifyText(value)));
}

function mediaChips(media, sensitive) {
  const chips = [];
  if (media?.type === 'gif') chips.push(h('span', { class: 'media-chip' }, 'GIF'));
  if (media?.type === 'video' && Number(media.duration) > 0) {
    chips.push(h('span', { class: 'media-chip media-chip--time' }, formatDuration(media.duration)));
  }
  if (sensitive) chips.push(h('span', { class: 'media-chip media-chip--sensitive' }, '敏感内容'));
  return chips;
}

function renderNestedQuote(quote, depth = 0) {
  if ((!quote?.id && !quote?.tombstone) || depth >= 2) return null;
  if (quote.tombstone) {
    return h('blockquote', { class: 'quote-nested quote-nested--unavailable' },
      h('div', { class: 'quote-nested-head' },
        h('span', { class: 'quote-nested-name muted' }, '原帖不可用'),
        h('span', { class: 'context-tag' }, `引用 ${depth + 2}`),
      ),
    );
  }
  const author = quote.author ?? {};
  const linkCard = quote.linkCard?.url ? quote.linkCard : null;
  const text = stripLinkCardUrl(decodeEntities(quote.text ?? ''), linkCard);
  const translation = quote.translation
    ? stripLinkCardUrl(decodeEntities(quote.translation), linkCard)
    : '';
  const mediaNodes = (quote.media ?? []).map((item) => {
    const kind = canvasMediaKind(item);
    if (kind !== 'photo' && item.videoUrl) {
      return h('div', { class: 'quote-nested-media quote-nested-media--video' }, renderVideoMedia(item, 'quote-nested-video', quote.possiblySensitive));
    }
    if (!item.thumb && !item.url) return null;
    return h('span', { class: `quote-nested-media${quote.possiblySensitive ? ' is-sensitive' : ''}` },
      h('img', { src: proxy(mediaImageUrl(item)), alt: item.alt || '', loading: 'lazy' }),
      ...mediaChips(item, quote.possiblySensitive));
  }).filter(Boolean);
  return h('blockquote', { class: 'quote-nested' },
    h('div', { class: 'quote-nested-head' },
      h('a', { class: 'quote-nested-name', href: `/${author.screenName ?? 'i'}/status/${quote.id}` }, authorDisplayName(author)),
      authorHandle(author) ? h('span', { class: 'quote-nested-handle muted' }, authorHandle(author)) : null,
      h('span', { class: 'context-tag' }, `引用 ${depth + 2}`),
    ),
    translationBlock(translation, translationIsPartial(quote), 'quote-nested-translation translation'),
    originalBlock(text, Boolean(translation), 'quote-nested-text', 'quote-nested-translation translation original'),
    renderMediaBlock(quote.media, mediaNodes, 'media-nested'),
    renderLinkCard(linkCard),
    renderNestedQuote(quote.quote, depth + 1),
  );
}

function renderQuoteCard(quote) {
  if (!quote?.id && !quote?.tombstone) return null;
  if (quote.tombstone) {
    return h('blockquote', { class: 'quote-card quote-card--unavailable' },
      h('span', { class: 'quote-tag' }, '引用 1'),
      h('div', { class: 'quote-unavailable muted' }, '原帖不可用'),
    );
  }
  const author = quote.author ?? {};
  const linkCard = quote.linkCard?.url ? quote.linkCard : null;
  const text = stripLinkCardUrl(decodeEntities(quote.text ?? ''), linkCard);
  const translation = quote.translation
    ? stripLinkCardUrl(decodeEntities(quote.translation), linkCard)
    : '';
  const mediaNodes = (quote.media ?? []).map((item) => {
    const kind = canvasMediaKind(item);
    if (kind !== 'photo' && item.videoUrl) {
      return h('div', { class: 'quote-media quote-media--video' }, renderVideoMedia(item, 'quote-video', quote.possiblySensitive));
    }
    if (!item.thumb && !item.url) return null;
    return h('span', { class: `quote-media${quote.possiblySensitive ? ' is-sensitive' : ''}` },
      h('img', { src: proxy(mediaImageUrl(item)), alt: item.alt || '', loading: 'lazy' }),
      ...mediaChips(item, quote.possiblySensitive));
  }).filter(Boolean);
  return h('blockquote', { class: 'quote-card' },
    h('span', { class: 'quote-tag' }, '引用 1'),
    h('div', { class: 'quote-head' },
      author.avatar ? h('img', { class: 'quote-avatar', src: proxy(author.avatar), alt: authorDisplayName(author) }) : h('span', { class: 'quote-avatar' }, authorInitial(author)),
      h('div', { class: 'quote-author' },
        h('a', { class: 'quote-name', href: `/${author.screenName ?? 'i'}/status/${quote.id}` }, authorDisplayName(author), author.verified ? h('span', { class: 'verified', title: '已认证' }, '✔') : null),
        authorHandle(author) ? h('span', { class: 'quote-handle muted' }, authorHandle(author)) : null,
      ),
    ),
    translationBlock(translation, translationIsPartial(quote), 'quote-translation translation'),
    originalBlock(text, Boolean(translation), 'quote-text', 'quote-translation translation original'),
    renderMediaBlock(quote.media, mediaNodes, 'media-quote'),
    renderLinkCard(linkCard),
    quote.quote ? h('div', { class: 'quote-nested-wrap' }, renderNestedQuote(quote.quote, 0)) : null,
  );
}

function displayUrl(value) {
  const url = String(value ?? '');
  const chars = Array.from(url);
  if (chars.length <= 48) return url;
  let host = '';
  try { host = new URL(url).host; } catch { /* keep empty host */ }
  let candidate = `${host}…${chars.slice(-12).join('')}`;
  if (Array.from(candidate).length > 48) candidate = Array.from(candidate).slice(0, 47).join('') + '…';
  return candidate;
}

function linkifyText(value) {
  const text = String(value ?? '');
  const nodes = [];
  const regex = /https?:\/\/[^\s<>"'。，、；：！？）】》]+/g;
  let last = 0;
  for (const match of text.matchAll(regex)) {
    const start = match.index ?? 0;
    const url = match[0].replace(/[.,;:!?)\]}。，、；：！？）】》]+$/, '');
    if (start > last) nodes.push(spaceCJK(text.slice(last, start)));
    const articleLink = /^https?:\/\/(?:x|twitter)\.com\/i\/article\/(\d+)/.exec(url);
    nodes.push(h('a', {
      class: 'url-token',
      href: articleLink ? `/i/article/${articleLink[1]}` : url,
      title: url,
      target: '_blank',
      rel: 'noreferrer noopener',
    }, displayUrl(url)));
    last = start + url.length;
  }
  if (last < text.length) nodes.push(spaceCJK(text.slice(last)));
  return nodes;
}

function linkCardDomain(card) {
  const domain = String(card?.domain ?? '').trim();
  if (domain) return domain;
  try { return new URL(String(card?.url ?? '')).hostname; } catch { return ''; }
}

// Link identity matches Go textutil.LinkKey: scheme, host and case-sensitive
// path; query, fragment and trailing slashes are ignored.
function linkKey(value) {
  try {
    const parsed = new URL(String(value ?? ''));
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return '';
    return `${parsed.protocol}//${parsed.host}${parsed.pathname.replace(/\/+$/, '')}`;
  } catch { return ''; }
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
function linkCardKind(card) {
  const kind = String(card?.kind ?? '').trim();
  if (kind === 'summary' || kind === 'summary_large_image' || kind === 'player') return kind;
  if (isPlayerLink(card?.url)) return 'player';
  const width = Number(card?.imageWidth);
  const height = Number(card?.imageHeight);
  if (width > 0 && height > 0) return width / height >= 1.7 ? 'summary_large_image' : 'summary';
  if (width > 0) return 'summary_large_image';
  return 'summary';
}

function linkCardDuration(card) {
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

/** Split one line into text and atomic URL segments, trailing punctuation excluded. */
function splitUrlSegments(value) {
  const text = String(value ?? '');
  const segments = [];
  let last = 0;
  for (const match of text.matchAll(/https?:\/\/[^\s<>"'。，、；：！？）】》]+/g)) {
    const start = match.index ?? 0;
    const token = match[0].replace(/[.,;:!?)\]}]+$/, '');
    if (start > last) segments.push({ text: text.slice(last, start) });
    segments.push({ text: token, url: true });
    if (token.length < match[0].length) segments.push({ text: match[0].slice(token.length) });
    last = start + match[0].length;
  }
  if (last < text.length) segments.push({ text: text.slice(last) });
  return segments;
}

/**
 * Design v2 §4.4: with a link card, the same destination is deleted from the
 * body and translation instead of being replaced by its domain. A line that
 * only held the URL (or punctuation after it) disappears with the token.
 */
function stripLinkCardUrl(value, card) {
  const text = String(value ?? '').replace(/\r\n?/g, '\n');
  const key = linkKey(card?.url);
  if (!key) return text;
  const kept = [];
  for (const line of text.split('\n')) {
    let removed = false;
    const next = line.replace(/https?:\/\/[^\s<>"'。，、；：！？）】》]+/g, (match) => {
      const url = match.replace(/[.,;:!?)\]}]+$/, '');
      if (linkKey(url) !== key) return match;
      removed = true;
      return match.slice(url.length);
    });
    if (!removed) { kept.push(line); continue; }
    const clean = next.replace(/[ \t]+/g, ' ').trim();
    if (!clean || /^[.,;:!?。，、；：！？）】》…]+$/.test(clean)) continue;
    kept.push(clean);
  }
  return kept.join('\n');
}

/** 外链预览卡：summary 右列 1.91:1；player 顶部 16:9 封面 + 播放标识。 */
function renderLinkCard(card) {
  const href = safeHttpUrl(card?.url);
  const domain = linkCardDomain(card);
  if (!href || !domain) return null;
  const kind = linkCardKind(card);
  const player = kind === 'player';
  const duration = linkCardDuration(card);
  const image = card.image
    ? h('img', { class: 'link-card-img', src: proxy(card.image), alt: '', loading: 'lazy' })
    : null;
  const cover = image ? h('span', { class: player ? 'link-card-cover' : 'link-card-cover link-card-cover--side' },
    image,
    player ? h('span', { class: 'link-card-play', 'aria-hidden': 'true' }) : null,
    player ? h('span', { class: 'link-card-chip' }, '视频') : null,
    player && duration ? h('span', { class: 'link-card-chip link-card-chip--time' }, duration) : null,
  ) : null;
  const body = h('span', { class: 'link-card-body' },
    player && !image ? h('span', { class: 'link-card-video-note' }, '视频 · 链接') : null,
    h('span', { class: 'link-card-domain' }, domain),
    card.title ? h('span', { class: 'link-card-title' }, card.title) : null,
    card.description ? h('span', { class: 'link-card-desc' }, card.description) : null,
  );
  const classes = ['link-card'];
  if (!image) classes.push('link-card-text');
  if (player) classes.push('link-card--player');
  return h('a', { class: classes.join(' '), href, target: '_blank', rel: 'noreferrer noopener' }, cover, body);
}

function renderArticle(article) {
  if (!article?.title) return null;
  const blocks = Array.isArray(article.body) ? article.body : [];
  const renderBlock = (block) => {
    const content = linkifyText(decodeEntities(block.text));
    if (block.type === 'quote') return h('blockquote', { class: 'article-quote' }, ...content);
    if (block.type === 'list') return h('p', { class: 'article-list' }, '• ', ...content);
    return h('p', {}, ...content);
  };
  const sections = [];
  let current = { title: '正文', blocks: [] };
  for (const block of blocks) {
    if (block.type === 'heading') {
      if (current.blocks.length) sections.push(current);
      current = { title: decodeEntities(block.text), blocks: [] };
    } else current.blocks.push(block);
  }
  if (current.blocks.length) sections.push(current);
  if (!sections.length && article.previewText) {
    sections.push({ title: '正文', blocks: [{ type: 'p', text: article.previewText }] });
  }
  if (sections.length === 1 && sections[0].blocks.length > 12) {
    const long = sections[0].blocks;
    const chunks = [];
    for (let i = 0; i < long.length; i += 12) {
      const part = long.slice(i, i + 12);
      const first = String(part.find((b) => b.text)?.text ?? '').replace(/\s+/g, ' ').slice(0, 14);
      chunks.push({ title: `第 ${chunks.length + 1} 节${first ? ` · ${first}` : ''}`, blocks: part });
    }
    sections.splice(0, 1, ...chunks);
  }
  const toc = sections.length > 1
    ? h('nav', { class: 'article-toc' }, ...sections.map((s, i) => h('a', { href: `#article-sec-${i}` }, s.title)))
    : null;
  const body = h('div', { class: 'article-body' }, ...sections.map((s, i) =>
    h('details', { class: 'article-section', open: '', id: `article-sec-${i}` },
      h('summary', {}, s.title),
      ...s.blocks.map(renderBlock))));
  return h('section', { class: 'article-reader' },
    h('div', { class: 'article-kicker' }, '长文章'),
    h('h2', { class: 'article-heading' }, decodeEntities(article.title)),
    article.url ? h('a', { class: 'article-source', href: safeHttpUrl(article.url), target: '_blank', rel: 'noreferrer' }, '在 X 打开全文 ↗') : null,
    toc,
    body,
  );
}

const STAT_LABELS = { heart: '喜欢', retweet: '转推', reply: '回复', views: '查看', bookmark: '收藏' };

function statsFooter(item) {
  const date = formatDate(item.createdAt);
  const stat = (type, value) => {
    const label = STAT_LABELS[type] ?? type;
    const text = formatCount(value);
    return h('span', { class: 'stat', title: `${label} ${text}`, 'aria-label': `${label} ${text}` },
      iconSvg(type), h('span', { class: 'stat-value' }, text));
  };
  return h('footer', { class: 'stats' },
    stat('heart', item.likes ?? 0), stat('retweet', item.retweets ?? 0), stat('reply', item.replies ?? 0),
    stat('views', item.views ?? 0), stat('bookmark', item.bookmarks ?? 0),
    date ? h('time', { class: 'stat-date muted', datetime: item.createdAt || undefined, title: '发布时间' }, date) : null,
  );
}

function renderParentChain(parent, depth = 0) {
  const chain = [];
  let current = parent;
  const seen = new Set();
  let level = 1;
  while (current?.id && !seen.has(current.id) && depth < 6) {
    seen.add(current.id);
    const author = current.author ?? {};
    const linkCard = current.linkCard?.url ? current.linkCard : null;
    const text = stripLinkCardUrl(decodeEntities(current.text ?? ''), linkCard);
    const translation = current.translation
      ? stripLinkCardUrl(decodeEntities(current.translation), linkCard)
      : '';
    const mediaNodes = (current.media ?? []).map((item) => {
      const kind = canvasMediaKind(item);
      if (kind !== 'photo' && item.videoUrl) {
        return h('div', { class: 'parent-media parent-media--video' }, renderVideoMedia(item, 'parent-video', current.possiblySensitive));
      }
      if (!item.thumb && !item.url) return null;
      return h('span', { class: `parent-media${current.possiblySensitive ? ' is-sensitive' : ''}` },
        h('img', { src: proxy(mediaImageUrl(item)), alt: item.alt || '', loading: 'lazy' }),
        ...mediaChips(item, current.possiblySensitive));
    }).filter(Boolean);
    const mediaBlock = renderMediaBlock(current.media, mediaNodes, 'media-parent');
    const handle = authorHandle(author);
    chain.unshift(h('article', { class: 'card card-parent' },
      h('header', { class: 'head' },
        author.avatar ? h('img', { class: 'avatar avatar-sm', src: proxy(author.avatar), alt: authorDisplayName(author) })
          : h('div', { class: 'avatar avatar-fallback avatar-sm' }, authorInitial(author)),
        h('div', { class: 'author' },
          h('div', { class: 'name' }, authorDisplayName(author), author.verified ? h('span', { class: 'verified', title: '已认证' }, '✔') : null),
          handle ? h('div', { class: 'handle muted' }, handle) : null,
        ),
        h('span', { class: 'context-tag' }, `回复 ${level}`),
      ),
      translationBlock(translation, translationIsPartial(current)),
      originalBlock(text, Boolean(translation)),
      mediaBlock,
      renderLinkCard(linkCard),
      current.possiblySensitive && !mediaNodes.length ? h('p', { class: 'sensitive-note' }, '此帖被标记为敏感内容') : null,
      statsFooter(current),
    ));
    current = current.parent;
    depth++;
    level++;
  }
  return chain;
}

function formatStat(value) {
  const n = Number(value) || 0;
  if (n >= 1_000_000_000) return `${(n / 1_000_000_000).toFixed(1).replace(/\.0$/, '')}B`;
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(1).replace(/\.0$/, '')}K`;
  return String(n);
}


/** 中英文之间插入空格（pangu 规则）：不碰标点、URL 与已有空白。 */
const CJK_RE = /[\u3000-\u303f\u3040-\u30ff\u3400-\u4dbf\u4e00-\u9fff\uac00-\ud7af\uff00-\uffef]/;
const LATIN_RE = /[0-9A-Za-z]/;
// Han/kana/hangul only — CJK punctuation must not trigger spacing.
const CJK_TEXT_RE = /[\u3040-\u30ff\u3400-\u4dbf\u4e00-\u9fff\uac00-\ud7af]/;

let graphemeSegmenter = null;
try {
  if (typeof Intl !== 'undefined' && Intl.Segmenter) {
    graphemeSegmenter = new Intl.Segmenter('und', { granularity: 'grapheme' });
  }
} catch { graphemeSegmenter = null; }

/** Keep ZWJ/combining emoji together; Array.from would split them. */
function graphemes(value) {
  const text = String(value ?? '');
  if (graphemeSegmenter) return Array.from(graphemeSegmenter.segment(text), (part) => part.segment);
  return Array.from(text);
}

function spaceCJK(value) {
  const chars = graphemes(value);
  let out = '';
  for (let i = 0; i < chars.length; i += 1) {
    const prev = chars[i - 1];
    const cur = chars[i];
    if (prev && cur && !/\s/.test(prev) && !/\s/.test(cur)) {
      // Punctuation is excluded: "arXiv，" must never become "arXiv ，".
      const prevIsText = CJK_TEXT_RE.test(prev);
      const curIsText = CJK_TEXT_RE.test(cur);
      if ((prevIsText && LATIN_RE.test(cur)) || (LATIN_RE.test(prev) && curIsText)) out += ' ';
    }
    out += cur;
  }
  return out;
}

// 不允许出现在行首的标点，与不允许出现在行尾的标点（避头尾 / kinsoku）。
const NO_LINE_START = new Set(Array.from('，。、）」』】》〉：；？！…—,.;:?!)%”’'));
const NO_LINE_END = new Set(Array.from('（「『【《〈“‘(['));
const CJK_BREAK = /[\u3000-\u303f\u3040-\u30ff\u3400-\u4dbf\u4e00-\u9fff\uac00-\ud7af\uff00-\uffef]/;

let wordSegmenter = null;
try {
  if (typeof Intl !== 'undefined' && Intl.Segmenter) {
    wordSegmenter = new Intl.Segmenter('und', { granularity: 'word' });
  }
} catch { wordSegmenter = null; }

/** 词边界集合（字符下标）；用于 UAX #29 的词边界，配合 CJK 逐字断行。 */
function wordBreaks(chars) {
  if (!wordSegmenter) return null;
  // Intl.Segmenter indexes UTF-16 code units while `chars` holds code points;
  // count grapheme clusters so emoji and combining marks stay aligned.
  const breaks = new Set([0]);
  let offset = 0;
  for (const part of wordSegmenter.segment(chars.join(''))) {
    offset += graphemes(part.segment).length;
    breaks.add(offset);
  }
  return breaks;
}

/** 在 i 与 i+1 之间是否允许断行：空格后、词边界、CJK 字符之间，且遵守避头尾。 */
function canBreakAt(chars, i, breaks) {
  const left = chars[i];
  const right = chars[i + 1];
  if (!left || !right) return false;
  if (NO_LINE_START.has(right) || NO_LINE_END.has(left)) return false;
  if (/\s/.test(left)) return true;
  if (breaks && breaks.has(i + 1)) return true;
  if (CJK_BREAK.test(left) && CJK_BREAK.test(right)) return true;
  return false;
}

/** 按 UAX #14 断行机会贪心填充：拉丁词保持完整，CJK 可在字间断行。 */
function wrapText(ctx, text, maxWidth) {
  const lines = [];
  for (const paragraph of spaceCJK(text).split('\n')) {
    if (!paragraph) { lines.push(''); continue; }
    const chars = graphemes(paragraph);
    const breaks = wordBreaks(chars);
    let start = 0;
    while (start < chars.length) {
      let width = 0;
      let end = start;
      let lastBreak = -1;
      for (let i = start; i < chars.length; i += 1) {
        const charWidth = ctx.measureText(chars[i]).width;
        if (width + charWidth > maxWidth) break;
        width += charWidth;
        end = i + 1;
        if (canBreakAt(chars, i, breaks)) lastBreak = i + 1;
      }
      if (end >= chars.length) {
        lines.push(chars.slice(start).join(''));
        break;
      }
      if (end === start) end = start + 1; // 单字超宽时强制前进，避免死循环
      else if (lastBreak > start) end = lastBreak;
      lines.push(chars.slice(start, end).join('').replace(/\s+$/, ''));
      start = end;
      while (start < chars.length && /\s/.test(chars[start])) start += 1;
    }
  }
  return lines;
}

function clipLine(ctx, line, maxWidth) {
  let text = line;
  while (text && ctx.measureText(`${text}…`).width > maxWidth) text = graphemes(text).slice(0, -1).join('');
  return `${text}…`;
}

function fitUrl(ctx, raw, maxWidth) {
  const chars = graphemes(raw);
  if (ctx.measureText(raw).width <= maxWidth && chars.length <= 48) return raw;
  let host = '';
  try { host = new URL(raw).host; } catch { /* keep empty host */ }
  let candidate = `${host}…${chars.slice(-12).join('')}`;
  if (graphemes(candidate).length > 48) candidate = graphemes(candidate).slice(0, 47).join('') + '…';
  if (ctx.measureText(candidate).width <= maxWidth) return candidate;
  let out = '';
  for (const char of graphemes(candidate)) {
    if (ctx.measureText(out + char + '…').width > maxWidth) break;
    out += char;
  }
  return out + '…';
}

/**
 * Layout body text into lines with an 8px paragraph gap. A URL is an atomic
 * line (middle-elided when too wide), matching Go's wrapParagraphs at 0.5x.
 */
function wrapBody(ctx, value, maxWidth) {
  const lines = [];
  let pendingGap = 0;
  const text = spaceCJK(String(value ?? '').replace(/\r\n?/g, '\n'));
  for (const paragraph of text.split('\n')) {
    if (!paragraph.trim()) {
      if (lines.length) pendingGap = 8;
      continue;
    }
    let previousUrl = false;
    for (const segment of splitUrlSegments(paragraph)) {
      if (segment.url) {
        lines.push({ text: fitUrl(ctx, segment.text, maxWidth), gap: pendingGap });
        pendingGap = 0;
        previousUrl = true;
        continue;
      }
      let rest = segment.text;
      if (previousUrl) {
        rest = rest.replace(/^[ \t]+/, '');
        const punctuation = /^[.,;:!?。，、；：！？）】》…]+/.exec(rest);
        if (punctuation && lines.length) {
          lines[lines.length - 1].text += punctuation[0];
          rest = rest.slice(punctuation[0].length);
        }
        previousUrl = false;
      }
      rest = rest.trim();
      if (!rest) continue;
      for (const wrapped of wrapText(ctx, rest, maxWidth)) {
        lines.push({ text: wrapped, gap: pendingGap });
        pendingGap = 0;
      }
    }
  }
  return lines;
}

function textBlockHeight(lines, lineHeight) {
  let total = 0;
  for (const line of lines) total += line.gap + lineHeight;
  return total;
}

function drawTextBlock(ctx, lines, x, baseline, lineHeight) {
  let y = baseline;
  for (const line of lines) {
    y += line.gap;
    ctx.fillText(line.text, x, y);
    y += lineHeight;
  }
  return y;
}

/** 1px source stroke at 1080 becomes 0.5px at 540 (design §2.4). */
function drawPanel(ctx, x, y, w, h) {
  roundRect(ctx, x, y, w, h, 6);
  ctx.fillStyle = COLORS.panel;
  ctx.fill();
  ctx.strokeStyle = COLORS.border;
  ctx.lineWidth = 0.5;
  roundRect(ctx, x + 0.25, y + 0.25, w - 0.5, h - 0.5, 6);
  ctx.stroke();
}

function drawOverlayChip(ctx, x, y, label, { bg = 'rgba(0,0,0,0.72)', color = '#fff', size = 11 } = {}) {
  ctx.font = `600 ${size}px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif`;
  const width = ctx.measureText(label).width + 8;
  const height = size + 4;
  roundRect(ctx, x, y, width, height, 3);
  ctx.fillStyle = bg;
  ctx.fill();
  ctx.fillStyle = color;
  ctx.fillText(label, x + 4, y + height - 3);
  return width;
}

function drawImageCover(ctx, image, x, y, width, height, radius = 4) {
  if (!image) return;
  ctx.save();
  if (radius > 0) { roundRect(ctx, x, y, width, height, radius); ctx.clip(); }
  const fit = Math.max(width / image.width, height / image.height);
  const drawWidth = image.width * fit;
  const drawHeight = image.height * fit;
  ctx.drawImage(image, x + (width - drawWidth) / 2, y + (height - drawHeight) / 2, drawWidth, drawHeight);
  ctx.restore();
}

function drawMediaChips(ctx, media, sensitive, x, y, width, height) {
  const boxTop = y + 6;
  if (media?.type === 'gif') drawOverlayChip(ctx, x + 6, boxTop, 'GIF');
  if (sensitive) drawOverlayChip(ctx, x + 6, boxTop + (media?.type === 'gif' ? 19 : 0), '敏感内容', { bg: COLORS.warn, color: '#000' });
  const duration = media?.type === 'video' && Number(media.duration) > 0 ? formatDuration(media.duration) : '';
  if (duration) {
    ctx.font = '600 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    const chipWidth = ctx.measureText(duration).width + 8;
    drawOverlayChip(ctx, x + width - chipWidth - 6, y + height - 21, duration);
  }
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

function loadImage(src, timeout = 4000) {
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
    timer = setTimeout(() => finish(null), timeout);
    img.src = src;
  });
  imageCache.set(src, promise);
  while (imageCache.size > IMAGE_CACHE_MAX) imageCache.delete(imageCache.keys().next().value);
  return promise;
}

function canvasMediaKind(item) {
  const type = String(item?.type ?? '').toLowerCase();
  if (type === 'video') return 'video';
  if (type === 'gif') return 'gif';
  return 'photo';
}

function omittedMediaSummary(items) {
  const counts = { photo: 0, video: 0, gif: 0 };
  for (const item of items) counts[canvasMediaKind(item)]++;
  const parts = [];
  if (counts.photo) parts.push(`${counts.photo} 张图片`);
  if (counts.video) parts.push(`${counts.video} 个视频`);
  if (counts.gif) parts.push(`${counts.gif} 个 GIF`);
  return parts.join('、');
}

function mediaOmissionHint(omitted, remaining) {
  const summary = omittedMediaSummary(omitted);
  if (!summary) return '';
  const gap = summary.endsWith('GIF') ? ' ' : '';
  const notShown = `${summary}${gap}未显示，请查看原帖`;
  return remaining > 0 ? `另有 ${notShown}` : notShown;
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
  ctx.font = `600 ${Math.round(size * 0.42)}px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif`;
  ctx.textAlign = 'center';
  ctx.textBaseline = 'middle';
  ctx.fillText(String(author?.name ?? '?').trim().slice(0, 1) || '?', x + radius, y + radius + 1);
  ctx.textAlign = 'left';
  ctx.textBaseline = 'alphabetic';
}

/** @ 在 PingFang 中比字母略高，单独下移一点让两者视觉对齐。 */
function drawHandleText(ctx, handle, x, baseline, size) {
  if (!handle) return;
  if (handle.startsWith('@') && handle.length > 1) {
    ctx.fillText('@', x, baseline + size * 0.11);
    const atWidth = ctx.measureText('@').width;
    ctx.fillText(handle.slice(1), x + atWidth, baseline);
    return;
  }
  ctx.fillText(handle, x, baseline);
}

/** 父子帖统一头部：头像 + 用户名在上、@ID 在下。 */
function drawSubPostHeader(ctx, author, avatar, x, y, size = 30) {
  drawAvatar(ctx, avatar, author, x, y, size);
  const textX = x + size + 10;
  ctx.textAlign = 'left';
  ctx.textBaseline = 'alphabetic';
  ctx.font = '600 14px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.text;
  ctx.fillText(author?.name ?? '', textX, y + 13);
  ctx.font = '12px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.meta;
  drawHandleText(ctx, `@${author?.screenName ?? ''}`, textX, y + 29, 12);
  return size;
}

function drawPlayBadge(ctx, cx, cy, radius = 16) {
  ctx.fillStyle = 'rgba(0,0,0,0.62)';
  ctx.beginPath(); ctx.arc(cx, cy, radius, 0, Math.PI * 2); ctx.fill();
  const size = radius * 0.44;
  ctx.fillStyle = '#fff';
  ctx.beginPath();
  ctx.moveTo(cx - size * 0.58, cy - size);
  ctx.lineTo(cx + size * 1.12, cy);
  ctx.lineTo(cx - size * 0.58, cy + size);
  ctx.closePath();
  ctx.fill();
}

function formatDuration(seconds) {
  const total = Math.max(0, Math.round(Number(seconds) || 0));
  const minutes = Math.floor(total / 60);
  return `${minutes}:${String(total % 60).padStart(2, '0')}`;
}

function drawLinkCardPanel(ctx, layout, image, x, y, width) {
  drawPanel(ctx, x, y, width, layout.height);
  let top = y + 10;
  if (layout.player) {
    if (image) {
      drawImageCover(ctx, image, x + 10, top, layout.coverWidth, layout.coverHeight, 0);
      drawPlayBadge(ctx, x + 10 + layout.coverWidth / 2, top + layout.coverHeight / 2, 18);
      drawOverlayChip(ctx, x + 18, top + 8, '视频');
      if (layout.duration) {
        ctx.font = '600 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
        const chipWidth = ctx.measureText(layout.duration).width + 8;
        drawOverlayChip(ctx, x + 10 + layout.coverWidth - chipWidth - 8, top + layout.coverHeight - 23, layout.duration);
      }
      top += layout.coverHeight + 8;
    } else {
      ctx.font = '600 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
      ctx.fillStyle = COLORS.meta;
      ctx.fillText('视频 · 链接', x + 10, top + 11);
      top += 19;
    }
  }
  const textX = x + 10;
  ctx.textAlign = 'left';
  ctx.font = '600 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.accent;
  ctx.fillText(layout.domain, textX, top + 11, layout.textWidth);
  top += 18;
  ctx.font = '600 15px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.text;
  for (const line of layout.titleLines) {
    ctx.fillText(line, textX, top + 15, layout.textWidth);
    top += 19;
  }
  if (layout.descLines.length) {
    top += 4;
    ctx.font = '13px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    ctx.fillStyle = COLORS.text2;
    for (const line of layout.descLines) {
      ctx.fillText(line, textX, top + 13, layout.textWidth);
      top += 17;
    }
  }
  if (!layout.player && image) {
    drawImageCover(ctx, image, x + width - 10 - layout.thumbWidth, y + 10, layout.thumbWidth, layout.thumbHeight, 0);
  }
}

function measureLinkCard(ctx, card, width, hasImage = Boolean(card?.image)) {
  const player = linkCardKind(card) === 'player';
  const image = Boolean(hasImage);
  const innerWidth = width - 20;
  const thumbWidth = 160;
  const thumbHeight = 84;
  const textWidth = player ? innerWidth : innerWidth - (image ? thumbWidth + 8 : 0);
  const domain = linkCardDomain(card);
  ctx.font = '600 15px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  const titleLines = card?.title ? wrapText(ctx, card.title, textWidth).slice(0, 2) : [];
  ctx.font = '13px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  let descLines = card?.description ? wrapText(ctx, card.description, textWidth) : [];
  if (descLines.length > 2) {
    descLines = descLines.slice(0, 2);
    descLines[1] = clipLine(ctx, descLines[1], textWidth);
  }
  const textHeight = 18 + titleLines.length * 19 + (descLines.length ? 4 + descLines.length * 17 : 0);
  const coverWidth = player && image ? innerWidth : 0;
  const coverHeight = coverWidth ? Math.round(coverWidth * 9 / 16) : 0;
  let height;
  if (player) {
    height = 10 + (image ? coverHeight + 8 : 19) + textHeight + 10;
  } else {
    height = 10 + Math.max(textHeight, image ? thumbHeight : 0) + 10;
  }
  return {
    player, image, border: COLORS.border, domain, textWidth, thumbWidth, thumbHeight,
    titleLines, descLines, coverWidth, coverHeight, height,
    duration: linkCardDuration(card),
  };
}

const X_ICONS = {
  heart: 'M12 21.35C10.7 20.2 2 15.1 2 9.5 2 6 4.7 3.5 8 3.5c1.9 0 3.2.9 4 2 .8-1.1 2.1-2 4-2 3.3 0 6 2.5 6 6 0 5.6-8.7 10.7-10 11.85Z',
  retweet: ['m2 9 3-3 3 3', 'M13 18H7a2 2 0 0 1-2-2V6', 'm22 15-3 3-3-3', 'M11 6h6a2 2 0 0 1 2 2v10'],
  reply: 'M12 2.2C6.6 2.2 2.2 6.2 2.2 11.1c0 2.7 1.3 5.1 3.4 6.8v3.9l3.7-2.1c.9.2 1.8.3 2.7.3 5.4 0 9.8-4 9.8-8.9S17.4 2.2 12 2.2Z',
  views: 'M3 21h2.5v-8H3v8Zm5.4 0h2.5V3H8.4v18Zm5.5 0h2.5V9h-2.5v12Zm5.6 0H22V5.5h-2.5V21Z',
  bookmark: 'm19 21-7-4-7 4V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2v16z',
};
const STROKE_ICONS = new Set(['retweet', 'bookmark']);

const X_ICON_BOTTOM = { heart: 21.35, retweet: 19, reply: 21.8, views: 21, bookmark: 21 };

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

function copyIcon() {
  return iconSvgPath(['M9 9h10v12H9z', 'M5 15H3V3h12v2'], true);
}

function copyIconLabel(button, text, reset = false) {
  const label = button.querySelector('.action-label');
  if (!label) return;
  if (!button.dataset.label) button.dataset.label = label.textContent;
  clearTimeout(button._copyTimer);
  label.textContent = text;
  if (reset) {
    button._copyTimer = setTimeout(() => {
      label.textContent = button.dataset.label;
      delete button.dataset.copied;
      delete button.dataset.label;
    }, 1600);
  }
}

async function copyTweetLink(url, button) {
  const value = String(url ?? '');
  if (!value) return;
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(value);
    } else {
      const area = document.createElement('textarea');
      area.value = value;
      area.setAttribute('readonly', '');
      area.style.position = 'fixed';
      area.style.opacity = '0';
      document.body.append(area);
      area.select();
      const ok = document.execCommand?.('copy');
      area.remove();
      if (!ok) throw new Error('copy unavailable');
    }
    button.dataset.copied = 'true';
    copyIconLabel(button, '已复制', true);
  } catch {
    copyIconLabel(button, '复制失败', true);
  }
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

// Label baseline is y+17; body baseline starts at y+43, leaving the same 12px
// label-to-body gap as the Go card's translationLabelGap at the 540 design scale.
const labelBlockHeight = 43;

function translationBlockHeight(lines, lineHeight) {
  return lines.length ? labelBlockHeight + textBlockHeight(lines, lineHeight) : 0;
}

// originalBlockHeight reserves the 原文 label only when a translation exists.
function originalBlockHeight(lines, lineHeight, translated) {
  if (!lines.length) return 0;
  return textBlockHeight(lines, lineHeight) + (translated ? 12 + labelBlockHeight : 0);
}

function drawTranslationBlock(ctx, lines, x, y, lineHeight, partial, bodyFont, bodyColor) {
  if (!lines.length) return y;
  ctx.font = '600 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = partial ? COLORS.warn : COLORS.accent;
  ctx.fillText(partial ? '译文 · 可能不完整' : '译文', x, y + 17);
  if (bodyFont) ctx.font = bodyFont;
  if (bodyColor) ctx.fillStyle = bodyColor;
  return drawTextBlock(ctx, lines, x, y + labelBlockHeight, lineHeight);
}

function drawOriginalBlock(ctx, lines, x, y, lineHeight, translated, bodyFont, bodyColor) {
  if (!lines.length) return y;
  if (translated) {
    y += 12;
    ctx.font = '600 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    ctx.fillStyle = COLORS.warn;
    ctx.fillText('原文', x, y + 17);
    y += labelBlockHeight;
  }
  if (bodyFont) ctx.font = bodyFont;
  if (bodyColor) ctx.fillStyle = bodyColor;
  return drawTextBlock(ctx, lines, x, y, lineHeight);
}

function drawMediaBox(ctx, image, media, x, y, width, height, sensitive, contained = false) {
  ctx.save();
  ctx.beginPath();
  ctx.rect(x, y, width, height);
  ctx.clip();
  if (image) {
    if (sensitive) ctx.filter = 'blur(10px)';
    if (contained) drawImageContained(ctx, image, x, y, width, height);
    else drawImageCover(ctx, image, x, y, width, height, 0);
  } else {
    ctx.fillStyle = COLORS.panel;
    ctx.fillRect(x, y, width, height);
  }
  ctx.restore();
  ctx.strokeStyle = sensitive ? COLORS.warn : COLORS.border;
  ctx.lineWidth = sensitive ? 1.5 : 0.5;
  ctx.beginPath();
  ctx.rect(x + 0.25, y + 0.25, width - 0.5, height - 0.5);
  ctx.stroke();
  if (media?.type === 'video') drawPlayBadge(ctx, x + width / 2, y + height / 2, 16);
  drawMediaChips(ctx, media, sensitive, x, y, width, height);
}

function drawArticlePanel(ctx, layout, x, y, width) {
  drawPanel(ctx, x, y, width, layout.height);
  let top = y + 10;
  ctx.font = '600 10px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.meta;
  ctx.fillText('长文章', x + 10, top + 10);
  top += 15;
  ctx.font = '600 15px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.text;
  for (const line of layout.titleLines) {
    ctx.fillText(line, x + 10, top + 15, layout.textWidth);
    top += 19;
  }
  if (layout.descLines.length) {
    top += 4;
    ctx.font = '13px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    ctx.fillStyle = COLORS.text2;
    for (const line of layout.descLines) {
      ctx.fillText(line, x + 10, top + 13, layout.textWidth);
      top += 17;
    }
  }
  if (layout.source) {
    top += 8;
    ctx.font = '600 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    ctx.fillStyle = COLORS.accent;
    ctx.fillText(layout.source, x + 10, top + 11, layout.textWidth);
  }
  if (layout.cover) {
    drawImageCover(ctx, layout.cover, x + width - 10 - 160, y + 10, 160, 84, 0);
  }
}

function drawPollPanel(ctx, layout, x, y, width) {
  drawPanel(ctx, x, y, width, layout.height);
  let top = y + 10;
  ctx.font = '600 12px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.text;
  ctx.fillText(layout.title, x + 10, top + 12, width - 20);
  if (layout.status) {
    ctx.font = '500 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    ctx.fillStyle = COLORS.meta;
    ctx.textAlign = 'right';
    ctx.fillText(layout.status, x + width - 10, top + 12);
    ctx.textAlign = 'left';
  }
  top += 23;
  for (const option of layout.options) {
    const pct = Math.max(0, Math.min(100, Number(option.percentage) || 0));
    roundRect(ctx, x + 10, top, width - 20, 14, 3);
    ctx.fillStyle = COLORS.track;
    ctx.fill();
    if (pct > 0) {
      ctx.save();
      roundRect(ctx, x + 10, top, width - 20, 14, 3);
      ctx.clip();
      ctx.fillStyle = 'rgba(29,155,240,0.28)';
      ctx.fillRect(x + 10, top, (width - 20) * pct / 100, 14);
      ctx.restore();
    }
    ctx.font = '500 13px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    ctx.fillStyle = COLORS.text2;
    ctx.fillText(String(option.label ?? ''), x + 14, top + 11, width - 60);
    ctx.font = '500 12px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    ctx.textAlign = 'right';
    ctx.fillText(`${Math.round(pct)}%`, x + width - 14, top + 11);
    ctx.textAlign = 'left';
    top += 22;
  }
}

function drawNotePanel(ctx, layout, x, y, width) {
  drawPanel(ctx, x, y, width, layout.height);
  let top = y + 10;
  ctx.font = '600 10px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.meta;
  ctx.fillText('社区笔记', x + 10, top + 10);
  top += 21;
  ctx.font = '13px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.text2;
  for (const line of layout.lines) {
    ctx.fillText(line, x + 10, top + 13, width - 20);
    top += 17;
  }
}

async function renderImageUncached(tweet, { mime = 'image/png', quality = 0.94, paginate = false, sliceHeight = 1600, scale = 3 } = {}) {
  const width = 540;
  const padding = 18;
  const avatarSize = 56;
  const qrSize = 64;
  const lineMain = 25;
  const lineSub = 21;
  const fontMain = '17px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  const fontSub = '14px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  const fontLabel = '600 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';

  const chain = [];
  let parent = tweet.parent;
  const seen = new Set([tweet.id]);
  while (parent?.id && !seen.has(parent.id)) {
    seen.add(parent.id);
    chain.unshift(parent);
    parent = parent.parent;
  }

  const assets = new Map();
  const imageFor = (url, timeout = 4000) => {
    if (!url) return Promise.resolve(null);
    if (!assets.has(url)) assets.set(url, loadImage(proxy(url), timeout));
    return assets.get(url);
  };
  const cardOf = (item) => (item?.linkCard?.url ? item.linkCard : null);
  const quoteItems = [];
  let quoteCursor = tweet.quote;
  for (let level = 0; quoteCursor?.id && level < 3; level++) {
    quoteItems.push(quoteCursor);
    quoteCursor = quoteCursor.quote;
  }
  const mainLink = cardOf(tweet);
  const mainText = stripLinkCardUrl(decodeEntities(tweet.text ?? ''), mainLink);
  const media = tweet.media ?? [];
  const standalone = tweet.standalone === true;
  const cleanMain = !tweet.possiblySensitive && !tweet.article && !tweet.poll
    && !tweet.linkCard && !tweet.communityNote;
  const cleanStandalone = standalone && cleanMain;
  const mediaKinds = media.map(canvasMediaKind);
  const gifCount = mediaKinds.filter((kind) => kind === 'gif').length;
  const allPhotos = media.length > 0 && mediaKinds.every((kind) => kind === 'photo');
  let exportMedia;
  let omittedMedia = [];
  if (standalone && media.length > 3) {
    exportMedia = [];
    omittedMedia = media.slice();
  } else if (standalone && media.length <= 3 && gifCount > 1) {
    exportMedia = media.filter((item) => canvasMediaKind(item) !== 'gif');
    omittedMedia = media.filter((item) => canvasMediaKind(item) === 'gif');
  } else if (cleanStandalone) {
    exportMedia = media.slice(0, 3);
  } else {
    exportMedia = media.slice(0, 4);
  }
  const photoRow = cleanStandalone && allPhotos && media.length <= 3;
  const mainImages = exportMedia.map((item) => imageFor(photoRow ? item.url : mediaImageUrl(item), 12000));
  for (const item of [tweet, ...chain, ...quoteItems]) {
    imageFor(item.author?.avatar);
    if (item !== tweet) {
      for (const entry of (item.media ?? []).slice(0, 4)) imageFor(mediaImageUrl(entry), 12000);
    }
    imageFor(cardOf(item)?.image, 12000);
  }
  imageFor(tweet.article?.cover, 12000);
  const mainTranslation = tweet.translation
    ? stripLinkCardUrl(decodeEntities(tweet.translation), mainLink)
    : '';
  const avatar = await imageFor(tweet.author?.avatar);
  const linkImage = mainLink?.image ? await imageFor(mainLink.image, 12000) : null;

  const timeline = quoteItems.length > 0;
  const mainTextX = padding;
  const mainTextW = width - padding * 2;
  const quoteTextX = timeline ? padding + avatarSize + 10 : padding;
  const quoteTextW = width - padding - quoteTextX;
  const parentWidth = width - padding * 2;
  const parentInner = parentWidth - 24;
  const measure = document.createElement('canvas').getContext('2d');

  measure.font = fontMain;
  const mainLines = wrapBody(measure, mainText, mainTextW);
  const mainTransLines = mainTranslation ? wrapBody(measure, mainTranslation, mainTextW) : [];

  const images = await Promise.all(mainImages);
  const usable = exportMedia.map((item, index) => ({ item, image: images[index] }))
    .filter((entry) => entry.image || canvasMediaKind(entry.item) !== 'photo');
  const mediaHint = omittedMedia.length ? mediaOmissionHint(omittedMedia, usable.length) : '';
  const gap = 12;
  const mediaWidth = mainTextW;
  const maxMediaH = 1400;
  let mediaH = 0;
  const cells = [];
  if (photoRow && usable.length) {
    const aspects = usable.map(({ image }) => image.naturalWidth / image.naturalHeight);
    const aspectTotal = aspects.reduce((sum, aspect) => sum + aspect, 0);
    const rowHeight = Math.min(maxMediaH, mediaWidth / aspectTotal);
    const rowWidth = rowHeight * aspectTotal;
    const left = mainTextX + (mediaWidth - rowWidth) / 2;
    // Round cumulative edges in output pixels, not individual cell widths.
    // Every image then shares its exact right edge with the next image's left.
    let offset = 0;
    let x = Math.round(left * scale);
    usable.forEach(({ image }, index) => {
      offset += aspects[index];
      const right = Math.round((left + rowHeight * offset) * scale);
      cells.push({ image, x, w: right - x });
      x = right;
    });
    mediaH = Math.round(rowHeight * scale) / scale;
  } else usable.forEach((entry, index) => {
    if (index) mediaH += gap;
    const image = entry.image;
    let ratio = image ? image.height / image.width : Number(entry.item.height) / Number(entry.item.width);
    if (!ratio || !Number.isFinite(ratio)) ratio = 0.56;
    let cellW = mediaWidth;
    let cellH = Math.round(mediaWidth * ratio);
    if (cellH > maxMediaH) {
      cellH = maxMediaH;
      cellW = Math.max(1, Math.round(maxMediaH / ratio));
    }
    cells.push({
      item: entry.item, image, x: mainTextX + (mediaWidth - cellW) / 2,
      y: mediaH, w: cellW, h: cellH,
    });
    mediaH += cellH;
  });

  const chainData = [];
  for (const item of chain) {
    const card = cardOf(item);
    const text = stripLinkCardUrl(decodeEntities(item.text ?? ''), card);
    const translation = item.translation ? stripLinkCardUrl(decodeEntities(item.translation), card) : '';
    measure.font = fontSub;
    const lines = wrapBody(measure, text, parentInner).slice(0, 4);
    const transLines = translation ? wrapBody(measure, translation, parentInner).slice(0, 3) : [];
    const mediaItem = (item.media ?? []).find((media) => mediaImageUrl(media) || media.videoUrl);
    const [pAvatar, pMediaImage, pCardImage] = await Promise.all([
      imageFor(item.author?.avatar),
      imageFor(mediaItem ? mediaImageUrl(mediaItem) : '', 12000),
      imageFor(card?.image, 12000),
    ]);
    const ratio = pMediaImage
      ? pMediaImage.height / pMediaImage.width
      : (Number(mediaItem?.height) / Number(mediaItem?.width) || 0.56);
    const pMediaH = pMediaImage
      ? Math.round(Math.min(240, parentInner * ratio))
      : mediaItem && (mediaItem.type === 'video' || mediaItem.type === 'gif') ? 180 : 0;
    const linkLayout = card ? measureLinkCard(measure, card, parentInner, Boolean(pCardImage)) : null;
    const bodyHeight = originalBlockHeight(lines, lineSub, transLines.length > 0);
    const transHeight = translationBlockHeight(transLines, lineSub);
    const cardHeight = 10 + 50 + bodyHeight + transHeight
      + (pMediaH ? 8 + pMediaH : 0) + (linkLayout ? 8 + linkLayout.height : 0) + 8 + 22 + 10;
    chainData.push({
      label: `回复 ${chain.length - chainData.length}`,
      author: item.author ?? {}, avatar: pAvatar, lines, transLines,
      partial: translationIsPartial(item), mediaItem, mediaImage: pMediaImage, mediaH: pMediaH,
      link: linkLayout, linkImage: pCardImage, height: cardHeight,
      createdAt: item.createdAt ?? '', likes: item.likes ?? 0, retweets: item.retweets ?? 0,
      replies: item.replies ?? 0, views: item.views ?? 0, bookmarks: item.bookmarks ?? 0,
      sensitive: Boolean(item.possiblySensitive),
    });
  }

  const quoteNodes = [];
  for (let index = 0; index < quoteItems.length; index++) {
    const item = quoteItems[index];
    const inner = index === 0 ? quoteTextW : quoteTextW - 24;
    const card = cardOf(item);
    const text = stripLinkCardUrl(decodeEntities(item.text ?? ''), card);
    const translation = item.translation ? stripLinkCardUrl(decodeEntities(item.translation), card) : '';
    measure.font = fontSub;
    const lines = wrapBody(measure, text, inner).slice(0, index === 0 ? 12 : 8);
    const transLines = translation ? wrapBody(measure, translation, inner).slice(0, 4) : [];
    const mediaItem = (item.media ?? []).find((media) => mediaImageUrl(media) || media.videoUrl);
    const [qAvatar, qMediaImage, qCardImage] = await Promise.all([
      imageFor(item.author?.avatar),
      imageFor(mediaItem ? mediaImageUrl(mediaItem) : '', 12000),
      imageFor(card?.image, 12000),
    ]);
    const ratio = qMediaImage
      ? qMediaImage.height / qMediaImage.width
      : (Number(mediaItem?.height) / Number(mediaItem?.width) || 0.56);
    const qMediaH = qMediaImage
      ? Math.round(Math.min(index === 0 ? 360 : 240, inner * ratio))
      : mediaItem && (mediaItem.type === 'video' || mediaItem.type === 'gif') ? 180 : 0;
    const linkLayout = card ? measureLinkCard(measure, card, inner, Boolean(qCardImage)) : null;
    const bodyHeight = originalBlockHeight(lines, lineSub, transLines.length > 0);
    const transHeight = translationBlockHeight(transLines, lineSub);
    quoteNodes.push({
      label: `引用 ${index + 1}`, author: item.author ?? {}, avatar: qAvatar,
      lines, transLines, partial: translationIsPartial(item), mediaItem, mediaImage: qMediaImage,
      mediaH: qMediaH, link: linkLayout, linkImage: qCardImage, sensitive: Boolean(item.possiblySensitive),
      height: 46 + bodyHeight + transHeight + (qMediaH ? 8 + qMediaH : 0)
        + (linkLayout ? 8 + linkLayout.height : 0) + 12,
    });
  }
  const quoteHeight = quoteNodes.length
    ? 8 + quoteNodes.reduce((sum, node) => sum + node.height, 0) + (quoteNodes.length - 1) * 16 + 8
    : 0;

  const article = tweet.article?.title ? tweet.article : null;
  let articleLayout = null;
  if (article) {
    const articleCover = article.cover ? await imageFor(article.cover, 12000) : null;
    const articleInner = parentWidth - 20;
    const coverWidth = 160;
    const coverHeight = 84;
    const hasCover = Boolean(articleCover);
    const textWidth = articleInner - (hasCover ? coverWidth + 8 : 0);
    measure.font = '600 15px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    const titleLines = wrapText(measure, decodeEntities(article.title), textWidth).slice(0, 2);
    measure.font = '13px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    const preview = article.previewText ? decodeEntities(article.previewText) : '';
    let descLines = preview ? wrapText(measure, preview, textWidth) : [];
    if (descLines.length > 3) {
      descLines = descLines.slice(0, 3);
      descLines[2] = clipLine(measure, descLines[2], textWidth);
    }
    let host = '';
    try { host = new URL(article.url).hostname; } catch { /* keep empty host */ }
    const source = host ? `全文 · ${host}` : '全文';
    const textHeight = 15 + 3 + titleLines.length * 19
      + (descLines.length ? 4 + descLines.length * 17 : 0) + 8 + 15;
    articleLayout = {
      titleLines, descLines, source, textWidth, cover: articleCover,
      height: 10 + Math.max(textHeight, hasCover ? coverHeight : 0) + 10,
    };
  }

  const poll = tweet.poll?.options?.length ? tweet.poll : null;
  let pollLayout = null;
  if (poll) {
    const total = Number(poll.totalVotes) || 0;
    const status = pollStatusLabel(poll.status);
    const options = poll.options.slice(0, 4);
    pollLayout = {
      title: `投票 · 共 ${formatCount(total)} 票`, status, options,
      height: 10 + 15 + 8 + options.length * 22 + 10,
    };
  }

  const noteText = String(tweet.communityNote?.text ?? '').trim();
  let noteLayout = null;
  if (noteText) {
    measure.font = '13px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    const lines = wrapText(measure, noteText, width - padding * 2 - 20).slice(0, 5);
    noteLayout = { lines, height: 10 + 21 + lines.length * 17 + 10 };
  }

  const linkLayout = mainLink ? measureLinkCard(measure, mainLink, parentWidth, Boolean(linkImage)) : null;
  const extras = [];
  if (tweet.possiblySensitive && !cells.length) extras.push({ type: 'sensitive', height: 17 });
  if (mediaHint) extras.push({ type: 'original', height: 17, text: mediaHint });
  if (linkLayout) extras.push({ type: 'link', height: linkLayout.height });
  if (articleLayout) extras.push({ type: 'article', height: articleLayout.height });
  if (pollLayout) extras.push({ type: 'poll', height: pollLayout.height });
  if (noteLayout) extras.push({ type: 'note', height: noteLayout.height });

  const parentHeight = chainData.length
    ? chainData.reduce((sum, card) => sum + card.height + 10, 0) + 14
    : 0;
  const quoteTop = padding + parentHeight;
  const mainHeaderTop = quoteTop + quoteHeight;
  const bodyHeight = originalBlockHeight(mainLines, lineMain, mainTransLines.length > 0);
  const transHeight = translationBlockHeight(mainTransLines, lineMain);
  const mainTop = mainHeaderTop + Math.max(avatarSize, qrSize) + 34;
  const textEnd = mainTop + bodyHeight + transHeight;
  const textBottom = (mainLines.length || mainTransLines.length) ? textEnd - lineMain : mainTop;
  const mediaTop = textBottom + 14;
  const bodyEnd = mediaH ? mediaTop + mediaH : textBottom;
  const extrasTop = bodyEnd + 14;
  const extrasHeight = extras.reduce((sum, block, index) => sum + block.height + (index ? 12 : 0), 0);
  const footerDividerY = extrasHeight ? extrasTop + extrasHeight + 14 : bodyEnd + 14;
  const statsHeight = 36;
  const height = footerDividerY + statsHeight + padding - 4;

  const canvas = document.createElement('canvas');
  canvas.width = width * scale;
  canvas.height = height * scale;
  const ctx = canvas.getContext('2d');
  ctx.scale(scale, scale);
  ctx.imageSmoothingEnabled = true;
  ctx.imageSmoothingQuality = 'high';
  ctx.fillStyle = COLORS.bg;
  ctx.fillRect(0, 0, width, height);

  ctx.textAlign = 'left';
  ctx.textBaseline = 'alphabetic';
  drawAvatar(ctx, avatar, tweet.author, padding, mainHeaderTop, avatarSize);
  const nameX = padding + avatarSize + 14;
  const nameY = mainHeaderTop + 24;
  ctx.font = '600 17px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.text;
  ctx.fillText(tweet.author?.name ?? '', nameX, nameY);
  let badgeX = nameX + ctx.measureText(tweet.author?.name ?? '').width + 6;
  if (tweet.author?.verified) {
    const badgeCy = nameY - 6;
    ctx.beginPath(); ctx.arc(badgeX + 8, badgeCy, 8, 0, Math.PI * 2); ctx.fillStyle = COLORS.accent; ctx.fill();
    ctx.beginPath(); ctx.moveTo(badgeX + 4.2, badgeCy + 0.4); ctx.lineTo(badgeX + 7.2, badgeCy + 3.4); ctx.lineTo(badgeX + 12.4, badgeCy - 3);
    ctx.strokeStyle = '#fff'; ctx.lineWidth = 1.7; ctx.lineCap = 'round'; ctx.lineJoin = 'round'; ctx.stroke();
  }
  ctx.font = '14px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  ctx.fillStyle = COLORS.meta;
  drawHandleText(ctx, `@${tweet.author?.screenName ?? ''}`, nameX, nameY + 20, 14);

  let qrModules = [];
  try {
    qrModules = qrMatrix(tweetShareUrl(tweet));
  } catch {
    qrModules = [];
  }
  const qrX = width - padding - qrSize;
  const qrY = mainHeaderTop;
  const qrQuiet = 2;
  const qrCell = qrSize / (qrModules.length + qrQuiet * 2);
  ctx.fillStyle = COLORS.bg;
  ctx.fillRect(qrX, qrY, qrSize, qrSize);
  ctx.fillStyle = '#fff';
  for (let row = 0; row < qrModules.length; row++) {
    for (let col = 0; col < qrModules.length; col++) {
      if (!qrModules[row][col]) continue;
      ctx.fillRect(qrX + (col + qrQuiet) * qrCell, qrY + (row + qrQuiet) * qrCell, Math.ceil(qrCell), Math.ceil(qrCell));
    }
  }

  let parentY = padding;
  for (const context of chainData) {
    roundRect(ctx, padding, parentY, parentWidth, context.height, 6);
    ctx.fillStyle = COLORS.bg;
    ctx.fill();
    ctx.strokeStyle = COLORS.border;
    ctx.lineWidth = 0.5;
    roundRect(ctx, padding + 0.25, parentY + 0.25, parentWidth - 0.5, context.height - 0.5, 6);
    ctx.stroke();
    const cx = padding + 12;
    let cy = parentY + 10;
    drawSubPostHeader(ctx, context.author, context.avatar, cx, cy, 30);
    ctx.font = fontLabel;
    ctx.fillStyle = COLORS.meta;
    ctx.textAlign = 'right';
    ctx.fillText(context.label, padding + parentWidth - 12, cy + 13);
    ctx.textAlign = 'left';
    cy += 50;
    ctx.font = fontSub;
    ctx.fillStyle = COLORS.text2;
    if (context.transLines.length) {
      cy = drawTranslationBlock(ctx, context.transLines, cx, cy, lineSub, context.partial, fontSub, COLORS.text2);
    }
    cy = drawOriginalBlock(ctx, context.lines, cx, cy, lineSub, context.transLines.length > 0, fontSub, COLORS.text2);
    if (context.mediaH) {
      cy += 8;
      drawMediaBox(ctx, context.mediaImage, context.mediaItem, cx, cy, parentInner, context.mediaH, context.sensitive, true);
      cy += context.mediaH;
    }
    if (context.link) {
      cy += 8;
      drawLinkCardPanel(ctx, context.link, context.linkImage, cx, cy, parentInner);
      cy += context.link.height;
    }
    const statY = cy + 8;
    let sx = cx;
    ctx.font = '500 11px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
    for (const [type, value] of [['heart', context.likes], ['retweet', context.retweets], ['reply', context.replies], ['views', context.views], ['bookmark', context.bookmarks]]) {
      const label = formatStat(value);
      drawXIcon(ctx, type, sx, statY, 12, COLORS.meta);
      ctx.fillStyle = COLORS.text2;
      ctx.fillText(label, sx + 17, statY + 10);
      sx += 17 + ctx.measureText(label).width + 14;
    }
    const pDate = formatDate(context.createdAt);
    if (pDate) {
      ctx.fillStyle = COLORS.meta;
      ctx.textAlign = 'right';
      ctx.fillText(pDate, padding + parentWidth - 12, statY + 10);
      ctx.textAlign = 'left';
    }
    parentY += context.height + 10;
  }

  if (quoteNodes.length) {
    let nodeY = quoteTop + 8;
    let previousBottom = null;
    for (const node of quoteNodes) {
      if (previousBottom !== null) {
        ctx.strokeStyle = COLORS.rail;
        ctx.lineWidth = 1.5;
        ctx.beginPath(); ctx.moveTo(padding + avatarSize / 2, previousBottom); ctx.lineTo(padding + avatarSize / 2, nodeY + 8); ctx.stroke();
      }
      drawAvatar(ctx, node.avatar, node.author, padding, nodeY, avatarSize);
      ctx.font = '600 14px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
      ctx.fillStyle = COLORS.text;
      ctx.fillText(node.author?.name ?? '', quoteTextX, nodeY + 10, quoteTextW);
      ctx.font = fontLabel;
      ctx.fillStyle = COLORS.meta;
      ctx.textAlign = 'right';
      ctx.fillText(node.label, width - padding, nodeY + 10);
      ctx.textAlign = 'left';
      if (node.author?.screenName) {
        ctx.font = '12px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
        ctx.fillStyle = COLORS.meta;
        drawHandleText(ctx, `@${node.author.screenName}`, quoteTextX, nodeY + 28, 12);
      }
      ctx.font = fontSub;
      ctx.fillStyle = COLORS.text2;
      let ny = nodeY + 46;
      if (node.transLines.length) {
        ny = drawTranslationBlock(ctx, node.transLines, quoteTextX, ny, lineSub, node.partial, fontSub, COLORS.text2);
      }
      ny = drawOriginalBlock(ctx, node.lines, quoteTextX, ny, lineSub, node.transLines.length > 0, fontSub, COLORS.text2);
      if (node.mediaH) {
        ny += 8;
        drawMediaBox(ctx, node.mediaImage, node.mediaItem, quoteTextX, ny, quoteTextW, node.mediaH, node.sensitive, false);
        ny += node.mediaH;
      }
      if (node.link) {
        ny += 8;
        drawLinkCardPanel(ctx, node.link, node.linkImage, quoteTextX, ny, quoteTextW);
      }
      previousBottom = nodeY + avatarSize;
      nodeY += node.height + 16;
    }
  }

  ctx.font = fontMain;
  ctx.fillStyle = COLORS.text;
  let textY = mainTop;
  if (mainTransLines.length) {
    ctx.font = fontMain;
    textY = drawTranslationBlock(ctx, mainTransLines, mainTextX, textY, lineMain, translationIsPartial(tweet), fontMain, COLORS.text);
  }
  textY = drawOriginalBlock(ctx, mainLines, mainTextX, textY, lineMain, mainTransLines.length > 0, fontMain, COLORS.text);

  if (photoRow && cells.length) {
    ctx.save();
    ctx.resetTransform();
    const y = Math.round(mediaTop * scale);
    const h = Math.round(mediaH * scale);
    for (const cell of cells) ctx.drawImage(cell.image, cell.x, y, cell.w, h);
    ctx.restore();
  } else {
    for (const cell of cells) {
      drawMediaBox(ctx, cell.image, cell.item, cell.x, mediaTop + cell.y, cell.w, cell.h, Boolean(tweet.possiblySensitive), true);
    }
  }

  let blockY = extrasTop;
  for (const [index, block] of extras.entries()) {
    if (index) blockY += 12;
    if (block.type === 'sensitive') {
      ctx.font = fontLabel;
      ctx.fillStyle = COLORS.warn;
      ctx.fillText('此帖被标记为敏感内容', padding, blockY + 11);
    } else if (block.type === 'original') {
      ctx.font = fontLabel;
      ctx.fillStyle = COLORS.meta;
      ctx.fillText(block.text, padding, blockY + 11);
    } else if (block.type === 'link') {
      drawLinkCardPanel(ctx, linkLayout, linkImage, padding, blockY, parentWidth);
    } else if (block.type === 'article') {
      drawArticlePanel(ctx, articleLayout, padding, blockY, parentWidth);
    } else if (block.type === 'poll') {
      drawPollPanel(ctx, pollLayout, padding, blockY, parentWidth);
    } else if (block.type === 'note') {
      drawNotePanel(ctx, noteLayout, padding, blockY, parentWidth);
    }
    blockY += block.height;
  }

  ctx.strokeStyle = COLORS.border;
  ctx.lineWidth = 0.5;
  ctx.beginPath(); ctx.moveTo(padding, footerDividerY); ctx.lineTo(width - padding, footerDividerY); ctx.stroke();

  const baseline = footerDividerY + 23;
  const statsData = [['heart', tweet.likes], ['retweet', tweet.retweets], ['reply', tweet.replies], ['views', tweet.views ?? 0], ['bookmark', tweet.bookmarks]];
  const iconSize = 16;
  ctx.font = '500 14px "Apple Color Emoji", "Segoe UI Emoji", "Noto Color Emoji", "Twemoji Mozilla", -apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif';
  const labels = statsData.map(([type, value]) => [type, formatStat(value), ctx.measureText(formatStat(value)).width]);
  const dateText = formatDate(tweet.createdAt);
  const dateWidth = dateText ? ctx.measureText(dateText).width : 0;
  const naturalWidth = labels.reduce((sum, entry) => sum + iconSize + 6 + entry[2], 0)
    + (dateText ? 12 + dateWidth : 0);
  const spacing = naturalWidth + 20 * (labels.length - 1) > width - padding * 2 ? 12 : 20;
  let sx = padding;
  for (const [type, label, labelWidth] of labels) {
    const iconBottom = X_ICON_BOTTOM[type] ?? 24;
    const size = type === 'retweet' ? iconSize * 1.15 : iconSize;
    let iconY = baseline - iconBottom * size / 24;
    if (type === 'reply') iconY += 1.5;
    drawXIcon(ctx, type, sx, iconY, size, COLORS.meta);
    ctx.fillStyle = COLORS.text2;
    ctx.fillText(label, sx + iconSize + 6, baseline);
    sx += iconSize + 6 + labelWidth + spacing;
  }
  if (dateText) {
    ctx.fillStyle = COLORS.meta;
    ctx.textAlign = 'right';
    ctx.fillText(dateText, width - padding, baseline);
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

function currentViewState() {
  const params = new URLSearchParams(location.search);
  const flags = (params.get('flags') ?? '').toLowerCase();
  const truthy = (value) => ['1', 'true', 'yes', 'on'].includes(String(value ?? '').trim().toLowerCase());
  return {
    noFather: truthy(params.get('noFather')) || truthy(params.get('f')) || flags.includes('f'),
    noSon: truthy(params.get('noSon')) || truthy(params.get('s')) || flags.includes('s'),
    translationOnly: truthy(params.get('translationOnly')) || truthy(params.get('t')) || flags.includes('t'),
    refresh: truthy(params.get('refresh')) || flags.includes('r'),
  };
}

/** 页面参数 -f / -s / -T：不取父帖 / 不取引用（子帖）/ 仅译文，与机器人命令一致。 */
function viewParams() {
  const state = currentViewState();
  const out = new URLSearchParams();
  if (state.noFather) out.set('noFather', '1');
  if (state.noSon) out.set('noSon', '1');
  if (state.translationOnly) out.set('translationOnly', '1');
  if (state.refresh) out.set('refresh', '1');
  const text = out.toString();
  return text ? `&${text}` : '';
}

function loadTweet() {
  const path = location.pathname;
  const view = viewParams();
  return fetch(`/api/tweet?quick=1&url=${encodeURIComponent(path)}${view}`).then(async (response) => {
    const data = await response.json();
    if (!response.ok) throw new Error(data?.error?.message ?? `HTTP ${response.status}`);
    data.traceId = response.headers.get('x-trace-id') || data.traceId || '';
    return data;
  });
}

function fetchFull(path) {
  return fetch(`/api/tweet?url=${encodeURIComponent(path)}${viewParams()}`).then(async (response) => {
    const data = await response.json();
    if (!response.ok) throw new Error(data?.error?.message ?? `HTTP ${response.status}`);
    data.traceId = response.headers.get('x-trace-id') || data.traceId || '';
    return data;
  });
}

// ---- 导出预览 ----
function showExportPreview(tweet, previewBlob, { onConfirm, onError }) {
  const url = URL.createObjectURL(previewBlob);
  let done = false;
  const cleanup = () => {
    document.removeEventListener('keydown', onKey);
    URL.revokeObjectURL(url);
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
  if (!photos?.length) return;
  let index = Math.max(0, Math.min(startIndex, photos.length - 1));
  const counter = h('span', { class: 'viewer-counter' });
  const image = h('img', { class: 'viewer-image', alt: '帖子图片' });
  const prevBtn = h('button', { class: 'viewer-nav viewer-prev', type: 'button', 'aria-label': '上一张', onClick: () => go(-1) }, '‹');
  const nextBtn = h('button', { class: 'viewer-nav viewer-next', type: 'button', 'aria-label': '下一张', onClick: () => go(1) }, '›');
  const saveBtn = h('button', { class: 'btn btn-primary', type: 'button' }, '保存 / 分享');

  const show = (next) => {
    index = (next + photos.length) % photos.length;
    counter.textContent = `${index + 1} / ${photos.length}`;
    const photo = photos[index];
    image.src = proxy(mediaImageUrl(photo));
    image.alt = photo?.alt || `帖子图片 ${index + 1}`;
  };
  const go = (step) => show(index + step);
  const save = async () => {
    const photo = photos[index];
    try {
      const response = await fetch(proxy(mediaImageUrl(photo)));
      const blob = await response.blob();
      const filename = imageFilename(tweet).replace(/\.png$/, '') + `-${index + 1}.jpg`;
      const file = new File([blob], filename, { type: blob.type || 'image/jpeg' });
      if (navigator.canShare && navigator.canShare({ files: [file] })) {
        await navigator.share({ files: [file] });
        return;
      }
      const link = h('a', { href: URL.createObjectURL(blob), download: filename });
      link.click();
      setTimeout(() => URL.revokeObjectURL(link.href), 1000);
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
  const overlay = h('div', {
    class: 'viewer-overlay',
    role: 'dialog',
    'aria-modal': 'true',
    'aria-label': '图片查看器',
    onClick: (e) => { if (e.target === overlay) close(); },
  },
    h('div', { class: 'viewer-bar' }, counter, h('button', { class: 'viewer-close', type: 'button', 'aria-label': '关闭查看器', onClick: close }, '×')),
    h('div', { class: 'viewer-stage' }, photos.length > 1 ? prevBtn : null, image, photos.length > 1 ? nextBtn : null),
    h('div', { class: 'viewer-actions' }, saveBtn),
  );
  document.body.append(overlay);
  document.body.style.overflow = 'hidden';
  document.addEventListener('keydown', onKey);
  show(index);
}

/** 服务端代理直出；视频上覆盖真实播放按钮，点击后直接播放。 */
function renderVideoMedia(media, className = '', sensitive = false) {
  const video = h('video', {
    class: className,
    controls: '',
    playsinline: '',
    preload: 'metadata',
    loop: media.type === 'gif',
    tabindex: '0',
    'data-media-type': media.type,
    poster: media.thumb ? proxy(mediaImageUrl(media)) : undefined,
    src: videoProxy(media.videoUrl || media.url),
  });
  const play = h('button', {
    class: 'video-play',
    type: 'button',
    'aria-label': media.type === 'gif' ? '播放 GIF' : '播放视频',
    onClick: (event) => {
      event.preventDefault();
      event.stopPropagation();
      video.play().catch(() => {});
    },
  }, h('span', { class: 'video-play-icon', 'aria-hidden': 'true' }, '▶'));
  const shell = h('div', { class: 'video-shell' }, video, play);
  if (sensitive) shell.classList.add('is-sensitive');
  shell.append(...mediaChips(media, sensitive));
  video.addEventListener('play', () => {
    const wasFocused = document.activeElement === play;
    shell.classList.add('playing');
    play.setAttribute('tabindex', '-1');
    play.setAttribute('aria-hidden', 'true');
    if (wasFocused) video.focus();
  });
  video.addEventListener('pause', () => {
    shell.classList.remove('playing');
    play.removeAttribute('tabindex');
    play.setAttribute('aria-hidden', 'false');
  });
  return shell;
}

// ---- 帖子渲染 ----
function renderPoll(poll) {
  if (!poll?.options?.length) return null;
  const total = Number(poll.totalVotes) || 0;
  const status = pollStatusLabel(poll.status);
  return h('section', { class: 'poll' },
    h('div', { class: 'poll-head' },
      h('span', { class: 'poll-title' }, `投票 · 共 ${formatCount(total)} 票${status ? ` · ${status}` : ''}`)),
    ...poll.options.map((option) => {
      const pct = Math.max(0, Math.min(100, Number(option.percentage) || 0));
      return h('div', { class: 'poll-option' },
        h('div', { class: 'poll-row' },
          h('span', { class: 'poll-label' }, option.label ?? ''),
          h('span', { class: 'poll-pct' }, `${Math.round(pct)}%`)),
        h('div', { class: 'poll-bar' }, h('span', { style: { width: `${pct}%` } })),
        option.votes ? h('div', { class: 'poll-votes muted small' }, `${formatCount(option.votes)} 票`) : null);
    }));
}

function renderCommunityNote(note) {
  if (!note?.text) return null;
  return h('aside', { class: 'community-note' },
    h('div', { class: 'note-title' }, '社区笔记'),
    h('div', { class: 'note-text' }, note.text));
}

// ---- 帖子渲染 ----
function viewToolbar() {
  const state = currentViewState();
  const toggles = [
    ['noFather', 'f', '无上文', '不显示父帖（-F）', 'F'],
    ['noSon', 's', '无引用', '不显示引用子帖（-S）', 'S'],
    ['translationOnly', 't', '仅译文', '只显示译文，方便存档（-T）', 'T'],
  ];
  const toggle = (key, alias) => {
    const next = new URLSearchParams(location.search);
    const active = currentViewState()[key];
    next.delete(key);
    next.delete(alias);
    const flags = (next.get('flags') ?? '').toLowerCase().split('').filter((ch) => ch !== alias).join('');
    if (flags) next.set('flags', flags); else next.delete('flags');
    if (!active) next.set(key, '1');
    const query = next.toString();
    location.href = location.pathname + (query ? `?${query}` : '');
  };
  const chips = toggles.map(([key, alias, label, title, flag]) => h('button', {
    type: 'button',
    class: `view-chip${state[key] ? ' is-active' : ''}`,
    title,
    'aria-pressed': state[key] ? 'true' : 'false',
    onClick: () => toggle(key, alias),
  }, label, h('span', { class: 'view-key' }, `-${flag}`)));
  chips.push(h('button', {
    type: 'button',
    class: 'view-chip view-chip--photo',
    title: '导出图片卡片，便于直接存档（-P）',
    onClick: () => document.querySelector('.js-export')?.click(),
  }, '图片存档', h('span', { class: 'view-key' }, '-P')));
  chips.push(h('button', {
    type: 'button',
    class: 'view-chip view-chip--refresh',
    title: '跳过缓存，重新解析这条帖子（-R）',
    onClick: () => {
      const next = new URLSearchParams(location.search);
      next.set('refresh', '1');
      location.href = location.pathname + '?' + next.toString();
    },
  }, '重新解析', h('span', { class: 'view-key' }, '-R')));
  return h('div', { class: 'view-bar', role: 'group', 'aria-label': '视图选项' }, ...chips);
}

async function openExportPreview(tweet) {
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
}

function renderTweet(tweet) {
  const linkCard = tweet.linkCard?.url ? tweet.linkCard : null;
  const text = stripLinkCardUrl(decodeEntities(tweet.text), linkCard);
  const translation = tweet.translation
    ? stripLinkCardUrl(decodeEntities(tweet.translation), linkCard)
    : '';
  const author = tweet.author ?? {};
  const sensitive = Boolean(tweet.possiblySensitive);
  const mediaList = tweet.media ?? [];
  const gallery = mediaList.filter((item) => {
    const kind = canvasMediaKind(item);
    if (kind !== 'photo' && item.videoUrl) return false;
    return Boolean(mediaImageUrl(item));
  });
  state.photos = gallery;

  const mediaNodes = [];
  const renderedMedia = [];
  for (const media of mediaList) {
    const kind = canvasMediaKind(media);
    if (kind !== 'photo' && media.videoUrl) {
      renderedMedia.push(media);
      mediaNodes.push(h('div', { class: `video-item${kind === 'gif' ? ' video-item--gif' : ''}`, 'data-media-kind': kind },
        renderVideoMedia(media, '', sensitive),
        h('a', {
          class: 'video-download',
          href: `/api/video?u=${encodeURIComponent(media.downloadUrl || media.videoUrl || media.url)}&download=1&name=${encodeURIComponent(videoFilename(tweet))}`,
          download: videoFilename(tweet),
          'aria-label': '下载视频',
        }, '下载视频'),
      ));
      continue;
    }
    const imageUrl = mediaImageUrl(media);
    if (!imageUrl) continue;
    renderedMedia.push(media);
    const index = gallery.indexOf(media);
    mediaNodes.push(h('button', {
      class: `media-item${sensitive ? ' is-sensitive' : ''}`,
      type: 'button',
      'aria-label': `查看图片 ${index + 1}/${gallery.length}`,
      onClick: () => showViewer(gallery, index, tweet),
    },
      h('img', { src: proxy(imageUrl), alt: media.alt || '', loading: 'lazy' }),
      ...mediaChips(media, sensitive)));
  }
  const mediaBlock = renderMediaBlock(renderedMedia, mediaNodes, 'media-main');

  const stats = statsFooter(tweet);
  const chain = renderParentChain(tweet.parent);
  const trace = tweet.traceId ? h('div', { class: 'card-trace', title: '解析日志编号' }, `#${tweet.traceId}`) : null;
  const quote = renderQuoteCard(tweet.quote);
  const quoteOmitted = tweet.quoteOmitted > 0 && tweet.quote
    ? h('p', { class: 'quote-omitted-note muted small' }, `另有 ${tweet.quoteOmitted} 层引用未显示`)
    : null;
  const handle = authorHandle(author);
  const shareUrl = tweetShareUrl(tweet);
  const exportBtn = h('button', {
    class: 'btn btn-primary fab js-export',
    type: 'button',
    title: '导出成图片（-P）',
    'aria-label': '导出图片',
    onClick: () => openExportPreview(tweet),
  }, downloadIcon(), h('span', { class: 'action-label' }, '导出图片'));
  const originalLink = h('a', {
    class: 'btn btn-ghost fab',
    href: shareUrl,
    target: '_blank',
    rel: 'noreferrer noopener',
    title: '查看原帖',
    'aria-label': '查看原帖',
  }, linkIcon(), h('span', { class: 'action-label' }, '查看原帖'));
  const copyBtn = h('button', {
    class: 'btn btn-ghost fab js-copy',
    type: 'button',
    title: '复制原帖链接',
    'aria-label': '复制原帖链接',
    onClick: () => copyTweetLink(shareUrl, copyBtn),
  }, copyIcon(), h('span', { class: 'action-label' }, '复制链接'));

  return h('div', { class: 'thread-wrap' },
    viewToolbar(),
    h('div', { class: 'content-grid' },
      h('div', { class: 'main-col' },
        chain.length ? h('div', { class: 'thread' }, ...chain) : null,
        h('article', { class: 'card card-main' },
          h('header', { class: 'head' },
            author.avatar ? h('img', { class: 'avatar', src: proxy(author.avatar), alt: authorDisplayName(author) })
              : h('div', { class: 'avatar avatar-fallback' }, authorInitial(author)),
            h('div', { class: 'author' },
              h('div', { class: 'name' }, authorDisplayName(author), author.verified ? h('span', { class: 'verified', title: '已认证' }, '✔') : null),
              handle ? h('div', { class: 'handle muted' }, handle) : null,
            ),
          ),
          tweet.translationPending ? h('div', { class: 'pending muted small', role: 'status' }, '译文补全中…') : null,
          translationBlock(translation, translationIsPartial(tweet)),
          originalBlock(text, Boolean(translation)),
          mediaBlock,
          renderLinkCard(linkCard),
          renderArticle(tweet.article),
          renderPoll(tweet.poll),
          renderCommunityNote(tweet.communityNote),
          tweet.possiblySensitive && !mediaNodes.length ? h('p', { class: 'sensitive-note' }, '此帖被标记为敏感内容') : null,
          quote,
          quoteOmitted,
          stats,
        ),
        trace,
      ),
      h('aside', { class: 'side-rail', 'aria-label': '原帖信息与操作' },
        renderQrCard(tweet),
        h('div', { class: 'side-actions' }, exportBtn, originalLink, copyBtn),
      ),
    ),
  );
}
let cardRevision = 0;
let cardUpload = Promise.resolve();
// If full enrichment is still running, publish the quick card after this
// fallback delay so slow translations do not leave the OG card empty forever.
const cardPublishFallbackDelay = 10_000;

/** 生成导出图并缓存到服务端，供 OG/聊天预览卡片直接使用；文本内容不变。 */
async function publishCard(tweet) {
  const revision = ++cardRevision;
  try {
    const payload = await renderImage(tweet, { mime: 'image/jpeg', quality: 0.94, scale: 3 });
    if (!payload || payload.size > 8 * 1024 * 1024) return;
    const bitmap = await createImageBitmap(payload);
    if (revision !== cardRevision) return;
    // Serialize uploads so an older partial card can never land after a newer
    // full card, even when two uploads overlap.
    const upload = cardUpload.catch(() => {}).then(async () => {
      if (revision !== cardRevision) return;
      // Upload under the page's view so a "-f" export cannot replace the full card.
      const response = await fetch(`/api/card/${tweet.id}?w=${bitmap.width}&h=${bitmap.height}${viewParams()}`, {
        method: 'POST',
        headers: { 'content-type': payload.type },
        body: payload,
      });
      if (revision === cardRevision) window.__cardPublished = response.ok;
    });
    cardUpload = upload;
    await upload;
  } catch {
    if (revision === cardRevision) window.__cardPublished = false;
  }
}

async function boot() {
  const path = location.pathname;
  const container = document.getElementById('view');
  container.append(h('div', { class: 'loading muted' }, '正在解析…'));
  let tweet;
  try {
    tweet = await loadTweet();
    const current = new URL(location.href);
    if (current.searchParams.has('refresh')) {
      current.searchParams.delete('refresh');
      history.replaceState(null, '', current);
    }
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
  if (tweet.translationPending) {
    let fallbackPublished = false;
    const publishPartial = () => {
      if (fallbackPublished || !container.isConnected) return;
      fallbackPublished = true;
      publishCard(tweet);
    };
    const fallbackTimer = setTimeout(publishPartial, cardPublishFallbackDelay);
    fetchFull(path)
      .then((full) => {
        clearTimeout(fallbackTimer);
        if (!container.isConnected) return;
        window.tweet = full;
        container.replaceChildren(renderTweet(full));
        publishCard(full);
      })
      .catch(() => {
        clearTimeout(fallbackTimer);
        publishPartial();
      });
  } else {
    publishCard(tweet);
  }
}

boot();
