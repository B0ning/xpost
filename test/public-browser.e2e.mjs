import assert from 'node:assert/strict';
import { once, EventEmitter } from 'node:events';
import fs from 'node:fs/promises';
import http from 'node:http';
import path from 'node:path';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';
import { loadImage } from '@napi-rs/canvas';
import { chromium, devices } from 'playwright-core';
import { checkMobileExportSnapshot } from './mobile-export-snapshot.mjs';
import { checkMobileExportTypography } from './export-typography.mjs';

const repo = fileURLToPath(new URL('../', import.meta.url));
const publicDir = path.join(repo, 'public');
const shots = path.join(repo, '.local', 'web-e2e');
const viewport = { width: 390, height: 844 };
const pngSignature = '89504e470d0a1a0a';
const mediaTraceHeader = 'x-media-trace-link';
const mime = { '.js': 'text/javascript', '.mjs': 'text/javascript', '.html': 'text/html', '.css': 'text/css' };
const qrScript = createRequire(import.meta.url).resolve('jsqr');
const host = 'https://x.com/fixture/status/';
const photo = (name) => ({ type: 'photo', url: `https://pbs.twimg.com/media/${name}.jpg`, width: 160, height: 90, alt: name });
const rootPost = (id, overrides = {}) => ({
  id, text: 'Quick post body', url: `${host}${id}`, author: { name: 'Fixture', screenName: 'fixture' },
  createdAt: '2026-12-22T13:50:59.000Z', media: [], ...overrides,
});
const bodyLines = Array.from({ length: 65 }, (_, i) => `Body paragraph ${i + 1} keeps the footer scrollable.`).join('\n');

