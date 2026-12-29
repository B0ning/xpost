import { readResponseBytes } from './deploy-lib.mjs';

export const delay = ms => new Promise(resolve => setTimeout(resolve, ms));

export function createCloadyClient({ base, token, fetchImpl = globalThis.fetch, pause = delay }) {
  return async function request(route, { method = 'GET', body, reconcile, operation = '平台操作', signal } = {}) {
    if (!route.startsWith('/') || route.startsWith('//')) throw new Error('无效的平台 API 路径');
    const readOnly = method === 'GET';
    for (let attempt = 1; ; attempt++) {
      let response;
      let status;
      let failure;
      try {
        const timeout = AbortSignal.timeout(30_000);
        response = await fetchImpl(base + route, {
          method, redirect: 'error', signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
          headers: {
            authorization: `Bearer ${token}`, accept: 'application/json',
            ...(body === undefined ? {} : { 'content-type': 'application/json' }),
          },
          body: body === undefined ? undefined : JSON.stringify(body),
        });
        status = response.status;
        if (response.ok) {
          const bytes = await readResponseBytes(response, 2 * 1024 * 1024);
          return bytes.length ? JSON.parse(bytes) : null;
        }
        if (response.body) await response.body.cancel();
        failure = `HTTP ${status}`;
      } catch {
        failure = status ? `HTTP ${status} 响应无法确认` : '未取得平台回执';
      }
      if (status === 402) throw new Error(`${operation}：平台要求付费确认，操作已停止`);
      const uncertain = status === undefined || status === 408 || status >= 500 || response?.ok === true;
      if (!readOnly) {
        if (reconcile && (uncertain || status === 409)) {
          try {
            const observed = await reconcile();
            if (observed !== undefined) return observed;
          } catch {
            const error = new Error(`${operation}：写入后复核未完成`);
            error.status = status;
            error.uncertain = true;
            throw error;
          }
        }
        const error = new Error(`${operation}：${failure}`);
        error.status = status;
        error.uncertain = uncertain;
        throw error;
      }
      if ((!uncertain && status !== 429) || attempt >= 3 || signal?.aborted) {
        const error = new Error(`${operation}：${failure}`);
        error.status = status;
        throw error;
      }
      await pause(1000 * attempt);
    }
  };
}

export async function readPublicJSON(base, route, fetchImpl = globalThis.fetch, signal) {
  const url = new URL(route, base);
  const timeout = AbortSignal.timeout(10_000);
  const response = await fetchImpl(url, {
    redirect: 'error', cache: 'no-store', signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    headers: { 'cache-control': 'no-cache', accept: 'application/json' },
  });
  if (!response.ok) {
    if (response.body) await response.body.cancel();
    throw new Error(`健康检查 HTTP ${response.status}`);
  }
  return JSON.parse(await readResponseBytes(response, 256 * 1024));
}

export function releaseURL(value) {
  let url;
  try {
    url = new URL(value);
  } catch {
    throw new Error('应用需要有效的 HTTPS 公网地址');
  }
  if (url.protocol !== 'https:' || url.username || url.password || url.search || url.hash || url.pathname !== '/') {
    throw new Error('应用需要不含路径和凭据的 HTTPS 公网 origin');
  }
  return url.origin;
}
