// AI Provider 管理页面 E2E：Go xpostd + 临时加密 ProviderStore + 本地 mock Provider。
// 覆盖未认证/404/限流、登录、Provider/分组 CRUD/排序/启停、只写密钥、单 Provider/
// 整链测试、模型拉取状态机（成功/空/401/429/5xx/畸形/超时/重试/搜索选择/手动输入/
// 未保存草稿直连拉取/测试、连接字段编辑失效、旧响应丢弃/429 Retry-After）、版本冲突、
// 退出失效、PC 1440 与手机 390 布局、无公开入口与密钥/上游正文泄漏检查。
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright-core';
import { getFreePort } from './mock-upstream.mjs';

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const shotDir = path.join(repo, 'test-results', 'admin-providers');
fs.mkdirSync(shotDir, { recursive: true });

if (process.env.SKIP_E2E === '1') {
  console.error('跳过 E2E：SKIP_E2E=1');
  process.exit(0);
}

const candidates = [
  process.env.CHROME_PATH,
  'C:\\Program Files\\Google\\Chrome\\Application\\chrome.exe',
  'C:\\Program Files (x86)\\Google\\Chrome\\Application\\chrome.exe',
  'C:\\Program Files (x86)\\Microsoft\\Edge\\Application\\msedge.exe',
  '/usr/bin/google-chrome',
  '/usr/bin/chromium',
].filter(Boolean);
const executablePath = candidates.find((candidate) => fs.existsSync(candidate));
if (!executablePath) {
  console.error('E2E 失败：未找到 Chrome/Edge，可用 CHROME_PATH 指定；本地确需跳过时显式设置 SKIP_E2E=1');
  process.exit(1);
}

const adminPassword = 'e2e-admin-pass-2026';
const seedKey = 'sk-e2e-legacy-seed-7f3a1b';
const providerKey = 'sk-e2e-provider-new-91c4d2';
const draftOverrideKey = 'sk-e2e-draft-override-31d7a9';
const storeKey = Buffer.alloc(32, 11).toString('base64');
const tempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'xpost-admin-e2e-'));
const serverBin = path.join(tempDir, process.platform === 'win32' ? 'xpostd.exe' : 'xpostd');
const fontFile = (name) => path.join(repo, 'assets', 'fonts', name);

let browser;
let providerMock;
let mainServer;
let disabledServer;
let unavailableServer;
let mainBase;
let disabledBase;
let unavailableBase;
const capturedRequests = [];
const capturedResponses = [];
const pageErrors = [];
const consoleLines = [];

function startProviderMock(expectedKey) {
  return new Promise((resolve, reject) => {
    const requests = [];
    const modelsSecret = 'upstream-models-secret-body';
    const defaultModels = ['gpt-4o-mini', 'deepseek-chat', 'ok-model', 'fail-model'];
    const modelPayload = (models) => JSON.stringify({ data: models.map((id) => ({ id })) });
    const server = http.createServer((req, res) => {
      let raw = '';
      req.on('data', (chunk) => {
        raw += chunk;
        if (raw.length > 65536) req.destroy();
      });
      req.on('end', () => {
        let payload = null;
        try {
          payload = JSON.parse(raw || '{}');
        } catch {
          payload = null;
        }
        const authorization = String(req.headers.authorization || '');
        const messages = Array.isArray(payload?.messages) ? payload.messages : [];
        const userText = messages.map((message) => String(message?.content || '')).join('\n');
        const slow = userText.includes('SLOW_TEST');
        const urlPath = String(req.url || '').split('?')[0];
        const isModels = req.method === 'GET' && urlPath.endsWith('/models');
        const record = {
          method: req.method,
          path: req.url,
          model: payload?.model ?? '',
          authorization,
          authorized: authorization === `Bearer ${expectedKey}`,
          hasAuthHeader: authorization.startsWith('Bearer '),
          slow,
          isModels,
        };
        requests.push(record);
        if (isModels) {
          const respond = (status, body, extraHeaders = {}) => {
            if (res.writableEnded || res.destroyed) return;
            res.writeHead(status, { 'content-type': 'application/json', ...extraHeaders });
            res.end(body);
          };
          const respondLater = (delay, fn) => {
            const timer = setTimeout(fn, delay);
            res.on('close', () => clearTimeout(timer));
          };
          if (urlPath === '/empty/models') {
            respond(200, modelPayload([]));
          } else if (urlPath === '/unauthorized/models') {
            respond(401, JSON.stringify({ error: 'upstream-models-secret-body', detail: modelsSecret }));
          } else if (urlPath === '/ratelimit/models') {
            respond(429, JSON.stringify({ error: 'rate_limited', detail: modelsSecret }), { 'retry-after': '7' });
          } else if (urlPath === '/error/models') {
            respond(500, JSON.stringify({ error: 'server_error', detail: modelsSecret }));
          } else if (urlPath === '/malformed/models') {
            respond(200, JSON.stringify({ data: 'not-an-array', detail: modelsSecret }));
          } else if (urlPath === '/timeout/models') {
            respondLater(5000, () => respond(200, modelPayload(defaultModels)));
          } else if (urlPath === '/slow/models') {
            respondLater(650, () => respond(200, modelPayload(['slow-model'])));
          } else {
            respond(200, modelPayload(defaultModels));
          }
          return;
        }
        if (req.method !== 'POST' || !String(req.url || '').endsWith('/chat/completions')) {
          res.writeHead(404, { 'content-type': 'application/json' });
          res.end('{"error":"not found"}');
          return;
        }
        const respond = () => {
          if (record.model === 'fail-model') {
            res.writeHead(401, { 'content-type': 'application/json' });
            res.end(JSON.stringify({ error: 'upstream-secret-body', detail: 'do-not-display' }));
            return;
          }
          res.writeHead(200, { 'content-type': 'application/json' });
          res.end(JSON.stringify({ choices: [{ message: { content: '模拟中文译文' } }] }));
        };
        if (slow) {
          setTimeout(respond, 650);
          return;
        }
        respond();
      });
    });
    server.on('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const port = server.address().port;
      resolve({ server, port, base: `http://127.0.0.1:${port}`, requests });
    });
  });
}

function stopProcess(proc) {
  return new Promise((resolve) => {
    if (!proc || proc.exitCode !== null) {
      resolve();
      return;
    }
    let done = false;
    const finish = () => {
      if (done) return;
      done = true;
      resolve();
    };
    proc.once('exit', finish);
    try {
      proc.kill();
    } catch {
      finish();
      return;
    }
    setTimeout(() => {
      if (!done) {
        try { proc.kill('SIGKILL'); } catch { /* ignore */ }
        finish();
      }
    }, 3000);
  });
}

function closeServer(server) {
  return new Promise((resolve) => {
    if (!server) {
      resolve();
      return;
    }
    server.close(() => resolve());
  });
}

async function waitForServer(base, getLogs) {
  for (let i = 0; i < 80; i += 1) {
    try {
      if ((await fetch(`${base}/api/health`)).ok) return;
    } catch { /* retry */ }
    await new Promise((resolve) => setTimeout(resolve, 200));
  }
  const logs = getLogs ? getLogs() : '';
  throw new Error(`Go 服务未启动${logs ? `\n${logs.slice(-2000)}` : ''}`);
}

async function startGoServer({ port, base, providerBase, disabled, storeUnavailable = false, name }) {
  const env = {
    ...process.env,
    PORT: String(port),
    BUILD: 'e2e-admin',
    PUBLIC_DIR: path.join(repo, 'public'),
    TELEGRAM_PUBLIC_BASE: base,
    PUBLIC_ASSET_BASE: base,
    ALLOW_PRIVATE_AI_BASE: '1',
    LOG_LEVEL: 'info',
    FONT_FILE: fontFile('PingFangSC-Medium.ttf'),
    FONT_FILE_SEMIBOLD: fontFile('PingFangSC-Semibold.ttf'),
    FONT_FILE_EMOJI: fontFile('NotoEmoji-Regular.ttf'),
  };
  env['ADMIN_PASSWORD'] = disabled ? '' : adminPassword;
  if (!disabled) {
    env.PROVIDER_STORE_PATH = path.join(tempDir, `providers-${name}.json`);
    env.PROVIDER_CONFIG_KEY = storeUnavailable ? '' : storeKey;
    env.TRANSLATE_BASE = `${providerBase}/v1`;
    env.TRANSLATE_KEY = seedKey;
    env.TRANSLATE_MODEL = 'legacy-model';
    env.TRANSLATE_TIMEOUT = '5000';
  } else {
    delete env.PROVIDER_STORE_PATH;
    delete env.PROVIDER_CONFIG_KEY;
    delete env.TRANSLATE_KEY;
    delete env.TRANSLATE_BASE;
  }
  const proc = spawn(serverBin, [], { cwd: repo, env, stdio: ['ignore', 'pipe', 'pipe'] });
  let logs = '';
  const collect = (chunk) => {
    logs = `${logs}${chunk.toString()}`.slice(-20000);
  };
  proc.stdout.on('data', collect);
  proc.stderr.on('data', collect);
  await waitForServer(base, () => logs);
  return {
    proc,
    logs: () => logs,
  };
}

async function waitContains(page, selector, text, timeout = 6000) {
  await page.waitForFunction(
    ({ selector, text }) => {
      const node = document.querySelector(selector);
      return Boolean(node && node.textContent.includes(text));
    },
    { selector, text },
    { timeout },
  );
}

async function selectProvider(page, name) {
  const button = page.locator('[data-testid="sidebar-tree"] [data-action="select-provider"]').filter({ hasText: name }).first();
  await button.click();
  await page.locator('[data-testid="provider-editor"]').waitFor({ state: 'visible' });
}

async function selectGroup(page, name) {
  const button = page.locator('[data-testid="sidebar-tree"] [data-action="select-group"]').filter({ hasText: name }).first();
  await button.click();
  await page.locator('[data-testid="group-editor"]').waitFor({ state: 'visible' });
}

async function saveProviderModelScenario(page, baseUrl, timeoutMs, expectedRevision) {
  await page.fill('[data-testid="provider-base-url"]', baseUrl);
  if (timeoutMs !== undefined) await page.fill('[data-testid="provider-timeout"]', String(timeoutMs));
  await page.fill('[data-testid="provider-model"]', 'ok-model');
  await saveAndWait(page, expectedRevision);
}

