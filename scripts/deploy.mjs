// XPost 的发布入口。dry-run 与实际发布共用只读预检；Telegram 更新通知只由此脚本发送。
import fs from 'node:fs';
import path from 'node:path';
import { randomUUID } from 'node:crypto';
import { execFileSync, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { zipSync } from 'fflate';
import {
  acquireDeployLock, classifyDeployFrame, collectCommittedPackage, dropPendingUpdatesEnabled,
  findProviderVolume, goBuildId, hashPackageFiles, identifyPatchedDeploy, MAX_PROVIDER_BACKUP_BYTES,
  planDeployAction, planProviderMigration, providerBackupKey, readProviderBackup, requireProviderBackupFiles,
  restoreProviderBackup, selectDeployTarget, sha256Hex, validateCloadyApi, verifyProviderBackup,
  verifyProviderBackupContents, verifyRollbackTarget,
} from './deploy-lib.mjs';
import { createCloadyClient, delay, readPublicJSON, releaseURL } from './deploy-api.mjs';
import {
  configureManagedWebhook, deliverReleaseNotice, incrementalReleaseNotes, privateNoticeRecipient,
  reconcileNoticeReceipt, releaseBaselineKey, releaseNotice, saveReleaseReceipt, telegramReleaseCall, verifyPrivateNoticeRecipient,
} from './release-notice.mjs';

const scriptFile = fileURLToPath(import.meta.url);
const defaultRepo = path.dirname(path.dirname(scriptFile));
const publicVariables = ['PORT', 'BUILD', 'PUBLIC_DIR', 'FONT_FILE', 'FONT_FILE_SEMIBOLD', 'FONT_FILE_EMOJI',
  'FONT_FILE_FALLBACKS', 'PROVIDER_STORE_PATH', 'TELEGRAM_PUBLIC_BASE', 'PUBLIC_ASSET_BASE',
  'TELEGRAM_WEBHOOK_MANAGED', 'XPOST_DEPLOY_RUN_ID'];
const noticeStateKey = 'XPOST_RELEASE_NOTICE_STATE';
const discardOnRecreate = new Set([...publicVariables, 'RAILPACK_START_CMD', 'DEPLOY_NOTES', 'TELEGRAPH_TOKEN',
  'INLINE_STABLE_URL', 'IMGBB_API_KEY', 'HOST', 'NODE_ENV', releaseBaselineKey, noticeStateKey]);
const embedPath = 'go/cmd/xpostd/artifact-build.txt';

function identifier(value, kind) {
  if (typeof value !== 'string' || !/^[A-Za-z0-9][A-Za-z0-9_-]{0,79}$/.test(value)) throw new Error(`${kind} 无效`);
  return value;
}

function revision(value) {
  if (!/^[a-f0-9]{40}$/.test(value ?? '')) throw new Error('发布基线需要完整 Git commit SHA');
  return value;
}

function readMarker(file) {
  try {
    return JSON.parse(readLocalFile(file, 64 * 1024).toString('utf8'));
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw new Error('现有发布回执无法读取');
  }
}

function readLocalFile(file, limit) {
  const entry = fs.lstatSync(file);
  if (!entry.isFile()) throw new Error('指定文件不是有界普通文件');
  const fd = fs.openSync(file, fs.constants.O_RDONLY | (fs.constants.O_NOFOLLOW ?? 0));
  try {
    const stat = fs.fstatSync(fd);
    if (!stat.isFile() || stat.ino !== entry.ino || stat.dev !== entry.dev || stat.size > limit) {
      throw new Error('指定文件不是有界普通文件');
    }
    const bytes = Buffer.allocUnsafe(stat.size + 1);
    let size = 0;
    while (size < bytes.length) {
      const count = fs.readSync(fd, bytes, size, bytes.length - size, null);
      if (count === 0) break;
      size += count;
    }
    if (size !== stat.size || fs.fstatSync(fd).mtimeMs !== stat.mtimeMs) throw new Error('文件在读取期间变化');
    return bytes.subarray(0, size);
  } finally {
    fs.closeSync(fd);
  }
}

function localProviderBackup(file, key) {
  const entries = [];
  for (const [role, candidate] of [['primary', file], ['backup', `${file}.bak`]]) {
    try {
      entries.push({ role, bytes: readLocalFile(candidate, MAX_PROVIDER_BACKUP_BYTES) });
    } catch (error) {
      if (error.code !== 'ENOENT') throw error;
    }
  }
  return verifyProviderBackupContents(requireProviderBackupFiles(entries), key, { recover: true });
}

function recoverLocalProviderBackup(file, key) {
  // Never replace the primary, even if another writer creates it after the check.
  if (fs.existsSync(file)) throw new Error('Provider 主配置已经存在，离线恢复未覆盖');
  const [entry] = localProviderBackup(file, key);
  if (!entry?.recovered) throw new Error('需要可恢复的 Provider .bak 文件');
  const scratch = fs.mkdtempSync(path.join(path.dirname(file), '.xpost-provider-restore-'));
  try {
    const temp = path.join(scratch, 'provider');
    fs.writeFileSync(temp, entry.bytes, { flag: 'wx', mode: 0o600, flush: true });
    try {
      fs.linkSync(temp, file);
    } catch (error) {
      if (error.code === 'EEXIST') throw new Error('Provider 主配置已经存在，离线恢复未覆盖');
      throw error;
    }
    const observed = readLocalFile(file, MAX_PROVIDER_BACKUP_BYTES);
    if (sha256Hex(observed) !== entry.sha256) throw new Error('Provider 离线恢复摘要不匹配');
  } finally {
    fs.rmSync(scratch, { recursive: true, force: true });
  }
  return entry;
}

function saveBackup(directory, entries) {
  if (entries.length === 0) return;
  fs.mkdirSync(directory, { recursive: true, mode: 0o700 });
  for (const item of entries) {
    const name = item.role === 'primary' ? 'providers.json' : 'providers.json.bak';
    fs.writeFileSync(path.join(directory, name), item.bytes, { flag: 'wx', mode: 0o600, flush: true });
  }
  saveReleaseReceipt(path.join(directory, 'manifest.json'), entries.map(({ bytes, ...summary }) => summary));
}

function requireReviewedMain(commit, claimed, git) {
  if (claimed !== commit || git(['rev-parse', 'refs/remotes/origin/main']) !== commit) {
    throw new Error('正式发布须从已审核合并的 origin/main 提交执行，并显式提供 CLOADY_REVIEWED_COMMIT');
  }
}

function previousChangelog(value, commit, repo, git) {
  if (!value) return undefined;
  const previous = revision(value);
  const check = spawnSync('git', ['-C', repo, 'merge-base', '--is-ancestor', previous, commit], {
    stdio: 'ignore', windowsHide: true, timeout: 15_000, env: { ...process.env, GIT_NO_REPLACE_OBJECTS: '1' },
  });
  if (check.status !== 0) throw new Error('上一成功发布不在当前历史中，请先核实发布基线');
  return git(['show', `${previous}:CHANGELOG.md`]);
}

function matchesEmbeddedArtifact(live, { action, commit, artifactDigest, build }) {
  return live?.build === build && live.artifactDigest === artifactDigest
    && (live.sourceCommit === commit || (action === 'git-redeploy' && live.sourceCommit === 'git'));
}

function matchesArtifact(live, identity) {
  return matchesEmbeddedArtifact(live, identity) && live.deploymentId === identity.runID
    && live.webhookManaged === true && Number.isFinite(Date.parse(live.startedAt));
}

function endpoint(app) {
  return app?.endpoints?.find(item => item.protocol === 'http')?.url;
}

function generatedEnvironment({ port, providerPath, build, runID }) {
  const fontDir = '/app/assets/fonts';
  return {
    PORT: String(port), BUILD: build, PUBLIC_DIR: '/app/public',
    FONT_FILE: `${fontDir}/PingFangSC-Medium.ttf`, FONT_FILE_SEMIBOLD: `${fontDir}/PingFangSC-Semibold.ttf`,
    FONT_FILE_EMOJI: `${fontDir}/NotoEmoji-Regular.ttf`,
    FONT_FILE_FALLBACKS: ['NotoSansSC-Medium.ttf', 'NotoSansKR-Regular.ttf', 'NotoSansArabic-Regular.ttf',
      'NotoSansThai-Regular.ttf', 'NotoSansDevanagari-Regular.ttf', 'NotoSansKannada-Regular.ttf', 'NotoEmoji-Regular.ttf',
    ].map(font => `${fontDir}/${font}`).join(','),
    PROVIDER_STORE_PATH: providerPath, TELEGRAM_WEBHOOK_MANAGED: '1', XPOST_DEPLOY_RUN_ID: runID,
  };
}

export async function runRelease({ repo = defaultRepo, args = process.argv.slice(2), env = process.env,
  fetchImpl = globalThis.fetch, pause = delay, now = () => performance.now(), output = console.log } = {}) {
  let stage = 'setup';
  let runID = randomUUID();
  let build = '';
  let deployID;
  let releaseLock;
  const started = now();
  const log = (event, fields = {}) => output({ event, stage, run_id: runID, build,
    deploy_id: deployID, elapsed_ms: Math.round(now() - started), ...fields });
  const git = command => execFileSync('git', ['-C', repo, ...command], {
    encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'], windowsHide: true, timeout: 15_000, maxBuffer: 1 << 20,
    env: { ...process.env, GIT_NO_REPLACE_OBJECTS: '1' },
  }).trim();
  const flag = (name, setting) => args.includes(name) || env[setting] === '1';
  const readJSON = (base, route, signal) => readPublicJSON(base, route, fetchImpl, signal);
  const call = (token, method, payload) => telegramReleaseCall(token, method, payload, fetchImpl);
  const until = async (operation, check, { seconds = 480, interval = 5000, optional = false } = {}) => {
    const expires = now() + seconds * 1000;
    const signal = AbortSignal.timeout(seconds * 1000);
    for (;;) {
      const value = await check(signal);
      if (value !== undefined) return value;
      const remaining = expires - now();
      if (remaining <= 0 || signal.aborted) {
        if (optional) return null;
        throw new Error(`${operation}超时`);
      }
      await pause(Math.min(interval, remaining));
    }
  };
  return executeRelease({ args, env, fetchImpl, pause, repo, git, flag, readJSON, call, until, log,
    set stage(value) { stage = value; }, get stage() { return stage; },
    set runID(value) { runID = value; }, get runID() { return runID; },
    set build(value) { build = value; }, get build() { return build; },
    set deployID(value) { deployID = value; }, get deployID() { return deployID; },
    set releaseLock(value) { releaseLock = value; },
  }).catch(error => {
    log('release.failed', { outcome: error.uncertain ? 'unknown' : 'failed', code: `release_${stage}_failed`, rollback_performed: false });
    throw error;
  }).finally(() => releaseLock?.());
}

async function executeRelease(ctx) {
  const { args, env, fetchImpl, pause, repo, git, flag, readJSON, call, until, log } = ctx;
  const dryRun = flag('--dry-run', 'CLOADY_DRY_RUN');
  const resume = args.includes('--resume-notice');
  const verifyBackup = args.includes('--verify-provider-backup');
  const restoreBackup = args.includes('--restore-provider-backup');
  if (verifyBackup || restoreBackup) {
    if (dryRun || resume || (verifyBackup && restoreBackup) || args.includes('--replace')) throw new Error('离线备份模式不能与其他发布模式合用');
    ctx.stage = restoreBackup ? 'backup_restore' : 'backup_verify';
    const file = env.CLOADY_PROVIDER_BACKUP_FILE?.trim();
    if (!file) throw new Error('请指定 CLOADY_PROVIDER_BACKUP_FILE');
    if (restoreBackup && env.CLOADY_CONFIRM_SINGLE_WRITER !== '1') {
      throw new Error('离线恢复前需停止所有 Provider 写入实例并设置 CLOADY_CONFIRM_SINGLE_WRITER=1');
    }
    const entries = restoreBackup ? [recoverLocalProviderBackup(file, env.PROVIDER_CONFIG_KEY)] : localProviderBackup(file, env.PROVIDER_CONFIG_KEY);
    log(restoreBackup ? 'release.backup_restored' : 'release.backup_verified',
      { outcome: 'accepted', entries: entries.map(({ bytes, ...summary }) => summary) });
    return;
  }
  if (dryRun && resume) throw new Error('请选择 dry-run 或恢复通知');
  const appName = identifier(env.CLOADY_APP ?? 'xpost', '应用名');
  const environment = identifier(env.CLOADY_ENV ?? 'production', '环境');
  const region = identifier(env.CLOADY_REGION ?? 'jpn1', '区域');
  const port = Number(env.CLOADY_PORT ?? 3000);
  if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error('应用端口无效');
  const apiBase = validateCloadyApi(env.CLOADY_API ?? 'https://cloady.com/api', { allowlist: env.CLOADY_API_ALLOWLIST });
  const token = String(env.CLOADY_TOKEN ?? '').trim();
  if (!token) throw new Error('缺少 CLOADY_TOKEN');
  const api = createCloadyClient({ base: apiBase, token, fetchImpl, pause });
  ctx.stage = 'preflight';
  const commit = revision(git(['rev-parse', 'HEAD']));
  if (!resume) requireReviewedMain(commit, env.CLOADY_REVIEWED_COMMIT, git);

  let workspace = env.CLOADY_WORKSPACE;
  if (!workspace) {
    const available = (await api('/workspaces', { operation: '读取工作区' })).workspaces ?? [];
    if (available.length !== 1) throw new Error('请用 CLOADY_WORKSPACE 指定唯一目标工作区');
    workspace = available[0].slug;
  }
  const ws = `/workspaces/${identifier(workspace, '工作区')}`;
  const query = `?${new URLSearchParams({ env: environment, region })}`;
  const discover = async signal => {
    const services = (await api(ws, { operation: '读取应用', signal }))?.workspace?.services;
    if (!Array.isArray(services)) throw new Error('应用列表响应无效');
    const matching = services.filter(item => (item.slug === appName || item.name === appName)
      && item.env === environment && item.region === region);
    if (matching.length > 1) throw new Error('发布目标不唯一');
    return matching[0] ?? null;
  };
  const releaseDir = path.join(git(['rev-parse', '--path-format=absolute', '--git-common-dir']), 'xpost-release');
  const lockScope = JSON.stringify([apiBase, workspace, environment, region]);
  const lockPath = path.join(releaseDir, `lock-${sha256Hex(lockScope).slice(0, 20)}`);
  if (dryRun && fs.existsSync(lockPath)) throw new Error('已有部署锁，发布演练无法确认空闲目标');
  if (!dryRun) ctx.releaseLock = acquireDeployLock(lockPath);
  const existing = await discover();
  const slug = identifier(existing?.slug ?? appName, '应用路径');
  const target = sha256Hex(JSON.stringify([apiBase, workspace, slug, environment, region])).slice(0, 20);
  const directory = path.join(releaseDir, target);
  const receiptPath = path.join(directory, 'receipt.json');
  const pendingPath = path.join(directory, 'pending.json');
  const app = `${ws}/apps/${slug}`;
  const appRoute = suffix => `${app}${suffix}${query}`;
  const getList = async (suffix, key, operation, signal) => {
    const items = (await api(appRoute(suffix), { operation, signal }))?.[key];
    if (!Array.isArray(items)) throw new Error(`${operation}：平台返回无效列表`);
    return items;
  };
  const getVars = signal => getList('/vars', 'vars', '读取应用变量', signal);
  const getVolumes = signal => getList('/volumes', 'volumes', '读取挂载卷', signal);
  const active = signal => api(appRoute('/deploys/active'), { operation: '读取发布状态', signal });
  const appStatus = signal => api(appRoute('/status'), { operation: '读取应用运行状态', signal });
  const isRunning = state => state?.status === 'running' && (state.deploying === undefined || state.deploying === false);
  const currentVars = existing ? await getVars() : [];
  const variable = key => currentVars.find(item => item.key === key);
  const valueOf = async (item, signal) => item?.isSecret
    ? (await api(appRoute(`/vars/${identifier(item.id, '变量 ID')}/reveal`), { operation: '读取发布凭据', signal }))?.value
    : item?.value;
  const botToken = (env.TELEGRAM_BOT_TOKEN?.trim()
    || await valueOf(currentVars.find(item => item.key === 'TELEGRAM_BOT_TOKEN')) || '').trim();
  if (!/^[0-9]+:[A-Za-z0-9_-]+$/.test(botToken)) throw new Error('缺少有效 Telegram Bot 凭据');
  const botID = botToken.split(':', 1)[0];
  const chat = privateNoticeRecipient(env.CLOADY_TG_LOG_CHAT?.trim() || await valueOf(variable('DEPLOY_LOG_CHAT')));
  const upsert = async (name, value, secret = false) => {
    const vars = await getVars();
    const found = vars.find(item => item.key === name);
    if (found && Boolean(found.isSecret) === secret && await valueOf(found) === value) return;
    const suffix = found ? `/vars/${identifier(found.id, '变量 ID')}` : '/vars';
    await api(appRoute(suffix), {
      method: found ? 'PATCH' : 'POST', operation: '同步应用变量',
      body: found ? { value, isSecret: secret } : { key: name, value, isSecret: secret },
      reconcile: async () => {
        const observed = (await getVars()).find(item => item.key === name);
        if (observed && Boolean(observed.isSecret) === secret && await valueOf(observed) === value) return true;
      },
    });
  };
  const save = record => saveReleaseReceipt(receiptPath, record);
  const currentReceipt = readMarker(receiptPath);
  const priorPlan = readMarker(pendingPath);
  if (resume) {
    ctx.stage = 'notice_resume';
    if (!currentReceipt || currentReceipt.target !== target || !existing) throw new Error('没有可恢复的已验收发布');
    if (priorPlan && (priorPlan.target !== target || priorPlan.runID !== currentReceipt.runID)) {
      throw new Error('待处理发布与通知回执不一致，未修改发布状态');
    }
    if (currentReceipt.recipient !== chat || currentReceipt.botID !== botID) throw new Error('通知 Bot 或目标与原发布回执不一致');
    const receipt = reconcileNoticeReceipt(currentReceipt, {
      confirmedMessageID: env.CLOADY_CONFIRMED_NOTICE_MESSAGE_ID,
      confirmedNotSent: env.CLOADY_CONFIRM_NOTICE_NOT_SENT === '1',
    });
    const runID = ctx.runID = identifier(currentReceipt.runID, '发布编号');
    if (!/^[A-Za-z0-9._-]{1,64}$/.test(currentReceipt.build ?? '')) throw new Error('回执构建标识无效');
    ctx.build = currentReceipt.build;
    const deployID = ctx.deployID = identifier(currentReceipt.deployId, '发布 ID');
    const live = await readJSON(releaseURL(currentReceipt.publicBase), '/api/version');
    const remoteBaseline = await valueOf(variable(releaseBaselineKey));
    const remoteNotice = await valueOf(variable(noticeStateKey));
    if (!matchesArtifact(live, currentReceipt) || !classifyDeployFrame(await active(), deployID).ok
      || (remoteBaseline !== currentReceipt.commit && remoteBaseline !== currentReceipt.remoteBaseline)
      || (remoteNotice !== currentReceipt.remoteNotice && remoteNotice !== `${runID}:pending`
        && !(receipt.status === 'sent' && remoteNotice === `${runID}:sent`))) {
      throw new Error('已验收目标与当前线上版本不同');
    }
    if (receipt.status !== 'sent') await verifyPrivateNoticeRecipient({ token: botToken, chat, call });
    if (receipt !== currentReceipt) save(receipt);
    if (receipt.status !== 'sent') await upsert(noticeStateKey, `${runID}:pending`);
    const sent = await deliverReleaseNotice({ receipt, save, token: botToken, chat, call });
    if (!sent.baselineCommitted) {
      await upsert(releaseBaselineKey, revision(currentReceipt.commit));
      await upsert(noticeStateKey, `${runID}:sent`);
      save({ ...sent, baselineCommitted: true });
    }
    fs.rmSync(pendingPath, { force: true });
    log('release.notice_resumed', { outcome: 'accepted' });
    return;
  }
  if (priorPlan || (currentReceipt && (currentReceipt.status !== 'sent' || !currentReceipt.baselineCommitted))) {
    throw new Error('已有未完成发布。已验收目标可用 --resume-notice；其它情况先依发布记录核实平台状态');
  }

  const files = collectCommittedPackage(repo, commit);
  const digest = hashPackageFiles(files);
  const runID = ctx.runID;
  const build = ctx.build = env.BUILD_ID?.trim() ? goBuildId(files, env.BUILD_ID) : `go-${digest.slice(0, 12)}`;
  files[embedPath] = Buffer.from(`${build}\n${commit}\n${digest}\n`);
  const toolchain = /^FROM ([a-z0-9./:@_-]+) AS build/m.exec(files.Dockerfile.toString('utf8'))?.[1] ?? 'unknown';
  const action = planDeployAction({ existing, replace: flag('--replace', 'CLOADY_REPLACE') }).action;
  if (action === 'reject-existing') throw new Error('现有应用来源需要明确选择替换');
  const maintaining = action === 'update-in-place' || action === 'git-redeploy';
  if (!maintaining && slug !== appName) throw new Error('应用名称与 slug 不一致，无法安全替换');
  const size = {
    cpu: Number(env.CLOADY_CPU ?? existing?.scale?.cpu ?? 1),
    memory: Number(env.CLOADY_MEMORY ?? existing?.scale?.memory ?? 1),
  };
  if (!Number.isFinite(size.cpu) || size.cpu <= 0 || !Number.isFinite(size.memory) || size.memory <= 0 || size.memory > 1) {
    throw new Error('应用规格无效或超出当前内存额度');
  }
  const currentOrigin = existing ? releaseURL(endpoint(existing)) : '';
  const configuredBase = env.CLOADY_PUBLIC_BASE ? releaseURL(env.CLOADY_PUBLIC_BASE) : '';
  const oldVersion = existing ? await readJSON(currentOrigin, '/api/version') : null;
  const oldHealth = existing ? await readJSON(currentOrigin, '/api/health') : null;
  const oldDeploy = existing ? (await active())?.deploy : null;
  if (existing && !isRunning(await appStatus())) {
    throw new Error('未能确认平台没有正在进行的发布');
  }
  const remoteBaseline = await valueOf(variable(releaseBaselineKey));
  const remoteNotice = await valueOf(variable(noticeStateKey));
  if (variable(releaseBaselineKey) && typeof remoteBaseline !== 'string') throw new Error('无法核对平台发布基线');
  if ((variable(noticeStateKey) || oldVersion?.webhookManaged === true)
    && (!oldVersion?.deploymentId || remoteNotice !== `${oldVersion.deploymentId}:sent`)) {
    throw new Error('平台存在尚未确认通知完成的发布；请使用原始发布回执恢复');
  }
  const configuredBaseline = env.CLOADY_LAST_RELEASE_COMMIT?.trim();
  if (remoteBaseline && configuredBaseline && configuredBaseline !== remoteBaseline) throw new Error('显式基线与平台成功回执不一致');
  const baseline = remoteBaseline || configuredBaseline;
  if (existing && !baseline) throw new Error('旧应用缺少发布基线，请用 CLOADY_LAST_RELEASE_COMMIT 指定已核实的上次上线提交');
  const rollback = verifyRollbackTarget({ existing, deploy: oldDeploy, version: oldVersion, baseline });
  const oldChangelog = previousChangelog(baseline, commit, repo, git);
  const notes = incrementalReleaseNotes(git(['show', `${commit}:CHANGELOG.md`]), oldChangelog);
  if (oldHealth?.ready !== true && existing) throw new Error('无法确认上一版本健康，部署前需核实回退目标');
  if (existing?.source?.type === 'git') {
    const source = existing.source;
    const remote = git(['remote', 'get-url', 'origin']);
    const sameRepo = value => /^https:\/\/github\.com\/[^?#]+$/i.test(value ?? '')
      ? value.toLowerCase().replace(/(?:\.git)?\/$|\.git$/g, '') : '';
    if (source.branch !== 'main' || source.subdir || !sameRepo(remote) || sameRepo(source.repoUrl) !== sameRepo(remote)) {
      throw new Error('Git 应用须指向当前仓库根目录的已验证主分支');
    }
    if (action === 'git-redeploy' && env.BUILD_ID?.trim()) throw new Error('Git 来源由构建产物生成 build，不支持覆盖 BUILD_ID');
  }

  const vars = Object.fromEntries(currentVars.filter(item => !item.isSecret).map(item => [item.key, item.value]));
  for (const name of ['PROVIDER_STORE_PATH', 'TELEGRAM_GUEST_QUERIES']) {
    if (variable(name)?.isSecret) vars[name] = await valueOf(variable(name));
    if (variable(name) && typeof vars[name] !== 'string') throw new Error('无法核对现有发布设置');
  }
  const volumes = existing ? await getVolumes() : [];
  const migration = planProviderMigration({ values: vars, env, existing: Boolean(existing),
    volumes, composeIncluded: 'docker-compose.yml' in files, inPlace: maintaining });
  if (!migration.ok || (maintaining && !findProviderVolume(volumes, migration.storePath, { requirePersistent: true }))) {
    throw new Error('未找到可保留的 Provider 持久卷，或配置路径超出 /data');
  }
  const oldKey = await valueOf(variable('PROVIDER_CONFIG_KEY'));
  const oldPassword = await valueOf(variable('ADMIN_PASSWORD'));
  if ((variable('PROVIDER_CONFIG_KEY') && typeof oldKey !== 'string') || (variable('ADMIN_PASSWORD') && typeof oldPassword !== 'string')) {
    throw new Error('无法核对旧 Provider 管理凭据');
  }
  const localKey = env.PROVIDER_CONFIG_KEY?.trim();
  const localPassword = env.ADMIN_PASSWORD?.trim();
  const adminPassword = localPassword || oldPassword?.trim();
  if (oldKey?.trim() && localKey && localKey.replace(/=+$/, '') !== oldKey.trim().replace(/=+$/, '')) {
    throw new Error('检测到配置密钥变化，需单独完成 ProviderStore 密钥轮换');
  }
  const providerKey = localKey || oldKey?.trim();
  if (providerKey) providerBackupKey(providerKey).fill(0);
  if (adminPassword && !providerKey) throw new Error('启用 Admin 时缺少 ProviderStore 密钥');
  const restoreFile = env.CLOADY_PROVIDER_BACKUP_FILE?.trim();
  if (oldPassword?.trim() && oldHealth?.providerStore?.ready !== true && !restoreFile) {
    throw new Error('上一版本的 ProviderStore 未就绪');
  }
  const useVolumeKeys = item => api(`${app}/keys?${new URLSearchParams({ volume: item.name,
    kind: item.kind, env: environment, region })}`, { operation: '读取持久卷凭据' });
  if (maintaining && restoreFile) throw new Error('原地部署不覆盖当前 ProviderStore，恢复请按独立流程操作');
  if (action === 'recreate' && env.CLOADY_CONFIRM_SINGLE_WRITER !== '1') {
    throw new Error('替换前需停写 Provider 管理并设置 CLOADY_CONFIRM_SINGLE_WRITER=1');
  }
  const readOldBackup = async () => {
    const previous = await readProviderBackup({ volumes, storePath: migration.backupStorePath,
      getVolumeKeys: useVolumeKeys, requirePersistent: maintaining, fetchImpl });
    if (!previous.volume) throw new Error('无法确认原卷备份来源');
    return previous.entries;
  };
  const oldObjects = existing ? await readOldBackup() : [];
  const allowEmpty = oldHealth?.providerStore?.source !== 'file' && ['1', 'true']
    .includes(String(env.CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP).toLowerCase());
  if (action === 'recreate' && !restoreFile) requireProviderBackupFiles(oldObjects, { allowEmpty });
  const observedProvider = oldHealth?.providerStore;
  const preserveUnverifiedVolume = action === 'update-in-place'
    && String(env.CLOADY_PRESERVE_PROVIDER_VOLUME_WITHOUT_BACKUP ?? '').trim() === '1'
    && oldObjects.length === 0 && observedProvider?.ready === true && observedProvider?.source === 'file'
    && Number.isSafeInteger(observedProvider.revision) && observedProvider.revision >= 1
    && Number.isSafeInteger(observedProvider.providerCount) && observedProvider.providerCount >= 1
    && Number.isSafeInteger(observedProvider.configuredKeyCount) && observedProvider.configuredKeyCount >= 0;
  const oldBackup = verifyProviderBackupContents(oldObjects, providerKey, { recover: Boolean(restoreFile) });
  const oldPrimary = oldBackup[0];
  if (observedProvider?.source === 'file' && (!oldPrimary || oldPrimary.revision !== observedProvider.revision
      || oldPrimary.providerCount !== observedProvider.providerCount) && !preserveUnverifiedVolume) {
    throw new Error('运行中的 Provider 修订与卷备份不一致，未变更应用');
  }
  if (preserveUnverifiedVolume) {
    Object.assign(rollback, {
      providerVolumePreserved: true,
      expectedProvider: {
        revision: observedProvider.revision,
        providerCount: observedProvider.providerCount,
        configuredKeyCount: observedProvider.configuredKeyCount,
      },
    });
  }
  const backup = restoreFile ? localProviderBackup(restoreFile, providerKey) : action === 'recreate' ? oldBackup : [];
  if (backup.length && !adminPassword) throw new Error('恢复 ProviderStore 需要启用的 Admin 以核对加载结果');
  const domains = action === 'recreate' ? await getList('/domains', 'domains', '读取域名') : [];
  if (domains.some(item => typeof item.host !== 'string' || !/^[a-z0-9.-]{1,253}$/i.test(item.host))) throw new Error('现有域名无法安全恢复');
  const zip = action === 'git-redeploy' ? null : zipSync(files, { level: 6, mtime: new Date(1980, 0, 1) });
  // The platform publishes no limit: 40.7 MiB was refused with HTTP 413 after
  // preflight had passed. Stop here instead, before anything is written.
  if (zip?.length > 39 * 1024 * 1024) throw new Error('压缩部署包超出平台大小上限');
  const generated = generatedEnvironment({ port, providerPath: migration.storePath, build, runID });
  const values = Object.assign(Object.create(null), generated);
  const secretKeys = [];
  if (action === 'recreate') {
    for (const item of currentVars) {
      if (discardOnRecreate.has(item.key)) continue;
      const value = await valueOf(item);
      if (typeof value !== 'string') throw new Error('无法在替换前读取完整的旧应用变量');
      values[item.key] = value;
      if (item.isSecret) secretKeys.push(item.key);
    }
  }
  for (const [name, value] of [['TELEGRAM_BOT_TOKEN', botToken], ['PROVIDER_CONFIG_KEY', localKey], ['ADMIN_PASSWORD', localPassword]]) {
    if (value) {
      values[name] = value;
      if (!secretKeys.includes(name)) secretKeys.push(name);
    }
  }
  values.DEPLOY_NOTES = ''; // Prevent the previously deployed binary from sending a stale startup notice.
  values.DEPLOY_LOG_CHAT = chat;
  if (configuredBase || currentOrigin) {
    values.PUBLIC_ASSET_BASE = configuredBase || currentOrigin;
    values.TELEGRAM_PUBLIC_BASE = values.PUBLIC_ASSET_BASE;
  }
  const verifyUnchanged = async () => {
    const observed = await discover();
    const current = existing ? await active() : null;
    const source = observed?.source;
    const previous = existing?.source;
    if ((observed?.id ?? null) !== (existing?.id ?? null)
      || ['type', 'uploadId', 'repoUrl', 'branch', 'subdir'].some(key => source?.[key] !== previous?.[key])
      || (existing && (current?.deploy?.id !== oldDeploy.id || identifyPatchedDeploy({ before: { deploy: oldDeploy }, after: current })
        || !classifyDeployFrame(current, oldDeploy.id).ok))) {
      throw new Error('预检后平台应用已更新，发布中止');
    }
  };
  await verifyPrivateNoticeRecipient({ token: botToken, chat, call });
  await verifyUnchanged();
  log('release.preflight', { outcome: 'accepted', action, commit, toolchain,
    node: process.version, artifact_digest: digest, delta_entries: notes ? notes.split('\n').length : 0,
    rollback_deploy_id: rollback?.deployID, rollback_source: rollback?.source.type,
    backup_revision: oldPrimary?.revision, backup_provider_count: oldPrimary?.providerCount,
    provider_backup_unverified: preserveUnverifiedVolume,
    restore_revision: backup[0]?.revision, dry_run: dryRun });
  if (dryRun) return;

  let receiptFields = {};
  const journal = fields => {
    receiptFields = { ...receiptFields, ...fields };
    saveReleaseReceipt(pendingPath, { target, runID, commit, build, artifactDigest: digest, action, rollback, stage: ctx.stage, ...receiptFields });
  };
  ctx.stage = 'prepare';
  const backupDir = path.join(directory, 'backup', runID);
  saveBackup(backupDir, oldBackup);
  if (restoreFile) saveBackup(path.join(backupDir, 'restore'), backup);
  journal({ backupRevision: oldPrimary?.revision, restoreRevision: backup[0]?.revision });

  ctx.stage = 'upload';
  let source;
  if (zip) {
    journal({});
    const upload = await api(`${ws}/uploads`, {
      method: 'POST', operation: '上传部署包',
      body: { files: [{ path: 'app.zip', content: Buffer.from(zip).toString('base64'), encoding: 'base64' }] },
    });
    source = { type: 'upload', uploadId: identifier(upload?.uploadId, '上传 ID') };
    journal({ uploadId: source.uploadId });
    log('release.uploaded', { upload_id: source.uploadId });
  }
  const isDesiredUpload = current => current?.source?.type === 'upload' && current.source.uploadId === source?.uploadId;
  const waitDeploy = async (initial, before) => {
    let selected = initial;
    return until('等待发布终态', async signal => {
      const frame = await active(signal);
      selected ??= identifyPatchedDeploy({ before, after: frame });
      if (!selected) return;
      const id = identifier(selected.id, '发布 ID');
      if (id !== ctx.deployID) {
        ctx.deployID = id;
        journal({ deployId: id });
        log('release.deploy_observed', { outcome: 'observed' });
      }
      const state = classifyDeployFrame(frame, id);
      const observed = state.id === id ? frame.deploy ?? frame
        : (await getList('/deploys', 'deploys', '读取发布历史', signal)).find(item => item.id === id);
      const terminal = classifyDeployFrame(observed, id);
      if (!terminal.terminal) return;
      if (!terminal.ok) throw new Error('目标发布失败');
      if (action === 'git-redeploy' && observed.sha !== commit) throw new Error('Git 平台发布未使用审核提交');
      const deployedUpload = observed.source?.uploadId ?? observed.uploadId;
      if (source && deployedUpload !== undefined && deployedUpload !== source.uploadId) throw new Error('平台发布未使用目标上传包');
      return observed;
    });
  };
  let currentSourceStarted = false;
  const beginCurrentSource = async expectedID => {
    const before = await active();
    if (!classifyDeployFrame(before, expectedID).ok) throw new Error('目标已有其他发布，未另行发布');
    const gitSource = action === 'git-redeploy';
    const commitMsg = `XPost release ${runID}`;
    journal({ operation: 'current_source', previousDeployId: before?.deploy?.id });
    const triggered = await api(appRoute('/deploy'), {
      method: 'POST', operation: '从当前来源发布',
      // The upload route deploys the app's current source without a Git SHA.
      body: gitSource ? { sha: commit, commitMsg } : undefined,
      reconcile: gitSource ? async () => {
        const next = (await active())?.deploy;
        if (next && next.id !== before?.deploy?.id && next.sha === commit && next.commitMsg === commitMsg) return { deploy: next };
      } : undefined,
    });
    const selected = selectDeployTarget({ response: triggered });
    if (!selected || selected.id === before?.deploy?.id) {
      const error = new Error('从当前来源发布未返回新的发布 ID，请核对平台记录');
      error.uncertain = true;
      throw error;
    }
    currentSourceStarted = true;
    await waitDeploy(selected, before);
  };

  const configured = async (settings, names) => {
    for (const name of names) await upsert(name, settings[name], secretKeys.includes(name));
    await until('等待应用变量提交', async signal => {
      const observed = await getVars(signal);
      for (const name of names) {
        const item = observed.find(entry => entry.key === name);
        if (!item || Boolean(item.isSecret) !== secretKeys.includes(name) || await valueOf(item, signal) !== settings[name]) return;
      }
      return true;
    }, { seconds: 60 });
  };
  const extraNames = ['TELEGRAM_BOT_TOKEN', 'PROVIDER_CONFIG_KEY', 'ADMIN_PASSWORD'].filter(name =>
    typeof values[name] === 'string' && (env[name]?.trim() || name === 'TELEGRAM_BOT_TOKEN'));
  const configure = settings => configured(settings, [...publicVariables, 'DEPLOY_LOG_CHAT', 'DEPLOY_NOTES', ...extraNames]);
  let selected;
  let before;
  if (maintaining) {
    await verifyUnchanged();
    ctx.stage = 'configure';
    journal({ operation: 'configure' });
    // Clear legacy notes before changing the recipient or restarting any old image.
    if (variable('DEPLOY_NOTES')) await configured(values, ['DEPLOY_NOTES']);
    await configure(values);
  }
  ctx.stage = 'deploy';
  if (action === 'update-in-place') {
    before = await active();
    if (!classifyDeployFrame(before, oldDeploy.id).ok) throw new Error('变量更新期间平台已有其他发布');
    journal({ operation: 'patch_source', previousDeployId: oldDeploy.id });
    const patch = await api(appRoute(''), { method: 'PATCH', operation: '原地更新应用', body: { source },
      reconcile: async () => (isDesiredUpload(await discover()) ? {} : undefined),
    });
    await until('等待上传来源提交', async signal => isDesiredUpload(await discover(signal)) ? true : undefined, { seconds: 60 });
    selected = identifyPatchedDeploy({ patchResponse: patch });
    selected ??= await until('等待 PATCH 发布帧', async signal => identifyPatchedDeploy({ before, after: await active(signal) }) ?? undefined,
      { seconds: 30, interval: 2000, optional: true });
    if (!selected) {
      const current = await active();
      const lastMoment = identifyPatchedDeploy({ before, after: current });
      if (lastMoment) selected = lastMoment;
      else if (classifyDeployFrame(current, oldDeploy.id).ok && isRunning(await appStatus()) && isDesiredUpload(await discover())) {
        log('release.current_source_redeploy', { outcome: 'source_only_patch', prior_deploy_id: oldDeploy.id });
        await beginCurrentSource(oldDeploy.id);
      } else {
        throw new Error('PATCH 发布状态不明确，未从当前来源另行发布');
      }
    }
  } else if (action === 'git-redeploy') {
    if (!classifyDeployFrame(await active(), oldDeploy.id).ok) throw new Error('变量更新期间平台已有其他发布');
    await beginCurrentSource(oldDeploy.id);
  } else {
    if (action === 'recreate') {
      await verifyUnchanged();
      const latest = await readOldBackup();
      if (oldObjects.length !== latest.length || oldObjects.some((entry, index) => entry.sha256 !== latest[index].sha256)) {
        throw new Error('预检后 Provider 卷内容发生变化，未移除旧应用');
      }
      journal({ operation: 'delete_app' });
      await api(appRoute(''), { method: 'DELETE', operation: '移除经预检的替换目标',
        reconcile: async () => (await discover() ? undefined : true),
      });
      await until('等待旧应用退出', async signal => (await discover(signal) ? undefined : true), { seconds: 120 });
      log('release.old_app_removed', { outcome: 'observed' });
    }
    journal({ operation: 'create_app' });
    const created = await api(`${ws}/deploy`, { method: 'POST', operation: '创建应用',
      body: { name: appName, region, env: environment, source, port, startCmd: '/xpostd', scale: size, values, secretKeys },
      reconcile: async () => (isDesiredUpload(await discover()) ? {} : undefined),
    });
    before = { deploy: null };
    selected = identifyPatchedDeploy({ patchResponse: created?.deploy ? created : undefined });
  }
  if (!ctx.deployID) await waitDeploy(selected, before);
  log('release.deploy_live', { outcome: 'accepted' });
  const running = await until('等待应用运行', async signal => {
    const state = await appStatus(signal);
    if (['failed', 'error', 'stopped'].includes(state?.status)) throw new Error('应用未能运行');
    if (!isRunning(state)) return;
    const result = await discover(signal);
    if (source && !isDesiredUpload(result)) throw new Error('运行应用的上传来源已变化');
    if (endpoint(result)) return result;
  });

  ctx.stage = 'configure';
  const origin = releaseURL(endpoint(running));
  const base = configuredBase || origin;
  const mount = await until('等待 Provider 持久卷', async signal => {
    const found = await getVolumes(signal);
    if (findProviderVolume(found, migration.storePath, { requirePersistent: true })) return found;
  }, { seconds: 90 });
  if (backup.length) {
    journal({ operation: 'restore_provider' });
    await restoreProviderBackup({ volumes: mount, storePath: migration.storePath, entries: backup, getVolumeKeys: useVolumeKeys, fetchImpl });
  }
  if (!maintaining || values.PUBLIC_ASSET_BASE !== base) {
    await configured({ ...values, PUBLIC_ASSET_BASE: base, TELEGRAM_PUBLIC_BASE: base }, ['PUBLIC_ASSET_BASE', 'TELEGRAM_PUBLIC_BASE']);
  }
  const identity = { action, commit, artifactDigest: digest, build, runID };
  const matches = version => matchesArtifact(version, identity);
  const readVersion = signal => readJSON(origin, '/api/version', signal).catch(() => null);
  const restart = async () => {
    const beforeRestart = await until('读取重启前实例', async signal => {
      const live = await readVersion(signal);
      if (Number.isFinite(Date.parse(live?.startedAt))) return live.startedAt;
    }, { seconds: 45 });
    const isNewProcess = live => Number.isFinite(Date.parse(live?.startedAt)) && live.startedAt !== beforeRestart;
    journal({ operation: 'restart_app', previousStartedAt: beforeRestart });
    await api(appRoute('/services/app/restart'), { method: 'POST', operation: '重启应用服务',
      reconcile: () => until('核对重启回执', async signal => isNewProcess(await readVersion(signal)) ? true : undefined,
        { seconds: 25, interval: 2000, optional: true }).then(found => found ?? undefined),
    });
    return until('等待新实例启动', async signal => {
      const live = await readVersion(signal);
      if (isNewProcess(live)) return live;
    }, { seconds: 90 });
  };
  // The platform lists new variables before applying them to the service.
  await pause(3000);
  const restarted = await restart();

  ctx.stage = 'verify';
  journal({ operation: 'verify' });
  const verify = (seconds, optional = false) => until('等待目标产物', async signal => {
    const live = await readVersion(signal);
    if (matches(live)) return live;
  }, { seconds, optional });
  let live = matches(restarted) ? restarted : await verify(60, true);
  if (!live) {
    const observed = await readVersion();
    const safeToAct = observed?.startedAt === restarted.startedAt && classifyDeployFrame(await active(), ctx.deployID).ok
      && isRunning(await appStatus()) && (!source || isDesiredUpload(await discover()));
    if (!safeToAct) throw new Error('平台或运行实例状态不明确；未重复发布或重启');
    const isOldArtifact = observed.build === oldVersion?.build && observed.sourceCommit === oldVersion?.sourceCommit
      && observed.artifactDigest === oldVersion?.artifactDigest;
    if (!currentSourceStarted && action === 'update-in-place' && isOldArtifact && !matchesEmbeddedArtifact(observed, identity)) {
      log('release.current_source_redeploy', { outcome: 'old_artifact_after_restart', prior_deploy_id: ctx.deployID });
      await beginCurrentSource(ctx.deployID);
    } else if (matchesEmbeddedArtifact(observed, identity)) {
      log('release.config_restart', { outcome: 'configuration_not_propagated' });
    } else {
      throw new Error('应用未执行目标产物');
    }
    const refreshed = await restart();
    live = matches(refreshed) ? refreshed : await verify(120);
  }
  const health = await until('等待服务就绪', async signal => {
    const h = await readJSON(origin, '/api/health', signal).catch(() => null);
    if (h?.build !== build || h.ready !== true) return;
    if (adminPassword && h.providerStore?.ready !== true) return;
    const restored = backup[0];
    if (restored && (h.providerStore?.source !== 'file' || h.providerStore?.revision !== restored.revision
      || h.providerStore?.providerCount !== restored.providerCount)) return;
    if (maintaining && oldPrimary && (h.providerStore?.source !== 'file' || h.providerStore?.revision < oldPrimary.revision)) return;
    if (preserveUnverifiedVolume && (h.providerStore?.ready !== true || h.providerStore?.source !== 'file'
      || !Number.isSafeInteger(h.providerStore?.revision) || h.providerStore.revision < observedProvider.revision
      || h.providerStore?.providerCount !== observedProvider.providerCount
      || h.providerStore?.configuredKeyCount !== observedProvider.configuredKeyCount)) return;
    return h;
  }, { seconds: 120 });
  await verifyProviderBackup({ volumes: await getVolumes(), storePath: migration.storePath,
    expected: backup, getVolumeKeys: useVolumeKeys, fetchImpl });
  for (const domain of domains) {
    const isRestored = items => items.some(item => item.host === domain.host && Boolean(item.isPrimary) === Boolean(domain.isPrimary));
    if (isRestored(await getList('/domains', 'domains', '读取域名'))) continue;
    journal({ operation: 'restore_domain' });
    await api(appRoute('/domains'), { method: 'POST', operation: '恢复应用域名',
      body: { host: domain.host, isPrimary: !!domain.isPrimary },
      reconcile: async () => isRestored(await getList('/domains', 'domains', '核对应用域名')) ? true : undefined,
    });
  }
  if (base !== origin && !matches(await readJSON(base, '/api/version'))) throw new Error('公网地址尚未指向已验收版本');
  if (!classifyDeployFrame(await active(), ctx.deployID).ok) throw new Error('Webhook 交接前目标发布已经变化');
  const guestDisabled = ['0', 'false', 'off', 'no'].includes(String(vars.TELEGRAM_GUEST_QUERIES ?? '').trim().toLowerCase());
  ctx.stage = 'webhook';
  journal({ operation: 'telegram_webhook' });
  await configureManagedWebhook({ token: botToken, base, guestEnabled: !guestDisabled,
    secret: sha256Hex(botToken), dropPending: dropPendingUpdatesEnabled(env), call });
  live = await verify(15);
  log('release.verified', { outcome: 'ready', started_at: new Date(live.startedAt).toISOString(),
    provider_revision: Number.isSafeInteger(health.providerStore?.revision) ? health.providerStore.revision : undefined,
    provider_count: Number.isSafeInteger(health.providerStore?.providerCount) ? health.providerStore.providerCount : undefined });

  ctx.stage = 'notice';
  journal({ operation: 'telegram_notice' });
  const receipt = { target, ...identity, deployId: ctx.deployID, recipient: chat, botID, status: 'pending', baselineCommitted: false,
    publicBase: base, remoteBaseline: maintaining ? remoteBaseline : undefined, remoteNotice: maintaining ? remoteNotice : undefined,
    message: releaseNotice({ build, url: base, runID, notes }) };
  save(receipt);
  await upsert(noticeStateKey, `${runID}:pending`);
  const sent = await deliverReleaseNotice({ receipt, save, token: botToken, chat, call });
  await upsert(releaseBaselineKey, commit);
  await upsert(noticeStateKey, `${runID}:sent`);
  save({ ...sent, baselineCommitted: true });
  log('release.baseline_committed', { outcome: 'accepted', source_commit: commit });
  fs.rmSync(pendingPath, { force: true });
  log('release.notice_sent', { outcome: 'accepted' });
  log('release.completed', { outcome: 'success', rollback_performed: false });
}

if (process.argv[1] && path.resolve(process.argv[1]) === scriptFile) {
  try {
    await runRelease({ output: fields => console.log(JSON.stringify(fields)) });
  } catch (error) {
    // Platform/network failures are reduced to an allowlisted operation and outcome.
    if (error.constructor === Error && !error.code && !error.message.includes('\n') && !/https?:\/\/|Bearer |bot\d+:/i.test(error.message)) {
      console.error(error.message);
    }
    process.exitCode = 2;
  }
}
