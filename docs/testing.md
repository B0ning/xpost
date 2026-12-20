# 测试

## 命令

```bash
npm run verify                # 完整门禁：gofmt、Go 单测、race、Linux 构建、Node 单测、浏览器 E2E
npm run verify -- --quick     # 快速门禁：gofmt、Go 单测、Node 单测
npm run test:e2e              # 单独跑浏览器导出图 E2E（需要 Chrome/Edge）
node test/web-review.e2e.mjs  # 网页端审查 E2E：PC/手机布局、二维码、完整媒体与标签
node test/admin-providers.e2e.mjs # AI Provider 管理页 E2E：Go 服务 + 临时加密 ProviderStore + PC/手机布局
```

`scripts/verify.mjs` 是本地和 CI 的统一入口；默认 `verify` 按 gofmt → Go 单测 → race → Linux 构建 → Node 单测 → 浏览器 E2E 顺序全跑，失败时退出非 0；`--quick` 只跑 gofmt → Go 单测 → Node 单测。
`test/export.e2e.mjs` 会用本地 mock 上游启动编译出的 Go `xpostd`（不是遗留 `server.js`），下载文件写入独立的 `xpost-e2e-*` 临时目录并在结束时清理。找不到 Chrome/Edge 时默认失败；本地显式设置 `SKIP_E2E=1` 时 `verify` 会同时跳过 export、web-review 与 admin-providers 浏览器 E2E 并打印说明。`verify` 在未跳过时会一并执行已合入的 `test/web-review.e2e.mjs`（网页端审查 E2E 的截图保存在 `test-results/web-review/`）与 `test/admin-providers.e2e.mjs`（AI Provider 管理页 E2E）。

`test/admin-providers.e2e.mjs` 构建并启动 Go `xpostd`，显式设置临时管理员口令 env、`PROVIDER_STORE_PATH`、`PROVIDER_CONFIG_KEY` 与 `ALLOW_PRIVATE_AI_BASE=1`，使用本地 mock Provider 验证登录/限流/404、Provider 与分组 CRUD/排序/启停、密钥只写不回显、单 Provider 测试（慢请求期间切换 Provider/保存/重载/退出均不串结果，旧会话延迟 401 不登出新会话）、#25 接线后的整链成功结果与失败 attempt/category/errorClass 展示、Provider 存储未就绪（如缺少 `PROVIDER_CONFIG_KEY`）的友好提示、版本冲突重载、退出失效、PC 1440 与手机 390 布局以及无公开入口。临时加密存储和 mock 在结束时会清理；最终验收截图保存在 `test-results/admin-providers/`（`desktop-1440.png`、`mobile-390.png`）。

Go 测试不访问外网：上游、翻译、媒体都用本地注入或 mock。`npm test` 仍保留旧 Node 参考实现的回归测试；`node test/web-review.e2e.mjs` 当前仍针对 `public/` 与遗留 `server.js`，在迁移完成前保留。

## Go 测试文件

| 包 | 覆盖范围 |
| --- | --- |
| `internal/app` | 路由、卡片缓存/并发、媒体代理、OG、webhook 队列/限流、metrics、health、admin 页面与 API 挂载 |
| `internal/admin` | 管理员会话/登录/CSRF/限流、Provider 配置 API、密钥只写、单 Provider/整链测试 |
| `internal/provider` | Provider 配置模型/校验、AES-256-GCM 加密存储、legacy 环境变量迁移 |
| `internal/rich` | Rich HTML 语法、引用层级、文章预算/teaser、统计/标签、媒体与链接卡 |
| `internal/card` | Canvas 导出卡、字体、嵌套引用、封面裁剪 |
| `internal/service` | 推文缓存/单飞、引用链、父帖链、文章反查 |
| `internal/telegram` | inline/chosen/私聊、进度、降级链、命令与评论 |
| `internal/upstream` | FxTwitter/vxTwitter 归一化、超时、重试、404 |
| `internal/translate` | 翻译调用、超时、失败重试、回显检测 |
| `internal/textutil` | CJK/Latin 空格、UAX #14 断行 |

## 单独运行

```bash
cd go && go test ./...        # 单元 + 集成
cd go && go test -race -count=1 ./internal/telegram ./internal/service ./internal/upstream ./internal/trace ./internal/translate
cd go && GOOS=linux go build ./...
npm test
node test/admin-providers.e2e.mjs # AI Provider 管理页浏览器 E2E（需要 Chrome/Edge）
SKIP_E2E=1 npm run verify      # 仅本地显式跳过浏览器 E2E（仍跑其余门禁）
SKIP_E2E=1 npm run test:e2e    # 仅本地显式跳过导出 E2E
```

## 新增测试约定

- 默认不访问外网；上游行为先用 `httptest` 或注入 client。
- 测试要能捕获用户可见回归：例如「显示更多」预算、文章 via 指向、封面 16:9、队列满 503。
- 涉及 Telegram 的测试优先注入假 `request`，不要调用真实 Bot API。
- 卡片测试使用 1×1 PNG 或 mock 图片，避免下载真实媒体。
- 队列/并发测试用容量 1 的通道和假 handler，验证拒绝与计数，不依赖睡眠。
