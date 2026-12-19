// 推文抓取与规范化：FxTwitter（6s 超时）→ vxTwitter 兜底 → fxtwitter.dpdns.org 兜底，统一数据形状。
const FX_BASE = process.env.FXTWITTER_BASE ?? 'https://api.fxtwitter.com';
const VX_BASE = process.env.VXTWITTER_BASE ?? 'https://api.vxtwitter.com';
const FX_FALLBACK_BASE = process.env.FXTWITTER_FALLBACK_BASE ?? 'https://fxtwitter.dpdns.org';
const FETCH_TIMEOUT = Number(process.env.TWITTER_FETCH_TIMEOUT ?? 6000);
const VX_FALLBACK_AFTER = Number(process.env.VX_FALLBACK_AFTER ?? 900);

const ALLOWED_MEDIA_HOSTS = ['twimg.com', 'pbs.twimg.com', 'video.twimg.com'];

export function allowedMediaUrl(url) {
  try {
    const parsed = new URL(url);
    if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') return false;
    if ((parsed.hostname === '127.0.0.1' || parsed.hostname === 'localhost') && process.env.NODE_ENV !== 'production') return true;
    return ALLOWED_MEDIA_HOSTS.some((host) => parsed.hostname === host || parsed.hostname.endsWith(`.${host}`));
  } catch {
    return false;
  }
}

async function fetchJson(url, ms, headers) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), ms);
  try {
    const response = await fetch(url, { headers, signal: controller.signal });
    if (!response.ok) {
      await response.body?.cancel?.().catch?.(() => {});
      throw Object.assign(new Error(`HTTP ${response.status}`), { status: response.status === 404 ? 404 : 502 });
    }
    return await response.json();
  } finally {
    clearTimeout(timer);
  }
}

function vxMedia(v) {
  return (v.media_extended ?? []).map((item) => ({
    type: item.type === 'image' ? 'photo' : item.type === 'gif' ? 'gif' : 'video',
    url: item.url,
    thumbnail_url: item.thumbnail_url || '',
    width: item.width ?? 0,
    height: item.height ?? 0,
    duration: item.duration != null ? Number(item.duration) / 1000 : 0,
    altText: item.alt_text || '',
    formats: [],
  }));
}

function vxToStatus(v) {
  const quote = v.qrt?.tweetID ? vxToStatus(v.qrt) : null;
  return {
    id: String(v.tweetID ?? ''),
    url: v.tweetURL ?? '',
    text: v.text ?? '',
    lang: v.lang ?? '',
    likes: v.likes ?? 0,
    replies: v.replies ?? 0,
    retweets: v.retweets ?? 0,
    views: v.views ?? null,
    created_at: v.date_epoch ? new Date(v.date_epoch * 1000).toUTCString() : v.date ?? '',
    author: {
      name: v.user_name ?? '',
      screen_name: v.user_screen_name ?? '',
      avatar_url: v.user_profile_image_url ?? '',
      verification: { verified: false },
    },
    media: { all: vxMedia(v) },
    replying_to: v.replyingToID ? { screen_name: v.replyingTo ?? '', status: String(v.replyingToID), display_name: '' } : null,
    possibly_sensitive: !!v.possibly_sensitive,
    poll: null,
    article: null,
    community_note: v.communityNote ?? null,
    quote,
  };
}

function parseFxTweet(data) {
  const tweet = data?.status ?? data?.tweet;
  if (!tweet) throw Object.assign(new Error('推文不存在或不可见'), { status: 404 });
  return tweet;
}

async function fetchFxFrom(base, id) {
  const data = await fetchJson(`${base}/2/status/${encodeURIComponent(id)}`, FETCH_TIMEOUT);
  return parseFxTweet(data);
}

/** 仅当 FxTwitter 明确返回了引用（含 tombstone）但缺 id/作者时才等 vx 补全；无引用的帖子不等待。 */
function quoteNeedsEnrichment(tweet) {
  const quote = tweet?.quote;
  if (!quote) return false;
  if (!quote.id) return true;
  return !quote.author?.screen_name;
}

/** vxTwitter 主走 /i/status（保留完整 qrt），失败再退 /2/status。 */
async function fetchVxStatus(id) {
  const encoded = encodeURIComponent(id);
  let lastError;
  for (const path of [`/i/status/${encoded}`, `/2/status/${encoded}`]) {
    try {
      const data = await fetchJson(`${VX_BASE}${path}`, FETCH_TIMEOUT);
      return vxToStatus(data);
    } catch (error) {
      lastError = error;
    }
  }
  throw lastError;
}

