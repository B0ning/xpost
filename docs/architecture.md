# 架构与数据流

## 总览

生产是单进程 Go 服务（`go/`）。`cmd/xpostd` 启动 HTTP 与优雅退出；`internal/app` 负责路由、进程内缓存、媒体代理、OG 页、Telegram webhook、有界队列与独立管理页静态壳，并注入 Translator/ProviderStore/ChainTester；`internal/admin` 提供 `/admin/api/*` 认证与 Provider 配置 API；`internal/provider` 负责加密 Provider 文件存储与校验；`internal/telegram` 处理 inline/chosen/callback/私聊；`internal/rich` 生成 Telegram Rich HTML；`internal/card` 绘制服务端导出卡；`internal/service` 管推文/翻译/引用链/父帖链/文章缓存；`internal/upstream` 调 FxTwitter/vxTwitter/文章镜像；`internal/translate` 调翻译模型、执行 Provider 分组回退链/冷却/重试与整链测试；`internal/model`、`internal/textutil`、`internal/logging`、`internal/trace`、`internal/metrics` 分别提供数据模型、排版工具、结构化日志、追踪与 Prometheus 计数器。`public/` 是浏览器解析页、导出卡客户端与 `public/admin/` Provider 管理页。

```mermaid
flowchart LR
  X[X / Twitter] --> FX[FxTwitter]
  X --> VX[vxTwitter]
  FX --> UP[upstream normalize]
  VX --> UP
  UP --> SVC[service caches]
  SVC --> WEB[/api/tweet]
  SVC --> TG[/tg/webhook]
  TG --> Q[bounded queues]
  Q --> TELEGRAM[telegram / rich HTML]
  TELEGRAM --> TGA[Telegram Bot API]
  SVC --> CARD[/api/card]
  CARD --> RENDER[card renderer]
  RENDER --> MEDIA[image/video hosts]
  ADMIN[/admin API] --> STORE[(encrypted provider file)]
  STORE --> FALLBACK[translate fallback engine]
  FALLBACK --> SVC
```

## 数据模型与视图

`internal/model` 把 FxTwitter/vxTwitter 的字段统一为 `Tweet`：正文、译文、作者、媒体（最多 20 项）、引用/父帖、投票、文章、链接卡、社区笔记与敏感标记。引用最多 3 层、父帖最多 6 层，循环会断开。`model.View` 表达线程裁剪和仅译文视图：`NoFather`（`f`/`noFather`）、`NoSon`（`s`/`noSon`）、`TranslationOnly`（`t`/`translationOnly`）；隐藏父帖/引用不改变 `standalone` 判定。网页和导出卡都按视图投影，但 Base/Full 缓存保留完整数据供其他读者复用。

## 上游抓取

`internal/upstream` 主用 FxTwitter：

- 404 直接返回，不触发备用镜像；非 404 失败立即同时启动 Fx 备用域和 vxTwitter；
- 主接口超过 `VX_FALLBACK_AFTER`（默认 900ms）仍未返回时启动 vxTwitter hedge；先成功者获胜并取消败者（`context.Cancel` 任务组）；
- 每个镜像请求超时默认 6s（`TWITTER_FETCH_TIMEOUT`），仅 5xx 自动重试一次；单次 `FetchStatus` 总预算默认 10s（`TWITTER_FETCH_BUDGET`）；
- vxTwitter 依次尝试 `/i/status/{id}`、`/2/status/{id}`；Fx 主接口成功后若 quote 需要补全，会用剩余预算同步调一次 vxTwitter（计入同一 trace `attempts`）；
- 文章反查最多验证 4 个候选，总预算默认 15s（`TWITTER_ARTICLE_BUDGET`），先试 Fx 搜索接口，再走 `ARTICLE_MIRROR_BASE` 搜索页（最多读取 1 MiB、只允许同一 origin 重定向）；
- 每次实际 `HTTPClient.Do` 前原子累加 `attempts`，因此 hedge/fallback 取消时 trace 计数不会漏记或飘移。

## 请求路径

