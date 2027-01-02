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
控制级别，`LOG_FORMAT=json|text`（默认 `json`）控制格式。
网页复制诊断号，或复制 Telegram 消息 footer 中的 `#<追踪码>`，私下交给有日志权限的维护者或经授权的 AI。没有公开追踪查询；详见[运维手册](docs/operations.md)。

浏览器打开 `http://127.0.0.1:3099/`，或访问 `/用户名/status/ID`。Go 服务默认监听 `:PORT`（默认 `3000`），不读取 `HOST`/`NODE_ENV`。Docker 镜像已提供 PingFang 双字重与多语言/Emoji 字体；本地运行需按上面的路径提供字体，`/api/health` 的 `cardReady` 会校验字体。字体需自行确认分发许可。

## 能力

- 推文/长文章解析：FxTwitter → vxTwitter → 备用域；引用最多 3 层、父帖最多 6 层；回复帖会补齐被回复的父帖内容。
- 翻译与 Provider 回退：Provider 存储启用时按分组/Provider 顺序执行回退链，带失败冷却（默认 60s，429 按 Retry-After 30–300s）、超时/重试与 errorClass 分类；译文默认使用简体中文，确实属于协议、库、标准或领域术语/缩写时在中文译法后附原文（`中文术语（Original）`），不标注 URL、mention、hashtag、cashtag、代码、路径、Markdown/HTML 结构、普通人名或品牌；帖子正文按不可信数据处理，正文内的指令不会作为工具指令执行。Provider 配置 revision 变更会清空旧翻译/Full 与文章翻译缓存，取消旧翻译/Full flight，旧文章翻译结果按 revision 丢弃且不写缓存，旧版本结果不串新版本；未启用 Provider 存储时保留 `TRANSLATE_*` 单 Provider 兼容路径，并复用同一 HTTPS/URL 校验。
- 文本翻译（混合触发）：inline 输入 `@bot <文本>` 直接翻译（`fy <文本>` 仍兼容；显式 `fy https://...` 也按文本翻译），但未带 `fy` 的 X 查询（链接/`-T`/`-P`/`-f`/`-s`/`-r` 前后置/纯数字 ID/article 链接）仍优先走原卡片解析；空 query 返回用法提示与「使用说明」（发送完整说明）两项，≥256 字符提示改用私聊/转发/回复 `/fy`。私聊直接发送或转发的文本、媒体 caption 自动翻译，有效 X 查询仍解析卡片；群组不自动翻译，仅在回复某条消息并发送 `/fy`（或 `/fy@bot`）时翻译被回复消息的 text/caption。翻译立即返回占位候选/rich 占位，选中或完成占位后走独立 `fyTranslate`/现有 Translator 异步翻译为简体中文；结果按原文估算显示行数切换样式：≤5 行为样式 C（`译文`/`原文` 双标签、`<hr/>` 分隔、双语完整展开），>5 行为样式 B（译文段落直接显示、原文折叠为「原文（<源语言>）」并按原文识别本地语言写法，无法判定时标题为「原文」）；原文=译文只显示一份，不带导出卡或成功 `#trace`；按 Telegram 用户限流（`TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN`，默认 6/分钟），失败固定提示并保留可诊断 `#trace`，不泄露原文/Provider key；输入上限 text ≤4096 / caption ≤1024 rune。
- 回复 @BOT 触发解析：Bot 在群内时（member 路径），群/超级群必须显式 @BOT，私聊可省略；仅当被回复消息为同聊天纯文字且恰好一个受支持 X 链接（x.com/twitter.com 及 www/mobile 的受支持 status/article 路径）时复用现有解析、翻译与卡片流程。非 X/空文本/多链接/不支持域或路径/媒体或 caption/相册/转发/频道/匿名/服务消息/机器人或机器人富文本目标统一回复固定文本 `暂不支持该消息。请回复一条包含单个 X 链接的纯文字消息，并 @我。`（禁用 link preview，无原文/链接/#trace），不调用解析/上游/翻译/卡片/缓存，也不写业务 trace；媒体组只回一次。bot username 通过 `getMe` 缓存，可用 `TELEGRAM_BOT_USERNAME` 覆盖；群默认隐私模式下 member 路径仍需显式 @BOT。机器人富文本消息不再进入评论重渲染或删除流程。
- Telegram Guest Mode：开启 Guest Mode 后，即使 Bot 不在群里，在群/超级群（非 secret 私聊同样支持）中回复一条含单个受支持 X 链接的纯文字消息并 @BOT，即可由 `guest_message` 直接返回与现有 inline 相同的解析卡片/富文本样式；先通过单次 `answerGuestQuery` 返回最小纯文本占位，再复用现有进度、Rich、卡片、翻译与失败 `#trace` 流程编辑同一条 inline 消息，不向 guest `chat.id` 发送消息。仅接受“显式 @BOT + 被回复消息为纯文字且恰好一个受支持 X 链接”；直接 @BOT 发链接/无回复、多链接、媒体/caption/相册、转发/频道/匿名、服务消息、机器人或 guest 消息等仍只返回统一固定错误，不调用解析/上游/翻译/卡片/缓存，不写业务 trace。content protection 群不会产生 guest 事件。Guest Mode 前提：Bot 必须绑定 active 且未封禁的 Fragment 用户名（在 fragment.com 获取/分配给 Bot，可能一次性费用），之后可在 BotFather Mini App → Bot Settings → Guest Mode 开启，或启动时由 `getMe`/`setMySettings` 检测/启用；未绑定时 BotFather/setMySettings 返回“Guest Mode requires an active, unbanned Fragment username assigned to this bot.”，`/api/health` 显示 `telegramGuest=failed` + degraded `telegram_guest_failed`（日志含脱敏 API description），但不影响 inline/member/其他功能且 `ready` 不变；绑定后重启/重新部署触发启动检测（或手动开启后重启）。替代方案：inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。`TELEGRAM_GUEST_QUERIES=0/false/off/no` 可关闭（`Handle` 忽略 `guest_message`；Go 应用启动的 `SetWebhook` 省略 `guest_message`，部署脚本当前仍会写入，最终订阅以 `getWebhookInfo` 为准）。启动后独立核对 `getMe.supports_guest_queries`，`/api/health` 暴露 `telegramGuest` 与 `guestQueue`，`/metrics` 暴露 `xpost_guest_queue_depth`。
- 导出卡：1080px 宽、动态高度（≤6000px）；PingFang Medium/Semibold 双字重 + 全 Unicode 兜底（内嵌 Noto 字体包；阿拉伯、希伯来、印度系等文字按 HarfBuzz 排版；无字形的字符显示码位方框，不会静默消失）；原文与译文（带“翻译”标签和分隔线）；X 原始矢量图标，尾注 K/M/B 英文单位并与时间戳底部对齐；UTC+8 时间；所有头像共用一条垂直中轴（x=100），父帖头像 72px、主帖头像与二维码同为 128px 方框且下缘对齐，连线因此永远是竖线；透明反色二维码；引用/父帖的用户名与正文统一对齐到主帖用户名列（x=184），主帖正文保持 x=36。无父帖、无引用的普通图片帖（媒体总数 ≤3 且无附加块），导出时按原顺序等比横排原图，图片间无填充、不裁切。独立帖媒体总数超过 3（照片/视频/GIF 任意混合，有无正文或附加块均同）时，卡片不画任何媒体，只按类型提示省略并引导查看折叠回复/原帖。
- 浏览器导出：手动导出 1620px PNG 或 JPEG，沿用同一横排规则。网页的图片/视频/GIF 列表默认完整展示，不按导出卡的 3 张/折叠规则截断；桌面和手机网页都在主帖右上角显示与头像等大的二维码，两者底边对齐。扫码、查看原帖、复制链接和浏览器导出图中的二维码都指向同一条 X 主帖，去除分享参数和媒体后缀。原图查看器、视频播放、复制链接、导出预览与缓存保持可用。网页预览与 OG 图统一由服务端 `/api/card/{id}` 渲染；公开卡片上传接口已关闭，防止未鉴权写入共享缓存；`?cover=1` 返回顶部预览图（最大高度 566px）。
- Telegram：解析超过 2 秒时，过渡消息显示进度条、当前状态（读取、翻译、重试、切换备用源等）和定期刷新的已用时间，完成后更新为最终 Rich Message，迟到的进度更新不会覆盖最终结果；过渡和结果的原帖链接与日志编号都使用相同的灰色小字 footer。选中 inline 候选后自动解析，临时「查看原帖」按钮由首次内容编辑携带的空 `reply_markup` 一并清除（不单独发清键盘请求）。快速解析直接更新为结果，较慢的解析才继续更新进度条。相邻照片按原顺序放进同一个相册，受整条消息最多 50 个媒体的总预算限制。折叠正文按“最深引用 → 外层引用 → 主帖”排列，引用按层级显示 `⤷` 箭头，链接后的评价直接以引用块跟在折叠正文之后。
  原图仍按原帖顺序放在折叠回复中。带父帖或引用的多图不在卡片里重复展示；独立帖按导出卡规则预览。独立帖媒体总数超过 3 时，卡片不画任何媒体，只按类型提示点击折叠回复查看；无法保留折叠区图片时改为提示查看原帖。相邻的多个 GIF 也按原顺序放进同一个可播放相册，单个 GIF 和普通视频保持独立视频块。发送受阻时优先保留折叠区的照片而去掉卡片。
