# XPost Go 迁移需求与交接文档

> **历史文档**：Go 迁移早期需求/交接稿，已过时。当前实现与规格见 [文档索引](./README.md)、[configuration.md](./configuration.md)、[http-api.md](./http-api.md)、[architecture.md](./architecture.md)。文中 Node 行为、Telegraph、旧按钮/清键盘流程、旧字体方案与未完成状态均不代表当前 Go 生产实现。

> 目的：把本项目当前所有已确认需求、已实现状态、已知问题和部署方式整理成一份可直接交给新会话的规格。新会话应先读本文件，再读 `README.md`、`docs/architecture.md`、`go/` 源码。

## 1. 产品目标

XPost 把 x.com / twitter.com 的帖子转换成：

1. 可直接访问的网页解析页；
2. Telegram inline bot 富文本消息；
3. 1080px 宽服务端导出卡（时间线卡片）。

核心目标：**首屏快、导出图稳定、Telegram 内直接可读**。新架构优先降低常驻内存和存储，从 Node + `@napi-rs/canvas` 迁移到 Go。

## 2. 技术栈与目录

当前生产/本地并存：

- 旧 Node 实现（`server.js`、`lib/*.js`）已移除；当前唯一实现为 `go/`；`public/*` 为浏览器静态资源。
- Go 实现：`go/`
  - `cmd/xpostd/main.go`
  - `internal/app`：HTTP 路由、静态文件、Telegram webhook、卡片缓存
  - `internal/upstream`：FxTwitter → vxTwitter → fxtwitter fallback，文章反查
  - `internal/model`：推文/引用/媒体/文章规范化
  - `internal/service`：Base/Full 缓存、引用链、父帖链
  - `internal/translate`：翻译客户端与自然口语化提示词
  - `internal/card`：Go Canvas 导出卡（`fogleman/gg` + `skip2/go-qrcode`）
  - `internal/rich`：Telegram Rich Message HTML
  - `internal/telegram`：inline query/callback、webhook、进度动画（进行中）
  - `go/Dockerfile` 为 Go 单服务构建；根目录 `Dockerfile` 为部署用（Go + public + assets）
- Go 依赖：`github.com/fogleman/gg`、`github.com/skip2/go-qrcode`、`golang.org/x/image`，其余标准库。

**Telegraph 主链路已移除。** 只保留 `go/internal/telegraph`（`-t` 输出模式）；不要恢复 `lib/telegraph.js`、Telegraph 页面/上传，也不要把 `TELEGRAPH_TOKEN` 设为部署必需。

## 3. HTTP API（Go 目标）

默认监听 `PORT`（本地 3000，旧 Node 8787）。响应 JSON 统一错误结构：

```json
{ "error": { "code": "BAD_REQUEST", "message": "..." } }
```

| 方法 | 路径 | 要求 |
|---|---|---|
| GET | `/api/health` | `ok,name,uptime,build,cardReady` |
| GET | `/api/version` | `ok,name,version,build,startedAt,runtime` |
| GET | `/api/tweet?url=…&quick=1` | 解析推文/文章；quick 返回基础数据 + `translationPending`；full 补翻译、引用链、父帖 |
| GET | `/api/card/{id}` | 返回导出卡 PNG；`?cover=1` 顶部 16:9 裁剪；未命中单飞渲染；缓存 |
| POST | `/api/card/{id}` | 接收浏览器 PNG/JPEG，最大 8MB，记录宽高 |
| GET | `/api/img?u=` | HTTPS 图片代理，twimg 白名单，大小限制，缓存/降级 |
| GET | `/api/video?u=` | 视频代理，透传 Range/206、Content-Range、Content-Type |
| GET | `/api/hls?u=` | HLS m3u8 重写（可后续补） |
| GET | `/`、`/status/:id`、`/i/article/:id` | 静态壳/解析页；浏览器走 `/tweet.html` 客户端 |
| POST | `/tg/webhook` | 校验 `x-telegram-bot-api-secret-token = sha256(token)`；先 200，再异步处理 |

