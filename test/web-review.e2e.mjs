// 网页端审查 E2E：帖内二维码、媒体完整展示、标签与 PC/手机响应式布局。
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { createCanvas, loadImage } from '@napi-rs/canvas';
import jsQR from 'jsqr';
import { chromium } from 'playwright-core';
import { startMockUpstream, getFreePort } from './mock-upstream.mjs';
import { checkMobileExportSnapshot } from './mobile-export-snapshot.mjs';
import { assertPasteInputFonts, assertPostTextFonts } from './post-text-fonts.mjs';

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const shotDir = path.join(repo, 'test-results', 'web-review');

const candidates = [
  process.env.CHROME_PATH,
  'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
  'C:\\Program Files (x86)\\Google\\Chrome\\Application\\chrome.exe',
  'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
  '/usr/bin/google-chrome',
  '/usr/bin/chromium',
].filter(Boolean);
const executablePath = candidates.find((candidate) => fs.existsSync(candidate));
if (process.argv.includes('--public-only')) {
  const { runPublicRegressions } = await import('./public-browser.e2e.mjs');
  await runPublicRegressions('web', executablePath);
  process.exit(0);
}
if (!executablePath) {
  console.error('跳过 E2E：未找到 Chrome/Edge，可用 CHROME_PATH 指定');
  process.exit(0);
}

fs.mkdirSync(shotDir, { recursive: true });
const tempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'xpost-web-review-'));
const serverBin = path.join(tempDir, process.platform === 'win32' ? 'xpostd.exe' : 'xpostd');
const build = spawnSync('go', ['build', '-o', serverBin, './cmd/xpostd'], {
  cwd: path.join(repo, 'go'),
  stdio: 'inherit',
});
if (build.error || build.status !== 0) {
  fs.rmSync(tempDir, { recursive: true, force: true });
  console.error(`E2E 失败：构建 Go xpostd 失败${build.error ? `：${build.error.message}` : ''}`);
  process.exit(build.status || 1);
}

let mock;
try {
  mock = await startMockUpstream();
} catch (error) {
  fs.rmSync(tempDir, { recursive: true, force: true });
  throw error;
}
const port = await getFreePort();
const base = `http://127.0.0.1:${port}`;
const fontFile = (name) => path.join(repo, 'assets', 'fonts', name);
let serverLog = '';
const server = spawn(serverBin, [], {
  cwd: repo,
  env: {
    ...process.env,
    PORT: String(port),
    BUILD: 'web-review',
    PUBLIC_DIR: path.join(repo, 'public'),
    FONT_FILE: fontFile('PingFangSC-Medium.ttf'),
    FONT_FILE_SEMIBOLD: fontFile('PingFangSC-Semibold.ttf'),
    FONT_FILE_EMOJI: fontFile('NotoEmoji-Regular.ttf'),
    FONT_FILE_FALLBACKS: [
      'NotoSansSC-Medium.ttf', 'NotoSansKR-Regular.ttf', 'NotoSansArabic-Regular.ttf',
      'NotoSansThai-Regular.ttf', 'NotoSansDevanagari-Regular.ttf', 'NotoSansKannada-Regular.ttf',
      'NotoEmoji-Regular.ttf',
    ].map(fontFile).join(','),
    FXTWITTER_BASE: mock.base,
    VXTWITTER_BASE: mock.base,
    FXTWITTER_FALLBACK_BASE: mock.base,
    TRANSLATE_BASE: `${mock.base}/v1`,
    ALLOW_PRIVATE_AI_BASE: '1', // The translation mock is loopback-only.
    ARTICLE_MIRROR_BASE: mock.base,
    LOG_LEVEL: 'warn',
  },
  stdio: ['ignore', 'pipe', 'pipe'],
});
const collectLog = (chunk) => {
  serverLog = `${serverLog}${chunk}`.slice(-8000);
};
server.stdout.on('data', collectLog);
server.stderr.on('data', collectLog);

