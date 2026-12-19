// XPost：单文件推特解析服务。速度第一——基础数据秒回，翻译/引用后台补全。
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import http from 'node:http';
import https from 'node:https';
import crypto from 'node:crypto';
import { Worker } from 'node:worker_threads';
import { PassThrough, Readable } from 'node:stream';
import { pipeline } from 'node:stream/promises';
import { fetchTweetStatus, normalize, allowedMediaUrl, resolveArticleTweetId, enrichQuoteChain } from './lib/twitter.js';
import { translate, shouldTranslate } from './lib/translate.js';
import { renderTweetPage } from './lib/page.js';
import { renderServerCard } from './lib/server-card.js';
import { webhookSecret, handleInlineUpdate, handleChosenInlineResult, handleCallbackQuery, handleMessageUpdate, setWebhook } from './lib/telegram.js';
const TG_TOKEN = process.env.TELEGRAM_BOT_TOKEN ?? '';
const TG_BASE = process.env.TELEGRAM_PUBLIC_BASE ?? '';
const ASSET_BASE = process.env.PUBLIC_ASSET_BASE ?? TG_BASE ?? '';
const IMAGE_FETCH_TIMEOUT = Number(process.env.IMAGE_FETCH_TIMEOUT ?? 8000);
const PLACEHOLDER_IMAGE = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');