- **浏览器解析页**：`GET /:user/status/:id`、`/status/:id` 返回 `public/tweet.html` 壳；客户端先 `/api/tweet?quick=1` 再请求完整数据；后台也可能用同一条 trace 独立补全 Full（2 分钟预算）。浏览器 Canvas 负责本地导出 PNG/JPEG；网页/OG 卡片统一请求服务端 `/api/card/:id`，不开放公开上传缓存写入。
- **机器人 OG 预览**：机器人 UA 访问推文/文章页时最多等 8s 完整数据（失败回退 Base），把 OG/Twitter Card meta 注入页面壳；`og:image` 固定指向 `PUBLIC_ASSET_BASE/api/card/{id}`。完全无数据且非 404 时仍返回无 OG 的页面壳（200），不再返回 202 刷新页。
- **Telegram**：`POST /tg/webhook` 校验 secret、读取最多 1 MiB、按类型投递到有界队列并立即回 200；队列满返回 503 让 Telegram 重试。`inline_query`/`callback_query` 走 4 worker/64 队列，`chosen_inline_result` 走 2 worker/32 队列，显式 `fy` 的 `chosen_inline_result` 走独立 `fyTranslate` 队列（默认 2 worker/32 容量，可用 `TELEGRAM_TEXT_TRANSLATE_WORKERS`/`TELEGRAM_TEXT_TRANSLATE_QUEUE_LEN` 调整），`guest_message` 走独立 `guest` 队列（2 worker/32 容量），`message`/其它走 4 worker/64 队列；单条更新 240s 兜底并捕获 panic。inline 立即返回 12% 进度候选；选中后自动解析，首次内容编辑以空 `reply_markup` 一并清除临时按钮，不单独发清键盘请求；慢解析更新进度、停止进度后才写最终 Rich Message。`@bot fy <text>` 立即返回固定文案占位与 noop 键盘，不调用翻译 Provider；chosen 时重新校验查询边界与 hash，在 `fyTranslate` 队列内复用 `Translator` 异步翻译并编辑为「译文可见 + 原文折叠」Rich Message（无导出卡、无 via、成功无 #trace；失败/限流为固定错误 + #trace；Rich 被拒时降级纯文本）；per-user 限流默认 6 次/分钟。`message` 更新在 `ensureTrace` 前完成无 trace 预检：群/超级群必须显式 @BOT（`mention`/`text_mention`/`bot_command` 实体按 UTF-16 offset/length 识别；bot username 由 `getMe` 缓存或 `TELEGRAM_BOT_USERNAME` 覆盖），私聊可省略 @；仅当被回复消息是同聊天纯文字且恰好一个受支持 X 链接（x.com/twitter.com 及 www/mobile 的受支持 status/article 路径）时复用 `Resolve`/翻译/卡片/deliver 流程。其余回复触发/被回复目标（非 X/空/多链接/媒体/caption/相册/转发/频道/匿名/服务消息/机器人/富文本）统一发固定错误 `暂不支持该消息。请回复一条包含单个 X 链接的纯文字消息，并 @我。`（禁预览，无原文/链接/via/#trace），不调用 Service/Upstream/Translator/Card、不写缓存与业务 trace；媒体组按 `chat_id:media_group_id` 去重只回一次；非回复 service update 忽略，群无 @BOT 回复忽略（触发消息自身含直接 X 链接/纯 ID 时保留既有直接解析）。机器人富文本消息不再进入评论重渲染/删除流程。`guest_message` 走同一无 trace 预检与共享触发去重：拒绝路径只调用一次 `answerGuestQuery` 返回纯文本固定错误；支持路径只调用一次 `answerGuestQuery` 返回最小纯文本占位并取得 `inline_message_id`，随后复用 `deliver` 的进度/最终 Rich/卡片/翻译/失败 `#trace` 编辑路径，所有 guest 路径都不向 guest `chat.id` 发送 `sendMessage`/`sendRichMessage`/`sendPhoto`。启动在 `SetWebhook` 成功后先以独立 `getMe` 预检 `supports_guest_queries`（true 直接 `enabled`，不调用 `setMySettings`），否则调用 `setMySettings({"supports_guest_queries": true})` 并在成功后再次 `getMe` 核对；失败只记告警（脱敏 API status/description 或 outcome）并让 `/api/health.telegramGuest=failed` / `telegram_guest_failed` 降级，不阻塞既有路径；`TELEGRAM_GUEST_QUERIES=0/false/off/no` 可关闭：Go 应用启动的 `SetWebhook` 省略 `guest_message`（部署脚本当前始终包含，最终订阅以 `getWebhookInfo` 为准）并跳过启用/核对，`Handle` 忽略 guest 更新。
- **长文章**：`/i/article/:id` 先反查承载帖；短文章可直接组成富文本，长文章在 Rich Message 中折叠展示标题、via、按原始块顺序约 400 字 teaser 和完整 `x.com/i/article/...` 链接；不再发布或依赖 Telegraph 服务。
- **Admin 与 Provider 回退**：app 层在静态路由前处理 `/admin/providers`（含尾斜杠）与 `/admin/providers.js`/`.css` 静态资源：返回 `public/admin/` 的独立管理页外壳（only-dark 语义 token/PC 双栏/手机单列、无首页/解析页导航、`noindex,nofollow`、公开可加载但无任何 Provider 数据；未配置管理员环境变量时只显示未启用登录壳）。其余 `/admin/api/*` 与 `/admin`、`/admin/`、未知 `/admin/*` 走 Admin handler；管理员密码为空时这些路径返回 404，也不打开 Provider store。配置密码后打开 ProviderStore，并将其注入 Translator/Service 与管理页；登录会话/CSRF/Origin 校验读写 Provider 配置、单测已保存 Provider、以真实回退引擎执行整链测试（使用隔离临时引擎，不写生产缓存/冷却）。页面支持 Provider/分组 CRUD、复制/删除/启停、上下按钮排序、只写密钥、单 Provider/整链测试、412 冲突重载与退出清空工作区。Provider 分组回退链按启用分组顺序展开 Provider（重复 Provider 只保留首次）；单 Provider 重试/超时按配置执行，失败进入 Provider 级冷却（默认 60s；429 按 Retry-After 限制 30–300s），成功清除冷却；revision 变化清空冷却并失效旧翻译/Full flight。无 ProviderStore（管理员未设置或 store 打开失败）时 Translator 退回 `TRANSLATE_*` 单 Provider 兼容路径。

