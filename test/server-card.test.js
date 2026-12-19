// 服务端卡片独立测试：全部依赖本地 mock，不访问外网。
import assert from 'node:assert/strict';
import { test } from 'node:test';
import http from 'node:http';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { renderServerCard } from '../lib/server-card.js';
import { parseInlineQuery } from '../lib/telegram.js';
import { startMockUpstream, getFreePort } from './mock-upstream.mjs';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
if (process.cwd() !== ROOT) process.chdir(ROOT);

const CARD_ID = '700';
const CARD_FILE = path.join(ROOT, 'data', 'cards', `${CARD_ID}.json`);
const PNG_MAGIC = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
const AVATAR_PLACEHOLDER = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=',
  'base64',
);

function assertRealPng(buffer, label) {
  assert.ok(Buffer.isBuffer(buffer), `${label} 应为 Buffer`);
  assert.ok(buffer.length > 24, `${label} 太短，不是卡片`);
  assert.deepEqual(buffer.subarray(0, 8), PNG_MAGIC, `${label} 缺少 PNG 魔数`);
  assert.equal(buffer.subarray(12, 16).toString('ascii'), 'IHDR', `${label} 缺少 IHDR`);
  assert.notDeepEqual(buffer, AVATAR_PLACEHOLDER, `${label} 是 1x1 头像占位图`);
  const width = buffer.readUInt32BE(16);
  const height = buffer.readUInt32BE(20);
  assert.ok(width >= 1080 && width <= 2160, `${label} 宽度异常：${width}`);
  assert.ok(height >= 200 && height <= 20000, `${label} 高度不合理：${height}`);
  return { width, height };
}