// inline 首条消息指向的稳定占位页（/〰）：暗色、no-store，编辑成功后由最终富文本替换。
const INLINE_PENDING_HTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<meta name="theme-color" content="#0b0f14">
<title>正在生成文章…</title>
<meta property="og:type" content="article">
<meta property="og:title" content="正在生成文章…">
<meta property="og:description" content="XPost 正在整理这条推文，页面稍后会自动更新。">
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body { margin: 0; min-height: 100vh; display: grid; place-items: center; padding: 24px; background: #0b0f14; color: #e6edf3; font: 16px/1.6 -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Noto Sans SC", sans-serif; }
  main { max-width: 28rem; text-align: center; }
  p { margin: 0 0 14px; color: #9aa7b4; }
  .dot { display: inline-block; width: 6px; height: 6px; margin: 0 3px; border-radius: 50%; background: #58a6ff; animation: pulse 1.2s infinite ease-in-out; }
  .dot:nth-child(2) { animation-delay: .15s; }
  .dot:nth-child(3) { animation-delay: .3s; }
  @keyframes pulse { 0%, 100% { opacity: .25; transform: scale(.8); } 50% { opacity: 1; transform: scale(1); } }
</style>
</head>
<body>
<main>
  <p>正在生成文章…</p>
  <p aria-hidden="true"><span class="dot"></span><span class="dot"></span><span class="dot"></span></p>
</main>
</body>
</html>`;

function imageAlternatives(raw) {
  const urls = [raw];
  try {
    const u = new URL(raw);
    if (u.searchParams.has('name')) {
      u.searchParams.delete('name');
      urls.push(u.href);
    }
  } catch { /* 无效 URL 保留原值 */ }
  return urls;
}

const ROOT = path.resolve(fileURLToPath(new URL('.', import.meta.url)));
const CARD_WORKER_FILE = path.join(ROOT, 'lib', 'card-worker.js');
const PUBLIC_DIR = path.join(ROOT, 'public');
const PORT = Number(process.env.PORT ?? 8787);
const HOST = process.env.HOST ?? '127.0.0.1';
const FULL_TIMEOUT_MS = Number(process.env.FULL_TIMEOUT_MS ?? 2500);
const BOT_FULL_TIMEOUT_MS = Number(process.env.BOT_FULL_TIMEOUT_MS ?? 8000);
const PKG = JSON.parse(fs.readFileSync(path.join(ROOT, 'package.json'), 'utf8'));
const BUILD = process.env.BUILD_ID ?? (() => {
  const hash = crypto.createHash('sha256');
  for (const file of ['server.js', 'lib/twitter.js', 'lib/translate.js', 'lib/page.js', 'lib/media-urls.js', 'lib/telegram.js', 'lib/rich-message.js', 'lib/image-host.js', 'lib/server-card.js', 'lib/card-worker.js', 'public/tweet.js', 'public/style.css', 'public/tweet.html', 'public/index.html', 'package.json', 'package-lock.json', 'assets/fonts/NotoSansSC.ttf']) {
    try { hash.update(fs.readFileSync(path.join(ROOT, file))); } catch { /* 文件缺失时跳过 */ }
  }
  return hash.digest('hex').slice(0, 12);
})();
const STARTED_AT = new Date().toISOString();
const TWEET_RATE_LIMIT = Number(process.env.RATE_LIMIT_TWEET ?? 60);
// ---- 缓存 ----
const baseCache = new Map(); // id -> { payload, at }
const fullCache = new Map(); // id -> { payload, at }
const basePending = new Map();
const fullPending = new Map();
const cardPending = new Map();
const TTL = 10 * 60 * 1000;

function cacheGet(map, key) {
  const hit = map.get(key);
  if (!hit) return undefined;
  if (Date.now() - hit.at > TTL) {
    map.delete(key);
    return undefined;
  }
  map.delete(key);
  map.set(key, hit);
  return hit.payload;
}

function withTimeout(promise, ms) {
  let timer;
  return Promise.race([
    promise,
    new Promise((_, reject) => {
      timer = setTimeout(() => reject(Object.assign(new Error('卡片生成超时'), { code: 'CARD_TIMEOUT' })), ms);
    }),
  ]).finally(() => clearTimeout(timer));
}

async function enrichCardTranslation(tweet) {
  const next = { ...tweet };
  const body = shouldTranslate(next.text, next.lang) ? translate(next.text).catch(() => '') : Promise.resolve('');
  const quoteText = next.quote?.text ?? '';
  const quote = quoteText && shouldTranslate(quoteText, next.quote?.lang) ? translate(quoteText).catch(() => '') : Promise.resolve('');
  const [bodyTranslation, quoteTranslation] = await Promise.all([body, quote]);
  if (!next.translation && bodyTranslation) next.translation = bodyTranslation;
  if (next.quote && !next.quote.translation && quoteTranslation) next.quote = { ...next.quote, translation: quoteTranslation };
  return next;
}

let renderActive = 0;
const renderWaiters = [];
/** 原生 Canvas 单进程内存有限：所有卡片/封面渲染串行执行，避免并发把 1GB 容器打爆。 */
async function withRenderSlot(task) {
  if (renderActive >= 1) await new Promise((resolve) => renderWaiters.push(resolve));
  renderActive += 1;
  try {
    return await task();
  } finally {
    renderActive -= 1;
    const next = renderWaiters.shift();
    if (next) next();
  }
}

function renderCardInWorker(tweet, base) {
  return new Promise((resolve, reject) => {
    let settled = false;
    const worker = new Worker(CARD_WORKER_FILE, {
      workerData: { tweet, base },
      resourceLimits: { maxOldGenerationSizeMb: 256 },
    });
    const finish = (fn, value) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      worker.terminate().catch(() => {});
      fn(value);
    };
    const timer = setTimeout(() => finish(reject, new Error('card worker timeout')), CARD_TIMEOUT_MS);
    worker.once('message', (message) => {
      if (!message?.ok) return finish(reject, new Error(message?.error || 'card worker failed'));
      finish(resolve, Buffer.from(message.buffer));
    });
    worker.once('error', (error) => finish(reject, error));
    worker.once('exit', (code) => {
      if (!settled) finish(reject, new Error(`card worker exited (${code})`));
    });
  });
}

async function renderCardImage(id) {
  let tweet = cacheGet(fullCache, id);
  if (!tweet) {
    tweet = await getTweetBase(id).catch(() => null);
    if (!tweet) return null;
  }
  const translated = (async () => {
    await translateQuoteTree(tweet);
    return enrichCardTranslation(tweet);
  })().catch(() => tweet);
  tweet = await Promise.race([
    translated,
    new Promise((resolve) => setTimeout(() => resolve(tweet), CARD_TRANSLATE_BUDGET_MS)),
  ]);
  const buffer = await withRenderSlot(() => renderCardInWorker(tweet, `http://127.0.0.1:${PORT}`)).catch(() => null);
  if (buffer?.length > 24 && buffer.slice(1, 4).toString() === 'PNG') {
    cardSet(id, buffer, 'image/png', buffer.readUInt32BE(16), buffer.readUInt32BE(20));
    return cardGet(id) ?? null;
  }
  return null;
}

function rememberTweet(tweet) {
  if (tweet?.id) cacheSet(fullCache, String(tweet.id), tweet);
}

async function ensureCard(id) {
  const hit = cardGet(id);
  if (hit) return hit;
  if (cardFailureGet(id)) return null;
  if (cardPending.has(id)) return cardPending.get(id);
  // 单飞任务带总预算：即使上游或渲染挂起，请求也不会跨过网关超时。
  const task = withTimeout(renderCardImage(id), CARD_TIMEOUT_MS)
    .catch(() => null)
    .then((card) => {
      if (!card) cardFailureSet(id);
      return card;
    })
    .finally(() => cardPending.delete(id));
  cardPending.set(id, task);
  return task;
}

const coverCache = new Map();
const coverPending = new Map();
/** 从导出卡顶部裁一张 16:9 预览图；与卡片渲染共用单槽，避免并发解码。 */
async function cardCover(id, card) {
  const hit = coverCache.get(id);
  if (hit && hit.at === card.at) return hit;
  if (coverPending.has(id)) return coverPending.get(id);
  const job = (async () => {
    try {
      const buffer = await withRenderSlot(async () => {
        const { createCanvas, loadImage } = await import('@napi-rs/canvas');
        const image = await loadImage(card.buffer);
        const cropH = Math.min(image.height, Math.round(image.width * 566 / 1080));
        const width = 1080;
        const height = Math.max(1, Math.round(width * cropH / image.width));
        const canvas = createCanvas(width, height);
        const ctx = canvas.getContext('2d');
        ctx.drawImage(image, 0, 0, image.width, cropH, 0, 0, width, height);
        const fadeH = Math.min(90, Math.round(height / 3));
        const fade = ctx.createLinearGradient(0, height - fadeH, 0, height);
        fade.addColorStop(0, 'rgba(11,15,20,0)');
        fade.addColorStop(1, 'rgba(11,15,20,1)');
        ctx.fillStyle = fade;
        ctx.fillRect(0, height - fadeH, width, fadeH);
        return await canvas.encode('png');
      });
      const cover = { buffer, type: 'image/png', at: card.at };
      if (coverCache.size >= 100) coverCache.delete(coverCache.keys().next().value);
      coverCache.set(id, cover);
      return cover;
    } catch {
      return null;
    }
  })().finally(() => coverPending.delete(id));
  coverPending.set(id, job);
  return job;
}

function cacheSet(map, key, payload) {
  if (map.has(key)) map.delete(key);
  if (map.size >= 1000) map.delete(map.keys().next().value);
  map.set(key, { payload, at: Date.now() });
}

// ---- 导出图缓存（浏览器渲染后上传，供 OG 预览卡片使用）----
const cardCache = new Map();
const CARD_VERSION = 6;
const CARD_TTL = 5 * 60 * 1000;
const CARD_MAX_TOTAL = 64 * 1024 * 1024;
const CARD_DIR = path.join(ROOT, 'data', 'cards');
let cardBytes = 0;
let cardRendererReady = false;
const CARD_TIMEOUT_MS = Number(process.env.CARD_TIMEOUT_MS ?? 25000);
const CARD_TRANSLATE_BUDGET_MS = Number(process.env.CARD_TRANSLATE_BUDGET_MS ?? 8000);
const CARD_FAILURE_TTL = Number(process.env.CARD_FAILURE_TTL_MS ?? 5000);
const cardFailures = new Map(); // id -> 失败缓存截止时间，避免反复触发慢请求

function cardFailureGet(id) {
  const until = cardFailures.get(id);
  if (until === undefined) return false;
  if (Date.now() >= until) {
    cardFailures.delete(id);
    return false;
  }
  return true;
}

function cardFailureSet(id) {
  if (cardFailures.size >= 1000) cardFailures.delete(cardFailures.keys().next().value);
  cardFailures.set(id, Date.now() + CARD_FAILURE_TTL);
}

try { fs.mkdirSync(CARD_DIR, { recursive: true }); } catch { /* 只读文件系统时退化为内存缓存 */ }

function cardDiskPath(id) {
  return path.join(CARD_DIR, `${id}.json`);
}

function cardDiskLoad(id) {
  try {
    const raw = JSON.parse(fs.readFileSync(cardDiskPath(id), 'utf8'));
    if (Date.now() - raw.at > CARD_TTL) {
      try { fs.rmSync(cardDiskPath(id), { force: true }); } catch { /* 忽略清理失败 */ }
      return null;
    }
    return {
      buffer: Buffer.from(raw.data, 'base64'),
      type: raw.type, width: raw.width, height: raw.height, at: raw.at, version: raw.version,
    };
  } catch { return null; }
}

const cardDiskWrites = new Map();
function cardDiskSave(id, card) {
  const file = cardDiskPath(id);
  const tmp = `${file}.${process.pid}.${Date.now()}.tmp`;
  const previous = cardDiskWrites.get(id) ?? Promise.resolve();
  const job = previous
    .catch(() => {})
    .then(async () => {
      await fs.promises.writeFile(tmp, JSON.stringify({
        data: card.buffer.toString('base64'),
        type: card.type, width: card.width, height: card.height, at: card.at, version: CARD_VERSION,
      }));
      await fs.promises.rename(tmp, file);
    })
    .catch(() => {})
    .finally(() => {
      if (cardDiskWrites.get(id) === job) cardDiskWrites.delete(id);
    });
  cardDiskWrites.set(id, job);
  return job;
}

function cleanupCardFiles() {
  try {
    for (const entry of fs.readdirSync(CARD_DIR, { withFileTypes: true })) {
      if (!entry.isFile() || !entry.name.endsWith('.json')) continue;
      const file = path.join(CARD_DIR, entry.name);
      try {
        const stat = fs.statSync(file);
        if (Date.now() - stat.mtimeMs > CARD_TTL) fs.rmSync(file, { force: true });
      } catch { /* 忽略单个文件 */ }
    }
  } catch { /* 只读/不存在时忽略 */ }
}
cleanupCardFiles();
setInterval(cleanupCardFiles, CARD_TTL).unref();

function cardPut(id, card) {
  const old = cardCache.get(id);
  if (old) {
    cardCache.delete(id);
    cardBytes -= old.buffer.length;
  }
  while (cardBytes + card.buffer.length > CARD_MAX_TOTAL && cardCache.size) {
    const [key, value] = cardCache.entries().next().value;
    cardCache.delete(key);
    cardBytes -= value.buffer.length;
  }
  cardCache.set(id, card);
  cardBytes += card.buffer.length;
}

function cardGet(id) {
  const hit = cardCache.get(id);
  if (!hit) {
    const disk = cardDiskLoad(id);
    if (!disk || disk.version !== CARD_VERSION) return null;
    cardPut(id, disk);
    return disk;
  }
  if (hit.version !== CARD_VERSION || Date.now() - hit.at > CARD_TTL) {
    cardCache.delete(id);
    cardBytes -= hit.buffer.length;
    return null;
  }
  cardCache.delete(id);
  cardCache.set(id, hit);
  return hit;
}

function cardSet(id, buffer, type, width, height) {
  const card = { buffer, type, width, height, at: Date.now(), version: CARD_VERSION };
  cardPut(id, card);
  cardFailures.delete(id);
  return cardDiskSave(id, card);
}

// 代理图片内存缓存：页面展示、导出渲染、机器人抓取常重复请求同一张图。
const proxyCache = new Map();
const PROXY_CACHE_TTL = 10 * 60 * 1000;
const PROXY_CACHE_MAX = 64 * 1024 * 1024;
const PROXY_ITEM_MAX = 4 * 1024 * 1024;
const IMAGE_PROXY_MAX_BYTES = 16 * 1024 * 1024;
let proxyBytes = 0;

function proxyCacheGet(key) {
  const hit = proxyCache.get(key);
  if (!hit) return null;
  if (Date.now() - hit.at > PROXY_CACHE_TTL) {
    proxyCache.delete(key);
    proxyBytes -= hit.buffer.length;
    return null;
  }
  proxyCache.delete(key);
  proxyCache.set(key, hit);
  return hit;
}

function proxyCacheSet(key, buffer, type) {
  if (buffer.length > PROXY_ITEM_MAX) return;
  const old = proxyCache.get(key);
  if (old) {
    proxyCache.delete(key);
    proxyBytes -= old.buffer.length;
  }
  while (proxyBytes + buffer.length > PROXY_CACHE_MAX && proxyCache.size) {
    const [k, v] = proxyCache.entries().next().value;
    proxyCache.delete(k);
    proxyBytes -= v.buffer.length;
  }
  proxyCache.set(key, { buffer, type, at: Date.now() });
  proxyBytes += buffer.length;
}

function readBody(req, limit) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let total = 0;
    req.on('data', (chunk) => {
      total += chunk.length;
      if (total > limit) {
        reject(Object.assign(new Error('图片过大'), { status: 413 }));
        req.destroy();
        return;
      }
      chunks.push(chunk);
    });
    req.on('end', () => resolve(Buffer.concat(chunks)));
    req.on('error', reject);
  });
}

