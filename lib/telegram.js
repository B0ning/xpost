// Telegram bot：LiteHTML Rich Message 直接展示导出图、来源和默认折叠的帖子正文。
import crypto from 'node:crypto';
import https from 'node:https';
import { buildRichMessageHtml } from './rich-message.js';
import { pickProgressStyle, progressText } from './progress.js';
import { uploadCardImage } from './image-host.js';
import { translate, shouldTranslate } from './translate.js';
import { fetchTweetStatus, normalize, resolveArticleTweetId, enrichQuoteChain } from './twitter.js';

const INLINE_CACHE_TTL = 5 * 60 * 1000;
const INLINE_QUERY_CACHE_TIME = 60;
const inlineCache = new Map();
const inflight = new Map();
const EDIT_DEDUPE_TTL = 60 * 1000;
const PENDING_BUTTON_TEXT = '生成中…';
const PARSE_BUTTON_TEXT = '解析链接';
const editedInline = new Map();
const editingInline = new Map();
const progressAt = new Map();
const progressStyles = new Map();
const PROGRESS_LABELS = {
  resolve: '正在读取推文…',
  thread: '正在整理引用与译文…',
  render: '正在生成导出图与富文本…',
  package: '正在封装富文本…',
};

function styleKey(parsed) {
  return `${parsed?.type ?? 'status'}:${parsed?.id ?? ''}`;
}

function rememberProgressStyle(parsed, style) {
  const key = styleKey(parsed);
  if (!key.endsWith(':')) progressStyles.set(key, style);
  if (progressStyles.size > 200) progressStyles.delete(progressStyles.keys().next().value);
}

function progressStyleFor(parsed) {
  return progressStyles.get(styleKey(parsed)) ?? pickProgressStyle();
}
const RICH_ERRORS = {
  INVALID_INPUT: '链接无法识别',
  TWEET_NOT_FOUND: '推文不存在、已删除或不可见',
  UPSTREAM_TIMEOUT: '上游解析超时',
  UPSTREAM_UNAVAILABLE: '上游解析服务不可用',
  TRANSLATION_UNAVAILABLE: '翻译服务暂不可用',
  CARD_FAILED: '导出图生成失败',
  RICH_TOO_LARGE: '内容超过 Telegram 富文本长度或块数限制',
  RICH_HTML_INVALID: 'Telegram 拒绝了解析后的富文本 HTML',
  MEDIA_UNREACHABLE: 'Telegram 无法获取图片或视频地址',
  INLINE_EXPIRED: '这条 inline 消息已失效或无法编辑',
  TELEGRAM_FORBIDDEN: 'Bot 没有编辑该消息的权限',
  RATE_LIMITED: '请求过于频繁，请稍后再试',
  TELEGRAM_TIMEOUT: 'Telegram API 响应超时',
  UNKNOWN: '未知错误',
};

