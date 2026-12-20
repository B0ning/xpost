# 共享布局引擎（Shared Layout Engine）设计方案

> **历史设计稿（Node 时期）**：文中浏览器 Node Canvas 与旧服务端渲染/缓存方案仅为当时提案，当前生产为 Go `internal/card`、`internal/textutil` 与浏览器导出实现。当前文档见 [文档索引](../README.md)、[architecture.md](../architecture.md)。

> 状态：提案（未实施）。范围：`public/tweet.js` 的 Canvas 导出、`lib/server-card.js` 的服务端兜底卡。
> 目标：两套渲染共用同一份「布局数据模型 + 排版算法 + 绘制后端」，消除重复逻辑、文本溢出、
> CJK/Emoji/复杂文字断行错误，以及 1620 长卡在 1GB 容器中的崩溃。
> 证据基线：2026-11-22 仓库代码 + 本机基准（Windows 10 x64 / Node 24.13 / Chrome 157.0.8103.79 headless / @napi-rs/canvas 1.1.1）。
> 生产环境：Cloady 1GB / 0.5 vCPU / Node 20 / 无头浏览器未安装。

**文档边界**：本文件负责**渲染后端无关的布局模型、文本排版、分页、尺寸体系与缓存键**。
同一目录下的 `server-render-engine.md` 负责服务端渲染的进程/编码运维细节，`render-test-harness.md` 负责测试与基准基建，
`preview-media-pipeline.md` 负责预览图链路。三者的交叉契约以本文 §5.2/§5.6/§5.8 为准：
**逻辑宽 540、ratio ∈ {3,2,1}、单张面积 ≤ 32 Mpx、渲染并发 1（串行排队）**。

---

## 1. 结论摘要

1. **两套渲染已经是「同一布局的 2× 副本」，但绘制代码已经漂移。** 服务端几乎所有常量都恰好是浏览器逻辑常量的 2 倍（`PAD 36 = 18×2`、正文 `34px = 17×2`、头像 `112 = 56×2`、行高 `48 = 24×2`、QR `128 = 64×2`，见 §2.2）。因此统一到 **540 逻辑宽 + ratio 缩放** 不是重写，而是把既成事实显式化。
2. **崩溃的主因不是 `wrapLines`，而是「像素面积 × 编码」与「没有并发闸门」。** 实测 1080×14,788 一张卡：绘制仅 **8 ms**，PNG 编码 **1,179 ms**（裸画布峰值 145 MB；整条 `renderServerCard` 峰值 **245.6 MB**）；1620×22,182（即 1.5× 长卡）PNG 2,784 ms / 226 MB，同尺寸 JPEG q94 907 ms / 327 MB。两个不同 id 的请求并发即可到 326.9 MB，再叠加图片解码（8 张 1200×1200 ≈ 44 MB）、字体（Noto Sans SC 17.7 MB）和三类缓存，1 GB 容器被击穿是可复现的。
3. **文本引擎有三处确定性错误**：按码点贪心断行会**拆开字素簇**（家庭 emoji、旗帜、肤色、组合音标）、**把单词从中间截断**（`brown f|ox`）、**用逐字符宽度求和代替整行度量**（阿拉伯文高估 39%，卡纳达文高估 72%，家庭 emoji 高估 4.4×）。后者同时让 `drawJustifiedLines` 逐字 `fillText`，直接破坏阿拉伯文/印度系文字的连写整形。
4. **两套渲染的能力已经不一致**：服务端兜底卡没有父帖链、认证徽章、投票、文章卡、社区笔记、书签数；引用块语义也不同（浏览器用**译文替换**引用正文，服务端**原文 + 译文并列**）；服务端不解码 HTML 实体，头像也不做 `_400x400` 归一化。同一帖子在「浏览器导出」和「服务端兜底」下是两张不同的图。
5. **浏览器端没有任何画布/上传上限防护**：Chromium 单边上限 65,535 px（实测 65,535 成功、65,536 时 `toBlob` 静默返回 `null`），面积上限 268,435,456 px（实测 4,500×59,700 失败）。当前导出 `height × 3`，即逻辑高 > 21,845 px 必然失败；另外文本密集型卡片 JPEG q0.94 与 PNG 体积只差 ~4%，22,000 px 高时 **10.7 MB > 8 MB**，`publishCard` 会静默放弃上传（`public/tweet.js:1253`）。
6. **推荐架构**：抽出无后端依赖的纯布局核心（逻辑坐标 540，输出可 JSON 序列化的 `LayoutDoc`），浏览器与服务端各自实现一个 ~200 行的绘制适配器；服务端渲染放进**独立子进程 + 并发 1 + 面积预算 32 Mpx + 强制 JPEG（大图）+ 可杀超时**；编码、缓存键、降级阶梯全部集中到核心。分 6 个阶段落地，任一阶段可回滚到旧渲染器。

---

## 2. 现状审计

### 2.1 渲染入口与生命周期

| 路径 | 入口 | 逻辑宽 / 输出 | 编码 | 触发 | 缓存 |
| --- | --- | --- | --- | --- | --- |
| 浏览器导出 | `renderImage` → `renderImageUncached` (`public/tweet.js:498-987`) | 540 → `540×3 = 1620` (`:519`,`:669-670`) | `toBlob(mime, quality)`，默认 PNG 0.94 (`:973-975`) | 用户点导出 / 预览 | `WeakMap<tweet, Promise>`，仅默认参数 (`:496-515`) |
| 浏览器自动发布 | `publishCard` (`:1249-1265`) | 同上，JPEG 0.94 | `toBlob('image/jpeg', 0.94)` | 每次 `boot()` 与译文补全后各一次 (`:1284`,`:1292`) | 不复用（参数不同 → 绕过缓存） |
| 服务端兜底 | `renderServerCard` (`lib/server-card.js:180-563`) | 1080 固定 (`:208`)，高度超 20,000 时整体缩小 (`:302-306`) | **始终 PNG** (`:562`) | `/api/card/:id` 未命中时 `ensureCard` → `renderCardImage` (`server.js:122-155`) | `cardCache` 64 MB + disk JSON，5 min (`server.js:194-199`) |
| 封面 | `cardCover` (`server.js:159-185`) | 1080×566 | PNG | `/api/card/:id?cover=1` | `coverCache` 100 条，无字节预算 (`:179`) |

其余页面（`lib/page.js`、`lib/article-page.js`）是 DOM 渲染，不是 Canvas；本方案只要求它们复用**文本归一化**（实体解码、引用树、媒体 URL），不纳入绘制模型。

### 2.2 布局常量对照（证明「2× 副本」假设）

| 常量 | 浏览器（逻辑 540） | 服务端（1080） | 比值 | 备注 |
| --- | --- | --- | --- | --- |
| 外边距 | `padding = 18` (`:520`) | `PAD = 36` (`:209`) | 2.0 | |
| 正文 | `17px / 24` (`:544`,`:760`) | `34px / 48` (`:226`,`:341-344`) | 2.0 | |
| 头部姓名 | `600 21px` (`:683`) | `bold 42px` (`:331`) | 2.0 | |
| 头像 | `56` (`:579`) | `112` (`:313`) | 2.0 | |
| QR | `64` (`:580`) | `128` (`:336`) | 2.0 | |
| 引用正文 | `15px / 20` (`:593`,`:818-821`) | `30px / 40` (`:232`,`:447`) | 2.0 | |
| 引用头部起点 | `62` (`:622`) | `124` (`:271`) | 2.0 | |
| 媒体圆角 | `16` (`:775`) | `16` (`:373`) | **1.0** | 漂移 |
| 媒体间距 | `12` (`:638`) | `16` (`:296`,`:408`) | 1.3 | 漂移 |
| 头部高度 | `contentTop = 18+56+34 = 108` (`:581-582`) | `headerH = 232` (`:293`) | 2.15 | 漂移 (+16) |
| 单图高度上限 | `1400` 逻辑 (`:639`) | `700` 设备 = 350 逻辑 (`:262`) | **0.25** | 明显漂移，服务端裁切更狠 |

结论：服务端本质是浏览器布局的 2× 重写；差异集中在**新增能力未回填**与**少数常量手抄错误**。这使「单一逻辑布局」迁移的视觉风险很低。

### 2.3 能力对照（同一帖子两张图的根源）

