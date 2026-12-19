// 边缘行为测试：全部依赖本地 mock / 本地进程，不访问外网。
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { spawn } from 'node:child_process';
import http from 'node:http';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseInlineQuery, handleInlineUpdate } from '../lib/telegram.js';
import { getFreePort } from './mock-upstream.mjs';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
if (process.cwd() !== ROOT) process.chdir(ROOT);
const CARD_DIR = path.join(ROOT, 'data', 'cards');
const PNG_MAGIC = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);

function videoSrcs(nodes) {
  return nodes
    .filter((node) => node?.tag === 'figure')
    .flatMap((node) => node.children ?? [])
    .filter((child) => child?.tag === 'video')
    .map((child) => child.attrs?.src);
}

function videoFallbackCount(nodes) {
  return nodes.filter((node) => node?.tag === 'p'
    && (node.children ?? []).includes('[视频] 请查看原推。')).length;
}

function exportFigureIndex(nodes, src) {
  return nodes.findIndex((node) => node?.tag === 'figure'
    && node.children?.[0]?.tag === 'img'
    && node.children[0].attrs?.src === src);
}

function sourceLinkIndex(nodes, href) {
  return nodes.findIndex((node) => node?.tag === 'p'
    && (node.children ?? []).some((child) => child?.tag === 'a' && child.attrs?.href === href));
}

async function waitForServer(base) {
  for (let i = 0; i < 60; i++) {
    try {
      const response = await fetch(`${base}/api/health`);
      if (response.ok) return;
    } catch { /* 等待 server.js 就绪 */ }
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error('本地 server.js 未启动');
}

/** 只回应指定 id 的 status 请求，其余路径 404；顺便统计抓取次数。 */
function startLocalUpstream(id) {
  let statusRequests = 0;
  const server = http.createServer((req, res) => {
    const url = new URL(req.url ?? '/', 'http://mock.local');
    const match = /^\/(?:2\/)?status\/(\d+)$/.exec(url.pathname);
    if (match) {
      statusRequests += 1;
      if (match[1] !== id) {
        res.writeHead(404, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ code: 404, message: 'NOT_FOUND' }));
        return;
      }
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({
        code: 200,
        message: 'OK',
        status: {
          id,
          url: `https://x.com/local/status/${id}`,
          text: '本地单飞测试卡片',
          lang: 'zh',
          author: { name: 'Local', screen_name: 'local' },
          media: { all: [] },
        },
      }));
      return;
    }
    res.writeHead(404, { 'content-type': 'application/json' });
    res.end('{"message":"not found"}');
  });
  return new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      resolve({
        server,
        base: `http://127.0.0.1:${server.address().port}`,
        get statusRequests() { return statusRequests; },
      });
    });
  });
}

async function stopChild(child) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return;
  child.kill('SIGTERM');
  await Promise.race([
    new Promise((resolve) => child.once('exit', resolve)),
    new Promise((resolve) => setTimeout(resolve, 2000)),
  ]);
  if (child.exitCode === null && child.signalCode === null) child.kill('SIGKILL');
}

function closeHttpServer(server) {
  return new Promise((resolve) => {
    if (!server.listening) return resolve();
    server.closeAllConnections?.();
    server.close(() => resolve());
  });
}

async function startLocalStack(t, id) {
  const upstream = await startLocalUpstream(id);
  const port = await getFreePort();
  const base = `http://127.0.0.1:${port}`;
  let child = null;
  t.after(async () => {
    await stopChild(child);
    await closeHttpServer(upstream.server);
  });
  child = spawn(process.execPath, ['server.js'], {
    cwd: ROOT,
    env: {
      ...process.env,
      PORT: String(port),
      HOST: '127.0.0.1',
      FXTWITTER_BASE: upstream.base,
      VXTWITTER_BASE: upstream.base,
      FXTWITTER_FALLBACK_BASE: upstream.base,
      TRANSLATE_BASE: `${upstream.base}/v1`,
      RATE_LIMIT_DISABLED: '1',
      TELEGRAM_BOT_TOKEN: '',
      TELEGRAM_PUBLIC_BASE: '',
    },
    stdio: 'ignore',
  });
  await waitForServer(base);
  return { base, upstream };
}

