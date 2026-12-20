# 渲染引擎测试、基准与视觉回归体系

> **历史设计稿（Node 时期）**：文中 `server.js`/`lib/`、`data/cards` 与旧渲染/Telegraph 流程均为当时背景，部分未落地并已被 Go 实现取代。当前测试与实现见 [文档索引](../README.md)、[testing.md](../testing.md)、[architecture.md](../architecture.md)。

> 状态：设计稿，尚未落地。  
> 范围：只定义测试资产、基准方法、验收阈值与迁移步骤；**不修改业务代码，不部署，不调用生产写接口**。  
> 适用对象：`lib/server-card.js`（1080 服务端兜底卡）、`public/tweet.js`（1620 浏览器导出）、`server.js` 卡片端点与缓存、`lib/page.js` 预览 URL、`lib/telegraph.js` 图片上传、`scripts/deploy.mjs` 部署约束。  
> 行号基于 2026-11-22 当前工作树；若渲染重构移动了代码，以函数名/行为描述为锚，行号仅作定位参考。
> 文中“拟新增”的脚本/env 均为本设计的建议契约，当前仓库尚未实现。

---

## 目录

0. 结论摘要
1. 现状审计（测试资产、关键路径、本机实测、根因假设、缺口）
2. 测试矩阵（fixture、场景、语言、媒体）
3. 基准脚本设计（运行模型、场景、采样、schema、基线比较）
4. 视觉/像素/QR/分页/预览/Telegraph mock/布局契约
5. 服务级测试（单飞、健康、超时取消、缓存）
6. 运行方式与 CI（本地、分层、无 Chrome 降级）
7. 验收阈值（1080、1620、浏览器、可靠性、回归判定）
8. 迁移阶段
9. 风险与未决
10. 本机复现命令

---

## 0. 结论摘要

1. 当前测试能证明“能生成图”，但不能证明“在 1GB / 0.5 CPU 下不会因渲染崩溃”，也没有像素级质量门槛。现有 E2E 在缺少 Chrome 时直接 `exit(0)`（`test/export.e2e.mjs:20-23`），CI 可以在零视觉覆盖的情况下通过。
2. 本机实测已经复现两类用户可感知故障：
   - 服务端最坏组合卡片触发 `H > 20000` 缩放，输出宽度从 1080 掉到 **743px**（`lib/server-card.js:302-304`），字变小、清晰度下降。
   - 浏览器导出在约 1200 次长文本重复时 `toBlob` 返回 null，报“生成图片失败”；而分页是在整张画布分配之后才切块（`public/tweet.js:669-670`、`976-986`），分页救不了超长帖。
3. 因此测试体系必须分三层同时守门：
   - **输出契约层**：宽高、格式、字节数、QR、预览 URL、Telegraph 顺序。
   - **资源层**：进程 RSS / cgroup peak、事件循环延迟、并发渲染数、超时后是否仍在跑。
   - **视觉层**：同一 fixture 的像素差异、文字裁切、媒体占位、分页接缝。

---

## 1. 现状审计

### 1.1 现有测试资产

| 文件 | 已覆盖 | 主要缺口 |
| --- | --- | --- |
| `test/xpost.test.js` | 抓取/规范化、OG HTML、Telegram/Telegraph 流程、缓存重启恢复、图片代理 | 不测渲染耗时/内存；OG 只查字符串；Telegraph 用注入函数，无真实上传 mock |
| `test/server-card.test.js` | 服务端卡片可出 PNG、1080 宽、高度 200–7000、冷链接缓存、封面裁剪、inline 结果 | 高度上限 7000 掩盖 10k–20k 长卡；不测 1620；不测最坏高度；不测多语言字体 |
| `test/edge-cases.test.js` | 同 ID 8 并发单飞、磁盘只写一次、限流、媒体代理、Telegraph 顺序 | 没有不同 ID 并发；没有内存/CPU 断言；没有超时取消；没有故障注入 |
| `test/export.e2e.mjs` | 真实 Chrome：预览、下载、QR 解码、JPEG 分页、桌面/移动一致性、嵌套引用 | 所有媒体被替换为 1×1 PNG（`:61-62`）；无 Chrome 直接跳过且成功退出（`:20-23`）；无像素基线；无长文本上限 |
| `test/mock-upstream.mjs` | FxTwitter/vxTwitter/翻译/头像 mock，英文与中文 fixture | 无日/韩/阿/俄/emoji fixture；无独立视频主媒体；无 Telegraph `/upload` mock |

现有 `assertRealPng` 允许高度到 7000（`test/server-card.test.js:32`），而实测长文本已经到 14788；E2E 多图断言只要求 3000–7000（`test/export.e2e.mjs:139`）。这意味着当前测试对“越长越危险”的方向几乎没有约束。

### 1.2 渲染与缓存关键路径

**服务端卡片（1080）**

- 固定逻辑宽 `W = 1080`：`lib/server-card.js:208`。
- 先创建 `1080×100` 测量画布：`:225`。
- 正文最多 300 行、引用最多 200 行：`:227-235`；`wrapLines` 逐字符 `measureText`：`:101-127`。
- 图片通过本地 `/api/img` 代理下载，单张下载上限 8MB：`:54`、`:241-258`。
- 高度由文本、媒体、引用、嵌套引用累加：`:271-301`。
- 超过 20000px 时对整个画布等比缩小：`:302-304`，因此**宽度不再等于 1080**。
- 一次性分配整张画布并 PNG 编码：`:304-305`、`:562`。
- 字体 6 个文件，主字体 17MB + Emoji 5.6MB，首次渲染时全部注册：`:7-12`、`:186-199`。

**HTTP 卡片与缓存**

- 同一 ID 单飞，但只按 ID 去重：`server.js:140-155`。
- 超时用 `Promise.race` 实现，**没有把取消信号传给原生渲染**：`server.js:101-109`、`:146`。
- 卡片缓存：30 分钟、64MB、`CARD_VERSION = 5`：`server.js:194-202`。
- 磁盘缓存是 base64 JSON，同步写：`server.js:237-247`。
- 封面裁剪会解码整张卡片再裁 1080×566：`server.js:159-185`。
- 路由：GET/HEAD `?cover=1`、POST 8MB：`server.js:788-826`；健康检查：`:757`；启动时探测 `cardReady`：`:888-893`。
- 机器人页面最多等卡片 1.2s，然后头像兜底：`server.js:560-568`。

**浏览器导出（1620）**

- 逻辑宽 540，默认 `scale = 3`：`public/tweet.js:518-519`。
- 先测量全部文本，再一次性分配 `540*3 × height*3` 画布：`:669-674`。
- 分页在完整画布绘制完之后才切：`:973-986`。
- 导出后 JPEG 上传缓存，单文件 8MB 上限：`:1249-1265`。
- 字体使用系统字体栈（`-apple-system / Segoe UI / PingFang SC / Microsoft YaHei`）：`:544`，跨 OS 像素不可能天然一致。

**预览与 Telegraph**

