/* XPost Provider 管理页面（独立页面，所有请求同源 /admin/api/*）。 */
const API = {
  session: '/admin/api/session',
  login: '/admin/api/login',
  logout: '/admin/api/logout',
  providers: '/admin/api/providers',
  chainTest: '/admin/api/chain/test',
};

const SOURCE_LABELS = {
  file: '持久化文件',
  legacy_env: '兼容环境变量',
};

const CATEGORY_LABELS = {
  ok: '正常',
  auth: '认证失败',
  rate_limited: '上游限流',
  rate_limit: '请求过于频繁',
  timeout: '超时',
  canceled: '已取消',
  network: '网络不可达',
  http_error: '上游 HTTP 错误',
  invalid_response: '响应格式异常',
  request: '请求参数错误',
  validation: '配置校验失败',
  persistence: '存储异常',
  revision: '版本冲突',
  unavailable: '功能未接入',
  error: '失败',
};

const CODE_MESSAGES = {
  INVALID_CREDENTIALS: '口令不正确，请重试。',
  UNAUTHENTICATED: '登录已失效，请重新登录。',
  RATE_LIMITED: '尝试次数过多，请稍后重试。',
  CSRF_FAILED: '会话校验失败，请刷新页面后重试。',
  ORIGIN_FORBIDDEN: '请求来源校验失败，请通过同源页面操作。',
  NOT_FOUND: '管理功能未启用（未配置管理员口令）。',
  INVALID_REQUEST: '请求参数无效。',
  INVALID_JSON: '请求格式无效。',
  UNSUPPORTED_MEDIA_TYPE: '请求格式不被支持。',
  BODY_TOO_LARGE: '请求内容过大。',
  PRECONDITION_REQUIRED: '缺少版本信息，请重新加载页面。',
  PRECONDITION_MISMATCH: '版本信息不一致，请重新加载页面。',
  INVALID_IF_MATCH: '版本信息格式无效，请重新加载页面。',
  REVISION_CONFLICT: '配置已被其他会话修改，请重新加载最新配置。',
  INVALID_CONFIG: '配置校验失败，请检查字段。',
  SAVE_FAILED: '保存配置失败。',
  STORE_KEY_MISSING: '服务端未配置有效的 PROVIDER_CONFIG_KEY。',
  STORE_CORRUPT: 'Provider 存储损坏，或加密密钥不匹配。',
  STORE_INVALID: 'Provider 存储中的配置无效。',
  STORE_UNAVAILABLE: 'Provider 存储暂不可用。',
  PROVIDER_NOT_FOUND: 'Provider 不存在，可能已被删除或尚未保存。',
  PROVIDER_TEST_FAILED: 'Provider 测试失败。',
  MODELS_FETCH_FAILED: '拉取模型失败。',
  CHAIN_TESTER_UNAVAILABLE: '整链测试暂未接入（CHAIN_TESTER_UNAVAILABLE），待 fallback 引擎接线后可用。',
  CHAIN_TEST_TIMEOUT: '整链测试超时。',
  CHAIN_TEST_CANCELED: '整链测试已取消。',
  CHAIN_TEST_FAILED: '整链测试失败。',
  METHOD_NOT_ALLOWED: '请求方法不被支持。',
  TOKEN_FAILED: '会话令牌生成失败，请重试。',
  ID_GENERATION_FAILED: '服务端无法生成 ID，请重试。',
};

const state = {
  session: { authenticated: false, csrf: '', persistence: null, expiresAt: '' },
  disabled: false,
  loading: false,
  providers: [],
  groups: [],
  revision: null,
  etag: '',
  source: '',
  savedSignature: '',
  selected: { type: 'none', id: '' },
  collapsedGroups: new Set(),
  pendingKeys: new Map(),
  clearKeys: new Set(),
  saving: false,
  conflict: false,
  saveError: null,
  workspaceError: null,
  providerTestResult: null,
  providerTestText: 'Hello',
  chainTestResult: null,
  chainTestText: 'Hello',
  providerBusyId: '',
  providerTestToken: 0,
  chainBusy: false,
  savedProviderSignatures: new Map(),
  modelFetch: { providerId: '', status: 'idle', models: [], query: '', error: null, latencyMs: 0 },
  modelFetchToken: 0,
};

const refs = {
  boot: document.getElementById('boot-screen'),
  loginView: document.getElementById('login-view'),
  loginForm: document.getElementById('login-form'),
  loginInput: null,
  loginError: document.getElementById('login-error'),
  loginNotice: document.getElementById('login-notice'),
  loginSubmit: document.getElementById('login-submit'),
  workspaceView: document.getElementById('workspace-view'),
  ui: null,
};
refs.loginInput = refs.loginForm ? refs.loginForm.querySelector('input') : null;

