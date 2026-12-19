# XPost 项目 Specification / 交接文档

> 当前路径：`D:\Project\WebBox`  
> 本文件是新会话开发的总规格。先读本文件，再读 `docs/go-migration-requirements.md`、`README.md`、`go/`。  
> 当前生产为 Go 服务；旧 Node 代码保留作对照。Telegraph 主链路已移除；`-t`/`-T` 现为仅译文视图，不再发布 Telegraph。

## 1. 产品目标

XPost 将 x.com / twitter.com 的帖子转换为：

1. 可分享的网页解析页；
2. Telegram inline bot 富文本消息；
3. 1080px 宽的服务端时间线导出卡。

核心目标：首屏快、导出图稳定、Telegram 内直接可读；内存与存储低于旧 Node + Canvas 方案。

## 2. 技术栈与目录

### Go 生产（当前目标）

- `go/cmd/xpostd/main.go`：HTTP 服务、优雅退出。
- `go/internal/app`：路由、静态页、卡片缓存、Telegram webhook。
- `go/internal/upstream`：FxTwitter → vxTwitter → fxtwitter.dpdns.org；文章反查。
- `go/internal/model`：推文、作者、媒体、引用、文章规范化。
- `go/internal/service`：Base/Full 缓存、引用链、父帖链。
- `go/internal/translate`：Bilibili Index-Translate 客户端，自然口语化提示词。
- `go/internal/card`：Go Canvas 导出卡（`fogleman/gg`、`skip2/go-qrcode`、`golang.org/x/image`）。
- `go/internal/rich`：Telegram Rich Message HTML。
- `go/internal/telegram`：inline query、callback、webhook、进度条。
- 根 `Dockerfile`：Go 多阶段 → distroless；复制 `public/`、`assets/`。
- `go/Dockerfile`：Go 服务自身构建；部署以根 Dockerfile 为准。

### 旧 Node

- `server.js`、`lib/*.js`、`public/*` 保留作行为参考。
- `lib/telegraph.js`、Telegraph 文档、Telegraph 构建/部署依赖已删除。
- Node 测试仍保留；Node 不作为生产入口。

## 3. HTTP API 规格

统一错误：

```json
{ "error": { "code": "BAD_REQUEST", "message": "..." } }
```

| 方法 | 路径 | 行为 |
|---|---|---|
| GET | `/api/health` | `ok,name,uptime,build,cardReady` |
| GET | `/api/version` | `ok,name,version,build,startedAt,runtime` |
| GET | `/api/tweet?url=…&quick=1` | quick 基础数据 + `translationPending`；full 补翻译/引用/父帖 |
| GET | `/api/card/{id}` | 导出卡 PNG；`?cover=1` 顶部 16:9；未命中单飞渲染 |
| POST | `/api/card/{id}` | 浏览器上传 PNG/JPEG（最大 8MB，记录 w/h） |
| GET | `/api/img?u=` | twimg 图片代理，大小限制、缓存、降级 |
| GET | `/api/video?u=` | 视频代理，透传 Range/206 |
| GET | `/api/hls?u=` | HLS 重写（可后续实现） |
| GET | `/`、`/status/:id`、`/i/article/:id` | 首页/解析页壳（`public/tweet.html`） |
| POST | `/tg/webhook` | 校验 `x-telegram-bot-api-secret-token = sha256(TELEGRAM_BOT_TOKEN)`，先回 200，异步处理 |

Tweet 数据要求：

- 支持 `/user/status/:id`、纯数字 ID、`/i/article/:id`。
- 引用最多 3 层，父帖最多 6 层，断开循环。
- 字段保持前端兼容：`author{name,screenName,avatar}`、`media[]`、`quote`、`parent`、`translation`、`createdAt`、`likes/retweets/replies/views`。
- 无效 URL 400 `INVALID_URL`；不存在 404 `TWEET_NOT_FOUND`；上游故障 502 `TWEET_FAILED`。

## 4. 翻译规格

