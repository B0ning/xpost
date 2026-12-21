# Provider 模型列表拉取（Admin API）设计

> 状态：已实现（issue #46 API；Admin UI 已由 #47 接入）；Owner 决策 2026-12-21。本文记录后端接口契约、当前行为与验收。
> 范围：`POST /admin/api/providers/{id}/models` 服务端代理、错误/限流/超时/SSRF/响应契约与测试；不修改 ProviderStore schema，不新增翻译协议。
> 依赖：设计文档 #43；#47 已消费本文接口契约；与 #44/#45/#48 无代码依赖。

## 1. 目标与非目标

### 1.1 目标
- 管理页点击“拉取模型”时，由 Go 服务端使用表单当前草稿（`base_url`/未保存 `api_key`/`timeout_ms`；缺省回退已保存配置）请求其 OpenAI-compatible `GET <base_url>/models`，返回模型 ID 列表供 UI 选择；未保存的新 Provider 也可直接拉取并测试，确认后再保存。
- API Key 只保留在服务端；浏览器/响应/日志不返回 key 或上游原始响应体。
- 复用 Admin 认证/会话/CSRF/Origin/限流、Provider 的 SSRF/重定向策略、错误分类与脱敏。
- 不改变 ProviderStore schema/revision；模型列表不落库，不写翻译缓存/冷却状态。

### 1.2 非目标
- 不实现 Read Frog 的完整 Provider 类型体系（Anthropic/Open Responses/Ollama 专有字段等）；本仓库 Provider 仍为 OpenAI-compatible `/chat/completions`。
- 不保存“模型列表”到 `providers.json`；不自动切换 Provider 的 `model`。
- 不在浏览器直接调用 Provider `/models`（CSP/跨域/密钥只写约束不允许）。
- 不实现自动定时刷新/后台轮询模型列表。

## 2. 参考与证据

### 2.1 Read Frog（仅 clean-room 参考）
- 仓库：`https://github.com/mengxi-ream/read-frog`（`mengxi-ream/read-frog` 跳转），当前 main commit `7951ef0baf37a5bafefe36a1546542e0b87696a4`（2026-12-20），许可证 **GPL-3.0**（`LICENSE` 为 GNU GPL v3）。**不得复制其源码、CSS、图标或品牌资产**；本设计只参考交互/接口契约。
- 交互证据：`src/entrypoints/options/pages/api-providers/providers-config/provider-config-form/components/model-suggestion-button.tsx:30-145`（idle 拉取按钮 → loading → error 点击重试 → success Combobox 搜索选择 → empty 提示；请求 `fetch(getProviderModelsURL(providerConfig), { headers: { Authorization: Bearer apiKey } })`，取 `data.data.map(m => m.id)`）。
- URL 契约：`@read-frog/providers@0.7.0` 的 `dist/llm/models-url.js:8-15` 对 OpenAI-compatible 为 `baseURL + "/models"`（去尾斜杠）；npm/unpkg 公开，npm metadata 指向的 `read-frog-monorepo` GitHub API 当前 404，无法提供公开源码 commit。
- 模型选择/自定义模型：`.../provider-config-form/translate-model-selector.tsx:24-125`（下拉列表或自定义模型输入 + 自定义模型 checkbox）。
- 连接测试状态：`.../provider-config-form/components/connection-button.tsx:101-205`（pending/成功/慢(>3s)/失败；输入变更重置旧结果；key 不进 mutationKey）。
- 官方 OpenAI 模型列表契约：`GET /models` 返回 `data: array of Model`（每项含 `id` 等），https://developers.openai.com/api/reference/resources/models/methods/list。

