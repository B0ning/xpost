// 翻译客户端：默认 Index-Translate-35B-A3B（自然度更好），术语保留，缓存、回显防护、超时。
const TRANSLATE_BASE = process.env.TRANSLATE_BASE ?? 'https://index-translate.bilibili.com/v1';
const TRANSLATE_KEY = process.env.TRANSLATE_KEY ?? 'sk-index';
const TRANSLATE_MODEL = process.env.TRANSLATE_MODEL ?? 'Index-Translate-35B-A3B';
const TRANSLATE_TIMEOUT = Number(process.env.TRANSLATE_TIMEOUT ?? 25000);

const cache = new Map(); // text -> translation
const TERM_ANNOTATIONS = {
  AI: '人工智能',
  LLM: '大语言模型',
  API: '接口',
  GPT: '生成式预训练模型',
  GPU: '图形处理器',
  CPU: '中央处理器',
  SaaS: '软件即服务',
};
function annotateTerms(text) {
  let output = String(text ?? '');
  for (const [term, zh] of Object.entries(TERM_ANNOTATIONS)) {
    const re = new RegExp(`(?<![A-Za-z0-9])${term}(?![A-Za-z0-9])(?!\\s*[（(])`, 'g');
    output = output.replace(re, `${term}（${zh}）`);
  }
  return output;
}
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
            content: '你是中文母语译者。先理解整段话的语境、情绪和说话人语气，再用自然、口语化、像真人说话的中文表达，避免逐字直译和翻译腔。原文是口语、吐槽、玩梗或网络表达时，保留它的语感；原文是正式说明时，用自然书面语。保留事实、立场和幽默，不添加原文没有的信息；专有名词、产品名、技术术语保留英文，必要时在首次出现处用括号简短解释。不要解释、不要点评、不要复述指令，只输出译文。',
          },
          { role: 'user', content: text },
        ],
        temperature: 0.4,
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
    return annotateTerms(output);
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
