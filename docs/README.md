# XPost 项目文档

XPost 把 x.com / twitter.com 的帖子转换成可分享的网页解析页、聊天预览卡片和 Telegram 富文本消息。当前生产实现是 **Go 服务（`go/`）**；核心目标是**首屏快**：基础数据先返回，翻译、引用、父帖和导出卡在后台补全。

## 文档索引

| 文档 | 内容 |
| --- | --- |
| [architecture.md](./architecture.md) | 模块职责、数据流、缓存、队列、媒体与导出卡管线 |
| [http-api.md](./http-api.md) | HTTP 路由、参数、错误、限流、缓存头、Telegram webhook、Admin 管理页与 API |
| [configuration.md](./configuration.md) | Go 环境变量、Provider 存储、部署、运维与故障排查 |
| [testing.md](./testing.md) | Go/Node 测试命令、E2E、mock 与测试约定 |

### 当前功能设计（#43–#48，已实现）

| 设计文档 | 对应 issue / 内容 |
| --- | --- |
| [design/telegram-inline-fy.md](./design/telegram-inline-fy.md) | #44 Inline `fy` 文本翻译、队列/限流、消息样式与验收 |
| [design/telegram-reply-trigger.md](./design/telegram-reply-trigger.md) | #45 回复 @BOT 检测 X 链接、严格类型拦截、固定错误与隐私边界 |
| [design/provider-model-list.md](./design/provider-model-list.md) | #46 Admin 模型拉取 API 契约、安全/限流/错误与验收 |
| [design/ui-read-frog-alignment.md](./design/ui-read-frog-alignment.md) | #47 Admin UI 与 #48 公网解析页的 Read Frog clean-room 视觉/UX 对齐 |

### 计划中设计（#57–#59，设计定稿待实现）

| 设计文档 | 对应 issue / 内容 |
| --- | --- |
| [design/telegram-guest-mode.md](./design/telegram-guest-mode.md) | #57–#59 Telegram Guest Mode：无需入群回复 @BOT 解析、单次 `answerGuestQuery`、独立队列、能力开启/运维与验收；#57 设计、#58 handler、#59 能力/运维 |

## 快速开始（Go）

```bash
cd go
go test -count=1 ./...
go build -o xpostd ./cmd/xpostd

PORT=3099 \
PUBLIC_DIR=../public \
FONT_FILE=../assets/fonts/PingFangSC-Medium.ttf \
FONT_FILE_SEMIBOLD=../assets/fonts/PingFangSC-Semibold.ttf \
./xpostd
```

打开 `http://127.0.0.1:3099/`。Go 服务默认监听 `:PORT`（默认 `3000`），不读取 Node 的 `HOST`/`NODE_ENV`。生产部署由根 Dockerfile 提供 `/app/public` 与字体变量。