test('parseInlineQuery 接受大小写、www、无 scheme 与 query 字符串', () => {
  const accepted = [
    ['HTTPS://WWW.X.COM/Alice/STATUS/123?utm=1#frag', { type: 'status', id: '123' }],
    ['WWW.X.COM/alice/status/456', { type: 'status', id: '456' }],
    ['x.com/alice/status/789', { type: 'status', id: '789' }],
    ['FIXx.CC.CD/alice/status/42?source=x', { type: 'status', id: '42' }],
    ['WWW.FIXX.CC.CD/i/article/7?from=inline', { type: 'article', id: '7' }],
    ['https://x.com/i/article/999?utm_source=test', { type: 'article', id: '999' }],
    ['  https://x.com/alice/status/321  ', { type: 'status', id: '321' }],
    ['https://fxtwitter.dpdns.org/localhost_4173/status/2121943382830539158', { type: 'status', id: '2121943382830539158' }],
    ['https://fxtwitter.com/Alice/status/990?utm=x', { type: 'status', id: '990' }],
    ['VXTWITTER.COM/alice/status/991', { type: 'status', id: '991' }],
    ['FIXUPX.COM/alice/status/992', { type: 'status', id: '992' }],
  ];
  for (const [raw, expected] of accepted) {
    assert.deepEqual(parseInlineQuery(raw), expected, `应接受：${raw}`);
  }
});

test('parseInlineQuery 拒绝 twitter.com、其他域名、纯路径、纯数字和空串', () => {
  const rejected = [
    'https://twitter.com/alice/status/123',
    'https://www.twitter.com/alice/status/123',
    'twitter.com/alice/status/123',
    'https://example.com/alice/status/123',
    'https://www.example.com/i/article/999',
    'https://x.com.evil.test/alice/status/123',
    '/alice/status/123',
    '/i/article/999',
    '123456789',
    '',
    '   ',
    null,
    undefined,
    'https://fxtwitter.com.evil.test/alice/status/123',
    'https://fakefxtwitter.com/alice/status/123',
    'https://fxtwitter.co/alice/status/123',
    'https://evil.test/fxtwitter.com/alice/status/123',
  ];
  for (const raw of rejected) {
    assert.equal(parseInlineQuery(raw), null, `应拒绝：${String(raw)}`);
  }
});

test('parseInlineQuery 拒绝仿冒域名、带凭据链接与非法 scheme', () => {
  const rejected = [
    'https://fixx.cc.cd.evil.test/alice/status/123',
    'https://x.com@evil.test/alice/status/123',
    'https://evil.test/x.com/alice/status/123',
    'https://notx.com/alice/status/123',
    'https://x.com/alice/status/',
    'ftps://x.com/alice/status/123',
  ];
  for (const raw of rejected) {
    assert.equal(parseInlineQuery(raw), null, `应拒绝：${raw}`);
  }
  assert.deepEqual(parseInlineQuery('HTTPS://WWW.X.COM/Alice/STATUS/123'), { type: 'status', id: '123' });
  assert.deepEqual(parseInlineQuery('WWW.FIXX.CC.CD/Alice/status/789?s=1'), { type: 'status', id: '789' });
});

