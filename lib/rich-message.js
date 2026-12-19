// Telegram Bot API Rich Messages（Rich HTML）：单条消息展示导出图、来源、折叠的帖子正文。
// 只使用官方 LiteHTML/Rich HTML 支持的标签。

function escapeHtml(value) {
  return String(value ?? '')
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;');
}

function formattedLines(text) {
  const raw = String(text ?? '').replace(/\r\n?/g, '\n');
  if (!raw.trim()) return '';
  return raw.split('\n').map((line) => (
    line.trim() ? `<p>${escapeHtml(line)}</p>` : '<p><br/></p>'
  )).join('');
}

function paragraph(text) {
  return `<p>${escapeHtml(text)}</p>`;
}

/** 译文优先；有译文时再附原文，并保留原有空行/换行。 */
function bilingualHtml(text, translation) {
  const original = String(text ?? '');
  const translated = String(translation ?? '');
  if (original.trim() && translated.trim() && original.trim() !== translated.trim()) {
    return [
      formattedLines(translated),
      '<p><b>原文：</b></p>',
      formattedLines(original),
    ].join('');
  }
  return formattedLines(translated.trim() ? translated : original);
}

function sourceUrl(tweet) {
  const candidate = String(tweet?.url ?? '');
  try {
    const parsed = new URL(candidate);
    if (['x.com', 'www.x.com', 'mobile.x.com', 'twitter.com', 'www.twitter.com'].includes(parsed.hostname.toLowerCase())) {
      return `https://x.com${parsed.pathname}${parsed.search}${parsed.hash}`;
    }
  } catch { /* fall through */ }
  const id = String(tweet?.id ?? '');
  const screen = String(tweet?.author?.screenName ?? 'i');
  return id ? `https://x.com/${encodeURIComponent(screen)}/status/${encodeURIComponent(id)}` : '';
}


function videoCandidate(item) {
  const qualities = Array.isArray(item?.qualities) ? item.qualities : [];
  const best = qualities
    .filter((q) => q?.url && /^https?:\/\//i.test(q.url))
    .sort((a, b) => (a.bitrate ?? 0) - (b.bitrate ?? 0))
    .at(-1);
  return best?.url || item?.videoUrl || item?.url || item?.thumb || '';
}

function mediaHtml(media, limit = 4, videoBase = '') {
  let out = '';
  for (const item of (media ?? []).slice(0, limit)) {
    const isVideo = item.type === 'video' || item.type === 'gif';
    if (!isVideo) {
      const raw = item.url || item.thumb;
      const src = raw && videoBase
        ? `${videoBase}/api/img?u=${encodeURIComponent(raw)}`
        : raw;
      if (src) out += `<img src="${escapeHtml(src)}"/>`;
      continue;
    }
    const raw = videoCandidate(item);
    if (!raw) continue;
    const src = videoBase
      ? `${videoBase}/api/video?u=${encodeURIComponent(raw)}`
      : raw;
    out += `<video src="${escapeHtml(src)}"></video>`;
  }
  return out;
}

function articleHtml(article) {
  if (!article?.title) return '';
  let out = `<h3>${escapeHtml(article.title)}</h3>`;
  let inList = false;
  for (const block of (article.body ?? [])) {
    const text = String(block?.text ?? '').trim();
    if (!text) continue;
    if (block.type === 'list') {
      if (!inList) { out += '<ul>'; inList = true; }
      out += `<li>${escapeHtml(text)}</li>`;
      continue;
    }
    if (inList) { out += '</ul>'; inList = false; }
    if (block.type === 'heading') out += `<h4>${escapeHtml(text)}</h4>`;
    else if (block.type === 'quote') out += `<blockquote><p>${escapeHtml(text)}</p></blockquote>`;
    else out += paragraph(text);
  }
  if (inList) out += '</ul>';
  return out;
}

function quoteHtml(quote, depth = 0, seen = new Set(), includeMedia = true, videoBase = '') {
  const id = String(quote?.id ?? '');
  if (!id || depth >= 4 || seen.has(id)) return '';
  seen.add(id);
  const author = quote.author ?? {};
  const name = String(author.name || author.screenName || '引用');
  const screen = String(author.screenName ?? '');
  const arrow = '⤷'.repeat(Math.min(depth + 1, 4));
  const label = `Q${depth + 1}`;
  const identity = `${escapeHtml(name)}${screen ? ` (@${escapeHtml(screen)})` : ''}`;
  let out = '<hr/>';
  out += `<p><b>${arrow} ${label} · ${identity}</b></p><p>&nbsp;</p>`;
  out += bilingualHtml(quote.text, quote.translation);
  if (includeMedia) out += mediaHtml(quote.media, 4, videoBase);
  out += articleHtml(quote.article);
  out += quoteHtml(quote.quote, depth + 1, seen, includeMedia, videoBase);
  return out;
}



function authorHtml(author = {}) {
  const name = String(author.name || author.screenName || '').trim();
  const screen = String(author.screenName || '').trim();
  const identity = name && screen ? `${name} (@${screen})` : screen ? `@${screen}` : name;
  if (!identity) return '';
  return `<p><b>${escapeHtml(identity)}</b></p><p>&nbsp;</p>`;
}
/** 用户写在链接后的评价：放在 details 外，默认始终可见。 */
function commentHtml(comment) {
  const text = String(comment ?? '').trim();
  if (!text) return '';
  return `<blockquote>${formattedLines(text)}</blockquote>`;
}

/** 导出图、来源在外面；帖子正文与引用折叠；用户评价以引用形式放在文末。 */
export function buildRichMessageHtml(tweet, { cardUrl = '', comment = '', includeMedia = true, videoBase = '' } = {}) {
  const parts = [];
  if (cardUrl) parts.push(`<figure><img src="${escapeHtml(cardUrl)}"/></figure>`);
  const link = sourceUrl(tweet);
  if (link) parts.push(`<footer>via: <a href="${escapeHtml(link)}">${escapeHtml(link)}</a></footer>`);

  const body = [
    authorHtml(tweet?.author),
    bilingualHtml(tweet?.text, tweet?.translation),
    includeMedia ? mediaHtml(tweet?.media, 4, videoBase) : '',
    quoteHtml(tweet?.quote, 0, new Set(), includeMedia, videoBase),
    articleHtml(tweet?.article),
  ].join('');
  if (body) {
    parts.push('<details><summary>点我看全文</summary>' + body + '</details>');
  }
  const userComment = commentHtml(comment);
  if (userComment) parts.push(userComment);
  return parts.join('');
}