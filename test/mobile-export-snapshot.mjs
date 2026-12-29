import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import fs from 'node:fs/promises';

const quote = {
  id: '2135014212271550877', url: 'https://x.com/quoted/status/2135014212271550877',
  author: { name: 'Quoted', screenName: 'quoted' }, text: 'Quote only',
};
const root = {
  id: '2135554079753711864', url: 'https://x.com/michael_chomsky/status/2135554079753711864',
  author: { name: 'Root', screenName: 'michael_chomsky' }, text: 'Root source', quote,
};

async function checkPage(page, expected) {
  const actual = await page.evaluate(() => {
    const qr = document.querySelector('.card-main > .head > .qr-canvas');
    const pixels = qr.getContext('2d').getImageData(0, 0, qr.width, qr.height);
    return {
      qr: jsQR(pixels.data, pixels.width, pixels.height, { inversionAttempts: 'attemptBoth' })?.data,
      link: document.querySelector('.side-actions a').href,
      text: document.querySelector('.card-main .text').textContent,
      translation: document.querySelector('.card-main > .translation .translation-text')?.textContent,
      quote: document.querySelector('.quote-card .quote-text')?.textContent,
      trace: document.querySelector('.card-trace .reference-value').textContent,
      id: document.querySelector('.card-main').dataset.postId,
    };
  });
  assert.deepEqual(actual, {
    qr: expected.url, link: expected.url, text: expected.text, translation: expected.translation,
    quote: expected.quote?.text, trace: `#${expected.traceId}`,
    id: expected.id,
  });
}

async function checkExport(page, expected, jpeg = false) {
  const preview = page.locator('.export-overlay .viewer-image');
  await preview.waitFor();
  await checkPage(page, expected);
  // 比较实际预览和下载文件，另用明确的 fixture 校验其像素。
  const result = await preview.evaluate(async (img, { expected, jpeg }) => {
    await img.decode();
    const canvas = document.createElement('canvas');
    canvas.width = img.naturalWidth;
    canvas.height = img.naturalHeight;
    const ctx = canvas.getContext('2d');
    ctx.drawImage(img, 0, 0);
    const pixels = ctx.getImageData(canvas.width * 0.75, 0, canvas.width / 4, canvas.height);
    const qr = jsQR(pixels.data, pixels.width, pixels.height, { inversionAttempts: 'attemptBoth' })?.data;
    const drawn = window.drawnText.slice();
    const digest = async (blob) => Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256', await blob.arrayBuffer())));
    const png = await digest(await (await fetch(img.src)).blob());
    const { renderImage } = await import('/post-export.js');
    const reference = await digest(await renderImage(expected));
    const matches = png.every((byte, i) => byte === reference[i]);
    const saved = jpeg ? await digest(await renderImage(expected, { mime: 'image/jpeg', paginate: true })) : png;
    return { qr, drawn, matches, saved };
  }, { expected, jpeg });
  assert.equal(result.qr, expected.url);
  for (const text of [expected.text, expected.translation, expected.quote?.text].filter(Boolean)) {
    assert.ok(result.drawn.includes(text), `预览缺少 ${text}: ${JSON.stringify(result.drawn)}`);
  }
  assert.equal(result.drawn.includes(`#${expected.traceId}`), false, `预览不应绘制作者日志编号：#${expected.traceId}`);
  assert.ok(result.matches, '预览 PNG 与预期主帖快照不同');
  if (jpeg) {
    await page.selectOption('.export-format', 'image/jpeg');
    await page.check('.export-paginate');
  }
  const download = page.waitForEvent('download');
  await page.getByRole('button', { name: '确认导出' }).tap();
  const file = await download;
  assert.ok(file.suggestedFilename().endsWith(jpeg ? '.jpg' : '.png'));
  const saved = createHash('sha256').update(await fs.readFile(await file.path())).digest();
  assert.deepEqual(saved, Buffer.from(result.saved), '下载文件与快照不同');
  await preview.waitFor({ state: 'detached' });
}