### 3.1 Tweet 数据要求

- 支持 `/user/status/:id`、纯数字 ID、`/i/article/:id`。
- 基础数据来自 FxTwitter，失败回退 vxTwitter / `fxtwitter.dpdns.org`。
- 字段保持前端兼容：`author{name,screenName,avatar,verified}`、`media[]`、`quote`、`parent`、`translation`、`createdAt`、`likes/retweets/replies/views`。
- 引用最多 3 层、父帖最多 6 层；循环引用断开。
- 翻译仅在需要时执行；必须保留自然口语化提示词（见下）。
- 失败：无效 URL 400 `INVALID_URL`；不存在 404 `TWEET_NOT_FOUND`；上游故障 502 `TWEET_FAILED`。

### 3.2 翻译规格

- 旧机翻感问题必须避免。
- 系统提示词要求中文母语译者：理解语境/情绪/语气；口语、吐槽、玩梗用自然口语；正式说明用自然书面语；避免逐字直译和翻译腔；保留事实/立场/幽默；专有名词/产品名/技术术语保留英文，必要时首次括号解释；只输出译文。
- 当前 Node 提示词与 Go `internal/translate/translate.go` 已同步；temperature `0.4`。
- 失败返回空/降级，不阻塞主帖解析。

## 4. 导出卡需求（最重要的视觉契约）

参考用户反馈与最终认可方向：时间线卡片，**不是引用圆角块**。

### 4.1 节点顺序

从上到下：

1. 最深引用（inner）
2. 外层引用（parent quote）
3. 主帖（main，最下面）

也就是“从内嵌到主体”，符合用户要求的阅读顺序。

### 4.2 头像与连线

- 子帖头像：`72px` 直径，左侧 `x=56`，圆心 `x=92`。
- 主帖头像：`112px` 直径，左侧 `x=36`，圆心 `x=92`。
- 主帖头像与 `128px` 二维码**底边对齐**；二维码在右侧 `x=916, y=主帖节点 y`。
- 子帖头像与主帖头像圆心在同一竖线 `x=92`，连线必须垂直，不能斜。
- 子帖正文列右移到 `x=148`，宽度 `784px`，让头像和文本布局平衡。
- 主帖正文保持原卡片形式：`x=36`，宽度 `1008px`，不强制和子帖文本列对齐。

### 4.3 用户名 / @handle

- 子帖用户名和 `@handle` 优先同一行。
- 若两者合计超过正文列宽：
  - **禁止用 Canvas `maxWidth` 横向压缩字形**；
  - 用户名完整显示（超长可正常截断加省略号）；
  - `@handle` 换到下一行；
  - 节点正文起始位置相应下移，避免重叠。
- 主帖用户名和 `@handle` 分两行，整体相对头像下移，不能显得悬在头像顶部。
- 删除所有 `↳`/树形前缀，避免出现未识别豆腐字符。

### 4.4 尺寸、媒体、页脚

- Go 导出卡默认 `1080px` 宽；高度按内容动态计算，最多 12000。
- 主帖单帖：头像与二维码底部对齐，主帖在顶部。
- 时间线封面/视频媒体使用视频封面图；视频正文折叠内容使用 `/api/video` 代理 `<video>`。
- 页脚：点赞/转发/回复/浏览数、创建时间；不要出现未渲染 emoji 方块。
- 字体：`assets/fonts/NotoSansSC.ttf`；`FONT_FILE` 可覆盖；字体解析缓存一次，不重复读 17MB。
- 卡片图片必须并发/短超时抓取，避免长卡片 60s；单帖卡片可用 `Base` 数据，不必等 Full。

#### 4.4.1 字体、页脚与二维码（参考图）

- 当前导出卡字体太细、易读性差，必须重新设计字体渲染：
  - 正文字号约 34px、字重 500（Medium）或视觉等效的合成粗体；姓名 600–700；正文与用户名不能使用细体。
  - 行高约 48px；提高文字与深色背景对比度。
  - 优先使用 Noto Sans SC Medium/SemiBold 字体文件；没有独立字重时用轻微多层描边/偏移合成，不要用 1px 细线。
  - 禁止用 Canvas `maxWidth` 压缩字形。
