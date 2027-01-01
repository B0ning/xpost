import { decodeEntities } from './dom.js';
import { LocalFailure } from './diagnostics.js';
import { imageProxy, loadExportImage } from './media-resources.js';
import { POST_MARK_SIZE, STROKE_ICONS, X_ICONS, canvasMediaKind, formatCount,
  formatDate, formatDuration, linkCardDomain, linkCardDuration, linkCardKind,
  mediaImageUrl, pollStatusLabel, qrMatrix, translationIsPartial, tweetShareUrl } from './post-data.js';
import { clipLine, stripLinkCardUrl, textBlockHeight, wrapBody, wrapText } from './post-text.js';

// Design v2 semantic tokens. Canvas uses the 0.5 scale of the 1080 export card;
// the DOM shares the same colours but keeps its own body size.
const COLORS = Object.freeze({
  bg: '#000000',
  panel: '#16181C',
  track: '#1D1F23',
  border: '#2F3336',
  divider: '#4A5058',
  text: '#E7E9EA',
  text2: '#C4C8CC',
  rail: '#5A626A',
  meta: '#8A9199',
  accent: '#1D9BF0',
  warn: '#E3B341',
});

const exportFontFamily = getComputedStyle(document.documentElement).getPropertyValue('--font').trim()
  || 'system-ui, sans-serif';

