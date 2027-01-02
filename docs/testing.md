# 测试

Go 服务（`go/`）是当前唯一生产实现与主要测试对象；Node 仅用于部署脚本单测与浏览器 E2E。浏览器 E2E 均构建并启动 Go `xpostd`。

## 命令

```bash
npm run verify                    # 完整门禁：gofmt、Go 单测、race、Linux 构建、部署脚本单测、浏览器 E2E
npm run verify -- --quick         # 快速门禁：gofmt、Go 单测、部署脚本单测（也可用 npm run verify:quick）
npm run test:e2e                  # 单独跑 Go 导出图浏览器 E2E（需要 Chrome/Edge）
node test/web-review.e2e.mjs      # 公网解析页审查 E2E：Go xpostd + mock 上游（only-dark token、布局、媒体、二维码）
node test/admin-providers.e2e.mjs # AI Provider 管理页 E2E：Go 服务 + 临时加密 ProviderStore + PC/手机布局
```

部署脚本单测与浏览器 E2E 依赖仓库根 `node_modules`；新 worktree 首次运行前先执行 `npm install`（`node_modules/` 已忽略）。`scripts/verify.mjs` 是本地/CI 统一入口，任一步失败即退出非 0：

- **gofmt**：读取 `go/` 下所有 `.go` 文件，先归一化 CRLF→LF 再交给 `gofmt` 比较，因此在 Windows `core.autocrlf=true` 工作区也不会把换行误判为格式问题。
- **Go 单测**：`cd go && go test ./...`。
- **Go vet**：`cd go && go vet ./...`；检测到 `govulncheck` 时额外运行 `govulncheck ./...`（未安装则打印跳过提示）。
- **Go race**（仅完整模式）：`go test -race -count=1 ./internal/app ./internal/admin ./internal/card ./internal/provider ./internal/telegram ./internal/service ./internal/upstream ./internal/trace ./internal/translate`。
- **Linux 构建**（仅完整模式）：`GOOS=linux CGO_ENABLED=0 go build ./...`。
- **部署脚本单测**：`node --test test/deploy-lib.test.js`（打包清单、Provider 持久卷迁移、S3 SigV4 签名/备份恢复、build 标识与 webhook 开关、符号链接/仓库外路径拒绝、Cloady HTTPS origin 与 S3 HTTPS 边界）。
- **浏览器 E2E**（仅完整模式且未设置 `SKIP_E2E=1`）：依次 `test/export.e2e.mjs`、`test/web-review.e2e.mjs`（存在时）、`test/admin-providers.e2e.mjs`（存在时）。

`--quick` 跳过 race、Linux 构建与浏览器 E2E。设置 `SKIP_E2E=1` 时完整模式会跳过 export、web-review 与 admin-providers 三个浏览器 E2E 并打印说明。

### 浏览器 E2E

