// XPost 核心测试：OG 卡片、quick/full 接口、ETag、回退、限流、翻译防泄漏。
import assert from 'node:assert/strict';
import { test, before, after } from 'node:test';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import { fileURLToPath } from 'node:url';
import { renderTweetPage } from '../lib/page.js';
import { normalize } from '../lib/twitter.js';
import { buildRichMessageHtml } from '../lib/rich-message.js';
import { pickProgressStyle, progressText } from '../lib/progress.js';
import {
  parseInlineQuery, parseInlineRequest, buildProgressResult, webhookSecret, webhookConfig,
  setWebhook, handleInlineUpdate, handleChosenInlineResult, handleCallbackQuery, handleMessageUpdate,
} from '../lib/telegram.js';
import { startMockUpstream, getFreePort } from './mock-upstream.mjs';
import {
  collectPackageFiles, createS3VolumeClient, DEFAULT_PROVIDER_STORE_PATH, dropPendingUpdatesEnabled,
  findProviderVolume, goBuildId, hashPackageFiles, normalizeContainerPath, packageInclude,
  planProviderMigration, providerBackupEntries, providerStoreWithinMount, providerVolumeObjectKey,
  readProviderBackup, requireProviderBackupFiles, resolveProviderMigrationPaths, resolveProviderStorePath,
  restoreProviderBackup, sha256Hex, signS3Request, verifyProviderBackup,
} from '../scripts/deploy-lib.mjs';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

let PORT = 0;
let server;
let mock;
const B = () => `http://127.0.0.1:${PORT}`;

const finalEdit = (calls) => [...calls].reverse().find((call) =>
  call.method === 'editMessageText' && call.payload?.rich_message?.html);

