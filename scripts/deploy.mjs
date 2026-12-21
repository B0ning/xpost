// XPost 部署：git 来源原地 redeploy；上传来源需 --replace 删除重建（恢复域名，不申请证书）。
// 用法：CLOADY_TOKEN=cldy_… npm run deploy [-- --replace]
import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import { fileURLToPath } from 'node:url';
import { zipSync } from 'fflate';
import {
  collectPackageFiles, DEFAULT_PROVIDER_STORE_PATH, dropPendingUpdatesEnabled, findProviderVolume,
  goBuildId, MAX_PROVIDER_BACKUP_BYTES, packageInclude, planProviderMigration, PROVIDER_VOLUME_MOUNT,
  providerStoreWithinMount, readProviderBackup, requireProviderBackupFiles, resolveProviderMigrationPaths,
  restoreProviderBackup, sha256Hex, verifyProviderBackup,
} from './deploy-lib.mjs';

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const API = process.env.CLOADY_API ?? 'https://cloady.com/api';
const token = process.env.CLOADY_TOKEN;
const APP_DEFAULT = 'xpost';
const goRuntime = process.env.CLOADY_RUNTIME === 'go';
const appName = process.env.CLOADY_APP ?? APP_DEFAULT;
const env = process.env.CLOADY_ENV ?? 'production';
const region = process.env.CLOADY_REGION ?? 'jpn1';
const port = Number(process.env.CLOADY_PORT ?? (goRuntime ? 3000 : 8787));
const replace = process.argv.includes('--replace') || process.env.CLOADY_REPLACE === '1';
const dryRun = process.argv.includes('--dry-run') || process.env.CLOADY_DRY_RUN === '1';
const providerBackupOverride = String(process.env.CLOADY_PROVIDER_BACKUP_FILE ?? '').trim();
const dropPendingUpdates = dropPendingUpdatesEnabled();
const log = (...args) => console.log('[deploy]', ...args);
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
let providerStorePath = '';
let providerBackup = null;

let resolvedBotToken = String(process.env.TELEGRAM_BOT_TOKEN ?? '');
const TG_LOG_CHAT = String(process.env.CLOADY_TG_LOG_CHAT ?? '946019147');

// 版本间去重：DEPLOY_NOTES.md 只写本次改动，但旧条目常被顺手留下。
// 已发送过的条目记录在 .deploy-notes-sent（一行一条），发送前剔除，
// 保证每版更新日志只包含该版新增的内容。
const NOTES_HISTORY = path.join(repo, '.deploy-notes-sent');

function sentNotes() {
  try {
    return new Set(
      fs.readFileSync(NOTES_HISTORY, 'utf8')
        .split('\n')
        .map((line) => line.trim())
        .filter(Boolean),
    );
  } catch {
    return new Set();
  }
}

function rememberNotes(entries) {
  if (!entries.length) return;
  try {
    fs.appendFileSync(NOTES_HISTORY, entries.join('\n') + '\n');
  } catch (error) {
    log(`更新日志去重记录写入失败：${error.message}`);
  }
}

/** 本次更新条目：去掉与上一版重复的发过的条目。 */
function newNoteEntries(raw) {
  const seen = sentNotes();
  return raw
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line && !seen.has(line));
}

// 本次要发送的条目只计算一次：注入应用的 DEPLOY_NOTES、脚本自己发的日志、
// 以及去重记录都用同一份，避免应用已发送而脚本没有记账。
let pendingNotes = null;
let pendingEntries = [];

function releaseNotes() {
  if (pendingNotes !== null) return pendingNotes;
  // DEPLOY_NOTES.md is the repo's release source. The workspace-level
  // CLOADY_CHANGELOG can be stale, so the file wins whenever it has unsent
  // entries; the env value stays as a fallback for repos without the file.
  const fileEntries = newNoteEntries(readNotesFile());
  const inline = String(process.env.CLOADY_CHANGELOG ?? '').trim();
  const entries = fileEntries.length ? fileEntries : newNoteEntries(inline);
  pendingNotes = entries.length ? entries.join('\n') : '';
  pendingEntries = entries;
  return pendingNotes;
}