async function saveAndWait(page, expectedRevision) {
  const responsePromise = page.waitForResponse((response) => (
    response.url().endsWith('/admin/api/providers') && response.request().method() === 'PUT'
  ));
  await page.locator('[data-testid="save-btn"]').click();
  const response = await responsePromise;
  assert.equal(response.status(), 200, `保存失败，HTTP ${response.status()}`);
  await page.waitForFunction(
    (revision) => document.querySelector('[data-testid="revision-label"]')?.textContent === `rev ${revision}`,
    expectedRevision,
  );
  await waitContains(page, '[data-testid="save-status"]', '已保存');
  await page.waitForFunction(() => document.querySelector('[data-testid="save-btn"]')?.disabled === true);
}

async function apiProviders(page) {
  return page.evaluate(async () => {
    const response = await fetch('/admin/api/providers');
    return { status: response.status, text: await response.text() };
  });
}

let buildFailed = false;
try {
  const build = spawnSync('go', ['build', '-o', serverBin, './cmd/xpostd'], {
    cwd: path.join(repo, 'go'),
    stdio: 'inherit',
  });
  if (build.error || build.status !== 0) {
    buildFailed = true;
    console.error(`E2E 失败：构建 Go xpostd 失败${build.error ? `：${build.error.message}` : ''}`);
    process.exitCode = build.status || 1;
  }

  if (!buildFailed) {
    providerMock = await startProviderMock(providerKey);
    const mainPort = await getFreePort();
    const disabledPort = await getFreePort();
    const unavailablePort = await getFreePort();
    mainBase = `http://127.0.0.1:${mainPort}`;
    disabledBase = `http://127.0.0.1:${disabledPort}`;
    unavailableBase = `http://127.0.0.1:${unavailablePort}`;

    mainServer = await startGoServer({
      port: mainPort, base: mainBase, providerBase: providerMock.base, disabled: false, name: 'main',
    });
    disabledServer = await startGoServer({
      port: disabledPort, base: disabledBase, providerBase: null, disabled: true, name: 'disabled',
    });
    unavailableServer = await startGoServer({
      port: unavailablePort, base: unavailableBase, providerBase: providerMock.base,
      disabled: false, storeUnavailable: true, name: 'unavailable',
    });

    browser = await chromium.launch({ executablePath, headless: true });
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    const page = await context.newPage();
    page.on('pageerror', (error) => pageErrors.push(String(error)));
    page.on('console', (message) => consoleLines.push(message.text()));
    page.on('request', (request) => {
      if (!request.url().startsWith(`${mainBase}/admin/api/`)) return;
      capturedRequests.push({
        method: request.method(),
        url: request.url(),
        body: request.postData() || '',
      });
    });
    const responseTasks = new Set();
    page.on('response', (response) => {
      if (!response.url().startsWith(`${mainBase}/admin/api/`)) return;
      const task = response.text().then((text) => {
        capturedResponses.push({ url: response.url(), status: response.status(), text });
      }).catch(() => {}).finally(() => responseTasks.delete(task));
      responseTasks.add(task);
    });
    const flushResponses = async () => {
      while (responseTasks.size) {
        await Promise.all([...responseTasks]);
        await new Promise((resolve) => setTimeout(resolve, 0));
      }
    };

    // 无公开入口：首页与帖子页均不链接管理页。
    const homeHtml = await (await fetch(`${mainBase}/`)).text();
    assert.ok(!homeHtml.includes('/admin/providers'), '首页不应出现管理页入口');
    const tweetHtml = await (await fetch(`${mainBase}/alice/status/300`)).text();
    assert.ok(!tweetHtml.includes('/admin/providers'), '帖子页不应出现管理页入口');

    await page.goto(`${mainBase}/admin/providers`, { waitUntil: 'domcontentloaded' });
    await page.locator('#login-view').waitFor({ state: 'visible' });
    assert.equal(await page.locator('meta[name="robots"]').getAttribute('content'), 'noindex,nofollow');
    assert.equal(await page.locator('#workspace-view').isVisible(), false);
    const unauth = await page.evaluate(async () => {
      const response = await fetch('/admin/api/providers');
      return { status: response.status, body: await response.text() };
    });
    assert.equal(unauth.status, 401);
    assert.ok(unauth.body.includes('UNAUTHENTICATED'));
    const unauthHtml = await page.content();
    assert.ok(!unauthHtml.includes('Legacy Translate'));
    assert.ok(!unauthHtml.includes('provider-editor'));

    // 错误口令。
    await page.fill('#login-form input', 'wrong-password-value');
    const [wrongResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/login') && response.request().method() === 'POST'),
      page.click('#login-submit'),
    ]);
    assert.equal(wrongResponse.status(), 401);
    await waitContains(page, '#login-error', '口令不正确');
    assert.equal(await page.locator('#workspace-view').isVisible(), false);

    // 正确登录。
    await page.fill('#login-form input', adminPassword);
    const [loginResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/login') && response.request().method() === 'POST'),
      page.click('#login-submit'),
    ]);
    assert.equal(loginResponse.status(), 200);
    await page.locator('#workspace-view').waitFor({ state: 'visible' });
    await page.locator('[data-testid="sidebar-tree"] [data-action="select-provider"]').filter({ hasText: 'Legacy Translate' }).waitFor();
    assert.equal(await page.locator('[data-testid="revision-label"]').textContent(), 'rev 0');
    assert.equal(await page.locator('[data-testid="provider-name"]').inputValue(), 'Legacy Translate');
    assert.equal(await page.locator('#provider-api-key').inputValue(), '');
    assert.ok((await page.locator('body').innerText()).includes('已配置'));
    assert.ok(!(await page.content()).includes(seedKey));
    const legacyPayload = await apiProviders(page);
    assert.ok(!legacyPayload.text.includes(seedKey));
    assert.ok(!legacyPayload.text.includes('"api_key"'));

    // 新增 Provider A（写密钥）：model 留空，先用未保存草稿拉取模型、选模型并测试，再保存。
    await page.click('[data-testid="add-provider-btn"]');
    await page.locator('[data-testid="provider-editor"]').waitFor({ state: 'visible' });
    await page.fill('[data-testid="provider-name"]', 'E2E Provider A');
    await page.fill('[data-testid="provider-base-url"]', `${providerMock.base}/v1`);
    await page.fill('[data-testid="provider-timeout"]', '5000');
    await page.fill('[data-testid="provider-attempts"]', '2');
    await page.fill('[data-testid="provider-temperature"]', '0.2');
    await page.fill('[data-testid="provider-api-key"]', providerKey);
    await waitContains(page, '[data-testid="save-status"]', '有未保存更改');
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').isDisabled(), false);
    assert.equal(await page.locator('[data-testid="test-provider-btn"]').isDisabled(), false);
    const draftHint = await page.locator('[data-testid="fetch-models-hint"]').innerText();
    assert.ok(!draftHint.includes('先保存再拉取'), `未保存提示不应要求先保存: ${draftHint}`);
    assert.ok(draftHint.includes('当前表单') || draftHint.includes('未保存'), `缺少草稿说明: ${draftHint}`);
    assert.ok((await page.locator('[data-testid="provider-test-card"]').innerText()).includes('当前表单'));

    // 换用独立配额，验证未保存新 Provider 的草稿 base_url / api_key / timeout。
    await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.40' });
    const draftModelsResponsePromise = page.waitForResponse((response) => (
      response.url().includes('/admin/api/providers/') && response.url().endsWith('/models')
      && response.request().method() === 'POST'
    ));
    await page.click('[data-testid="fetch-models-btn"]');
    const draftModelsResponse = await draftModelsResponsePromise;
    assert.equal(draftModelsResponse.status(), 200);
    const draftModelsData = JSON.parse(await draftModelsResponse.text());
    assert.equal(draftModelsData.count, 4);
    assert.ok(!JSON.stringify(draftModelsData).includes(providerKey));
    const draftModelsBody = JSON.parse(draftModelsResponse.request().postData());
    assert.equal(draftModelsBody.base_url, `${providerMock.base}/v1`);
    assert.equal(draftModelsBody.api_key, providerKey);
    assert.equal(draftModelsBody.timeout_ms, 5000);
    assert.ok(!Object.prototype.hasOwnProperty.call(draftModelsBody, 'model'));
    const draftModelsCall = providerMock.requests.filter((item) => item.isModels).at(-1);
    assert.ok(draftModelsCall && draftModelsCall.path === '/v1/models', '未保存新 Provider 应使用草稿 Base URL 拉取模型');
    assert.equal(draftModelsCall.authorization, `Bearer ${providerKey}`);
    await page.locator('[data-testid="model-list"]').waitFor({ state: 'visible' });
    await page.locator('[data-testid="model-option"][data-model="ok-model"]').click();
    assert.equal(await page.locator('[data-testid="provider-model"]').inputValue(), 'ok-model');
    await waitContains(page, '[data-testid="save-status"]', '有未保存更改');
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').isDisabled(), false);

    const draftTestResponsePromise = page.waitForResponse((response) => (
      response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')
      && response.request().method() === 'POST'
    ));
    await page.click('[data-testid="test-provider-btn"]');
    const draftTestResponse = await draftTestResponsePromise;
    assert.equal(draftTestResponse.status(), 200);
    const draftTestData = JSON.parse(await draftTestResponse.text());
    assert.equal(draftTestData.ok, true);
    assert.equal(draftTestData.model, 'ok-model');
    const draftTestBody = JSON.parse(draftTestResponse.request().postData());
    assert.equal(draftTestBody.base_url, `${providerMock.base}/v1`);
    assert.equal(draftTestBody.model, 'ok-model');
    assert.equal(draftTestBody.timeout_ms, 5000);
    assert.equal(draftTestBody.api_key, providerKey);
    assert.equal(draftTestBody.text, 'Hello');
    await waitContains(page, '[data-testid="provider-test-result"]', '测试通过');
    await waitContains(page, '[data-testid="connection-feedback"]', '连接正常');
    const draftTestCall = providerMock.requests.filter((item) => item.model === 'ok-model').at(-1);
    assert.ok(draftTestCall && draftTestCall.path === '/v1/chat/completions', '未保存测试应使用草稿 Base URL/模型');
    assert.equal(draftTestCall.authorization, `Bearer ${providerKey}`);

    await saveAndWait(page, 1);
    await page.setExtraHTTPHeaders({});
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').isDisabled(), false);
    assert.ok((await page.locator('[data-testid="fetch-models-hint"]').innerText()).includes('可手动输入'));
    assert.equal(await page.locator('#provider-api-key').inputValue(), '');
    assert.equal(await page.locator('[data-testid="clear-key-btn"]').count(), 1);
    assert.ok(!(await page.content()).includes(providerKey));
    assert.ok((await page.locator('[data-testid="sidebar-tree"]').innerText()).includes('E2E Provider A'));
    assert.ok((await page.locator('[data-testid="key-status"]').textContent()).includes('已配置'));

    // 新增 Provider B（不写密钥）。
    await page.click('[data-testid="add-provider-btn"]');
    await page.locator('[data-testid="provider-editor"]').waitFor({ state: 'visible' });
    await page.fill('[data-testid="provider-name"]', 'E2E Provider B');
    await page.fill('[data-testid="provider-base-url"]', `${providerMock.base}/v1`);
    await page.fill('[data-testid="provider-model"]', 'fail-model');
    await page.fill('[data-testid="provider-timeout"]', '3000');
    await page.fill('[data-testid="provider-attempts"]', '1');
    await page.fill('[data-testid="provider-temperature"]', '0');
    await saveAndWait(page, 2);
    assert.equal(await page.locator('#provider-api-key').inputValue(), '');
    await waitContains(page, '[data-testid="key-status"]', '未配置');
    assert.ok((await page.locator('[data-testid="sidebar-tree"]').innerText()).includes('E2E Provider B'));

    // 分组 CRUD、组内顺序与分组顺序。
    await page.click('[data-testid="add-group-btn"]');
    await page.locator('[data-testid="group-editor"]').waitFor({ state: 'visible' });
    await page.fill('[data-testid="group-name"]', 'E2E Group');
    await page.selectOption('[data-testid="group-add-provider-select"]', { label: 'E2E Provider A' });
    await page.click('[data-testid="group-add-provider-btn"]');
    await page.selectOption('[data-testid="group-add-provider-select"]', { label: 'E2E Provider B' });
    await page.click('[data-testid="group-add-provider-btn"]');
    let order = await page.locator('[data-testid="group-provider-order"] .order-name').allTextContents();
    assert.deepEqual(order, ['E2E Provider A', 'E2E Provider B']);
    await page.getByRole('button', { name: '上移 E2E Provider B' }).click();
    order = await page.locator('[data-testid="group-provider-order"] .order-name').allTextContents();
    assert.deepEqual(order, ['E2E Provider B', 'E2E Provider A']);
    await page.getByRole('button', { name: '上移分组 E2E Group' }).click();
    const groupNames = await page.locator('[data-testid="sidebar-tree"] .group-select .group-name-text').allTextContents();
    assert.deepEqual(groupNames, ['E2E Group', 'Default']);
    await saveAndWait(page, 3);

    const rev3 = JSON.parse((await apiProviders(page)).text);
    assert.deepEqual(rev3.effectiveChain.map((step) => step.providerName), ['E2E Provider B', 'E2E Provider A', 'Legacy Translate']);
    assert.deepEqual(rev3.effectiveChain.map((step) => step.groupName), ['E2E Group', 'E2E Group', 'Default']);

    // 单 Provider 失败分类（不泄漏上游响应）。
    await selectProvider(page, 'E2E Provider B');
    const [testBResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')),
      page.click('[data-testid="test-provider-btn"]'),
    ]);
    assert.equal(testBResponse.status(), 200);
    const testBData = JSON.parse(await testBResponse.text());
    assert.equal(testBData.ok, false);
    assert.equal(testBData.category, 'auth');
    assert.equal(testBData.code, 'PROVIDER_TEST_FAILED');
    await waitContains(page, '[data-testid="provider-test-result"]', '测试失败');
    assert.ok((await page.locator('[data-testid="provider-test-result"]').innerText()).includes('认证失败'));
    assert.ok(!(await page.content()).includes('upstream-secret-body'));
    const failureCall = providerMock.requests.filter((item) => item.model === 'fail-model').at(-1);
    assert.ok(failureCall && failureCall.authorized === false);

    // Provider 启停与生效链更新。
    await page.getByRole('button', { name: '停用 E2E Provider B' }).click();
    await waitContains(page, '[data-testid="save-status"]', '有未保存更改');
    await saveAndWait(page, 4);
    const rev4 = JSON.parse((await apiProviders(page)).text);
    assert.deepEqual(rev4.effectiveChain.map((step) => step.providerName), ['E2E Provider A', 'Legacy Translate']);
    await page.getByRole('button', { name: '启用 E2E Provider B' }).click();
    await saveAndWait(page, 5);
    const rev5 = JSON.parse((await apiProviders(page)).text);
    assert.deepEqual(rev5.effectiveChain.map((step) => step.providerName), ['E2E Provider B', 'E2E Provider A', 'Legacy Translate']);

    // 复制（不复制密钥）与删除。
    await selectProvider(page, 'E2E Provider A');
    await page.click('[data-testid="duplicate-provider-btn"]');
    await page.locator('[data-testid="provider-editor"]').waitFor({ state: 'visible' });
    assert.equal(await page.locator('[data-testid="provider-name"]').inputValue(), 'E2E Provider A 副本');
    await waitContains(page, '[data-testid="key-status"]', '未配置');
    assert.equal(await page.locator('[data-testid="clear-key-btn"]').count(), 0);
    await saveAndWait(page, 6);
    const rev6 = JSON.parse((await apiProviders(page)).text);
    assert.equal(rev6.providers.length, 4);
    assert.ok(rev6.providers.some((item) => item.name === 'E2E Provider A 副本' && item.hasApiKey === false));
    await selectProvider(page, 'E2E Provider A 副本');
    await page.click('[data-testid="delete-provider-btn"]');
    await saveAndWait(page, 7);
    const rev7 = JSON.parse((await apiProviders(page)).text);
    assert.equal(rev7.providers.length, 3);
    assert.ok(!rev7.providers.some((item) => item.name === 'E2E Provider A 副本'));

    // 编辑 Provider A：留空密钥保持不变。
    await selectProvider(page, 'E2E Provider A');
    await page.fill('[data-testid="provider-name"]', 'E2E Provider A2');
    assert.equal(await page.locator('#provider-api-key').inputValue(), '');
    await saveAndWait(page, 8);
    const rev8 = JSON.parse((await apiProviders(page)).text);
    const providerA = rev8.providers.find((item) => item.name === 'E2E Provider A2');
    assert.ok(providerA && providerA.hasApiKey === true);
    const providerB = rev8.providers.find((item) => item.name === 'E2E Provider B');
    assert.ok(providerB && providerB.hasApiKey === false);
    const preserveRequest = capturedRequests.filter((item) => item.method === 'PUT' && item.url.endsWith('/admin/api/providers')).at(-1);
    const preserveBody = JSON.parse(preserveRequest.body);
    const preserveInput = preserveBody.providers.find((item) => item.id === providerA.id);
    assert.ok(!Object.prototype.hasOwnProperty.call(preserveInput, 'api_key'), '留空密钥保存时不应发送 api_key');
    assert.ok(!(await page.content()).includes(providerKey));
    assert.ok(!(await page.content()).includes(seedKey));

    // 单 Provider 测试成功：保存的密钥实际用于上游请求，但不回显。
    await selectProvider(page, 'E2E Provider A2');
    const [testAResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')),
      page.click('[data-testid="test-provider-btn"]'),
    ]);
    assert.equal(testAResponse.status(), 200);
    const testAData = JSON.parse(await testAResponse.text());
    assert.equal(testAData.ok, true);
    assert.equal(testAData.model, 'ok-model');
    assert.ok(!JSON.stringify(testAData).includes('模拟中文译文'));
    await waitContains(page, '[data-testid="provider-test-result"]', '测试通过');
    const successCall = providerMock.requests.filter((item) => item.model === 'ok-model').at(-1);
    assert.ok(successCall && successCall.authorized === true, '保存的 Provider 密钥未正确发送到上游');
    assert.ok(!(await page.content()).includes('mock translated text'));
    assert.ok(!(await page.content()).includes(providerKey));

    // 模型拉取：#46 API 真实契约（mock GET /v1/models）与全部 UI 状态。
    // Provider 测试与模型拉取共享 10/IP/分钟限流，本阶段换用独立 X-Forwarded-For 配额。
    await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.41' });
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').isDisabled(), false);
    assert.ok((await page.locator('[data-testid="fetch-models-hint"]').innerText()).includes('可手动输入'));
    const modelResponseMatcher = (response) => (
      response.url().includes('/admin/api/providers/') && response.url().endsWith('/models')
      && response.request().method() === 'POST'
    );
    const [modelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(modelsResponse.status(), 200);
    const modelsData = JSON.parse(await modelsResponse.text());
    assert.equal(modelsData.providerId, providerA.id);
    assert.equal(modelsData.count, 4);
    assert.deepEqual(modelsData.models, ['gpt-4o-mini', 'deepseek-chat', 'ok-model', 'fail-model']);
    assert.ok(!JSON.stringify(modelsData).includes(providerKey));
    await page.locator('[data-testid="model-list"]').waitFor({ state: 'visible' });
    await waitContains(page, '[data-testid="model-fetch-feedback"]', '已拉取');
    assert.equal(await page.locator('[data-testid="model-option"]').count(), 4);
    assert.equal(await page.locator('[data-testid="model-option"][aria-selected="true"]').getAttribute('data-model'), 'ok-model');
    const modelsCall = providerMock.requests.filter((item) => item.isModels).at(-1);
    assert.ok(modelsCall && modelsCall.path === '/v1/models' && modelsCall.authorized === true, '模型拉取应使用已保存密钥访问 /v1/models');
    const savedModelsBody = JSON.parse(modelsResponse.request().postData());
    assert.equal(savedModelsBody.base_url, `${providerMock.base}/v1`);
    assert.equal(savedModelsBody.timeout_ms, 5000);
    assert.ok(!Object.prototype.hasOwnProperty.call(savedModelsBody, 'api_key'), '未修改密钥时不应在拉取请求中发送 api_key');

    // Combobox 搜索过滤、选中写回 provider.model 并标记未保存。
    await page.fill('[data-testid="model-search"]', 'deep');
    assert.deepEqual(await page.locator('[data-testid="model-option"]:visible .model-option-name').allTextContents(), ['deepseek-chat']);
    await page.locator('[data-testid="model-option"]:visible').click();
    assert.equal(await page.locator('[data-testid="provider-model"]').inputValue(), 'deepseek-chat');
    await waitContains(page, '[data-testid="save-status"]', '有未保存更改');
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').isDisabled(), false);
    assert.equal(await page.locator('[data-testid="test-provider-btn"]').isDisabled(), false);
    const dirtyModelsHint = await page.locator('[data-testid="fetch-models-hint"]').innerText();
    assert.ok(!dirtyModelsHint.includes('先保存'), `未保存时不应提示先保存: ${dirtyModelsHint}`);
    assert.ok(dirtyModelsHint.includes('当前表单') || dirtyModelsHint.includes('未保存'), `缺少草稿说明: ${dirtyModelsHint}`);
    assert.equal(await page.locator('[data-testid="model-option"][aria-selected="true"]').getAttribute('data-model'), 'deepseek-chat');
    // 仍支持手动输入自定义模型名；模型字段本身变化不销毁模型列表。
    await page.fill('[data-testid="provider-model"]', 'custom-model-x');
    assert.equal(await page.locator('[data-testid="provider-model"]').inputValue(), 'custom-model-x');
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').isDisabled(), false);
    assert.equal(await page.locator('[data-testid="model-list"]').isVisible(), true);
    assert.ok((await page.locator('[data-testid="sidebar-tree"] [data-action="select-provider"]').filter({ hasText: 'E2E Provider A2' }).first().innerText()).includes('custom-model-x'));

    // 空列表。
    await saveProviderModelScenario(page, `${providerMock.base}/empty`, undefined, 9);
    const [emptyModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(emptyModelsResponse.status(), 200);
    const emptyModelsData = JSON.parse(await emptyModelsResponse.text());
    assert.deepEqual(emptyModelsData.models, []);
    assert.equal(emptyModelsData.count, 0);
    await waitContains(page, '[data-testid="model-fetch-feedback"]', '未返回模型');
    assert.equal(await page.locator('[data-testid="model-picker"]').isVisible(), false);
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').textContent(), '重试');

    // 上游 401 → 502 category auth；不展示上游正文。
    await saveProviderModelScenario(page, `${providerMock.base}/unauthorized`, undefined, 10);
    const [authModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(authModelsResponse.status(), 502);
    const authModelsData = JSON.parse(await authModelsResponse.text());
    assert.equal(authModelsData.error.code, 'MODELS_FETCH_FAILED');
    assert.equal(authModelsData.error.category, 'auth');
    await waitContains(page, '[data-testid="model-fetch-feedback"]', '认证失败');
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').textContent(), '重试');
    assert.ok(!(await page.locator('body').innerText()).includes('upstream-models-secret-body'));

    // 上游 429 → 502 category rate_limited；不展示上游正文。
    await saveProviderModelScenario(page, `${providerMock.base}/ratelimit`, undefined, 11);
    const [rateModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(rateModelsResponse.status(), 502);
    const rateModelsData = JSON.parse(await rateModelsResponse.text());
    assert.equal(rateModelsData.error.code, 'MODELS_FETCH_FAILED');
    assert.equal(rateModelsData.error.category, 'rate_limited');
    await waitContains(page, '[data-testid="model-fetch-feedback"]', '上游限流');
    assert.ok(!(await page.locator('body').innerText()).includes('upstream-models-secret-body'));

    // 上游 5xx → 502 category http_error。
    await saveProviderModelScenario(page, `${providerMock.base}/error`, undefined, 12);
    const [errorModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(errorModelsResponse.status(), 502);
    const errorModelsData = JSON.parse(await errorModelsResponse.text());
    assert.equal(errorModelsData.error.code, 'MODELS_FETCH_FAILED');
    assert.equal(errorModelsData.error.category, 'http_error');
    await waitContains(page, '[data-testid="model-fetch-feedback"]', '上游 HTTP 错误');
    assert.ok(!(await page.locator('body').innerText()).includes('upstream-models-secret-body'));

    // 畸形 JSON → 502 category invalid_response。
    await saveProviderModelScenario(page, `${providerMock.base}/malformed`, undefined, 13);
    const [malformedModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(malformedModelsResponse.status(), 502);
    const malformedModelsData = JSON.parse(await malformedModelsResponse.text());
    assert.equal(malformedModelsData.error.code, 'MODELS_FETCH_FAILED');
    assert.equal(malformedModelsData.error.category, 'invalid_response');
    await waitContains(page, '[data-testid="model-fetch-feedback"]', '响应格式异常');
    assert.ok(!(await page.locator('body').innerText()).includes('upstream-models-secret-body'));

    // loading 状态与超时（Provider timeout_ms=1000 截断 5s 慢上游）。
    await page.fill('[data-testid="provider-base-url"]', `${providerMock.base}/timeout`);
    await page.fill('[data-testid="provider-timeout"]', '1000');
    await page.fill('[data-testid="provider-model"]', 'ok-model');
    await saveAndWait(page, 14);
    const timeoutResponsePromise = page.waitForResponse(modelResponseMatcher);
    await page.click('[data-testid="fetch-models-btn"]');
    await page.waitForFunction(() => {
      const btn = document.querySelector('[data-testid="fetch-models-btn"]');
      return Boolean(btn && btn.disabled && btn.textContent.includes('拉取中'));
    });
    assert.ok((await page.locator('[data-testid="model-fetch-feedback"]').innerText()).includes('正在使用当前表单填写配置拉取模型'));
    const timeoutModelsResponse = await timeoutResponsePromise;
    assert.equal(timeoutModelsResponse.status(), 504);
    const timeoutModelsData = JSON.parse(await timeoutModelsResponse.text());
    assert.equal(timeoutModelsData.error.code, 'MODELS_FETCH_FAILED');
    assert.equal(timeoutModelsData.error.category, 'timeout');
    await waitContains(page, '[data-testid="model-fetch-feedback"]', '超时');
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').textContent(), '重试');

    // 恢复已保存配置；本地 Admin 429 + Retry-After 提示后点击重试成功，展开模型选择器。
    await saveProviderModelScenario(page, `${providerMock.base}/v1`, 5000, 15);
    await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.42' });
    let localLimitHits = 0;
    const localLimitHandler = async (route) => {
      if (route.request().method() !== 'POST') {
        await route.continue();
        return;
      }
      localLimitHits += 1;
      await route.fulfill({
        status: 429,
        headers: { 'content-type': 'application/json; charset=utf-8', 'retry-after': '7' },
        body: JSON.stringify({ error: { code: 'RATE_LIMITED', category: 'rate_limit', durationMs: 1 } }),
      });
    };
    await page.route('**/admin/api/providers/*/models', localLimitHandler);
    const [limitedModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(limitedModelsResponse.status(), 429);
    assert.equal(localLimitHits, 1);
    await waitContains(page, '[data-testid="model-fetch-feedback"]', '7 秒');
    assert.ok((await page.locator('[data-testid="model-fetch-feedback"]').innerText()).includes('请求过于频繁'));
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').textContent(), '重试');
    await page.unroute('**/admin/api/providers/*/models', localLimitHandler);
    const [retryModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(retryModelsResponse.status(), 200);
    await page.locator('[data-testid="model-list"]').waitFor({ state: 'visible' });
    assert.ok((await page.locator('[data-testid="model-list"]').innerText()).includes('deepseek-chat'));
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').textContent(), '拉取模型');

    // 已保存 Provider 修改 Base URL 与 API Key：未保存直接拉取/测试使用草稿值；编辑连接字段清空旧结果。
    await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.44' });
    await page.fill('[data-testid="provider-base-url"]', `${providerMock.base}/draft-v1`);
    await page.fill('[data-testid="provider-timeout"]', '6000');
    await page.fill('[data-testid="provider-api-key"]', draftOverrideKey);
    await page.fill('[data-testid="provider-model"]', 'ok-model');
    await waitContains(page, '[data-testid="save-status"]', '有未保存更改');
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').isDisabled(), false);
    assert.equal(await page.locator('[data-testid="test-provider-btn"]').isDisabled(), false);
    const [overrideModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(overrideModelsResponse.status(), 200);
    const overrideModelsBody = JSON.parse(overrideModelsResponse.request().postData());
    assert.equal(overrideModelsBody.base_url, `${providerMock.base}/draft-v1`);
    assert.equal(overrideModelsBody.api_key, draftOverrideKey);
    assert.equal(overrideModelsBody.timeout_ms, 6000);
    const overrideModelsCall = providerMock.requests.filter((item) => item.isModels).at(-1);
    assert.ok(overrideModelsCall && overrideModelsCall.path === '/draft-v1/models', '已保存 Provider 应使用草稿 Base URL 拉取模型');
    assert.equal(overrideModelsCall.authorization, `Bearer ${draftOverrideKey}`);
    await page.locator('[data-testid="model-list"]').waitFor({ state: 'visible' });

    const [overrideTestResponse] = await Promise.all([
      page.waitForResponse((response) => (
        response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')
        && response.request().method() === 'POST'
      )),
      page.click('[data-testid="test-provider-btn"]'),
    ]);
    assert.equal(overrideTestResponse.status(), 200);
    const overrideTestData = JSON.parse(await overrideTestResponse.text());
    assert.equal(overrideTestData.ok, true);
    assert.equal(overrideTestData.model, 'ok-model');
    const overrideTestBody = JSON.parse(overrideTestResponse.request().postData());
    assert.equal(overrideTestBody.base_url, `${providerMock.base}/draft-v1`);
    assert.equal(overrideTestBody.api_key, draftOverrideKey);
    assert.equal(overrideTestBody.model, 'ok-model');
    assert.equal(overrideTestBody.timeout_ms, 6000);
    await waitContains(page, '[data-testid="provider-test-result"]', '测试通过');
    const overrideTestCall = providerMock.requests.filter((item) => item.model === 'ok-model').at(-1);
    assert.ok(overrideTestCall && overrideTestCall.path === '/draft-v1/chat/completions', '已保存 Provider 应使用草稿 Base URL 测试');
    assert.equal(overrideTestCall.authorization, `Bearer ${draftOverrideKey}`);

    // 编辑 API Key：模型列表结果与测试结果立即失效，输入框保持焦点。
    await page.fill('[data-testid="provider-api-key"]', `${draftOverrideKey}x`);
    assert.equal(await page.locator('[data-testid="model-picker"]').count(), 0);
    assert.equal(await page.locator('[data-testid="model-fetch-feedback"]').isVisible(), false);
    assert.equal(await page.locator('[data-testid="provider-test-result"]').isVisible(), false);
    await waitContains(page, '[data-testid="connection-feedback"]', '未测试');
    assert.equal(await page.evaluate(() => document.activeElement?.getAttribute('data-testid')), 'provider-api-key');

    // 编辑超时：旧模型列表失效，焦点留在超时输入框。
    await page.fill('[data-testid="provider-api-key"]', draftOverrideKey);
    const [refetchModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(refetchModelsResponse.status(), 200);
    await page.locator('[data-testid="model-list"]').waitFor({ state: 'visible' });
    await page.fill('[data-testid="provider-timeout"]', '7000');
    assert.equal(await page.locator('[data-testid="model-picker"]').count(), 0);
    assert.equal(await page.locator('[data-testid="model-fetch-feedback"]').isVisible(), false);
    assert.equal(await page.evaluate(() => document.activeElement?.getAttribute('data-testid')), 'provider-timeout');

    // 编辑 Base URL：旧模型列表失效，焦点留在 Base URL 输入框。
    const [refetchModelsAgain] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(refetchModelsAgain.status(), 200);
    await page.locator('[data-testid="model-list"]').waitFor({ state: 'visible' });
    await page.fill('[data-testid="provider-base-url"]', `${providerMock.base}/v1`);
    assert.equal(await page.locator('[data-testid="model-picker"]').count(), 0);
    assert.equal(await page.locator('[data-testid="model-fetch-feedback"]').isVisible(), false);
    assert.equal(await page.evaluate(() => document.activeElement?.getAttribute('data-testid')), 'provider-base-url');

    // 草稿校验失败：模型拉取显示后端 validation problems，测试缺模型也显示明确错误。
    await page.fill('[data-testid="provider-base-url"]', 'not-a-url');
    const [invalidModelsResponse] = await Promise.all([
      page.waitForResponse(modelResponseMatcher),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(invalidModelsResponse.status(), 400);
    const invalidModelsData = JSON.parse(await invalidModelsResponse.text());
    assert.equal(invalidModelsData.error.code, 'INVALID_CONFIG');
    assert.ok(invalidModelsData.error.problems.some((item) => item.includes('base_url')), '后端应返回 base_url validation problem');
    await waitContains(page, '[data-testid="model-fetch-feedback"]', 'base_url');
    const invalidFeedback = await page.locator('[data-testid="model-fetch-feedback"]').innerText();
    assert.ok(invalidFeedback.includes('must be an absolute URL'), `模型拉取错误应展示 validation problem: ${invalidFeedback}`);
    await page.fill('[data-testid="provider-base-url"]', `${providerMock.base}/v1`);
    await page.fill('[data-testid="provider-model"]', '');
    const [emptyModelTestResponse] = await Promise.all([
      page.waitForResponse((response) => (
        response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')
        && response.request().method() === 'POST'
      )),
      page.click('[data-testid="test-provider-btn"]'),
    ]);
    assert.equal(emptyModelTestResponse.status(), 400);
    const emptyModelTestData = JSON.parse(await emptyModelTestResponse.text());
    assert.equal(emptyModelTestData.error.code, 'INVALID_CONFIG');
    await waitContains(page, '[data-testid="provider-test-result"]', 'model is required');
    const emptyModelResultText = await page.locator('[data-testid="provider-test-result"]').innerText();
    assert.ok(emptyModelResultText.includes('model is required'), `测试错误应展示 model 必填 problem: ${emptyModelResultText}`);

    // 放弃草稿修改，恢复已保存的 Provider 配置。
    const [discardResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/providers') && response.request().method() === 'GET'),
      page.click('[data-testid="discard-btn"]'),
    ]);
    assert.equal(discardResponse.status(), 200);
    await waitContains(page, '[data-testid="save-status"]', '已保存');
    assert.equal(await page.locator('[data-testid="provider-base-url"]').inputValue(), `${providerMock.base}/v1`);
    assert.equal(await page.locator('[data-testid="provider-api-key"]').inputValue(), '');
    assert.equal(await page.locator('[data-testid="model-picker"]').count(), 0);
    assert.ok(!(await page.content()).includes(draftOverrideKey));
    await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.42' });

    // PC 1440 双栏、无横向溢出、固定保存条（模型选择器展开时同样适用）。
    await page.evaluate(() => window.scrollTo(0, 0));
    const desktopLayout = await page.evaluate(() => {
      const sidebar = document.querySelector('[data-testid="sidebar"]').getBoundingClientRect();
      const editor = document.querySelector('[data-testid="editor-panel"]').getBoundingClientRect();
      const dock = document.querySelector('[data-testid="save-dock"]');
      const dockRect = dock.getBoundingClientRect();
      return {
        noOverflow: Math.max(document.documentElement.scrollWidth, document.body.scrollWidth) <= window.innerWidth + 1,
        twoColumn: editor.left >= sidebar.right - 1 && sidebar.width >= 240,
        saveDockPosition: getComputedStyle(dock).position,
        saveButtonVisible: document.querySelector('[data-testid="save-btn"]').getBoundingClientRect().height >= 38,
        dockVisible: dockRect.height > 30 && dockRect.bottom <= window.innerHeight + 1,
      };
    });
    assert.equal(desktopLayout.noOverflow, true, `desktop 横向溢出: ${JSON.stringify(desktopLayout)}`);
    assert.equal(desktopLayout.twoColumn, true, `desktop 应为双栏: ${JSON.stringify(desktopLayout)}`);
    assert.equal(desktopLayout.saveDockPosition, 'fixed');
    assert.equal(desktopLayout.saveButtonVisible, true);
    assert.equal(desktopLayout.dockVisible, true);
    await page.screenshot({ path: path.join(shotDir, 'desktop-1440.png') });

    // 拉取模型期间切换 Provider：旧响应不得写入新 Provider，重新选择后状态为空闲。
    let releaseStaleModels;
    const staleGate = new Promise((resolve) => { releaseStaleModels = resolve; });
    let staleSeenResolve;
    const staleSeen = new Promise((resolve) => { staleSeenResolve = resolve; });
    let staleDoneResolve;
    const staleDone = new Promise((resolve) => { staleDoneResolve = resolve; });
    const staleHandler = async (route) => {
      if (route.request().method() !== 'POST') {
        await route.continue();
        return;
      }
      staleSeenResolve();
      await staleGate;
      await route.fulfill({
        status: 200,
        headers: { 'content-type': 'application/json; charset=utf-8' },
        body: JSON.stringify({ providerId: 'stale', models: ['stale-model'], count: 1, latencyMs: 1 }),
      });
      staleDoneResolve();
    };
    await page.route('**/admin/api/providers/*/models', staleHandler);
    const staleModelsResponse = page.waitForResponse(modelResponseMatcher);
    await page.click('[data-testid="fetch-models-btn"]');
    await staleSeen;
    await page.waitForFunction(() => document.querySelector('[data-testid="fetch-models-btn"]')?.textContent.includes('拉取中'));
    await selectProvider(page, 'E2E Provider B');
    releaseStaleModels();
    const staleResp = await staleModelsResponse;
    assert.equal(staleResp.status(), 200);
    await staleDone;
    await page.unroute('**/admin/api/providers/*/models', staleHandler);
    await new Promise((resolve) => setTimeout(resolve, 150));
    assert.equal(await page.locator('[data-testid="model-picker"]').isVisible(), false);
    assert.equal(await page.locator('[data-testid="model-fetch-feedback"]').isVisible(), false);
    assert.ok(!(await page.locator('[data-testid="provider-editor"]').innerText()).includes('stale-model'));
    await selectProvider(page, 'E2E Provider A2');
    assert.equal(await page.locator('[data-testid="model-picker"]').isVisible(), false);
    assert.equal(await page.locator('[data-testid="model-fetch-feedback"]').isVisible(), false);
    assert.equal(await page.locator('[data-testid="fetch-models-btn"]').textContent(), '拉取模型');
    assert.ok(!(await page.locator('[data-testid="provider-editor"]').innerText()).includes('stale-model'));
    await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '127.0.0.1' });

    // 手机 390 单列、分组折叠、16px 输入框、触控目标 ≥44px、底部固定保存条、无溢出。
    const mobilePage = await context.newPage();
    mobilePage.on('pageerror', (error) => pageErrors.push(String(error)));
    await mobilePage.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.43' });
    await mobilePage.setViewportSize({ width: 390, height: 844 });
    await mobilePage.goto(`${mainBase}/admin/providers`, { waitUntil: 'domcontentloaded' });
    await mobilePage.locator('#workspace-view').waitFor({ state: 'visible' });
    await mobilePage.locator('[data-testid="sidebar-tree"] [data-action="select-provider"]').filter({ hasText: 'E2E Provider A2' }).first().waitFor();
    await selectProvider(mobilePage, 'E2E Provider A2');
    const [mobileModelsResponse] = await Promise.all([
      mobilePage.waitForResponse(modelResponseMatcher),
      mobilePage.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(mobileModelsResponse.status(), 200);
    await mobilePage.locator('[data-testid="model-picker"]').waitFor({ state: 'visible' });
    const firstToggle = mobilePage.locator('[data-testid="sidebar-tree"] .group-toggle').first();
    const firstGroup = firstToggle.locator('xpath=ancestor::section[contains(@class,"group-block")]');
    assert.equal(await firstGroup.locator('.group-body').isVisible(), true);
    await firstToggle.click();
    assert.equal(await firstGroup.locator('.group-body').isVisible(), false);
    assert.equal(await firstToggle.getAttribute('aria-expanded'), 'false');
    await firstToggle.click();
    assert.equal(await firstGroup.locator('.group-body').isVisible(), true);
    const mobileLayout = await mobilePage.evaluate(() => {
      const sidebar = document.querySelector('[data-testid="sidebar"]').getBoundingClientRect();
      const editor = document.querySelector('[data-testid="editor-panel"]').getBoundingClientRect();
      const dock = document.querySelector('[data-testid="save-dock"]');
      const dockRect = dock.getBoundingClientRect();
      const visible = (node) => {
        const rect = node.getBoundingClientRect();
        const style = getComputedStyle(node);
        return rect.width > 0 && rect.height > 0 && style.visibility !== 'hidden' && style.display !== 'none';
      };
      const touchViolations = [];
      document.querySelectorAll('#workspace-view button, #workspace-view input:not([type="checkbox"]), #workspace-view select, #workspace-view textarea, #workspace-view .toggle').forEach((node) => {
        if (!visible(node)) return;
        const rect = node.getBoundingClientRect();
        if (rect.height < 43.5) {
          touchViolations.push({ tag: node.tagName, id: node.id, cls: node.className, height: Math.round(rect.height) });
        }
        if (node.matches('.icon-btn, .group-toggle, .row-enable') && rect.width < 43.5) {
          touchViolations.push({ tag: node.tagName, id: node.id, cls: node.className, width: Math.round(rect.width) });
        }
      });
      const smallFonts = [];
      document.querySelectorAll('#workspace-view input:not([type="checkbox"]), #workspace-view select, #workspace-view textarea').forEach((node) => {
        if (!visible(node)) return;
        const size = parseFloat(getComputedStyle(node).fontSize);
        if (size < 16) smallFonts.push({ tag: node.tagName, id: node.id, size });
      });
      return {
        noOverflow: Math.max(document.documentElement.scrollWidth, document.body.scrollWidth) <= window.innerWidth + 1,
        singleColumn: editor.top >= sidebar.bottom - 1,
        saveDockPosition: getComputedStyle(dock).position,
        dockAtBottom: Math.abs(dockRect.bottom - window.innerHeight) <= 1,
        touchViolations,
        smallFonts,
      };
    });
    assert.equal(mobileLayout.noOverflow, true, `mobile 横向溢出: ${JSON.stringify(mobileLayout)}`);
    assert.equal(mobileLayout.singleColumn, true, `mobile 应为单列: ${JSON.stringify(mobileLayout)}`);
    assert.equal(mobileLayout.saveDockPosition, 'fixed');
    assert.equal(mobileLayout.dockAtBottom, true);
    assert.deepEqual(mobileLayout.touchViolations, []);
    assert.deepEqual(mobileLayout.smallFonts, []);
    await mobilePage.screenshot({ path: path.join(shotDir, 'mobile-390.png') });
    await mobilePage.close();

    // 整链测试：#25 已接线，使用已保存 Provider/分组走真实回退链，验证成功结果与失败 attempt 展示。
    const groupE2E = rev8.groups.find((group) => group.name === 'E2E Group');
    assert.ok(groupE2E, 'E2E Group missing from saved snapshot');
    await page.fill('[data-testid="chain-test-text"]', 'Chain test source.');
    const [chainResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/chain/test') && response.request().method() === 'POST'),
      page.click('[data-testid="chain-test-btn"]'),
    ]);
    assert.equal(chainResponse.status(), 200);
    const chainData = JSON.parse(await chainResponse.text());
    assert.equal(chainData.ok, true);
    assert.equal(chainData.providerId, providerA.id);
    assert.equal(chainData.groupId, groupE2E.id);
    assert.equal(chainData.category, 'ok');
    assert.equal(chainData.code, 'OK');
    assert.ok(!chainData.errorClass);
    assert.equal(chainData.output, '模拟中文译文');
    assert.equal(chainData.attempts.length, 2);
    const failedAttempt = chainData.attempts[0];
    assert.equal(failedAttempt.providerId, providerB.id);
    assert.equal(failedAttempt.groupId, groupE2E.id);
    assert.equal(failedAttempt.ok, false);
    assert.equal(failedAttempt.category, 'auth');
    assert.equal(failedAttempt.errorClass, 'auth');
    assert.ok(failedAttempt.latencyMs >= 0);
    const succeededAttempt = chainData.attempts[1];
    assert.equal(succeededAttempt.providerId, providerA.id);
    assert.equal(succeededAttempt.groupId, groupE2E.id);
    assert.equal(succeededAttempt.ok, true);
    assert.equal(succeededAttempt.category, 'ok');
    assert.ok(!succeededAttempt.errorClass);
    const chainResponseText = JSON.stringify(chainData);
    for (const forbidden of [seedKey, providerKey, 'upstream-secret-body', providerMock.base, 'Chain test source.']) {
      assert.ok(!chainResponseText.includes(forbidden), `整链响应泄漏 ${forbidden}`);
    }
    await waitContains(page, '[data-testid="chain-test-result"]', '整链测试通过');
    const chainResultText = await page.locator('[data-testid="chain-test-result"]').innerText();
    for (const want of ['整链测试通过', 'E2E Provider A2', 'E2E Provider B', '通过', '失败', '认证失败', '· auth']) {
      assert.ok(chainResultText.includes(want), `整链结果缺少 ${want}: ${chainResultText}`);
    }
    assert.equal(await page.locator('[data-testid="chain-test-result"] pre').textContent(), '模拟中文译文');
    for (const forbidden of [seedKey, providerKey, 'upstream-secret-body']) {
      assert.ok(!chainResultText.includes(forbidden), `整链 DOM 泄漏 ${forbidden}`);
    }

    // 慢 Provider 测试期间切换 Provider：旧请求返回时不得覆盖新选中 Provider 的结果。
    await selectProvider(page, 'E2E Provider B');
    await page.fill('[data-testid="provider-test-text"]', 'SLOW_TEST');
    const slowTestStarted = page.waitForRequest((request) => (
      request.url().includes('/admin/api/providers/') && request.url().endsWith('/test')
      && request.method() === 'POST' && (request.postData() || '').includes('SLOW_TEST')
    ));
    const slowTestResponse = page.waitForResponse((response) => (
      response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')
      && response.request().method() === 'POST' && (response.request().postData() || '').includes('SLOW_TEST')
    ));
    await page.click('[data-testid="test-provider-btn"]');
    await slowTestStarted;
    await selectProvider(page, 'E2E Provider A2');
    await page.fill('[data-testid="provider-test-text"]', 'Hello');
    const [fastTestResponse] = await Promise.all([
      page.waitForResponse((response) => (
        response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')
        && response.request().method() === 'POST' && !(response.request().postData() || '').includes('SLOW_TEST')
      )),
      page.click('[data-testid="test-provider-btn"]'),
    ]);
    assert.equal(fastTestResponse.status(), 200);
    const fastTestData = JSON.parse(await fastTestResponse.text());
    assert.equal(fastTestData.ok, true);
    assert.equal(fastTestData.model, 'ok-model');
    await waitContains(page, '[data-testid="provider-test-result"]', '测试通过');
    const slowResponse = await slowTestResponse;
    assert.equal(slowResponse.status(), 200);
    const slowData = JSON.parse(await slowResponse.text());
    assert.equal(slowData.ok, false);
    assert.equal(slowData.model, 'fail-model');
    await new Promise((resolve) => setTimeout(resolve, 150));
    const afterStaleText = await page.locator('[data-testid="provider-test-result"]').innerText();
    assert.ok(afterStaleText.includes('测试通过') && afterStaleText.includes('ok-model'), `新 Provider 结果被旧响应覆盖: ${afterStaleText}`);
    assert.ok(!afterStaleText.includes('测试失败') && !afterStaleText.includes('认证失败'), `旧 Provider 失败状态泄漏到新容器: ${afterStaleText}`);
    assert.equal(await page.locator('[data-testid="provider-test-result"]').isVisible(), true);

    // 明确清除保存的密钥。
    await selectProvider(page, 'E2E Provider A2');
    await page.click('[data-testid="clear-key-btn"]');
    await waitContains(page, '[data-testid="key-status"]', '保存后清除');
    await page.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.45' });
    const [clearedModelsResponse] = await Promise.all([
      page.waitForResponse((response) => (
        response.url().includes('/admin/api/providers/') && response.url().endsWith('/models')
        && response.request().method() === 'POST'
      )),
      page.click('[data-testid="fetch-models-btn"]'),
    ]);
    assert.equal(clearedModelsResponse.status(), 200);
    const clearedModelsBody = JSON.parse(clearedModelsResponse.request().postData());
    assert.equal(clearedModelsBody.api_key, '');
    assert.equal(clearedModelsBody.base_url, `${providerMock.base}/v1`);
    assert.equal(clearedModelsBody.timeout_ms, 5000);
    const clearedModelsCall = providerMock.requests.filter((item) => item.isModels).at(-1);
    assert.ok(clearedModelsCall && clearedModelsCall.path === '/v1/models');
    assert.equal(clearedModelsCall.authorization, '');
    assert.equal(clearedModelsCall.hasAuthHeader, false);
    await page.setExtraHTTPHeaders({});
    await saveAndWait(page, 16);
    assert.equal(await page.locator('[data-testid="clear-key-btn"]').count(), 0);
    await waitContains(page, '[data-testid="key-status"]', '未配置');
    const rev9 = JSON.parse((await apiProviders(page)).text);
    const clearedProvider = rev9.providers.find((item) => item.name === 'E2E Provider A2');
    assert.ok(clearedProvider && clearedProvider.hasApiKey === false);
    const clearRequest = capturedRequests.filter((item) => item.method === 'PUT' && item.url.endsWith('/admin/api/providers')).at(-1);
    const clearInput = JSON.parse(clearRequest.body).providers.find((item) => item.id === clearedProvider.id);
    assert.equal(clearInput.api_key, '');

    // 版本冲突提示与重新加载。
    const bumpResult = await page.evaluate(async () => {
      const sessionResponse = await fetch('/admin/api/session');
      const session = await sessionResponse.json();
      const getResponse = await fetch('/admin/api/providers');
      const current = await getResponse.json();
      const etag = getResponse.headers.get('etag');
      const providers = current.providers.map((item) => ({
        id: item.id, name: item.name, enabled: item.enabled, base_url: item.base_url,
        model: item.model, timeout_ms: item.timeout_ms, max_attempts: item.max_attempts,
        temperature: item.temperature,
      }));
      const groups = current.groups.map((group) => ({
        id: group.id,
        name: group.name === 'E2E Group' ? 'E2E Group Server' : group.name,
        enabled: group.enabled,
        provider_ids: group.provider_ids,
      }));
      const response = await fetch('/admin/api/providers', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': session.csrf, 'If-Match': etag },
        body: JSON.stringify({ expectedRevision: current.revision, providers, groups }),
      });
      return { status: response.status, nextEtag: response.headers.get('etag') || '' };
    });
    assert.equal(bumpResult.status, 200);
    await selectGroup(page, 'E2E Group');
    await page.fill('[data-testid="group-name"]', 'E2E Group Local');
    const [conflictResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/providers') && response.request().method() === 'PUT'),
      page.click('[data-testid="save-btn"]'),
    ]);
    assert.equal(conflictResponse.status(), 412);
    await page.locator('[data-testid="conflict-banner"]').waitFor({ state: 'visible' });
    assert.equal(await page.locator('[data-testid="save-btn"]').isDisabled(), true);
    assert.ok((await page.locator('[data-testid="save-dock"]').innerText()).includes('版本冲突'));
    const [reloadResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/providers') && response.request().method() === 'GET'),
      page.click('[data-testid="reload-conflict-btn"]'),
    ]);
    assert.equal(reloadResponse.status(), 200);
    await page.locator('[data-testid="conflict-banner"]').waitFor({ state: 'hidden' });
    assert.equal(await page.locator('[data-testid="revision-label"]').textContent(), 'rev 17');
    await page.locator('[data-testid="sidebar-tree"] [data-action="select-group"]').filter({ hasText: 'E2E Group Server' }).waitFor();

    // 保存开始即失效在途 Provider 测试：失败保存也不能让旧慢结果渲染出来。
    await selectProvider(page, 'E2E Provider B');
    await page.fill('[data-testid="provider-test-text"]', 'SLOW_TEST');
    const saveRaceStarted = page.waitForRequest((request) => (
      request.url().includes('/admin/api/providers/') && request.url().endsWith('/test')
      && request.method() === 'POST' && (request.postData() || '').includes('SLOW_TEST')
    ));
    const saveRaceResponse = page.waitForResponse((response) => (
      response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')
      && response.request().method() === 'POST' && (response.request().postData() || '').includes('SLOW_TEST')
    ));
    await page.click('[data-testid="test-provider-btn"]');
    await saveRaceStarted;
    await page.fill('[data-testid="provider-name"]', '');
    const [saveFailResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/providers') && response.request().method() === 'PUT'),
      page.click('[data-testid="save-btn"]'),
    ]);
    assert.equal(saveFailResponse.status(), 400);
    await page.locator('[data-testid="save-error"]').waitFor({ state: 'visible' });
    const saveRaceSlow = await saveRaceResponse;
    assert.equal(saveRaceSlow.status(), 200);
    await new Promise((resolve) => setTimeout(resolve, 150));
    assert.equal(await page.locator('[data-testid="provider-test-result"]').isVisible(), false);
    assert.ok(!(await page.locator('[data-testid="provider-editor"]').innerText()).includes('测试失败'));
    const [saveRaceReload] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/providers') && response.request().method() === 'GET'),
      page.click('[data-testid="reload-btn"]'),
    ]);
    assert.equal(saveRaceReload.status(), 200);
    await page.locator('[data-testid="save-error"]').waitFor({ state: 'hidden' });
    await page.waitForFunction(() => document.querySelector('[data-testid="provider-name"]')?.value === 'E2E Provider B');
    assert.equal(await page.locator('[data-testid="provider-test-result"]').isVisible(), false);

    // 重载开始即失效在途测试：重载请求挂起/失败期间旧慢结果也不得回写。
    await selectProvider(page, 'E2E Provider B');
    await page.fill('[data-testid="provider-test-text"]', 'SLOW_TEST');
    const reloadRaceStarted = page.waitForRequest((request) => (
      request.url().includes('/admin/api/providers/') && request.url().endsWith('/test')
      && request.method() === 'POST' && (request.postData() || '').includes('SLOW_TEST')
    ));
    const reloadRaceResponse = page.waitForResponse((response) => (
      response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')
      && response.request().method() === 'POST' && (response.request().postData() || '').includes('SLOW_TEST')
    ));
    await page.click('[data-testid="test-provider-btn"]');
    await reloadRaceStarted;
    let releaseReloadRequest;
    const reloadGate = new Promise((resolve) => { releaseReloadRequest = resolve; });
    let reloadRouteSeenResolve;
    const reloadRouteSeen = new Promise((resolve) => { reloadRouteSeenResolve = resolve; });
    let reloadRouteDoneResolve;
    const reloadRouteDone = new Promise((resolve) => { reloadRouteDoneResolve = resolve; });
    const reloadHandler = async (route) => {
      if (route.request().method() !== 'GET') {
        await route.continue();
        return;
      }
      reloadRouteSeenResolve();
      await reloadGate;
      await route.fulfill({
        status: 503,
        contentType: 'application/json',
        body: JSON.stringify({ error: { code: 'STORE_UNAVAILABLE', category: 'persistence', durationMs: 0 } }),
      });
      reloadRouteDoneResolve();
    };
    await page.route('**/admin/api/providers', reloadHandler);
    await page.click('[data-testid="reload-btn"]');
    await reloadRouteSeen;
    const reloadRaceSlow = await reloadRaceResponse;
    assert.equal(reloadRaceSlow.status(), 200);
    await new Promise((resolve) => setTimeout(resolve, 150));
    assert.equal(await page.locator('[data-testid="provider-test-result"]').count(), 0);
    releaseReloadRequest();
    await reloadRouteDone;
    await page.unroute('**/admin/api/providers', reloadHandler);
    await page.locator('[data-testid="workspace-error"]').waitFor({ state: 'visible' });
    await new Promise((resolve) => setTimeout(resolve, 100));
    assert.equal(await page.locator('[data-testid="provider-test-result"]').isVisible(), false);
    assert.ok(!(await page.locator('[data-testid="provider-editor"]').innerText()).includes('测试失败'));
    const [reloadRaceRecover] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/providers') && response.request().method() === 'GET'),
      page.click('[data-testid="reload-btn"]'),
    ]);
    assert.equal(reloadRaceRecover.status(), 200);
    await page.locator('[data-testid="workspace-error"]').waitFor({ state: 'hidden' });
    await page.waitForFunction(() => document.querySelector('[data-testid="provider-name"]')?.value === 'E2E Provider B');
    assert.equal(await page.locator('[data-testid="provider-test-result"]').isVisible(), false);

    // 旧会话的慢测试返回 401：重新登录后的新会话不能被旧 CSRF 响应登出。
    await selectProvider(page, 'E2E Provider B');
    await page.fill('[data-testid="provider-test-text"]', 'OLD_SESSION_401');
    let releaseOld401;
    const old401Gate = new Promise((resolve) => { releaseOld401 = resolve; });
    let old401RouteSeenResolve;
    const old401RouteSeen = new Promise((resolve) => { old401RouteSeenResolve = resolve; });
    let old401DoneResolve;
    const old401Done = new Promise((resolve) => { old401DoneResolve = resolve; });
    const old401Handler = async (route) => {
      if (route.request().method() !== 'POST' || !(route.request().postData() || '').includes('OLD_SESSION_401')) {
        await route.continue();
        return;
      }
      old401RouteSeenResolve();
      await old401Gate;
      await route.fulfill({
        status: 401,
        contentType: 'application/json',
        body: JSON.stringify({ error: { code: 'UNAUTHENTICATED', category: 'auth', durationMs: 0 } }),
      });
      old401DoneResolve();
    };
    await page.route('**/admin/api/providers/*/test', old401Handler);
    await page.click('[data-testid="test-provider-btn"]');
    await old401RouteSeen;
    const [oldSessionLogout] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/logout') && response.request().method() === 'POST'),
      page.click('[data-testid="logout-btn"]'),
    ]);
    assert.equal(oldSessionLogout.status(), 200);
    await page.locator('#login-view').waitFor({ state: 'visible' });
    await page.fill('#login-form input', adminPassword);
    const [reloginResponse] = await Promise.all([
      page.waitForResponse((response) => response.url().endsWith('/admin/api/login') && response.request().method() === 'POST'),
      page.click('#login-submit'),
    ]);
    assert.equal(reloginResponse.status(), 200);
    await page.locator('#workspace-view').waitFor({ state: 'visible' });
    await page.waitForFunction(() => document.querySelector('[data-testid="revision-label"]')?.textContent === 'rev 17');
    releaseOld401();
    await old401Done;
    await page.unroute('**/admin/api/providers/*/test', old401Handler);
    await new Promise((resolve) => setTimeout(resolve, 200));
    assert.equal(await page.locator('#workspace-view').isVisible(), true);
    assert.equal(await page.locator('#login-view').isVisible(), false);
    assert.equal((await apiProviders(page)).status, 200);
    assert.ok(!(await page.locator('body').innerText()).includes('登录已失效'));

    // 退出开始即失效在途测试，并在退出后验证会话与页面回到仅登录表单。
    await selectProvider(page, 'E2E Provider B');
    await page.fill('[data-testid="provider-test-text"]', 'SLOW_TEST');
    const logoutRaceStarted = page.waitForRequest((request) => (
      request.url().includes('/admin/api/providers/') && request.url().endsWith('/test')
      && request.method() === 'POST' && (request.postData() || '').includes('SLOW_TEST')
    ));
    const logoutRaceResponse = page.waitForResponse((response) => (
      response.url().includes('/admin/api/providers/') && response.url().endsWith('/test')
      && response.request().method() === 'POST' && (response.request().postData() || '').includes('SLOW_TEST')
    ));
    await page.click('[data-testid="test-provider-btn"]');
    await logoutRaceStarted;
    let releaseLogoutRequest;
    const logoutGate = new Promise((resolve) => { releaseLogoutRequest = resolve; });
    let logoutRouteSeenResolve;
    const logoutRouteSeen = new Promise((resolve) => { logoutRouteSeenResolve = resolve; });
    let logoutRouteDoneResolve;
    const logoutRouteDone = new Promise((resolve) => { logoutRouteDoneResolve = resolve; });
    const logoutHandler = async (route) => {
      if (route.request().method() !== 'POST') {
        await route.continue();
        return;
      }
      logoutRouteSeenResolve();
      await logoutGate;
      await route.continue();
      logoutRouteDoneResolve();
    };
    await page.route('**/admin/api/logout', logoutHandler);
    const finalLogoutResponsePromise = page.waitForResponse((response) => (
      response.url().endsWith('/admin/api/logout') && response.request().method() === 'POST'
    ));
    await page.click('[data-testid="logout-btn"]');
    await logoutRouteSeen;
    const logoutRaceSlow = await logoutRaceResponse;
    assert.equal(logoutRaceSlow.status(), 200);
    await new Promise((resolve) => setTimeout(resolve, 150));
    assert.equal(await page.locator('[data-testid="provider-test-result"]').isVisible(), false);
    assert.ok(!(await page.locator('[data-testid="provider-editor"]').innerText()).includes('测试失败'));
    releaseLogoutRequest();
    await logoutRouteDone;
    await page.unroute('**/admin/api/logout', logoutHandler);
    const finalLogoutResponse = await finalLogoutResponsePromise;
    assert.equal(finalLogoutResponse.status(), 200);
    await page.locator('#login-view').waitFor({ state: 'visible' });
    await waitContains(page, '#login-notice', '已安全退出');
    assert.equal(await page.locator('#workspace-view').isVisible(), false);
    assert.equal(await page.locator('#workspace-view').textContent(), '');
    const afterLogout = await page.evaluate(async () => {
      const response = await fetch('/admin/api/providers');
      return { status: response.status, body: await response.text() };
    });
    assert.equal(afterLogout.status, 401);
    assert.ok(!(await page.content()).includes('E2E Provider'));
    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('#login-view').waitFor({ state: 'visible' });
    assert.equal(await page.locator('#workspace-view').isVisible(), false);
    await page.close();

    // 错误口令限流（独立 IP 头，不影响主会话）：第 6 次返回 429 且 UI 友好提示。
    const rateContext = await browser.newContext({ viewport: { width: 390, height: 844 } });
    const ratePage = await rateContext.newPage();
    await ratePage.setExtraHTTPHeaders({ 'X-Forwarded-For': '203.0.113.77' });
    await ratePage.goto(`${mainBase}/admin/providers`, { waitUntil: 'domcontentloaded' });
    await ratePage.locator('#login-view').waitFor({ state: 'visible' });
    for (let attempt = 0; attempt < 5; attempt += 1) {
      await ratePage.fill('#login-form input', `wrong-rate-${attempt}`);
      const [response] = await Promise.all([
        ratePage.waitForResponse((res) => res.url().endsWith('/admin/api/login') && res.request().method() === 'POST'),
        ratePage.click('#login-submit'),
      ]);
      assert.equal(response.status(), 401);
      await waitContains(ratePage, '#login-error', '口令不正确');
    }
    await ratePage.fill('#login-form input', 'wrong-rate-final');
    const [limitedResponse] = await Promise.all([
      ratePage.waitForResponse((res) => res.url().endsWith('/admin/api/login') && res.request().method() === 'POST'),
      ratePage.click('#login-submit'),
    ]);
    assert.equal(limitedResponse.status(), 429);
    const retryAfter = Number.parseInt(limitedResponse.headers()['retry-after'] || '', 10);
    assert.ok(retryAfter > 0, `Retry-After 无效: ${limitedResponse.headers()['retry-after']}`);
    await waitContains(ratePage, '#login-error', '尝试次数过多');
    assert.equal(await ratePage.locator('#workspace-view').isVisible(), false);
    await rateContext.close();

    // 管理员未配置（404）时页面仍可加载登录壳，但 API 全部 404 且无数据。
    const disabledContext = await browser.newContext({ viewport: { width: 390, height: 844 } });
    const disabledPage = await disabledContext.newPage();
    await disabledPage.goto(`${disabledBase}/admin/providers`, { waitUntil: 'domcontentloaded' });
    await disabledPage.locator('#login-view').waitFor({ state: 'visible' });
    await waitContains(disabledPage, '#login-notice', '管理功能未启用');
    assert.equal(await disabledPage.locator('#workspace-view').isVisible(), false);
    const disabledApis = await disabledPage.evaluate(async () => {
      const session = await fetch('/admin/api/session');
      const providers = await fetch('/admin/api/providers');
      return { session: session.status, providers: providers.status };
    });
    assert.equal(disabledApis.session, 404);
    assert.equal(disabledApis.providers, 404);
    await disabledPage.fill('#login-form input', 'anything');
    const [disabledLogin] = await Promise.all([
      disabledPage.waitForResponse((response) => response.url().endsWith('/admin/api/login') && response.request().method() === 'POST'),
      disabledPage.click('#login-submit'),
    ]);
    assert.equal(disabledLogin.status(), 404);
    await waitContains(disabledPage, '#login-error', '管理功能未启用');
    assert.ok(!(await disabledPage.content()).includes('Legacy Translate'));
    await disabledContext.close();

    // Provider 存储不可用（缺少有效 PROVIDER_CONFIG_KEY）时页面与链路测试均给出友好提示。
    const unavailableContext = await browser.newContext({ viewport: { width: 390, height: 844 } });
    const unavailablePage = await unavailableContext.newPage();
    await unavailablePage.goto(`${unavailableBase}/admin/providers`, { waitUntil: 'domcontentloaded' });
    await unavailablePage.locator('#login-view').waitFor({ state: 'visible' });
    await waitContains(unavailablePage, '#login-notice', 'PROVIDER_CONFIG_KEY');
    await unavailablePage.fill('#login-form input', adminPassword);
    const [unavailableLogin] = await Promise.all([
      unavailablePage.waitForResponse((response) => response.url().endsWith('/admin/api/login') && response.request().method() === 'POST'),
      unavailablePage.click('#login-submit'),
    ]);
    assert.equal(unavailableLogin.status(), 200);
    await unavailablePage.locator('#workspace-view').waitFor({ state: 'visible' });
    await waitContains(unavailablePage, '[data-testid="workspace-error"]', 'PROVIDER_CONFIG_KEY');
    assert.ok((await unavailablePage.locator('[data-testid="workspace-error"]').innerText()).includes('STORE_KEY_MISSING'));
    const [unavailableChainResponse] = await Promise.all([
      unavailablePage.waitForResponse((response) => response.url().endsWith('/admin/api/chain/test') && response.request().method() === 'POST'),
      unavailablePage.click('[data-testid="chain-test-btn"]'),
    ]);
    assert.equal(unavailableChainResponse.status(), 503);
    const unavailableChainData = JSON.parse(await unavailableChainResponse.text());
    assert.equal(unavailableChainData.error.code, 'STORE_KEY_MISSING');
    await waitContains(unavailablePage, '[data-testid="chain-test-result"]', 'STORE_KEY_MISSING');
    const unavailableChainText = await unavailablePage.locator('[data-testid="chain-test-result"]').innerText();
    assert.ok(unavailableChainText.includes('PROVIDER_CONFIG_KEY'));
    assert.ok(!unavailableChainText.includes('暂未接入'));
    assert.ok(!unavailableChainText.includes(seedKey) && !unavailableChainText.includes(providerKey));
    await unavailableContext.close();

    // 响应体、请求、DOM、日志与 mock 都不得泄漏 Provider 密钥/上游原始响应。
    await flushResponses();
    for (const response of capturedResponses) {
      assert.ok(!response.text.includes(seedKey), `响应泄漏旧密钥: ${response.url}`);
      assert.ok(!response.text.includes(providerKey), `响应泄漏新密钥: ${response.url}`);
      assert.ok(!response.text.includes(draftOverrideKey), `响应泄漏草稿密钥: ${response.url}`);
      assert.ok(!response.text.includes('upstream-secret-body'), `响应泄漏上游失败响应: ${response.url}`);
      assert.ok(!response.text.includes('upstream-models-secret-body'), `响应泄漏模型上游失败响应: ${response.url}`);
    }
    for (const request of capturedRequests) {
      assert.ok(!request.url.includes(seedKey) && !request.url.includes(providerKey) && !request.url.includes(draftOverrideKey), 'URL 不应包含密钥');
      assert.ok(!request.body.includes(seedKey), '旧密钥不应出现在任何请求体');
    }
    const keyBearingRequests = capturedRequests.filter((item) => item.body.includes(providerKey));
    assert.equal(keyBearingRequests.length, 3, '新密钥只应通过未保存拉取/测试与首次保存 PUT 发送');
    const keyBearingKinds = keyBearingRequests.map((item) => {
      if (item.method === 'PUT' && item.url.endsWith('/admin/api/providers')) return 'PUT save';
      if (item.method === 'POST' && item.url.endsWith('/models')) return 'POST models';
      if (item.method === 'POST' && item.url.endsWith('/test')) return 'POST test';
      return `${item.method} ${item.url}`;
    }).sort();
    assert.deepEqual(keyBearingKinds, ['POST models', 'POST test', 'PUT save']);
    for (const item of keyBearingRequests) {
      const input = JSON.parse(item.body);
      if (item.method === 'PUT') {
        assert.ok(Array.isArray(input.providers) && input.providers.some((provider) => provider.api_key === providerKey),
          'PUT 保存应显式发送 provider 的 api_key');
      } else {
        assert.equal(input.api_key, providerKey, `密钥仅在显式 api_key 字段发送: ${item.method} ${item.url}`);
      }
    }
    const overrideKeyRequests = capturedRequests.filter((item) => item.body.includes(draftOverrideKey));
    assert.ok(overrideKeyRequests.length >= 4, '草稿密钥应通过未保存模型拉取与测试请求发送');
    for (const item of overrideKeyRequests) {
      assert.equal(item.method, 'POST');
      assert.ok(item.url.endsWith('/models') || item.url.endsWith('/test'), `草稿密钥不应发送到其他接口: ${item.url}`);
      assert.equal(JSON.parse(item.body).api_key, draftOverrideKey);
    }
    for (const line of [...pageErrors, ...consoleLines]) {
      assert.ok(!line.includes(seedKey) && !line.includes(providerKey) && !line.includes(draftOverrideKey), '浏览器日志/错误不应包含密钥');
    }
    assert.deepEqual(pageErrors, []);
    for (const logs of [mainServer.logs(), disabledServer.logs(), unavailableServer.logs()]) {
      assert.ok(!logs.includes(seedKey), '服务端日志泄漏旧密钥');
      assert.ok(!logs.includes(providerKey), '服务端日志泄漏新密钥');
      assert.ok(!logs.includes(draftOverrideKey), '服务端日志泄漏草稿密钥');
      assert.ok(!logs.includes('upstream-secret-body'), '服务端日志泄漏上游原始响应');
      assert.ok(!logs.includes('upstream-models-secret-body'), '服务端日志泄漏模型上游原始响应');
    }
    assert.ok(fs.existsSync(path.join(shotDir, 'desktop-1440.png')));
    assert.ok(fs.existsSync(path.join(shotDir, 'mobile-390.png')));
    console.log('admin-providers E2E 全部通过');
  }
} catch (error) {
  console.error(`admin-providers E2E 失败：${error?.stack || error}`);
  process.exitCode = 1;
} finally {
  if (browser) await browser.close().catch(() => {});
  await stopProcess(mainServer?.proc);
  await stopProcess(disabledServer?.proc);
  await stopProcess(unavailableServer?.proc);
  if (providerMock) await closeServer(providerMock.server);
  fs.rmSync(tempDir, { recursive: true, force: true });
}