## 缓存与持久化

全部缓存都在进程内存中，重启/重新部署即清空；没有数据库，也没有磁盘卡片缓存。

| 缓存 | 位置 | 容量/时长 |
| --- | --- | --- |
| 基础推文 Base | 进程内存 | 10 分钟，最多 1000 条，单飞；共享任务从调用者取消中分离，受 Full 预算约束 |
| 完整推文 Full | 进程内存 | 10 分钟，最多 1000 条；缺翻译/引用/父帖的 partial 结果只复用 30 秒 |
| 翻译文本 | 进程内存 | 最多 500 条，仅缓存成功结果；按文本单飞去重；ProviderStore revision 变化时清空并取消旧挂起结果；旧兼容单 Provider 仅输出校验失败重试一次 |
| 文章翻译 | 进程内存 | 按文章 ID + 内容签名单飞；完整结果最多缓存 200 条（无 ID 的文章不跨请求缓存） |
| 文章 ID 反查 | 进程内存 | 10 分钟，约 200 条（含负缓存） |
| 导出卡 | 进程内存 | 30 分钟 TTL；普通/Telegram 卡 100 条/64 MiB，封面 100 条/16 MiB，链接面板 100 条/16 MiB；按最旧优先淘汰 |
| 卡片失败冷却 | 进程内存 | 5 分钟，最多 500 条；`linkPanel` 不缓存失败 |
| 图片/视频代理 | 无缓存 | 每次直接转发上游字节，不写磁盘/内存缓存 |
| Telegram 去重/编辑状态与 bot username | 进程内存 | `update_id`、用户消息与媒体组拒绝去重；guest/member 共享触发键与 `guest_query_id` 一次性回答去重；编辑/占位短时去重；`getMe` username/id 缓存（可用 `TELEGRAM_BOT_USERNAME` 覆盖）；Guest Mode 能力状态（`telegramGuest`）；重启清空 |
| Inline `fy` 限流桶 | 进程内存 | 按 `from.id` 的 1 分钟滑动窗口（默认 6 次）；inline 预览只检查、chosen 消费；用户表有界淘汰；重启清空 |
| Admin 会话/限流 | 进程内存 | 最多 32 个会话、12 小时 TTL；限流计数 per-IP 表有界淘汰 |
| Provider 配置 | `/data/providers.json` 持久卷 | AES-256-GCM 加密 + 原子写 + `.bak`；revision 递增；`--replace` 前备份并在新卷恢复；是唯一跨重启业务数据 |
| Provider 冷却/翻译 revision | 进程内存 | Provider 冷却默认 60s（429 按 Retry-After 30–300s），成功清除；revision 变化清空冷却、翻译/文章翻译缓存与 Full 缓存，取消旧翻译/Full flight，旧文章翻译结果按 revision 丢弃且不写缓存 |