- 禁止机翻感；按语境/情绪/说话人语气翻译。
- 口语、吐槽、玩梗、网络表达用自然口语；正式说明用自然书面语。
- 不逐字直译，不添加原文没有的信息；保留立场、幽默、事实。
- 专有名词/产品名/技术术语保留英文，必要时首次括号解释。
- 只输出译文，不解释、不点评、不复述指令。
- temperature `0.4`。
- Node 与 Go 客户端提示词保持一致。

## 5. 导出卡规格（核心视觉契约）

### 5.1 时间线顺序

从上到下：

1. 最深引用（inner）
2. 外层引用（parent）
3. 主帖（main，最下面）

### 5.2 几何

- 卡片宽 `1080px`，高度动态，最高 12000。
- 子帖头像：`72px`，左 `x=56`，圆心 `x=92`。
- 主帖头像：`112px`，左 `x=36`，圆心 `x=92`。
- 二维码：`128px`，主帖右上 `x=916`，与主帖头像底边对齐。
- 子帖正文：`x=148`，宽 `784px`。
- 主帖正文：`x=36`，宽 `1008px`，保持主帖旧布局，不与子帖列强制对齐。
- 子帖头像/主帖头像圆心必须同竖线 `x=92`，连线垂直。
- 主帖照片/视频封面按比例；媒体不横向压扁。

### 5.3 字体（当前重点）

- **用户明确要求使用苹方字体，不要 Noto Sans SC。**
- 已放入：
  - `assets/fonts/PingFangSC-Medium.ttf`
  - `assets/fonts/PingFangSC-Semibold.ttf`
- 字体策略：
  - 正文、@handle、尾注使用 PingFang SC Medium（500）。
  - 用户名使用 PingFang SC Semibold（600）。
  - 主帖姓名/引用姓名必须明显更粗；不要用细体。
  - **禁止再用 Noto Sans SC 作为默认卡片字体。**
- Go `card.Config` 已增加 `FontFile`（Medium）和 `SemiboldFile`；`Renderer` 应有按 `(size, weight)` 缓存字体面的实现。
- 当前卡片代码处于“已改 Config、尚未完成 face 选择/编译验证”的状态；新会话第一件事是修复并跑 `go test ./...`。
- 不要用多层偏移/描边来模拟粗细；直接使用 PingFang Medium/Semibold 字体文件。
- PingFang 属于 Apple 字体；已从第三方仓下载到本地资产。上线/分发前需确认字体许可；如不能分发，需换成用户提供的有授权 PingFang 文件。

### 5.4 尾注（参考图）

- 左侧依次显示 X 风格矢量图标 + 数字：
  1. 心形（喜欢）
  2. 转发
  3. 评论
  4. 浏览量柱状图
  5. 如需要收藏，使用 X 书签图标
- 图标必须直接用 X 的矢量路径绘制，不使用 `♥ ↻ ◉ ▮` 等字符/emoji。
- 可直接复用旧 Node `lib/server-card.js` 的 `X_ICONS` 路径：
  - heart：`M12 21.35C10.7 20.2 2 15.1 2 9.5 2 6 4.7 3.5 8 3.5c1.9 0 3.2.9 4 2 .8-1.1 2.1-2 4-2 3.3 0 6 2.5 6 6 0 5.6-8.7 10.7-10 11.85Z`
  - retweet（ stroke）：`m2 9 3-3 3 3`、`M13 18H7a2 2 0 0 1-2-2V6`、`m22 15-3 3-3-3`、`M11 6h6a2 2 0 0 1 2 2v10`
  - reply：`M12 2.2C6.6 2.2 2.2 6.2 2.2 11.1c0 2.7 1.3 5.1 3.4 6.8v3.9l3.7-2.1c.9.2 1.8.3 2.7.3 5.4 0 9.8-4 9.8-8.9S17.4 2.2 12 2.2Z`
  - views：`M3 21h2.5v-8H3v8Zm5.4 0h2.5V3H8.4v18Zm5.5 0h2.5V9h-2.5v12Zm5.6 0H22V5.5h-2.5V21Z`