async function startStaticServer() {
  const held = new Set();
  const images = new EventEmitter();
  const server = http.createServer(async (request, response) => {
    const url = new URL(request.url, 'http://test.invalid');
    if (url.pathname === '/api/img') {
      const filename = new URL(url.searchParams.get('u'), 'http://test.invalid').pathname.split('/').at(-1);
      const key = filename.replace(/\.jpg$/, '');
      const send = () => {
        if (response.destroyed || response.writableEnded) return;
        response.writeHead(key === 'denied' ? 503 : 200, {
          'content-type': 'image/svg+xml', 'cache-control': 'no-store', 'x-request-id': 'asset-request',
        });
        response.end('<svg xmlns="http://www.w3.org/2000/svg" width="160" height="90"><rect width="160" height="90" fill="#f90"/></svg>');
      };
      if (key === 'trace-redirect' || key === 'trace-local-redirect') {
        const location = key === 'trace-redirect' ? 'https://synthetic.invalid/api/img?redirected=1'
          : '/api/img?u=https%3A%2F%2Fpbs.twimg.com%2Fmedia%2Ftrace-target.jpg';
        response.writeHead(302, { location, 'cache-control': 'no-store' }).end();
        return;
      }
      if (request.headers['sec-fetch-dest'] === 'empty' && held.has(key)) {
        const closed = once(response, 'close').then(() => !response.writableEnded);
        images.emit(key, { send, closed, link: request.headers[mediaTraceHeader] });
      } else {
        send();
      }
      return;
    }
    if (url.pathname === '/api/video') {
      response.writeHead(503).end();
      return;
    }
    const local = url.pathname === '/' ? 'index.html'
      : /^\/(?:i\/article|(?:[^/]+\/)?status)\/\d+$/.test(url.pathname) ? 'tweet.html' : url.pathname.slice(1);
    const type = mime[path.extname(local)];
    if (!type || !/^(?:assets\/)?[a-z0-9.-]+$/i.test(local)) { response.writeHead(404).end(); return; }
    try {
      const asset = await fs.readFile(path.join(publicDir, local));
      response.writeHead(200, { 'content-type': `${type}; charset=utf-8`, 'cache-control': 'no-store' });
      response.end(asset);
    } catch (error) {
      if (error.code !== 'ENOENT') console.error(error);
      response.writeHead(404).end();
    }
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  return {
    server, base: `http://127.0.0.1:${server.address().port}`,
    hold: (key) => held.add(key), release: (key) => held.delete(key),
    image: async (key) => (await once(images, key, { signal: AbortSignal.timeout(7500) }))[0],
  };
}

async function fixturePage(context, base, allowedExternal) {
  const page = await context.newPage();
  page.setDefaultTimeout(7500);
  const bad = [];
  page.on('pageerror', (error) => bad.push(error.message));
  const traffic = [];
  page.on('request', (request) => {
    const url = new URL(request.url());
    if (url.href !== allowedExternal && url.protocol.startsWith('http') &&
        (url.origin !== base || request.method() !== 'GET' || url.pathname.startsWith('/api/trace'))) {
      traffic.push(`${request.method()} ${url.pathname}`);
    }
  });
  await page.route('**/*', (route) => {
    const url = new URL(route.request().url());
    return url.origin === base || !url.protocol.startsWith('http') ? route.fallback() : route.abort();
  });
  await page.addInitScript(() => {
    if (navigator.clipboard) {
      const clipboard = navigator.clipboard;
      const write = clipboard.writeText.bind(clipboard);
      clipboard.writeText = (text) => window.rejectClipboard ? Promise.reject(new DOMException('private clipboard detail', 'NotAllowedError')) : write(text);
    }
    Object.defineProperty(navigator, 'canShare', { value: () => Boolean(window.cancelShare) });
    Object.defineProperty(navigator, 'share', { value: () => Promise.reject(new DOMException('private share detail', 'AbortError')) });
  });
  return { page, bad, verify: () => { assert.deepEqual(bad, [], 'Uncaught browser errors'); assert.deepEqual(traffic, [], 'Unexpected diagnostic or external traffic'); } };
}

function reply(route, tweet, trace = `post-${tweet.id}`, requestId = 'request-success') {
  return route.fulfill({ json: tweet, headers: { 'x-trace-id': trace, 'x-request-id': requestId } });
}

async function openPost(page, base, id, search = '', prefix = '/fixture/status/') {
  await page.goto(`${base}${prefix}${id}${search}`);
  await page.locator(`.card-main[data-post-id="${id}"]`).waitFor();
}

async function confirmImage(dialog) {
  const confirm = dialog.getByRole('button', { name: '确认导出' });
  await confirm.locator('xpath=self::button[not(@disabled)]').waitFor();
  return confirm;
}

const screenshot = (page, name) => page.screenshot({ path: path.join(shots, `${name}.png`) });

function deferred() {
  let resolve;
  const promise = new Promise((notify) => { resolve = notify; });
  return { promise, resolve };
}

const readClipboard = async (page) => (await page.evaluate(() => navigator.clipboard.readText())).replace(/\r\n/g, '\n');

async function reviewCases(context, environment, mobile) {
  const { base } = environment;
  const { page, verify } = await fixturePage(context, base);
  const monitored = [];
  const gate = deferred();
  const fullStarted = deferred();
  const continuation = 'qa.opaque_Header-only~001';
  const rejectedContinuation = 'qa.from-error.Do-not-forward';
  const fullContinuation = 'qa.from-full.Do-not-forward';
  let firstAttempt = true;
  let needsFull = true;
  let retried = false;
  await page.route('**/api/tweet?**', async (route) => {
    const params = new URL(route.request().url()).searchParams;
    const id = params.get('url').split('/').at(-1);
    const quick = params.has('quick');
    const headers = route.request().headers();
    monitored.push({ id, quick, view: Object.fromEntries(params), continuation: headers['x-trace-continuation'], trace: headers['x-trace-id'] });
    if (id === '20202' && quick && firstAttempt) {
      firstAttempt = false;
      return route.fulfill({ status: 503, headers: { 'x-trace-id': 'trace-proxy', 'x-request-id': 'request-proxy', 'x-error-code': 'BUSY',
        'x-trace-continuation': rejectedContinuation }, contentType: 'text/html', body: '<p>Unexpected private error detail.</p>' });
    }
    if (id === '20202' && quick && needsFull) {
      return route.fulfill({ json: rootPost(id, { text: bodyLines, translationPending: true }),
        headers: { 'x-trace-id': 'trace-pair', 'x-request-id': 'request-quick', 'x-trace-continuation': continuation } });
    }
    if (id === '20202' && !quick && needsFull) {
      fullStarted.resolve();
      await gate.promise;
      needsFull = false;
      return reply(route, rootPost(id, { text: bodyLines, translation: 'Completed translation', parent: rootPost('10') }),
        headers['x-trace-continuation'] === continuation ? 'trace-pair' : 'trace-unpaired', 'request-full');
    }
    if (id === '81818' && quick) {
      return route.fulfill({ json: rootPost('12345', { translationPending: true }),
        headers: { 'x-trace-id': 'article-trace', 'x-request-id': 'article-quick', 'x-trace-continuation': continuation } });
    }
    if (id === '81818') {
      return reply(route, rootPost('12345', { translation: 'Article completed' }), 'article-trace', 'article-full');
    }
    if (id === '90909' && quick) {
      return route.fulfill({ json: rootPost(id, { translationPending: true, traceId: 'body-only-number' }) });
    }
    if (id === '90909') return route.fulfill({ json: rootPost(id, { translation: 'Unpaired full succeeded' }) });
    if (id === '30303' && !quick && !retried) {
      retried = true;
      return route.fulfill({ status: 502, headers: { 'x-trace-id': 'trace-full-failed', 'x-request-id': 'request-full-failed', 'x-trace-continuation': fullContinuation },
        json: { error: { code: 'TWEET_FAILED', message: 'Private upstream address: https://internal.invalid/' } } });
    }
    if (id === '40404') return route.abort('internetdisconnected');
    if (id === '50505') {
      return route.fulfill({ status: 502, headers: { 'x-trace-id': 'bad / trace', 'x-error-code': 'https://private.invalid' },
        json: { error: { code: 'TWEET_FAILED', message: 'Private message' } } });
    }
    const pending = quick && id === '30303' && !retried;
    return reply(route, rootPost(id, { text: id === '20202' ? bodyLines : 'Snapshot body',
      translationPending: pending, translation: (!quick && id === '30303') ? 'Retry translation' : '' }));
  });
  const formLinks = [
    [`分享一条帖子：\n（HTTPS://Mobile.Twitter.com/fixture/StAtUs/12345678901234567890/photo/2?s=20&t=${'x'.repeat(380)}）`, '/fixture/status/12345678901234567890'],
    ['twitter.com/i/web/status/10101/video/1#share', '/status/10101'],
    ['https://x.com/i/status/12345', '/status/12345'],
    ['https://x.com/status/12345', '/status/12345'],
    ['/fixture/status/10101?source=share', '/fixture/status/10101'],
    ['12345', '/status/12345'],
    ['https://www.x.com/i/ARTICLE/12345/', '/i/article/12345'],
    ['http://x.com:443/status/10101', '/status/10101'],
  ];
  const invalidLinks = ['https://x.com.evil.test/alice/status/12', 'https://foreign.test/x.com/alice/status/12',
    'https://x.com@foreign.test/alice/status/12', '//x.com/alice/status/12',
    'https://x.com/alice/status/123456789012345678901', 'https://x.com/alice/status/12abc', '/i/article/1234',
    'https://x.com/x/../alice/status/12', 'https://x.com:444/alice/status/12', 'x.com:444/alice/status/12', 'https://user:x@x.com/alice/status/12',
    'https://x.com/a/status/12/b/status/13', 'https://x.com/alice/status/12\u0000', '12', 'https://x.com/i/status/%31', 'ftp://x.com/alice/status/12'];
  const enter = (input) => input.press('Enter');
  await page.goto(base);
  const home = page.locator('#go-input');
  const submit = page.getByRole('button', { name: '解析', exact: true });
  for (const value of invalidLinks) {
    await home.fill(value);
    await enter(home);
    assert.equal(await home.getAttribute('aria-invalid'), 'true', value);
    assert.match(await page.locator('#go-error').textContent(), /x\.com/);
    assert.equal(new URL(page.url()).pathname, '/');
  }
  for (const [input, target] of formLinks) {
    await home.fill(input);
    await submit.click();
    await page.waitForURL(base + target);
    await page.locator('.side-parse-input').waitFor();
    const side = page.locator('.side-parse-input');
    await side.fill(input);
    if (input === formLinks[0][0]) {
      assert.ok(await side.evaluate((node) => node.scrollWidth <= node.clientWidth + 1 && node.offsetHeight > 46));
    }
    await Promise.all([page.waitForEvent('framenavigated'), enter(side)]);
    assert.equal(new URL(page.url()).pathname, target);
    await page.goto(base);
  }

  await page.goto(`${base}/fixture/status/20202?flags=FrStR&refresh=YeS#keep`);
  await page.locator('.error-state').waitFor();
  assert.match(page.url(), /flags=FrStR&refresh=YeS/);
  assert.match(await page.locator('.error-state').textContent(), /BUSY.*#trace-proxy.*request-proxy/s);
  assert.doesNotMatch(await page.locator('.error-state').textContent(), /Unexpected private/);
  assert.ok(!(await page.content()).includes(rejectedContinuation));
  await page.getByRole('button', { name: '复制编号' }).click();
  await page.locator('.error-state').getByText('已复制', { exact: true }).waitFor();
  assert.equal(await readClipboard(page), 'trace-proxy\nrequest-proxy');
  await page.getByRole('button', { name: '重试', exact: true }).click();
  await page.locator('.card-main').waitFor();
  await fullStarted.promise;
  assert.equal(await page.locator('.side-actions .reference-value').textContent(), '#trace-pair');
  assert.equal(await page.locator('.side-actions .reference-request').textContent(), '请求 request-quick');
  const draft = page.locator('.side-parse-input');
  const invalid = `https://foreign.test/${'draft/'.repeat(90)}`;
  await draft.fill(invalid);
  await page.locator('.side-parse-submit').click();
  assert.equal(await draft.getAttribute('aria-invalid'), 'true');
  await draft.evaluate((input) => input.setSelectionRange(12, 19));
  const node = await draft.elementHandle();
  await page.evaluate(() => scrollTo(0, 260));
  const before = await page.locator('.card-main').evaluate((card) => card.getBoundingClientRect().top);
  gate.resolve();
  await page.getByText('Completed translation', { exact: true }).waitFor();
  assert.equal(await draft.inputValue(), invalid);
  assert.equal(await draft.getAttribute('aria-invalid'), 'true');
  assert.ok(await node.evaluate((input) => input === document.activeElement && input.selectionStart === 12 && input.selectionEnd === 19));
  const after = await page.locator('.card-main').evaluate((card) => card.getBoundingClientRect().top);
  assert.ok(Math.abs(before - after) < 2, `Reading position moved ${before} -> ${after}`);
  const url = new URL(page.url());
  assert.equal(url.searchParams.get('flags'), 'FSt');
  assert.equal(url.searchParams.has('refresh'), false);
  assert.equal(url.hash, '#keep');
  const apiCalls = monitored.filter((r) => r.id === '20202');
  assert.deepEqual(apiCalls.map((r) => [r.quick, r.view.refresh, r.view.noFather, r.view.noSon, r.view.translationOnly]),
    [[true, '1', '1', '1', '1'], [true, '1', '1', '1', '1'], [false, undefined, '1', '1', '1']]);
  assert.deepEqual(apiCalls.map((r) => r.continuation), [undefined, undefined, continuation]);
  assert.ok(apiCalls.every((r) => r.view.url === '/fixture/status/20202' && r.trace === undefined));
  assert.ok(!(await page.content()).includes(continuation) && !page.url().includes(continuation));
  assert.equal(await page.locator('.content-grid .side-actions > :last-child').getAttribute('class'), 'card-trace');
  assert.equal(await page.locator('.side-actions .reference-value').textContent(), '#trace-pair');
  assert.equal(await page.locator('.side-actions .reference-request').textContent(), '请求 request-full');
  assert.doesNotMatch(await page.locator('.side-actions .card-trace').textContent(), /null|undefined/);
  assert.equal(await page.locator('.side-actions .card-trace a').count(), 0);
  await page.locator('.side-actions').getByRole('button', { name: '复制编号' }).click();
  await page.locator('.side-actions .card-trace').getByText('已复制', { exact: true }).waitFor();
  assert.equal(await readClipboard(page), 'trace-pair\nrequest-full');
  await page.getByRole('button', { name: /无引用/ }).click();
  await page.waitForURL((url) => url.searchParams.get('flags') === 'Ft');
  await page.locator('.card-main').waitFor();
  const last = monitored.filter((r) => r.id === '20202').at(-1);
  assert.equal(last.view.refresh, undefined);
  assert.equal(last.view.noSon, undefined);
  assert.equal(last.continuation, undefined, 'Continuation leaked into later navigation');
  await page.goto(`${base}/i/article/81818`);
  await page.getByText('Article completed', { exact: true }).waitFor();
  assert.deepEqual(monitored.filter((r) => r.id === '81818').map(({ view, continuation, trace }) => [view.url, continuation, trace]),
    [['/i/article/81818', undefined, undefined], ['/i/article/81818', continuation, undefined]]);
  assert.equal(await page.locator('.side-actions .reference-request').textContent(), '请求 article-full');

  await openPost(page, base, '10101', '?refresh=on&f=1');
  assert.deepEqual(Object.fromEntries(new URL(page.url()).searchParams), { f: '1' });
  assert.equal(monitored.at(-1).view.refresh, '1');
  await openPost(page, base, '20202');
  if (mobile) await dockCases(page, draft);
  else {
    const [position, sidebar, post] = await page.evaluate(() => [getComputedStyle(document.querySelector('.side-rail')).position,
      document.querySelector('.side-rail').getBoundingClientRect().left, document.querySelector('.main-col').getBoundingClientRect().right]);
    assert.equal(position, 'sticky');
    assert.ok(sidebar > post);
    await screenshot(page, 'desktop');
  }

  await openPost(page, base, '30303');
  const fullError = page.locator('.enrichment-status');
  const retry = fullError.getByRole('button', { name: '重试补全' });
  await retry.waitFor();
  assert.match(await fullError.textContent(), /补全失败.*TWEET_FAILED.*trace-full-failed.*request-full-failed/s);
  assert.doesNotMatch(await fullError.textContent(), /internal\.invalid/);
  await fullError.getByRole('button', { name: '复制编号' }).click();
  await fullError.getByText('已复制', { exact: true }).waitFor();
  assert.equal(await readClipboard(page), 'trace-full-failed\nrequest-full-failed');
  await page.locator('.js-export').click();
  const dialog = page.getByRole('dialog', { name: '导出预览' });
  await confirmImage(dialog);
  assert.equal(monitored.filter((r) => r.id === '30303' && !r.quick).length, 1);
  await page.keyboard.press('Escape');
  await retry.click();
  await page.getByText('Retry translation', { exact: true }).waitFor();
  assert.equal(await page.evaluate(() => document.activeElement?.classList.contains('js-export')), true,
    'enrichment retry did not restore focus to the export action');
  assert.equal(monitored.filter((r) => r.id === '30303' && !r.quick).length, 2);
  assert.ok(monitored.filter((r) => r.id === '30303').every((r) => r.continuation === undefined && r.trace === undefined));
  assert.equal(await page.locator('.side-actions .reference-value').textContent(), '#post-30303');
  await openPost(page, base, '90909');
  await page.getByText('Unpaired full succeeded', { exact: true }).waitFor();
  const fallback = monitored.filter((r) => r.id === '90909');
  assert.deepEqual(fallback.map((r) => [r.quick, r.continuation, r.trace]), [[true, undefined, undefined], [false, undefined, undefined]]);
  assert.equal(await page.getByRole('button', { name: '复制编号' }).count(), 0);
  assert.ok(!(await page.content()).includes('body-only-number'));
  await page.goto(`${base}/fixture/status/40404`);
  await page.getByText('未收到服务器编号。', { exact: true }).waitFor();
  assert.match(await page.locator('.error-state p').textContent(), /NETWORK/);
  assert.equal(await page.getByRole('button', { name: '复制编号' }).count(), 0);
  await page.goto(`${base}/fixture/status/50505`);
  await page.getByText('未收到服务器编号。', { exact: true }).waitFor();
  assert.match(await page.locator('.error-state p').textContent(), /TWEET_FAILED/);
  assert.doesNotMatch(await page.locator('.error-state').textContent(), /Private message|bad \/ trace|private\.invalid/);
  verify();
  await page.close();
  console.log(`${mobile ? '手机' : '桌面'}：共享链接、刷新、延迟补全/重试、错误编号及布局通过`);
}

async function progressCases(context, environment, mobile) {
  const { base } = environment;
  const { page, verify } = await fixturePage(context, base);
  let releaseQuick;
  let releaseFull;
  const quickGate = new Promise((resolve) => { releaseQuick = resolve; });
  const fullGate = new Promise((resolve) => { releaseFull = resolve; });
  await page.route('**/api/tweet?**', async (route) => {
    const quick = new URL(route.request().url()).searchParams.has('quick');
    if (quick) {
      await quickGate;
      return route.fulfill({ json: rootPost('77701', { translationPending: true }),
        headers: { 'x-trace-id': 'progress-trace', 'x-request-id': 'progress-quick', 'x-trace-continuation': 'progress-cont' } });
    }
    await fullGate;
    return reply(route, rootPost('77701', { translation: '完成译文' }), 'progress-trace', 'progress-full');
  });

  await page.goto(`${base}/fixture/status/77701`);
  await page.locator('.parse-progress').waitFor();
  await page.waitForFunction(() => Number(document.querySelector('.parse-progress [role="progressbar"]')?.getAttribute('aria-valuenow')) > 0);
  const loading = await page.evaluate(() => {
    const card = document.querySelector('.parse-progress');
    const track = card.querySelector('.parse-progress-track');
    const fill = card.querySelector('.parse-progress-fill');
    const box = card.getBoundingClientRect();
    return {
      box: { left: box.left, right: box.right, width: box.width }, viewport: innerWidth,
      scrollWidth: document.documentElement.scrollWidth,
      value: Number(track.getAttribute('aria-valuenow')),
      fillWidth: fill.getBoundingClientRect().width,
      trackWidth: track.getBoundingClientRect().width,
    };
  });
  assert.ok(loading.value > 0 && loading.value < 100, `progress value = ${loading.value}`);
  assert.ok(loading.box.left >= 0 && loading.box.right <= loading.viewport + 1, 'loading card overflows viewport');
  assert.ok(loading.scrollWidth <= loading.viewport + 1, 'loading card causes horizontal overflow');
  assert.ok(loading.fillWidth > 0 && loading.fillWidth < loading.trackWidth, 'progress fill is not partial');
  if (mobile) assert.ok(loading.box.width >= loading.viewport - 28, 'mobile progress card is not near full width');
  await page.screenshot({ path: path.join(shots, `progress-${mobile ? 'mobile' : 'desktop'}.png`) });

  releaseQuick();
  await page.locator('.card-main').waitFor();
  await page.locator('.enrichment-status .parse-progress.is-compact').waitFor();
  assert.equal(await page.locator('.enrichment-status .pending').textContent(), '译文补全中…');
  const compact = await page.locator('.enrichment-status .parse-progress.is-compact').evaluate((card) => {
    const box = card.getBoundingClientRect();
    return { width: box.width, viewport: innerWidth, scrollWidth: document.documentElement.scrollWidth };
  });
  assert.ok(compact.width <= compact.viewport, 'compact progress overflows viewport');
  assert.ok(compact.scrollWidth <= compact.viewport + 1, 'compact progress causes horizontal overflow');
  releaseFull();
  await page.locator('.translation-text').waitFor();
  await page.waitForFunction(() => document.querySelector('.enrichment-status')?.hidden === true);
  verify();
  await page.close();
  console.log(`${mobile ? '手机' : '桌面'}：解析进度、译文补全进度与响应式边界通过`);
}

async function dockCases(page, input) {
  await screenshot(page, 'mobile');
  await page.setViewportSize({ width: 667, height: 320 });
  await page.locator('.side-actions').evaluate((dock) => document.documentElement.style.fontSize = '26px');
  await input.fill('https://bad.test/' + 'very-long-address/'.repeat(55));
  await page.locator('.side-parse-submit').click();
  await page.waitForFunction(() => document.querySelector('.side-parse-input').getAttribute('aria-invalid') === 'true');
  const measure = () => page.evaluate(() => {
    const dock = document.querySelector('.side-actions');
    const a = document.querySelector('.side-parse-input').getBoundingClientRect();
    const b = document.querySelector('.side-parse-submit').getBoundingClientRect();
    const d = dock.getBoundingClientRect();
    return { top: d.top, bottom: d.bottom, input: [a.top, a.bottom], submit: [b.top, b.bottom], overflow: document.documentElement.scrollWidth - innerWidth };
  });
  const inside = (value, limit = 320) => {
    assert.ok(value.top >= 0 && value.bottom <= limit + 1 && value.overflow <= 1, JSON.stringify(value));
    for (const [top, bottom] of [value.input, value.submit]) assert.ok(top >= value.top - 1 && bottom <= value.bottom + 1, JSON.stringify(value));
  };
  await page.waitForFunction(() => getComputedStyle(document.querySelector('.side-actions')).getPropertyValue('--dock-height').trim() === '320px');
  inside(await measure());
  await screenshot(page, 'mobile-short-font-scale');
  // Desktop Chrome has no mobile OS keyboard. Feed the platform's resize
  // report to the real browser layout while leaving innerHeight unchanged.
  await page.addInitScript(() => {
    const visual = new EventTarget();
    visual.height = innerHeight;
    visual.offsetTop = 0;
    Object.defineProperty(window, 'visualViewport', { value: visual });
  });
  await page.reload();
  await input.fill('https://bad.test/' + 'long/'.repeat(100));
  await input.focus();
  await page.evaluate(() => {
    document.documentElement.style.fontSize = '26px';
    visualViewport.height = 190;
    visualViewport.dispatchEvent(new Event('resize'));
  });
  await page.waitForFunction(() => document.querySelector('.page').style.getPropertyValue('--dock-inset') === '130px');
  inside(await measure(), 190);
  await page.evaluate(() => scrollTo(0, document.body.scrollHeight));
  const tailVisible = await page.evaluate(() => document.querySelector('.card-main .stats').getBoundingClientRect().bottom <= document.querySelector('.side-actions').getBoundingClientRect().top);
  assert.ok(tailVisible, 'The end of the post is covered by the dock');
  await screenshot(page, 'mobile-keyboard-geometry');
  await page.setViewportSize(viewport);
}

async function canvasCases(page, base) {
  const first = 'https://example.com/a%2Fb?v=one%2Btwo#chapter';
  const distinct = ['https://example.com/a/b?v=one%2Btwo#chapter', 'https://example.com/a%2Fb?v=one+two#chapter', 'https://example.com/a%2Fb?v=one%2Btwo#other'];
  const tracking = first.replace('?v=', '?utm_source=share&v=');
  const parents = rootPost('13', { text: 'A parent', parent: rootPost('12', { text: 'Earlier in the thread' }) });
  const long = rootPost('60606', { text: `${distinct.join('\n')}\n${tracking}\n${bodyLines}\nFooter marker`, linkCard: { url: first, title: 'Resource title' }, parent: parents });
  await page.route('**/api/tweet?**', (route) => reply(route, long));
  await page.addInitScript(() => {
    const data = window.canvasMeasurements = { edges: [], draws: [], output: [] };
    for (const prop of ['width', 'height']) {
      const size = Object.getOwnPropertyDescriptor(HTMLCanvasElement.prototype, prop);
      Object.defineProperty(HTMLCanvasElement.prototype, prop, { ...size, set(value) { size.set.call(this, value); data.edges.push([this.width, this.height]); } });
    }
    const encode = HTMLCanvasElement.prototype.toBlob;
    HTMLCanvasElement.prototype.toBlob = function (...args) { data.output.push(this); return encode.apply(this, args); };
    const fill = CanvasRenderingContext2D.prototype.fillText;
    CanvasRenderingContext2D.prototype.fillText = function (text, ...args) {
      const { f, d } = this.getTransform();
      const y = f + args[1] * d;
      if (y >= 0 && y < this.canvas.height) data.draws.push(text);
      return fill.call(this, text, ...args);
    };
  });
  await openPost(page, base, long.id);
  const links = await page.locator('.card-main .text .url-token').evaluateAll((nodes) => nodes.map((node) => node.getAttribute('href')));
  assert.deepEqual(links, distinct);
  const trigger = page.locator('.js-export');
  await trigger.click();
  const dialog = page.getByRole('dialog', { name: '导出预览' });
  const confirm = await confirmImage(dialog);
  assert.match(await dialog.locator('.viewer-status').textContent(), /仅显示第一页/);
  assert.equal(await dialog.getByRole('checkbox').isChecked(), true);
  const scroll = await page.evaluate(() => scrollY);
  const close = dialog.getByRole('button', { name: '关闭预览' });
  assert.ok(await close.evaluate((node) => node === document.activeElement));
  await page.keyboard.press('Shift+Tab');
  assert.ok(await confirm.evaluate((node) => node === document.activeElement));
  await page.keyboard.press('Tab');
  assert.ok(await close.evaluate((node) => node === document.activeElement));
  await trigger.evaluate((node) => node.focus());
  assert.ok(await close.evaluate((node) => node === document.activeElement));
  const zoom = dialog.getByRole('button', { name: '放大或还原图片' });
  await zoom.focus();
  await page.keyboard.press('Enter');
  assert.equal(await zoom.getAttribute('aria-pressed'), 'true');
  await page.keyboard.press('Space');
  assert.equal(await zoom.getAttribute('aria-pressed'), 'false');
  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'detached' });
  assert.ok(await trigger.evaluate((node) => node === document.activeElement));
  assert.equal(await page.evaluate(() => scrollY), scroll);

  await trigger.click();
  await confirmImage(dialog);
  const paginate = dialog.getByRole('checkbox');
  await paginate.uncheck();
  await confirm.click();
  await dialog.getByText(/单张图片超出尺寸限制/).waitFor();
  await screenshot(page, 'mobile-export-limit');
  await paginate.check();
  await dialog.getByLabel('导出格式').selectOption('image/jpeg');
  const downloads = [];
  page.on('download', (item) => downloads.push(item));
  await confirm.click();
  await dialog.waitFor({ state: 'detached' });
  if (downloads.length < 2) await page.waitForEvent('download');
  const measured = await page.evaluate(() => ({
    edges: canvasMeasurements.edges, draws: canvasMeasurements.draws, sizes: canvasMeasurements.output.map((canvas) => [canvas.width, canvas.height]),
  }));
  assert.ok(measured.edges.every(([w, h]) => w <= 8192 && h <= 8192 && w * h <= 8_000_000));
  assert.ok(measured.sizes.every(([w, h]) => !w && !h), 'Canvas backing store was retained');
  assert.ok(measured.draws.includes('Footer marker'), 'Export cut off the bottom');
  assert.ok(measured.draws.some((line) => line.includes('one+two')), 'Export removed a query-distinct resource');
  assert.ok(measured.draws.some((line) => line.includes('#other')), 'Export removed a fragment-distinct resource');
  assert.ok(!measured.draws.some((line) => line.includes('utm_source')));
  await page.waitForFunction(() => document.activeElement?.classList.contains('js-export'));
  assert.equal(await page.evaluate(() => scrollY), scroll);
  assert.ok(downloads.length >= 2, 'Only one JPEG file was produced');
  const parts = await Promise.all(downloads.map((file) => assertDownload(file, 'jpg')));
  assert.ok(parts.slice(0, -1).every(({ width, height }) => width === 1620 && height === 4800));
  assert.ok(parts.at(-1).height <= 4800 && parts.at(-1).height > 0);
  const error = await page.evaluate(async (tweet) => {
    const { renderImage } = await import('/post-export.js');
    try { await renderImage(tweet, { paginate: true, sliceHeight: 12 }); return ''; }
    catch (error) { return error.message; }
  }, long);
  assert.match(error, /分页上限/);
  console.log(`移动 Canvas：有效 JPEG ${parts.length} 页、超限提示、资源身份、预览缩放、焦点恢复通过`);
}

async function assertDownload(download, ext) {
  assert.ok(download.suggestedFilename().endsWith(`.${ext}`));
  const bytes = await fs.readFile(await download.path());
  if (ext === 'png') assert.equal(bytes.subarray(0, 8).toString('hex'), pngSignature);
  else assert.equal(bytes.readUInt16BE(0), 0xFFD8);
  const { width, height } = await loadImage(bytes);
  return { width, height };
}

async function viewerAndDiagnostics(context, environment, mobile) {
  const { base, hold, release, image } = environment;
  const { page, verify, bad } = await fixturePage(context, base);
  const fixtures = {
    '70707': rootPost('70707', { media: [photo('slow'), photo('second')] }),
    '71717': rootPost('71717', { media: [photo('denied')] }),
    '72727': rootPost('72727', { media: [{ type: 'video', url: 'https://video.twimg.com/private.mp4', videoUrl: 'https://video.twimg.com/private.mp4' }] }),
  };
  await page.route('**/api/tweet?**', (route) => reply(route, fixtures[new URL(route.request().url()).searchParams.get('url').split('/').at(-1)]));
  await openPost(page, base, '70707');
  const trigger = page.getByRole('button', { name: '查看图片 1/2' });
  const dialog = page.getByRole('dialog', { name: '图片查看器' });
  hold('slow');
  const started = image('slow');
  await trigger.click();
  const first = await started;
  const close = dialog.getByRole('button', { name: '关闭查看器' });
  const save = dialog.getByRole('button', { name: '保存 / 分享' });
  assert.ok(await close.evaluate((node) => node === document.activeElement));
  const before = await page.evaluate(() => scrollY);
  await page.keyboard.press('Shift+Tab');
  assert.ok(await save.evaluate((node) => node === document.activeElement));
  await page.keyboard.press('Tab');
  assert.ok(await close.evaluate((node) => node === document.activeElement));
  await page.keyboard.press('ArrowRight');
  await dialog.getByText('2 / 2', { exact: true }).waitFor();
  assert.equal(await first.closed, true, 'Turned-away viewer download kept running');
  first.send();
  await dialog.locator('img[alt="second"][src^="blob:"]').waitFor();
  const zoom = dialog.getByRole('button', { name: '放大或还原图片' });
  await zoom.press('Enter');
  assert.equal(await zoom.getAttribute('aria-pressed'), 'true');
  await zoom.press('Space');
  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'detached' });
  assert.ok(await trigger.evaluate((node) => node === document.activeElement));
  assert.equal(await page.evaluate(() => scrollY), before);

  const shared = image('slow');
  await trigger.click();
  const resource = await shared;
  await save.click();
  await page.keyboard.press('ArrowRight');
  await dialog.getByText('2 / 2', { exact: true }).waitFor();
  // A real download proves the save consumer survived the viewer changing slides.
  const downloaded = page.waitForEvent('download');
  resource.send();
  assert.match((await downloaded).suggestedFilename(), /-1\.jpg$/);
  await dialog.waitFor({ state: 'detached' });
  assert.ok(await trigger.evaluate((node) => node === document.activeElement));
  assert.equal(await page.evaluate(() => scrollY), before);

  const previewLoading = image('slow');
  const exportButton = page.locator('.js-export');
  await exportButton.click();
  const previewResource = await previewLoading;
  const preview = page.getByRole('dialog', { name: '导出预览' });
  await preview.getByRole('button', { name: '关闭预览' }).click();
  assert.equal(await previewResource.closed, true, 'Closing the preview did not abort its pending fetch');
  previewResource.send();
  release('slow');
  await exportButton.click();
  const exportConfirm = await confirmImage(preview);
  const imageBox = await preview.locator('.viewer-image').boundingBox();
  const actionsBox = await preview.locator('.viewer-actions').boundingBox();
  assert.ok(imageBox && imageBox.y >= 0 && imageBox.y + imageBox.height <= actionsBox.y + 1, 'Preview image overlaps action buttons');
  if (mobile) {
    await page.evaluate(() => { window.cancelShare = true; });
    await exportConfirm.click();
    await preview.getByText(/保存导出图片：用户取消/).waitFor();
    await copySummary(page, preview, 'export-save/cancelled', true, false);
    await page.evaluate(() => { window.cancelShare = false; });
  }
  const [png] = await Promise.all([page.waitForEvent('download'), exportConfirm.click()]).catch(async (error) => {
    const state = await preview.count() ? await preview.evaluate((dialog) => ({
      text: dialog.textContent, active: document.activeElement?.outerHTML, body: document.body.style.overflow,
      buttons: [...dialog.querySelectorAll('button')].map((button) => [button.outerHTML.slice(0, 130), button.getBoundingClientRect().toJSON()]),
    })) : 'closed';
    await screenshot(page, 'export-download-failure');
    throw new Error(`${error.message}\nPreview: ${JSON.stringify(state)}\nBrowser errors: ${bad.join(', ')}`);
  });
  assert.equal((await assertDownload(png, 'png')).width, 1620);
  await preview.waitFor({ state: 'detached' });
  assert.ok(await exportButton.evaluate((node) => node === document.activeElement));

  await openPost(page, base, '71717');
  await page.getByRole('button', { name: '查看图片 1/1' }).click();
  await dialog.getByText(/加载图片：服务端返回错误/).waitFor();
  await copySummary(page, dialog, 'photo-load/server', true, true);
  await dialog.getByRole('button', { name: '保存 / 分享' }).click();
  await dialog.getByText(/保存图片：服务端返回错误/).waitFor();
  await copySummary(page, dialog, 'photo-save/server', true, true);
  await page.keyboard.press('Escape');
  await page.evaluate(() => { window.rejectClipboard = true; });
  await page.getByRole('button', { name: '复制原帖链接' }).click();
  await page.getByText(/复制原帖链接：浏览器限制或处理失败/).waitFor();
  await page.evaluate(() => { window.rejectClipboard = false; });
  await copySummary(page, page.locator('.side-actions'), 'copy-link/browser', true, false);
  await openPost(page, base, '72727');
  await page.getByRole('button', { name: '播放视频' }).click();
  await page.getByText(/播放视频：/).waitFor();
  await copySummary(page, page.locator('.video-shell'), /video-play\/(browser|network)/, true, false);
  await page.goto(`${base}/player.html?u=https://video.twimg.com/private.mp4`);
  await page.getByText(/播放视频：/).waitFor();
  await copySummary(page, page.locator('.player-shell'), /video-play\/(browser|network)/, false, false);
  verify();
  await page.close();
  console.log(`${mobile ? '手机' : '桌面'}：双模态、关闭/下载恢复、实际取消/共享、播放/保存/复制本地摘要通过`);
}