## 并发与保护

- HTTP 服务：`ReadHeaderTimeout=5s`、`ReadTimeout=30s`、`WriteTimeout=5m`、`IdleTimeout=90s`；视频流另有 5 分钟上下文/写截止；优雅退出 10s。公开解析/页面入口全局准入 64、卡片单飞 32、图片 16、视频 8；满时立即 `503 BUSY`（`Retry-After: 1`），避免 goroutine/flight/上游扇出无界增长。
- Telegram 更新由四个固定 worker 池消费（updates / fastUpdates / chosen / fyTranslate，见上），队列满 503；单条 240s 截止；panic 捕获并计入失败指标。
- 服务端 Canvas 渲染最多 2 路并发，单次卡片请求总预算默认 25s（`CARD_TIMEOUT_MS`），覆盖槽位等待、解析/翻译、媒体抓取/节点准备与编码；超时释放槽位并返回 `CARD_TIMEOUT`。同一缓存键单飞；创建单飞前先占全局 32 槽（满则 `503 BUSY`）；后台任务从首个调用者取消中分离（`context.WithoutCancel`），调用者超时仍会等待后台清理后再返回；上游媒体抓取并发为 4。
- `/api/tweet` 每 IP 令牌桶：容量 60、补充 120 次/分钟；Admin 登录与测试另有独立 per-IP/全局限流。客户端 IP 仅在 socket 对端属于 `TRUSTED_PROXIES`（默认 loopback）时解析 `X-Forwarded-For`，从右向左取首个不可信跳并校验 IP，非法头回退 socket。`/api/card` GET、`/api/img`、`/api/video`、`/api/hls` 不做业务 429 限流，避免 Telegram 抓媒体时被 429 丢弃；它们有有界并发准入，满时 `503 BUSY`。
- Provider 保存由 store 互斥串行化，读取走不可变快照；文件原子替换并保留 `.bak`。每次翻译/测试按当前快照解析链；每个 Provider 最多 `max_attempts` 次（默认 2、上限 5）、每次受 `timeout_ms` 与请求预算约束，按 `error_class` 决定重试/回退（auth/client_error 不重试，429/408/5xx/网络/输出/响应错误可重试，回退 Provider 重试带 200/500ms + 抖动退避）。revision 变化时 Translator 取消旧翻译 flight、Service 取消旧 Full flight，旧文章翻译结果按 revision 丢弃且不写缓存；旧结果既不返回也不缓存，新请求自动基于新 revision 重试。

## 媒体管线