| 能力 | 浏览器 | 服务端 | 证据 |
| --- | --- | --- | --- |
| 父帖链 | 最多 3 行正文 + 2 行译文/帖，含媒体 (`:524-577`,`:697-755`) | **完全不画**（`tweet.parent` 未引用） | `lib/server-card.js` 全文 |
| 认证徽章 | 画 (`:687-692`) | **不画** | — |
| 书签数 | 画 (`:953`) | **不画**（只 heart/retweet/reply/views） | `:544` |
| 投票 | 画 (`:883-904`) | **不画** | — |
| 文章卡 | 画 (`:905-916`) | **不画** | — |
| 社区笔记 | 画 (`:917-926`) | **不画** | — |
| 引用正文语义 | `quote.translation || quote.text`（**替换**）(`:590`) | 原文 + 译文**并列** (`:219-233`) | — |
| HTML 实体 | `decodeEntities` (`:6-10`,`:548`) | **不解码** (`:214`) | — |
| 头像清晰度 | 直接用原始 avatar（通常是 `_normal` 48 px）(`:538`) | `avatarUrl()` 归一化 `_400x400` (`:79-99`) | 浏览器导出头像发糊 |
| 多图排布 | 单列，竖图缩宽 (`:637-655`) | 单列，竖图**letterbox** 在 700 px 盒内 (`:368-381`) | 版式不同 |
| 长文上限 | 无（可到画布上限） | `maxLines = 300`，**静默丢弃** (`:101`,`:227`) | 15,120 字实测被截为 300 行 |
| 两端对齐 | `drawJustifiedLines` (`:256-279`) | 无 | — |
| 二维码模块 | 画布内绘制 (`:930-946`) | 画布内绘制 (`:162-178`) | 两套实现 |
| 统计图标 | 5 个（含 bookmark）(`:417-424`) | 4 个 (`:140-145`) | — |

### 2.4 已量化的缺陷

#### 2.4.1 内存与 CPU（实测）

**服务端渲染一整张长卡**（15,120 个 CJK 字符，无媒体，`renderServerCard`）：

| 指标 | 数值 |
| --- | --- |
| 输出 | 1080×14,788 PNG，6,729,510 B（6.4 MB） |
| 耗时 | 2,337 ms |
| RSS | 76.8 → **245.6 MB**（峰值），回落到 168.8 MB |

这里的 245.6 MB 是**整条 `renderServerCard`** 的峰值（含首帧字体注册、度量画布、文本中间对象、编码临时缓冲）；同尺寸"裸画布 + PNG 编码"的峰值是 145 MB（§2.4.1 编码拆分）。两者之差正是单进程渲染无法回收的固定/瞬时成本，也是必须进程隔离的原因之一。

注意 14,788 = `232 + 300×48 + 12 + 24 + 120`，即**正好命中 300 行上限**：这张卡已经丢掉了后 40% 的正文。同一文本在浏览器（17px）约 520 行、逻辑高 ≈12,600，会完整输出。**同一帖子，两张图内容不同。**

**并发**（两个不同 id 同时请求）：

| 指标 | 数值 |
| --- | --- |
| 耗时 | 4,066 ms（单张 2,337 ms） |
| RSS 峰值 | **326.9 MB** |
| 输出 | 6,727,184 B × 2 |

`ensureCard` 的 single-flight 只按 id 生效（`server.js:144`），不同 id 完全并行。

**绘制 / 编码拆分**（1080×14,788，307 行文本，独立进程）：

| 阶段 | 1080×14,788 | 说明 |
| --- | --- | --- |
| 绘制 | **8 ms** | 307 行 `fillText`，可忽略 |
| PNG 编码 | **1,179 ms** | 占整个管线 99% |
| JPEG q94 编码 | 477 ms | 快 2.5×，但峰值内存高 1.6× |

**面积放大**（独立进程，PNG 除注明外；RSS 峰值含 72 MB Node 基线）：

| 画布 | 面积 | surface 常驻 | PNG 耗时 | RSS 峰值（增量） | 输出 |
| --- | --- | --- | --- | --- | --- |
| 1080×6,000 | 6.5 Mpx | 25 MB | 530 ms | 105 MB（+33） | 2.6 MB |
| 1620×6,000 | 9.7 Mpx | 37 MB | 632 ms | 117 MB（+45） | 2.7 MB |
| 1080×14,788（长卡 fixture） | 16.0 Mpx | 61 MB | 1,179 ms | 145 MB（+73） | 6.4 MB |
| 1620×22,182（1.5× 长卡） | 35.9 Mpx | 137 MB | 2,784 ms | 226 MB（+154） | 10.0 MB |
| 1620×22,182，JPEG q94 | 35.9 Mpx | 137 MB | **907 ms** | **327 MB（+255）** | 8.6 MB |
| 1620×37,500（浏览器长卡 ×3） | 60.8 Mpx | 232 MB | 4,480 ms | 329 MB（+257） | 16.9 MB |
| 1080×40,000（服务端上限附近） | 43.2 Mpx | 165 MB | 3,767 ms | 261 MB（+190） | 17.4 MB |

> 解释：`createCanvas` 的像素缓冲是 `W×H×4` 字节，编码器还会再申请行缓冲/压缩缓冲，因此 PNG 峰值 ≈ surface + 10–20%，JPEG 峰值 ≈ **1.8–2.0 × surface**（Skia 的 JPEG 编码会再持有一份全尺寸缓冲）。1.5× 方案让面积变成 2.25×、编码耗时 2.25×，在 0.5 vCPU 上再乘 2–3 倍——25 s 的 `CARD_TIMEOUT_MS` 会被编码本身吃光，且超时**不会停止工作**（§2.4.5）。

#### 2.4.2 文本断行与度量（确定性错误）

用仓库字体在 @napi-rs/canvas 上复现当前 `wrapLines`（`lib/server-card.js:101-127`，与 `public/tweet.js:234-254` 同算法）：

```text
# latin-wrap  ["The quick brown f","ox jumps over the l","azy dog, and stays ","committed to the f","inish line."]
# url-wrap    ["见 https://x.com/s","omeone/status/12","345678901234567","89 的完整内容"]
# grapheme    ["家","庭","👨‍","👩‍","👧‍","👦","结","束 🇨","🇳 ","旗","帜 ","👍","🏽 ","肤","色 ","é́ ","组","合"]
```

- **单词被从中间劈开**（无 word-break 逻辑），URL 也会被任意切开。
- **字素簇被拆散**：`for (const ch of paragraph)` / `Array.from` 按**码点**迭代，家庭 emoji 被拆成单个人 + 悬挂 ZWJ；🇨🇳 被拆成两个区域指示符；`é́` 的基字母与组合符分到两行。
- **逐字宽度求和 ≠ 整行宽度**：

| 文本 | 整行 `measureText` | 逐字求和 | 高估 |
| --- | --- | --- | --- |
| 阿拉伯文 `مرحبا بالعالم، هذه جملة عربية للاختبار` | 491.9 px | 684.5 px | **+39%** |
| 卡纳达文 `ನಮಸ್ಕಾರ ವಿಶ್ವ, ಇದು ಪರೀಕ್ಷೆಯ ವಾಕ್ಯ` | 493.2 px | 848.0 px | **+72%** |
| `👨‍👩‍👧‍👦` | 42.6 px | 186.7 px（4×46.68 + 3×0） | **+338%** |

  这解释了为什么服务端明明注册了 Arabic/Kannada（`lib/server-card.js:189-198`）却仍会过早换行；更糟的是 `drawJustifiedLines` 在两端对齐分支里**逐字符 `fillText`**（`:267-272`），阿拉伯文/印度系文字会退化成孤立字形，连写完全丢失。

- **度量重复**：`wrapLines` 已经逐字测过一遍，绘制阶段 `drawJustifiedLines` 再逐字测一遍（15,120 字 ≈ +119 ms）。桌面 3 µs/字符，80,000 字符 272 ms；0.5 vCPU 上同比放大。
- **复杂度现状**：`wrapLines` 现在对每个字符测量一次，已是 O(n)（早期逐行 `measureText(line)` 的 O(n²) 已被移除），但常数高，且绘制阶段又做了一遍「整行 + 逐字」测量 + 逐字 `fillText`，等于每字符 3 次调用。二次项会随「逐字 `fillText` + 每行 `measureText`」在长行上重新出现，因此不能只靠「已改增量宽度」结案。
- **字体 fallback 不受控**：浏览器用 `-apple-system, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif`（`public/tweet.js:544`），iOS/Windows/Android 三套字形与度量不同；服务端只注册 Noto/Arabic/Kannada/Korean/Emoji（`lib/server-card.js:186-206`），且中文主字体是 Noto Sans SC。两端对同一文本的断行结果必然不同。现有 e2e 的「桌面/移动 hash 一致」（`test/export.e2e.mjs:251`）只覆盖同一台机器上的两种视口，不是跨系统一致性。

#### 2.4.3 画布尺寸与分页

浏览器实测（Chrome 157 headless，1620 宽）：

| 尺寸 | 面积 | 结果 | 耗时 | blob |
| --- | --- | --- | --- | --- |
| 1620×16,000 | 25.9 Mpx | 成功 | 722 ms | 8.1 MB |
| 1620×37,500 | 60.8 Mpx | 成功 | 1,131 ms | 19.1 MB |
| 1620×60,000 | 97.2 Mpx | 成功 | 1,547 ms | 30.5 MB |
| 1620×65,535 | 106.2 Mpx | 成功 | 2,293 ms | 33.4 MB |
| **1620×65,536** | 106.2 Mpx | **`toBlob` 返回 `null`** | **1 ms** | — |
| **4,500×59,700** | 268.7 Mpx | **`toBlob` 返回 `null`** | **1 ms** | — |