### 2.2 现有实现证据
- Provider 字段：`go/internal/provider/model.go:48-62,77-90,105-122`（只有 `base_url/model/api_key/timeout_ms/max_attempts/temperature`；无模型列表字段）。
- 校验/HTTP 策略：`go/internal/provider/validate.go:16-29`（模型名上限 200、URL 2048、重定向上限 4）、`:54-127`（配置校验）、`:201-258`（BaseURL HTTPS/私网/凭据/query/fragment 规则）、`:333-341`（`NewHTTPClient`）；重定向策略 `:292-317`。
- Admin 路由/限流：`go/internal/admin/handler.go:62-82`（会话/限流器初始化）、`:110-174`（现有路由与 `/providers/{id}/test` 解析）；`config.go:24-45`（测试限流 10/IP/min + 30 全局/min、测试超时 8s、响应文本上限 4000 等）。
- 单 Provider 测试实现：`go/internal/admin/providers.go:244-278`（认证/CSRF/Origin、已保存快照、限流）、`:280-346`（向 `<base>/chat/completions` 发 POST、1 MiB body、Provider timeout 与 8s 取小、无重试）、`:348-376`（状态/错误分类：auth/rate_limited/http_error/timeout/canceled/network）。
- Admin 响应/错误契约：`go/internal/admin/handler.go:185-225`（`writeJSON`、`writeAPIError`、`writeRateLimited`）；`docs/http-api.md` 当前 Admin 接口章节（`:251-345`）。
- UI 模型字段：`public/admin/providers.js` 的 `renderModelField`/`fetchProviderModels`（拉取按钮、loading/error+重试/empty/success 可搜索列表、手动输入、直接使用当前表单草稿、连接字段变更失效旧结果、旧响应丢弃）；Admin 页面响应 CSP `connect-src 'self'`（`docs/http-api.md`）禁止浏览器直连 Provider。
- E2E mock：`test/admin-providers.e2e.mjs` 已扩展 `GET /v1/models`（成功/空/401/429/5xx/畸形/超时）并覆盖模型拉取 UI 状态与无泄漏断言。

## 3. 接口契约

### 3.1 路由与方法
`POST /admin/api/providers/{id}/models`

- 仅接受 POST；其它方法 `405 Method Not Allowed` + `Allow: POST`。
- 认证：必须有效管理员会话（Cookie），与现有 `/admin/api/*` 一致；未登录 401。
- CSRF/Origin：必须 `Content-Type: application/json`（允许 charset）、`X-CSRF-Token` 有效、Origin/Referer 属于允许集；否则 403。
- 请求体：可空、`{}` 或草稿对象 `{"base_url":"...","api_key":"...","timeout_ms":15000}`；未知字段拒绝；上限沿用 Admin 64 KiB（`admin.MaxRequestBodyBytes`）。
- 已保存 Provider 的缺省字段回退当前 `ProviderStore` 快照；未保存的新 Provider 只要提供非空草稿 `base_url` 即可拉取，否则 404 `PROVIDER_NOT_FOUND`；草稿 `base_url` 走同一 SSRF/私有地址校验，非法返回 `400 INVALID_CONFIG` 且不发上游；ProviderStore 不可用/损坏返回现有持久化 503 错误（`STORE_*`）。
- 限流：复用 `testLimiter`（10/IP/分钟 + 30 全局/分钟）；超限返回 `429 RATE_LIMITED`（`category:"rate_limit"`）+ `Retry-After`（复用 `writeRateLimited`），并与单 Provider 测试共享配额。

### 3.2 上游请求
- 目标：`strings.TrimRight(provider.BaseURL, "/") + "/models"`（Provider 仅支持 OpenAI-compatible；不支持 Read Frog Open Responses 的 replace-last-path 规则）。
- 方法：`GET`；头：`Accept: application/json`；仅当解析后的 `APIKey`（草稿优先、否则已保存）非空时加 `Authorization: Bearer <key>`；不发送 key 到日志/响应，上游回显的草稿 key 也会被过滤。允许无 key 的本地/私网 Provider（如 Ollama/LM Studio，受 `ALLOW_PRIVATE_AI_BASE` 限制）。
- HTTP 客户端：`provider.NewHTTPClient(snapshot.AllowPrivateBase(), timeout)`（继承同源重定向策略、私网/链路本地限制、TLS/拨号超时）。
- 超时：`min(草稿 timeout_ms 或已保存 provider.TimeoutMS, DefaultProviderModelsTimeout=8s)`；草稿 timeout_ms 非法范围返回 400；同时受请求 context 约束；**不重试**（一次用户点击一次请求，失败由用户点击重试）。
- 响应读取：最多 1 MiB（`io.LimitReader(..., 1<<20+1)`）；超过按 `invalid_response`/`MODELS_FETCH_FAILED` 处理；不读取/转发原始响应正文。

