# XPost 项目 Specification

> 当前实现：Go 服务（`go/`）是唯一生产实现。
> 本文是当前规格摘要；环境变量/部署细节见 [docs/configuration.md](docs/configuration.md)，HTTP/Admin 管理页/API 见 [docs/http-api.md](docs/http-api.md)，数据流与缓存见 [docs/architecture.md](docs/architecture.md)，测试见 [docs/testing.md](docs/testing.md)。

## 1. 产品目标

将 x.com / twitter.com 帖子转换为：

1. 可分享的网页解析页；
2. Telegram inline bot 富文本消息；
3. 1080px 宽的服务端时间线导出卡。

核心目标：首屏快、导出图稳定、Telegram 内直接可读；内存与存储占用可控。基础数据（`quick=1`）先返回，翻译、引用、父帖和完整卡片后台补全。

## 2. 技术栈与目录

- `go/cmd/xpostd/main.go`：HTTP 服务（`:PORT`）、`ReadHeaderTimeout=5s`/`ReadTimeout=30s`/`WriteTimeout=5m`/`IdleTimeout=90s`、优雅退出。
- `go/internal/app`：路由、内存缓存、卡片单飞/并发、媒体代理、OG、webhook 队列、health/metrics、trace 注入、Admin 管理页静态壳与部署日志；创建并注入 Translator/ProviderStore/ChainTester。
- `go/internal/admin`：`/admin/api/*` 认证、会话/CSRF/Origin、限流、Provider CRUD/测试接口。管理员环境变量未设置时 `/admin/providers` 仅返回无数据登录壳，`/admin/api/*` 与其他 `/admin/*` 返回 404。
- `go/internal/provider`：加密 Provider 文件存储（AES-256-GCM + 原子写 + `.bak`）、校验与快照。
- `go/internal/upstream`：FxTwitter → vxTwitter → 备用域；文章镜像反查；hedge/fallback/重试与 attempts 计数。
- `go/internal/model`：推文、文章、媒体、作者、引用/父帖、视图参数规范化。
- `go/internal/service`：Base/Full 缓存、单飞（调用方取消分离）、引用/父帖链、文章反查与翻译预算；Provider revision 变化时清空 Full 与文章翻译缓存、取消旧 revision 的 Full flight，旧文章翻译结果按 revision 丢弃且不写缓存。
- `go/internal/translate`：翻译客户端、Provider 分组回退链（冷却/重试/errorClass/revision 隔离）、ChainTest 临时引擎、缓存/单飞、提示词注入边界、领域术语原文标注、校验重试与回显/非中文检测。
- `go/internal/card`：Go Canvas 导出卡（`fogleman/gg`、`skip2/go-qrcode`、`golang.org/x/image`）。
- `go/internal/rich`：Telegram Rich Message HTML、长文章 teaser、媒体/转义。
- `go/internal/telegram`：inline/chosen/callback/私聊、inline/私聊/群组混合文本翻译（零关键字 + `fy` 兼容）、回复 @BOT 触发与严格消息分类、Guest Mode（`guest_message`/`answerGuestQuery`/共享去重/能力开启）、进度条、交付降级链、去重。
- `go/internal/textutil`、`internal/logging`、`internal/trace`、`internal/metrics`、`internal/model`：共用排版、结构化日志脱敏、追踪与 Prometheus 指标。
- 根 `Dockerfile`：Go 多阶段构建 → distroless，复制 `public/` 与所需字体；`docker-compose.yml` 声明 `/data` 持久卷。
- `public/`：浏览器解析页、样式、浏览器导出与二维码编码器；`public/admin/`：AI Provider 独立管理页（`providers.html/.css/.js`）。
- `scripts/`：Cloady 部署（`deploy.mjs`/`deploy-lib.mjs`）与统一验证门禁（`verify.mjs`）；`test/`：部署脚本单测（`deploy-lib.test.js`）与浏览器 E2E。Node 仅用于这些脚本/测试，不是生产运行时。

## 3. HTTP API 摘要

普通错误：`{"error":{"code":"...","message":"..."}}`；Admin 错误含 `code/category/durationMs/problems`。完整字段与错误码见 [docs/http-api.md](docs/http-api.md)。