test('inline 正常模式立即返回可发送的稳定占位结果', async () => {
  const calls = [];
  await handleInlineUpdate({
    token: 'inline-token',
    base: 'https://xpost.example/',
    update: { inline_query: { id: 'q-fast', query: 'WWW.FIXX.CC.CD/Alice/status/789?source=inline' } },
    request: async (token, method, payload) => { calls.push({ token, method, payload }); return { ok: true }; },
  });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, 'answerInlineQuery');
  const payload = calls[0].payload;
  assert.equal(payload.cache_time, 60);
  assert.equal(payload.results.length, 1);
  const [result] = payload.results;
  assert.equal(result.id, 'xpost-789');
  assert.equal(result.title, 'XPost · 生成富文本消息');
  assert.equal(result.description, '发送后自动解析推文，生成带译文的折叠富文本消息。');
  assert.match(result.input_message_content.message_text, /正在读取推文/);
  assert.doesNotMatch(result.input_message_content.message_text, /https?:\/\//);
  assert.deepEqual(result.input_message_content.link_preview_options, { is_disabled: true });
  assert.equal(result.url, undefined, '占位结果不应引用远端页面');
  assert.equal(result.thumbnail_url, undefined, '未缓存卡片时不应引用慢速导出卡');
  assert.equal(result.reply_markup.inline_keyboard[0][0].text, '解析链接');
  assert.equal(result.reply_markup.inline_keyboard[0][0].callback_data, 'parse:status:789');
  assert.doesNotMatch(JSON.stringify(payload), /telegra\.ph|x\.com\/alice/);
});

test('冷卡片并发请求单飞：响应一致且磁盘缓存只写一次', async (t) => {
  const id = String(Date.now());
  const cardFile = path.join(CARD_DIR, `${id}.json`);
  assert.equal(fs.existsSync(cardFile), false, '测试前不应存在该卡片缓存');
  const { base, upstream } = await startLocalStack(t, id);

  let cacheWrites = 0;
  const watcher = fs.watch(CARD_DIR, (eventType, filename) => {
    if (eventType === 'rename' && String(filename) === `${id}.json`) cacheWrites += 1;
  });
  t.after(() => watcher.close());
  t.after(() => {
    fs.rmSync(cardFile, { force: true });
    fs.rmSync(`${cardFile}.tmp`, { force: true });
  });

  const responses = await Promise.all(
    Array.from({ length: 8 }, () => fetch(`${base}/api/card/${id}`)),
  );
  const bodies = await Promise.all(responses.map((response) => response.arrayBuffer()));
  const firstBytes = Buffer.from(bodies[0]);

  assert.equal(responses[0].status, 200, '冷卡片应成功返回 PNG');
  assert.equal(responses[0].headers.get('content-type'), 'image/png');
  assert.ok(firstBytes.length > 24, '响应应为真实卡片而非占位图');
  assert.deepEqual(firstBytes.subarray(0, 8), PNG_MAGIC);
  const etag = responses[0].headers.get('etag');
  assert.ok(etag, '响应应带 etag');

  for (let i = 1; i < responses.length; i++) {
    assert.equal(responses[i].status, 200, `第 ${i + 1} 个并发请求失败`);
    assert.equal(responses[i].headers.get('etag'), etag, `第 ${i + 1} 个响应 etag 不一致`);
    assert.equal(responses[i].headers.get('content-type'), 'image/png');
    assert.deepEqual(Buffer.from(bodies[i]), firstBytes, `第 ${i + 1} 个响应内容不一致`);
  }

  // cardDiskSave 以 tmp -> 最终文件 rename 落盘；只过滤最终文件名可精确计数写入次数。
  await new Promise((resolve) => setTimeout(resolve, 600));
  assert.equal(cacheWrites, 1, `冷卡片缓存应只写一次，实际最终文件 rename ${cacheWrites} 次`);
  assert.equal(upstream.statusRequests, 1, '上游推文只应抓取一次');
  const cached = JSON.parse(fs.readFileSync(cardFile, 'utf8'));
  assert.equal(cached.type, 'image/png');
  assert.deepEqual(Buffer.from(cached.data, 'base64'), firstBytes, '落盘内容应与响应一致');
});

test('/api/card/:id 非数字 id 返回 404', async (t) => {
  const { base } = await startLocalStack(t, String(Number(Date.now()) + 1));
  const ids = ['abc', '12abc', '-1', '1.5', '1e3', '', '😀'];
  for (const raw of ids) {
    const url = `${base}/api/card/${encodeURIComponent(raw)}`;
    const response = await fetch(url);
    assert.equal(response.status, 404, `${url} 应返回 404`);
    const body = await response.json();
    assert.equal(body?.error?.code, 'NOT_FOUND', `${url} 应返回 NOT_FOUND`);
  }
});