- 尾注必须和参考图一致：
  - 左侧依次为 X 风格图标 + 数字：心形（喜欢）、转发箭头、评论气泡、浏览量柱状图；需要收藏时使用 X 书签图标。
  - 图标使用矢量路径（`Path2D`/Canvas path）绘制，不使用 `♥ ↻ ◉ ▮` 等字符/emoji。
  - 时间右对齐，格式如 `2026/11/26 02:01:29`，不要输出 `Wed Nov ... +0000` 原始格式。
  - 图标尺寸、间距、颜色（灰色）与 X 平台参考图一致。
- 二维码：
  - **不允许白色底板、边框或外框**；背景透明，直接画在深色卡片上。
  - 模块样式参考图：白色/浅色模块、深色间隙，不带 quiet-zone 的实色矩形。
  - 保持 128px，位于主帖右上，主帖头像底边与 QR 底边对齐。
  - 部署前必须用手机/扫码器验证反色 QR 仍可识别。
- 当前 Go 实现仍使用细体 Noto、字符图标和原始日期；该部分必须重写后才能算完成。

### 4.5 已知实现位置

- `go/internal/card/card.go`
- 当前节点高度/头像/二维码逻辑已实现；主帖头像 112、子帖 72、子帖文本 784、QR 128。
- 单帖/多帖、长用户名换行、视频封面已本地验证；**新会话需补卡片 POST/cover 和媒体缩放**。

## 5. Telegram 需求

### 5.1 Inline 流程（当前用户核心诉求）

用户使用 `@ptxxbot <推文链接>` 时：

1. **Inline 结果立即返回**，不等待完整解析；
2. 结果显示一个「解析链接」按钮；
3. 用户发送该结果后，点按钮**直接开始解析**；
4. **不能在点击后再出现第二个解析按钮**；
5. 点击后立刻清空键盘/按钮；
6. 显示**之前的 ASCII 进度条动画**，不能只剩静态“正在读取推文…”；
7. 解析完成后编辑成 Rich Message，包含卡片、来源、折叠正文；
8. 解析失败显示明确失败文本并清空按钮。

#### 5.1.1 无二次按钮的硬性要求

- 用户第一次点击「解析链接」后，必须立刻开始解析；**不能要求用户再点一次任何按钮**。
- 解析期间和最终回复中，`reply_markup` 必须为空；不得残留“解析链接/生成中”按钮。
- 顺序必须是：点击第一次 → `editMessageReplyMarkup` 清空按钮 → 进度条动画 → 最终 Rich Message。
- 如果解析失败，显示失败文本并清空按钮，仍不得出现第二次解析按钮。

### 5.2 进度条样式（恢复旧样式）

来自旧 `lib/progress.js`：

- 宽度 24 字符；
- 五种随机样式：
  - `[########----------------] 33%`
  - `[========................] 33%`
  - `[++++++++----------------] 33%`
  - `[########                ] 33%`
  - `[--------                ] 33%`
- 标签：
  - 12%：正在读取推文…
  - 35%：正在整理引用与译文…
  - 68%：正在生成导出图与富文本…
  - 90%：正在封装富文本…
- 居间更新约 250–350ms；不能因等待 Full 解析而完全静止。
- Go 已新增 `go/internal/telegram/progress.go`，但 **Telegram callback 尚未接入该动画**；这是新会话第一优先级。

### 5.3 Callback

- `callback_data` 格式：`parse:status:<id>` / `parse:article:<id>`。
- 必须 `answerCallbackQuery`。
- 必须 `editMessageReplyMarkup` 或 `editMessageText` 清空按钮。
- 只处理带 `inline_message_id` 的 inline callback；如支持直接消息，需单独处理 `callback.message`。
- 最终 `editMessageText` + `rich_message.html`；失败清空按钮。
- 不能留下旧的解析按钮。

### 5.4 折叠 Rich Message

