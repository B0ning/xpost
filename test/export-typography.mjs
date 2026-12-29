import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import fs from 'node:fs/promises';
import path from 'node:path';
import { createCanvas, loadImage } from '@napi-rs/canvas';
import jsQR from 'jsqr';

// Capture the ink boxes of draws that actually land in the export, including
// glyphs with side bearings. An unchanged DOM or successful download alone
// does not detect the wrong font or overlapping text in a raster image.
export async function watchExportText(page) {
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'canShare', { value: () => false });
    const draws = [];
    window.takeExportText = () => draws.splice(0);
    const proto = CanvasRenderingContext2D.prototype;
    const fillText = proto.fillText;
    let reference;
    const checkedFonts = new Map();
    function textMetrics(ctx) {
      const { width, actualBoundingBoxAscent, actualBoundingBoxDescent } = ctx.measureText('A19%#K');
      return [width, actualBoundingBoxAscent, actualBoundingBoxDescent];
    }
    proto.fillText = function (text, x, y, ...rest) {
      if (text && this.canvas.width >= 540) {
        let textFont = checkedFonts.get(this.font);
        if (textFont === undefined) {
          reference ??= document.createElement('canvas').getContext('2d');
          const shorthand = this.font.match(/^.*?\b\d+(?:\.\d+)?px\s+/)?.[0];
          reference.font = shorthand + getComputedStyle(document.body).fontFamily;
          const expected = textMetrics(reference);
          textFont = textMetrics(this).every((n, i) => Math.abs(n - expected[i]) < 0.1);
          checkedFonts.set(this.font, textFont);
        }
        const box = this.measureText(text);
        const scale = this.getTransform().d;
        draws.push({
          text, x, y, textFont, font: this.font,
          left: x - box.actualBoundingBoxLeft, right: x + box.actualBoundingBoxRight,
          top: y - box.actualBoundingBoxAscent, bottom: y + box.actualBoundingBoxDescent,
          width: this.canvas.width / scale, height: this.canvas.height / scale,
        });
      }
      return fillText.call(this, text, x, y, ...rest);
    };
  });
}

const digest = bytes => createHash('sha256').update(bytes).digest('hex');

async function openPreview(page) {
  await page.evaluate(() => window.takeExportText());
  await page.locator('.js-export').tap();
  const preview = page.locator('.export-overlay .viewer-image');
  await preview.waitFor();
  const image = await preview.evaluate(async (img) => {
    await img.decode();
    const blob = await (await fetch(img.src)).blob();
    const sha = new Uint8Array(await crypto.subtle.digest('SHA-256', await blob.arrayBuffer()));
    return { width: img.naturalWidth, height: img.naturalHeight, hash: Array.from(sha, v => v.toString(16).padStart(2, '0')).join('') };
  });
  return { preview, image, draws: await page.evaluate(() => window.takeExportText()) };
}

async function downloadImage(page, { preview, image }, jpeg, target) {
  if (jpeg) await page.selectOption('.export-format', 'image/jpeg');
  const waiting = page.waitForEvent('download');
  await page.getByRole('button', { name: '确认导出' }).tap();
  const file = await waiting;
  assert.ok(file.suggestedFilename().endsWith(jpeg ? '.jpg' : '.png'));
  const bytes = await fs.readFile(await file.path());
  if (jpeg) assert.equal(bytes.readUInt16BE(0), 0xFFD8, 'Downloaded JPEG header');
  else assert.equal(digest(bytes), image.hash, 'Downloaded PNG differs from the preview');
  const raster = await loadImage(bytes);
  assert.equal(raster.width, image.width, 'Downloaded image lost width');
  assert.equal(raster.height, image.height, 'Downloaded image cropped the footer');
  if (target) {
    await fs.mkdir(path.dirname(target), { recursive: true });
    await fs.writeFile(target, bytes);
  }
  await preview.waitFor({ state: 'detached' });
  return { hash: digest(bytes), raster };
}

function checkText(draw, text) {
  assert.equal(draw?.text, text, `Export missing ${text}`);
  assert.equal(draw.textFont, true, `Wrong digit/letter metrics for ${text}: ${draw.font}`);
  assert.ok(draw.left >= 0 && draw.right <= draw.width && draw.top >= 0 && draw.bottom < draw.height, `Clipped text: ${text}`);
  return draw;
}