- Chromium 上限：单边 65,535 px、面积 268,435,456 px。当前导出 `height×3`，**逻辑高 > 21,845 px 必然静默失败**（`public/tweet.js:974` 抛「生成图片失败」，用户只看到失败弹窗）。
- WebKit 上限（源码 `Source/WebCore/html/CanvasBase.cpp:119-131`）：iOS 8,192²=67.1 Mpx、桌面 16,384²=268.4 Mpx。iOS 上 60.8 Mpx 已接近上限，加上手机内存，长图导出/发布很容易被系统杀掉。
- 分页是把**已画好的整张长画布**再切片（`:976-986`）：内存翻倍，且切片边界不识别行/块，会把文字和媒体拦腰切断。

#### 2.4.4 编码与上传

同一画布不同编码（@napi-rs/canvas；注意其 quality 是 **0–100**，而 `toBlob` 是 0–1）：

| 内容 | PNG | JPEG q94 | JPEG q88 | WebP q90 | WebP 无损 |
| --- | --- | --- | --- | --- | --- |
| 文本卡 1080×4,000 | 1,724 KB / 323 ms | 1,518 KB / 116 ms | 1,218 KB / 92 ms | 768 KB / 768 ms | **31 KB** / 246 ms（mae 0） |
| 图片卡 1080×2,000 | 1,273 KB / 654 ms | 420 KB / 87 ms | 279 KB / 92 ms | 199 KB / 425 ms | 1,099 KB / 382 ms |

编码的 **CPU/体积** 与**峰值内存**不是同一方向：1080×14,788 上 PNG 峰值 145 MB、JPEG 190 MB；1620×22,182 上 PNG 226 MB、JPEG 327 MB（Skia 的 JPEG 编码会额外持有一份全尺寸缓冲）。换 JPEG 是 CPU/带宽优化，**不是**内存优化；内存只能靠面积预算与进程隔离解决。

- 服务端**只出 PNG**（`lib/server-card.js:562`），在这类内容上既慢又大；封面 `cardCover` 还会把整张 PNG 解码回 RGBA（1080×14,788 = 61 MB）再裁 566 高（`server.js:164-171`）。
- 浏览器 `publishCard` 用 JPEG q0.94，但文本密集卡片 JPEG 只比 PNG 小 ~4%（Chrome 实测 16,000 高：7.8 MB vs 8.1 MB），22,000 高即 **10.7 MB**，超过 `POST /api/card` 的 8 MB 上限与 `publishCard` 自身的 8 MB 闸门（`public/tweet.js:1253`）。结果是**长帖永远不会发布 OG 卡**，而日志里没有任何告警。
- 磁盘缓存把二进制 base64 进 JSON（`server.js:237-247`）：6.7 MB PNG → 9 MB JSON，且 `cardDiskLoad` 是**同步** `readFileSync + JSON.parse`（`:226-235`），在事件循环上处理数 MB 文本。

#### 2.4.5 超时、取消与降级

```js
// server.js:101-109
return Promise.race([promise, timeoutReject]).finally(() => clearTimeout(timer));
```

- `withTimeout` 只让**外层 Promise** 失败，底层 `renderServerCard` 继续跑完并继续持有画布与图片；`ensureCard` 在 5 s 失败缓存后会再次接受请求（`CARD_FAILURE_TTL`），于是慢请求可以持续叠加内存。**这是「超时后进程重启」的直接机制。**
- 图片下载 `fetchBinary` 有 15 s 超时但没有 `AbortController`（`:37-62`），卡片超时后下载仍在继续。
- 降级只有一个动作：`renderServerCard` 失败返回 `null` → 404 → 页面回退头像。没有「低分辨率」「截断」「仅封面」等中间档，也没有任何 warning 上报。

#### 2.4.6 缓存与版本

- `CARD_VERSION = 5`（`server.js:195`）是**手写常量**，与渲染器版本无关；改了布局却忘记 +1，就会在 5 分钟 TTL 内继续返回旧图。
- 浏览器 `renderCache` 只缓存「默认 PNG + 默认参数」的 Blob（`public/tweet.js:504`），`publishCard` 的 JPEG 与预览的 PNG 各渲染一次；译文到达后再整卡重渲染并重新发布（`:1284`,`:1292`）——一次页面加载可以触发 **2 次全尺寸光栅化**。
- `coverCache` 100 条、无字节预算（`server.js:179`）；`cardCache` 64 MB、`proxyCache` 64 MB，加上字体与图片解码，RSS 基线实测 77–199 MB 不等。

### 2.5 根因假设（按可解释性排序）

| # | 假设 | 证据 | 证伪/验证方式 |
| --- | --- | --- | --- |
| H1 | PNG 编码是 CPU 与内存峰值的主项，1.5× 让面积 2.25× | 1080×14,788：编码 1,179 ms / 峰值 145 MB；1620×22,182：2,784 ms / 226 MB | 换 JPEG q94：477 / 907 ms；已在本机验证（峰值内存反而升高，见 §2.4.4） |
| H2 | 服务端没有并发闸门，不同 id 并行渲染 | `ensureCard` 仅按 id single-flight；两并发峰值 327 MB | 加队列后并发 1 复测峰值 |
| H3 | 超时不取消，慢/失败请求持续占用内存 | `withTimeout` = `Promise.race`，图片无 abort | 超时后观察 RSS 是否继续上升 |
| H4 | 每字符 `measureText` + 逐字 `fillText` 导致慢与断行错误 | 80k 字符 272 ms；阿拉伯文宽度 +39%；字素被拆 | 换字素/整行度量后对比行数与耗时 |
| H5 | 两套布局已漂移，无法互相兜底 | §2.3 能力对照 | 同一 fixture 分别渲染，块级 diff |
| H6 | 图片全量解码且不释放 | `load()` 一次解码 4+4 张 + 2 头像（`lib/server-card.js:241-258`）；1200×1200×4 = 5.5 MB/张 | 记录解码后 RSS 增量（实测 8 张 ≈ 44 MB） |
| H7 | 封面二次解码整张卡 | `cardCover` 先 `loadImage(card.buffer)` 再裁 | 从 LayoutDoc 直接画封面，比较 RSS |
| H8 | 长文静默截断造成内容缺失 | 300 行上限正好命中 14,788 高度 | 比较浏览器/服务端行数 |

### 2.6 基准复现

所有基准脚本都是临时文件（`%TEMP%/xpost-bench/*.mjs`），未进入仓库。核心复现方式：

```js
// Node：服务端卡片内存/耗时
const { renderServerCard } = await import('file:///D:/Project/WebBox/lib/server-card.js');
const rss = () => process.memoryUsage().rss / 1048576;
let peak = rss(); const t = setInterval(() => { peak = Math.max(peak, rss()); }, 15);
const png = await renderServerCard(tweet, 'https://card.invalid');   // 无媒体 → 无网络
console.log({ ms, peak, bytes: png.length, h: png.readUInt32BE(20) });

// Node：编码拆分（独立进程；1080×14,788，307 行）
const c = createCanvas(1080, 14788); /* fill + fillText ×307 */
await c.encode('png');       // 1,179 ms，峰值 145 MB
await c.encode('jpeg', 94);  //   477 ms，峰值 190 MB（quality 是 0–100）

// Chrome：画布上限
c.width = 1620; c.height = 65536;
await new Promise((r) => c.toBlob(r, 'image/png'));   // → null，1 ms
```

---

## 3. 目标与非目标

### 3.1 量化目标

| 维度 | 目标 | 现状 |
| --- | --- | --- |
| 逻辑布局 | 单一 540 逻辑宽；服务端 1080 = ratio 2，浏览器 1620 = ratio 3 | 两套独立常量 |
| **1080 卡** | 任意内容单张 ≤ 32 Mpx（1080×29,629，逻辑高 14,814）；15,120 字 fixture（≈12,400 逻辑高 / 26.9 Mpx）不截断 | 300 行截断、43 Mpx 上限 |
| **1620 卡** | 逻辑高 ≤ 6,584 时 ratio 3（1620×19,753 ≤ 32 Mpx）；超过自动降 ratio 2 | 无预算，>21,845 逻辑高直接失败 |
| 排版一致性 | 同一 fixture 在两种后端产生**相同行数与相同换行点**；总高度差 ≤ 1% | 行数/断点均不同 |
| 耗时（桌面，1080 长卡） | 布局 ≤ 200 ms，绘制 ≤ 150 ms，编码 ≤ 700 ms，合计 ≤ 900 ms | 2,337 ms |
| 峰值内存（1080 长卡，单进程） | ≤ 320 MB；并发 2 个（串行）≤ 380 MB | 245 MB / 327 MB |
| 崩溃 | 1 GB 容器内**不出现 OOM 重启**；渲染失败一律有降级产物 | 1620 长卡可触发 |
| 长文 | 不静默丢内容；超预算时显式分页或显式截断标记 | 静默截断 |