- 用户名与正文之间使用一个紧凑空行：`<p><b>...</b></p><p>&nbsp;</p>`，不要紧贴；用户认为此前 `&nbsp;` 合适。
- 引用前有 `<hr/>`。
- 无数字 ID、无树形前缀、无未识别字符。
- 视频媒体使用：

```html
<video src="https://<public-base>/api/video?u=<encoded-video-url>"></video>
```

- 视频代理必须支持 Range/206，实际视频 URL 测试通过。
- 卡片 `<figure><img src="<public-base>/api/card/<id>"/></figure>`；来源 `<footer>`；正文 `<details>`。
- 富文本超过 32KB 时去掉媒体/降级，避免 Telegram 拒绝。

### 5.5 直接消息

当前 Go 只处理 inline_query/callback_query。若用户在私聊直接发送链接，bot 仍可能无响应。需求：

- 收到 URL 消息应自动给出解析入口或直接发送 Rich Message；
- 若采用按钮，也必须点击后直接解析，不能二次按钮；
- 需使用 chat_id/message_id 编辑或发送，并清理进度/按钮。

## 6. 静态页与前端

- `PUBLIC_DIR` 指向 `public/`。
- `/status/:id`、`/i/article/:id` 返回 `tweet.html` 壳。
- `/` 返回 `index.html`。
- `/styles.css`、`/tweet.js`、`/assets/*` 正常静态缓存。
- 浏览器客户端调用 Go API；Go 尚未完全实现 OG 页面/文章页服务端渲染，需要补。
- `/api/card` POST 和 `?cover=1` 暂缺时，网页导出/预览可能失败。

## 7. 部署

Cloady 支持 Go **Dockerfile 构建**。不要用 Node 的 `startCmd` 语义部署 Go。

### 7.1 当前 Cloady 应用

- workspace：`gentle-canyon-7`
- app：`xpost`
- region：`usw1`
- 生产环境：`production`
- 最近线上地址（可能随部署变化）：
  `https://xpost-uzbr5io9-gentle-canyon-7.cloady.io`
- 当前生产是 Go 服务；旧 Node 已被替换。
- `fixx.cc.cd` 自定义域名目前 TLS/连接被重置，域名恢复但证书未重新申请；新会话需处理证书/域名或使用 Cloady 临时地址。
- 新应用创建会要求绑定支付卡（免费额度只允许一个应用）；因此只能 `--replace` 现有 `xpost`，不能新建 `xpost-go`。

### 7.2 部署命令

```powershell
cd D:\Project\WebBox
$env:CLOADY_TOKEN="<token>"
$env:TELEGRAM_BOT_TOKEN="<token>"
$env:CLOADY_APP="xpost"
$env:CLOADY_RUNTIME="go"
$env:CLOADY_PORT="3000"
$env:CLOADY_REGION="usw1"
node scripts/deploy.mjs --replace
```

- `scripts/deploy.mjs` 仅支持 Go 部署（`CLOADY_RUNTIME` 已无作用）：
  - 打包 `Dockerfile`、`go/`、`assets/`、`public/`；
  - `startCmd=/xpostd`；
  - 设置 `PUBLIC_DIR=/app/public`、`FONT_FILE=/app/assets/fonts/NotoSansSC.ttf`、`BUILD`；
  - 恢复变量/域名并重启。
- 根目录 `Dockerfile` 必须保持 Go 构建路径正确。
- 部署脚本会尝试设置 Telegram webhook；Go 启动时也会自动 `setWebhook`（`TELEGRAM_PUBLIC_BASE` 存在时）。
- **构建后 build 校验曾出现线上 build 落后**（restore 旧 BUILD 变量），不影响服务运行；新会话可修改变量恢复顺序或把 BUILD 写入 Docker 构建参数。

### 7.3 部署验收

```bash
curl https://<app>/api/version
curl 'https://<app>/api/tweet?quick=1&url=<encoded X URL>'
curl -o card.png https://<app>/api/card/<id>
curl -H 'Range: bytes=0-1023' 'https://<app>/api/video?u=<encoded video>'
```

