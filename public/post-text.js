// Mirror Go textutil.LinkKey. Keep resource parameters and raw escapes/order;
// do not use URLSearchParams, which would normalize unrelated query bytes.
const TRACKING_PARAMS = new Set([
  'utm_source', 'utm_medium', 'utm_campaign', 'utm_term', 'utm_content', 'utm_id', 'fbclid', 'gclid', 'msclkid',
]);
const X_HOST = /^(?:(?:www|mobile)\.)?(?:x\.com|twitter\.com)$/;

function linkKey(value) {
  const url = String(value ?? '').trim();
  if (/[\x00-\x20\x7f\\]/.test(url)) return '';
  const parts = /^(https?):\/\/([^/?#]+)([^?#]*)(\?[^#]*)?(#.*)?$/is.exec(url);
  if (!parts || parts[2].includes('@')) return '';
  const [, scheme, authority, rawPath, rawQuery = '', fragment = ''] = parts;
  if (/%(?![\da-f]{2})/i.test(rawPath + fragment)) return '';
  let host;
  try { host = new URL(url).hostname; } catch { return ''; }
  const path = rawPath.replace(/\/+$/, '');
  const isXPost = X_HOST.test(host) && (path.includes('/status/') || path.startsWith('/i/article/'));
  let query = rawQuery;
  if (query.length > 1) {
    const kept = query.slice(1).split('&').filter((part) => {
      const keyEnd = part.indexOf('=');
      const key = keyEnd < 0 ? part : part.slice(0, keyEnd);
      if (TRACKING_PARAMS.has(key) || (isXPost && (key === 's' || key === 't'))) return false;
      return !(part === 'sub_rt=share_pw' && (host === 'note.com' || host === 'www.note.com'));
    });
    query = kept.length ? '?' + kept.join('&') : '';
  }
  return scheme.toLowerCase() + '://' + authority.toLowerCase() + path + query + fragment;
}

// Match textutil.findURLs: a closing bracket ends the URL only if it has
// no matching opener inside the link (e.g. a wiki title or an IPv6 host).
const URL_STOP_RE = /[\p{White_Space}<>"'`。，、；：！？）】》」』”’］｝〉〕〗〙〛…]/u;
const URL_BRACKETS = { '(': ')', '[': ']', '{': '}' };

export function splitUrlSegments(value) {
  const text = String(value ?? '');
  const segments = [];
  const scheme = /https?:\/\//gi;
  let last = 0;
  let match;
  while ((match = scheme.exec(text))) {
    const start = match.index;
    const depth = { ')': 0, ']': 0, '}': 0 };
    let end = scheme.lastIndex;
    for (; end < text.length; end += 1) {
      const char = text[end];
      if (URL_STOP_RE.test(char)) break;
      if (URL_BRACKETS[char]) depth[URL_BRACKETS[char]] += 1;
      if (char in depth) {
        if (!depth[char]) break;
        depth[char] -= 1;
      }
    }
    while (end > scheme.lastIndex && /[.,;:!?]/.test(text[end - 1])) end -= 1;
    if (end === scheme.lastIndex) continue;
    if (start > last) segments.push({ text: text.slice(last, start) });
    segments.push({ text: text.slice(start, end), url: true });
    last = end;
    scheme.lastIndex = end;
  }
  if (last < text.length) segments.push({ text: text.slice(last) });
  return segments;
}

/**
 * Design v2 §4.4: with a link card, the same destination is deleted from the
 * body and translation instead of being replaced by its domain. A line that
 * only held the URL (or punctuation after it) disappears with the token.
 */
export function stripLinkCardUrl(value, card) {
  const text = String(value ?? '').replace(/\r\n?/g, '\n');
  const key = linkKey(card?.url);
  if (!key) return text;
  const kept = [];
  for (const line of text.split('\n')) {
    let removed = false;
    const next = splitUrlSegments(line).map(segment => {
      if (!segment.url || linkKey(segment.text) !== key) return segment.text;
      removed = true;
      return '';
    }).join('');
    if (!removed) { kept.push(line); continue; }
    const clean = next.replace(/[ \t]+/g, ' ').trim();
    if (!clean || /^[\p{P}\s]+$/u.test(clean)) continue;
    kept.push(clean);
  }
  return kept.join('\n');
}

// Mirror internal/textutil: superscripts bind to the word on their left.
const CJK_TEXT_RE = /^[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\p{Script=Hangul}]/u;
const SPACING_TOKEN_RE = /^[0-9A-Za-zÀ-ÿ$%％‰‱¢£¤¥￥€©ª¬°±µº¼½¾μΩ\u2100-\u218f]/u;
const SUPERSCRIPT_RE = /^[®¹²³⁰ⁱ\u2074-\u207c⁾ⁿ℠™]/u;

function isSpacingToken(char, allowSuffix) {
  return SUPERSCRIPT_RE.test(char) ? allowSuffix : SPACING_TOKEN_RE.test(char);
}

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

export function spacedSegments(value) {
  const segments = splitUrlSegments(value);
  for (const [index, segment] of segments.entries()) {
    if (segment.url) continue;
    let out = '', prev = '';
    for (const cur of graphemes(segment.text)) {
      if ((CJK_TEXT_RE.test(prev) && isSpacingToken(cur, false)) ||
          (CJK_TEXT_RE.test(cur) && isSpacingToken(prev, true))) out += ' ';
      out += cur;
      prev = cur;
    }
    // The next token starts with the 'h' in http(s). Keep the gap outside the link.
    if (segments[index + 1]?.url && CJK_TEXT_RE.test(prev)) out += ' ';
    segment.text = out;
  }
  return segments;
}

export function spaceCJK(value) {
  return spacedSegments(value).map(segment => segment.text).join('');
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
export function wrapText(ctx, text, maxWidth) {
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

export function clipLine(ctx, line, maxWidth) {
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
export function wrapBody(ctx, value, maxWidth) {
  const lines = [];
  let pendingGap = 0;
  // wrapText spaces the prose after URLs have been isolated.
  const text = String(value ?? '').replace(/\r\n?/g, '\n');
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
        const punctuation = /^[.,;:!?)\]}。，、；：！？）】》」』”’］｝〉〕〗〙〛…]+/.exec(rest);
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

export function textBlockHeight(lines, lineHeight) {
  let total = 0;
  for (const line of lines) total += line.gap + lineHeight;
  return total;
}

