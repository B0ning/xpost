// XPost 部署：git 来源原地 redeploy；上传来源需 --replace 删除重建（恢复域名，不申请证书）。
// 用法：CLOADY_TOKEN=cldy_… npm run deploy [-- --replace]
import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import { fileURLToPath } from 'node:url';
import { zipSync } from 'fflate';

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const API = process.env.CLOADY_API ?? 'https://cloady.com/api';
const token = process.env.CLOADY_TOKEN;
const APP_DEFAULT = 'webbox-hongguo';
const appName = process.env.CLOADY_APP ?? APP_DEFAULT;
const env = process.env.CLOADY_ENV ?? 'production';
const region = process.env.CLOADY_REGION ?? 'aus1';
const port = Number(process.env.CLOADY_PORT ?? 8787);
const replace = process.argv.includes('--replace') || process.env.CLOADY_REPLACE === '1';
const log = (...args) => console.log('[deploy]', ...args);
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

if (!token) {
  console.error('缺少 CLOADY_TOKEN');
  process.exit(1);
}

// 与服务端 /api/version 的 BUILD 算法一致：相关源文件内容 sha256 前 12 位。
const BUILD = (() => {
  const hash = crypto.createHash('sha256');
  for (const file of ['server.js', 'lib/twitter.js', 'lib/translate.js', 'lib/page.js', 'public/tweet.js', 'public/style.css', 'public/tweet.html', 'public/index.html', 'package.json']) {
    try { hash.update(fs.readFileSync(path.join(repo, file))); } catch { /* 缺失文件跳过 */ }
  }
  return hash.digest('hex').slice(0, 12);
})();

async function api(pathname, { method = 'GET', body, raw = false, tries = 5 } = {}) {
  for (let attempt = 1; attempt <= tries; attempt++) {
    try {
      const response = await fetch(API + pathname, {
        method,
        headers: { authorization: `Bearer ${token}`, ...(body ? { 'content-type': 'application/json' } : {}) },
        body: body ? JSON.stringify(body) : undefined,
        signal: AbortSignal.timeout(60000),
      });
      const buffer = Buffer.from(await response.arrayBuffer());
      if (!response.ok) {
        let message = buffer.toString('utf8').slice(0, 300);
        try { message = JSON.parse(buffer.toString('utf8'))?.error?.message ?? message; } catch { /* text */ }
        // 4xx 为请求本身的问题，重试无意义。
        if (response.status >= 400 && response.status < 500) throw Object.assign(new Error(`${method} ${pathname} -> ${response.status}: ${message}`), { fatal: true });
        throw new Error(`${method} ${pathname} -> ${response.status}: ${message}`);
      }
      if (raw) return buffer;
      return JSON.parse(buffer.toString('utf8') || 'null');
    } catch (e) {
      if (e.fatal || attempt === tries) throw e;
      log(`请求失败（第 ${attempt} 次，重试）：${method} ${pathname}: ${e.message}`);
      await sleep(5000 * attempt);
    }
  }
}

const wsSlug = process.env.CLOADY_WORKSPACE ?? (await api('/workspaces')).workspaces[0].slug;
const workspaceInfo = await api(`/workspaces/${wsSlug}`);
const existing = (workspaceInfo.workspace?.services ?? []).find((item) =>
  (item.slug === appName || item.name === appName) && item.env === env && item.region === region);
const query = `?env=${env}&region=${region}`;

async function waitForRunning(slug) {
  const deadline = Date.now() + 8 * 60 * 1000;
  let status = 'deploying';
  let endpoints = [];
  while (Date.now() < deadline) {
    await sleep(8000);
    try {
      const frame = await api(`/workspaces/${wsSlug}/apps/${slug}/status${query}`);
      status = frame.status ?? status;
      if (frame.deploying) status = frame.deploying.status ?? 'deploying';
      const now = await api(`/workspaces/${wsSlug}`);
      endpoints = (now.workspace?.services ?? []).find((item) => item.slug === slug)?.endpoints ?? endpoints;
      log(`状态：${status}`);
      if (['running', 'stopped', 'failed', 'error'].includes(status)) break;
    } catch (e) {
      log(`状态查询失败（继续重试）：${e.message}`);
    }
  }
  if (status !== 'running') {
    console.error(`部署未达到 running（当前 ${status}）`);
    process.exit(2);
  }
  const url = (endpoints ?? []).find((endpoint) => endpoint.protocol === 'http')?.url;
  log(`地址：${url ?? '（未取得 endpoint）'}`);
  return url;
}

async function verifyVersion(url) {
  if (!url) {
    console.error('未取得 endpoint，无法校验 build');
    process.exit(2);
  }
  for (let i = 0; i < 15; i++) {
    try {
      const response = await fetch(new URL('/api/version', url), { signal: AbortSignal.timeout(15000) });
      if (response.ok) {
        const info = await response.json();
        if (info.build === BUILD) {
          log(`健康检查通过 ✅ build=${BUILD}`);
          return;
        }
        console.error(`build 不匹配：本地 ${BUILD}，线上 ${info.build}（git 来源请先 push）`);
        process.exit(2);
      }
    } catch { /* retry */ }
    await sleep(5000);
  }
  console.error('版本校验失败：/api/version 无响应');
  process.exit(2);
}

