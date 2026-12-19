// 服务端导出卡：浏览器卡片未生成时，现场绘制一张正确的卡片，避免回退头像。
import { allowedMediaUrl } from './twitter.js';
import http from 'node:http';
import https from 'node:https';
import { fileURLToPath } from 'node:url';
import qrcode from 'qrcode-generator';

const FONT_FILE = fileURLToPath(new URL('../assets/fonts/NotoSansSC.ttf', import.meta.url));
const KANNADA_FILE = fileURLToPath(new URL('../assets/fonts/NotoSansKannada.woff2', import.meta.url));
const KOREAN_FILE = fileURLToPath(new URL('../assets/fonts/NotoSansKR.woff2', import.meta.url));
const ARABIC_FILE = fileURLToPath(new URL('../assets/fonts/NotoSansArabic.woff2', import.meta.url));
const CYRILLIC_FILE = fileURLToPath(new URL('../assets/fonts/NotoSansCyrillic.woff2', import.meta.url));
const EMOJI_FILE = fileURLToPath(new URL('../assets/fonts/NotoColorEmoji.woff2', import.meta.url));
let fontsReady = false;
let Path2DImpl = null;
let kannadaReady = false;
let koreanReady = false;
let arabicReady = false;
let cyrillicReady = false;
let emojiReady = false;
const timestampFormatter = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
});

function formatTimestamp(value) {
  if (!value) return '';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return '';
  const parts = Object.fromEntries(
    timestampFormatter.formatToParts(date)
      .filter((part) => part.type !== 'literal')
      .map((part) => [part.type, part.value]),
  );
  return `${parts.year}/${parts.month}/${parts.day} ${parts.hour}:${parts.minute}:${parts.second}`;
}

function isLoopbackUrl(url) {
  try {
    const parsed = new URL(url);
    return ['127.0.0.1', 'localhost', '::1'].includes(parsed.hostname);
  } catch { return false; }
}

function fetchBinary(url, redirects = 0) {
  return new Promise((resolve, reject) => {
    if (redirects > 3) return reject(new Error('redirect loop'));
    const req = (url.startsWith('http:') ? http : https).request(url, {
      family: 4,
      timeout: 15000,
      headers: { 'user-agent': 'Mozilla/5.0', accept: 'image/*' },
    }, (res) => {
      if ([301, 302, 303, 307, 308].includes(res.statusCode ?? 0) && res.headers.location) {
        res.resume();
        const next = new URL(res.headers.location, url).href;
        if (!allowedMediaUrl(next) && !isLoopbackUrl(next)) return reject(new Error('不允许的重定向'));
        return resolve(fetchBinary(next, redirects + 1));
      }
      const chunks = [];
      let total = 0;
      res.on('data', (c) => {
        total += c.length;
        if (total > 8 * 1024 * 1024) return req.destroy(new Error('image too large'));
        chunks.push(c);
      });
      res.on('end', () => {
        if ((res.statusCode ?? 0) !== 200) return reject(new Error(`HTTP ${res.statusCode}`));
        resolve(Buffer.concat(chunks));
      });
    });
    req.on('error', reject);
    req.on('timeout', () => req.destroy(new Error('timeout')));
    req.end();
  });
}

function mediaUrl(item) {
  if (!item) return '';
  const raw = item.type === 'photo' ? (item.url || item.thumb || '') : (item.thumb || item.url || '');
  if (!raw) return '';
  try {
    const u = new URL(raw);
    if (u.hostname === 'pbs.twimg.com' || u.hostname.endsWith('.pbs.twimg.com')) u.searchParams.set('name', '4096x4096');
    return u.href;
  } catch { return raw; }
}

// pbs.twimg.com 头像的尺寸是路径后缀（_normal/_bigger/_mini/_200x200），不是 name 查询参数。
// 归一化为 _400x400 以获得清晰头像；已是 400x400 或更大的尺寸保持不变。
const AVATAR_VARIANT = /_(normal|bigger|mini|(\d+)x(\d+))(\.(?:jpe?g|png|gif|webp))$/i;

function avatarUrl(raw) {
  const text = String(raw ?? '');
  let u;
  try { u = new URL(text); } catch { return text; }
  if (u.hostname !== 'pbs.twimg.com' && !u.hostname.endsWith('.pbs.twimg.com')) return text;
  if (!u.pathname.includes('/profile_images/')) {
    u.searchParams.set('name', 'original');
    return u.href;
  }
  const match = u.pathname.match(AVATAR_VARIANT);
  if (match) {
    const width = Number(match[2] ?? 0);
    const height = Number(match[3] ?? 0);
    if (!(width >= 400 && height >= 400)) {
      u.pathname = u.pathname.replace(AVATAR_VARIANT, `_400x400${match[4]}`);
    }
  }
  // 遗留的小尺寸 name 查询参数会覆盖路径尺寸，去掉以保证路径生效。
  if (/^(?:tiny|small|medium|large|normal)$/i.test(u.searchParams.get('name') ?? '')) u.searchParams.delete('name');
  return u.href;
}

function wrapLines(ctx, text, maxWidth, maxLines = 12) {
  const lines = [];
  for (const paragraph of String(text ?? '').split('\n')) {
    if (!paragraph.trim()) {
      lines.push('');
      if (lines.length >= maxLines) return lines;
      continue;
    }
    let line = '';
    let width = 0;
    for (const ch of paragraph) {
      const chWidth = ctx.measureText(ch).width;
      if (width + chWidth > maxWidth && line) {
        lines.push(line);
        line = ch;
        width = chWidth;
        if (lines.length >= maxLines) return lines;
      } else {
        line += ch;
        width += chWidth;
      }
    }
    if (line) lines.push(line);
    if (lines.length >= maxLines) return lines;
  }
  return lines;
}

function formatDuration(value) {
  const seconds = Math.max(0, Math.round(Number(value) || 0));
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const rest = String(seconds % 60).padStart(2, '0');
  return hours ? `${hours}:${String(minutes).padStart(2, '0')}:${rest}` : `${minutes}:${rest}`;
}
function formatCount(value) {
  const n = Number(value ?? 0) || 0;
  return n >= 10000 ? `${(n / 10000).toFixed(1).replace(/\.0$/, '')}万` : String(n);
}