> 32 Mpx 的依据：surface 128 MB + JPEG 编码临时缓冲 ~100 MB（实测 35.9 Mpx 峰值增量 255 MB）+ 图片解码 ≤ 45 MB + Node 基线 ~72 MB ≈ 345 MB/次；配合**并发 1**，1 GB 容器有 ~2.9× 余量。预算做成环境变量，观察线上 RSS 后再调。
> 与 `server-render-engine.md` 的 30 Mi px 同档但不完全相等：32 Mpx 下 1080 单张可到逻辑高 14,814，30 Mpx 下为 13,888；差距只影响接近边界的超长帖（15,120 字 fixture ≈12,400 逻辑高，两者都能单图容纳）。两者都远低于 Chromium 的 268 Mpx。若运维最终选 30 Mpx，本文决策表两条边界改为：ratio 3 → 6,172；ratio 2 → 13,888。

### 3.2 非目标

- 不改抓取、翻译、Telegram 流程；不部署。
- 不引入无头浏览器（`方案 C` 只做对比）。
- 不追求与服务端系统字体逐像素一致（只保证行数/断点/高度一致）。
- 不把 DOM 文章页改造成 Canvas（只共享文本归一化）。

---

## 4. 方案对比

### 方案 A：共享布局核心 + 双绘制后端（推荐）

```
tweet JSON ──▶ normalizeForLayout ──▶ layoutTweet() ──▶ LayoutDoc (JSON)
                                          │
              ┌───────────────────────────┴───────────────────────────┐
              ▼                                                       ▼
   browser canvas adapter                                  server canvas adapter
   (CanvasRenderingContext2D)                              (@napi-rs/canvas, 子进程)
              │                                                       │
              ▼                                                       ▼
        Blob / pages                                            JPEG / PNG Buffer
```

- 布局核心：纯 ESM，不 import 任何 Node 内置模块与 DOM API，只依赖注入的 `measure()`、`theme()`、QR 编码器。
- 绘制适配器只做「遍历 LayoutDoc → 调 Canvas API」，两边各 ~200 行。
- 取舍：**内存** 由面积预算控制（省 4× 编码开销）；**CPU** JPEG 化后降 4×；**质量** 文本引擎重写后 CJK/Emoji 正确、复杂文字不再拆簇；**复杂度** 中（新增 3 个模块 + 1 个子进程）。
- 风险：两套 `measureText` 结果存在字体差异 → 通过「行数/断点一致」而不是「像素一致」验收。

### 方案 B：服务端唯一渲染，浏览器只展示服务端图

- 浏览器点「导出」→ 请求 `/api/card/:id?ratio=3`，拿到服务端渲染的图。
- 优点：真正零重复；缓存/分页/编码只有一套。
- 缺点：导出从「本地 1 s」变成「网络 + 服务端队列」；离线/弱网不可用；服务端要承担所有导出的 CPU（0.5 vCPU，1 GB）；预览交互（格式/分页勾选）要么多次请求要么失效。
- 结论：**不作为主方案**；但可作为 A 的「服务端权威卡」补充：OG/Telegraph 只用服务端产物，浏览器渲染只用于本地导出。这恰好消除 `publishCard` 的第二次全尺寸渲染（§2.4.6）。

### 方案 C：无头浏览器统一渲染

- Playwright 加载真实页面截图。优点：与网页 100% 一致。
- 缺点：生产容器**未安装浏览器**；1 GB 内存下 Chromium 常驻 200–400 MB，0.5 CPU 冷启动 3–8 s；`--replace` 部署还要带浏览器二进制。**直接否决。**

### 方案 D：只共享文本排版（最小改动）

- 抽出 `graphemes/breakLines/justify` 给两边调用，绘制代码保持现状。
- 优点：改动小（~300 行），立刻修好断行/Emoji/复杂文字。
- 缺点：布局漂移（§2.3）与内存问题（§2.4.1）完全保留；服务端仍然是 2× 手抄常量。
- 结论：作为**第 1 阶段**的落地形态，不是终态。

### 方案 E：分块/流式渲染

- 按 1,024–2,048 逻辑高的横条渲染，逐条编码，避免单张巨画布。
- 优点：峰值内存与总面积脱钩；天然支持分页。
- 缺点：单张 PNG 无法在无依赖情况下拼接（Skia 不支持流式 PNG 写入）；条带之间必须自己处理圆角/背景/渐变连续；实现复杂度高。
- 结论：只作为 A 的 `mode:'pages'` 内部实现（逐页独立画布），不做单图拼接。

### 取舍矩阵

| 方案 | 峰值内存 | CPU | 画质 | 一致性 | 实现复杂度 | 部署风险 |
| --- | --- | --- | --- | --- | --- | --- |
| A 共享布局 | 低（预算控制） | 低（JPEG + 单词度量） | 高 | 高 | 中 | 低（可开关） |
| B 服务端唯一 | 低 | 高（所有导出都上服务端） | 高 | 最高 | 中 | 中（队列/延迟） |
| C 无头浏览器 | 很高 | 很高 | 最高 | 最高 | 高 | 高（镜像/内存） |
| D 仅共享文本 | 不变 | 略降 | 中 | 低 | 低 | 最低 |
| E 分块/流式 | 最低 | 中 | 高 | 高 | 很高 | 中 |

---

## 5. 推荐架构（方案 A）

### 5.1 模块边界与进程模型

```
public/layout/                  ← 浏览器与服务端共享（纯 ESM，无环境依赖）
  index.js                       layoutTweet / layoutKey / LAYOUT_VERSION
  text.js                        grapheme 分段、断行、两端对齐、度量缓存
  blocks.js                      header/text/media/quote/poll/article/note/footer 构建
  paginate.js                    高度预算、分页、降级决策
  paint.js                       drawDoc(ctx, doc, { images, ratio }) —— 两端共用
  theme.js                       颜色/字号/间距 token（唯一来源）
  qr.js                          由注入的 encoder 生成模块矩阵（doc 内嵌 bits）
lib/layout-server.js             Node 适配：字体注册、measure、图片加载、编码、worker 入口
public/tweet.js                  浏览器适配：Image 加载、measure、toBlob、预览/分页 UI
lib/server-card.js               保留导出名 renderServerCard()，内部改为「布局 → 子进程绘制 → 编码」
server.js                        路由：/api/card 增加 ratio/full 参数；子进程池；静态路由 /layout/*（no-cache，同 /tweet.js）
```

进程模型：

```
server.js (HTTP, 事件循环)
   └── render-pool (child_process.fork, size = 1)
         · --max-old-space-size=192, UV_THREADPOOL_SIZE=2
         · 常驻（字体只解析一次）
         · 看门狗：每 200 ms 读 /proc/<pid>/statm，RSS > 420 MB 立即 SIGKILL 并重启
         · 生产建议 systemd/pm2 MemoryMax=512M，OOM 只杀渲染进程
```

- **为什么优先 fork 而不是 `worker_threads`**：`resourceLimits` 只管 JS 堆，管不住 Skia 的原生像素缓冲；worker 里原生 OOM 仍会带走整个进程。fork + cgroup/watchdog 才能兑现「渲染崩溃不重启服务」。
- **可接受的等价实现**：`worker_threads` + **单槽队列 1** + `worker.terminate()` 也能把并发与像素峰值压到同一水平（`server-render-engine.md` 采用该路线），代价是失去对原生 OOM 的进程级隔离。两种实现共用本文的 `LayoutDoc`/`layoutKey`/预算决策，不改变 §5.2–§5.9 的任何契约；选定后只需替换 `lib/layout-server.js` 的调度层。
- **IPC 契约**：入参 `{ id, ratio, mode, pageHeight, tweet(归一化), base }`（几十 KB）；出参 `{ buffer, type, width, height, key, meta }`（1–8 MB）。用 `structuredClone` 友好的纯 JSON，二进制走 `Buffer`（`fork` 的 JSON 序列化会把 Buffer 变成对象，需显式 `Buffer.from(msg.buffer.data)` 或改用 `MessagePort`/长度前缀协议——实现时二选一，推荐 `child.send(..., [arrayBuffer])` 转移）。
- **并发**：进程内队列 `maxConcurrent = 1`，队列上限 8；满了直接走「缓存 → 低 ratio 预渲染 → 503 + Retry-After」，绝不让请求无限堆积。

### 5.2 坐标与尺寸体系

- **唯一逻辑坐标系**：卡宽 `LOGICAL_WIDTH = 540`，所有字号/间距/圆角/行高都用逻辑 px 表达（即今天的浏览器常量）。
- **ratio**：输出后端只做 `ctx.scale(ratio, ratio)`；`canvas.width = 540 × ratio`。
  - `ratio 2` → 1080（OG / Telegraph / 服务端默认）
  - `ratio 3` → 1620（浏览器导出默认，仅短卡）
  - `ratio 1` → 540（极端降级/封面缩略）
