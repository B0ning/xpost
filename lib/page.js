// OG/InstantView 页面构建：机器人读取的 HTML（含完整 Twitter Card 与 iv-body 标记）。
import { imgProxy, vidProxy } from './media-urls.js';

function escapeHtml(value) {
  return String(value ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;');
}

function absoluteUrl(base, path) {
  return new URL(path, base).href;
}

function pageBase(req) {
  const host = req.headers.host ?? '';
  const proto = String(req.headers['x-forwarded-proto'] ?? '').split(',')[0].trim()
    || (host.startsWith('localhost') || host.startsWith('127.0.0.1') ? 'http' : 'https');
  return `${proto}://${host}`;
}

export function renderTweetPage(req, tweet, card = null) {
  const base = pageBase(req);
  const author = tweet.author ?? {};
  const authorName = author.name || author.screenName || '推特帖子';
  const authorId = author.screenName ? `(@${author.screenName})` : '';
  const title = [authorName, authorId].filter(Boolean).join(' ');
  const media = tweet.media ?? [];
  const photoCount = media.filter((item) => item.type === 'photo').length;
  const videoCount = media.filter((item) => item.type === 'video' || item.type === 'gif').length;
  const badges = [];
  if (photoCount > 1) badges.push(`多图 x${photoCount}`);
  if (videoCount > 1) badges.push(`多视频 x${videoCount}`);
  if (photoCount === 1 && videoCount === 0) badges.push('图片');
  if (videoCount === 1 && photoCount === 0) badges.push('视频');
  const mediaPrefix = badges.length ? `[${badges.join(' · ')}] ` : '';
  const bodyFull = String(tweet.translation || (tweet.text ?? '')).trim();
  const bodyDisplay = bodyFull || (media.length ? (media.some((item) => item.type === 'photo') ? '图片帖' : '视频帖') : '');
  const descriptionBody = `${mediaPrefix}${bodyFull}`.trim() || bodyDisplay;
  const article = tweet.article?.title ? tweet.article : null;
  const quoteAuthor = tweet.quote?.author ?? {};
  const quoteName = quoteAuthor.name || quoteAuthor.screenName || '帖子';
  const quoteId = quoteAuthor.screenName ? `(@${quoteAuthor.screenName})` : '';
  const quoteBody = String(tweet.quote?.translation || tweet.quote?.text || '').trim();
  const descriptionLines = [];
  if (descriptionBody) descriptionLines.push(descriptionBody);
  if (article) {
    descriptionLines.push(`📄 ${article.title}`);
    const excerpt = String(article.previewText || '').replace(/\s+/g, ' ').trim();
    if (excerpt) descriptionLines.push(excerpt.slice(0, 120));
  }
  if (tweet.parent && tweet.replyingTo) {
    const parentAuthor = tweet.parent.author?.screenName ? `@${tweet.parent.author.screenName}` : (tweet.replyingTo.displayName || '原帖');
    const parentBody = (tweet.parent.translation || tweet.parent.text || '').replace(/\s+/g, ' ').trim();
    descriptionLines.push(parentBody ? `回复 ${parentAuthor}：${parentBody.slice(0, 100)}` : `回复 ${parentAuthor}`);
  }
  if (tweet.quote?.id) {
    const quoteHeader = [quoteName, quoteId].filter(Boolean).join(' ');
    descriptionLines.push(`➥  ${quoteHeader}`, quoteBody || '（媒体引用）');
  }
  const statText = `${formatStat(tweet.likes)} 赞 · ${formatStat(tweet.retweets)} 转发 · ${formatStat(tweet.replies)} 回复`;
  const photo = media.find((item) => item.type === 'photo');
  const video = media.find((item) => (item.type === 'video' || item.type === 'gif') && item.thumb);
  const cardImage = card ? absoluteUrl(base, `/api/card/${tweet.id}?v=${card.at}`) : '';
  const postImage = photo?.url ?? video?.thumb ?? '';
  const imageAbs = postImage
    ? absoluteUrl(base, imgProxy(postImage))
    : cardImage || (author.avatar ? absoluteUrl(base, imgProxy(author.avatar)) : '');
  const useCardImage = !postImage && !!cardImage;
  const playerUrl = video?.videoUrl && !useCardImage ? absoluteUrl(base, vidProxy(video.videoUrl)) : '';
  const width = postImage ? (photo?.width || video?.width || 0) : (card?.width || 0);
  const height = postImage ? (photo?.height || video?.height || 0) : (card?.height || 0);
  const published = tweet.createdAt && !Number.isNaN(new Date(tweet.createdAt).getTime())
    ? new Date(tweet.createdAt).toISOString()
    : '';
  const imageAlt = (tweet.translation || tweet.text || title).replace(/\s+/g, ' ').slice(0, 120);
  const rawDescription = descriptionLines.join('\n').trim();
  const description = rawDescription || statText;
  const canonical = absoluteUrl(base, `/${author.screenName || 'i'}/status/${tweet.id}`);
  const escapedTitle = escapeHtml(title);
  const escapedDescription = escapeHtml(description);
  const escapedImage = escapeHtml(imageAbs);
  const escapedCanonical = escapeHtml(canonical);
  const escapedPlayer = escapeHtml(playerUrl);
  return `<!doctype html>
<html lang="zh-CN" data-theme="dark" style="color-scheme: only dark; background: #0a0a0a; color: #e7e9ea">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>${escapedTitle}</title>
<meta property="og:site_name" content="XPost">
<meta property="og:type" content="${video && !useCardImage ? 'video' : 'article'}">
<meta property="og:title" content="${escapedTitle}">
<meta property="og:description" content="${escapedDescription}">
<meta property="og:url" content="${escapedCanonical}">
<link rel="canonical" href="${escapedCanonical}">
<meta property="og:locale" content="zh_CN">
<meta name="theme-color" content="#0a0a0a">
<meta name="color-scheme" content="dark">
<link rel="stylesheet" href="/style.css?v=__BUILD__">
${published ? `<meta property="article:published_time" content="${escapeHtml(published)}">` : ''}
${author.screenName ? `<meta property="article:author" content="@${escapeHtml(author.screenName)}">` : ''}
<meta name="twitter:card" content="${postImage ? (video ? 'player' : 'summary_large_image') : useCardImage ? 'summary_large_image' : 'summary'}">
${imageAbs ? `<meta property="og:image" content="${escapedImage}">
<meta property="og:image:alt" content="${escapeHtml(imageAlt)}">
<meta name="twitter:image" content="${escapedImage}">
${width ? `<meta property="og:image:width" content="${width}">
<meta property="og:image:height" content="${height}">
` : ''}` : ''}
<meta name="twitter:title" content="${escapedTitle}">
<meta name="twitter:description" content="${escapedDescription}">
${author.screenName ? `<meta name="twitter:creator" content="@${escapeHtml(author.screenName)}">` : ''}
${playerUrl ? `<meta property="og:video" content="${escapedPlayer}">
<meta property="og:video:url" content="${escapedPlayer}">
<meta property="og:video:secure_url" content="${escapeHtml(playerUrl.replace(/^http:/, 'https:'))}">
<meta property="og:video:type" content="video/mp4">
${video.duration ? `<meta property="og:video:duration" content="${Math.round(video.duration)}">` : ''}
${width ? `<meta property="og:video:width" content="${width}">` : ''}
${height ? `<meta property="og:video:height" content="${height}">` : ''}
<meta name="twitter:player:stream" content="${escapedPlayer}">` : ''}
</head>
<body class="page iv-shell">
<article class="iv-body card" data-iv-title="${escapedTitle}" data-iv-author="@${escapeHtml(author.screenName ?? '')}" data-iv-published="${escapeHtml(published)}">
<header>
  <h1>${escapeHtml(authorName)}</h1>
  ${authorId ? `<div class="author-id">${escapeHtml(authorId)}</div>` : ''}
  ${published ? `<time datetime="${escapeHtml(published)}">${escapeHtml(new Date(published).toLocaleString())}</time>` : ''}
</header>
${bodyDisplay ? `<section class="iv-text"><p>${escapeHtml(bodyDisplay).replaceAll('\n', '<br>')}</p></section>` : ''}
${tweet.quote?.id ? `<section class="iv-text iv-quote"><h2>引用</h2><h3>${escapeHtml(quoteName)}</h3>${quoteId ? `<div class="quote-id">${escapeHtml(quoteId)}</div>` : ''}<p>${escapeHtml(quoteBody || '（媒体引用）').replaceAll('\n', '<br>')}</p></section>` : ''}
${imageAbs ? `<figure><img src="${escapedImage}" alt="${escapeHtml(imageAlt)}"></figure>` : ''}
${article ? `<section class="iv-text iv-article"><h2>${escapeHtml(article.title)}</h2>${article.previewText ? `<p>${escapeHtml(article.previewText).replaceAll('\n', '<br>')}</p>` : ''}${article.url ? `<p><a href="${escapeHtml(article.url)}">在 X 阅读全文</a></p>` : ''}</section>` : ''}
</article>
<script>location.replace(${JSON.stringify(`/${author.screenName || 'i'}/status/${tweet.id}`)});</script>
</body>
</html>`;
}

function formatStat(value) {
  const n = Number(value ?? 0);
  if (n >= 10000) return `${(n / 10000).toFixed(1).replace(/\.0$/, '')}万`;
  return String(n);
}