// ---- 数据层 ----
async function getTweetBase(id) {
  const cached = cacheGet(baseCache, id);
  if (cached) return cached;
  if (basePending.has(id)) return basePending.get(id);
  const job = (async () => {
    const status = await fetchTweetStatus(id);
    const payload = normalize(status);
    cacheSet(baseCache, id, payload);
    return payload;
  })().finally(() => basePending.delete(id));
  basePending.set(id, job);
  return job;
}

async function getTweetFull(id, depth = 6) {
  const cached = cacheGet(fullCache, id);
  if (cached) return cached;
  if (fullPending.has(id)) return fullPending.get(id);
  const job = (async () => {
    const base = await getTweetBase(id);
    const normalized = { ...base, author: { ...base.author }, quote: base.quote ? { ...base.quote } : null };
    const jobs = [];
    if (shouldTranslate(normalized.text, normalized.lang)) {
      jobs.push(translate(normalized.text)
        .then((translation) => { normalized.translation = translation; })
        .catch((e) => console.warn(`[xpost] 翻译失败 ${id}：${e.message}`)));
    }
    if (normalized.quote?.id) {
      jobs.push(
        enrichQuoteChain(normalized, { depth: 3, budgetMs: 6000 })
          .then(() => translateQuoteTree(normalized))
          .catch((e) => console.warn(`[xpost] 引用链解析失败：${e.message}`)),
      );
    }
    if (normalized.replyingTo?.id && depth > 0) {
      jobs.push(getTweetFull(normalized.replyingTo.id, depth - 1)
        .then((parent) => { normalized.parent = parent; })
        .catch((e) => console.warn(`[xpost] 父帖解析失败：${e.message}`)));
    }
    await Promise.all(jobs);
    cacheSet(fullCache, id, normalized);
    return normalized;
  })().finally(() => fullPending.delete(id));
  fullPending.set(id, job);
  return job;
}