| 方法 | 路径 | 行为 |
|---|---|---|
| GET | `/api/health` | `ok,name,uptime,build,cardReady,ready,degraded,degradedReasons,deployLog,telegramWebhook,telegramGuest,updateQueue,inlineQueue,chosenQueue,guestQueue,fyTranslateQueue` |
| GET | `/metrics` | Prometheus 文本：队列/卡片/上游/翻译固定 label 指标 |
| GET | `/api/version` | `ok,name,version,build,startedAt,runtime` |
| GET | `/api/trace/{id}` | 8 位追踪码；内存 400 条 × 128 事件，公开响应清空私有 detail |
| GET | `/api/tweet?url=…&quick=1` | quick 基础数据 + `translationPending`；full 补翻译/引用/父帖；支持 `refresh`、线程视图、ETag/304 |
| GET/HEAD | `/api/card/{id}` | 导出卡 PNG；`?cover=1` 顶部封面；`?telegram=album`、`?noFold=1`、`?panel=link&root=`；未命中单飞渲染 |
| POST | `/api/card/{id}` | 已关闭（`404`）；禁止未鉴权写入共享 Web/OG 卡片缓存 |
| GET/HEAD | `/api/img?u=` | HTTPS 白名单图片代理；无缓存、无占位图；失败 502/504 且 `no-store` |
| GET/HEAD | `/api/video?u=` | 视频代理，透传 Range/206；独立流式 client 无总超时 |
| GET/HEAD | `/api/hls?u=` | HLS playlist 拉取与地址重写（处理器上下文 30s，默认上游 client 总超时 15s；响应最多 2 MiB） |
| GET | `/`, `/status/{id}`, `/{user}/status/{id}`, `/i/article/{id}` | 浏览器返回页面壳；机器人返回 OG/Twitter Card 页面 |
| POST | `/tg/webhook` | 校验 `sha256(TELEGRAM_BOT_TOKEN)` secret；先入有界队列再回 200，满则 503 |
| GET/HEAD | `/admin/providers`（及尾斜杠） | AI Provider 独立管理页外壳（公开可加载无数据登录壳、`noindex,nofollow`；未配置管理员口令时提示未启用）；`/admin/providers.js`/`.css` 为静态资源 |
| * | `/admin/api/*` | 可选 Admin JSON API（session/login/logout、providers GET/PUT、provider test、provider models、chain test）；未配置管理员口令时 API 与其他 `/admin/*` 返回 404（管理页外壳仍为 200） |

Admin 管理页：

- 页面：`<PUBLIC_BASE>/admin/providers`，不挂首页/解析页导航，only-dark 语义 token（保留 XPost 蓝、分层表面/10%·16% 边框/状态色/elevation/focus-visible 焦点环）PC 双栏（分组树/生效顺序 + 编辑/测试区）、手机单列底部固定保存栏与 ≥44px 触控；编辑区按基本信息/连接/模型/高级/测试分区；HTML 带 `Cache-Control: no-cache`、`noindex,nofollow`、`X-Frame-Options: DENY`、`nosniff`、`Referrer-Policy: no-referrer` 与专用 CSP，静态资源同样带 `noindex,nofollow`。
- 功能：登录/退出（会话 12h、登录限流 5/IP 与 20 全局每 5 分钟）、Provider 新增/编辑/复制/删除/启停、分组 CRUD、组内与分组上下排序、当前生效顺序草稿预览、只写 API Key（留空保留、新值替换、明确按钮清除，不写入 DOM/页面/URL/日志）、单 Provider 测试（可直接使用表单当前 Base URL/未保存 API Key/Model/Timeout，未保存也可测试；连接区行内反馈，连接字段变更清旧结果）、整链测试、模型拉取 UI（模型字段旁“拉取模型”，直接使用当前表单草稿值而不要求先保存，状态 idle/loading/error+重试/empty/success 可搜索列表选择与手动输入，切换 Provider/重载/保存/退出丢弃旧响应，本地 429 按 `Retry-After` 提示，不展示密钥或上游正文）、ETag/`If-Match`/`expectedRevision` 保存与 412 冲突重载；401 自动回登录；退出清空页面草稿与模型列表。
- 整链测试：`POST /admin/api/chain/test` 由自动注入的 `translate.TestChain` 使用当前 Provider 快照执行真实回退链（隔离临时引擎，不写生产翻译缓存/冷却），返回 `ok/groupId/providerId/output/latencyMs/category/errorClass/code/attempts[]`；逐 attempt 含 `groupId/providerId/ok/latencyMs/category/errorClass`。全链失败在 200 结果中返回 `ok:false`、`code:CHAIN_TEST_FAILED`、`errorClass:all_providers_failed`；仅存储不可用/未注入 ChainTester 时返回 503（对应持久化错误或 `CHAIN_TESTER_UNAVAILABLE`）。
- 模型列表：`POST /admin/api/providers/{id}/models` 接受可选草稿 `base_url`/`api_key`/`timeout_ms`（缺省回退已保存 Provider 快照；新增 Provider 未保存时可用草稿值）并服务端请求 `<base_url>/models`，草稿 BaseURL 走同一 SSRF 校验，超时 `min(草稿或 provider.timeout_ms, 8s)`、响应上限 1 MiB、无重试；成功返回 `providerId/models/count/latencyMs`（模型 ID TrimSpace、控制字符/超 200 rune 过滤、去重保序，空列表 200）；草稿 key 不回显/不入日志/不入库，上游回显的草稿 key 也会被脱敏。失败返回 `MODELS_FETCH_FAILED` 或 `INVALID_CONFIG`（草稿校验）+ 脱敏 category/状态（timeout 504，其余上游/解析错误 502），不返回上游正文/URL/key；不修改 ProviderStore schema/revision、不落库/不写翻译缓存；与 Admin 测试共享 10/IP/分钟、30 全局/分钟限流（本地超限 `429 RATE_LIMITED`/`rate_limit` + `Retry-After`）。单 Provider 测试 `POST /admin/api/providers/{id}/test` 同样支持草稿 `base_url`/`api_key`/`model`/`timeout_ms`。保存校验失败记录脱敏结构化日志（code/category/problems/数量/耗时）。
- 部署日志：应用部署完成消息包含公网地址、完整的 `<PUBLIC_BASE>/admin/providers` 管理页地址与 build；未配置管理员环境变量时在该行注明返回 404。`/api/health.deployLog` 只返回发送状态。