async function waitForServer() {
  for (let i = 0; i < 80; i++) {
    try {
      if ((await fetch(`${base}/api/health`)).ok) return;
    } catch { /* retry */ }
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  throw new Error(`Go 服务未启动${serverLog ? `\n${serverLog}` : ''}`);
}

const photoItem = (id, i) => ({
  type: 'photo',
  url: `https://pbs.twimg.com/media/${id}-p${i}.jpg`,
  width: 1200,
  height: 800,
  alt: `photo ${i}`,
});
const videoItem = (id, i) => ({
  type: 'video',
  url: `https://video.twimg.com/${id}-v${i}.mp4`,
  videoUrl: `https://video.twimg.com/${id}-v${i}.mp4`,
  downloadUrl: `https://video.twimg.com/${id}-v${i}.mp4`,
  thumb: `https://pbs.twimg.com/media/${id}-v${i}.jpg`,
  width: 1280,
  height: 720,
  duration: 65,
});
const gifItem = (id, i) => ({
  type: 'gif',
  url: `https://video.twimg.com/${id}-g${i}.mp4`,
  videoUrl: `https://video.twimg.com/${id}-g${i}.mp4`,
  thumb: `https://pbs.twimg.com/media/${id}-g${i}.jpg`,
  width: 480,
  height: 270,
});

function tweetFixture(id, overrides = {}) {
  return {
    id: String(id),
    url: `https://x.com/fixture/status/${id}`,
    text: `English source post ${id}.`,
    translation: `中文译文 ${id}。`,
    lang: 'en',
    createdAt: '2026-12-16T08:30:00.000Z',
    likes: 1234,
    retweets: 56,
    replies: 7,
    views: 89012,
    bookmarks: 9,
    author: {
      id: 'u1',
      name: `Fixture Author ${id}`,
      screenName: 'fixture',
      avatar: 'https://pbs.twimg.com/profile_images/fixture.jpg',
      verified: true,
    },
    media: [],
    parent: null,
    quote: null,
    quoteOmitted: 0,
    poll: null,
    article: null,
    communityNote: null,
    linkCard: null,
    possiblySensitive: false,
    ...overrides,
  };
}

const fixtures = new Map();
function registerFixture(tweet, extra = {}) {
  fixtures.set(String(tweet.id), { tweet, ...extra });
  return tweet;
}

// 0/1/2/3/4/9+ 纯图片。
for (const [count, id] of [[0, 9100], [1, 9101], [2, 9102], [3, 9103], [4, 9104], [9, 9109]]) {
  registerFixture(tweetFixture(id, {
    media: Array.from({ length: count }, (_, index) => photoItem(id, index)),
  }));
}
registerFixture(tweetFixture(9201, {
  text: 'Two videos in one post.',
  translation: '',
  lang: 'en',
  media: [videoItem(9201, 0), videoItem(9201, 1)],
}));
registerFixture(tweetFixture(9202, {
  text: 'Two GIFs in one post.',
  translation: '',
  lang: 'en',
  media: [gifItem(9202, 0), gifItem(9202, 1)],
}));
registerFixture(tweetFixture(9203, {
  text: 'Mixed media complete rendering.',
  translation: '',
  lang: 'en',
  media: [
    photoItem(9203, 0), photoItem(9203, 1), videoItem(9203, 0), gifItem(9203, 0),
    photoItem(9203, 2), photoItem(9203, 3), photoItem(9203, 4), videoItem(9203, 1),
  ],
}));

// 父帖 / 引用 / 嵌套引用 + 多类型媒体（全部应完整显示）。
const grandParent = tweetFixture(9299, {
  text: '祖父帖：四张图片。',
  translation: '',
  lang: 'zh',
  media: [0, 1, 2, 3].map((i) => photoItem(9299, i)),
});
const parent = tweetFixture(9300, {
  text: 'Parent post with mixed media.',
  translation: '父帖译文：混合媒体。',
  lang: 'en',
  media: [photoItem(9300, 0), photoItem(9300, 1), videoItem(9300, 0), photoItem(9300, 2)],
  parent: grandParent,
});
const deepestQuote = tweetFixture(9304, {
  text: '第三层引用：四张图片。',
  translation: '',
  lang: 'zh',
  media: [0, 1, 2, 3].map((i) => photoItem(9304, i)),
});
const innerQuote = tweetFixture(9303, {
  text: '第二层引用：六张图片。',
  translation: '',
  lang: 'zh',
  media: [0, 1, 2, 3, 4, 5].map((i) => photoItem(9303, i)),
  quote: deepestQuote,
});
const outerQuote = tweetFixture(9302, {
  text: 'First-level quote with five mixed items.',
  translation: '第一层引用译文：五个混合媒体。',
  lang: 'en',
  media: [
    photoItem(9302, 0), photoItem(9302, 1), photoItem(9302, 2),
    videoItem(9302, 0), gifItem(9302, 0),
  ],
  quote: innerQuote,
});
registerFixture(tweetFixture(9301, {
  text: 'Main post replying to a thread and quoting a chain.',
  translation: '主帖译文：回复线程并引用多层帖子。',
  lang: 'en',
  media: [photoItem(9301, 0), photoItem(9301, 1)],
  parent,
  quote: outerQuote,
  quoteOmitted: 1,
}));

// 中文原帖 / 部分译文 / 译文补全 / 仅译文 / 长文与长用户名。
registerFixture(tweetFixture(9401, {
  text: '中文原帖，没有译文，带两张图片。',
  translation: '',
  lang: 'zh',
  media: [photoItem(9401, 0), photoItem(9401, 1)],
}));
registerFixture(tweetFixture(9402, {
  text: 'Original sentence before partial translation.',
  translation: '部分译文',
  translationPartial: true,
  media: [photoItem(9402, 0)],
}));
registerFixture(tweetFixture(9403, {
  text: 'Pending translation source.',
  translation: '补全后的译文',
  pending: true,
}), { pending: true });
registerFixture(tweetFixture(9411, {
  text: 'Pending failure source.',
  translation: '失败兜底译文',
  pending: true,
}), { pending: true, pendingFail: true });
registerFixture(tweetFixture(9412, {
  text: 'Pending timeout source.',
  translation: '超时补全后的译文',
  pending: true,
}), { pending: true });
const onlyParent = tweetFixture(9404, {
  text: 'Parent English source.',
  translation: '父帖中文译文。',
  lang: 'en',
});
const onlyQuote = tweetFixture(9405, {
  text: 'Quote English source.',
  translation: '引用中文译文。',
  lang: 'en',
});
registerFixture(tweetFixture(9406, {
  text: 'Main English source for translation-only view.',
  translation: '主帖中文译文。',
  lang: 'en',
  parent: onlyParent,
  quote: onlyQuote,
  media: [photoItem(9406, 0), photoItem(9406, 1)],
}));
registerFixture(tweetFixture(9408, {
  text: 'Tombstone quote stays visible as a labelled placeholder.',
  translation: '',
  lang: 'en',
  quote: { tombstone: true, author: {}, text: '', media: [] },
}));
const invalidPostUrls = new Map([
  [9410, 'javascript:alert(1)'],
  [9413, 'https://x.com/'],
  [9414, 'https://example.org/fixture/status/9414'],
  [9415, '/fixture/status/9415'],
  [9416, 'https://x.com/other/status/9416oops'],
]);
for (const [id, url] of invalidPostUrls) registerFixture(tweetFixture(id, { url }));
const mobilePasteId = '9800000000000000012';
const mobilePasteUrl = `https://x.com/fixture/status/${mobilePasteId}?s=20&t=${'a'.repeat(185)}`;
const mobilePasteSource = '第一行的原文保留 XPost 和 99%。\n第二行含英文 URL：https://example.com。\n\n第三段保留原有空行。';
const mobilePasteTranslation = 'First translated line.\nSecond translated line.\n\nOriginal blank line stays.';
registerFixture(tweetFixture(mobilePasteId, {
  text: mobilePasteSource,
  translation: mobilePasteTranslation,
  author: { ...tweetFixture(mobilePasteId).author, screenName: 'fixture123' },
}));

const longName = 'VeryLongAuthorNameWithoutSpaces'.repeat(4);
const veryLongText = `长文排版检查 ${'连续文字'.repeat(80)} https://example.com/${'path'.repeat(40)}\nSecond line for wrapping.`;
registerFixture(tweetFixture(9407, {
  url: 'https://mobile.twitter.com/fixture/status/9407/photo/1?s=20#media',
  author: { ...tweetFixture(9407).author, name: longName, screenName: 'longfixtureauthor' },
  text: veryLongText,
  translation: '译文：' + veryLongText,
  lang: 'en',
  media: [0, 1, 2, 3].map((i) => photoItem(9407, i)),
  article: {
    id: '7007',
    title: `长文章排版与目录检查${'VeryLongUnbrokenArticleTitleWord'.repeat(3)}`,
    previewText: '文章摘要。',
    url: 'https://example.com/article/7007',
    body: Array.from({ length: 12 }, (_, i) => ({
      type: i % 5 === 0 ? 'heading' : 'p',
      text: i % 5 === 0
        ? `章节${i + 1}：${'VeryLongSectionHeadingWithoutSpaces'.repeat(3)}`
        : `第 ${i + 1} 段：${'用于验证手机长文排版的正文内容，包含 English words 和数字 12345。'.repeat(2)}${i === 2 ? `UnbrokenArticleBodyToken${'X'.repeat(120)}` : ''}`,
    })),
  },
  poll: {
    options: [
      { label: `选项一${'VeryLongPollOptionLabelWithoutSpaces'.repeat(4)}`, votes: 70, percentage: 70 },
      { label: '选项二', votes: 30, percentage: 30 },
    ],
    totalVotes: 100,
    status: 'closed',
  },
  communityNote: { text: `社区笔记：https://example.com/${'very-long-note-path-segment-'.repeat(8)}` },
}));

function projectTranslationOnly(tweet) {
  if (!tweet) return;
  const original = String(tweet.text ?? '').trim();
  const translated = String(tweet.translation ?? '').trim();
  tweet.translation = '';
  tweet.translationPending = false;
  tweet.translationPartial = false;
  if (original && translated) tweet.text = translated;
  if (tweet.article) {
    if (tweet.article.translatedTitle) {
      tweet.article.title = tweet.article.translatedTitle;
      tweet.article.translatedTitle = '';
    }
    tweet.article.translation = [];
  }
  projectTranslationOnly(tweet.parent);
  projectTranslationOnly(tweet.quote);
}

async function preparePage(page, { mockClipboard = true } = {}) {
  await page.addInitScript((mockClipboard) => {
    window.__copied = null;
    window.__played = [];
    if (mockClipboard) {
      try {
        Object.defineProperty(navigator, 'clipboard', {
          configurable: true,
          value: { writeText: async (value) => { window.__copied = value; } },
        });
      } catch { /* ignore */ }
    }
    HTMLMediaElement.prototype.play = function playStub() {
      window.__played.push(this.src);
      this.dispatchEvent(new Event('play'));
      return Promise.resolve();
    };
  }, mockClipboard);
  await page.route('**/api/img**', (route) => {
    const target = new URL(route.request().url()).searchParams.get('u') ?? '';
    let seed = 0;
    for (let i = 0; i < target.length; i += 1) seed = (seed * 31 + target.charCodeAt(i)) % 360;
    const body = `<svg xmlns="http://www.w3.org/2000/svg" width="1200" height="800"><rect width="100%" height="100%" fill="hsl(${seed},45%,35%)"/><circle cx="600" cy="400" r="180" fill="hsl(${(seed + 120) % 360},55%,55%)"/></svg>`;
    return route.fulfill({ status: 200, contentType: 'image/svg+xml', body });
  });
  await page.route('**/api/video**', (route) => route.fulfill({
    status: 200,
    contentType: 'video/mp4',
    body: Buffer.alloc(0),
  }));
  await page.route('**/api/tweet**', async (route) => {
    const requestUrl = new URL(route.request().url());
    const rawPath = requestUrl.searchParams.get('url') ?? '';
    const match = /^\/fixture\/status\/(\d+)$/.exec(rawPath);
    if (!match) return route.fallback();
    const entry = fixtures.get(match[1]);
    if (!entry) return route.fulfill({ status: 404, contentType: 'application/json', body: '{"error":{"code":"TWEET_NOT_FOUND","message":"not found"}}' });
    const quick = requestUrl.searchParams.get('quick') === '1';
    const tweet = structuredClone(entry.tweet);
    if (entry.pending) {
      if (quick) {
        tweet.translation = '';
        tweet.translationPending = true;
        return route.fulfill({ json: tweet });
      }
      if (entry.pendingFail) {
        return route.fulfill({
          status: 503,
          contentType: 'application/json',
          body: '{"error":{"code":"TWEET_FAILED","message":"解析失败"}}',
        });
      }
      await new Promise((resolve) => setTimeout(resolve, 260));
      tweet.translation = entry.tweet.translation;
      tweet.translationPending = false;
      return route.fulfill({ json: tweet });
    }
    if (requestUrl.searchParams.get('noFather') === '1') tweet.parent = null;
    if (requestUrl.searchParams.get('noSon') === '1') {
      tweet.quote = null;
      tweet.quoteOmitted = 0;
    }
    if (requestUrl.searchParams.get('translationOnly') === '1') projectTranslationOnly(tweet);
    return route.fulfill({ json: tweet, headers: { 'x-trace-id': tweet.traceId } });
  });
}

async function waitTweet(page) {
  await page.waitForSelector('.card-main');
}

async function waitFixture(page, id) {
  await page.locator(`.card-main[data-post-id="${id}"]`).waitFor();
}

async function assertInlineQr(page, label, expectedUrl) {
  const selector = '.card-main > .head > .qr-canvas';
  const layout = await page.evaluate((selector) => {
    const canvas = document.querySelector(selector);
    if (!canvas) return { missing: true };
    const header = canvas.parentElement;
    const avatar = header.querySelector('.avatar');
    if (!avatar) return { missingAvatar: true };
    const author = header.querySelector('.author');
    const box = canvas.getBoundingClientRect();
    const avatarBox = avatar.getBoundingClientRect();
    const headerBox = header.getBoundingClientRect();
    return {
      count: document.querySelectorAll('.qr-canvas').length,
      href: document.querySelector('.side-actions a.fab')?.getAttribute('href'),
      qrUrl: canvas.dataset.qrUrl,
      atTopRight: Math.abs(box.top - headerBox.top) < 1 && Math.abs(box.right - headerBox.right) < 1,
      authorClear: box.left >= author.getBoundingClientRect().right && author.scrollWidth <= author.clientWidth + 1,
      radius: getComputedStyle(avatar).borderTopLeftRadius,
      qr: [box.width, box.height], avatar: [avatarBox.width, avatarBox.height],
      bottomDelta: box.bottom - avatarBox.bottom,
    };
  }, selector);
  const close = (a, b) => Math.abs(a - b) < 1;
  if (layout.count !== 1 || !layout.atTopRight || !layout.authorClear || layout.radius !== '50%' ||
      !layout.qr[0] || !close(layout.qr[0], layout.qr[1]) ||
      !layout.qr.every((side, i) => close(side, layout.avatar[i])) || !close(layout.bottomDelta, 0)) {
    throw new Error(`${label}帖内二维码与头像的尺寸或对齐异常：${JSON.stringify(layout)}`);
  }

  if (layout.href !== expectedUrl || layout.qrUrl !== expectedUrl) {
    throw new Error(`${label}原帖链接不一致：预期 ${expectedUrl}，查看 ${layout.href}，二维码 ${layout.qrUrl}`);
  }
  // Scroll the header clear of the fixed mobile toolbar before sampling browser pixels.
  const qr = page.locator(selector);
  await qr.evaluate((canvas) => canvas.scrollIntoView({ block: 'center' }));
  const image = await loadImage(await qr.screenshot());
  const { width, height } = image;
  const ctx = createCanvas(width, height).getContext('2d');
  ctx.drawImage(image, 0, 0);
  const { data } = ctx.getImageData(0, 0, width, height);
  const text = jsQR(data, width, height, { inversionAttempts: 'attemptBoth' })?.data;
  let dark = 0;
  let light = 0;
  for (let i = 0; i < data.length; i += 4) {
    const value = data[i] + data[i + 1] + data[i + 2];
    if (value < 60) dark += 1;
    else if (value > 700) light += 1;
  }
  const darkCorner = data[0] + data[1] + data[2] < 80;
  let minX = width, minY = height, maxX = -1, maxY = -1;
  for (let y = 0; y < height; y++) for (let x = 0; x < width; x++) {
    const offset = (y * width + x) * 4;
    if (data[offset] > 220 && data[offset + 1] > 220 && data[offset + 2] > 220 && data[offset + 3] > 180) {
      minX = Math.min(minX, x); minY = Math.min(minY, y);
      maxX = Math.max(maxX, x); maxY = Math.max(maxY, y);
    }
  }
  const visible = { width: maxX - minX + 1, height: maxY - minY + 1 };
  if (text !== expectedUrl || !darkCorner || dark / (width * height) < 0.35 || light / (width * height) < 0.08 ||
      visible.width < 45 || visible.height < 45) {
    throw new Error(`${label}帖内二维码无法解码、配色异常或图案过小：${JSON.stringify({ text, dark, light, visible, width, height })}`);
  }
}

async function assertNoOverflow(page, label) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  if (overflow > 1) throw new Error(`${label} 横向溢出：${overflow}px`);
}

