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
  planDeployAction, planProviderMigration, readProviderBackup, requireProviderBackupFiles,
  restoreProviderBackup, sha256Hex, validateCloadyApi, verifyProviderBackup,
} from './deploy-lib.mjs';
import { createCloadyClient, delay, readPublicJSON, releaseURL } from './deploy-api.mjs';
import {
  deliverReleaseNotice, incrementalReleaseNotes, privateNoticeRecipient, releaseBaselineKey,
  releaseNotice, saveReleaseReceipt, telegramReleaseCall, verifyPrivateNoticeRecipient,
} from './release-notice.mjs';

const repo = path.dirname(path.dirname(fileURLToPath(import.meta.url)));
const publicVariables = ['PORT', 'BUILD', 'PUBLIC_DIR', 'FONT_FILE', 'FONT_FILE_SEMIBOLD', 'FONT_FILE_EMOJI',
  'FONT_FILE_FALLBACKS', 'PROVIDER_STORE_PATH', 'TELEGRAM_PUBLIC_BASE', 'PUBLIC_ASSET_BASE',
  'TELEGRAM_WEBHOOK_MANAGED', 'XPOST_DEPLOY_RUN_ID'];
const discardOnRecreate = new Set([...publicVariables, 'RAILPACK_START_CMD', 'DEPLOY_NOTES', 'TELEGRAPH_TOKEN',
  'INLINE_STABLE_URL', 'IMGBB_API_KEY', 'HOST', 'NODE_ENV', releaseBaselineKey]);
const embedPath = 'go/cmd/xpostd/artifact-build.txt';
let stage = 'setup';
let runID = randomUUID();
let build = '';
let releaseLock;

const log = (event, fields = {}) => console.log(JSON.stringify({ event, stage, run_id: runID, build, ...fields }));
const git = (args, options = {}) => execFileSync('git', ['-C', repo, ...args], {
  encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'], windowsHide: true, ...options,
}).trim();
const flag = (name, setting) => process.argv.includes(name) || process.env[setting] === '1';
const plain = (vars, name) => vars.find(item => item.key === name && !item.isSecret)?.value;

function identifier(value, kind) {
  if (!/^[A-Za-z0-9][A-Za-z0-9_-]{0,79}$/.test(value ?? '')) throw new Error(`${kind} 无效`);
  return value;
}

function revision(value) {
  if (!/^[a-f0-9]{40}$/.test(value ?? '')) throw new Error('发布基线需要完整 Git commit SHA');
  return value;
}

function readMarker(file) {
  try {
    return JSON.parse(fs.readFileSync(file, 'utf8'));
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw new Error('现有发布回执无法读取');
  }
}

function backupFile(file) {
  const stat = fs.lstatSync(file);
  if (!stat.isFile() || stat.size > MAX_PROVIDER_BACKUP_BYTES) throw new Error('指定备份不是有效的有界普通文件');
  const bytes = fs.readFileSync(file);
  if (bytes.length !== stat.size) throw new Error('备份文件在读取期间变化');
  return bytes;
}

function validateBackup(entries) {
  if (entries.length && !entries.some(entry => entry.role === 'primary')) throw new Error('恢复需要已核实的主配置备份');
  for (const item of entries) {
    let header;
    try { header = JSON.parse(item.bytes.toString('utf8')); } catch { throw new Error('Provider 加密备份格式无效'); }
    if (header?.format !== 'xpost-provider-store' || header.version !== 1 || !header.nonce || !header.ciphertext) {
      throw new Error('Provider 加密备份格式无效');
    }
  }
  return entries;
}

function saveBackup(directory, entries) {
  if (entries.length === 0) return;
  fs.mkdirSync(directory, { recursive: true, mode: 0o700 });
  for (const item of entries) {
    const name = item.role === 'primary' ? 'providers.json' : 'providers.json.bak';
    fs.writeFileSync(path.join(directory, name), item.bytes, { flag: 'wx', mode: 0o600, flush: true });
  }
  saveReleaseReceipt(path.join(directory, 'manifest.json'), entries.map(({ role, byteLength, sha256 }) => ({ role, byteLength, sha256 })));
}

function requireReviewedMain(commit, claimed) {
  if (revision(claimed) !== commit || git(['rev-parse', 'refs/remotes/origin/main']) !== commit) {
    throw new Error('正式发布须从已审核合并的 origin/main 提交执行，并显式提供 CLOADY_REVIEWED_COMMIT');
  }
}