公网页面（首页、解析页、OG 直出页、播放器页）：

- only-dark：`:root` 直接定义暗色语义 token（中性分层背景/表面/边框、XPost 蓝主色、warn/success/danger 状态色、elevation、focus-visible 焦点环），HTML 固定 `data-theme="dark"`/`color-scheme: only dark`，不跟随系统浅色、无主题切换控件。
- 布局与功能：首页居中输入（手机输入区自动增高、按钮独立居中）；桌面和手机的解析页都在主帖右上角展示深底浅色的原帖二维码，无独立二维码卡片；二维码边长等于圆头像直径，底边对齐；桌面保留吸顶操作栏，手机保留底部固定操作栏和 ≥44px 触控目标；媒体完整展示；查看器/导出预览/复制/重试行为不变。
- 视觉仅 clean-room 参考 Read Frog（commit `7951ef0`，GPL-3.0，不复制代码/CSS/图标/品牌资产），保留 XPost 蓝。

Tweet 数据要求：

- 支持 `/user/status/{id}`、纯数字 ID、`/i/article/{id}`；引用最多 3 层、父帖最多 6 层，循环断开。
- 字段保持前端兼容：`author{name,screenName,avatar}`、`media[]`（最多 20 项）、`quote`、`parent`、`translation`、`createdAt`、`likes/retweets/replies/views`、`standalone`。
- 无效 URL 400 `INVALID_URL`；不存在 404 `TWEET_NOT_FOUND`；超时 504 `TWEET_TIMEOUT`；上游故障 502 `TWEET_FAILED`。
- 卡片缓存全在内存（30 分钟 TTL，按条数/字节上限淘汰），不落磁盘；`refresh=1` 清对应推文与卡片缓存。

## 4. 翻译规格

