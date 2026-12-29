import { decodeEntities, h } from './dom.js';
import { bindVideoFeedback, diagnosticPanel } from './diagnostics.js';
import { imageProxy as proxy, videoProxy } from './media-resources.js';
import { POST_MARK_SIZE, STROKE_ICONS, X_ICONS, authorDisplayName, authorHandle, authorInitial,
  canvasMediaKind, formatCount, formatDate, formatDuration, linkCardDomain, linkCardDuration, linkCardKind,
  mediaImageUrl, pollStatusLabel, qrMatrix, safeHttpUrl, translationIsPartial, tweetShareUrl, videoFilename } from './post-data.js';
import { spacedSegments, spaceCJK, stripLinkCardUrl } from './post-text.js';
import { xSharePath } from './x-link.js';

function renderQrCanvas(url) {
  if (!url) return null;
  let matrix;
  try {
    matrix = qrMatrix(url);
  } catch {
    return null;
  }
  const quiet = 2; // matches the export card QR quiet zone
  const total = matrix.length + quiet * 2;
  // Keep the CSS box at 64px while drawing at 4x resolution. Fractional
  // cells preserve the QR symbol's quiet zone and make it fill the preview.
  const backingSize = POST_MARK_SIZE * 4;
  const cell = backingSize / total;
  const canvas = h('canvas', {
    class: 'qr-canvas',
    role: 'img',
    title: '扫码打开原帖',
    'aria-label': `原帖二维码：${url}`,
    'data-qr-url': url,
  });
  canvas.width = backingSize;
  canvas.height = backingSize;
  const ctx = canvas.getContext('2d');
  ctx.fillStyle = '#ffffff';
  for (let row = 0; row < matrix.length; row++) {
    for (let col = 0; col < matrix.length; col++) {
      if (!matrix[row][col]) continue;
      ctx.fillRect((quiet + col) * cell, (quiet + row) * cell, cell, cell);
    }
  }
  return canvas;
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

function renderPostText(value, className, withLinks = false) {
  const text = value.replace(/\r\n?/g, '\n');
  const contents = (line) => withLinks ? linkifyText(line) : spaceCJK(line);
  if (!text.includes('\n')) return h('div', { class: className }, contents(text));
  const body = h('div', { class: `${className} post-lines` });
  for (const [index, line] of text.split('\n').entries()) {
    // Keep source newlines in textContent without creating extra visual lines.
    if (index) body.append('\n');
    const blank = !line.trim();
    body.append(h('p', { class: blank ? 'post-line is-blank' : 'post-line' }, contents(line), blank ? h('br') : null));
  }
  return body;
}

function translationBlock(value, partial, className = 'translation') {
  if (!value) return null;
  return h('div', { class: className },
    h('div', { class: `translation-label${partial ? ' is-partial' : ''}` }, partial ? '译文 · 可能不完整' : '译文'),
    renderPostText(value, 'translation-text'));
}

// Without a translation the source is shown without a separate label.
function originalBlock(value, translated, textClass = 'text', wrapperClass = 'translation original') {
  if (!value) return null;
  const body = renderPostText(value, textClass, true);
  return translated ? h('div', { class: wrapperClass },
    h('div', { class: 'translation-label original-label' }, '原文'), body) : body;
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

function renderNestedQuote(quote, report, depth = 0) {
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
      return h('div', { class: 'quote-nested-media quote-nested-media--video' }, renderVideoMedia(item, 'quote-nested-video', quote.possiblySensitive, report));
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
    renderNestedQuote(quote.quote, report, depth + 1),
  );
}

function renderQuoteCard(quote, report) {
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
      return h('div', { class: 'quote-media quote-media--video' }, renderVideoMedia(item, 'quote-video', quote.possiblySensitive, report));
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
    quote.quote ? h('div', { class: 'quote-nested-wrap' }, renderNestedQuote(quote.quote, report)) : null,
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
  return spacedSegments(value).map((segment) => {
    if (!segment.url) return segment.text;
    const url = segment.text;
    const path = xSharePath(url);
    return h('a', {
      class: 'url-token',
      href: path.startsWith('/i/article/') ? path : url,
      title: url,
      target: '_blank',
      rel: 'noreferrer noopener',
    }, displayUrl(url));
  });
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

function renderParentChain(parent, report, depth = 0) {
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
        return h('div', { class: 'parent-media parent-media--video' }, renderVideoMedia(item, 'parent-video', current.possiblySensitive, report));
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

/** 服务端代理直出；视频上覆盖真实播放按钮，点击后直接播放。 */
function renderVideoMedia(media, className, sensitive, report) {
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
  }, h('span', { class: 'video-play-icon', 'aria-hidden': 'true' }, '▶'));
  const shell = h('div', { class: 'video-shell' }, video, play);
  let diagnostics;
  bindVideoFeedback(video, play, (operation, error) => {
    if (!shell.isConnected) return;
    if (!diagnostics) {
      diagnostics = diagnosticPanel();
      shell.append(diagnostics);
    }
    report(operation, error, diagnostics);
  });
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

export function renderPost(tweet, { onPhoto, onMediaFailure }) {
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

  const mediaNodes = [];
  const renderedMedia = [];
  for (const media of mediaList) {
    const kind = canvasMediaKind(media);
    if (kind !== 'photo' && media.videoUrl) {
      renderedMedia.push(media);
      mediaNodes.push(h('div', { class: `video-item${kind === 'gif' ? ' video-item--gif' : ''}`, 'data-media-kind': kind },
        renderVideoMedia(media, '', sensitive, onMediaFailure),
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
      onClick: (event) => onPhoto(gallery, index, event.currentTarget),
    },
      h('img', { src: proxy(imageUrl), alt: media.alt || '', loading: 'lazy' }),
      ...mediaChips(media, sensitive)));
  }
  const mediaBlock = renderMediaBlock(renderedMedia, mediaNodes, 'media-main');

  const stats = statsFooter(tweet);
  const chain = renderParentChain(tweet.parent, onMediaFailure);
  const quote = renderQuoteCard(tweet.quote, onMediaFailure);
  const quoteOmitted = tweet.quoteOmitted > 0 && tweet.quote
    ? h('p', { class: 'quote-omitted-note muted small' }, `另有 ${tweet.quoteOmitted} 层引用未显示`)
    : null;
  const handle = authorHandle(author);
  const shareUrl = tweetShareUrl(tweet);
  const header = h('header', { class: 'head' },
    author.avatar ? h('img', { class: 'avatar', src: proxy(author.avatar), alt: authorDisplayName(author) })
      : h('div', { class: 'avatar avatar-fallback' }, authorInitial(author)),
    h('div', { class: 'author' },
      h('div', { class: 'name' }, authorDisplayName(author), author.verified ? h('span', { class: 'verified', title: '已认证' }, '✔') : null),
      handle ? h('div', { class: 'handle muted' }, handle) : null,
    ),
    renderQrCanvas(shareUrl),
  );
  header.style.setProperty('--post-mark-size', `${POST_MARK_SIZE}px`);

  return [
    ...(chain.length ? [h('div', { class: 'thread' }, ...chain)] : []),
    h('article', { class: 'card card-main', 'data-post-id': tweet.id },
      header,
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
  ];
}