function appendChildren(node, children) {
  for (const child of children.flat(Infinity)) {
    if (child == null || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
}

function h(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(props || {})) {
    if (value == null || value === false) continue;
    if (key === 'class') {
      node.className = value;
    } else if (key === 'text') {
      node.textContent = value;
    } else if (key === 'attrs') {
      for (const [name, attrValue] of Object.entries(value || {})) {
        if (attrValue == null || attrValue === false) continue;
        if (attrValue === true) node.setAttribute(name, '');
        else node.setAttribute(name, String(attrValue));
      }
    } else if (key.startsWith('on') && typeof value === 'function') {
      node.addEventListener(key.slice(2).toLowerCase(), value);
    } else if (key in node && !key.startsWith('aria')) {
      try {
        node[key] = value;
      } catch {
        node.setAttribute(key, String(value));
      }
    } else {
      node.setAttribute(key, value === true ? '' : String(value));
    }
  }
  appendChildren(node, children);
  return node;
}

function sourceLabel(value) {
  return SOURCE_LABELS[value] || (value ? String(value) : '未知来源');
}

function categoryLabel(value) {
  return CATEGORY_LABELS[value] || (value ? String(value) : '未知状态');
}

function safeShort(value, limit = 80) {
  if (value == null) return '';
  return String(value).slice(0, limit);
}

function formatTime(value) {
  if (!value) return '';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  return date.toLocaleString('zh-CN', { hour12: false });
}

function uniqueName(base, names) {
  const clean = String(base || '').trim() || '未命名';
  const taken = new Set(names.map((name) => String(name || '').trim().toLowerCase()));
  if (!taken.has(clean.toLowerCase())) return clean;
  let index = 2;
  while (taken.has(`${clean} ${index}`.toLowerCase())) index += 1;
  return `${clean} ${index}`;
}

function generateId(prefix) {
  const bytes = new Uint8Array(8);
  crypto.getRandomValues(bytes);
  const suffix = Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
  return `${prefix}-${suffix}`;
}

function providerById(id) {
  return state.providers.find((item) => item.id === id) || null;
}

function groupById(id) {
  return state.groups.find((item) => item.id === id) || null;
}

function normalizeProviderView(raw) {
  const timeout = Number(raw?.timeout_ms);
  const attempts = Number(raw?.max_attempts);
  const temperature = Number(raw?.temperature);
  return {
    id: String(raw?.id || ''),
    name: String(raw?.name || ''),
    enabled: Boolean(raw?.enabled),
    base_url: String(raw?.base_url || ''),
    model: String(raw?.model || ''),
    hasApiKey: Boolean(raw?.hasApiKey),
    timeout_ms: Number.isFinite(timeout) ? timeout : 15000,
    max_attempts: Number.isFinite(attempts) ? attempts : 2,
    temperature: Number.isFinite(temperature) ? temperature : 0.2,
    created_at: raw?.created_at ? String(raw.created_at) : '',
    updated_at: raw?.updated_at ? String(raw.updated_at) : '',
  };
}

function normalizeGroup(raw) {
  return {
    id: String(raw?.id || ''),
    name: String(raw?.name || ''),
    enabled: Boolean(raw?.enabled),
    provider_ids: Array.isArray(raw?.provider_ids) ? raw.provider_ids.map((id) => String(id)) : [],
  };
}

function draftSignature() {
  return JSON.stringify({
    providers: state.providers.map((item) => ({
      id: item.id,
      name: item.name,
      enabled: Boolean(item.enabled),
      base_url: item.base_url,
      model: item.model,
      timeout_ms: Number(item.timeout_ms),
      max_attempts: Number(item.max_attempts),
      temperature: Number(item.temperature),
    })),
    groups: state.groups.map((item) => ({
      id: item.id,
      name: item.name,
      enabled: Boolean(item.enabled),
      provider_ids: [...item.provider_ids],
    })),
  });
}

function hasKeyMutations() {
  for (const [id, value] of state.pendingKeys.entries()) {
    if (value && providerById(id)) return true;
  }
  for (const id of state.clearKeys) {
    if (providerById(id)) return true;
  }
  return false;
}

function isDirty() {
  return draftSignature() !== state.savedSignature || hasKeyMutations();
}

function providerSignature(provider) {
  return JSON.stringify({
    id: provider.id,
    name: provider.name,
    enabled: Boolean(provider.enabled),
    base_url: provider.base_url,
    model: provider.model,
    timeout_ms: Number(provider.timeout_ms),
    max_attempts: Number(provider.max_attempts),
    temperature: Number(provider.temperature),
  });
}

function providerHasUnsavedChanges(provider) {
  if (!provider) return false;
  const saved = state.savedProviderSignatures.get(provider.id);
  if (saved === undefined || saved !== providerSignature(provider)) return true;
  const pendingKey = state.pendingKeys.get(provider.id) || '';
  if (pendingKey !== '') return true;
  return state.clearKeys.has(provider.id);
}

function emptyModelFetch() {
  return { providerId: '', status: 'idle', models: [], query: '', error: null, latencyMs: 0 };
}

function modelFetchFor(providerId) {
  if (state.modelFetch.providerId === providerId) return state.modelFetch;
  return { ...emptyModelFetch(), providerId };
}

function invalidateModelFetch() {
  state.modelFetchToken += 1;
  state.modelFetch = emptyModelFetch();
}

function modelFetchError(res, info) {
  if (res.networkError || res.status === 0) {
    return { message: '网络请求失败，请检查连接后重试。', code: info.code || '', category: 'network' };
  }
  const wait = Number.parseInt(res.retryAfter || '', 10);
  if (res.status === 429) {
    const message = wait > 0 ? `请求过于频繁，请在 ${wait} 秒后重试。` : '请求过于频繁，请稍后重试。';
    return {
      message,
      code: info.code || 'RATE_LIMITED',
      category: info.category || 'rate_limit',
      retryAfter: wait > 0 ? wait : 0,
    };
  }
  const problems = Array.isArray(info.problems)
    ? info.problems.filter((item) => typeof item === 'string' && item.trim() !== '')
    : [];
  if (problems.length) {
    return {
      message: `拉取模型失败：${problems.join('；')}`,
      code: info.code,
      category: info.category,
      problems,
    };
  }
  if (info.code === 'INVALID_CONFIG' || info.code === 'INVALID_REQUEST') {
    return {
      message: `拉取模型失败：${info.message || '请求参数无效'}（${info.code}）`,
      code: info.code,
      category: info.category,
    };
  }
  if (info.code === 'MODELS_FETCH_FAILED') {
    const category = info.category || 'error';
    return {
      message: `拉取模型失败：${categoryLabel(category)}（${info.code}）`,
      code: info.code,
      category,
    };
  }
  const codeSuffix = info.code ? `（${info.code}）` : '';
  return {
    message: `${info.message || '拉取模型失败。'}${codeSuffix}`,
    code: info.code,
    category: info.category,
  };
}

function draftAPIKeyForProvider(providerId) {
  const pending = state.pendingKeys.get(providerId);
  if (typeof pending === 'string' && pending !== '') return pending;
  if (state.clearKeys.has(providerId)) return '';
  return undefined;
}

function providerDraftBody(provider, extra = {}) {
  const body = {
    base_url: provider.base_url,
    timeout_ms: Number(provider.timeout_ms),
    ...extra,
  };
  const apiKey = draftAPIKeyForProvider(provider.id);
  if (apiKey !== undefined) body.api_key = apiKey;
  return body;
}

function refreshModelField(providerId) {
  const provider = providerById(providerId);
  if (!provider) return;
  const current = refs.ui?.modelField;
  if (!current || !current.isConnected) return;
  if (state.selected.type !== 'provider' || state.selected.id !== providerId) return;
  const replacement = renderModelField(provider);
  current.replaceWith(replacement);
  refs.ui.modelField = replacement;
}

function invalidateModelFetchForEdit(providerId) {
  invalidateModelFetch();
  refreshModelField(providerId);
}

function draftEffectiveChain() {
  const byId = new Map(state.providers.map((item) => [item.id, item]));
  const seen = new Set();
  const steps = [];
  for (const group of state.groups) {
    if (!group.enabled) continue;
    for (const id of group.provider_ids) {
      const provider = byId.get(id);
      if (!provider || !provider.enabled || seen.has(id)) continue;
      seen.add(id);
      steps.push({
        groupId: group.id,
        groupName: group.name,
        providerId: provider.id,
        providerName: provider.name,
        model: provider.model,
      });
    }
  }
  return steps;
}

function successMessageForResponse(res, fallback) {
  if (res.networkError) return '网络请求失败，请检查连接后重试。';
  const error = res.data && typeof res.data === 'object' ? res.data.error : null;
  const code = error && typeof error.code === 'string' ? error.code : '';
  const category = error && typeof error.category === 'string' ? error.category : '';
  const problems = error && Array.isArray(error.problems)
    ? error.problems.filter((item) => typeof item === 'string').map((item) => item.slice(0, 300))
    : [];
  let message = CODE_MESSAGES[code] || `${fallback}（HTTP ${res.status || '?'}）`;
  if (res.status === 429) {
    const wait = Number.parseInt(res.retryAfter || '', 10);
    message = wait > 0 ? `尝试次数过多，请在 ${wait} 秒后重试。` : '尝试次数过多，请稍后重试。';
  }
  return { code, category, problems, message, operationId: res.operationId || '' };
}

async function requestJSON(path, options = {}) {
  const method = options.method || 'GET';
  const headers = { Accept: 'application/json', ...(options.headers || {}) };
  if (options.body !== undefined) headers['Content-Type'] = 'application/json';
  if (method !== 'GET' && state.session.csrf) headers['X-CSRF-Token'] = state.session.csrf;
  const init = { method, credentials: 'same-origin', cache: 'no-store', headers };
  if (options.body !== undefined) init.body = JSON.stringify(options.body);
  try {
    const response = await fetch(path, init);
    const text = await response.text();
    let data = null;
    if (text) {
      try {
        data = JSON.parse(text);
      } catch {
        data = null;
      }
    }
    return {
      ok: response.ok,
      status: response.status,
      data,
      etag: response.headers.get('etag') || '',
      retryAfter: response.headers.get('retry-after') || '',
      operationId: response.headers.get('x-admin-operation-id') || '',
      networkError: false,
    };
  } catch {
    return { ok: false, status: 0, data: null, etag: '', retryAfter: '', operationId: '', networkError: true };
  }
}

function errorInfo(res, fallback) {
  return successMessageForResponse(res, fallback);
}

function setLoginNotice(text) {
  if (!refs.loginNotice) return;
  refs.loginNotice.textContent = text || '';
  refs.loginNotice.hidden = !text;
}

function setLoginError(text) {
  if (!refs.loginError) return;
  refs.loginError.textContent = text || '';
  refs.loginError.hidden = !text;
}

function showBoot() {
  if (refs.boot) refs.boot.hidden = false;
  if (refs.loginView) refs.loginView.hidden = true;
  if (refs.workspaceView) refs.workspaceView.hidden = true;
}

function showLoginView({ notice = '', error = '' } = {}) {
  if (refs.boot) refs.boot.hidden = true;
  if (refs.workspaceView) refs.workspaceView.hidden = true;
  if (refs.loginView) refs.loginView.hidden = false;
  setLoginNotice(notice);
  setLoginError(error);
}

function clearWorkspaceShell() {
  if (refs.workspaceView) {
    refs.workspaceView.hidden = true;
    refs.workspaceView.replaceChildren();
  }
  refs.ui = null;
}

function persistenceNotice(persistence) {
  if (!persistence || persistence.ready !== false) return '';
  const code = typeof persistence.code === 'string' ? persistence.code : '';
  const message = CODE_MESSAGES[code] || CODE_MESSAGES.STORE_UNAVAILABLE;
  return `Provider 存储未就绪：${message}${code ? `（${code}）` : ''}`;
}

function applySession(data) {
  const persistence = data && typeof data.persistence === 'object' && data.persistence ? data.persistence : null;
  state.session = {
    authenticated: Boolean(data?.authenticated),
    csrf: typeof data?.csrf === 'string' ? data.csrf : '',
    persistence,
    expiresAt: typeof data?.expiresAt === 'string' ? data.expiresAt : '',
  };
}

async function startSession({ notice = '', error = '' } = {}) {
  showBoot();
  const res = await requestJSON(API.session);
  if (res.status === 404) {
    state.disabled = true;
    applySession(null);
    showLoginView({
      notice: notice || CODE_MESSAGES.NOT_FOUND,
      error,
    });
    return;
  }
  if (!res.ok) {
    applySession(null);
    showLoginView({ notice, error: error || errorInfo(res, '无法加载会话').message });
    return;
  }
  state.disabled = false;
  applySession(res.data);
  if (state.session.authenticated) {
    await enterWorkspace();
    return;
  }
  const storageWarning = persistenceNotice(state.session.persistence);
  showLoginView({
    notice: notice || storageWarning,
    error,
  });
}

async function handleLoginSubmit(event) {
  event.preventDefault();
  if (!refs.loginInput || refs.loginSubmit.disabled) return;
  const value = refs.loginInput.value;
  if (!value.trim()) {
    setLoginError('请输入管理员口令。');
    return;
  }
  setLoginError('');
  refs.loginSubmit.disabled = true;
  refs.loginSubmit.textContent = '登录中…';
  try {
    const body = {};
    body['password'] = value;
    const res = await requestJSON(API.login, { method: 'POST', body });
    if (!res.ok) {
      const info = errorInfo(res, '登录失败');
      if (res.status === 404) {
        state.disabled = true;
        setLoginNotice(CODE_MESSAGES.NOT_FOUND);
      }
      setLoginError(info.message);
      return;
    }
    refs.loginInput.value = '';
    state.disabled = false;
    applySession(res.data);
    await enterWorkspace();
  } finally {
    refs.loginSubmit.disabled = false;
    refs.loginSubmit.textContent = '登录';
  }
}

function resetAuthenticatedState() {
  state.session = { authenticated: false, csrf: '', persistence: null, expiresAt: '' };
  state.loading = false;
  state.providers = [];
  state.groups = [];
  state.revision = null;
  state.etag = '';
  state.source = '';
  state.savedSignature = '';
  state.selected = { type: 'none', id: '' };
  state.collapsedGroups.clear();
  state.pendingKeys.clear();
  state.clearKeys.clear();
  state.saving = false;
  state.conflict = false;
  state.saveError = null;
  state.workspaceError = null;
  state.providerTestText = 'Hello';
  state.chainTestResult = null;
  state.chainTestText = 'Hello';
  state.chainBusy = false;
  state.savedProviderSignatures = new Map();
  invalidateProviderTest();
  invalidateModelFetch();
  clearWorkspaceShell();
}

async function handleUnauthenticated() {
  resetAuthenticatedState();
  await startSession({ error: '登录已失效，请重新登录。' });
}

function replaceWithError(container, info, title) {
  container.className = 'alert alert-error';
  container.replaceChildren();
  const codeSuffix = info.code ? `（${safeShort(info.code)}）` : '';
  container.append(h('div', { text: `${title}：${info.message}${codeSuffix}` }));
  if (info.problems && info.problems.length) {
    container.append(h('ul', {}, info.problems.map((problem) => h('li', { text: problem }))));
  }
  container.hidden = false;
}

function buildWorkspaceShell() {
  if (refs.ui) return;
  clearWorkspaceShell();
  refs.workspaceView.hidden = false;

  const revisionLabel = h('span', { class: 'badge', attrs: { 'data-testid': 'revision-label' }, text: 'rev -' });
  const sourceLabelEl = h('span', { class: 'badge badge-dim', attrs: { 'data-testid': 'source-label' }, text: 'source -' });
  const persistenceLabel = h('span', { class: 'badge badge-dim', attrs: { 'data-testid': 'persistence-label' }, text: '存储状态未知' });
  const reloadBtn = h('button', {
    class: 'btn btn-ghost', type: 'button', attrs: { 'data-testid': 'reload-btn' },
    onclick: () => loadProviders(),
  }, '重新加载');
  const logoutBtn = h('button', {
    class: 'btn btn-ghost', type: 'button', attrs: { 'data-testid': 'logout-btn' },
    onclick: () => handleLogout(),
  }, '退出登录');

  const header = h('header', { class: 'admin-header' },
    h('div', { class: 'header-brand' },
      h('div', { class: 'brand-mark' }, 'XPOST ', h('span', {}, 'ADMIN')),
      h('div', { class: 'header-title' },
        h('h1', { text: 'Provider 配置管理' }),
        h('p', { class: 'header-sub', text: '独立管理页面 · 密钥只写不读' }),
      ),
    ),
    h('div', { class: 'header-meta' }, revisionLabel, sourceLabelEl, persistenceLabel),
    h('div', { class: 'header-actions' }, reloadBtn, logoutBtn),
  );

  const bannerArea = h('div', { class: 'banner-slot', id: 'banner-area', hidden: true });

  const sidebarTree = h('div', { class: 'sidebar-tree', attrs: { 'data-testid': 'sidebar-tree' } });
  const effectiveChainBox = h('div', { class: 'card effective-chain', attrs: { 'data-testid': 'effective-chain' } });
  const addProviderBtn = h('button', {
    class: 'btn btn-primary', type: 'button', attrs: { 'data-testid': 'add-provider-btn' },
    onclick: () => addProvider(),
  }, '＋ 新增 Provider');
  const addGroupBtn = h('button', {
    class: 'btn', type: 'button', attrs: { 'data-testid': 'add-group-btn' },
    onclick: () => addGroup(),
  }, '＋ 新增分组');
  const sidebar = h('aside', { class: 'sidebar', attrs: { 'data-testid': 'sidebar', 'aria-label': 'Provider 与分组列表' } },
    h('div', { class: 'sidebar-actions' }, addProviderBtn, addGroupBtn),
    sidebarTree,
    effectiveChainBox,
  );

  const editorContent = h('div', { attrs: { 'data-testid': 'editor-content' } });

  const chainInput = h('textarea', {
    id: 'chain-test-text', class: 'input', maxlength: '500', placeholder: '输入要测试翻译的短文本',
    attrs: { 'data-testid': 'chain-test-text', 'aria-label': '整链测试文本' },
  });
  chainInput.value = state.chainTestText;
  chainInput.addEventListener('input', () => { state.chainTestText = chainInput.value; });
  const chainBtn = h('button', {
    class: 'btn', type: 'button', attrs: { 'data-testid': 'chain-test-btn' },
    onclick: () => runChainTest(),
  }, '测试整链');
  const chainResult = h('div', {
    class: 'test-result', hidden: true,
    attrs: { 'data-testid': 'chain-test-result', role: 'status', 'aria-live': 'polite' },
  });
  const chainCard = h('section', { class: 'card', attrs: { 'aria-label': '整链测试' } },
    h('div', { class: 'card-head' },
      h('div', {},
        h('h2', { text: '整链测试' }),
        h('p', { text: '按当前已保存的分组顺序执行一次翻译回退链测试。' }),
      ),
    ),
    h('p', { class: 'section-note', text: '整链测试使用已保存配置；若服务端尚未接入 ChainTester，会显示未接入提示。' }),
    h('div', { class: 'test-form-row' },
      h('div', { class: 'field' },
        h('label', { class: 'field-label', attrs: { for: 'chain-test-text' }, text: '测试文本' }),
        chainInput,
      ),
      chainBtn,
    ),
    chainResult,
  );

  const editorPanel = h('section', { class: 'editor-panel', attrs: { 'data-testid': 'editor-panel', 'aria-label': '编辑与测试' } },
    editorContent,
    chainCard,
  );

  const workspace = h('div', { class: 'admin-workspace' }, sidebar, editorPanel);

  const saveStatus = h('span', { class: 'save-status', attrs: { 'data-testid': 'save-status', role: 'status', 'aria-live': 'polite' }, text: '已保存' });
  const discardBtn = h('button', {
    class: 'btn btn-ghost', type: 'button', attrs: { 'data-testid': 'discard-btn' },
    onclick: () => discardChanges(),
  }, '放弃更改');
  const saveBtn = h('button', {
    class: 'btn btn-primary', type: 'button', attrs: { 'data-testid': 'save-btn' },
    onclick: () => saveConfig(),
  }, '保存更改');
  const saveDock = h('div', { class: 'save-dock', attrs: { 'data-testid': 'save-dock' } },
    h('div', { class: 'save-dock-inner' },
      saveStatus,
      h('div', { class: 'save-actions' }, discardBtn, saveBtn),
    ),
  );

  refs.workspaceView.replaceChildren(header, bannerArea, workspace, saveDock);
  refs.ui = {
    workspaceView: refs.workspaceView,
    bannerArea,
    sidebarTree,
    effectiveChainBox,
    editorContent,
    revisionLabel,
    sourceLabelEl,
    persistenceLabel,
    reloadBtn,
    logoutBtn,
    saveStatus,
    saveBtn,
    discardBtn,
    saveDock,
    chainInput,
    chainBtn,
    chainResult,
  };
}

function renderHeaderMeta() {
  if (!refs.ui) return;
  refs.ui.revisionLabel.textContent = state.revision == null ? 'rev -' : `rev ${state.revision}`;
  refs.ui.sourceLabelEl.textContent = state.source ? sourceLabel(state.source) : 'source -';
  const persistence = state.session.persistence;
  if (persistence && persistence.ready === false) {
    refs.ui.persistenceLabel.textContent = `存储异常${persistence.code ? ` · ${persistence.code}` : ''}`;
    refs.ui.persistenceLabel.className = 'badge badge-danger';
  } else {
    refs.ui.persistenceLabel.textContent = '存储就绪';
    refs.ui.persistenceLabel.className = 'badge badge-success';
  }
}

function renderBanners() {
  if (!refs.ui) return;
  const area = refs.ui.bannerArea;
  area.replaceChildren();
  const items = [];
  if (state.conflict) {
    items.push(h('div', { class: 'alert alert-error', attrs: { role: 'alert', 'data-testid': 'conflict-banner' } },
      h('span', { text: CODE_MESSAGES.REVISION_CONFLICT }),
      h('div', { class: 'banner-actions' },
        h('button', {
          class: 'btn btn-primary btn-small', type: 'button',
          attrs: { 'data-testid': 'reload-conflict-btn' },
          onclick: () => loadProviders(),
        }, '重新加载'),
      ),
    ));
  }
  const storageWarning = persistenceNotice(state.session.persistence);
  if (storageWarning) {
    items.push(h('div', { class: 'alert alert-warn', attrs: { role: 'status' } }, storageWarning));
  }
  if (state.workspaceError) {
    const box = h('div', { attrs: { 'data-testid': 'workspace-error' } });
    replaceWithError(box, state.workspaceError, '加载配置失败');
    items.push(box);
  }
  if (state.saveError && !state.conflict) {
    const box = h('div', { attrs: { 'data-testid': 'save-error' } });
    replaceWithError(box, state.saveError, '保存失败');
    items.push(box);
  }
  if (items.length) area.append(...items);
  area.hidden = items.length === 0;
}

function renderEffectiveChain() {
  if (!refs.ui) return;
  const box = refs.ui.effectiveChainBox;
  box.replaceChildren(h('h2', { text: '当前生效顺序（草稿）' }));
  const steps = draftEffectiveChain();
  if (!steps.length) {
    box.append(h('p', { class: 'muted', text: '暂无启用的 Provider 或分组。' }));
    return;
  }
  const list = h('ol', { attrs: { 'data-testid': 'effective-chain-list' } });
  steps.forEach((step, index) => {
    list.append(h('li', {},
      h('span', { class: 'chain-index', text: `${index + 1}.` }),
      h('span', { class: 'chain-provider', text: step.providerName || step.providerId }),
      step.model ? h('span', { class: 'badge badge-dim', text: step.model }) : null,
      h('span', { class: 'chain-group', text: `· ${step.groupName || step.groupId}` }),
    ));
  });
  box.append(list);
}

function providerRow(provider, options = {}) {
  const selected = state.selected.type === 'provider' && state.selected.id === provider.id;
  const missing = Boolean(options.missing);
  const main = h('button', {
    class: 'provider-row-main', type: 'button',
    attrs: { 'data-action': 'select-provider', 'data-provider-id': provider.id },
    onclick: () => selectItem('provider', provider.id),
  },
    h('span', { class: `provider-dot${provider.enabled ? '' : ' off'}` }),
    h('span', { class: 'provider-text' },
      h('span', { class: 'provider-name-line' },
        h('span', { class: 'provider-name', text: provider.name || '未命名 Provider' }),
        !missing && provider.hasApiKey ? h('span', { class: 'badge badge-success', text: '密钥已配置' }) : null,
      ),
      h('span', {
        class: 'provider-sub',
        text: missing ? '引用的 Provider 已不存在' : `${provider.model || '未设置模型'} · ${provider.hasApiKey ? '已配置密钥' : '未配置密钥'}`,
      }),
    ),
  );
  const toggle = missing ? null : h('button', {
    class: 'row-enable', type: 'button',
    attrs: {
      'aria-label': `${provider.enabled ? '停用' : '启用'} ${provider.name}`,
      'aria-pressed': provider.enabled ? 'true' : 'false',
      'data-action': 'toggle-provider',
      'data-provider-id': provider.id,
    },
    onclick: (event) => {
      event.stopPropagation();
      toggleProviderEnabled(provider.id);
    },
  }, provider.enabled ? '✓' : '○');
  return h('div', {
    class: `provider-row${selected ? ' selected' : ''}`,
    attrs: { 'data-provider-id': provider.id, 'data-missing': missing ? 'true' : 'false' },
  }, main, toggle);
}

function renderSidebar() {
  if (!refs.ui) return;
  const tree = refs.ui.sidebarTree;
  tree.replaceChildren();
  if (state.loading && !state.providers.length && !state.groups.length) {
    tree.append(h('div', { class: 'card muted', text: '正在加载 Provider 配置…' }));
    renderEffectiveChain();
    return;
  }
  const byId = new Map(state.providers.map((item) => [item.id, item]));
  const referenced = new Set();

  state.groups.forEach((group, groupIndex) => {
    for (const id of group.provider_ids) referenced.add(id);
    const collapsed = state.collapsedGroups.has(group.id);
    const selectedGroup = state.selected.type === 'group' && state.selected.id === group.id;
    const header = h('div', { class: 'group-header' },
      h('button', {
        class: 'group-toggle', type: 'button',
        attrs: {
          'aria-expanded': collapsed ? 'false' : 'true',
          'aria-label': `${collapsed ? '展开' : '折叠'}分组 ${group.name}`,
          'data-action': 'toggle-group',
          'data-group-id': group.id,
          'data-testid': `group-toggle-${group.id}`,
        },
        onclick: () => toggleGroupCollapsed(group.id),
      }, collapsed ? '▸' : '▾'),
      h('button', {
        class: 'group-select', type: 'button',
        attrs: {
          'data-action': 'select-group',
          'data-group-id': group.id,
          'aria-label': `编辑分组 ${group.name}`,
        },
        onclick: () => selectItem('group', group.id),
      },
        h('span', { class: 'group-name-text', text: group.name || '未命名分组' }),
        h('span', { class: 'group-meta-text', text: `${group.enabled ? '已启用' : '已停用'} · ${group.provider_ids.length} 个 Provider` }),
      ),
      h('div', { class: 'group-order' },
        h('button', {
          class: 'icon-btn', type: 'button', disabled: groupIndex === 0,
          attrs: {
            'aria-label': `上移分组 ${group.name}`,
            'data-action': 'group-up',
            'data-group-id': group.id,
            'data-testid': `group-up-${group.id}`,
          },
          onclick: () => moveGroup(group.id, -1),
        }, '↑'),
        h('button', {
          class: 'icon-btn', type: 'button', disabled: groupIndex === state.groups.length - 1,
          attrs: {
            'aria-label': `下移分组 ${group.name}`,
            'data-action': 'group-down',
            'data-group-id': group.id,
            'data-testid': `group-down-${group.id}`,
          },
          onclick: () => moveGroup(group.id, 1),
        }, '↓'),
      ),
    );
    const body = h('div', { class: 'group-body', hidden: collapsed });
    if (!group.provider_ids.length) {
      body.append(h('div', { class: 'group-empty', text: '暂无 Provider，点击分组后在右侧添加。' }));
    } else {
      for (const providerId of group.provider_ids) {
        const provider = byId.get(providerId);
        body.append(providerRow(provider || {
          id: providerId, name: `未知 Provider (${providerId})`, enabled: false,
          model: '', hasApiKey: false,
        }, { missing: !provider }));
      }
    }
    tree.append(h('section', {
      class: `group-block${selectedGroup ? ' selected' : ''}`,
      attrs: { 'data-group-id': group.id },
    }, header, body));
  });

  const ungrouped = state.providers.filter((item) => !referenced.has(item.id));
  if (ungrouped.length) {
    const header = h('div', { class: 'group-header' },
      h('div', { class: 'group-header-main' },
        h('span', { class: 'group-name-text', text: '未分组 Provider' }),
        h('span', { class: 'badge badge-dim', text: String(ungrouped.length) }),
      ),
    );
    const body = h('div', { class: 'group-body' }, ungrouped.map((item) => providerRow(item)));
    tree.append(h('section', { class: 'group-block ungrouped-block' }, header, body));
  }

  if (!state.groups.length && !ungrouped.length) {
    tree.append(h('div', { class: 'card muted', text: '还没有 Provider 或分组，点击上方按钮新增。' }));
  }
  renderEffectiveChain();
}

function invalidateProviderTest() {
  state.providerTestToken += 1;
  state.providerBusyId = '';
  state.providerTestResult = null;
}

function connectionFeedbackState(providerId) {
  const result = state.providerTestResult;
  if (!result || result.providerId !== providerId) {
    return { tone: 'idle', text: '连接状态：未测试（测试使用当前表单填写的配置）' };
  }
  if (result.busy) {
    return { tone: 'warn', text: '连接状态：正在测试当前表单配置的 Provider…' };
  }
  if (result.error) {
    return { tone: 'fail', text: `连接请求失败：${result.error.message}` };
  }
  const data = result.data || {};
  const latency = Number(data.latencyMs) || 0;
  if (data.ok) {
    return { tone: 'ok', text: `连接正常 · ${data.model || '未知模型'} · ${latency} ms` };
  }
  return {
    tone: 'fail',
    text: `连接失败 · ${categoryLabel(data.category)} · ${data.code || 'PROVIDER_TEST_FAILED'} · ${latency} ms`,
  };
}

function updateConnectionFeedback(providerId) {
  const node = refs.ui?.connectionFeedback;
  if (!node) return;
  if (refs.ui.connectionFeedbackProviderId !== providerId) return;
  const stateInfo = connectionFeedbackState(providerId);
  node.className = `connection-feedback ${stateInfo.tone}`;
  node.textContent = stateInfo.text;
  node.dataset.state = stateInfo.tone;
}

function resetProviderTestForEdit(providerId) {
  invalidateProviderTest();
  const btn = refs.ui?.providerTestButton;
  if (btn) {
    btn.disabled = false;
    btn.textContent = '测试此 Provider';
  }
  const resultEl = refs.ui?.providerTestResult;
  if (resultEl) {
    resultEl.className = 'test-result';
    resultEl.replaceChildren();
    resultEl.hidden = true;
  }
  updateConnectionFeedback(providerId);
}

function selectItem(type, id) {
  if (state.selected.type === type && state.selected.id === id) return;
  state.selected = { type, id };
  invalidateProviderTest();
  invalidateModelFetch();
  renderSidebar();
  renderEditor();
}

function ensureSelection() {
  const providerExists = state.selected.type === 'provider' && Boolean(providerById(state.selected.id));
  const groupExists = state.selected.type === 'group' && Boolean(groupById(state.selected.id));
  if (providerExists || groupExists) return;
  if (state.providers.length) {
    state.selected = { type: 'provider', id: state.providers[0].id };
  } else if (state.groups.length) {
    state.selected = { type: 'group', id: state.groups[0].id };
  } else {
    state.selected = { type: 'none', id: '' };
  }
}

function field(labelText, control, hintText, wide = false) {
  return h('div', { class: `field${wide ? ' field-wide' : ''}` },
    h('label', { class: 'field-label', attrs: { for: control.id || null }, text: labelText }),
    control,
    hintText ? h('p', { class: 'hint', text: hintText }) : null,
  );
}

function renderKeyBox(provider) {
  const badge = h('span', { class: 'badge', attrs: { 'data-testid': 'key-status' } });
  const keyInput = h('input', {
    type: 'password',
    class: 'key-input',
    id: 'provider-api-key',
    placeholder: provider.hasApiKey ? '已配置，留空保持不变' : '可留空；写入后不可查看',
    autocomplete: 'new-password',
    attrs: { 'data-testid': 'provider-api-key', 'aria-label': 'API Key' },
  });
  const pending = state.pendingKeys.get(provider.id) || '';
  if (pending) keyInput.value = pending;
  let clearBtn = null;

  const updateKeyStatus = () => {
    const pendingValue = state.pendingKeys.get(provider.id) || '';
    if (pendingValue) {
      badge.textContent = '将写入新密钥（掩码）';
      badge.className = 'badge badge-warn';
    } else if (state.clearKeys.has(provider.id)) {
      badge.textContent = '保存后清除已保存密钥';
      badge.className = 'badge badge-warn';
    } else if (provider.hasApiKey) {
      badge.textContent = '已配置（只写不读）';
      badge.className = 'badge badge-success';
    } else {
      badge.textContent = '未配置';
      badge.className = 'badge badge-dim';
    }
    if (clearBtn) clearBtn.textContent = state.clearKeys.has(provider.id) ? '撤销清除' : '清除已保存密钥';
  };

  if (provider.hasApiKey) {
    clearBtn = h('button', {
      class: 'btn btn-small btn-danger', type: 'button',
      attrs: { 'data-testid': 'clear-key-btn' },
      onclick: () => {
        if (state.clearKeys.has(provider.id)) {
          state.clearKeys.delete(provider.id);
        } else {
          state.clearKeys.add(provider.id);
          state.pendingKeys.delete(provider.id);
          keyInput.value = '';
        }
        updateKeyStatus();
        resetProviderTestForEdit(provider.id);
        invalidateModelFetchForEdit(provider.id);
        refreshDirtyUI();
      },
    });
  }
  keyInput.addEventListener('input', () => {
    const value = keyInput.value;
    if (value === '') {
      state.pendingKeys.delete(provider.id);
    } else {
      state.pendingKeys.set(provider.id, value);
      state.clearKeys.delete(provider.id);
    }
    updateKeyStatus();
    resetProviderTestForEdit(provider.id);
    invalidateModelFetchForEdit(provider.id);
    refreshDirtyUI();
  });
  updateKeyStatus();

  return h('div', { class: 'key-box', attrs: { 'data-testid': 'key-box' } },
    h('div', { class: 'key-box-head' },
      h('h3', { text: 'API Key（只写不读）' }),
      h('div', { class: 'key-status-line' }, badge, clearBtn),
    ),
    h('label', { class: 'field-label', attrs: { for: 'provider-api-key' }, text: '写入新密钥（留空保持不变）' }),
    keyInput,
    h('p', { class: 'hint', text: '已保存密钥不会返回页面或写入 DOM；留空表示保留，输入新值表示替换，清除需点击明确的清除按钮。' }),
  );
}

function renderProviderTestCard(provider) {
  const textInput = h('input', {
    type: 'text', id: 'provider-test-text', value: state.providerTestText,
    maxlength: '200', placeholder: '默认 Hello',
    attrs: { 'data-testid': 'provider-test-text', autocomplete: 'off' },
  });
  textInput.addEventListener('input', () => { state.providerTestText = textInput.value; });
  const busy = state.providerBusyId === provider.id;
  const button = h('button', {
    class: 'btn', type: 'button', disabled: busy,
    attrs: { 'data-testid': 'test-provider-btn' },
    onclick: () => runProviderTest(provider.id),
  }, busy ? '测试中…' : '测试此 Provider');
  const result = h('div', {
    class: 'test-result', hidden: true,
    attrs: { 'data-testid': 'provider-test-result', role: 'status', 'aria-live': 'polite' },
  });
  const card = h('section', {
    class: 'card editor-test-card',
    attrs: { 'data-testid': 'provider-test-card', 'aria-label': '单 Provider 测试' },
  },
    h('div', { class: 'card-head' },
      h('div', {},
        h('h2', { text: '测试' }),
        h('p', { text: '单 Provider 测试使用当前表单填写的 Base URL、API Key、模型与超时（未保存也可测试）；确认测试通过后再保存。连接字段变更后会清除旧结果。' }),
      ),
    ),
    h('div', { class: 'test-form-row' },
      h('div', { class: 'field' },
        h('label', { class: 'field-label', attrs: { for: 'provider-test-text' }, text: '测试文本' }),
        textInput,
      ),
      button,
    ),
    result,
  );
  renderProviderTestResult(result, provider.id);
  refs.ui.providerTestButton = button;
  refs.ui.providerTestInput = textInput;
  refs.ui.providerTestResult = result;
  return card;
}

function renderProviderTestResult(container, providerId) {
  updateConnectionFeedback(providerId);
  if (!container) return;
  container.className = 'test-result';
  container.replaceChildren();
  const result = state.providerTestResult;
  if (!result || result.providerId !== providerId) {
    container.hidden = true;
    return;
  }
  container.hidden = false;
  if (result.busy) {
    container.classList.add('warn');
    container.textContent = '正在测试当前表单配置的 Provider…';
    return;
  }
  if (result.error) {
    container.classList.add('fail');
    container.append(h('div', { text: `测试请求失败：${result.error.message}` }));
    if (result.error.operationId) container.append(h('div', { class: 'hint', text: `操作编号：${result.error.operationId}` }));
    if (result.error.problems && result.error.problems.length) {
      container.append(h('ul', {}, result.error.problems.map((problem) => h('li', { text: problem }))));
    }
    return;
  }
  const data = result.data || {};
  const latency = Number(data.latencyMs) || 0;
  if (data.ok) {
    container.classList.add('ok');
    container.textContent = `测试通过 · ${data.model || '未知模型'} · ${latency} ms`;
  } else {
    container.classList.add('fail');
    const code = data.code ? String(data.code) : 'PROVIDER_TEST_FAILED';
    container.textContent = `测试失败 · ${categoryLabel(data.category)} · ${code} · ${latency} ms`;
  }
}

function editorSection(title, description, ...children) {
  return h('section', { class: 'editor-section' },
    h('div', { class: 'section-head' },
      h('h3', { class: 'section-title', text: title }),
      description ? h('p', { class: 'section-desc', text: description }) : null,
    ),
    ...children,
  );
}

function refreshProviderControls() {
  const controls = refs.ui?.providerEditorControls;
  if (!controls) return;
  if (state.selected.type !== 'provider' || state.selected.id !== controls.providerId) return;
  const provider = providerById(controls.providerId);
  if (!provider) return;
  const dirty = providerHasUnsavedChanges(provider);
  controls.hint.textContent = dirty
    ? '当前有未保存更改：将使用表单填写的 Base URL / API Key / 超时拉取模型；确认测试通过后再保存。'
    : '可手动输入模型名，或拉取当前配置的模型列表后选择。';
  controls.hint.classList.toggle('hint-warn', dirty);
  controls.button.disabled = controls.loading;
  controls.button.title = dirty ? '使用当前表单填写的配置拉取模型（尚未保存）' : '';
  for (const entry of controls.optionButtons) {
    const selected = entry.model === provider.model;
    entry.option.setAttribute('aria-selected', selected ? 'true' : 'false');
    if (entry.mark) entry.mark.hidden = !selected;
  }
}

async function fetchProviderModels(providerId) {
  if (!refs.ui) return;
  const provider = providerById(providerId);
  if (!provider) return;
  if (state.modelFetch.providerId === providerId && state.modelFetch.status === 'loading') return;
  const requestCSRF = state.session.csrf;
  const requestBody = providerDraftBody(provider);
  state.modelFetchToken += 1;
  const token = state.modelFetchToken;
  state.modelFetch = { providerId, status: 'loading', models: [], query: '', error: null, latencyMs: 0 };
  renderEditor();
  const res = await requestJSON(`${API.providers}/${encodeURIComponent(providerId)}/models`, {
    method: 'POST',
    body: requestBody,
  });
  const isCurrent = token === state.modelFetchToken
    && state.selected.type === 'provider'
    && state.selected.id === providerId
    && state.modelFetch.providerId === providerId;
  if (res.status === 401) {
    if (state.session.authenticated && state.session.csrf === requestCSRF) {
      await handleUnauthenticated();
    }
    return;
  }
  if (!isCurrent) return;
  if (!res.ok) {
    const info = errorInfo(res, '拉取模型失败');
    state.modelFetch = {
      providerId,
      status: 'error',
      models: [],
      query: '',
      error: modelFetchError(res, info),
      latencyMs: 0,
    };
  } else {
    const payload = res.data && typeof res.data === 'object' ? res.data : {};
    const models = Array.isArray(payload.models)
      ? payload.models
        .filter((item) => typeof item === 'string' && item.trim() !== '')
        .map((item) => item.trim())
      : [];
    state.modelFetch = {
      providerId,
      status: models.length ? 'success' : 'empty',
      models,
      query: '',
      error: null,
      latencyMs: Number(payload.latencyMs) || 0,
    };
  }
  renderEditor();
}

function selectProviderModel(providerId, model) {
  const provider = providerById(providerId);
  if (!provider) return;
  provider.model = model;
  state.modelFetch.query = '';
  resetProviderTestForEdit(providerId);
  renderSidebar();
  renderEditor();
  refreshDirtyUI();
}

function renderModelField(provider) {
  const fetchState = modelFetchFor(provider.id);
  const dirty = providerHasUnsavedChanges(provider);
  const loading = fetchState.status === 'loading';

  const modelInput = h('input', {
    type: 'text', id: 'provider-model', value: provider.model,
    maxlength: '200', autocomplete: 'off', placeholder: 'model-name',
    attrs: { 'data-testid': 'provider-model' },
  });
  modelInput.addEventListener('input', () => {
    provider.model = modelInput.value;
    resetProviderTestForEdit(provider.id);
    renderSidebar();
    refreshDirtyUI();
  });

  const fetchButton = h('button', {
    class: 'btn model-fetch-btn', type: 'button',
    attrs: { 'data-testid': 'fetch-models-btn' },
    onclick: () => fetchProviderModels(provider.id),
  });
  const hint = h('p', { class: 'hint model-fetch-hint', attrs: { 'data-testid': 'fetch-models-hint' } });
  const feedback = h('div', {
    class: 'model-fetch-feedback', hidden: true,
    attrs: { 'data-testid': 'model-fetch-feedback', role: 'status', 'aria-live': 'polite' },
  });

  let picker = null;
  const optionButtons = [];
  if (fetchState.status === 'success') {
    picker = h('div', { class: 'model-picker', attrs: { 'data-testid': 'model-picker' } });
    const searchInput = h('input', {
      type: 'search', id: 'provider-model-search', class: 'input model-search',
      placeholder: '搜索模型…', autocomplete: 'off',
      attrs: {
        'data-testid': 'model-search',
        'aria-label': '搜索模型',
        role: 'combobox',
        'aria-expanded': 'true',
        'aria-controls': 'provider-model-list',
        'aria-autocomplete': 'list',
      },
    });
    searchInput.value = fetchState.query || '';
    const countEl = h('span', {
      class: 'model-count', attrs: { 'data-testid': 'model-count' },
      text: `${fetchState.models.length} 个模型`,
    });
    const list = h('div', {
      class: 'model-options', id: 'provider-model-list',
      attrs: { role: 'listbox', 'data-testid': 'model-list', 'aria-label': '可用模型' },
    });
    const emptyFilter = h('p', { class: 'hint model-empty-filter', hidden: true, text: '没有匹配的模型。' });
    for (const model of fetchState.models) {
      const selected = model === provider.model;
      const mark = h('span', { class: 'model-option-mark', hidden: !selected, text: '当前' });
      const option = h('button', {
        class: 'model-option', type: 'button',
        attrs: {
          role: 'option',
          'aria-selected': selected ? 'true' : 'false',
          'data-testid': 'model-option',
          'data-model': model,
        },
        onclick: () => selectProviderModel(provider.id, model),
      }, h('span', { class: 'model-option-name', text: model }), mark);
      optionButtons.push({ option, mark, model });
      list.append(option);
    }
    const applyFilter = () => {
      const raw = searchInput.value;
      state.modelFetch.query = raw;
      const query = raw.trim().toLowerCase();
      let shown = 0;
      for (const entry of optionButtons) {
        const match = !query || entry.model.toLowerCase().includes(query);
        entry.option.hidden = !match;
        if (match) shown += 1;
      }
      emptyFilter.hidden = shown > 0;
    };
    searchInput.addEventListener('input', applyFilter);
    applyFilter();
    picker.append(
      h('div', { class: 'model-picker-head' }, searchInput, countEl),
      list,
      emptyFilter,
      h('p', { class: 'hint', text: '选中后写回模型字段并标记为未保存；也可直接在上方继续手动输入自定义模型名。' }),
    );
  }

  const retry = fetchState.status === 'error' || fetchState.status === 'empty';
  fetchButton.textContent = loading ? '拉取中…' : (retry ? '重试' : '拉取模型');
  fetchButton.disabled = loading;
  fetchButton.title = dirty ? '使用当前表单填写的配置拉取模型（尚未保存）' : '';
  fetchButton.setAttribute('aria-busy', loading ? 'true' : 'false');
  fetchButton.setAttribute('data-state', fetchState.status);
  hint.textContent = dirty
    ? '当前有未保存更改：将使用表单填写的 Base URL / API Key / 超时拉取模型；确认测试通过后再保存。'
    : '可手动输入模型名，或拉取当前配置的模型列表后选择。';
  hint.classList.toggle('hint-warn', dirty);
  if (loading) {
    feedback.hidden = false;
    feedback.classList.add('warn');
    feedback.textContent = '正在使用当前表单填写配置拉取模型…';
  } else if (fetchState.status === 'error') {
    feedback.hidden = false;
    feedback.classList.add('error');
    feedback.textContent = fetchState.error?.message || '拉取模型失败。';
  } else if (fetchState.status === 'empty') {
    feedback.hidden = false;
    feedback.classList.add('warn');
    feedback.textContent = `未返回模型${fetchState.latencyMs ? `（${fetchState.latencyMs} ms）` : ''}；可重试或手动输入模型名。`;
  } else if (fetchState.status === 'success') {
    feedback.hidden = false;
    feedback.classList.add('ok');
    feedback.textContent = `已拉取 ${fetchState.models.length} 个模型${fetchState.latencyMs ? ` · ${fetchState.latencyMs} ms` : ''}。`;
  }
  refs.ui.providerEditorControls = {
    providerId: provider.id,
    button: fetchButton,
    hint,
    loading,
    optionButtons,
  };
  const modelField = h('div', { class: 'field field-wide model-field', attrs: { 'data-testid': 'model-field' } },
    h('label', { class: 'field-label', attrs: { for: 'provider-model' }, text: '模型' }),
    h('div', { class: 'model-row' }, modelInput, fetchButton),
    hint,
    feedback,
    picker,
  );
  refs.ui.modelField = modelField;
  return modelField;
}

function renderProviderEditor(provider) {
  const nameInput = h('input', {
    type: 'text', id: 'provider-name', value: provider.name,
    maxlength: '100', autocomplete: 'off',
    attrs: { 'data-testid': 'provider-name' },
  });
  nameInput.addEventListener('input', () => {
    provider.name = nameInput.value;
    renderSidebar();
    refreshDirtyUI();
  });

  const enabledInput = h('input', {
    type: 'checkbox', id: 'provider-enabled', checked: Boolean(provider.enabled),
    attrs: { 'data-testid': 'provider-enabled' },
  });
  enabledInput.addEventListener('change', () => {
    provider.enabled = enabledInput.checked;
    resetProviderTestForEdit(provider.id);
    renderSidebar();
    renderEditor();
    refreshDirtyUI();
  });

  const baseInput = h('input', {
    type: 'text', id: 'provider-base-url', value: provider.base_url,
    inputmode: 'url', autocomplete: 'off', placeholder: 'https://api.example.com/v1',
    attrs: { 'data-testid': 'provider-base-url' },
  });
  baseInput.addEventListener('input', () => {
    provider.base_url = baseInput.value;
    resetProviderTestForEdit(provider.id);
    invalidateModelFetchForEdit(provider.id);
    refreshDirtyUI();
  });

  const timeoutInput = h('input', {
    type: 'number', id: 'provider-timeout', value: provider.timeout_ms,
    min: '1000', max: '120000', step: '100',
    attrs: { 'data-testid': 'provider-timeout' },
  });
  timeoutInput.addEventListener('input', () => {
    provider.timeout_ms = timeoutInput.value === '' ? 0 : Number(timeoutInput.value);
    resetProviderTestForEdit(provider.id);
    invalidateModelFetchForEdit(provider.id);
    refreshDirtyUI();
  });

  const attemptsInput = h('input', {
    type: 'number', id: 'provider-attempts', value: provider.max_attempts,
    min: '1', max: '5', step: '1',
    attrs: { 'data-testid': 'provider-attempts' },
  });
  attemptsInput.addEventListener('input', () => {
    provider.max_attempts = attemptsInput.value === '' ? 0 : Number(attemptsInput.value);
    resetProviderTestForEdit(provider.id);
    refreshDirtyUI();
  });

  const temperatureInput = h('input', {
    type: 'number', id: 'provider-temperature', value: provider.temperature,
    min: '0', max: '2', step: '0.1',
    attrs: { 'data-testid': 'provider-temperature' },
  });
  temperatureInput.addEventListener('input', () => {
    provider.temperature = temperatureInput.value === '' ? 0 : Number(temperatureInput.value);
    resetProviderTestForEdit(provider.id);
    refreshDirtyUI();
  });

  const metaBits = [];
  if (provider.updated_at) metaBits.push(`更新于 ${formatTime(provider.updated_at)}`);
  else metaBits.push('尚未保存');
  if (provider.created_at) metaBits.push(`创建于 ${formatTime(provider.created_at)}`);

  const connectionFeedback = h('div', {
    class: 'connection-feedback idle',
    attrs: { 'data-testid': 'connection-feedback', role: 'status', 'aria-live': 'polite' },
    text: '连接状态：未测试（测试使用当前表单填写的配置）',
  });

  const card = h('section', {
    class: 'editor-card provider-editor-card',
    attrs: { 'data-testid': 'provider-editor' },
  },
    h('div', { class: 'card-head' },
      h('div', {},
        h('h2', { text: provider.name || '编辑 Provider' }),
        h('div', { class: 'badge-row' },
          provider.hasApiKey ? h('span', { class: 'badge badge-success', text: '密钥已配置' }) : h('span', { class: 'badge badge-dim', text: '未配置密钥' }),
          h('span', { class: `badge ${provider.enabled ? 'badge-success' : 'badge-dim'}`, text: provider.enabled ? '已启用' : '已停用' }),
        ),
      ),
      h('div', { class: 'card-actions' },
        h('button', {
          class: 'btn btn-small', type: 'button', attrs: { 'data-testid': 'duplicate-provider-btn' },
          onclick: () => duplicateProvider(provider.id),
        }, '复制'),
        h('button', {
          class: 'btn btn-small btn-danger', type: 'button', attrs: { 'data-testid': 'delete-provider-btn' },
          onclick: () => deleteProvider(provider.id),
        }, '删除'),
      ),
    ),
    editorSection('基本信息', '名称、启用状态与 Provider 标识。',
      h('div', { class: 'form-grid' },
        field('显示名称', nameInput, '用于列表和分组显示，最多 100 字符'),
        h('div', { class: 'field' },
          h('span', { class: 'field-label', text: '启用状态' }),
          h('label', { class: 'toggle' }, enabledInput, h('span', { text: provider.enabled ? '启用此 Provider' : '停用此 Provider' })),
        ),
      ),
      h('div', { class: 'field field-wide meta-field' },
        h('span', { class: 'field-label', text: 'Provider ID' }),
        h('code', { class: 'meta-code', text: provider.id }),
        h('p', { class: 'hint', text: metaBits.join(' · ') }),
      ),
    ),
    editorSection('连接', 'Base URL 与只写 API Key；连接测试与模型拉取使用当前表单填写的配置，确认测试通过后再保存。',
      h('div', { class: 'form-grid' },
        field('Base URL', baseInput, '必须为 HTTPS；本地/内网地址需服务端显式允许', true),
      ),
      renderKeyBox(provider),
      connectionFeedback,
    ),
    editorSection('模型', '手动输入模型名，或使用当前表单填写的配置拉取模型列表后搜索选择。',
      renderModelField(provider),
    ),
    editorSection('高级', '超时、重试次数与采样温度。',
      h('div', { class: 'form-grid' },
        field('超时（毫秒）', timeoutInput, '范围 1000–120000 ms'),
        field('最大尝试次数', attemptsInput, '范围 1–5'),
        field('Temperature', temperatureInput, '范围 0–2'),
      ),
    ),
  );

  refs.ui.connectionFeedback = connectionFeedback;
  refs.ui.connectionFeedbackProviderId = provider.id;
  const nodes = [card, renderProviderTestCard(provider)];
  return nodes;
}

function renderGroupEditor(group) {
  const nameInput = h('input', {
    type: 'text', id: 'group-name', value: group.name,
    maxlength: '100', autocomplete: 'off',
    attrs: { 'data-testid': 'group-name' },
  });
  nameInput.addEventListener('input', () => {
    group.name = nameInput.value;
    renderSidebar();
    refreshDirtyUI();
  });

  const enabledInput = h('input', {
    type: 'checkbox', id: 'group-enabled', checked: Boolean(group.enabled),
    attrs: { 'data-testid': 'group-enabled' },
  });
  enabledInput.addEventListener('change', () => {
    group.enabled = enabledInput.checked;
    renderSidebar();
    renderEditor();
    refreshDirtyUI();
  });

  const byId = new Map(state.providers.map((item) => [item.id, item]));
  const orderList = h('ol', { class: 'order-list', attrs: { 'data-testid': 'group-provider-order' } });
  if (!group.provider_ids.length) {
    orderList.append(h('li', { class: 'muted', text: '该分组还没有 Provider。' }));
  }
  group.provider_ids.forEach((providerId, index) => {
    const provider = byId.get(providerId);
    const displayName = provider ? provider.name : providerId;
    orderList.append(h('li', { class: 'order-item', attrs: { 'data-provider-id': providerId } },
      h('span', { class: 'order-number', text: String(index + 1) }),
      h('div', { class: 'order-main' },
        h('span', { class: 'order-name', text: displayName }),
        h('span', {
          class: 'order-sub',
          text: provider
            ? `${provider.model || '未设置模型'}${provider.enabled ? '' : ' · 已停用'}`
            : '引用的 Provider 不存在',
        }),
      ),
      h('div', { class: 'order-actions' },
        h('button', {
          class: 'icon-btn', type: 'button', disabled: index === 0,
          attrs: {
            'aria-label': `上移 ${displayName}`,
            'data-action': 'order-up',
            'data-testid': `group-provider-up-${providerId}`,
          },
          onclick: () => moveProviderInGroup(group.id, index, -1),
        }, '↑'),
        h('button', {
          class: 'icon-btn', type: 'button', disabled: index === group.provider_ids.length - 1,
          attrs: {
            'aria-label': `下移 ${displayName}`,
            'data-action': 'order-down',
            'data-testid': `group-provider-down-${providerId}`,
          },
          onclick: () => moveProviderInGroup(group.id, index, 1),
        }, '↓'),
        h('button', {
          class: 'icon-btn danger', type: 'button',
          attrs: {
            'aria-label': `从分组移除 ${displayName}`,
            'data-action': 'order-remove',
            'data-testid': `group-provider-remove-${providerId}`,
          },
          onclick: () => removeProviderFromGroup(group.id, providerId),
        }, '✕'),
      ),
    ));
  });

  const available = state.providers.filter((item) => !group.provider_ids.includes(item.id));
  const addSelect = h('select', {
    id: 'group-add-provider-select',
    attrs: { 'data-testid': 'group-add-provider-select' },
  });
  if (!available.length) {
    addSelect.append(h('option', { value: '', text: '所有 Provider 已在分组中' }));
    addSelect.disabled = true;
  } else {
    addSelect.append(h('option', { value: '', text: '选择要加入分组的 Provider' }));
    for (const provider of available) {
      addSelect.append(h('option', { value: provider.id, text: `${provider.name || '未命名 Provider'}${provider.enabled ? '' : '（已停用）'}` }));
    }
  }
  const addBtn = h('button', {
    class: 'btn', type: 'button', disabled: !available.length,
    attrs: { 'data-testid': 'group-add-provider-btn' },
    onclick: () => {
      const selectedId = addSelect.value;
      if (selectedId) addProviderToGroup(group.id, selectedId);
    },
  }, '添加');

  return h('section', {
    class: 'editor-card group-editor-card',
    attrs: { 'data-testid': 'group-editor' },
  },
    h('div', { class: 'card-head' },
      h('div', {},
        h('h2', { text: group.name || '编辑分组' }),
        h('p', { text: `分组 ID：${group.id}` }),
      ),
      h('div', { class: 'card-actions' },
        h('button', {
          class: 'btn btn-small btn-danger', type: 'button', attrs: { 'data-testid': 'delete-group-btn' },
          onclick: () => deleteGroup(group.id),
        }, '删除分组'),
      ),
    ),
    editorSection('基本信息', '分组名称、启用状态与组内 Provider 回退顺序。',
      h('div', { class: 'form-grid' },
        field('分组名称', nameInput, '分组名称用于列表和生效顺序展示'),
        h('div', { class: 'field' },
          h('span', { class: 'field-label', text: '分组状态' }),
          h('label', { class: 'toggle' }, enabledInput, h('span', { text: group.enabled ? '启用此分组' : '停用此分组' })),
        ),
      ),
    ),
    editorSection('组内 Provider 顺序', '使用上移/下移按钮调整回退顺序（手机端同样可用，不依赖拖拽）。',
      orderList,
      h('div', { class: 'add-provider-row' },
        h('div', { class: 'field' },
          h('label', { class: 'field-label', attrs: { for: 'group-add-provider-select' }, text: '添加 Provider 到分组' }),
          addSelect,
        ),
        addBtn,
      ),
    ),
  );
}

function renderEditor() {
  if (!refs.ui) return;
  const container = refs.ui.editorContent;
  container.replaceChildren();
  refs.ui.providerTestButton = null;
  refs.ui.providerTestInput = null;
  refs.ui.providerTestResult = null;
  refs.ui.providerEditorControls = null;
  refs.ui.modelField = null;
  refs.ui.connectionFeedback = null;
  refs.ui.connectionFeedbackProviderId = '';

  if (state.loading) {
    container.append(h('div', { class: 'card empty-editor', text: '正在加载 Provider 配置…' }));
    return;
  }
  if (state.workspaceError && !state.providers.length && !state.groups.length) {
    container.append(h('div', { class: 'card empty-editor' },
      h('p', { text: 'Provider 配置暂不可用，请检查存储状态后重试。' }),
      h('button', { class: 'btn', type: 'button', onclick: () => loadProviders() }, '重试加载'),
    ));
    return;
  }

  if (state.selected.type === 'provider') {
    const provider = providerById(state.selected.id);
    if (provider) {
      for (const node of renderProviderEditor(provider)) container.append(node);
      return;
    }
  }
  if (state.selected.type === 'group') {
    const group = groupById(state.selected.id);
    if (group) {
      container.append(renderGroupEditor(group));
      return;
    }
  }
  container.append(h('div', { class: 'card empty-editor' },
    h('p', { text: '从左侧选择一个 Provider 或分组开始编辑；也可以新增 Provider 或分组。' }),
  ));
}

function renderSaveDock() {
  if (!refs.ui) return;
  const dirty = isDirty();
  const status = refs.ui.saveStatus;
  status.className = 'save-status';
  if (state.saving) {
    status.textContent = '正在保存…';
    status.classList.add('dirty');
  } else if (state.conflict) {
    status.textContent = '版本冲突，请重新加载';
    status.classList.add('error');
  } else if (state.saveError) {
    status.textContent = '保存失败，请修正后重试';
    status.classList.add('error');
  } else if (dirty) {
    status.textContent = `有未保存更改 · 修订 ${state.revision ?? '-'}`;
    status.classList.add('dirty');
  } else {
    status.textContent = `已保存 · 修订 ${state.revision ?? '-'}`;
    status.classList.add('saved');
  }
  refs.ui.saveBtn.disabled = state.saving || state.conflict || !dirty;
  refs.ui.saveBtn.textContent = state.saving ? '保存中…' : '保存更改';
  refs.ui.discardBtn.disabled = state.saving || !dirty;
  refs.ui.reloadBtn.disabled = state.saving;
  refs.ui.logoutBtn.disabled = state.saving;
}

function refreshDirtyUI() {
  renderSaveDock();
  refreshProviderControls();
}

function renderAll() {
  if (!refs.ui) return;
  renderHeaderMeta();
  renderBanners();
  renderSidebar();
  renderEditor();
  renderSaveDock();
}

function applyProvidersPayload(data, etag) {
  const revision = Number(data?.revision);
  state.revision = Number.isFinite(revision) ? revision : 0;
  state.etag = etag || `"rev-${state.revision}"`;
  state.source = typeof data?.source === 'string' ? data.source : '';
  state.providers = Array.isArray(data?.providers) ? data.providers.map(normalizeProviderView) : [];
  state.groups = Array.isArray(data?.groups) ? data.groups.map(normalizeGroup) : [];
  state.pendingKeys.clear();
  state.clearKeys.clear();
  state.savedProviderSignatures = new Map(state.providers.map((provider) => [provider.id, providerSignature(provider)]));
  invalidateProviderTest();
  invalidateModelFetch();
  state.chainTestResult = null;
  state.savedSignature = draftSignature();
}

async function loadProviders() {
  if (!refs.ui) return;
  invalidateProviderTest();
  invalidateModelFetch();
  state.loading = true;
  state.workspaceError = null;
  state.saveError = null;
  renderAll();
  const res = await requestJSON(API.providers);
  state.loading = false;
  if (res.status === 401) {
    await handleUnauthenticated();
    return;
  }
  if (!res.ok) {
    state.workspaceError = errorInfo(res, '加载 Provider 配置失败');
    renderAll();
    return;
  }
  applyProvidersPayload(res.data, res.etag);
  state.workspaceError = null;
  state.saveError = null;
  state.conflict = false;
  ensureSelection();
  renderAll();
  renderChainResult();
}

async function enterWorkspace() {
  if (refs.boot) refs.boot.hidden = true;
  if (refs.loginView) refs.loginView.hidden = true;
  setLoginError('');
  setLoginNotice('');
  buildWorkspaceShell();
  await loadProviders();
}

async function handleLogout() {
  if (!refs.ui || state.saving) return;
  refs.ui.logoutBtn.disabled = true;
  invalidateProviderTest();
  invalidateModelFetch();
  renderEditor();
  const res = await requestJSON(API.logout, { method: 'POST', body: {} });
  if (res.ok || res.status === 401) {
    resetAuthenticatedState();
    await startSession({ notice: '已安全退出登录。' });
    return;
  }
  refs.ui.logoutBtn.disabled = false;
  state.saveError = errorInfo(res, '退出登录失败');
  renderBanners();
  renderSaveDock();
}

function addProvider() {
  const id = generateId('p');
  const name = uniqueName('新 Provider', state.providers.map((item) => item.name));
  state.providers.push({
    id, name, enabled: true, base_url: '', model: '', hasApiKey: false,
    timeout_ms: 15000, max_attempts: 2, temperature: 0.2, created_at: '', updated_at: '',
  });
  state.selected = { type: 'provider', id };
  invalidateProviderTest();
  invalidateModelFetch();
  renderAll();
}

function addGroup() {
  const id = generateId('g');
  const name = uniqueName('新分组', state.groups.map((item) => item.name));
  state.groups.push({ id, name, enabled: true, provider_ids: [] });
  state.selected = { type: 'group', id };
  invalidateProviderTest();
  renderAll();
}

function duplicateProvider(sourceId) {
  const source = providerById(sourceId);
  if (!source) return;
  const id = generateId('p');
  const name = uniqueName(`${source.name || 'Provider'} 副本`, state.providers.map((item) => item.name));
  state.providers.push({
    id,
    name,
    enabled: source.enabled,
    base_url: source.base_url,
    model: source.model,
    hasApiKey: false,
    timeout_ms: source.timeout_ms,
    max_attempts: source.max_attempts,
    temperature: source.temperature,
    created_at: '',
    updated_at: '',
  });
  state.selected = { type: 'provider', id };
  invalidateProviderTest();
  invalidateModelFetch();
  renderAll();
}

function deleteProvider(id) {
  state.providers = state.providers.filter((item) => item.id !== id);
  state.groups = state.groups.map((group) => ({
    ...group,
    provider_ids: group.provider_ids.filter((providerId) => providerId !== id),
  }));
  state.pendingKeys.delete(id);
  state.clearKeys.delete(id);
  if (state.selected.type === 'provider' && state.selected.id === id) {
    state.selected = { type: 'none', id: '' };
    ensureSelection();
  }
  invalidateProviderTest();
  invalidateModelFetch();
  renderAll();
}

function toggleProviderEnabled(id) {
  const provider = providerById(id);
  if (!provider) return;
  provider.enabled = !provider.enabled;
  renderSidebar();
  if (state.selected.type === 'provider' && state.selected.id === id) {
    resetProviderTestForEdit(id);
    renderEditor();
  }
  refreshDirtyUI();
}

function deleteGroup(id) {
  state.groups = state.groups.filter((item) => item.id !== id);
  state.collapsedGroups.delete(id);
  if (state.selected.type === 'group' && state.selected.id === id) {
    state.selected = { type: 'none', id: '' };
    ensureSelection();
  }
  renderAll();
}

function moveGroup(id, delta) {
  const index = state.groups.findIndex((item) => item.id === id);
  const target = index + delta;
  if (index < 0 || target < 0 || target >= state.groups.length) return;
  const [item] = state.groups.splice(index, 1);
  state.groups.splice(target, 0, item);
  renderSidebar();
  refreshDirtyUI();
}

function toggleGroupCollapsed(id) {
  if (state.collapsedGroups.has(id)) state.collapsedGroups.delete(id);
  else state.collapsedGroups.add(id);
  renderSidebar();
}

function moveProviderInGroup(groupId, index, delta) {
  const group = groupById(groupId);
  if (!group) return;
  const target = index + delta;
  if (index < 0 || target < 0 || target >= group.provider_ids.length) return;
  const [providerId] = group.provider_ids.splice(index, 1);
  group.provider_ids.splice(target, 0, providerId);
  renderSidebar();
  if (state.selected.type === 'group' && state.selected.id === groupId) renderEditor();
  refreshDirtyUI();
}

function removeProviderFromGroup(groupId, providerId) {
  const group = groupById(groupId);
  if (!group) return;
  group.provider_ids = group.provider_ids.filter((id) => id !== providerId);
  renderSidebar();
  if (state.selected.type === 'group' && state.selected.id === groupId) renderEditor();
  refreshDirtyUI();
}

function addProviderToGroup(groupId, providerId) {
  const group = groupById(groupId);
  if (!group || !providerById(providerId) || group.provider_ids.includes(providerId)) return;
  group.provider_ids.push(providerId);
  renderSidebar();
  if (state.selected.type === 'group' && state.selected.id === groupId) renderEditor();
  refreshDirtyUI();
}

async function saveConfig() {
  if (!refs.ui || state.saving || state.conflict || !isDirty()) return;
  invalidateProviderTest();
  invalidateModelFetch();
  state.saving = true;
  state.saveError = null;
  renderEditor();
  renderBanners();
  renderSaveDock();
  const body = {
    expectedRevision: state.revision,
    providers: state.providers.map((provider) => {
      const input = {
        id: provider.id,
        name: provider.name,
        enabled: Boolean(provider.enabled),
        base_url: provider.base_url,
        model: provider.model,
        timeout_ms: Number(provider.timeout_ms),
        max_attempts: Number(provider.max_attempts),
        temperature: Number(provider.temperature),
      };
      if (state.clearKeys.has(provider.id)) {
        input.api_key = '';
      } else if (state.pendingKeys.has(provider.id) && state.pendingKeys.get(provider.id) !== '') {
        input.api_key = state.pendingKeys.get(provider.id);
      }
      return input;
    }),
    groups: state.groups.map((group) => ({
      id: group.id,
      name: group.name,
      enabled: Boolean(group.enabled),
      provider_ids: [...group.provider_ids],
    })),
  };
  const res = await requestJSON(API.providers, {
    method: 'PUT',
    body,
    headers: { 'If-Match': state.etag || `"rev-${state.revision}"` },
  });
  state.saving = false;
  if (res.status === 401) {
    await handleUnauthenticated();
    return;
  }
  if (res.status === 412) {
    state.conflict = true;
    state.saveError = errorInfo(res, '保存配置失败');
    renderBanners();
    renderSaveDock();
    return;
  }
  if (!res.ok) {
    state.saveError = errorInfo(res, '保存配置失败');
    renderBanners();
    renderSaveDock();
    return;
  }
  applyProvidersPayload(res.data, res.etag);
  state.conflict = false;
  state.saveError = null;
  ensureSelection();
  renderAll();
  renderChainResult();
}

async function discardChanges() {
  if (state.saving) return;
  await loadProviders();
}

async function runProviderTest(providerId) {
  if (!refs.ui || state.providerBusyId) return;
  const provider = providerById(providerId);
  if (!provider) return;
  const text = String(state.providerTestText || '').trim() || 'Hello';
  const requestCSRF = state.session.csrf;
  const requestBody = providerDraftBody(provider, {
    text,
    model: provider.model,
  });
  const token = state.providerTestToken + 1;
  state.providerTestToken = token;
  state.providerBusyId = providerId;
  state.providerTestResult = { providerId, busy: true };
  const button = refs.ui.providerTestButton;
  const resultContainer = refs.ui.providerTestResult;
  if (button) {
    button.disabled = true;
    button.textContent = '测试中…';
  }
  renderProviderTestResult(resultContainer, providerId);
  const res = await requestJSON(`${API.providers}/${encodeURIComponent(providerId)}/test`, {
    method: 'POST',
    body: requestBody,
  });
  const isCurrent = token === state.providerTestToken
    && state.selected.type === 'provider'
    && state.selected.id === providerId;
  if (isCurrent) state.providerBusyId = '';
  if (res.status === 401) {
    if (state.session.authenticated && state.session.csrf === requestCSRF) {
      await handleUnauthenticated();
    }
    return;
  }
  // The user may have selected another provider or discarded/reloaded while the
  // request was in flight. Never render a stale result into the new provider's
  // container (and never overwrite a newer request's state).
  if (!isCurrent) return;
  if (!res.ok) {
    state.providerTestResult = { providerId, error: errorInfo(res, 'Provider 测试失败') };
  } else {
    state.providerTestResult = { providerId, data: res.data || {} };
  }
  const activeButton = refs.ui?.providerTestButton;
  if (activeButton) {
    activeButton.disabled = false;
    activeButton.textContent = '测试此 Provider';
  }
  const activeContainer = refs.ui?.providerTestResult;
  const target = resultContainer && resultContainer.isConnected ? resultContainer : activeContainer;
  if (target && state.selected.type === 'provider' && state.selected.id === providerId) {
    renderProviderTestResult(target, providerId);
  }
}

function renderChainResult() {
  if (!refs.ui) return;
  const container = refs.ui.chainResult;
  if (!container) return;
  container.className = 'test-result';
  container.replaceChildren();
  const result = state.chainTestResult;
  if (!result) {
    container.hidden = true;
    return;
  }
  container.hidden = false;
  if (result.busy) {
    container.classList.add('warn');
    container.textContent = '正在测试整链…';
    return;
  }
  if (result.error) {
    const info = result.error;
    if (info.code === 'CHAIN_TESTER_UNAVAILABLE') {
      container.classList.add('warn');
      container.textContent = `${info.message}（${info.code}）`;
      return;
    }
    container.classList.add('fail');
    container.append(h('div', { text: `整链测试请求失败：${info.message}` }));
    if (info.operationId) container.append(h('div', { class: 'hint', text: `操作编号：${info.operationId}` }));
    if (info.code) container.append(h('div', { class: 'hint', text: `错误码：${info.code}` }));
    if (info.problems && info.problems.length) {
      container.append(h('ul', {}, info.problems.map((problem) => h('li', { text: problem }))));
    }
    return;
  }
  const data = result.data || {};
  const latency = Number(data.latencyMs) || 0;
  const winner = data.providerId ? providerById(String(data.providerId)) : null;
  const winnerLabel = winner ? winner.name : safeShort(data.providerId);
  const resultErrorClass = safeShort(data.errorClass);
  const summary = data.ok
    ? `整链测试通过${winnerLabel ? ` · ${winnerLabel}` : ''} · ${latency} ms`
    : `整链测试失败 · ${categoryLabel(data.category)}${resultErrorClass ? ` (${resultErrorClass})` : ''} · ${safeShort(data.code || 'CHAIN_TEST_FAILED')} · ${latency} ms`;
  container.classList.add(data.ok ? 'ok' : 'fail');
  container.append(h('div', { text: summary }));
  if (data.output) {
    container.append(h('pre', { text: String(data.output) }));
  }
  if (Array.isArray(data.attempts) && data.attempts.length) {
    const list = h('ul', { class: 'attempt-list' });
    data.attempts.forEach((attempt, index) => {
      const provider = providerById(String(attempt.providerId || ''));
      const name = provider ? provider.name : safeShort(attempt.providerId || '未知 Provider');
      const latencyMs = Number(attempt.latencyMs) || 0;
      const attemptErrorClass = attempt.ok ? '' : safeShort(attempt.errorClass);
      list.append(h('li', {},
        h('span', { text: `${index + 1}.` }),
        h('span', { class: 'badge ' + (attempt.ok ? 'badge-success' : 'badge-danger'), text: attempt.ok ? '通过' : '失败' }),
        h('span', { text: name }),
        h('span', { text: `· ${latencyMs} ms` }),
        attempt.category ? h('span', { text: `· ${categoryLabel(attempt.category)}` }) : null,
        attemptErrorClass ? h('span', { class: 'attempt-error', text: `· ${attemptErrorClass}` }) : null,
      ));
    });
    container.append(list);
  }
}

async function runChainTest() {
  if (!refs.ui || state.chainBusy) return;
  const text = String(state.chainTestText || '').trim();
  if (!text) {
    state.chainTestResult = { error: { code: '', problems: [], message: '请输入测试文本。' } };
    renderChainResult();
    return;
  }
  const button = refs.ui.chainBtn;
  state.chainBusy = true;
  state.chainTestResult = { busy: true };
  if (button) {
    button.disabled = true;
    button.textContent = '测试中…';
  }
  renderChainResult();
  const res = await requestJSON(API.chainTest, { method: 'POST', body: { text } });
  state.chainBusy = false;
  if (button && button.isConnected) {
    button.disabled = false;
    button.textContent = '测试整链';
  }
  if (res.status === 401) {
    await handleUnauthenticated();
    return;
  }
  if (!res.ok) {
    state.chainTestResult = { error: errorInfo(res, '整链测试失败') };
  } else {
    state.chainTestResult = { data: res.data || {} };
  }
  renderChainResult();
}

if (refs.loginForm) {
  refs.loginForm.addEventListener('submit', handleLoginSubmit);
}
startSession();