- OG 卡片 URL 为 `/api/card/:id?v=<card.at>`：`lib/page.js:105`；有帖子图时优先帖子图：`:103-113`；meta 输出：`:144-150`。
- Telegraph 先抓取卡片 URL，再 POST `TELEGRAPH_API/upload`，只接受 `/file/<name>`：`lib/telegraph.js:66-88`；`TELEGRAPH_API` 可被 env 覆盖：`:8`。
- 导出图必须在 Telegraph 正文最后；无主图时同一张图作为顶部预览：`lib/telegraph.js:381-420`（已有测试覆盖顺序）。

**部署约束**

- `BUILD` 是源文件 sha256 前 12 位：`scripts/deploy.mjs:37-44`。
- 打包包含 `server.js/lib/public/assets`：`:160-180`。
- 平台对 >1GB 内存在部署前直接中止：`:206-210`。
- 部署后校验版本并等待重启：`:282-331`。
- `--replace` 会删除应用并清空容器内 `data/`，磁盘卡片缓存随之丢失；测试必须覆盖“清空后 OG 不指向 404 卡片”。

### 1.3 本机实测（可复现）

环境：Windows 10、Intel i7-8750H（12 线程）、17GB 内存、Node `v24.13.0`、`@napi-rs/canvas 1.1.1`、仓库当前工作树（非 HEAD 快照）、字体同仓库。测量时媒体 URL 指向 `http://127.0.0.1:1`，图片快速失败，因此下表是**纯文本/布局 + 编码**成本，真实媒体只会更高。

下表由一次性本地脚本测得（未提交）；§10 是体系落地后应提供的可复现入口。两次测量之间的高度差异最可能来自翻译块是否已补全，已在浏览器部分标注。

**服务端 `renderServerCard`（1080）**

| 场景 | 高度 | PNG 字节 | 耗时 | 备注 |
| --- | ---: | ---: | ---: | --- |
| 短英文 | 436 | 41.6KB | 711ms | 首次含模块导入与字体注册 |
| 中文短帖 | 916 | 287KB | 93ms | 字体已热 |
| 三层引用 | 1306 | 146KB | 324ms | |
| 14k 字符长帖 | 10468 | 3.46MB | 988ms | |
| 40k 字符（触顶 300 行） | 14788 | 6.69MB | 1788ms | 静默截断 |
| 最坏组合：长文 + 长引用 + 4 主图 + 4 引用图 | 20000 | 4.53MB | 3198ms | **宽度 743，触发 20000 缩放** |

单进程 RSS：起始 59MB，峰值 277MB，结束后 204MB；`external` 16MB。

**并发（同一最长文本，不同 ID 语义）**

| 并发数 | 墙钟 | 峰值 RSS |
| ---: | ---: | ---: |
| 1 | 3.17s | 244MB |
| 2 | 2.68s | 324MB |
| 4 | 3.24s | 484MB |

4 路并发在 17GB 主机上仍近似线性吃内存；在 1GB 容器里再叠加 64MB 卡片缓存、64MB 图片缓存、字体和 Node 基础内存，余量已不足一半。若把同样并发换成 1620（像素翻 2.25 倍），越界风险直接翻倍；这是“1G 内存都不够”的最直接证据。

**画布编码（`@napi-rs/canvas`，合成内容）**

| 尺寸 | 像素 | PNG | JPEG q92 |
| --- | ---: | ---: | ---: |
| 1080×14788 | 16.0MP | 1.22s / 7.5MB | 353ms / 5.1MB |
| 1620×20000 | 32.4MP | 3.36s / 13.0MB | 1.13s / 9.57MB |
| 1620×22182 | 35.9MP | 3.95s / 14.4MB | 1.05s / 10.6MB |

PNG 在长卡上是主要 CPU 成本；本机 3.36s 在 0.5 CPU（约 4–6 倍慢）下可能到 13–20s，叠加图片解码与 Node 20 差异后，25s 预算已经没有安全边际。

**封面裁剪**

最长卡（1080×14788，6.78MB PNG）裁 1080×566：耗时 987ms，峰值 RSS 305MB，输出 0.19MB。成本主要来自解码整张 16MP PNG（`server.js:164`）。

**多语言**

日/韩/阿/俄/emoji 短帖均成功：高度 724–1060，PNG 138–233KB，热态 88–254ms。字体覆盖存在，但当前没有“是否 tofu / 是否 RTL 正确”的断言。

**浏览器 Canvas（Chrome，headless）**

| 文本重复次数 | 输出 | 耗时 | 结果（PNG，默认） |
| ---: | --- | ---: | --- |
| 100 | 1620×6180 | 714ms | 2.69MB |
| 400 | 1620×23394 | 1106ms | 10.5MB |
| 1000 | 1620×57306 | 3812ms | 92.8MP |
| 1200 | — | 132ms | `toBlob` 返回 null，“生成图片失败” |
| 2400 | — | 230ms | 同上 |

同一批内容用 `publishCard` 的 JPEG q0.94 参数：100 次 2.21MB；400 次 **8.59MB**，超过 `public/tweet.js:1253` 的 8MB 上限，卡片不会上传；800 次 17.09MB。高度会随译文是否已补全而变化（100 次 PNG 6180 vs JPEG 6402 的差异来自翻译块），因此视觉测试必须等待 `translationPending === false` 或让翻译 mock 明确失败。

高度在 1200 次重复时约 68.6k，超过 Chrome 单边 65535 的常见上限（此为推断，失败本身是实测）。无论具体上限是多少，当前代码没有任何“先估算、超限先分页”的保护。

### 1.4 崩溃 / 内存 / CPU 根因假设

| 编号 | 假设 | 证据与对应代码 | 验证测试 |
| --- | --- | --- | --- |
| H1 | 1620 整卡的原生位图 + 编码缓冲超过 1GB 容器可用内存，触发 OOM kill | 1620×20000 RGBA 约 129.6MB；PNG 编码另测约 72–100MB 增量；`:304`、`:562` | Docker 1g/0.5cpu 下渲染 1620 最坏卡，读 `memory.peak` 与 `OOMKilled` |
| H2 | 只做了同 ID 单飞，不同 ID 可无限并发渲染 | `server.js:144` 仅 `cardPending` 按 id；实测 4 路 484MB | 6 个不同冷 ID 同时请求，统计峰值与同时在渲染数 |
| H3 | 超时不取消原生渲染，慢任务在超时后继续占用 CPU/内存 | `server.js:101-109` 只 race promise；`renderServerCard` 无 AbortSignal | 上游挂起 + `CARD_TIMEOUT_MS=1500`，超时后继续采样画布分配/编码计数 |
| H4 | 图片下载有 8MB 上限，但解码后的位图没有上限 | `server-card.js:54` 是字节上限；4 张 2048² RGBA 约 67MB | 4×2048×2048 fixture，测峰值 RSS |
| H5 | 封面裁剪解码整张长卡 | `server.js:164-170`；实测 987ms/305MB | 冷/热封面各 20 次，测 p95 与峰值 |
| H6 | base64 磁盘缓存同步写放大内存并阻塞事件循环 | `server.js:237-247`；6.7MB PNG → ~9MB JSON | 写 6.7MB 卡时测事件循环 p99 与 RSS 增量 |
| H7 | 浏览器整卡分配无上限，分页发生在分配之后 | `public/tweet.js:669-670` vs `976-986`；1200 次重复失败 | 注入 canvas 分配守卫，断言超限前已分页 |
| H8 | 20000px 上限通过缩小宽度实现，破坏 1080 契约 | `server-card.js:302-304`；实测 743px | 最坏组合断言宽度必须 1080 |
| H9 | 字体全量常驻，冷启动成本高 | 17MB TTF + 5.6MB Emoji，`:186-199`；短卡 59→165MB | 冷启动 RSS、字体注册耗时 |
| H10 | 缓存预算与渲染峰值叠加 | 卡片 64MB + 图片 64MB + 推文缓存，`server.js:194-202`、`:291-293` | 预热缓存到上限后再渲染最坏卡 |

