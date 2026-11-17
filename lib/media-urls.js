// 同源媒体代理 URL 构造。
export function imgProxy(url) {
  return `/api/img?u=${encodeURIComponent(url)}`;
}

export function vidProxy(url) {
  return `/api/video?u=${encodeURIComponent(url)}`;
}
