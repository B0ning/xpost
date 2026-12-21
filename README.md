# XPost

把 x.com 链接换成你的域名即可解析推文：正文/翻译/图片/视频、导出卡、聊天预览，以及 Telegram 富文本消息；支持 `x.com/i/article/…` 长文章。生产实现是 Go 服务（`go/`）；Node 仅用于部署脚本、部署脚本单测与浏览器 E2E。

## 快速开始（Go）

```bash
cd go
go test ./...
go build -o xpostd ./cmd/xpostd

PORT=3099 \
PUBLIC_DIR=../public \
FONT_FILE=../assets/fonts/PingFangSC-Medium.ttf \
FONT_FILE_SEMIBOLD=../assets/fonts/PingFangSC-Semibold.ttf \
./xpostd
```

日志（Go 服务）：stdout 每行一条结构化日志。`LOG_LEVEL=debug|info|warn|error`（默认 `info`）
控制级别，`LOG_FORMAT=json|text`（默认 `json`）控制格式。Telegram 解析相关日志带
`trace_id`，与消息里 `via:` 下的 `#<追踪码>` 一致。用 `GET /api/trace/{id}` 查询时去掉 `#`。
`summary.edit` 统计编辑尝试和结果，`summary.send` 统计新消息。按 `events` 中的 `bot.call` 配对请求和响应，可区分进度、最终结果和重试。记录保存在内存中，重启后清空。详见 [追踪接口](docs/http-api.md#apitraceid)。

浏览器打开 `http://127.0.0.1:3099/`，或访问 `/用户名/status/ID`。Go 服务默认监听 `:PORT`（默认 `3000`），不读取 `HOST`/`NODE_ENV`。Docker 镜像已提供 PingFang 双字重与多语言/Emoji 字体；本地运行需按上面的路径提供字体，`/api/health` 的 `cardReady` 会校验字体。字体需自行确认分发许可。

## 能力

- 推文/长文章解析：FxTwitter → vxTwitter → 备用域；引用最多 3 层、父帖最多 6 层；回复帖会补齐被回复的父帖内容。
- 翻译与 Provider 回退：Provider 存储启用时按分组/Provider 顺序执行回退链，带失败冷却（默认 60s，429 按 Retry-After 30–300s）、超时/重试与 errorClass 分类；Provider 配置 revision 变更会清空旧翻译/Full 与文章翻译缓存，取消旧翻译/Full flight，旧文章翻译结果按 revision 丢弃且不写缓存，旧版本结果不串新版本；未启用 Provider 存储时保留 `TRANSLATE_*` 单 Provider 兼容路径。
- 文本翻译（混合触发）：inline 输入 `@bot <文本>` 直接翻译（`fy <文本>` 仍兼容；显式 `fy https://...` 也按文本翻译），但未带 `fy` 的 X 查询（链接/`-T`/`-P`/`-f`/`-s`/`-r` 前后置/纯数字 ID/article 链接）仍优先走原卡片解析；空 query 返回用法提示，≥256 字符提示改用私聊/转发/回复 `/fy`。私聊直接发送或转发的文本、媒体 caption 自动翻译，有效 X 查询仍解析卡片；群组不自动翻译，仅在回复某条消息并发送 `/fy`（或 `/fy@bot`）时翻译被回复消息的 text/caption。翻译立即返回占位候选/rich 占位，选中或完成占位后走独立 `fyTranslate`/现有 Translator 异步翻译为简体中文；结果按原文估算显示行数切换样式：≤5 行为样式 C（`译文`/`原文` 双标签、`<hr/>` 分隔、双语完整展开），>5 行为样式 B（译文段落直接显示、原文折叠为「原文（<源语言>）」并按原文识别本地语言写法，无法判定时标题为「原文」）；原文=译文只显示一份，不带导出卡、`via` 或成功 `#trace`；按 Telegram 用户限流（`TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN`，默认 6/分钟），失败固定提示并保留可诊断 `#trace`，不泄露原文/Provider key；输入上限 text ≤4096 / caption ≤1024 rune。
- 回复 @BOT 触发解析：Bot 在群内时（member 路径），群/超级群必须显式 @BOT，私聊可省略；仅当被回复消息为同聊天纯文字且恰好一个受支持 X 链接（x.com/twitter.com 及 www/mobile 的受支持 status/article 路径）时复用现有解析、翻译与卡片流程。非 X/空文本/多链接/不支持域或路径/媒体或 caption/相册/转发/频道/匿名/服务消息/机器人或机器人富文本目标统一回复固定文本 `暂不支持该消息。请回复一条包含单个 X 链接的纯文字消息，并 @我。`（禁用 link preview，无原文/链接/via/#trace），不调用解析/上游/翻译/卡片/缓存，也不写业务 trace；媒体组只回一次。bot username 通过 `getMe` 缓存，可用 `TELEGRAM_BOT_USERNAME` 覆盖；群默认隐私模式下 member 路径仍需显式 @BOT。机器人富文本消息不再进入评论重渲染或删除流程。
- Telegram Guest Mode：开启 Guest Mode 后，即使 Bot 不在群里，在群/超级群（非 secret 私聊同样支持）中回复一条含单个受支持 X 链接的纯文字消息并 @BOT，即可由 `guest_message` 直接返回与现有 inline 相同的解析卡片/富文本样式；先通过单次 `answerGuestQuery` 返回最小纯文本占位，再复用现有进度、Rich、卡片、翻译与失败 `#trace` 流程编辑同一条 inline 消息，不向 guest `chat.id` 发送消息。仅接受“显式 @BOT + 被回复消息为纯文字且恰好一个受支持 X 链接”；直接 @BOT 发链接/无回复、多链接、媒体/caption/相册、转发/频道/匿名、服务消息、机器人或 guest 消息等仍只返回统一固定错误，不调用解析/上游/翻译/卡片/缓存，不写业务 trace。content protection 群不会产生 guest 事件。Guest Mode 前提：Bot 必须绑定 active 且未封禁的 Fragment 用户名（在 fragment.com 获取/分配给 Bot，可能一次性费用），之后可在 BotFather Mini App → Bot Settings → Guest Mode 开启，或启动时由 `getMe`/`setMySettings` 检测/启用；未绑定时 BotFather/setMySettings 返回“Guest Mode requires an active, unbanned Fragment username assigned to this bot.”，`/api/health` 显示 `telegramGuest=failed` + degraded `telegram_guest_failed`（日志含脱敏 API description），但不影响 inline/member/其他功能且 `ready` 不变；绑定后重启/重新部署触发启动检测（或手动开启后重启）。替代方案：inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。`TELEGRAM_GUEST_QUERIES=0/false/off/no` 可关闭（`Handle` 忽略 `guest_message`；Go 应用启动的 `SetWebhook` 省略 `guest_message`，部署脚本当前仍会写入，最终订阅以 `getWebhookInfo` 为准）。启动后独立核对 `getMe.supports_guest_queries`，`/api/health` 暴露 `telegramGuest` 与 `guestQueue`，`/metrics` 暴露 `xpost_guest_queue_depth`。
- 导出卡：1080px 宽、动态高度（≤6000px）；PingFang Medium/Semibold 双字重 + 多语言兜底链（韩/阿/泰/天城/卡纳达/emoji，阿拉伯文按 RTL 重排）；原文与译文（带“翻译”标签和分隔线）；X 原始矢量图标，尾注 K/M/B 英文单位并与时间戳底部对齐；UTC+8 时间；所有头像共用一条垂直中轴（x=100），父帖头像 72px、主帖头像与二维码同为 128px 方框且下缘对齐，连线因此永远是竖线；透明反色二维码；引用/父帖的用户名与正文统一对齐到主帖用户名列（x=184），主帖正文保持 x=36。无父帖、无引用的普通图片帖（媒体总数 ≤3 且无附加块），导出时按原顺序等比横排原图，图片间无填充、不裁切。独立帖媒体总数超过 3（照片/视频/GIF 任意混合，有无正文或附加块均同）时，卡片不画任何媒体，只按类型提示省略并引导查看折叠回复/原帖。
- 浏览器导出：手动导出 1620px PNG 或 JPEG，沿用同一横排规则。网页的图片/视频/GIF 列表默认完整展示，不按导出卡的 3 张/折叠规则截断；解析完成后直接显示与导出卡同款的深底浅色二维码，PC 为双栏常驻侧栏、手机为单栏前置二维码与底部固定操作栏；原图查看器、视频播放、复制链接、导出预览与缓存保持可用。网页预览可经 `POST /api/card/:id` 缓存（进程内存）；`?cover=1` 返回顶部预览图（最大高度 566px）。
- Telegram：解析过渡消息显示进度条，完成后更新为最终 Rich Message；过渡和结果的 `via` 链接与日志编号都使用相同的灰色小字 footer。选中 inline 候选后自动解析，临时「查看原帖」按钮由首次内容编辑携带的空 `reply_markup` 一并清除（不单独发清键盘请求）。快速解析直接更新为结果，较慢的解析才继续更新进度条。相邻照片按原顺序放进同一个相册，受整条消息最多 50 个媒体的总预算限制。折叠正文按“最深引用 → 外层引用 → 主帖”排列，引用按层级显示 `⤷` 箭头，链接后的评价直接以引用块跟在折叠正文之后。
  原图仍按原帖顺序放在折叠回复中。带父帖或引用的多图不在卡片里重复展示；独立帖按导出卡规则预览。独立帖媒体总数超过 3 时，卡片不画任何媒体，只按类型提示点击折叠回复查看；无法保留折叠区图片时改为提示查看原帖。相邻的多个 GIF 也按原顺序放进同一个可播放相册，单个 GIF 和普通视频保持独立视频块。发送受阻时优先保留折叠区的照片而去掉卡片。
- 卡片上传：同源校验 + 每 IP 5 次/分钟限流 + 尺寸校验；超出范围或跨站请求被拒绝。
- 排版：断行按 UAX #14（`go-text/typesetting` 的 Unicode 段规则；浏览器侧用 `Intl.Segmenter` 词边界 + CJK 逐字断行 + 避头尾），拉丁词不被拆开、CJK 整行填满；中文与拉丁字母/数字之间按 pangu 规则插入空格（标点、URL、已有空白不动），导出卡、富文本、网页共用 `internal/textutil` 的同一套规则。
- 长文章：导出卡与富文本都展示标题 + 开头摘要并附“全文”链接；富文本折叠内按原始块顺序最多约 400 字，不再把整篇 X Article 复制进来；富文本将父帖、引用与主帖（含作者、正文、媒体、文章等）一起放入同一个 `<details>` 折叠区，导出卡与来源 footer 在折叠外。不发布 Telegraph 页面，长文章消息里直接链接回 `x.com/i/article/...`。
- 长文翻译：`-T`（与 `-t` 同义）先按预算翻译文章标题与正文，再渲染仅译文视图；长文章仍生成 inline teaser，完整原文由 x.com 文章链接承载。
- 长评论：Telegram inline 输入框有 256 字符硬上限（含链接），客户端在发送前就截断，超出部分机器人永远收不到。因此在 256 处会返回“评论过长”的说明并提示缩短后重发或改走私聊/转发/回复 `/fy`；不再支持通过回复机器人富文本消息追加评论。直接发送链接时，链接后的文字仍会作为评论显示。
- 命令：私聊发链接或纯数字 ID 即解析，其他文本/转发/caption 自动翻译；群组回复消息发送 `/fy` 翻译被回复消息；`/start`、`/help` 返回参数说明。
- 仅译文：`-T`（大小写不敏感，`-t` 同义）只显示译文，不显示“原文”标签；无译文时明确显示“译文暂不可用”，中文原文保留。可和 `-f`/`-s` 合并为 `-ft`、`-st`、`-fst`。
- 线程裁剪与视图参数：`-f`（father，不取父帖）、`-s`（son，不取引用子帖）、`-T`（translation，仅译文），不区分大小写；机器人里紧跟链接或纯 ID，页面里写成 `?f=1`/`?s=1`/`?t=1`/`?flags=fst`。HTTP 接口对应 `?noFather=1`/`?noSon=1`/`?translationOnly=1`。
- 限流与重试：`/api/tweet` 每 IP 令牌桶 60 桶、120 次/分钟，超限返回 429 + `Retry-After`；卡片上传另有同源校验 + 每 IP 5 次/分钟。`/api/card` GET、`/api/img`、`/api/video`/`/api/hls` 不做业务限流，避免 Telegram 抓取媒体时被 429 丢弃。上游镜像 5xx 自动重试一次（404 不重试）。
- HTTP：`/api/health`、`/api/version`、`/metrics`、`/api/trace/{id}`、`/api/tweet`（quick/full）、`/api/card`（GET/HEAD/POST）、`/api/img`、`/api/video`（Range/206）、`/api/hls`、机器人 OG 页、`/tg/webhook`；可选 AI Provider 独立管理页 `/admin/providers` 与认证 JSON API `/admin/api/*`。
- AI Provider 管理页：独立页面（不挂首页/解析页导航，`noindex,nofollow`，only-dark 语义 token、PC 双栏/手机单列），编辑区按基本信息/连接/模型/高级/测试分区，可管理 Provider/分组与回退顺序、只写 API Key、执行单 Provider 测试（含连接区行内反馈）与整链测试。设置管理员环境变量 `ADMIN_PASSWORD`、`PROVIDER_CONFIG_KEY` 与持久卷 `PROVIDER_STORE_PATH` 后登录使用；未配置管理员口令时页面可加载登录壳并提示未启用，`/admin/api/*` 返回 404。整链测试使用当前 Provider 快照和真实回退引擎（隔离临时引擎，不写生产缓存/冷却），返回逐 attempt 的延迟、category 与 errorClass。
- 模型拉取 UI/API：模型字段旁“拉取模型”按钮调用 `POST /admin/api/providers/{id}/models`，可直接使用表单当前填写的 BaseURL、未保存 API Key 与超时（缺省字段回退已保存值；新增 Provider 未保存也可拉取），在服务端请求 OpenAI-compatible `<base_url>/models`，返回规范化、去重、保序的模型 ID 列表（空列表也返回 200）；单 Provider 测试同样可使用表单当前草稿值，用户可先拉取/测试再保存。UI 覆盖 idle/loading/error+重试/empty/success 可搜索列表选择与手动输入，切换 Provider/重载/退出/连接字段变更丢弃旧响应，本地 429 按 `Retry-After` 提示。草稿 BaseURL 走同一 SSRF 校验，超时取草稿/Provider `timeout_ms` 与 8s 较小值，响应上限 1 MiB，密钥不出服务端；不写 ProviderStore/revision/翻译缓存，与 Admin 测试共享 10/IP/分钟、30 全局/分钟限流。
- 媒体代理仅允许配置的 HTTPS 主机（`IMAGE_PROXY_HOSTS`），重定向受限且必须保持 HTTPS/白名单主机；图片类型白名单、单图上限 8MB；图片失败返回 502/504 且不缓存，不再返回暗色占位图；无图片代理内存缓存。

## 结构

- `go/cmd/xpostd` — HTTP 入口与优雅退出
- `go/internal/app` — 路由、卡片缓存/上传/封面、媒体代理、OG 页、webhook、Admin 管理页静态壳
- `go/internal/admin` — `/admin` 会话认证、CSRF/Origin、限流、Provider CRUD/测试/模型拉取 API
- `go/internal/provider` — 加密 Provider 存储、校验与快照
- `go/internal/card` — Canvas 导出卡、字体、SVG 图标、二维码
- `go/internal/service` — Base/Full/Card 缓存、引用链、父帖链
- `go/internal/telegram` — inline/callback/chosen/私聊、回复 @BOT 触发、Guest Mode、严格消息分类、Rich Message、进度动画
- `go/internal/textutil` — CJK/Latin 空格与 UAX #14 断行（卡片、富文本、网页共用）
- `go/internal/rich` — Telegram Rich HTML
- `public/` — 解析页客户端、样式、浏览器导出
- `public/admin/` — AI Provider 独立管理页（`providers.html`/`.css`/`.js`）
- `scripts/deploy.mjs` — Cloady 打包、部署、webhook/build 校验和负责人日志
- `scripts/deploy-lib.mjs` — 打包清单、Provider 备份/迁移与 S3 签名等纯函数；`scripts/verify.mjs` — 统一验证门禁
- `test/` — 部署脚本单测与浏览器 E2E

## 部署

```bash
CLOADY_TOKEN=$(cat .cloady-token) \
CLOADY_APP=xpost CLOADY_PORT=3000 CLOADY_REGION=usw1 \
node scripts/deploy.mjs --replace
```

- 部署脚本首次使用前需在仓库根执行 `npm install`（用于 `fflate` 等 Node 依赖；Node 仅用于部署脚本、部署脚本单测与浏览器 E2E，生产运行时是 Go）；`DEPLOY_NOTES.md` 只写**本次**部署的更新、修复和移除项，部署脚本把它作为 `DEPLOY_NOTES` 注入应用，并把已发送的条目记到 `.deploy-notes-sent`，发送前剔除重复条目，因此更新日志不会跨版本重复。应用启动后向 UID `946019147` 发送一次本次更新与部署信息（地址、AI Provider 管理页完整地址、build），并通过 `/api/health` 的 `deployLog` 暴露发送状态。
- AI Provider 独立管理页：`<PUBLIC_BASE>/admin/providers`（不挂公开入口、`noindex,nofollow`、暗色 PC 双栏/手机单列）；需要设置管理员环境变量 `ADMIN_PASSWORD`、`PROVIDER_CONFIG_KEY` 与持久卷内的 `PROVIDER_STORE_PATH`。未配置管理员口令时页面只显示未启用登录壳，`/admin/api/*` 返回 404。部署完成消息中的管理页地址始终使用完整 URL，未配置口令时注明返回 404。
- 部署脚本修复了旧 `BUILD` 变量覆盖新构建号的问题，并注入 `PORT`、`BUILD`、`PUBLIC_DIR`、`FONT_FILE`、`FONT_FILE_SEMIBOLD`、`FONT_FILE_EMOJI`、`FONT_FILE_FALLBACKS`、`DEPLOY_LOG_CHAT`、`DEPLOY_NOTES`，不恢复已废弃的 Telegraph 变量或 `HOST`/`NODE_ENV`。
- `--replace` 会删除并重建同名应用，保留 Bot token、自定义域名、管理员密码等既有变量和加密 provider 配置，但不重新申请证书；新端点先作为 `PUBLIC_ASSET_BASE`/`TELEGRAM_PUBLIC_BASE`，重启后生效。
- 部署脚本当前始终将 `guest_message` 放入 `allowed_updates`；Go 应用启动的 `SetWebhook` 默认包含 `guest_message`，`TELEGRAM_GUEST_QUERIES=0/false/off/no` 时省略（部署脚本在 app 重启后也会 `setWebhook`，最终订阅以 `getWebhookInfo` 为准；opt-out 时 `Handle` 忽略 guest 更新）。应用启动在 `SetWebhook` 成功后先以独立 `getMe` 预检 `supports_guest_queries`（true 则直接 `enabled`，不调用 `setMySettings`）；否则调用 `setMySettings` 并在成功后再次 `getMe` 核对。Guest Mode 需 Bot 绑定 active 且未封禁的 Fragment 用户名（fragment.com 获取/分配给 Bot，可能一次性费用；未绑定时 setMySettings/BotFather 会返回错误，绑定后需重启/重新部署触发启动检测，或手动开启后重启）；启用失败只记告警（日志带脱敏 API `status`/`description` 或 outcome）并让 `/api/health` 的 `telegramGuest` 为 `failed`、`degradedReasons` 含 `telegram_guest_failed`，不阻塞 webhook/inline/member 且不改变 `ready`。
- Go 部署包包含 `docker-compose.yml`，创建应用时声明持久卷 `xpost-provider-data:/data`（Cloady 的卷只在创建时固定，删除应用会永久删除卷/数据）。`PROVIDER_STORE_PATH` 默认 `/data/providers.json`；已有自定义值时保留，但必须位于 `/data/` 下，否则脚本在删除旧应用前中止。
- `--replace` 在删除旧应用前通过 Cloady 卷凭据（S3）读取旧应用实际路径（已有变量优先，否则默认 `/data/providers.json`，不受本地新路径覆盖影响）下的加密 `providers.json`/`.bak`，保存到本地 `data/provider-backups/<app>/`（已忽略、0600）；创建新应用和持久卷后恢复到新应用的 `PROVIDER_STORE_PATH`，重启并校验对象可读且摘要一致（不打印内容）。旧卷找不到任何 provider 文件时默认 fail closed、不删除旧应用；确认首次迁移需显式设置 `CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP=1`（或提供 `CLOADY_PROVIDER_BACKUP_FILE`）。若删除后创建/恢复失败，本地加密备份会保留，可使用 `CLOADY_PROVIDER_BACKUP_FILE=<providers.json>` 重新执行恢复。
- 只读演练：`node scripts/deploy.mjs --replace --dry-run`（仅查询 workspace/卷，不上传、不删除、不创建）。
- 部署脚本设置 webhook 时默认 `drop_pending_updates: false`，不会丢弃待处理的 Telegram 更新；仅在显式设置 `CLOADY_DROP_PENDING_UPDATES=1` 或 `true`（忽略大小写/空白）时才清空，无需再手工包装 `fetch`。
- Go 部署的 `build` 是打包内容（`go/`、`public/`、字体等）的稳定 sha256 前 12 位（`go-...`），可用 `BUILD_ID` 覆盖。
- 部署后校验 `/api/version` 的 `build`；`fixx.cc.cd` 的 TLS 证书仍需单独恢复。

## Admin UI 设计

- [#47 Admin UI](docs/design/ui-read-frog-alignment.md) 已实现：Admin 管理页采用 Read Frog 风格 only-dark 语义 token/分区编辑与连接/模型内联反馈，并接入模型拉取/搜索选择状态机（clean-room 参考，GPL-3.0 不复制代码/CSS/图标/品牌资产）。

## 文档与验证

- 当前 Go 环境变量、Provider 持久卷迁移和运维见 [docs/configuration.md](docs/configuration.md)；HTTP/Admin API 见 [docs/http-api.md](docs/http-api.md)；模块与缓存架构见 [docs/architecture.md](docs/architecture.md)；测试与门禁见 [docs/testing.md](docs/testing.md)。
- 完整门禁：`npm run verify`；快速门禁：`npm run verify -- --quick`；Go 单测：`cd go && go test -count=1 ./...`。
- Provider 分组回退链、整链测试与 `/admin/providers` 管理页由 Go 服务提供，部署日志附带完整管理页 URL。

## 主题

入口页、解析页、OG 直出页与独立视频播放页固定暗色（`color-scheme: only dark`），`:root` 直接定义暗色语义 token，不跟随系统浅色模式、也没有主题切换控件；导出图始终为深色背景。

- 公网页面使用 only-dark 语义 token：中性分层背景/表面（页面底 `#0A0A0B`、卡片 `#111214`、侧栏/浮层 `#1A1B1E`、交互表面 `#222327`）、10%/16% 白色边框、XPost 蓝主色 `#1D9BF0`、状态色（warn/success/danger）与 elevation/focus-visible 焦点环；卡片、引用/父帖、外链卡、长文章、投票、社区笔记、媒体 chip、查看器、导出预览与二维码卡统一层级。
- 保留现有布局与功能：首页居中输入（手机输入区自动增高、按钮独立居中）；解析页 PC 双栏 + sticky 二维码侧栏，手机单列 + 二维码前置 + 底部固定操作栏 + ≥44px 触控；媒体完整展示；深底浅色二维码默认展示且可解码；查看器/导出/复制/重试行为不变。
- 视觉仅 clean-room 参考 Read Frog（commit `7951ef0`）的布局/token 思路（GPL-3.0，不复制代码/CSS/图标/品牌资产）；`node test/web-review.e2e.mjs` 运行在 Go-backed `xpostd` 上并校验 only-dark token、焦点环、二维码、标签与 PC/手机布局。
- Admin 管理页使用同构 only-dark 语义 token（保留 XPost 蓝、10%/16% 边框、状态色 tint、elevation/focus-visible）和 XPost 自有组件样式；`node test/admin-providers.e2e.mjs` 覆盖模型拉取状态机、PC 1440/手机 390 布局、44px 触控与搜索/选择交互。