### 1.5 现有测试缺口（需要新增的门）

1. 没有 RSS / cgroup / 事件循环 / 并发渲染数断言。
2. 没有“超时后任务真的停止”的验证。
3. 没有 1620 服务端路径，也没有 1080/1620 共用布局的契约测试。
4. 没有多语言（日/韩/阿/俄/emoji）fixture 与字形覆盖断言。
5. 没有真实尺寸媒体；1×1 PNG 无法发现解码内存、模糊、纯色占位。
6. 没有不同 ID 并发、队列、限流组合。
7. 没有像素基线、文字裁切、媒体占位、QR 在服务端的解码。
8. 没有 Telegraph `/upload` mock 与失败降级。
9. 没有预览 URL 生命周期（`?v=`、封面 ETag、清空 data 后不指向 404）。
10. 没有原生模块/字体加载失败的故障注入。
11. 没有 soak（30 分钟持续渲染）与内存斜率。
12. 没有“已知退化”清单，修复前无法安全地先加门。

---

## 2. 测试矩阵

### 2.1 Fixture 组织

拟新增：

```text
test/fixtures/render/
  tweets.mjs          # 纯数据 fixture，固定 id/createdAt/url
  media.mjs           # 程序化生成确定性 PNG/JPEG（不提交大二进制）
  expected.mjs        # 每个 fixture 的宽高范围、特性、已知问题
test/mock-telegraph.mjs
test/harness/
  server.mjs          # 启动/停止 server.js，等待 /api/health
  probe.cjs           # NODE_OPTIONS=--require，采样 RSS/事件循环/画布计数
  canvas-guard.js     # Playwright init script，记录并限制 canvas 分配
```

Fixture 必须固定 `createdAt`、`id`、`url`，并统一 `TZ=Asia/Shanghai`，否则时间戳和 QR 内容会让像素基线漂移。媒体由脚本按固定种子生成（棋盘格、渐变、文字标记），既能验证“不是纯色占位”，又避免仓库里堆大图。

### 2.2 内容 fixture

| ID | 场景 | 文本/结构 | 媒体 | 主要断言 |
| --- | --- | --- | --- | --- |
| R1100 | 无图基线 | 2 行英文 | 0 | 1080 宽，高度 200–700，QR 可解 |
| R1101 | 长文本 | 14k 英文字符 | 0 | 高度 10000–11000，字节 ≤5MB |
| R1102 | 极限文本 | 40k 中英混合 | 0 | 高度≈14788，300 行截断有显式标记 |
| R1103 | 换行/长 URL | 300 行 + 2k 字符无空格 URL | 0 | 不越界、不裁切、URL 可断行 |
| R1104 | 多语言混排 | 日 2k + 韩 2k + 阿 2k + 俄 2k | 0 | 四段均有字形、无 tofu、RTL 顺序正确 |
| R1105 | Emoji | ZWJ 家庭/旗帜/肤色 500 个 | 0 | 彩色像素比例 >0.5%，无崩溃 |
| R1106 | 单图竖图 | 短文本 | 1×1200×2000 | 高度上限 700，比例不变形 |
| R1107 | 双图 | 短文本 | 2 | 顺序与间距 |
| R1108 | 三图 | 短文本 | 3 | 三张都加载（沿用 E2E 请求计数） |
| R1109 | 四图 | 短文本 | 4 | 高度 3000–7000，宽度 1080 |
| R1110 | 四图 + 引用图 | 短文本 + 引用 | 4 + 1 | 引用块内图片高度 ≤1040 |
| R1111 | 坏图 | 短文本 | 4 个 404 | 仍返回完整卡，不出现 1×1 占位放大 |
| R1112 | 极端比例 | 短文本 | 4000×100、100×4000 | 高度被限制，画面不拉伸 |
| R1113 | 视频 | 视频 + 封面 + 时长 | 1 video | 播放角标、时长徽标 |
| R1114 | 视频无封面 | video 无 thumb | 1 video | 文本回退，不空白 |
| R1115 | GIF | gif | 1 gif | 播放角标 |
| R1116 | 附加块 | 投票 + 文章 + 社区笔记 | 0 | 三个块都存在，顺序稳定 |
| R1117 | 三层引用 | 主帖 → 引 1 → 引 2 → 引 3 | 0 | 服务端最多 2 层嵌套（`:275`），浏览器 3 层 |
| R1118 | 引用带媒体 | 每层 1 图 | 3 | 每层图片都渲染，总高不溢出 |
| R1119 | 最坏组合 | 40k 文本 + 40k 引用 + 4+4 图 | 8 | **目标宽度 1080**；Phase 0 先记录当前 743 为 xfail；RSS 与耗时上限 |
| R1120 | RTL 引用 | 阿拉伯主帖 + 阿拉伯引用 | 0 | 阿拉伯文顺序、标点位置 |
| R1121 | 翻译 | 英文 + 中文译文；引用也有译文 | 0 | 译文分隔线、字号、顺序 |
| R1122 | 相同译文 | translation === text | 0 | 不重复显示译文（`:216`） |
| R1123 | 缺字段 | 无 author、无 avatar、无 stats | 0 | 蓝色圆占位，不崩溃 |
| R1124 | 超长名字 | 200 字符 name/handle | 0 | 在 `maxWidth` 内裁切，不压 QR |
| R1125 | 循环引用 | quote 指回祖先 | 0 | 终止，不栈溢出（浏览器 `seen` 集合） |
| R1126 | 翻译待补 | `translationPending: true` | 0 | 基础卡先出，补全后缓存升级 |

### 2.3 场景矩阵