- 图片/视频代理只允许 HTTPS 且主机在 `IMAGE_PROXY_HOSTS`（默认 `pbs.twimg.com`、`abs.twimg.com`、`video.twimg.com`、`twimg.com`、`i.ytimg.com`，支持子域），重定向上限 4 次且必须仍为 HTTPS/白名单主机；客户端拨号超时 5s、TLS 8s、响应头 10s。
- **图片**：每候选最多 2 次尝试，5xx、网络错误、读取失败或超过 8 MiB 会重试；4xx 或类型不符放弃该候选；带 `page` 时解码/切片失败直接返回 502，不再重试；`i.ytimg.com` 的 `maxresdefault.jpg` 失败或缺失会回退 `mqdefault.jpg`；单图上限 8 MiB、Content-Type 白名单（PNG/JPEG/GIF/WebP/AVIF）；总超时 15s。所有图片解码前经 `internal/imageutil` 检查单边 ≤20000、总像素 ≤32MP（上传已关闭，覆盖 `/api/img?page`、卡片媒体抓取与封面）；支持旧链接 `page` 按 1.8:1 切片。失败返回 502/504 且 `Cache-Control: no-store`，不返回占位图；成功响应带 `Content-Length`、`Cache-Control: public, max-age=604800, immutable`、`nosniff`。
- **视频**：独立流式 client（`Timeout=0`，保留传输层超时与请求 ctx 取消）；请求上下文与写截止 5 分钟、并发槽位 8、单次响应上限 512 MiB、Content-Type 仅 `video/mp4`/`video/quicktime`/`video/webm`/`video/x-m4v`，响应带 `nosniff`；透传 Range/206、`Content-Range`、`Content-Length`、`Accept-Ranges`、`ETag`，响应 `Cache-Control: public, max-age=86400`。
- **HLS**：处理器上下文 30s，但复用 `UpstreamClient`（生产默认总超时 15s），默认实际上限 15s；响应最多 2 MiB；若需 30s 应单独配置 client。把 m3u8 中分片行与 `URI="..."` 重写为 `/api/hls?u=...`，响应 `Cache-Control: no-store`。
- 卡片渲染器下载头像/媒体/封面最多 4 并发，遵守渲染 ctx deadline；媒体字节不跨请求缓存，仅失败目标在单例 Renderer 内按 host/目标记 5 分钟失败冷却。

## 导出卡

- 浏览器导出：`public/tweet.js` Canvas 输出 PNG/JPEG 并本地下载；网页/OG 预览统一由服务端 `/api/card/:id` 渲染，`POST /api/card/:id` 已关闭（`404`），避免未鉴权客户端写入共享缓存。
- 服务端兜底：`internal/card` 输出 1080px 宽、动态高度（≤6000px），PingFang Medium/Semibold + 多语言 fallback，支持 RTL、X 矢量尾注图标、透明反色二维码、链接/文章面板；PNG 超过 1.5MB 或高度超限时整体缩放保留比例。独立纯图帖（无附加块且媒体 ≤3）等比横排原图；独立帖媒体总数 >3 时不画媒体，按类型提示查看折叠回复/原帖；带父帖/引用的多图不在卡片重复展示。
- `/api/card/:id` 支持 `?cover=1`（顶部 1080×566 封面，底部渐隐）、`?telegram=album`、`?noFold=1`、`?panel=link&root=` 与线程视图 flags；各策略独立缓存键。

## 可观测性

