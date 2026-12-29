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
    error.rejected = response.status >= 400 && response.status < 500
      && data?.ok === false && data.error_code === response.status;
    error.uncertain = !error.rejected;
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

export async function configureManagedWebhook({ token, base, guestEnabled, guestRequired = false, dropPending, secret, call = telegramReleaseCall }) {
  let effectiveGuest = Boolean(guestEnabled);
  if (effectiveGuest && (await call(token, 'getMe', {}))?.supports_guest_queries !== true) {
    let rejected = false;
    try {
      await call(token, 'setMySettings', { supports_guest_queries: true });
    } catch (error) {
      if (!error.uncertain) rejected = true;
    }
    const supported = (await call(token, 'getMe', {}))?.supports_guest_queries === true;
    if (!supported && guestRequired) throw new Error('Telegram Guest 能力验收失败');
    if (!supported) effectiveGuest = false;
    if (rejected && !supported) effectiveGuest = false;
  }
  const allowed = ['message', 'inline_query', 'callback_query', 'chosen_inline_result'];
  if (effectiveGuest) allowed.push('guest_message');
  const url = `${base}/tg/webhook`;
  // A lost write receipt can't prove the secret or queue drop; do not retry or accept based only on getWebhookInfo.
  await call(token, 'setWebhook', { url, secret_token: secret, allowed_updates: allowed, drop_pending_updates: dropPending });
  const observed = await call(token, 'getWebhookInfo', {});
  if (observed?.url !== url || !Array.isArray(observed.allowed_updates)
    || observed.allowed_updates.length !== allowed.length || allowed.some(item => !observed.allowed_updates.includes(item))) {
    throw new Error('Telegram webhook 验收失败');
  }
  return { guestEnabled: effectiveGuest, webhook: observed };
}

export function reconcileNoticeReceipt(receipt, { confirmedMessageID, confirmedNotSent } = {}) {
  if (receipt.status !== 'sending') return receipt;
  if (confirmedMessageID && confirmedNotSent) throw new Error('请选择确认已发或未发，不能同时指定');
  if (confirmedMessageID) {
    const messageID = Number(confirmedMessageID);
    if (!/^[1-9][0-9]*$/.test(confirmedMessageID) || !Number.isSafeInteger(messageID)) throw new Error('私信消息编号无效');
    return { ...receipt, status: 'sent', messageID };
  }
  if (confirmedNotSent) return { ...receipt, status: 'pending' };
  throw new Error('上次通知结果未知；核对私信后按文档确认已发送或未发送，避免重复消息');
}

export async function deliverReleaseNotice({ receipt, save, token, chat, call = telegramReleaseCall }) {
  if (receipt.recipient !== chat || receipt.botID !== token.split(':', 1)[0]) throw new Error('通知 Bot 或私信目标与回执不一致');
  if (receipt.status === 'sent' && Number.isSafeInteger(receipt.messageID) && receipt.messageID > 0) return receipt;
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
    if (error.rejected === true) save(receipt);
    throw error;
  }
  if (!Number.isSafeInteger(result?.message_id) || result.message_id < 1
    || result.chat?.type !== 'private' || String(result.chat.id) !== chat) {
    const error = new Error('Telegram 未返回可核对的私信消息编号，需核对后续结果');
    error.uncertain = true;
    throw error;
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
