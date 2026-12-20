// Unified local/CI verification gate for XPost.
// Default (full): gofmt, go test ./..., key race tests, Linux build, Node tests,
// browser E2E. --quick skips race/Linux build/browser E2E for fast loops.
// SKIP_E2E=1 skips both browser E2E suites and prints why.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const goDir = path.join(repo, 'go');
const quick = process.argv.includes('--quick');
const skipE2E = String(process.env.SKIP_E2E ?? '').trim() === '1';
const startedAt = Date.now();

console.log(`[verify] repo=${repo} mode=${quick ? 'quick' : 'full'}`);

function fail(message) {
  console.error(`[verify] ${message}`);
  process.exit(1);
}

function run(label, command, args, { cwd = repo, env = {} } = {}) {
  console.log(`\n[verify] ${label}: ${command} ${args.join(' ')}`);
  const started = Date.now();
  const result = spawnSync(command, args, {
    cwd,
    env: { ...process.env, ...env },
    stdio: 'inherit',
  });
  if (result.error) {
    fail(`${label} 无法启动：${result.error.message}`);
  }
  if (result.status !== 0) {
    fail(`${label} 失败（exit ${result.status ?? result.signal}）`);
  }
  console.log(`[verify] ${label} ok (${((Date.now() - started) / 1000).toFixed(1)}s)`);
}

function goSourceFiles(dir) {
  const files = [];
  const walk = (current) => {
    for (const entry of fs.readdirSync(current, { withFileTypes: true })) {
      const full = path.join(current, entry.name);
      if (entry.isDirectory()) walk(full);
      else if (entry.name.endsWith('.go')) files.push(path.relative(repo, full));
    }
  };
  walk(dir);
  return files.sort();
}

function gofmtCommand() {
  if (process.platform !== 'win32') return 'gofmt';
  const result = spawnSync('go', ['env', 'GOROOT'], { encoding: 'utf8' });
  if (result.status === 0) {
    const candidate = path.join(result.stdout.trim(), 'bin', 'gofmt.exe');
    if (fs.existsSync(candidate)) return candidate;
  }
  return 'gofmt';
}

function checkGofmt() {
  const files = goSourceFiles(goDir);
  if (files.length === 0) fail('未找到 Go 源文件');
  const gofmt = gofmtCommand();
  const dirty = [];
  for (const file of files) {
    // Compare normalized LF input/output so a Windows CRLF checkout is not
    // mistaken for unformatted source.
    const original = fs.readFileSync(path.join(repo, file), 'utf8').replace(/\r\n/g, '\n');
    const result = spawnSync(gofmt, [], {
      cwd: repo,
      input: original,
      encoding: 'utf8',
      maxBuffer: 16 * 1024 * 1024,
    });
    if (result.error) fail(`gofmt 无法启动：${result.error.message}`);
    if (result.status !== 0) fail(`gofmt ${file} 失败：${(result.stderr || result.stdout || '').trim()}`);
    if (result.stdout !== original) dirty.push(file);
  }
  if (dirty.length) fail(`以下 Go 文件未格式化：\n${dirty.join('\n')}`);
  console.log(`[verify] gofmt ok (${files.length} files)`);
}

checkGofmt();
run('go test ./...', 'go', ['test', './...'], { cwd: goDir });

if (!quick) {
  run('Go race tests', 'go', [
    'test', '-race', '-count=1',
    './internal/telegram', './internal/service', './internal/upstream', './internal/trace', './internal/translate',
  ], { cwd: goDir });
  run('Linux build', 'go', ['build', './...'], {
    cwd: goDir,
    env: { GOOS: 'linux', CGO_ENABLED: '0' },
  });
}

run('Node unit tests', process.execPath, [
  '--test', 'test/xpost.test.js', 'test/server-card.test.js', 'test/edge-cases.test.js',
]);

if (!quick) {
  if (skipE2E) {
    console.log('[verify] SKIP_E2E=1：跳过 Browser export E2E、Browser web-review E2E 与 Browser admin-providers E2E');
  } else {
    run('Browser export E2E', process.execPath, ['test/export.e2e.mjs']);
    const webReview = path.join(repo, 'test', 'web-review.e2e.mjs');
    if (fs.existsSync(webReview)) {
      run('Browser web-review E2E', process.execPath, ['test/web-review.e2e.mjs']);
    } else {
      console.log('[verify] 跳过 test/web-review.e2e.mjs（文件尚未合入，依赖 #11）');
    }
    const adminProviders = path.join(repo, 'test', 'admin-providers.e2e.mjs');
    if (fs.existsSync(adminProviders)) {
      run('Browser admin-providers E2E', process.execPath, ['test/admin-providers.e2e.mjs']);
    } else {
      console.log('[verify] 跳过 test/admin-providers.e2e.mjs（文件尚未合入，依赖 #27）');
    }
  }
}

console.log(`\n[verify] 全部检查通过（${((Date.now() - startedAt) / 1000).toFixed(1)}s）`);