| 层 | 场景 | 输入 | 判定 |
| --- | --- | --- | --- |
| T0 纯函数 | URL/HTML/Telegraph 节点 | 现有单测 | 保持现有测试集全绿 |
| T1 服务端渲染 | R1100–R1126 | 直接 `renderServerCard`，媒体快速失败或本地图 | 宽高、字节、QR、像素、RSS |
| T1 缓存 | 冷/热、HEAD、cover、版本失效、磁盘损坏、只读目录 | 真实 HTTP | ETag、单飞、磁盘写次数 |
| T2 并发 | 16 同 ID；6 不同 ID；混合冷热 | 真实 HTTP | 上游次数、并发渲染数、峰值 RSS、健康 |
| T2 超时 | 上游 30s；`CARD_TIMEOUT_MS=1500` | 真实 HTTP | 2s 内 404；失败冷却 5s；进程存活 |
| T2 预览 | bot HTML、`?cover=1`、POST 新卡、清空 data | 真实 HTTP | URL 稳定、ETag、宽高、不指向 404 |
| T2 Telegraph | 成功 / 500 / 超时 / 非法 src | mock | `/file/` 成功；失败回退 card URL；顺序不变 |
| T2 故障 | canvas 导入失败、主字体失败、可选字体失败 | preload 注入 | cardReady=false/true，404 而非崩溃 |
| T3 浏览器 | R1100/R1103/R1109/R1117/R1119 | Chrome 1400×1200、390×844、DPR 3 | 截图、像素、QR、分页、上传 |
| T4 基准 | 1080/1620 × 短/长/最坏 | Docker 1g/0.5cpu | p50/p95、RSS、cgroup peak、OOM |
| T4 Soak | 30 分钟混合 1 rps | Docker | 内存斜率、无重启、失败率 |
| T5 视觉 | golden / 像素 diff | 同 T3 | 门槛见 §7 |

### 2.4 语言与字体检查

- 每个语言 fixture 至少包含：常用汉字/假名/谚文/阿拉伯字母/西里尔字母/数字/标点/emoji。
- 字体注册分“主字体必须成功、可选字体允许失败”：主字体失败时 `renderServerCard` 返回 null（`server-card.js:186-188`），健康检查应报 `cardReady:false`，而不是进程退出。
- 字形覆盖不能只看 `measureText().width > 0`（tofu 也有宽度）。采用两条：
  1. 渲染固定字符串，统计前景像素与非背景连通块数量；与同字体英文基线比较，异常少即判定缺字。
  2. 与 golden 图对比（见 §4），RTL 顺序和标点位置由像素基线兜底。
- Emoji fixture 统计非灰度彩色像素占比，确保彩色字体实际被使用，而不是单色 tofu。

### 2.5 媒体矩阵

- 尺寸：1200×800、1200×2000、4000×100、100×4000、2048×2048。
- 类型：photo、video（有/无 thumb、duration）、gif、坏 URL、慢 URL。
- 数量：0/1/2/3/4，主帖与引用各 4。
- 断言：
  - 请求计数与 `name=large` 参数（沿用 `test/export.e2e.mjs:170-179`）。
  - 媒体区域必须“非纯色”：采样方差 >10、边缘像素占比 >1%；否则判定为占位/加载失败。
  - 坏图仍输出完整文字卡，且不把 1×1 拉满整块区域。

---

## 3. 基准脚本设计

### 3.1 文件与职责

| 文件 | 职责 |
| --- | --- |
| `test/bench/render.bench.mjs` | 调度所有场景，输出 JSON |
| `test/bench/compare.mjs` | 与基线比较，生成 Markdown/JSON 判定 |
| `test/bench/soak.mjs` | 30 分钟持续流量与内存斜率 |
| `test/bench/baselines/<profile>.json` | 已审核基线 |
| `test/harness/server.mjs` | 启动 `server.js`、等待健康、收集日志、优雅停止 |
| `test/harness/probe.cjs` | `--require` 预加载：RSS、heap、external、事件循环、画布计数、异常计数 |
| `test/harness/docker.mjs` | 生成/运行 1g/0.5cpu 容器命令，读取 `memory.peak` 与 `OOMKilled` |

### 3.2 运行模型

**进程内微基准**（渲染库本身）：

```bash
node --expose-gc test/bench/render.bench.mjs --mode=direct --fixtures=R1100,R1101,R1119
```

- 预热 2 次（含字体注册），正式 7 次，取 median/p95。
- 每次前 `global.gc()`；采样 5ms 一次 RSS。
- 输出 `width/height/bytes/ms/rssBefore/rssPeak/rssAfter`。

**HTTP 集成基准**（真实服务端）：

```bash
CARD_TIMEOUT_MS=25000 node test/bench/render.bench.mjs --mode=http --profile=local
```

- 用 `probe.cjs` 启动 `server.js`，每 250ms 写一行 JSONL。
- 场景按 §3.3 顺序执行，冷缓存场景前删除 `data/cards/<id>.json`。
- 每个场景结束检查 `/api/health`、`/api/version.startedAt` 是否未变。

**容器基准**（验收用）：

```bash
docker run --rm --init \
  --memory=1g --memory-swap=1g --cpus=0.5 \
  -v "$PWD":/app -w /app \
  -e PROFILE=cloady-1g-0.5cpu \
  node:20-bookworm-slim \
  bash -lc "npm ci --omit=dev && node test/bench/render.bench.mjs --mode=http"
```

结束后读取：

```bash
docker inspect --format '{{.State.OOMKilled}} {{.State.ExitCode}}' <container>
```

Linux cgroup v2 同时记录 `/sys/fs/cgroup/memory.peak`；Windows 本地则只信 `probe.cjs` 的 RSS（并明确标注“非 cgroup 真值”）。

### 3.3 场景表

| 场景 | fixture | 并发 | 迭代 | 关键指标 |
| --- | --- | ---: | ---: | --- |
| S1 冷启动 | R1100 | 1 | 1 | 首次渲染耗时、字体注册、RSS |
| S2 短卡热 | R1100 | 1 | 20 | p50/p95、RSS delta |
| S3 长卡 | R1101 | 1 | 10 | p50/p95、高度、字节 |
| S4 极限卡 | R1102 | 1 | 7 | 截断、字节、p95 |
| S5 最坏组合 | R1119 | 1 | 5 | 宽度 1080、峰值、p95 |
| S6 多语言 | R1104/R1105 | 1 | 10 | 字体热态、像素覆盖 |
| S7 四图 | R1109 | 1 | 10 | 图片解码峰值 |
| S8 封面冷/热 | R1101 | 1 | 10 + 20 | 首次解码成本、热缓存 |
| S9 同 ID 16 并发 | R1100 冷 | 16 | 5 轮 | 上游=1、磁盘写=1、ETag 一致 |
| S10 不同 ID 并发 | R1101/R1119 | 6 | 3 轮 | 同时在渲染数、峰值、队列 |
| S11 1620 worker | R1119 | 1 | 5 | worker RSS、主进程 delta、p95 |
| S12 1620 降级 | 强制内存上限 | 1 | 5 | 404 或 1080 降级 + 降级头、无崩溃 |
| S13 soak | 混合 | 1 rps | 30min | 斜率、失败率、重启 |

S1–S10 默认 1080（服务端兜底）；S11–S12 为 1620（未来 worker/child 路径）。两套结果分别写 `1080` 与 `1620` 基线，不互相比较。

### 3.4 指标与采样

`probe.cjs` 每个采样点记录：

```json
{
  "t": 1730000000000,
  "rss": 312345678,
  "heapUsed": 12345678,
  "heapTotal": 23456789,
  "external": 3456789,
  "arrayBuffers": 2345678,
  "cpu": { "user": 123456, "system": 23456 },
  "loop": { "p50": 1.2, "p99": 18.4, "max": 120.0 },
  "canvas": { "created": 3, "encoded": 2, "loadImage": 5 },
  "errors": { "uncaught": 0, "unhandled": 0 }
}
```

