// 本地 mock 上游：FxTwitter / vxTwitter / 翻译接口，测试不依赖外网。
import http from 'node:http';
import net from 'node:net';

export function getFreePort() {
  return new Promise((resolve, reject) => {
    const probe = net.createServer();
    probe.listen(0, '127.0.0.1', () => {
      const { port } = probe.address();
      probe.close(() => resolve(port));
    });
    probe.on('error', reject);
  });
}

let MOCK_BASE = '';

const author = (name, screenName, verified = true) => ({
  name,
  screen_name: screenName,
  avatar_url: `${MOCK_BASE}/profile_images/${screenName}.jpg`,
  verification: { verified },
});
const base = {
  created_at: '2026-01-02T03:04:05.000Z',
  likes: 1200,
  retweets: 34,
  replies: 5,
  views: 67890,
  bookmarks: 7,
  lang: 'en',
};

const photos = (count) => ({
  all: Array.from({ length: count }, (_, i) => ({
    type: 'photo',
    url: `https://pbs.twimg.com/media/mock-${i + 1}.jpg`,
    width: 1200,
    height: 800,
  })),
});

const extras = () => ({
  quote: {
    ...base,
    id: '101',
    url: 'https://x.com/carol/status/101',
    text: 'Quoted English sentence for export.',
    author: author('Carol', 'carol'),
    media: {
      all: [{
        type: 'video',
        url: 'https://video.twimg.com/mock.mp4',
        thumbnail_url: 'https://pbs.twimg.com/amplify_video_thumb/mock.jpg',
        width: 576,
        height: 1024,
      }],
    },
  },
  poll: {
    options: [{ label: 'Yes', votes: 75 }, { label: 'No', votes: 25 }],
    total_votes: 100,
  },
  article: { title: 'Deep dive article', preview_text: 'A short preview of the linked article.', url: 'https://example.com/article' },
  community_note: { text: 'Community context note text.' },
});
export function getFixtures() {
  return {
    100: {
    ...base,
    ...extras(),
    id: '100',
    url: 'https://x.com/alice/status/100',
    text: 'Hello world, this is an English post used by the local test suite.',
    author: author('Alice', 'alice'),
    replying_to: { status: '99', screen_name: 'bob', display_name: 'Bob', url: 'https://x.com/bob/status/99' },
    media: photos(1),
  },
  99: {
    ...base,
    id: '99',
    url: 'https://x.com/bob/status/99',
    text: 'Parent post text.',
    author: author('Bob', 'bob'),
    replying_to: { status: '98', screen_name: 'dave', display_name: 'Dave', url: 'https://x.com/dave/status/98' },
  },
  98: {
    ...base,
    id: '98',
    url: 'https://x.com/dave/status/98',
    text: 'Grandparent post text.',
    author: author('Dave', 'dave'),
  },
  101: {
    ...base,
    id: '101',
    url: 'https://x.com/carol/status/101',
    text: 'Quoted English sentence for export.',
    author: author('Carol', 'carol'),
  },
  200: {
    ...base,
    id: '200',
    url: 'https://x.com/cam/status/200',
    text: 'Four photos in one post.',
    author: author('Cam', 'cam'),
    media: photos(4),
  },
  300: {
    ...base,
    ...extras(),
    id: '300',
    url: 'https://x.com/alice/status/300',
    text: 'Export fixture without media for canvas-safe rendering.',
    author: author('Alice', 'alice'),
    replying_to: { status: '99', screen_name: 'bob', display_name: 'Bob', url: 'https://x.com/bob/status/99' },
  },
  500: {
    ...base,
    lang: 'zh',
    id: '500',
    url: 'https://x.com/alice/status/500',
    text: '原来爱情公寓里那句“脑袋被床头柜撞傻了吧”是句黄梗啊……我一直以为纯嘲讽来的',
    author: author('Alice', 'alice'),
  },
  600: {
    ...base,
    lang: 'zh',
    id: '600',
    url: 'https://x.com/alice/status/600',
    text: '纯文本长轮询测试帖。',
    author: author('Alice', 'alice'),
  },
  400: {
    ...base,
    id: '400',
    url: 'https://x.com/alice/status/400',
    text: 'Long post for pagination checks. '.repeat(120),
    author: author('Alice', 'alice'),
  },
  700: {
    ...base,
    lang: 'zh',
    id: '700',
    url: 'https://x.com/alice/status/700',
    text: '冷链接头像回退测试帖。',
    author: author('Alice', 'alice'),
  },
  800: {
    ...base,
    lang: 'zh',
    id: '800',
    url: 'https://x.com/alice/status/800',
    text: '长文章测试 https://x.com/i/article/88880001',
    author: author('Alice', 'alice'),
    article: {
      id: '88880001',
      title: '努力工作的代价',
      preview_text: '这是长文章摘要。',
      content: {
        blocks: [
          { type: 'unstyled', text: '第一段正文。' },
          { type: 'blockquote', text: '引用段落。' },
          { type: 'header-two', text: '小标题' },
          { type: 'unstyled', text: '第二段正文，含链接 https://example.com/a。' },
        ],
      },
    },
  },
  810: {
    ...base,
    id: '810',
    url: 'https://x.com/alice/status/810',
    text: 'Long article without headings',
    author: author('Alice', 'alice'),
    article: {
      id: '88881001',
      title: '无小标题长文',
      preview_text: '长文预览。',
      content: {
        blocks: Array.from({ length: 20 }, (_, i) => ({ type: 'unstyled', text: `段落 ${i + 1}：这是一段用于测试自动分节的正文。` })),
      },
    },
  },
  900: {
    ...base,
    id: '900',
    url: 'https://x.com/alice/status/900',
    text: 'Three images in one post.',
    author: author('Alice', 'alice'),
    media: photos(3),
  },
  1000: {
    ...base,
    lang: 'zh',
    id: '1000',
    url: 'https://x.com/alice/status/1000',
    text: '主帖：多层引用测试。',
    author: author('Alice', 'alice'),
    quote: {
      ...base,
      lang: 'zh',
      id: '1001',
      url: 'https://x.com/bob/status/1001',
      text: '第一层引用：这层应该和主帖格式一致。',
      author: author('Bob', 'bob'),
    },
  },
  1001: {
    ...base,
    lang: 'zh',
    id: '1001',
    url: 'https://x.com/bob/status/1001',
    text: '第一层引用：这层应该和主帖格式一致。',
    author: author('Bob', 'bob'),
    quote: {
      ...base,
      lang: 'zh',
      id: '1002',
      url: 'https://x.com/carol/status/1002',
      text: '第二层引用：继续递归展示。',
      author: author('Carol', 'carol'),
    },
  },
  1002: {
    ...base,
    lang: 'zh',
    id: '1002',
    url: 'https://x.com/carol/status/1002',
    text: '第二层引用：继续递归展示。',
    author: author('Carol', 'carol'),
    quote: {
      ...base,
      lang: 'zh',
      id: '1003',
      url: 'https://x.com/dave/status/1003',
      text: '第三层引用：到最深一层。',
      author: author('Dave', 'dave'),
    },
  },
  1003: {
    ...base,
    lang: 'zh',
    id: '1003',
    url: 'https://x.com/dave/status/1003',
    text: '第三层引用：到最深一层。',
    author: author('Dave', 'dave'),
  },
  };
};