const CARD_MEDIA_RATIO_MAX = 1.8;
const CARD_MEDIA_TOTAL_MAX = 2600;
function selectExportMedia(items, width) {
  const selected = [];
  let used = 0;
  let omitted = 0;
  for (const item of (items ?? []).slice(0, 4)) {
    const w = Number(item?.width);
    const h = Number(item?.height);
    const ratio = w > 0 && h > 0 ? h / w : 0.56;
    const height = Math.min(1600, width * ratio);
    // 长图放在折叠正文里；导出卡保持可读的段落，不把多张超长图硬压进一张卡片。
    if (ratio > CARD_MEDIA_RATIO_MAX || (selected.length > 0 && used + height > CARD_MEDIA_TOTAL_MAX)) {
      omitted += 1;
      continue;
    }
    selected.push(item);
    used += height;
  }
  return { selected, omitted };
}
const X_ICONS = {
  heart: 'M12 21.35C10.7 20.2 2 15.1 2 9.5 2 6 4.7 3.5 8 3.5c1.9 0 3.2.9 4 2 .8-1.1 2.1-2 4-2 3.3 0 6 2.5 6 6 0 5.6-8.7 10.7-10 11.85Z',
  retweet: ['m2 9 3-3 3 3', 'M13 18H7a2 2 0 0 1-2-2V6', 'm22 15-3 3-3-3', 'M11 6h6a2 2 0 0 1 2 2v10'],
  reply: 'M12 2.2C6.6 2.2 2.2 6.2 2.2 11.1c0 2.7 1.3 5.1 3.4 6.8v3.9l3.7-2.1c.9.2 1.8.3 2.7.3 5.4 0 9.8-4 9.8-8.9S17.4 2.2 12 2.2Z',
  views: 'M3 21h2.5v-8H3v8Zm5.4 0h2.5V3H8.4v18Zm5.5 0h2.5V9h-2.5v12Zm5.6 0H22V5.5h-2.5V21Z',
};
const STROKE_ICONS = new Set(['retweet']);
function drawStatIcon(ctx, type, x, y, size, color) {
  if (!Path2DImpl) return;
  ctx.save();
  ctx.translate(x, y);
  ctx.scale(size / 24, size / 24);
  if (STROKE_ICONS.has(type)) {
    ctx.strokeStyle = color; ctx.lineWidth = 2; ctx.lineCap = 'round'; ctx.lineJoin = 'round';
    for (const d of [].concat(X_ICONS[type] ?? [])) ctx.stroke(new Path2DImpl(d));
  } else {
    ctx.fillStyle = color;
    for (const d of [].concat(X_ICONS[type] ?? [])) ctx.fill(new Path2DImpl(d));
  }
  ctx.restore();
}

function drawQr(ctx, text, x, y, size, background = '#161616') {
  const qr = qrcode(0, 'M');
  qr.addData(text || 'https://x.com');
  qr.make();
  const modules = qr.getModuleCount();
  const quiet = 2;
  const cell = size / (modules + quiet * 2);
  ctx.fillStyle = background;
  ctx.fillRect(x, y, size, size);
  ctx.fillStyle = '#fff';
  for (let r = 0; r < modules; r++) {
    for (let c = 0; c < modules; c++) {
      if (!qr.isDark(r, c)) continue;
      ctx.fillRect(x + (c + quiet) * cell, y + (r + quiet) * cell, Math.ceil(cell), Math.ceil(cell));
    }
  }
}