- 翻译提示词要求中文母语译者、自然口语化、保留产品名/数字/事实，不解释/不点评/不复述指令，只输出译文；`temperature=0.4`。
- Provider 存储启用时，翻译按启用 Group 顺序及组内启用 Provider 顺序执行回退链（重复 Provider 只在首次出现时尝试；禁用项跳过）。每 Provider 最多 `max_attempts` 次（默认 2、上限 5），单次超时受 `timeout_ms` 与请求预算限制；按 `error_class`（`timeout|canceled|network|rate_limited|auth|client_error|server_error|invalid_output|invalid_response|other`）决定重试/回退，普通重试约 200/500ms + 0–100ms 抖动，429 优先按 `Retry-After`。失败 Provider 进入冷却（默认 60s；429 按 Retry-After 限 30–300s；输出校验失败 `invalid_output` 不冷却），成功清除；健康 Provider 优先于冷却中的 Provider；全链失败返回 `all_providers_failed` 摘要，不含 key/URL/原文。
- Provider revision 变化时翻译缓存/冷却重置：`Translator` 清空翻译缓存与挂起翻译并取消旧翻译 flight；`Service` 清空 Full 与文章翻译缓存、取消旧 revision 的 Full flight；旧文章翻译 goroutine 无存储取消，仅靠 revision 校验丢弃结果且不写缓存；旧结果不返回不缓存，调用方自动在新 revision 重试。
- 未启用 Provider 存储（管理员口令未配置或 store 打开失败）时保留 `TRANSLATE_BASE/KEY/MODEL/TIMEOUT` 单 Provider 兼容路径（`legacy-translate`，仅输出校验失败重试一次）；Provider 文件不存在时可用 `TRANSLATE_*` 引导初始 Provider/Group，之后以存储为准。
- 翻译校验保持空译文/提示词回显/非中文拒绝并重试一次；翻译结果缓存最多 500 条，失败不缓存；长文章按块并发（最多 3 路）在预算内翻译标题与正文；`-T` 投影只显示译文，缺失时显示“译文暂不可用”，不泄露外文原文。
- 当前校验行为（#89/#92）：输出校验失败 `invalid_output` 不触发 Provider 冷却；`finish_reason=length` 截断输出按 `output_truncated` 拒绝并重试；纯数字/emoji/标点/仅 URL mention 等非散文跳过翻译直接返回原文；短文本等价回显容忍大小写、空白与全半角标点差异，单字译文与短专名/品牌不再误判失败；等值译文在仅译文视图保留原文。校验拒绝只记录固定安全原因码与计数，不含正文/URL/密钥。

## 5. 导出卡规格

- 时间线顺序从上到下：最深引用 → 外层引用 → 主帖；默认深色背景。
- 尺寸：宽 1080px，高度动态 ≤6000px；主帖头像 `128px` 与二维码同尺寸且底边对齐，子帖头像 `72px`；所有头像圆心共享竖轴 `x=100`（主帖 `x=36` 起，子帖 `x=64` 起）。引用/父帖用户名与正文对齐到主帖用户名列 `x=184`，主帖正文保持 `x=36`、宽 `1008px`。二维码在主帖右上 `x=916`。
- 字体：PingFang SC Medium（正文/handle/尾注）与 PingFang SC Semibold（姓名/标题），多语言 fallback 链（Noto SC/KR/Arabic/Thai/Devanagari/Kannada/Emoji）；**不使用 Noto Sans SC 作为默认卡片字体**；分发前确认 PingFang 许可。直接使用真实字重，禁止横向压缩或 synth 描边代替。
- 尾注：X 原始 SVG 矢量图标（heart/retweet/reply/views/bookmark）+ 数字；K/M/B 英文单位；时间 UTC+8，格式 `YYYY/MM/DD HH:mm:ss`，时间右对齐；图标/日期使用灰色小字。
- 二维码：128px，透明反色（深底浅模块），无白底、无边框、无 quiet-zone 矩形，需保证可扫描。
- 媒体：
  - 无父帖/引用的独立纯图帖（媒体总数 ≤3 且无附加块）按原顺序等比横排原图，不裁切、不填充、不横向压扁。
  - 独立帖媒体总数 >3（照片/视频/GIF 混合，无论正文/附加块）时卡片不画任何媒体，只按实际省略类型提示查看折叠回复/原帖。
  - 带父帖或引用的多图不在卡片重复展示，原图保留在 Telegram 折叠回复；混合媒体按比例/高度规则布局，单图高度上限 2600、比例上限 1.8。
  - 卡片负责按渲染上下文与 25s 总预算抓取头像/媒体/封面，最多 4 并发；媒体失败只记 5 分钟冷却，不画空框。
- 输出：PNG 超过 1,500,000 字节或高度超过 6000px 时整体缩放保留比例；卡片封面为顶部 1080×566 裁剪并底部渐隐；链接/文章面板有独立尺寸与缓存。
- 浏览器导出为 1620px PNG/JPEG，沿用同一媒体横排规则；网页/OG 卡片由服务端 `/api/card/{id}` 渲染，不开放公开上传缓存写入。