export async function checkMobileExportSnapshot(context, base) {
  const page = await context.newPage();
  page.setDefaultTimeout(8000);
  try {
    await page.addInitScript(() => {
      Object.defineProperty(navigator, 'canShare', { value: () => false });
      window.drawnText = [];
      const fill = CanvasRenderingContext2D.prototype.fillText;
      CanvasRenderingContext2D.prototype.fillText = function (...args) {
        window.drawnText.push(args[0]);
        return fill.apply(this, args);
      };
    });
    const quick = { ...root, translationPending: true, traceId: 'AAA00001' };
    const full = { ...root, text: 'Complete source', translation: '完整译文', traceId: 'BBB00002' };
    const next = { id: '9403', author: { name: 'Next', screenName: 'fixture' }, text: 'Next source',
      url: 'https://x.com/fixture/status/9403', traceId: 'CCC00003' };
    const reply = (route, { traceId, ...json }) => route.fulfill({ headers: { 'x-trace-id': traceId }, json });
    const requests = [];
    let release;
    const holdFull = () => new Promise((resolve) => { release = resolve; });
    let gate = holdFull();
    await page.route('**/api/tweet**', async (route) => {
      const params = new URL(route.request().url()).searchParams;
      if (params.get('url') === '/fixture/status/9403') return reply(route, { ...next, url: '' });
      if (params.has('quick')) return reply(route, { ...quick, url: `${root.url}?s=20&t=${'a'.repeat(185)}` });
      const index = requests.push(params.get('url'));
      await gate;
      if (index === 1) return reply(route, { ...full, url: quote.url });
      if (index === 2) return route.fulfill({ status: 503, json: { error: { message: 'Unavailable' } } });
      if (index === 3) return reply(route, { ...quote, traceId: 'DDD00004' });
      return reply(route, { ...full, text: 'Retry source', traceId: 'EEE00005' });
    });
    const path = new URL(root.url).pathname;
    async function exportWhilePending() {
      const started = page.waitForRequest((r) => r.url().includes('/api/tweet?url='));
      await page.goto(base + path);
      await started;
      await checkPage(page, quick);
      await page.locator('.js-export').tap();
      release();
    }
    await exportWhilePending();
    await checkExport(page, full, true);
    assert.deepEqual(requests, [path], '补全中导出不得发起第二个 full');

    await page.goto(base + '/fixture/status/9403');
    await page.locator('.js-export').tap();
    await checkExport(page, next);

    // 后台失败和重试误返引用帖时都应保留 quick；再试成功时同步更新页面。
    gate = holdFull();
    await exportWhilePending();
    await checkExport(page, quick);
    const retryButton = page.getByRole('button', { name: '重试补全' });
    await retryButton.tap();
    await page.getByText('FULL_INCOMPLETE', { exact: true }).waitFor();
    await page.locator('.js-export').tap();
    await checkExport(page, quick);
    await retryButton.tap();
    await page.getByText('Retry source', { exact: true }).waitFor();
    await page.evaluate(() => { window.drawnText = []; });
    await page.locator('.js-export').tap();
    const retry = { ...full, text: 'Retry source', traceId: 'EEE00005' };
    await checkExport(page, retry);
    assert.deepEqual(requests, [path, path, path, path]);

    await page.goto(base + path);
    await page.locator('.translation-text').waitFor();
    await page.locator('.js-export').tap();
    await checkExport(page, retry);
    assert.equal(requests.length, 5, '补全后导出不应重新请求');

    await page.route('**/api/tweet**', (route) => reply(route, { ...quote, traceId: 'DDD00004' }));
    await page.goto(base + path);
    await page.locator('.error-state').waitFor();
    assert.equal(await page.locator('.js-export, .qr-canvas').count(), 0);
    console.log('手机补全、根帖/引用、二维码、日志编号、预览与 PNG/JPEG 下载一致 OK');
  } finally {
    await page.close();
  }
}