- `test/export.e2e.mjs` 使用 `@napi-rs/canvas` 与 `playwright-core`：本地构建并启动 Go `xpostd`，配合 `test/mock-upstream.mjs` 假上游完成浏览器导出、下载、二维码解码和 JPEG 分页。临时目录 `xpost-e2e-*` 在结束时清理。找不到 Chrome/Edge 时失败（可通过 `CHROME_PATH` 指定）；显式 `SKIP_E2E=1` 才跳过。
- `test/admin-providers.e2e.mjs` 构建并启动 Go `xpostd`，显式设置临时管理员环境变量 `ADMIN_PASSWORD`、`PROVIDER_STORE_PATH`、`PROVIDER_CONFIG_KEY` 与 `ALLOW_PRIVATE_AI_BASE=1`，使用本地 mock Provider（`POST /v1/chat/completions` 与 `GET /v1/models` 成功/空/401/429/5xx/畸形/超时）验证登录/限流/404、Provider 与分组 CRUD/排序/启停、密钥只写不回显、单 Provider 测试（未保存草稿可用，慢请求期间切换 Provider/保存/重载/退出均不串结果，旧会话延迟 401 不登出新会话；连接字段变更清旧结果）、模型拉取 UI（未保存直接拉取/选择模型/再保存，loading/error+重试/empty/success 可搜索列表选择/手动输入/编辑连接字段失效/本地 429 Retry-After/切换 Provider 丢弃旧响应/不泄漏密钥或上游正文）、整链成功结果与失败 attempt/category/errorClass 展示、Provider 存储未就绪（如缺少 `PROVIDER_CONFIG_KEY`）的友好提示、版本冲突重载、退出失效、PC 1440 与手机 390 布局以及无公开入口；同时断言请求/响应/页面文本/日志不泄露 API key 或上游原始响应。临时加密存储、临时目录 `xpost-admin-e2e-*` 与 mock 在结束时清理；最终验收截图保存在 `test-results/admin-providers/`（`desktop-1440.png`、`mobile-390.png`）。需要 Chrome/Edge（`CHROME_PATH` 可指定），找不到时失败，`SKIP_E2E=1` 时跳过。
- `test/web-review.e2e.mjs` 本地构建并启动 Go `xpostd`（临时目录 `xpost-web-review-*` 结束时清理），配置 `PUBLIC_DIR`、字体变量与 `test/mock-upstream.mjs` 假上游，并校验 `/api/version` 运行在 Go 构建 `web-review` 上。覆盖 only-dark 语义 token、焦点环、首页和解析页布局：桌面和手机的主帖右上角只有一个深底浅色二维码，按显示尺寸可解码，窄屏长用户名不与二维码重叠；桌面操作栏吸顶，手机底部操作栏固定且触控目标 ≥44px。另验证标签、媒体、父帖/引用、查看器、导出、复制和重试。截图输出到 `test-results/web-review/`。找不到 Chrome/Edge 时退出 0（跳过），与 export/admin-providers E2E 不同。
- `test-results/` 已被 `.gitignore` 忽略；本地跑完 E2E 后可删除其中产物。

## 发布与诊断契约验证