- **像素预算**：
  ```js
  const MAX_AREA_PX = 32_000_000;         // 单张上限（约 1080×29,629 / 1620×19,753）
  const MAX_DEVICE_DIM = 30_000;          // 远低于 Chrome 65535 / WebKit 面积限制
  const pageLogicalH = 3_000;             // 分页时每页逻辑高
  ```
  决策顺序：`requestedRatio → 若 area 超预算则降 ratio（3→2→1）→ 浏览器：mode='pages' 按页画；服务端：显式截断并标注（接口只返回一张图）`。
- **浏览器端额外硬闸**：`deviceH > 30_000` 或 `area > 32 Mpx` 直接分页，永不产生 65,536 px 画布。
- **服务端**：`H` 的旧 20,000 逻辑缩放逻辑（`lib/server-card.js:302-306`）删除，由预算决策替代；降级是「换 ratio」，不是「缩小已排版画布」（后者会把字号一起缩小、变糊）。

### 5.3 数据模型（`LayoutDoc`）

```js
/**
 * @typedef {Object} LayoutDoc
 * @property {number} v                 // LAYOUT_VERSION
 * @property {string} key               // layoutKey（§5.8）；字节缓存另见 renderKey
 * @property {Frame} frame              // { w:540, h, pad:18, pageHeight }（不含 ratio）
 * @property {Theme} theme              // 颜色 + font token（见 theme.js）
 * @property {Block[]} blocks           // 按 y 升序、绝对逻辑坐标
 * @property {AssetRef[]} assets        // 需要后端加载的图片
 * @property {Page[]} pages             // 始终按 pageHeight 计算；单图输出时忽略
 * @property {Warning[]} warnings       // 'truncated:text' / 'media-missing:2' / 'ratio-downgraded'
 */

/** @typedef {{ x:number, y:number, w:number, h:number }} Rect */

/** @typedef {Object} TextLine
 *  @property {string} text
 *  @property {number} x @property {number} y @property {number} w
 *  @property {'start'|'space'|'cjk'} justify
 *  @property {{text:string,x:number,w:number}[]} [runs]   // justify!=='start' 时给出
 *  @property {Rect} [clip]                                // 分页裁剪
 */

/** @typedef {Object} Block
 *  @property {'header'|'text'|'divider'|'media'|'quote'|'poll'|'article'|'note'|'footer'} kind
 *  @property {Rect} rect
 *  @property {TextLine[]} [lines]
 *  @property {string} [role]            // 'body'|'translation'|'quote'|'quoteTranslation'|'meta'
 *  @property {MediaItem[]} [items]
 *  @property {Block[]} [children]       // quote 内部
 *  @property {boolean} [continuation]   // 分页续块（不重复引用头）
 */
```

示例（正文块 + 媒体块）：

```json
{
  "kind": "text", "role": "body",
  "rect": { "x": 18, "y": 108, "w": 504, "h": 240 },
  "lines": [
    { "text": "今天聊一个很多人关心的问题：", "x": 18, "y": 108, "w": 486.3, "justify": "cjk",
      "runs": [{ "text": "今天聊一个很多人关心的问题：", "x": 18, "w": 486.3 }] },
    { "text": "为什么长图导出总是失败。", "x": 18, "y": 132, "w": 323.0, "justify": "start" }
  ]
}
```

```json
{
  "kind": "media", "rect": { "x": 18, "y": 360, "w": 504, "h": 378 },
  "items": [{
    "asset": "m0", "box": { "x": 18, "y": 360, "w": 504, "h": 378 },
    "fit": "cover", "radius": 16,
    "badge": { "play": true, "duration": "1:20" }
  }]
}
```

设计要点：

- **绝对坐标**：适配器不需要知道任何布局规则，只按 `rect` 画；分页只需 `translate(0, -page.y0)`。
- **可序列化**：整个 doc 是纯 JSON，可直接做缓存、快照测试、后端一致性 diff。
- **不内嵌像素**：`assets` 只放 `{id, url, kind:'avatar'|'photo'|'thumb', targetW, targetH}`；解码由后端负责，布局用 `media.width/height` 预先算好比例（未知时回退 16:9，`0.5625`）。
- **QR 内嵌 bits**：`qr: { size: 64, modules: 29, bits: "…" }`，避免两端各写一套绘制/编码；布局阶段用注入的 encoder 生成，保证一致。

### 5.4 公共接口

```js
// public/layout/index.js
export const LAYOUT_VERSION = 1;
export const THEME_ID = 'xpost-dark-1';

/**
 * 布局与 ratio 无关：同一 LayoutDoc 可在 1080 / 1620 下绘制。
 * @param {object} tweet  归一化后的帖子（含 parent/quote 链）
 * @param {object} opts
 * @param {number} [opts.width=540]
 * @param {number} [opts.pageHeight=3000]
 * @param {Measure} opts.measure      // 后端注入
 * @param {(data:string)=>QrMatrix} opts.qr
 */
export function layoutTweet(tweet, opts) → LayoutDoc

/** 布局缓存键：内容 + 字体 + 主题 + width + pageHeight（不含 ratio/mode） */
export function layoutKey(tweet, opts) → string

/** 字节缓存键：布局键 + ratio + 编码参数（同一布局可有 1080/1620 两份产物） */
export function renderKey(docKey, ratio, { mime, quality, mode }) → string

/** 两端共用绘制；images: Map<assetId, ImageLike> */
export function drawDoc(ctx, doc, { images, ratio }) → void

/** 预算决策（导出便于单测）；area = width×ratio × h×ratio */
export function pickRatio(logicalHeight, requestedRatio, { width = 540, maxAreaPx = 32_000_000 } = {}) → { ratio, area, reason }
export function paginate(doc, pageHeight) → Page[]
```

`Measure` 接口（唯一需要后端实现的部分）：

```js
/**
 * @typedef {Object} Measure
 * @property {(text:string, styleKey:string)=>number} width      // 整串宽度
 * @property {(styleKey:string)=>Font} font                     // 用于 ctx.font / 行高
 * @property {(text:string, styleKey:string)=>void} [prepare]    // 可选：font 预热
 */
```

实现建议：

- 浏览器：`measure.width = (t, k) => { ctx.font = fontOf(k); return ctx.measureText(t).width; }`，用离屏 1×1 canvas（不随卡片尺寸分配）。
- 服务端：同一个 canvas 上下文；字体用 `GlobalFonts.registerFromPath` 注册一次；**必须先注册再创建 measure ctx**。
- 两端共享一个「文本 → 行」算法（§5.5），因此只要字体度量接近，断点就一致。

服务端适配：

```js
// lib/server-card.js（保留导出名，内部替换）
export async function renderServerCard(tweet, base, { requestedRatio = 2 } = {}) {
  let doc = layoutTweet(tweet, { width: 540, measure: serverMeasure, qr });   // 与 ratio 无关
  const { ratio } = pickRatio(doc.frame.h, requestedRatio, { width: 540, maxAreaPx: MAX_AREA_PX });
  doc = fitToBudget(doc, ratio, MAX_AREA_PX);                // 超限则截断 + warnings，绝不返回空图
  const assets = await loadAssets(doc.assets, base);          // 限并发 4 + AbortController
  const canvas = createCanvas(doc.frame.w * ratio, doc.frame.h * ratio);
  drawDoc(canvas.getContext('2d'), doc, { images: assets, ratio });
  return encodeCard(canvas, doc);                             // §5.7
}
```

浏览器适配（`renderImage` 签名保持）：

```js
export async function renderImage(tweet, options = {}) {
  const doc = layoutTweet(tweet, { width: 540, measure: browserMeasure, qr });  // 只布局一次
  const { ratio } = pickRatio(doc.frame.h, options.ratio ?? 3, { width: 540, maxAreaPx: MAX_AREA_PX });
  const mode = options.paginate || doc.pages.length > 1 ? 'pages' : 'single';
  const images = await loadDocAssets(doc.assets);             // 并发 4，超时 4 s/12 s
  const canvas = paint(doc, images, ratio);                   // drawDoc 包装
  return mode === 'pages' ? canvasToBlobs(doc, canvas, ratio) : toBlob(canvas, options);
}
```

### 5.5 排版算法

**1) 字素分段（一次）**

```js
const seg = new Intl.Segmenter(undefined, { granularity: 'grapheme' });
const graphemes = [...seg.segment(paragraph)].map((s) => s.segment);
```

Node 20 与所有现代浏览器均内置完整 ICU，可正确处理 ZWJ、区域指示符、肤色、组合符、变体选择符。

**2) 断行机会（break opportunities）**

以 `Intl.Segmenter({ granularity: 'word' })` 产出「词/空格/标点」单元，再叠加规则：

- 拉丁词内**禁止断行**；词宽 > 行宽时才允许按 `/ - . ? &` 退化断行（URL 场景），仍优先整词。
- CJK/假名/谚文：允许在任意字素边界断行（但遵守禁则：`，。！？、）」』】》` 不出现在行首，`（「『【《` 不出现在行尾）。
- 数字、`@handle`、`#tag`、URL 视为不可分单元。
- 段落内的 `\n` 强制断行；空行保留（与现有行为一致）。
- **禁止**在字素簇内部断行（天然满足，因为分段单位是字素）。