async function translateQuoteTree(tweet, depth = 3) {
  const tasks = [];
  let cursor = tweet?.quote;
  for (let level = 0; cursor && level < depth; level++) {
    const node = cursor;
    if (node.text?.trim() && !node.translation && shouldTranslate(node.text, node.lang)) {
      tasks.push(translate(node.text)
        .then((translation) => { if (translation) node.translation = translation; })
        .catch(() => {}));
    }
    cursor = node.quote;
  }
  await Promise.all(tasks);
}


function needsMore(tweet) {
  return (!tweet.translation && shouldTranslate(tweet.text, tweet.lang))
    || !!tweet.quote?.id
    || !!tweet.replyingTo;
}

// ---- 解析 ID ----
function parseId(raw) {
  const match = /\/status\/(\d+)/.exec(raw) || /^(\d{5,})$/.exec(raw.trim());
  return match ? match[1] : null;
}

function parseArticleId(raw) {
  const match = /\/i\/article\/(\d{5,})/.exec(raw);
  return match ? match[1] : null;
}

// ---- 响应工具 ----
function sendJson(res, status, value) {
  const body = Buffer.from(JSON.stringify(value));
  res.writeHead(status, { 'content-type': 'application/json; charset=utf-8', 'content-length': body.length });
  res.end(body);
}

function sendText(res, status, value, type = 'text/plain; charset=utf-8') {
  const body = Buffer.from(String(value));
  res.writeHead(status, { 'content-type': type, 'content-length': body.length });
  res.end(body);
}

function sendError(res, status, code, message) {
  if (res.headersSent) return res.destroy();
  sendJson(res, status, { error: { code, message } });
}

function sendInlinePending(res, head = false) {
  const body = Buffer.from(INLINE_PENDING_HTML);
  res.writeHead(200, {
    'content-type': 'text/html; charset=utf-8',
    'content-length': body.length,
    'cache-control': 'no-store',
  });
  res.end(head ? undefined : body);
}

function sendJsonEtag(req, res, value) {
  const body = Buffer.from(JSON.stringify(value));
  const etag = `"${crypto.createHash('sha1').update(body).digest('hex').slice(0, 16)}"`;
  if (req.headers['if-none-match'] === etag) {
    res.writeHead(304, { etag, 'cache-control': 'no-cache' });
    return res.end();
  }
  res.writeHead(200, { 'content-type': 'application/json; charset=utf-8', 'content-length': body.length, etag, 'cache-control': 'no-cache' });
  res.end(body);
}

const rateBuckets = new Map();

