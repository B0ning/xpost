# 测试

Go 服务（`go/`）是当前生产实现与主要测试对象；旧 Node 实现保留单元/回归测试与一个网页端审查 E2E，仅作行为参考。

## 命令

```bash
npm run verify                    # 完整门禁：gofmt、Go 单测、race、Linux 构建、Node 单测、浏览器 E2E
npm run verify -- --quick         # 快速门禁：gofmt、Go 单测、Node 单测（也可用 npm run verify:quick）
npm run test:e2e                  # 单独跑 Go 导出图浏览器 E2E（需要 Chrome/Edge）
node test/web-review.e2e.mjs      # 旧 Node 网页端审查 E2E（当前仍启动 server.js）
node test/admin-providers.e2e.mjs # AI Provider 管理页 E2E：Go 服务 + 临时加密 ProviderStore + PC/手机布局
```

Node 单测、部署脚本与浏览器 E2E 依赖仓库根 `node_modules`；新 worktree 首次运行前先执行 `npm install`（`node_modules/` 已忽略）。`scripts/verify.mjs` 是本地/CI 统一入口，任一步失败即退出非 0：

- **gofmt**：读取 `go/` 下所有 `.go` 文件，先归一化 CRLF→LF 再交给 `gofmt` 比较，因此在 Windows `core.autocrlf=true` 工作区也不会把换行误判为格式问题。
- **Go 单测**：`cd go && go test ./...`。
- **Go race**（仅完整模式）：`go test -race -count=1 ./internal/telegram ./internal/service ./internal/upstream ./internal/trace ./internal/translate`。
- **Linux 构建**（仅完整模式）：`GOOS=linux CGO_ENABLED=0 go build ./...`。
- **Node 单测**：`node --test test/xpost.test.js test/server-card.test.js test/edge-cases.test.js`（旧 Node 参考实现与部署工具测试）。
- **浏览器 E2E**（仅完整模式且未设置 `SKIP_E2E=1`）：依次 `test/export.e2e.mjs`、`test/web-review.e2e.mjs`（存在时）、`test/admin-providers.e2e.mjs`（存在时）。

`--quick` 跳过 race、Linux 构建与浏览器 E2E。设置 `SKIP_E2E=1` 时完整模式会跳过 export、web-review 与 admin-providers 三个浏览器 E2E 并打印说明。

### 浏览器 E2E

- `test/export.e2e.mjs` 使用 `@napi-rs/canvas` 与 `playwright-core`：本地构建并启动 Go `xpostd`（不是旧 `server.js`），配合 `test/mock-upstream.mjs` 假上游完成浏览器导出、下载、二维码解码和 JPEG 分页。临时目录 `xpost-e2e-*` 在结束时清理。找不到 Chrome/Edge 时失败（可通过 `CHROME_PATH` 指定）；显式 `SKIP_E2E=1` 才跳过。
- `test/admin-providers.e2e.mjs` 构建并启动 Go `xpostd`，显式设置临时管理员环境变量 `ADMIN_PASSWORD`、`PROVIDER_STORE_PATH`、`PROVIDER_CONFIG_KEY` 与 `ALLOW_PRIVATE_AI_BASE=1`，使用本地 mock Provider 验证登录/限流/404、Provider 与分组 CRUD/排序/启停、密钥只写不回显、单 Provider 测试（慢请求期间切换 Provider/保存/重载/退出均不串结果，旧会话延迟 401 不登出新会话）、整链成功结果与失败 attempt/category/errorClass 展示、Provider 存储未就绪（如缺少 `PROVIDER_CONFIG_KEY`）的友好提示、版本冲突重载、退出失效、PC 1440 与手机 390 布局以及无公开入口；同时断言请求/响应/页面文本/日志不泄露 API key 或上游原始响应。临时加密存储、临时目录 `xpost-admin-e2e-*` 与 mock 在结束时清理；最终验收截图保存在 `test-results/admin-providers/`（`desktop-1440.png`、`mobile-390.png`）。需要 Chrome/Edge（`CHROME_PATH` 可指定），找不到时失败，`SKIP_E2E=1` 时跳过。
- `test/web-review.e2e.mjs` 当前仍启动旧 `server.js`（`RATE_LIMIT_DISABLED=1`）并验证 `public/` 的网页布局/媒体/二维码/响应式行为；截图输出到 `test-results/web-review/`。找不到 Chrome/Edge 时它会退出 0（跳过），与 export/admin-providers E2E 的行为不同。旧 Node 使用自己的环境变量与默认值（如旧端口 8787），与 Go 生产配置无关。
- `test-results/` 已被 `.gitignore` 忽略；本地跑完 E2E 后可删除其中产物。

## Go 测试文件