画布计数通过拦截 `Module._load('@napi-rs/canvas')`，包装 `createCanvas`、`GlobalFonts.registerFromPath`、`canvas.encode` 实现；仅测试进程使用，不进业务代码。

### 3.5 输出 schema

```json
{
  "schema": 1,
  "profile": "cloady-1g-0.5cpu",
  "env": {
    "node": "v20.x",
    "napiCanvas": "1.1.1",
    "os": "linux",
    "cpuModel": "...",
    "cpus": 2,
    "totalMemMB": 1024,
    "build": "abc123def456",
    "fontSha256": "...",
    "fixtureSha256": "..."
  },
  "scenarios": {
    "S5_worst_1080": {
      "n": 5,
      "ok": 5,
      "p50Ms": 0,
      "p95Ms": 0,
      "maxMs": 0,
      "rss": { "baseMB": 0, "peakMB": 0, "deltaMB": 0 },
      "loop": { "p99Ms": 0, "maxMs": 0 },
      "output": { "width": 1080, "height": 20000, "bytes": 0, "mime": "image/png" },
      "errors": 0,
      "timeouts": 0,
      "restarts": 0,
      "oomKilled": false
    }
  },
  "verdict": { "pass": false, "failures": [], "warnings": [] }
}
```

### 3.6 基线比较与噪声

- 同一 `profile` 才做相对比较；Node/CPU/OS/字体任一变化，标记 `non-comparable`，只跑绝对阈值。
- 每项指标计算 `ratio = candidate / baseline`。
- 时间：`p95 ratio > 1.20` 失败，`> 1.10` 警告。
- 内存：`peak ratio > 1.15` 失败，`> 1.08` 警告；绝对上限优先。
- 输出字节：`> 1.30` 失败（除非有格式变更审批并重建基线）。
- 高度：固定 fixture 变化 >2% 或 >200px 失败；视觉变更必须显式更新基线。
- 噪声：先算 `(p75-p25)/median`，>10% 判本次无效，自动重跑一次；连续两次无效则标 `unstable`，不判代码失败。
- 基线更新必须由 PR 携带 before/after 数字和原因；禁止 CI 自动覆盖。

---

## 4. 视觉、像素、QR、分页与预览

### 4.1 Golden 策略

- 服务端卡片字体随包分发，跨平台可稳定；保存 **RGBA 像素哈希** + 270px 缩略图，长卡不存全尺寸。
- 浏览器依赖系统字体，按 `platform + chromeMajor + fontFingerprint` 分桶保存；跨桶只做结构断言，不做像素失败。
- 失败时输出三件套：baseline、candidate、diff（红/黄/透明三色），保留 14 天。
- `UPDATE_GOLDEN=1` 才能写基线；CI 中该变量无效。

截图矩阵（Playwright，`animations: 'disabled'`、`caret: 'hide'`、固定 TZ、媒体本地化）：

| 截图 | 视口/DPR | 断言 |
| --- | --- | --- |
| 解析页桌面 | 900×1200 / 1 | 引用标记、父帖链、媒体布局、无横向溢出 |
| 解析页移动端 | 390×844 / 3 | 悬浮按钮固定、无横向溢出、预览不超出视口 |
| 导出预览 | 桌面/移动 | `viewer-image` 完整、可放大、选项齐全 |
| 导出结果 | 1620 宽原图 | 像素基线、QR、统计栏、日期 |
| 长文章页 | 900×1200 / 1 | 目录、分节、引用、来源链接 |
| 分页切片 | 1620×≤4800 | 接缝、页数、最后一片高度 |
| 错误/空态 | 桌面/移动 | 失败提示可读，不出现空白画布 |

截图只保存 270px 缩略图与像素哈希；全尺寸图作为失败产物上传，避免仓库膨胀。

### 4.2 像素判定

对同尺寸图像逐像素比较 RGBA：

- `changed = count(maxChannelDelta > 12) / total`
- `MAE = mean(abs(delta))`
- `SSIM`（灰度，8×8 窗口）可选，作为辅助。

门槛：

| 指标 | 通过 | 警告 | 失败 |
| --- | ---: | ---: | ---: |
| changed ratio | ≤0.20% | 0.20–0.50% | >0.50% |
| MAE | ≤1.5/255 | 1.5–2.5 | >2.5 |
| SSIM | ≥0.995 | 0.990–0.995 | <0.990 |
| 尺寸 | 完全一致 | — | 任一不同 |

QR 区域从像素 diff 中排除，但必须单独解码通过；日期/时区固定，禁用动画与 caret。

### 4.3 结构质量断言（不依赖基线）

- 卡片四周 24px 内不得有内容像素（背景 `#161616` 容差 ≤2）。
- 底部统计栏与分隔线必须在画布内，不能贴边。
- 媒体区域方差 >10，禁止纯色占位。
- 文本最后一行下方到分隔线保留 ≥18px，防止裁切。
- QR 必须完整位于右上角且四周静区 ≥2 模块。
- 服务端输出不得等于 1×1 头像占位；PNG/JPEG 魔数与 IHDR/SOF 必须有效。

### 4.4 QR 检查

- 服务端：把 PNG 解码为 RGBA，用 `jsqr` 解码右上角；payload 必须精确等于 fixture `url`。
- 浏览器：沿用 `test/export.e2e.mjs:91-116`，但断言：
  - 1620 输出 QR 区域 ≥192px；
  - 分页时仅第一片包含 QR，其余片解码为空；
  - 超长 URL（2k 字符）仍可解码，或产品明确限制 URL 长度。
- 失败判定：任一次解码失败即失败，不允许“重试后偶发成功”。

### 4.5 分页检查

当前分页：逻辑 `sliceHeight=1600`，`scale=3`，每片 4800px 高（`public/tweet.js:502`、`:976-986`）。

断言：

1. 片数 `n = ceil(height / 1600)`（与实现一致）。
2. 每片宽 1620；高 `≤4800`；最后一片高 = `(height - 1600*(n-1))*3`。
3. 每片 JPEG（选择 JPEG 时）。
4. 拼接后与未分页全图逐像素比较：接缝行 MAE ≤2，整体尺寸完全一致。
5. 第一片 QR 可解，其余为空。
6. 新目标：**先估算高度、再决定是否分页**；单张 canvas 面积不得超过移动端安全上限（见 §7），超限时不得抛“生成图片失败”。

### 4.6 预览 URL 稳定性

测试用例：

| 用例 | 期望 |
| --- | --- |
| bot 请求两次 | `og:image` 完全一致，匹配 `/api/card/<id>\?v=<digits>` |
| 卡存在但帖子无图 | `og:image` 用卡片，不用头像（`page.js:105-113`） |
| POST 新卡后 | `v` 变化；新 URL 的宽高 meta 与新图一致 |
| `?cover=1` 重复 | ETag 一致；高度 500–566；字节 ≤300KB |
| 封面热缓存 | 第二次 <100ms（本地基线），不重复解码整卡 |
| `CARD_VERSION` 提升 | 旧磁盘缓存失效并重渲染，不返回旧版式 |
| 清空 `data/cards`（模拟 `--replace`） | 页面仍 200；`og:image` 不得指向 404 卡片；后续请求可升级为卡片 |
| HEAD | 与 GET 相同 ETag/Content-Length，无 body |