async function copySummary(page, panel, code, parse, resource) {
  await panel.getByRole('button', { name: '复制诊断摘要' }).click();
  await panel.locator('.local-diagnostic').getByText('已复制', { exact: true }).waitFor();
  const summary = await readClipboard(page);
  const [operation, time, hasParse, hasResource, extra] = summary.split('\n');
  if (code instanceof RegExp) assert.match(operation, code); else assert.equal(operation, `操作码：${code}`);
  assert.match(time, /^时间：\d{4}-\d{2}-\d{2}T[0-9:.]+Z$/);
  assert.equal(hasParse, `解析编号：${parse ? '有' : '无'}`);
  assert.equal(hasResource, `资源请求编号：${resource ? '有' : '无'}`);
  assert.equal(extra, undefined);
}

async function mediaTraceCases(context, environment) {
  const { base, hold, image, release } = environment;
  const external = 'https://synthetic.invalid/api/img';
  const { page, verify } = await fixturePage(context, base, external);
  const quickLink = 'fixture.quick.opaque-link';
  const fullLink = 'fixture.full.opaque-link';
  const errorLink = 'fixture.error.not-accepted';
  const post = rootPost('81818', { media: [photo('trace-photo')] });
  const scope = `/fixture/status/${post.id}`;
  const localImage = (key) => `/api/img?u=${encodeURIComponent(photo(key).url)}`;
  const fullGate = deferred();
  const leaks = [];
  const containsLink = (text) => [quickLink, fullLink, errorLink].some((link) => text.includes(link));
  page.on('console', (message) => { if (containsLink(message.text())) leaks.push('console'); });
  page.on('request', (request) => { if (containsLink(request.url())) leaks.push('request URL'); });
  const tweetRequestLinks = [];
  await page.route('**/api/tweet?**', async (route) => {
    const request = route.request();
    const params = new URL(request.url()).searchParams;
    const quick = params.has('quick');
    const path = params.get('url');
    tweetRequestLinks.push(request.headers()[mediaTraceHeader]);
    if (path.endsWith('/82828') && quick) {
      return route.fulfill({ status: 503, headers: { [mediaTraceHeader]: errorLink } });
    }
    if (path === scope && !quick) await fullGate.promise;
    const token = path === scope ? (quick ? quickLink : fullLink)
      : path.endsWith('/83838') && quick ? quickLink : undefined;
    const tweet = path === scope ? { ...post, translation: quick ? '' : 'Full media translation', translationPending: quick }
      : rootPost(path.split('/').at(-1));
    return route.fulfill({ json: tweet, headers: token ? { [mediaTraceHeader]: token } : {} });
  });

  const nativeImage = page.waitForRequest((request) => request.resourceType() === 'image' && request.url().includes('trace-photo.jpg'));
  await openPost(page, base, post.id);
  assert.equal((await nativeImage).headers()[mediaTraceHeader], undefined, 'Native image must stay unlinked');
  hold('trace-photo');
  const quickStarted = image('trace-photo');
  await page.getByRole('button', { name: '查看图片 1/1' }).click();
  const quickPhoto = await quickStarted;
  assert.equal(quickPhoto.link, quickLink);
  fullGate.resolve();
  await page.getByText('Full media translation', { exact: true }).waitFor();
  quickPhoto.send();
  const gallery = page.getByRole('dialog', { name: '图片查看器' });
  await gallery.locator('img[src^="blob:"]').waitFor();
  await page.keyboard.press('Escape');

  const fullStarted = image('trace-photo');
  await page.locator('.js-export').click();
  const fullPhoto = await fullStarted;
  assert.equal(fullPhoto.link, fullLink);
  fullPhoto.send();
  const preview = page.getByRole('dialog', { name: '导出预览' });
  const confirm = await confirmImage(preview);
  await preview.locator('.export-format').selectOption('image/jpeg');
  const savedPhoto = image('trace-photo');
  const savedFile = page.waitForEvent('download');
  await confirm.click();
  const forSave = await savedPhoto;
  assert.equal(forSave.link, fullLink);
  forSave.send();
  await assertDownload(await savedFile, 'jpg');
  release('trace-photo');
  await preview.waitFor({ state: 'detached' });
  await page.getByRole('button', { name: '复制原帖链接' }).click();
  await page.getByText('已复制', { exact: true }).waitFor();
  assert.equal(await readClipboard(page), post.url);

  const concurrentURL = localImage('trace-overlap');
  const releaseConcurrent = deferred();
  const seen = [];
  const routeRequest = (path) => page.route((url) => url.href === base + path, async (route) => {
    seen.push([path, route.request().headers()[mediaTraceHeader]]);
    if (path === concurrentURL) await releaseConcurrent.promise;
    await route.fulfill({ body: 'fixture' });
  });
  const otherMedia = ['/api/video/preview.mp4?u=fixture', '/api/hls?u=fixture', `/api/card/${post.id}?cover=1`];
  const notMedia = '/api/img-not-a-proxy?u=fixture';
  const redirect = localImage('trace-redirect');
  const unlinkedRedirect = localImage('trace-local-redirect');
  await Promise.all([concurrentURL, notMedia, ...otherMedia].map(routeRequest));
  const outbound = [];
  await page.route((url) => url.origin + url.pathname === external, (route) => {
    outbound.push([route.request().url(), route.request().headers()[mediaTraceHeader]]);
    return route.fulfill({ headers: { 'access-control-allow-origin': '*' }, body: 'external fixture' });
  });
  const observe = (path) => page.waitForRequest((request) => request.url() === base + path);
  const blocked = observe(redirect);
  const followed = observe(unlinkedRedirect);
  const arrivals = Promise.all([quickLink, fullLink, undefined].map((link) => page.waitForRequest((request) =>
    request.url() === base + concurrentURL && request.headers()[mediaTraceHeader] === link))).finally(releaseConcurrent.resolve);
  const requests = page.evaluate(async ({ scope, concurrentURL, otherMedia, notMedia, external, redirect, unlinkedRedirect }) => {
    const { tweetRequests } = await import('/tweet-request.js');
    const pair = tweetRequests(scope, {});
    const quick = await pair.quick();
    const full = await pair.full();
    const fallback = tweetRequests('/fixture/status/83838', {});
    await fallback.quick();
    const withoutLink = await fallback.full();
    const rejected = tweetRequests('/fixture/status/82828', {});
    const error = await rejected.quick().catch((failure) => failure.code);
    const afterError = await rejected.full();
    const overlap = Promise.all([quick, quick, full, withoutLink].map(({ mediaFetch }) => mediaFetch(concurrentURL)));
    const cross = await full.mediaFetch(external).then(({ blob }) => blob.text());
    const redirectFailure = await full.mediaFetch(redirect).catch((failure) => failure.kind);
    await Promise.all(otherMedia.map((path) => full.mediaFetch(path)));
    await full.mediaFetch(notMedia);
    const unlinked = await afterError.mediaFetch(unlinkedRedirect);
    return { cross, redirectFailure, error, unlinkedType: unlinked.blob.type, sizes: (await overlap).map(({ blob }) => blob.size) };
  }, { scope, concurrentURL, otherMedia, notMedia, external, redirect, unlinkedRedirect });
  const [, rejectedRedirect, followedRedirect, results] = await Promise.all([arrivals, blocked, followed, requests]);
  assert.equal(rejectedRedirect.headers()[mediaTraceHeader], fullLink);
  assert.equal(followedRedirect.headers()[mediaTraceHeader], undefined);
  assert.equal(results.unlinkedType, 'image/svg+xml');
  assert.equal(results.cross, 'external fixture');
  assert.equal(results.redirectFailure, 'network');
  assert.equal(results.error, 'HTTP_503');
  assert.deepEqual(results.sizes, [7, 7, 7, 7]);
  assert.deepEqual(outbound, [[external, undefined]], 'Only the unlinked external probe may leave the origin');
  assert.deepEqual(seen.filter(([path]) => path === concurrentURL).map(([, link]) => link).sort(), [fullLink, quickLink, undefined]);
  for (const path of otherMedia) assert.deepEqual(seen.filter(([url]) => url === path), [[path, fullLink]]);
  assert.deepEqual(seen.filter(([path]) => path === notMedia), [[notMedia, undefined]]);
  assert.ok(tweetRequestLinks.every((value) => value === undefined), 'Media token leaked to parse requests');
  assert.equal(containsLink(await page.content()), false);
  assert.deepEqual(leaks, []);
  verify();
  await page.close();
  console.log('媒体关联：原生无令牌、快照隔离与同快照共享、预览/JPEG、同源白名单、无令牌回退和禁止跳转通过');
}