function exportFont(size, weight = 400) {
  return `${weight} ${size}px ${exportFontFamily}`;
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
  ctx.font = exportFont(size, 600);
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
    ctx.font = exportFont(11, 600);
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

function noMediaOmissionHint(items) {
  const summary = omittedMediaSummary(items);
  return summary ? `无图模式：已省略 ${summary}` : '';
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
  ctx.font = exportFont(Math.round(size * 0.42), 600);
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
  ctx.font = exportFont(14, 600);
  ctx.fillStyle = COLORS.text;
  ctx.fillText(author?.name ?? '', textX, y + 13);
  ctx.font = exportFont(12);
  ctx.fillStyle = COLORS.meta;
  ctx.fillText(`@${author?.screenName ?? ''}`, textX, y + 29);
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

function drawLinkCardPanel(ctx, layout, image, x, y, width) {
  drawPanel(ctx, x, y, width, layout.height);
  let top = y + 10;
  if (layout.player) {
    if (image) {
      drawImageCover(ctx, image, x + 10, top, layout.coverWidth, layout.coverHeight, 0);
      drawPlayBadge(ctx, x + 10 + layout.coverWidth / 2, top + layout.coverHeight / 2, 18);
      drawOverlayChip(ctx, x + 18, top + 8, '视频');
      if (layout.duration) {
        ctx.font = exportFont(11, 600);
        const chipWidth = ctx.measureText(layout.duration).width + 8;
        drawOverlayChip(ctx, x + 10 + layout.coverWidth - chipWidth - 8, top + layout.coverHeight - 23, layout.duration);
      }
      top += layout.coverHeight + 8;
    } else {
      ctx.font = exportFont(11, 600);
      ctx.fillStyle = COLORS.meta;
      ctx.fillText('视频 · 链接', x + 10, top + 11);
      top += 19;
    }
  }
  const textX = x + 10;
  ctx.textAlign = 'left';
  ctx.font = exportFont(11, 600);
  ctx.fillStyle = COLORS.accent;
  ctx.fillText(layout.domain, textX, top + 11, layout.textWidth);
  top += 18;
  ctx.font = exportFont(15, 600);
  ctx.fillStyle = COLORS.text;
  for (const line of layout.titleLines) {
    ctx.fillText(line, textX, top + 15, layout.textWidth);
    top += 19;
  }
  if (layout.descLines.length) {
    top += 4;
    ctx.font = exportFont(13);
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
  ctx.font = exportFont(15, 600);
  const titleLines = card?.title ? wrapText(ctx, card.title, textWidth).slice(0, 2) : [];
  ctx.font = exportFont(13);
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

function measureFooterText(ctx, text) {
  const { width, actualBoundingBoxLeft, actualBoundingBoxRight } = ctx.measureText(text);
  const offset = Math.max(0, actualBoundingBoxLeft);
  return { text, offset, width: offset + Math.max(width, actualBoundingBoxRight) };
}

function measureExportFooter(ctx, tweet, width, compact = false) {
  const font = exportFont(compact ? 11 : 14, 500);
  const iconSize = compact ? 12 : 16;
  const iconGap = compact ? 5 : 6;
  const lineHeight = compact ? 18 : 22;
  const preferredGap = compact ? 14 : 20;
  const minGap = 12;
  ctx.font = font;
  ctx.textAlign = 'left';
  const date = measureFooterText(ctx, formatDate(tweet.createdAt));
  const items = [
    ['heart', tweet.likes], ['retweet', tweet.retweets], ['reply', tweet.replies],
    ['views', tweet.views], ['bookmark', tweet.bookmarks],
  ].map(([type, value]) => {
    const label = measureFooterText(ctx, formatCount(value));
    const size = type === 'retweet' ? iconSize * 1.15 : iconSize;
    return { type, label, size, width: size + iconGap + label.width };
  });
  const itemsWidth = items.reduce((total, item) => total + item.width, 0);
  const contentWidth = itemsWidth + (date.text ? minGap + date.width : 0);
  const gaps = items.length - 1;
  const gap = contentWidth + preferredGap * gaps <= width ? preferredGap : minGap;
  const dateOnOwnRow = date.text && contentWidth + minGap * gaps > width;
  let end = 0;
  let row = 0;
  for (const item of items) {
    if (end && end + gap + item.width > width) {
      row++;
      end = 0;
    }
    item.x = end ? end + gap : 0;
    item.y = row * lineHeight;
    end = item.x + item.width;
  }
  if (dateOnOwnRow) row++;
  date.x = width - date.width;
  date.y = row * lineHeight;
  return { font, iconGap, items, date, extraHeight: row * lineHeight };
}

function drawExportFooter(ctx, { font, iconGap, items, date }, x, baseline) {
  ctx.font = font;
  ctx.textAlign = 'left';
  ctx.fillStyle = COLORS.text2;
  for (const { type, label, size, x: left, y } of items) {
    const bottom = baseline + y;
    const iconY = bottom - X_ICON_BOTTOM[type] * size / 24 + (type === 'reply' ? 1.5 : 0);
    drawXIcon(ctx, type, x + left, iconY, size, COLORS.meta);
    ctx.fillText(label.text, x + left + size + iconGap + label.offset, bottom);
  }
  if (date.text) {
    ctx.fillStyle = COLORS.meta;
    ctx.fillText(date.text, x + date.x + date.offset, baseline + date.y);
  }
}

// Limit each backing store to 8 MP (about 32 MiB RGBA) and 8192 px
// per axis. Paginated output still has a cap on retained encoded files.
const MAX_CANVAS_EDGE = 8192;
const MAX_CANVAS_PIXELS = 8_000_000;
const MAX_EXPORT_PAGES = 24;
const WIDTH = 540;

export class ExportSizeError extends LocalFailure {
  constructor(message) { super('browser', {}, message); }
}

export function renderImage(tweet, options = {}) {
  return render(tweet, options);
}

export function renderPreview(tweet, options = {}) {
  return render(tweet, { ...options, preview: true });
}

async function render(tweet, options) {
  const controller = new AbortController();
  const signal = options.signal ? AbortSignal.any([options.signal, controller.signal]) : controller.signal;
  signal.throwIfAborted();
  try {
    return await renderBounded(tweet, { ...options, signal });
  } finally {
    controller.abort();
  }
}

function encode(canvas, mime, quality) {
  return new Promise((resolve, reject) => {
    canvas.toBlob((blob) => {
      if (blob?.size && blob.type === mime) resolve(blob);
      else reject(new LocalFailure('browser'));
    }, mime, quality);
  });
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
  ctx.font = exportFont(11, 600);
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
    ctx.font = exportFont(11, 600);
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
  ctx.font = exportFont(10, 600);
  ctx.fillStyle = COLORS.meta;
  ctx.fillText('长文章', x + 10, top + 10);
  top += 15;
  ctx.font = exportFont(15, 600);
  ctx.fillStyle = COLORS.text;
  for (const line of layout.titleLines) {
    ctx.fillText(line, x + 10, top + 15, layout.textWidth);
    top += 19;
  }
  if (layout.descLines.length) {
    top += 4;
    ctx.font = exportFont(13);
    ctx.fillStyle = COLORS.text2;
    for (const line of layout.descLines) {
      ctx.fillText(line, x + 10, top + 13, layout.textWidth);
      top += 17;
    }
  }
  if (layout.source) {
    top += 8;
    ctx.font = exportFont(11, 600);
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
  ctx.font = exportFont(12, 600);
  ctx.fillStyle = COLORS.text;
  ctx.fillText(layout.title, x + 10, top + 12, width - 20);
  if (layout.status) {
    ctx.font = exportFont(11, 500);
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
    ctx.font = exportFont(13, 500);
    ctx.fillStyle = COLORS.text2;
    ctx.fillText(String(option.label ?? ''), x + 14, top + 11, width - 60);
    ctx.font = exportFont(12, 500);
    ctx.textAlign = 'right';
    ctx.fillText(`${Math.round(pct)}%`, x + width - 14, top + 11);
    ctx.textAlign = 'left';
    top += 22;
  }
}

function drawNotePanel(ctx, layout, x, y, width) {
  drawPanel(ctx, x, y, width, layout.height);
  let top = y + 10;
  ctx.font = exportFont(10, 600);
  ctx.fillStyle = COLORS.meta;
  ctx.fillText('社区笔记', x + 10, top + 10);
  top += 21;
  ctx.font = exportFont(13);
  ctx.fillStyle = COLORS.text2;
  for (const line of layout.lines) {
    ctx.fillText(line, x + 10, top + 13, width - 20);
    top += 17;
  }
}

async function renderBounded(tweet, {
  mime = 'image/png', quality = 0.94, paginate = false, sliceHeight = 1600, scale = 3,
  signal, mediaFetch, onMediaError, preview = false, noMedia = false,
}) {
  const width = WIDTH;
  const pixelWidth = Math.round(width * scale);
  const heightLimit = Math.min(MAX_CANVAS_EDGE, Math.floor(MAX_CANVAS_PIXELS / pixelWidth));
  const slicePixels = Math.min(Math.round(sliceHeight * scale), heightLimit);
  if (!Number.isFinite(scale) || scale <= 0 || pixelWidth < 1 || pixelWidth > MAX_CANVAS_EDGE ||
      !Number.isFinite(slicePixels) || slicePixels < 1) {
    throw new ExportSizeError('导出尺寸无效。');
  }
  const padding = 18;
  const qrSize = POST_MARK_SIZE;
  const avatarSize = qrSize;
  const lineMain = 25;
  const lineSub = 21;
  const fontMain = exportFont(17);
  const fontSub = exportFont(14);
  const fontLabel = exportFont(11, 600);

  const chain = [];
  let parent = tweet.parent;
  const seen = new Set([tweet.id]);
  while (parent?.id && !seen.has(parent.id)) {
    seen.add(parent.id);
    chain.push(parent);
    parent = parent.parent;
  }

  chain.reverse();

  const assets = new Map();
  const imageFor = (url, timeout = 4000) => {
    if (!url) return Promise.resolve(null);
    if (!assets.has(url)) assets.set(url, loadExportImage(imageProxy(url), { signal, timeout, mediaFetch }).catch((error) => {
      if (!signal.aborted) onMediaError?.(error);
      return null;
    }));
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
  const firstDisplayedMedia = (item) => (item.media ?? [])
    .find((media) => mediaImageUrl(media) || media.videoUrl);
  const noMediaOmitted = noMedia
    ? [...media, ...[...chain, ...quoteItems].flatMap((item) => {
      const mediaItem = firstDisplayedMedia(item);
      return mediaItem ? [mediaItem] : [];
    })]
    : [];
  const standalone = tweet.standalone === true;
  const cleanMain = !tweet.possiblySensitive && !tweet.article && !tweet.poll
    && !tweet.linkCard && !tweet.communityNote;
  const cleanStandalone = standalone && cleanMain;
  const mediaKinds = media.map(canvasMediaKind);
  const gifCount = mediaKinds.filter((kind) => kind === 'gif').length;
  const allPhotos = media.length > 0 && mediaKinds.every((kind) => kind === 'photo');
  let exportMedia;
  let omittedMedia = [];
  if (noMedia) {
    exportMedia = [];
    omittedMedia = media.slice();
  } else if (standalone && media.length > 3) {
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
  const photoRow = !noMedia && cleanStandalone && allPhotos && media.length <= 3;
  const mainImages = exportMedia.map((item) => imageFor(photoRow ? item.url : mediaImageUrl(item), 12000));
  for (const item of [tweet, ...chain, ...quoteItems]) {
    imageFor(item.author?.avatar);
    if (noMedia) continue;
    if (item !== tweet) {
      const mediaItem = (item.media ?? []).find((media) => mediaImageUrl(media) || media.videoUrl);
      if (mediaItem) imageFor(mediaImageUrl(mediaItem), 12000);
    }
    imageFor(cardOf(item)?.image, 12000);
  }
  if (!noMedia) imageFor(tweet.article?.cover, 12000);
  await Promise.all(assets.values());
  signal.throwIfAborted();
  const mainTranslation = tweet.translation
    ? stripLinkCardUrl(decodeEntities(tweet.translation), mainLink)
    : '';
  const avatar = await imageFor(tweet.author?.avatar);
  const linkImage = !noMedia && mainLink?.image ? await imageFor(mainLink.image, 12000) : null;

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
  const mediaHint = noMedia ? noMediaOmissionHint(noMediaOmitted) : omittedMedia.length ? mediaOmissionHint(omittedMedia, usable.length) : '';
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
    const mediaItem = noMedia ? null : (item.media ?? []).find((media) => mediaImageUrl(media) || media.videoUrl);
    const [pAvatar, pMediaImage, pCardImage] = await Promise.all([
      imageFor(item.author?.avatar),
      mediaItem ? imageFor(mediaImageUrl(mediaItem), 12000) : null,
      !noMedia && card?.image ? imageFor(card.image, 12000) : null,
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
    const footer = measureExportFooter(measure, item, parentInner, true);
    const cardHeight = 10 + 50 + bodyHeight + transHeight
      + (pMediaH ? 8 + pMediaH : 0) + (linkLayout ? 8 + linkLayout.height : 0) + 8 + 22 + footer.extraHeight + 10;
    chainData.push({
      label: `回复 ${chain.length - chainData.length}`,
      author: item.author ?? {}, avatar: pAvatar, lines, transLines,
      partial: translationIsPartial(item), mediaItem, mediaImage: pMediaImage, mediaH: pMediaH,
      link: linkLayout, linkImage: pCardImage, height: cardHeight, footer,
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
    const mediaItem = noMedia ? null : (item.media ?? []).find((media) => mediaImageUrl(media) || media.videoUrl);
    const [qAvatar, qMediaImage, qCardImage] = await Promise.all([
      imageFor(item.author?.avatar),
      mediaItem ? imageFor(mediaImageUrl(mediaItem), 12000) : null,
      !noMedia && card?.image ? imageFor(card.image, 12000) : null,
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
    const articleCover = !noMedia && article.cover ? await imageFor(article.cover, 12000) : null;
    const articleInner = parentWidth - 20;
    const coverWidth = 160;
    const coverHeight = 84;
    const hasCover = Boolean(articleCover);
    const textWidth = articleInner - (hasCover ? coverWidth + 8 : 0);
    measure.font = exportFont(15, 600);
    const titleLines = wrapText(measure, decodeEntities(article.title), textWidth).slice(0, 2);
    measure.font = exportFont(13);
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
    measure.font = exportFont(13);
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
  const footer = measureExportFooter(measure, tweet, mainTextW);
  const height = footerDividerY + 36 + footer.extraHeight + padding - 4;

  signal.throwIfAborted();
  const pixelHeight = Math.round(height * scale);
  if (!Number.isSafeInteger(pixelHeight) || pixelHeight <= 0) {
    throw new ExportSizeError('导出尺寸无效。');
  }
  const oversized = pixelHeight > heightLimit;
  if (oversized && !paginate && !preview) {
    throw new ExportSizeError('单张图片超出尺寸限制，请勾选分页。');
  }
  // Keep legacy page breaks even when the full card also fits in one canvas.
  const pages = paginate || (preview && oversized) ? Math.ceil(pixelHeight / slicePixels) : 1;
  if (pages > MAX_EXPORT_PAGES) {
    throw new ExportSizeError('内容过长，超出分页上限。请关闭上文或引用后重试。');
  }
  const pageHeight = pages > 1 ? slicePixels : pixelHeight;
  let qrModules = [];
  try { qrModules = qrMatrix(tweetShareUrl(tweet)); } catch { /* no QR */ }
  function paintPage(ctx, offset, partHeight) {
    ctx.setTransform(scale, 0, 0, scale, 0, -offset);
    ctx.imageSmoothingEnabled = true;
    ctx.imageSmoothingQuality = 'high';
    ctx.fillStyle = COLORS.bg;
    ctx.fillRect(0, offset / scale, width, partHeight / scale);
    ctx.textAlign = 'left';
    ctx.textBaseline = 'alphabetic';
    drawAvatar(ctx, avatar, tweet.author, padding, mainHeaderTop, avatarSize);
    const nameX = padding + avatarSize + 14;
    const nameY = mainHeaderTop + 24;
    ctx.font = exportFont(17, 600);
    ctx.fillStyle = COLORS.text;
    ctx.fillText(tweet.author?.name ?? '', nameX, nameY);
    let badgeX = nameX + ctx.measureText(tweet.author?.name ?? '').width + 6;
    if (tweet.author?.verified) {
      const badgeCy = nameY - 6;
      ctx.beginPath(); ctx.arc(badgeX + 8, badgeCy, 8, 0, Math.PI * 2); ctx.fillStyle = COLORS.accent; ctx.fill();
      ctx.beginPath(); ctx.moveTo(badgeX + 4.2, badgeCy + 0.4); ctx.lineTo(badgeX + 7.2, badgeCy + 3.4); ctx.lineTo(badgeX + 12.4, badgeCy - 3);
      ctx.strokeStyle = '#fff'; ctx.lineWidth = 1.7; ctx.lineCap = 'round'; ctx.lineJoin = 'round'; ctx.stroke();
    }
    ctx.font = exportFont(14);
    ctx.fillStyle = COLORS.meta;
    ctx.fillText(`@${tweet.author?.screenName ?? ''}`, nameX, nameY + 20);
    const qrX = width - padding - qrSize;
    const qrY = mainHeaderTop;
    const qrQuiet = 2;
    const qrCell = qrSize / (qrModules.length + qrQuiet * 2);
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
      drawExportFooter(ctx, context.footer, cx, cy + 18);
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
        ctx.font = exportFont(14, 600);
        ctx.fillStyle = COLORS.text;
        ctx.fillText(node.author?.name ?? '', quoteTextX, nodeY + 10, quoteTextW);
        ctx.font = fontLabel;
        ctx.fillStyle = COLORS.meta;
        ctx.textAlign = 'right';
        ctx.fillText(node.label, width - padding, nodeY + 10);
        ctx.textAlign = 'left';
        if (node.author?.screenName) {
          ctx.font = exportFont(12);
          ctx.fillStyle = COLORS.meta;
          ctx.fillText(`@${node.author.screenName}`, quoteTextX, nodeY + 28);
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
    drawOriginalBlock(ctx, mainLines, mainTextX, textY, lineMain, mainTransLines.length > 0, fontMain, COLORS.text);

    if (photoRow && cells.length) {
      ctx.save();
      ctx.setTransform(1, 0, 0, 1, 0, -offset);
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

    ctx.strokeStyle = COLORS.divider;
    ctx.lineWidth = 0.75;
    ctx.beginPath(); ctx.moveTo(padding, footerDividerY); ctx.lineTo(width - padding, footerDividerY); ctx.stroke();

    drawExportFooter(ctx, footer, padding, footerDividerY + 23);
  }

  const canvas = document.createElement('canvas');
  try {
    const blobs = [];
    const count = preview ? 1 : pages;
    canvas.width = pixelWidth;
    for (let page = 0; page < count; page++) {
      signal.throwIfAborted();
      const offset = page * pageHeight;
      canvas.height = Math.min(pageHeight, pixelHeight - offset);
      const ctx = canvas.getContext('2d');
      if (!ctx) throw new LocalFailure('browser');
      paintPage(ctx, offset, canvas.height);
      const blob = await encode(canvas, mime, quality);
      signal.throwIfAborted();
      blobs.push(blob);
    }
    if (preview) return { blob: blobs[0], firstPage: pages > 1 };
    return pages > 1 ? blobs : blobs[0];
  } finally {
    canvas.width = canvas.height = 0;
  }
}
