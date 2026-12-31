// Helpers shared by the deploy script and its unit tests. Keep this module
// side-effect free: build/deploy behavior can then be verified without calling
// the Cloady or Telegram APIs.
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';

const MAX_PACKAGE_FILE_BYTES = 16 * 1024 * 1024;
const MAX_PACKAGE_BYTES = 64 * 1024 * 1024;

/** Pending Telegram updates are dropped only when explicitly requested. */
export function dropPendingUpdatesEnabled(env = process.env) {
  const value = String(env.CLOADY_DROP_PENDING_UPDATES ?? '').trim().toLowerCase();
  return value === '1' || value === 'true';
}

/** A locally rotated bot token always wins over the token copied from the old app. */
export function resolveEffectiveBotToken(localToken, existingToken) {
  const local = String(localToken ?? '').trim();
  if (local) return local;
  return String(existingToken ?? '').trim();
}

/**
 * Single-writer deployment lock shared by the repository's Git worktrees.
 * Existing locks are never removed automatically to avoid
 * a race that could steal a live process's replacement lock.
 */
export function acquireDeployLock(file, { now = Date.now() } = {}) {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  const ownerId = crypto.randomUUID();
  try {
    fs.mkdirSync(file, { mode: 0o700 });
  } catch (e) {
    if (e?.code !== 'EEXIST') throw e;
    let holder = null;
    try {
      const stat = fs.statSync(file);
      if (stat.isDirectory()) {
        const ownerFile = fs.readdirSync(file).find((name) => name.endsWith('.json'));
        if (ownerFile) holder = JSON.parse(fs.readFileSync(path.join(file, ownerFile), 'utf8'));
      } else {
        // Also report metadata from pre-directory lock files; never reclaim them.
        holder = JSON.parse(fs.readFileSync(file, 'utf8'));
      }
    } catch { /* missing, corrupt, or concurrently removed lock */ }
    const pid = Number.isSafeInteger(holder?.pid) ? holder.pid : 'unknown';
    throw new Error(`已有部署锁（pid=${pid}）；确认没有部署进程后手动清理部署锁`);
  }

  const ownerFile = path.join(file, `${ownerId}.json`);
  let fd;
  try {
    fd = fs.openSync(ownerFile, 'wx', 0o600);
    fs.writeFileSync(fd, JSON.stringify({ pid: process.pid, ownerId, createdAt: new Date(now).toISOString() }));
  } catch (e) {
    try { if (fd !== undefined) fs.closeSync(fd); } catch { /* close best effort */ }
    try { fs.unlinkSync(ownerFile); } catch { /* absent */ }
    try { fs.rmdirSync(file); } catch { /* replaced or not empty */ }
    throw e;
  }
  fs.closeSync(fd);

  let released = false;
  return () => {
    if (released) return;
    released = true;
    // An owner-specific path cannot delete a replacement lock's metadata.
    try { fs.unlinkSync(ownerFile); } catch { /* already removed or replaced */ }
    try { fs.rmdirSync(file); } catch { /* another owner now holds the directory */ }
  };
}

/** Files/directories included in a deployment archive (Go is the only runtime). */
export function packageInclude() {
  return ['Dockerfile', '.dockerignore', 'docker-compose.yml', 'go', 'public',
    'assets/fonts/PingFangSC-Medium.ttf', 'assets/fonts/PingFangSC-Semibold.ttf',
    'assets/fonts/NotoSansSC-Medium.ttf',
    'assets/fonts/NotoSansKR-Regular.ttf', 'assets/fonts/NotoSansArabic-Regular.ttf',
    'assets/fonts/NotoSansThai-Regular.ttf', 'assets/fonts/NotoSansDevanagari-Regular.ttf',
    'assets/fonts/NotoSansKannada-Regular.ttf', 'assets/fonts/NotoEmoji-Regular.ttf'];
}

/**
 * Collect exactly the files a deploy archive will contain. Every entry is
 * checked with lstat before it can be read, so links and reparse points never
 * cause the archive to follow a path outside the repository.
 */