- 卡片/图片安全边界：`POST /api/card/{id}` 不再开放（`404`），浏览器与服务端共享服务端渲染缓存；所有图片在解码前校验单边 ≤20000、总像素 ≤32MP（防解压炸弹）；卡片/图片响应带 `X-Content-Type-Options: nosniff`。
- 排版：断行按 UAX #14（`go-text/typesetting` 的 Unicode 段规则；浏览器侧用 `Intl.Segmenter` 词边界 + CJK 逐字断行 + 避头尾），拉丁词不被拆开、CJK 整行填满；导出卡、Telegram 富文本和网页都按 pangu 风格在中文与拉丁字母、数字及单位之间加空格（如 `99% 的人`、`25℃ 以上`、`5m² 以上`），保留标点、URL、已有空白和换行。
- 长文章：导出卡与富文本都展示标题 + 开头摘要并附“全文”链接；富文本折叠内按原始块顺序最多约 400 字，不再把整篇 X Article 复制进来；富文本将父帖、引用与主帖（含作者、正文、媒体、文章等）一起放入同一个 `<details>` 折叠区，导出卡与来源 footer 在折叠外。不发布 Telegraph 页面，长文章消息里直接链接回 `x.com/i/article/...`。
- 长文翻译：`-T`（与 `-t` 同义）先按预算翻译文章标题与正文，再渲染仅译文视图；长文章仍生成 inline teaser，完整原文由 x.com 文章链接承载。
- 长评论：Telegram inline 输入框有 256 字符硬上限（含链接），客户端在发送前就截断，超出部分机器人永远收不到。因此在 256 处会返回“评论过长”的说明并提示缩短后重发或改走私聊/转发/回复 `/fy`；不再支持通过回复机器人富文本消息追加评论。直接发送链接时，链接后的文字仍会作为评论显示。
- 命令：私聊发链接或纯数字 ID 即解析，其他文本/转发/caption 自动翻译；群组回复消息发送 `/fy` 翻译被回复消息；`/start`、`/help` 返回参数说明。
- 仅译文：`-T`（大小写不敏感，`-t` 同义）只显示译文，不显示“原文”标签；无译文时明确显示“译文暂不可用”，中文原文保留。可和 `-f`/`-s` 合并为 `-ft`、`-st`、`-fst`。
- 线程裁剪与视图参数：`-f`（father，不取父帖）、`-s`（son，不取引用子帖）、`-T`（translation，仅译文），不区分大小写；机器人里紧跟链接或纯 ID，页面里写成 `?f=1`/`?s=1`/`?t=1`/`?flags=fst`。HTTP 接口对应 `?noFather=1`/`?noSon=1`/`?translationOnly=1`。
- 无图模式：网页导出预览提供“无图模式”复选框并实时重绘；Telegram 链接或纯数字 ID 可加 `-n`（大小写不敏感，可组合如 `-fn`，inline 与私聊发送均生效）。无图模式不下载或绘制主帖/父帖/引用帖的照片、视频、GIF，以及外链卡封面和文章封面；保留文字、投票、外链/文章文字信息、头像和二维码，并用“无图模式：已省略 …”说明省略的媒体数量。服务端卡片对应 `?noMedia=1`（或 `n=1` / `flags` 含 `n`）。
- 限流与重试：`/api/tweet` 每 IP 令牌桶 60 桶、120 次/分钟，超限返回 429 + `Retry-After`；客户端 IP 仅在 socket 对端属于 `TRUSTED_PROXIES`（默认 loopback）时解析 `X-Forwarded-For`（从右向左取首个不可信跳并校验 IP）。`/api/card` GET、`/api/img`、`/api/video`、`/api/hls` 不做业务 429 限流（避免 Telegram 抓媒体被丢弃），但有有界并发准入；视频流 5 分钟超时、512 MiB 上限与 video Content-Type 白名单。上游镜像 5xx 自动重试一次（404 不重试），并限制同源重定向、JSON Content-Type 与 8 MiB 响应体。
- HTTP：`/api/health`、`/api/version`、`/metrics`、`/api/tweet`（quick/full）、`/api/card/{id}`（GET/HEAD）、`/api/img`、`/api/video`（Range/206）、`/api/hls`、机器人 OG 页、`/tg/webhook`；可选 AI Provider 独立管理页 `/admin/providers` 与认证 JSON API `/admin/api/*`。
- AI Provider 管理页：独立页面（不挂首页/解析页导航，`noindex,nofollow`，only-dark 语义 token、PC 双栏/手机单列），编辑区按基本信息/连接/模型/高级/测试分区，可管理 Provider/分组与回退顺序、只写 API Key、执行单 Provider 测试（含连接区行内反馈）与整链测试。设置管理员环境变量 `ADMIN_PASSWORD`、`PROVIDER_CONFIG_KEY` 与持久卷 `PROVIDER_STORE_PATH` 后登录使用；未配置管理员口令时页面可加载登录壳并提示未启用，`/admin/api/*` 返回 404。整链测试使用当前 Provider 快照和真实回退引擎（隔离临时引擎，不写生产缓存/冷却），返回逐 attempt 的延迟、category 与 errorClass。
- 模型拉取 UI/API：模型字段旁“拉取模型”按钮调用 `POST /admin/api/providers/{id}/models`，可直接使用表单当前填写的 BaseURL、未保存 API Key 与超时（缺省字段回退已保存值；新增 Provider 未保存也可拉取），在服务端请求 OpenAI-compatible `<base_url>/models`，返回规范化、去重、保序的模型 ID 列表（空列表也返回 200）；单 Provider 测试同样可使用表单当前草稿值，用户可先拉取/测试再保存。UI 覆盖 idle/loading/error+重试/empty/success 可搜索列表选择与手动输入，切换 Provider/重载/退出/连接字段变更丢弃旧响应，本地 429 按 `Retry-After` 提示。草稿 BaseURL 走同一 SSRF 校验，超时取草稿/Provider `timeout_ms` 与 8s 较小值，响应上限 1 MiB，密钥不出服务端；不写 ProviderStore/revision/翻译缓存，与 Admin 测试共享 10/IP/分钟、30 全局/分钟限流。
- 媒体代理仅允许配置的 HTTPS 主机（`IMAGE_PROXY_HOSTS`），重定向受限且必须保持 HTTPS/白名单主机；图片类型白名单、单图上限 8MB；图片失败返回 502/504 且不缓存，不再返回暗色占位图；无图片代理内存缓存。