- Go 实现需要 SVG path 解析器或手写 Canvas path，保证图标与 X 一致。
- 时间右对齐，格式 `YYYY/MM/DD HH:mm:ss`，并转换到 UTC+8；参考图要求例如 `2026/11/26 02:01:29`。
- 图标/数字字号约 25px，灰色；日期约 25px。

### 5.5 二维码

- 参考图样式：**无白色底板、无边框、无实色 quiet-zone 矩形**。
- 直接在深色卡片上绘制浅色/白色模块，深色作为空隙；保持 128px。
- 必须用手机或 `jsQR` 验证仍可扫描；当前实现已用 jsQR 成功解码。
- 二维码始终跟随主帖并位于主帖右上。

## 6. Telegram 规格（当前核心）

### 6.1 Inline 交互

用户粘贴 `@ptxxbot <推文链接>` 时：

- Inline 结果应立即触发/完成 X 帖子解析；**不要**在消息发出后再展示“解析链接”按钮。
- 用户选择/发送 inline 结果后必须自动开始解析；**不能再要求用户点击任何解析按钮**。
- 解析消息的下方不需要解析按钮；最终消息/中间消息的 `reply_markup` 必须为空。
- 若 Telegram inline API 无法在没有键盘的情况下编辑已发送消息，应在 inline query 阶段生成最终 Rich Message 并作为结果返回，而不是依赖 chosen 后编辑。
- 旧的 callback 按钮流程可保留作兼容，但不能作为新交互入口。
- 进度动画：用户之前要求保留旧 ASCII 进度条；如果 inline 无按钮导致无法编辑，应在可行路径（直接消息/旧 callback）保留；不得为了动画重新引入按钮。最终以“无按钮、自动解析”为优先。

### 6.2 进度条（旧样式）

- 宽度 24 字符。
- 五种样式：`#`/`-`、`=`/`.`、`+`/`-`、`#`/空格、`-`/空格。
- 标签和比例：
  - 12% 正在读取推文…
  - 35% 正在整理引用与译文…
  - 68% 正在生成导出图与富文本…
  - 90% 正在封装富文本…
- 更新间隔约 250–350ms。

### 6.3 Rich Message

- 用户名与正文之间：`<p><b>...</b></p><p>&nbsp;</p>`。
- 每层引用前 `<hr/>`。
- 无数字 ID、无树形前缀、无未识别字符。
- 视频：

```html
<video src="https://<public-base>/api/video?u=<encoded-video-url>"></video>
```

- 卡片：

```html
<figure><img src="<public-base>/api/card/<id>"/></figure>
```

- 来源 `<footer>`，正文 `<details>`；超过 32KB 去除媒体降级。
- 视频代理必须支持 Range/206（已实测）。

### 6.4 Webhook

- `/tg/webhook` 校验 secret，先返回 200，异步处理。
- callback 必须 `answerCallbackQuery` 并清空键盘。
- 直接私聊 URL 消息目前 Go 未实现；新会话应补。
- Webhook 地址由 `TELEGRAM_PUBLIC_BASE + /tg/webhook` 自动设置。

## 7. 当前生产状态

- 最新已部署 Go 地址（可能随部署变化）：
  `https://xpost-qlbqmtdo-gentle-canyon-7.cloady.io`
- 生产 Go 已包含：
  - Tweet API、图片/视频代理；
  - 时间线卡片：已修复头像/QR/尾注图标/日期/透明 QR；
  - Telegram inline 按钮 + callback + 静态进度（动画接入前的版本）。
- **尚未部署**：
  - PingFang 字体替换（当前代码未完成 face 集成）；
  - 最新无按钮自动解析；
  - 进度条动画接入（代码已有 progress.go，但尚未完整验证/部署）。
- 当前生产卡片实际仍使用 Noto Sans SC/合成粗体；这不是用户要的最终字体。
- `fixx.cc.cd` 自定义域名 TLS 连接被重置；部署输出“域名已恢复（不申请证书）”。需要重新申请证书或恢复 DNS。
- Cloady build 校验有 BUILD 变量恢复导致线上 build 落后；不影响功能，但新会话可修部署变量顺序。

## 8. 部署

### 8.1 命令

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