export async function renderServerCard(tweet, base = '', options = {}) {
  const variant = options.variant === 'thread' ? 'thread' : 'classic';
  let canvasLib;
  try { canvasLib = await import('@napi-rs/canvas'); }
  catch { return null; }
  const { createCanvas, GlobalFonts, loadImage, Path2D } = canvasLib;
  Path2DImpl = Path2D;
  if (!fontsReady) {
    try { GlobalFonts.registerFromPath(FONT_FILE, 'Noto'); fontsReady = true; }
    catch { return null; }
    try { GlobalFonts.registerFromPath(KANNADA_FILE, 'Kannada'); kannadaReady = true; }
    catch { /* kannada optional */ }
    try { GlobalFonts.registerFromPath(KOREAN_FILE, 'Korean'); koreanReady = true; }
    catch { /* korean optional */ }
    try { GlobalFonts.registerFromPath(ARABIC_FILE, 'Arabic'); arabicReady = true; }
    catch { /* arabic optional */ }
    try { GlobalFonts.registerFromPath(CYRILLIC_FILE, 'Cyrillic'); cyrillicReady = true; }
    catch { /* cyrillic optional */ }
    try { GlobalFonts.registerFromPath(EMOJI_FILE, 'Emoji'); emojiReady = true; }
    catch { /* emoji optional */ }
  }
  const families = ['Noto'];
  if (kannadaReady) families.push('Kannada');
  if (koreanReady) families.push('Korean');
  if (arabicReady) families.push('Arabic');
  if (cyrillicReady) families.push('Cyrillic');
  if (emojiReady) families.push('Emoji');
  const FAMILY = families.join(', ');

  const W = 1080;
  const SUPERSAMPLE = 2;
  const PAD = 36;
  const inner = W - PAD * 2;
  const QUOTE_W = W - 2 * (PAD + (112 - 72) / 2 + 72 + 20);
  const root = String(base ?? '').replace(/\/$/, '');
  const proxy = (url) => `${root}/api/img?u=${encodeURIComponent(url)}`;
  const author = tweet.author ?? {};
  const text = String(tweet.text ?? '').trim();
  const translation = String(tweet.translation ?? '').trim();
  const showTranslation = !!translation && translation !== text;
  const bodyText = text || translation;
  const quote = tweet.quote ?? {};
  const quoteText = String(quote.text ?? '').trim();
  const quoteTranslation = String(quote.translation ?? '').trim();
  const quoteShowTranslation = !!quoteTranslation && quoteTranslation !== quoteText;
  const quoteBody = quoteText || quoteTranslation;
  const { selected: mediaItems, omitted: omittedMedia } = selectExportMedia(tweet.media, inner);
  const mediaNote = omittedMedia ? `含 ${omittedMedia} 张长图，请在折叠正文中查看` : '';

  const measure = createCanvas(W, 100).getContext('2d');
  measure.font = `34px ${FAMILY}`;
  const bodyLines = wrapLines(measure, bodyText, inner, 300);
  measure.font = `34px ${FAMILY}`;
  const translationLines = showTranslation ? wrapLines(measure, translation, inner, 300) : [];
  measure.font = `30px ${FAMILY}`;
  const quoteLines = wrapLines(measure, quoteBody, QUOTE_W, 200);
  measure.font = `30px ${FAMILY}`;
  const quoteTranslationLines = quoteShowTranslation
    ? wrapLines(measure, quoteTranslation, QUOTE_W, 200)
    : [];
  const mediaHeights = [];
  measure.font = `28px ${FAMILY}`;
  const mediaNoteLines = mediaNote ? wrapLines(measure, mediaNote, inner, 2) : [];
  const mediaNoteH = mediaNoteLines.length ? 16 + mediaNoteLines.length * 36 : 0;
  const quoteMediaItems = (tweet.quote?.media ?? []).slice(0, 4);
  const rawAvatar = String(author.avatar ?? '');
  const quoteAuthor = tweet.quote?.author ?? {};
  const quoteRawAvatar = String(quoteAuthor.avatar ?? '');
  const quoteW = inner - 56;
  const nestedQuotes = [];
  let nestedQuote = quote.quote;
  for (let level = 0; nestedQuote?.id && level < 2; level++) {
    measure.font = `26px ${FAMILY}`;
    const nestedText = String(nestedQuote.translation || nestedQuote.text || '').trim();
    const lines = nestedText ? wrapLines(measure, nestedText, QUOTE_W, 8) : [];
    const mediaItems = (nestedQuote.media ?? []).slice(0, 4);
    if (lines.length || mediaItems.length) {
      nestedQuotes.push({
        name: nestedQuote.author?.name || nestedQuote.author?.screenName || '引用',
        handle: nestedQuote.author?.screenName ? `@${nestedQuote.author.screenName}` : '',
        avatar: String(nestedQuote.author?.avatar ?? ''),
        avatarImage: null,
        lines,
        mediaItems,
        images: [],
        mediaHeights: [],
        boxH: 0,
      });
    }
    nestedQuote = nestedQuote.quote;
  }
  const nestedMediaItems = nestedQuotes.flatMap((item) => item.mediaItems);
  const load = async (url) => {
    if (!url) return null;
    try { return await loadImage(Buffer.from(await fetchBinary(proxy(url)))); }
    catch { return null; }
  };
  // 优先取归一化后的清晰头像，代理失败时回退原始 URL。
  const loadAvatar = async (raw) => {
    const src = avatarUrl(raw);
    const img = await load(src);
    if (img || !raw || src === raw) return img;
    if (!allowedMediaUrl(raw)) return null;
    return load(raw);
  };
  const [images, avatar, quoteImages, quoteAvatar, nestedImages, nestedAvatars] = await Promise.all([
    Promise.all(mediaItems.map((item) => load(mediaUrl(item)))),
    loadAvatar(rawAvatar),
    Promise.all(quoteMediaItems.map((item) => load(mediaUrl(item)))),
    loadAvatar(quoteRawAvatar),
    Promise.all(nestedMediaItems.map((item) => load(mediaUrl(item)))),
    Promise.all(nestedQuotes.map((item) => loadAvatar(item.avatar))),
  ]);
  for (const [i, img] of images.entries()) {
    const item = mediaItems[i] ?? {};
    const ratio = img?.width ? img.height / img.width : (Number(item.height) / Number(item.width) || 0.56);
    mediaHeights.push(Math.round(Math.min(1400, inner * ratio)));
  }
  const quoteImageHeights = quoteImages.map((img, index) => {
    const item = quoteMediaItems[index] ?? {};
    const ratio = img?.width ? img.height / img.width : (Number(item.height) / Number(item.width) || 0.56);
    return Math.round(Math.min(1600, quoteW * ratio));
  });
  const quoteImagesH = quoteImageHeights.reduce((sum, height) => sum + height + 16, 0);
  const quoteTextH = 124 + quoteLines.length * 40
    + (quoteShowTranslation ? 20 + 24 + 40 + quoteTranslationLines.length * 40 : 0);
  let nestedImageIndex = 0;
  let nestedIndex = 0;
  for (const item of nestedQuotes) {
    item.avatarImage = nestedAvatars[nestedIndex++] ?? null;
    item.images = nestedImages.slice(nestedImageIndex, nestedImageIndex + item.mediaItems.length);
    nestedImageIndex += item.mediaItems.length;
    item.mediaHeights = item.mediaItems.map((media, index) => {
      const img = item.images[index];
      const ratio = img?.width ? img.height / img.width : (Number(media.height) / Number(media.width) || 0.56);
      return Math.round(Math.min(1600, (quoteW - 56) * ratio));
    });
    const mediaH = item.mediaItems.length
      ? 10 + item.mediaHeights.reduce((total, height) => total + height + 12, 0)
      : 0;
    item.boxH = 66 + item.lines.length * 34 + mediaH + 14;
  }
  const nestedQuoteH = nestedQuotes.length
    ? 12 + nestedQuotes.reduce((sum, item) => sum + item.boxH + 10, 0)
    : 0;
  const classicQuoteH = quote.id ? quoteTextH + quoteImagesH + nestedQuoteH + 24 : 0;
  const threadNodes = [];
  if (quote.id) {
    threadNodes.push({
      level: 0,
      avatarImage: quoteAvatar,
      name: quote.author?.name || quote.author?.screenName || '引用',
      handle: quote.author?.screenName ? `@${quote.author.screenName}` : '',
      lines: quoteLines,
      translationLines: quoteShowTranslation ? quoteTranslationLines : [],
      mediaItems: quoteMediaItems,
      images: quoteImages,
      mediaHeights: quoteImageHeights,
      fontSize: 30,
    });
  }
  for (let level = 0; level < nestedQuotes.length; level++) {
    const item = nestedQuotes[level];
    threadNodes.push({
      level: level + 1,
      avatarImage: item.avatarImage,
      name: item.name,
      handle: item.handle,
      lines: item.lines,
      translationLines: [],
      mediaItems: item.mediaItems,
      images: item.images,
      mediaHeights: item.mediaHeights,
      fontSize: 26,
    });
  }
  for (const node of threadNodes) {
    const lineH = node.fontSize === 26 ? 34 : 40;
    const mediaH = node.mediaItems.length
      ? 12 + node.mediaHeights.reduce((sum, height) => sum + height + 12, 0)
      : 0;
    node.lineH = lineH;
    node.mediaH = mediaH;
    node.h = 52 + node.lines.length * lineH
      + (node.translationLines.length ? 46 + node.translationLines.length * lineH : 0)
      + mediaH + 14;
  }
  threadNodes.reverse();
  const threadQuoteH = threadNodes.length
    ? 24 + threadNodes.reduce((sum, node) => sum + node.h, 0) + (threadNodes.length - 1) * 24 + 16
    : 0;
  const quoteH = quote.id ? (variant === 'thread' ? threadQuoteH : classicQuoteH) : 0;
  if (variant === 'thread') {
    const nodes = threadNodes.map((node) => ({ ...node }));
    nodes.push({
      avatarImage: avatar,
      name: String(author.name || author.screenName || '推文'),
      handle: author.screenName ? `@${author.screenName}` : '',
      lines: bodyLines,
      translationLines: showTranslation ? translationLines : [],
      mediaItems,
      images,
      mediaHeights,
      fontSize: 34,
      isMain: true,
    });
    const singlePost = nodes.length === 1;
    const childAvSize = 72;
    const childAvX = PAD + (112 - childAvSize) / 2;
    const avSize = singlePost ? 128 : childAvSize;
    const threadX = childAvX + childAvSize + 20;
    const threadW = W - threadX * 2;
    for (const node of nodes) {
      const lineH = node.fontSize === 34 ? 48 : node.fontSize === 26 ? 34 : 40;
      const mediaH = node.mediaItems.length
        ? 8 + node.mediaHeights.reduce((sum, height) => sum + height + 12, 0)
        : 0;
      node.bodyX = node.isMain ? PAD : threadX;
      node.bodyW = node.isMain ? inner : threadW;
      if (node.isMain) {
        node.bodyY = 184;
      } else {
        const nameSize = node.fontSize === 26 ? 26 : 30;
        measure.font = `600 ${nameSize}px ${FAMILY}`;
        const nameWidth = measure.measureText(node.name).width;
        measure.font = `24px ${FAMILY}`;
        const handleWidth = measure.measureText(node.handle).width;
        node.twoLine = nameWidth + 10 + handleWidth > threadW;
        node.bodyY = node.twoLine ? 88 : 52;
      }
      node.lineH = lineH;
      node.h = node.bodyY + node.lines.length * lineH
        + (node.translationLines.length ? 46 + node.translationLines.length * lineH : 0)
        + mediaH + 14;
    }
    const topY = PAD;
    const totalH = nodes.reduce((sum, node) => sum + node.h, 0) + (nodes.length - 1) * 24;
    const footerH = 120;
    const cardH = topY + totalH + 24 + footerH;
    const factor = Math.max(0.5, Math.min(SUPERSAMPLE, Math.sqrt(24_000_000 / Math.max(1, W * cardH)), 9_800 / cardH));
    const out = createCanvas(Math.max(1, Math.round(W * factor)), Math.max(1, Math.round(cardH * factor)));
    const octx = out.getContext('2d');
    octx.scale(factor, factor);
    octx.fillStyle = '#0b0f14';
    octx.fillRect(0, 0, W, cardH);
    octx.textBaseline = 'top';
    octx.textAlign = 'left';
    let ty = topY;
    let previousAvatarBottom = null;
    let previousAvatarCenter = null;
    for (const node of nodes) {
      const nodeAv = node.isMain ? 112 : avSize;
      const avatarX = node.isMain ? PAD : PAD + (112 - childAvSize) / 2;
      const avatarY = ty + (node.isMain ? 16 : 0);
      const nodeCenter = avatarX + nodeAv / 2;
      if (previousAvatarBottom !== null) {
        octx.strokeStyle = '#2f3336';
        octx.lineWidth = 2;
        octx.beginPath();
        octx.moveTo(previousAvatarCenter, previousAvatarBottom);
        octx.lineTo(nodeCenter, avatarY + 8);
        octx.stroke();
      }
      if (node.avatarImage) {
        octx.save();
        octx.beginPath();
        octx.arc(nodeCenter, avatarY + nodeAv / 2, nodeAv / 2, 0, Math.PI * 2);
        octx.clip();
        octx.drawImage(node.avatarImage, avatarX, avatarY, nodeAv, nodeAv);
        octx.restore();
      } else {
        octx.fillStyle = '#1d9bf0';
        octx.beginPath();
        octx.arc(nodeCenter, avatarY + nodeAv / 2, nodeAv / 2, 0, Math.PI * 2);
        octx.fill();
      }
      octx.strokeStyle = '#2f3336';
      octx.lineWidth = 1;
      octx.beginPath();
      octx.arc(nodeCenter, avatarY + nodeAv / 2, nodeAv / 2, 0, Math.PI * 2);
      octx.stroke();

      const bodyX = node.bodyX;
      const bodyW = node.bodyW;
      if (node.isMain) {
        drawQr(octx, tweet.url || `https://x.com/${author.screenName ?? 'i'}/status/${tweet.id ?? ''}`, W - PAD - 128, ty, 128, '#0b0f14');
        octx.fillStyle = '#e7e9ea';
        octx.font = `600 34px ${FAMILY}`;
        const mainNameX = PAD + 112 + 20;
        const mainNameMax = W - PAD - 128 - mainNameX - 24;
        octx.fillText(node.name, mainNameX, ty + 32, mainNameMax);
        octx.fillStyle = '#e3b341';
        octx.font = `28px ${FAMILY}`;
        octx.fillText(node.handle, mainNameX, ty + 76, mainNameMax);
      } else if (node.twoLine) {
        const nameSize = node.fontSize === 26 ? 26 : 30;
        octx.fillStyle = '#e7e9ea';
        octx.font = `600 ${nameSize}px ${FAMILY}`;
        let label = node.name;
        if (octx.measureText(label).width > threadW) {
          const chars = [...label];
          let fit = '';
          for (const ch of chars) {
            if (octx.measureText(`${fit}${ch}…`).width > threadW) break;
            fit += ch;
          }
          label = `${fit}…`;
        }
        octx.fillText(label, threadX, ty + 4);
        octx.fillStyle = '#e3b341';
        octx.font = `24px ${FAMILY}`;
        octx.fillText(node.handle, threadX, ty + 40);
      } else {
        const nameSize = node.fontSize === 26 ? 26 : 30;
        octx.fillStyle = '#e7e9ea';
        octx.font = `600 ${nameSize}px ${FAMILY}`;
        const nameWidth = octx.measureText(node.name).width;
        octx.fillText(node.name, threadX, ty + 4);
        const handleX = threadX + nameWidth + 10;
        octx.fillStyle = '#e3b341';
        octx.font = `24px ${FAMILY}`;
        octx.fillText(node.handle, handleX, ty + 8);
      }

      let by = ty + node.bodyY;
      octx.fillStyle = '#c7c9cc';
      octx.font = `${node.fontSize}px ${FAMILY}`;
      for (const line of node.lines) {
        octx.fillText(line, bodyX, by, bodyW);
        by += node.lineH;
      }
      if (node.translationLines.length) {
        by += 10;
        octx.strokeStyle = '#2f3336';
        octx.beginPath();
        octx.moveTo(bodyX, by);
        octx.lineTo(W - PAD, by);
        octx.stroke();
        by += 10;
        octx.fillStyle = '#1d9bf0';
        octx.font = `600 22px ${FAMILY}`;
        octx.fillText('翻译', bodyX, by, bodyW);
        by += 36;
        octx.fillStyle = '#a9adb1';
        octx.font = `${node.fontSize}px ${FAMILY}`;
        for (const line of node.translationLines) {
          octx.fillText(line, bodyX, by, bodyW);
          by += node.lineH;
        }
      }
      let mediaY = by + 8;
      for (let i = 0; i < node.mediaItems.length; i++) {
        const media = node.mediaItems[i] ?? {};
        const img = node.images[i];
        const h = node.mediaHeights[i];
        const ratio = img?.width ? img.height / img.width : (Number(media.height) / Number(media.width) || 0.56);
        const drawW = Math.min(bodyW, h / ratio);
        const drawX = bodyX + (bodyW - drawW) / 2;
        octx.save();
        octx.beginPath();
        octx.roundRect(drawX, mediaY, drawW, h, 12);
        octx.clip();
        octx.fillStyle = '#222';
        octx.fillRect(drawX, mediaY, drawW, h);
        if (img) octx.drawImage(img, drawX, mediaY, drawW, h);
        octx.restore();
        if (media.type === 'video' || media.type === 'gif') {
          const cx = drawX + drawW / 2;
          const cy = mediaY + h / 2;
          octx.fillStyle = 'rgba(0,0,0,0.55)';
          octx.beginPath();
          octx.arc(cx, cy, 30, 0, Math.PI * 2);
          octx.fill();
          octx.fillStyle = '#fff';
          octx.beginPath();
          octx.moveTo(cx - 8, cy - 12);
          octx.lineTo(cx + 14, cy);
          octx.lineTo(cx - 8, cy + 12);
          octx.closePath();
          octx.fill();
        }
        mediaY += h + 12;
      }
      previousAvatarBottom = avatarY + nodeAv;
      previousAvatarCenter = nodeCenter;
      ty += node.h + 24;
    }

    octx.strokeStyle = '#2f3336';
    octx.beginPath();
    octx.moveTo(PAD, cardH - footerH + 10);
    octx.lineTo(W - PAD, cardH - footerH + 10);
    octx.stroke();
    const metrics = [['heart', tweet.likes], ['retweet', tweet.retweets], ['reply', tweet.replies], ['views', tweet.views]];
    const statY = cardH - footerH + 20;
    octx.font = `28px ${FAMILY}`;
    let sx = PAD;
    for (const [type, value] of metrics) {
      const label = formatCount(value);
      drawStatIcon(octx, type, sx, statY, 32, '#71767b');
      octx.fillStyle = '#71767b';
      octx.fillText(label, sx + 44, statY + 2);
      sx += 44 + octx.measureText(label).width + 40;
    }
    const dateText = formatTimestamp(tweet.createdAt);
    if (dateText) {
      octx.textAlign = 'right';
      octx.fillText(dateText, W - PAD, cardH - footerH + 22, 420);
      octx.textAlign = 'left';
    }
    return Buffer.from(await out.encode('png'));
  }

  const headerH = PAD + 128 + 20;
  const textH = bodyLines.length * 48
    + (showTranslation ? 20 + 40 + 40 + translationLines.length * 48 : 0)
    + mediaNoteH;
  const mediaH = mediaHeights.reduce((a, b) => a + b + 16, 0);
  const quoteGap = quote.id ? 20 : 0;
  const contentEnd = headerH + textH + 12 + mediaH + (quote.id ? quoteGap + quoteH + 16 : 0);
  const footerDividerY = contentEnd + 24;
  const footerH = 120;
  const H = footerDividerY + footerH;
  const pixelScale = Math.sqrt(24_000_000 / Math.max(1, W * H));
  const factor = Math.max(0.5, Math.min(SUPERSAMPLE, pixelScale, 9_800 / H));
  const canvas = createCanvas(Math.max(1, Math.round(W * factor)), Math.max(1, Math.round(H * factor)));
  const ctx = canvas.getContext('2d');
  ctx.scale(factor, factor);
  ctx.fillStyle = variant === 'thread' ? '#0b0f14' : '#161616';
  ctx.fillRect(0, 0, W, H);
  ctx.textBaseline = 'top';
  ctx.textAlign = 'left';

  // 头像走 _400x400 归一化，避免 200px 缩略图在导出卡中发糊。
  const QR_SIZE = 128;
  const avatarSize = 72;
  const avatarX = PAD;
  const avatarY = PAD;
  if (avatar) {
    ctx.save();
    ctx.beginPath();
    ctx.arc(avatarX + avatarSize / 2, avatarY + avatarSize / 2, avatarSize / 2, 0, Math.PI * 2);
    ctx.clip();
    ctx.drawImage(avatar, avatarX, avatarY, avatarSize, avatarSize);
    ctx.restore();
  } else {
    ctx.fillStyle = '#1d9bf0';
    ctx.beginPath();
    ctx.arc(avatarX + avatarSize / 2, avatarY + avatarSize / 2, avatarSize / 2, 0, Math.PI * 2);
    ctx.fill();
  }
  const contentX = PAD + avatarSize + 20;
  const contentW = W - contentX * 2;
  const qrX = W - PAD - QR_SIZE;
  const nameMax = qrX - contentX - 24;
  const nameText = String(author.name || author.screenName || '推文');
  ctx.fillStyle = '#e7e9ea';
  ctx.font = `600 36px ${FAMILY}`;
  const nameWidth = ctx.measureText(nameText).width;
  ctx.fillText(nameText, contentX, PAD + 4, nameMax);
  const handleX = contentX + Math.min(nameWidth, Math.max(0, nameMax - 120)) + 12;
  ctx.fillStyle = '#e3b341';
  ctx.font = `30px ${FAMILY}`;
  ctx.fillText(`@${author.screenName ?? ''}`, handleX, PAD + 8, Math.max(0, qrX - handleX - 8));
  drawQr(ctx, tweet.url || `https://x.com/${author.screenName ?? 'i'}/status/${tweet.id ?? ''}`, qrX, PAD, QR_SIZE, variant === 'thread' ? '#0b0f14' : '#161616');

  const mainX = variant === 'thread' ? contentX : PAD;
  const mainW = variant === 'thread' ? contentW : inner;
  let y = headerH;
  ctx.fillStyle = '#e7e9ea';
  ctx.font = `34px ${FAMILY}`;
  for (const line of bodyLines) {
    ctx.fillText(line, mainX, y, mainW);
    y += 48;
  }

  if (showTranslation) {
    y += 20;
    ctx.strokeStyle = '#2f3336';
    ctx.lineWidth = 1;
    ctx.beginPath();
    ctx.moveTo(mainX, y);
    ctx.lineTo(W - PAD, y);
    ctx.stroke();
    y += 40;
    ctx.fillStyle = '#1d9bf0';
    ctx.font = `600 24px ${FAMILY}`;
    ctx.fillText('翻译', mainX, y, mainW);
    y += 40;
    ctx.fillStyle = '#c7c9cc';
    ctx.font = `34px ${FAMILY}`;
    for (const line of translationLines) {
      ctx.fillText(line, mainX, y, mainW);
      y += 48;
    }
  }
  if (mediaNoteLines.length) {
    y += 8;
    ctx.fillStyle = '#8b98a5';
    ctx.font = `28px ${FAMILY}`;
    for (const line of mediaNoteLines) {
      ctx.fillText(line, mainX, y, mainW);
      y += 36;
    }
  }
  y += 12;

  for (const [i, img] of images.entries()) {
    const h = mediaHeights[i];
    const item = mediaItems[i];
    ctx.save();
    ctx.beginPath();
    ctx.roundRect(mainX, y, mainW, h, 16);
    ctx.clip();
    if (img) {
      const fit = Math.min(mainW / img.width, h / img.height);
      const dw = img.width * fit;
      const dh = img.height * fit;
      ctx.drawImage(img, mainX + (mainW - dw) / 2, y + (h - dh) / 2, dw, dh);
    }
    ctx.restore();
    if (item.type === 'video' || item.type === 'gif') {
      const cx = mainX + mainW / 2;
      const cy = y + h / 2;
      ctx.fillStyle = 'rgba(0,0,0,0.55)';
      ctx.beginPath();
      ctx.arc(cx, cy, 38, 0, Math.PI * 2);
      ctx.fill();
      ctx.fillStyle = '#fff';
      ctx.beginPath();
      ctx.moveTo(cx - 10, cy - 16);
      ctx.lineTo(cx + 18, cy);
      ctx.lineTo(cx - 10, cy + 16);
      ctx.closePath();
      ctx.fill();
      if (item.duration) {
        const label = formatDuration(item.duration);
        ctx.font = `20px ${FAMILY}`;
        const tw = ctx.measureText(label).width;
        ctx.fillStyle = 'rgba(0,0,0,0.65)';
        ctx.beginPath();
          ctx.roundRect(mainX + mainW - tw - 40, y + h - 48, tw + 24, 32, 8);
        ctx.fill();
        ctx.fillStyle = '#fff';
          ctx.fillText(label, mainX + mainW - tw - 28, y + h - 43);
      }
    }
    y += h + 16;
  }

  if (quote.id) y += quoteGap;

  if (quote.id && variant === 'thread') {
    let ty = y + 16;
    let prevAvatarBottom = null;
    if (threadNodes.length) {
      ctx.strokeStyle = '#2f3336';
      ctx.lineWidth = 2;
      ctx.beginPath();
      ctx.moveTo(PAD + 36, PAD + 72);
      ctx.lineTo(PAD + 36, ty + 8);
      ctx.stroke();
    }
    for (const node of threadNodes) {
      const avSize = 72;
      const avX = PAD;
      const bodyX = contentX;
      const bodyW = contentW;
      if (prevAvatarBottom !== null) {
        ctx.strokeStyle = '#2f3336';
        ctx.lineWidth = 2;
        ctx.beginPath();
        ctx.moveTo(avX + avSize / 2, prevAvatarBottom);
        ctx.lineTo(avX + avSize / 2, ty + 10);
        ctx.stroke();
      }
      if (node.avatarImage) {
        ctx.save();
        ctx.beginPath();
        ctx.arc(avX + avSize / 2, ty + avSize / 2, avSize / 2, 0, Math.PI * 2);
        ctx.clip();
        ctx.drawImage(node.avatarImage, avX, ty, avSize, avSize);
        ctx.restore();
      } else {
        ctx.fillStyle = '#1d9bf0';
        ctx.beginPath();
        ctx.arc(avX + avSize / 2, ty + avSize / 2, avSize / 2, 0, Math.PI * 2);
        ctx.fill();
      }
      ctx.strokeStyle = '#2f3336';
      ctx.lineWidth = 1;
      ctx.beginPath();
      ctx.arc(avX + avSize / 2, ty + avSize / 2, avSize / 2, 0, Math.PI * 2);
      ctx.stroke();

      const nameSize = node.fontSize === 26 ? 28 : 30;
      ctx.fillStyle = '#e7e9ea';
      ctx.font = `600 ${nameSize}px ${FAMILY}`;
      const nameWidth = ctx.measureText(node.name).width;
      ctx.fillText(node.name, bodyX, ty + 4, bodyW);
      const handleX = bodyX + Math.min(nameWidth, Math.max(0, bodyW - 110)) + 10;
      ctx.fillStyle = '#e3b341';
      ctx.font = `24px ${FAMILY}`;
      ctx.fillText(node.handle, handleX, ty + 8, Math.max(0, bodyW - (handleX - bodyX)));

      let by = ty + 52;
      ctx.fillStyle = '#c7c9cc';
      ctx.font = `${node.fontSize}px ${FAMILY}`;
      for (const line of node.lines) {
        ctx.fillText(line, bodyX, by, bodyW);
        by += node.lineH;
      }
      if (node.translationLines.length) {
        by += 10;
        ctx.strokeStyle = '#2f3336';
        ctx.beginPath();
        ctx.moveTo(bodyX, by);
        ctx.lineTo(W - PAD, by);
        ctx.stroke();
        by += 10;
        ctx.fillStyle = '#1d9bf0';
        ctx.font = `600 22px ${FAMILY}`;
        ctx.fillText('翻译', bodyX, by, bodyW);
        by += 36;
        ctx.fillStyle = '#a9adb1';
        ctx.font = `${node.fontSize}px ${FAMILY}`;
        for (const line of node.translationLines) {
          ctx.fillText(line, bodyX, by, bodyW);
          by += node.lineH;
        }
      }
      let mediaY = by + 8;
      for (let i = 0; i < node.mediaItems.length; i++) {
        const item = node.mediaItems[i] ?? {};
        const img = node.images[i];
        const h = node.mediaHeights[i];
        const ratio = img?.width ? img.height / img.width : (Number(item.height) / Number(item.width) || 0.56);
        const drawW = Math.min(bodyW, h / ratio);
        const drawX = bodyX + (bodyW - drawW) / 2;
        ctx.save();
        ctx.beginPath();
        ctx.roundRect(drawX, mediaY, drawW, h, 12);
        ctx.clip();
        ctx.fillStyle = '#222';
        ctx.fillRect(drawX, mediaY, drawW, h);
        if (img) ctx.drawImage(img, drawX, mediaY, drawW, h);
        ctx.restore();
        if (item.type === 'video' || item.type === 'gif') {
          const cx = drawX + drawW / 2;
          const cy = mediaY + h / 2;
          ctx.fillStyle = 'rgba(0,0,0,0.55)';
          ctx.beginPath();
          ctx.arc(cx, cy, 30, 0, Math.PI * 2);
          ctx.fill();
          ctx.fillStyle = '#fff';
          ctx.beginPath();
          ctx.moveTo(cx - 8, cy - 12);
          ctx.lineTo(cx + 14, cy);
          ctx.lineTo(cx - 8, cy + 12);
          ctx.closePath();
          ctx.fill();
        }
        mediaY += h + 12;
      }
      prevAvatarBottom = ty + avSize;
      ty += node.h + 24;
    }
    y += quoteH + 16;
  } else if (quote.id) {
    const qa = quote.author ?? {};
    if (variant === 'thread') {
      ctx.strokeStyle = '#2f3336';
      ctx.lineWidth = 2;
      ctx.beginPath();
      ctx.moveTo(PAD + 18, y + 14);
      ctx.lineTo(PAD + 18, y + quoteH - 14);
      ctx.stroke();
    } else {
      ctx.fillStyle = '#0e0e0e';
      ctx.strokeStyle = '#2f3336';
      ctx.lineWidth = 1;
      ctx.beginPath();
      ctx.roundRect(PAD, y, inner, quoteH, 14);
      ctx.fill();
      ctx.stroke();
    }
    const qAvSize = 60;
    const qAvX = PAD + 28;
    const qAvY = y + 24;
    if (quoteAvatar) {
      ctx.save();
      ctx.beginPath();
      ctx.arc(qAvX + qAvSize / 2, qAvY + qAvSize / 2, qAvSize / 2, 0, Math.PI * 2);
      ctx.clip();
      ctx.drawImage(quoteAvatar, qAvX, qAvY, qAvSize, qAvSize);
      ctx.restore();
    } else {
      ctx.fillStyle = '#1d9bf0';
      ctx.beginPath();
      ctx.arc(qAvX + qAvSize / 2, qAvY + qAvSize / 2, qAvSize / 2, 0, Math.PI * 2);
      ctx.fill();
    }
    ctx.fillStyle = '#e7e9ea';
    ctx.font = `600 28px ${FAMILY}`;
    ctx.fillText(qa.name || qa.screenName || '引用', PAD + 108, y + 18, inner - 140);
    ctx.fillStyle = '#e3b341';
    ctx.font = `26px ${FAMILY}`;
    ctx.fillText(`@${qa.screenName ?? ''}`, PAD + 108, y + 58, inner - 140);
    ctx.fillStyle = '#c7c9cc';
    ctx.font = `30px ${FAMILY}`;
    let qy = y + 124;
    for (const line of quoteLines) { ctx.fillText(line, PAD + 28, qy, inner - 56); qy += 40; }
    if (quoteShowTranslation) {
      qy += 20;
      ctx.strokeStyle = '#2f3336';
      ctx.lineWidth = 1;
      ctx.beginPath();
      ctx.moveTo(PAD + 28, qy);
      ctx.lineTo(W - PAD - 28, qy);
      ctx.stroke();
      qy += 24;
      ctx.fillStyle = '#1d9bf0';
      ctx.font = `600 24px ${FAMILY}`;
      ctx.fillText('翻译', PAD + 28, qy, inner - 56);
      qy += 40;
      ctx.fillStyle = '#a9adb1';
      ctx.font = `30px ${FAMILY}`;
      for (const line of quoteTranslationLines) {
        ctx.fillText(line, PAD + 28, qy, inner - 56);
        qy += 40;
      }
    }
    let qyImage = qy + 16;
    for (const [i, img] of quoteImages.entries()) {
      const h = quoteImageHeights[i];
      const item = quoteMediaItems[i] ?? {};
      const ratio = img?.width ? img.height / img.width : (Number(item.height) / Number(item.width) || 0.56);
      const drawW = Math.min(quoteW, h / ratio);
      const drawX = PAD + 28 + (quoteW - drawW) / 2;
      ctx.save();
      ctx.beginPath();
      ctx.roundRect(drawX, qyImage, drawW, h, 12);
      ctx.clip();
      if (img) ctx.drawImage(img, drawX, qyImage, drawW, h);
      ctx.restore();
      if (item.type === 'video' || item.type === 'gif') {
        const cx = drawX + drawW / 2;
        const cy = qyImage + h / 2;
        ctx.fillStyle = 'rgba(0,0,0,0.55)';
        ctx.beginPath();
        ctx.arc(cx, cy, 32, 0, Math.PI * 2);
        ctx.fill();
        ctx.fillStyle = '#fff';
        ctx.beginPath();
        ctx.moveTo(cx - 8, cy - 13);
        ctx.lineTo(cx + 15, cy);
        ctx.lineTo(cx - 8, cy + 13);
        ctx.closePath();
        ctx.fill();
        if (item.duration) {
          const label = formatDuration(item.duration);
          ctx.font = `20px ${FAMILY}`;
          const tw = ctx.measureText(label).width;
          ctx.fillStyle = 'rgba(0,0,0,0.65)';
          ctx.beginPath();
          ctx.roundRect(drawX + drawW - tw - 32, qyImage + h - 44, tw + 24, 32, 8);
          ctx.fill();
          ctx.fillStyle = '#fff';
          ctx.fillText(label, drawX + drawW - tw - 20, qyImage + h - 39);
        }
      }
      qyImage += h + 16;
    }
    let nestedY = qyImage + 10;
    for (let level = 0; level < nestedQuotes.length; level++) {
      const item = nestedQuotes[level];
      const top = nestedY;
      const boxX = PAD + 34;
      const boxW = quoteW - 34;
      ctx.fillStyle = '#111111';
      ctx.strokeStyle = '#2f3336';
      ctx.lineWidth = 1;
      ctx.beginPath();
      ctx.roundRect(boxX, top, boxW, item.boxH, 12);
      ctx.fill();
      ctx.stroke();

      const avSize = 40;
      const avX = boxX + 14;
      const avY = top + 14;
      if (item.avatarImage) {
        ctx.save();
        ctx.beginPath();
        ctx.arc(avX + avSize / 2, avY + avSize / 2, avSize / 2, 0, Math.PI * 2);
        ctx.clip();
        ctx.drawImage(item.avatarImage, avX, avY, avSize, avSize);
        ctx.restore();
      } else {
        ctx.fillStyle = '#1d9bf0';
        ctx.beginPath();
        ctx.arc(avX + avSize / 2, avY + avSize / 2, avSize / 2, 0, Math.PI * 2);
        ctx.fill();
      }

      const textX = avX + avSize + 12;
      ctx.fillStyle = '#e7e9ea';
      ctx.font = `600 24px ${FAMILY}`;
      ctx.fillText(item.name, textX, top + 14, boxW - 90);
      let nx = textX + ctx.measureText(item.name).width + 12;
      if (item.handle) {
        ctx.font = `20px ${FAMILY}`;
        ctx.fillStyle = '#e3b341';
        ctx.fillText(item.handle, nx, top + 40, boxW - 90);
      }

      let contentY = top + 66;
      ctx.fillStyle = '#c7c9cc';
      ctx.font = `26px ${FAMILY}`;
      for (const line of item.lines) {
        ctx.fillText(line, boxX + 14, contentY, boxW - 28);
        contentY += 34;
      }
      if (item.mediaItems.length) {
        const mediaW = boxW - 28;
        let mediaY = contentY + 10;
        for (let i = 0; i < item.mediaItems.length; i++) {
          const media = item.mediaItems[i] ?? {};
          const img = item.images[i];
          const h = item.mediaHeights[i];
          const ratio = img?.width ? img.height / img.width : (Number(media.height) / Number(media.width) || 0.56);
          const drawW = Math.min(mediaW, h / ratio);
          const drawX = boxX + 14 + (mediaW - drawW) / 2;
          ctx.save();
          ctx.beginPath();
          ctx.roundRect(drawX, mediaY, drawW, h, 10);
          ctx.clip();
          if (img) ctx.drawImage(img, drawX, mediaY, drawW, h);
          ctx.restore();
          if (media.type === 'video' || media.type === 'gif') {
            const cx = drawX + drawW / 2;
            const cy = mediaY + h / 2;
            ctx.fillStyle = 'rgba(0,0,0,0.55)';
            ctx.beginPath();
            ctx.arc(cx, cy, 24, 0, Math.PI * 2);
            ctx.fill();
            ctx.fillStyle = '#fff';
            ctx.beginPath();
            ctx.moveTo(cx - 6, cy - 10);
            ctx.lineTo(cx + 11, cy);
            ctx.lineTo(cx - 6, cy + 10);
            ctx.closePath();
            ctx.fill();
            if (media.duration) {
              const label = formatDuration(media.duration);
              ctx.font = `18px ${FAMILY}`;
              const tw = ctx.measureText(label).width;
              ctx.fillStyle = 'rgba(0,0,0,0.65)';
              ctx.beginPath();
              ctx.roundRect(drawX + drawW - tw - 26, mediaY + h - 36, tw + 18, 26, 7);
              ctx.fill();
              ctx.fillStyle = '#fff';
              ctx.fillText(label, drawX + drawW - tw - 17, mediaY + h - 32);
            }
          }
          mediaY += h + 12;
        }
      }
      nestedY = top + item.boxH + 10;
    }
    y += quoteH + 16;
  }

  ctx.strokeStyle = '#2f3336';
  ctx.beginPath();
  ctx.moveTo(PAD, H - footerH + 10);
  ctx.lineTo(W - PAD, H - footerH + 10);
  ctx.stroke();
  const metrics = [['heart', tweet.likes], ['retweet', tweet.retweets], ['reply', tweet.replies], ['views', tweet.views]];
  const statY = H - footerH + 20;
  ctx.font = `28px ${FAMILY}`;
  let sx = PAD;
  for (const [type, value] of metrics) {
    const label = formatCount(value);
    drawStatIcon(ctx, type, sx, statY, 32, '#71767b');
    ctx.fillStyle = '#71767b';
    ctx.fillText(label, sx + 44, statY + 2);
    sx += 44 + ctx.measureText(label).width + 40;
  }
  const dateText = formatTimestamp(tweet.createdAt);
  if (dateText) {
    ctx.textAlign = 'right';
    ctx.fillText(dateText, W - PAD, H - footerH + 22, 420);
    ctx.textAlign = 'left';
  }

  return Buffer.from(await canvas.encode('png'));
}