async function waitForServer(base) {
  for (let i = 0; i < 40; i++) {
    try {
      const response = await fetch(`${base}/api/health`);
      if (response.ok) return;
    } catch { /* 等待启动 */ }
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  throw new Error('本地 server.js 未启动');
}

test('renderServerCard 用本地最小 mock tweet 绘制真实卡片而非头像占位', async () => {
  const tweet = {
    id: '1',
    url: 'https://x.com/tester/status/1',
    text: '本地最小 mock tweet，用于服务端卡片渲染。',
    author: { name: 'Tester', screenName: 'tester' },
    likes: 12,
    retweets: 3,
    replies: 1,
    views: 456,
  };
  // 无 media / avatar：渲染过程不发起任何网络请求。
  const png = await renderServerCard(tweet, 'https://card.invalid');
  const { height } = assertRealPng(png, 'renderServerCard 输出');
  assert.equal(height, png.readUInt32BE(20));
  assert.ok(png.length > AVATAR_PLACEHOLDER.length * 10, '输出未包含真实卡片内容');
});
test('媒体图片加载失败时仍生成完整卡片', async () => {
  const tweet = {
    id: '2',
    url: 'https://x.com/tester/status/2',
    text: '图片加载失败也不能退化成头像。',
    author: { name: 'Tester', screenName: 'tester', avatar: 'https://pbs.twimg.com/missing.jpg' },
    media: [{ type: 'photo', url: 'https://pbs.twimg.com/missing.jpg', width: 1200, height: 630 }],
    likes: 1,
  };
  const png = await renderServerCard(tweet, 'http://127.0.0.1:1');
  assertRealPng(png, '图片失败时的卡片');
});

test('renderServerCard 绘制多层引用中的图片', async (t) => {
  const requested = [];
  const png = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');
  const server = http.createServer((req, res) => {
    requested.push(req.url ?? '');
    res.writeHead(200, { 'content-type': 'image/png' });
    res.end(png);
  });
  const port = await getFreePort();
  await new Promise((resolve) => server.listen(port, '127.0.0.1', resolve));
  t.after(() => new Promise((resolve) => server.close(resolve)));

  const nestedUrl = 'https://pbs.twimg.com/nested-quote.jpg';
  const tweet = {
    id: '3',
    url: 'https://x.com/a/status/3',
    text: 'main',
    author: { name: 'A', screenName: 'a' },
    quote: {
      id: '4',
      author: { name: 'B', screenName: 'b' },
      text: 'first quote',
      quote: {
        id: '5',
        author: { name: 'C', screenName: 'c' },
        text: 'nested quote',
        media: [{ type: 'photo', url: nestedUrl, width: 1000, height: 500 }],
      },
    },
  };
  const out = await renderServerCard(tweet, `http://127.0.0.1:${port}`);
  const { height } = assertRealPng(out, '多层引用图片卡片');
  assert.ok(height > 900, '嵌套引用图片应增加卡片高度');
  assert.ok(
    requested.some((url) => url.includes('nested-quote.jpg')),
    '应加载嵌套引用图片',
  );
});

test('冷链接 GET /api/card/:id 返回服务端 PNG 并写入卡片缓存，而非头像 URL 代理', async (t) => {
  const previousCard = fs.existsSync(CARD_FILE) ? fs.readFileSync(CARD_FILE) : null;
  const mock = await startMockUpstream();
  const port = await getFreePort();
  const base = `http://127.0.0.1:${port}`;
  let server;
  t.after(() => {
    if (server) server.kill();
    mock.server.close();
    try {
      if (previousCard) fs.writeFileSync(CARD_FILE, previousCard);
      else fs.rmSync(CARD_FILE, { force: true });
    } catch { /* 缓存目录只读时忽略 */ }
  });

  fs.rmSync(CARD_FILE, { force: true });
  assert.equal(fs.existsSync(CARD_FILE), false, '测试前卡片缓存应为空');

  server = spawn(process.execPath, ['server.js'], {
    cwd: ROOT,
    env: {
      ...process.env,
      PORT: String(port),
      FXTWITTER_BASE: mock.base,
      VXTWITTER_BASE: mock.base,
      FXTWITTER_FALLBACK_BASE: mock.base,
      TRANSLATE_BASE: `${mock.base}/v1`,
      RATE_LIMIT_DISABLED: '1',
    },
    stdio: 'ignore',
  });
  await waitForServer(base);

  const response = await fetch(`${base}/api/card/${CARD_ID}`, {
    headers: { 'x-forwarded-proto': 'http' },
  });
  assert.equal(response.status, 200);
  assert.equal(response.headers.get('content-type'), 'image/png');
  assert.equal(response.headers.get('x-image-fallback'), null);
  assert.equal(response.headers.get('x-proxy-cache'), null);

  const bytes = Buffer.from(await response.arrayBuffer());
  const { width, height } = assertRealPng(bytes, '冷链接卡片响应');
  assert.ok(bytes.length > AVATAR_PLACEHOLDER.length * 10, '响应不是服务端绘制的卡片');

  // 头像代理不会写卡片缓存；PNG 缓存落盘证明走的是服务端卡片路径。
  const cached = JSON.parse(fs.readFileSync(CARD_FILE, 'utf8'));
  assert.equal(cached.type, 'image/png');
  assert.equal(cached.width, width);
  assert.equal(cached.height, height);
  assert.deepEqual(Buffer.from(cached.data, 'base64'), bytes);
  assert.ok(cached.at > Date.now() - 60_000, '缓存时间戳异常');

  const second = await fetch(`${base}/api/card/${CARD_ID}`);
  assert.equal(second.status, 200);
  assert.equal(second.headers.get('content-type'), 'image/png');
  assert.equal(second.headers.get('etag'), response.headers.get('etag'));
  assert.deepEqual(Buffer.from(await second.arrayBuffer()), bytes);

  const cover = await fetch(`${base}/api/card/${CARD_ID}?cover=1`);
  assert.equal(cover.status, 200);
  assert.equal(cover.headers.get('content-type'), 'image/png');
  const coverBytes = Buffer.from(await cover.arrayBuffer());
  assert.deepEqual(coverBytes.subarray(0, 8), PNG_MAGIC, '预览封面缺少 PNG 魔数');
  assert.equal(coverBytes.readUInt32BE(16), 1080, '封面宽度应为 1080');
  assert.ok(coverBytes.readUInt32BE(20) <= 566, '封面高度不应超过 566');
  if (height > 566) {
    assert.notDeepEqual(coverBytes, bytes, '长卡片封面应裁剪');
    assert.notEqual(cover.headers.get('etag'), response.headers.get('etag'));
  }
});

test('parseInlineQuery 只接受 x.com / fixx.cc.cd 链接', () => {
  assert.deepEqual(parseInlineQuery('https://x.com/alice/status/123'), { type: 'status', id: '123' });
  assert.deepEqual(parseInlineQuery('x.com/alice/status/123'), { type: 'status', id: '123' });
  assert.deepEqual(parseInlineQuery('https://x.com/i/article/999'), { type: 'article', id: '999' });
  assert.deepEqual(
    parseInlineQuery('https://fixx.cc.cd/jackie1101081/status/2122671059405255079'),
    { type: 'status', id: '2122671059405255079' },
  );
  assert.deepEqual(parseInlineQuery('fixx.cc.cd/alice/status/42'), { type: 'status', id: '42' });
  assert.equal(parseInlineQuery('https://twitter.com/alice/status/123'), null);
  assert.equal(parseInlineQuery('https://example.com/alice/status/123'), null);
  assert.equal(parseInlineQuery('/alice/status/123'), null);
  assert.equal(parseInlineQuery('123456789'), null);
  assert.equal(parseInlineQuery('hello'), null);
  assert.equal(parseInlineQuery(''), null);
});


test('thread 导出卡变体也能生成有效 PNG', async () => {
  const png = await renderServerCard({
    id: 'thread-card',
    url: 'https://x.com/alice/status/thread-card',
    author: { id: '1', name: 'Alice', screenName: 'alice' },
    text: '主线内容',
    createdAt: 'Sat Nov 21 04:00:01 +0000 2026',
    quote: {
      id: 'q1',
      author: { id: '2', name: 'Bob', screenName: 'bob' },
      text: '引用内容',
    },
  }, '', { variant: 'thread' });
  assertRealPng(png, 'thread 导出卡');
});