- `scripts/deploy.mjs` 已支持 `CLOADY_RUNTIME=go`。
- 打包 `Dockerfile`、`go/`、`assets/`、`public/`；startCmd `/xpostd`；设置 `PUBLIC_DIR`、`FONT_FILE`、`BUILD`。
- Cloady 免费额度只允许一个应用；创建新 app 需要支付卡，因此只能替换现有 `xpost`。
- 部署脚本会尝试设置 Telegram webhook；Go 启动时也会自动 `setWebhook`。
- 根 Dockerfile 需要包含 `PingFangSC-Medium.ttf` 和 `PingFangSC-Semibold.ttf`。
- 部署后必须设置/确认 webhook，先测试再通知用户。

### 8.2 环境变量

- `PORT=3000`
- `PUBLIC_DIR=/app/public`
- `PUBLIC_ASSET_BASE=<公网地址>`
- `TELEGRAM_PUBLIC_BASE=<公网地址>`
- `FONT_FILE=/app/assets/fonts/PingFangSC-Medium.ttf`
- `FONT_FILE_SEMIBOLD=/app/assets/fonts/PingFangSC-Semibold.ttf`
- `FONT_FILE_SEMIBOLD` 需加入 Dockerfile/env；当前代码需按此实现。

## 9. 测试与验收

### Go

```powershell
cd D:\Project\WebBox\go
go test ./...
go build -o xpostd.exe ./cmd/xpostd
$env:PORT="3099"; $env:PUBLIC_DIR="..\public"
$env:FONT_FILE="..\assets\fonts\PingFangSC-Medium.ttf"
$env:FONT_FILE_SEMIBOLD="..\assets\fonts\PingFangSC-Semibold.ttf"
.\xpostd.exe
```

### 关键链接

- 视频/引用：`https://x.com/0x_MrFive/status/2125639917162381812`
- 长用户名/引用：`https://x.com/lixin5jtg/status/2125592302659723734`
- 多引用/头像：`https://x.com/Philo2022/status/2125481927893549148`
- 当前目标视觉：`https://x.com/Croatian199410/status/2125651101445959736`

### 必测

- `/api/card/2125651101445959736` 返回 1080 宽 PNG；PingFang 字体正确、无细体；
- 尾注图标与参考图一致，日期 `YYYY/MM/DD HH:mm:ss`；
- 透明反色 QR 用 `jsQR`/手机可扫；
- `/api/video` Range 206；
- `@ptxxbot <link>` 发送后自动解析，无解析按钮；
- 解析过程中保留进度动画（如果该路径可编辑）；最终按钮为空；
- 长用户名不得横向压缩；
- 视频在折叠 Rich Message 中显示；
- webhook 返回 200。

## 10. 新会话开发优先级

1. **修复 PingFang card face 集成**：`faceWeight`、Medium/Semibold、编译测试。
2. **把 `FONT_FILE`/`FONT_FILE_SEMIBOLD` 接入 App/Dockerfile/deploy**，更新 `assets`。
3. **移除 inline 解析按钮**：inline query 阶段解析并返回最终 Rich Message；不依赖 chosen 后二次点击。
4. **接入进度条动画**到可行的 callback/direct 路径；无按钮优先级最高。
5. **实现直接私聊 URL**（如果用户使用私聊）。
6. **精确 X 图标 SVG path**（heart/retweet/reply/views/bookmark）。
7. **补 `/api/card` POST/cover、OG/文章页、HLS**。
8. **完整回归 + 部署 + webhook 验证**。

## 11. 禁止项

- 不再使用 Noto Sans SC 作为最终卡片默认字体。
- 不再让用户点击第二个解析按钮。
- 不使用 emoji/字符充当 X 数据图标。
- 不给二维码加白色底板/边框。
- `-t`/`-T` 仅译文视图不引入 Telegraph：先按预算翻译文章标题与正文，再渲染仅译文投影；长文章仍由 inline teaser + x.com 文章链接承载。
- 不在未测试时直接替换生产；先本地测试，再 `--replace`。
- 不再反复循环编辑；按本规格分阶段完成并验证。