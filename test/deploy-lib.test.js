// 部署脚本工具测试：打包清单、Provider 迁移/S3 签名、build 标识与 webhook 开关。
import assert from 'node:assert/strict';
import { test } from 'node:test';
import fs from 'node:fs';
import os from 'node:os';
import { createCipheriv } from 'node:crypto';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { createCloadyClient } from '../scripts/deploy-api.mjs';
import { runRelease } from '../scripts/deploy.mjs';
import { configureManagedWebhook, deliverReleaseNotice, incrementalReleaseNotes, privateNoticeRecipient,
  reconcileNoticeReceipt, releaseNotice, telegramReleaseCall, verifyPrivateNoticeRecipient } from '../scripts/release-notice.mjs';
import {
  acquireDeployLock, changelogUnreleased, classifyDeployFrame, clipReleaseNotes, collectCommittedPackage, collectPackageFiles, createS3VolumeClient, identifyPatchedDeploy,
  DEFAULT_PROVIDER_STORE_PATH, dropPendingUpdatesEnabled, findProviderVolume, formatVersionFailure, goBuildId, hashPackageFiles, needsCurrentSourceDeploy,
  normalizeContainerPath, packageInclude, planDeployAction, planProviderMigration, providerBackupEntries, providerStoreWithinMount,
  providerVolumeObjectKey, readProviderBackup, requireProviderBackupFiles, resolveEffectiveBotToken, resolveProviderMigrationPaths, selectDeployTarget,
  MAX_PROVIDER_BACKUP_BYTES, resolveProviderStorePath, restoreProviderBackup, sha256Hex, signS3Request,
  validateCloadyApi, verifyProviderBackup, verifyProviderBackupContents, verifyRollbackTarget,
} from '../scripts/deploy-lib.mjs';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');

test('部署 token 优先使用本地轮换值', () => {
  assert.equal(resolveEffectiveBotToken(' new-token ', 'old-token'), 'new-token');
  assert.equal(resolveEffectiveBotToken('', 'old-token'), 'old-token');
  assert.equal(resolveEffectiveBotToken('   ', ''), '');
});

test('部署锁阻止并发执行且只由当前所有者释放', () => {
  const tempRoot = path.join(ROOT, '.local');
  fs.mkdirSync(tempRoot, { recursive: true });
  const dir = fs.mkdtempSync(path.join(tempRoot, 'xpost-lock-'));
  const lock = path.join(dir, 'deploy.lock');
  const release = acquireDeployLock(lock);
  assert.throws(() => acquireDeployLock(lock), /已有部署锁/);
  release();
  assert.equal(fs.existsSync(lock), false);

  const releaseOldOwner = acquireDeployLock(lock);
  fs.rmSync(lock, { recursive: true, force: true });
  const releaseReplacement = acquireDeployLock(lock);
  releaseOldOwner();
  assert.throws(() => acquireDeployLock(lock), /已有部署锁/);
  assert.equal(fs.readdirSync(lock).length, 1, 'old release removed the replacement owner');
  releaseReplacement();
  assert.equal(fs.existsSync(lock), false);

  fs.mkdirSync(lock);
  fs.writeFileSync(path.join(lock, 'stale-owner.json'), JSON.stringify({ pid: 999999, createdAt: new Date(0).toISOString() }));
  assert.throws(() => acquireDeployLock(lock), /已有部署锁/);
  fs.rmSync(lock, { recursive: true, force: true }); // operator confirms no deployment is running
  const releaseAfterManualCleanup = acquireDeployLock(lock);
  releaseAfterManualCleanup();
  fs.rmSync(dir, { recursive: true, force: true });
});

test('部署脚本仅在显式开关下丢弃待处理更新', () => {
  assert.equal(dropPendingUpdatesEnabled({}), false);
  assert.equal(dropPendingUpdatesEnabled({ CLOADY_DROP_PENDING_UPDATES: '0' }), false);
  assert.equal(dropPendingUpdatesEnabled({ CLOADY_DROP_PENDING_UPDATES: '' }), false);
  assert.equal(dropPendingUpdatesEnabled({ CLOADY_DROP_PENDING_UPDATES: '1' }), true);
  assert.equal(dropPendingUpdatesEnabled({ CLOADY_DROP_PENDING_UPDATES: 'true' }), true);
});

test('部署 include 打包断言包含运行时、字体与 compose 持久卷且不包含 server.js/lib', () => {
  const files = collectPackageFiles(ROOT, packageInclude());
  for (const file of [
    'Dockerfile', 'docker-compose.yml', 'go/go.mod', 'go/cmd/xpostd/main.go', 'public/index.html',
    'assets/fonts/PingFangSC-Medium.ttf', 'assets/fonts/PingFangSC-Semibold.ttf',
    'assets/fonts/NotoEmoji-Regular.ttf',
  ]) {
    assert.ok(file in files, `Go 部署包缺少 ${file}`);
  }
  assert.match(new TextDecoder().decode(files['docker-compose.yml']), /xpost-provider-data:\/data/);
  const dockerfile = new TextDecoder().decode(files['Dockerfile']);
  assert.match(dockerfile, /chown 65532:65532 \/out\/data/);
  assert.match(dockerfile, /--chown=65532:65532 \/out\/data \/data/);
  assert.ok(!('server.js' in files), '部署包不应包含 server.js');
  assert.ok(!Object.keys(files).some((name) => name.startsWith('lib/')), '部署包不应包含 lib/');
  assert.ok(!('CHANGELOG.md' in files), 'CHANGELOG.md 不应进入部署包（build 号不受文档影响）');
});

test('部署包拒绝符号链接和仓库外路径', () => {
  const tempRoot = fs.mkdtempSync(path.join(ROOT, '.local', 'xpost-package-'));
  const outsideRoot = fs.mkdtempSync(path.join(ROOT, '.local', 'xpost-outside-'));
  const outsideFile = path.join(outsideRoot, 'secret.txt');
  const link = path.join(tempRoot, 'linked.txt');
  fs.writeFileSync(outsideFile, 'must not be read');
  try {
    fs.symlinkSync(outsideFile, link, 'file');
    assert.throws(
      () => collectPackageFiles(tempRoot, ['linked.txt']),
      /symbolic link|outside repository root/,
    );
    assert.throws(
      () => collectPackageFiles(tempRoot, [outsideFile]),
      /outside repository root/,
    );
  } finally {
    fs.rmSync(tempRoot, { recursive: true, force: true });
    fs.rmSync(outsideRoot, { recursive: true, force: true });
  }
});

test('CLOADY_API 只接受安全 HTTPS origin 和显式 allowlist', () => {
  assert.equal(validateCloadyApi('https://cloady.com/api'), 'https://cloady.com/api');
  assert.equal(
    validateCloadyApi('https://deploy.example.test/api', { allowlist: ['https://deploy.example.test'] }),
    'https://deploy.example.test/api',
  );
  for (const value of [
    'http://cloady.com/api',
    'https://user:pass@cloady.com/api',
    'https://cloady.com/api?token=secret',
    'https://cloady.com/api#token',
    'https://evil.example/api',
  ]) {
    assert.throws(() => validateCloadyApi(value), /HTTPS|allowlist|userinfo|query|fragment/);
  }
  assert.throws(
    () => validateCloadyApi('https://evil.example/api', { allowlist: ['http://evil.example'] }),
    /HTTPS/,
  );
});