function readNotesFile() {
  try {
    return fs.readFileSync(path.join(repo, 'DEPLOY_NOTES.md'), 'utf8').trim();
  } catch {
    return '';
  }
}

async function sendTelegramLog(url, webhookStatus) {
  if (!resolvedBotToken) {
    log('跳过负责人 Telegram 日志：缺少 bot token');
    return;
  }
  const notes = releaseNotes();
  const message = [
    'XPost 部署完成',
    `地址：${url}`,
    `区域：${region} · build：${BUILD}`,
    `Webhook：${webhookStatus}`,
    '',
    '本次更新：',
    notes || '（未填写本次更新说明）',
  ].join('\n').slice(0, 4000);
  try {
    const response = await fetch(`https://api.telegram.org/bot${resolvedBotToken}/sendMessage`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ chat_id: TG_LOG_CHAT, text: message, disable_web_page_preview: true }),
      signal: AbortSignal.timeout(20_000),
    });
    const data = await response.json().catch(() => null);
    log(`负责人 Telegram 日志：HTTP ${response.status} ${data?.ok ? 'ok' : (data?.description ?? '')}`);
  } catch (e) {
    log(`负责人 Telegram 日志发送失败：${e.message}`);
  }
}

const DOMAIN_FILE = path.join(repo, 'data', 'domains.json');
function readDomains() {
  try { return JSON.parse(fs.readFileSync(DOMAIN_FILE, 'utf8')); } catch { return []; }
}
function writeDomains(list) {
  try {
    fs.mkdirSync(path.dirname(DOMAIN_FILE), { recursive: true });
    fs.writeFileSync(DOMAIN_FILE, JSON.stringify(list));
  } catch { /* 只读文件系统时忽略 */ }
}

if (!token) {
  console.error('缺少 CLOADY_TOKEN');
  process.exit(1);
}