需要验证：

- `/api/version` 的 runtime 为 Go；
- 卡片 PNG 可解码、1080 宽；
- 视频 206；
- Telegram webhook `200`；
- `@ptxxbot <link>` 出现解析按钮；
- 点按钮后只出现进度动画，不再出现第二个按钮；
- 最终 Rich Message 可展开，视频可播放；
- 长用户名不横向压缩。

## 8. 当前实现状态（交接时必须知道）

| 项目 | 状态 |
|---|---|
| Go 基础服务 / Dockerfile | 已完成并部署 |
| Tweet API quick/full、规范化和缓存 | 已实现 |
| 图片代理 | 已实现 |
| 视频 Range 代理 | 已实现，实测 206 |
| 卡片时间线结构/头像/QR 尺寸 | 已实现并线上验证 |
| **卡片字重/易读性** | **不符合参考图；需换 Medium/SemiBold 或合成粗体** |
| **尾注图标/时间格式** | **仍用字符图标和原始日期，需按参考图重写** |
| **二维码透明无底板** | **未实现；当前有白色底/边框** |
| Telegram inline progress button | 已实现并部署 |
| Callback 解析 Rich Message | 已实现 |
| **进度条动画** | `progress.go` 已写，但 callback **尚未接入** |
| **点击后二次按钮问题** | 需要显式清空 markup + 动画后验证 |
| 直接私聊链接 | 未实现 |
| 卡片 POST/cover | 未实现 |
| OG/文章页服务端渲染 | 未完整实现 |
| HLS 重写 | 未实现 |
| Node 旧代码/测试 | 已移除；Telegraph 已移除 |
| Go 测试 | `go test ./...` 通过（在最新动画接入前） |
| 自定义域名 fixx.cc.cd | TLS 连接重置，需重新申请证书/恢复 DNS |

**当前生产可能仍是“按钮 + 静态进度文本”，没有完整动画。新会话先完成这一项，再重新部署。**

## 9. 新会话开发顺序

1. **修复 Telegram 动画/二次按钮**：
   - 接入 `progress.go`；
   - callback 先清空 reply markup；
   - 动画持续到 Full 完成；
   - 最终 Rich Message；
   - 用真实链接 `https://x.com/0x_MrFive/status/2125639917162381812` 测试。
2. **重做卡片字体/尾注/二维码**：
   - Medium/SemiBold 或合成粗体；
   - X 矢量图标、`2026/11/26 02:01:29` 时间；
   - 透明反色 QR，手机扫码验证。
3. **补直接消息**（若用户使用私聊）。
4. **修正卡片剩余视觉**：媒体缩放、封面、单帖/多帖一致性。
5. **补 `/api/card` POST/cover**。
6. **补 OG/文章页、HLS**。
7. **回归**：`go test ./...`、`npm test`、线上端到端。
8. **部署**：`CLOADY_RUNTIME=go --replace`；生产验收后再通知用户。

## 10. 验收测试清单

### Go 本地

```powershell
cd D:\Project\WebBox\go
go test ./...
go build -o xpostd.exe ./cmd/xpostd
$env:PORT="3099"; $env:PUBLIC_DIR="..\public"; $env:FONT_FILE="..\assets\fonts\NotoSansSC.ttf"
.\xpostd.exe
```

### 关键链接

- 视频/引用测试：`https://x.com/0x_MrFive/status/2125639917162381812`
- 长用户名/引用测试：`https://x.com/lixin5jtg/status/2125592302659723734`
- 多引用/头像测试：`https://x.com/Philo2022/status/2125481927893549148`
- 当前用户想要效果：`https://x.com/Croatian199410/status/2125651101445959736`

### Telegram

- `@ptxxbot https://x.com/0x_MrFive/status/2125639917162381812`
- 确认 inline 预览出现“解析链接”；
- 发送结果并点击一次；
- 确认按钮立即消失；
- 确认进度条从 12% → 35% → 68% → 90%；
- 确认最终媒体/视频显示；
- 确认不存在第二次解析按钮。