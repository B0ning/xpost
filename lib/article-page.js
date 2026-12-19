// 自有文章页：暗色、大图 OG、完整正文/媒体/引用/长文/导出图。
import { imgProxy, vidProxy } from './media-urls.js';

const DEFAULT_BASE = 'https://fixx.cc.cd';
const X_HOSTS = new Set(['x.com', 'www.x.com', 'mobile.x.com', 'twitter.com', 'www.twitter.com']);

function escapeHtml(value) {
  return String(value ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;');
}

function baseRoot(base) {
  return String(base ?? '').trim().replace(/\/+$/, '') || DEFAULT_BASE;
}

function absoluteUrl(root, path) {
  const value = String(path ?? '');
  if (!value) return '';
  if (/^https?:\/\//i.test(value)) return value;
  return `${root}${value.startsWith('/') ? '' : '/'}${value}`;
}

function richText(value) {
  const text = String(value ?? '');
  let output = '';
  let last = 0;
  for (const match of text.matchAll(/https?:\/\/[^\s<>"']+/g)) {
    const start = match.index ?? 0;
    const href = match[0];
    output += escapeHtml(text.slice(last, start));
    output += `<a href="${escapeHtml(href)}" target="_blank" rel="noreferrer noopener">${escapeHtml(href)}</a>`;
    last = start + href.length;
  }
  output += escapeHtml(text.slice(last));
  return output.replaceAll('\n', '<br>');
}

function sourceUrl(tweet) {
  const candidates = [tweet?.url, tweet?.link].filter(Boolean);
  for (const candidate of candidates) {
    try {
      const parsed = new URL(String(candidate));
      if (X_HOSTS.has(parsed.hostname.toLowerCase())) {
        return `https://x.com${parsed.pathname}${parsed.search}${parsed.hash}`;
      }
    } catch { /* 非 X 链接继续尝试下一个 */ }
  }
  const id = String(tweet?.id ?? '');
  if (!id) return '';
  const handle = String(tweet?.author?.screenName || 'i');
  return `https://x.com/${encodeURIComponent(handle)}/status/${encodeURIComponent(id)}`;
}

function imageSource(item) {
  if (!item) return '';
  if (item.type === 'photo') return String(item.url || item.thumb || '');
  return String(item.thumb || item.url || '');
}

function formatStat(value) {
  const n = Number(value ?? 0);
  if (!Number.isFinite(n)) return '0';
  if (Math.abs(n) >= 10_000) return `${(n / 10_000).toFixed(1).replace(/\.0$/, '')}万`;
  return String(n);
}

function publishedAt(value) {
  if (!value) return '';
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? '' : date.toISOString();
}

function dateLabel(iso) {
  if (!iso) return '';
  try {
    return new Intl.DateTimeFormat('zh-CN', {
      timeZone: 'Asia/Shanghai',
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      hour12: false,
    }).format(new Date(iso));
  } catch {
    return iso;
  }
}

function renderMedia(media, root) {
  return (media ?? []).map((item) => {
    if (!item) return '';
    if (item.type === 'video' || item.type === 'gif') {
      const direct = String(item.videoUrl || '').trim();
      const poster = item.thumb ? absoluteUrl(root, imgProxy(item.thumb)) : '';
      if (/^https?:\/\//i.test(direct)) {
        const src = escapeHtml(absoluteUrl(root, vidProxy(direct)));
        const posterAttr = poster ? ` poster="${escapeHtml(poster)}"` : '';
        return `<figure class="video-item"><video controls preload="metadata" playsinline${posterAttr}><source src="${src}" type="video/mp4"></video></figure>`;
      }
      if (poster) {
        return `<figure><img src="${escapeHtml(poster)}" alt="${escapeHtml(item.alt || '')}" loading="lazy"></figure>`;
      }
      return '<p class="muted">[视频] 请在 X 查看原帖。</p>';
    }
    const raw = item.url || item.thumb || '';
    if (!raw) return '';
    return `<figure class="media-item"><img src="${escapeHtml(absoluteUrl(root, imgProxy(raw)))}" alt="${escapeHtml(item.alt || '')}" loading="lazy"></figure>`;
  }).join('\n');
}

function articleBlocks(article) {
  const blocks = Array.isArray(article?.body) ? article.body : [];
  const rendered = blocks.map((block) => {
    const text = String(block?.text ?? '').trim();
    if (!text) return '';
    if (block.type === 'heading') return `<h3>${richText(text)}</h3>`;
    if (block.type === 'quote') return `<blockquote class="article-quote">${richText(text)}</blockquote>`;
    if (block.type === 'list') return `<p class="article-list">• ${richText(text)}</p>`;
    return `<p>${richText(text)}</p>`;
  }).filter(Boolean);
  if (!rendered.length && article?.previewText) {
    rendered.push(`<p>${richText(article.previewText)}</p>`);
  }
  return rendered.join('\n');
}

function renderArticle(article, root) {
  if (!article?.title) return '';
  const source = article.url
    ? `<a class="article-source" href="${escapeHtml(article.url)}" target="_blank" rel="noreferrer noopener">在 X 阅读全文 ↗</a>`
    : '';
  return `<section class="article-reader">
<div class="article-kicker">长文章</div>
<h2 class="article-heading">${escapeHtml(article.title)}</h2>
${source}
<div class="article-body">${articleBlocks(article)}</div>
</section>`;
}

function renderPoll(poll) {
  const options = Array.isArray(poll?.options) ? poll.options : [];
  if (!options.length) return '';
  const rows = options.map((option) => {
    const percentage = Math.max(0, Math.min(100, Number(option.percentage) || 0));
    return `<div class="poll-option">
<div class="poll-row"><span>${escapeHtml(option.label)}</span><span class="muted">${formatStat(option.votes)} · ${percentage}%</span></div>
<div class="poll-bar"><span style="width: ${percentage}%"></span></div>
</div>`;
  }).join('\n');
  return `<section class="poll">${rows}
<div class="muted small poll-foot">${formatStat(poll.totalVotes)} 人参与</div>
</section>`;
}

function renderCommunityNote(note) {
  const text = String(note?.text ?? '').trim();
  if (!text) return '';
  return `<section class="community-note">
<div class="note-title">社区补充说明</div>
<div class="note-text">${richText(text)}</div>
</section>`;
}

function renderQuote(quote, root) {
  if (!quote?.id) return '';
  const author = quote.author ?? {};
  const name = escapeHtml(author.name || author.screenName || '帖子');
  const handle = author.screenName ? `<div class="quote-id">(@${escapeHtml(author.screenName)})</div>` : '';
  const text = String(quote.text ?? '').trim();
  const translation = String(quote.translation ?? '').trim();
  const translated = translation && translation !== text
    ? `<p class="translation-text">译文：${richText(translation)}</p>`
    : '';
  return `<section class="iv-text iv-quote">
<h2>引用</h2>
<h3>${name}</h3>
${handle}
${text ? `<p>${richText(text)}</p>` : ''}
${translated}
${renderMedia(quote.media, root)}
${renderArticle(quote.article, root)}
</section>`;
}

function renderHeader(tweet, root, published) {
  const author = tweet.author ?? {};
  const name = author.name || author.screenName || '推特帖子';
  const avatar = author.avatar
    ? `<img class="avatar" src="${escapeHtml(absoluteUrl(root, imgProxy(author.avatar)))}" alt="${escapeHtml(name)}">`
    : `<div class="avatar avatar-fallback">${escapeHtml(String(name).slice(0, 1) || '?')}</div>`;
  const date = published
    ? `<div class="date muted"><time datetime="${escapeHtml(published)}">${escapeHtml(dateLabel(published))}</time></div>`
    : '';
  return `<header class="head">
${avatar}
<div class="author">
<div class="name">${escapeHtml(name)}${author.verified ? '<span class="verified">✔</span>' : ''}</div>
<div class="handle muted">@${escapeHtml(author.screenName || '')}</div>
${date}
</div>
</header>`;
}

function renderBody(tweet, root) {
  const text = String(tweet.text ?? '').trim();
  const translation = String(tweet.translation ?? '').trim();
  const sections = [];
  if (text) sections.push(`<section class="iv-text"><p class="text">${richText(text)}</p></section>`);
  if (translation && translation !== text) {
    sections.push(`<section class="iv-text translation">
<div class="translation-label">翻译</div>
<div class="translation-text">${richText(translation)}</div>
</section>`);
  }
  return sections.join('\n');
}

function renderStats(tweet, published) {
  const items = [
    `${formatStat(tweet.likes)} 赞`,
    `${formatStat(tweet.retweets)} 转发`,
    `${formatStat(tweet.replies)} 回复`,
  ];
  if (tweet.views != null) items.push(`${formatStat(tweet.views)} 浏览`);
  if (tweet.bookmarks != null) items.push(`${formatStat(tweet.bookmarks)} 收藏`);
  const date = published ? `<span class="stat stat-date muted">${escapeHtml(dateLabel(published))}</span>` : '';
  return `<footer class="stats">${items.map((item) => `<span class="stat">${item}</span>`).join('')}${date}</footer>`;
}

/**
 * 渲染 Telegram 最终链接指向的自有文章页。
 * @param {{ tweet: object, card?: object|null, base?: string }} options
 */
export function renderArticlePage({ tweet, card = null, base = DEFAULT_BASE } = {}) {
  const root = baseRoot(base);
  const post = tweet ?? {};
  const author = post.author ?? {};
  const id = String(post.id ?? '');
  const article = post.article?.title ? post.article : null;
  const media = Array.isArray(post.media) ? post.media : [];
  const firstImage = media.find((item) => imageSource(item));
  const published = publishedAt(post.createdAt);
  const title = [author.name || author.screenName || '推特帖子', author.screenName ? `(@${author.screenName})` : '']
    .filter(Boolean)
    .join(' ');
  const canonical = id ? `${root}/p/${encodeURIComponent(id)}` : `${root}/p/`;
  const href = sourceUrl(post);
  const bodyText = String(post.translation || post.text || '').replace(/\s+/g, ' ').trim();
  const description = (bodyText || article?.title || `${formatStat(post.likes)} 赞 · ${formatStat(post.retweets)} 转发 · ${formatStat(post.replies)} 回复`).slice(0, 300);
  const imageAbs = firstImage
    ? absoluteUrl(root, imgProxy(imageSource(firstImage)))
    : id
      ? `${root}/api/card/${encodeURIComponent(id)}`
      : '';
  const width = firstImage ? Number(firstImage.width) || 0 : Number(card?.width) || 0;
  const height = firstImage ? Number(firstImage.height) || 0 : Number(card?.height) || 0;
  const imageAlt = (bodyText || title).slice(0, 120);
  const exportImage = card && id ? `${root}/api/card/${encodeURIComponent(id)}` : '';
  const publishedMeta = published
    ? `<meta property="article:published_time" content="${escapeHtml(published)}">`
    : '';
  const authorMeta = author.screenName
    ? `<meta property="article:author" content="@${escapeHtml(author.screenName)}">`
    : '';
  const imageMeta = imageAbs
    ? `<meta property="og:image" content="${escapeHtml(imageAbs)}">
<meta property="og:image:alt" content="${escapeHtml(imageAlt)}">
${width ? `<meta property="og:image:width" content="${width}">` : ''}
${height ? `<meta property="og:image:height" content="${height}">` : ''}
<meta name="twitter:image" content="${escapeHtml(imageAbs)}">
<meta name="twitter:image:alt" content="${escapeHtml(imageAlt)}">`
    : '';
  const parent = post.parent && post.replyingTo
    ? `<p class="muted small">回复 ${escapeHtml(post.parent.author?.screenName ? `@${post.parent.author.screenName}` : (post.replyingTo.displayName || '原帖'))}</p>`
    : '';
  const exportFigure = exportImage
    ? `<figure class="export-figure"><img src="${escapeHtml(exportImage)}" alt="帖子导出图" loading="lazy"></figure>`
    : '';

  return `<!doctype html>
<html lang="zh-CN" data-theme="dark" style="color-scheme: only dark; background: #0a0a0a; color: #e7e9ea">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>${escapeHtml(title)}</title>
<meta property="og:site_name" content="XPost">
<meta property="og:type" content="article">
<meta property="og:title" content="${escapeHtml(title)}">
<meta property="og:description" content="${escapeHtml(description)}">
<meta property="og:url" content="${escapeHtml(canonical)}">
<link rel="canonical" href="${escapeHtml(canonical)}">
<meta property="og:locale" content="zh_CN">
<meta name="theme-color" content="#0a0a0a">
<meta name="color-scheme" content="dark">
<link rel="stylesheet" href="/style.css?v=__BUILD__">
${publishedMeta}
${authorMeta}
${imageMeta}
<meta name="twitter:card" content="summary_large_image">
<meta name="twitter:title" content="${escapeHtml(title)}">
<meta name="twitter:description" content="${escapeHtml(description)}">
${author.screenName ? `<meta name="twitter:creator" content="@${escapeHtml(author.screenName)}">` : ''}
</head>
<body class="page iv-shell article-shell">
<article class="iv-body card article-full-page" data-iv-title="${escapeHtml(title)}" data-iv-author="${author.screenName ? `@${escapeHtml(author.screenName)}` : ''}" data-iv-published="${escapeHtml(published)}">
<p class="muted small article-source-line">source: ${href ? `<a href="${escapeHtml(href)}" target="_blank" rel="noreferrer noopener">${escapeHtml(href)}</a>` : '（原帖链接不可用）'}</p>
${parent}
${renderHeader(post, root, published)}
${renderBody(post, root)}
${renderMedia(media, root)}
${renderQuote(post.quote, root)}
${renderArticle(article, root)}
${renderPoll(post.poll)}
${renderCommunityNote(post.communityNote)}
${renderStats(post, published)}
${exportFigure}
</article>
</body>
</html>`;
}