### 4.7 Telegraph 上传 mock

拟新增 `test/mock-telegraph.mjs`：

- `GET /file/:name` 返回对应字节。
- `POST /upload` 解析 multipart，校验 `image/png|image/jpeg`、≤8MB；按内容 sha256 生成稳定 `src: "/file/<hash>.png"`。
- 模式：`ok`、`500`、`timeout`、`bad-src`、`slow`。
- 统计：上传次数、字节、content-type、抓取 card URL 的次数。

断言：

- 成功：正文使用 `https://telegra.ph/file/<hash>.png`，上传 1 次。
- 500/超时/非法 src：回退 `cardUrl`，文章仍生成，不阻塞其他节点。
- 有主图时导出图在最后；无主图时在顶部（沿用 `test/edge-cases.test.js:344-430`、`:505-527`）。
- 同一推文并发生成只上传一次（沿用现有 chosen 去重语义）。
- 重新部署并清空 `data/` 后，已上传的 `/file/` URL 仍可访问；新页面生成时允许回退热链，但不得输出失效 URL。

### 4.8 共享布局契约（为布局引擎重构预留）

如果服务端与浏览器改为共享布局引擎，测试必须能证明“同一 fixture 在两端的逻辑布局一致”，而不是只比较最终图片。建议在测试构建中暴露一个只读布局快照（不进入生产输出）：

```js
{
  logicalWidth: 540,
  header: { height: 80, avatar: {...}, qr: {...} },
  text: { lineCount: 12, lines: [{ x, y, w, h }] },
  media: [{ x, y, w, h, type }],
  quote: { height, nested: [...] },
  footer: { y, height },
  totalHeight: 1234
}
```

断言：

- 行数、块顺序、嵌套层数完全一致。
- 归一化到同一逻辑宽度后，`y` 坐标误差 ≤2px，块高度误差 ≤2px。
- 媒体宽高比误差 ≤1%，不得出现拉伸。
- 两端口径不同（服务端 1080、浏览器 540）时，先除以各自逻辑宽度再比较比例。
- 布局快照通过后，再做像素比较；否则像素 diff 的失败无法定位是布局还是绘制问题。

该契约在 Phase 4 与 1620 参数化一起转为阻断；在共享引擎落地前，可用两套独立快照记录差异。

---

## 5. 服务级测试

### 5.1 单飞与并发

| 用例 | 步骤 | 断言 |
| --- | --- | --- |
| 同 ID 16 并发冷卡 | 删除磁盘缓存，同时 GET | 全部 200；上游 1 次；磁盘 rename 1 次；ETag/字节完全一致 |
| 同 ID 并发 + HEAD | GET/HEAD 混合 | 不触发额外渲染；HEAD 无 body |
| 不同 ID 6 并发 | R1101/R1119 冷卡 | 同时在渲染数 ≤2（实现队列后）；峰值 RSS ≤600MB（1080）；无超时 |
| 冷热混合 | 3 热 + 3 冷 | 热卡 p95 <300ms；冷卡不拖垮热卡 |
| 超时重试风暴 | 上游 30s，超时 1.5s | 5s 内同 ID 只尝试 1 次；全部 404；健康 200 |
| 失败后恢复 | 上游先 500 后 200 | 冷却期后成功；失败缓存被清除（`server.js:286`） |

### 5.2 进程存活与健康

`probe.cjs` 负责：

- `uncaughtException` / `unhandledRejection` 计数，任何一次即失败。
- 每 250ms 采样 RSS/heap/external；事件循环延迟用 `monitorEventLoopDelay`。
- 记录子进程 pid、退出码、stderr 末尾 200 行。
- 用 `/api/version.startedAt` 判断进程是否被平台重启。

门槛：

- 所有场景中 `/api/health` 100% 200，p95 ≤500ms。
- `startedAt` 不变；子进程退出码为 0 且仅由测试主动停止。
- 容器基准 `OOMKilled=false`；`memory.peak` 不超过 §7 上限。
- 启动后 `cardReady=true`；故障注入时允许 false，但进程必须存活。

### 5.3 超时、取消与降级

当前 `withTimeout` 只返回失败，不停止渲染（`server.js:101-109`）。测试先记录现状，作为已知问题：

1. 上游挂起 30s + `CARD_TIMEOUT_MS=1500`。
2. 请求应在 ~1.5s 返回 404 `CARD_NOT_FOUND`。
3. 超时后 5s 内重复请求不得再触发渲染（失败冷却）。
4. 通过画布计数确认：超时后 `created/encoded` 是否继续增长。
5. 目标态（worker/child 隔离后）：超时必须 `terminate`，计数停止增长，主进程 RSS 回落。

降级矩阵：

| 故障 | 期望 |
| --- | --- |
| 主字体注册失败 | `cardReady=false`，卡片 404，页面仍用头像；进程存活 |
| 可选字体失败 | 卡片仍生成，对应文字可 tofu，但不崩溃 |
| `@napi-rs/canvas` 导入失败 | `renderServerCard` 返回 null；健康 `cardReady=false`；404 |
| 图片代理超时/404 | 卡片仍生成，媒体区域纯色但文字完整 |
| 1620 worker 超时/超内存 | 返回 404 或 1080 降级图，带 `X-Card-Degraded`；主进程峰值不超限 |

### 5.4 缓存与磁盘

- `CARD_VERSION` 不匹配：重新渲染，不返回旧图（`server.js:268-275`）。
- 磁盘 JSON 损坏：忽略并重渲染，不抛 500。
- 目录只读：内存缓存仍可服务；不崩溃（`server.js:220`）。
- 磁盘写 6.7MB 卡：事件循环 p99 ≤250ms（当前同步写可能失败，作为已知问题记录）。
- 缓存总量：写入超过 64MB 后按 LRU 淘汰，`cardBytes` 不为负。
- 进程重启后从磁盘恢复（沿用 `test/xpost.test.js:355`）。

---

## 6. 运行方式与 CI

### 6.1 拟新增 npm scripts

```json
{
  "test:render": "node --test test/render",
  "test:visual": "node test/visual/export.visual.mjs",
  "test:render:all": "npm run test:render && npm run test:visual",
  "bench:render": "node test/bench/render.bench.mjs",
  "bench:compare": "node test/bench/compare.mjs",
  "soak:render": "node test/bench/soak.mjs --duration=1800"
}
```

### 6.2 本地

```bash
npm test                     # 现有单元/集成，保持快速
npm run test:render          # 服务端渲染契约、缓存、并发、故障
npm run test:visual          # 需要 Chrome/Edge；无浏览器时默认跳过
CHROME_PATH="/path/to/chrome" npm run test:visual
npm run bench:render -- --profile=local
npm run bench:compare -- --baseline=test/bench/baselines/local.json
```

Windows 示例：

```powershell
$env:CHROME_PATH="C:\Program Files\Google\Chrome\Application\chrome.exe"
npm run test:visual
```

### 6.3 CI 分层