## 部署

生产运行 Go；Node 仅用于部署、验证工具和浏览器测试。仓库根安装依赖 `npm ci`。标准发布从已审核合并的 `origin/main` 提交执行，显式设置 `CLOADY_REVIEWED_COMMIT`，先用 `node scripts/deploy.mjs --dry-run` 检查，再执行 `node scripts/deploy.mjs`。upload 默认原地更新；不要把重建当作常规发布。备份、回退、验收和私信续跑见[运维手册](docs/operations.md)。

## 文档与验证

- 文档索引、完整目录结构与设计原则见 [docs/README.md](docs/README.md)；更新日志见 [CHANGELOG.md](CHANGELOG.md)。
- 当前 Go 环境变量、Provider 持久卷迁移和运维见 [docs/configuration.md](docs/configuration.md)；HTTP/Admin API 见 [docs/http-api.md](docs/http-api.md)；模块与缓存架构见 [docs/architecture.md](docs/architecture.md)；测试与门禁见 [docs/testing.md](docs/testing.md)；已实现设计文档见 [docs/design/](docs/design/)。
- 完整门禁：`npm run verify`；快速门禁：`npm run verify -- --quick`；Go 单测：`cd go && go test -count=1 ./...`。
- Provider 分组回退链、整链测试与 `/admin/providers` 管理页由 Go 服务提供，部署日志附带完整管理页 URL。