## 6. Telegram 规格

### 交互与队列

- `inline_query` 立即返回 12% 进度候选（24 字符进度条、5 种样式、灰色 footer + 追踪码），不等待上游解析；候选临时带「查看原帖」URL 按钮仅为获取 `inline_message_id`，选中后自动开始解析，无需点击按钮。Inline 最终 Rich 成功后约 2 秒触发一次 distinct reassert：仅在 `<footer>` 内容开头插入不可见零宽标记使 Telegram 接受为不同编辑，不改变任何卡片/媒体 URL（图片不会重载），footer 的 `via`/追踪码/链接仍可正常复制；`-p` photo 只做最终一次 photo edit，不做延迟 reassert；无 footer 的消息不 reassert。
- `chosen_inline_result` 进入独立队列（2 worker/32 队列），首次内容编辑携带空 `reply_markup` 一并清除临时按钮，不单独发送清键盘请求；慢解析更新进度，停止进度后才写最终 Rich Message；快速解析直接写结果。
- `inline_query`/`callback_query` 走快速队列（4/64），`message` 等走普通队列（4/64），`chosen_inline_result` 走 2/32，`guest_message` 走独立 `guest` 队列（2/32）；文本翻译的 `chosen_inline_result`（`result_id` 以 `xpost-t` 开头或 `query` 以 `fy` 开头）走独立 `fyTranslate` 队列（默认 2/32，环境变量可调），队列满 503；单条 240s 截止并捕获 panic；同 `update_id`、同用户消息与 guest/member 共享触发键去重。
- Inline 文本翻译（混合触发）：显式 `@bot fy <文本>`（大小写不敏感）仍按文本翻译（含 `fy https://...` 与 `fy -T ...`，不解析卡片）；未带 `fy` 时先复用 X 查询解析（`-T`/`-P`/`-f`/`-s`/`-r` 大小写不敏感、可组合、前置/后置、纯数字 ID、article 链接），解析成功始终走原卡片渠道；其余非空 query 自动作为文本翻译（保留内部空白/换行，仅去外层空白）。空 query 返回用法提示（说明 X 链接参数与文本翻译），整条 query ≥256 字符返回提示（引导私聊发送/转发或回复 `/fy`）。立即返回固定占位候选 + noop 键盘，不调用 Provider；chosen 后重新校验 query 边界/hash/长度（无前缀 query 也可选中，仍校验 source hash），在 `fyTranslate` 队列异步调用现有 Translator；成功样式按原文估算显示行数切换（每行约 22 全角/44 半角，硬换行+自动换行）：≤5 行为样式 C（`<p><b>译文</b></p>` + 译文 + `<hr/>` + `<p><b>原文</b></p>` + 原文，双语完整展开）；>5 行为样式 B（译文段落直接显示、无“译文”标签，原文折叠为 `<details><summary>原文（<源语言>）</summary>`，源语言按原文动态识别本地写法如 English/日本語/한국어/中文，无法判定时 summary 为 `原文`）；原文=译文只显示一份；无导出卡、无 via、成功无 #trace；Rich 被拒降级纯文本（短 `译文：`/`原文：`，长 `原文（<源语言>）：`），失败/限流为固定错误 + `#trace` 且不泄露原文/key；按 Telegram 用户限流，默认 6 次/分钟（`TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN`）。
- 直接消息：`/start`、`/help`（含 `/start@bot`、`/help@bot`）返回说明；私聊中有效 X 查询（链接/参数前置参数/纯数字 ID/article 链接，支持 `-f`、`-s`、`-t`/`-T`、`-p`、`-r`）仍走原解析卡片流程（先发 12% 占位再更新为 Rich Message；链接后的文字仍作为评论）；私聊中非命令、非有效 X 查询的文本/转发消息/带 caption 的媒体消息自动翻译：先回复触发消息发送 rich 12% 占位，译完编辑为最终翻译样式（rich 被拒降级纯文本，清空键盘），失败/限流/Translator 不可用给简短脱敏回复；输入上限 text ≤4096 / caption ≤1024 rune；同一消息去重。群组普通消息不自动翻译；群组仅当用户显式回复某条消息并发送 `/fy`（或 `/fy@botusername`，大小写不敏感且需匹配本 Bot）时翻译被回复消息的 `text` 或 `caption`（可来自媒体/转发等），先回复该触发消息发送 rich 占位再编辑最终译文；被回复消息无文本/caption 时回复简短提示；非回复 `/fy` 忽略，不改变现有 help、X 回复解析与 unsupported reply 逻辑。
- Member 回复 @BOT：Bot 在群内时，群/超级群必须显式 @BOT（`mention`/`text_mention`/`bot_command` 实体按 UTF-16 offset/length 识别；bot username 由 `getMe` 缓存或 `TELEGRAM_BOT_USERNAME` 覆盖），私聊可省略 @；仅当被回复消息为同聊天纯文字且恰好一个受支持 X 链接（`x.com`/`twitter.com` 及 `www.`/`mobile.`，受支持 status/article 路径，剥离 tracking query）时复用现有解析+翻译+卡片流程。非 X/空文本/多链接/不支持域或路径/媒体或 caption/相册/转发/频道/匿名/服务消息/`external_reply`/机器人或机器人富文本目标统一发送固定错误 `暂不支持该消息。请回复一条包含单个 X 链接的纯文字消息，并 @我。`（禁用 link preview，无原文/链接/via/#trace）；拒绝路径不调用 Service/Upstream/Translator/Card/Cache、不写业务 trace，仅允许最小去重与传输日志；非回复 service update 忽略；群无 @BOT 回复忽略（触发消息自身含直接 X 链接/纯 ID 时保留既有直接解析）；不扩展 `channel_post`，机器人富文本消息不再进入评论重渲染/删除流程。
- Telegram Guest Mode：当 Bot 不在群里时，通过 `guest_message` 接收非 secret 私聊/群/超级群的显式 @BOT 回复（content protection 群不产生 guest 事件）；Bot 无需入群。触发条件与 member 路径一致：触发消息显式 @BOT、被回复消息为同聊天纯文字且恰好一个受支持 X 链接（不含 flags/评论）；否则通过单次 `answerGuestQuery` 返回纯文本固定错误，不进入解析且不创建业务 trace。支持路径仅回答一次 `answerGuestQuery`（单个 `InlineQueryResultArticle` 纯文本占位，禁用预览、无临时键盘），随后用返回的 `inline_message_id` 复用现有 `deliver` 进度/Rich/卡片/翻译/失败 `#trace` 流程编辑同一条消息；任何 guest 路径都不向 guest `chat.id` 调用 `sendMessage`/`sendRichMessage`/`sendPhoto`，`answerGuestQuery` 失败/过期不重试、不二次 answer；guest 与 member 共享 `message:<chat.id>:<message_id>` 去重，重复 `guest_query_id` 只回答一次；拒绝路径不调用 Service/Upstream/Translator/Card/缓存/下载。启用前提：Bot 需绑定 active 且未封禁的 Fragment 用户名（fragment.com 获取/分配给 Bot，可能一次性费用）；未开启时替代方案为 inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。`/api/health` 另暴露 `guestQueue` 与 `telegramGuest`，`/metrics` 暴露 `xpost_guest_queue_depth`。
- 长评论：inline 上限 256 字符（超出返回「评论过长」提示并提示缩短后重发或改走私聊/转发/回复 `/fy` 翻译）；不再支持通过回复机器人富文本消息追加评论；直接消息链接后的文字仍作为评论。
- 进度阶段约 12% → 35% → 68%，最终写入结果（不再补写 90%）；进度与结果 footer 样式一致。