/** 并行抓取：FxTwitter 为主，vxTwitter 2.2s 后兜底；都失败时改用 fxtwitter.dpdns.org。 */
export async function fetchTweetStatus(id) {
  const fx = fetchFxFrom(FX_BASE, id);
  let fallbackTimer;
  let vxPromise = null;
  const startVx = () => {
    vxPromise ??= fetchVxStatus(id);
    return vxPromise;
  };
  const fallback = new Promise((resolve, reject) => {
    fallbackTimer = setTimeout(() => {
      startVx().then(resolve, reject);
    }, VX_FALLBACK_AFTER);
  });
  fallback.catch(() => {});
  try {
    let status;
    try {
      status = await Promise.race([fx, fallback]);
    } catch (primaryError) {
      if (primaryError?.status === 404) throw primaryError;
      try {
        status = await fetchFxFrom(FX_FALLBACK_BASE, id);
      } catch {
        throw primaryError;
      }
    }
    if (!quoteNeedsEnrichment(status)) return status;
    clearTimeout(fallbackTimer);
    const vx = await startVx().catch(() => null);
    if (vx?.quote?.id) status.quote = vx.quote;
    return status;
  } finally {
    clearTimeout(fallbackTimer);
  }
}

const articleTweetCache = new Map();
const ARTICLE_CACHE_MAX = 200;
const ARTICLE_CACHE_TTL = 10 * 60 * 1000;

/** 通过文章 ID 反查引用它的帖子（FxTwitter 搜索），用于解析 x.com/i/article/… 链接。 */
export async function resolveArticleTweetId(articleId) {
  const id = String(articleId ?? '').trim();
  if (!/^\d{5,}$/.test(id)) return null;
  const cached = articleTweetCache.get(id);
  if (cached && Date.now() - cached.at < ARTICLE_CACHE_TTL) return cached.tweetId;
  let tweetId = null;
  for (const base of [FX_BASE, FX_FALLBACK_BASE]) {
    try {
      const data = await fetchJson(`${base}/2/search?q=${encodeURIComponent(id)}&count=10`, FETCH_TIMEOUT, { 'user-agent': 'XPost' });
      const results = Array.isArray(data?.results) ? data.results : [];
      const match = results.find((item) => String(item?.text ?? '').includes(id)) ?? null;
      if (match?.id) { tweetId = String(match.id); break; }
    } catch {
      // 主接口失败时尝试备用域
    }
  }
  if (articleTweetCache.size >= ARTICLE_CACHE_MAX) articleTweetCache.delete(articleTweetCache.keys().next().value);
  articleTweetCache.set(id, { tweetId, at: Date.now() });
  return tweetId;
}

function normalizePoll(poll) {
  if (!poll) return null;
  const rawOptions = poll.options ?? poll.choices ?? [];
  const options = rawOptions.map((option) => ({
    label: String(option.label ?? option.text ?? option.name ?? ''),
    votes: Number(option.votes ?? option.count ?? option.vote_count ?? 0) || 0,
    percentage: Number(option.percentage ?? option.percent ?? 0) || 0,
  }));
  const totalVotes = Number(poll.total_votes ?? poll.totalVotes ?? poll.votes ?? options.reduce((sum, option) => sum + option.votes, 0)) || 0;
  for (const option of options) {
    if (!option.percentage && totalVotes) option.percentage = Math.round((option.votes / totalVotes) * 1000) / 10;
  }
  return { options, totalVotes, endsAt: poll.ends_at ?? poll.endsAt ?? '', status: poll.status ?? '' };
}

function articleBody(article) {
  const blocks = article?.content?.blocks;
  if (!Array.isArray(blocks)) return [];
  const body = [];
  for (const block of blocks) {
    const text = String(block?.text ?? '').trim();
    if (!text) continue;
    if (block.type === 'blockquote') body.push({ type: 'quote', text });
    else if (/^header-(one|two|three)$/.test(block.type ?? '')) body.push({ type: 'heading', text });
    else if (block.type === 'unordered-list-item' || block.type === 'ordered-list-item') body.push({ type: 'list', text });
    else body.push({ type: 'p', text });
  }
  return body;
}

function normalizeArticle(article) {
  if (!article) return null;
  if (typeof article === 'string') {
    return { id: '', title: article, previewText: '', cover: '', url: '', body: [] };
  }
  const id = String(article.id ?? '');
  const url = String(article.url ?? article.link ?? (id ? `https://x.com/i/article/${id}` : ''));
  return {
    id,
    title: String(article.title ?? ''),
    previewText: String(article.preview_text ?? article.previewText ?? article.description ?? ''),
    cover: article.cover_url ?? article.coverUrl ?? article.cover ?? '',
    url,
    body: articleBody(article),
  };
}

function normalizeCommunityNote(note) {
  if (!note) return null;
  const text = typeof note === 'string' ? note : note.text;
  return text ? { text: String(text) } : null;
}

