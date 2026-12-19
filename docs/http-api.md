# HTTP API

## 约定

- 默认监听 `127.0.0.1:8787`（部署时 `HOST=0.0.0.0`、`PORT=8787`）。
- JSON 响应统一为 UTF-8；错误响应：

```json
{ "error": { "code": "BAD_URL", "message": "无效请求地址" } }
```

- 限流按 `x-forwarded-for` 第一段或 socket 地址做固定窗口计数；`RATE_LIMIT_DISABLED=1` 时全部关闭（测试用）。

## 路由表

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/health` | 健康检查：`ok`、`uptime`、`build`、`cardReady` |
| GET | `/api/trace/:id` | 按消息追踪码查询解析事件及 Telegram 请求计数 |
| GET | `/api/version` | 版本信息：`version`、`build`、`startedAt`、`node` |
| GET | `/api/tweet?url=…&quick=1` | 推文/文章 JSON；`quick` 只返回基础数据 |
| GET/HEAD | `/api/card/:id` | 获取导出卡；`?cover=1` 返回顶部 16:9 预览图（最大高度 566px） |
| POST | `/api/card/:id?w=&h=` | 上传浏览器生成的 PNG/JPEG 导出卡 |
| GET/HEAD | `/api/card/:id?telegram=album` | Telegram 折叠回复专用卡；独立帖按导出规则预览，带父帖或引用的多图不重复展示 |
| GET/HEAD | `/api/img?u=<encoded-url>` | 图片代理 |
| GET/HEAD | `/api/video?u=<encoded-url>` | 视频代理（支持 Range） |
| GET/HEAD | `/api/hls?u=<encoded-url>` | HLS m3u8 重写代理 |
| POST | `/tg/webhook` | Telegram webhook；校验 `x-telegram-bot-api-secret-token` |
| GET/HEAD | `/`、`/index.html` | 首页 |
| GET/HEAD | `/assets/*` | 静态资源，`Cache-Control: public, max-age=86400` |
| GET/HEAD | `/tweet.js`、`/style.css` | 解析页脚本/样式，`no-cache` |
| GET/HEAD | `/i/article/:id` | 长文章链接：反查引用帖后走帖子页 |

`GET /api/card/:id?telegram=album` 与网页/OG 默认卡分开缓存，浏览器上传不能覆盖。独立帖媒体总数超过 3（照片、视频、GIF 任意混合，有无正文或投票/文章/外链卡/社区笔记/敏感标记均同）时，卡片不画任何媒体，只按省略类型提示查看折叠回复（Telegram 折叠卡）或原帖（网页/OG/noFold 卡）；总数不超过 3 时保持原规则：纯图片且无附加块的最多横排 3 张原图，单个 GIF 按静态封面展示，多个 GIF 全部省略，混合媒体按逐张比例/高度规则处理，且卡片不会下载独立帖超过 3 项时的任何媒体。原图仍按原顺序保留在折叠相册，受消息级媒体总预算约束。Telegram 无法保留折叠区图片时使用 `?telegram=album&noFold=1` 变体，提示查看原帖，而不是跳到没有图片的折叠区。任一层帖子含多个 GIF 时卡片不画 GIF，省略提示按实际省略的媒体类型统计文案（图片、视频、GIF）。

## `/api/tweet`

参数：

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `url` | 是 | 完整 URL 或路径，支持 `/user/status/:id`、`/i/article/:id`；也接受纯数字 ID（5 位以上） |
| `quick` | 否 | `1` 时只取基础数据 |

行为：

- `quick=1`：读取 `baseCache`，必要时抓取 FxTwitter/vxTwitter；需要翻译、父帖或存在引用链时返回 `translationPending: true`，并在后台启动完整解析补全 `quote.quote`（最多 3 层）。
- 不带 `quick`：等待 `getTweetFull(id)`，包含正文翻译、每一层引用翻译、引用链补全和父帖链（最多 6 层）。
- `standalone` 表示源帖无父帖和引用。隐藏父帖或引用的视图参数不会改变该字段，普通回复计数也不影响判定。
- 支持 `ETag` / `If-None-Match`，命中返回 `304`。
- 无法识别 URL：`400 INVALID_URL`；上游失败：`502 TWEET_FAILED`；推文不存在：`404`。


```bash
curl 'http://127.0.0.1:8787/api/tweet?quick=1&url=%2Falice%2Fstatus%2F123'
```

## `/api/card/:id`

- `GET`：读取内存/磁盘缓存；未命中时调用 `ensureCard(id)`，最多等待 `CARD_TIMEOUT_MS`（默认 25s）。成功返回图片，失败返回 `404 CARD_NOT_FOUND`；`cover=1` 返回裁剪封面，失败时回退完整卡片。
- 响应头：`Content-Type`、`Content-Length`、`Cache-Control: public, max-age=300`、`ETag`。
- `POST`：只接受 `image/png` 或 `image/jpeg`，请求体最大 8MB；`w`/`h` 查询参数记录尺寸。写内存和 `data/cards/<id>.json`。
- `CARD_VERSION` 变化会使旧卡片失效；磁盘缓存 30 分钟。

## 媒体代理

### `/api/img`

- `u` 必须是 `allowedMediaUrl()` 允许的主机：`twimg.com`、`pbs.twimg.com`、`video.twimg.com`；非生产环境额外允许 localhost。
- 内存缓存 10 分钟 / 64MB，单条最多 4MB；命中返回 `x-proxy-cache: HIT`。
- 未命中时尝试原 URL 和去掉 `name` 查询参数的版本；失败返回 1×1 占位 PNG（`x-image-fallback: placeholder`）。
- 成功响应 `Cache-Control: public, max-age=604800`。

### `/api/video`

- 透传 Range/206、`Content-Range`、`Content-Length`，支持上游重定向。
- 超时 120s；HLS 重写分支 30s。

### `/api/hls`

- 只处理 `.m3u8`；把分片和 `URI="..."` 重写为 `/api/hls?u=<绝对地址>`，相对地址基于原 m3u8 解析。

## `/api/trace/:id`

使用消息 `via` 下的八位追踪码，不带 `#`。同一候选的选中、实际编辑和回调可沿用这个码。记录只在当前服务进程中保留，重启、淘汰或编号不存在时返回 `404`。响应禁止缓存。

- `summary` 按 `inline_answer`（返回候选）、`send`（发送新消息）、`edit`（编辑消息）、`ack`（应答按钮）和 `other` 统计。每次重试都算一次 `attempts`。`success` 表示 API 确认成功，`failed` 表示请求失败，`not_modified` 表示 Telegram 已有相同内容。请求超时后，服务无法确定 Telegram 是否应用了该操作。
- `events` 按 `seq` 排序。`bot_start` 与 `bot_finish` 用 `bot.call` 配对。`method` 是 Bot API 方法，`kind` 区分占位、进度、最终富文本、卡片等，`target` 是匿名目标标识。`kind=reply_markup` 只更新按钮，也计入 `edit`。响应给出 `status`、`duration_ms` 和 `outcome`。事件滚动淘汰后仍保留整次解析的累计计数。
- 排查进度回退时，先找到 `kind=final_rich` 或 `card` 的成功响应，再检查相同目标是否有更晚启动或返回的 `action=edit`、`kind=placeholder` 或 `progress`。`answerInlineQuery` 只返回候选。接口记录的是机器人与 Telegram 的交互，无法得知客户端呈现的顺序。

## `/tg/webhook`

- 必须配置 `TELEGRAM_BOT_TOKEN`；请求头 `x-telegram-bot-api-secret-token` 必须等于 `sha256(TELEGRAM_BOT_TOKEN)`。
- 请求体最大 1MB；先返回 `200 ok`，再异步处理，避免 Telegram 重试。
- 支持的 update：
  - `inline_query`：立即返回当前用户的进度候选，关闭 Telegram 候选缓存。候选带进度条和灰色小字 footer（`via` 原帖链接 + 追踪码）；发送时临时附带原帖链接键盘，让 Telegram 在选中后提供 [inline_message_id](https://core.telegram.org/bots/api#choseninlineresult)。
  - `chosen_inline_result`：先通过 `editMessageReplyMarkup` 清空临时键盘，不改正文。解析较慢时才更新进度正文（保持同一 footer 样式），停止进度更新后再写入最终消息。无需点击原帖链接。
  - `callback_query`：处理旧消息的按钮回调。
  - `message`：处理私聊解析和回复评论。

## 帖子和文章页面

- 非机器人 UA：直接返回 `public/tweet.html` 壳，客户端通过 `/api/tweet?quick=1` 拉数据。
- 机器人 UA：尝试完整数据（最多 `BOT_FULL_TIMEOUT_MS`），超时回退基础数据；输出 OG / Twitter Card / Instant View HTML。
- 完全没有数据时返回 `202` + 3 秒自动刷新的“正在解析”页面。
- `/i/article/:id` 先通过 FxTwitter 搜索反查引用帖；找不到返回 `404 ARTICLE_NOT_FOUND`。

## 限流

| Scope | 默认限制 | 触发点 |
| --- | --- | --- |
| `tweet` | 60 次/分钟 | `/api/tweet` |
| `cardget` | 60 次/分钟 | `GET/HEAD /api/card/:id` |
| `card` | 30 次/分钟 | `POST /api/card/:id` |
| `img` | 300 次/分钟 | `/api/img` |
| `media` | 120 次/分钟 | `/api/video`、`/api/hls` |

超限返回 `429` + `Retry-After`，错误码 `RATE_LIMITED`。

## 静态资源与路径安全

- `serveStatic()` 用 `path.join(PUBLIC_DIR, relative)` 后检查 `startsWith(PUBLIC_DIR)`，阻止目录穿越。
- HTML 静态文件会把 `__BUILD__` 替换为当前构建哈希，用于脚本/样式缓存失效。