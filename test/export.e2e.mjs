// 导出图 E2E：真实浏览器渲染、下载、二维码解码、JPEG 分页。
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright-core';
import { startMockUpstream, getFreePort } from './mock-upstream.mjs';

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const candidates = [
  process.env.CHROME_PATH,
  'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
  'C:\\Program Files (x86)\\Google\\Chrome\\Application\\chrome.exe',
  'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
  '/usr/bin/google-chrome',
  '/usr/bin/chromium',
].filter(Boolean);
const executablePath = candidates.find((candidate) => fs.existsSync(candidate));
if (!executablePath) {
  console.error('跳过 E2E：未找到 Chrome/Edge，可用 CHROME_PATH 指定');
  process.exit(0);
}

const mock = await startMockUpstream();
const port = await getFreePort();
const base = `http://127.0.0.1:${port}`;
const server = spawn(process.execPath, ['server.js'], {
  cwd: repo,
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

async function waitForServer() {
  for (let i = 0; i < 40; i++) {
    try {
      if ((await fetch(`${base}/api/health`)).ok) return;
    } catch { /* retry */ }
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  throw new Error('服务未启动');
}

let browser;
try {
  await waitForServer();
  browser = await chromium.launch({ executablePath, headless: true });
  const page = await browser.newPage({ acceptDownloads: true, viewport: { width: 900, height: 1200 } });
  const pixel = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');
  await page.route(/\/api\/img\?u=/, (route) => route.fulfill({ status: 200, contentType: 'image/png', body: pixel }));
  await page.goto(`${base}/alice/status/300`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.fab');
  await page.waitForFunction(() => window.tweet?.translation && window.tweet?.parent?.parent?.id === '98');


  const quoteLabel = await page.locator('.quote-card').evaluate((el) => {
    const tag = el.querySelector('.quote-tag');
    return { text: el.textContent ?? '', tag: tag?.textContent, color: tag ? getComputedStyle(tag).color : '' };
  });
  if (quoteLabel.text.includes('➥') || quoteLabel.tag !== '引用' || quoteLabel.color !== 'rgb(29, 155, 240)') {
    throw new Error(`解析页引用标记异常：${JSON.stringify(quoteLabel)}`);
  }
  await page.locator('.fab').first().click();
  await page.waitForSelector('.export-overlay');
  const preview = await page.locator('.viewer-image').evaluate((img) => ({ complete: img.complete, width: img.naturalWidth, height: img.naturalHeight }));
  if (!preview.complete || preview.width < 600) throw new Error(`预览图未渲染：${JSON.stringify(preview)}`);

  await page.selectOption('.export-format', 'image/jpeg');
  await page.check('.export-paginate');
  const downloadPromise = page.waitForEvent('download', { timeout: 30000 });
  await page.getByRole('button', { name: '确认导出' }).click();
  const download = await downloadPromise;
  const file = path.join(os.tmpdir(), `xpost-export-${Date.now()}.jpg`);
  await download.saveAs(file);
  const stat = fs.statSync(file);
  if (stat.size < 1000) throw new Error(`导出文件过小：${stat.size}`);
  console.log(`下载导出 OK：${download.suggestedFilename()}，${(stat.size / 1024).toFixed(1)} KB`);

  await page.addScriptTag({ path: path.join(repo, 'node_modules/jsqr/dist/jsQR.js') });
  const decoded = await page.evaluate(async () => {
    const blob = await window.renderImage(window.tweet);
    const bitmap = await createImageBitmap(blob);
    const canvas = document.createElement('canvas');
    canvas.width = bitmap.width;
    canvas.height = bitmap.height;
    const ctx = canvas.getContext('2d');
    ctx.drawImage(bitmap, 0, 0);
    const crop = document.createElement('canvas');
    const cropSize = Math.round(260 * canvas.width / 640);
    crop.width = cropSize + 48;
    crop.height = cropSize + 48;
    const cctx = crop.getContext('2d');
    cctx.fillStyle = '#0a0a0a';
    cctx.fillRect(0, 0, crop.width, crop.height);
    cctx.drawImage(canvas, canvas.width - cropSize, 0, cropSize, cropSize, 24, 24, cropSize, cropSize);
    const pixels = cctx.getImageData(0, 0, crop.width, crop.height);
    const code = window.jsQR(pixels.data, pixels.width, pixels.height, { inversionAttempts: 'attemptBoth' });
    const digest = await crypto.subtle.digest('SHA-256', await blob.arrayBuffer());
    const hash = [...new Uint8Array(digest)].map((byte) => byte.toString(16).padStart(2, '0')).join('');
    return { text: code?.data ?? null, width: bitmap.width, height: bitmap.height, type: blob.type, hash };
  });
  if (!decoded.text?.includes('/status/300')) throw new Error(`二维码解码失败：${JSON.stringify(decoded)}`);
  if (decoded.width < 1620) throw new Error(`导出图分辨率过低：${decoded.width}px`);
  console.log(`二维码解码 OK：${decoded.text}（${decoded.width}×${decoded.height} ${decoded.type}）`);

  const grid = await page.evaluate(async () => {
    const tweet = {
      ...window.tweet,
      id: 'grid',
      url: 'https://x.com/alice/status/grid',
      parent: null,
      quote: null,
      poll: null,
      article: null,
      communityNote: null,
      media: Array.from({ length: 4 }, (_, i) => ({
        type: 'photo',
        url: `https://pbs.twimg.com/media/grid-${i}.jpg`,
        width: 1200,
        height: 800,
      })),
    };
    const blob = await window.renderImage(tweet);
    const bitmap = await createImageBitmap(blob);
    return { width: bitmap.width, height: bitmap.height };
  });
  if (grid.width !== 1620 || grid.height > 3000) throw new Error(`多图卡片形状异常：${JSON.stringify(grid)}`);
  console.log(`多图网格 OK（${grid.width}×${grid.height}）`);

  await page.goto(`${base}/alice/status/800`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.article-reader');
  const article = await page.evaluate(() => ({
    paragraphs: document.querySelectorAll('.article-body p').length,
    text: document.querySelector('.article-body')?.textContent ?? '',
    quote: !!document.querySelector('.article-quote'),
    source: document.querySelector('.article-source')?.getAttribute('href') ?? '',
    link: document.querySelector('.article-body a')?.getAttribute('href') ?? '',
    tweetLink: document.querySelector('.text a')?.getAttribute('href') ?? '',
  }));
  if (article.paragraphs < 2 || !article.text.includes('第一段正文') || !article.quote) {
    throw new Error(`长文章正文未渲染：${JSON.stringify(article)}`);
  }
  if (!article.source.includes('/i/article/88880001') || !article.link.includes('example.com/a') || article.tweetLink !== '/i/article/88880001') {
    throw new Error(`长文章链接异常：${JSON.stringify(article)}`);
  }
  console.log('长文章全文渲染 OK');

  const paged = await page.evaluate(async () => {
    const longTweet = {
      ...window.tweet,
      id: '400',
      url: 'https://x.com/alice/status/400',
      text: 'Long post for pagination checks. '.repeat(400),
      parent: null,
      quote: null,
      poll: null,
      article: null,
      communityNote: null,
      media: [],
    };
    const output = await window.renderImage(longTweet, { mime: 'image/jpeg', paginate: true });
    return (Array.isArray(output) ? output : [output]).map((blob) => ({ type: blob.type, size: blob.size }));
  });
  if (paged.length < 2 || paged.some((blob) => blob.type !== 'image/jpeg')) throw new Error(`分页失败：${JSON.stringify(paged)}`);
  console.log(`JPEG 分页 OK：${paged.length} 张`);

  await page.waitForFunction(() => window.__cardPublished === true, null, { timeout: 30000 });
  const botHtml = await (await fetch(`${base}/alice/status/300`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  if (!botHtml.includes('/api/card/300?v=')) throw new Error('OG 预览卡片未使用导出图');
  console.log('OG 预览卡片使用导出图 OK');

  const mobile = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 3,
    isMobile: true,
    hasTouch: true,
    acceptDownloads: true,
  });
  try {
    const mobilePage = await mobile.newPage();
    await mobilePage.addInitScript(() => {
      try { Object.defineProperty(navigator, 'canShare', { value: undefined, configurable: true }); } catch { /* ignore */ }
    });
    await mobilePage.route(/\/api\/img\?u=/, (route) => route.fulfill({ status: 200, contentType: 'image/png', body: pixel }));
    await mobilePage.goto(`${base}/alice/status/300`, { waitUntil: 'domcontentloaded' });
    await mobilePage.waitForSelector('.fab');
    await mobilePage.waitForFunction(() => window.tweet?.translation);
    const overflow = await mobilePage.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    if (overflow > 1) throw new Error(`移动端横向溢出：${overflow}px`);
    const fab = mobilePage.locator('.fab').first();
    const fabBefore = await fab.boundingBox();
    await mobilePage.evaluate(() => scrollTo(0, document.body.scrollHeight));
    await mobilePage.waitForTimeout(150);
    const fabAfter = await fab.boundingBox();
    if (!fabBefore || !fabAfter || Math.abs(fabBefore.y - fabAfter.y) > 2 || fabAfter.y + fabAfter.height > 844) {
      throw new Error(`移动端悬浮按钮未固定：${JSON.stringify({ fabBefore, fabAfter })}`);
    }
    await mobilePage.locator('.fab').first().click();
    await mobilePage.waitForSelector('.export-overlay');
    const box = await mobilePage.locator('.viewer-image').boundingBox();
    if (!box || box.width > 390 || box.height > 844) throw new Error(`移动端预览图超出视口：${JSON.stringify(box)}`);
    await mobilePage.locator('.viewer-image').click();
    if (!(await mobilePage.locator('.export-overlay').evaluate((el) => el.classList.contains('zoomed')))) {
      throw new Error('移动端预览图无法放大');
    }
    await mobilePage.locator('.viewer-image').click();
    if (await mobilePage.locator('.export-option').count() !== 2) throw new Error('移动端导出选项缺失');
    const mobileRender = await mobilePage.evaluate(async () => {
      const blob = await window.renderImage(window.tweet);
      const bitmap = await createImageBitmap(blob);
      const digest = await crypto.subtle.digest('SHA-256', await blob.arrayBuffer());
      return { width: bitmap.width, height: bitmap.height, hash: [...new Uint8Array(digest)].map((byte) => byte.toString(16).padStart(2, '0')).join('') };
    });
    if (mobileRender.width !== decoded.width || mobileRender.height !== decoded.height || mobileRender.hash !== decoded.hash) {
      throw new Error(`移动端导出与桌面端不一致：${JSON.stringify({ desktop: { width: decoded.width, height: decoded.height, hash: decoded.hash }, mobile: mobileRender })}`);
    }
    console.log(`移动端导出与桌面端逐像素一致（${mobileRender.width}×${mobileRender.height}）`);
    const mobileDownload = mobilePage.waitForEvent('download', { timeout: 30000 });
    await mobilePage.getByRole('button', { name: '确认导出' }).click();
    await mobileDownload;
    console.log(`移动端 E2E OK（390×844，预览 ${Math.round(box.width)}×${Math.round(box.height)}）`);
  } finally {
    await mobile.close();
  }
  console.log('E2E 全部通过 ✅');
} finally {
  await browser?.close();
  server.kill();
  mock.server.close();
}