async function mediaTimeout(context, environment) {
  const { base, hold, image, release } = environment;
  const { page, verify } = await fixturePage(context, base);
  await page.goto(base);
  hold('deadline');
  const started = image('deadline');
  const results = page.evaluate(async () => {
    const { fetchMedia } = await import('/media-resources.js');
    const path = '/api/img?u=https://pbs.twimg.com/media/deadline.jpg';
    return Promise.all([fetchMedia(path, { timeout: 250 }), fetchMedia(path, { timeout: 600 })].map((work) => work.catch((error) => error.kind)));
  });
  const request = await started;
  assert.deepEqual(await results, ['network', 'network']);
  assert.equal(await request.closed, true, 'Last timeout did not terminate the HTTP request');
  request.send();
  release('deadline');
  const size = await page.evaluate(async () => {
    const { fetchMedia } = await import('/media-resources.js');
    return (await fetchMedia('/api/img?u=https://pbs.twimg.com/media/deadline.jpg')).blob.size;
  });
  assert.ok(size > 0, 'Timed-out resource could not be reopened');
  verify();
  await page.close();
  console.log('超时：两个使用者各自到期、最后一个终止下载、可重新加载');
}

export async function runPublicRegressions(suite, executablePath) {
  assert.ok(executablePath, 'Chrome/Edge required; set CHROME_PATH');
  const environment = await startStaticServer();
  let browser;
  try {
    await fs.mkdir(shots, { recursive: true });
    browser = await chromium.launch({ executablePath, headless: true, downloadsPath: shots });
    for (const mobile of [false, true]) {
      const context = await browser.newContext({
        ...(mobile ? { ...devices['iPhone 13'], viewport, defaultBrowserType: 'chromium' } : { viewport: { width: 1280, height: 900 } }),
        acceptDownloads: true,
      });
      try {
        await context.grantPermissions(['clipboard-read', 'clipboard-write'], { origin: environment.base });
        if (suite === 'web') {
          await reviewCases(context, environment, mobile);
          await progressCases(context, environment, mobile);
          if (mobile) {
            await context.addInitScript({ path: qrScript });
            await checkMobileExportSnapshot(context, environment.base);
          }
        } else {
          await viewerAndDiagnostics(context, environment, mobile);
          if (mobile) {
            const { page, verify } = await fixturePage(context, environment.base);
            await canvasCases(page, environment.base);
            verify();
            await page.close();
            await checkMobileExportTypography(context, environment.base);
            await mediaTraceCases(context, environment);
            await mediaTimeout(context, environment);
          }
        }
      } finally {
        await context.close();
      }
    }
  } finally {
    await browser?.close();
    environment.server.closeAllConnections();
    await new Promise((resolve) => environment.server.close(resolve));
  }
}