**3) 填充 + 整行校正（避免逐字求和误差）**

```js
// 贪心 + 一次整行校验，最多回退 2 次
let end = start; let width = 0;
while (end < units.length) {
  const next = width + widthOf(units[end]);
  if (next > maxW && end > start) break;
  width = next; end++;
}
let text = units.slice(start, end).join('');
let measured = measure.width(text, styleKey);
for (let guard = 0; measured > maxW && end - start > 1 && guard < 3; guard++) {
  end--; text = units.slice(start, end).join('');
  measured = measure.width(text, styleKey);
}
```

- 简单脚本（拉丁、CJK）的 `widthOf` 来自 **token 宽度缓存**（`Map<styleKey, Map<token, number>>`），CJK 的 token 是单字素，去重后只有几百项，命中率 >99%。
- 复杂脚本（阿拉伯、印度系、带连字的拉丁）**不信任逐单元求和**：`widthOf` 只作「宽度上界」快速定位候选行，随后用 `measure.width(整行)` 校正（最多回退 3 个单元），每行 1–3 次调用，成本 O(lines) 而非 O(chars)。
- 15,120 字的 fixture：当前 15,120 次 `measureText`（45 ms）+ 15,120 次复测（119 ms）→ 新算法约 **500–900 次**调用（<20 ms）。

**4) 两端对齐（只在允许的位置拉伸）**

- 段落末行 / 硬换行前一行：左对齐。
- 拉丁行：只在空格 run 上分配 `slack / spaceCount`，且单空格增量 ≤ 0.6 px（沿用现有阈值），超阈值则左对齐。
- CJK 行：只在字素间分配，单间隙 ≤ 0.6 px；用 `runs` 描述每个定位段，**逐字素 `fillText` 仅限 CJK/拉丁**。
- 阿拉伯/印度系/含组合符行：**跳过两端对齐**，整行一次 `fillText`，避免破坏 shaping。
- `runs` 让绘制端无脑执行，不再做度量。

**5) 行高与基线**

- 逻辑行高 `lineHeight = round(size × 1.41)`，与现有 24/17、48/34 一致（保持视觉不变）。
- 基线策略：`textBaseline = 'alphabetic'`，`baselineOffset = round(lineHeight × 0.76)`；两端统一，避免浏览器/服务端 `top` 基线差异。

### 5.6 分页与高度预算

- **块级流式布局**：header → (parent 链) → body → translation → media → extras（quote/poll/article/note）→ footer。
- **原子单元**：
  - 文本块只能**按行**切分；
  - 媒体块不可切分，超过页高时按 `contain` 等比缩放到页高（不裁切内容）；
  - 引用块优先整块移动；超过页高时在**引用内部行边界**切分，续块标 `continuation:true`（不重复头像/名字，左侧竖线续画）；
  - footer 只在最后一页；header 只在第一页。
- **分页约束**：每页逻辑高 3,000（可配）；避免孤行（块切换后至少保留 2 行）。
- **输出形态**：
  - 浏览器：`mode:'pages'` → N 个 Blob（文件名 `-1.png`…），并**默认按 `pickRatio` 决策**；用户勾选「分页」时强制 pages。
  - 服务端：`/api/card/:id` 保持单图契约（OG 需要一张），若超预算：ratio 2 → ratio 1 → **显式截断**并在图内画「内容过长，已截断」尾注（不再静默），同时 `warnings` 上报。

### 5.7 编码策略

| 场景 | 编码 | 依据 |
| --- | --- | --- |
| 面积 > 8 Mpx | **JPEG q94**（在渲染子进程内编码） | CPU 快 2.5×；体积：图片卡 3×、文本卡仅 ~4%；峰值内存 ≈1.9× surface，由子进程隔离 |
| 面积 ≤ 8 Mpx 且要求无损/截图 | PNG | 小图 PNG 体积可控，兼容性最好 |
| 浏览器本地下载 | PNG/JPEG 由用户选择，JPEG 默认 q92 | 与 UI 现有下拉一致 |
| 卡片缓存/磁盘 | 存最终字节（JPEG 或 PNG） | 去掉 base64 JSON |
| Telegraph 上传 | JPEG（若源是 JPEG 则原样） | Telegraph `/upload` 接受 jpg/png；典型卡 ~1.5 MB，长卡 q88 ~7.5 MB |
| 无损 WebP（可选） | 仅内部/封面缩略 | 文本卡 31 KB vs PNG 1,724 KB，但 Telegraph/OG 兼容性不确定，先不对外 |

- `@napi-rs/canvas` 的 `encode('jpeg', 94)` 是 **0–100**；浏览器 `toBlob(..., 0.94)` 是 **0–1**。实现时在 `theme.js` 里集中一个 `qualityFor(backend, q)` 转换，禁止散落。
- **发布体积闸门**：按面积预估 `bytes ≈ 0.35 B/px`；预期 > 6 MB 时直接用 q88（体积 −20%），编码后仍 > 8 MB（`POST /api/card` 与 `publishCard` 的硬上限，`server.js:832`、`public/tweet.js:1253`）则**只发布 header 封面**（1080×566）+ 原帖链接，完整长图仅用于本地下载。实测 15,120 字 fixture 在 1080 下约 26.8 Mpx、q94 ≈9.4 MB，正好越过 8 MB 墙——这正是当前长帖「悄悄没有 OG 卡」的原因。
- 封面不再解码整张卡：用 `layoutTweet` 的 header 区域（逻辑 `0..316`）单独 `drawDoc` 到 1080×566，成本 O(header)。
- 大图在 worker 内编码；主进程只接收最终 Buffer。

### 5.8 缓存键与版本

```js
const CONTENT = [
  'id', 'url', 'text', 'translation', 'lang', 'createdAt',
  'author', 'media', 'quote', 'parent', 'poll', 'article', 'communityNote',
  'likes', 'retweets', 'replies', 'views', 'bookmarks',
];

/** 布局键：与 ratio/mode 无关 → 1080 与 1620 共用同一份布局缓存 */
export function layoutKey(tweet, opts) {
  const content = normalizeForLayout(tweet, CONTENT);       // 递归裁剪 quote/parent 至 depth 3
  return hash16([
    LAYOUT_VERSION, FONT_VERSION, THEME_ID,
    opts.width, opts.pageHeight,
    JSON.stringify(content),
  ].join('|'));
}

/** 字节键：同一布局可有多份光栅产物（1080/1620、PNG/JPEG） */
export function renderKey(docKey, ratio, { mime, quality, mode }) {
  return hash16([docKey, ratio, mime, quality ?? '', mode].join('|'));
}
```

- `LAYOUT_VERSION` 随布局算法变化 +1；`FONT_VERSION` = 字体文件 sha256 前 8 位（字体换版会改变断行）。
- 服务端缓存：`Map<renderKey, {buffer,type,w,h,at,bytes}>` + 布局 LRU `Map<layoutKey, LayoutDoc>`（≤100 条），磁盘 `data/cards/<id>.bin` + `<id>.json`（元数据含 layoutKey/renderKey）。读取时校验 key，不再用 `CARD_VERSION`。
- 浏览器缓存：`WeakMap<tweet, Map<renderKey, Promise<Blob[]>>>`；`layoutTweet` 结果按 `layoutKey` 记忆，`renderKey` 区分 PNG/JPEG 与「单图/分页」，杜绝「JPEG 请求复用 PNG 缓存」这类事故。
- ETag 仍基于最终字节（现有实现可保留）。
- `BUILD` 哈希列表（`server.js:74`）必须加入 `public/layout/*.js` 与 `lib/layout-server.js`；`/layout/*` 走 `serveStatic(..., false)`（no-cache），**不要**放进 `/assets/` 的 1 天强缓存，否则升级后浏览器会继续运行旧引擎。

### 5.9 超时、取消与降级

| 环节 | 超时 | 取消方式 |
| --- | --- | --- |
| 图片下载（单张） | 6 s | `AbortController`，卡片取消时统一 abort |
| 布局（纯计算） | 2 s（看门狗） | 输入行数/面积上限，超限提前返回 `warnings` |
| 绘制 + 编码（子进程） | 10 s | `SIGKILL` 子进程 + 重启；请求立即返回降级产物 |
| 总预算 | 12 s（替代 25 s） | 队列等待时间计入 |

**降级阶梯**（每级都写 `warnings` 与日志，绝不静默）：

```
L0  ratio=3 完整单图（仅当 area ≤ 32 Mpx）
L1  ratio=2 完整单图（1080，长卡默认）
L2  ratio=1 完整单图（仅封面/极端内存）
L3  mode=pages（浏览器；服务端不产出多图）
L4  显式截断 + 尾注「内容过长，已截断」（服务端单图契约的最后手段）
L5  仅封面图（OG 场景）
L6  503 + Retry-After（渲染进程不可用 / 队列已满）
```

