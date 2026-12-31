// 导出图 E2E：真实浏览器渲染、下载、二维码解码、JPEG 分页。
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright-core';
import { createCanvas } from '@napi-rs/canvas';
import { startMockUpstream } from './mock-upstream.mjs';
import { browserExecutable, e2eBinary, qrDecoderScript, startE2EServer, tempWorkspace } from './e2e-harness.mjs';
import { checkMobileExportTypography } from './export-typography.mjs';

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const executablePath = browserExecutable();
if (process.argv.includes('--public-only')) {
  const { runPublicRegressions } = await import('./public-browser.e2e.mjs');
  await runPublicRegressions('export', executablePath);
  process.exit(0);
}
const tempDir = tempWorkspace(repo, 'export-e2e');
let mock;
let server;
let base;

// Use the latest successful API response as fixture input, not a page global.
function recordPostResponses(target) {
  const posts = new Map();
  target.on('response', (response) => {
    if (!response.ok() || new URL(response.url()).pathname !== '/api/tweet') return;
    const params = new URL(response.url()).searchParams;
    if (!params.has('url')) return;
    posts.set(params.get('url'), response.json());
  });
  return async () => {
    const body = posts.get(new URL(target.url()).pathname);
    if (!body) throw new Error('Missing post fixture response');
    return body;
  };
}

const LABEL_GAP = 12;

async function assertDomLabelGaps(page) {
  const blocks = await page.evaluate(() => [...document.querySelectorAll('.translation-label')].map((label) => {
    const body = label.nextElementSibling;
    if (!body) return null;
    const lr = label.getBoundingClientRect();
    const br = body.getBoundingClientRect();
    return { label: label.textContent, gap: br.top - lr.bottom };
  }).filter(Boolean));
  if (blocks.length < 2) throw new Error(`未找到译文/原文标题：${blocks.length}`);
  const bad = blocks.filter((block) => Math.abs(block.gap - LABEL_GAP) > 0.5);
  if (bad.length) throw new Error(`标题→正文间距异常：${JSON.stringify(bad)}`);
}

async function measureExportLabelGaps(page) {
  const result = await page.evaluate(async () => {
    const pixel = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=';
    const tweet = {
      id: 'spacing', url: 'https://x.com/alice/status/spacing', lang: 'en',
      createdAt: '2026-12-16T00:00:00Z', likes: 0, replies: 0, retweets: 0, views: 0,
      author: { name: 'Alice', screenName: 'alice', avatar: `data:image/png;base64,${pixel}` },
      text: 'Original body text for spacing measurement.',
      translation: 'Translation body text for spacing measurement.',
      media: [], parent: null, quote: null, poll: null, article: null, communityNote: null, linkCard: null,
    };
    const { renderImage } = await import('/post-export.js');
    const blob = await renderImage(tweet, { scale: 3, mime: 'image/png' });
    const bitmap = await createImageBitmap(blob);
    const canvas = document.createElement('canvas');
    canvas.width = bitmap.width; canvas.height = bitmap.height;
    const ctx = canvas.getContext('2d');
    ctx.drawImage(bitmap, 0, 0);
    const data = ctx.getImageData(0, 0, canvas.width, canvas.height).data;
    const W = canvas.width, H = canvas.height;
    const blue = [], white = [], yellow = [];
    for (let y = 0; y < H; y += 1) {
      let b = 0, w = 0, yl = 0;
      for (let px = 60; px < W - 60; px += 1) {
        const i = (y * W + px) * 4, r = data[i], gg = data[i + 1], bb = data[i + 2];
        if (r < 100 && gg > 100 && gg < 200 && bb > 180) b += 1;
        if (r > 200 && gg > 200 && bb > 200) w += 1;
        if (r > 120 && gg > 80 && gg < 220 && bb < 110 && r - bb > 80) yl += 1;
      }
      if (b > 2) blue.push(y);
      if (w > 2) white.push(y);
      if (yl > 2) yellow.push(y);
    }
    const bands = (rows) => {
      const out = [];
      for (const y of rows) {
        const last = out[out.length - 1];
        if (last && y <= last[1] + 1) last[1] = y;
        else out.push([y, y]);
      }
      return out;
    };
    const blueBands = bands(blue), whiteBands = bands(white), yellowBands = bands(yellow);
    const transLabel = blueBands[0];
    const transBody = transLabel && whiteBands.find((band) => band[0] > transLabel[1] + 2);
    const origLabel = transBody && yellowBands.find((band) => band[0] > transBody[1] + 2 && !whiteBands.some((w) => w[0] <= band[0] && w[1] >= band[1]));
    const origBody = origLabel && whiteBands.find((band) => band[0] > origLabel[1] + 2);
    if (!transLabel || !transBody || !origLabel || !origBody) {
      return { width: W, height: H, transGap: -1, origGap: -1, yellowBands };
    }
    return {
      width: W, height: H,
      transGap: transBody[0] - transLabel[1] - 1,
      origGap: origBody[0] - origLabel[1] - 1,
    };
  });
  if (result.width !== 1620) throw new Error(`导出图宽度异常：${JSON.stringify(result)}`);
  if (result.transGap < 30 || result.origGap < 30) throw new Error(`导出图标题→正文间距不足：${JSON.stringify(result)}`);
  if (Math.abs(result.transGap - result.origGap) > 2) throw new Error(`导出图译文/原文间距不一致：${JSON.stringify(result)}`);
  return result;
}

