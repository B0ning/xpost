// 原生 Canvas 渲染隔离进程：主进程只收发 buffer，崩溃/超时由 worker terminate 兜底。
import { parentPort, workerData } from 'node:worker_threads';
import { renderServerCard } from './server-card.js';

try {
  const variant = workerData.variant || 'thread';
  const buffer = await renderServerCard(workerData.tweet, workerData.base, { variant });
  parentPort.postMessage({ ok: true, buffer: Buffer.from(buffer) });
} catch (error) {
  parentPort.postMessage({ ok: false, error: String(error?.message ?? error) });
}