- 解析：GET/HEAD 弱 ETag、304/无正文，HTTP 499/504/404/502；quick/Full 诊断关联，缺失或无效 continuation 正常回退；Base/Full 3 分钟、partial 30 秒、两个独立后台槽位与去重。
- 媒体：精确主机/显式后缀、路径段边界、重定向逐跳校验、HLS 清单与资源分流；有效媒体关联应保留自己的 trace，失效/缺失不阻断媒体加载。
- 发布：相同 preflight 的 dry-run 不写远端；原地更新与显式重建；托管 Go 启动和健康探针不写 Telegram 设置；验收精确产物身份、ProviderStore 就绪及私信恢复不重复发送已确认消息。发布实操检查见 [运维手册](operations.md#正式发布)。

## Go 测试文件

| 包 | 覆盖范围 |
| --- | --- |
| `internal/app` | 路由、Admin 管理页静态壳/API 挂载（含 Provider 模型拉取路由挂载与无落盘）、自动注入 ProviderStore/Translator/ChainTester、HTTP 诊断号、关联和终态、卡片缓存/单飞/超时/封面/链接面板、关闭 POST 上传（404）、有界准入（解析/单飞/图片/视频）、像素炸弹拦截、媒体代理（含 page 切片）、OG/静态页、webhook 与五队列（含 guest 独立 2/32、`fyTranslate` 隔离/满 503）、自管 Guest Mode 启动启用/能力核对（先独立 `getMe` 预检 true 跳过 `setMySettings`，否则 `setMySettings` 成功·400 失败·跳过并在成功后复核、`getMe` 失败仍启用、`allowed_updates`、`TELEGRAM_GUEST_QUERIES` opt-out、health `telegramGuest`/`guestQueue` 与降级原因、失败告警脱敏 `status`/`description` 不含 token/URL）、`fy`/`TELEGRAM_BOT_USERNAME` 配置环境变量、限流、health/metrics、trace 注入、翻译回退指标、legacy 非 HTTPS 不发请求 |
| `internal/admin` | 管理员开关（API 404）、会话/登录/登出、Cookie 属性与轮换、CSRF/Origin/Referer、登录/测试/模型拉取限流、Provider CRUD/ETag/revision/API key 只写与脱敏、Provider 单测分类、Provider 模型拉取（成功过滤/去重/空列表、认证/CSRF/Origin/JSON/405/404、上游/网络/超时/取消/重定向/畸形/超 1 MiB 分类、无 key/原文泄漏、revision 与文件无变化、存储错误、与测试共享限流）、ChainTester 注入/不可用/chain 结果 errorClass 脱敏、持久化错误分类、安全响应头 |
| `internal/provider` | 加密文件存储、原子写与 `.bak`、revision 并发/冲突、key 保留/清除/替换、旧 `TRANSLATE_*` 引导、校验与 SSRF/重定向策略、ModelsURL、HTTP 客户端 |
| `internal/service` | Base/Full 缓存与单飞、调用方取消分离、partial 缓存、引用链/父帖链、文章反查与翻译预算/并发、Provider revision 变化时旧翻译/Full flight 取消、文章翻译缓存失效、旧文章翻译结果丢弃与缓存隔离 |
| `internal/upstream` | FxTwitter/vxTwitter/备用域、hedge/fallback、超时/重试/404、文章镜像候选、attempts 计数与 trace 脱敏 |
| `internal/telegram` | inline/chosen/callback/私聊、混合文本翻译（inline 零关键字优先 X 解析/`fy` 兼容/占位/异步翻译/hash 校验/256 提示、私聊文本/转发/媒体 caption 自动翻译与 rich 占位→编辑/plain 降级/限流/失败脱敏/去重、群组回复 `/fy` 与 `/fy@bot` text/caption 翻译/空回复提示/非回复忽略）、回复 @BOT 触发矩阵（getMe 缓存/mention/text_mention/bot_command/UTF-16 实体/受支持链接/媒体·caption·相册·转发·频道·服务·机器人富文本拒绝/无业务 trace 与无 Service·Upstream·Translator 调用/媒体组去重）、Guest Mode（`guest_message` 触发/拒绝矩阵、`answerGuestQuery` 单次占位/固定错误/失败不重试、no-chat-send、共享去重、`EnableGuestQueries` 幂等与日志脱敏、独立 `getMe.supports_guest_queries` 核对与 `GuestErrorSummary` 脱敏摘要、`TELEGRAM_GUEST_QUERIES` opt-out 忽略更新与 Go 启动 `SetWebhook` 的 `allowed_updates` 省略 `guest_message`）、进度与交付时序、降级变体、去重、bot audit 摘要 |
| `internal/rich` | Rich HTML 语法、引用层级、文章 teaser/预算、媒体与链接卡、转义、文本翻译折叠与截断/纯文本降级 |
| `internal/card` | Canvas 导出卡、字体/emoji/回退链、全部可见 Unicode 字符必须留下墨迹、复杂文字排版与参考 HarfBuzz 逐字形一致、并发渲染、嵌套引用、媒体规则、封面裁剪、6000px/PNG 上限缩放、媒体失败冷却 |
| `internal/translate` | 翻译请求、超时/校验失败重试、缓存/单飞、回显/非中文检测、提示词注入边界、领域术语原文校验、取消语义、Provider 分组回退/冷却/重试/errorClass/revision 隔离、ChainTest 与 legacy `TRANSLATE_*` 兼容 |
| `internal/textutil` | CJK/Latin 空格、UAX #14 断行、链接 URL 处理 |
| `internal/trace` | 环形容量、事件顺序、Bot 调用摘要、保留/淘汰边界与私有诊断脱敏 |
| `internal/logging` | 日志级别/格式、`trace_id` 注入、token/Bearer/已注册 secret 脱敏 |
| `internal/model` | 归一化、媒体/视图/引用/文章模型、图片页计算 |

Go 测试默认不访问外网：上游、翻译、媒体、Telegram Bot API 都用 `httptest`、注入 client 或本地替身。

## 单独运行

```bash
cd go && go test -count=1 ./...
cd go && go test -race -count=1 ./internal/telegram ./internal/service ./internal/upstream ./internal/trace ./internal/translate
cd go && go test -race -count=1 ./internal/admin ./internal/provider ./internal/app
cd go && GOOS=linux CGO_ENABLED=0 go build ./...
npm test                          # 部署脚本单测（test/deploy-lib.test.js）
node --check scripts/deploy.mjs scripts/deploy-lib.mjs scripts/verify.mjs
node test/admin-providers.e2e.mjs # AI Provider 管理页浏览器 E2E（需要 Chrome/Edge）
SKIP_E2E=1 npm run verify          # 完整门禁但显式跳过三个浏览器 E2E
SKIP_E2E=1 npm run test:e2e        # 单独显式跳过导出 E2E
```

## 公网 UI 验收（#48）

`node test/web-review.e2e.mjs`（Go-backed `xpostd`）与 `node test/export.e2e.mjs` 覆盖公网解析页：only-dark 语义 token/焦点环、桌面与手机的帖内二维码可解码且保持深底浅色、译文/原文标签顺序与颜色、桌面吸顶及手机底部固定操作栏、媒体、查看器和导出预览；截图位于 `test-results/web-review/*.png`（已被 `.gitignore` 忽略）。

## Admin UI 验收（#47）

`node test/admin-providers.e2e.mjs` 已纳入常规测试，覆盖 mock `GET /v1/models` 的成功/空/401/429/5xx/畸形/超时与模型拉取 UI 的未保存草稿直接拉取/测试/再保存、idle/loading/error+重试/empty/success 搜索选择/手动输入/编辑连接字段失效/本地 429 Retry-After/旧响应丢弃/无 key 或上游正文泄漏；同时保持 CRUD/ETag/冲突/整链测试/PC 1440 与手机 390 布局/44px 触控与无公开入口检查。截图输出到 `test-results/admin-providers/desktop-1440.png`、`mobile-390.png`（已被 `.gitignore` 忽略）。

`#76` 混合文本翻译已实现并纳入常规测试：`cd go && go test -count=1 ./internal/telegram ./internal/app ./internal/rich`；`go test -race -count=1 ./internal/telegram ./internal/trace`；`fy` 语法/样式回归见 `fy_test.go`，混合触发与私聊/群组投递见 `fy_trigger_test.go`，真实 Telegram 客户端/群隐私 smoke 需线上补验。
`#45 回复 @BOT` 已实现并纳入常规测试：`cd go && go test -count=1 ./internal/telegram ./internal/app ./internal/service ./internal/rich`；`go test -race -count=1 ./internal/telegram ./internal/trace`；真实群隐私/客户端 smoke 需线上补验。
Telegram Guest Mode 已实现并纳入常规测试：`cd go && go test -count=1 ./internal/telegram ./internal/app`；`go test -race -count=1 ./internal/telegram ./internal/app`；矩阵详见 [design/telegram-guest-mode.md](./design/telegram-guest-mode.md) §8.1；真实 Telegram Guest Mode/BotFather/隐私群 smoke 需线上补验，不能用 fake 结果代替。
`#46 模型拉取 API` 与 `#47 Admin UI` 已实现并纳入常规测试：`cd go && go test -count=1 ./internal/admin ./internal/provider ./internal/app`；`go test -race -count=1 ./internal/admin ./internal/provider`；UI E2E 见上方 `node test/admin-providers.e2e.mjs`。

- 通用文档/脚本检查：`git diff --check`、`node --check scripts/deploy.mjs scripts/deploy-lib.mjs scripts/verify.mjs`；最终按 `docs/testing.md` 跑 `npm run verify`（Chrome/Edge 不可用时显式 `SKIP_E2E=1`，不可默认跳过）。
- Telegram 无法本机直连：单元用 fake Bot API/Update fixture；真实群隐私/客户端验收需线上执行并记录实际结果，不虚报。
- 设计契约/验收/共享文件分别见 `docs/design/telegram-inline-fy.md`、`telegram-reply-trigger.md`、`provider-model-list.md`、`ui-read-frog-alignment.md`。

## 诊断回归矩阵

| 验收场景 | 本地替身/回归位置 |
| --- | --- |
| 输入拒绝、429、503、成功单终态、上游超时 | `go/internal/app/diagnostic_matrix_test.go`（`TestDiagnosticReferenceMatrixHTTPErrorAndAccessBoundary`、`TestDiagnosticMatrixSuccessSingleTerminalAndRetention`、`TestDiagnosticMatrixUpstreamTimeoutTerminal`） |
| webhook 入队、worker 等待、完成/重放、队列满拒绝、超时分类与停机丢弃 | `TestDiagnosticMatrixWebhookQueueLifecycleAndReplay`、`TestDiagnosticMatrixQueueRejectAndTimeoutClassification`、`workers_test.go` 的 lifecycle 边界用例 |
| quick/full、partial、后台共享与回退 | `TestWebQuickBackgroundFullAssociatesTrace`、`TestPartialFullCardAndCoverRecoverAfterProvider504`、`TestHTTPQuickFullContinuationAnd304` |
| Telegram inline/chosen/callback 归属与 Guest 占位失败 | `telegram_test.go` 的 lineage 用例、`guest_test.go` 的 `TestGuestAnswerFailuresAreNotRetried` 与 `TestRejectedGuestKeepsTransportTraceUntracked` |
| Provider 回退与脱敏 | `TestDiagnosticMatrixProviderFallbackTraceAndRedaction` 加 `internal/translate/fallback_test.go` |
| 媒体流中断与错误分类 | `TestDiagnosticMatrixMediaInterruptionKeepsReference`、`media_test.go` |
| 发布 run_id、build/产物/dist/私信关联 | `node --test test/deploy-lib.test.js` |
| trace 淘汰、重启后不存在、匿名访问拒绝与授权日志回查 | `TestDiagnosticMatrixSuccessSingleTerminalAndRetention`；平台日志保留/跨实例证据见 [运维手册](operations.md)，不能由本地测试替代 |

## 新增测试约定

- 默认不访问外网；上游用 `httptest` 或注入 `HTTPClient`/transport，翻译用假服务器，Telegram 用假 `request`/Bot API 替身，不要调用真实 Bot API。
- 需要临时文件/Store 的测试用 `t.TempDir()`，结束时由测试框架清理，不把临时产物写入仓库；admin-providers E2E 的临时目录、mock 服务同样自动清理，截图目录被 `.gitignore` 忽略。
- Admin 测试注入可控时钟并直接使用 `httptest` harness；Provider 测试使用临时加密存储和假上游，断言响应/日志/页面不含 API key、管理员密码、上游原始正文；Go 回归同时覆盖管理页外壳在管理员未配置时的 200/API 404 行为以及部署日志中的完整管理页地址。
- 新增行为要捕获用户可见回归：例如 quick/full 与后台补齐、卡片超时/单飞/取消分类、卡片 POST 关闭与共享缓存隔离、有界准入 503、像素炸弹拦截、媒体代理重试/超时/无占位、webhook 队列满 503、health `degradedReasons` 与错误脱敏、trace attempts 计数与授权诊断字段、Admin CSRF/Origin/限流与 key 脱敏、TRUSTED_PROXIES XFF 解析、管理页冲突重载/退出失效/移动端布局、模型拉取/测试的未保存草稿与连接字段失效/旧响应丢弃/无 key 泄漏、Provider 分组回退/冷却/重试/errorClass、revision 热更新隔离旧翻译/Full 结果、整链测试与脱敏、inline reassert 防闪回（不改卡片/媒体 URL、footer 开头不可见标记不污染追踪码、photo 不延迟 reassert）。
- 队列/并发测试用容量 1 的通道、同步信号或假 handler 验证拒绝与计数，尽量避免依赖睡眠；涉及随机时序的测试用 channel 显式同步。
- 卡片测试使用小型合成 PNG/JPEG 或 mock transport，避免下载真实媒体；浏览器 E2E 使用本地 mock 上游并清理临时目录。