function checkFooter(draws, counters, timestamp, mustWrap) {
  const dateIndex = draws.findLastIndex(draw => draw.text === timestamp);
  assert.ok(dateIndex >= counters.length, `Missing footer for ${timestamp}`);
  const stats = counters.map((text, i) => checkText(draws[dateIndex - counters.length + i], text));
  const date = checkText(draws[dateIndex], timestamp);
  for (const [index, stat] of stats.entries()) {
    const later = [...stats.slice(index + 1), date];
    for (const next of later) {
      if (stat.y === next.y) assert.ok(stat.right + 4 <= next.left, `Overlapping footer text: ${stat.text} / ${next.text}`);
      else assert.ok(stat.bottom + 2 <= next.top, `Overlapping footer rows: ${stat.text} / ${next.text}`);
    }
  }
  if (mustWrap !== undefined) assert.equal(date.y > Math.max(...stats.map(s => s.y)), mustWrap, 'Timestamp row did not respond to available width');
  return { statBaselines: stats.map(s => s.y), timestampBaseline: date.y, timestampLeft: date.left };
}

export async function checkExportTypography(page, { handle, trace, bodyLines, counters, timestamp, wrap, parent }, output) {
  const png = await openPreview(page);
  const inspect = (draws) => {
    for (const text of [handle, ...bodyLines]) {
      checkText(draws.find(draw => draw.text === text), text);
    }
    assert.equal(draws.some(draw => draw.text === trace), false, `Export includes author trace row: ${trace}`);
    if (parent) checkFooter(draws, parent.counters, parent.timestamp, parent.wrap);
    return checkFooter(draws, counters, timestamp, wrap);
  };
  const layout = inspect(png.draws);
  if (output) await png.preview.screenshot({ path: `${output}-preview.png` });
  const { hash: pngHash } = await downloadImage(page, png, false, output && `${output}.png`);
  const jpeg = await openPreview(page);
  assert.deepEqual(jpeg.image, png.image, 'Reopening preview changed PNG output');
  const { hash: jpegHash } = await downloadImage(page, jpeg, true, output && `${output}.jpg`);
  assert.deepEqual(inspect(await page.evaluate(() => window.takeExportText())), layout, 'JPEG typography differs from preview');
  return { width: png.image.width, height: png.image.height, ...layout, pngHash, jpegHash };
}

async function checkSharedPresentation(page, base) {
  const { post, readingOrder } = JSON.parse(await fs.readFile(new URL('./fixtures/presentation.json', import.meta.url), 'utf8'));
  const bodies = [post.translation, post.text];
  const handle = `@${post.author.screenName}`;
  const photos = post.media.map(item => item.url);
  const pixel = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64');
  await page.route('**/api/tweet?**', route => {
    const url = new URL(route.request().url()).searchParams.get('url');
    return url?.endsWith(`/status/${post.id}`) ? route.fulfill({ json: post }) : route.fallback();
  });
  await page.route('**/api/img?**', route => {
    const source = new URL(route.request().url()).searchParams.get('u');
    return photos.includes(source?.split('?')[0])
      ? route.fulfill({ contentType: 'image/png', body: pixel }) : route.fallback();
  });
  await page.goto(`${base}/status/${post.id}`, { waitUntil: 'domcontentloaded' });
  const card = page.locator('.card-main');
  await card.locator('.translation-text').waitFor();
  assert.equal(await card.locator('.author .name').textContent(), post.author.name);
  assert.equal(await card.locator('.author .handle').textContent(), handle);
  assert.equal(await page.getByRole('link', { name: '查看原帖' }).getAttribute('href'), post.url);
  assert.deepEqual(await card.locator('.translation-label').evaluateAll(labels => labels.map(label => [label.textContent, label.nextElementSibling.textContent])),
    readingOrder.map((label, i) => [label, bodies[i]]));
  assert.deepEqual(await card.locator('.media-main img').evaluateAll(images => images.map(img => {
    const source = new URL(img.src).searchParams.get('u');
    return source?.split('?')[0];
  })), photos);

  const png = await openPreview(page);
  const { draws } = png;
  const find = text => checkText(draws.find(draw => draw.text === text), text);
  const order = [post.author.name, handle, readingOrder[0], bodies[0], readingOrder[1], bodies[1]].map(find);
  assert.ok(order.every((draw, i) => i === 0 || draw.y > order[i - 1].y), 'Export changed the author/body reading order');
  assert.ok(draws.some(draw => /请查看原帖/.test(draw.text)), 'Overflow should direct the reader to the source');

  const { raster } = await downloadImage(page, png, false);
  const size = Math.ceil(raster.width / 4);
  const crop = createCanvas(size, size);
  const ctx = crop.getContext('2d');
  ctx.drawImage(raster, size - raster.width, 0);
  const pixels = ctx.getImageData(0, 0, size, size);
  assert.equal(jsQR(pixels.data, size, size, { inversionAttempts: 'attemptBoth' })?.data, post.url, 'Downloaded PNG QR has the wrong destination');
  console.log(`共享呈现夹具：Unicode 作者、译文顺序、媒体溢出和 PNG 原帖二维码 OK (${raster.width}×${raster.height})`);
}