export function collectPackageFiles(repo, include) {
  const files = Object.create(null);
  let size = 0;
  const repoPath = path.resolve(repo);
  const realRepo = fs.realpathSync.native(repoPath);
  const samePath = (left, right) => {
    const a = path.resolve(left);
    const b = path.resolve(right);
    return process.platform === 'win32' ? a.toLowerCase() === b.toLowerCase() : a === b;
  };
  const inside = (root, candidate) => {
    const relative = path.relative(root, candidate);
    return relative === '' || (relative !== '..' && !relative.startsWith(`..${path.sep}`) && !path.isAbsolute(relative));
  };
  const reject = (candidate, reason) => {
    throw new Error(`拒绝部署包路径（${reason}）：${candidate}`);
  };
  const checkedEntry = (candidate) => {
    let stat;
    try {
      stat = fs.lstatSync(candidate);
    } catch (error) {
      if (error?.code === 'ENOENT') return null;
      throw error;
    }
    if (stat.isSymbolicLink()) reject(candidate, 'symbolic link');
    const real = fs.realpathSync.native(candidate);
    if (!inside(realRepo, real)) reject(candidate, 'outside repository root');
    // A junction/reparse point may report as a directory on Windows. A
    // realpath different from the corresponding repository path identifies it.
    const relative = path.relative(repoPath, candidate);
    const expected = path.resolve(realRepo, relative);
    if (!samePath(real, expected)) reject(candidate, 'junction or reparse point');
    if (!stat.isFile() && !stat.isDirectory()) reject(candidate, 'non-regular file');
    return stat;
  };
  const read = (file, stat) => {
    size += stat.size;
    if (stat.size > MAX_PACKAGE_FILE_BYTES || size > MAX_PACKAGE_BYTES) {
      throw new Error('部署包超出文件或总大小上限');
    }
    const data = fs.readFileSync(file);
    if (data.length !== stat.size) throw new Error('部署包文件在读取期间变化');
    files[path.relative(repoPath, file).split(path.sep).join('/')] = new Uint8Array(data);
  };
  const walk = (dir) => {
    for (const entry of fs.readdirSync(dir)) {
      const child = path.join(dir, entry);
      const stat = checkedEntry(child);
      if (!stat) throw new Error('部署包目录在读取期间变化');
      if (stat.isDirectory()) walk(child);
      else read(child, stat);
    }
  };
  for (const item of Array.isArray(include) ? include : []) {
    const relativeItem = String(item);
    const full = path.resolve(repoPath, relativeItem);
    if (!inside(repoPath, full)) reject(full, 'outside repository root');
    const stat = checkedEntry(full);
    if (!stat) continue;
    if (stat.isDirectory()) walk(full);
    else read(full, stat);
  }
  return files;
}

function isRuntimeFile(filename) {
  if (filename.startsWith('go/')) {
    return filename.endsWith('.go') || ['go/go.mod', 'go/go.sum', 'go/cmd/xpostd/artifact-build.txt',
      'go/internal/card/emoji.bin', 'go/internal/card/emoji-OFL.txt'].includes(filename);
  }
  if (filename.startsWith('public/')) return /\.(?:html|css|js|mjs|svg|png|jpe?g|webp|ico|woff2)$/.test(filename);
  return true;
}

/** Read immutable tracked files rather than the working tree or its EOL settings. */
export function collectCommittedPackage(repo, commit, include = packageInclude()) {
  if (!/^[0-9a-f]{40}$/.test(commit)) throw new Error('部署提交必须是完整的 Git SHA');
  const git = (args, options = {}) => execFileSync('git', ['-C', repo, ...args], {
    timeout: 15_000, ...options, env: { ...process.env, GIT_NO_REPLACE_OBJECTS: '1' },
    stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true,
  });
  const listing = git(['ls-tree', '-rz', '--long', commit, '--', ...include], { encoding: 'utf8', maxBuffer: 1 << 20 });
  const records = [];
  let total = 0;
  for (const row of listing.split('\0').filter(Boolean)) {
    const match = /^(100(?:644|755)) blob ([0-9a-f]{40}) +([0-9]+)\t([^\r\n]+)$/.exec(row);
    if (!match) throw new Error('部署提交包含非普通文件');
    const [, , oid, size, filename] = match;
    if (!isRuntimeFile(filename)) continue;
    const length = Number(size);
    total += length;
    if (length > MAX_PACKAGE_FILE_BYTES || total > MAX_PACKAGE_BYTES) throw new Error('部署包超出文件或总大小上限');
    if (!/^[A-Za-z0-9_./-]+$/.test(filename) || filename.split('/').some(part => part === '..' || part === '.')) {
      throw new Error('部署包文件名不符合构建规则');
    }
    records.push({ oid, length, filename });
  }
  for (const target of include) {
    if (!records.some(record => record.filename === target || record.filename.startsWith(`${target}/`))) {
      throw new Error(`部署提交缺少 ${target}`);
    }
  }
  const input = records.map(({ oid }) => `${oid}\n`).join('');
  const packed = git(['cat-file', '--batch'], { input, maxBuffer: MAX_PACKAGE_BYTES + (1 << 20) });
  const files = Object.create(null);
  let offset = 0;
  for (const { oid, length, filename } of records) {
    const headerEnd = packed.indexOf(0x0a, offset);
    const start = headerEnd + 1;
    if (headerEnd < offset || packed.toString('ascii', offset, headerEnd) !== `${oid} blob ${length}` || packed[start + length] !== 0x0a) {
      throw new Error('读取 Git 部署内容失败');
    }
    offset = start + length + 1;
    files[filename] = packed.subarray(start, offset - 1);
  }
  if (offset !== packed.length) throw new Error('Git 部署内容有未预期数据');
  return files;
}

/** Bound the body before buffering it, including chunked or decompressed bodies. */
export async function readResponseBytes(response, limit) {
  if (!response.body) return Buffer.alloc(0);
  if (Number(response.headers.get('content-length')) > limit) {
    await response.body.cancel();
    throw new Error('响应超过大小上限');
  }
  const reader = response.body.getReader();
  const chunks = [];
  let size = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return chunks.length === 1 ? chunks[0] : Buffer.concat(chunks, size);
      size += value.byteLength;
      if (size > limit) {
        await reader.cancel();
        throw new Error('响应超过大小上限');
      }
      chunks.push(Buffer.from(value.buffer, value.byteOffset, value.byteLength));
    }
  } finally {
    reader.releaseLock();
  }
}