| Lane | 触发 | 内容 | 是否阻断 |
| --- | --- | --- | --- |
| `render-node` | 每 PR | `npm test` + `test:render`（无浏览器） | 是 |
| `render-visual` | 改动 `public/tweet.js`、`public/style.css`、`lib/server-card.js`、`lib/page.js`、`lib/telegraph.js` | Playwright 桌面/移动/分页/QR/上传 | 是 |
| `render-bench` | main / nightly | Docker 1g/0.5cpu，基线比较 | main 阻断，PR 预警 |
| `render-soak` | weekly | 30 分钟 soak | 报警 |

`render-visual` 使用固定镜像（如 `mcr.microsoft.com/playwright:v1.65.0-jammy`）并设置 `REQUIRE_BROWSER=1`。分支保护要求：改动渲染相关文件时，`render-visual` 不能是 skipped。

### 6.4 无 Chrome 的降级

`test:visual` 查找顺序沿用 `test/export.e2e.mjs:11-19`（`CHROME_PATH`、Chrome、Edge、Linux Chromium）。找不到时：

- 默认：输出 `SKIP_VISUAL`，写 `test-results/visual-skipped.json`，退出 0（本地友好）。
- `REQUIRE_BROWSER=1`：退出 1，提示安装浏览器或改用 Playwright 镜像。
- CI 的 `render-node` 仍执行：
  - 服务端 PNG/JPEG 输出与像素基线；
  - 服务端 QR 解码；
  - 封面裁剪与 ETag；
  - OG/Telegram 预览 URL 生命周期；
  - Telegraph 上传 mock；
  - 单飞、并发、健康、故障注入、基准。
- 因此“无 Chrome”只丢失浏览器 Canvas 视觉层，不会变成零覆盖；发布前由 `render-visual` 补足。

### 6.5 产物

- `test-results/bench-<profile>.json`
- `test-results/probe-<pid>.jsonl`
- `test-results/visual/<fixture>/{baseline,candidate,diff}.png`
- `test-results/contact-sheet.png`（人工快速审阅）
- `test-results/server.log`、`test-results/verdict.md`
- 保留 14 天；失败时永久附带在 PR 评论中。

---

## 7. 验收阈值

### 7.1 输出契约

| 指标 | 1080 服务端兜底 | 1620 高分辨率 |
| --- | --- | --- |
| 宽度 | 必须 1080（含最坏组合） | 必须 1620，不允许由 1080 放大 |
| 高度 | 200–20000，面积 ≤21.6MP | 200–20000，面积 ≤32.4MP |
| 格式 | PNG（长卡可改 JPEG q≥90） | PNG 或 JPEG q≥90 |
| 文件大小 | 典型 ≤7MB，硬上限 8MB | OG 用途 ≤8MB；超限必须换格式或降级 |
| 1×1 占位 | 0 次 | 0 次 |
| 封面 | 1080 宽，高 500–566，≤300KB | 同左 |
| QR | 128px，100% 可解 | 192px，100% 可解 |

### 7.2 1080 资源与性能（1GB / 0.5 CPU）

| 指标 | 目标 | 失败判定 |
| --- | --- | --- |
| 空闲 RSS（启动 + 10 次短卡后） | ≤300MB | >350MB |
| 单次最长卡峰值 | ≤450MB；delta ≤220MB | >500MB 或 delta >260MB |
| 最坏组合峰值 | ≤520MB | >600MB |
| 2 并发最长卡 | ≤600MB | >700MB |
| 4 并发（若允许） | ≤750MB | >850MB 或 OOM |
| 短卡 p95 | ≤4s | >6s |
| 长卡 p50 / p95 | ≤8s / ≤15s | p95 >20s |
| 最坏组合 p95 | ≤20s | ≥25s 或超时 |
| 冷启动首卡 p95 | ≤10s | >15s |
| 健康检查 p95 | ≤500ms | >1s |
| 事件循环 p99 | ≤250ms | >500ms |
| 崩溃/重启 | 0 | 任意一次 |

### 7.3 1620 目标

| 指标 | 目标 | 失败判定 |
| --- | --- | --- |
| 执行边界 | worker/child，主进程不分配整卡 | 主进程直接渲染 1620 |
| worker 峰值 | ≤700MB | >800MB 或 OOM |
| 主进程 delta | ≤60MB | >100MB |
| 并发 | 同时 1 个 1620 | >1 |
| p95 | ≤20s | ≥25s |
| 超时取消 | worker 被终止，计数停止 | 超时后仍编码 |
| 降级 | 内存不足时返回 1080 或 404，带 `X-Card-Degraded` | 500/崩溃/空白图 |
| 质量 | 真实 1620 布局，非放大 1080 | 文字/边距按 1080 几何 |

### 7.4 浏览器 1620

| 指标 | 目标 | 失败判定 |
| --- | --- | --- |
| 单张 canvas 面积 | 桌面 ≤64MP；移动安全上限 ≤16.7MP | 超限仍分配 |
| 单边尺寸 | ≤32767（保守） | >65535 或 `toBlob` null |
| 超长文本 | 先分页后绘制，不报“生成图片失败” | 任意 fixture 失败 |
| 分页 | 片数正确，每片 ≤4800px 高，宽 1620 | 缺片/重复/接缝错位 |
| 桌面/移动 | 同 fixture SHA-256 完全一致 | 任一不同（现有 E2E 已覆盖） |
| 预览 | `naturalWidth ≥600`，URL 为卡片地址 | 头像/空白 |
| 上传 | JPEG ≤8MB；超限不发 POST | 超限仍上传 |

### 7.5 可靠性与缓存

| 指标 | 目标 |
| --- | --- |
| 冷卡失败率 | ≤0.5%，且失败必须是 404 而非 500/502/挂起 |
| 同 ID 16 并发 | 上游 1 次、磁盘写 1 次、ETag 一致 100% |
| 不同 ID 并发 | 不超队列上限，无 OOM |
| Soak 30min | 无重启；预热后内存斜率 ≤1MB/min；最终 RSS ≤起始+120MB |
| 缓存版本失效 | 100% 重渲染 |
| 磁盘损坏/只读 | 100% 降级成功，不 500 |
| 预览 URL | `?v=` 稳定；新卡变更；清空 data 后不指向 404 |

### 7.6 视觉回归

| 指标 | 通过 | 失败 |
| --- | ---: | ---: |
| 像素变化比例（delta>12） | ≤0.20% | >0.50% |
| MAE | ≤1.5/255 | >2.5/255 |
| SSIM | ≥0.995 | <0.990 |
| 尺寸 | 完全一致 | 任一不同 |
| 文字裁切/越界 | 0 | 任意一处 |
| 媒体纯色占位 | 0 | 任意一处 |
| QR | 100% 解码 | 任意失败 |

### 7.7 已知问题与 xfail 策略

当前代码存在已知退化，测试体系不能因此长期红或静默跳过。每个问题必须有 ID、当前值、目标值、翻转阶段：

