# XPost

把 x.com 链接换成你的域名即可解析推文：正文/翻译/图片/视频播放与下载、渲染成图片、Telegram/聊天工具预览卡片；支持 `x.com/i/article/…` 长文章链接，自动反查引用帖并渲染全文。导出图为 1620px 宽（3× 像素密度），多图使用两列网格，父子帖统一头像与「用户名 / @ID」上下排版，视频显示封面和播放角标。

## 快速开始

```bash
npm install
npm start          # 默认 127.0.0.1:8787
```

打开首页粘贴 x.com 链接，或直接把链接里的 `x.com` 替换成本站域名。

## 结构

- `server.js` — 单文件 HTTP 服务（路由/代理/缓存/页面）
- `lib/twitter.js` — 推文抓取（FxTwitter + vxTwitter 兜底）与规范化
- `lib/translate.js` — 翻译（Index-Translate-9B，术语保留，缓存与防回显）
- `lib/page.js` — 机器人 OG / InstantView HTML
- `public/` — 入口页、帖子页脚本、样式
- `test/` — 测试（`npm test`）

## 性能设计

- 机器人请求 3.5s 内用基础数据直接出 OG 卡片；浏览器先渲染基础数据，译文/引用后台补全
- FxTwitter 6s 超时 + vxTwitter 2.2s 兜底并行
- 基础/完整数据各 10 分钟内存缓存；翻译 LRU 缓存（500 条）+ 并发去重
- 图片资源强缓存；`tweet.js/style.css` 使用 `no-cache`，避免移动端长期持有旧脚本
- 图片并行加载、照片优先 2048px 大图并在内存中去重；同一帖子对象的未分页 PNG 结果可复用，打开导出预览后确认导出不重复渲染
- 浏览器访问无图帖后自动生成并缓存预览图（`/api/card/:id`）：预览卡片使用 1080px JPEG（约 240KB，抓取更快），手动导出保持 1620px PNG；引用帖内嵌图片按 contain 完整显示，不裁切
- 纯文本帖无导出图时预览不等待：og:image 直接回退作者头像，卡片端点也零等待（无导出图即代理头像）；任何人打开页面生成导出图后，后续抓取自动升级为导出图，标题与描述文本不变
- 长文章：解析 `article.content.blocks` 渲染标题、段落、引用与列表；正文中的链接可点击，`x.com/i/article/…` 链接通过 FxTwitter 搜索反查引用帖；引用标记只在聊天预览文字中使用 `➥  用户名`，解析页与导出图不显示箭头，二者的引用角标统一为蓝色 `#1d9bf0`
- E2E 覆盖桌面与 390×844 移动端：悬浮按钮固定、预览放大、导出下载、1620px 高分辨率、二维码解码、JPEG 分页、预览卡片、长文章全文渲染；两端导出图逐像素一致

## 部署

```bash
CLOADY_TOKEN=<token> npm run deploy              # git 来源：原地 redeploy；上传来源：提示加 --replace
CLOADY_TOKEN=<token> npm run deploy -- --replace # 上传来源：删除并重建同名应用
```

部署脚本打包前计算源码 `build`（9 个运行时源文件 sha256 前 12 位），运行后请求 `/api/version` 核对线上 `build`，不一致直接失败。git 来源原地 redeploy，请先 push。`--replace` 仅用于上传来源：会删除并重建同名应用，保留变量、资源规格和自定义域名，但不会申请证书；上传在删除之前完成，重建失败时旧应用不可恢复。

## 主题

入口页、解析页与 OG/InstantView 直出页固定暗色（`color-scheme: only dark`），不跟随系统浅色模式；存图 Canvas 始终为黑底。
