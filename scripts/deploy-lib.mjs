// Helpers shared by the deploy script and its unit tests. Keep this module
// side-effect free: build/deploy behavior can then be verified without calling
// the Cloady or Telegram APIs.
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

/** Pending Telegram updates are dropped only when explicitly requested. */
export function dropPendingUpdatesEnabled(env = process.env) {
  const value = String(env.CLOADY_DROP_PENDING_UPDATES ?? '').trim().toLowerCase();
  return value === '1' || value === 'true';
}

/** Files/directories included in a deployment archive. */
export function packageInclude(goRuntime) {
  return goRuntime
    ? ['Dockerfile', 'go', 'public',
      'assets/fonts/PingFangSC-Medium.ttf', 'assets/fonts/PingFangSC-Semibold.ttf',
      'assets/fonts/NotoSansSC-Medium.ttf',
      'assets/fonts/NotoSansKR-Regular.ttf', 'assets/fonts/NotoSansArabic-Regular.ttf',
      'assets/fonts/NotoSansThai-Regular.ttf', 'assets/fonts/NotoSansDevanagari-Regular.ttf',
      'assets/fonts/NotoSansKannada-Regular.ttf', 'assets/fonts/NotoEmoji-Regular.ttf']
    : ['server.js', 'lib', 'public', 'assets', 'package.json', 'package-lock.json'];
}

/** Collect exactly the files a deploy archive will contain. */
export function collectPackageFiles(repo, include) {
  const files = {};
  for (const item of include) {
    const full = path.join(repo, item);
    if (!fs.existsSync(full)) continue;
    const stat = fs.statSync(full);
    if (stat.isFile()) {
      files[item] = new Uint8Array(fs.readFileSync(full));
      continue;
    }
    const walk = (dir, prefix = '') => {
      for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
        const child = path.join(dir, entry.name);
        if (entry.isDirectory()) walk(child, `${prefix}${entry.name}/`);
        else files[`${prefix}${entry.name}`] = new Uint8Array(fs.readFileSync(child));
      }
    };
    walk(full, item.endsWith('/') ? item : `${item}/`);
  }
  return files;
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
  if (fixed) return fixed;
  return `go-${hashPackageFiles(files).slice(0, 12)}`;
}
