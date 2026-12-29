import fs from 'node:fs';
import path from 'node:path';
import { changelogUnreleased, clipReleaseNotes, readResponseBytes } from './deploy-lib.mjs';

export const releaseBaselineKey = 'XPOST_LAST_RELEASE_COMMIT';

// Unreleased can be carried across deploys or archived into a new release
// section. Comparing complete entries to the last deployed changelog handles
// both workflows without replaying older sections or requiring a local ledger.
function entries(markdown) {
  const result = [];
  let section = '';
  let fenced = false;
  for (const source of String(markdown ?? '').split(/\r?\n/)) {
    const line = source.trimEnd();
    if (/^\s*```/.test(line)) {
      fenced = !fenced;
      continue;
    }
    if (fenced) continue;
    const heading = /^##\s+(.+)$/.exec(line);
    if (heading) {
      section = heading[1].trim();
      continue;
    }
    const item = /^[-*]\s+(\S.*)$/.exec(line);
    if (section && item) result.push({ section, text: item[1].trim() });
  }
  return result;
}

export function incrementalReleaseNotes(current, previous) {
  if (previous === undefined) return changelogUnreleased(current);
  const previousEntries = entries(previous);
  const released = new Set(previousEntries.map(({ text }) => text));
  const existingSections = new Set(previousEntries.map(({ section }) => section));
  const delta = [];
  for (const { section, text } of entries(current)) {
    const pending = section.toLowerCase() === 'unreleased' || !existingSections.has(section);
    if (!pending || released.has(text)) continue;
    delta.push(`- ${text}`);
    released.add(text);
  }
  return delta.join('\n');
}

export function privateNoticeRecipient(override, existing) {
  const chat = String(override ?? '').trim() || String(existing ?? '').trim();
  if (!/^[1-9][0-9]{0,15}$/.test(chat) || !Number.isSafeInteger(Number(chat))) {
    throw new Error('CLOADY_TG_LOG_CHAT 必须是已允许 Bot 私信的 Telegram 用户 ID');
  }
  return chat;
}

export function releaseNotice({ build, url, runID, notes }) {
  const base = new URL(url);
  const admin = new URL('/admin/providers', base);
  const header = [
    'XPost 部署完成',
    `地址：${base.href}`,
    `AI Provider 管理页：${admin.href}`,
    `build：${build}`,
    `发布编号：${runID}`,
    '',
    '本次更新：',
  ].join('\n');
  const delta = clipReleaseNotes(notes, 4000 - Array.from(header).length - 1);
  return `${header}\n${delta || '本次重新部署无新增变更。'}`;
}

export async function telegramReleaseCall(token, method, payload, fetchImpl = globalThis.fetch) {
  if (!/^[0-9]+:[A-Za-z0-9_-]+$/.test(token)) throw new Error('Telegram Bot 凭据格式无效');
  let response;
  let data;
  try {
    response = await fetchImpl(`https://api.telegram.org/bot${token}/${method}`, {
      method: 'POST', redirect: 'error', signal: AbortSignal.timeout(20_000),
      headers: { 'content-type': 'application/json' }, body: JSON.stringify(payload),
    });
    data = JSON.parse(await readResponseBytes(response, 256 * 1024));
  } catch {
    const error = new Error(`Telegram ${method}：未取得可确认回执`);
    error.uncertain = true;
    throw error;
  }
  if (!response.ok || data?.ok !== true) {
    const error = new Error(`Telegram ${method}：HTTP ${response.status} 请求未获确认`);
    error.uncertain = response.status >= 500 || data?.ok !== false;
    throw error;
  }
  return data.result;
}

export async function verifyPrivateNoticeRecipient({ token, chat, call = telegramReleaseCall }) {
  const result = await call(token, 'getChat', { chat_id: chat });
  if (result?.type !== 'private' || String(result.id) !== chat) {
    throw new Error('Telegram 更新通知目标必须是已确认的私信会话');
  }
}

export async function deliverReleaseNotice({ receipt, save, token, chat, call = telegramReleaseCall }) {
  if (receipt.status === 'sent') return receipt;
  if (receipt.status !== 'pending') throw new Error('上次私信回执未知，核实后再继续以免重复发送');
  // A timeout after Telegram accepted the message is indistinguishable from a
  // failed send. Leave the receipt in an explicit state before the network call.
  save({ ...receipt, status: 'sending' });
  let result;
  try {
    result = await call(token, 'sendMessage', {
      chat_id: chat, text: receipt.message, link_preview_options: { is_disabled: true },
    });
  } catch (error) {
    if (error.uncertain !== true) save(receipt);
    throw error;
  }
  if (!Number.isSafeInteger(result?.message_id) || result.message_id < 1) {
    throw new Error('Telegram 未返回私信消息编号，需核对后续结果');
  }
  const sent = { ...receipt, status: 'sent', messageID: result.message_id };
  save(sent);
  return sent;
}

export function saveReleaseReceipt(file, receipt) {
  fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
  const temp = `${file}.${process.pid}.tmp`;
  try {
    fs.writeFileSync(temp, `${JSON.stringify(receipt)}\n`, { flag: 'wx', mode: 0o600, flush: true });
    fs.renameSync(temp, file);
  } finally {
    fs.rmSync(temp, { force: true });
  }
}
