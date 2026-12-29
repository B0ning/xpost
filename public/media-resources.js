import { LocalFailure, responseReference } from './diagnostics.js';

export const imageProxy = (url) => `/api/img?u=${encodeURIComponent(url)}`;
export const videoProxy = (url) => `/api/video?u=${encodeURIComponent(url)}`;

const MEDIA_TRACE_LINK = 'X-Media-Trace-Link';
const PROXY_PATH = /^\/api\/(?:img(?:\/[^/]+)?|video(?:\/[^/]+)?|hls|card\/[^/]+)$/;

async function download(src, signal, link) {
  let response;
  try {
    const options = { signal };
    if (link) {
      const target = new URL(src, document.baseURI);
      if (target.origin === location.origin && PROXY_PATH.test(target.pathname)) {
        options.headers = { [MEDIA_TRACE_LINK]: link };
        options.redirect = 'error';
      }
    }
    response = await fetch(src, options);
    if (!response.ok) throw new LocalFailure('server', responseReference(response));
    return { blob: await response.blob(), reference: responseReference(response) };
  } catch (error) {
    if (signal.aborted) throw signal.reason;
    if (error instanceof LocalFailure) throw error;
    throw new LocalFailure('network', response ? responseReference(response) : undefined);
  }
}

function mediaFetcher(link) {
  // An in-flight request can only be shared within its attribution scope.
  const pending = new Map();
  return (src, { signal, timeout = 12000 } = {}) => {
    signal?.throwIfAborted();
    let entry = pending.get(src);
    if (!entry) {
      const controller = new AbortController();
      entry = { controller, users: 0, work: download(src, controller.signal, link) };
      pending.set(src, entry);
    }
    entry.users++;
    return new Promise((resolve, reject) => {
      // Only the last consumer's release aborts the download; completed or
      // abandoned work is not cached here.
      const finish = (settle, value) => {
        if (finished) return;
        finished = true;
        clearTimeout(timer);
        signal?.removeEventListener('abort', abort);
        if (--entry.users === 0) {
          pending.delete(src);
          entry.controller.abort();
        }
        settle(value);
      };
      const abort = () => finish(reject, signal.reason);
      let finished = false;
      const timer = setTimeout(() => finish(reject, new LocalFailure('network')), timeout);
      signal?.addEventListener('abort', abort, { once: true });
      entry.work.then((result) => finish(resolve, result), (error) => finish(reject, error));
    });
  };
}

export const fetchMedia = mediaFetcher();

export function mediaFetchFor(response) {
  const link = response.headers.get(MEDIA_TRACE_LINK);
  return link ? mediaFetcher(link) : fetchMedia;
}

// Browser Image is cancellable by clearing its src; unlike createImageBitmap,
// it need not finish decoding a stale blob before the caller can release it.
export async function loadExportImage(src, { signal, timeout, mediaFetch = fetchMedia }) {
  const { blob, reference } = await mediaFetch(src, { signal, timeout });
  signal?.throwIfAborted();
  const image = new Image();
  const url = URL.createObjectURL(blob);
  try {
    await new Promise((resolve, reject) => {
      const done = (settle, value) => {
        signal?.removeEventListener('abort', abort);
        image.onload = image.onerror = null;
        settle(value);
      };
      const abort = () => {
        image.removeAttribute('src');
        done(reject, signal.reason);
      };
      signal?.addEventListener('abort', abort, { once: true });
      image.onload = () => done(resolve);
      image.onerror = () => done(reject, new LocalFailure('browser', reference));
      image.src = url;
    });
    return image;
  } finally {
    URL.revokeObjectURL(url);
  }
}

export async function saveImageFiles(blobs, filename, { signal, share = false } = {}) {
  signal?.throwIfAborted();
  if (share && blobs.length === 1 && navigator.canShare) {
    const blob = blobs[0];
    const files = [new File([blob], filename(blob, 0), { type: blob.type })];
    if (navigator.canShare({ files })) {
      try {
        await navigator.share({ files });
        return;
      } catch (error) {
        if (error?.name !== 'NotAllowedError') throw error;
        // Some browsers expire transient activation during image encoding.
        signal?.throwIfAborted();
      }
    }
  }
  for (const [index, blob] of blobs.entries()) {
    const link = document.createElement('a');
    const url = URL.createObjectURL(blob);
    try {
      link.href = url;
      link.download = filename(blob, index);
      document.body.append(link);
      link.click();
    } finally {
      link.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    }
  }
}