async function assertOnlyDarkTheme(page, label) {
  const theme = await page.evaluate(() => {
    const root = getComputedStyle(document.documentElement);
    const body = getComputedStyle(document.body);
    const card = document.querySelector('.card-main, .iv-body.card, .player-shell');
    const button = document.querySelector('.btn');
    const tokens = {};
    for (const name of [
      '--bg', '--surface-1', '--surface-2', '--surface-3', '--border', '--border-strong',
      '--text', '--text-2', '--text-dim', '--primary', '--warn', '--success', '--danger',
      '--shadow-sm', '--shadow-md', '--focus-ring',
    ]) {
      tokens[name] = root.getPropertyValue(name).trim();
    }
    return {
      colorScheme: root.colorScheme,
      bodyBg: body.backgroundColor,
      bodyColor: body.color,
      htmlTheme: document.documentElement.dataset.theme ?? '',
      metaTheme: document.querySelector('meta[name="theme-color"]')?.content ?? '',
      metaScheme: document.querySelector('meta[name="color-scheme"]')?.content ?? '',
      tokens,
      cardBg: card ? getComputedStyle(card).backgroundColor : '',
      buttonBg: button ? getComputedStyle(button).backgroundColor : '',
      toggleCount: document.querySelectorAll('[data-theme-toggle], .theme-toggle, #theme-toggle').length,
      lightControlCount: [...document.querySelectorAll('button, a, label')].filter((node) => /浅色|深色模式|主题切换/.test(node.textContent ?? '')).length,
    };
  });
  const low = (value) => String(value ?? '').trim().toLowerCase();
  const expectToken = (name, value) => {
    if (low(theme.tokens[name]) !== value) {
      throw new Error(`${label} token ${name}=${theme.tokens[name]}，期望 ${value}`);
    }
  };
  expectToken('--bg', '#0a0a0b');
  expectToken('--surface-1', '#111214');
  expectToken('--surface-2', '#1a1b1e');
  expectToken('--surface-3', '#222327');
  expectToken('--text', '#f5f5f6');
  expectToken('--text-2', '#c9cbcf');
  expectToken('--text-dim', '#8e9298');
  expectToken('--primary', '#1d9bf0');
  expectToken('--warn', '#e3b341');
  expectToken('--success', '#00ba7c');
  expectToken('--danger', '#f4212e');
  if (!theme.tokens['--border'].startsWith('rgba(255, 255, 255')) {
    throw new Error(`${label} 边框 token 异常：${theme.tokens['--border']}`);
  }
  if (!theme.tokens['--shadow-md'] || !theme.tokens['--focus-ring'].includes('29, 155, 240')) {
    throw new Error(`${label} elevation/focus token 缺失：${JSON.stringify(theme.tokens)}`);
  }
  if (!/^(only dark|dark only)$/.test(theme.colorScheme) || /light/.test(theme.colorScheme)) {
    throw new Error(`${label} color-scheme 非 only-dark：${theme.colorScheme}`);
  }
  if (theme.htmlTheme !== 'dark' || theme.metaScheme !== 'dark' || low(theme.metaTheme) !== '#0a0a0b') {
    throw new Error(`${label} only-dark 元信息异常：${JSON.stringify(theme)}`);
  }
  if (theme.bodyBg !== 'rgb(10, 10, 11)' || theme.bodyColor !== 'rgb(245, 245, 246)') {
    throw new Error(`${label} 页面背景/文本异常：${JSON.stringify(theme)}`);
  }
  if (theme.cardBg === 'rgb(0, 0, 0)') {
    throw new Error(`${label} 卡片层级未区分纯黑：${JSON.stringify(theme)}`);
  }
  if (theme.buttonBg === 'rgb(0, 0, 0)') {
    throw new Error(`${label} 按钮背景仍为纯黑：${JSON.stringify(theme)}`);
  }
  if (theme.toggleCount !== 0 || theme.lightControlCount !== 0) {
    throw new Error(`${label} 不应出现浅色/主题切换控件：${JSON.stringify(theme)}`);
  }
}