if (existing?.source?.type === 'git' && !replace) {
  log(`检测到 git 来源，原地重新部署：${appName}（请确保已 push）`);
  await api(`/workspaces/${wsSlug}/apps/${appName}/redeploy${query}`, { method: 'POST' });
  const url = await waitForRunning(appName);
  await verifyVersion(url);
  log('部署完成 ✅');
  process.exit(0);
}
if (existing && !replace) {
  console.error(`应用 ${appName} 已存在（来源：${existing.source?.type ?? '未知'}）。上传来源需删除重建（会丢失应用数据），加 --replace；git 来源会自动原地 redeploy。已停止，未上传或删除任何内容。`);
  process.exit(2);
}

// ---- 打包（server.js / lib / public / package.json / package-lock.json）----
const include = ['server.js', 'lib', 'public', 'package.json', 'package-lock.json'];
const files = {};
for (const item of include) {
  const full = path.join(repo, item);
  if (!fs.existsSync(full)) continue;
  const stat = fs.statSync(full);
  if (stat.isFile()) files[item] = new Uint8Array(fs.readFileSync(full));
  else {
    const walk = (dir, prefix = '') => {
      for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
        const child = path.join(dir, entry.name);
        if (entry.isDirectory()) walk(child, `${prefix}${entry.name}/`);
        else files[`${prefix}${entry.name}`] = new Uint8Array(fs.readFileSync(child));
      }
    };
    walk(full, item.endsWith('/') ? item : `${item}/`);
  }
}
const zip = zipSync(files, { level: 6 });
log(`打包：${Object.keys(files).length} 个文件，${(zip.length / 1024).toFixed(1)} KB，build=${BUILD}`);

const upload = await api(`/workspaces/${wsSlug}/uploads`, {
  method: 'POST',
  body: { files: [{ path: 'app.zip', content: Buffer.from(zip).toString('base64'), encoding: 'base64' }] },
});
log(`上传完成：uploadId=${upload.uploadId}`);

const deployBody = {
  name: appName,
  region,
  env,
  source: { type: 'upload', uploadId: upload.uploadId },
  port,
  startCmd: 'node server.js',
  scale: {
    cpu: Number(process.env.CLOADY_CPU ?? existing?.scale?.cpu ?? 0.5),
    memory: Number(process.env.CLOADY_MEMORY ?? existing?.scale?.memory ?? 1),
  },
  values: {
    HOST: '0.0.0.0',
    PORT: String(port),
    NODE_ENV: 'production',
  },
};
let restoreDomains = [];
if (existing) {
  const vars = (await api(`/workspaces/${wsSlug}/apps/${appName}/vars${query}`)).vars ?? [];
  const secretKeys = [];
  for (const variable of vars) {
    // RAILPACK_START_CMD 由平台按 startCmd 生成；随包注入会让 deploy 接口 500。
    if (variable.key === 'RAILPACK_START_CMD') continue;
    const value = variable.isSecret
      ? (await api(`/workspaces/${wsSlug}/apps/${appName}/vars/${variable.id}/reveal${query}`)).value
      : variable.value;
    deployBody.values[variable.key] = value;
    if (variable.isSecret) secretKeys.push(variable.key);
  }
  if (secretKeys.length) deployBody.secretKeys = secretKeys;
  restoreDomains = (await api(`/workspaces/${wsSlug}/apps/${appName}/domains${query}`)).domains ?? [];
  log(`删除旧应用：${appName}（${vars.length} 个变量，${restoreDomains.length} 个域名将恢复；不申请证书）…`);
  await api(`/workspaces/${wsSlug}/apps/${appName}${query}`, { method: 'DELETE' });
  for (let i = 0; i < 40; i++) {
    const list = (await api(`/workspaces/${wsSlug}`)).workspace?.services ?? [];
    if (!list.some((item) => (item.slug === appName || item.name === appName) && item.env === env && item.region === region)) break;
    await sleep(3000);
  }
}

log(`创建新应用：${appName}`);
let created;
for (let attempt = 1; attempt <= 6 && !created; attempt++) {
  try {
    created = await api(`/workspaces/${wsSlug}/deploy`, { method: 'POST', body: deployBody });
  } catch (e) {
    log(`创建失败（第 ${attempt} 次）：${e.message}`);
    if (attempt === 6) throw e;
    await sleep(15000);
  }
}
log('已创建，等待运行…');
const slug = (created.app ?? created).slug ?? appName;
const url = await waitForRunning(slug);
for (const domain of restoreDomains) {
  if (!domain.host) continue;
  await api(`/workspaces/${wsSlug}/apps/${slug}/domains${query}`, {
    method: 'POST',
    body: { host: domain.host, isPrimary: !!domain.isPrimary },
  });
  log(`域名已恢复（不申请证书）：${domain.host}`);
}
await verifyVersion(url);
log('部署完成 ✅');