const MAX_QUOTE_DEPTH = 3;
export function normalize(tweet, { quoteDepth = 0 } = {}) {
  const rawMedia = tweet.media?.all ?? [...(tweet.media?.photos ?? []), ...(tweet.media?.videos ?? [])];
  const media = rawMedia.slice(0, 4).map((item) => {
    const type = item.type === 'photo' ? 'photo' : item.type === 'gif' ? 'gif' : 'video';
    let videoUrl = item.url;
    let downloadUrl = item.url;
    let qualities = [];
    let hlsUrl = '';
    if (type !== 'photo') {
      const mp4s = (item.formats ?? [])
        .filter((format) => format.container === 'mp4' && format.url)
        .sort((a, b) => (a.bitrate ?? 0) - (b.bitrate ?? 0));
      const preferred = mp4s.filter((format) => (format.bitrate ?? 0) <= 2_500_000).pop() ?? mp4s[0];
      videoUrl = preferred?.url ?? item.url;
      downloadUrl = mp4s.at(-1)?.url ?? item.url;
      qualities = mp4s.map((format) => {
        const match = /\/(\d+)x(\d+)\//.exec(format.url ?? '');
        return { url: format.url, bitrate: format.bitrate ?? 0, width: match ? Number(match[1]) : 0, height: match ? Number(match[2]) : 0 };
      });
      hlsUrl = (item.formats ?? []).find((format) => format.container === 'm3u8' && format.url)?.url ?? '';
    }
    return {
      type,
      url: item.url,
      videoUrl: type === 'photo' ? null : videoUrl,
      downloadUrl: type === 'photo' ? null : downloadUrl,
      qualities: type === 'photo' ? [] : qualities,
      hlsUrl: type === 'photo' ? '' : hlsUrl,
      thumb: item.thumbnail_url || (type === 'photo' ? item.url : ''),
      duration: item.duration ?? 0,
      width: item.width ?? 0,
      height: item.height ?? 0,
      alt: item.altText ?? '',
    };
  });
  const author = tweet.author ?? {};
  const replyingTo = tweet.replying_to
    ? {
        id: String(tweet.replying_to.status ?? ''),
        screenName: tweet.replying_to.screen_name ?? '',
        displayName: tweet.replying_to.display_name ?? '',
        url: tweet.replying_to.url ?? '',
      }
    : null;
  const normalized = {
    id: tweet.id,
    url: tweet.url,
    text: tweet.text ?? '',
    replyingTo,
    parent: null,
    createdAt: tweet.created_at ?? '',
    likes: tweet.likes ?? 0,
    retweets: tweet.retweets ?? tweet.reposts ?? 0,
    replies: tweet.replies ?? 0,
    views: tweet.views ?? null,
    bookmarks: tweet.bookmarks ?? 0,
    lang: tweet.lang ?? '',
    author: {
      id: String(author.id ?? author.user_id ?? author.rest_id ?? ''),
      name: author.name ?? '',
      screenName: author.screen_name ?? '',
      avatar: author.avatar_url ?? '',
      verified: !!author.verification?.verified,
    },
    media,
    poll: normalizePoll(tweet.poll),
    article: normalizeArticle(tweet.article),
    communityNote: normalizeCommunityNote(tweet.community_note ?? tweet.communityNote),
    possiblySensitive: !!tweet.possibly_sensitive,
  };
  if (tweet.quote?.id && quoteDepth < MAX_QUOTE_DEPTH) {
    try {
      normalized.quote = normalize(tweet.quote, { quoteDepth: quoteDepth + 1 });
    } catch {
      normalized.quote = null;
    }
  }
  return normalized;
}

const quoteTweetCache = new Map();
const QUOTE_CACHE_MAX = 200;
const QUOTE_CACHE_TTL = 10 * 60 * 1000;

function withDeadline(promise, ms) {
  let timer;
  const deadline = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error('quote timeout')), Math.max(1, ms));
  });
  return Promise.race([promise, deadline]).finally(() => clearTimeout(timer));
}

async function fetchQuoteTweet(id) {
  const hit = quoteTweetCache.get(id);
  if (hit && Date.now() - hit.at < QUOTE_CACHE_TTL) return hit.tweet;
  const tweet = normalize(await fetchTweetStatus(id));
  if (quoteTweetCache.size >= QUOTE_CACHE_MAX) quoteTweetCache.delete(quoteTweetCache.keys().next().value);
  quoteTweetCache.set(id, { tweet, at: Date.now() });
  return tweet;
}

/** 逐层补全 quote.quote，直到达到深度或总预算；拿不到更深的引用时保留已有内容。 */
export async function enrichQuoteChain(tweet, { depth = MAX_QUOTE_DEPTH, budgetMs = 5000 } = {}) {
  if (!tweet?.quote?.id) return tweet;
  const deadline = Date.now() + Math.max(0, budgetMs);
  const seen = new Set([String(tweet.id ?? '')]);
  let cursor = tweet;
  for (let level = 0; level < depth; level++) {
    const current = cursor?.quote;
    if (!current?.id) break;
    const id = String(current.id);
    if (seen.has(id)) break;
    seen.add(id);
    const remaining = deadline - Date.now();
    if (remaining <= 0) break;
    let full;
    try {
      full = await withDeadline(fetchQuoteTweet(id), remaining);
    } catch {
      break;
    }
    const merged = { ...full, translation: current.translation || full.translation };
    cursor.quote = merged;
    cursor = merged;
  }
  return tweet;
}

export function shouldTranslate(text, lang = '') {
  const value = String(text ?? '').trim();
  if (!value) return false;
  if (/[\u3040-\u30ff\uac00-\ud7af]/.test(value)) return true;
  if (lang && !/^zh/i.test(lang)) return true;
  return !/[\u4e00-\u9fff]/.test(value);
}