function previousChangelog(value, commit) {
  if (!value) return undefined;
  const previous = revision(value);
  const check = spawnSync('git', ['-C', repo, 'merge-base', '--is-ancestor', previous, commit], {
    stdio: 'ignore', windowsHide: true,
  });
  if (check.status !== 0) throw new Error('上一成功发布不在当前历史中，请先核实发布基线');
  return git(['show', `${previous}:CHANGELOG.md`]);
}

function matchesArtifact(live, { action, commit, artifactDigest, build, runID }) {
  return live?.build === build && live.artifactDigest === artifactDigest && live.deploymentId === runID
    && (action === 'git-redeploy' || live.sourceCommit === commit);
}

async function until(operation, check, { seconds = 480, interval = 5000 } = {}) {
  const expires = Date.now() + seconds * 1000;
  for (;;) {
    const value = await check();
    if (value !== undefined) return value;
    const remaining = expires - Date.now();
    if (remaining <= 0) throw new Error(`${operation}超时`);
    await delay(Math.min(interval, remaining));
  }
}

function endpoint(app) {
  return app?.endpoints?.find(item => item.protocol === 'http')?.url;
}

function generatedEnvironment({ port, providerPath }) {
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

async function main() {
  const dryRun = flag('--dry-run', 'CLOADY_DRY_RUN');
  const resume = process.argv.includes('--resume-notice');
  if (dryRun && resume) throw new Error('请选择 dry-run 或恢复通知');
  const appName = identifier(process.env.CLOADY_APP ?? 'xpost', '应用名');
  const environment = identifier(process.env.CLOADY_ENV ?? 'production', '环境');
  const region = identifier(process.env.CLOADY_REGION ?? 'jpn1', '区域');
  const port = Number(process.env.CLOADY_PORT ?? 3000);
  if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error('应用端口无效');
  const apiBase = validateCloadyApi(process.env.CLOADY_API ?? 'https://cloady.com/api', { allowlist: process.env.CLOADY_API_ALLOWLIST });
  const token = String(process.env.CLOADY_TOKEN ?? '').trim();
  if (!token) throw new Error('缺少 CLOADY_TOKEN');
  const api = createCloadyClient({ base: apiBase, token });
  stage = 'preflight';
  const commit = revision(git(['rev-parse', 'HEAD']));
  if (!dryRun && !resume) requireReviewedMain(commit, process.env.CLOADY_REVIEWED_COMMIT);
  const files = collectCommittedPackage(repo, commit);
  const digest = hashPackageFiles(files);
  build = goBuildId(files, process.env.BUILD_ID);
  files[embedPath] = Buffer.from(`${build}\n${commit}\n${digest}\n`);
  const toolchain = /^FROM (\S+) AS build/m.exec(Buffer.from(files.Dockerfile).toString('utf8'))?.[1] ?? 'unknown';

  let workspace = process.env.CLOADY_WORKSPACE;
  if (!workspace) {
    const available = (await api('/workspaces', { operation: '读取工作区' })).workspaces ?? [];
    if (available.length !== 1) throw new Error('请用 CLOADY_WORKSPACE 指定唯一目标工作区');
    workspace = available[0].slug;
  }
  const ws = `/workspaces/${identifier(workspace, '工作区')}`;
  const query = `?${new URLSearchParams({ env: environment, region })}`;
  const discover = async () => {
    const services = (await api(ws, { operation: '读取应用' })).workspace?.services ?? [];
    const matching = services.filter(item => (item.slug === appName || item.name === appName)
      && item.env === environment && item.region === region);
    if (matching.length > 1) throw new Error('发布目标不唯一');
    return matching[0] ?? null;
  };
  const target = sha256Hex(JSON.stringify([apiBase, workspace, appName, environment, region])).slice(0, 20);
  const directory = path.join(git(['rev-parse', '--path-format=absolute', '--git-common-dir']), 'xpost-release', target);
  const receiptPath = path.join(directory, 'receipt.json');
  const pendingPath = path.join(directory, 'pending.json');
  if (!dryRun) releaseLock = acquireDeployLock(path.join(directory, 'lock'));
  const existing = await discover();
  const slug = identifier(existing?.slug ?? appName, '应用路径');
  const app = `${ws}/apps/${slug}`;
  const appRoute = suffix => `${app}${suffix}${query}`;
  const getVars = async () => (await api(appRoute('/vars'), { operation: '读取应用变量' })).vars ?? [];
  const getVolumes = async () => (await api(appRoute('/volumes'), { operation: '读取挂载卷' })).volumes ?? [];
  const active = () => api(appRoute('/deploys/active'), { operation: '读取发布状态' });
  const currentVars = existing ? await getVars() : [];
  const valueOf = async item => item?.isSecret
    ? (await api(appRoute(`/vars/${identifier(item.id, '变量 ID')}/reveal`), { operation: '读取发布凭据' })).value
    : item?.value;
  const botToken = (process.env.TELEGRAM_BOT_TOKEN?.trim()
    || await valueOf(currentVars.find(item => item.key === 'TELEGRAM_BOT_TOKEN')) || '').trim();
  if (!/^[0-9]+:[A-Za-z0-9_-]+$/.test(botToken)) throw new Error('缺少有效 Telegram Bot 凭据');
  const chat = privateNoticeRecipient(process.env.CLOADY_TG_LOG_CHAT,
    await valueOf(currentVars.find(item => item.key === 'DEPLOY_LOG_CHAT')));
  const upsert = async (name, value, secret = false) => {
    const vars = await getVars();
    const found = vars.find(item => item.key === name);
    if (found && found.isSecret === secret && await valueOf(found) === value) return;
    const suffix = found ? `/vars/${identifier(found.id, '变量 ID')}` : '/vars';
    await api(appRoute(suffix), {
      method: found ? 'PATCH' : 'POST', operation: '同步应用变量',
      body: found ? { value, isSecret: secret } : { key: name, value, isSecret: secret },
      reconcile: async () => {
        const observed = (await getVars()).find(item => item.key === name);
        if (observed && observed.isSecret === secret && await valueOf(observed) === value) return true;
      },
    });
  };
  const save = record => saveReleaseReceipt(receiptPath, record);
  const currentReceipt = readMarker(receiptPath);
  const priorPlan = readMarker(pendingPath);
  if (resume) {
    stage = 'notice_resume';
    if (!currentReceipt || currentReceipt.target !== target || !existing) throw new Error('没有可恢复的已验收发布');
    if (currentReceipt.recipient !== chat) throw new Error('通知目标与原发布回执不一致');
    let receipt = currentReceipt;
    if (receipt.status === 'sending') {
      const confirmed = Number(process.env.CLOADY_CONFIRMED_NOTICE_MESSAGE_ID);
      if (Number.isSafeInteger(confirmed) && confirmed > 0) receipt = { ...receipt, status: 'sent', messageID: confirmed };
      else if (process.env.CLOADY_CONFIRM_NOTICE_NOT_SENT === '1') receipt = { ...receipt, status: 'pending' };
      else throw new Error('上次通知结果未知；核对私信后按文档确认已发送或未发送，避免重复消息');
    }
    runID = currentReceipt.runID;
    build = currentReceipt.build;
    const live = await readPublicJSON(releaseURL(endpoint(existing)), '/api/version');
    if (!matchesArtifact(live, currentReceipt)) {
      throw new Error('已验收目标与当前线上版本不同');
    }
    await verifyPrivateNoticeRecipient({ token: botToken, chat });
    if (receipt !== currentReceipt) save(receipt);
    const sent = await deliverReleaseNotice({ receipt, save, token: botToken, chat });
    await upsert(releaseBaselineKey, currentReceipt.commit);
    save({ ...sent, baselineCommitted: true });
    fs.rmSync(pendingPath, { force: true });
    log('release.notice_sent', { message_id: sent.messageID, outcome: 'accepted' });
    return;
  }
  if (priorPlan || (currentReceipt && currentReceipt.status !== 'sent')) {
    throw new Error('已有未完成发布。已验收目标可用 --resume-notice；其它情况先依发布记录核实平台状态');
  }

  const action = planDeployAction({ existing, replace: flag('--replace', 'CLOADY_REPLACE') }).action;
  if (action === 'reject-existing') throw new Error('现有应用来源需要明确选择替换');
  const maintaining = action === 'update-in-place' || action === 'git-redeploy';
  if (!maintaining && slug !== appName) throw new Error('应用名称与 slug 不一致，无法安全替换');
  const size = {
    cpu: Number(process.env.CLOADY_CPU ?? existing?.scale?.cpu ?? 1),
    memory: Number(process.env.CLOADY_MEMORY ?? existing?.scale?.memory ?? 1),
  };
  if (!Number.isFinite(size.cpu) || size.cpu <= 0 || !Number.isFinite(size.memory) || size.memory <= 0 || size.memory > 1) {
    throw new Error('应用规格无效或超出当前内存额度');
  }
  const currentOrigin = existing ? releaseURL(endpoint(existing)) : '';
  const configuredBase = process.env.CLOADY_PUBLIC_BASE ? releaseURL(process.env.CLOADY_PUBLIC_BASE) : '';
  const oldVersion = existing ? await readPublicJSON(currentOrigin, '/api/version') : null;
  const oldHealth = existing ? await readPublicJSON(currentOrigin, '/api/health') : null;
  const oldDeploy = existing ? (await active()).deploy : null;
  if (oldDeploy?.status === 'building' || oldDeploy?.status === 'deploying') throw new Error('平台已有正在进行的发布');
  const remoteBaseline = plain(currentVars, releaseBaselineKey);
  const configuredBaseline = process.env.CLOADY_LAST_RELEASE_COMMIT?.trim();
  if (remoteBaseline && configuredBaseline && configuredBaseline !== remoteBaseline) throw new Error('显式基线与平台成功回执不一致');
  const baseline = remoteBaseline || configuredBaseline;
  if (existing && !baseline) throw new Error('旧应用缺少发布基线，请用 CLOADY_LAST_RELEASE_COMMIT 指定已核实的上次上线提交');
  if (oldVersion?.sourceCommit && oldVersion.sourceCommit !== baseline) throw new Error('当前运行产物与已发布基线不一致');
  const oldChangelog = previousChangelog(baseline, commit);
  const notes = incrementalReleaseNotes(git(['show', `${commit}:CHANGELOG.md`]), oldChangelog);
  if (oldHealth?.ready !== true && existing) throw new Error('无法确认上一版本健康，部署前需核实回退目标');
  if (action === 'git-redeploy') {
    const source = existing.source;
    const remote = git(['remote', 'get-url', 'origin']);
    const sameRepo = value => /^https:\/\/github\.com\/[^?#]+$/i.test(value ?? '')
      ? value.toLowerCase().replace(/(?:\.git)?\/$|\.git$/g, '') : '';
    if (source.branch !== 'main' || source.subdir || !sameRepo(remote) || sameRepo(source.repoUrl) !== sameRepo(remote)) {
      throw new Error('Git 应用须指向当前仓库根目录的已验证主分支');
    }
    if (process.env.BUILD_ID?.trim()) throw new Error('Git 来源由构建产物生成 build，不支持覆盖 BUILD_ID');
  }

  const vars = Object.fromEntries(currentVars.filter(item => !item.isSecret).map(item => [item.key, item.value]));
  const volumes = existing ? await getVolumes() : [];
  const migration = planProviderMigration({ values: vars, env: process.env, existing: Boolean(existing),
    volumes, composeIncluded: 'docker-compose.yml' in files, inPlace: maintaining });
  if (!migration.ok || (maintaining && !findProviderVolume(volumes, migration.storePath, { requirePersistent: true }))) {
    throw new Error('未找到可保留的 Provider 持久卷，或配置路径超出 /data');
  }
  const variable = key => currentVars.find(item => item.key === key);
  const hasProviderKey = Boolean(variable('PROVIDER_CONFIG_KEY') || process.env.PROVIDER_CONFIG_KEY);
  if (variable('PROVIDER_CONFIG_KEY') && process.env.PROVIDER_CONFIG_KEY
    && process.env.PROVIDER_CONFIG_KEY !== await valueOf(variable('PROVIDER_CONFIG_KEY'))) {
    throw new Error('检测到配置密钥变化，需单独完成 ProviderStore 密钥轮换');
  }
  if ((variable('ADMIN_PASSWORD') || process.env.ADMIN_PASSWORD) && !hasProviderKey) {
    throw new Error('启用 Admin 时缺少 ProviderStore 密钥');
  }
  if (maintaining && hasProviderKey && oldHealth?.providerStore?.ready !== true) throw new Error('上一版本的 ProviderStore 未就绪');
  const useVolumeKeys = item => api(`${app}/keys?${new URLSearchParams({ volume: item.name,
    kind: item.kind, env: environment, region })}`, { operation: '读取持久卷凭据' });
  let backup = [];
  const restoreFile = process.env.CLOADY_PROVIDER_BACKUP_FILE?.trim();
  if (maintaining && restoreFile) throw new Error('原地部署不覆盖当前 ProviderStore，恢复请按独立流程操作');
  if (restoreFile) {
    const paths = [['primary', restoreFile]];
    if (fs.existsSync(`${restoreFile}.bak`)) paths.push(['backup', `${restoreFile}.bak`]);
    backup = validateBackup(paths.map(([role, file]) => {
      const bytes = backupFile(file);
      return { role, bytes, byteLength: bytes.length, sha256: sha256Hex(bytes) };
    }));
  } else if (action === 'recreate') {
    const previous = await readProviderBackup({ volumes, storePath: migration.backupStorePath, getVolumeKeys: useVolumeKeys });
    const allowEmpty = ['1', 'true'].includes(String(process.env.CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP).toLowerCase());
    backup = validateBackup(requireProviderBackupFiles(previous.entries, { allowEmpty }));
  }
  if (backup.length && !hasProviderKey) throw new Error('恢复 ProviderStore 需要现有配置密钥');
  const domains = action === 'recreate' ? (await api(appRoute('/domains'), { operation: '读取域名' })).domains ?? [] : [];
  const zip = action === 'git-redeploy' ? null : zipSync(files, { level: 6 });
  if (zip?.length > 48 * 1024 * 1024) throw new Error('压缩部署包超出平台大小上限');
  const generated = generatedEnvironment({ port, providerPath: migration.storePath });
  const values = { ...generated };
  const secretKeys = [];
  if (action === 'recreate') {
    for (const item of currentVars) {
      if (discardOnRecreate.has(item.key)) continue;
      values[item.key] = await valueOf(item);
      if (item.isSecret) secretKeys.push(item.key);
    }
  }
  for (const [name, value] of [['TELEGRAM_BOT_TOKEN', botToken], ['PROVIDER_CONFIG_KEY', process.env.PROVIDER_CONFIG_KEY], ['ADMIN_PASSWORD', process.env.ADMIN_PASSWORD]]) {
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
  await verifyPrivateNoticeRecipient({ token: botToken, chat });
  const rollback = existing ? { uploadId: existing.source?.uploadId ?? null,
    deployID: oldDeploy?.id ?? null, canRollback: oldDeploy?.canRollback === true,
    commit: baseline, previousBuild: oldVersion?.build ?? null } : null;
  log('release.preflight', { outcome: 'accepted', action, commit, toolchain,
    node: process.version, artifact_digest: digest, delta_entries: notes ? notes.split('\n').length : 0,
    rollback_source: Boolean(rollback?.uploadId || rollback?.canRollback || rollback?.commit), dry_run: dryRun });
  if (dryRun) return;

  const journal = fields => saveReleaseReceipt(pendingPath, {
    target, runID, commit, build, artifactDigest: digest, action, rollback, stage, ...fields,
  });
  stage = 'prepare';
  if (backup.length) saveBackup(path.join(directory, 'backup', runID), backup);
  journal({});
  const observedBefore = await discover();
  if ((observedBefore?.id ?? null) !== (existing?.id ?? null)
    || (observedBefore?.source?.uploadId ?? null) !== (existing?.source?.uploadId ?? null)
    || (existing && ((await active()).deploy?.id ?? null) !== (oldDeploy?.id ?? null))) {
    throw new Error('预检后平台应用已更新，发布中止');
  }
  if (maintaining) {
    // Park the legacy notice before a mixed-version restart could replay it.
    if (variable('DEPLOY_NOTES')) await upsert('DEPLOY_NOTES', '');
    await upsert('DEPLOY_LOG_CHAT', chat);
    await upsert('TELEGRAM_WEBHOOK_MANAGED', '1');
    await upsert('XPOST_DEPLOY_RUN_ID', runID);
  }

  stage = 'upload';
  let source;
  if (zip) {
    journal({});
    const upload = await api(`${ws}/uploads`, {
      method: 'POST', operation: '上传部署包',
      body: { files: [{ path: 'app.zip', content: Buffer.from(zip).toString('base64'), encoding: 'base64' }] },
    });
    source = { type: 'upload', uploadId: identifier(upload?.uploadId, '上传 ID') };
    log('release.uploaded', { upload_id: source.uploadId });
  }
  const isDesiredUpload = current => current?.source?.type === 'upload' && current.source.uploadId === source?.uploadId;
  const waitDeploy = async (initial, before) => {
    let selected = initial;
    return until('等待发布终态', async () => {
      const frame = await active();
      if (!selected) selected = identifyPatchedDeploy({ before, after: frame });
      if (!selected) return;
      const state = classifyDeployFrame(frame, String(selected.id));
      if (!state.terminal) {
        const latest = (await api(appRoute('/deploys'), { operation: '读取发布历史' })).deploys;
        const previous = latest?.find(item => item.id === selected.id);
        const found = classifyDeployFrame(previous, String(selected.id));
        if (!found.terminal) return;
        if (!found.ok) throw new Error('目标发布失败');
        return previous;
      }
      if (!state.ok) throw new Error('目标发布失败');
      return frame.deploy ?? frame;
    });
  };
  const beginCurrentSource = async () => {
    const before = await active();
    const triggered = await api(appRoute('/deploy'), {
      method: 'POST', operation: '从当前来源发布', body: { sha: commit, commitMsg: `XPost release ${runID}` },
      reconcile: async () => {
        const next = (await active()).deploy;
        if (next?.id !== before.deploy?.id && next?.sha === commit && next.commitMsg === `XPost release ${runID}`) return { deploy: next };
      },
    });
    return waitDeploy(triggered?.deploy, before);
  };

  stage = 'deploy';
  journal({ uploadId: source?.uploadId });
  let deployment;
  if (action === 'update-in-place') {
    const before = await active();
    const patch = await api(appRoute(''), { method: 'PATCH', operation: '原地更新应用', body: { source },
      reconcile: async () => (isDesiredUpload(await discover()) ? {} : undefined),
    });
    deployment = await waitDeploy(identifyPatchedDeploy({ patchResponse: patch }), before);
  } else if (action === 'git-redeploy') {
    deployment = await beginCurrentSource();
  } else {
    if (action === 'recreate') {
      await api(appRoute(''), { method: 'DELETE', operation: '移除经预检的替换目标',
        reconcile: async () => (await discover() ? undefined : true),
      });
      await until('等待旧应用退出', async () => (await discover() ? undefined : true), { seconds: 120 });
    }
    await api(`${ws}/deploy`, { method: 'POST', operation: '创建应用',
      body: { name: appName, region, env: environment, source, port, startCmd: '/xpostd', scale: size, values, secretKeys },
      reconcile: async () => (isDesiredUpload(await discover()) ? {} : undefined),
    });
    deployment = await waitDeploy(null, { deploy: null });
  }
  log('release.deploy_live', { deploy_id: deployment.id });
  journal({ uploadId: source?.uploadId, deployId: deployment.id });
  const running = await until('等待应用运行', async () => {
    const state = await api(appRoute('/status'), { operation: '读取应用运行状态' });
    if (['failed', 'error', 'stopped'].includes(state.status)) throw new Error('应用未能运行');
    if (state.status !== 'running' || state.deploying) return;
    const result = await discover();
    if (endpoint(result)) return result;
  });

  stage = 'configure';
  const origin = releaseURL(endpoint(running));
  const base = configuredBase || origin;
  const mount = await until('等待 Provider 持久卷', async () => {
    const found = await getVolumes();
    if (findProviderVolume(found, migration.storePath, { requirePersistent: true })) return found;
  }, { seconds: 90 });
  if (backup.length) await restoreProviderBackup({ volumes: mount, storePath: migration.storePath, entries: backup, getVolumeKeys: useVolumeKeys });
  generated.PUBLIC_ASSET_BASE = base;
  generated.TELEGRAM_PUBLIC_BASE = base;
  for (const name of publicVariables) await upsert(name, generated[name]);
  if (process.env.TELEGRAM_BOT_TOKEN) await upsert('TELEGRAM_BOT_TOKEN', botToken, true);
  for (const name of ['ADMIN_PASSWORD', 'PROVIDER_CONFIG_KEY']) {
    if (process.env[name]) await upsert(name, process.env[name], true);
  }
  await until('等待应用变量提交', async () => {
    const vars = await getVars();
    if (publicVariables.every(name => plain(vars, name) === generated[name])) return true;
  }, { seconds: 60 });
  const restart = async () => {
    const before = await readPublicJSON(origin, '/api/version').catch(() => null);
    await api(appRoute('/services/app/restart'), { method: 'POST', operation: '重启应用服务',
      reconcile: async () => {
        const observed = await readPublicJSON(origin, '/api/version').catch(() => null);
        if (before?.startedAt && observed?.startedAt && observed.startedAt !== before.startedAt) return true;
      },
    });
  };
  await restart();

  stage = 'verify';
  const identity = { action, commit, artifactDigest: digest, build, runID };
  const matches = version => matchesArtifact(version, identity);
  const verify = seconds => until('等待目标产物', async () => {
    const live = await readPublicJSON(origin, '/api/version').catch(() => null);
    if (matches(live)) return live;
  }, { seconds });
  try {
    await verify(60);
  } catch (error) {
    if (action !== 'update-in-place' || !isDesiredUpload(await discover())) throw error;
    log('release.current_source_redeploy', { prior_deploy_id: deployment.id });
    deployment = await beginCurrentSource();
    await verify(120);
  }
  const health = await until('等待服务就绪', async () => {
    const h = await readPublicJSON(origin, '/api/health').catch(() => null);
    if (h?.build !== build || h.ready !== true) return;
    if (hasProviderKey && h.providerStore?.ready !== true) return;
    if (maintaining && oldHealth?.providerStore?.source === 'file' && h.providerStore?.source !== 'file') return;
    if (maintaining && (h.providerStore?.revision ?? 0) < (oldHealth?.providerStore?.revision ?? 0)) return;
    return h;
  }, { seconds: 120 });
  await verifyProviderBackup({ volumes: await getVolumes(), storePath: migration.storePath,
    expected: backup, getVolumeKeys: useVolumeKeys });
  for (const domain of domains) {
    await api(appRoute('/domains'), { method: 'POST', operation: '恢复应用域名',
      body: { host: domain.host, isPrimary: !!domain.isPrimary },
      reconcile: async () => {
        const now = await api(appRoute('/domains'), { operation: '核对应用域名' });
        if (now.domains.some(item => item.host === domain.host)) return true;
      },
    });
  }
  if (base !== origin && !matches(await readPublicJSON(base, '/api/version'))) throw new Error('公网地址尚未指向已验收版本');
  const guestDisabled = ['0', 'false', 'off', 'no'].includes(String(vars.TELEGRAM_GUEST_QUERIES ?? '').trim().toLowerCase());
  const allowed = ['message', 'inline_query', 'callback_query', 'chosen_inline_result'];
  if (!guestDisabled) allowed.push('guest_message');
  const webhookURL = `${base}/tg/webhook`;
  const drop = dropPendingUpdatesEnabled();
  await telegramReleaseCall(botToken, 'setWebhook', {
    url: webhookURL, secret_token: sha256Hex(botToken), allowed_updates: allowed, drop_pending_updates: drop,
  });
  const webhook = await telegramReleaseCall(botToken, 'getWebhookInfo', {});
  if (webhook.url !== webhookURL || !Array.isArray(webhook.allowed_updates)
    || webhook.allowed_updates.length !== allowed.length || allowed.some(item => !webhook.allowed_updates.includes(item))) {
    throw new Error('Telegram webhook 验收失败');
  }
  await verify(15);
  log('release.verified', { deploy_id: deployment.id, outcome: 'ready', provider_revision: health.providerStore?.revision });

  stage = 'notice';
  const receipt = { target, ...identity, deployId: deployment.id, recipient: chat, status: 'pending', baselineCommitted: false,
    message: releaseNotice({ build, url: base, runID, notes }) };
  save(receipt);
  const sent = await deliverReleaseNotice({ receipt, save, token: botToken, chat });
  await upsert(releaseBaselineKey, commit);
  save({ ...sent, baselineCommitted: true });
  log('release.baseline_committed', { outcome: 'accepted', source_commit: commit });
  fs.rmSync(pendingPath, { force: true });
  log('release.notice_sent', { message_id: sent.messageID, outcome: 'accepted' });
  log('release.completed', { outcome: 'success', deploy_id: deployment.id });
}

try {
  await main();
} catch (error) {
  log('release.failed', { outcome: error.uncertain ? 'unknown' : 'failed', code: `release_${stage}_failed` });
  // Platform/network failures are already reduced to an allowlisted operation and outcome.
  if (error.constructor === Error && !error.code && !error.message.includes('\n') && !/https?:\/\/|Bearer |bot\d+:/i.test(error.message)) {
    console.error(error.message);
  }
  process.exitCode = 2;
} finally {
  releaseLock?.();
}