let browser;
try {
  mock = await startMockUpstream();
  server = await startE2EServer({ repo, binary: e2eBinary(repo, tempDir), build: 'e2e', env: {
    FXTWITTER_BASE: mock.base, VXTWITTER_BASE: mock.base, FXTWITTER_FALLBACK_BASE: mock.base,
    TRANSLATE_BASE: `${mock.base}/v1`, ALLOW_PRIVATE_AI_BASE: '1', ARTICLE_MIRROR_BASE: mock.base,
  }});
  base = server.base;
  browser = await chromium.launch({ executablePath, headless: true });
  const page = await browser.newPage({ acceptDownloads: true, viewport: { width: 900, height: 1200 } });
  const currentPost = recordPostResponses(page);
  const mediaRequests = [];
  page.on('request', (r) => {
    if (r.url().includes('/api/img?u=')) mediaRequests.push(decodeURIComponent(new URL(r.url()).searchParams.get('u') ?? ''));
  });
  const pixel = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');
  const photoDimensions = [[600, 1200], [1200, 600], [900, 900], [400, 800]];
  const fixtureImages = new Map();
  const mockImage = (route) => {
    const source = new URL(route.request().url()).searchParams.get('u') ?? '';
    if (source.includes('broken=1')) return route.fulfill({ status: 404 });
    const match = source.match(/export-row-\d+-(\d+)\.jpg/);
    if (!match) {
      if (source.includes('/export-row-')) throw new Error(`mockImage 未匹配导出夹具 URL：${source}`);
      return route.fulfill({ status: 200, contentType: 'image/png', body: pixel });
    }
    const tall = source.includes('shape=tall');
    const index = Number(match[1]);
    const size = tall ? [200, 6000] : photoDimensions[index];
    if (!size) throw new Error(`mockImage 未知图片序号：${source}`);
    const [width, height] = size;
    const colors = ['#ff0000', '#00ff00', '#0000ff', '#ffff00'];
    // Generate real raster PNGs (not SVG): raster onload is immediately
    // drawable, avoiding an SVG decode race that made canvas assertions flaky.
    const key = `${width}x${height}:${colors[index]}:${tall}`;
    let body = fixtureImages.get(key);
    if (!body) {
      const canvas = createCanvas(width, height);
      const context = canvas.getContext('2d');
      context.fillStyle = colors[index];
      context.fillRect(0, 0, width, height);
      if (tall) {
        // Put marks at both source ends; a cover/crop draw loses them.
        context.fillStyle = '#00ffff';
        context.fillRect(50, 0, 100, 300);
        context.fillStyle = '#ff00ff';
        context.fillRect(50, 5700, 100, 300);
      }
      body = canvas.toBuffer('image/png');
      fixtureImages.set(key, body);
    }
    return route.fulfill({ contentType: 'image/png', body });
  };
  await page.route(/\/api\/img\?u=/, mockImage);
  await page.goto(`${base}/alice/status/300`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.fab');
  await page.locator('.card-main > .translation').waitFor();
  await page.locator('.card-parent').nth(1).waitFor();
  await assertDomLabelGaps(page);
  const labelColors = await page.evaluate(() => {
    const original = document.querySelector('.original-label');
    const translation = document.querySelector('.translation-label:not(.is-partial)');
    return {
      original: original ? getComputedStyle(original).color : null,
      translation: translation ? getComputedStyle(translation).color : null,
    };
  });
  if (labelColors.original !== 'rgb(227, 179, 65)' || labelColors.translation !== 'rgb(29, 155, 240)') {
    throw new Error(`译文/原文标签颜色异常：${JSON.stringify(labelColors)}`);
  }
  const pngGaps = await measureExportLabelGaps(page);
  console.log(`标题→正文间距 OK：DOM ${LABEL_GAP}px，PNG 译文 ${pngGaps.transGap}px / 原文 ${pngGaps.origGap}px`);

  const quoteLabel = await page.locator('.quote-card').evaluate((el) => {
    const tag = el.querySelector('.quote-tag');
    return { text: el.textContent ?? '', tag: tag?.textContent, color: tag ? getComputedStyle(tag).color : '' };
  });
  if (quoteLabel.text.includes('➥') || quoteLabel.tag !== '引用 1' || quoteLabel.color !== 'rgb(142, 146, 152)') {
    throw new Error(`解析页引用标记异常：${JSON.stringify(quoteLabel)}`);
  }
  const order = await page.locator('.quote-card').evaluate((el) => {
    const labels = [...el.querySelectorAll('.translation-label')].map((node) => node.textContent);
    const borders = [...el.querySelectorAll('.quote-translation')].map((node) => getComputedStyle(node).borderTopWidth);
    return { labels, borders, text: el.textContent ?? '' };
  });
  if (order.labels[0] !== '译文' || order.labels[1] !== '原文' ||
      order.text.indexOf('译文') > order.text.indexOf('原文') || order.borders.some((width) => width !== '0px')) {
    throw new Error(`译文/原文 顺序异常：${JSON.stringify(order)}`);
  }
  await page.locator('.fab').first().click();
  await page.waitForSelector('.export-overlay');
  const preview = await page.locator('.viewer-image[src]').evaluate(async (img) => {
    await img.decode();
    return { complete: img.complete, width: img.naturalWidth, height: img.naturalHeight };
  });
  if (!preview.complete || preview.width < 600) throw new Error(`预览图未渲染：${JSON.stringify(preview)}`);
  if (!(await page.locator('.export-no-media').count())) throw new Error('导出预览缺少无图模式开关');
  const previewSrc = await page.locator('.viewer-image').getAttribute('src');
  await page.check('.export-no-media');
  await page.waitForFunction((previous) => {
    const img = document.querySelector('.viewer-image');
    return img?.complete && img.naturalWidth > 0 && img.src !== previous &&
      !document.querySelector('.export-no-media')?.disabled;
  }, previewSrc);
  const noMediaPreview = await page.locator('.viewer-image[src]').evaluate(async (img) => {
    await img.decode();
    return { complete: img.complete, width: img.naturalWidth, height: img.naturalHeight };
  });
  if (!noMediaPreview.complete || noMediaPreview.width !== preview.width ||
      !(await page.locator('.export-no-media').isChecked())) {
    throw new Error(`无图模式预览未重绘：${JSON.stringify({ preview, noMediaPreview })}`);
  }

  await page.selectOption('.export-format', 'image/jpeg');
  await page.check('.export-paginate');
  const downloadPromise = page.waitForEvent('download', { timeout: 30000 });
  await page.getByRole('button', { name: '确认导出' }).click();
  const download = await downloadPromise;
  const file = path.join(tempDir, 'export.jpg');
  await download.saveAs(file);
  const stat = fs.statSync(file);
  if (stat.size < 1000) throw new Error(`导出文件过小：${stat.size}`);
  console.log(`下载导出 OK：${download.suggestedFilename()}，${(stat.size / 1024).toFixed(1)} KB`);

  await page.addScriptTag({ path: qrDecoderScript });
  const decoded = await page.evaluate(async (tweet) => {
    const { renderImage } = await import('/post-export.js');
    const blob = await renderImage(tweet);
    const bitmap = await createImageBitmap(blob);
    const canvas = document.createElement('canvas');
    canvas.width = bitmap.width;
    canvas.height = bitmap.height;
    const ctx = canvas.getContext('2d');
    ctx.drawImage(bitmap, 0, 0);
    const crop = document.createElement('canvas');
    const cropSize = Math.round(260 * canvas.width / 640);
    crop.width = cropSize + 48;
    crop.height = canvas.height;
    const cctx = crop.getContext('2d');
    cctx.fillStyle = '#0a0a0a';
    cctx.fillRect(0, 0, crop.width, crop.height);
    cctx.drawImage(canvas, canvas.width - crop.width, 0, crop.width, crop.height, 0, 0, crop.width, crop.height);
    const pixels = cctx.getImageData(0, 0, crop.width, crop.height);
    const code = window.jsQR(pixels.data, pixels.width, pixels.height, { inversionAttempts: 'attemptBoth' });
    const digest = await crypto.subtle.digest('SHA-256', await blob.arrayBuffer());
    const hash = [...new Uint8Array(digest)].map((byte) => byte.toString(16).padStart(2, '0')).join('');
    return { text: code?.data ?? null, width: bitmap.width, height: bitmap.height, type: blob.type, hash };
  }, await currentPost());
  if (!decoded.text?.includes('/status/300')) throw new Error(`二维码解码失败：${JSON.stringify(decoded)}`);
  if (decoded.width < 1620) throw new Error(`导出图分辨率过低：${decoded.width}px`);
  console.log(`二维码解码 OK：${decoded.text}（${decoded.width}×${decoded.height} ${decoded.type}）`);

  const grid = await page.evaluate(async (baseTweet) => {
    const tweet = {
      ...baseTweet,
      id: 'grid',
      standalone: false,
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
    const { renderImage } = await import('/post-export.js');
    const blob = await renderImage(tweet);
    const bitmap = await createImageBitmap(blob);
    return { width: bitmap.width, height: bitmap.height };
  }, await currentPost());
  if (grid.width !== 1620 || grid.height < 3000 || grid.height > 8000) throw new Error(`多图纵向卡片形状异常：${JSON.stringify(grid)}`);
  console.log(`多图纵向 OK（${grid.width}×${grid.height}）`);

  await page.goto(`${base}/alice/status/800`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.article-reader');
  const article = await page.evaluate(() => ({
    paragraphs: document.querySelectorAll('.article-body p').length,
    text: document.querySelector('.article-body')?.textContent ?? '',
    quote: !!document.querySelector('.article-quote'),
    toc: document.querySelectorAll('.article-toc a').length,
    source: document.querySelector('.article-source')?.getAttribute('href') ?? '',
    link: document.querySelector('.article-body a')?.getAttribute('href') ?? '',
    tweetLink: document.querySelector('.text a')?.getAttribute('href') ?? '',
  }));
  if (article.paragraphs < 2 || !article.text.includes('第一段正文') || !article.quote || article.toc < 2) {
    throw new Error(`长文章正文未渲染：${JSON.stringify(article)}`);
  }
  if (!article.source.includes('/i/article/88880001') || !article.link.includes('example.com/a') || article.tweetLink !== '/i/article/88880001') {
    throw new Error(`长文章链接异常：${JSON.stringify(article)}`);
  }
  console.log('长文章全文渲染 OK');

  await page.goto(`${base}/alice/status/810`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.article-toc', { timeout: 30000 });
  const longArticle = await page.evaluate(() => ({
    toc: document.querySelectorAll('.article-toc a').length,
    sections: document.querySelectorAll('.article-section').length,
  }));
  if (longArticle.toc < 2 || longArticle.sections < 2) throw new Error(`长文自动分节失败：${JSON.stringify(longArticle)}`);
  console.log(`长文自动分节 OK（${longArticle.sections} 节）`);

  mediaRequests.length = 0;
  await page.goto(`${base}/alice/status/900`, { waitUntil: 'domcontentloaded' });
  await page.locator('.card-main[data-post-id="900"]').waitFor();
  await page.evaluate(async (tweet) => {
    const { renderImage } = await import('/post-export.js');
    (await createImageBitmap(await renderImage(tweet))).close();
  }, await currentPost());
  const seenImages = new Set(mediaRequests.filter((u) => u.includes('/media/mock-') && u.includes('name=large')));
  if (seenImages.size !== 3) throw new Error(`三图导出缺少图片：${seenImages.size} ${JSON.stringify([...seenImages])}`);
  const domPhotoState = await page.evaluate(() => [...document.querySelectorAll('.media-item img')].map((img) => img.getAttribute('src')));
  if (domPhotoState.length !== 3) throw new Error(`导出影响 DOM 照片画廊：${JSON.stringify(domPhotoState)}`);
  console.log('三图导出 OK（3 张全部加载，DOM 照片保留）');

  let rowCase = 0;
  const readPhotoPng = (target, fixture, options = {}) => target.evaluate(async ({ fixture, options }) => {
    const { renderImage } = await import('/post-export.js');
    const texts = [];
    const proto = CanvasRenderingContext2D.prototype;
    const originalFillText = proto.fillText;
    proto.fillText = function (value, ...args) {
      texts.push(String(value));
      return originalFillText.call(this, value, ...args);
    };
    const render = async (source) => {
      texts.length = 0;
      const bitmap = await createImageBitmap(await renderImage(source, options));
      const canvas = document.createElement('canvas');
      canvas.width = bitmap.width; canvas.height = bitmap.height;
      const context = canvas.getContext('2d');
      context.drawImage(bitmap, 0, 0);
      const { data } = context.getImageData(0, 0, canvas.width, canvas.height);
      const colors = [[255, 0, 0], [0, 255, 0], [0, 0, 255], [255, 255, 0], [0, 255, 255], [255, 0, 255]];
      const bounds = colors.map(() => ({ minX: bitmap.width, minY: bitmap.height, maxX: -1, maxY: -1 }));
      for (let y = 0, i = 0; y < bitmap.height; y++) for (let x = 0; x < bitmap.width; x++, i += 4) {
        const r = data[i], g = data[i + 1], b = data[i + 2];
        if ((r | g | b) !== 255) continue;
        const index = colors.findIndex((rgb) => r === rgb[0] && g === rgb[1] && b === rgb[2]);
        if (index < 0) continue;
        const box = bounds[index];
        box.minX = Math.min(box.minX, x); box.minY = Math.min(box.minY, y);
        box.maxX = Math.max(box.maxX, x); box.maxY = Math.max(box.maxY, y);
      }
      return { width: bitmap.width, height: bitmap.height, bounds: bounds.map((box) => box.maxX < 0 ? null : box), texts: [...texts] };
    };
    try {
      return await render(fixture);
    } finally {
      proto.fillText = originalFillText;
    }
  }, { fixture, options });

  const photoFixture = (count, { tall = false, ...fields } = {}) => {
    const caseId = ++rowCase;
    return {
      id: '200', url: 'https://x.com/cam/status/200', author: { name: 'Cam', screenName: 'cam' },
      text: '', standalone: true, replies: 22,
      // Deliberately contradict the decoded dimensions.
      media: Array.from({ length: count }, (_, index) => ({
        type: 'photo', url: `https://pbs.twimg.com/media/export-row-${caseId}-${index}.jpg?token=original${tall ? '&shape=tall' : ''}`,
        thumb: `https://pbs.twimg.com/media/export-row-${caseId}-${index}.jpg?name=thumb`, width: 1, height: 1,
      })),
      ...fields,
    };
  };
  const mediaFixture = (types, fields = {}) => {
    const caseId = ++rowCase;
    return {
      id: '200', url: 'https://x.com/cam/status/200', author: { name: 'Cam', screenName: 'cam' },
      text: '', standalone: true, replies: 22,
      media: types.map((type, index) => ({
        type,
        url: `https://pbs.twimg.com/media/export-row-${caseId}-${index}.jpg?token=original`,
        thumb: `https://pbs.twimg.com/media/export-row-${caseId}-${index}.jpg?name=thumb`,
        width: 1, height: 1,
      })),
      ...fields,
    };
  };
  const assertRow = ({ width, bounds }, count) => {
    const boxes = bounds.slice(0, count);
    if (width !== 1620 || boxes.some((box) => !box) || bounds.slice(count).some(Boolean)) {
      throw new Error(`独立图像数/输出宽度不符：${JSON.stringify({ count, bounds, width })}`);
    }
    let edge = 54;
    for (const [index, box] of boxes.entries()) {
      const [w, h] = photoDimensions[index];
      const idealWidth = (box.maxY - box.minY + 1) * w / h;
      if (box.minX !== edge || box.minY !== boxes[0].minY || box.maxY !== boxes[0].maxY
          || Math.abs(box.maxX - box.minX + 1 - idealWidth) > 2) {
        throw new Error(`原图行比例、顺序或像素接缝异常：${JSON.stringify(boxes)}`);
      }
      edge = box.maxX + 1;
    }
    if (edge !== width - 54) throw new Error(`图片行未铺满导出内容宽度：${JSON.stringify(boxes)}`);
  };
  const assertVertical = ({ bounds }, count) => {
    const boxes = bounds.slice(0, count);
    if (boxes.some((box, index) => !box || (index && box.minY <= boxes[index - 1].maxY + 20))) {
      throw new Error(`线程/投影/富内容卡片丢失照片或改为横排：${JSON.stringify(bounds)}`);
    }
  };
  const checkPhotoExport = async (target, requests, tweet, photoCount, { originals = true } = {}) => {
    const firstRequest = requests.length;
    const result = await readPhotoPng(target, tweet);
    const expected = tweet.media.slice(0, photoCount).flatMap(({ url, thumb }) => {
      if (originals) return url ? [url] : [];
      const legacyUrl = new URL(url || thumb);
      legacyUrl.searchParams.set('name', 'large');
      return [legacyUrl.href];
    });
    const actual = requests.slice(firstRequest).filter((url) => url.includes('/media/export-row-'));
    if (JSON.stringify(actual.sort()) !== JSON.stringify(expected.sort())) {
      throw new Error(`导出请求了错误的照片：${JSON.stringify({ actual, expected })}`);
    }
    return result;
  };

  const empty = await checkPhotoExport(page, mediaRequests, photoFixture(0), 0);
  if (empty.bounds.some(Boolean)) throw new Error('无媒体导出出现了照片');
  const noMediaBefore = mediaRequests.length;
  const noMedia = await readPhotoPng(page, mediaFixture(['photo', 'photo', 'video', 'gif']), { noMedia: true });
  const noMediaRequests = mediaRequests.slice(noMediaBefore).filter((url) => url.includes('/media/export-row-'));
  if (noMedia.bounds.some(Boolean) || noMediaRequests.length ||
      !noMedia.texts.includes('无图模式：已省略 2 张图片、1 个视频、1 个 GIF')) {
    throw new Error(`无图模式仍显示或请求配图：${JSON.stringify({ noMedia, noMediaRequests })}`);
  }
  const noMediaPreviewBefore = mediaRequests.length;
  const noMediaText = await readPhotoPng(page, photoFixture(1, {
    standalone: false,
    linkCard: {
      url: 'https://example.com/no-media', domain: 'example.com', title: 'Link title',
      description: 'Link description', image: 'https://pbs.twimg.com/media/export-nomedia-link.jpg',
    },
    article: {
      title: 'Article title', url: 'https://x.com/i/article/1',
      cover: 'https://pbs.twimg.com/media/export-nomedia-cover.jpg',
      previewText: 'Article preview', body: [{ text: 'Article body' }],
    },
  }), { noMedia: true });
  const previewRequests = mediaRequests.slice(noMediaPreviewBefore)
    .filter((url) => url.includes('/media/export-row-') || url.includes('/media/export-nomedia-'));
  if (previewRequests.length || noMediaText.bounds.some(Boolean) ||
      !noMediaText.texts.some((text) => text.includes('Link title')) ||
      !noMediaText.texts.some((text) => text.includes('Article title'))) {
    throw new Error(`无图模式丢失文字预览卡或仍请求图片：${JSON.stringify({ noMediaText, previewRequests })}`);
  }
  const noMediaThreadBefore = mediaRequests.length;
  const noMediaThread = await readPhotoPng(page, photoFixture(0, {
    id: '201', text: 'Thread body',
    parent: {
      id: '202', url: 'https://x.com/cam/status/202', text: 'Parent body',
      author: { name: 'Parent', screenName: 'parent' },
      media: [{
        type: 'photo', url: 'https://pbs.twimg.com/media/export-nomedia-parent.jpg',
        thumb: 'https://pbs.twimg.com/media/export-nomedia-parent.jpg?name=thumb', width: 1, height: 1,
      }],
    },
    quote: {
      id: '203', url: 'https://x.com/cam/status/203', text: 'Quote body',
      author: { name: 'Quote', screenName: 'quote' },
      media: [{
        type: 'video', url: 'https://pbs.twimg.com/media/export-nomedia-quote.jpg',
        thumb: 'https://pbs.twimg.com/media/export-nomedia-quote.jpg?name=thumb', width: 1, height: 1,
      }],
    },
  }), { noMedia: true });
  const noMediaThreadRequests = mediaRequests.slice(noMediaThreadBefore)
    .filter((url) => url.includes('export-nomedia-parent') || url.includes('export-nomedia-quote'));
  if (noMediaThreadRequests.length || noMediaThread.bounds.some(Boolean) ||
      !noMediaThread.texts.includes('无图模式：已省略 1 张图片、1 个视频')) {
    throw new Error(`父帖/引用帖无图提示或媒体请求异常：${JSON.stringify({ noMediaThread, noMediaThreadRequests })}`);
  }
  for (const count of [1, 2, 3]) assertRow(await checkPhotoExport(page, mediaRequests, photoFixture(count), count), count);
  const overflow = await checkPhotoExport(page, mediaRequests, photoFixture(4), 0);
  if (overflow.bounds.some(Boolean) || overflow.height - empty.height !== 31 * 3
      || !overflow.texts.includes('4 张图片未显示，请查看原帖')) {
    throw new Error(`超量纯图未用省略提示替代照片：${JSON.stringify(overflow)}`);
  }
  const captionText = 'First caption line.\n\nSecond caption line.';
  const caption = await checkPhotoExport(page, mediaRequests, photoFixture(4, { text: captionText }), 0);
  const captionBase = await checkPhotoExport(page, mediaRequests, photoFixture(0, { text: captionText }), 0);
  if (caption.bounds.some(Boolean) || caption.height - captionBase.height !== 31 * 3
      || !caption.texts.includes('4 张图片未显示，请查看原帖')
      || !caption.texts.some((text) => text.includes('First caption line'))) {
    throw new Error(`独立图文超量未省略媒体或丢失正文/提示：${JSON.stringify({ caption, captionBase })}`);
  }
  const noCaption = await checkPhotoExport(page, mediaRequests, photoFixture(3), 3);
  assertRow(noCaption, 3);

  const unavailable = photoFixture(3);
  delete unavailable.media[0].url;
  unavailable.media[1].url += '&broken=1';
  const { bounds: [missing, broken, intact] } = await checkPhotoExport(page, mediaRequests, unavailable, 3);
  if (missing || broken || intact?.minX !== 54 || intact?.maxX !== 1565) {
    throw new Error('缺失或损坏的原图被缩略图替换，或剩余原图未铺满媒体区');
  }

  const tall = await checkPhotoExport(page, mediaRequests, photoFixture(1, { tall: true }), 1);
  const [image, , , , topMark, bottomMark] = tall.bounds;
  if (!image || topMark?.minY !== image.minY || bottomMark?.maxY !== image.maxY
      || image.maxX - image.minX + 1 !== 140 || image.maxY - image.minY + 1 !== 4200
      || tall.height !== empty.height + (1400 + 14) * 3) {
    throw new Error(`超长图被裁切、拉伸或超出旧高度限制：${JSON.stringify(tall)}`);
  }
  for (const fields of [
    { standalone: undefined },
    { standalone: false, parent: { id: '99', text: 'Parent post.' } },
    { standalone: false, article: { title: 'An article' } },
    { standalone: false, poll: { options: [{ label: 'Answer', votes: 1 }] } },
    { standalone: false, linkCard: { url: 'https://example.com/', title: 'A link' } },
    { standalone: false, communityNote: { text: 'A public note' } },
  ]) {
    assertVertical(await checkPhotoExport(page, mediaRequests, photoFixture(4, fields), 4, { originals: false }), 4);
  }
  for (const fields of [
    { possiblySensitive: true },
    { article: { title: 'An article' } },
    { poll: { options: [{ label: 'Answer', votes: 1 }] } },
    { linkCard: { url: 'https://example.com/', title: 'A link' } },
    { communityNote: { text: 'A public note' } },
  ]) {
    const omitted = await checkPhotoExport(page, mediaRequests, photoFixture(4, fields), 0);
    if (omitted.bounds.some(Boolean) || !omitted.texts.includes('4 张图片未显示，请查看原帖')) {
      throw new Error(`独立帖带附加块/敏感标记时未省略超量媒体：${JSON.stringify({ fields, omitted })}`);
    }
  }

  const mixedOverflow = await checkPhotoExport(
    page, mediaRequests, mediaFixture(['photo', 'photo', 'photo', 'video']), 0,
  );
  if (mixedOverflow.bounds.some(Boolean) || mixedOverflow.height - empty.height !== 31 * 3
      || !mixedOverflow.texts.includes('3 张图片、1 个视频未显示，请查看原帖')) {
    throw new Error(`独立混合超量媒体未省略：${JSON.stringify(mixedOverflow)}`);
  }
  const gifOverflow = await checkPhotoExport(
    page, mediaRequests, mediaFixture(['photo', 'photo', 'gif', 'gif']), 0,
  );
  if (gifOverflow.bounds.some(Boolean) || gifOverflow.height - empty.height !== 31 * 3
      || !gifOverflow.texts.includes('2 张图片、2 个 GIF 未显示，请查看原帖')) {
    throw new Error(`独立混合 GIF 超量媒体未省略：${JSON.stringify(gifOverflow)}`);
  }
  const twoGif = await checkPhotoExport(page, mediaRequests, mediaFixture(['gif', 'gif']), 0);
  if (twoGif.bounds.some(Boolean) || twoGif.height - empty.height !== 31 * 3
      || !twoGif.texts.includes('2 个 GIF 未显示，请查看原帖')) {
    throw new Error(`独立双 GIF 未省略：${JSON.stringify(twoGif)}`);
  }
  const partialGifBefore = mediaRequests.length;
  const partialGif = await readPhotoPng(page, mediaFixture(['photo', 'gif', 'gif']));
  const partialGifRequests = mediaRequests.slice(partialGifBefore).filter((url) => url.includes('/media/export-row-'));
  if (!partialGif.bounds[0] || partialGif.bounds.slice(1).some(Boolean)
      || !partialGif.texts.includes('另有 2 个 GIF 未显示，请查看原帖')
      || partialGifRequests.length !== 1 || !partialGifRequests[0].includes('-0.jpg')) {
    throw new Error(`独立照片 + 双 GIF 省略异常：${JSON.stringify({ partialGif, partialGifRequests })}`);
  }
  const oneGifBefore = mediaRequests.length;
  const oneGif = await readPhotoPng(page, mediaFixture(['gif']));
  const oneGifRequests = mediaRequests.slice(oneGifBefore).filter((url) => url.includes('/media/export-row-'));
  if (!oneGif.bounds[0] || oneGif.bounds.slice(1).some(Boolean)
      || oneGifRequests.length !== 1 || oneGif.texts.some((text) => text.includes('未显示'))) {
    throw new Error(`独立单 GIF 未静态展示：${JSON.stringify({ oneGif, oneGifRequests })}`);
  }
  console.log('独立原图 PNG OK（0–4 张、正文、超长图未裁切、逐像素无接缝、旧版/线程/富内容布局、媒体省略与 GIF 规则）');

  const paged = await page.evaluate(async (tweet) => {
    const { renderImage } = await import('/post-export.js');
    const longTweet = {
      ...tweet,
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
    const output = await renderImage(longTweet, { mime: 'image/jpeg', paginate: true });
    return (Array.isArray(output) ? output : [output]).map((blob) => ({ type: blob.type, size: blob.size }));
  }, await currentPost());
  if (paged.length < 2 || paged.some((blob) => blob.type !== 'image/jpeg')) throw new Error(`分页失败：${JSON.stringify(paged)}`);
  console.log(`JPEG 分页 OK：${paged.length} 张`);

  const botHtml = await (await fetch(`${base}/alice/status/300`, { headers: { 'user-agent': 'Twitterbot/1.0' } })).text();
  if (!botHtml.includes('/api/card/300')) throw new Error('OG 预览卡片未指向服务端导出卡');
  console.log('OG 预览卡片指向服务端导出卡 OK');

  const mobile = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 3,
    isMobile: true,
    hasTouch: true,
    acceptDownloads: true,
  });
  try {
    const mobilePage = await mobile.newPage();
    const mobilePost = recordPostResponses(mobilePage);
    const mobileMediaRequests = [];
    mobilePage.on('request', (r) => {
      if (r.url().includes('/api/img?u=')) mobileMediaRequests.push(decodeURIComponent(new URL(r.url()).searchParams.get('u') ?? ''));
    });
    await mobilePage.addInitScript(() => {
      try { Object.defineProperty(navigator, 'canShare', { value: undefined, configurable: true }); } catch { /* ignore */ }
    });
    await mobilePage.route(/\/api\/img\?u=/, mockImage);
    await mobilePage.goto(`${base}/alice/status/300`, { waitUntil: 'domcontentloaded' });
    await mobilePage.waitForSelector('.fab');
    await mobilePage.locator('.card-main > .translation').waitFor();
    await mobilePage.locator('.card-parent').nth(1).waitFor();
    await assertDomLabelGaps(mobilePage);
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
    const preview = mobilePage.locator('.viewer-image[src]');
    await preview.waitFor();
    const box = await preview.boundingBox();
    if (!box || box.width > 390 || box.height > 844) throw new Error(`移动端预览图超出视口：${JSON.stringify(box)}`);
    await mobilePage.locator('.viewer-image').click();
    if (!(await mobilePage.locator('.export-overlay').evaluate((el) => el.classList.contains('zoomed')))) {
      throw new Error('移动端预览图无法放大');
    }
    await mobilePage.locator('.viewer-image').click();
    if (await mobilePage.locator('.export-option').count() !== 3 ||
        await mobilePage.locator('.export-no-media').count() !== 1) throw new Error('移动端导出选项缺失');
    // Response numbers stay in the side rail and do not affect export pixels.
    const mobileRender = await mobilePage.evaluate(async (tweet) => {
      const { renderImage } = await import('/post-export.js');
      const blob = await renderImage(tweet);
      const bitmap = await createImageBitmap(blob);
      const digest = await crypto.subtle.digest('SHA-256', await blob.arrayBuffer());
      return { width: bitmap.width, height: bitmap.height, hash: [...new Uint8Array(digest)].map((byte) => byte.toString(16).padStart(2, '0')).join('') };
    }, await mobilePost());
    if (mobileRender.width !== decoded.width || mobileRender.height !== decoded.height || mobileRender.hash !== decoded.hash) {
      throw new Error(`移动端导出与桌面端不一致：${JSON.stringify({ desktop: { width: decoded.width, height: decoded.height, hash: decoded.hash }, mobile: mobileRender })}`);
    }
    console.log(`移动端导出与桌面端逐像素一致（${mobileRender.width}×${mobileRender.height}）`);
    const mobileDownload = mobilePage.waitForEvent('download', { timeout: 30000 });
    await mobilePage.getByRole('button', { name: '确认导出' }).click();
    await mobileDownload;
    mobileMediaRequests.length = 0;
    await mobilePage.goto(`${base}/alice/status/900`, { waitUntil: 'domcontentloaded' });
    await mobilePage.locator('.card-main[data-post-id="900"]').waitFor();
    await mobilePage.evaluate(async (tweet) => {
      const { renderImage } = await import('/post-export.js');
      (await createImageBitmap(await renderImage(tweet))).close();
    }, await mobilePost());
    const mobileSeen = new Set(mobileMediaRequests.filter((u) => u.includes('/media/mock-') && u.includes('name=large')));
    if (mobileSeen.size !== 3) throw new Error(`移动端三图导出缺少图片：${mobileSeen.size}`);
    assertRow(await checkPhotoExport(mobilePage, mobileMediaRequests, photoFixture(3), 3), 3);
    const mobileOverflow = await checkPhotoExport(mobilePage, mobileMediaRequests, photoFixture(4), 0);
    if (mobileOverflow.bounds.some(Boolean)) throw new Error('390px 超量纯图仍绘制了照片');
    console.log('移动端独立原图横排 OK（390px）');
    console.log('移动端三图导出 OK（3 张全部加载）');
    console.log(`移动端 E2E OK（390×844，预览 ${Math.round(box.width)}×${Math.round(box.height)}）`);
    await checkMobileExportTypography(mobile, base, path.join(repo, 'test-results', 'export-typography'));
  } finally {
    await mobile.close();
  }
  const nestedPage = await browser.newPage({ viewport: { width: 900, height: 1200 } });
  const nestedPost = recordPostResponses(nestedPage);
  try {
    const nestedMediaRequests = [];
    nestedPage.on('request', (r) => {
      if (r.url().includes('/api/img?u=')) nestedMediaRequests.push(decodeURIComponent(new URL(r.url()).searchParams.get('u') ?? ''));
    });
    await nestedPage.route(/\/api\/img\?u=/, mockImage);
    await nestedPage.goto(`${base}/alice/status/1000`, { waitUntil: 'domcontentloaded' });
    await nestedPage.locator('.quote-nested').nth(1).waitFor();
    const untranslated = await nestedPage.evaluate(() => {
      const labels = document.querySelectorAll('.translation-label').length;
      const text = document.querySelector('.text');
      return { labels, marginTop: text ? getComputedStyle(text).marginTop : null, textLen: text?.textContent?.length ?? 0 };
    });
    if (untranslated.labels !== 0 || untranslated.marginTop !== '0px' || untranslated.textLen === 0) {
      throw new Error(`无译文正文布局被改变：${JSON.stringify(untranslated)}`);
    }
    const nestedBlocks = await nestedPage.locator('.quote-nested').count();
    if (nestedBlocks < 2) throw new Error(`嵌套引用未渲染：${nestedBlocks}`);
    const nestedRender = await nestedPage.evaluate(async (tweet) => {
      const { renderImage } = await import('/post-export.js');
      const bitmap = await createImageBitmap(await renderImage(tweet));
      return { width: bitmap.width, height: bitmap.height };
    }, await nestedPost());
    if (nestedRender.height < 900) throw new Error(`嵌套引用导出图高度异常：${nestedRender.height}`);
    const nestedMediaRender = await nestedPage.evaluate(async (tweet) => {
      const { renderImage } = await import('/post-export.js');
      tweet.quote.quote.quote.media = [{
        type: 'photo',
        url: 'https://pbs.twimg.com/nested-e2e.jpg',
        width: 1200,
        height: 600,
      }];
      const blob = await renderImage(tweet);
      const bitmap = await createImageBitmap(blob);
      return { width: bitmap.width, height: bitmap.height };
    }, await nestedPost());
    if (nestedMediaRender.height < nestedRender.height + 200) {
      throw new Error(`嵌套引用图片未进入导出图：${nestedRender.height} -> ${nestedMediaRender.height}`);
    }
    if (!nestedMediaRequests.some((url) => url.includes('nested-e2e.jpg'))) {
      throw new Error('嵌套引用图片未请求');
    }
    const nestedCover = await (await fetch(`${base}/api/card/1000?cover=1`)).arrayBuffer();
    if (nestedCover.byteLength < 1000) throw new Error('封面图生成失败');
    console.log(`嵌套引用 E2E OK（${nestedBlocks} 层，导出图 ${nestedRender.width}×${nestedRender.height}）`);

    // The Node harness predates the Go API's standalone field. Route only
    // this test's projected payloads through the page's normal boot path.
    const standalonePhotos = photoFixture(4);
    const prunedQuote = photoFixture(4, { standalone: false });
    await nestedPage.route(/\/api\/tweet\?/, (route) => {
      const params = new URL(route.request().url()).searchParams;
      if (params.get('url') !== '/cam/status/200') return route.fallback();
      return route.fulfill({ json: params.get('noSon') === '1' ? prunedQuote : standalonePhotos });
    });
    for (const [query, fixture] of [['', standalonePhotos], ['?s=1', prunedQuote]]) {
      await nestedPage.goto(`${base}/cam/status/200${query}`, { waitUntil: 'domcontentloaded' });
      await nestedPage.locator('.card-main[data-post-id="200"]').waitFor();
      const gallery = nestedPage.locator('.card-main .media-item');
      const domPhotos = await gallery.locator('img').evaluateAll((images) => images.map((img) => new URL(img.src).searchParams.get('u')));
      const expected = fixture.media.map(({ url }) => `${url}&name=large`);
      if (JSON.stringify(domPhotos) !== JSON.stringify(expected)) throw new Error(`DOM 照片被裁减或重排：${JSON.stringify(domPhotos)}`);
      if (await nestedPage.locator('.thread, .quote-card').count() || await nestedPage.getByText(/折叠回复|查看原帖中的完整图片|未显示，请查看原帖/).count()) {
        throw new Error('网页出现了不存在的回复/引用或导出提示');
      }
      const png = await readPhotoPng(nestedPage, fixture);
      if (query) {
        assertVertical(png, 4);
      } else if (png.bounds.some(Boolean)) {
        throw new Error('四张独立纯图在网页 PNG 中仍可见');
      }
      const request = nestedPage.waitForRequest((request) => request.resourceType() === 'fetch' && new URL(request.url()).searchParams.get('u') === expected[3]);
      await gallery.nth(3).click();
      await request;
      await nestedPage.getByRole('dialog', { name: '图片查看器' }).locator('.viewer-image[src]').evaluate((img) => img.decode());
      const index = await nestedPage.locator('.viewer-counter').textContent();
      if (index !== '4 / 4') throw new Error('第四张照片无法在查看器中打开');
      await nestedPage.keyboard.press('Escape');
    }
    console.log('页面四图及查看器保留，-S 投影导出仍走旧布局，无虚假折叠回复');
  } finally {
    await nestedPage.close();
  }
  console.log('E2E 全部通过 ✅');
} finally {
  await browser?.close();
  await server?.close();
  mock?.server?.close();
  fs.rmSync(tempDir, { recursive: true, force: true });
}
