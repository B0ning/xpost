// 导出图必须由 Telegram 直接抓取；上传到图片 CDN，避免依赖应用域名/证书/防盗链。
import crypto from 'node:crypto';
const CATBOX = 'https://catbox.moe/user/api.php';
const IMGBB = 'https://api.imgbb.com/1/upload';
const CACHE_TTL = 60 * 60 * 1000;
const cache = new Map();

function remember(key, url) {
  cache.set(key, { url, at: Date.now() });
  if (cache.size > 100) cache.delete(cache.keys().next().value);
  return url;
}

async function uploadImgbb(buffer, type, key) {
  const form = new FormData();
  form.append('image', buffer.toString('base64'));
  form.append('name', 'xpost-card');
  const response = await fetch(`${IMGBB}?key=${encodeURIComponent(key)}`, {
    method: 'POST', body: form, signal: AbortSignal.timeout(45_000),
  });
  const data = await response.json().catch(() => null);
  const url = String(data?.data?.url ?? data?.data?.image?.url ?? data?.data?.display_url ?? '');
  return response.ok && /^https:\/\/i\.ibb\.co\/[A-Za-z0-9._/-]+$/.test(url) ? url : '';
}

async function uploadQuax(buffer, type) {
  const form = new FormData();
  form.append('files[]', new Blob([buffer], { type }), 'card.png');
  const response = await fetch('https://qu.ax/upload.php', {
    method: 'POST', body: form, signal: AbortSignal.timeout(45_000),
  });
  const data = await response.json().catch(() => null);
  const url = String(data?.files?.[0]?.url ?? '');
  return response.ok && /^https:\/\/qu\.ax\/[A-Za-z0-9._-]+$/.test(url) ? url : '';
}

async function uploadUguu(buffer, type) {
  const form = new FormData();
  form.append('files[]', new Blob([buffer], { type }), 'card.png');
  const response = await fetch('https://uguu.se/upload?output=text', {
    method: 'POST', body: form, signal: AbortSignal.timeout(45_000),
  });
  const url = (await response.text()).trim();
  return response.ok && /^https:\/\/[A-Za-z0-9.-]*uguu\.se\/[A-Za-z0-9._-]+$/.test(url) ? url : '';
}

async function uploadCatbox(buffer, type) {
  const form = new FormData();
  form.append('reqtype', 'fileupload');
  form.append('fileToUpload', new Blob([buffer], { type }), 'card.png');
  const response = await fetch(CATBOX, { method: 'POST', body: form, signal: AbortSignal.timeout(45_000) });
  const url = (await response.text()).trim();
  return response.ok && /^https:\/\/files\.catbox\.moe\/[A-Za-z0-9._-]+$/.test(url) ? url : '';
}

export async function uploadCardImage(buffer, type = 'image/png', key = '') {
  if (!buffer?.length) return '';
  const cacheKey = `${key || 'card'}:${type}:${buffer.length}:${crypto.createHash('sha256').update(buffer).digest('hex').slice(0, 16)}`;
  const hit = cache.get(cacheKey);
  if (hit && Date.now() - hit.at < CACHE_TTL) return hit.url;

  const imgbbKey = String(process.env.IMGBB_API_KEY ?? '').trim();
  try {
    if (imgbbKey) {
      const url = await uploadImgbb(buffer, type, imgbbKey);
      if (url) return remember(cacheKey, url);
    }
    for (const upload of [uploadUguu, uploadCatbox]) {
      try {
        const url = await upload(buffer, type);
        if (url) return remember(cacheKey, url);
      } catch { /* try next host */ }
    }
  } catch { /* try no host? */ }
  return '';
}