function publicError(error) {
  const message = String(error?.message ?? error ?? '');
  const status = Number(error?.status ?? (/error_code[^0-9]*(\d+)/i.exec(message)?.[1] ?? 0));
  let code = 'UNKNOWN';
  if (error?.code && RICH_ERRORS[error.code]) code = error.code;
  else if (status === 404) code = /edit|message/i.test(message) ? 'INLINE_EXPIRED' : 'TWEET_NOT_FOUND';
  else if (status === 403) code = 'TELEGRAM_FORBIDDEN';
  else if (status === 429) code = 'RATE_LIMITED';
  else if (/too long|too many|limit/i.test(message)) code = 'RICH_TOO_LARGE';
  else if (/parse entities|can't parse|html/i.test(message)) code = 'RICH_HTML_INVALID';
  else if (/wrong file|http url|failed to get|media|webpage/i.test(message)) code = 'MEDIA_UNREACHABLE';
  else if (/abort|timeout|timed out|ETIMEDOUT/i.test(message)) code = 'TELEGRAM_TIMEOUT';
  else if (/unavailable|network|fetch failed|ECONN|502|503/i.test(message)) code = 'UPSTREAM_UNAVAILABLE';
  else if (/invalid.*url|无法识别/i.test(message)) code = 'INVALID_INPUT';
  return { code, message: RICH_ERRORS[code] ?? RICH_ERRORS.UNKNOWN };
}

function logError(context, error) {
  const detail = String(error?.stack ?? error?.message ?? error ?? '').replace(/\s+/g, ' ').slice(0, 600);
  console.warn(`[telegram] ${context}: ${publicError(error).code} ${detail}`);
}

export function webhookSecret(token) {
  return crypto.createHash('sha256').update(String(token ?? '')).digest('hex');
}

const INLINE_STATUS_HOSTS = [
  'x\\.com',
  'fixx\\.cc\\.cd',
  'fxtwitter\\.com',
  'vxtwitter\\.com',
  'fixupx\\.com',
  'fxtwitter\\.dpdns\\.org',
].join('|');

export function parseInlineQuery(raw) {
  const q = String(raw ?? '').trim();
  const host = `(?:^|\\s)(?:https?:\\/\\/)?(?:www\\.)?(?:${INLINE_STATUS_HOSTS})`;
  const status = new RegExp(`${host}\\/[A-Za-z0-9_]{1,20}\\/status\\/(\\d{1,20})`, 'i').exec(q);
  if (status) return { type: 'status', id: status[1] };
  const article = new RegExp(`${host}\\/(?:[A-Za-z0-9_]{1,20}\\/)?article\\/(\\d{1,20})`, 'i').exec(q);
  if (article) return { type: 'article', id: article[1] };
  return null;
}

const PHOTO_FLAG = '-p';
const CARD_WAIT_MS = 25_000;

function stripPhotoFlags(text) {
  return String(text ?? '').replace(/(^|\s)-p(?=\s|$)/g, '$1').trim();
}

/** 链接后以空白分隔的剩余文本就是用户评价；链接本身和 -p 标记不进入评价。 */
function commentAfterLink(raw) {
  const text = String(raw ?? '');
  for (const match of text.matchAll(/\S+/g)) {
    if (match[0] === PHOTO_FLAG || !parseInlineQuery(match[0])) continue;
    return stripPhotoFlags(text.slice(match.index + match[0].length));
  }
  return '';
}

/** `-p` 只有作为独立 token（前缀或后缀）才识别为图片模式，其余文本仍按白名单解析。 */
export function parseInlineRequest(raw) {
  const tokens = String(raw ?? '').trim().split(/\s+/).filter(Boolean);
  const photo = tokens.includes(PHOTO_FLAG);
  const query = photo ? tokens.filter((token) => token !== PHOTO_FLAG).join(' ') : String(raw ?? '');
  return { photo, query, parsed: parseInlineQuery(photo ? query : raw), comment: commentAfterLink(raw) };
}

function api(token, method, payload, timeout = 20_000) {
  return new Promise((resolve, reject) => {
    const body = Buffer.from(JSON.stringify(payload));
    const req = https.request(`https://api.telegram.org/bot${token}/${method}`, {
      method: 'POST',
      headers: { 'content-type': 'application/json', 'content-length': body.length },
      family: 4,
      timeout,
    }, (res) => {
      let text = '';
      res.on('data', (chunk) => { text += chunk; });
      res.on('end', () => {
        let data = null;
        try { data = JSON.parse(text); } catch { data = { ok: false, text }; }
        if (!data.ok) return reject(new Error(`${method} failed: ${text.slice(0, 300)}`));
        resolve(data);
      });
    });
    req.on('error', reject);
    req.on('timeout', () => req.destroy(new Error(`${method} timeout`)));
    req.end(body);
  });
}

export function webhookConfig({ token, base, secret, dropPendingUpdates = false }) {
  return {
    url: `${String(base ?? '').replace(/\/$/, '')}/tg/webhook`,
    secret_token: secret || webhookSecret(token),
    allowed_updates: ['inline_query', 'callback_query', 'chosen_inline_result', 'message'],
    drop_pending_updates: Boolean(dropPendingUpdates),
  };
}

export async function setWebhook({ token, base, secret, dropPendingUpdates = false, request = api }) {
  return request(token, 'setWebhook', webhookConfig({ token, base, secret, dropPendingUpdates }));
}

async function resolveTweet(parsed) {
  const key = `${parsed.type}:${parsed.id}`;
  const cached = inlineCache.get(key);
  if (cached && Date.now() - cached.at < INLINE_CACHE_TTL) return cached.tweet;
  const running = inflight.get(key);
  if (running) return running;
  const job = loadTweet(parsed).finally(() => inflight.delete(key));
  inflight.set(key, job);
  return job;
}

async function loadTweet(parsed) {
  let id = parsed.id;
  if (parsed.type === 'article') id = await resolveArticleTweetId(id);
  if (!id) return null;
  const tweet = normalize(await fetchTweetStatus(id));
  await enrichQuoteChain(tweet, { depth: 3, budgetMs: 4000 }).catch(() => {});
  await translateTree(tweet).catch(() => {});
  if (inlineCache.size > 200) inlineCache.clear();
  inlineCache.set(`${parsed.type}:${parsed.id}`, { tweet, at: Date.now() });
  return tweet;
}

async function translateTree(tweet, depth = 0) {
  if (!tweet || depth > 4) return;
  const tasks = [];
  if (!tweet.translation && tweet.text?.trim() && shouldTranslate(tweet.text, tweet.lang)) {
    tasks.push(translate(tweet.text).then((value) => {
      if (value) tweet.translation = value;
    }).catch(() => null));
  }
  tasks.push(translateTree(tweet.quote, depth + 1));
  await Promise.all(tasks);
}

function summaryOf(tweet) {
  return String(tweet.translation || tweet.text || '').replace(/\s+/g, ' ').trim().slice(0, 180);
}


/** 首条 inline 结果：消息正文是进度文字，不暴露占位链接；有缓存卡片时才带缩略图。 */
export function buildProgressResult(tweet, thumbnailUrl = '', messageText = '', buttonText = PENDING_BUTTON_TEXT, callbackData = '') {
  const id = String(tweet?.id ?? '');
  const result = {
    type: 'article',
    id: id ? `xpost-${id}` : 'xpost-link',
    title: 'XPost · 生成富文本消息',
    description: '发送后自动解析推文，生成带译文的折叠富文本消息。',
    input_message_content: {
      message_text: messageText || progressText(pickProgressStyle(), 0.12, PROGRESS_LABELS.resolve),
      link_preview_options: { is_disabled: true },
    },
    reply_markup: {
      inline_keyboard: [[{ text: buttonText, callback_data: callbackData || `parse:${id || 'link'}` }]],
    },
  };
  if (thumbnailUrl) result.thumbnail_url = thumbnailUrl;
  return [result];
}

export function buildInlineRichResult(tweet, html, cardUrl = '') {
  const id = String(tweet?.id ?? '');
  const summary = summaryOf(tweet);
  const result = {
    type: 'article',
    id: id ? `xpost-${id}` : 'xpost-link',
    title: summary ? `XPost · ${summary.slice(0, 60)}` : 'XPost · 富文本帖子',
    description: '发送后直接显示导出图、来源和折叠正文。',
    input_message_content: { rich_message: { html } },
  };
  if (cardUrl) result.thumbnail_url = cardUrl;
  return [result];
}

function inlineTextResult(id, text) {
  return [{
    type: 'article',
    id: id ? `xpost-${id}` : 'xpost-link',
    title: 'XPost · 暂时无法生成富文本',
    description: String(text ?? '请稍后重试').slice(0, 180),
    input_message_content: {
      message_text: String(text ?? '请稍后重试'),
      link_preview_options: { is_disabled: true },
    },
  }];
}


async function answerInline(token, queryId, results, cacheTime = 0, request = api) {
  return request(token, 'answerInlineQuery', {
    inline_query_id: queryId,
    results,
    cache_time: cacheTime,
    is_personal: false,
  }, 10_000);
}


function photoFailureResult(inline, reason) {
  return [{
    type: 'article',
    id: `photo-error-${inline.id}`,
    title: '导出图生成失败',
    description: String(reason ?? '请稍后重试').slice(0, 180),
    input_message_content: { message_text: '导出图生成失败，请稍后重试' },
  }];
}

function waitForCard(pending, ms) {
  let timer;
  const timeout = new Promise((resolve) => { timer = setTimeout(() => resolve(null), Math.max(0, ms)); });
  return Promise.race([
    pending.then((card) => card ?? null, () => null),
    timeout,
  ]).finally(() => clearTimeout(timer));
}

async function answerPhotoCard({ token, inline, parsed, base, ensureCard, resolveArticle, request, cardTimeout }) {
  const root = String(base ?? '').replace(/\/$/, '');
  let tweetId = String(parsed.id ?? '');
  if (parsed.type === 'article') {
    const resolved = await Promise.resolve()
      .then(() => resolveArticle(parsed.id))
      .catch(() => null);
    tweetId = resolved ? String(resolved) : '';
  }
  if (!tweetId || !root || typeof ensureCard !== 'function') {
    return answerInline(token, inline.id, photoFailureResult(inline, '无法生成导出图'), 0, request);
  }
  const cardUrl = `${root}/api/card/${tweetId}`;
  const card = await waitForCard(Promise.resolve().then(() => ensureCard(tweetId)), cardTimeout);
  if (!card) return answerInline(token, inline.id, photoFailureResult(inline, '卡片渲染失败或超时'), 0, request);
  return answerInline(token, inline.id, [{
    type: 'photo',
    id: `photo-${tweetId}`,
    photo_url: cardUrl,
    thumb_url: cardUrl,
    title: '导出图',
    caption: '',
  }], 0, request);
}



export async function handleInlineUpdate({
  token, base, update, request = api, ensureCard = null, cardGet = null,
  resolveArticle = resolveArticleTweetId, cardTimeout = CARD_WAIT_MS,
  resolve = resolveTweet, resolveTimeout = 8_000, rich = false,
}) {
  const inline = update?.inline_query;
  if (!inline) return null;
  const { photo, parsed, comment } = parseInlineRequest(inline.query);
  if (!parsed) return answerInline(token, inline.id, [], 0, request);
  if (photo) {
    return answerPhotoCard({ token, inline, parsed, base, ensureCard, resolveArticle, request, cardTimeout });
  }
  if (!rich) {
    const root = String(base ?? '').replace(/\/$/, '');
    const style = pickProgressStyle();
    rememberProgressStyle(parsed, style);
    const cached = typeof cardGet === 'function' && parsed.type === 'status' ? cardGet(parsed.id) : null;
    const thumbnail = cached && root ? `${root}/api/card/${parsed.id}?cover=1` : '';
    return answerInline(
      token,
      inline.id,
      buildProgressResult({ id: parsed.type === 'status' ? parsed.id : '' }, thumbnail,
        progressText(style, 0.12, PROGRESS_LABELS.resolve), PARSE_BUTTON_TEXT,
        `parse:${parsed.type}:${parsed.id}`),
      INLINE_QUERY_CACHE_TIME,
      request,
    );
  }

  // Inline Rich Message 直接作为结果内容发送：不再下发临时键盘，
  // 因此 chosen 事件拿不到 inline_message_id，也不需要二次编辑。
  const root = String(base ?? '').replace(/\/$/, '');
  let tweet = null;
  let resolveTimer;
  try {
    tweet = await Promise.race([
      Promise.resolve().then(() => resolve(parsed)),
      new Promise((done) => { resolveTimer = setTimeout(() => done(null), resolveTimeout); }),
    ]);
  } catch {
    tweet = null;
  } finally {
    clearTimeout(resolveTimer);
  }
  if (!tweet) {
    return answerInline(token, inline.id, inlineTextResult(parsed.id, '解析超时或推文不存在，请稍后重试'), 0, request);
  }
  const id = String(tweet.id ?? parsed.id ?? '');
  const cardUrl = root && id ? `${root}/api/card/${id}` : '';
  if (typeof ensureCard === 'function' && id) ensureCard(id).catch(() => {});
  let html = buildRichMessageHtml(tweet, { cardUrl, comment, videoBase: root });
  if (Buffer.byteLength(html, 'utf8') > 32_768) {
    html = buildRichMessageHtml(tweet, { cardUrl, comment, includeMedia: false, videoBase: root });
  }
  if (!html || Buffer.byteLength(html, 'utf8') > 32_768) {
    return answerInline(token, inline.id, inlineTextResult(id, '内容超过 Telegram 富文本限制，请在网页查看'), 0, request);
  }
  return answerInline(token, inline.id, buildInlineRichResult(tweet, html, cardUrl), INLINE_QUERY_CACHE_TIME, request);
}

function chosenTarget(chosen) {
  const { photo, parsed, comment } = parseInlineRequest(chosen?.query);
  if (photo) return null; // -p 图片模式不生成富文本，chosen 直接忽略
  if (parsed) return { parsed, comment };
  const raw = String(chosen?.result_id ?? '');
  const match = /^xpost-(\d{1,20})$/.exec(raw) ?? /^(\d{1,20})$/.exec(raw);
  return match ? { parsed: { type: 'status', id: match[1] }, comment } : null;
}

async function editInlineProgress(token, inlineMessageId, text, request = api) {
  const wait = 300 - (Date.now() - (progressAt.get(inlineMessageId) ?? 0));
  if (wait > 0) await new Promise((resolve) => setTimeout(resolve, wait));
  progressAt.set(inlineMessageId, Date.now());
  try {
    await request(token, 'editMessageText', {
      inline_message_id: inlineMessageId,
      text,
      link_preview_options: { is_disabled: true },
      reply_markup: { inline_keyboard: [] },
    }, 15_000);
  } catch { /* 进度编辑失败不影响主流程 */ }
}

async function editInlineFailure(token, inlineMessageId, request = api, error = null) {
  progressAt.delete(inlineMessageId);
  const info = publicError(error);
  try {
    await request(token, 'editMessageText', {
      inline_message_id: inlineMessageId,
      text: `❌ 解析失败（${info.code}）：${info.message}`,
      link_preview_options: { is_disabled: true },
      reply_markup: { inline_keyboard: [] },
    }, 15_000);
  } catch {
    await clearPendingButton(token, inlineMessageId, request).catch(() => {});
  }
}

async function editInlineRich(token, inlineMessageId, html, request = api) {
  return request(token, 'editMessageText', {
    inline_message_id: inlineMessageId,
    rich_message: { html },
    reply_markup: { inline_keyboard: [] },
  }, 30_000);
}

function cardOrigin(base) {
  // Media is served from the app's own HTTPS hostname; the short domain is only
  // used for the public webhook/landing links while its certificate is pending.
  return String(base ?? '').replace(/\/$/, '');
}

function isMissingMedia(error) {
  return /RICH_MESSAGE_(?:PHOTO|VIDEO)_NO_MEDIA_FOUND|NO_MEDIA_FOUND/i.test(String(error?.message ?? error ?? ''));
}

function fallbackRichHtml(tweet, { cardUrl = '', comment = '', quoteStyle = 'arrow' } = {}) {
  return buildRichMessageHtml(tweet, { cardUrl, comment, includeMedia: false, quoteStyle });
}


async function clearPendingButton(token, inlineMessageId, request = api) {
  return request(token, 'editMessageReplyMarkup', {
    inline_message_id: inlineMessageId,
    reply_markup: { inline_keyboard: [] },
  }, 15_000);
}


function recentlyEdited(inlineMessageId) {
  const at = editedInline.get(inlineMessageId);
  if (!at) return false;
  if (Date.now() - at < EDIT_DEDUPE_TTL) return true;
  editedInline.delete(inlineMessageId);
  return false;
}

function markEdited(inlineMessageId) {
  if (editedInline.size >= 200) editedInline.delete(editedInline.keys().next().value);
  editedInline.set(inlineMessageId, Date.now());
}


async function deliverRich({
  token, base, inlineMessageId, parsed, comment = '', resolve, request, ensureCard, remember, quoteStyle = null,
}) {
  const tweet = await resolve(parsed);
  if (!tweet) throw Object.assign(new Error('tweet not found'), { code: 'TWEET_NOT_FOUND' });
  if (typeof remember === 'function') remember(tweet);
  const progress = progressStyleFor(parsed);
  const selectedQuoteStyle = 'arrow';
  await editInlineProgress(token, inlineMessageId, progressText(progress, 0.35, PROGRESS_LABELS.thread), request);

  const root = cardOrigin(base);
  const cardUrl = root ? `${root}/api/card/${tweet.id}` : '';
  const card = typeof ensureCard === 'function'
    ? await waitForCard(Promise.resolve().then(() => ensureCard(String(tweet.id))), 8_000)
    : null;
  const exportUrl = card?.buffer
    ? ((await uploadCardImage(card.buffer, card.type, String(tweet.id))) || cardUrl)
    : cardUrl;
  await editInlineProgress(token, inlineMessageId, progressText(progress, 0.68, PROGRESS_LABELS.render), request);
  await editInlineProgress(token, inlineMessageId, progressText(progress, 0.9, PROGRESS_LABELS.package), request);
  const html = buildRichMessageHtml(tweet, { cardUrl: exportUrl, comment, videoBase: root, quoteStyle: selectedQuoteStyle });
  if (Buffer.byteLength(html, 'utf8') > 32_768) {
    throw Object.assign(new Error('rich message too large'), { code: 'RICH_TOO_LARGE' });
  }
  try {
    await editInlineRich(token, inlineMessageId, html, request);
  } catch (error) {
    if (!isMissingMedia(error)) throw error;
    console.warn(`[telegram] rich media unavailable, sending fallback: ${error.message}`);
    await editInlineRich(token, inlineMessageId, fallbackRichHtml(tweet, { cardUrl: exportUrl, comment, quoteStyle: selectedQuoteStyle }), request);
  }
  progressAt.delete(inlineMessageId);
  markEdited(inlineMessageId);
  console.log(`[telegram] chosen ${tweet.id} -> rich`);
  return true;
}

export async function handleChosenInlineResult({
  token, base, update, resolve = resolveTweet,
  request = api, ensureCard = null, remember = null, quoteStyle = null,
}) {
  const chosen = update?.chosen_inline_result;
  const inlineMessageId = String(chosen?.inline_message_id ?? '');
  if (!inlineMessageId) return false;
  const target = chosenTarget(chosen);
  if (!target) return false;
  if (recentlyEdited(inlineMessageId)) return false;
  const running = editingInline.get(inlineMessageId);
  if (running) return running;
  const job = deliverRich({
    token, base, inlineMessageId, parsed: target.parsed, comment: target.comment, resolve, request, ensureCard, remember, quoteStyle,
  })
    .catch(async (e) => {
      logError('chosen', e);
      await editInlineFailure(token, inlineMessageId, request, e).catch(() => {});
      return false;
    })
    .finally(() => editingInline.delete(inlineMessageId));
  editingInline.set(inlineMessageId, job);
  return job;
}

export async function handleCallbackQuery({
  token, base, update, resolve = resolveTweet, request = api, ensureCard = null, remember = null, quoteStyle = null,
}) {
  const callback = update?.callback_query;
  if (!callback) return false;
  await request(token, 'answerCallbackQuery', { callback_query_id: callback.id }, 10_000).catch(() => {});
  const inlineMessageId = String(callback.inline_message_id ?? '');
  const match = /^parse:(status|article):(\d{1,20})$/.exec(String(callback.data ?? ''));
  if (!inlineMessageId || !match) return false;
  if (recentlyEdited(inlineMessageId)) return false;
  const running = editingInline.get(inlineMessageId);
  if (running) return running;
  const parsed = { type: match[1], id: match[2] };
  const job = deliverRich({
    token, base, inlineMessageId, parsed, comment: '', resolve, request, ensureCard, remember, quoteStyle,
  })
    .catch(async (e) => {
      logError('callback', e);
      await editInlineFailure(token, inlineMessageId, request, e).catch(() => {});
      return false;
    })
    .finally(() => editingInline.delete(inlineMessageId));
  editingInline.set(inlineMessageId, job);
  return job;
}

export async function handleMessageUpdate({
  token, base, update, resolve = resolveTweet, request = api, ensureCard = null, quoteStyle = null,
}) {
  const message = update?.message;
  if (!message || message.from?.is_bot) return false;
  const { parsed, comment } = parseInlineRequest(message.text ?? message.caption ?? '');
  if (!parsed) return false;

  try {
    const tweet = await resolve(parsed);
    if (!tweet) throw Object.assign(new Error('tweet not found'), { code: 'TWEET_NOT_FOUND' });
    const root = cardOrigin(base);
    const selectedQuoteStyle = 'arrow';
    const cardUrl = root ? `${root}/api/card/${tweet.id}` : '';
    const card = typeof ensureCard === 'function'
      ? await waitForCard(Promise.resolve().then(() => ensureCard(String(tweet.id))), 8_000)
      : null;
    const exportUrl = card?.buffer
      ? ((await uploadCardImage(card.buffer, card.type, String(tweet.id))) || cardUrl)
      : cardUrl;
    const html = buildRichMessageHtml(tweet, { cardUrl: exportUrl, comment, videoBase: root, quoteStyle: selectedQuoteStyle });
    if (Buffer.byteLength(html, 'utf8') > 32_768) {
      throw Object.assign(new Error('rich message too large'), { code: 'RICH_TOO_LARGE' });
    }
    const basePayload = {
      chat_id: message.chat?.id,
      reply_parameters: { message_id: message.message_id },
    };
    if (message.message_thread_id) basePayload.message_thread_id = message.message_thread_id;
    try {
      await request(token, 'sendRichMessage', { ...basePayload, rich_message: { html } }, 30_000);
    } catch (error) {
      if (!isMissingMedia(error)) throw error;
      console.warn(`[telegram] direct rich media unavailable, sending fallback: ${error.message}`);
      await request(token, 'sendRichMessage', {
        ...basePayload,
        rich_message: { html: fallbackRichHtml(tweet, { cardUrl: exportUrl, comment, quoteStyle: selectedQuoteStyle }) },
      }, 30_000);
    }
    return true;
  } catch (error) {
    logError('message', error);
    const info = publicError(error);
    await request(token, 'sendMessage', {
      chat_id: message.chat?.id,
      text: `❌ 解析失败（${info.code}）：${info.message}`,
      reply_parameters: { message_id: message.message_id },
    }, 15_000).catch(() => {});
    return false;
  }
}