可选的 AI Provider 独立管理页位于 `<PUBLIC_BASE>/admin/providers`（不挂首页/解析页导航，`noindex,nofollow`，暗色 PC 双栏/手机单列）。需要设置管理员环境变量 `ADMIN_PASSWORD`、`PROVIDER_CONFIG_KEY`（32 字节 base64）与可写的持久卷 `PROVIDER_STORE_PATH`；未配置管理员口令时页面只可加载未启用登录壳，`/admin/api/*` 与其他 `/admin/*` 返回 404 且不会打开 Provider 存储。详见 [configuration.md](./configuration.md) 与 [http-api.md](./http-api.md#管理页与管理-apiadmin)。

配置 Provider 存储后，翻译由 Provider 分组回退链驱动（分组/Provider 顺序、失败冷却、重试与错误分类、revision 热更新隔离旧结果）；Provider 存储未启用或打开失败时保留 `TRANSLATE_*` 单 Provider 兼容路径。管理页的单 Provider 测试与整链测试分别对接已保存 Provider 与真实回退引擎（整链测试使用隔离临时引擎，不写生产缓存/冷却）。

统一门禁与浏览器 E2E（新 worktree 首次运行前先在仓库根 `npm install`）：

```bash
npm install                   # Node 测试/部署/E2E 依赖（fflate、@napi-rs/canvas、playwright-core 等）
npm run verify                # gofmt + Go 单测 + race + Linux build + Node 单测 + 浏览器 E2E
npm run verify -- --quick     # gofmt + Go 单测 + Node 单测
npm run test:e2e              # Go 导出卡浏览器 E2E（需要 Chrome/Edge）
node test/admin-providers.e2e.mjs  # AI Provider 管理页 E2E（需要 Chrome/Edge）
```

运行要求：

- Go 工具链按 `go/go.mod`（当前 `go 1.26.0`；根 Dockerfile 用 `golang:1.27` 构建）。
- Go 运行需要 `public/` 静态资源与字体文件（PingFang Medium/Semibold + emoji/fallback）；Docker 会复制所需字体。字体分发需自行确认许可。
- Node.js >= 20 仅用于部署脚本、旧 Node 参考实现测试和浏览器 E2E。
- 浏览器 E2E 需要本机 Chrome/Edge，或通过 `CHROME_PATH` 指定。

## 目录结构

```text
go/cmd/xpostd/            Go HTTP 入口、优雅退出
go/internal/app/          路由、卡片缓存/上传/封面/链接面板、媒体代理、OG、webhook 队列、health/metrics、Admin 管理页静态壳
go/internal/admin/        /admin/api/* 会话认证、CSRF/Origin、限流、Provider CRUD 与测试接口
go/internal/provider/     Provider 加密文件存储、校验、版本快照与 HTTP 策略
go/internal/service/      推文 Base/Full 缓存、单飞、引用/父帖链、文章反查与翻译预算
go/internal/upstream/     FxTwitter/vxTwitter/备用域抓取、hedge/fallback、文章镜像
go/internal/translate/    翻译客户端、Provider 分组回退链/冷却/重试、ChainTest、缓存/单飞、校验重试
go/internal/telegram/     inline/chosen/callback/私聊、进度、Rich 交付、评论与去重
go/internal/rich/         Telegram Rich HTML、文章 teaser、媒体与转义
go/internal/card/         Canvas 导出卡、字体/emoji、SVG 图标、二维码、封面/链接面板
go/internal/model/        推文/文章/媒体/视图模型
go/internal/textutil/     CJK/Latin 空格与 UAX #14 断行
go/internal/logging/      结构化 slog 与凭据脱敏
go/internal/trace/        内存 trace 事件与 Telegram 调用摘要
go/internal/metrics/      固定 label 的 Prometheus 指纹计数器
public/                   浏览器解析页、样式、浏览器导出与 QR 编码器
public/admin/             AI Provider 独立管理页（providers.html/.css/.js）
scripts/                  deploy.mjs / deploy-lib.mjs / verify.mjs / build-card-emoji.py
test/                     Node 单测、mock 上游、Go 导出 E2E、Admin 管理页 E2E、旧 Node 网页审查 E2E
assets/fonts/             PingFang 与多语言/Emoji 字体
Dockerfile, docker-compose.yml   Go 部署构建与 /data 持久卷声明
server.js, lib/           旧 Node 参考实现（非生产）
data/                     本地运行期忽略目录：domains.json、provider-backups/（不是服务缓存）
docs/                     本套文档
```

## 设计原则

1. **基础数据优先**：`/api/tweet?quick=1` 只依赖基础抓取，翻译/引用/父帖由完整路径和后台 Full 补全（同 trace、独立预算）。
2. **远端资源可降级**：上游失败按镜像/hedge/fallback 与重试处理；媒体代理失败返回 502/504 且不缓存、不返回占位图；卡片渲染失败有 5 分钟冷却；Telegram 发送失败按媒体/卡片/纯文本多档降级。
3. **内存缓存 + 唯一持久配置**：推文、翻译、卡片、限流和 trace 都在进程内存，重启/部署清空，没有数据库也没有磁盘卡片缓存；唯一跨重启业务数据是 `/data` 持久卷中的加密 Provider 配置（`--replace` 前备份并恢复）。
4. **机器人不阻塞用户**：webhook 先校验并入有界队列后立即返回；inline 立即返回进度候选，chosen 自动解析；队列满返回 503 让 Telegram 重试；单条更新 240s 兜底并捕获 panic。
5. **图片原尺寸**：媒体代理直接转发原始 HTTPS 字节并带 `Content-Length`；图片白名单与 8 MiB 上限；卡片/网页导出遵循各自媒体规则。

## 当前边界与历史说明

- **Provider 回退链**：ProviderStore 已接入 Translator/Service；启用分组按顺序回退，单 Provider/冷却/重试/errorClass 与 revision 热更新隔离（旧缓存与挂起 flight 不串版本）；无 ProviderStore 时保留 `TRANSLATE_*` 环境变量兼容路径；管理页整链测试使用真实回退引擎并返回逐 attempt 摘要。
- **Admin 管理页**：`/admin/providers` 独立页面由 Go 服务提供；支持登录、Provider/分组 CRUD/排序/启停、只写密钥、单 Provider 与整链测试、冲突重载与退出；部署更新日志附带完整管理页 URL。
- **旧 Node 参考实现**：`server.js`、`lib/` 及 `npm start`/`npm test`/`node test/web-review.e2e.mjs` 仍保留作行为对照；其中的 `data/cards` 磁盘缓存、`x-proxy-cache` 图片缓存、1×1 占位图、`RATE_LIMIT_DISABLED`、独立清键盘请求与旧 `PORT=8787` 默认值都不属于 Go 生产实现。
- **单实例假设**：所有内存缓存、队列、trace 与 Admin 会话只在单进程内有效，不跨实例共享。
- **Rich Message 长度/媒体能力**由 Telegram 校验，超限时按代码中的降级变体重试；卡片 PNG 超过 1.5MB 或高度超过 6000px 时整体缩放。