/** 简单固定窗口限流；RATE_LIMIT_DISABLED=1 时关闭（测试用）。 */
function rateLimited(req, res, limit, scope, windowMs = 60_000) {
  if (process.env.RATE_LIMIT_DISABLED === '1') return false;
  const ip = String(req.headers['x-forwarded-for'] ?? '').split(',')[0].trim()
    || req.socket.remoteAddress || 'unknown';
  const key = `${scope}:${ip}`;
  const now = Date.now();
  let bucket = rateBuckets.get(key);
  if (!bucket || now - bucket.start > windowMs) {
    bucket = { start: now, count: 0 };
    rateBuckets.set(key, bucket);
  }
  bucket.count += 1;
  if (bucket.count > limit) {
    const retry = Math.max(1, Math.ceil((bucket.start + windowMs - now) / 1000));
    res.writeHead(429, { 'content-type': 'application/json; charset=utf-8', 'retry-after': String(retry) });
    res.end(JSON.stringify({ error: { code: 'RATE_LIMITED', message: '请求过于频繁，请稍后再试' } }));
    return true;
  }
  if (rateBuckets.size > 5000) rateBuckets.clear();
  return false;
}

const STATIC_TYPES = { '.html': 'text/html; charset=utf-8', '.js': 'text/javascript; charset=utf-8', '.mjs': 'text/javascript; charset=utf-8', '.css': 'text/css; charset=utf-8', '.svg': 'image/svg+xml', '.png': 'image/png', '.ico': 'image/x-icon' };

function serveStatic(res, relative, immutable = false) {
  const file = path.resolve(PUBLIC_DIR, relative);
  const rel = path.relative(PUBLIC_DIR, file);
  if (!rel || rel.startsWith('..') || path.isAbsolute(rel)) return false;
  let body;
  try {
    body = fs.readFileSync(file);
  } catch {
    return false;
  }
  const type = STATIC_TYPES[path.extname(file)] ?? 'application/octet-stream';
  if (type.startsWith('text/html')) body = Buffer.from(body.toString('utf8').replaceAll('__BUILD__', BUILD));
  res.writeHead(200, {
    'content-type': type,
    'content-length': body.length,
    'cache-control': immutable ? 'public, max-age=86400' : 'no-cache',
  });
  res.end(body);
  return true;
}

// ---- 路由处理 ----
async function handleTweetJson(req, res, url, quick) {
  let id = parseId(url.searchParams.get('url') ?? '');
  if (!id) {
    const articleId = parseArticleId(url.searchParams.get('url') ?? '');
    if (articleId) id = await resolveArticleTweetId(articleId);
  }
  if (!id) return sendError(res, 400, 'INVALID_URL', '无法识别推文链接');
  try {
    if (quick) {
      const base = await getTweetBase(id);
      const pending = needsMore(base);
      if (pending) getTweetFull(id).catch(() => {});
      return sendJsonEtag(req, res, pending ? { ...base, translationPending: true } : base);
    }
    return sendJsonEtag(req, res, await getTweetFull(id));
  } catch (e) {
    sendError(res, e.status ?? 502, e.code ?? 'TWEET_FAILED', e.message ?? '解析失败');
  }
}

function isBot(req) {
  const ua = String(req.headers['user-agent'] ?? '');
  return /bot|crawler|spider|slurp|embed|preview|telegram|twitter|facebook|discord|whatsapp|slack|linkedin|meta-externalagent|curl|wget|python-requests|java|okhttp|go-http/i.test(ua);
}

async function handleTweetPage(req, res, id) {
  const botLike = isBot(req);
  if (!botLike) {
    // 浏览器：壳 + 客户端脚本秒开
    if (serveStatic(res, 'tweet.html')) return;
    return sendError(res, 500, 'NO_SHELL', '页面缺失');
  }
  let tweet = null;
  try {
    tweet = await Promise.race([
      getTweetFull(id),
      new Promise((resolve) => setTimeout(() => resolve(null), BOT_FULL_TIMEOUT_MS)),
    ]);
  } catch (e) {
    if (e.status === 404) return sendText(res, 404, '推文不存在或不可见');
  }
  if (!tweet) {
    tweet = await getTweetBase(id).catch(() => null);
  }
  if (!tweet) {
    sendText(res, 202, '<!doctype html><html lang="zh-CN" data-theme="dark" style="color-scheme:only dark;background:#0a0a0a;color:#e7e9ea"><head><meta charset="utf-8"><meta name="color-scheme" content="dark"><meta name="theme-color" content="#0a0a0a"><link rel="stylesheet" href="/style.css?v=dark-only"><meta http-equiv="refresh" content="3"><title>正在解析…</title></head><body class="page iv-shell"><p>正在解析帖子，请稍候…</p></body></html>', 'text/html; charset=utf-8');
    return;
  }
  const hasPostImage = (tweet.media ?? []).some((item) => item?.type === 'photo' || item?.thumb);
  let card = cardGet(id);
  if (!hasPostImage && !card) {
    const pending = ensureCard(id).catch(() => null);
    card = await Promise.race([
      pending,
      new Promise((resolve) => setTimeout(() => resolve(null), 1200)),
    ]);
    pending.catch(() => {});
  }
  const body = Buffer.from(renderTweetPage({ headers: req.headers }, tweet, card).replaceAll('__BUILD__', BUILD));
  res.writeHead(200, {
    'content-type': 'text/html; charset=utf-8',
    'content-length': body.length,
    'cache-control': 'no-cache',
  });
  res.end(body);
}