/** Validate the API endpoint before a bearer token is sent. */
export function validateCloadyApi(value, { allowlist = [] } = {}) {
  const raw = String(value ?? '').trim();
  let endpoint;
  try {
    endpoint = new URL(raw);
  } catch {
    throw new Error('CLOADY_API must be a valid HTTPS URL');
  }
  if (endpoint.protocol !== 'https:' || endpoint.username || endpoint.password || endpoint.search || endpoint.hash) {
    throw new Error('CLOADY_API must use HTTPS and contain no userinfo, query, or fragment');
  }
  const entries = Array.isArray(allowlist)
    ? allowlist
    : String(allowlist ?? '').split(',').map((entry) => entry.trim()).filter(Boolean);
  const allowedOrigins = new Set(['https://cloady.com']);
  for (const entry of entries) {
    let allowed;
    try {
      allowed = new URL(String(entry).trim());
    } catch {
      throw new Error('CLOADY_API_ALLOWLIST entries must be valid HTTPS origins');
    }
    if (allowed.protocol !== 'https:' || allowed.username || allowed.password || allowed.pathname !== '/' || allowed.search || allowed.hash) {
      throw new Error('CLOADY_API_ALLOWLIST entries must be HTTPS origins without userinfo, query, or fragment');
    }
    allowedOrigins.add(allowed.origin);
  }
  if (!allowedOrigins.has(endpoint.origin)) {
    throw new Error('CLOADY_API origin is not in the secure allowlist');
  }
  return endpoint.toString().replace(/\/$/, '');
}

/**
 * Stable content fingerprint for packaged files. Sorted paths and explicit
 * lengths make the result independent of filesystem enumeration order, while
 * any packaged source, public asset or font change changes the digest.
 */
export function hashPackageFiles(files) {
  const hash = crypto.createHash('sha256');
  for (const name of Object.keys(files).sort()) {
    const data = files[name];
    const bytes = data instanceof Uint8Array ? data : Buffer.from(data);
    hash.update(name);
    hash.update('\0');
    hash.update(String(bytes.byteLength));
    hash.update('\0');
    hash.update(bytes);
    hash.update('\0');
  }
  return hash.digest('hex');
}

export function goBuildId(files, override = process.env.BUILD_ID) {
  const fixed = override === undefined || override === null ? '' : String(override).trim();
  if (fixed) {
    if (fixed.length > 64 || !/^[A-Za-z\d._-]+$/.test(fixed)) {
      throw new Error('BUILD_ID must be 1-64 ASCII letters, digits, dot, underscore or hyphen');
    }
    return fixed;
  }
  return `go-${hashPackageFiles(files).slice(0, 12)}`;
}