// Go 部署使用打包内容哈希：同输入稳定，go/、public/、字体等变化会改变 build。
const include = packageInclude(goRuntime);
const files = collectPackageFiles(repo, include);
const BUILD = goRuntime
  ? goBuildId(files, process.env.BUILD_ID)
  : (() => {
      const hash = crypto.createHash('sha256');
      for (const file of ['server.js', 'lib/twitter.js', 'lib/translate.js', 'lib/page.js', 'lib/media-urls.js', 'lib/telegram.js', 'lib/rich-message.js', 'lib/image-host.js', 'lib/server-card.js', 'lib/card-worker.js', 'public/tweet.js', 'public/style.css', 'public/tweet.html', 'public/index.html', 'package.json', 'package-lock.json', 'assets/fonts/NotoSansSC.ttf']) {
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

async function listAppVolumes(slug) {
  const payload = await api(`/workspaces/${wsSlug}/apps/${slug}/volumes${query}`);
  return payload?.volumes ?? [];
}

async function getVolumeKeys(slug, volume) {
  const params = new URLSearchParams({
    volume: String(volume.name ?? ''),
    kind: String(volume.kind ?? 'volume'),
    env,
    region,
  });
  return api(`/workspaces/${wsSlug}/apps/${slug}/keys?${params.toString()}`);
}

function writeProviderBackupLocal(app, storePath, entries, volume) {
  const safeApp = String(app ?? '').replace(/[^a-zA-Z0-9._-]/g, '_') || 'app';
  const dir = path.join(repo, 'data', 'provider-backups', safeApp);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  try { fs.chmodSync(dir, 0o700); } catch { /* Windows */ }
  const basename = path.posix.basename(storePath);
  for (const stale of [basename, `${basename}.bak`, 'manifest.json']) {
    try { fs.unlinkSync(path.join(dir, stale)); } catch { /* absent */ }
  }
  const manifest = {
    app,
    env,
    region,
    storePath,
    sourceVolume: volume ? { name: volume.name, kind: volume.kind, mountPath: volume.mountPath } : null,
    createdAt: new Date().toISOString(),
    entries: [],
  };
  for (const entry of entries) {
    const target = path.join(dir, entry.filename);
    fs.writeFileSync(target, entry.bytes, { mode: 0o600 });
    try { fs.chmodSync(target, 0o600); } catch { /* Windows */ }
    manifest.entries.push({
      role: entry.role,
      filename: entry.filename,
      byteLength: entry.byteLength,
      sha256: entry.sha256,
    });
  }
  const manifestPath = path.join(dir, 'manifest.json');
  fs.writeFileSync(manifestPath, JSON.stringify(manifest, null, 2), { mode: 0o600 });
  try { fs.chmodSync(manifestPath, 0o600); } catch { /* Windows */ }
  const primary = entries.find((entry) => entry.role === 'primary');
  return { dir, manifest: manifestPath, file: primary ? path.join(dir, primary.filename) : manifestPath };
}

async function backupProviderStore(appSlug, storePath) {
  if (providerBackupOverride) {
    const file = path.resolve(providerBackupOverride);
    let bytes;
    try {
      bytes = fs.readFileSync(file);
    } catch (e) {
      throw new Error(`无法读取 CLOADY_PROVIDER_BACKUP_FILE=${file}: ${e.message}`);
    }
    if (bytes.length > MAX_PROVIDER_BACKUP_BYTES) throw new Error('显式 provider 备份文件超过大小上限');
    const filename = path.posix.basename(storePath);
    const entries = [{
      role: 'primary', filename, bytes, byteLength: bytes.length, sha256: sha256Hex(bytes),
    }];
    const backupFile = `${file}.bak`;
    if (fs.existsSync(backupFile)) {
      const backupBytes = fs.readFileSync(backupFile);
      if (backupBytes.length > MAX_PROVIDER_BACKUP_BYTES) throw new Error('显式 provider .bak 备份文件超过大小上限');
      entries.push({
        role: 'backup', filename: `${filename}.bak`, bytes: backupBytes,
        byteLength: backupBytes.length, sha256: sha256Hex(backupBytes),
      });
    }
    log(`使用显式 provider 加密备份 ${file}（${entries.length} 个文件，内容不打印）`);
    return { entries, retainedPath: file };
  }

  const volumes = await listAppVolumes(appSlug);
  const volume = findProviderVolume(volumes, storePath);
  if (!volume) {
    throw new Error(`旧应用没有包含 ${storePath} 的卷或服务文件系统；中止以避免丢失 provider 配置`);
  }
  const result = await readProviderBackup({
    volumes,
    storePath,
    getVolumeKeys: (item) => getVolumeKeys(appSlug, item),
  });
  if (!result.entries.length) {
    const allowEmpty = ['1', 'true'].includes(String(process.env.CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP ?? '').trim().toLowerCase());
    requireProviderBackupFiles(result.entries, { allowEmpty });
    log(`旧卷 ${volume.kind}/${volume.name}(${volume.mountPath}) 没有 ${storePath}；已显式允许空备份，本轮无需迁移 provider 数据`);
    return { entries: [], retainedPath: null };
  }
  const saved = writeProviderBackupLocal(appSlug, storePath, result.entries, volume);
  log(`已从旧卷 ${volume.kind}/${volume.name}(${volume.mountPath}) 导出 provider 配置：${result.entries.length} 个文件，内容不打印；本地加密备份 ${saved.file}`);
  return { entries: result.entries, retainedPath: saved.file };
}

async function prepareProviderStore({ backupExisting }) {
  if (!goRuntime) return;
  const { priorStorePath, storePath } = resolveProviderMigrationPaths(deployBody.values, process.env);
  providerStorePath = storePath;
  if (!providerStoreWithinMount(providerStorePath, PROVIDER_VOLUME_MOUNT)) {
    console.error(`部署中止：PROVIDER_STORE_PATH=${providerStorePath} 不在持久卷 ${PROVIDER_VOLUME_MOUNT} 内；请使用 ${DEFAULT_PROVIDER_STORE_PATH} 或 /data/ 下的路径。旧应用未删除。`);
    process.exit(2);
  }
  deployBody.values.PROVIDER_STORE_PATH = providerStorePath;
  if (!backupExisting && !providerBackupOverride) return;
  try {
    const backupPath = providerBackupOverride || !backupExisting ? providerStorePath : priorStorePath;
    providerBackup = await backupProviderStore(appName, backupPath);
  } catch (e) {
    console.error(`部署中止：备份旧应用 provider 配置失败，旧应用未删除：${e.message}`);
    process.exit(2);
  }
}

async function waitForProviderVolume(slug, storePath, { attempts = 12, delayMs = 5000 } = {}) {
  let volumes = [];
  for (let attempt = 1; attempt <= attempts; attempt++) {
    volumes = await listAppVolumes(slug);
    const volume = findProviderVolume(volumes, storePath, { requirePersistent: true });
    if (volume) return { volumes, volume };
    if (attempt < attempts) {
      log(`等待持久卷 ${PROVIDER_VOLUME_MOUNT} 就绪（${attempt}/${attempts}）…`);
      await sleep(delayMs);
    }
  }
  const present = volumes.map((item) => `${item.kind}/${item.name}@${item.mountPath}`).join(', ') || '无';
  throw new Error(`新应用未找到包含 ${storePath} 的持久卷 ${PROVIDER_VOLUME_MOUNT}（现有卷：${present}）；请确认 docker-compose.yml 已随包上传并被 Cloady 识别`);
}

async function restoreProviderStore(slug, storePath, backup) {
  const { volume } = await waitForProviderVolume(slug, storePath);
  if (!backup?.entries?.length) {
    log(`持久卷就绪：${volume.kind}/${volume.name}(${volume.mountPath})；旧应用没有 ${storePath}，继续初始化`);
    return { volume, entries: [] };
  }
  let lastError = null;
  for (let attempt = 1; attempt <= 3; attempt++) {
    try {
      const volumes = await listAppVolumes(slug);
      const result = await restoreProviderBackup({
        volumes,
        storePath,
        entries: backup.entries,
        requirePersistent: true,
        getVolumeKeys: (item) => getVolumeKeys(slug, item),
      });
      const summary = result.written
        .map((item) => `${item.objectKey}(sha256=${item.sha256.slice(0, 12)}, ${item.byteLength}B)`)
        .join(', ');
      log(`已恢复 provider 配置到持久卷 ${result.volume.kind}/${result.volume.name}(${result.volume.mountPath})：${summary}`);
      return { volume: result.volume, entries: backup.entries };
    } catch (e) {
      lastError = e;
      log(`恢复 provider 配置失败（第 ${attempt}/3 次）：${e.message}`);
      if (attempt < 3) await sleep(3000);
    }
  }
  throw new Error(`恢复 provider 配置失败：${lastError?.message ?? '未知错误'}；本地加密备份保留在 ${backup.retainedPath}`);
}

async function verifyProviderStore(slug, storePath, entries) {
  let lastError = null;
  for (let attempt = 1; attempt <= 5; attempt++) {
    try {
      const volumes = await listAppVolumes(slug);
      const result = await verifyProviderBackup({
        volumes,
        storePath,
        expected: entries,
        requirePersistent: true,
        getVolumeKeys: (item) => getVolumeKeys(slug, item),
      });
      if (entries?.length) {
        const summary = result.verified
          .map((item) => `${item.objectKey}(sha256=${item.sha256.slice(0, 12)}, ${item.byteLength}B)`)
          .join(', ');
        log(`provider 配置可读校验通过（内容不打印）：${summary}`);
      } else {
        log(`持久卷可读校验通过：${result.volume.kind}/${result.volume.name}(${result.volume.mountPath})；当前无 providers.json`);
      }
      return;
    } catch (e) {
      lastError = e;
      if (attempt < 5) await sleep(2000);
    }
  }
  throw new Error(`provider 配置健康校验失败：${lastError?.message ?? '未知错误'}`);
}

async function printDryRunPlan() {
  const vars = existing ? (await api(`/workspaces/${wsSlug}/apps/${appName}/vars${query}`)).vars ?? [] : [];
  const plainValues = {};
  for (const variable of vars) {
    if (!variable.isSecret) plainValues[variable.key] = variable.value;
  }
  const volumes = existing && goRuntime ? await listAppVolumes(appName) : [];
  const composeIncluded = goRuntime && Object.prototype.hasOwnProperty.call(files, 'docker-compose.yml');
  const plan = goRuntime
    ? planProviderMigration({
      values: plainValues,
      env: process.env,
      existing: Boolean(existing),
      volumes,
      composeIncluded,
    })
    : null;
  const storePath = plan?.storePath ?? null;
  const priorStorePath = plan?.priorStorePath ?? null;
  const volume = plan?.backupVolume ?? null;
  const persistent = plan?.persistent ?? false;
  log('dry-run：仅只读查询，不上传/删除/创建任何资源');
  log(`应用：${appName}（${existing ? `现有 ${existing.source?.type ?? 'unknown'}` : '新建'}，${env}/${region}），build=${BUILD}，打包 ${Object.keys(files).length} 个文件`);
  if (goRuntime) {
    log(`provider 存储（新应用）：${storePath}（持久卷 ${PROVIDER_VOLUME_MOUNT} ${persistent ? '内' : '外，部署会中止'}）；docker-compose.yml=${composeIncluded ? '已打包' : '缺失，部署会中止'}`);
    if (existing) {
      const pathNote = priorStorePath === storePath
        ? `路径 ${priorStorePath}`
        : `旧路径 ${priorStorePath} → 新路径 ${storePath}`;
      log(`旧应用卷：${volumes.map((item) => `${item.kind}/${item.name}@${item.mountPath}`).join(', ') || '无'}`);
      if (volume) {
        log(`备份计划：${pathNote}；从 ${volume.kind}/${volume.name} 读取相对对象 ${volume.objectKey} 及 .bak（仅存在时），新应用通过 compose 挂载 ${PROVIDER_VOLUME_MOUNT} 后恢复到 ${storePath}`);
      } else {
        log(`备份计划：${pathNote}；未找到包含旧路径 ${priorStorePath} 的卷，部署会中止（不删除旧应用）`);
      }
    } else {
      log(`将创建 ${PROVIDER_VOLUME_MOUNT} 持久卷并按需恢复 provider 配置`);
    }
  }
  const ok = !goRuntime || plan.ok;
  log('dry-run 完成，未修改任何资源');
  process.exit(ok ? 0 : 2);
}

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

async function waitForRestart(url, previousStartedAt) {
  const deadline = Date.now() + 3 * 60 * 1000;
  while (Date.now() < deadline) {
    await sleep(5000);
    try {
      const response = await fetch(new URL('/api/version', url), { signal: AbortSignal.timeout(10000) });
      if (!response.ok) continue;
      const info = await response.json();
      if (!previousStartedAt || info.startedAt !== previousStartedAt) {
        log(`重启完成：startedAt=${info.startedAt}`);
        return;
      }
    } catch { /* 滚动期间可能短暂不可用 */ }
  }
  log('重启等待超时，继续校验 build（平台会最终完成滚动）');
}

if (dryRun) await printDryRunPlan();
if (existing?.source?.type === 'git' && !replace) {
  log(`检测到 git 来源，原地重新部署：${appName}（请确保已 push）`);
  await api(`/workspaces/${wsSlug}/apps/${appName}/redeploy${query}`, { method: 'POST' });
  const url = await waitForRunning(appName);
  await verifyVersion(url);
  await sendTelegramLog(url, 'git redeploy');
  rememberNotes(pendingEntries);
  log('部署完成 ✅');
  process.exit(0);
}
if (existing && !replace) {
  console.error(`应用 ${appName} 已存在（来源：${existing.source?.type ?? '未知'}）。上传来源需删除重建（会丢失应用数据），加 --replace；git 来源会自动原地 redeploy。已停止，未上传或删除任何内容。`);
  process.exit(2);
}

// ---- 打包（使用上方已收集的 include/files）----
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
  startCmd: goRuntime ? '/xpostd' : 'node server.js',
  scale: {
    // Cloady scale.cpu is in half-vCPU units: 1 = 0.5 vCPU, the free-tier max.
    cpu: Number(process.env.CLOADY_CPU ?? existing?.scale?.cpu ?? 1),
    memory: Number(process.env.CLOADY_MEMORY ?? existing?.scale?.memory ?? 1),
  },
  values: goRuntime ? {
    PORT: String(port),
    BUILD,
    PUBLIC_DIR: '/app/public',
    FONT_FILE: '/app/assets/fonts/PingFangSC-Medium.ttf',
    FONT_FILE_SEMIBOLD: '/app/assets/fonts/PingFangSC-Semibold.ttf',
    FONT_FILE_EMOJI: '/app/assets/fonts/NotoEmoji-Regular.ttf',
    FONT_FILE_FALLBACKS: [
      '/app/assets/fonts/NotoSansSC-Medium.ttf',
      '/app/assets/fonts/NotoSansKR-Regular.ttf',
      '/app/assets/fonts/NotoSansArabic-Regular.ttf',
      '/app/assets/fonts/NotoSansThai-Regular.ttf',
      '/app/assets/fonts/NotoSansDevanagari-Regular.ttf',
      '/app/assets/fonts/NotoSansKannada-Regular.ttf',
      '/app/assets/fonts/NotoEmoji-Regular.ttf',
    ].join(','),
    DEPLOY_LOG_CHAT: '946019147',
    DEPLOY_NOTES: releaseNotes(),
  } : {
    HOST: '0.0.0.0',
    PORT: String(port),
    NODE_ENV: 'production',
  },
};

// 平台对 >1GB 内存要求绑定支付方式；必须在删除旧应用前中止，避免 402 后服务丢失。
if (deployBody.scale.memory > 1) {
  console.error(`部署中止：内存 ${deployBody.scale.memory}GB 需要 Cloady 支付方式；未删除旧应用。`);
  process.exit(2);
}
let restoreDomains = [];
if (existing) {
  const vars = (await api(`/workspaces/${wsSlug}/apps/${appName}/vars${query}`)).vars ?? [];
  const secretKeys = [];
  for (const variable of vars) {
    // RAILPACK_START_CMD 由平台按 startCmd 生成；随包注入会让 deploy 接口 500。
    // Contract values are set above and must not be overwritten by stale app vars.
    if (['RAILPACK_START_CMD', 'BUILD', 'PORT', 'PUBLIC_DIR', 'FONT_FILE', 'FONT_FILE_SEMIBOLD', 'FONT_FILE_EMOJI', 'FONT_FILE_FALLBACKS', 'PUBLIC_ASSET_BASE', 'TELEGRAM_PUBLIC_BASE', 'TELEGRAPH_TOKEN', 'INLINE_STABLE_URL', 'IMGBB_API_KEY', 'HOST', 'NODE_ENV', 'DEPLOY_LOG_CHAT', 'DEPLOY_NOTES'].includes(variable.key)) continue;
    const value = variable.isSecret
      ? (await api(`/workspaces/${wsSlug}/apps/${appName}/vars/${variable.id}/reveal${query}`)).value
      : variable.value;
    if (variable.key === 'TELEGRAM_BOT_TOKEN') resolvedBotToken = value;
    deployBody.values[variable.key] = value;
    if (variable.isSecret) secretKeys.push(variable.key);
  }
  if (secretKeys.length) deployBody.secretKeys = secretKeys;
  await prepareProviderStore({ backupExisting: true });
  restoreDomains = (await api(`/workspaces/${wsSlug}/apps/${appName}/domains${query}`)).domains ?? [];
  writeDomains(restoreDomains);
  log(`删除旧应用：${appName}（${vars.length} 个变量，${restoreDomains.length} 个域名将恢复；不申请证书）…`);
  await api(`/workspaces/${wsSlug}/apps/${appName}${query}`, { method: 'DELETE' });
  if (providerBackup?.retainedPath) {
    log(`旧应用已删除；如后续创建或恢复失败，加密备份保留在 ${providerBackup.retainedPath}`);
  }
  for (let i = 0; i < 40; i++) {
    const list = (await api(`/workspaces/${wsSlug}`)).workspace?.services ?? [];
    if (!list.some((item) => (item.slug === appName || item.name === appName) && item.env === env && item.region === region)) break;
    await sleep(3000);
  }
} else {
  restoreDomains = readDomains();
  if (restoreDomains.length) log(`从本地记录恢复域名：${restoreDomains.map((d) => d.host).join(', ')}`);
  await prepareProviderStore({ backupExisting: false });
}

const localSecretKeys = goRuntime ? ['TELEGRAM_BOT_TOKEN', 'PROVIDER_CONFIG_KEY'] : ['TELEGRAM_BOT_TOKEN'];
for (const key of localSecretKeys) {
  if (!deployBody.values[key] && process.env[key]) {
    deployBody.values[key] = process.env[key];
    if (!Array.isArray(deployBody.secretKeys)) deployBody.secretKeys = [];
    if (!deployBody.secretKeys.includes(key)) deployBody.secretKeys.push(key);
  }
  if (key === 'TELEGRAM_BOT_TOKEN' && !deployBody.values[key]) {
    console.error('部署中止：目标应用和本地环境都缺少 TELEGRAM_BOT_TOKEN');
    process.exit(2);
  }
}

log(`创建新应用：${appName}`);
let created;
for (let attempt = 1; attempt <= 6 && !created; attempt++) {
  try {
    created = await api(`/workspaces/${wsSlug}/deploy`, { method: 'POST', body: deployBody });
  } catch (e) {
    log(`创建失败（第 ${attempt} 次）：${e.message}`);
    if (attempt === 6) {
      if (providerBackup?.retainedPath) console.error(`旧应用已删除；加密备份保留在 ${providerBackup.retainedPath}`);
      throw e;
    }
    await sleep(15000);
  }
}
log('已创建，等待运行…');
const slug = (created.app ?? created).slug ?? appName;
const url = await waitForRunning(slug);
let providerRestore = null;
if (goRuntime) {
  try {
    providerRestore = await restoreProviderStore(slug, providerStorePath, providerBackup);
  } catch (e) {
    console.error(`部署中止：${e.message}`);
    if (providerBackup?.retainedPath) {
      console.error(`加密备份保留在：${providerBackup.retainedPath}；修复后可用 CLOADY_PROVIDER_BACKUP_FILE=${providerBackup.retainedPath} 重新执行 --replace。`);
    }
    log(`新应用已创建：${slug}${url ? ` (${url})` : ''}，但 provider 数据尚未完成恢复。`);
    process.exit(2);
  }
}
const publicBase = String(process.env.CLOADY_PUBLIC_BASE ?? '').trim() || url;
const currentVars = (await api(`/workspaces/${wsSlug}/apps/${slug}/vars${query}`)).vars ?? [];
const upsertVar = async (key, value, isSecret = false) => {
  const found = currentVars.find((v) => v.key === key);
  if (found) {
    await api(`/workspaces/${wsSlug}/apps/${slug}/vars/${found.id}${query}`, { method: 'PATCH', body: { value } });
    found.value = value;
  } else {
    await api(`/workspaces/${wsSlug}/apps/${slug}/vars${query}`, { method: 'POST', body: { key, value, isSecret } });
    currentVars.push({ key, value, isSecret });
  }
};
await upsertVar('TELEGRAM_PUBLIC_BASE', publicBase);
await upsertVar('PUBLIC_ASSET_BASE', publicBase);
if (goRuntime && providerStorePath) await upsertVar('PROVIDER_STORE_PATH', providerStorePath);
const localBotToken = String(process.env.TELEGRAM_BOT_TOKEN ?? '');
if (localBotToken) await upsertVar('TELEGRAM_BOT_TOKEN', localBotToken, true);
// Cloady applies variable updates asynchronously; restarting immediately can
// start the new process with the previous (non-HTTPS) public base.
await sleep(3000);
log(`公网基址：${publicBase}`);

let previousStartedAt = '';
try {
  const info = await (await fetch(new URL('/api/version', url), { signal: AbortSignal.timeout(15000) })).json();
  previousStartedAt = String(info?.startedAt ?? '');
} catch { /* 旧实例可能刚启动 */ }
try {
  await api(`/workspaces/${wsSlug}/apps/${slug}/services/app/restart${query}`, { method: 'POST' });
  log('已重启 app 服务，等待新实例…');
  await waitForRestart(url, previousStartedAt);
} catch (e) {
  log(`自动重启失败（可手动 restart）：${e.message}`);
}
// Variable updates and the restart are asynchronous on Cloady. If the new
// process came up before PUBLIC_ASSET_BASE was visible, it cannot set the
// webhook or send the deploy log. Restart once more after the variables settle.
for (let attempt = 0; attempt < 2; attempt++) {
  await sleep(5000);
  let health = null;
  try {
    health = await (await fetch(new URL('/api/health', url), { signal: AbortSignal.timeout(15000) })).json();
  } catch { continue; }
  const hook = String(health?.telegramWebhook ?? '');
  const logStatus = String(health?.deployLog ?? '');
  if (!logStatus.includes('waiting') && !hook.includes('bad webhook') && !hook.startsWith('set failed')) break;
  log(`公网基址尚未生效（${hook || logStatus}），再次重启 app 服务…`);
  let startedAt = '';
  try {
    const info = await (await fetch(new URL('/api/version', url), { signal: AbortSignal.timeout(15000) })).json();
    startedAt = String(info?.startedAt ?? '');
  } catch { /* retry */ }
  await api(`/workspaces/${wsSlug}/apps/${slug}/services/app/restart${query}`, { method: 'POST' });
  await waitForRestart(url, startedAt);
}

const botToken = resolvedBotToken;
let webhookStatus = '由应用启动时自动设置';
if (botToken) {
  try {
    const secret = crypto.createHash('sha256').update(botToken).digest('hex');
    const hook = await fetch(`https://api.telegram.org/bot${botToken}/setWebhook`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({
        url: `${publicBase}/tg/webhook`,
        secret_token: secret,
        allowed_updates: ['inline_query', 'callback_query', 'chosen_inline_result', 'message', 'guest_message'],
        drop_pending_updates: dropPendingUpdates,
      }),
      signal: AbortSignal.timeout(20_000),
    });
    const hookBody = await hook.text();
    webhookStatus = `HTTP ${hook.status}`;
    log(`Telegram webhook: HTTP ${hook.status} ${hookBody.slice(0, 160)}`);
    try {
      const info = await fetch(`https://api.telegram.org/bot${botToken}/getWebhookInfo`, { signal: AbortSignal.timeout(15_000) });
      const data = await info.json();
      const allowed = data?.result?.allowed_updates ?? [];
      log(`Telegram webhook updates: ${allowed.join(', ')}`);
      if (!allowed.includes('chosen_inline_result')) console.error('[deploy] 警告：chosen_inline_result 未订阅，后台编辑不会执行');
      if (!allowed.includes('guest_message')) console.error('[deploy] 警告：guest_message 未订阅，Guest Mode 更新不会送达');
    } catch { /* 应用启动时会再次设置 */ }
  } catch (e) {
    log(`Telegram webhook 本地设置跳过（应用启动时会重试）：${e.message}`);
  }
}
for (const domain of restoreDomains) {
  if (!domain.host) continue;
  await api(`/workspaces/${wsSlug}/apps/${slug}/domains${query}`, {
    method: 'POST',
    body: { host: domain.host, isPrimary: !!domain.isPrimary },
  });
  log(`域名已恢复（不申请证书）：${domain.host}`);
}
await verifyVersion(url);
if (goRuntime) {
  try {
    await verifyProviderStore(slug, providerStorePath, providerRestore?.entries ?? []);
  } catch (e) {
    console.error(`部署中止：${e.message}`);
    if (providerBackup?.retainedPath) {
      console.error(`加密备份保留在：${providerBackup.retainedPath}；可用 CLOADY_PROVIDER_BACKUP_FILE=${providerBackup.retainedPath} 重新执行 --replace。`);
    }
    process.exit(2);
  }
}
let deployLogStatus = 'unknown';
for (let attempt = 0; attempt < 8; attempt++) {
  if (!['sending', 'unknown', 'waiting for public base'].includes(deployLogStatus)) break;
  await sleep(3000);
  try {
    const health = await (await fetch(new URL('/api/health', url), { signal: AbortSignal.timeout(15_000) })).json();
    deployLogStatus = String(health?.deployLog ?? 'unknown');
  } catch { /* health is optional here */ }
  log(`线上部署日志：${deployLogStatus}`);
}
if (!deployLogStatus.startsWith('sent') && deployLogStatus !== 'skipped: already sent' && deployLogStatus !== 'sending') {
  await sendTelegramLog(url, webhookStatus);
}
// 应用自己发送更新日志也走这里记账，否则同一批条目会在下一版被再发一次。
rememberNotes(pendingEntries);
log('部署完成 ✅');