function httpsGet(target, headers, timeout, family = 4, redirects = 0) {
  return new Promise((resolve, reject) => {
    if (redirects > 3) return reject(new Error('重定向过多'));
    let parsed;
    try { parsed = new URL(target); } catch { return reject(new Error('无效上游地址')); }
    if (!allowedMediaUrl(parsed.href)) return reject(new Error('不允许的上游地址'));
    const request = (parsed.protocol === 'http:' ? http : https).request(parsed, { headers, timeout, family }, (upstream) => {
      const status = upstream.statusCode ?? 0;
      if ([301, 302, 303, 307, 308].includes(status) && upstream.headers.location) {
        upstream.resume();
        let next;
        try { next = new URL(upstream.headers.location, target).href; } catch { return reject(new Error('无效重定向')); }
        httpsGet(next, headers, timeout, family, redirects + 1).then(resolve, reject);
        return;
      }
      resolve(upstream);
    });
    request.on('timeout', () => request.destroy(new Error('上游超时')));
    request.on('error', (error) => {
      if (family === 4) httpsGet(target, headers, timeout, 0, redirects).then(resolve, reject);
      else reject(error);
    });
    request.end();
  });
}

async function fetchAllowedMedia(target, options = {}, redirects = 0) {
  if (!allowedMediaUrl(target)) throw new Error('不允许的上游地址');
  if (redirects > 3) throw new Error('重定向过多');
  const response = await fetch(target, { ...options, redirect: 'manual' });
  if ([301, 302, 303, 307, 308].includes(response.status) && response.headers.get('location')) {
    await response.body?.cancel?.().catch?.(() => {});
    const next = new URL(response.headers.get('location'), target).href;
    return fetchAllowedMedia(next, options, redirects + 1);
  }
  return response;
}

async function handleMedia(req, res, url, kind) {
  const target = url.searchParams.get('u');
  if (!target) return sendError(res, 400, 'MISSING_URL', '缺少 u 参数');
  if (!allowedMediaUrl(target)) return sendError(res, 403, 'HOST_NOT_ALLOWED', '不允许代理该域名');
  const upstreamHeaders = {
    'user-agent': 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36',
    referer: 'https://x.com/',
    accept: '*/*',
    'accept-language': 'en-US,en;q=0.9',
  };
  if (req.headers.range) upstreamHeaders.range = req.headers.range;

  if (kind === 'hls' && /\.m3u8($|\?)/i.test(target)) {
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 30_000);
    try {
      const upstream = await fetchAllowedMedia(target, { headers: upstreamHeaders, signal: controller.signal });
      if (!upstream.ok) return sendError(res, 502, 'UPSTREAM_FAILED', `上游 HTTP ${upstream.status}`);
      const text = await upstream.text();
      const rewrite = (value) => {
        try { return `/api/hls?u=${encodeURIComponent(new URL(value, target).href)}`; } catch { return value; }
      };
      const rewritten = text.split('\n').map((line) => {
        const trimmed = line.trim();
        if (!trimmed) return line;
        if (trimmed.startsWith('#')) return line.replace(/URI="([^"]+)"/g, (_, uri) => `URI="${rewrite(uri)}"`);
        return rewrite(trimmed);
      }).join('\n');
      const body = Buffer.from(rewritten);
      res.writeHead(200, { 'content-type': 'application/vnd.apple.mpegurl', 'cache-control': 'no-store', 'content-length': body.length });
      return res.end(body);
    } catch (e) {
      return sendError(res, 502, 'UPSTREAM_FAILED', `上游请求失败：${e.message}`);
    } finally {
      clearTimeout(timer);
    }
  }

  let upstream;
  try {
    upstream = await httpsGet(target, upstreamHeaders, kind === 'hls' ? 30_000 : 120_000);
  } catch (e) {
    return sendError(res, 502, 'UPSTREAM_FAILED', `上游请求失败：${e.message}`);
  }
  const status = upstream.statusCode ?? 0;
  if (status !== 200 && status !== 206) {
    upstream.resume();
    return sendError(res, 502, 'UPSTREAM_FAILED', `上游 HTTP ${status}`);
  }
  const headers = {
    'content-type': upstream.headers['content-type'] ?? 'application/octet-stream',
    'accept-ranges': upstream.headers['accept-ranges'] ?? 'bytes',
    'cache-control': 'public, max-age=3600',
  };
  for (const name of ['content-length', 'content-range']) {
    if (upstream.headers[name]) headers[name] = upstream.headers[name];
  }
  res.writeHead(status, headers);
  if (req.method === 'HEAD') {
    upstream.destroy();
    return res.end();
  }
  upstream.on('error', () => res.destroy());
  upstream.pipe(res);
  res.on('close', () => upstream.destroy());
}