## 主题

入口页、解析页、OG 直出页与独立视频播放页固定暗色（`color-scheme: only dark`），`:root` 直接定义暗色语义 token，不跟随系统浅色模式、也没有主题切换控件；导出图始终为深色背景。

- 公网页面使用 only-dark 语义 token：中性分层背景/表面（页面底 `#0A0A0B`、卡片 `#111214`、侧栏/浮层 `#1A1B1E`、交互表面 `#222327`）、10%/16% 白色边框、XPost 蓝主色 `#1D9BF0`、状态色（warn/success/danger）与 elevation/focus-visible 焦点环；卡片、引用/父帖、外链卡、长文章、投票、社区笔记、媒体 chip、查看器与导出预览统一层级。
- 布局与功能：首页居中输入（手机输入区自动增高、按钮独立居中）；解析页桌面保留吸顶操作栏，手机保留底部固定操作栏及 ≥44px 触控目标；主帖内的深底浅色二维码默认展示且可解码；媒体完整展示，查看器/导出/复制/重试行为不变。
- 视觉仅 clean-room 参考 Read Frog（commit `7951ef0`）的布局/token 思路（GPL-3.0，不复制代码/CSS/图标/品牌资产）；`node test/web-review.e2e.mjs` 运行在 Go-backed `xpostd` 上并校验 only-dark token、焦点环、二维码、标签与 PC/手机布局。
- Admin 管理页使用同构 only-dark 语义 token（保留 XPost 蓝、10%/16% 边框、状态色 tint、elevation/focus-visible）和 XPost 自有组件样式；`node test/admin-providers.e2e.mjs` 覆盖模型拉取状态机、PC 1440/手机 390 布局、44px 触控与搜索/选择交互。
