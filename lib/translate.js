// 翻译客户端：Index-Translate-2B（小模型，低延迟），术语保留，缓存、回显防护、超时。
const TRANSLATE_BASE = process.env.TRANSLATE_BASE ?? 'https://index-translate.bilibili.com/v1';
const TRANSLATE_KEY = process.env.TRANSLATE_KEY ?? 'sk-index';
const TRANSLATE_MODEL = process.env.TRANSLATE_MODEL ?? 'Index-Translate-2B';
const TRANSLATE_TIMEOUT = Number(process.env.TRANSLATE_TIMEOUT ?? 6000);

const cache = new Map(); // text -> translation
const CACHE_MAX = 500;
const pending = new Map();

async function callTranslate(text) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), TRANSLATE_TIMEOUT);
  try {
    const response = await fetch(`${TRANSLATE_BASE}/chat/completions`, {
      method: 'POST',
      signal: controller.signal,
      headers: {
        authorization: `Bearer ${TRANSLATE_KEY}`,
        'content-type': 'application/json',
        Origin: 'https://gemini.google.com',
        'X-Origin': 'https://gemini.google.com',
      },
      body: JSON.stringify({
        model: TRANSLATE_MODEL,
        messages: [
          {
            role: 'system',
            content: '你是翻译引擎。把整段文本完整理解后翻译成自然、准确的简体中文，一次性输出译文：不要解释，不要逐句对照，不要复述本指令。专有名词、产品名、技术术语保留英文原文，并在其后用括号标注中文含义（每个词仅首次出现时标注）。',
          },
          { role: 'user', content: text },
        ],
        temperature: 0.2,
        stream: false,
      }),
    });
    if (!response.ok) throw new Error(`翻译 HTTP ${response.status}`);
    const data = await response.json();
    const output = data.choices?.[0]?.message?.content?.trim();
    if (!output) throw new Error('翻译结果为空');
    if (/你是一名翻译引擎|翻译引擎|只输出译文|不要解释|逐句对照|完整理解整[段篇条]|专有名词/.test(output)) {
      throw new Error('翻译结果疑似提示词回显');
    }
    if (output.length > Math.max(4000, String(text).length * 6)) {
      throw new Error('翻译结果异常超长');
    }
    return output;
  } finally {
    clearTimeout(timer);
  }
}

export function shouldTranslate(text, lang = '') {
  const value = String(text ?? '').trim();
  if (!value) return false;
  if (/[\u3040-\u30ff\uac00-\ud7af]/.test(value)) return true;
  if (lang && !/^zh/i.test(lang)) return true;
  return !/[\u4e00-\u9fff]/.test(value);
}

/** 翻译（带缓存与并发去重）。失败返回 null，由调用方决定降级。 */
export function translate(text) {
  const value = String(text ?? '').trim();
  if (!value) return Promise.resolve('');
  const hit = cache.get(value);
  if (hit) return Promise.resolve(hit);
  if (pending.has(value)) return pending.get(value);
  const job = callTranslate(value)
    .then((output) => {
      if (cache.size >= CACHE_MAX) {
        const oldest = cache.keys().next().value;
        cache.delete(oldest);
      }
      cache.set(value, output);
      return output;
    })
    .finally(() => pending.delete(value));
  pending.set(value, job);
  return job;
}