async function assertFocusVisible(page, label) {
  await page.goto(`${base}/`, { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('.go-form');
  await page.evaluate(() => document.activeElement?.blur?.());
  await page.keyboard.press('Tab');
  const focus = await page.evaluate(() => {
    const node = document.activeElement;
    if (!node) return null;
    const style = getComputedStyle(node);
    return {
      tag: node.tagName,
      cls: String(node.className || ''),
      focusVisible: node.matches(':focus-visible'),
      boxShadow: style.boxShadow,
      outlineStyle: style.outlineStyle,
    };
  });
  if (!focus || !focus.focusVisible) throw new Error(`${label} Tab 焦点未触发 :focus-visible：${JSON.stringify(focus)}`);
  if (focus.boxShadow === 'none' && focus.outlineStyle === 'none') {
    throw new Error(`${label} 焦点环不可见：${JSON.stringify(focus)}`);
  }
}

async function assertTranslationLabelGaps(page, label) {
  const bad = await page.evaluate(() => [...document.querySelectorAll('.translation-label')].map((label) => {
    const body = label.nextElementSibling;
    if (!body) return { label: label.textContent, gap: null };
    return { label: label.textContent, gap: body.getBoundingClientRect().top - label.getBoundingClientRect().bottom };
  }).filter((item) => item.gap == null || Math.abs(item.gap - 12) > 0.5));
  if (bad.length) throw new Error(`${label} 译文/原文标签间距异常：${JSON.stringify(bad)}`);
}

async function mediaColumns(page, selector) {
  return page.evaluate((sel) => {
    const el = document.querySelector(sel);
    if (!el) return 0;
    return getComputedStyle(el).gridTemplateColumns.split(' ').filter(Boolean).length;
  }, selector);
}

let browser;
try {
  await waitForServer();
  const version = await (await fetch(`${base}/api/version`)).json();
  if (!String(version.runtime ?? '').startsWith('go') || version.build !== 'web-review') {
    throw new Error(`web-review E2E 未运行在 Go xpostd 上：${JSON.stringify(version)}`);
  }
  browser = await chromium.launch({ executablePath, headless: true });

  const desktopContext = await browser.newContext({
    viewport: { width: 1440, height: 900 },
    deviceScaleFactor: 1,
    acceptDownloads: true,
  });
  const mobileContext = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 3,
    isMobile: true,
    hasTouch: true,
    acceptDownloads: true,
  });
  await desktopContext.addInitScript({ path: path.join(repo, 'node_modules/jsqr/dist/jsQR.js') });
  await mobileContext.addInitScript({ path: path.join(repo, 'node_modules/jsqr/dist/jsQR.js') });

  const desktop = await desktopContext.newPage();
  const mobile = await mobileContext.newPage();
  await preparePage(desktop);
  await preparePage(mobile);

  // ---- 0. only-dark 语义 token、首页布局与键盘焦点环 ----
  await desktop.goto(`${base}/`, { waitUntil: 'domcontentloaded' });
  await desktop.waitForSelector('.go-form');
  await assertOnlyDarkTheme(desktop, '桌面首页');
  await assertFocusVisible(desktop, '桌面首页');
  await desktop.goto(`${base}/`, { waitUntil: 'domcontentloaded' });
  await desktop.waitForSelector('.go-form');
  await assertNoOverflow(desktop, '桌面首页');
  const desktopHome = await desktop.evaluate(() => {
    const form = document.querySelector('.go-form').getBoundingClientRect();
    const button = document.querySelector('.go-form .btn').getBoundingClientRect();
    return {
      centered: Math.abs((form.left + form.right) / 2 - window.innerWidth / 2) < 2,
      buttonHeight: button.height,
    };
  });
  if (!desktopHome.centered || desktopHome.buttonHeight < 44) {
    throw new Error(`桌面首页布局异常：${JSON.stringify(desktopHome)}`);
  }
  const desktopLongUrl = `https://x.com/fixture/status/${'7'.repeat(18)}?${'q='.repeat(65)}${'a'.repeat(130)}`;
  await desktop.locator('#go-input').fill(desktopLongUrl);
  const desktopLongInput = await desktop.locator('#go-input').evaluate((input) => {
    const form = input.closest('.go-form').getBoundingClientRect();
    const button = input.closest('.go-form').querySelector('.btn').getBoundingClientRect();
    return { height: input.getBoundingClientRect().height, scrollHeight: input.scrollHeight, clientHeight: input.clientHeight,
      overflow: getComputedStyle(input).overflowY, buttonTop: button.top, buttonBottom: button.bottom, formTop: form.top, formBottom: form.bottom };
  });
  if (desktopLongInput.height <= 48 || desktopLongInput.scrollHeight - desktopLongInput.clientHeight > 1 ||
      desktopLongInput.buttonTop < desktopLongInput.formTop || desktopLongInput.buttonBottom > desktopLongInput.formBottom + 0.5) {
    throw new Error(`桌面长链接输入框未自动增高或按钮遮挡：${JSON.stringify(desktopLongInput)}`);
  }
  await desktop.screenshot({ path: path.join(shotDir, 'desktop-home.png'), fullPage: true });

  await mobile.goto(`${base}/`, { waitUntil: 'domcontentloaded' });
  await mobile.waitForSelector('.go-form');
  await assertOnlyDarkTheme(mobile, '手机首页');
  await assertNoOverflow(mobile, '手机首页');
  const mobileHome = await mobile.evaluate(() => {
    const input = document.querySelector('.go-form textarea').getBoundingClientRect();
    const button = document.querySelector('.go-form .btn').getBoundingClientRect();
    return { inputHeight: input.height, buttonHeight: button.height };
  });
  if (mobileHome.inputHeight < 160 || mobileHome.buttonHeight < 44) {
    throw new Error(`手机首页输入/按钮布局异常：${JSON.stringify(mobileHome)}`);
  }
  await mobile.screenshot({ path: path.join(shotDir, 'mobile-home.png'), fullPage: true });
  console.log('首页与 only-dark 语义 token/焦点环 OK');

  // Use native paste and submit, not direct navigation to a result fixture.
  await mobileContext.grantPermissions(['clipboard-read', 'clipboard-write'], { origin: base });
  const pastePage = await mobileContext.newPage();
  await preparePage(pastePage, { mockClipboard: false });
  await pastePage.goto(`${base}/`, { waitUntil: 'domcontentloaded' });
  const pasteInput = pastePage.locator('#go-input');
  await pasteInput.tap();
  async function checkPastedText(value) {
    await pastePage.evaluate((value) => navigator.clipboard.writeText(value), value);
    await pastePage.keyboard.press(process.platform === 'darwin' ? 'Meta+v' : 'Control+v');
    const layout = await pasteInput.evaluate((input, expected) => ({
      sameText: input.value === expected,
      widthOverflow: input.scrollWidth - input.clientWidth,
      heightOverflow: input.scrollHeight - input.clientHeight,
    }), value);
    if (!layout.sameText || layout.widthOverflow > 1 || layout.heightOverflow > 1) {
      throw new Error(`手机粘贴文字未完整显示：${JSON.stringify(layout)}`);
    }
    await assertNoOverflow(pastePage, '手机粘贴输入框');
  }
  await checkPastedText(mobilePasteUrl);
  await assertPasteInputFonts(pastePage);
  await pastePage.screenshot({ path: path.join(shotDir, 'mobile-home-pasted.png') });

  // Shared text with a description must also remain visible and submit the link.
  const sharedText = '这是一段需要自然换行的分享说明。'.repeat(6) + '\n' + mobilePasteUrl;
  await pasteInput.selectText();
  await checkPastedText(sharedText);
  await pastePage.getByRole('button', { name: '解析', exact: true }).tap();
  await pastePage.waitForURL(`${base}/fixture/status/${mobilePasteId}`);
  await waitFixture(pastePage, mobilePasteId);
  await assertNoOverflow(pastePage, '手机粘贴结果');
  await assertPostTextFonts(pastePage);
  const pasteResult = await pastePage.evaluate(() =>
    ['.card-main .text', '.card-main .translation-text'].map((selector) => {
      const body = document.querySelector(selector);
      const lines = [...body.children].map((line) => line.getBoundingClientRect());
      return { text: body.textContent, gap: lines[1] && lines[1].top - lines[0].bottom,
        blankHeight: lines[2]?.height, overflow: body.scrollWidth - body.clientWidth };
    }));
  for (const [index, expected] of [mobilePasteSource, mobilePasteTranslation].entries()) {
    const result = pasteResult[index];
    if (result.text !== expected || !(result.gap >= 7.5) || !(result.blankHeight >= 24) || result.overflow > 1) {
      throw new Error(`手机粘贴结果的原文/译文排版异常：${JSON.stringify(pasteResult)}`);
    }
  }
  await pastePage.screenshot({ path: path.join(shotDir, 'mobile-paste-result.png'), fullPage: true });
  await pastePage.close();
  console.log('手机剪贴板粘贴、链接完整、普通字符字体、原文与译文分段 OK');

  // ---- 1. 真实解析页：帖内二维码、标签、操作区、PC/手机布局 ----
  const rootUrl = 'https://x.com/alice/status/300';
  await desktop.goto(`${base}/alice/status/300`, { waitUntil: 'domcontentloaded' });
  await waitTweet(desktop);
  await desktop.locator('.card-main > .translation').waitFor();
  await desktop.locator('.card-parent').nth(1).waitFor();
  await assertOnlyDarkTheme(desktop, '桌面解析页');
  if (await desktop.locator('.export-overlay').count()) throw new Error('未点击导出却出现了导出预览');
  await assertInlineQr(desktop, '桌面', rootUrl);
  const desktopLayout = await desktop.evaluate(() => {
    const main = document.querySelector('.main-col').getBoundingClientRect();
    const railElement = document.querySelector('.side-rail');
    const rail = railElement.getBoundingClientRect();
    const labels = [...document.querySelectorAll('.translation-label')].map((node) => node.textContent);
    const labelColors = {
      original: getComputedStyle(document.querySelector('.original-label')).color,
      translation: getComputedStyle(document.querySelector('.translation-label:not(.is-partial)')).color,
    };
    const parents = [...document.querySelectorAll('.card-parent .context-tag')].map((node) => node.textContent);
    const stats = [...document.querySelectorAll('.stats .stat')].map((node) => node.getAttribute('aria-label'));
    const quoteLabels = [...document.querySelectorAll('.quote-card .translation-label')].map((node) => node.textContent);
    const railPosition = getComputedStyle(railElement).position;
    const trace = document.querySelector('.side-actions .card-trace');
    const actionNodes = [...document.querySelectorAll('.side-actions .view-chip, .side-actions .fab')];
    const actionStyles = actionNodes.map((node) => {
      const style = getComputedStyle(node);
      return { height: node.getBoundingClientRect().height, radius: style.borderRadius, border: style.borderColor };
    });
    const viewActions = [...document.querySelectorAll('.view-chip')].map((node) => ({
      label: node.getAttribute('aria-label'), text: node.textContent.trim(),
    }));
    return {
      mainRight: main.right, railLeft: rail.left, railTop: rail.top,
      traceAdjacent: trace?.previousElementSibling?.classList.contains('js-copy') ?? false,
      actionStyles,
      parseInput: Boolean(document.querySelector('.side-parse-input')),
      viewActions,
      exportButtons: document.querySelectorAll('.js-export').length,
      exportLabel: document.querySelector('.js-export .action-label')?.textContent ?? '',
      photoActions: [...document.querySelectorAll('.view-chip')].filter(node => node.textContent.includes('图片存档')).length,
      toolbarInSidebar: Boolean(document.querySelector('.side-actions > .view-bar')),
      railPosition,
      labels, labelColors, parents,
      quoteTag: document.querySelector('.quote-tag')?.textContent,
      quoteLabels,
      stats,
      date: document.querySelector('.stat-date')?.textContent,
      trace: document.querySelector('.card-trace')?.textContent ?? '',
    };
  });
  if (!(desktopLayout.railLeft > desktopLayout.mainRight)) throw new Error(`桌面双栏未生效：${JSON.stringify(desktopLayout)}`);
  if (desktopLayout.railPosition !== 'sticky' || desktopLayout.railTop < 0 || desktopLayout.railTop > 120) {
    throw new Error(`桌面操作侧栏未吸顶：${JSON.stringify(desktopLayout)}`);
  }
  const expectedViewActions = ['无上文-F', '无引用-S', '仅译文-T', '重新解析-R'];
  const expectedAccessibleActions = ['无上文（-F）', '无引用（-S）', '仅译文（-T）', '重新解析（-R）'];
  if (JSON.stringify(desktopLayout.viewActions.map(action => action.text.replace(/\s+/g, ''))) !== JSON.stringify(expectedViewActions) ||
      JSON.stringify(desktopLayout.viewActions.map(action => action.label)) !== JSON.stringify(expectedAccessibleActions) ||
      desktopLayout.exportButtons !== 1 || desktopLayout.exportLabel !== '图片存档' || desktopLayout.photoActions !== 0 ||
      !desktopLayout.toolbarInSidebar || !desktopLayout.parseInput || !desktopLayout.traceAdjacent ||
      desktopLayout.actionStyles.length !== 7 || desktopLayout.actionStyles.some((action) => action.height < 45 || action.radius !== desktopLayout.actionStyles[0].radius || action.border !== desktopLayout.actionStyles[0].border)) {
    throw new Error(`桌面操作集或追踪编号位置异常：${JSON.stringify(desktopLayout)}`);
  }
  if (desktopLayout.labels.indexOf('译文') < 0 || desktopLayout.labels.indexOf('原文') < 0 ||
      desktopLayout.labels.indexOf('译文') > desktopLayout.labels.indexOf('原文')) {
    throw new Error(`桌面译文/原文标签顺序异常：${JSON.stringify(desktopLayout.labels)}`);
  }
  if (desktopLayout.labelColors.original !== 'rgb(227, 179, 65)' || desktopLayout.labelColors.translation !== 'rgb(29, 155, 240)') {
    throw new Error(`桌面标签颜色异常：${JSON.stringify(desktopLayout.labelColors)}`);
  }
  if (JSON.stringify(desktopLayout.parents) !== JSON.stringify(['回复 2', '回复 1'])) {
    throw new Error(`父帖标签错位：${JSON.stringify(desktopLayout.parents)}`);
  }
  if (desktopLayout.quoteTag !== '引用 1' || desktopLayout.quoteLabels.join(',') !== '译文,原文') {
    throw new Error(`引用标签/媒体计数异常：${JSON.stringify(desktopLayout)}`);
  }
  if (desktopLayout.stats.length < 5 || !desktopLayout.stats.some((label) => label?.startsWith('喜欢'))) {
    throw new Error(`统计 meta 标签异常：${JSON.stringify(desktopLayout.stats)}`);
  }
  if (!desktopLayout.date) {
    throw new Error(`统计时间缺失：${JSON.stringify(desktopLayout)}`);
  }
  await assertTranslationLabelGaps(desktop, '桌面');

  const sideParse = desktop.locator('.side-parse');
  await sideParse.locator('.side-parse-input').fill('https://example.org/not-an-x-link');
  await sideParse.locator('.side-parse-submit').click();
  const invalidParse = await sideParse.locator('.side-parse-error').textContent();
  if (!invalidParse || !/x\.com|twitter\.com/.test(invalidParse) || !desktop.url().endsWith('/alice/status/300')) {
    throw new Error(`侧栏非法链接提示或导航异常：${JSON.stringify({ invalidParse, url: desktop.url() })}`);
  }
  await sideParse.locator('.side-parse-input').fill('https://twitter.com/fixture/status/9301?s=20');
  await sideParse.locator('.side-parse-submit').click();
  await desktop.waitForURL(`${base}/fixture/status/9301`);
  await waitFixture(desktop, 9301);
  await desktop.locator('.side-parse-input').fill('https://x.com/i/article/7007');
  await desktop.locator('.side-parse-submit').click();
  await desktop.waitForURL(`${base}/i/article/7007`);
  await desktop.goto(`${base}/alice/status/300`, { waitUntil: 'domcontentloaded' });
  await waitTweet(desktop);

  await desktop.evaluate(() => scrollTo(0, 700));
  await desktop.waitForTimeout(100);
  const stickyBox = await desktop.locator('.side-rail').boundingBox();
  const stickyTraceBox = await desktop.locator('.side-rail .card-trace').boundingBox();
  if (!stickyBox || !stickyTraceBox || stickyTraceBox.y < 0 || stickyTraceBox.bottom > 900) {
    throw new Error(`桌面滚动后追踪编号未保持可见：${JSON.stringify({ stickyBox, stickyTraceBox })}`);
  }
  await desktop.evaluate(() => scrollTo(0, 0));
  await desktop.screenshot({ path: path.join(shotDir, 'desktop-300-qr-labels-actions.png'), fullPage: true });
  await desktop.locator('.card-main > .head').screenshot({ path: path.join(shotDir, 'desktop-inline-qr.png') });
  await desktop.locator('.js-copy').click();
  await desktop.waitForFunction(() => window.__copied);
  const copied = await desktop.evaluate(() => ({
    url: window.__copied,
    label: document.querySelector('.js-copy .action-label')?.textContent,
  }));
  if (copied.url !== 'https://x.com/alice/status/300' || copied.label !== '已复制') {
    throw new Error(`复制链接异常：${JSON.stringify(copied)}`);
  }
  await desktop.locator('.js-export').click();
  await desktop.waitForSelector('.export-overlay');
  const preview = await desktop.locator('.export-overlay .viewer-image[src]').evaluate(async (img) => {
    await img.decode();
    return { complete: img.complete, width: img.naturalWidth };
  });
  if (!preview.complete || preview.width < 600) throw new Error(`导出预览失败：${JSON.stringify(preview)}`);
  await desktop.locator('.export-overlay .viewer-close').click();
  await desktop.waitForSelector('.export-overlay', { state: 'detached' });
  if (!(await desktop.locator('.qr-canvas').isVisible())) throw new Error('关闭导出预览后二维码消失');
  console.log('PC 解析页：帖内二维码、标签、操作侧栏 OK');

  await mobile.goto(`${base}/alice/status/300`, { waitUntil: 'domcontentloaded' });
  await waitTweet(mobile);
  await mobile.locator('.card-main > .translation').waitFor();
  await mobile.locator('.card-parent').nth(1).waitFor();
  await assertNoOverflow(mobile, '手机 status/300');
  await assertTranslationLabelGaps(mobile, '手机');
  await assertInlineQr(mobile, '手机', rootUrl);
  const mobileLayout = await mobile.evaluate(() => {
    const actions = document.querySelector('.side-actions');
    const fab = document.querySelector('.fab');
    const fabBox = fab.getBoundingClientRect();
    const chips = [...document.querySelectorAll('.view-chip')].map((node) => node.getBoundingClientRect().height);
    return {
      actionsPosition: getComputedStyle(actions).position,
      fabBox: { y: fabBox.y, height: fabBox.height, bottom: fabBox.bottom },
      chipMinHeight: Math.min(...chips),
      chipsInsideViewport: [...document.querySelectorAll('.view-chip')].every((node) => {
        const box = node.getBoundingClientRect();
        return box.left >= 0 && box.right <= window.innerWidth;
      }),
      actionHeights: [...document.querySelectorAll('.side-actions .fab')].map((node) => node.getBoundingClientRect().height),
      viewportHeight: window.innerHeight,
    };
  });
  if (mobileLayout.actionsPosition !== 'fixed' || mobileLayout.fabBox.bottom > mobileLayout.viewportHeight + 0.5) {
    throw new Error(`手机操作栏未固定或超出视口：${JSON.stringify(mobileLayout)}`);
  }
  if (mobileLayout.chipMinHeight < 44 || Math.min(...mobileLayout.actionHeights) < 44 || !mobileLayout.chipsInsideViewport) {
    throw new Error(`手机触控目标过小或视图操作溢出：${JSON.stringify(mobileLayout)}`);
  }
  const fabBefore = await mobile.locator('.fab').first().boundingBox();
  await mobile.evaluate(() => scrollTo(0, document.body.scrollHeight));
  await mobile.waitForTimeout(150);
  const fabAfter = await mobile.locator('.fab').first().boundingBox();
  if (!fabBefore || !fabAfter || Math.abs(fabBefore.y - fabAfter.y) > 2) {
    throw new Error(`手机固定操作栏随滚动移动：${JSON.stringify({ fabBefore, fabAfter })}`);
  }
  await mobile.screenshot({ path: path.join(shotDir, 'mobile-300-qr-labels-actions.png'), fullPage: true });
  await mobile.locator('.card-main > .head').screenshot({ path: path.join(shotDir, 'mobile-inline-qr.png') });
  await mobile.locator('.js-copy').click();
  await mobile.waitForFunction(() => window.__copied === 'https://x.com/alice/status/300');
  await mobile.locator('.js-export').click();
  await mobile.waitForSelector('.export-overlay');
  const mobileExportTargets = await mobile.evaluate(() => ({
    close: document.querySelector('.export-overlay .viewer-close')?.getBoundingClientRect().height,
    options: [...document.querySelectorAll('.export-overlay .export-option')].map((node) => node.getBoundingClientRect().height),
  }));
  if (mobileExportTargets.close < 44 || mobileExportTargets.options.length !== 2 ||
      mobileExportTargets.options.some((height) => height < 44)) {
    throw new Error(`手机导出预览触控目标过小：${JSON.stringify(mobileExportTargets)}`);
  }
  await mobile.locator('.export-overlay .viewer-close').click();
  await mobile.waitForSelector('.export-overlay', { state: 'detached' });
  await checkMobileExportSnapshot(mobileContext, base);
  console.log('手机解析页：帖内二维码、固定操作栏、触控目标与标签 OK');

  // ---- 2. 媒体数量与类型矩阵（桌面 + 手机） ----
  const photoCounts = [
    { id: 9100, count: 0, desktopCols: 0, mobileCols: 0 },
    { id: 9101, count: 1, desktopCols: 1, mobileCols: 1 },
    { id: 9102, count: 2, desktopCols: 2, mobileCols: 2 },
    { id: 9103, count: 3, desktopCols: 3, mobileCols: 2 },
    { id: 9104, count: 4, desktopCols: 2, mobileCols: 2 },
    { id: 9109, count: 9, desktopCols: 3, mobileCols: 2 },
  ];
  for (const [label, target, view] of [['PC', desktop, 'desktop'], ['手机', mobile, 'mobile']]) {
    for (const item of photoCounts) {
      await target.goto(`${base}/fixture/status/${item.id}`, { waitUntil: 'domcontentloaded' });
      await waitFixture(target, item.id);
      if (item.count > 0) await target.waitForSelector('.card-main .media-item');
      await assertNoOverflow(target, `${label} 媒体 ${item.count}`);
      const state = await target.evaluate(() => {
        const card = document.querySelector('.card-main');
        const items = [...card.querySelectorAll('.media-item')];
        const media = card.querySelector('.media');
        return {
          photoCount: items.length,
          imgs: items.map((node) => node.querySelector('img')?.getAttribute('src') ?? ''),
          summary: card.querySelector('.media-summary')?.textContent ?? null,
          hasMedia: Boolean(media),
          forbidden: /折叠回复|查看原帖中的完整图片|未显示|请查看原帖/.test(card.textContent ?? ''),
        };
      });
      if (state.photoCount !== item.count) throw new Error(`${label} ${item.count} 图渲染数量异常：${JSON.stringify(state)}`);
      if (state.forbidden) throw new Error(`${label} ${item.count} 图出现导出折叠提示：${JSON.stringify(state)}`);
      if (item.count === 0) {
        if (state.hasMedia || state.summary) throw new Error(`${label} 0 图不应生成媒体区：${JSON.stringify(state)}`);
        continue;
      }
      const expectedSummary = `${item.count} 张图片`;
      if (state.summary !== expectedSummary) throw new Error(`${label} ${item.count} 图媒体计数异常：${state.summary}`);
      for (const [index, src] of state.imgs.entries()) {
        const source = decodeURIComponent(new URL(src, base).searchParams.get('u') ?? '');
        if (!source.includes(`pbs.twimg.com/media/${item.id}-p${index}.jpg`)) {
          throw new Error(`${label} ${item.count} 图第 ${index + 1} 张顺序/地址异常：${src}`);
        }
      }
      const cols = await mediaColumns(target, '.card-main .media');
      const expectedCols = view === 'desktop' ? item.desktopCols : item.mobileCols;
      if (cols !== expectedCols) throw new Error(`${label} ${item.count} 图网格列数 ${cols} != ${expectedCols}`);
      await target.locator('.card-main .media-item').last().click();
      const dialog = target.getByRole('dialog', { name: '图片查看器' });
      await dialog.locator('.viewer-image[src]').waitFor();
      const viewer = await dialog.evaluate(async (overlay) => {
        const close = overlay.querySelector('.viewer-close').getBoundingClientRect();
        const image = overlay.querySelector('.viewer-image');
        await image.decode();
        return {
          counter: overlay.querySelector('.viewer-counter').textContent,
          alt: image.alt, width: image.naturalWidth, closeWidth: close.width, closeHeight: close.height,
        };
      });
      if (viewer.counter !== `${item.count} / ${item.count}` || viewer.alt !== `photo ${item.count - 1}` || !viewer.width) {
        throw new Error(`${label} ${item.count} 图查看器异常：${JSON.stringify(viewer)}`);
      }
      if (view === 'mobile' && (viewer.closeWidth < 44 || viewer.closeHeight < 44)) {
        throw new Error(`${label} 查看器关闭按钮触控目标过小：${JSON.stringify(viewer)}`);
      }
      await target.keyboard.press('Escape');
      await target.waitForSelector('.viewer-overlay', { state: 'detached' });
    }
    console.log(`${label} 纯图 0/1/2/3/4/9 张：完整展示、网格与查看器 OK`);
  }
  await desktop.goto(`${base}/fixture/status/9109`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9109);
  await desktop.screenshot({ path: path.join(shotDir, 'desktop-media-9.png'), fullPage: true });
  await mobile.goto(`${base}/fixture/status/9109`, { waitUntil: 'domcontentloaded' });
  await waitFixture(mobile, 9109);
  await mobile.screenshot({ path: path.join(shotDir, 'mobile-media-9.png'), fullPage: true });

  // 视频 / GIF / 混合媒体。
  await desktop.goto(`${base}/fixture/status/9201`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9201);
  const videos = await desktop.evaluate(() => ({
    items: document.querySelectorAll('.card-main .video-item').length,
    videos: [...document.querySelectorAll('.card-main video')].map((video) => ({
      controls: video.controls,
      playsinline: video.hasAttribute('playsinline'),
      loop: video.loop,
      src: video.getAttribute('src'),
    })),
    downloads: [...document.querySelectorAll('.card-main .video-download')].map((node) => node.textContent),
    summary: document.querySelector('.card-main .media-summary')?.textContent,
    cols: getComputedStyle(document.querySelector('.card-main .media')).gridTemplateColumns.split(' ').length,
  }));
  if (videos.items !== 2 || videos.videos.length !== 2 || videos.summary !== '2 个视频' || videos.cols !== 1) {
    throw new Error(`双视频布局异常：${JSON.stringify(videos)}`);
  }
  if (videos.videos.some((video) => !video.controls || !video.playsinline || video.loop || !video.src?.includes('/api/video?u='))) {
    throw new Error(`视频属性异常：${JSON.stringify(videos.videos)}`);
  }
  if (videos.downloads.length !== 2 || videos.downloads.some((label) => label !== '下载视频')) {
    throw new Error(`视频下载标签异常：${JSON.stringify(videos.downloads)}`);
  }
  await desktop.locator('.card-main .video-play').first().click();
  await desktop.waitForFunction(() => window.__played.length === 1 && document.querySelector('.video-shell.playing'));
  await mobile.goto(`${base}/fixture/status/9201`, { waitUntil: 'domcontentloaded' });
  await waitFixture(mobile, 9201);
  const mobileDownload = await mobile.locator('.card-main .video-download').first().boundingBox();
  if (!mobileDownload || mobileDownload.height < 44) {
    throw new Error(`手机视频下载按钮触控目标过小：${JSON.stringify(mobileDownload)}`);
  }
  console.log('视频：controls/playsinline/下载/播放按钮 OK');

  await desktop.goto(`${base}/fixture/status/9202`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9202);
  const gifs = await desktop.evaluate(() => ({
    items: document.querySelectorAll('.card-main .video-item').length,
    loops: [...document.querySelectorAll('.card-main video')].map((video) => video.loop),
    chips: [...document.querySelectorAll('.card-main .media-chip')].map((node) => node.textContent),
    summary: document.querySelector('.card-main .media-summary')?.textContent,
    playLabels: [...document.querySelectorAll('.card-main .video-play')].map((node) => node.getAttribute('aria-label')),
  }));
  if (gifs.items !== 2 || gifs.loops.some((loop) => !loop) || gifs.chips.filter((text) => text === 'GIF').length !== 2) {
    throw new Error(`GIF 展示异常：${JSON.stringify(gifs)}`);
  }
  if (gifs.summary !== '2 个 GIF' || gifs.playLabels.some((label) => label !== '播放 GIF')) {
    throw new Error(`GIF 计数/标签异常：${JSON.stringify(gifs)}`);
  }
  await desktop.locator('.card-main .video-play').first().click();
  await desktop.waitForFunction(() => window.__played.length === 1 && document.querySelector('.video-shell.playing'));
  console.log('GIF：loop、GIF 标签、计数与播放按钮 OK');

  for (const [label, target] of [['PC', desktop], ['手机', mobile]]) {
    await target.goto(`${base}/fixture/status/9203`, { waitUntil: 'domcontentloaded' });
    await waitFixture(target, 9203);
    await assertNoOverflow(target, `${label} 混合媒体`);
    const mixed = await target.evaluate(() => {
      const card = document.querySelector('.card-main');
      const photos = [...card.querySelectorAll('.media-item')];
      const videos = [...card.querySelectorAll('.video-item')];
      const media = card.querySelector('.media');
      const mediaWidth = media.getBoundingClientRect().width;
      return {
        photos: photos.length,
        videos: videos.length,
        summary: card.querySelector('.media-summary')?.textContent,
        cols: getComputedStyle(media).gridTemplateColumns.split(' ').filter(Boolean).length,
        photoWidths: photos.map((node) => node.getBoundingClientRect().width),
        videoWidths: videos.map((node) => node.getBoundingClientRect().width),
        mediaWidth,
        forbidden: /折叠回复|查看原帖中的完整图片|未显示|请查看原帖/.test(card.textContent ?? ''),
      };
    });
    if (mixed.photos !== 5 || mixed.videos !== 3 ||
        mixed.summary !== '5 张图片 · 2 个视频 · 1 个 GIF' || mixed.forbidden) {
      throw new Error(`${label} 混合媒体异常：${JSON.stringify(mixed)}`);
    }
    if (mixed.cols !== 2) throw new Error(`${label} 混合媒体列数异常：${mixed.cols}`);
    if (mixed.photoWidths.some((width) => Math.abs(width - mixed.photoWidths[0]) > 1) ||
        mixed.videoWidths.some((width) => width < mixed.mediaWidth - 2)) {
      throw new Error(`${label} 混合媒体布局异常：${JSON.stringify(mixed)}`);
    }
    await target.locator('.card-main .media-item').last().click();
    await target.waitForSelector('.viewer-overlay');
    if (await target.locator('.viewer-counter').textContent() !== '5 / 5') throw new Error(`${label} 混合媒体查看器计数异常`);
    await target.keyboard.press('Escape');
    await target.waitForSelector('.viewer-overlay', { state: 'detached' });
  }
  console.log('混合媒体：5 图 2 视频 1 GIF 全部展示，PC/手机两列 OK');

  // ---- 3. 父帖 / 引用线程：全部媒体 + 标签 + 嵌套层级 ----
  for (const [label, target] of [['PC', desktop], ['手机', mobile]]) {
    await target.goto(`${base}/fixture/status/9301`, { waitUntil: 'domcontentloaded' });
    await waitFixture(target, 9301);
    await assertNoOverflow(target, `${label} 线程`);
    const thread = await target.evaluate(() => {
      const summarize = (root) => {
        const media = root.querySelector(':scope .media');
        if (!media) return { summary: null, nodes: 0 };
        return {
          summary: media.querySelector('.media-summary')?.textContent ?? null,
          nodes: media.querySelectorAll(':scope > .media-item, :scope > .video-item, :scope > .parent-media, :scope > .quote-media, :scope > .quote-nested-media').length,
        };
      };
      const parents = [...document.querySelectorAll('.card-parent')].map((card) => ({
        tag: card.querySelector('.context-tag')?.textContent,
        media: summarize(card),
        labels: [...card.querySelectorAll('.translation-label')].map((node) => node.textContent),
      }));
      const quote = document.querySelector('.quote-card');
      const nested = [...document.querySelectorAll('.quote-nested')].map((node) => ({
        tag: node.querySelector('.context-tag')?.textContent,
        media: summarize(node),
      }));
      const card = document.querySelector('.card-main');
      return {
        parents,
        quoteTag: quote?.querySelector('.quote-tag')?.textContent,
        quoteMedia: summarize(quote),
        quoteLabels: [...quote.querySelectorAll(':scope > .quote-translation .translation-label')].map((node) => node.textContent),
        nested,
        mainSummary: card.querySelector(':scope > .media .media-summary')?.textContent,
        mainLabels: [...card.querySelectorAll(':scope > .translation .translation-label')].map((node) => node.textContent),
        omitted: document.querySelector('.quote-omitted-note')?.textContent,
        forbidden: /折叠回复|查看原帖中的完整图片|未显示，请查看原帖/.test(card.textContent ?? ''),
      };
    });
    if (thread.parents.length !== 2 ||
        JSON.stringify(thread.parents.map((p) => p.tag)) !== JSON.stringify(['回复 2', '回复 1'])) {
      throw new Error(`${label} 父帖链标签异常：${JSON.stringify(thread.parents)}`);
    }
    if (thread.parents[0].media.summary !== '4 张图片' || thread.parents[0].media.nodes !== 4 ||
        thread.parents[1].media.summary !== '3 张图片 · 1 个视频' || thread.parents[1].media.nodes !== 4) {
      throw new Error(`${label} 父帖媒体未完整渲染：${JSON.stringify(thread.parents)}`);
    }
    if (thread.quoteTag !== '引用 1' || thread.quoteMedia.summary !== '3 张图片 · 1 个视频 · 1 个 GIF' ||
        thread.quoteMedia.nodes !== 5) {
      throw new Error(`${label} 引用媒体未完整渲染：${JSON.stringify(thread.quoteMedia)}`);
    }
    if (thread.quoteLabels.join(',') !== '译文,原文') throw new Error(`${label} 引用译文/原文标签异常：${JSON.stringify(thread.quoteLabels)}`);
    if (thread.nested.length !== 2 ||
        JSON.stringify(thread.nested.map((n) => n.tag)) !== JSON.stringify(['引用 2', '引用 3']) ||
        thread.nested[0].media.nodes !== 6 || thread.nested[0].media.summary !== '6 张图片' ||
        thread.nested[1].media.nodes !== 4 || thread.nested[1].media.summary !== '4 张图片') {
      throw new Error(`${label} 嵌套引用/媒体异常：${JSON.stringify(thread.nested)}`);
    }
    if (thread.mainSummary !== '2 张图片' || thread.mainLabels.join(',') !== '译文,原文' ||
        thread.omitted !== '另有 1 层引用未显示' || thread.forbidden) {
      throw new Error(`${label} 主帖标签/引用提示异常：${JSON.stringify(thread)}`);
    }
    const quoteCols = await mediaColumns(target, '.quote-card .media-quote');
    const nestedCols = await mediaColumns(target, '.quote-nested .media-nested');
    const expectedNestedCols = label === 'PC' ? 3 : 2;
    if (quoteCols !== 2 || nestedCols !== expectedNestedCols) {
      throw new Error(`${label} 引用媒体网格列数异常：${quoteCols}/${nestedCols}`);
    }
  }
  await desktop.goto(`${base}/fixture/status/9301`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9301);
  await assertTranslationLabelGaps(desktop, '线程 PC');
  await desktop.screenshot({ path: path.join(shotDir, 'desktop-thread-quote-media.png'), fullPage: true });
  console.log('父帖/引用/嵌套引用：媒体完整、标签顺序与引用省略提示 OK');

  // ---- 4. 中文 / 部分译文 / 补全中 / 仅译文 / 视图参数 ----
  await desktop.goto(`${base}/fixture/status/9401`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9401);
  const chinese = await desktop.evaluate(() => ({
    labels: document.querySelectorAll('.translation-label').length,
    pending: document.querySelectorAll('.pending').length,
    text: document.querySelector('.card-main .text')?.textContent,
    summary: document.querySelector('.card-main .media-summary')?.textContent,
  }));
  if (chinese.labels !== 0 || chinese.pending !== 0 || chinese.text !== '中文原帖，没有译文，带两张图片。' || chinese.summary !== '2 张图片') {
    throw new Error(`中文原帖标签异常：${JSON.stringify(chinese)}`);
  }

  await desktop.goto(`${base}/fixture/status/9402`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9402);
  const partial = await desktop.evaluate(() => {
    const labels = [...document.querySelectorAll('.translation-label')];
    return {
      labels: labels.map((node) => node.textContent),
      colors: labels.map((node) => getComputedStyle(node).color),
      text: document.querySelector('.translation-text')?.textContent,
      original: document.querySelector('.card-main .text')?.textContent,
    };
  });
  if (partial.labels.join(',') !== '译文 · 可能不完整,原文' ||
      partial.colors[0] !== 'rgb(227, 179, 65)' || partial.colors[1] !== 'rgb(227, 179, 65)' ||
      partial.text !== '部分译文' || partial.original !== 'Original sentence before partial translation.') {
    throw new Error(`部分译文标签异常：${JSON.stringify(partial)}`);
  }

  await desktop.goto(`${base}/fixture/status/9403`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9403);
  const pendingText = await desktop.locator('.pending').textContent();
  if (pendingText !== '译文补全中…') throw new Error(`补全中提示异常：${pendingText}`);
  await desktop.waitForFunction(() => document.querySelector('.translation-text')?.textContent === '补全后的译文');
  const completed = await desktop.evaluate(() => ({
    pending: document.querySelectorAll('.pending').length,
    labels: [...document.querySelectorAll('.translation-label')].map((node) => node.textContent),
  }));
  if (completed.pending !== 0 || completed.labels.join(',') !== '译文,原文') {
    throw new Error(`补全完成后标签异常：${JSON.stringify(completed)}`);
  }
  console.log('translationPending full 补全后页面更新 OK');

  await desktop.goto(`${base}/fixture/status/9411`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9411);
  await desktop.getByRole('button', { name: '重试补全' }).waitFor();
  const failedPendingState = await desktop.evaluate(() => ({
    text: document.querySelector('.card-main .text')?.textContent,
    pending: document.querySelector('.pending')?.textContent,
  }));
  if (failedPendingState.text !== 'Pending failure source.' ||
      failedPendingState.pending !== '补全失败，仍可导出当前结果。') {
    throw new Error(`translationPending full 失败后页面状态异常：${JSON.stringify(failedPendingState)}`);
  }
  console.log('translationPending full 失败后页面保留快照并提示重试 OK');

  for (const query of ['?t=1', '?flags=t']) {
    await desktop.goto(`${base}/fixture/status/9406${query}`, { waitUntil: 'domcontentloaded' });
    await waitFixture(desktop, 9406);
    const only = await desktop.evaluate(() => ({
      active: [...document.querySelectorAll('.view-chip.is-active')].map((node) => node.textContent),
      pressed: document.querySelector('.view-chip[aria-pressed="true"]')?.textContent,
      labels: document.querySelectorAll('.translation-label').length,
      mainText: document.querySelector('.card-main .text')?.textContent,
      parentText: document.querySelector('.card-parent .text')?.textContent,
      quoteText: document.querySelector('.quote-card .quote-text')?.textContent,
    }));
    if (only.labels !== 0 || only.mainText !== '主帖中文译文。' || only.parentText !== '父帖中文译文。' ||
        only.quoteText !== '引用中文译文。' || !only.pressed?.includes('仅译文')) {
      throw new Error(`仅译文视图异常（${query}）：${JSON.stringify(only)}`);
    }
  }

  await desktop.goto(`${base}/fixture/status/9408`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9408);
  const tombstone = await desktop.evaluate(() => ({
    card: document.querySelectorAll('.quote-card--unavailable').length,
    tag: document.querySelector('.quote-card--unavailable .quote-tag')?.textContent,
    text: document.querySelector('.quote-card--unavailable .quote-unavailable')?.textContent,
  }));
  if (tombstone.card !== 1 || tombstone.tag !== '引用 1' || tombstone.text !== '原帖不可用') {
    throw new Error(`不可用引用占位异常：${JSON.stringify(tombstone)}`);
  }

  for (const id of invalidPostUrls.keys()) {
    await desktop.goto(`${base}/fixture/status/${id}`, { waitUntil: 'domcontentloaded' });
    await waitFixture(desktop, id);
    const expected = `https://x.com/fixture/status/${id}`;
    await assertInlineQr(desktop, `异常原帖地址 ${id}`, expected);
    await desktop.locator('.js-copy').click();
    await desktop.waitForFunction(url => window.__copied === url, expected);
  }
  console.log('非法 tweet.url 回退安全链接与复制 URL OK');

  // 视图工具栏：点击“无上文”应传 noFather 并即时激活。
  await desktop.goto(`${base}/fixture/status/9301`, { waitUntil: 'domcontentloaded' });
  await waitFixture(desktop, 9301);
  await desktop.getByRole('button', { name: /无上文/ }).click();
  await desktop.waitForURL(/noFather=1/);
  await waitFixture(desktop, 9301);
  const toolbarState = await desktop.evaluate(() => ({
    parents: document.querySelectorAll('.card-parent').length,
    active: [...document.querySelectorAll('.view-chip.is-active')].map((node) => node.textContent),
    url: location.search,
  }));
  if (toolbarState.parents !== 0 || !toolbarState.active.some((label) => label.includes('无上文'))) {
    throw new Error(`视图工具栏切换异常：${JSON.stringify(toolbarState)}`);
  }
  console.log('中文/部分译文/补全中/仅译文/工具栏参数：标签与状态 OK');

  // 长文 / 长用户名 / 多图手机排版。
  await mobile.goto(`${base}/fixture/status/9407`, { waitUntil: 'domcontentloaded' });
  await waitFixture(mobile, 9407);
  await assertNoOverflow(mobile, '手机长文');
  const longState = await mobile.evaluate(() => {
    const card = document.querySelector('.card-main');
    const name = document.querySelector('.card-main .name');
    const nameBox = name.getBoundingClientRect();
    const cardBox = card.getBoundingClientRect();
    const targets = [...document.querySelectorAll('.note-text, .article-heading, .article-body, .poll-title, .poll-row, .poll-label')];
    const overflowingNodes = targets.filter((node) => {
      const box = node.getBoundingClientRect();
      return box.right > cardBox.right + 0.5 || node.scrollWidth > node.clientWidth + 1;
    }).map((node) => ({
      selector: `${node.tagName.toLowerCase()}.${node.className}`,
      right: node.getBoundingClientRect().right,
      cardRight: cardBox.right,
      scrollWidth: node.scrollWidth,
      clientWidth: node.clientWidth,
    }));
    return {
      toc: document.querySelectorAll('.article-toc a').length,
      sections: document.querySelectorAll('.article-section').length,
      poll: document.querySelectorAll('.poll').length,
      note: document.querySelectorAll('.community-note').length,
      nameRight: nameBox.right,
      viewport: document.documentElement.clientWidth,
      cardRight: cardBox.right,
      photos: document.querySelectorAll('.card-main .media-item').length,
      textLines: Math.round(document.querySelector('.card-main .text').getBoundingClientRect().height / 25),
      overflowingNodes,
    };
  });
  if (longState.toc < 2 || longState.sections < 2 || longState.poll !== 1 || longState.note !== 1 ||
      longState.photos !== 4 || longState.textLines < 5 ||
      longState.nameRight > longState.viewport + 0.5 || longState.cardRight > longState.viewport + 0.5 ||
      longState.overflowingNodes.length) {
    throw new Error(`手机长文排版异常：${JSON.stringify(longState)}`);
  }
  await mobile.screenshot({ path: path.join(shotDir, 'mobile-long-article.png'), fullPage: true });
  // The overflow probe proves the assertion catches real overflow under mobile emulation.
  await mobile.evaluate(() => {
    const probe = document.createElement('div');
    probe.id = 'overflow-probe';
    probe.style.width = '200vw';
    probe.style.height = '1px';
    document.body.append(probe);
  });
  let probeCaught = false;
  try {
    await assertNoOverflow(mobile, '溢出探针');
  } catch {
    probeCaught = true;
  }
  await mobile.evaluate(() => document.getElementById('overflow-probe')?.remove());
  if (!probeCaught) throw new Error('assertNoOverflow 未能捕获真实横向溢出');
  await assertNoOverflow(mobile, '手机长文（移除探针后）');
  await mobile.setViewportSize({ width: 320, height: 844 });
  await assertInlineQr(mobile, '320px 手机长用户名', 'https://x.com/fixture/status/9407');
  await mobile.locator('.js-copy').tap();
  await mobile.waitForFunction(() => window.__copied === 'https://x.com/fixture/status/9407');
  await assertNoOverflow(mobile, '320px 手机长用户名');
  console.log('手机长文/长用户名/帖内二维码/多图/投票/社区笔记排版 OK');

  console.log('网页端审查 E2E 全部通过 ✅');
  console.log(`截图目录：${shotDir}`);
} finally {
  await browser?.close();
  if (server && server.exitCode === null) {
    const exited = new Promise((resolve) => server.once('exit', resolve));
    server.kill();
    await Promise.race([exited, new Promise((resolve) => setTimeout(resolve, 3000))]);
  }
  mock?.server?.close();
  fs.rmSync(tempDir, { recursive: true, force: true });
}