- 任何一级都禁止返回 1×1 头像占位或空图。
- 失败缓存只对「确定性失败」（输入非法）生效；超时/被杀走短 TTL（5 s）并记录，避免请求风暴。

### 5.10 监控指标

每次渲染输出一行结构化日志（不记录 token、不记录正文）：

```json
{"evt":"card.render","id":"a1b2c3d4","ratio":2,"mode":"single","docH":1400,
 "areaMpx":3.0,"layoutMs":18,"assetsMs":96,"drawMs":4,"encodeMs":70,
 "bytes":242000,"fallback":"none","cache":"miss","rssPeakMB":118,"warnings":[]}
```

- 计数器（进程内，`/api/health` 暴露汇总）：`card_render_total{ratio,fallback}`、`card_timeout_total`、`card_queue_depth`、`card_bytes_total`。
- 告警阈值：`layoutMs > 400`、`encodeMs > 1500`、`rssPeakMB > 380`、`fallback != none`、`timeout > 0`、`warnings 含 truncated`。
- 线上回归判据：部署后 24 h 内 `card_timeout_total = 0`，P95 总耗时 ≤ 1.5 s（1080）。

### 5.11 Telegraph / OG 衔接

- 导出图仍放 Telegraph 内容末尾（`lib/telegraph.js:324`），首图仍是原帖预览图（`:296`），保持不变。
- 发布路径改用**服务端权威卡**（`ratio 2`、JPEG），浏览器不再 `publishCard` 全尺寸重渲染 → 页面加载从 2 次光栅化降到 0 次（本地导出除外）。若坚持浏览器发布，则必须发布**同一 `layoutKey`** 的产物，避免「预览与 OG 不一致」。
- `cardCover` 改为从 LayoutDoc header 直接画，不再解码整卡。
- **超长帖的发布策略**：完整图 > 8 MB 时只发布 header 封面（1080×566）+ 原帖链接，`og:image` 与 Telegram 预览使用封面；完整长图仍可通过 `/api/card/:id?full=1`（新参数）或浏览器本地导出获得。这样「长帖没有 OG 卡」不再依赖运气，且不会把 9 MB 图塞进 1 GB 容器的 POST 路径。

---

## 6. 分阶段迁移

> 每阶段独立可回滚；前 3 阶段不改变线上输出形态（除修 bug 外），第 4 阶段起才切换编码/进程。

| 阶段 | 内容 | 文件 | 验证 | 回滚 |
| --- | --- | --- | --- | --- |
| **P0** 抽取纯函数 | 新建 `public/layout/{text,theme,qr}.js`；把 `decodeEntities`、`mediaUrl/avatarUrl` 归一化、grapheme/断行/对齐做成纯导出；两边改为调用 | 新文件 + `public/tweet.js`、`lib/server-card.js` | 现有 `npm test` 全绿；新增文本单测 | 删除新文件，恢复内联 |
| **P1** LayoutDoc + 服务端后端 | `blocks.js`/`paginate.js`/`paint.js`/`index.js`；`renderServerCard` 改为「layout → draw → encode」，但保持 PNG/1080；用 `RENDER_ENGINE=legacy\|layout` 开关 | `lib/server-card.js`、新文件 | 12 个 fixture 的旧/新图做像素 diff ≤ 2/255；尺寸差异白名单 | 环境变量切回 legacy（保留旧函数体一版） |
| **P2** 浏览器后端 | `renderImage` 改用 `layoutTweet + paint`；分页改「按页画」而非切片；`publishCard` 只发布服务端 key | `public/tweet.js` | e2e：桌面/移动 hash 一致、QR 可解、分页页数 = `ceil(frame.h / pageHeight)` | 保留 `renderImageLegacy` 一版 |
| **P3** 进程隔离 + 预算 | 子进程池（1）、队列、看门狗、12 s 总预算、ratio 阶梯；删除 `withTimeout` 的「假取消」 | `lib/layout-server.js`、`server.js` | 并发 2 长卡 RSS ≤ 380 MB；杀进程后请求 200/降级而非 502 | 直接在主进程渲染（保留 `RENDER_INLINE=1`） |
| **P4** 编码 + 缓存 | 大图 JPEG q94、>6 MB 自动 q88；磁盘改 `.bin` + `.json`；`layoutKey`/`renderKey` 替代 `CARD_VERSION`；封面从 doc 画；`BUILD` 列表更新 | `server.js`、新文件 | 长卡 PNG 6.7 MB → JPEG q88 ≤7.5 MB；普通卡 ≤1.5 MB；封面 RSS 降 60 MB；换版本立即失效 | 保留 PNG 分支与旧缓存读取 |
| **P5** 清理 | 删除 `wrapText`/`wrapLines`/`drawJustifiedLines`/两套 draw 代码；文档与 CI 预算闸门 | 多处 | `grep` 无残留；CI 性能/内存闸门通过 | git revert |

依赖顺序：P0 → P1 → P2 可并行于 P3 的进程骨架；P4 依赖 P1 的 `LayoutDoc`；P5 最后。

关键接口冻结点（P1 结束）：`LayoutDoc` 结构、`layoutKey` 字段、`pickRatio` 规则。此后只允许加字段（向后兼容），不改语义。

---

## 7. 验收基准

### 7.1 尺寸/ratio 决策表（必须逐行通过）

| 场景 | 逻辑高 | 请求 ratio | 实际 ratio | 设备尺寸 | 像素 | 输出 |
| --- | --- | --- | --- | --- | --- | --- |
| 短帖 | 1,400 | 3 | 3 | 1620×4,200 | 6.8 Mpx | 单图 |
| 中等长帖 | 6,000 | 3 | 3 | 1620×18,000 | 29.2 Mpx | 单图 |
| 长帖（ratio 3 边界） | 6,584 | 3 | 3 | 1620×19,753 | 32.0 Mpx | 单图 |
| 长帖 | 6,585 | 3 | **2** | 1080×13,170 | 14.2 Mpx | 单图 + `ratio-downgraded` |
| 15,120 字 fixture | ≈12,400 | 3 | **2** | 1080×24,800 | 26.8 Mpx | 单图（q88 发布） |
| 长帖（1080 预算边界） | 14,814 | 3 | **2** | 1080×29,629 | 32.0 Mpx | 单图 |
| 超长 | 20,000 | 3 | 2 | — | 43.2 Mpx > 预算 | **分页**（浏览器）/ 截断（服务端） |
| OG/Telegraph | 任意 | 2 | 2 | 1080×≤29,629 | ≤32 Mpx | 单图 / 超长仅封面 |

### 7.2 硬性指标

| 指标 | 目标 | 测量方式 |
| --- | --- | --- |
| 1080 长卡（15,120 字）总耗时 | ≤ 900 ms（桌面） | worker 内 `performance.now()` 分段 |
| 同卡峰值 RSS | ≤ 320 MB（JPEG q94；PNG 更低但 CPU 高 2.5×） | 子进程 `memoryUsage().rss` 采样 |
| 同卡并发 2 | ≤ 380 MB 且串行完成 | 队列测试 |
| 1620 长卡（ratio 3） | 子进程峰值 ≤ 400 MB；**不产生** >32 Mpx 画布；`ratio-downgraded` 日志 | 决策表 |
| 文本行数 | 浏览器 = 服务端（同一 fixture） | doc 级 diff |
| 总高度 | 两后端差 ≤ 1% | doc 级 diff |
| 卡片体积 | 1080 长卡 q94 ≈9.4 MB → 自动 q88（≈7.5 MB）或只发布封面；任何卡 ≤ 8 MB（POST 上限） | 编码后断言 |
| 发布成功率 | 长帖 fixture `published=1`（q88 或封面） | e2e |
| 超时 | 超时后 5 s 内 RSS 回落，无残留子进程 | watchdog 测试 |
| 画布上限 | 设备高 ≤ 30,000；面积 ≤ 32 Mpx | 断言 |
| 内容完整 | 不出现无标注截断；`warnings` 为空或已上报 | fixture 断言 |

### 7.3 视觉目标

- 1080 与 1620 的**逻辑布局完全相同**（同一 `LayoutDoc`，仅 ratio 不同）→ 「换尺寸就换版式」的问题从机制上消失。
- 文本不再出现：行首标点、单词中裂、emoji 拆半、阿拉伯文孤立字形。
- 头像清晰：统一 `_400x400`（服务端逻辑上移到共享归一化），导出图中头像边缘不糊。
- 多图排布与 X 一致（1 图 contain、2 图并排、4 图 2×2），不再出现 4 张竖图堆成 2,800 px 或 letterbox 黑边。

---

## 8. 测试与视觉回归

### 8.1 单元测试（`node --test`）

`test/layout.test.js`：