async function handleImage(req, res, url) {
  const target = url.searchParams.get('u');
  if (!target) return sendError(res, 400, 'MISSING_URL', '缺少 u 参数');
  if (!allowedMediaUrl(target)) return sendError(res, 403, 'HOST_NOT_ALLOWED', '不允许代理该域名');
  const hit = proxyCacheGet(target);
  if (hit) {
    res.writeHead(200, {
      'content-type': hit.type,
      'content-length': hit.buffer.length,
      'cache-control': 'public, max-age=604800',
      'x-proxy-cache': 'HIT',
    });
    return res.end(req.method === 'HEAD' ? undefined : hit.buffer);
  }
  let upstream = null;
  try {
    for (const alt of imageAlternatives(target)) {
      try {
        const candidate = await fetchAllowedMedia(alt, { signal: AbortSignal.timeout(IMAGE_FETCH_TIMEOUT) });
        const candidateType = candidate.headers.get('content-type') ?? '';
        if (candidate.ok && /^image\/(?:jpeg|jpg|png|gif|webp|avif|heic)/i.test(candidateType)) {
          upstream = candidate;
          break;
        }
        await candidate.body?.cancel();
      } catch { /* 尝试下一个备选地址 */ }
    }
    if (!upstream) {
      res.writeHead(200, {
        'content-type': 'image/png',
        'content-length': PLACEHOLDER_IMAGE.length,
        'cache-control': 'no-store',
        'x-image-fallback': 'placeholder',
      });
      return res.end(req.method === 'HEAD' ? undefined : PLACEHOLDER_IMAGE);
    }
    const type = upstream.headers.get('content-type') ?? 'image/jpeg';
    const headers = {
      'content-type': type,
      'cache-control': 'public, max-age=604800',
      'x-proxy-cache': 'MISS',
    };
    const len = upstream.headers.get('content-length');
    if (len) headers['content-length'] = len;
    res.writeHead(200, headers);
    if (req.method === 'HEAD') {
      await upstream.body?.cancel();
      return res.end();
    }
    if (!upstream.body) {
      const buf = Buffer.from(await upstream.arrayBuffer());
      proxyCacheSet(target, buf, type);
      return res.end(buf);
    }
    const chunks = [];
    let total = 0;
    let collect = true;
    const capture = new PassThrough();
    capture.on('data', (chunk) => {
      if (!collect) return;
      total += chunk.length;
      if (total > IMAGE_PROXY_MAX_BYTES) {
        collect = false;
        chunks.length = 0;
        capture.destroy(new Error('图片超过大小上限'));
        return;
      }
      if (total > PROXY_ITEM_MAX) {
        collect = false;
        chunks.length = 0;
      } else chunks.push(chunk);
    });
    await pipeline(Readable.fromWeb(upstream.body), capture, res);
    if (collect && chunks.length) proxyCacheSet(target, Buffer.concat(chunks), type);
  } catch (e) {
    if (!res.headersSent) sendError(res, 502, 'UPSTREAM_FAILED', `图片下载失败：${e.message}`);
    else res.destroy();
  }
}