test('provider 持久卷路径、挂载映射与卷选择规则', () => {
  assert.equal(DEFAULT_PROVIDER_STORE_PATH, '/data/providers.json');
  assert.equal(resolveProviderStorePath({}, {}), DEFAULT_PROVIDER_STORE_PATH);
  assert.equal(
    resolveProviderStorePath(
      { PROVIDER_STORE_PATH: ' /data/custom/config.json ' },
      { PROVIDER_STORE_PATH: '/data/other.json' },
    ),
    '/data/custom/config.json',
  );
  assert.equal(resolveProviderStorePath({}, { PROVIDER_STORE_PATH: '/data/env.json' }), '/data/env.json');
  assert.equal(resolveProviderStorePath({}, { PROVIDER_STORE_PATH: 'relative.json' }), 'relative.json');
  assert.equal(normalizeContainerPath('/data//nested/../providers.json'), '/data/providers.json');
  assert.equal(providerStoreWithinMount('/data/providers.json'), true);
  assert.equal(providerStoreWithinMount('/data'), false);
  assert.equal(providerStoreWithinMount('/app/data/providers.json'), false);
  assert.equal(providerVolumeObjectKey('/', '/data/providers.json'), 'data/providers.json');
  assert.equal(providerVolumeObjectKey('/data', '/data/providers.json'), 'providers.json');
  assert.equal(providerVolumeObjectKey('/data', '/data/nested/config.json'), 'nested/config.json');
  assert.equal(providerVolumeObjectKey('/other', '/data/providers.json'), null);

  const serviceVolume = { kind: 'service', name: 'app', mountPath: '/', component: 'app' };
  const dataVolume = { kind: 'volume', name: 'xpost-provider-data', mountPath: '/data', component: 'app' };
  assert.equal(findProviderVolume([serviceVolume, dataVolume], '/data/providers.json').kind, 'volume');
  assert.equal(findProviderVolume([serviceVolume], '/data/providers.json').kind, 'service');
  assert.equal(findProviderVolume([serviceVolume], '/data/providers.json', { requirePersistent: true }), null);
  assert.deepEqual(
    providerBackupEntries(dataVolume, '/data/providers.json').map(({ role, filename, objectKey }) => ({
      role, filename, objectKey,
    })),
    [
      { role: 'primary', filename: 'providers.json', objectKey: 'providers.json' },
      { role: 'backup', filename: 'providers.json.bak', objectKey: 'providers.json.bak' },
    ],
  );
});


test('upload 应用始终原地更新并保留 provider 卷', () => {
  assert.deepEqual(planDeployAction(), { action: 'create', inPlace: false, retainProviderVolume: false, triggerDeploy: false });
  assert.deepEqual(
    planDeployAction({ existing: { source: { type: 'upload' } }, replace: false }),
    { action: 'update-in-place', inPlace: true, retainProviderVolume: true, triggerDeploy: false },
  );
  assert.deepEqual(
    planDeployAction({ existing: { source: { type: 'upload' } }, replace: true }),
    { action: 'update-in-place', inPlace: true, retainProviderVolume: true, triggerDeploy: false },
  );
  assert.equal(planDeployAction({ existing: { source: { type: 'git' } } }).action, 'git-redeploy');
  assert.equal(planDeployAction({ existing: { source: { type: 'other' } } }).action, 'reject-existing');
  const retained = planProviderMigration({
    values: {}, env: {}, existing: true, inPlace: true,
    volumes: [{ kind: 'volume', name: 'xpost-provider-data', mountPath: '/data' }],
    composeIncluded: true,
  });
  assert.equal(retained.ok, true);
  assert.equal(retained.backupEntries.length, 0);

  assert.deepEqual(classifyDeployFrame({ deploy: { id: 'old', status: 'live' } }, 'new'), {
    terminal: false, ok: false, reason: 'different-deploy', id: 'old', status: 'live',
  });
  assert.equal(classifyDeployFrame({ deploy: { id: 'new', status: 'building' } }, 'new').terminal, false);
  assert.deepEqual(classifyDeployFrame({ deploy: { id: 'new', status: 'live' } }, 'new'), {
    terminal: true, ok: true, reason: 'succeeded', id: 'new', status: 'live',
  });
  assert.deepEqual(classifyDeployFrame({ deploy: { id: 'new', status: 'failed' } }, 'new'), {
    terminal: true, ok: false, reason: 'failed', id: 'new', status: 'failed',
  });
  assert.equal(classifyDeployFrame({ deploy: { id: 'new', status: 'running' } }, 'new').terminal, false);
  const oldDeploy = { id: 'old', status: 'live', updatedAt: '2026-12-28T00:00:00Z' };
  assert.equal(identifyPatchedDeploy({
    before: { deploy: oldDeploy }, after: { deploy: oldDeploy },
  }), null);
  assert.deepEqual(identifyPatchedDeploy({
    before: { deploy: oldDeploy },
    after: { deploy: { ...oldDeploy, updatedAt: '2026-12-28T00:01:00Z', status: 'building' } },
  }), { ...oldDeploy, updatedAt: '2026-12-28T00:01:00Z', status: 'building' });
  assert.deepEqual(identifyPatchedDeploy({
    before: { deploy: oldDeploy },
    after: { deploy: { id: 'new', status: 'building' } },
  }), { id: 'new', status: 'building' });
  assert.deepEqual(identifyPatchedDeploy({
    before: { deploy: oldDeploy }, after: { deploy: oldDeploy },
    patchResponse: { deploy: { id: 'patched', status: 'building' } },
  }), { id: 'patched', status: 'building' });
  assert.equal(identifyPatchedDeploy({ after: { deploy: { id: 'unknown', status: 'live' } } }), null);
  assert.equal(identifyPatchedDeploy({
    before: { deploy: oldDeploy },
    after: { deploy: oldDeploy },
    patchResponse: { id: 'app-id', status: 'running', source: { type: 'upload', uploadId: 'new-upload' } },
  }), null);
  assert.equal(
    formatVersionFailure({ targetBuild: 'go-new', onlineBuild: 'go-old', deployId: 'd1', deployStatus: 'failed' }),
    '版本校验失败：目标 build=go-new，线上 build=go-old，deploy id=d1 status=failed',
  );
});