async function waitForServer(base) {
  for (let i = 0; i < 40; i++) {
    try {
      const response = await fetch(`${base}/api/health`);
      if (response.ok) return;
    } catch { /* retry */ }
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  throw new Error('服务未启动');
}

function serverEnv(extra = {}) {
  return {
    ...process.env,
    PORT: String(PORT),
    FXTWITTER_BASE: mock.base,
    VXTWITTER_BASE: mock.base,
    FXTWITTER_FALLBACK_BASE: mock.base,
    TRANSLATE_BASE: `${mock.base}/v1`,
    RATE_LIMIT_DISABLED: '1',
    ...extra,
  };
}

function localBuild() {
  const hash = crypto.createHash('sha256');
  for (const file of ['server.js', 'lib/twitter.js', 'lib/translate.js', 'lib/page.js', 'lib/media-urls.js', 'lib/telegram.js', 'lib/rich-message.js', 'lib/image-host.js', 'lib/server-card.js', 'lib/card-worker.js', 'public/tweet.js', 'public/style.css', 'public/tweet.html', 'public/index.html', 'package.json', 'package-lock.json', 'assets/fonts/NotoSansSC.ttf']) {
    hash.update(fs.readFileSync(path.join(ROOT, file)));
  }
  return hash.digest('hex').slice(0, 12);
}

before(async () => {
  mock = await startMockUpstream();
  try {
    const dir = path.join(ROOT, 'data', 'cards');
    for (const name of fs.readdirSync(dir)) fs.unlinkSync(path.join(dir, name));
  } catch { /* 首次运行目录不存在 */ }
  PORT = await getFreePort();
  server = spawn(process.execPath, ['server.js'], { env: serverEnv(), stdio: 'ignore' });
  await waitForServer(B());
});

after(() => {
  server.kill();
  mock.server.close();
});

test('健康检查、版本标记与入口页', async () => {
  const health = await (await fetch(`${B()}/api/health`)).json();
  assert.equal(health.ok, true);
  assert.equal(health.build, localBuild());

  const version = await (await fetch(`${B()}/api/version`)).json();
  assert.equal(version.build, localBuild());
  assert.match(version.startedAt, /^\d{4}-\d{2}-\d{2}T/);

  const home = await fetch(`${B()}/`);
  assert.equal(home.status, 200);
  const html = await home.text();
  assert.match(html, /color-scheme: only dark/);
  assert.match(html, /<meta name="color-scheme" content="dark">/);
  assert.match(html, /background: #000000/);
});

test('quick 接口秒回基础数据', async () => {
  const data = await (await fetch(`${B()}/api/tweet?quick=1&url=/alice/status/100`)).json();
  assert.equal(data.id, '100');
  assert.equal(data.author.screenName, 'alice');
  assert.equal(data.parent, null);
});

test('full 接口补全翻译、引用与完整父帖链', async () => {
  const data = await (await fetch(`${B()}/api/tweet?url=/alice/status/100`)).json();
  assert.ok(data.translation);
  assert.ok(data.quote?.translation);
  assert.equal(data.parent?.id, '99');
  assert.equal(data.parent?.parent?.id, '98');
  assert.equal(data.poll?.options?.length, 2);
  assert.equal(data.article?.title, 'Deep dive article');
  assert.equal(data.communityNote?.text, 'Community context note text.');
});

test('ETag 命中返回 304', async () => {
  const first = await fetch(`${B()}/api/tweet?url=/alice/status/100`);
  assert.equal(first.status, 200);
  const etag = first.headers.get('etag');
  assert.ok(etag);
  const second = await fetch(`${B()}/api/tweet?url=/alice/status/100`, { headers: { 'if-none-match': etag } });
  assert.equal(second.status, 304);
  assert.equal((await second.text()).length, 0);
});

test('机器人 OG 卡片完整', async () => {
  const res = await fetch(`${B()}/alice/status/100`, { headers: { 'user-agent': 'Twitterbot/1.0', accept: '*/*' } });
  assert.equal(res.status, 200);
  const html = await res.text();
  for (const meta of ['og:title', 'og:description', 'og:image', 'twitter:card', 'iv-body', 'data-iv-title', 'color-scheme: only dark', 'background: #0a0a0a', `href="/style.css?v=${localBuild()}"`, 'class="iv-body card"']) {
    assert.ok(html.includes(meta), `应包含 ${meta}`);
  }

  assert.doesNotMatch(html, /在 X 上查看这条帖子/);
});

test('多图帖子 OG 摘要带媒体数量，标题仅包含作者', async () => {
  const res = await fetch(`${B()}/cam/status/200`, { headers: { 'user-agent': 'Twitterbot/1.0', accept: '*/*' } });
  const html = await res.text();
  const desc = (html.match(/og:description" content="([^"]*)"/) || [])[1] ?? '';
  assert.match(desc, /^\[多图 x4\]/);
  const title = (html.match(/<title>([^<]*)/) || [])[1] ?? '';
  assert.match(title, /@cam\)$/);
});

test('OG 预览先显示作者和译文，引用沿用同格式并排在正文后', () => {
  const bodyTranslation = `正文译文第一段\n${'正文译文需要完整保留。'.repeat(40)}`;
  const quoteTranslation = `引用译文第一段\n${'引用译文也需要完整保留。'.repeat(20)}`;
  const html = renderTweetPage({ headers: { host: 'preview.test' } }, {
    id: '1',
    author: { name: 'Alice', screenName: 'alice_1' },
    text: 'Original text',
    translation: bodyTranslation,
    media: [{ type: 'photo', url: 'https://pbs.twimg.com/media/photo.jpg' }],
    quote: {
      id: '99',
      author: { name: 'Bob', screenName: 'bob_2' },
      text: 'Quoted text',
      translation: quoteTranslation,
    },
  });
  const meta = (key) => html.match(new RegExp(`<meta (?:property|name)="${key}" content="([^"]*)"`))?.[1];
  const title = 'Alice (@alice_1)';
  const description = `[图片] ${bodyTranslation}\n\n原文：Original text\n➥  Bob (@bob_2)\n${quoteTranslation}\n\n原文：Quoted text`;
  assert.equal(meta('og:title'), title);
  assert.equal(meta('twitter:title'), title);
  assert.equal(meta('og:description'), description);
  assert.equal(meta('twitter:description'), description);
  const articleBody = html.match(/<article[^>]*>([\s\S]*)<\/article>/)?.[1] ?? '';
  assert.doesNotMatch(articleBody, /<h1>Alice<\/h1>/, '正文不应重复标题中的作者');
  assert.doesNotMatch(articleBody, /Alice \(@alice_1\)/, '正文不应重复标题中的作者 ID');
  assert.match(html, /<h2>引用<\/h2>\s*<h3>Bob<\/h3>\s*<div class="quote-id">\(@bob_2\)<\/div>/);
  assert.match(meta('og:description'), /Original text/, '正文应保留原文');
  assert.match(html, /<section class="iv-text"><p>Original text<br><br>译文：正文译文第一段/);
  assert.ok(!html.includes('<section class="iv-text"><p>[图片]'), '解析页面不显示多图标记');
});

test('长文章链接可解析并输出全文预览', async () => {
  const data = await (await fetch(`${B()}/api/tweet?url=${encodeURIComponent('https://x.com/i/article/88880001')}`)).json();
  assert.equal(data.id, '800');
  assert.equal(data.article.title, '努力工作的代价');
  assert.equal(data.article.url, 'https://x.com/i/article/88880001');
  assert.ok(data.article.body.some((block) => block.text.includes('第一段正文')), '缺少文章正文');
  assert.ok(data.article.body.some((block) => block.type === 'quote'), '缺少文章引用块');

  const page = await (await fetch(`${B()}/i/article/88880001`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  assert.match(page, /努力工作的代价/);
  assert.match(page, /在 X 阅读全文/);
  assert.match(page, /https:\/\/x\.com\/i\/article\/88880001/);
});

test('仅真实引用关系显示引用区块', () => {
  const html = renderTweetPage({ headers: { host: 'preview.test' } }, {
    id: '2',
    author: { name: 'Alice', screenName: 'alice_1' },
    text: 'hello',
    quote: { author: { name: 'Ghost' }, text: 'not linked' },
  });
  assert.ok(!html.includes('iv-quote'));
  assert.doesNotMatch(html, /og:description" content="[^"]*引用/);
});

test('翻译不泄漏提示词', async () => {
  const data = await (await fetch(`${B()}/api/tweet?url=/alice/status/100`)).json();
  assert.ok(data.translation, '英文帖应有译文');
  assert.doesNotMatch(data.translation, /你是一名翻译引擎|只输出译文|不要解释/);
});

test('域名白名单拒绝外域代理', async () => {
  const res = await fetch(`${B()}/api/img?u=${encodeURIComponent('https://example.com/a.jpg')}`);
  assert.equal(res.status, 403);
});

test('inline 稳定占位页 /〰 返回暗色生成中页面且 no-store', async () => {
  for (const path of ['/〰', '/%E3%80%B0', '/～', '/%EF%BD%9E']) {
    const res = await fetch(`${B()}${path}`);
    assert.equal(res.status, 200);
    assert.match(res.headers.get('content-type'), /^text\/html; charset=utf-8$/);
    assert.equal(res.headers.get('cache-control'), 'no-store');
    const html = await res.text();
    assert.match(html, /正在生成文章…/);
    assert.match(html, /<meta name="robots" content="noindex">/);
    assert.match(html, /<meta property="og:title" content="正在生成文章…">/);
    assert.match(html, /<meta property="og:description" content="XPost 正在整理这条推文/);
    assert.match(html, /background: #0b0f14/);
  }
  const head = await fetch(`${B()}/%E3%80%B0`, { method: 'HEAD' });
  assert.equal(head.status, 200);
  assert.equal(head.headers.get('cache-control'), 'no-store');
  assert.equal(await head.text(), '');
});

test('有帖子图片时预览优先首图，无图片帖使用导出图', async () => {
  const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');
  for (const id of ['100', '98']) {
    const upload = await fetch(`${B()}/api/card/${id}?w=1080&h=748`, {
      method: 'POST',
      headers: { 'content-type': 'image/png' },
      body: png,
    });
    assert.equal(upload.status, 200);
  }
  const served = await fetch(`${B()}/api/card/98`);
  assert.equal(served.status, 200);
  assert.equal(served.headers.get('content-type'), 'image/png');
  assert.deepEqual(Buffer.from(await served.arrayBuffer()), png);

  const withMedia = await (await fetch(`${B()}/alice/status/100`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  assert.match(withMedia, /property="og:image" content="http:\/\/127\.0\.0\.1:\d+\/api\/img\?u=/, '有帖子图片时应优先展示首图');
  assert.ok(withMedia.includes('property="og:title" content="Alice (@alice)"'), '标题为用户名空格用户ID');
  assert.match(withMedia, /property="og:description" content="\[图片\] [^"]+/, '描述以正文开头且不重复用户名');

  const mediaNoCard = await (await fetch(`${B()}/cam/status/200`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  assert.match(mediaNoCard, /property="og:image" content="http:\/\/127\.0\.0\.1:\d+\/api\/img\?u=/, '无导出图时回退帖子图片');

  const noMedia = await (await fetch(`${B()}/dave/status/98`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  assert.match(noMedia, /property="og:image" content="http:\/\/127\.0\.0\.1:\d+\/api\/card\/98\?v=\d+"/);
  assert.match(noMedia, /property="og:image:width" content="1080"/);
  assert.match(noMedia, /property="og:image:height" content="748"/);
  assert.match(noMedia, /property="og:description" content="简体中文译文：Grandparent post text\.[^"]*原文：Grandparent post text\./, '无图帖描述优先译文并保留原文');
});


test('中文纯文字帖首抓即出 HTML 且保持 UTF-8，卡片就绪后升级', async () => {
  const response = await fetch(`${B()}/alice/status/500`, { headers: { 'user-agent': 'Twitterbot/1.0' } });
  assert.equal(response.status, 200);
  const bytes = Buffer.from(await response.arrayBuffer());
  assert.equal(Number(response.headers.get('content-length')), bytes.length);
  const html = bytes.toString('utf8');
  assert.ok(html.includes('原来爱情公寓里那句“脑袋被床头柜撞傻了吧”是句黄梗啊'), '中文正文未损坏');
  assert.doesNotMatch(html, /\uFFFD/, '响应包含 Unicode 替换字符');
  assert.doesNotMatch(html, /v=pending/, '不应输出长轮询地址');

  const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');
  const upload = await fetch(`${B()}/api/card/500?w=1080&h=748`, { method: 'POST', headers: { 'content-type': 'image/png' }, body: png });
  assert.equal(upload.status, 200);
  const upgraded = await (await fetch(`${B()}/alice/status/500`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  assert.match(upgraded, /\/api\/card\/500\?v=\d+/, '卡片上传后未升级为导出图');
});
test('纯文本帖首抓即生成导出图作为 OG 图片', async () => {
  const html = await (await fetch(`${B()}/alice/status/600`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  assert.match(html, /property="og:image" content="http:\/\/127\.0\.0\.1:\d+\/api\/card\/600\?v=\d+"/, '首抓未生成导出图');
  assert.doesNotMatch(html, /v=pending/, '不应输出长轮询地址');

  const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');
  const upload = await fetch(`${B()}/api/card/600?w=1080&h=748`, { method: 'POST', headers: { 'content-type': 'image/png' }, body: png });
  assert.equal(upload.status, 200);

  const image = await fetch(`${B()}/api/card/600`);
  assert.equal(image.status, 200);
  assert.deepEqual(Buffer.from(await image.arrayBuffer()), png);
});

test('冷链接卡片端点快速返回服务端生成的 PNG', async () => {
  const base = await (await fetch(`${B()}/api/tweet?url=/alice/status/700`)).json();
  assert.ok(base.author.avatar, 'fixture 应含头像');
  const started = Date.now();
  const image = await fetch(`${B()}/api/card/700`);
  assert.equal(image.status, 200);
  assert.equal(image.headers.get('content-type') ?? '', 'image/png');
  const bytes = Buffer.from(await image.arrayBuffer());
  assert.equal(bytes.subarray(1, 4).toString(), 'PNG');
  assert.ok(bytes.length > 1000, '图片内容为空');
  assert.ok(Date.now() - started < 2000, '卡片端点仍在等待');
});
test('主上游失败时回退 fxtwitter.dpdns.org', async () => {
  const port = await getFreePort();
  const child = spawn(process.execPath, ['server.js'], {
    env: serverEnv({ PORT: String(port), FXTWITTER_BASE: 'http://127.0.0.1:1', VXTWITTER_BASE: 'http://127.0.0.1:1' }),
    stdio: 'ignore',
  });
  try {
    const base = `http://127.0.0.1:${port}`;
    await waitForServer(base);
    const data = await (await fetch(`${base}/api/tweet?quick=1&url=/alice/status/100`)).json();
    assert.equal(data.id, '100');
  } finally {
    child.kill();
  }
});

test('图片代理二次请求命中缓存', async () => {
  const target = `${mock.base}/profile_images/alice.jpg?cachetest=1`;
  const uri = `/api/img?u=${encodeURIComponent(target)}`;
  const first = await fetch(`${B()}${uri}`);
  await first.arrayBuffer();
  const second = await fetch(`${B()}${uri}`);
  await second.arrayBuffer();
  assert.equal(first.headers.get('x-proxy-cache'), 'MISS');
  assert.equal(second.headers.get('x-proxy-cache'), 'HIT');
});

test('速率限制返回 429', async () => {
  const port = await getFreePort();
  const env = serverEnv({ PORT: String(port), RATE_LIMIT_TWEET: '2' });
  delete env.RATE_LIMIT_DISABLED;
  const child = spawn(process.execPath, ['server.js'], { env, stdio: 'ignore' });
  try {
    const base = `http://127.0.0.1:${port}`;
    await waitForServer(base);
    const hit = () => fetch(`${base}/api/tweet?quick=1&url=/alice/status/100`);
    assert.equal((await hit()).status, 200);
    assert.equal((await hit()).status, 200);
    const limited = await hit();
    assert.equal(limited.status, 429);
    assert.equal((await limited.json()).error.code, 'RATE_LIMITED');
  } finally {
    child.kill();
  }
});

test('图片代理失败时返回占位图', async () => {
  const target = `${mock.base}/media/missing-placeholder-test.jpg`;
  const res = await fetch(`${B()}/api/img?u=${encodeURIComponent(target)}`);
  assert.equal(res.status, 200);
  assert.match(res.headers.get('content-type') ?? '', /image\/png/);
  assert.equal(res.headers.get('x-image-fallback'), 'placeholder');
});

test('卡片跨进程重启后仍可从磁盘恢复', async () => {
  const port = await getFreePort();
  const env = serverEnv({ PORT: String(port) });
  const base = `http://127.0.0.1:${port}`;
  const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');

  const first = spawn(process.execPath, ['server.js'], { env, stdio: 'ignore' });
  await waitForServer(base);
  assert.equal((await fetch(`${base}/api/card/777?w=1&h=1`, {
    method: 'POST', headers: { 'content-type': 'image/png' }, body: png,
  })).status, 200);
  const exited = new Promise((resolve) => first.once('exit', resolve));
  first.kill();
  await exited;

  const second = spawn(process.execPath, ['server.js'], { env, stdio: 'ignore' });
  try {
    await waitForServer(base);
    const card = await fetch(`${base}/api/card/777`);
    assert.equal(card.status, 200);
    assert.deepEqual(Buffer.from(await card.arrayBuffer()), png);
  } finally {
    second.kill();
  }
});

test('Telegram adapter keeps twitter helpers imported', () => {
  const source = fs.readFileSync(path.join(ROOT, 'lib/telegram.js'), 'utf8');
  assert.match(source, /import\s*\{[^}]*\bnormalize\b[^}]*\}\s*from\s*'\.\/twitter\.js'/);
});

test('inline 首条结果立即返回进度文字和临时按钮', async () => {
  const calls = [];
  let cardCalls = 0;
  const started = Date.now();
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io/',
    update: { inline_query: { id: 'q1', query: 'https://x.com/alice/status/123' } },
    resolve: async () => { throw new Error('inline 不应等待 resolve'); },
    ensureCard: async () => { cardCalls += 1; return {}; },
    createPage: async () => { throw new Error('inline 不应建页'); },
    refinePage: async () => { throw new Error('inline 不应 refine'); },
    request: async (token, method, payload, timeout) => {
      calls.push({ token, method, payload, timeout });
      return { ok: true };
    },
  });
  assert.ok(Date.now() - started < 200, '首条结果不应等待解析');
  assert.equal(cardCalls, 0, '用户输入阶段不应触发导出卡渲染');
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, 'answerInlineQuery');
  assert.equal(calls[0].timeout, 10_000);
  const payload = calls[0].payload;
  assert.equal(payload.inline_query_id, 'q1');
  assert.equal(payload.cache_time, 60, '占位结果应缓存，重复输入无需再等 bot 响应');
  assert.equal(payload.is_personal, false);
  const [result] = payload.results;
  assert.equal(result.type, 'article');
  assert.equal(result.id, 'xpost-123');
  assert.equal(result.title, 'XPost · 生成富文本消息');
  assert.equal(result.description, '发送后自动解析推文，生成带译文的折叠富文本消息。');
  assert.equal(result.url, undefined, '占位结果不应引用远端页面');
  assert.match(result.input_message_content.message_text, /正在读取推文/);
  assert.doesNotMatch(result.input_message_content.message_text, /https?:\/\/|fixx\.cc\.cd/);
  assert.deepEqual(result.input_message_content.link_preview_options, { is_disabled: true });
  assert.equal(result.thumbnail_url, undefined, '未缓存卡片时不应引用慢速缩略图');
  assert.equal(result.reply_markup.inline_keyboard[0][0].text, '解析链接');
  assert.equal(result.reply_markup.inline_keyboard[0][0].callback_data, 'parse:status:123');
  assert.doesNotMatch(JSON.stringify(payload), /telegra\.ph|x\.com\/alice/);
});


test('有图帖首条结果仍使用进度卡，不等解析也不建页', async () => {
  const calls = [];
  let createPageCalled = false;
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io/',
    update: { inline_query: { id: 'q1b', query: 'https://x.com/alice/status/123' } },
    resolve: async () => { throw new Error('不应解析'); },
    createPage: async () => { createPageCalled = true; },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  const [result] = calls[0].payload.results;
  assert.equal(result.url, undefined, '占位结果不应引用远端页面');
  assert.match(result.input_message_content.message_text, /正在读取推文/);
  assert.doesNotMatch(result.input_message_content.message_text, /https?:\/\//);
  assert.equal(result.thumbnail_url, undefined, '未缓存卡片时不应引用慢速缩略图');
  assert.ok(result.reply_markup, '必须有临时按钮以获得 inline_message_id');
  assert.equal(createPageCalled, false);
});


test('inline 仅在卡片已缓存时带预览缩略图', async () => {
  const run = async (cardGet) => {
    const calls = [];
    await handleInlineUpdate({
      token: 'test-token',
      base: 'https://xpost.cloady.io',
      update: { inline_query: { id: 'q1c', query: 'https://x.com/alice/status/123' } },
      cardGet,
      request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
    });
    return calls[0].payload.results[0];
  };
  const cached = await run(() => ({ buffer: Buffer.from('png') }));
  assert.equal(cached.thumbnail_url, 'https://xpost.cloady.io/api/card/123?cover=1');
  const cold = await run(() => null);
  assert.equal(cold.thumbnail_url, undefined, '冷链接不应让 Telegram 等卡片渲染');
});




test('inline 不等慢解析，直接返回占位结果', async () => {
  const calls = [];
  let resolveCalled = false;
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { inline_query: { id: 'q-slow', query: 'https://x.com/alice/status/123' } },
    resolve: async () => { resolveCalled = true; await new Promise((r) => setTimeout(r, 2000)); return null; },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(resolveCalled, false, '首条结果不应调用 resolve');
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, 'answerInlineQuery');
  assert.equal(calls[0].payload.results[0].url, undefined);
});


test('inline 首条结果不触发后台 refine', async () => {
  const calls = [];
  let refined = false;
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { inline_query: { id: 'q-refine', query: 'https://x.com/alice/status/123' } },
    refinePage: async () => { refined = true; },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  await new Promise((resolve) => setTimeout(resolve, 20));
  assert.equal(refined, false);
  assert.equal(calls[0].payload.results[0].url, undefined);
});


test('chosen 用 rich_message 替换占位消息', async () => {
  const calls = [];
  let cardId = '';
  const ok = await handleChosenInlineResult({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    quoteStyle: 'arrow',
    update: { chosen_inline_result: { result_id: 'xpost-1123', inline_message_id: 'im-rich', query: 'https://x.com/alice/status/1123' } },
    resolve: async () => ({
      id: '1123',
      url: 'https://x.com/alice/status/1123',
      createdAt: 'Sat Nov 21 04:00:01 +0000 2026',
      text: 'hello',
      translation: '你好',
      author: { id: '99', name: 'Alice', screenName: 'alice' },
      media: [],
      quote: { id: '2', author: { name: 'Bob', screenName: 'bob' }, text: 'quoted', translation: '引用' },
    }),
    ensureCard: async (id) => { cardId = id; return {}; },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(ok, true);
  assert.equal(cardId, '1123');
  const final = finalEdit(calls);
  assert.ok(final, '应至少有一次最终 rich editMessageText');
  assert.equal(final.payload.inline_message_id, 'im-rich');
  assert.equal(final.payload.text, undefined);
  assert.equal(final.payload.parse_mode, undefined);
  const html = final.payload.rich_message.html;
  assert.match(html, /^<figure><img src="https:\/\/xpost\.cloady\.io\/api\/card\/1123"\/><\/figure>/);
  assert.match(html, /<footer>via: <a href="https:\/\/x\.com\/alice\/status\/1123">/);
  assert.match(html, /<details><summary>点我看全文<\/summary>/);
  assert.match(html, /<p><b>⤷ Q1 · Bob \(@bob\)<\/b><\/p><p>&nbsp;<\/p>.*原文：.*quoted/s);
  assert.doesNotMatch(html, /telegra\.ph/);
});


test('inline 只对白名单域名作答，其他链接返回空结果', async () => {
  const calls = [];
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { inline_query: { id: 'q3', query: 'https://twitter.com/alice/status/123' } },
    resolve: async () => { throw new Error('不应解析非白名单链接'); },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, 'answerInlineQuery');
  assert.deepEqual(calls[0].payload.results, []);
  assert.equal(calls[0].payload.cache_time, 0);
});

test('文章镜像链接同样立即返回占位结果', async () => {
  const calls = [];
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { inline_query: { id: 'q-article', query: 'https://x.com/i/article/999' } },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  const [result] = calls[0].payload.results;
  assert.equal(result.id, 'xpost-link');
  assert.equal(result.url, undefined, '占位结果不应引用远端页面');
  assert.equal(result.reply_markup.inline_keyboard[0][0].callback_data, 'parse:article:999');
  assert.equal(result.thumbnail_url, undefined);
});


test('chosen 只发送 rich_message', () => {
  const source = fs.readFileSync(path.join(ROOT, 'lib/telegram.js'), 'utf8');
  const start = source.indexOf('async function deliverRich');
  const end = source.indexOf('export async function handleChosenInlineResult');
  assert.ok(start > 0 && end > start);
  const body = source.slice(start, end);
  assert.match(body, /buildRichMessageHtml\(tweet, \{ cardUrl: exportUrl, comment, videoBase: root, quoteStyle: selectedQuoteStyle \}\)/);
  assert.match(body, /editInlineRich\(token, inlineMessageId, html, request\)/);
  assert.doesNotMatch(body, /createPage|refinePage|editInlineLink/i);
});


test('-p 仅在独立 token 时识别，且仍走白名单解析', () => {
  assert.deepEqual(parseInlineRequest('-p https://x.com/alice/status/123'), {
    photo: true,
    query: 'https://x.com/alice/status/123',
    parsed: { type: 'status', id: '123' },
    comment: '',
  });
  assert.deepEqual(parseInlineRequest('https://fixupx.com/alice/status/456 -p'), {
    photo: true,
    query: 'https://fixupx.com/alice/status/456',
    parsed: { type: 'status', id: '456' },
    comment: '',
  });
  assert.deepEqual(parseInlineRequest('https://x.com/i/article/999 -p'), {
    photo: true,
    query: 'https://x.com/i/article/999',
    parsed: { type: 'article', id: '999' },
    comment: '',
  });
  const glued = parseInlineRequest('-phttps://x.com/alice/status/123');
  assert.equal(glued.photo, false);
  assert.equal(glued.parsed, null);
  const normal = parseInlineRequest('https://x.com/alice/status/123');
  assert.equal(normal.photo, false);
  assert.deepEqual(normal.parsed, { type: 'status', id: '123' });
  assert.equal(parseInlineRequest('-p https://twitter.com/alice/status/1').parsed, null);
});

test('链接后以空白分隔的剩余文本识别为用户评价', () => {
  const request = parseInlineRequest('  https://x.com/alice/status/123  我的评价\n第二段  ');
  assert.equal(request.parsed.id, '123');
  assert.equal(request.comment, '我的评价\n第二段');
  assert.equal(parseInlineRequest('https://x.com/alice/status/123').comment, '');
  assert.equal(parseInlineRequest('https://x.com/alice/status/123 -p').comment, '');
  assert.equal(parseInlineRequest('-p https://x.com/alice/status/123').comment, '');
  assert.equal(parseInlineRequest('评价写在前面 https://x.com/alice/status/123').comment, '');
});

test('-p 返回单条 photo 结果：卡片 URL、导出图标题、空 caption、无按钮', async () => {
  const calls = [];
  const cardIds = [];
  const resolved = [];
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io/',
    update: { inline_query: { id: 'qp1', query: '-p https://x.com/alice/status/123' } },
    resolve: async (parsed) => { resolved.push(parsed); return null; },
    ensureCard: async (id) => { cardIds.push(id); return { buffer: Buffer.from('png'), type: 'image/png' }; },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
    cardTimeout: 500,
  });
  assert.deepEqual(resolved, [], '-p 模式不应解析推文');
  assert.deepEqual(cardIds, ['123']);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, 'answerInlineQuery');
  const payload = calls[0].payload;
  assert.equal(payload.cache_time, 0);
  assert.equal(payload.results.length, 1);
  const [result] = payload.results;
  assert.equal(result.type, 'photo');
  assert.equal(result.id, 'photo-123');
  assert.equal(result.photo_url, 'https://xpost.cloady.io/api/card/123');
  assert.equal(result.thumb_url, 'https://xpost.cloady.io/api/card/123');
  assert.equal(result.title, '导出图');
  assert.equal(result.caption, '');
  assert.equal(result.input_message_content, undefined);
  assert.equal(result.reply_markup, undefined);
  assert.doesNotMatch(JSON.stringify(payload), /telegra\.ph/);
});

test('-p 文章镜像先解析真实推文 id 再生成卡片', async () => {
  const calls = [];
  const cardIds = [];
  const articles = [];
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { inline_query: { id: 'qp2', query: 'https://x.com/i/article/999 -p' } },
    resolveArticle: async (id) => { articles.push(id); return '456'; },
    resolve: async () => { throw new Error('不应解析推文'); },
    ensureCard: async (id) => { cardIds.push(id); return {}; },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
    cardTimeout: 500,
  });
  assert.deepEqual(articles, ['999']);
  assert.deepEqual(cardIds, ['456']);
  const [result] = calls[0].payload.results;
  assert.equal(result.type, 'photo');
  assert.equal(result.photo_url, 'https://xpost.cloady.io/api/card/456');
});

test('-p 卡片超时或失败时返回“导出图生成失败”且不发坏图', async () => {
  const cases = [
    ['超时', () => new Promise(() => {})],
    ['拒绝', async () => { throw new Error('render boom'); }],
    ['空结果', async () => null],
  ];
  for (const [label, ensureCard] of cases) {
    const calls = [];
    const started = Date.now();
    await handleInlineUpdate({
      token: 'test-token',
      base: 'https://xpost.cloady.io',
      update: { inline_query: { id: `qp-${label}`, query: '-p https://x.com/alice/status/123' } },
      resolve: async () => { throw new Error('不应解析推文'); },
      ensureCard,
      request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
      cardTimeout: 20,
    });
    const elapsed = Date.now() - started;
    const [result] = calls[0].payload.results;
    assert.equal(result.type, 'article', label);
    assert.equal(result.title, '导出图生成失败', label);
    assert.equal(result.reply_markup, undefined, label);
    assert.doesNotMatch(JSON.stringify(calls[0].payload), /api\/card/, `${label} 不应返回坏图`);
    assert.ok(elapsed < 1000, `${label} 应在预算内返回，实际 ${elapsed}ms`);
  }
});

test('server webhook 向 inline 注入 ensureCard', () => {
  const source = fs.readFileSync(path.join(ROOT, 'server.js'), 'utf8');
  assert.match(source, /handleInlineUpdate\(\{[^}]*\bensureCard\b/);
});

test('chosen 发送 rich HTML：导出图外层、via、details 和嵌套引用', async () => {
  const calls = [];
  const ok = await handleChosenInlineResult({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    quoteStyle: 'arrow',
    update: { chosen_inline_result: { result_id: 'xpost-124', query: 'https://x.com/alice/status/124', inline_message_id: 'im-123' } },
    resolve: async (parsed) => {
      assert.deepEqual(parsed, { type: 'status', id: '124' });
      return {
        id: '124',
        url: 'https://x.com/alice/status/124',
        createdAt: 'Sat Nov 21 04:00:01 +0000 2026',
        author: { id: '99', name: 'Alice', screenName: 'alice' },
        text: 'hello',
        translation: '你好',
        media: [{ type: 'photo', url: 'https://pbs.twimg.com/a.jpg' }],
        quote: {
          id: '2', author: { name: 'Bob', screenName: 'bob' }, text: 'quoted', translation: '引用',
          quote: { id: '3', author: { name: 'Carol', screenName: 'carol' }, text: 'deep' },
        },
      };
    },
    ensureCard: async () => ({}),
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(ok, true);
  const final = finalEdit(calls);
  assert.ok(final, '应至少有一次最终 rich editMessageText');
  assert.equal(final.payload.inline_message_id, 'im-123');
  assert.deepEqual(final.payload.reply_markup, { inline_keyboard: [] });
  const html = final.payload.rich_message.html;
  assert.match(html, /^<figure><img src="https:\/\/xpost\.cloady\.io\/api\/card\/124"\/><\/figure>/);
  assert.match(html, /<footer>via: <a href="https:\/\/x\.com\/alice\/status\/124">/);
  assert.match(html, /<details><summary>点我看全文<\/summary>/);
  assert.match(html, /<p>你好<\/p>.*原文：.*<p>hello<\/p>/s);
  assert.match(html, /<img src="https:\/\/xpost\.cloady\.io\/api\/img\?u=https%3A%2F%2Fpbs\.twimg\.com%2Fa\.jpg"\/>/);
  assert.match(html, /<p><b>⤷ Q1 · Bob \(@bob\)<\/b><\/p><p>&nbsp;<\/p>.*<p><b>⤷⤷ Q2 · Carol \(@carol\)<\/b><\/p><p>&nbsp;<\/p>.*deep/s);
  assert.doesNotMatch(html, /telegra\.ph/);
});

test('chosen 将链接后的用户评价作为文末引用', async () => {
  const calls = [];
  const ok = await handleChosenInlineResult({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: {
      chosen_inline_result: {
        result_id: 'xpost-126',
        query: 'https://x.com/alice/status/126 我的评价\n第二段 <b>',
        inline_message_id: 'im-comment',
      },
    },
    resolve: async (parsed) => {
      assert.deepEqual(parsed, { type: 'status', id: '126' });
      return {
        id: '126',
        url: 'https://x.com/alice/status/126',
        createdAt: 'Sat Nov 21 04:00:01 +0000 2026',
        author: { id: '99', name: 'Alice', screenName: 'alice' },
        text: 'hello',
        media: [],
      };
    },
    ensureCard: async () => ({}),
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(ok, true);
  const html = finalEdit(calls).payload.rich_message.html;
  assert.match(html, /<details><summary>点我看全文<\/summary>.*<\/details><blockquote><p>我的评价<\/p><p>第二段 &lt;b&gt;<\/p><\/blockquote>$/s);
  const details = html.slice(html.indexOf('<details>'), html.indexOf('</details>'));
  assert.doesNotMatch(details, /我的评价/);
});

test('rich HTML 多层引用逐层保留图片和视频', () => {
  const tweet = {
    id: '1',
    url: 'https://x.com/a/status/1',
    author: { id: '1', name: 'A', screenName: 'a' },
    text: 'main',
    media: [],
    quote: {
      id: '2',
      author: { id: '2', name: 'B', screenName: 'b' },
      text: 'q1',
      media: [{ type: 'photo', url: 'https://pbs.twimg.com/q1.jpg' }],
      quote: {
        id: '3',
        author: { id: '3', name: 'C', screenName: 'c' },
        text: 'q2',
        media: [
          { type: 'photo', url: 'https://pbs.twimg.com/q2.jpg' },
          { type: 'photo', url: 'https://pbs.twimg.com/q2b.jpg' },
        ],
        quote: {
          id: '4',
          author: { id: '4', name: 'D', screenName: 'd' },
          text: 'q3',
          media: [{
            type: 'video',
            videoUrl: 'https://video.twimg.com/q3.mp4',
            thumb: 'https://pbs.twimg.com/q3.jpg',
          }],
        },
      },
    },
  };
  const html = buildRichMessageHtml(tweet);
  const q1 = html.indexOf('q1.jpg');
  const q2 = html.indexOf('q2.jpg');
  const q2b = html.indexOf('q2b.jpg');
  const q3 = html.indexOf('q3.mp4');
  assert.ok(q1 > 0 && q1 < q2 && q2 < q2b && q2b < q3, '图片应按引用层级依次出现');
  assert.equal((html.match(/<p><b>⤷⤷ Q2 · /g) ?? []).length, 1, '第二层箭头应递进');
  assert.equal((html.match(/<p><b>⤷⤷⤷ Q3 · /g) ?? []).length, 1, '第三层箭头应继续递进');
  assert.equal((html.match(/<hr\/>/g) ?? []).length, 3, '每层引用前都应有分隔线');
  assert.match(html, /<p><b>⤷ Q1 · B \(@b\)<\/b>.*<hr\/>.*<p><b>⤷⤷ Q2 · C \(@c\)<\/b>.*<hr\/>.*<p><b>⤷⤷⤷ Q3 · D \(@d\)<\/b>/s);
  assert.doesNotMatch(html, /<blockquote>/);
});

test('同一推文并发 rich 编辑，不同 inline 消息各自完成', async () => {
  const edits = [];
  let creates = 0;
  const deps = () => ({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    resolve: async () => ({ id: '555', author: { screenName: 'alice' }, media: [] }),
    createPage: async () => { creates += 1; return { url: 'https://telegra.ph/shared' }; },
    request: async (token, method, payload) => { edits.push({ method, payload }); return { ok: true }; },
  });
  const first = handleChosenInlineResult({
    ...deps(),
    update: { chosen_inline_result: { result_id: 'xpost-555', query: 'https://x.com/alice/status/555', inline_message_id: 'im-a' } },
  });
  const second = handleChosenInlineResult({
    ...deps(),
    update: { chosen_inline_result: { result_id: 'xpost-555', query: 'https://x.com/alice/status/555', inline_message_id: 'im-b' } },
  });
  assert.deepEqual(await Promise.all([first, second]), [true, true]);
  assert.equal(creates, 0, 'rich 流程不应额外创建页面');
  const finals = edits.filter((e) => e.payload?.rich_message?.html);
  assert.equal(finals.length, 2);
  assert.deepEqual(finals.map((e) => e.payload.inline_message_id).sort(), ['im-a', 'im-b']);
});

test('重复 chosen（同一 inline_message_id）不重复编辑', async () => {
  const edits = [];
  const deps = () => ({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { chosen_inline_result: { result_id: 'xpost-666', query: 'https://x.com/alice/status/666', inline_message_id: 'im-dup' } },
    resolve: async () => ({ id: '666', author: { screenName: 'alice' }, media: [] }),
    request: async (token, method, payload) => { edits.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(await handleChosenInlineResult(deps()), true);
  assert.equal(await handleChosenInlineResult(deps()), false);
  assert.equal(edits.filter((e) => e.payload?.rich_message?.html).length, 1);
});

test('chosen 错误显示映射代码，不泄露上游配置', async () => {
  const calls = [];
  const ok = await handleChosenInlineResult({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { chosen_inline_result: { result_id: 'xpost-125', inline_message_id: 'im-err' } },
    resolve: async () => { throw Object.assign(new Error('secret upstream token=abc'), { code: 'TWEET_NOT_FOUND' }); },
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(ok, false);
  const last = calls.at(-1);
  assert.equal(last.method, 'editMessageText');
  assert.match(last.payload.text, /TWEET_NOT_FOUND/);
  assert.doesNotMatch(last.payload.text, /secret|token=|abc/);
});

test('chosen 无 query 时按 result_id 解析推文', async () => {
  let resolved = null;
  const ok = await handleChosenInlineResult({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { chosen_inline_result: { result_id: 'xpost-777', inline_message_id: 'im-777' } },
    resolve: async (parsed) => {
      resolved = parsed;
      return { id: '777', author: { screenName: 'alice' }, media: [] };
    },
    createPage: async () => ({ url: 'https://telegra.ph/777' }),
    request: async () => ({ ok: true }),
  });
  assert.equal(ok, true);
  assert.deepEqual(resolved, { type: 'status', id: '777' });
});

test('chosen 缺少 inline_message_id 时不解析也不编辑', async () => {
  let touched = false;
  const ok = await handleChosenInlineResult({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { chosen_inline_result: { result_id: 'xpost-1', query: 'https://x.com/a/status/1' } },
    resolve: async () => { touched = true; return null; },
    createPage: async () => { touched = true; return null; },
    request: async () => { touched = true; },
  });
  assert.equal(ok, false);
  assert.equal(touched, false);
});

test('chosen 忽略 -p 图片模式', async () => {
  let touched = false;
  const ok = await handleChosenInlineResult({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: {
      chosen_inline_result: {
        result_id: 'photo-123',
        query: '-p https://x.com/alice/status/123',
        inline_message_id: 'im-photo',
      },
    },
    resolve: async () => { touched = true; return null; },
    createPage: async () => { touched = true; return null; },
    request: async () => { touched = true; },
  });
  assert.equal(ok, false);
  assert.equal(touched, false);
});

test('setWebhook 订阅 chosen_inline_result 并沿用同一 secret', async () => {
  const config = webhookConfig({ token: 'test-token', base: 'https://xpost.cloady.io/' });
  assert.equal(config.url, 'https://xpost.cloady.io/tg/webhook');
  assert.deepEqual(config.allowed_updates, ['inline_query', 'callback_query', 'chosen_inline_result', 'message']);
  assert.equal(config.drop_pending_updates, false);
  assert.equal(config.secret_token, webhookSecret('test-token'));
  assert.equal(webhookConfig({ token: 'test-token', base: 'https://x', secret: 's3cret' }).secret_token, 's3cret');
  assert.equal(webhookConfig({ token: 'test-token', base: 'https://x', dropPendingUpdates: true }).drop_pending_updates, true);

  let captured = null;
  await setWebhook({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    request: async (token, method, payload) => {
      captured = { token, method, payload };
      return { ok: true };
    },
  });
  assert.equal(captured.token, 'test-token');
  assert.equal(captured.method, 'setWebhook');
  assert.deepEqual(captured.payload.allowed_updates, ['inline_query', 'callback_query', 'chosen_inline_result', 'message']);
  assert.equal(captured.payload.drop_pending_updates, false);
});

test('部署脚本仅在显式开关下丢弃待处理更新', () => {
  assert.equal(dropPendingUpdatesEnabled({}), false);
  assert.equal(dropPendingUpdatesEnabled({ CLOADY_DROP_PENDING_UPDATES: '0' }), false);
  assert.equal(dropPendingUpdatesEnabled({ CLOADY_DROP_PENDING_UPDATES: '' }), false);
  assert.equal(dropPendingUpdatesEnabled({ CLOADY_DROP_PENDING_UPDATES: '1' }), true);
  assert.equal(dropPendingUpdatesEnabled({ CLOADY_DROP_PENDING_UPDATES: 'true' }), true);
});

test('Go 部署 include 打包断言包含运行时、字体与 compose 持久卷且不混入旧 Node 入口', () => {
  const files = collectPackageFiles(ROOT, packageInclude(true));
  for (const file of [
    'Dockerfile', 'docker-compose.yml', 'go/go.mod', 'go/cmd/xpostd/main.go', 'public/index.html',
    'assets/fonts/PingFangSC-Medium.ttf', 'assets/fonts/PingFangSC-Semibold.ttf',
    'assets/fonts/NotoEmoji-Regular.ttf',
  ]) {
    assert.ok(file in files, `Go 部署包缺少 ${file}`);
  }
  assert.match(new TextDecoder().decode(files['docker-compose.yml']), /xpost-provider-data:\/data/);
  assert.ok(!('server.js' in files), 'Go 部署包不应包含旧 server.js');
});

test('provider 持久卷路径、挂载映射与卷选择规则', () => {
  assert.equal(DEFAULT_PROVIDER_STORE_PATH, '/data/providers.json');
  assert.equal(resolveProviderStorePath({}, {}), DEFAULT_PROVIDER_STORE_PATH);
  assert.equal(
    resolveProviderStorePath(
      { PROVIDER_STORE_PATH: ' /data/custom/config.json ' },
      { PROVIDER_STORE_PATH: '/data/other.json' },
    ),
    '/data/custom/config.json',
  );
  assert.equal(resolveProviderStorePath({}, { PROVIDER_STORE_PATH: '/data/env.json' }), '/data/env.json');
  assert.equal(resolveProviderStorePath({}, { PROVIDER_STORE_PATH: 'relative.json' }), 'relative.json');
  assert.equal(normalizeContainerPath('/data//nested/../providers.json'), '/data/providers.json');
  assert.equal(providerStoreWithinMount('/data/providers.json'), true);
  assert.equal(providerStoreWithinMount('/data'), false);
  assert.equal(providerStoreWithinMount('/app/data/providers.json'), false);
  assert.equal(providerVolumeObjectKey('/', '/data/providers.json'), 'data/providers.json');
  assert.equal(providerVolumeObjectKey('/data', '/data/providers.json'), 'providers.json');
  assert.equal(providerVolumeObjectKey('/data', '/data/nested/config.json'), 'nested/config.json');
  assert.equal(providerVolumeObjectKey('/other', '/data/providers.json'), null);

  const serviceVolume = { kind: 'service', name: 'app', mountPath: '/', component: 'app' };
  const dataVolume = { kind: 'volume', name: 'xpost-provider-data', mountPath: '/data', component: 'app' };
  assert.equal(findProviderVolume([serviceVolume, dataVolume], '/data/providers.json').kind, 'volume');
  assert.equal(findProviderVolume([serviceVolume], '/data/providers.json').kind, 'service');
  assert.equal(findProviderVolume([serviceVolume], '/data/providers.json', { requirePersistent: true }), null);
  assert.deepEqual(
    providerBackupEntries(dataVolume, '/data/providers.json').map(({ role, filename, objectKey }) => ({
      role, filename, objectKey,
    })),
    [
      { role: 'primary', filename: 'providers.json', objectKey: 'providers.json' },
      { role: 'backup', filename: 'providers.json.bak', objectKey: 'providers.json.bak' },
    ],
  );
});

test('旧应用默认路径与本地自定义路径分离迁移且 dry-run 计划一致', async () => {
  const serviceVolume = { kind: 'service', name: 'app', mountPath: '/', component: 'app' };
  const dataVolume = { kind: 'volume', name: 'xpost-provider-data', mountPath: '/data', component: 'app' };
  const env = { PROVIDER_STORE_PATH: '/data/custom/providers.json' };

  const paths = resolveProviderMigrationPaths({}, env);
  assert.equal(paths.priorStorePath, '/data/providers.json');
  assert.equal(paths.storePath, '/data/custom/providers.json');

  const plan = planProviderMigration({
    values: {}, env, existing: true, volumes: [serviceVolume], composeIncluded: true,
  });
  assert.equal(plan.backupStorePath, '/data/providers.json');
  assert.equal(plan.backupVolume.kind, 'service');
  assert.deepEqual(
    plan.backupEntries.map((entry) => entry.objectKey),
    ['data/providers.json', 'data/providers.json.bak'],
  );
  assert.equal(plan.storePath, '/data/custom/providers.json');
  assert.equal(plan.ok, true);

  const customPaths = resolveProviderMigrationPaths(
    { PROVIDER_STORE_PATH: '/data/old/custom.json' },
    env,
  );
  assert.equal(customPaths.priorStorePath, '/data/old/custom.json');
  assert.equal(customPaths.storePath, '/data/old/custom.json');

  const fresh = planProviderMigration({ values: {}, env, existing: false, volumes: [], composeIncluded: true });
  assert.equal(fresh.backupStorePath, '/data/custom/providers.json');
  assert.equal(fresh.backupVolume, null);
  assert.equal(fresh.ok, true);

  const missing = planProviderMigration({
    values: {}, env, existing: true,
    volumes: [{ kind: 'service', name: 'app', mountPath: '/app' }],
    composeIncluded: true,
  });
  assert.equal(missing.backupVolume, null);
  assert.equal(missing.ok, false);

  const now = () => new Date('2026-12-20T05:00:00.000Z');
  const makeFetch = (objects) => async (url, options = {}) => {
    const key = new URL(url).pathname.split('/').slice(2).join('/');
    const method = options.method ?? 'GET';
    if (method === 'GET') {
      if (!objects.has(key)) return new Response('', { status: 404 });
      return new Response(objects.get(key), { status: 200 });
    }
    if (method === 'PUT') {
      objects.set(key, Buffer.from(options.body));
      return new Response(null, { status: 200 });
    }
    return new Response('', { status: 405 });
  };
  const getVolumeKeys = async (volume) => ({
    s3: {
      endpoint: 'https://s3.cloady.io', bucket: `bucket-${volume.name}`, region: 'auto',
      forcePathStyle: true, accessKeyId: 'AK', secretAccessKey: 'SK',
    },
  });
  const oldObjects = new Map([['data/providers.json', Buffer.from('old-default-encrypted')]]);
  const backup = await readProviderBackup({
    volumes: [serviceVolume],
    storePath: plan.backupStorePath,
    getVolumeKeys,
    fetchImpl: makeFetch(oldObjects),
    now,
  });
  assert.equal(backup.entries.length, 1);
  assert.equal(backup.entries[0].sourceKey, 'data/providers.json');

  const newObjects = new Map();
  const restored = await restoreProviderBackup({
    volumes: [dataVolume],
    storePath: plan.storePath,
    entries: backup.entries,
    getVolumeKeys,
    fetchImpl: makeFetch(newObjects),
    now,
  });
  assert.equal(restored.written.length, 1);
  assert.equal(restored.written[0].objectKey, 'custom/providers.json');
  assert.deepEqual(newObjects.get('custom/providers.json'), Buffer.from('old-default-encrypted'));
  assert.throws(() => requireProviderBackupFiles([]), /旧卷没有找到 provider 配置文件/);
  assert.deepEqual(requireProviderBackupFiles([], { allowEmpty: true }), []);
  assert.equal(requireProviderBackupFiles([{ role: 'primary' }]).length, 1);

  await assert.rejects(
    () => readProviderBackup({
      volumes: [serviceVolume],
      storePath: plan.backupStorePath,
      getVolumeKeys,
      fetchImpl: async () => { throw new Error('s3 unavailable'); },
      now,
    }),
    /s3 unavailable/,
  );
});

test('Cloady 卷 S3 SigV4 签名与读写客户端', async () => {
  const s3 = {
    endpoint: 'https://s3.cloady.io', bucket: 'bucket-1', region: 'auto',
    forcePathStyle: true, accessKeyId: 'AKIATEST', secretAccessKey: 'SECRETKEY',
  };
  const now = new Date('2026-12-20T05:00:00.000Z');
  const signed = signS3Request({
    s3, method: 'GET', key: 'data/providers.json',
    query: { prefix: 'data/', 'list-type': '2', x: 'a b' }, now,
  });
  assert.equal(
    signed.url,
    'https://s3.cloady.io/bucket-1/data/providers.json?list-type=2&prefix=data%2F&x=a%20b',
  );
  assert.equal(signed.headers['x-amz-date'], '20261220T050000Z');
  assert.equal(signed.headers['x-amz-content-sha256'], sha256Hex(Buffer.alloc(0)));
  assert.match(
    signed.headers.authorization,
    /^AWS4-HMAC-SHA256 Credential=AKIATEST\/20261220\/auto\/s3\/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=[0-9a-f]{64}$/,
  );
  assert.ok(!JSON.stringify(signed).includes('SECRETKEY'));
  const put = signS3Request({ s3, method: 'PUT', key: 'providers.json', body: Buffer.from('payload'), now });
  assert.equal(put.headers['x-amz-content-sha256'], sha256Hex(Buffer.from('payload')));

  const objects = new Map([['providers.json', Buffer.from('encrypted')]]);
  const requests = [];
  const fetchImpl = async (url, options = {}) => {
    requests.push({ url, options });
    const key = new URL(url).pathname.replace(/^\/bucket-1\//, '');
    const method = options.method ?? 'GET';
    if (method === 'GET') {
      if (!objects.has(key)) return new Response('', { status: 404 });
      return new Response(objects.get(key), { status: 200 });
    }
    if (method === 'PUT') {
      objects.set(key, Buffer.from(options.body));
      return new Response(null, { status: 200 });
    }
    return new Response('', { status: 405 });
  };
  const client = createS3VolumeClient(s3, { fetchImpl, now: () => now });
  assert.deepEqual(await client.getObject('providers.json'), Buffer.from('encrypted'));
  assert.equal(await client.getObject('missing.json'), null);
  await client.putObject('providers.json.bak', Buffer.from('backup'));
  assert.deepEqual(objects.get('providers.json.bak'), Buffer.from('backup'));
  assert.match(requests[0].options.headers.authorization, /^AWS4-HMAC-SHA256 Credential=AKIATEST\//);
});

test('--replace provider 配置可跨卷挂载备份、恢复并通过健康校验', async () => {
  const now = () => new Date('2026-12-20T05:00:00.000Z');
  const serviceVolume = { kind: 'service', name: 'app', mountPath: '/', component: 'app' };
  const dataVolume = { kind: 'volume', name: 'xpost-provider-data', mountPath: '/data', component: 'app' };
  const makeFetch = (objects) => async (url, options = {}) => {
    const key = new URL(url).pathname.split('/').slice(2).join('/');
    const method = options.method ?? 'GET';
    if (method === 'GET') {
      if (!objects.has(key)) return new Response('', { status: 404 });
      return new Response(objects.get(key), { status: 200 });
    }
    if (method === 'PUT') {
      objects.set(key, Buffer.from(options.body));
      return new Response(null, { status: 200 });
    }
    return new Response('', { status: 405 });
  };
  const keyRequests = [];
  const getVolumeKeys = async (volume) => {
    keyRequests.push(`${volume.kind}/${volume.name}`);
    return {
      s3: {
        endpoint: 'https://s3.cloady.io', bucket: `bucket-${volume.name}`, region: 'auto',
        forcePathStyle: true, accessKeyId: 'AK', secretAccessKey: 'SK',
      },
    };
  };

  const oldObjects = new Map([
    ['providers.json', Buffer.from('encrypted-primary')],
    ['providers.json.bak', Buffer.from('encrypted-backup')],
  ]);
  const backup = await readProviderBackup({
    volumes: [serviceVolume, dataVolume],
    storePath: '/data/providers.json',
    getVolumeKeys,
    fetchImpl: makeFetch(oldObjects),
    now,
  });
  assert.equal(backup.volume.kind, 'volume');
  assert.deepEqual(backup.entries.map((entry) => entry.role), ['primary', 'backup']);
  assert.equal(backup.entries[0].sha256, sha256Hex(Buffer.from('encrypted-primary')));

  const restoredObjects = new Map();
  const restored = await restoreProviderBackup({
    volumes: [serviceVolume, dataVolume],
    storePath: '/data/providers.json',
    entries: backup.entries,
    getVolumeKeys,
    fetchImpl: makeFetch(restoredObjects),
    now,
  });
  assert.equal(restored.written.length, 2);
  assert.deepEqual(restoredObjects.get('providers.json'), Buffer.from('encrypted-primary'));
  assert.deepEqual(restoredObjects.get('providers.json.bak'), Buffer.from('encrypted-backup'));

  const verified = await verifyProviderBackup({
    volumes: [serviceVolume, dataVolume],
    storePath: '/data/providers.json',
    expected: backup.entries,
    getVolumeKeys,
    fetchImpl: makeFetch(restoredObjects),
    now,
  });
  assert.equal(verified.verified.length, 2);
  assert.equal(verified.verified[0].objectKey, 'providers.json');

  await assert.rejects(
    () => restoreProviderBackup({
      volumes: [serviceVolume],
      storePath: '/data/providers.json',
      entries: backup.entries,
      getVolumeKeys,
      fetchImpl: makeFetch(restoredObjects),
      now,
    }),
    /持久卷/,
  );

  // Old app created before compose had a service filesystem mounted at "/".
  const legacyObjects = new Map([['data/providers.json', Buffer.from('legacy-encrypted')]]);
  const legacy = await readProviderBackup({
    volumes: [serviceVolume],
    storePath: '/data/providers.json',
    getVolumeKeys,
    fetchImpl: makeFetch(legacyObjects),
    now,
  });
  assert.equal(legacy.volume.kind, 'service');
  assert.equal(legacy.entries.length, 1);
  assert.equal(legacy.entries[0].sourceKey, 'data/providers.json');
  assert.deepEqual(legacy.entries[0].bytes, Buffer.from('legacy-encrypted'));
  assert.ok(keyRequests.includes('volume/xpost-provider-data'));
  assert.ok(keyRequests.includes('service/app'));
});

test('Go build 标识来自稳定的打包内容哈希', () => {
  const files = {
    'go/main.go': new TextEncoder().encode('package main'),
    'public/tweet.js': new TextEncoder().encode('const version = 1;'),
  };
  const first = goBuildId(files, '');
  assert.match(first, /^go-[0-9a-f]{12}$/);
  assert.equal(hashPackageFiles(files), hashPackageFiles({ ...files }));
  assert.equal(goBuildId({ ...files }, ''), first);
  assert.notEqual(goBuildId({ ...files, 'go/main.go': new TextEncoder().encode('package main ') }, ''), first);
  assert.notEqual(goBuildId({ ...files, 'public/tweet.js': new TextEncoder().encode('const version = 2;') }, ''), first);
  assert.equal(goBuildId(files, 'custom-build'), 'custom-build');
});

test('server webhook 分发 chosen_inline_result', () => {
  const source = fs.readFileSync(path.join(ROOT, 'server.js'), 'utf8');
  assert.match(source, /handleChosenInlineResult/);
  assert.match(source, /update\?\.chosen_inline_result/);
  assert.match(source, /update\?\.inline_query/);
});

test('normalize 保留三层引用并截断循环', () => {
  const raw = {
    id: '1',
    text: '主帖',
    author: { name: 'Alice', screen_name: 'alice' },
    quote: {
      id: '2', text: '第一层', author: { name: 'Bob', screen_name: 'bob' },
      quote: {
        id: '3', text: '第二层', author: { name: 'Carol', screen_name: 'carol' },
        quote: {
          id: '4', text: '第三层', author: { name: 'Dave', screen_name: 'dave' },
          quote: { id: '5', text: '第四层', author: { name: 'Eve', screen_name: 'eve' } },
        },
      },
    },
  };
  const tweet = normalize(raw);
  assert.equal(tweet.quote.id, '2');
  assert.equal(tweet.quote.quote.id, '3');
  assert.equal(tweet.quote.quote.quote.id, '4');
  assert.equal(tweet.quote.quote.quote.quote, undefined);
});

test('OG 页面递归渲染多层引用', () => {
  const tweet = {
    id: '1',
    author: { name: 'Alice', screenName: 'alice' },
    text: '主帖',
    quote: {
      id: '2', author: { name: 'Bob', screenName: 'bob' }, text: '第一层',
      quote: {
        id: '3', author: { name: 'Carol', screenName: 'carol' }, text: '第二层',
        quote: { id: '4', author: { name: 'Dave', screenName: 'dave' }, text: '第三层' },
      },
    },
  };
  const html = renderTweetPage({ headers: { host: 'preview.test' } }, tweet);
  assert.match(html, /第一层/);
  assert.match(html, /第二层/);
  assert.match(html, /第三层/);
  assert.equal((html.match(/data-depth="2"/g) ?? []).length, 1);
  assert.match(html, /➥\s+Bob \(@bob\)/);
});


test('message update 直接用 sendRichMessage 回复', async () => {
  const calls = [];
  const ok = await handleMessageUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: {
      message: {
        message_id: 77,
        chat: { id: 42 },
        from: { id: 9 },
        text: 'https://x.com/alice/status/999 我的评价',
      },
    },
    resolve: async () => ({
      id: '999',
      url: 'https://x.com/alice/status/999',
      author: { id: '9', name: 'Alice', screenName: 'alice' },
      text: 'hello',
      translation: '你好',
      media: [],
    }),
    ensureCard: async () => ({}),
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(ok, true);
  assert.equal(calls.length, 1);
  const [call] = calls;
  assert.equal(call.method, 'sendRichMessage');
  assert.equal(call.payload.chat_id, 42);
  assert.equal(call.payload.reply_parameters.message_id, 77);
  assert.match(call.payload.rich_message.html, /api\/card\/999/);
  assert.match(call.payload.rich_message.html, /<details><summary>/);
  assert.match(call.payload.rich_message.html, /你好/);
  assert.match(call.payload.rich_message.html, /<\/details><blockquote><p>我的评价<\/p><\/blockquote>$/);
});

test('rich 媒体无法获取时回退到直接展示导出图并去掉帖子媒体', async () => {
  const edits = [];
  let firstRich = true;
  const ok = await handleChosenInlineResult({
    token: 'test-token',
    base: 'https://xpost.cloady.io',
    update: { chosen_inline_result: { result_id: 'xpost-130', query: 'https://x.com/alice/status/130', inline_message_id: 'im-mediafail' } },
    resolve: async () => ({ id: '130', author: { screenName: 'alice' }, text: 'hello', media: [] }),
    ensureCard: async () => ({}),
    request: async (token, method, payload) => {
      edits.push({ method, payload });
      if (method === 'editMessageText' && payload?.rich_message && firstRich) {
        firstRich = false;
        throw new Error('editMessageText failed: Bad Request: RICH_MESSAGE_PHOTO_NO_MEDIA_FOUND');
      }
      return { ok: true };
    },
  });
  assert.equal(ok, true);
  const rich = edits.filter((e) => e.payload?.rich_message?.html);
  assert.equal(rich.length, 2);
  const fallback = rich[1].payload.rich_message.html;
  assert.match(fallback, /api\/card\/130/);
  assert.doesNotMatch(fallback, /<video/);
});

test('rich HTML 两种引用样式保留空行、无数字 ID', () => {
  const tweet = {
    id: '900',
    url: 'https://x.com/alice/status/900',
    author: { id: '123456789', name: 'Alice', screenName: 'alice' },
    text: '第一段\n\n第二段',
    quote: {
      id: '901',
      author: { id: '987654321', name: 'Bob', screenName: 'bob' },
      text: '引用第一段\n\n引用第二段',
      quote: {
        id: '902',
        author: { id: '111222333', name: 'Carol', screenName: 'carol' },
        text: '更深一层',
      },
    },
  };
  const html = buildRichMessageHtml(tweet);
  assert.match(html, /<p><b>Alice \(@alice\)<\/b><\/p><p>&nbsp;<\/p>/);
  assert.match(html, /<p>第一段<\/p><p><br\/><\/p><p>第二段<\/p>/);
  assert.match(html, /<p><br\/><\/p>/);
  assert.doesNotMatch(html, /ID \d{5,}/);
  assert.doesNotMatch(html, /<blockquote>/);
  assert.match(html, /⤷ Q1 · Bob \(@bob\)/);
  assert.match(html, /⤷⤷ Q2 · Carol \(@carol\)/);
});

test('进度条样式足够长、纯 ASCII 且带百分比', () => {
  for (let i = 0; i < 30; i++) {
    const text = progressText(pickProgressStyle(), 0.68, '正在处理…');
    assert.ok(text.length >= 30, text);
    assert.match(text, /\[[^\]]+\]\s+68%/, text);
    assert.doesNotMatch(text, /[\u{1F300}-\u{1FAFF}]/u, text);
  }
});

test('inline rich 直接返回最终富文本，不挂临时按钮', async () => {
  const calls = [];
  await handleInlineUpdate({
    token: 'test-token',
    base: 'https://xpost.cloady.io/',
    rich: true,
    update: { inline_query: { id: 'q-rich', query: 'https://x.com/alice/status/123' } },
    resolve: async () => ({
      id: '123',
      url: 'https://x.com/alice/status/123',
      author: { name: 'Alice', screenName: 'alice' },
      text: 'hello',
      translation: '',
      media: [],
    }),
    ensureCard: async () => ({ buffer: Buffer.from('png'), type: 'image/png' }),
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(calls.length, 1);
  const payload = calls[0].payload;
  const [result] = payload.results;
  assert.equal(payload.cache_time, 60);
  assert.equal(result.reply_markup, undefined, '不应挂临时生成中按钮');
  assert.ok(result.input_message_content.rich_message.html.includes('hello'));
  assert.ok(result.input_message_content.rich_message.html.includes('/api/card/123'));
});

test('callback_query 解析链接按钮触发最终 rich 编辑', async () => {
  const calls = [];
  const tweet = {
    id: '123',
    url: 'https://x.com/alice/status/123',
    author: { name: 'Alice', screenName: 'alice' },
    text: 'callback body',
    translation: '',
    media: [],
  };
  await handleCallbackQuery({
    token: 'test-token',
    base: 'https://xpost.cloady.io/',
    update: {
      callback_query: {
        id: 'cb-1',
        inline_message_id: 'im-cb',
        data: 'parse:status:123',
      },
    },
    resolve: async () => tweet,
    ensureCard: async () => ({ buffer: Buffer.from('png'), type: 'image/png' }),
    request: async (token, method, payload) => { calls.push({ method, payload }); return { ok: true }; },
  });
  assert.equal(calls[0].method, 'answerCallbackQuery');
  const final = calls.find((call) => call.method === 'editMessageText' && call.payload?.rich_message);
  assert.ok(final);
  assert.deepEqual(final.payload.reply_markup, { inline_keyboard: [] });
  assert.match(final.payload.rich_message.html, /callback body/);
});