### Rich Message

- 用户名为 `<b>`，正文/引用/父帖/文章按阅读顺序放入折叠区；每层引用前有分隔线，引用层级用 `⤷` 箭头；主帖（含作者与正文）与上下文同处折叠区内，导出卡与来源 footer 在折叠外。
- 视频使用 `/api/video?u=...` 代理 `<video>`；卡片使用 `<figure><img src="<public>/api/card/..."/></figure>`；富文本 >32KB 时按代码降级变体（去媒体/卡片、卡片兜底、纯文本/错误提示）逐级重试。
- 长文章：短文章可组成正文；长文章折叠显示标题、via、按原始块顺序约 400 字 teaser 与完整 `x.com/i/article/...` 链接；不发布 Telegraph 页面。
- 媒体降级：独立多图按规则保留折叠区原图/相册（受整条消息 50 媒体预算约束）；无法保留时使用 `?telegram=album&noFold=1` 提示查看原帖；优先保留折叠区照片再考虑卡片。
- 所有 X 解析消息 footer 含原帖 `via` 链接与 `#<8位追踪码>`，与日志 `trace_id`、`/api/trace/{id}` 对应；文本翻译（inline/私聊/群组 `/fy`）成功消息无 via/#trace，失败消息仅保留可诊断 `#trace`。