| 包 | 覆盖范围 |
| --- | --- |
| `internal/app` | 路由、Admin 管理页静态壳/API 挂载、自动注入 ProviderStore/Translator/ChainTester、部署日志含管理页完整地址、卡片缓存/单飞/超时/上传/封面/链接面板、媒体代理（含 page 切片）、OG/静态页、webhook 与三队列、限流、health/metrics、trace 注入、翻译回退指标 |
| `internal/admin` | 管理员开关（API 404）、会话/登录/登出、Cookie 属性与轮换、CSRF/Origin/Referer、登录/测试限流、Provider CRUD/ETag/revision/API key 只写与脱敏、Provider 单测分类、ChainTester 注入/不可用/chain 结果 errorClass 脱敏、持久化错误分类、安全响应头 |
| `internal/provider` | 加密文件存储、原子写与 `.bak`、revision 并发/冲突、key 保留/清除/替换、旧 `TRANSLATE_*` 引导、校验与 SSRF/重定向策略、HTTP 客户端 |
| `internal/service` | Base/Full 缓存与单飞、调用方取消分离、partial 缓存、引用链/父帖链、文章反查与翻译预算/并发、Provider revision 变化时旧翻译/Full flight 取消、文章翻译缓存失效、旧文章翻译结果丢弃与缓存隔离 |
| `internal/upstream` | FxTwitter/vxTwitter/备用域、hedge/fallback、超时/重试/404、文章镜像候选、attempts 计数与 trace 脱敏 |
| `internal/telegram` | inline/chosen/callback/私聊、进度与交付时序、降级变体、评论/去重、bot audit 摘要 |
| `internal/rich` | Rich HTML 语法、引用层级、文章 teaser/预算、媒体与链接卡、转义 |
| `internal/card` | Canvas 导出卡、字体/emoji/回退链、嵌套引用、媒体规则、封面裁剪、6000px/PNG 上限缩放、媒体失败冷却 |
| `internal/translate` | 翻译请求、超时/校验失败重试、缓存/单飞、回显/非中文检测、取消语义、Provider 分组回退/冷却/重试/errorClass/revision 隔离、ChainTest 与 legacy `TRANSLATE_*` 兼容 |
| `internal/textutil` | CJK/Latin 空格、UAX #14 断行、链接 URL 处理 |
| `internal/trace` | 环形容量、事件顺序、Bot 调用摘要、私有事件公开脱敏 |
| `internal/logging` | 日志级别/格式、`trace_id` 注入、token/Bearer/已注册 secret 脱敏 |
| `internal/model` | 归一化、媒体/视图/引用/文章模型、图片页计算 |

Go 测试默认不访问外网：上游、翻译、媒体、Telegram Bot API 都用 `httptest`、注入 client 或本地替身。

## 单独运行

```bash
cd go && go test -count=1 ./...
cd go && go test -race -count=1 ./internal/telegram ./internal/service ./internal/upstream ./internal/trace ./internal/translate
cd go && go test -race -count=1 ./internal/admin ./internal/provider ./internal/app
cd go && GOOS=linux CGO_ENABLED=0 go build ./...
npm test
node --check scripts/deploy.mjs scripts/deploy-lib.mjs scripts/verify.mjs
node test/admin-providers.e2e.mjs # AI Provider 管理页浏览器 E2E（需要 Chrome/Edge）
SKIP_E2E=1 npm run verify          # 完整门禁但显式跳过三个浏览器 E2E
SKIP_E2E=1 npm run test:e2e        # 单独显式跳过导出 E2E
```

## 新增测试约定

- 默认不访问外网；上游用 `httptest` 或注入 `HTTPClient`/transport，翻译用假服务器，Telegram 用假 `request`/Bot API 替身，不要调用真实 Bot API。
- 需要临时文件/Store 的测试用 `t.TempDir()`，结束时由测试框架清理，不把临时产物写入仓库；admin-providers E2E 的临时目录、mock 服务同样自动清理，截图目录被 `.gitignore` 忽略。
- Admin 测试注入可控时钟并直接使用 `httptest` harness；Provider 测试使用临时加密存储和假上游，断言响应/日志/页面不含 API key、管理员密码、上游原始正文；Go 回归同时覆盖管理页外壳在管理员未配置时的 200/API 404 行为以及部署日志中的完整管理页地址。
- 新增行为要捕获用户可见回归：例如 quick/full 与后台补齐、卡片超时/单飞/取消分类、上传同源与尺寸限制、媒体代理重试/超时/无占位、webhook 队列满 503、health `degradedReasons`、trace attempts 计数、Admin CSRF/Origin/限流与 key 脱敏、管理页冲突重载/退出失效/移动端布局、Provider 分组回退/冷却/重试/errorClass、revision 热更新隔离旧翻译/Full 结果、整链测试与脱敏。
- 队列/并发测试用容量 1 的通道、同步信号或假 handler 验证拒绝与计数，尽量避免依赖睡眠；涉及随机时序的测试用 channel 显式同步。
- 卡片测试使用小型合成 PNG/JPEG 或 mock transport，避免下载真实媒体；浏览器 E2E 使用本地 mock 上游并清理临时目录。
