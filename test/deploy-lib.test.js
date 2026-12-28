// 部署脚本工具测试：打包清单、Provider 迁移/S3 签名、build 标识与 webhook 开关。
import assert from 'node:assert/strict';
import { test } from 'node:test';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  acquireDeployLock, changelogUnreleased, classifyDeployFrame, clipReleaseNotes, collectPackageFiles, createS3VolumeClient, identifyPatchedDeploy,
  DEFAULT_PROVIDER_STORE_PATH, dropPendingUpdatesEnabled, findProviderVolume, formatVersionFailure, goBuildId, hashPackageFiles, needsCurrentSourceDeploy,
  normalizeContainerPath, packageInclude, planDeployAction, planProviderMigration, providerBackupEntries, providerStoreWithinMount,
  providerVolumeObjectKey, readProviderBackup, requireProviderBackupFiles, resolveEffectiveBotToken, resolveProviderMigrationPaths, selectDeployTarget,
  resolveProviderStorePath, restoreProviderBackup, sha256Hex, signS3Request, validateCloadyApi, verifyProviderBackup,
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
    /s3 unavailable/,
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

test('部署脚本从 CHANGELOG.md 读取更新说明且不再回读 .deploy-notes-sent', () => {
  const source = fs.readFileSync(path.join(ROOT, 'scripts', 'deploy.mjs'), 'utf8');
  assert.doesNotMatch(source, /\.deploy-notes-sent/);
  assert.match(source, /CHANGELOG\.md/);
  assert.match(source, /changelogUnreleased\(/);
  assert.match(source, /clipReleaseNotes\(/);
});