### Webhook

- 必须配置 `TELEGRAM_BOT_TOKEN`；secret 为 `sha256(token)` 十六进制；请求体最多读取 1 MiB；先校验、入队，再异步处理。
- 应用启动时用 `TELEGRAM_PUBLIC_BASE` 自动 `setWebhook`（`allowed_updates` 含 `message, inline_query, callback_query, chosen_inline_result, guest_message`；Go 应用启动的 `SetWebhook` 在 `TELEGRAM_GUEST_QUERIES` 关闭时省略 `guest_message`，部署脚本当前始终包含 `guest_message` 且部署脚本在应用重启后也会 `setWebhook`，最终订阅以 `getWebhookInfo` 为准）；部署脚本也设置一次，默认 `drop_pending_updates=false`，仅在显式 `CLOADY_DROP_PENDING_UPDATES=1/true` 时清空。
- Guest Mode 能力：启动在 `SetWebhook` 成功后先以独立 `getMe` 预检 `supports_guest_queries`（不受 `TELEGRAM_BOT_USERNAME` 覆盖或 mention 缓存影响）：为 `true` 直接 `telegramGuest=enabled`，不调用 `setMySettings`（兼容 BotFather 已开启）；否则调用 `setMySettings({"supports_guest_queries": true})`（幂等、仅 token 存在且未关闭时），并在成功后再次 `getMe` 核对。Guest Mode 要求 Bot 绑定 active 且未封禁的 Fragment 用户名（fragment.com 获取/分配给 Bot，可能一次性费用）：绑定后可在 BotFather Mini App → Bot Settings → Guest Mode 开启，或由启动 `getMe`/`setMySettings` 检测/启用；未绑定时 BotFather/setMySettings 返回错误“Guest Mode requires an active, unbanned Fragment username assigned to this bot.”，`/api/health.telegramGuest=failed` 且 `degradedReasons` 含 `telegram_guest_failed`（日志记录脱敏 API `status`/`description` 或 outcome，不含 token/URL/裸 query id/用户内容），但不影响 inline/member/其他功能且不将 `ready` 设为 false；绑定后重启/重新部署触发启动检测（或手动开启后重启）。再次 `getMe` 失败只告警并保留已启用状态；返回 false 时 `telegramGuest=disabled` 且降级原因 `telegram_guest_disabled`。替代方案：inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。`TELEGRAM_GUEST_QUERIES=0/false/off/no`（忽略大小写/空白）显式关闭：`Handle` 忽略 `guest_message`、Go 应用启动的 `SetWebhook` 省略 `guest_message`（部署脚本当前仍可能写入）、启动跳过启用/核对且 `telegramGuest=disabled`；零值默认开启。

## 7. 可观测性与健康

- `GET /api/health`：`ok` 始终 true；`ready=cardReady`；`degraded` 由 `card_not_ready`/`telegram_webhook_failed`/`telegram_webhook_error`/`telegram_guest_failed`/`telegram_guest_disabled`/`deploy_log_failed` 决定；webhook `last_error_message` 缺失/空/`none`/`<nil>` 不算错误；暴露 webhook、deployLog、`telegramGuest`（`unknown`/`enabled`/`failed`/`disabled`）与队列深度（含 `guestQueue`、`fyTranslateQueue`）。
- `GET /metrics`：固定 label 指标，包含更新入队/丢弃/完成/失败、队列深度（含 `xpost_guest_queue_depth`）、卡片排队/等槽超时/活跃/完成/失败、`xpost_upstream_failures_total`、`xpost_translate_failures_total`。
- 日志：slog JSON/text，`LOG_LEVEL`/`LOG_FORMAT`；带 trace_id；脱敏 Bot token、Bearer 凭据、API key 与管理员密码；访问日志不写 query，业务日志不写正文/链接。
- Trace：上游请求/hedge/fallback/status/article、翻译、full/background-full、Telegram Bot 调用（`bot_start`/`bot_finish` + summary）均可在 `/api/trace/{id}` 查看。

## 8. 部署摘要