### 3.3 成功响应
`200 OK`（`Cache-Control: no-store` 等 Admin 安全头保持）：

```json
{
  "providerId": "p1",
  "models": ["gpt-4o-mini", "deepseek-chat"],
  "count": 2,
  "latencyMs": 123
}
```

- `models`：仅模型 ID 字符串，按上游 `data[].id` 顺序；`TrimSpace`；丢弃空/控制字符/超过 `provider.MaxModelLength`（200 rune）的项；去重（保留首次出现）；不包含 `owned_by`/`created` 等无关字段。
- 空列表返回 200 + `models:[]`（UI 显示“未返回模型”/可重试）；非法 JSON、缺少 `data` 数组或项无有效 `id` 返回错误（若 `data` 为空数组视为成功空列表）。
- 不修改 ProviderStore、不增加 revision、不写翻译缓存/冷却/卡片缓存；不缓存模型列表（首版无服务端缓存；如未来加缓存需按 `providerID + revision` 失效，且不持久化）。

### 3.4 错误契约
沿用 Admin 错误 envelope（`{"error":{"code","category","durationMs","problems?"}}`）：

| 场景 | HTTP | code | category |
| --- | --- | --- | --- |
| 未登录/CSRF/Origin | 401/403 | 现有 UNAUTHENTICATED/FORBIDDEN | auth/request |
| Provider 不存在 | 404 | `PROVIDER_NOT_FOUND` | not_found |
| 存储不可用/密钥缺失/损坏 | 503 | `STORE_KEY_MISSING`/`STORE_CORRUPT`/`STORE_INVALID`/`STORE_UNAVAILABLE` | persistence |
| 上游 401/403 | 502 | `MODELS_FETCH_FAILED` | auth |
| 上游 429 | 502 | `MODELS_FETCH_FAILED` | rate_limited |
| 上游其它非 2xx | 502 | `MODELS_FETCH_FAILED` | http_error |
| 超时/取消 | 504/502 | `MODELS_FETCH_FAILED` | timeout/canceled |
| 网络错误 | 502 | `MODELS_FETCH_FAILED` | network |
| 非 JSON/结构不符/超 1 MiB | 502 | `MODELS_FETCH_FAILED` | invalid_response |
| 请求过频 | 429 | `RATE_LIMITED` | rate_limit + Retry-After |

- 上游 429 固定映射为本地 `502 MODELS_FETCH_FAILED` + category `rate_limited`（与本地 Admin 限流 429 `RATE_LIMITED`/`rate_limit` 区分）；UI 显示上游限流，不展示上游响应体。
- 错误响应不得包含上游响应体、URL 查询串、API key、Provider 名称以外的敏感信息；Provider 名/问题摘要可用 `snapshot.Sanitize` 处理；日志只记录 providerId/category/duration/status，不记录 key/原始 body。

## 4. UI 状态机（#47 消费本契约）

```mermaid
stateDiagram-v2
  [*] --> idle
  idle --> loading: 点击“拉取模型”
  loading --> success: 200 + models
  loading --> empty: 200 + models=[]
  loading --> error: 4xx/5xx/网络/超时
  error --> loading: 点击重试
  success --> idle: 切换 Provider/重载/退出
  empty --> loading: 点击重试
```

- 按钮使用当前表单的 Base URL、未保存 API Key、超时（已保存 Provider 缺省字段回退已保存值；新 Provider 未保存也可用）；测试通过后再保存，不再因未保存禁用。
- 请求期间切换 Provider/丢弃/重载/保存/退出：沿用 `runProviderTest` 的 token + 选中项校验，旧响应不得覆盖新 Provider；本地 Admin `429 RATE_LIMITED` 展示按 `Retry-After` 计算的等待时间。
- 状态：
  - idle：`拉取模型` 按钮（可带列表/搜索图标，不使用 Read Frog 品牌图标）；
  - loading：按钮禁用 + `拉取中…`/loading dots；
  - error：红色内联提示（`MODELS_FETCH_FAILED` 分类映射，例如认证失败/上游限流/超时/网络错误），按钮变 `重试`；不展示上游 body；
  - empty：`未返回模型` + 重试；
  - success：可搜索 Combobox/可访问列表，选中项写回 `provider.model` 并标记 dirty；保留手动输入/自定义模型模式。