export async function checkMobileExportTypography(context, base, shotDir) {
  const page = await context.newPage();
  page.setDefaultTimeout(10000);
  try {
    await watchExportText(page);
    const keys = ['likes', 'retweets', 'replies', 'views', 'bookmarks'];
    const counts = values => Object.fromEntries(keys.map((key, index) => [key, values[index]]));
    const trace = 'ZND1TJBD';
    const url = 'https://t.co/中%25文?q=99%25人&n=(1)';
    const input = [
      '普通数字99%的人，XPost 123。', '25℃以上，约3‰左右，转90°时。',
      '品牌™版占5m²以上。', '版本Ⅳ和½杯café咖啡。', '已有  99%\u00a0的人。', url,
    ].join('\n');
    const lines = [
      '普通数字 99% 的人，XPost 123。', '25℃ 以上，约 3‰ 左右，转 90° 时。',
      '品牌™ 版占 5m² 以上。', '版本 Ⅳ 和 ½ 杯 café 咖啡。', '已有  99%\u00a0的人。', url,
    ];
    const body = lines.join('\n');
    const createdAt = '2026-12-23T13:50:59.000Z';
    const timestamp = '2026/12/23 21:50:59';
    const author = { name: '手机导出', screenName: 'fixture64' };
    const wide = [1234567800000000, 2345678900000000, 3456789100000000, 4567891200000000, 5678912300000000];
    const short = [64, 2, 4, 2030, 8];
    const parent = {
      id: '90', author: { name: '上文', screenName: 'parent90' }, text: '上文测试。',
      createdAt: '2026-12-22T13:50:59.000Z',
      ...counts([6789123400000000, 7891234500000000, 8912345600000000, 1234598700000000, 2345698700000000]),
    };
    const fixtures = new Map([
      ['91', { text: input, values: short }],
      ['92', { text: body, values: wide, parent }],
    ]);
    await page.route('**/api/tweet?**', route => {
      const postPath = new URL(route.request().url()).searchParams.get('url');
      const id = postPath?.split('/').at(-1);
      const fixture = fixtures.get(id);
      if (!fixture) return route.fallback();
      return route.fulfill({ json: {
        id, url: `https://x.com${postPath}`, author, text: `${fixture.text}\n👩‍💻`, createdAt,
        translation: `看「${url}」有99%的人`,
        ...counts(fixture.values), parent: fixture.parent, media: [], standalone: !fixture.parent,
      }, headers: { 'x-trace-id': trace } });
    });
    if (shotDir) await fs.mkdir(shotDir, { recursive: true });
    for (const [id, fixture] of fixtures) {
      await page.goto(`${base}/fixture64/status/${id}`, { waitUntil: 'domcontentloaded' });
      await page.locator(`.card-main[data-post-id="${id}"]`).waitFor();
      const source = page.locator('.card-main .text');
      assert.equal(await source.textContent(), `${body}\n👩‍💻`);
      assert.equal(await source.locator('a').getAttribute('href'), url);
      assert.equal(await page.locator('.card-main .translation-text').textContent(), `看「${url}」有 99% 的人`);
      await checkExportTypography(page, {
        handle: '@fixture64', trace: `#${trace}`, timestamp, wrap: Boolean(fixture.parent),
        bodyLines: [`${url}」`, '有 99% 的人', ...lines],
        counters: fixture.parent ? ['1234567.8B', '2345678.9B', '3456789.1B', '4567891.2B', '5678912.3B'] : ['64', '2', '4', '2K', '8'],
        parent: fixture.parent && {
          counters: ['6789123.4B', '7891234.5B', '8912345.6B', '1234598.7B', '2345698.7B'],
          timestamp: '2026/12/22 21:50:59',
        },
      }, shotDir && path.join(shotDir, fixture.parent ? 'wrapped-footer' : 'regular-footer'));
    }
    console.log('手机导出文字与页脚：预览、实际 PNG/JPEG、同排和换行均 OK');
    await checkSharedPresentation(page, base);
  } finally { await page.close(); }
}