async function readBody(req) {
  const chunks = [];
  for await (const chunk of req) chunks.push(chunk);
  return Buffer.concat(chunks).toString('utf8');
}

export function startMockUpstream() {
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url ?? '/', 'http://mock');
    if (url.pathname === '/v1/chat/completions') {
      const body = JSON.parse((await readBody(req)) || '{}');
      const text = String(body.messages?.at(-1)?.content ?? '');
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ choices: [{ message: { content: `简体中文译文：${text.slice(0, 24)}` } }] }));
      return;
    }
    if (url.pathname.startsWith('/profile_images/')) {
      res.writeHead(200, { 'content-type': 'image/jpeg', 'cache-control': 'public, max-age=3600' });
      res.end(Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII=', 'base64'));
      return;
    }
    if (url.pathname === '/2/search') {
      const q = url.searchParams.get('q') ?? '';
      const found = Object.values(getFixtures()).filter((item) => String(item.text ?? '').includes(`/i/article/${q}`));
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ code: 200, results: found }));
      return;
    }
    const match = /^\/(?:2\/)?status\/(\d+)$/.exec(url.pathname);
    if (match) {
      const status = getFixtures()[match[1]];
      res.writeHead(status ? 200 : 404, { 'content-type': 'application/json' });
      res.end(JSON.stringify(status ? { code: 200, message: 'OK', status } : { code: 404, message: 'NOT_FOUND' }));
      return;
    }
    res.writeHead(404, { 'content-type': 'application/json' });
    res.end('{"message":"not found"}');
  });
  return new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      MOCK_BASE = `http://127.0.0.1:${server.address().port}`;
      resolve({ server, base: MOCK_BASE });
    });
  });
}