- 模型列表仅存在页面内存；切换 Provider、`loadProviders()`、退出登录时清空；不写 localStorage/不提交到 ProviderStore。
- 现有显式保存条、ETag/If-Match、冲突 reload、只写 API key、安全头/无公开入口保持不变。

## 5. 测试与验收（issue #46 API；#47 UI E2E）

### 5.1 Go 单测（`go/internal/admin`、`go/internal/provider`、`go/internal/app`）
- 路由/方法/认证/CSRF/Origin/Content-Type/空 body/未知字段/限流/405/404/存储不可用。
- mock `/v1/models`：
  - 200 正常 OpenAI `{data:[{id:"a"},{id:"b"}]}` → 顺序/去重/过滤控制字符/空项/超 200 rune；
  - 空 `data:[]` → 200 `models:[]`；
  - 401/403 → 502 category auth；429 → 502 category rate_limited（不返回上游 body）；
  - 500/503/非 2xx → http_error；
  - 超时/取消/连接失败 → timeout/canceled/network；
  - 畸形 JSON/缺 `data`/超大 body（>1 MiB）→ invalid_response；
  - 验证请求头 `Authorization` 只在有已保存 key 时出现，且 key 不出现在响应/日志；无 key 本地 Provider 正常请求；
  - 重定向到不同源被拒绝；私网/链路本地在 `ALLOW_PRIVATE_AI_BASE` 未开时拒绝；开启时允许本地 mock；
  - 验证 ProviderStore 快照 revision 不变、无文件写入、无翻译缓存/冷却副作用；
  - 超时取 Provider `timeout_ms` 与 8s 较小值；不重试（mock 计数=1）。
- 现有 `/providers/{id}/test`、CRUD、链测回归全部通过。

### 5.2 命令
- `cd go && go test -count=1 ./internal/admin ./internal/provider ./internal/app`
- `go test -race -count=1 ./internal/admin ./internal/provider`
- `node --check scripts/deploy.mjs scripts/deploy-lib.mjs scripts/verify.mjs`
- 全量门禁 `npm run verify`；UI E2E 位于 `test/admin-providers.e2e.mjs`，已覆盖 `GET /v1/models` mock 的 success/empty/401/429/5xx/malformed/timeout、未保存草稿直接拉取/测试/再保存、loading/error+retry/搜索选择/手动输入/连接字段失效/本地 429 Retry-After/旧响应丢弃/无 key 或上游正文泄漏，并更新 `test-results/admin-providers/desktop-1440.png`、`mobile-390.png`。

## 6. 依赖、共享文件与后续 issue

- 依赖 #43 设计文档；无实现依赖。已作为 #47 的接口契约落地。
- 共享文件：
  - `go/internal/admin/handler.go`（路由/方法解析/limiter）、`providers.go`（`runProviderModels`/分类）、`config.go`（timeout/常量/响应类型）、`admin/*_test.go`。
  - `go/internal/provider/validate.go`（如抽 `ModelsURL` helper；不改已有校验语义）、`provider/*_test.go`。
  - `go/internal/app/app.go`（仅如注入 limiter/timeout 需要）、`docs/http-api.md`、`docs/configuration.md`、`docs/architecture.md`、`docs/testing.md`、`SPEC.md`、`README.md`。
- #47（Admin UI）已消费本接口；#48（公网 UI）与 #44/#45 均无代码依赖；文档由 #43 先约定章节。

## 7. 实现参数（已按 Owner 方案落实）
- 复用 `testLimiter`：模型拉取与单 Provider 测试/整链测试共享 10/IP/min + 30 global/min；超限返回 `429 RATE_LIMITED`（`category:"rate_limit"`）+ `Retry-After`。
- 模型列表不额外设置数量硬上限：仅受 1 MiB 响应上限与模型 ID 200 rune 过滤约束，不任意截断。
- 模型列表仅存在响应中，不做服务端缓存、不写 ProviderStore/revision。#47 UI 可直接使用未保存草稿拉取/测试，确认后再保存；切换 Provider/重载/退出/编辑连接字段时清空列表，成功后可搜索选择并保留手动输入。
