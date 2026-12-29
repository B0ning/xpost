import fs from 'node:fs';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import { createRequire } from 'node:module';
import { setTimeout as sleep } from 'node:timers/promises';

export const qrDecoderScript = createRequire(import.meta.url).resolve('jsqr');

export function browserExecutable() {
  if (process.env.SKIP_E2E === '1') {
    console.log('跳过浏览器测试：显式设置 SKIP_E2E=1');
    process.exit(0);
  }
  const candidates = [process.env.CHROME_PATH,
    'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
    'C:\\Program Files (x86)\\Google\\Chrome\\Application\\chrome.exe',
    'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
    '/usr/bin/google-chrome', '/usr/bin/chromium',
  ];
  const executable = candidates.find(candidate => candidate && fs.existsSync(candidate));
  if (!executable) throw new Error('未找到 Chrome/Edge；请配置 CHROME_PATH，或显式设置 SKIP_E2E=1');
  return executable;
}

export function tempWorkspace(repo, label) {
  const scratch = path.join(repo, '.local');
  fs.mkdirSync(scratch, { recursive: true });
  return fs.mkdtempSync(path.join(scratch, `${label}-`));
}

export function e2eBinary(repo, temp) {
  if (process.env.XPOST_E2E_BINARY) {
    const file = path.resolve(process.env.XPOST_E2E_BINARY);
    if (!fs.statSync(file).isFile()) throw new Error('XPOST_E2E_BINARY 不是普通文件');
    return file;
  }
  const binary = path.join(temp, process.platform === 'win32' ? 'xpostd.exe' : 'xpostd');
  const build = spawnSync('go', ['build', '-o', binary, './cmd/xpostd'], {
    cwd: path.join(repo, 'go'), stdio: 'inherit',
  });
  if (build.error || build.status !== 0) throw new Error('无法构建浏览器测试服务');
  return binary;
}

export function fontEnvironment(repo) {
  const file = name => path.join(repo, 'assets', 'fonts', name);
  return {
    FONT_FILE: file('PingFangSC-Medium.ttf'), FONT_FILE_SEMIBOLD: file('PingFangSC-Semibold.ttf'),
    FONT_FILE_EMOJI: file('NotoEmoji-Regular.ttf'),
    FONT_FILE_FALLBACKS: ['NotoSansSC-Medium.ttf', 'NotoSansKR-Regular.ttf', 'NotoSansArabic-Regular.ttf',
      'NotoSansThai-Regular.ttf', 'NotoSansDevanagari-Regular.ttf', 'NotoSansKannada-Regular.ttf',
      'NotoEmoji-Regular.ttf',
    ].map(file).join(','),
  };
}

export async function stopProcess(proc) {
  if (!proc || proc.exitCode !== null || proc.signalCode !== null || !proc.pid) return;
  const exited = new Promise(resolve => proc.once('exit', () => resolve(true)));
  proc.kill();
  if (await Promise.race([exited, sleep(1000, false, { ref: false })])) return;
  proc.kill('SIGKILL');
  if (!await Promise.race([exited, sleep(1000, false, { ref: false })])) throw new Error('测试服务未退出');
}

export async function startE2EServer({ repo, binary, build, env = {} }) {
  const proc = spawn(binary, [], {
    cwd: repo,
    env: { ...process.env, ...fontEnvironment(repo),
      PUBLIC_DIR: path.join(repo, 'public'), BUILD: build, PORT: '0', LISTEN_HOST: '127.0.0.1',
      LOG_LEVEL: 'info', LOG_FORMAT: 'json', TELEGRAM_BOT_TOKEN: '', TELEGRAM_PUBLIC_BASE: '', PUBLIC_ASSET_BASE: '',
      ADMIN_PASSWORD: '', PROVIDER_CONFIG_KEY: '', PROVIDER_STORE_PATH: '', ...env },
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let log = '';
  let partial = '';
  let base;
  let failure;
  proc.on('error', () => { failure = '无法启动测试服务'; });
  proc.stdout.setEncoding('utf8');
  proc.stderr.setEncoding('utf8');
  proc.stdout.on('data', chunk => {
    log = `${log}${chunk}`.slice(-20000);
    partial += chunk;
    for (let end; (end = partial.indexOf('\n')) >= 0;) {
      try {
        const event = JSON.parse(partial.slice(0, end));
        if (event.event === 'process.bind.finish' && event.outcome === 'listening' && /^127\.0\.0\.1:\d+$/.test(event.addr)) {
          base = `http://${event.addr}`;
        }
      } catch { /* not a structured listen event */ }
      partial = partial.slice(end + 1);
    }
  });
  proc.stderr.on('data', chunk => { log = `${log}${chunk}`.slice(-20000); });
  try {
    const deadline = Date.now() + 15000;
    while (Date.now() < deadline) {
      if (failure || proc.exitCode !== null || proc.signalCode !== null) break;
      if (base) {
        try {
          const response = await fetch(`${base}/api/version`, { signal: AbortSignal.timeout(1000) });
          if (response.ok && (await response.json()).build === build) {
            return { proc, base, logs: () => log, close: () => stopProcess(proc) };
          }
        } catch { /* start-up transient */ }
      }
      await sleep(50);
    }
    throw new Error(failure ?? '测试服务未就绪或 build 不符');
  } catch (error) {
    await stopProcess(proc);
    throw error;
  }
}
