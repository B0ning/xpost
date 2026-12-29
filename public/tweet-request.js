import { responseReference } from './diagnostics.js';
import { mediaFetchFor } from './media-resources.js';

const MESSAGES = new Map([
  ['INVALID_URL', '无法识别帖子链接。'],
  ['TWEET_NOT_FOUND', '帖子不存在或不可见。'],
  ['TWEET_TIMEOUT', '解析超时，请重试。'],
  ['TWEET_FAILED', '解析失败，请重试。'],
  ['BUSY', '服务繁忙，请稍后重试。'],
  ['RATE_LIMITED', '请求过于频繁，请稍后重试。'],
]);

export class TweetError extends Error {
  constructor(message, code, reference = {}) {
    super(message);
    this.code = code;
    this.reference = reference;
  }
}

const truthy = (value) => /^(1|true|yes|on)$/i.test((value ?? '').trim());
const viewFlags = (params) => (params.get('flags') ?? '').toLowerCase();

export function viewState(params = new URLSearchParams(location.search)) {
  const flags = viewFlags(params);
  return {
    noFather: truthy(params.get('noFather')) || truthy(params.get('f')) || flags.includes('f'),
    noSon: truthy(params.get('noSon')) || truthy(params.get('s')) || flags.includes('s'),
    translationOnly: truthy(params.get('translationOnly')) || truthy(params.get('t')) || flags.includes('t'),
    refresh: truthy(params.get('refresh')) || flags.includes('r'),
  };
}

export function removeViewFlag(params, alias) {
  const flags = (params.get('flags') ?? '').replace(new RegExp(alias, 'gi'), '');
  if (flags) params.set('flags', flags); else params.delete('flags');
}

// A failed quick leaves both refresh intents in the address bar for Retry.
export function consumeRefresh() {
  const url = new URL(location.href);
  if (!url.searchParams.has('refresh') && !viewFlags(url.searchParams).includes('r')) return;
  url.searchParams.delete('refresh');
  removeViewFlag(url.searchParams, 'r');
  history.replaceState(history.state, '', url);
}

const CONTINUATION_HEADER = 'X-Trace-Continuation';

// Keep the continuation private to a single page parse and its original URL.
export function tweetRequests(path, view, signal) {
  let continuation;
  return {
    quick() {
      return requestTweet(path, { quick: true, view, signal, acceptContinuation: (value) => { continuation = value; } });
    },
    full() {
      return requestTweet(path, { view, signal, continuation }).then((result) => {
        continuation = undefined;
        return result;
      });
    },
  };
}

async function requestTweet(path, { quick = false, view, signal, continuation, acceptContinuation }) {
  const params = new URLSearchParams();
  if (quick) params.set('quick', '1');
  params.set('url', path);
  for (const key of ['noFather', 'noSon', 'translationOnly']) {
    if (view[key]) params.set(key, '1');
  }
  if (quick && view.refresh) params.set('refresh', '1');
  const headers = !quick && continuation ? { [CONTINUATION_HEADER]: continuation } : undefined;
  let response;
  try {
    // Do not allow a redirect to forward a continuation to another endpoint.
    response = await fetch(`/api/tweet?${params}`, { signal, headers, redirect: 'error' });
  } catch (error) {
    if (signal?.aborted) throw error;
    throw new TweetError('未连接到解析服务，请检查网络后重试。', 'NETWORK');
  }
  const reference = responseReference(response);
  let data;
  try { data = await response.json(); } catch (error) {
    if (signal?.aborted) throw error;
  }
  if (!response.ok) {
    const validCode = (value) => typeof value === 'string' && /^[A-Z][A-Z0-9_]{0,47}$/.test(value);
    const header = response.headers.get('x-error-code');
    const body = data?.error?.code;
    const code = validCode(header) ? header : validCode(body) ? body : `HTTP_${response.status}`;
    throw new TweetError(MESSAGES.get(code) ?? '解析服务暂时无法完成请求，请重试。', code, reference);
  }
  if (!data || typeof data.id !== 'string' || !/^\d{1,20}$/.test(data.id)) {
    throw new TweetError('解析服务返回了无效结果，请重试。', 'INVALID_RESPONSE', reference);
  }
  if (quick) acceptContinuation(response.headers.get(CONTINUATION_HEADER));
  return { tweet: data, reference, mediaFetch: mediaFetchFor(response) };
}