test('existing upload 变量更新后的 current-source deploy 策略', () => {
  assert.equal(needsCurrentSourceDeploy({ onlineBuild: 'go-new', targetBuild: 'go-new', currentSourceChanged: true }), false);
  assert.equal(needsCurrentSourceDeploy({ onlineBuild: 'go-old', targetBuild: 'go-new', currentSourceChanged: true }), true);
  assert.equal(needsCurrentSourceDeploy({ onlineBuild: '', targetBuild: 'go-new', currentSourceChanged: true }), true);
  assert.equal(needsCurrentSourceDeploy({ onlineBuild: 'go-new', targetBuild: 'go-new', currentSourceChanged: false }), false);

  assert.deepEqual(selectDeployTarget({ response: { deploy: { id: 'target', status: 'building' } } }), {
    id: 'target', status: 'building',
  });
  assert.deepEqual(selectDeployTarget({ response: { deployId: 'target-2', status: 'building' } }), {
    id: 'target-2', status: 'building',
  });
  assert.equal(selectDeployTarget({
    before: { deploy: { id: 'old', status: 'live', updatedAt: '2026-12-28T00:00:00Z' } },
    after: { deploy: { id: 'new', status: 'building' } },
  }).id, 'new');
  assert.equal(classifyDeployFrame({ deploy: { id: 'target', status: 'live' } }, 'target').ok, true);
  assert.equal(classifyDeployFrame({ deploy: { id: 'target', status: 'failed' } }, 'target').ok, false);
});

test('旧应用默认路径与本地自定义路径分离迁移且 dry-run 计划一致', async () => {
  const serviceVolume = { kind: 'service', name: 'app', mountPath: '/', component: 'app' };
  const dataVolume = { kind: 'volume', name: 'xpost-provider-data', mountPath: '/data', component: 'app' };
  const env = { PROVIDER_STORE_PATH: '/data/custom/providers.json' };

  const paths = resolveProviderMigrationPaths({}, env);
  assert.equal(paths.priorStorePath, '/data/providers.json');
  assert.equal(paths.storePath, '/data/custom/providers.json');

  const plan = planProviderMigration({
    values: {}, env, existing: true, volumes: [serviceVolume], composeIncluded: true,
  });
  assert.equal(plan.backupStorePath, '/data/providers.json');
  assert.equal(plan.backupVolume.kind, 'service');
  assert.deepEqual(
    plan.backupEntries.map((entry) => entry.objectKey),
    ['data/providers.json', 'data/providers.json.bak'],
  );
  assert.equal(plan.storePath, '/data/custom/providers.json');
  assert.equal(plan.ok, true);

  const customPaths = resolveProviderMigrationPaths(
    { PROVIDER_STORE_PATH: '/data/old/custom.json' },
    env,
  );
  assert.equal(customPaths.priorStorePath, '/data/old/custom.json');
  assert.equal(customPaths.storePath, '/data/old/custom.json');

  const fresh = planProviderMigration({ values: {}, env, existing: false, volumes: [], composeIncluded: true });
  assert.equal(fresh.backupStorePath, '/data/custom/providers.json');
  assert.equal(fresh.backupVolume, null);
  assert.equal(fresh.ok, true);

  const missing = planProviderMigration({
    values: {}, env, existing: true,
    volumes: [{ kind: 'service', name: 'app', mountPath: '/app' }],
    composeIncluded: true,
  });
  assert.equal(missing.backupVolume, null);
  assert.equal(missing.ok, false);

  const now = () => new Date('2026-12-20T05:00:00.000Z');
  const makeFetch = (objects) => async (url, options = {}) => {
    const key = new URL(url).pathname.split('/').slice(2).join('/');
    const method = options.method ?? 'GET';
    if (method === 'GET') {
      if (!objects.has(key)) return new Response('', { status: 404 });
      return new Response(objects.get(key), { status: 200 });
    }
    if (method === 'PUT') {
      objects.set(key, Buffer.from(options.body));
      return new Response(null, { status: 200 });
    }
    return new Response('', { status: 405 });
  };
  const getVolumeKeys = async (volume) => ({
    s3: {
      endpoint: 'https://s3.cloady.io', bucket: `bucket-${volume.name}`, region: 'auto',
      forcePathStyle: true, accessKeyId: 'AK', secretAccessKey: 'SK',
    },
  });
  const oldObjects = new Map([['data/providers.json', Buffer.from('old-default-encrypted')]]);
  const backup = await readProviderBackup({
    volumes: [serviceVolume],
    storePath: plan.backupStorePath,
    getVolumeKeys,
    fetchImpl: makeFetch(oldObjects),
    now,
  });
  assert.equal(backup.entries.length, 1);
  assert.equal(backup.entries[0].sourceKey, 'data/providers.json');

  const newObjects = new Map();
  const restored = await restoreProviderBackup({
    volumes: [dataVolume],
    storePath: plan.storePath,
    entries: backup.entries,
    getVolumeKeys,
    fetchImpl: makeFetch(newObjects),
    now,
  });
  assert.equal(restored.written.length, 1);
  assert.equal(restored.written[0].objectKey, 'custom/providers.json');
  assert.deepEqual(newObjects.get('custom/providers.json'), Buffer.from('old-default-encrypted'));
  assert.throws(() => requireProviderBackupFiles([]), /旧卷没有找到 provider 配置文件/);
  assert.deepEqual(requireProviderBackupFiles([], { allowEmpty: true }), []);
  assert.equal(requireProviderBackupFiles([{ role: 'primary' }]).length, 1);

  await assert.rejects(
    () => readProviderBackup({
      volumes: [serviceVolume],
      storePath: plan.backupStorePath,
      getVolumeKeys,
      fetchImpl: async () => { throw new Error('s3 unavailable'); },
      now,
    }),
    /^Error: S3 GET 请求未完成$/,
  );
});