- 结构化日志：`LOG_LEVEL`（默认 `info`）、`LOG_FORMAT`（`json|text`），每条带解析上下文的日志包含 `trace_id`；HTTP 访问日志只写 method/path/status/duration，不写 query；错误路径不记录正文/链接/密钥。
- Trace：`internal/trace` 在进程内存保留最近 400 条 trace、每条 128 个事件环形缓冲，单事件 detail 截断 600 字符；`GET /api/trace/{id}` 返回 `id/events/summary`，私有事件清空 detail。上游 `upstream-request`/`upstream-hedge`/`upstream-fallback`/`upstream-status`/`upstream-article` 记录镜像、端点、attempts、status、outcome、duration，不含 URL/查询串/key/正文/文章 id。网页 quick 的后台 full 复用原 trace id（独立 2 分钟超时），写入 `full`/`background-full`/`translate` 等事件。Provider 翻译的 `translate` 事件记录 `group_id/group_name/provider_id/provider_name/attempt/max_attempts/error_class/error_detail/duration_ms/outcome/fallback` 及含 `error_detail` 的全链失败摘要，Provider 名/摘要经快照脱敏；输出校验拒绝记录 `output_rejected code/source_runes/output_runes/han/need_han/urls`（无正文/URL/key）。`fy` 翻译失败/限流/编辑失败等 trace 与日志带固定 `lane`/`reason`/`error_class` 标签，同样不含用户原文或译文。
- Health：`GET /api/health` 的 `ok` 始终为 `true`（HTTP 200 存活）；`ready` 等价于 `cardReady`；`degraded` 在卡片未就绪、webhook 设置/查询失败、webhook `last_error` 非空且非 `none`/`<nil>`、Guest Mode 启用失败（`telegram_guest_failed`，如 Bot 未绑定 active 且未封禁的 Fragment 用户名导致 `setMySettings` 400）或能力核对为 false（`telegram_guest_disabled`）、部署日志失败时为 `true`，原因写入 `degradedReasons`；`last_error_message` 缺失按 `none` 处理。`disabled`/`skipped` 等显式未配置状态不算降级（`TELEGRAM_GUEST_QUERIES` 显式关闭的 guest disabled 亦不降级）；响应含 `telegramWebhook`、`telegramGuest`（`unknown`/`enabled`/`failed`/`disabled`）与 `updateQueue`/`inlineQueue`/`chosenQueue`/`guestQueue`/`fyTranslateQueue` 深度。
- Metrics：`GET /metrics` 输出固定集合（含 0 序列）：更新入队/丢弃/完成/失败/in-flight、五个队列深度（含 `xpost_guest_queue_depth` 与 `xpost_fy_translate_queue_depth`）、卡片排队/等槽超时/活跃/完成/失败、固定 label 的 `xpost_upstream_failures_total{op,reason}`（`op=status|article`）与 `xpost_translate_failures_total{stage,reason}`（`stage=tweet|quote|article`，`reason=not_found|timeout|canceled|error`）；翻译回退新增 `xpost_translate_attempts_total`、`xpost_translate_success_total`、`xpost_translate_provider_failures_total`、`xpost_translate_fallbacks_total`、`xpost_translate_cooldown_skips_total` 及按有界错误类别出现的 `xpost_translate_provider_failures_by_class_total{error_class}`。
- 部署完成消息（`sendDeployLog`）由应用启动时发送，包含公网地址、完整的 `<PUBLIC_BASE>/admin/providers` 管理页地址与 build；未配置管理员环境变量时在该行注明返回 404。`/api/health.deployLog` 只暴露发送状态，不暴露消息正文。
- 无外部 metrics/告警系统，依赖平台日志、`/api/health` 与 `/metrics`。

## 错误处理

- 普通 API 错误 JSON 为 `{"error":{"code","message"}}`；Admin API 错误为 `{"error":{"code","category","durationMs","problems?}}`（管理页 HTML 自身为静态壳，缺少资源/方法错误返回普通 JSON）。
- 翻译全链失败返回 `all_providers_failed` 及按 Group/Provider 的 attempts/error_class 摘要，不含 key/URL/正文；管理页整链测试复用同一引擎并以 HTTP 200 `ChainTestResult` 返回成功或 `ok:false`（`code=CHAIN_TEST_FAILED`、`errorClass=all_providers_failed`）加逐 attempt 结果；仅存储不可用或未注入 ChainTester 时返回 503。
- 上游 404→404 `TWEET_NOT_FOUND`，其他失败→502 `TWEET_FAILED`，超时→504 `TWEET_TIMEOUT`；参数错误→400；卡片超时→504 `CARD_TIMEOUT`、取消→503、失败→502、不存在→404；图片上游失败→502/504 且不缓存；webhook 校验失败→401、队列满→503；Telegram 发送失败写日志并按多档降级变体重试（媒体/卡片/纯文本逐级回退）。
- 历史旧文档中的 202 刷新页、磁盘卡片缓存、图片占位图、独立清键盘请求、多组未实现的媒体/卡片限流均不属于当前 Go 实现。

## 当前边界

