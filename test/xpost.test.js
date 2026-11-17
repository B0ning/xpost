// XPost 核心测试：OG 卡片、quick/full 接口、ETag、回退、限流、翻译防泄漏。
import assert from 'node:assert/strict';
import { test, before, after } from 'node:test';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import { fileURLToPath } from 'node:url';
import { renderTweetPage } from '../lib/page.js';
import { startMockUpstream, getFreePort } from './mock-upstream.mjs';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

let PORT = 0;
let server;
let mock;
const B = () => `http://127.0.0.1:${PORT}`;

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
  for (const file of ['server.js', 'lib/twitter.js', 'lib/translate.js', 'lib/page.js', 'public/tweet.js', 'public/style.css', 'public/tweet.html', 'public/index.html', 'package.json']) {
    hash.update(fs.readFileSync(path.join(ROOT, file)));
  }
  return hash.digest('hex').slice(0, 12);
}

before(async () => {
  mock = await startMockUpstream();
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
  assert.match(html, /background: #0a0a0a/);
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
  const description = `[图片] ${bodyTranslation}\n➥  Bob (@bob_2)\n${quoteTranslation}`;
  assert.equal(meta('og:title'), title);
  assert.equal(meta('twitter:title'), title);
  assert.equal(meta('og:description'), description);
  assert.equal(meta('twitter:description'), description);
  assert.match(html, /<h1>Alice<\/h1>\s*<div class="author-id">\(@alice_1\)<\/div>/);
  assert.match(html, /<h2>引用<\/h2>\s*<h3>Bob<\/h3>\s*<div class="quote-id">\(@bob_2\)<\/div>/);
  assert.doesNotMatch(meta('og:description'), /Original text|Quoted text/);
  assert.match(html, /<section class="iv-text"><p>正文译文第一段<br>/);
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

test('预览卡片优先帖子图片，无图时才用导出图', async () => {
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
  assert.match(withMedia, /property="og:image" content="http:\/\/127\.0\.0\.1:\d+\/api\/img\?u=/);
  assert.doesNotMatch(withMedia, /og:image" content="[^"]*\/api\/card\/100/);
  assert.ok(withMedia.includes('property="og:title" content="Alice (@alice)"'), '标题为用户名空格用户ID');
  assert.ok(withMedia.includes('property="og:description" content="[图片] 简体中文译文'), '描述不重复用户名');

  const noMedia = await (await fetch(`${B()}/dave/status/98`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  assert.match(noMedia, /property="og:image" content="http:\/\/127\.0\.0\.1:\d+\/api\/card\/98\?v=\d+"/);
  assert.match(noMedia, /property="og:image:width" content="1080"/);
  assert.match(noMedia, /property="og:image:height" content="748"/);
  assert.ok(noMedia.includes('property="og:description" content="简体中文译文：Grandparent post text."'), '无图帖描述只有正文');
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
test('纯文本帖首抓无导出图时回退头像，上传后升级导出图', async () => {
  const html = await (await fetch(`${B()}/alice/status/600`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  assert.match(html, /property="og:image" content="http:\/\/127\.0\.0\.1:\d+\/api\/img\?u=/, '首抓未回退头像');
  assert.doesNotMatch(html, /v=pending/, '不应输出长轮询地址');

  const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');
  const upload = await fetch(`${B()}/api/card/600?w=1080&h=748`, { method: 'POST', headers: { 'content-type': 'image/png' }, body: png });
  assert.equal(upload.status, 200);

  const image = await fetch(`${B()}/api/card/600`);
  assert.equal(image.status, 200);
  assert.deepEqual(Buffer.from(await image.arrayBuffer()), png);
});

test('冷链接卡片端点无等待，立即代理作者头像', async () => {
  const base = await (await fetch(`${B()}/api/tweet?url=/alice/status/700`)).json();
  assert.ok(base.author.avatar, 'fixture 应含头像');
  const started = Date.now();
  const image = await fetch(`${B()}/api/card/700`);
  assert.equal(image.status, 200);
  assert.match(image.headers.get('content-type') ?? '', /^image\//, '未回退图片响应');
  assert.ok((await image.arrayBuffer()).byteLength > 0, '图片内容为空');
  assert.ok(Date.now() - started < 500, '卡片端点仍在等待');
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