test('Cloady 卷 S3 SigV4 签名与读写客户端', async () => {
  const s3 = {
    endpoint: 'https://s3.cloady.io', bucket: 'bucket-1', region: 'auto',
    forcePathStyle: true, accessKeyId: 'AKIATEST', secretAccessKey: 'SECRETKEY',
  };
  const now = new Date('2026-12-20T05:00:00.000Z');
  const signed = signS3Request({
    s3, method: 'GET', key: 'data/providers.json',
    query: { prefix: 'data/', 'list-type': '2', x: 'a b' }, now,
  });
  assert.equal(
    signed.url,
    'https://s3.cloady.io/bucket-1/data/providers.json?list-type=2&prefix=data%2F&x=a%20b',
  );
  assert.equal(signed.headers['x-amz-date'], '20261220T050000Z');
  assert.equal(signed.headers['x-amz-content-sha256'], sha256Hex(Buffer.alloc(0)));
  assert.match(
    signed.headers.authorization,
    /^AWS4-HMAC-SHA256 Credential=AKIATEST\/20261220\/auto\/s3\/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=[0-9a-f]{64}$/,
  );
  assert.ok(!JSON.stringify(signed).includes('SECRETKEY'));
  assert.throws(
    () => signS3Request({ s3: { ...s3, endpoint: 'http://s3.cloady.io' } }),
    /HTTPS/,
  );
  const put = signS3Request({ s3, method: 'PUT', key: 'providers.json', body: Buffer.from('payload'), now });
  assert.equal(put.headers['x-amz-content-sha256'], sha256Hex(Buffer.from('payload')));

  const objects = new Map([['providers.json', Buffer.from('encrypted')]]);
  const requests = [];
  const fetchImpl = async (url, options = {}) => {
    requests.push({ url, options });
    const key = new URL(url).pathname.replace(/^\/bucket-1\//, '');
    const method = options.method ?? 'GET';
    if (method === 'GET') {
      if (!objects.has(key)) return new Response('', { status: 404 });
      return new Response(objects.get(key), { status: 200 });
    }
    if (method === 'PUT') {
      objects.set(key, Buffer.from(options.body));
      return new Response(null, { status: 200 });
    }
    return new Response('', { status: 405 });
  };
  const client = createS3VolumeClient(s3, { fetchImpl, now: () => now });
  assert.deepEqual(await client.getObject('providers.json'), Buffer.from('encrypted'));
  assert.equal(await client.getObject('missing.json'), null);
  await client.putObject('providers.json.bak', Buffer.from('backup'));
  assert.deepEqual(objects.get('providers.json.bak'), Buffer.from('backup'));
  assert.match(requests[0].options.headers.authorization, /^AWS4-HMAC-SHA256 Credential=AKIATEST\//);
});

test('--replace provider 配置可跨卷挂载备份、恢复并通过健康校验', async () => {
  const now = () => new Date('2026-12-20T05:00:00.000Z');
  const serviceVolume = { kind: 'service', name: 'app', mountPath: '/', component: 'app' };
  const dataVolume = { kind: 'volume', name: 'xpost-provider-data', mountPath: '/data', component: 'app' };
  const makeFetch = (objects) => async (url, options = {}) => {
    const key = new URL(url).pathname.split('/').slice(2).join('/');
    const method = options.method ?? 'GET';
    if (method === 'GET') {
      if (!objects.has(key)) return new Response('', { status: 404 });
      return new Response(objects.get(key), { status: 200 });
    }
    if (method === 'PUT') {
      objects.set(key, Buffer.from(options.body));
      return new Response(null, { status: 200 });
    }
    return new Response('', { status: 405 });
  };
  const keyRequests = [];
  const getVolumeKeys = async (volume) => {
    keyRequests.push(`${volume.kind}/${volume.name}`);
    return {
      s3: {
        endpoint: 'https://s3.cloady.io', bucket: `bucket-${volume.name}`, region: 'auto',
        forcePathStyle: true, accessKeyId: 'AK', secretAccessKey: 'SK',
      },
    };
  };

  const oldObjects = new Map([
    ['providers.json', Buffer.from('encrypted-primary')],
    ['providers.json.bak', Buffer.from('encrypted-backup')],
  ]);
  const backup = await readProviderBackup({
    volumes: [serviceVolume, dataVolume],
    storePath: '/data/providers.json',
    getVolumeKeys,
    fetchImpl: makeFetch(oldObjects),
    now,
  });
  assert.equal(backup.volume.kind, 'volume');
  assert.deepEqual(backup.entries.map((entry) => entry.role), ['primary', 'backup']);
  assert.equal(backup.entries[0].sha256, sha256Hex(Buffer.from('encrypted-primary')));

  const restoredObjects = new Map();
  const restored = await restoreProviderBackup({
    volumes: [serviceVolume, dataVolume],
    storePath: '/data/providers.json',
    entries: backup.entries,
    getVolumeKeys,
    fetchImpl: makeFetch(restoredObjects),
    now,
  });
  assert.equal(restored.written.length, 2);
  assert.deepEqual(restoredObjects.get('providers.json'), Buffer.from('encrypted-primary'));
  assert.deepEqual(restoredObjects.get('providers.json.bak'), Buffer.from('encrypted-backup'));

  const verified = await verifyProviderBackup({
    volumes: [serviceVolume, dataVolume],
    storePath: '/data/providers.json',
    expected: backup.entries,
    getVolumeKeys,
    fetchImpl: makeFetch(restoredObjects),
    now,
  });
  assert.equal(verified.verified.length, 2);
  assert.equal(verified.verified[0].objectKey, 'providers.json');

  await assert.rejects(
    () => restoreProviderBackup({
      volumes: [serviceVolume],
      storePath: '/data/providers.json',
      entries: backup.entries,
      getVolumeKeys,
      fetchImpl: makeFetch(restoredObjects),
      now,
    }),
    /持久卷/,
  );

  // Old app created before compose had a service filesystem mounted at "/".
  const legacyObjects = new Map([['data/providers.json', Buffer.from('legacy-encrypted')]]);
  const legacy = await readProviderBackup({
    volumes: [serviceVolume],
    storePath: '/data/providers.json',
    getVolumeKeys,
    fetchImpl: makeFetch(legacyObjects),
    now,
  });
  assert.equal(legacy.volume.kind, 'service');
  assert.equal(legacy.entries.length, 1);
  assert.equal(legacy.entries[0].sourceKey, 'data/providers.json');
  assert.deepEqual(legacy.entries[0].bytes, Buffer.from('legacy-encrypted'));
  assert.ok(keyRequests.includes('volume/xpost-provider-data'));
  assert.ok(keyRequests.includes('service/app'));
});

test('Go build 标识来自稳定的打包内容哈希', () => {
  const files = {
    'go/main.go': new TextEncoder().encode('package main'),
    'public/tweet.js': new TextEncoder().encode('const version = 1;'),
  };
  const first = goBuildId(files, '');
  assert.match(first, /^go-[0-9a-f]{12}$/);
  assert.equal(hashPackageFiles(files), hashPackageFiles({ ...files }));
  assert.equal(goBuildId({ ...files }, ''), first);
  assert.notEqual(goBuildId({ ...files, 'go/main.go': new TextEncoder().encode('package main ') }, ''), first);
  assert.notEqual(goBuildId({ ...files, 'public/tweet.js': new TextEncoder().encode('const version = 2;') }, ''), first);
  assert.equal(goBuildId(files, 'custom-build'), 'custom-build');
  assert.equal(goBuildId(files, `x${'y'.repeat(63)}`), `x${'y'.repeat(63)}`);
  for (const invalid of ['v1.2.3+build', 'v1/2', 'bad build', 'x'.repeat(65), '非法']) {
    assert.throws(() => goBuildId(files, invalid), /BUILD_ID must be/);
  }
});

test('更新日志只解析顶部 Unreleased 段并支持多条与畸形输入', () => {
  const markdown = [
    '# XPost 更新日志',
    '',
    '## Unreleased',
    '',
    '- 第一条更新',
    '- 第二条更新',
    '',
    '## go-abc - 2026-12-22',
    '',
    '- 历史版本条目',
  ].join('\n');
  assert.equal(changelogUnreleased(markdown), '- 第一条更新\n- 第二条更新');
  assert.equal(changelogUnreleased(markdown.replace(/\n/g, '\r\n')), '- 第一条更新\n- 第二条更新');
  assert.equal(changelogUnreleased('## go-abc - 2026-12-22\n\n- 历史版本条目'), '');
  assert.equal(changelogUnreleased('## Unreleased\n\n## go-abc - 2026-12-22\n\n- 历史版本条目'), '');
  assert.equal(changelogUnreleased('## Unreleased\n\n- 只有一条\n'), '- 只有一条');
  assert.equal(changelogUnreleased('## Unreleased\n\n普通说明文字\n'), '');
  assert.equal(changelogUnreleased(''), '');
  assert.equal(changelogUnreleased(null), '');
  assert.equal(changelogUnreleased(undefined), '');
  assert.equal(changelogUnreleased('不是更新日志'), '');
});

test('更新说明超长时按完整条目截断并附提示', () => {
  const first = `- 第一条：${'甲'.repeat(40)}`;
  const second = `- 第二条：${'乙'.repeat(40)}`;
  const third = `- 第三条：${'丙'.repeat(40)}`;
  const text = [first, second, third].join('\n');
  assert.equal(clipReleaseNotes(text, [...text].length), text);
  assert.equal(clipReleaseNotes('', 3500), '');
  assert.equal(clipReleaseNotes(null, 3500), '');

  const notice = '\n…（更新说明过长，已按完整条目截断；完整内容见 CHANGELOG.md）';
  const limit = [...first].length + 1 + [...notice].length + 5;
  const clipped = clipReleaseNotes(text, limit);
  assert.equal(clipped, first + notice);
  assert.ok([...clipped].length <= limit);
  assert.ok(!clipped.includes(second));
  assert.ok(!clipped.includes(third));

  const tiny = clipReleaseNotes(text, 10);
  assert.ok([...tiny].length <= 10);
  assert.ok(!tiny.includes(first));
});

test('部署增量按上一次成功发布过滤，归档不会重发旧说明', () => {
  const previous = '## Unreleased\n\n- 上次已经通知\n\n## go-old - 2026-12-01\n\n- 历史说明\n';
  const current = [
    '## Unreleased', '- 第二条新功能', '- 上次已经通知',
    '## go-latest - 2026-12-29', '- 上次已经通知', '- 新修复',
    '## go-old - 2026-12-01', '- 历史说明文字校订',
  ].join('\n');
  assert.equal(incrementalReleaseNotes(current, previous), '- 第二条新功能\n- 新修复');
  assert.equal(incrementalReleaseNotes(previous, previous), '');
  const message = releaseNotice({ build: 'go-202', runID: 'run1', url: 'https://xpost.test', notes: incrementalReleaseNotes(current, previous) });
  assert.match(message, /本次更新：\n- 第二条新功能\n- 新修复$/);
  assert.doesNotMatch(message, /上次已经通知|历史说明/);
  assert.match(releaseNotice({build: 'go-202', runID: 'run2', url: 'https://xpost.test', notes: ''}), /本次重新部署无新增变更/);
});

test('只允许向已验证的用户私信并持有可核实回执', async () => {
  assert.throws(() => privateNoticeRecipient('-100000000', ''), /用户 ID/);
  await assert.rejects(verifyPrivateNoticeRecipient({ token: 'fake', chat: '12345', call: async () => ({ type: 'channel', id: 12345 }) }), /私信会话/);
  await verifyPrivateNoticeRecipient({ token: 'fake', chat: '12345', call: async () => ({ type: 'private', id: 12345 }) });
  let sends = 0;
  let disk;
  const args = { receipt: { status: 'pending', message: '本次增量', recipient: '12345', botID: '42' }, token: '42:synthetic', chat: '12345',
    save: state => { disk = state; }, call: async (_token, method, payload) => {
      assert.equal(disk.status, 'sending');
      assert.equal(method, 'sendMessage');
      assert.equal(payload.chat_id, '12345');
      assert.equal(payload.text, '本次增量');
      sends++;
      return { message_id: 7, chat: { type: 'private', id: 12345 } };
    } };
  assert.equal((await deliverReleaseNotice(args)).messageID, 7);
  await deliverReleaseNotice({ ...args, receipt: disk });
  assert.equal(sends, 1);
  await assert.rejects(deliverReleaseNotice({ ...args, call: async () => { throw Object.assign(new Error('超时'), {uncertain: true}); } }), /超时/);
  assert.equal(disk.status, 'sending');
  await assert.rejects(deliverReleaseNotice({ ...args, receipt: disk }), /回执未知/);
  assert.equal(sends, 1);
  await assert.rejects(deliverReleaseNotice({ ...args, token: '99:different' }), /不一致/);
  assert.throws(() => reconcileNoticeReceipt(disk, { confirmedMessageID: '12', confirmedNotSent: true }), /不能同时/);
  assert.throws(() => reconcileNoticeReceipt(disk, { confirmedMessageID: '0x07' }), /编号无效/);
  assert.equal(reconcileNoticeReceipt(disk, { confirmedMessageID: '7' }).messageID, 7);
  await assert.rejects(deliverReleaseNotice({ ...args, call: async () => ({ message_id: 8, chat: { id: '999', type: 'private' } }) }), /核对/);
  assert.equal(disk.status, 'sending');
  await assert.rejects(deliverReleaseNotice({ ...args, call: (token, method, payload) => telegramReleaseCall(token, method, payload,
    async () => Response.json({ ok: false, error_code: 403 }, { status: 403 })) }), { rejected: true });
  assert.equal(disk.status, 'pending');
});

test('平台写入回执不明时先复核生效结果，不重复发送写请求', async () => {
  let writes = 0;
  const api = createCloadyClient({ base: 'https://service.test/api', token: 'fake', pause: async () => {},
    fetchImpl: async (_url, init) => {
      assert.equal(init.redirect, 'error');
      writes++;
      throw new Error('synthetic network failure');
    },
  });
  const observed = await api('/deploy', { method: 'POST', reconcile: async () => ({ deploy: { id: 'observed' } }) });
  assert.equal(observed.deploy.id, 'observed');
  await assert.rejects(api('/deploy', { method: 'POST' }), { uncertain: true });
  await assert.rejects(api('/deploy', { method: 'POST', reconcile: async () => { throw new Error('read timeout'); } }), { uncertain: true });
  assert.equal(writes, 3);
});

test('平台清晰拒绝写入不重试，超量流式响应立即取消', async () => {
  let requests = 0;
  let canceled = false;
  const api = createCloadyClient({ base: 'https://cloady.test/api', token: 'fixture', pause: async () => {},
    fetchImpl: async (_url, options) => {
      requests++;
      if (options.method === 'POST') return new Response(null, { status: 403 });
      return new Response(new ReadableStream({
        pull: controller => controller.enqueue(new Uint8Array((2 << 20) + 1)),
        cancel: () => { canceled = true; },
      }));
    },
  });
  await assert.rejects(api('/deploy', { method: 'POST', reconcile: () => assert.fail('403 is not a committed write') }), { status: 403, uncertain: false });
  await assert.rejects(api('/deploy'), /无法确认/);
  assert.equal(requests, 4);
  assert.equal(canceled, true);
});

test('Guest 能力回执丢失只核对一次；禁用时实际订阅不包含 Guest', async () => {
  for (const guestEnabled of [true, false]) {
    let supported = false;
    let webhook;
    const methods = [];
    await configureManagedWebhook({ token: '42:synthetic', base: 'https://app.test', guestEnabled, dropPending: false,
      secret: 'synthetic', call: async (_token, method, payload) => {
        methods.push(method);
        if (method === 'getMe') return { supports_guest_queries: supported };
        if (method === 'setMySettings') {
          supported = payload.supports_guest_queries;
          throw Object.assign(new Error('lost response'), { uncertain: true });
        }
        if (method === 'setWebhook') webhook = payload;
        if (method === 'getWebhookInfo') return webhook;
      } });
    assert.deepEqual(methods, guestEnabled
      ? ['getMe', 'setMySettings', 'getMe', 'setWebhook', 'getWebhookInfo'] : ['setWebhook', 'getWebhookInfo']);
    assert.equal(webhook.allowed_updates.includes('guest_message'), guestEnabled);
    assert.equal(webhook.drop_pending_updates, false);
  }
});

const fixtureKey = Buffer.alloc(32, 43).toString('base64');
function encryptedProviderBackup(revision, providerCount) {
  const nonce = Buffer.alloc(12, revision);
  const cipher = createCipheriv('aes-256-gcm', Buffer.from(fixtureKey, 'base64'), nonce);
  cipher.setAAD(Buffer.from('xpost-provider-store\0v1\0schema=1'));
  const config = { schemaVersion: 1, revision, providers: Array.from({ length: providerCount }, (_, i) => ({
    id: `fixture${i}`, name: `Fixture ${i}`, enabled: true, base_url: 'https://provider.test/v1', model: 'fixture',
    api_key: 'synthetic-provider-credential', timeout_ms: 1000, max_attempts: 1, temperature: 0.2,
    created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z',
  })), groups: [] };
  const ciphertext = Buffer.concat([cipher.update(JSON.stringify(config)), cipher.final(), cipher.getAuthTag()]);
  return Buffer.from(JSON.stringify({ format: 'xpost-provider-store', version: 1, nonce: nonce.toString('base64'), ciphertext: ciphertext.toString('base64') }));
}

test('离线恢复验证实际认证加密；缺少主文件时核对 .bak 修订和 Provider 数量', async t => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'xpost-offline-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  const file = path.join(dir, 'providers.json');
  const previous = encryptedProviderBackup(3, 2);
  fs.writeFileSync(`${file}.bak`, previous);
  const logs = [];
  const args = { args: ['--verify-provider-backup'], env: { CLOADY_PROVIDER_BACKUP_FILE: file, PROVIDER_CONFIG_KEY: fixtureKey },
    fetchImpl: () => assert.fail('offline check reached the network'), output: event => logs.push(event) };
  await runRelease(args);
  assert.deepEqual(logs[0].entries, [{ role: 'primary', recovered: true, revision: 3, providerCount: 2,
    byteLength: previous.length, sha256: sha256Hex(previous) }]);
  assert.doesNotMatch(JSON.stringify(logs), /synthetic-provider-credential|ciphertext/);
  assert.equal(fs.existsSync(file), false);
  const encrypted = JSON.parse(previous);
  const tampered = Buffer.from(encrypted.ciphertext, 'base64');
  tampered[0] ^= 1;
  encrypted.ciphertext = tampered.toString('base64');
  assert.throws(() => verifyProviderBackupContents([{ role: 'primary', bytes: Buffer.from(JSON.stringify(encrypted)) }], fixtureKey), /无法用配置密钥读取/);
  await assert.rejects(runRelease({ ...args, env: { ...args.env, PROVIDER_CONFIG_KEY: Buffer.alloc(32).toString('base64') } }), /无法用配置密钥读取/);
  fs.writeFileSync(file, Buffer.alloc(MAX_PROVIDER_BACKUP_BYTES + 1));
  await assert.rejects(runRelease(args), /有界普通文件/);
  fs.rmSync(file);
  const recover = { ...args, args: ['--restore-provider-backup'] };
  await assert.rejects(runRelease(recover), /停止所有 Provider 写入实例/);
  recover.env = { ...args.env, CLOADY_CONFIRM_SINGLE_WRITER: '1' };
  await runRelease(recover);
  await assert.rejects(runRelease(recover), /未覆盖/);
  assert.deepEqual(fs.readFileSync(file), previous);
  assert.deepEqual(fs.readFileSync(`${file}.bak`), previous);
});

test('Provider 恢复写入回执丢失后按摘要复核，再运行时既不重复写也不覆盖不同对象', async () => {
  const volumes = [{ name: 'fixture', kind: 'volume', mountPath: '/data' }];
  const bytes = encryptedProviderBackup(1, 1);
  const options = { volumes, storePath: '/data/providers.json', entries: [{ role: 'primary', bytes }],
    getVolumeKeys: () => ({ s3: { endpoint: 'https://s3.test', bucket: 'fixture', accessKeyId: 'fixture', secretAccessKey: 'fixture' } }) };
  let stored;
  let writes = 0;
  const fetchImpl = async (_url, init) => {
    if (init.method === 'PUT') {
      writes++;
      stored = init.body;
      throw new Error('lost receipt');
    }
    return stored ? new Response(stored) : new Response(null, { status: 404 });
  };
  await restoreProviderBackup({ ...options, fetchImpl });
  await restoreProviderBackup({ ...options, fetchImpl });
  await assert.rejects(restoreProviderBackup({ ...options, fetchImpl,
    entries: [{ role: 'primary', bytes: encryptedProviderBackup(2, 1) }] }), /未覆盖/);
  assert.equal(writes, 1);
});

function releaseFixture(t, { patchOnly = true, deployFailure = false, loseNotice = false, staleVariables = false,
  unverifiedVolume = false, providerStoreAfter = null, providerBackupStatus = 404 } = {}) {
  const repo = fs.mkdtempSync(path.join(os.tmpdir(), 'xpost-release-'));
  t.after(() => fs.rmSync(repo, { recursive: true, force: true }));
  const write = (name, contents) => {
    const file = path.join(repo, name);
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file, contents);
  };
  const git = (...args) => execFileSync('git', ['-C', repo, ...args], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
  git('init', '-q');
  for (const file of packageInclude()) write(file === 'go' ? 'go/main.go' : file === 'public' ? 'public/index.html' : file,
    file === 'Dockerfile' ? 'FROM example.test/golang:1 AS build\n' : 'fixture\n');
  write('CHANGELOG.md', '## Unreleased\n- Already sent\n## old\n- Historical\n');
  const commit = name => {
    git('-c', 'core.autocrlf=false', 'add', '.');
    git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', name);
    return git('rev-parse', 'HEAD');
  };
  const previous = commit('previous');
  write('go/main.go', 'updated artifact\n');
  write('CHANGELOG.md', '## Unreleased\n- Already sent\n- New feature\n## next\n- Versioned fix\n## old\n- Editorial correction\n');
  const candidate = commit('reviewed candidate');
  git('update-ref', 'refs/remotes/origin/main', candidate);
  const digest = hashPackageFiles(collectCommittedPackage(repo, candidate));
  const scope = '/api/workspaces/fixture';
  const appRoute = `${scope}/apps/xpost`;
  const app = { name: 'xpost', slug: 'xpost', id: 'old-app', env: 'production', region: 'jpn1',
    source: { type: 'upload', uploadId: 'old-upload' }, endpoints: [{ protocol: 'http', url: 'https://app.test' }] };
  const vars = new Map();
  const set = (key, value, isSecret = false) => vars.set(key, { id: key, key, value, isSecret });
  set('DEPLOY_LOG_CHAT', '12345');
  set('DEPLOY_NOTES', 'Legacy startup notice');
  set('TELEGRAM_GUEST_QUERIES', 'off');
  set('XPOST_LAST_RELEASE_COMMIT', previous);
  const oldVersion = { build: 'old-build', sourceCommit: previous, startedAt: '2026-01-01T00:00:00Z' };
  let active = { id: 'old-deploy', status: 'live', source: { ...app.source } };
  const providerStore = unverifiedVolume
    ? { ready: true, source: 'file', revision: 6, providerCount: 2, configuredKeyCount: 2 }
    : null;
  let live = oldVersion;
  let elapsed = 0;
  let webhook;
  let restarts = 0;
  const events = [];
  const writes = [];
  const messages = [];
  const fetchImpl = async (address, init) => {
    assert.equal(init.redirect, 'error');
    const url = new URL(address);
    const { pathname } = url;
    const { method } = init;
    const body = init.body === undefined ? undefined : JSON.parse(init.body);
    const json = Response.json;
    if (url.hostname === 'app.test') {
      if (pathname === '/api/version') return json(live);
      if (pathname === '/api/health') return json({ build: live.build, ready: true,
        ...(providerStore ? { providerStore: restarts > 0 ? (providerStoreAfter ?? providerStore) : providerStore } : {}) });
    }
    if (url.hostname === 's3.test') return new Response(null, { status: providerBackupStatus });
    if (url.hostname === 'api.telegram.org') {
      const operation = pathname.split('/').at(-1);
      let result;
      if (operation === 'getChat') result = { id: 12345, type: 'private' };
      else if (operation === 'setWebhook') {
        assert.equal(live.webhookManaged, true);
        writes.push('webhook');
        webhook = body;
        result = true;
      } else if (operation === 'getWebhookInfo') result = webhook;
      else if (operation === 'sendMessage') {
        writes.push('notice');
        messages.push(body.text);
        assert.match(vars.get('XPOST_RELEASE_NOTICE_STATE').value, /:pending$/);
        if (loseNotice) throw new Error('fixture lost Telegram response');
        result = { message_id: 7, chat: { id: 12345, type: 'private' } };
      } else assert.fail(`unexpected Telegram operation: ${operation}`);
      return json({ ok: true, result });
    }
    assert.equal(url.hostname, 'cloady.test');
    if (method === 'GET') {
      if (pathname === scope) return json({ workspace: { services: [app] } });
      if (pathname === `${appRoute}/vars`) return json({ vars: [...vars.values()].map(v => v.isSecret ? { ...v, value: undefined } : v) });
      if (pathname.endsWith('/reveal')) return json({ value: vars.get(pathname.split('/').at(-2))?.value });
      if (pathname === `${appRoute}/volumes`) return json({ volumes: [{ kind: 'volume', name: 'fixture', mountPath: '/data' }] });
      if (pathname === `${appRoute}/keys`) return json({ s3: { endpoint: 'https://s3.test', bucket: 'fixture', accessKeyId: 'a', secretAccessKey: 'b' } });
      if (pathname === `${appRoute}/deploys/active`) return json({ deploy: active });
      if (pathname === `${appRoute}/status`) return json({ status: 'running' });
    } else if (pathname === `${scope}/uploads`) {
      writes.push('upload');
      assert.equal(body.files[0].path, 'app.zip');
      return json({ uploadId: 'new-upload' });
    } else if (pathname.includes('/vars')) {
      const key = body.key ?? pathname.split('/').at(-1);
      writes.push(`var:${key}`);
      set(key, body.value, body.isSecret);
      return new Response(null, { status: 204 });
    } else if (method === 'PATCH' && pathname === appRoute) {
      writes.push('patch source');
      assert.equal(vars.get('DEPLOY_NOTES').value, '');
      assert.match(vars.get('XPOST_DEPLOY_RUN_ID').value, /^[a-f0-9-]+$/);
      app.source = body.source;
      if (!patchOnly) active = { id: 'new-deploy', status: deployFailure ? 'failed' : 'live', source: app.source };
      // The write applied, but its response was lost.
      throw new Error('lost PATCH response');
    } else if (pathname === `${appRoute}/deploy`) {
      writes.push('current source');
      assert.equal(body, undefined);
      active = { id: 'new-deploy', status: 'live', source: app.source };
      return json({ deployId: active.id });
    } else if (pathname === `${appRoute}/services/app/restart`) {
      writes.push('restart');
      restarts++;
      live = { build: `go-${digest.slice(0, 12)}`, sourceCommit: candidate, artifactDigest: digest,
        deploymentId: vars.get('XPOST_DEPLOY_RUN_ID').value,
        webhookManaged: !(staleVariables && restarts === 1) && vars.get('TELEGRAM_WEBHOOK_MANAGED').value === '1',
        startedAt: `2026-01-0${1 + restarts}T00:00:00Z` };
      return new Response(null, { status: 204 });
    }
    assert.fail(`unexpected ${method} fixture request to ${pathname}`);
  };
  const env = { CLOADY_API: 'https://cloady.test/api', CLOADY_API_ALLOWLIST: 'https://cloady.test', CLOADY_TOKEN: 'synthetic',
    CLOADY_WORKSPACE: 'fixture', CLOADY_REVIEWED_COMMIT: candidate, TELEGRAM_BOT_TOKEN: '42:synthetic' };
  const run = (args = [], extra = {}) => runRelease({ repo, env: { ...env, ...extra }, args, fetchImpl,
    output: e => events.push(e), now: () => elapsed, pause: async ms => { elapsed += ms; } });
  return { candidate, previous, events, writes, messages, vars, run, active, app };
}

test('回退目标兼容 Cloady App 缺少 id 时的 namespace/slug 身份', () => {
  const version = { build: 'go-old', startedAt: '2026-01-01T00:00:00Z' };
  const deploy = { id: 'old-deploy', status: 'live', source: { uploadId: 'old-upload' } };
  const source = { type: 'upload', uploadId: 'old-upload' };
  const args = { deploy, version, baseline: 'a'.repeat(40) };
  assert.equal(verifyRollbackTarget({ ...args, existing: { source, namespace: 'cloady-1234' } }).appID, 'cloady-1234');
  assert.equal(verifyRollbackTarget({ ...args, existing: { source, slug: 'xpost' } }).appID, 'xpost');
  assert.throws(() => verifyRollbackTarget({ ...args, existing: { source } }), /未能确认/);
});

test('Cloady App 缺少 id 时演练仍能核对回退来源', async t => {
  const fixture = releaseFixture(t);
  delete fixture.app.id;
  fixture.app.namespace = 'cloady-fixture';
  await fixture.run(['--dry-run']);
  assert.deepEqual(fixture.writes, []);
  assert.equal(fixture.events.at(-1).event, 'release.preflight');
  assert.equal(fixture.events.at(-1).outcome, 'accepted');
});

test('卷备份对象不可读时默认拒绝；显式原地保留确认才放行并校验 ProviderStore 未变化', async t => {
  const rejected = releaseFixture(t, { unverifiedVolume: true });
  await assert.rejects(rejected.run(['--dry-run']), /Provider 修订与卷备份不一致/);

  const accepted = releaseFixture(t, { unverifiedVolume: true });
  await accepted.run(['--dry-run'], { CLOADY_PRESERVE_PROVIDER_VOLUME_WITHOUT_BACKUP: '1' });
  assert.deepEqual(accepted.writes, []);
  assert.equal(accepted.events.at(-1).event, 'release.preflight');
  assert.equal(accepted.events.at(-1).provider_backup_unverified, true);

  const deployed = releaseFixture(t, { unverifiedVolume: true });
  await deployed.run([], { CLOADY_PRESERVE_PROVIDER_VOLUME_WITHOUT_BACKUP: '1' });
  assert.equal(deployed.events.at(-1).event, 'release.completed');
  assert.equal(deployed.messages.length, 1);
});

test('Provider 保留例外不会绕过 403/5xx 备份读取失败', async t => {
  for (const status of [403, 503]) {
    const fixture = releaseFixture(t, { unverifiedVolume: true, providerBackupStatus: status });
    await assert.rejects(fixture.run(['--dry-run'], { CLOADY_PRESERVE_PROVIDER_VOLUME_WITHOUT_BACKUP: '1' }),
      new RegExp(`S3 GET -> HTTP ${status}`));
    assert.deepEqual(fixture.writes, []);
  }
});

test('原地保留例外在部署后 ProviderStore 未保持时失败', async t => {
  const fixture = releaseFixture(t, { unverifiedVolume: true,
    providerStoreAfter: { ready: true, source: 'file', revision: 5, providerCount: 2, configuredKeyCount: 2 } });
  await assert.rejects(fixture.run([], { CLOADY_PRESERVE_PROVIDER_VOLUME_WITHOUT_BACKUP: '1' }), /等待服务就绪超时/);
  assert.equal(fixture.messages.length, 0);
});

test('演练与正式发布核对相同的回退来源；仅改来源的 PATCH 用当前来源发布一次', async t => {
  const fixture = releaseFixture(t, { staleVariables: true });
  await fixture.run(['--dry-run']);
  assert.deepEqual(fixture.writes, []);
  assert.equal(fixture.events[0].rollback_deploy_id, 'old-deploy');
  fixture.app.source.uploadId = '';
  await assert.rejects(fixture.run(['--dry-run']), /无法确认上一发布/);
  await assert.rejects(fixture.run(), /无法确认上一发布/);
  assert.deepEqual(fixture.writes, []);
  fixture.app.source.uploadId = 'old-upload';
  await fixture.run();
  assert.deepEqual(fixture.writes.filter(operation => !operation.startsWith('var:')),
    ['upload', 'patch source', 'current source', 'restart', 'restart', 'webhook', 'notice']);
  assert.match(fixture.messages[0], /本次更新：\n- New feature\n- Versioned fix$/);
  assert.doesNotMatch(fixture.messages[0], /Already sent|Editorial correction/);
  const accepted = fixture.events.find(event => event.event === 'release.verified');
  assert.equal(accepted.deploy_id, 'new-deploy');
  assert.equal(fixture.vars.get('XPOST_DEPLOY_RUN_ID').value, accepted.run_id);
  const preflight = fixture.events.find(event => event.event === 'release.preflight' && event.run_id === accepted.run_id);
  assert.equal(preflight.commit, fixture.candidate);
  assert.equal(preflight.build, accepted.build);
  assert.match(preflight.artifact_digest, /^[a-f0-9]{64}$/);
  assert.ok(fixture.events.some(event => event.event === 'release.notice_sent' && event.run_id === accepted.run_id));
  const actualEvents = fixture.events.filter(event => event.run_id === accepted.run_id);
  assert.ok(actualEvents.length > 1);
  assert.ok(actualEvents.every(event => typeof event.stage === 'string' && typeof event.elapsed_ms === 'number'));
  assert.equal(fixture.vars.get('XPOST_RELEASE_NOTICE_STATE').value, `${accepted.run_id}:sent`);
  assert.equal(fixture.vars.get('XPOST_LAST_RELEASE_COMMIT').value, fixture.candidate);
});

test('PATCH 发布明确失败不另行发布；丢失私信回执须显式确认且不重发', async t => {
  const rejected = releaseFixture(t, { patchOnly: false, deployFailure: true });
  await assert.rejects(rejected.run(), /目标发布失败/);
  assert.deepEqual(rejected.writes.filter(operation => !operation.startsWith('var:')), ['upload', 'patch source']);

  const unknown = releaseFixture(t, { patchOnly: false, loseNotice: true });
  await assert.rejects(unknown.run(), { uncertain: true });
  assert.equal(unknown.vars.get('XPOST_LAST_RELEASE_COMMIT').value, unknown.previous);
  await assert.rejects(unknown.run(['--resume-notice']), /上次通知结果未知/);
  await assert.rejects(unknown.run(['--resume-notice'], { CLOADY_TG_LOG_CHAT: '12346', CLOADY_CONFIRMED_NOTICE_MESSAGE_ID: '7' }), /回执不一致/);
  await unknown.run(['--resume-notice'], { CLOADY_CONFIRMED_NOTICE_MESSAGE_ID: '7' });
  assert.equal(unknown.messages.length, 1);
  assert.equal(unknown.vars.get('XPOST_LAST_RELEASE_COMMIT').value, unknown.candidate);
  assert.match(unknown.vars.get('XPOST_RELEASE_NOTICE_STATE').value, /:sent$/);
});

test('构建从已提交的运行文件读取且不吸收工作树内容', () => {
  const tempRoot = path.join(ROOT, '.local');
  fs.mkdirSync(tempRoot, { recursive: true });
  const temp = fs.mkdtempSync(path.join(tempRoot, 'artifact-'));
  const git = (...args) => execFileSync('git', ['-C', temp, ...args], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
  try {
    git('init', '-q');
    fs.mkdirSync(path.join(temp, 'go'));
    fs.writeFileSync(path.join(temp, 'go', 'main.go'), 'hello\n');
    fs.writeFileSync(path.join(temp, 'go', 'dev.env'), 'excluded');
    git('-c', 'core.autocrlf=false', 'add', 'go');
    git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'fixture');
    const commit = git('rev-parse', 'HEAD');
    fs.writeFileSync(path.join(temp, 'go', 'main.go'), 'different\r\n');
    fs.writeFileSync(path.join(temp, 'go', 'local.go'), 'ignored');
    const first = collectCommittedPackage(temp, commit, ['go']);
    assert.equal(Buffer.from(first['go/main.go']).toString(), 'hello\n');
    assert.deepEqual(Object.keys(first), ['go/main.go']);
  } finally {
    fs.rmSync(temp, { recursive: true, force: true });
  }
});