- **Admin UI（#47）**：`/admin/providers` 采用 only-dark 语义 token/层级/elevation/状态色（保留 XPost 蓝），Read Frog 仅 clean-room 参考（commit `7951ef0`，GPL-3.0，不复制代码/CSS/图标/品牌资产）；编辑器分区、连接区行内反馈与模型拉取/搜索选择状态机（消费 #46 API，支持表单草稿 Base URL/未保存密钥直接拉取与测试，连接字段变更丢弃旧结果，确认后再保存）已接入，详见 `docs/design/ui-read-frog-alignment.md` 与 `docs/testing.md`。

- Inline `fy` 文本翻译已接入：独立 `fyTranslate` 队列、per-user 限流、译文+原文折叠样式与纯文本降级均按 [telegram-inline-fy.md](./design/telegram-inline-fy.md) 执行。
- 回复 @BOT 触发 X 解析已接入：群/超级群显式 @BOT、私聊可省略；受支持目标复用现有解析/翻译/卡片；不支持目标统一固定错误且无业务 trace/缓存/上游/翻译/卡片调用，详见 [telegram-reply-trigger.md](./design/telegram-reply-trigger.md)。
- Telegram Guest Mode 已接入：Bot 不在群内时通过 `guest_message` 由单次 `answerGuestQuery` 占位后编辑为现有 X 样式；独立 `guest` 队列（2/32）、共享触发去重、固定错误与 no-chat-send 约束、启动先独立 `getMe` 预检并按需 `setMySettings` 开启/复核（失败日志脱敏）、`TELEGRAM_GUEST_QUERIES` opt-out、`/api/health.telegramGuest`/`guestQueue` 与 `xpost_guest_queue_depth`。前提：Bot 必须绑定 active 且未封禁的 Fragment 用户名（fragment.com 获取/分配给 Bot，可能一次性费用），之后可在 BotFather Mini App → Bot Settings → Guest Mode 开启，或重启/重新部署触发启动检测（或手动开启后重启）；未绑定时 `setMySettings`/BotFather 返回错误，`telegramGuest=failed` + `telegram_guest_failed`（脱敏日志），不影响 inline/member/其他功能且 `ready` 不变；替代方案为 inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或拉群并关闭隐私模式/设为管理员后用 member 回复触发。详见 [telegram-guest-mode.md](./design/telegram-guest-mode.md)。
- **Admin 模型拉取 API（#46）**：`POST /admin/api/providers/{id}/models` 接受可选草稿 BaseURL/APIKey/timeout（缺省回退已保存快照；新增 Provider 未保存也可拉取），服务端代理 OpenAI-compatible `GET <base_url>/models`，复用认证/CSRF/Origin/限流/8s 超时/SSRF/错误分类/脱敏/1 MiB 响应上限；草稿 key 不入库/不回显/不入日志；保存校验失败记录脱敏结构化日志；不修改 ProviderStore schema/revision，不落库/不写翻译缓存。详见 `docs/design/provider-model-list.md`。
- **公网静态 UI（#48）**：`public/style.css` 的 `:root` 直接定义 only-dark 语义 token（中性分层背景/表面/边框、XPost 蓝、状态色、elevation、focus-visible），HTML 固定 `data-theme="dark"`/`color-scheme: only dark`，无浅色分支/主题切换；首页保留居中输入，解析页的原帖二维码位于主帖头部右侧（桌面和手机一致），桌面操作栏吸顶、手机操作栏固定在底部且触控目标 ≥44px；保留媒体完整展示、查看器/导出预览与 OG/播放器页。`test/web-review.e2e.mjs` 运行在 Go-backed `xpostd` 上并断言上述契约与 only-dark token。详见 `docs/design/ui-read-frog-alignment.md` 与 `docs/testing.md`。
- Provider 分组回退链/ChainTester、Admin API 与 AI Provider 独立管理页均已接入；Provider revision 变化时翻译缓存、冷却状态与挂起请求按版本隔离，旧结果不写回新版本。
- 单实例运行：内存缓存、队列、trace 与 Admin 会话不跨实例共享。