// ---- 服务器 ----
const server = http.createServer(async (req, res) => {
  req.on('error', () => { /* 客户端中断不抛出 */ });
  res.on('error', () => { /* 写失败不抛出 */ });
  let url;
  let pathname;
  try {
    url = new URL(req.url ?? '/', 'http://localhost');
    pathname = decodeURIComponent(url.pathname);
  } catch {
    return sendError(res, 400, 'BAD_URL', '无效请求地址');
  }

  try {
    if (pathname === '/api/health') return sendJson(res, 200, { ok: true, name: 'XPost', uptime: Math.round(process.uptime()), build: BUILD, cardReady: cardRendererReady });
    if (pathname === '/api/version') {
      return sendJson(res, 200, { ok: true, name: 'XPost', version: PKG.version, build: BUILD, startedAt: STARTED_AT, node: process.version });
    }
    if (pathname === '/tg/webhook' && req.method === 'POST') {
      if (!TG_TOKEN || req.headers['x-telegram-bot-api-secret-token'] !== webhookSecret(TG_TOKEN)) {
        return sendError(res, 401, 'UNAUTHORIZED', '无效 webhook secret');
      }
      const raw = await readBody(req, 1024 * 1024);
      res.writeHead(200, { 'content-type': 'text/plain; charset=utf-8' });
      res.end('ok');
      try {
        const update = JSON.parse(raw.toString('utf8'));
        if (update?.callback_query) {
          handleCallbackQuery({ token: TG_TOKEN, base: ASSET_BASE, update, ensureCard, remember: rememberTweet }).catch((e) => {
            console.warn(`[telegram] callback failed: ${e.message}`);
          });
        } else if (update?.chosen_inline_result) {
          handleChosenInlineResult({ token: TG_TOKEN, base: ASSET_BASE, update, ensureCard, remember: rememberTweet }).catch((e) => {
            console.warn(`[telegram] chosen failed: ${e.message}`);
          });
        } else if (update?.inline_query) {
          handleInlineUpdate({ token: TG_TOKEN, base: ASSET_BASE, update, ensureCard, cardGet }).catch((e) => {
            console.warn(`[telegram] inline failed: ${e.message}`);
          });
        } else if (update?.message) {
          handleMessageUpdate({ token: TG_TOKEN, base: ASSET_BASE, update, ensureCard }).catch((e) => {
            console.warn(`[telegram] message failed: ${e.message}`);
          });
        }
      } catch { /* 忽略非法 JSON */ }
      return;
    }

    if (pathname === '/api/tweet') {
      if (rateLimited(req, res, TWEET_RATE_LIMIT, 'tweet')) return;
      return handleTweetJson(req, res, url, url.searchParams.get('quick') === '1');
    }

    const cardMatch = /^\/api\/card\/(\d{1,20})$/.exec(pathname);
    if (cardMatch) {
      const id = cardMatch[1];
      if (req.method === 'GET' || req.method === 'HEAD') {
        if (rateLimited(req, res, 60, 'cardget')) return;
        const card = await ensureCard(id);
        if (!card) return sendError(res, 404, 'CARD_NOT_FOUND', '导出图不存在');
        const image = url.searchParams.get('cover') === '1'
          ? ((await cardCover(id, card).catch(() => null)) ?? card)
          : card;
        res.writeHead(200, {
          'content-type': image.type,
          'content-length': image.buffer.length,
          'cache-control': 'public, max-age=300',
          etag: `"${crypto.createHash('sha1').update(image.buffer).digest('hex').slice(0, 16)}"`,
        });
        return res.end(req.method === 'HEAD' ? undefined : image.buffer);
      }
      if (req.method === 'POST') {
        if (rateLimited(req, res, 30, 'card')) return;
        const type = String(req.headers['content-type'] ?? '').split(';')[0].trim();
        if (type !== 'image/png' && type !== 'image/jpeg') {
          req.resume();
          return sendError(res, 415, 'UNSUPPORTED_TYPE', '仅支持 PNG/JPEG');
        }
        try {
          const buffer = await readBody(req, 8 * 1024 * 1024);
          if (!buffer.length) return sendError(res, 400, 'EMPTY_CARD', '导出图为空');
          const isPng = buffer.length >= 8 && buffer.subarray(0, 8).equals(Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]));
          const isJpeg = buffer.length >= 3 && buffer[0] === 0xFF && buffer[1] === 0xD8 && buffer[2] === 0xFF;
          if ((type === 'image/png' && !isPng) || (type === 'image/jpeg' && !isJpeg)) {
            return sendError(res, 415, 'UNSUPPORTED_TYPE', '图片内容与声明的类型不符');
          }
          const width = Number(url.searchParams.get('w')) || 0;
          const height = Number(url.searchParams.get('h')) || 0;
          await cardSet(id, buffer, type, width, height);
          return sendJson(res, 200, { ok: true, width, height, bytes: buffer.length });
        } catch (e) {
          return sendError(res, e.status ?? 400, 'CARD_UPLOAD_FAILED', e.message);
        }
      }
      req.resume();
      return sendError(res, 405, 'METHOD_NOT_ALLOWED', '不支持的方法');
    }
    if (pathname === '/api/img') {
      if (rateLimited(req, res, 300, 'img')) return;
      return handleImage(req, res, url);
    }
    if (pathname === '/api/video' || pathname === '/api/hls') {
      if (rateLimited(req, res, 120, 'media')) return;
      return handleMedia(req, res, url, pathname === '/api/hls' ? 'hls' : 'video');
    }

    if ((req.method === 'GET' || req.method === 'HEAD') && (pathname === '/' || pathname === '/index.html')) {
      if (serveStatic(res, 'index.html')) return;
      return sendError(res, 500, 'NO_INDEX', '入口页缺失');
    }
    if ((req.method === 'GET' || req.method === 'HEAD') && pathname.startsWith('/assets/')) {
      if (serveStatic(res, pathname.slice(1), true)) return;
      return sendError(res, 404, 'NOT_FOUND', '资源不存在');
    }
    if ((req.method === 'GET' || req.method === 'HEAD') && (pathname === '/tweet.js' || pathname === '/style.css')) {
      if (serveStatic(res, pathname.slice(1))) return;
      return sendError(res, 404, 'NOT_FOUND', '资源不存在');
    }

    // inline 首条消息的稳定占位页：/〰（兼容旧 /～ 与编码形式）
    if ((req.method === 'GET' || req.method === 'HEAD')
      && (pathname === '/〰' || pathname === '/%E3%80%B0'
        || pathname === '/～' || pathname === '/%EF%BD%9E')) {
      return sendInlinePending(res, req.method === 'HEAD');
    }

    // 公共帖子路径：/:user/status/:id
    const match = /^\/([A-Za-z0-9_]{1,20})\/status\/(\d{1,20})$/.exec(pathname);
    if (match) return handleTweetPage(req, res, match[2]);

    const articleMatch = /^\/i\/article\/(\d{1,20})$/.exec(pathname);
    if (articleMatch) {
      const tweetId = await resolveArticleTweetId(articleMatch[1]);
      if (!tweetId) return sendError(res, 404, 'ARTICLE_NOT_FOUND', '长文章不存在或暂时无法解析');
      return handleTweetPage(req, res, tweetId);
    }

    return sendError(res, 404, 'NOT_FOUND', `找不到：${pathname}`);
  } catch (e) {
    console.error(`[xpost] ${req.method} ${pathname} 失败：${e?.stack ?? e}`);
    if (!res.headersSent) sendError(res, 500, 'INTERNAL', '服务器内部错误');
    else res.destroy();
  }
});

server.on('clientError', (error, socket) => {
  if (socket.writable) socket.end('HTTP/1.1 400 Bad Request\r\n\r\n');
});

process.on('uncaughtException', (error) => {
  console.error(`[xpost] uncaught: ${error?.stack ?? error}`);
});
process.on('unhandledRejection', (error) => {
  console.error(`[xpost] unhandled rejection: ${error?.stack ?? error}`);
});

server.listen(PORT, HOST, () => {
  console.log(`[xpost] 已启动：http://${HOST}:${PORT}`);
  renderServerCard({ id: 'probe', text: 'card renderer probe', author: {} }, `http://127.0.0.1:${PORT}`)
    .then((buf) => {
      cardRendererReady = Buffer.isBuffer(buf) && buf.subarray(1, 4).toString() === 'PNG';
      console.log(cardRendererReady ? '[card] renderer ready' : '[card] renderer unavailable');
    })
    .catch(() => console.warn('[card] renderer unavailable'));
});
  if (TG_TOKEN && TG_BASE) {
    setWebhook({
      token: TG_TOKEN,
      base: TG_BASE,
      secret: webhookSecret(TG_TOKEN),
      dropPendingUpdates: ['1', 'true'].includes(String(process.env.CLOADY_DROP_PENDING_UPDATES ?? '').trim().toLowerCase()),
    })
      .then(() => console.log('[telegram] webhook configured'))
      .catch((e) => console.warn(`[telegram] webhook setup failed: ${e.message}`));
  }

for (const signal of ['SIGINT', 'SIGTERM']) {
  process.on(signal, () => {
    server.close(() => process.exit(0));
    setTimeout(() => process.exit(0), 2000).unref();
  });
}
