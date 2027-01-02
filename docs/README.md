# XPost 项目文档

XPost 把 x.com / twitter.com 的帖子转换成可分享的网页解析页、聊天预览卡片和 Telegram 富文本消息。当前生产实现是 **Go 服务（`go/`）**；核心目标是**首屏快**：基础数据先返回，翻译、引用、父帖和导出卡在后台补全。

## 文档索引

- [运维手册](operations.md)：授权诊断、正式发布、Provider 备份和回退。

| 文档 | 内容 |
| --- | --- |
| [architecture.md](./architecture.md) | 模块职责、数据流、缓存、队列、媒体与导出卡管线 |
| [http-api.md](./http-api.md) | HTTP 路由、参数、错误、限流、缓存头、Telegram webhook、Admin 管理页与 API |
| [configuration.md](./configuration.md) | Go 环境变量、Provider 存储、部署、运维与故障排查 |
| [testing.md](./testing.md) | Go 测试与部署脚本单测命令、E2E、mock 与测试约定 |
| [../CHANGELOG.md](../CHANGELOG.md) | 更新历史；发布脚本比较待发布提交和上次成功提交的更新记录 |

### 当前功能设计（已实现）

| 设计文档 | 对应 issue / 内容 |
| --- | --- |
| [design/telegram-inline-fy.md](./design/telegram-inline-fy.md) | #44 Inline `fy` 文本翻译、队列/限流、消息样式与验收 |
| [design/telegram-reply-trigger.md](./design/telegram-reply-trigger.md) | #45 回复 @BOT 检测 X 链接、严格类型拦截、固定错误与隐私边界 |
| [design/provider-model-list.md](./design/provider-model-list.md) | #46 Admin 模型拉取 API 契约、安全/限流/错误与验收 |
| [design/ui-read-frog-alignment.md](./design/ui-read-frog-alignment.md) | #47 Admin UI 与 #48 公网解析页的 Read Frog clean-room 视觉/UX 对齐 |
| [design/telegram-guest-mode.md](./design/telegram-guest-mode.md) | #57–#59 Telegram Guest Mode：无需入群回复 @BOT 解析、单次 `answerGuestQuery`、独立队列、能力开启/运维与验收（已实现） |

## 快速开始

构建、本地运行、能力、部署与运行要求见仓库根 [README.md](../README.md)；统一门禁与 E2E 命令见 [testing.md](./testing.md)。

## 目录结构

```text
go/cmd/xpostd/            Go HTTP 入口、优雅退出
go/internal/app/          路由、卡片缓存/封面/链接面板、媒体代理、OG、webhook 队列、health/metrics、Admin 管理页静态壳
go/internal/admin/        /admin/api/* 会话认证、CSRF/Origin、限流、Provider CRUD 与测试接口
go/internal/provider/     Provider 加密文件存储、校验、版本快照与 HTTP 策略
go/internal/service/      推文 Base/Full 缓存、单飞、引用/父帖链、文章反查与翻译预算
go/internal/upstream/     FxTwitter/vxTwitter/备用域抓取、hedge/fallback、文章镜像
go/internal/translate/    翻译客户端、Provider 分组回退链/冷却/重试、ChainTest、缓存/单飞、校验重试
go/internal/telegram/     inline/chosen/callback/私聊、回复触发、Guest Mode、进度、Rich 交付、评论与去重
go/internal/rich/         Telegram Rich HTML、文章 teaser、媒体与转义
go/internal/card/         Canvas 导出卡、字体/emoji、SVG 图标、二维码、封面/链接面板
go/internal/model/        推文/文章/媒体/视图模型
go/internal/textutil/     CJK/Latin 空格与 UAX #14 断行
go/internal/logging/      结构化 slog 与凭据脱敏
go/internal/progress/     解析阶段、翻译计数与重试状态（经 context 上报，供 Telegram 进度帧使用）
go/internal/trace/        内存 trace 事件与 Telegram 调用摘要
go/internal/metrics/      固定 label 的 Prometheus 指纹计数器
public/                   浏览器解析页、样式、浏览器导出与 QR 编码器
public/admin/             AI Provider 独立管理页（providers.html/.css/.js）
scripts/                  deploy.mjs / deploy-lib.mjs / verify.mjs / build-card-emoji.py
test/                     部署脚本单测、mock 上游、Go 导出 E2E、公网解析页审查 E2E、Admin 管理页 E2E
assets/fonts/             PingFang 与多语言/Emoji 字体
Dockerfile, docker-compose.yml   Go 部署构建与 /data 持久卷声明
data/                     本地运行期忽略目录：domains.json、provider-backups/（不是服务缓存）
docs/                     本套文档
```

## 设计原则

1. **基础数据优先**：`/api/tweet?quick=1` 只依赖基础抓取，翻译/引用/父帖由完整路径和后台 Full 补全（同 trace、独立预算）。
2. **远端资源可降级**：上游失败按镜像/hedge/fallback 与重试处理；媒体代理失败返回 502/504 且不缓存、不返回占位图；卡片渲染失败有 5 分钟冷却；Telegram 发送失败按媒体/卡片/纯文本多档降级。
3. **内存缓存 + 唯一持久配置**：推文、翻译、卡片、限流和 trace 都在进程内存，重启/部署清空，没有数据库也没有磁盘卡片缓存；唯一跨重启业务数据是 `/data` 持久卷中的加密 Provider 配置（重建前须验证备份，原地发布保留卷）。
4. **机器人不阻塞用户**：webhook 先校验并入有界队列后立即返回；inline 立即返回进度候选，chosen 自动解析；队列满返回 503 让 Telegram 重试；单条更新 240s 兜底并捕获 panic。
5. **图片原尺寸**：媒体代理直接转发原始 HTTPS 字节并带 `Content-Length`；图片白名单与 8 MiB 上限；卡片/网页导出遵循各自媒体规则。

## 当前边界与历史说明

- **Provider 回退链**：ProviderStore 已接入 Translator/Service；启用分组按顺序回退，单 Provider/冷却/重试/errorClass 与 revision 热更新隔离（旧缓存与挂起 flight 不串版本）；无 ProviderStore 时保留 `TRANSLATE_*` 环境变量兼容路径；管理页整链测试使用真实回退引擎并返回逐 attempt 摘要。
- **Admin 管理页**：`/admin/providers` 独立页面由 Go 服务提供；支持登录、Provider/分组 CRUD/排序/启停、只写密钥、单 Provider 与整链测试、冲突重载与退出；部署更新日志附带完整管理页 URL。
- **Node 仅用于工具链**：`scripts/deploy.mjs`、`scripts/verify.mjs` 与 `test/*.e2e.mjs` 依赖 Node（仓库根 `npm install`）；Go 生产服务本身不依赖 Node。磁盘卡片缓存、`x-proxy-cache` 图片缓存、1×1 占位图与 `PORT=8787` 默认值均不在当前实现中。
- **单实例假设**：所有内存缓存、队列、trace 与 Admin 会话只在单进程内有效，不跨实例共享。
- **Rich Message 长度/媒体能力**由 Telegram 校验，超限时按代码中的降级变体重试；卡片 PNG 超过 1.5MB 或高度超过 6000px 时整体缩放。
