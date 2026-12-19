# 架构与数据流

## 总览

生产是单进程 Go 服务（`go/`）。`cmd/xpostd` 启动 HTTP；`internal/app` 负责路由、缓存、媒体代理、OG 页与 Telegram webhook；`internal/telegram` 处理 inline/chosen/私聊；`internal/rich` 生成 Telegram Rich HTML；`internal/card` 绘制服务端兜底导出卡；`internal/service` 管推文、翻译与引用链缓存；`internal/upstream` 调 FxTwitter/vxTwitter；`internal/translate` 调翻译模型。`public/` 是浏览器解析页与导出卡客户端。

```mermaid
flowchart LR
  X[X / Twitter] --> FX[FxTwitter]
  X --> VX[vxTwitter]
  FX --> UP[upstream normalize]
  VX --> UP
  UP --> SVC[service caches]
  SVC --> WEB[/api/tweet]
  SVC --> TG[/tg/webhook]
  TG --> Q[bounded update queue]
  Q --> RICH[rich HTML]
  SVC --> CARD[/api/card]
  RICH --> TGA[Telegram Bot API]
  CARD --> IMG[Telegram media fetch]
```

## 数据模型

`internal/model` 把 FxTwitter/vxTwitter 的字段统一为 `Tweet`：正文、译文、作者、媒体、引用/父帖、投票、文章、链接卡、社区笔记与敏感标记。引用最多 3 层、父帖最多 6 层；媒体最多 20 项（网页完整展示，导出卡按自身规则省略超量媒体）。

## 上游抓取

`internal/upstream` 主用 FxTwitter：404 直接返回；非 404 失败或等待超过 900ms（`VX_FALLBACK_AFTER`）后并发启动 vxTwitter（非 404 失败时同时启动 Fx 备用域），先成功者胜并取消败者；单个镜像请求超时默认 6s（`TWITTER_FETCH_TIMEOUT`），单次 `FetchStatus` 总预算默认 10s（`TWITTER_FETCH_BUDGET`）；文章反查最多验证 4 个候选，总预算默认 15s（`TWITTER_ARTICLE_BUDGET`）。

## 请求路径

- **浏览器解析页**：`GET /:user/status/:id` 返回壳；客户端先 `/api/tweet?quick=1` 再取完整数据；导出卡由浏览器 Canvas 生成，`POST /api/card/:id` 缓存。
- **机器人预览**：机器人 UA 走 `tweetPage`，最多等 8s 完整数据；OG 图优先帖子首图，其次导出卡、头像。
- **Telegram**：inline 立即返回进度结果；chosen 进入**有界更新队列**（4 worker，队列 64；满则 503 让 Telegram 重试），解析后发送 Rich Message。
- **长文章**：短文章 inline 全文；长文章 inline teaser（标题、via、按原块顺序约 400 字、完整 x.com 文章链接），不再使用 Telegraph。

## 缓存

| 缓存 | 位置 | 容量/时长 |
| --- | --- | --- |
| 基础/完整推文 | 进程内存 | 10 分钟，最多 1000 条，单飞 |
| 翻译 | 进程内存 | 500 条，失败不缓存 |
| 文章反查 | 进程内存 | 10 分钟 / 200 条 |
| 导出卡 | 进程内存 | 30 分钟；卡片 100 条/64MB，封面 100 条/16MB，链接面板 100 条/16MB；重启/部署丢失 |
| 图片代理 | 进程内存 | 10 分钟 / 64MB；单条最大 8MB |
| 卡片失败 | 进程内存 | 5 分钟，避免重复慢渲染 |
| inline / 编辑去重 | 进程内存 | 5 分钟 / 60 秒 |

没有数据库。`--replace` 部署会删除重建应用，内存缓存随之丢失，这是已知取舍。

## 并发与保护

- Telegram 更新由固定 worker 池消费，队列满返回 503；单条更新 240s 上限，panic 被捕获并计数。
- 服务端 Canvas 渲染最多 2 路并发；单次卡片请求总预算默认 25s（`CARD_TIMEOUT_MS`），覆盖槽位等待、解析/翻译、媒体抓取/节点准备与编码，超时释放槽位并返回 `CARD_TIMEOUT`。
- 读接口每 IP 60 桶 / 120 每分钟；卡片上传同源 + 每 IP 5 次/分钟。

## 媒体管线

图片/视频代理只允许配置的 HTTPS 主机（默认 pbs.twimg.com、video.twimg.com、i.ytimg.com 等），最多 4 次重定向；图片类型白名单；上游失败先重试一次，仍失败返回 502 且不缓存，不再返回纯色占位。图片代理保留 15s 总超时；视频代理使用独立流式 client（无总超时，保留 Dial/TLS/ResponseHeaderTimeout 与请求 ctx 取消），支持 Range/206；HLS 分片重写回本站。

## 可观测性

- 结构化日志（`LOG_LEVEL`、`LOG_FORMAT`），Telegram 日志带 `trace_id`，与消息里的 `#编号` 对应；`GET /api/trace/{id}` 返回内存事件。
- `GET /api/health`：构建号、卡片就绪、webhook 状态、更新队列深度。
- `GET /metrics`：Prometheus 文本，包含更新入队/丢弃/完成/失败、队列深度、卡片并发/完成/失败/超时。
- 无外部 metrics/告警系统，需靠平台日志与健康检查。

## 导出卡

- 浏览器主路径：`public/tweet.js` Canvas 3× 输出，PNG/JPEG/分页。
- 服务端兜底：`internal/card` 1080px 宽、动态高度，多语言字体，供冷链接与机器人首图。
- `/api/card/:id` GET/HEAD 读缓存，未命中单飞渲染；`?cover=1` 返回 16:9 预览；POST 接收浏览器导出的 PNG/JPEG（≤8MB）。

## 错误处理

上游 404→404，其他失败→502，参数错误→400；图片失败→502（不缓存）；webhook 校验失败→401，队列满→503；Telegram 发送失败写日志并按降级链重试。
