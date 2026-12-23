# HTTP API

本文描述当前 Go 服务（`go/cmd/xpostd`）的 HTTP 接口。

## 约定

- 默认监听 `:3000`（`PORT`，`cmd/xpostd` 绑定所有接口；本机通过 `http://127.0.0.1:3000` 访问）。Go 服务不读取 `HOST`。
- 普通响应为 UTF-8；错误响应统一：

```json
{ "error": { "code": "INVALID_URL", "message": "无法识别推文链接" } }
```

- Admin API 使用另一套错误结构（含 `category`、`durationMs`、可选 `problems`），见[管理页与管理 API](#管理页与管理-apiadmin)。
- 普通 API 不使用 cookie/会话（Admin 除外）；所有推文、翻译、卡片和 Trace 缓存都在进程内存中，重启/部署即清空，没有磁盘卡片缓存。
- 客户端 IP 仅在 socket 对端属于 `TRUSTED_PROXIES`（默认 loopback）时解析 `X-Forwarded-For`：从右向左跳过可信代理，取首个不可信跳并校验/规范化 IP；非法头回退 socket 地址。Go 没有全局关闭限流的开关；业务限流只在 `/api/tweet` 与 Admin，另有全局有界并发准入。

## 路由表

`GET` 路由同时接受 `HEAD`（Go 1.22 ServeMux 行为）。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/health` | 存活/就绪/降级状态、webhook、部署日志和队列深度 |
| GET | `/metrics` | Prometheus 文本指标 |
| GET | `/api/version` | `version`、`build`、`startedAt`、`runtime` |
| GET | `/api/trace/{id}` | 按 8 位追踪码查询解析事件与 Telegram 调用摘要 |
| GET | `/api/tweet?url=…&quick=1` | 推文/文章 JSON；支持 `refresh`、线程视图参数、ETag |
| GET/HEAD | `/api/card/{id}` | 导出卡 PNG；支持 `cover`、`telegram=album`、`noFold`、`panel=link`、线程视图参数 |
| POST | `/api/card/{id}` | 已关闭（`404`）；卡片只能由服务端渲染 |
| GET/HEAD | `/api/img?u=<url>`（及 `/api/img/{name}`） | HTTPS 图片代理（无内存缓存、无占位图） |
| GET/HEAD | `/api/video?u=<url>`（及 `/api/video/{name}`） | 视频代理，透传 Range/206 |
| GET/HEAD | `/api/hls?u=<url>` | HLS m3u8 拉取与地址重写 |
| POST | `/tg/webhook` | Telegram webhook；校验 `x-telegram-bot-api-secret-token` |
| GET | `/`, `/status/{id}`, `/{user}/status/{id}`, `/i/article/{id}`, `/favicon.ico` | 页面壳、静态资源与 OG 直出 |
| GET/HEAD | `/admin/providers`（及 `/admin/providers/`） | AI Provider 独立管理页外壳（公开可加载登录壳、无 Provider 数据、`noindex,nofollow`；未配置管理员口令时提示未启用） |
| GET/HEAD | `/admin/providers.js`, `/admin/providers.css` | 管理页静态资源（`no-cache`、`noindex,nofollow`、`nosniff`） |
| GET | `/admin/api/session`, `/admin/api/providers` | Admin 会话与 Provider 配置（见下） |
| POST | `/admin/api/login`, `/admin/api/logout`, `/admin/api/providers/{id}/test`, `/admin/api/providers/{id}/models`, `/admin/api/chain/test` | Admin 登录、测试与模型拉取接口 |
| PUT | `/admin/api/providers` | 保存 Provider 配置（revision/If-Match） |

路径中的 `{name}` 变体为历史链接兼容，处理器仍只读取查询参数 `u`。

## `/api/health`

返回 HTTP 200，字段：

| 字段 | 说明 |
| --- | --- |
| `ok` | 始终 `true`（只要 HTTP 处理器可响应即存活） |
| `name` | `"XPost"` |
| `uptime` | 自进程启动的秒数 |
| `build` | 当前构建号 |
| `cardReady` | 服务端卡片渲染器是否就绪（字体可加载） |
| `ready` | 当前等于 `cardReady`（核心导出/OG 能力就绪） |
| `degraded` | `degradedReasons` 非空时为 `true` |
| `degradedReasons` | 数组，可能含 `card_not_ready`、`telegram_webhook_failed`、`telegram_webhook_error`、`telegram_guest_failed`、`telegram_guest_disabled`、`deploy_log_failed` |
| `deployLog` | 部署日志发送状态：`skipped`、`skipped: already sent`、`sending`、`sent`、`waiting for public base`、`failed: ...`、`unknown` |
| `telegramWebhook` | webhook 配置状态：`disabled`、`set failed: ...`、`set ok; info failed: ...`、`url=... pending=... last_error=...`、`unknown` |
| `telegramGuest` | Guest Mode 能力状态：`unknown`（未配置/尚未核对）、`enabled`（启动 `getMe` 预检返回 `supports_guest_queries=true`，或 `setMySettings` 成功且后续能力核对未返回 `false`；`getMe` 失败仍保留 `enabled`）、`failed`（启用调用失败，例如 Bot 未绑定 active 且未封禁的 Fragment 用户名导致 `setMySettings` 返回 400；启动告警记录脱敏 API `status`/`description`）、`disabled`（`TELEGRAM_GUEST_QUERIES` 显式关闭，或启用后 `getMe` 返回 `false`） |
| `updateQueue`、`inlineQueue`、`chosenQueue`、`guestQueue`、`fyTranslateQueue` | 五个 Telegram 更新队列当前等待深度（guest 独立 2 workers / 32 容量） |

降级判断：

- 卡片渲染器不可用 → `card_not_ready`。
- webhook 状态以 `set failed` 或 `set ok; info failed` 开头 → `telegram_webhook_failed`。
- webhook 状态中 `last_error=` 后非 `none`、非空且非 `<nil>` → `telegram_webhook_error`；`last_error_message` 缺失或为空时状态记为 `last_error=none`，不算降级。
- 部署日志状态以 `failed` 开头 → `deploy_log_failed`；`disabled`/`skipped` 等显式未配置状态不算降级。
- Guest Mode 启用调用（`setMySettings`）失败 → `telegram_guest_failed`（`telegramGuest=failed`），告警记录脱敏摘要（`api_error status=<status> description=<sanitized>` 或 `outcome=<...>`，不含 token/URL/裸 query id/用户内容）；常见原因为 Bot 未绑定 active 且未封禁的 Fragment 用户名（fragment.com 获取/分配给 Bot，可能一次性费用），此时 BotFather 与 `setMySettings` 均会返回“Guest Mode requires an active, unbanned Fragment username assigned to this bot.”，但不影响 inline/member/其他功能且 `ready` 不变；绑定后重启/重新部署（或手动开启后重启）触发检测，替代方案为 inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或拉群并关闭隐私模式/设为管理员后用 member 回复触发。`getMe` 预检为 `true` 时直接 `enabled` 且不调用 `setMySettings`；启用成功但复核 `getMe.supports_guest_queries=false` → `telegram_guest_disabled`（`telegramGuest=disabled`）；`getMe` 调用失败只写告警、不改变已启用状态，也不降级。`TELEGRAM_GUEST_QUERIES` 显式关闭时 `telegramGuest=disabled` 不算降级。`ready` 仍只由 `cardReady` 决定。

## `/metrics`

Prometheus 文本（`text/plain; version=0.0.4`）。固定 label 组合始终输出（含 0）；翻译 Provider 按错误类别的序列在首次失败后出现，label 集合固定有界：

- 更新队列：`xpost_updates_queued_total`、`xpost_updates_dropped_total`、`xpost_updates_done_total`、`xpost_updates_failed_total`、`xpost_updates_in_flight`、`xpost_webhook_queue_depth`、`xpost_inline_queue_depth`、`xpost_chosen_queue_depth`、`xpost_guest_queue_depth`、`xpost_fy_translate_queue_depth`
- 卡片渲染：`xpost_cards_queued_total`、`xpost_card_wait_timeouts_total`、`xpost_cards_active`、`xpost_cards_done_total`、`xpost_cards_failed_total`
- 上游失败：`xpost_upstream_failures_total{op,reason}`（`op=status|article`，`reason=not_found|timeout|canceled|error`）
- 翻译失败：`xpost_translate_failures_total{stage,reason}`（`stage=tweet|quote|article`，`reason` 同上）
- 翻译 Provider 回退：`xpost_translate_attempts_total`、`xpost_translate_success_total`、`xpost_translate_provider_failures_total`、`xpost_translate_fallbacks_total`、`xpost_translate_cooldown_skips_total`，以及按有界错误类别输出的 `xpost_translate_provider_failures_by_class_total{error_class}`（`timeout|canceled|network|rate_limited|auth|client_error|server_error|invalid_output|invalid_response|other`）。

## `/api/version`

返回 `{ok:true, name:"XPost", version, build, startedAt, runtime}`；`startedAt` 为 UTC RFC3339Nano，`runtime` 为 Go 运行时版本。

## `/api/tweet`

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `url` | 是 | 完整 URL/路径（`/user/status/{id}`、`/i/article/{id}`）或纯数字 ID（5 位以上） |
| `quick` | 否 | `1` 时返回基础数据；需要翻译/父帖/引用或仅译文文章时带 `translationPending:true`，并后台启动完整补全（同 trace，2 分钟独立预算） |
| `refresh` | 否 | `1`/`true`/`yes`/`on` 时先使该帖 Base/Full 缓存（`Service.Invalidate`）和该帖所有卡片缓存失效再解析 |
| `f`/`noFather` | 否 | 隐藏父帖；也支持 `flags` 中包含 `f` |
| `s`/`noSon` | 否 | 隐藏引用子帖；也支持 `flags` 中包含 `s` |
| `t`/`translationOnly` | 否 | 仅译文视图；也支持 `flags` 中包含 `t` |

行为：

- 200 响应带 `x-trace-id`（本次解析追踪码）、`ETag`（响应体 sha256 的引号十六进制）、`Cache-Control: no-cache`、`X-Content-Type-Options: nosniff`；`If-None-Match` 与 ETag 精确匹配时返回 `304`。
- `quick=1`：读取 Base 缓存（必要时抓取上游），应用线程视图；`translationPending` 的条件见上。
- 非 quick：等待 `Full` 完整解析（默认 90s 总预算），包含正文/引用翻译、引用链（最多 3 层）和父帖链（最多 6 层）；仅译文文章请求最多再等 25s 文章翻译。
- `standalone` 表示源帖无父帖和引用；线程隐藏参数不改变该字段。
- 错误：空/无效 URL → `400 INVALID_URL`；推文不存在/不可见 → `404 TWEET_NOT_FOUND`；解析超时 → `504 TWEET_TIMEOUT`；上游失败 → `502 TWEET_FAILED`；编码失败 → `500 ENCODE_FAILED`。
- 每 IP 令牌桶限流：桶容量 60，补充速率 120 次/分钟；超限返回 `429 RATE_LIMITED` + `Retry-After`。

```bash
curl -s 'http://127.0.0.1:3000/api/tweet?quick=1&url=%2Falice%2Fstatus%2F123'
```

## `/api/card/{id}`

`id` 必须是 1–20 位数字，否则 `404 NOT_FOUND`。

### GET/HEAD

查询参数：

- 线程视图：`f`/`noFather`、`s`/`noSon`、`t`/`translationOnly`、`flags=fst`（与 `/api/tweet` 一致）。
- `cover=1`：返回顶部封面（裁剪顶部 1080×566 区域并底部渐隐）；生成失败时回退完整卡片。
- `telegram=album`：Telegram 折叠回复专用卡；`noFold=1` 选择 `telegram=album&noFold=1` 变体。Telegram 卡片（折叠/无折叠）与网页/OG 默认卡分开缓存。
- `panel=link`：返回链接面板卡，不解析截图/文章；`root=<id>` 可选且只能一个数字 ID（仅作缓存线索，不会因此抓取 root）；`panel=link` 不允许带 `cover` 参数，否则 `400 INVALID_CARD_OPTIONS`；`root` 非法返回 `400 INVALID_ROOT`。

行为：

- 缓存键为 `id` + 线程 flags + 卡片策略（web / `#tg` / `#tg-nofold` / `#link-panel`）。
- 服务端兜底卡片为 1080px 宽、动态高度 ≤6000px；超过高度或 PNG 体积上限（1,500,000 字节）时整体缩放，不裁切/不补边。纯图片帖（无父帖/引用/附加块且媒体总数 ≤3）按原顺序等比横排原图；独立帖媒体总数 >3（照片/视频/GIF 混合，无论有无正文/投票/文章/外链卡/社区笔记/敏感标记）时卡片不画媒体，只按类型提示查看折叠回复或原帖；含父帖/引用的多图不在卡片重复展示。`telegram=album` 折叠卡与网页/OG 卡分别应用无重复规则。
- 同键单飞渲染；渲染任务从首个调用者取消中分离（`context.WithoutCancel`）但有 `CARD_TIMEOUT_MS`（默认 25s）总预算；首次调用取消时后台任务仍会清理并释放。单飞等待者也受自身 25s 预算限制。
- 服务端 Canvas 最多 2 路并发（槽位等待同样受请求预算限制）；渲染失败写 5 分钟短期冷却（最多 500 条），避免重复慢失败（`linkPanel` 不写冷却）。
- 内存缓存 TTL 30 分钟，按条数和字节双重上限：普通/Telegram 卡 100 条/64 MiB，封面 100 条/16 MiB，链接面板 100 条/16 MiB。没有磁盘缓存；`refresh=1` 的 `/api/tweet` 会清除该帖对应缓存。
- 响应头：`Content-Type`、`Content-Length`、`X-Content-Type-Options: nosniff`、`Cache-Control: public, max-age=300`、`ETag`（图片 sha256 前 8 字节十六进制）；`If-None-Match` 匹配返回 `304`。
- 正式卡使用部分解析结果（如主帖翻译失败）或回退到 quick 时，卡片及封面仍返回图片，但不写入图片缓存，响应 `Cache-Control: no-store`，不发 `ETag`、不返回 `304`。独立请求的 `thumb=1` 预览仍按自己的缓存键缓存。
- 错误：`404 CARD_NOT_FOUND`（推文不存在/不可见或链接面板正文无可用 LinkCard）、`502 CARD_FAILED`、`503 CARD_CANCELED` / `503 BUSY`（单飞准入队列满，`Retry-After: 1`）、`504 CARD_TIMEOUT`。

### POST 上传（已关闭）

- 为防止未鉴权客户端伪造 `Origin` 写入共享 Web/OG 卡片缓存，`POST /api/card/{id}` 不再注册，返回 `404`；网页导出只在浏览器本地生成/下载，OG 与富文本统一使用服务端渲染卡。

## 媒体代理

媒体客户端限制：只允许 HTTPS；主机必须匹配 `IMAGE_PROXY_HOSTS`（默认见配置）或子域；重定向上限 4 次且必须保持 HTTPS 与白名单主机。图片/视频/卡片请求不经过业务限流（Telegram 会直接抓取这些 URL）。

### `/api/img`

- `u` 缺失/非 HTTPS/缺少主机 → `400 BAD_REQUEST`；主机不允许 → `403 FORBIDDEN`。
- 依次请求原 URL（若为 `i.ytimg.com` 的 `/maxresdefault.jpg`，再尝试同目录 `mqdefault.jpg`）；每个候选最多 2 次尝试（网络错误、5xx、读取失败或超过 8 MiB 会重试；4xx 或类型不符直接放弃该候选；带 `page` 时解码/切片失败直接返回 502，不再重试）；单个上游读取上限 8 MiB（`maxImageBytes`）；仅接受 `image/png`、`image/jpeg`、`image/jpg`、`image/gif`、`image/webp`、`image/avif`。
- 无内存缓存、无占位图；成功直接转发原字节，响应 `Cache-Control: public, max-age=604800, immutable`、`Content-Length`、`X-Content-Type-Options: nosniff`。全局图片并发准入 16；带 `page` 解码前先校验单边 ≤20000、总像素 ≤32MP（`imageutil`），超限返回 502 不重试。
- 可选旧版 `page` 参数（1 起）：按 1.8:1 高度（`ceil(5*h/(9*w))` 页）把高图切成互不重叠的等高片；JPEG 切片重编码为 JPEG(q90)，其余编码为 PNG；非法/越界页返回 `404 NOT_FOUND` 且 `Cache-Control: no-store`；`page` 未给时转发完整图片。
- 上游失败：超时（上游 504 或客户端超时）返回 `504 IMAGE_TIMEOUT`，其他返回 `502 IMAGE_UPSTREAM_FAILED`，均 `Cache-Control: no-store`。`UpstreamClient` 总超时默认 15s。并发图片队列满返回 `503 BUSY`。

### `/api/video`

- `u` 非 HTTPS 或主机不允许 → `403 FORBIDDEN`；转发客户端 `Range` 请求头。
- 使用独立流式 client：无总请求超时，保留拨号 5s、TLS 8s、响应头 10s 和请求上下文取消；仅接受上游 `200`/`206`，其他上游状态返回 `502 UPSTREAM_ERROR`。
- 转发 `Content-Type`、`Content-Length`、`Content-Range`、`Accept-Ranges`、`ETag`；响应 `Cache-Control: public, max-age=86400`；透传状态码（200/206）并复制正文（HEAD 不写正文）。

### `/api/hls`

- `u` 非 HTTPS 或主机不允许 → `403 FORBIDDEN`；处理器上下文超时 30s，但复用 `s.cfg.UpstreamClient`（生产默认总超时 15s），默认实际上限 15s；响应最多 2 MiB。若需 30s 应单独配置 client。
- 将 m3u8 中非注释行及 `URI="..."` 中的 HTTPS 相对/绝对地址解析后重写为 `/api/hls?u=<urlencoded>`；非 2xx 或超限返回 `502 UPSTREAM_ERROR`。
- 响应 `Content-Type: application/vnd.apple.mpegurl`、`Cache-Control: no-store`；支持 HEAD。

## `/api/trace/{id}`

- `id` 为 8 位 Crockford 风格 base32（字母表 `0123456789ABCDEFGHJKMNPQRSTVWXYZ`，不含 `I/L/O/U`）。同一解析的 inline、chosen、编辑和日志共用该 id；网页 `/api/tweet` 在响应头 `x-trace-id` 返回。
- 仅在进程内存保存最近 400 条 trace、每条最多 128 个事件（环形覆盖）；单条事件 `detail` 超过 600 字符会截断并加 `…`。重启、淘汰或不存在返回 `404 NOT_FOUND`；响应 `Cache-Control: no-store`。
- 响应 JSON：`{"id":..., "events":[...], "summary":{...}}`。
- `events` 按 `seq` 升序；字段：`seq`、`at`、`stage`、`detail`，Telegram 事件带 `bot`（`bot_start`/`bot_finish`）。`bot` 字段含 `call`（起始事件 `seq`）、`method`、`action`、`kind`、`target`、`percent`（可选）、`status`、`duration_ms`、`outcome`。`private` 事件在公开查询时清空 `detail`。
- `summary` 分组：`inline_answer`、`send`、`edit`、`ack`、`other`；每组含 `attempts`、`success`、`failed`、`not_modified`。每次重试都算一次 `attempts`；超时后无法确定 Telegram 是否应用了操作。
- 常见 stage：`web-parse`、`refresh`、`base`、`language`、`translate`、`full`、`background-full`、`lookup`、`parse`、`send`、`progress`、`rich`、`reassert`、`bot_start`/`bot_finish`，以及上游 `upstream-request`/`upstream-hedge`/`upstream-fallback`/`upstream-status`/`upstream-article`。上游 trace 不记录 URL、查询串、key、正文或文章 id；`attempts` 在每次实际 `HTTPClient.Do` 前累加，包含 hedge/备用域/重试及 quote 补全。
- Provider 翻译的 `translate` 事件按每次尝试格式化为 `group_id/group_name/provider_id/provider_name/attempt/max_attempts/error_class/error_detail/duration_ms/outcome/fallback`（通过/失败与是否已回退）；`error_detail` 为安全摘要（如 `http_status=503`、`validation=not_chinese`、`invalid_response`、`timeout`、`canceled`、`network`）；全链失败追加 `outcome=all_providers_failed` 摘要。事件不包含翻译原文、API key、URL 查询串或上游响应正文；Provider 名与摘要经快照密钥脱敏。
- 翻译输出校验诊断（#84）：拒绝时另记 `translate` 事件 `output_rejected code=<安全原因码> source_runes=… output_runes=… han=… need_han=… urls=…`；原因码为固定标签（`empty_translation`、`prompt_echo`、`translation_too_long`、`not_chinese`、`missing_url_placeholder`、`duplicate_url_placeholder`、`unexpected_url_placeholder`、`output_truncated` 等）。只包含原因码与计数，不记录译文/原文正文、URL 或密钥。
- 排查进度回退：找 `kind=final_rich` 或 `card` 的成功响应，再看同目标是否有更晚的 edit/placeholder/progress；接口无法得知客户端呈现顺序。

## `/tg/webhook`

- 必须配置 `TELEGRAM_BOT_TOKEN`；头部 `x-telegram-bot-api-secret-token` 必须等于 `sha256(TELEGRAM_BOT_TOKEN)`（十六进制小写）；缺失/不匹配/未配置 token 返回 `401 UNAUTHORIZED`。
- 最多读取 1 MiB 请求体，JSON 解析失败返回 `400 BAD_REQUEST`。按 update 类型入队：
  - `inline_query`、`callback_query` → 快速队列（4 workers / 64 容量）
  - 非文本翻译的 `chosen_inline_result` → chosen 队列（2 workers / 32 容量）
  - 文本翻译的 `chosen_inline_result`（`result_id` 以 `xpost-t` 开头，或 `query` 以 `fy` 开头）→ 独立 `fyTranslate` 队列（默认 2 workers / 32 容量，环境变量可调）
  - `guest_message` → 独立 `guest` 队列（2 workers / 32 容量）
  - `message` 及其它 → 普通队列（4 workers / 64 容量）
- 入队成功立即返回 `200` 文本 `ok`；队列满返回 `503 BUSY` + `Retry-After: 1`（让 Telegram 重试），不吞掉更新。worker 同步执行单条 update，兜底 240s 截止时间并捕获 panic。
- 同一 `update_id`、同一用户消息（`chat_id:message_id`）及 guest/member 共享触发键（`message:<chat.id>:<message_id>`）有内存去重，避免 Telegram 重试或 member/guest 双路径产生重复占位/结果；同一 `guest_query_id` 只允许进入一次 `answerGuestQuery`。

支持的 update 行为：

- `inline_query`：X 链接解析候选立即返回进度候选（12% 进度条 + `via` 灰色 footer + 追踪码），不等待上游解析；候选临时附带 url 按钮「查看原帖」，用于让 Telegram 在选中后提供 `inline_message_id`。状态类候选的 `thumbnail_url` 使用独立 `thumb=1` quick 卡 URL（与正式 `?telegram=album` 卡 URL/缓存隔离，避免未翻译 quick 卡污染正式卡）；最终 Rich 消息仍引用正式卡 URL，并在成功后约 2 秒触发一次 distinct reassert 以防客户端停在 12% 占位：只在 `<footer>` 内容开头插入不可见零宽标记（不改任何卡片/媒体 URL，不触发图片重载，footer 的 `via`/追踪码/链接仍可复制；无 footer 不 reassert），`-p` photo 只做最终一次 photo edit、不做延迟 reassert。查询 ≥256 字符时返回「评论过长」提示候选并提示缩短后重发；非 X 无效查询与空查询进入文本翻译用法提示（不再返回空结果）。
- `inline_query` 文本翻译（混合触发）：显式 `fy` 前缀（大小写不敏感，边界 `fy` 后需空白或结束）始终走文本翻译（含 `fy https://...` / `fy -T ...`）；未带 `fy` 时先复用 X 查询解析（`-T`/`-P`/`-f`/`-s`/`-r`、可组合、可前置/后置、纯数字 ID、article 链接），解析成功走原 X 卡片候选；其余非空 query 作为文本自动翻译（保留内部空白/换行，仅去外层空白）。立即返回固定「翻译为中文」占位候选 + 临时 noop 键盘（`fy:noop`），不调用翻译 Provider、不生成导出卡；空 query 返回用法提示，整条 query ≥256 字符返回缩短提示（含私聊发送/转发/回复 `/fy` 引导），超过 per-user 限流（默认 6/分钟）返回限流提示候选。
- `chosen_inline_result`：X 结果自动开始解析并进入 chosen 队列；选中后无需点击按钮。临时「查看原帖」按钮由首次内容编辑携带的空 `reply_markup` 一并清除（不再单独发起清键盘请求）；解析慢时先更新进度，最终写入 Rich Message；快速命中直接写最终结果。文本翻译结果（`result_id` 以 `xpost-t` 开头）在独立 `fyTranslate` 队列中重新校验 query 边界/hash/长度（有 `fy` 前缀则去掉前缀，无前缀则整段 trim，且必须是无效 X 查询），伪造 hash/串 query 忽略；再调用现有 Translator；成功样式按原文估算显示行数切换：≤5 行为样式 C（`<p><b>译文</b></p>` + 译文 + `<hr/>` + `<p><b>原文</b></p>` + 原文），>5 行为样式 B（译文直接显示、无“译文”标签，原文折叠为 `<details><summary>原文（<源语言>）</summary>`，源语言按原文检测本地写法，无法判定时为 `原文`）；原文=译文只显示一份；无导出卡、无 via、成功无 #trace；Rich 被拒降级纯文本（短 `译文：`/`原文：`，长 `原文（<源语言>）：`），失败/限流为固定错误 + #trace（不泄露原文/key）。重复/过期结果有去重。
- `callback_query`：先 `answerCallbackQuery`；支持旧消息按钮恢复（含追问评论 token），使用 quiet 模式直接写最终结果；非法或无 `inline_message_id` 忽略。
- `message`：`/start`、`/help`（含 `/start@bot`、`/help@bot`）返回使用说明；私聊中有效 X 查询（链接/参数前置参数/纯数字 ID/article 链接，`-f`/`-s`/`-t`/`-T`/`-p`/`-r`）仍走普通解析流程（先发 12% 占位再解析并更新为 Rich Message；链接后的文字仍作为评论；解析失败发送带追踪码的错误消息）；私聊中非命令、非有效 X 查询的文本/转发消息/带 caption 媒体消息自动翻译：先回复触发消息发送 rich 12% 占位，译完编辑为最终翻译样式（rich 被拒降级 plain，清空键盘），失败/限流/Translator 不可用给简短脱敏回复；输入上限 text ≤4096 / caption ≤1024 rune；同一消息去重。群组普通消息不自动翻译。
- 群组与私聊 `/fy` 回复翻译：仅显式回复某条消息并发送 `/fy`（或 `/fy@botusername`，大小写不敏感且需匹配本 Bot）时翻译被回复消息的 `text` 或 `caption`；被回复消息无文本/caption 时回复简短提示；非回复 `/fy` 忽略；与既有 help、X 回复触发、unsupported reply 及媒体/转发拒绝逻辑互不影响。
- Member 回复触发（`message`）：Bot 在群内时，群/超级群必须显式 @BOT（`mention`/`text_mention`/`bot_command` 实体按 UTF-16 offset/length 解析；bot username 通过 `getMe` 缓存或 `TELEGRAM_BOT_USERNAME` 覆盖），私聊可省略 @。仅当被回复消息是纯文字且恰好一个受支持 X 链接（`x.com`/`twitter.com` 及 `www.`/`mobile.`，路径 `/<user>/status/<digits>`、`/status/<digits>`、`/i/status/<digits>`、`/i/article/<digits>`，剥离 tracking query）时复用现有 Resolve/deliver/翻译/卡片流程。非 X/空文本/多链接/不支持域或路径、任意媒体或 caption、相册、转发/频道/匿名、服务消息、`external_reply`、机器人消息或机器人富文本目标统一回复固定错误文本 `暂不支持该消息。请回复一条包含单个 X 链接的纯文字消息，并 @我。`（禁用 link preview，不含原文/链接/via/#trace）；拒绝路径不调用 Service/Upstream/Translator/Card/Cache、不写业务 trace，仅保留最小去重与传输日志。非回复 service update 忽略；不扩展 `channel_post`；机器人富文本消息不再进入评论重渲染或删除流程；群无 @BOT 回复忽略（触发消息自身含直接 X 链接/纯 ID 时仍按既有直接解析）。
- `guest_message`（Telegram Guest Mode）：Bot 不在群内时仍可在非 secret 私聊/群/超级群被显式 @BOT 回复触发（content protection 群不会产生 guest 事件）。触发与拒绝规则同 member 路径（触发消息显式 @BOT，被回复消息为同聊天纯文字且恰好一个受支持 X 链接；不带 flags/评论）；`from.is_bot`、空 `guest_query_id` 或禁用 `TELEGRAM_GUEST_QUERIES` 时忽略。拒绝路径只调用一次 `answerGuestQuery` 返回纯文本固定错误（无原文/链接/via/#trace、禁用预览、不建业务 trace、不调用 Service/Upstream/Translator/Card/缓存/下载）；支持路径只调用一次 `answerGuestQuery` 返回最小纯文本 `InlineQueryResultArticle` 占位，再用返回的 `inline_message_id` 通过现有 `deliver` 编辑进度/Rich/卡片/翻译/失败 `#trace`，最终样式与 inline 一致；`answerGuestQuery` 失败/超时/过期/缺少 `inline_message_id` 时不重试、不二次 answer、不向 guest `chat.id` 调用 `sendMessage`/`sendRichMessage`/`sendPhoto`。`answerGuestQuery` 及 guest 目标审计只记 HMAC 指纹与分类，不记录裸 `guest_query_id`/`inline_message_id`/原文。
- 启动能力与订阅：Go 应用启动的 `SetWebhook` 默认在 `allowed_updates` 中包含 `guest_message`，`TELEGRAM_GUEST_QUERIES` 关闭时省略；部署脚本当前始终包含 `guest_message`，最终订阅以 `getWebhookInfo` 为准；opt-out 时 `Handle` 会忽略 guest 更新。启动在 webhook 设置成功后先以独立 `getMe` 预检 `supports_guest_queries`（不受 `TELEGRAM_BOT_USERNAME` 覆盖或 mention 缓存影响）：为 `true` 直接 `telegramGuest=enabled`，不调用 `setMySettings`；否则调用 `setMySettings({"supports_guest_queries": true})` 并在成功后再次 `getMe` 核对。Guest Mode 要求 Bot 绑定 active 且未封禁的 Fragment 用户名（fragment.com 获取/分配给 Bot，可能一次性费用）：未绑定时 `setMySettings` 400、BotFather 同样返回“Guest Mode requires an active, unbanned Fragment username assigned to this bot.”，`setMySettings` 失败只告警并在 `/api/health` 体现 `telegramGuest=failed` / `telegram_guest_failed`（告警带脱敏 API `status`/`description`，不记录 token/URL/裸 query id/用户内容），不阻塞 webhook/inline/member，不改变 `ready`；绑定后可在 BotFather Mini App → Bot Settings → Guest Mode 开启，或重启/重新部署触发启动 `getMe`/`setMySettings` 检测（手动开启后也需重启）。再次 `getMe` 失败保留已启用状态，返回 `false` 记为 `disabled` / `telegram_guest_disabled`。替代方案：inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。

## 帖子和文章页面

- 浏览器/非机器人 UA：返回 `public/tweet.html` 壳（`Cache-Control: no-cache`，替换 `__BUILD__` 为构建号）；页面 `tweet.js` 通过 `/api/tweet?quick=1` 再取完整数据。
- 公网页面固定 only-dark（`color-scheme: only dark`，无浅色分支或主题切换），保留现有布局、媒体、二维码、查看器与导出行为（#48 已实现，详见 `docs/design/ui-read-frog-alignment.md` 与 `docs/testing.md`）。
- 机器人 UA（`bot|crawler|spider|slurp|embed|preview|telegram|twitter|facebook|discord|whatsapp|slack|linkedin|meta-externalagent|curl|wget|python-requests|java|okhttp|go-http`）：`/{user}/status/{id}` 与 `/status/{id}` 最多等待 8s 完整数据，失败回退 Base；输出 OG/Twitter Card/meta HTML。`og:image` 固定指向 `<PUBLIC_ASSET_BASE>/api/card/{id}`（不优先取首图/头像），description 取译文否则原文并截断 180 字，canonical 为 `https://x.com/<user>/status/{id}`。推文不存在/不可见返回 404 纯文本；其他失败返回无 OG 的页面壳（200）。
- `/i/article/{id}`：浏览器返回页面壳；机器人先解析文章到承载帖（最多 8s），失败返回 404 纯文本；成功时若文章有标题则使用文章标题/摘要 OG，canonical 为 `https://x.com/i/article/{id}`，`og:image` 同样指向导出卡。不发 Telegraph 页面，长文章 teaser 在 Telegram Rich Message 内折叠展示并链接回 x.com 文章。
- `GET /api/health`、`/api/version` 返回实时状态；`/api/trace/{id}` 显式设置 `Cache-Control: no-store`。

## 静态资源与路径安全

- 服务器在 `PUBLIC_DIR` 下解析静态文件：路径经 `filepath.Clean` 收敛到目录内，目录映射到 `index.html`；清理后若仍含 `..` 返回 400；不存在返回 `404 NOT_FOUND` 或 Go 默认文本；不提供目录列表。
- 缓存头：`.html`、`.js`、`.css`、`.mjs` 为 `Cache-Control: no-cache`；图片/字体（`.png/.jpg/.jpeg/.webp/.svg/.ico/.woff2`）为 `Cache-Control: public, max-age=604800`；均带 `X-Content-Type-Options: nosniff`。HTML 渲染时把 `__BUILD__` 替换为经字符集白名单校验的 `BUILD`（非法值回退 `dev`，并再次 HTML 转义）。
- 没有独立的 `/assets/*` 特殊路由；能否访问取决于 `PUBLIC_DIR` 内文件。

## 限流汇总（Go）

| Scope | 限制 | 触发点 |
| --- | --- | --- |
| 推文读取 | 60 桶容量，120 次/分钟补充 | `GET /api/tweet`（按 IP） |
| 卡片 POST | 关闭 | `POST /api/card/{id}` 返回 `404`，禁止写共享缓存 |
| Admin 登录 | 5 次/5 分钟/IP，20 次/5 分钟全局 | `POST /admin/api/login` |
| Admin Provider/Chain 测试与模型拉取 | 10 次/分钟/IP，30 次/分钟全局（共享配额） | `POST /admin/api/providers/{id}/test`、`POST /admin/api/providers/{id}/models`、`POST /admin/api/chain/test` |
| 文本翻译（inline / 私聊 / 群组 `/fy`） | 默认 6 次/分钟/Telegram 用户（`from.id`） | `chosen_inline_result` 及翻译消息（inline 预览只检查不消费；`TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN` 可调） |

HTTP API 超限统一返回 `429 RATE_LIMITED` + `Retry-After`（单位秒，至少 1）；Telegram 文本翻译（inline/私聊/群组 `/fy`）超限按上文返回固定提示/脱敏回复，不调用 Provider。`/api/card` GET、`/api/img`、`/api/video`、`/api/hls` 故意不做业务 429 限流，避免 Telegram 抓取媒体时被 429 丢弃；但它们共享有界并准入（解析 64、单飞 32、图片 16、视频 8），满时返回 `503 BUSY` + `Retry-After: 1`。

## 管理页与管理 API（`/admin/*`）

`/admin/providers`（及尾斜杠）由 app 层在 Admin handler 之前处理，返回独立管理页外壳；`/admin/providers.js`、`/admin/providers.css` 从 `PUBLIC_DIR` 静态提供并带 `noindex,nofollow`。其余 `/admin`、`/admin/`、未知路径与 `/admin/api/*` 走 Admin handler。管理页不挂首页/解析页导航，但知道 URL 可以加载无数据的登录壳。

### 开关与安全

- 环境变量 `ADMIN_PASSWORD` 未设置或仅空白时：`/admin/providers` 管理页外壳仍返回 200（只含登录壳与“管理功能未启用（未配置管理员口令）”提示，不含 Provider 数据），`/admin/providers.js`/`.css` 可加载；所有 `/admin/api/*` 与 `/admin`、`/admin/`、未知 `/admin/*` 返回 `404 NOT_FOUND`（API 错误体，`category=not_found`），并且不打开 Provider 存储。页面 JS 调用 `/admin/api/session` 收到 404 后停留在登录壳并显示未启用提示。
- Admin API 响应都带：`Cache-Control: no-store`、`X-Frame-Options: DENY`、`Content-Security-Policy: default-src 'self'; frame-ancestors 'none'`、`X-Content-Type-Options: nosniff`、`X-Robots-Tag: noindex, nofollow`、`Referrer-Policy: no-referrer`；不输出 CORS 允许头。
- 管理页 HTML 响应单独设置：`Cache-Control: no-cache`、`X-Robots-Tag: noindex, nofollow`、`X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`、`Content-Security-Policy: default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'`。管理页路由只接受 GET/HEAD（其它方法 405 + `Allow: GET, HEAD`）；`PUBLIC_DIR` 为空或缺少 `admin/providers.html` 返回 404 JSON。
- 错误结构：

```json
{
  "error": {
    "code": "INVALID_CONFIG",
    "category": "validation",
    "durationMs": 1,
    "problems": ["providers[0].model is required (1-200 chars, no control characters)"]
  }
}
```

- 会话：内存保存最多 32 个，TTL 12 小时，创建时淘汰过期/最旧会话；登录会删除旧会话并轮换 session 与 CSRF。Cookie `admin_session`、`admin_csrf`：`Path=/admin`、`HttpOnly`、`SameSite=Strict`、`Max-Age=43200`；TLS、`X-Forwarded-Proto: https` 或 `PUBLIC_ASSET_BASE` 为 https 时带 `Secure`。
- CSRF：写操作（登录、登出、Provider PUT、测试接口）必须带 `X-CSRF-Token`，值与当前会话 CSRF 一致；未登录时使用 `admin_csrf` cookie。登录还拒绝 query string。所有写操作要求 `Content-Type: application/json`（允许带 charset 参数）且 `Origin` 或 `Referer` 属于允许集（`PUBLIC_ASSET_BASE` 的 origin、当前请求 origin、`AllowedOrigins`）；缺失/跨站返回 403。
- 请求体上限 64 KiB（Provider 文档上限）；未知 JSON 字段拒绝；空 body 仅 Provider 测试接口允许。

### 管理页（`/admin/providers`）

- 页面外壳只含登录表单与启动提示，不含 Provider 数据；未配置 `ADMIN_PASSWORD` 时保持登录壳并显示“管理功能未启用（未配置管理员口令）”，不能访问任何数据；配置后登录进入管理界面。`public/index.html`、`tweet.html` 等公开页面不链接该地址。
- 登录后显示 `rev <n>`、存储来源（`file`/`legacy_env`）与存储状态徽标；若 session 返回 `persistence.ready=false`，页面显示存储异常及错误码并保留重试入口。退出登录调用 `POST /admin/api/logout`，清空页面内存中的配置、密钥草稿与工作区；会话失效时自动回到登录壳。
- 布局：only-dark 语义 token（页面底 `#0A0A0B`、分层表面 `#111214`/`#1A1B1E`/`#222327`、10%/16% 边框、XPost 蓝 `#1D9BF0`、warn/success/danger 状态色、focus-visible 焦点环、elevation/圆角层级）；PC（如 1440px）双栏（左侧 Provider/分组树 + “当前生效顺序（草稿）”，右侧编辑与测试区），手机（如 390px）单列与底部固定保存栏，排序/操作使用按钮而非拖拽，触控目标 ≥44px。Read Frog 仅 clean-room 参考（见 [design/ui-read-frog-alignment.md](./design/ui-read-frog-alignment.md)）。
- Provider：新增、编辑、复制（不复制密钥）、删除（同时从分组移除引用）、启停；编辑区按基本信息/连接/模型/高级/测试分区；字段含名称、Base URL、模型、超时（1000–120000ms）、最大尝试次数（1–5）、Temperature（0–2）、启用状态。分组：新增、编辑、删除、启停、组内 Provider 增删与上下移动、分组上下排序。
- API Key（只写不读）：已保存时显示“已配置/只写不读”，输入框为空且不把 key 写入 DOM；留空保存表示保留，输入新值表示替换，清除已保存 key 必须点击明确按钮并在保存时发送 `api_key:""`。页面保存请求不会发送未修改的旧密钥，也不在 URL/日志/页面文本中显示密钥。
- 保存：`PUT /admin/api/providers` 同时提交 `expectedRevision` 与 `If-Match`（当前响应 ETag）；412 时显示版本冲突横幅并禁用保存，点击“重新加载”重新拉取最新配置；401 回到登录；429 显示按 `Retry-After` 计算的等待提示；校验错误展示脱敏后的 `problems` 摘要。
- 单 Provider 测试：输入测试文本（默认 `Hello`，最多 200 字符），调用 `/admin/api/providers/{id}/test`，直接使用表单当前 Base URL/未保存 API Key/Model/Timeout（缺省字段回退已保存值；新增 Provider 未保存也可测试），显示通过/失败、分类、错误码、模型与延迟，并在连接分区同步内联连接状态；连接字段变更会清除旧结果；失败结果来自服务端分类，不展示上游原始响应。
- 模型拉取：模型字段旁“拉取模型”按钮调用 `POST /admin/api/providers/{id}/models`，直接使用表单当前 Base URL、未保存 API Key 与超时（缺省字段回退已保存值；新增 Provider 未保存时也可拉取），不再要求先保存。状态覆盖 idle/loading（`拉取中…`）/error（红色内联提示 + `重试`）/empty（`未返回模型` + `重试`）/success（可搜索列表选择写回 `provider.model`，保留手动输入/自定义模型）；本地 429 按 `Retry-After` 显示等待秒数，上游 429 显示“上游限流”，不展示上游响应体或密钥；切换 Provider、重载、保存、退出登录或编辑连接字段（base_url/API key/timeout）时清空列表并丢弃旧响应。
- 整链测试：输入测试文本（最多 500 字符）调用 `/admin/api/chain/test`；使用当前 Provider 快照按真实回退链执行测试，页面显示整体结果/输出与逐 attempt 的 Provider、延迟、category/errorClass。该测试使用隔离临时引擎，不写入翻译缓存或生产冷却状态；Provider 存储不可用或未注入 ChainTester 时返回持久化错误或 `CHAIN_TESTER_UNAVAILABLE`，页面显示对应提示。
- 部署完成消息（`sendDeployLog`）会在地址与 build 之间附带完整的 `AI Provider 管理页：<PUBLIC_BASE>/admin/providers` 行；若管理员环境变量未配置则附加“（未配置管理员环境变量时返回 404）”。`/api/health.deployLog` 只反映发送状态，不暴露消息正文或地址。

### 接口

#### `GET /admin/api/session`

无需登录。返回：

```json
{
  "authenticated": false,
  "csrf": "…",
  "persistence": {"ready": true, "source": "file", "revision": 3, "code": "OK", "category": "ok"}
}
```

- 未登录时返回并设置/复用 `admin_csrf` cookie；已登录时返回会话 CSRF 与 `expiresAt`（RFC3339），同时返回 Provider 持久化状态。
- `persistence` 失败时 `ready:false`、`category:"persistence"`，`code` 为 `STORE_KEY_MISSING`、`STORE_CORRUPT`、`STORE_INVALID` 或 `STORE_UNAVAILABLE`。
- 存在过期/无效 session cookie 时会尝试清除。

#### `POST /admin/api/login`

请求体：`{"password":"管理员密码"}`。要求 JSON、同源 Origin/Referer、CSRF header（会话或 `admin_csrf` cookie）、无 query string。错误码：

- `415 UNSUPPORTED_MEDIA_TYPE`、`403 ORIGIN_FORBIDDEN`、`403 CSRF_FAILED`、`400 INVALID_REQUEST`（带 query string）、`400 INVALID_JSON`、`401 INVALID_CREDENTIALS`、`429 RATE_LIMITED`。
- 成功返回 SessionResponse（`authenticated:true`, 新 `csrf`, 新 `expiresAt`, `persistence`）并设置 `admin_session` cookie；登录限流 5 次/5 分钟/IP、20 次/5 分钟全局。

#### `POST /admin/api/logout`

要求 JSON、同源 Origin/Referer、有效 session 与 CSRF；删除服务端会话并清除 `admin_session`、`admin_csrf` cookie，返回 `{"authenticated":false}`。

#### `GET /admin/api/providers`

要求登录（不需要 CSRF）。响应带 `ETag: "rev-<revision>"`，JSON 字段：

- `schemaVersion`、`revision`、`source`（`file`/`legacy_env`/`empty`）
- `providers`：`ProviderView[]`，包含 `id/name/enabled/base_url/model/hasApiKey/timeout_ms/max_attempts/temperature/created_at/updated_at`，**永不返回 `api_key`**
- `groups`：有序 Group 列表
- `effectiveChain`：按 Group 顺序展开启用 Group 内启用的 Provider，同一 Provider 只保留首次出现；每步含 `groupId/groupName/providerId/providerName/model`

存储错误返回 `503`（`STORE_KEY_MISSING`/`STORE_CORRUPT`/`STORE_INVALID`/`STORE_UNAVAILABLE`）。

#### `PUT /admin/api/providers`

要求登录、`X-CSRF-Token`、同源 Origin/Referer、JSON；请求体：

```json
{
  "expectedRevision": 3,
  "providers": [
    {
      "id": "p1", "name": "Main", "enabled": true,
      "base_url": "https://api.example.com/v1", "model": "model-1",
      "api_key": "write-only-secret",
      "timeout_ms": 15000, "max_attempts": 2, "temperature": 0.2
    }
  ],
  "groups": [
    {"id": "g1", "name": "Default", "enabled": true, "provider_ids": ["p1"]}
  ]
}
```

- 乐观锁：必须提供 `expectedRevision` 或 `If-Match: "rev-N"`（可同时提供，必须一致）；否则 `428 PRECONDITION_REQUIRED`；格式错误 `400 INVALID_IF_MATCH`；两处冲突 `400 PRECONDITION_MISMATCH`；版本过期 `412 REVISION_CONFLICT`（响应带最新 `ETag`）。成功返回 `200` + 新视图与 `ETag`。
- 缺失的 Provider/Group `id` 由服务端生成随机 URL-safe ID。
- `api_key` 语义：字段省略或 `null` → 保留已存 key（新 Provider 无 key）；`""` → 清除；非空字符串 → 替换。API key 不会出现在响应、错误或日志中。
- 校验失败返回 `400 INVALID_CONFIG` + `category:"validation"` + 脱敏后的 `problems`；JSON 错误 `400 INVALID_JSON`；超过 64 KiB `413 BODY_TOO_LARGE`；未知字段 `400 INVALID_JSON`；非 JSON `415 UNSUPPORTED_MEDIA_TYPE`。
- 字段限制与 Base URL/SSRF 规则见 [configuration.md](./configuration.md#provider-配置存储)。保存到加密 `FileStore`，成功后 revision 自增，旧版备份写入 `.bak`。运行时 `Translator`/`Service` 检测到 revision 变化后会清空翻译与 Full/文章翻译缓存、重置 Provider 冷却并取消/丢弃旧 revision 的挂起结果，旧配置结果不会串到新版本。校验失败会记录脱敏结构化警告日志（code/category/problems/数量/耗时，不含 key、原始 Base URL 或请求体），problems 中的 `providers[i]`/`groups[i]` 会附带安全名称提示。

#### `POST /admin/api/providers/{id}/test`

- 要求登录、CSRF、同源、JSON。请求体可选 `{"text":"...","base_url":"...","api_key":"...","model":"...","timeout_ms":15000}`（`text` 默认 `"Hello"`，最多 200 字符、禁止控制字符；草稿字段均可选）。

- 已保存 Provider 缺省字段回退快照值；未保存 Provider（新增场景）只要提供非空草稿 `base_url` 即可测试，否则 `404 PROVIDER_NOT_FOUND`。草稿 `base_url` 走同一 SSRF/私有地址策略校验，无效返回 `400 INVALID_CONFIG` 且不发上游；`test` 必须解析出非空合法 `model`，否则 `400 INVALID_CONFIG`。草稿 API Key 不得回显/入日志/入库，上游回显会脱敏。
- 向 `<base_url>/chat/completions` 发一次 OpenAI 兼容请求（system 提示翻译成自然中文，user 为测试文本；带 `Authorization: Bearer <key>`，`model`、`temperature`、`stream:false`），超时取 Provider `timeout_ms` 与内部上限 8s 的较小值；不重试。
- 始终返回 HTTP 200 和脱敏结果：`{ok, providerId, model, latencyMs, code, category}`；`ok=true` 时 `code:"OK"`/`category:"ok"`；失败 `code:"PROVIDER_TEST_FAILED"`，`category` 为 `auth`（401/403）、`rate_limited`（429）、`http_error`（其它非 2xx）、`timeout`、`canceled`、`network`、`invalid_response`（非法 JSON、无非空 choices 或响应过大）。
- 不返回上游响应正文、URL 或 key。受测试限流（10/IP/分钟、30 全局/分钟）。

#### `POST /admin/api/providers/{id}/models`

- 要求登录、CSRF、同源、JSON（`Content-Type: application/json`，可带 charset）。请求体可空、`{}` 或草稿对象 `{"base_url":"...","api_key":"...","timeout_ms":15000}`；未知字段、非法 JSON、数组/非对象按 `400 INVALID_JSON` 拒绝，超过 64 KiB 返回 `413 BODY_TOO_LARGE`；仅接受 POST，其它方法 `405 METHOD_NOT_ALLOWED` + `Allow: POST`。已保存 Provider 缺省字段回退快照值；未保存 Provider 必须提供非空草稿 `base_url`，否则 `404 PROVIDER_NOT_FOUND`；存储错误返回 `503`（`STORE_KEY_MISSING`/`STORE_CORRUPT`/`STORE_INVALID`/`STORE_UNAVAILABLE`）。

- 使用解析后的草稿或已保存 BaseURL/APIKey（草稿 `base_url` 走同一 SSRF/私有地址校验，无效返回 `400 INVALID_CONFIG` 且不发上游；草稿 `timeout_ms` 校验范围后仍受 8s 上限截断）；对 `<base_url>/models` 发一次 OpenAI-compatible `GET`，`Accept: application/json`；仅当解析后的 `APIKey` 非空时发送 `Authorization: Bearer <key>`。超时取解析后的 `timeout_ms` 与 8s 的较小值，使用 `provider.NewHTTPClient`（HTTPS/私网/链路本地/同源重定向策略），不重试。
- 上游响应体最多读取 1 MiB：仅接受 JSON 对象且 `data` 为数组（缺失/非数组/非法 JSON/项缺少字符串 `id`/超限均为 `invalid_response`）；`data:[]` 返回成功空列表。`models` 按 `data[].id` 原顺序：`TrimSpace`，丢弃空/控制字符/超过 200 rune/与已配置密钥冲突的项，去重并保留首次出现；不返回 `owned_by`/`created` 等字段。
- 成功返回 `200`（`Content-Type: application/json; charset=utf-8`，带 `Cache-Control: no-store` 等 Admin 安全头）：
  `{"providerId":"p1","models":["gpt-4o-mini","deepseek-chat"],"count":2,"latencyMs":123}`；空列表为 `"models":[]`、`"count":0`。
- 错误沿用 Admin error envelope：上游 401/403 → `502 MODELS_FETCH_FAILED` + `auth`；上游 429 → `502 MODELS_FETCH_FAILED` + `rate_limited`；其它非 2xx → `502` + `http_error`；超时 → `504` + `timeout`；取消/网络/连接/重定向拒绝 → `502` + `canceled`/`network`；非法/超限响应 → `502` + `invalid_response`；请求过频 → `429 RATE_LIMITED`（`category:"rate_limit"`）+ `Retry-After`（与 Provider 测试/整链测试共享 10/IP/分钟、30 全局/分钟配额）。错误不包含上游响应体、URL、API key 或 Provider 名称。
- 每次请求只读当前快照，不修改 ProviderStore、schema 或 revision，不落盘、不写翻译缓存/冷却/卡片缓存，也不做服务端模型列表缓存。

#### `POST /admin/api/chain/test`

要求登录、CSRF、同源、JSON；请求体 `{"text":"..."}` 必填、1–500 字符、禁止控制字符。

- 先取当前 Provider 存储快照；存储不可用/错误时返回 503（`STORE_KEY_MISSING`/`STORE_CORRUPT`/`STORE_INVALID`/`STORE_UNAVAILABLE`）。`app.New` 在存在 `ProviderStore` 时自动注入 `translate.TestChain` 作为 `admin.ChainTester`；仅当 `ChainTester` 未注入（如自定义启动配置）时返回 `503 CHAIN_TESTER_UNAVAILABLE`（`category:"unavailable"`）。
- 测试按启用 Group 顺序及组内启用 Provider 顺序执行一次真实回退链（与生产相同的分组展开、每 Provider attempts/timeout/错误分类/重试规则），但使用隔离临时引擎，不读取或写入生产翻译缓存、Provider 冷却状态。限流同 Provider 测试（10/IP/分钟、30 全局/分钟）；整体超时 15s。
- 全链失败或成功都返回 HTTP 200 `ChainTestResult`：`ok`、`groupId`、`providerId`、`output`（整链成功输出，经当前快照密钥脱敏并截断 4000 字符）、`latencyMs`（非负）、`category`、`errorClass`、`code`、`attempts[]`。成功时 `code:"OK"`/`category:"ok"`；全链失败 `ok:false`、`code:"CHAIN_TEST_FAILED"`、`category:"error"`、`errorClass:"all_providers_failed"`（无启用 Provider 或全部尝试失败）。
- 每个 attempt 含 `groupId`、`providerId`、`ok`、`latencyMs`、`category`、`errorClass`（失败时）；`category` 由错误类别映射：`auth`、`rate_limited`、`timeout`、`canceled`、`network`、`invalid_response`（`invalid_output`/`invalid_response`）、`http_error`（`client_error`/`server_error`）、`ok` 或 `error`。原始错误类别集合：`timeout|canceled|network|rate_limited|auth|client_error|server_error|invalid_output|invalid_response|other`。错误类别与输出均经快照密钥脱敏，不包含 key、URL 查询串、原文或上游响应正文。
- 错误：`504 CHAIN_TEST_TIMEOUT`、`502 CHAIN_TEST_CANCELED`、`502 CHAIN_TEST_FAILED`（不泄露底层错误文本）。

## 管理页交互（#47，已实现）

- `/admin/providers` 采用 only-dark 语义 token/层级与 Read Frog clean-room 交互参考（见 [design/ui-read-frog-alignment.md](./design/ui-read-frog-alignment.md)），保留现有显式保存条、ETag/`If-Match`/412 重载、只写密钥、单 Provider 测试、整链测试、安全头/无公开入口与 PC 双栏/手机单列布局。
- 模型字段接入 `POST /admin/api/providers/{id}/models` 的 idle/loading/error/empty/success 状态机、可搜索模型列表与手动输入；接口契约见上方的 `POST /admin/api/providers/{id}/models` 与 [design/provider-model-list.md](./design/provider-model-list.md)。