| ID | 现状（本机基线） | 目标 | 翻转阶段 |
| --- | --- | --- | --- |
| KI-1 | R1119 输出 743×20000 | 1080×20000，或显式截断并保留 1080 | Phase 4 |
| KI-2 | 浏览器 ~1200 次重复 `toBlob` 失败 | 先分页后绘制，不失败 | Phase 4 |
| KI-3 | `CARD_TIMEOUT_MS` 到期后原生渲染继续 | 超时可终止，计数停止 | Phase 4 |
| KI-4 | 400 次重复 PNG 10.5MB；`publishCard` JPEG 8.59MB > 8MB，拒绝上传 | 压缩/分页后 ≤8MB 或明确不发布 | Phase 2 |
| KI-5 | 同步 base64 写盘造成事件循环抖动 | 异步写或写队列，p99 ≤250ms | Phase 4 |

规则：

- `xfail` 用例仍执行并记录实际值；值变差（超出基线 10%）立即失败。
- `xfail` 不得出现在 `render-node` 的必过列表之外；报告中单列“已知问题”区。
- 到达翻转阶段仍未修复，CI 失败；不允许续期，除非产品明确降级为限制并更新阈值。

### 7.8 回归判定规则

- **硬失败**：任一绝对阈值（内存、超时、OOM、重启、宽度、失败率、QR）不满足，直接红。
- **相对失败**：同 profile 下 p95 或峰值内存超过 §3.6 的 ratio，红；不同 profile 只跑绝对阈值。
- **视觉失败**：渲染相关文件变更且像素 diff 超阈值，红；非渲染变更只警告。
- **xfail 恶化**：已知问题实际值比记录基线差 10% 以上，红；修复后自动转为普通断言。
- **波动处理**：只有基础设施错误（浏览器启动失败、端口占用、下载超时）允许重跑一次；断言失败不重试。
- **证据要求**：任何“通过”必须同时有 JSON 结果与至少一份产物（图/日志/探针）；缺产物视为未执行。

---

## 8. 迁移阶段

### Phase 0：基线与观测（1–2 天）

- 新增 fixture、probe、bench 骨架；不接 CI 门。
- 记录当前已知问题：
  - R1119 宽度 743（H8）；
  - 1200 次重复浏览器失败（H7）；
  - 超时不取消（H3）；
  - 400 次重复 JPEG 8.59MB 超过 8MB，`publishCard` 不发布（`public/tweet.js:1253`）。
- 产出：`baselines/local.json`、首份 `verdict.md`、已知问题清单（带负责人/到期）。
- 验收：同一命令连续跑 3 次，关键指标 CV <10%。

### Phase 1：服务端契约与 HTTP 门（2–3 天）

- `test:render` 覆盖 R1100–R1126 的输出、缓存、单飞、并发、超时、故障注入。
- `test:mock-telegraph` 接入 Telegraph 流程。
- 预览 URL 生命周期与“清空 data”用例。
- 验收：全部通过；`npm test` 仍 ≤3 分钟；`test:render` ≤5 分钟；无 Chrome 也能跑。

### Phase 2：视觉门（2–3 天）

- 服务端像素基线、QR 解码、封面、分页接缝。
- 浏览器桌面/移动/DPR3、长文、嵌套引用。
- 固定 TZ、禁用动画、媒体本地化、字体指纹。
- 验收：同 runner 连续 3 次像素判定稳定；视觉门只在渲染相关 PR 阻断。

当前代码尚不满足的目标（如 R1119 的 743px、超长浏览器导出、超时不取消）以 `xfail` 记录：CI 必须显示“预期失败但未变差”，不得静默跳过；目标门在 Phase 4 渲染改造后转为阻断。

### Phase 3：基准与 soak 门（2 天）

- Docker 1g/0.5cpu profile；基线比较；OOM/重启检测。
- 先 advisory 两周，收集方差后转阻断。
- 验收：S1–S13 全部有数据；绝对阈值与相对阈值同时生效；夜间报告可读。

### Phase 4：1620 契约（依赖渲染架构改造）

- 服务端 1620 走 worker/child；`CARD_SCALE`/宽度参数化；1080 保持默认。
- 在 1620 下重跑 R1119、R1102、R1118。
- 验收：
  - 1080 所有旧门保持通过；
  - 1620 worker 峰值 ≤700MB、主进程 delta ≤60MB、p95 ≤20s；
  - 超时可终止；降级返回 1080/404 且不崩溃；
  - 1080 与 1620 的文字行数、图片顺序、引用层级一致（布局契约）。

### Phase 5：固化

- 渲染相关 PR 必须有 `render-visual` 证据；每周 soak；每月审阅基线漂移。
- 更新 `docs/testing.md`，把“已知问题”逐项关闭或转为明确产品限制。
- 验收：连续 4 周无渲染 OOM/重启；无预览图 404 回归；视觉误报率 <5%。

---

## 9. 风险与未决

1. **1620 输出格式**：32MP PNG 实测 13–14MB，超过 8MB 上传/预览习惯上限。需要在“PNG 清晰度”和“JPEG q90 体积”之间做产品决策；测试按 ≤8MB 门先暴露问题。
2. **跨平台字体**：浏览器使用系统字体栈（`public/tweet.js:544`），Windows/macOS/Linux 像素必然不同。短期按平台分桶；长期建议为导出页提供固定 WebFont，才能做跨平台严格基线。
3. **移动端 canvas 上限**：16.7MP 是保守假设，不同 iOS/Android 版本不同。测试用 canvas 守卫模拟，不声称覆盖所有真机；需要真机抽检补充。
4. **Telegraph 上传域名硬编码**：`lib/telegraph.js:84` 固定 `https://telegra.ph`，mock 只能控制 `src`。若要在测试中完全离线，需要新增 `TELEGRAPH_FILE_BASE`（业务改动，另行评审）。
5. **同步磁盘写**：`server.js:237-247` 的 base64 同步写可能造成事件循环抖动；测试先记录，是否改异步由渲染架构负责人决定。
6. **已知问题策略**：Phase 0 的已知问题必须有 ID、当前值、目标值、到期时间；到期未修复则 CI 失败，避免“永久豁免”。
7. **测量环境**：本文数据来自 17GB Windows / Node 24 的本机，不是 1GB 生产容器。绝对阈值以 Docker/Native 生产 profile 为准；本机数据只用于方向与回归基线。

---

## 10. 附：本机复现命令（不部署、不写生产）

```bash
# 服务端渲染微基准（只读本地 fixture，媒体指向不可达端口）
node --expose-gc test/bench/render.bench.mjs --mode=direct --profile=local

# 真实服务端 + 本地 mock（无外网）
node test/bench/render.bench.mjs --mode=http --profile=local

# 1GB / 0.5 CPU 验收（需要 Docker）
docker run --rm --init --memory=1g --memory-swap=1g --cpus=0.5 \
  -v "$PWD":/app -w /app -e PROFILE=cloady-1g-0.5cpu \
  node:20-bookworm-slim \
  bash -lc "npm ci --omit=dev && node test/bench/render.bench.mjs --mode=http"

# 浏览器视觉（本机 Chrome/Edge；CI 用 REQUIRE_BROWSER=1）
CHROME_PATH="/path/to/chrome" npm run test:visual

# soak（30 分钟，默认不进入 PR 门）
npm run soak:render -- --duration=1800
```

所有基准只启动本地 `server.js` 与 mock，不调用 Cloady API、不部署、不写生产数据。`test-results/` 已在 `.gitignore` 中，可作为报告目录。