- Go 部署命令见 [docs/configuration.md](docs/configuration.md)：upload 来源必须 `--replace`；build 为打包内容 sha256 前 12 位（`go-...`，`BUILD_ID` 可覆盖）。
- 部署脚本保留既有应用变量（包括 `TELEGRAM_BOT_TOKEN`、`PROVIDER_CONFIG_KEY`、管理员密码变量、`PROVIDER_STORE_PATH` 自定义值等），写死契约变量（`PORT`、`BUILD`、`PUBLIC_DIR`、字体变量、`DEPLOY_LOG_CHAT`、`DEPLOY_NOTES`、`TELEGRAM_PUBLIC_BASE`、`PUBLIC_ASSET_BASE`）。
- Provider 配置位于 `/data/providers.json` 持久卷；`--replace` 删除旧应用前通过 S3 备份 `providers.json`/`.bak` 到本地 `data/provider-backups/<app>/`，新应用恢复并校验摘要；旧卷无文件默认 fail closed，需显式 `CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP=1` 或 `CLOADY_PROVIDER_BACKUP_FILE`。
- 部署后校验 `/api/version` 的 `build` 与 `startedAt`，并校验 Provider 文件可读；`fixx.cc.cd` TLS 证书仍需单独恢复。
- 部署完成消息附带 `<PUBLIC_BASE>/admin/providers` 完整管理页地址；未配置管理员口令时注明返回 404。
- 当前唯一跨重启业务数据是 Provider 加密配置；推文/翻译/卡片/trace/会话/限流均在内存，`--replace` 后重建。

## 9. 测试与验收

- 统一门禁：`npm run verify`（gofmt → Go 单测 → 指定 race 包 → Linux 构建 → 部署脚本单测 → 浏览器 E2E）；快速：`npm run verify -- --quick`；细节见 [docs/testing.md](docs/testing.md)。
- Go 单测不访问外网；上游/翻译/Telegram/媒体用本地 `httptest` 或注入替身；E2E 使用 `test/mock-upstream.mjs`，管理页 E2E 为 `test/admin-providers.e2e.mjs`。
- 必须覆盖的关键回归：quick/full 与后台补齐、卡片单飞/超时/取消/缓存上限、媒体代理重试与 page 切片、webhook 队列满 503、health 降级原因与错误脱敏、trace attempts 确定性、Admin 认证/CSRF/Origin/限流/key 脱敏、管理页登录/CRUD/排序/只写密钥/冲突重载/退出失效/模型拉取状态机/PC 与手机布局/无公开入口、部署 token 优先级与并发锁、部署日志管理页 URL、Provider store 版本冲突与迁移、Provider 分组回退/冷却/重试/errorClass/revision 隔离/整链测试与脱敏、公网 only-dark 语义 token/焦点环/二维码/媒体/标签/PC 与手机布局。

## 10. 禁止项与已知边界

- 不恢复 Telegraph 发布链路；长文章只做折叠 teaser + x.com 文章链接。
- 不让用户点击第二个解析按钮；inline 选中后必须自动解析。
- 不使用 emoji/字符充当 X 数据图标；不给二维码加白色底板/边框/quiet-zone。
- 不把 Noto Sans SC 作为卡片默认字体；不横向压扁文字；不返回纯色/1×1 占位图。
- 不引入已废弃的 `HOST`/`NODE_ENV`、磁盘卡片缓存或全局关闭限流等旧行为。
- 翻译链始终以 Provider 快照隔离请求，禁止让旧 revision 缓存或挂起结果串到新配置；Provider 存储不可用/未注入 ChainTester 时按真实错误返回 503，不伪装为已执行。

## 11. Admin UI 设计契约（#47，已实现）

- #44 `telegram-inline-fy.md`、#45 `telegram-reply-trigger.md`、#46 `provider-model-list.md`、#47 `ui-read-frog-alignment.md` 与 #48 公网暗色 UI 均已实现；当前行为以本文第 3 节、[docs/http-api.md](docs/http-api.md) 与对应设计/实现说明为准。
- #47 Admin UI：Admin 管理页采用 only-dark 语义 token/层级，并接入 `POST /admin/api/providers/{id}/models`，提供 idle/loading/error/empty/success 状态机、可搜索模型选择、未保存改动禁用提示与旧响应丢弃；不改变现有 API/存储/业务契约。
- 验收/共享文件详见设计文档与 `docs/testing.md`。
