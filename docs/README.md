# XPost 项目文档

XPost 把 x.com / twitter.com 的帖子转换成可分享的解析页、聊天预览卡片和 Telegram 富文本消息。核心目标是**首屏快**：基础数据先返回，翻译、引用、父帖和导出卡在后台补全。

## 文档索引

| 文档 | 内容 |
| --- | --- |
| [architecture.md](./architecture.md) | 模块职责、数据流、缓存、媒体与导出卡管线 |
| [http-api.md](./http-api.md) | HTTP 路由、参数、错误、限流、缓存头 |
| [configuration.md](./configuration.md) | 环境变量、部署、运维与故障排查 |
| [testing.md](./testing.md) | 单元测试、E2E、mock 上游与测试约定 |

## 快速开始

```bash
npm install
npm start                 # 默认 http://127.0.0.1:8787
npm test                  # 单元/集成测试
npm run test:e2e          # 浏览器导出图 E2E（需要 Chrome/Edge）
```

运行要求：

- Node.js >= 20（部署脚本和源码使用 ESM、`fetch`、`AbortSignal.timeout`）。
- `@napi-rs/canvas` 用于服务端兜底导出卡；字体位于 `assets/fonts/`。
- E2E 需要本机 Chrome/Edge，或通过 `CHROME_PATH` 指定浏览器路径。

## 目录结构

```text
server.js                 HTTP 入口、路由、缓存、媒体代理、导出卡端点
lib/twitter.js            FxTwitter / vxTwitter 抓取与数据规范化
lib/translate.js          翻译客户端、缓存、并发去重、防提示词回显
lib/page.js               Telegram/聊天工具读取的 OG / Instant View HTML
lib/server-card.js        服务端 Canvas 兜底导出卡（稳定 1080px PNG）
lib/telegram.js           Telegram inline webhook、Inline Rich Message、旧消息兼容
lib/media-urls.js         同源图片/视频代理 URL 构造
lib/article-page.js       未接入路由的独立文章页实现（见技术债）
public/index.html         首页链接输入
public/tweet.html         解析页壳
public/tweet.js           解析页客户端：轮询、查看器、导出、二维码
public/style.css          首页/解析页/导出预览样式
scripts/deploy.mjs        Cloady 部署：打包、上传、变量/域名恢复、build 校验
public/assets/qrcode.mjs 浏览器导出卡二维码编码器
docs/                    本套项目文档
test/                     单元、集成、E2E 与本地 mock 上游
assets/fonts/             Noto 字体（中/日/韩/阿拉伯/西里尔/卡纳达/Emoji）
data/                     运行期缓存（git 忽略）：cards/、domains.json
```

## 设计原则

1. **基础数据优先**：`/api/tweet?quick=1` 只依赖一次上游抓取，翻译和父帖链由 `/api/tweet` 补全。
2. **所有远端资源可降级**：图片代理失败返回占位图；上游媒体换备选 URL；服务端卡片渲染失败时回退到已有卡片或头像。
3. **缓存只在进程内/本地盘**：没有数据库。部署重建容器会清空 `data/`，缓存会重新生成。
4. **机器人请求不阻塞用户**：Telegram webhook 先回 `200 ok`；inline 先返回带“解析链接”按钮的占位结果，chosen 或 callback 触发解析，进度/最终编辑会清空按钮。
5. **图片原尺寸**：导出图上传使用 ImgBB 的 `data.url`，不使用的 `display_url` 缩略图。

## 技术债与已知限制

- `lib/article-page.js` 没有运行时路由/调用，是历史备用实现；当前正式流程使用 Inline Rich Message。
- `FULL_TIMEOUT_MS` 在 `server.js` 中定义但未使用；机器人 HTML 请求实际使用 `BOT_FULL_TIMEOUT_MS`。
- 所有缓存、限流桶和 Telegram 去重表都在进程内存中，多实例之间不共享。
- 部署脚本当前按上传来源工作；现有应用需要 `--replace` 删除重建，容器内 `data/` 会丢失（均为可重建缓存）。
- Rich Message 的正文长度和媒体可达性由 Telegram 校验；超限会降级为无媒体/纯文本结果。