1. **字素**：`👨‍👩‍👧‍👦`、`🇨🇳`、`👍🏽`、`é́`、`क्ष`、`🏳️‍🌈` 在任意窄宽下不被拆分。
2. **断行**：拉丁词不裂；URL 整段优先；长 URL 退化断点只在 `/ ? & - .`；CJK 禁则（行首无 `，。！？`）；空行保留。
3. **度量一致性**：给定 stub `measure`（按字符宽度表），断言断点与手算一致；阿拉伯 stub（逐字 ≠ 整行）断言不产生虚假断行。
4. **两端对齐**：`runs` 的总宽 ≈ 行宽；CJK 间隙 ≤ 0.6 px；段落末行不加间隙；复杂脚本 `justify='start'`。
5. **预算决策**：`pickRatio` 表驱动（§7.1 每一行）。
6. **分页**：页高 3,000，断言无孤行、媒体不被切、footer 只在末页、`continuation` 语义。
7. **缓存键**：改 `text`/`translation`/`media.height`/`likes`（页脚宽度）→ `layoutKey` 必须变；只改 `ratio`/`mime`/`quality`/`mode` → `layoutKey` 不变、`renderKey` 变；改无关字段（如 `retweetedBy`）→ 都不变。
8. **归一化**：`&amp;`/`&lt;` 解码；avatar `_normal → _400x400`；`name=large` 只作用于 photo。

### 8.2 布局黄金测试

`test/fixtures/layout/*.json`（12 个 fixture）：纯文本、CJK 长文、英文长文、URL、Emoji、阿拉伯文、卡纳达文、2 图/4 图、视频、引用+嵌套引用、投票/文章/笔记、父帖链。
渲染 `LayoutDoc` 后与 `*.layout.json` 快照比对（断点、行数、块 rect、`frame.h`、`pages`）。快照变更必须在 PR 中显式 review。

### 8.3 后端一致性测试

同一 fixture 分别用 `serverMeasure` 与 `browserMeasure`（Playwright/Chromium，字体用系统栈）布局：

- 断言：行数相等、断点（每行首字符索引）相等、`frame.h` 差 ≤ 1%。
- 不一致时输出可读 diff（第几段第几行），并标记 `font-metrics-drift`；这是字体升级时的预警，不是崩溃。

### 8.4 视觉回归

`test/visual.e2e.mjs`（复用 `test/export.e2e.mjs` 的 mock upstream + Playwright）：

1. 逐个 fixture 渲染 1080/1620，落盘 `test-results/layout/<fixture>-<ratio>.png`。
2. 与基线图比较：解码后逐像素，**平均绝对误差 ≤ 1.5/255**，且差异像素占比 ≤ 0.3%；超过即失败。
3. 文本区域额外检查：用“记录型 ctx”重放 `drawDoc`，断言所有 `fillText` 基线在对应块 `rect` 内、所有 `drawImage` 不越界（比像素 diff 更早定位溢出）。
4. QR：用 `jsqr` 解码（现有 `test/export.e2e.mjs:91-116` 已做），断言 ≥1620 宽、内容含 `/status/`。
5. 生成一张 contact sheet（人工 review 用，不入库）。

### 8.5 端到端与压力

- 现有 `npm run test:e2e` 增加：长帖（15k 字）导出 → 断言无 `toBlob=null`、页数/尺寸符合决策表、`publishCard` 成功。
- 移动端 UA + `deviceScaleFactor 3` 下导出，与桌面 **hash 一致**（现有断言保留，但改为比较 LayoutDoc key + 像素 hash）。
- 压力：`test/pressure.mjs` 用 mock upstream 起本地 server，串行/并发 1/2 各渲染 10 次长卡，采样 RSS 与耗时，写入 `test-results/layout/pressure.json`；CI 只做阈值断言，不作为阻塞（macOS/Windows 差异大），Linux 容器内阻塞。

### 8.6 CI 闸门

- 单测 + 黄金测试：阻塞。
- 静态检查：`grep -R "measureText(ch" public lib` 应为空（防回退到逐字度量）；`grep -R "toBlob" public/tweet.js` 只允许出现在适配器一处。
- 体积闸门：fixture 输出 ≤ 8 MB；1080 长卡 q88 ≤ 7.5 MB；普通卡 ≤ 1.5 MB。
- 性能闸门（Linux CI）：1080 长卡 `layout+draw+encode ≤ 1.5 s`（留 60% 余量），超过阻塞。

---

## 9. 风险与回滚

| 风险 | 影响 | 缓解 |
| --- | --- | --- |
| 字体度量差异导致两后端行数不同 | 预览与 OG 图不完全一致 | 用「行数/断点/高度 ±1%」验收；FONT_VERSION 进缓存键 |
| 子进程 IPC 传大 Buffer 开销 | 渲染变慢 | `MessagePort` + transferable，或返回临时文件路径 |
| 子进程字体重复解析 | 冷启动 +200 ms | 常驻进程，只在重启时付一次 |
| 32 Mpx 预算过保守 | 长帖被迫降 1080/分页 | 预算做成环境变量，先按 32 Mpx 上线，观察 RSS 后回调 |
| 共享模块被浏览器强缓存 | 旧引擎继续跑 | `/layout/*` 走 no-cache；BUILD 哈希列表加入新文件；升级时 `LAYOUT_VERSION` +1 |
| 服务端单图契约与分页冲突 | Telegraph 只有一张图 | 服务端只单图 + 显式截断；分页只给浏览器下载 |
| 迁移期间双份代码 | 未删旧路径导致分叉 | P1/P2 用环境变量开关，P5 强制删除并加 grep 闸门 |

回滚点：P1/P2 的 `RENDER_ENGINE=legacy`、P3 的 `RENDER_INLINE=1`、P4 的 `CARD_ENCODE=png`；任一阶段均可在不改数据的情况下切回。

---

## 10. 附录：基准原始数据

### A.1 服务端长卡（15,120 CJK 字符，无媒体）

```
text chars 15120
renderServerCard  ms=2337  rss 76.8 → 245.6 MB (after 168.8)  png=6,729,510 B  1080×14,788
```

### A.2 并发

```
concurrent-2x-long-card  ms=4066  rss 78.3 → 326.9 MB (after 185.4)  bytes=6,727,184 ×2
```

### A.3 编码拆分（独立进程；1080×14,788，307 行文本）

```
drawMs=8    pngMs=1179  pngPeakMB=145   pngKB=6405
drawMs=9    jpgMs=477   jpgPeakMB=190   jpgKB=5593   (q94)
```

### A.4 面积/编码矩阵（独立进程，PNG 除注明外）

```
1080x6000   png   530 ms  peak 104.5 MB  (+33)   2.6 MB
1080x6000   jpg   157 ms  peak 121.7 MB  (+50)   2.3 MB
1620x6000   png   632 ms  peak 116.6 MB  (+45)   2.7 MB
1080x14788  png  1179 ms  peak 144.9 MB  (+73)   6.4 MB
1080x14788  jpg   477 ms  peak 189.6 MB (+118)   5.6 MB
1620x22182  png  2784 ms  peak 225.9 MB (+154)  10.0 MB  (surface 137.1 MB)
1620x22182  jpg   907 ms  peak 326.9 MB (+255)   8.6 MB
1620x37500  png  4480 ms  peak 328.6 MB (+257)  16.9 MB  (surface 231.7 MB)
1080x40000  png  3767 ms  peak 260.8 MB (+190)  17.4 MB  (surface 164.8 MB)
```

### A.5 编码质量/体积（@napi-rs/canvas，quality 0–100）

```
文本 1080x4000: png 1724 KB / 323 ms | jpg100 2488 KB / 161 ms (mae 0.15)
                jpg94 1518 KB / 116 ms (mae 0.93, max 12)
                jpg88 1218 KB /  92 ms (mae 1.69)
                webp100 31 KB / 246 ms (mae 0) | webp95 903 KB / 658 ms
图片 1080x2000: png 1273 KB / 654 ms | jpg94 420 KB / 87 ms | jpg88 279 KB / 92 ms
                webp90 199 KB / 425 ms | webp100 1099 KB / 382 ms
```

### A.6 Chromium 画布上限（headless 157，1620 宽）

```
16000 → ok 722 ms 8.1 MB      37500 → ok 1131 ms 19.1 MB
60000 → ok 1547 ms 30.5 MB    65535 → ok 2293 ms 33.4 MB
65536 → toBlob null (1 ms)
4500x59700 (268.7 Mpx) → toBlob null (1 ms)
JPEG 0.94: 16000→7.8 MB, 22000→10.7 MB, 37500→18.3 MB (>8 MB 上传上限)
```

### A.7 文本（@napi-rs/canvas，Noto 字体）

```
latin-wrap  ["The quick brown f","ox jumps over the l","azy dog, and stays ",...]
grapheme-wrap ["家","庭","👨‍","👩‍","👧‍","👦","结","束 🇨","🇳 ",...]
arabic  full 491.9 vs sum 684.5 (+39%)      arabic-wrap 4 行（应为 2–3 行）
kannada full 493.2 vs sum 848.0 (+72%)
family  emoji full 42.6 vs sum 186.7 (4.4×)
wrap 80,000 字符 272 ms（3 µs/字符）；复测 15,120 字符 119 ms
```