/** Entries under the top-level `## Unreleased` heading, one per line. */
export function changelogUnreleased(markdown) {
  const lines = String(markdown ?? '').replace(/\r\n?/g, '\n').split('\n');
  let start = -1;
  for (let i = 0; i < lines.length; i++) {
    if (/^##\s+unreleased\s*$/i.test(lines[i].trim())) {
      start = i + 1;
      break;
    }
  }
  if (start === -1) return '';
  const entries = [];
  let fenced = false;
  for (let i = start; i < lines.length; i++) {
    const trimmed = lines[i].trim();
    if (!fenced && /^##\s+/.test(trimmed)) break;
    if (/^```/.test(trimmed)) {
      fenced = !fenced;
      continue;
    }
    if (fenced) continue;
    if (/^[-*]\s+\S/.test(trimmed)) entries.push(trimmed);
  }
  return entries.join('\n');
}

const TRUNCATED_NOTICE = '…（更新说明过长，已按完整条目截断；完整内容见 CHANGELOG.md）';

/**
 * Keep whole entries up to maxRunes. When the text does not fit, cut on a
 * line boundary and append a short notice instead of splitting an entry.
 */
export function clipReleaseNotes(text, maxRunes = 3500) {
  const value = String(text ?? '').trim();
  if (!value) return '';
  const limit = Math.max(0, Math.floor(Number(maxRunes) || 0));
  const runes = [...value];
  if (runes.length <= limit) return value;
  const notice = `\n${TRUNCATED_NOTICE}`;
  const noticeRunes = [...notice].length;
  const budget = limit - noticeRunes;
  if (budget <= 0) return [...TRUNCATED_NOTICE].slice(0, limit).join('');
  const lines = value.split('\n').map((line) => line.trim()).filter(Boolean);
  const kept = [];
  let used = 0;
  for (const line of lines) {
    const length = [...line].length;
    const separator = kept.length ? 1 : 0;
    if (used + separator + length > budget) break;
    kept.push(line);
    used += separator + length;
  }
  if (!kept.length) return [...TRUNCATED_NOTICE].slice(0, limit).join('');
  return kept.join('\n') + notice;
}

// ---- Provider store persistence across Cloady --replace ----

export const DEFAULT_PROVIDER_STORE_PATH = '/data/providers.json';
export const PROVIDER_VOLUME_MOUNT = '/data';
// Match the limits and envelope in go/internal/provider/store.go.
const MAX_PROVIDER_DOCUMENT_BYTES = 64 * 1024;
export const MAX_PROVIDER_BACKUP_BYTES = MAX_PROVIDER_DOCUMENT_BYTES * 3;

function providerBase64(value, allowUnpadded = false) {
  if (typeof value !== 'string' || !/^[A-Za-z0-9+/]+={0,2}$/.test(value)) throw new Error('invalid base64');
  const bytes = Buffer.from(value, 'base64');
  const canonical = bytes.toString('base64');
  if (value !== canonical && !(allowUnpadded && value === canonical.replace(/=+$/, ''))) throw new Error('invalid base64');
  return bytes;
}

export function providerBackupKey(value) {
  let key;
  try {
    key = providerBase64(value?.trim(), true);
    if (key.length === 32) return key;
  } catch { /* Report a fixed diagnostic without the supplied key. */ }
  key?.fill(0);
  throw new Error('PROVIDER_CONFIG_KEY 必须是 32 字节的 Base64 密钥');
}

function inspectProviderBackup(bytes, key) {
  let plaintext;
  try {
    if (bytes.length > MAX_PROVIDER_BACKUP_BYTES) throw new Error();
    const envelope = JSON.parse(bytes.toString('utf8'));
    if (Object.keys(envelope).length !== 4 || envelope.format !== 'xpost-provider-store' || envelope.version !== 1) throw new Error();
    const nonce = providerBase64(envelope.nonce);
    const ciphertext = providerBase64(envelope.ciphertext);
    if (nonce.length !== 12 || ciphertext.length <= 16 || ciphertext.length - 16 > MAX_PROVIDER_DOCUMENT_BYTES) throw new Error();
    const cipher = crypto.createDecipheriv('aes-256-gcm', key, nonce);
    cipher.setAAD(Buffer.from('xpost-provider-store\0v1\0schema=1'));
    cipher.setAuthTag(ciphertext.subarray(-16));
    plaintext = cipher.update(ciphertext.subarray(0, -16));
    cipher.final();
    const document = JSON.parse(plaintext.toString('utf8'));
    if (Object.keys(document).length !== 4 || document.schemaVersion !== 1
      || !Number.isSafeInteger(document.revision) || document.revision < 1
      || !Array.isArray(document.providers) || !Array.isArray(document.groups)) throw new Error();
    return { revision: document.revision, providerCount: document.providers.length };
  } catch {
    throw new Error('Provider 加密备份无法用配置密钥读取');
  } finally {
    plaintext?.fill(0);
  }
}

/** Authenticate both objects before restore; explicit recovery may promote a valid .bak. */
export function verifyProviderBackupContents(entries, encodedKey, { recover = false } = {}) {
  if (!entries.length) return [];
  const key = providerBackupKey(encodedKey);
  try {
    const checked = new Map();
    for (const { role, bytes } of entries) {
      if (!['primary', 'backup'].includes(role) || checked.has(role)) throw new Error('Provider 加密备份角色无效');
      let summary;
      try {
        summary = inspectProviderBackup(bytes, key);
      } catch (error) {
        if (!recover || role !== 'primary') throw error;
      }
      checked.set(role, summary && { role, bytes, byteLength: bytes.length, sha256: sha256Hex(bytes), ...summary });
    }
    const primary = checked.get('primary');
    const backup = checked.get('backup');
    if (!primary) {
      if (recover && backup) return [{ ...backup, role: 'primary', recovered: true }];
      throw new Error('恢复需要可读取的 Provider 主配置备份');
    }
    if (backup && backup.revision > primary.revision) throw new Error('Provider 备份修订版本晚于主文件');
    return backup ? [primary, backup] : [primary];
  } finally {
    key.fill(0);
  }
}

/** Normalize an absolute container path without letting ".." escape root. */
export function normalizeContainerPath(value) {
  const raw = String(value ?? '').trim();
  if (!raw.startsWith('/')) return '';
  const parts = [];
  for (const segment of raw.split('/')) {
    if (!segment || segment === '.') continue;
    if (segment === '..') {
      if (parts.length) parts.pop();
      continue;
    }
    parts.push(segment);
  }
  return `/${parts.join('/')}`;
}

/**
 * Existing app variable wins, then process env, then /data/providers.json.
 * An explicitly invalid relative path is returned unchanged so deployment can
 * fail closed instead of silently writing outside the persistent volume.
 */
export function resolveProviderStorePath(values = {}, env = {}) {
  const existing = String(values?.PROVIDER_STORE_PATH ?? '').trim();
  const local = String(env?.PROVIDER_STORE_PATH ?? '').trim();
  const chosen = existing || local;
  if (!chosen) return DEFAULT_PROVIDER_STORE_PATH;
  return normalizeContainerPath(chosen) || chosen;
}

export function providerStoreWithinMount(storePath, mountPath = PROVIDER_VOLUME_MOUNT) {
  const file = normalizeContainerPath(storePath);
  const mount = normalizeContainerPath(mountPath);
  if (!file || !mount || file === mount) return false;
  if (mount === '/') return true;
  return file.startsWith(`${mount}/`);
}

/** Relative object key inside a volume/service bucket, or null if outside the mount. */
export function providerVolumeObjectKey(mountPath, storePath) {
  const mount = normalizeContainerPath(mountPath);
  const file = normalizeContainerPath(storePath);
  if (!mount || !file || file === mount) return null;
  if (mount === '/') return file.slice(1);
  const prefix = `${mount}/`;
  return file.startsWith(prefix) ? file.slice(prefix.length) : null;
}

export function providerBackupEntries(volume, storePath) {
  const normalized = normalizeContainerPath(storePath);
  const filename = path.posix.basename(normalized);
  if (!filename || filename === '/') return [];
  const primary = providerVolumeObjectKey(volume?.mountPath, normalized);
  if (!primary) return [];
  const entries = [{ role: 'primary', filename, objectKey: primary }];
  const backup = providerVolumeObjectKey(volume?.mountPath, `${normalized}.bak`);
  if (backup) entries.push({ role: 'backup', filename: `${filename}.bak`, objectKey: backup });
  return entries;
}

/** Pick the most specific volume holding storePath; persistent volume beats service FS. */
export function findProviderVolume(volumes, storePath, { requirePersistent = false } = {}) {
  const matches = [];
  for (const volume of Array.isArray(volumes) ? volumes : []) {
    if (!volume) continue;
    if (requirePersistent && volume.kind !== 'volume') continue;
    const objectKey = providerVolumeObjectKey(volume.mountPath, storePath);
    if (!objectKey) continue;
    matches.push({ ...volume, objectKey });
  }
  matches.sort((a, b) => {
    const kindA = a.kind === 'volume' ? 0 : 1;
    const kindB = b.kind === 'volume' ? 0 : 1;
    if (kindA !== kindB) return kindA - kindB;
    const lengthDiff = String(b.mountPath ?? '').length - String(a.mountPath ?? '').length;
    if (lengthDiff) return lengthDiff;
    return String(a.name ?? '').localeCompare(String(b.name ?? ''));
  });
  return matches[0] ?? null;
}

export function sha256Hex(data) {
  return crypto.createHash('sha256').update(data).digest('hex');
}

function rfc3986Encode(value) {
  return encodeURIComponent(String(value)).replace(/[!'()*]/g, (ch) => `%${ch.charCodeAt(0).toString(16).toUpperCase()}`);
}

function hmacSha256(key, value) {
  return crypto.createHmac('sha256', key).update(value).digest();
}

/** Build a path-style S3 request signed with AWS Signature Version 4. */
export function signS3Request({ s3, method = 'GET', key = '', query = {}, body = Buffer.alloc(0), now = new Date() } = {}) {
  if (!s3 || !s3.endpoint || !s3.bucket || !s3.accessKeyId || !s3.secretAccessKey) {
    throw new Error('invalid Cloady S3 credentials');
  }
  if (s3.forcePathStyle === false) throw new Error('only path-style S3 endpoints are supported');
  const endpoint = new URL(s3.endpoint);
  if (endpoint.protocol !== 'https:' || endpoint.username || endpoint.password || endpoint.search || endpoint.hash) {
    throw new Error('invalid S3 endpoint: HTTPS without userinfo, query, or fragment is required');
  }
  const basePath = endpoint.pathname.replace(/\/+$/, '');
  const bucket = rfc3986Encode(s3.bucket);
  const objectKey = String(key ?? '').split('/').filter(Boolean).map(rfc3986Encode).join('/');
  const canonicalURI = `${basePath}/${bucket}${objectKey ? `/${objectKey}` : ''}`;
  const queryPairs = Object.entries(query ?? {})
    .filter(([, value]) => value !== undefined && value !== null)
    .map(([name, value]) => [rfc3986Encode(name), rfc3986Encode(value)])
    .sort(([nameA, valueA], [nameB, valueB]) => (
      nameA === nameB ? (valueA < valueB ? -1 : valueA > valueB ? 1 : 0) : (nameA < nameB ? -1 : 1)
    ));
  const canonicalQuery = queryPairs.map(([name, value]) => `${name}=${value}`).join('&');
  const payload = Buffer.isBuffer(body) ? body : Buffer.from(body ?? '');
  const payloadHash = sha256Hex(payload);
  const amzDate = now.toISOString().replace(/[-:]/g, '').replace(/\.\d{3}Z$/, 'Z');
  const shortDate = amzDate.slice(0, 8);
  const region = s3.region || 'auto';
  const signedHeaderMap = {
    host: endpoint.host,
    'x-amz-content-sha256': payloadHash,
    'x-amz-date': amzDate,
  };
  const signedHeaderNames = Object.keys(signedHeaderMap).sort();
  const canonicalHeaders = signedHeaderNames.map((name) => `${name}:${signedHeaderMap[name]}\n`).join('');
  const signedHeaders = signedHeaderNames.join(';');
  const canonicalRequest = [
    method.toUpperCase(), canonicalURI, canonicalQuery, canonicalHeaders, signedHeaders, payloadHash,
  ].join('\n');
  const scope = `${shortDate}/${region}/s3/aws4_request`;
  const stringToSign = [
    'AWS4-HMAC-SHA256', amzDate, scope, sha256Hex(canonicalRequest),
  ].join('\n');
  const kDate = hmacSha256(`AWS4${s3.secretAccessKey}`, shortDate);
  const kRegion = hmacSha256(kDate, region);
  const kService = hmacSha256(kRegion, 's3');
  const kSigning = hmacSha256(kService, 'aws4_request');
  const signature = crypto.createHmac('sha256', kSigning).update(stringToSign).digest('hex');
  const authorization = `AWS4-HMAC-SHA256 Credential=${s3.accessKeyId}/${scope}, SignedHeaders=${signedHeaders}, Signature=${signature}`;
  return {
    url: `${endpoint.origin}${canonicalURI}${canonicalQuery ? `?${canonicalQuery}` : ''}`,
    headers: {
      authorization,
      'x-amz-content-sha256': payloadHash,
      'x-amz-date': amzDate,
    },
  };
}

export function createS3VolumeClient(s3, { fetchImpl = globalThis.fetch, now = () => new Date() } = {}) {
  if (typeof fetchImpl !== 'function') throw new Error('S3 fetch implementation is required');
  const request = async (method, key, { query = {}, body = Buffer.alloc(0) } = {}) => {
    const signed = signS3Request({ s3, method, key, query, body, now: now() });
    try {
      return await fetchImpl(signed.url, {
        method,
        redirect: 'error',
        signal: AbortSignal.timeout(30_000),
        headers: signed.headers,
        body: method === 'GET' || method === 'HEAD' ? undefined : body,
      });
    } catch {
      throw new Error(`S3 ${method} 请求未完成`);
    }
  };
  return {
    bucket: s3?.bucket,
    async getObject(key) {
      const response = await request('GET', key);
      if (!response.ok) {
        if (response.body) await response.body.cancel();
        if (response.status === 404) return null;
        throw new Error(`S3 GET -> HTTP ${response.status}`);
      }
      return readResponseBytes(response, MAX_PROVIDER_BACKUP_BYTES);
    },
    async putObject(key, bytes) {
      const body = Buffer.isBuffer(bytes) ? bytes : Buffer.from(bytes);
      if (body.length > MAX_PROVIDER_BACKUP_BYTES) throw new Error('S3 对象超过大小上限');
      const response = await request('PUT', key, { body });
      if (response.body) await response.body.cancel();
      if (!response.ok) throw new Error(`S3 PUT -> HTTP ${response.status}`);
    },
  };
}

/** Read encrypted provider store files (+ .bak) from the matching app volume. */
export async function readProviderBackup({
  volumes, storePath, getVolumeKeys, fetchImpl, now, requirePersistent = false,
}) {
  const volume = findProviderVolume(volumes, storePath, { requirePersistent });
  if (!volume) return { volume: null, entries: [] };
  const keys = await getVolumeKeys(volume);
  const client = createS3VolumeClient(keys?.s3, { fetchImpl, now });
  const entries = [];
  for (const item of providerBackupEntries(volume, storePath)) {
    const bytes = await client.getObject(item.objectKey);
    if (bytes === null) continue;
    entries.push({
      role: item.role,
      filename: item.filename,
      sourceKey: item.objectKey,
      bytes,
      byteLength: bytes.length,
      sha256: sha256Hex(bytes),
    });
  }
  return { volume, entries };
}

/** Upload backup entries into a newly created persistent volume and read them back. */
export async function restoreProviderBackup({
  volumes, storePath, entries, getVolumeKeys, fetchImpl, now, requirePersistent = true,
}) {
  const volume = findProviderVolume(volumes, storePath, { requirePersistent });
  if (!volume) {
    throw new Error(`未找到 Provider 路径所在的${requirePersistent ? '持久卷' : '卷'}`);
  }
  if (!Array.isArray(entries) || entries.length === 0) return { volume, written: [] };
  const keys = await getVolumeKeys(volume);
  const client = createS3VolumeClient(keys?.s3, { fetchImpl, now });
  const targets = new Map(providerBackupEntries(volume, storePath).map((item) => [item.role, item]));
  const written = [];
  for (const entry of entries) {
    const target = targets.get(entry.role);
    if (!target) throw new Error('卷挂载不支持恢复此 Provider 对象');
    const bytes = Buffer.isBuffer(entry.bytes) ? entry.bytes : Buffer.from(entry.bytes);
    const digest = sha256Hex(bytes);
    const previous = await client.getObject(target.objectKey);
    if (previous && sha256Hex(previous) !== digest) throw new Error('目标卷已有不同的 Provider 配置，未覆盖');
    if (!previous) {
      try {
        await client.putObject(target.objectKey, bytes);
      } catch (error) {
        const observed = await client.getObject(target.objectKey);
        if (!observed || sha256Hex(observed) !== digest) throw error;
        written.push({ role: entry.role, objectKey: target.objectKey, byteLength: bytes.length, sha256: digest });
        continue;
      }
      const check = await client.getObject(target.objectKey);
      if (!check || sha256Hex(check) !== digest) throw new Error('恢复后摘要校验失败');
    }
    written.push({ role: entry.role, objectKey: target.objectKey, byteLength: bytes.length, sha256: digest });
  }
  return { volume, written };
}

/** Health-gate check: object exists, is readable, and matches the backed-up digest. */
export async function verifyProviderBackup({
  volumes, storePath, expected = [], getVolumeKeys, fetchImpl, now, requirePersistent = true,
}) {
  const volume = findProviderVolume(volumes, storePath, { requirePersistent });
  if (!volume) {
    throw new Error(`未找到 Provider 路径所在的${requirePersistent ? '持久卷' : '卷'}`);
  }
  if (!Array.isArray(expected) || expected.length === 0) return { volume, verified: [] };
  const keys = await getVolumeKeys(volume);
  const client = createS3VolumeClient(keys?.s3, { fetchImpl, now });
  const targets = new Map(providerBackupEntries(volume, storePath).map((item) => [item.role, item]));
  const verified = [];
  for (const entry of expected) {
    const target = targets.get(entry.role);
    if (!target) throw new Error('卷挂载不支持校验此 Provider 对象');
    const bytes = await client.getObject(target.objectKey);
    if (bytes === null) throw new Error('持久卷缺少预期 Provider 文件');
    const digest = sha256Hex(bytes);
    if (digest !== entry.sha256) throw new Error('持久卷 Provider 文件摘要不匹配');
    verified.push({ role: entry.role, objectKey: target.objectKey, byteLength: bytes.length, sha256: digest });
  }
  return { volume, verified };
}

/**
 * Require at least one old provider file unless a first migration explicitly
 * allows an empty volume. This prevents deleting an app when a backup lookup
 * unexpectedly finds nothing.
 */
export function requireProviderBackupFiles(entries, { allowEmpty = false } = {}) {
  if (Array.isArray(entries) && entries.length > 0) return entries;
  if (allowEmpty) return [];
  throw new Error('旧卷没有找到 provider 配置文件；已中止以避免丢失配置（确认首次部署可设置 CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP=1）');
}

/** Existing app path vs the path for the recreated app. */
export function resolveProviderMigrationPaths(values = {}, env = {}) {
  return {
    priorStorePath: resolveProviderStorePath(values),
    storePath: resolveProviderStorePath(values, env),
  };
}

/**
 * Pure dry-run/plan model: backup must use the old app's effective path while
 * the new app/restore target uses the newly resolved path.
 */
export function planProviderMigration({
  values = {}, env = {}, existing = false, volumes = [], composeIncluded = true, inPlace = false,
} = {}) {
  const { priorStorePath, storePath } = resolveProviderMigrationPaths(values, env);
  const backupStorePath = existing && !inPlace ? priorStorePath : storePath;
  const backupVolume = existing ? findProviderVolume(volumes, backupStorePath) : null;
  const backupEntries = backupVolume && !inPlace ? providerBackupEntries(backupVolume, backupStorePath) : [];
  const persistent = providerStoreWithinMount(storePath, PROVIDER_VOLUME_MOUNT);
  return {
    priorStorePath,
    storePath,
    backupStorePath,
    backupVolume,
    backupEntries,
    persistent,
    composeIncluded: Boolean(composeIncluded),
    ok: persistent && Boolean(composeIncluded) && (!existing || Boolean(backupVolume)),
  };
}

/** Decide whether an existing app can be updated without replacing its resources. */
export function planDeployAction({ existing = null, replace = false } = {}) {
  if (!existing) return { action: 'create', inPlace: false, retainProviderVolume: false, triggerDeploy: false };
  const sourceType = String(existing.source?.type ?? '').toLowerCase();
  if (sourceType === 'git' && !replace) {
    return { action: 'git-redeploy', inPlace: true, retainProviderVolume: true, triggerDeploy: false };
  }
  if (sourceType === 'upload') {
    return { action: 'update-in-place', inPlace: true, retainProviderVolume: true, triggerDeploy: false };
  }
  if (!replace) return { action: 'reject-existing', inPlace: false, retainProviderVolume: true, triggerDeploy: false };
  return { action: 'recreate', inPlace: false, retainProviderVolume: false, triggerDeploy: false };
}

function deployObject(value) {
  if (!value || typeof value !== 'object' || !value.id) return null;
  if (value.status !== undefined || value.state !== undefined
    || value.createdAt !== undefined || value.updatedAt !== undefined
    || value.startedAt !== undefined || value.finishedAt !== undefined) return value;
  return null;
}

function deployFromPayload(payload) {
  if (!payload || typeof payload !== 'object') return null;
  const nested = deployObject(payload.deploy)
    ?? deployObject(payload.deployment)
    ?? deployObject(payload.data?.deploy)
    ?? deployObject(payload.data?.deployment);
  if (nested) return nested;
  // PATCH commonly returns the app itself ({ id, status, source }); that id
  // identifies the app, not the deployment that PATCH started.
  if (payload.source) return null;
  const direct = deployObject(payload);
  if (direct) return direct;
  const id = payload.deployId ?? payload.deploy_id;
  if (!id) return null;
  return {
    id: String(id),
    status: payload.status ?? payload.state ?? '',
  };
}

function deploySnapshotKey(deploy) {
  if (!deploy) return '';
  return [
    deploy.id,
    deploy.createdAt,
    deploy.updatedAt,
    deploy.startedAt,
    deploy.finishedAt,
    deploy.source?.uploadId,
    deploy.source?.upload_id,
  ].map((value) => String(value ?? '')).join('|');
}

/**
 * Identify the deployment caused by an upload-app PATCH. PATCH may return a
 * deployment object, or only update the active deployment asynchronously. A
 * pre-existing active deployment is never accepted unless its id or update
 * marker changed after the PATCH snapshot.
 */
export function identifyPatchedDeploy({ before, after, patchResponse } = {}) {
  const fromPatch = deployFromPayload(patchResponse);
  if (fromPatch) return fromPatch;
  const current = deployFromPayload(after);
  if (!current || before === undefined) return null;
  const previous = deployFromPayload(before);
  if (!previous || String(previous.id ?? '') !== String(current.id ?? '')
    || deploySnapshotKey(previous) !== deploySnapshotKey(current)) return current;
  return null;
}

/**
 * Select the deployment a caller must wait for. A returned deploy object is
 * authoritative; otherwise a changed active frame identifies the PATCH deploy.
 */
export function selectDeployTarget({ requested, before, after, response, patchResponse } = {}) {
  const explicit = deployFromPayload(requested);
  if (explicit) return explicit;
  return identifyPatchedDeploy({
    before,
    after,
    patchResponse: response ?? patchResponse,
  });
}

/**
 * Generated variables can race the process started by an upload PATCH. The
 * current source deploy is needed only when the running build is not known to
 * be the target build and the source was changed in this deployment.
 */
export function needsCurrentSourceDeploy({ onlineBuild, targetBuild, currentSourceChanged = true } = {}) {
  if (!currentSourceChanged) return false;
  const online = String(onlineBuild ?? '').trim();
  const target = String(targetBuild ?? '').trim();
  return !target || online !== target;
}

const DEPLOY_SUCCESS_STATUSES = new Set(['live', 'deployed', 'succeeded', 'success', 'completed', 'complete']);
const DEPLOY_FAILURE_STATUSES = new Set(['failed', 'error', 'canceled', 'cancelled']);

/**
 * Classify one Cloady deploy frame. An app's running/live status is not enough:
 * the frame must belong to the requested deploy and have a terminal deploy status.
 */
export function classifyDeployFrame(frame, expectedId = '') {
  const deploy = frame && Object.prototype.hasOwnProperty.call(frame, 'deploy') ? frame.deploy : frame;
  if (!deploy || typeof deploy !== 'object') {
    return { terminal: false, ok: false, reason: 'missing', id: '', status: '' };
  }
  const id = String(deploy.id ?? '');
  const status = String(deploy.status ?? '').toLowerCase();
  if (expectedId && id !== expectedId) {
    return { terminal: false, ok: false, reason: 'different-deploy', id, status };
  }
  if (DEPLOY_SUCCESS_STATUSES.has(status)) {
    return { terminal: true, ok: true, reason: 'succeeded', id, status };
  }
  if (DEPLOY_FAILURE_STATUSES.has(status)) {
    return { terminal: true, ok: false, reason: 'failed', id, status };
  }
  return { terminal: false, ok: false, reason: 'pending', id, status };
}

/** A changelog baseline is not a rollback artifact: prove the actual prior platform source. */
export function verifyRollbackTarget({ existing, deploy, version, baseline }) {
  if (!existing) return null;
  const safeID = value => typeof value === 'string' && /^[A-Za-z0-9][A-Za-z0-9_-]{0,79}$/.test(value);
  const appID = [existing.id, existing.namespace, existing.slug].find(safeID);
  const { source } = existing;
  if (!safeID(appID) || !safeID(deploy?.id) || !classifyDeployFrame(deploy, deploy?.id).ok
    || !/^[A-Za-z0-9._-]{1,64}$/.test(version?.build ?? '') || !Number.isFinite(Date.parse(version?.startedAt))) {
    throw new Error('未能确认运行中、可回退的上一平台发布');
  }
  if (version.sourceCommit && !['git', 'dev', baseline].includes(version.sourceCommit)) {
    throw new Error('当前运行产物与已发布基线不一致');
  }
  let previousSource;
  if (source?.type === 'upload' && safeID(source.uploadId)) {
    const deployedUpload = deploy.source?.uploadId ?? deploy.uploadId;
    if (deployedUpload !== undefined && deployedUpload !== source.uploadId) throw new Error('上一平台发布的上传来源不一致');
    previousSource = { type: 'upload', uploadId: source.uploadId };
  } else if (source?.type === 'git' && deploy.sha === baseline && /^[a-f0-9]{40}$/.test(baseline)) {
    previousSource = { type: 'git', sha: baseline };
  } else {
    throw new Error('无法确认上一发布的上传 ID 或 Git SHA，未变更应用');
  }
  return { appID, deployID: deploy.id, source: previousSource,
    canRollback: deploy.canRollback === true, commit: baseline, previousBuild: version.build,
    artifactDigest: /^[a-f0-9]{64}$/.test(version.artifactDigest ?? '') ? version.artifactDigest : undefined };
}

/** Render the fields needed to diagnose a failed target-build verification. */
export function formatVersionFailure({ targetBuild, onlineBuild, deployId, deployStatus } = {}) {
  return `版本校验失败：目标 build=${targetBuild || 'unknown'}，线上 build=${onlineBuild || 'unavailable'}，deploy id=${deployId || 'unknown'} status=${deployStatus || 'unknown'}`;
}
