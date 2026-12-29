// The web forms accept a single X post/article link (including a bare host),
// a local result path, or a bare status ID. Share text can wrap a full link.
const SHARE_URL = /^(?:(https?):\/\/)?(?:(?:www|mobile)\.)?(?:x\.com|twitter\.com)(?::\d+)?(\/[^?#]*)(?:[?#].*)?$/i;
const STATUS_PATH = /^\/(i\/web|[a-z0-9_]{1,20})\/status\/(\d{1,20})(?:\/(?:photo|video)\/[1-9]\d*)?\/?$|^\/(?:i\/)?status\/(\d{1,20})(?:\/(?:photo|video)\/[1-9]\d*)?\/?$/i;
const ARTICLE_PATH = /^\/i\/article\/(\d{5,20})\/?$/i;
const BAD_URL_CHAR = /[\s\p{Cc}\\]/u;

function localPath(path) {
  const article = ARTICLE_PATH.exec(path);
  if (article) return `/i/article/${article[1]}`;
  const genericStatus = /^\/i\/status\/(\d{1,20})(?:\/(?:photo|video)\/[1-9]\d*)?\/?$/i.exec(path);
  if (genericStatus) return `/status/${genericStatus[1]}`;
  const status = STATUS_PATH.exec(path);
  if (!status) return '';
  const bare = status[3];
  const user = bare || /^i\/web$/i.test(status[1]) ? '' : status[1];
  const id = status[2] || bare;
  return `${user ? `/${user}` : ''}/status/${id}`;
}

export function xSharePath(url) {
  if (BAD_URL_CHAR.test(url)) return '';
  const match = SHARE_URL.exec(url);
  if (!match) return '';
  const scheme = match[1];
  const path = match[2];
  const port = /:(\d+)(?:\/|[?#]|$)/.exec(url)?.[1];
  if (scheme?.toLowerCase() === 'https' && port && port !== '443') return '';
  if (scheme?.toLowerCase() === 'http' && port && port !== '80' && port !== '443') return '';
  if (!scheme && port && port !== '443') return '';
  return localPath(path);
}

export function parseXLink(value) {
  const text = value.trim();
  if (/^\d{5,20}$/.test(text)) return `/status/${text}`;
  if (text.startsWith('/') && !BAD_URL_CHAR.test(text)) {
    const local = localPath(text.split(/[?#]/, 1)[0]);
    return local && (/^\/[^/]+\/status\//.test(local) || /^\/i\/(?:status|article)\//.test(local) || /^\/status\//.test(local)) ? local : '';
  }
  if (!BAD_URL_CHAR.test(text)) {
    const direct = xSharePath(text);
    if (direct) return direct;
  }
  // Preserve copy/paste from X's share sheet without searching inside another
  // host, URL path/query, address or arbitrary substring of a non-link token.
  for (const match of text.matchAll(/[^\s<>"'`“”‘’「」『』（）【】《》，。！？；：、]+/gu)) {
    const token = match[0].replace(/^[([{]+|[)\]}.!,;]+$/g, '');
    const path = xSharePath(token);
    if (path) return path;
  }
  return '';
}

export function bindXLinkForm(form, input, error, fitInput) {
  input.setAttribute('aria-describedby', error.id);
  input.addEventListener('input', () => {
    error.textContent = '';
    input.removeAttribute('aria-invalid');
    fitInput();
  });
  input.addEventListener('keydown', (event) => {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) {
      event.preventDefault();
      form.requestSubmit();
    }
  });
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    const path = parseXLink(input.value);
    if (path) {
      location.href = path;
      return;
    }
    input.setAttribute('aria-invalid', 'true');
    error.textContent = '请输入 x.com 或 twitter.com 的帖子/文章链接，或帖子编号。';
    input.focus();
  });
}

export function fitLinkInput(input, cap) {
  input.style.height = 'auto';
  const min = input.offsetHeight;
  const required = input.scrollHeight + min - input.clientHeight;
  const limit = Math.max(min, cap);
  input.style.height = `${Math.min(required, limit)}px`;
  input.style.overflowY = required > limit ? 'auto' : 'hidden';
}
