# 服务端导出卡渲染引擎重构设计

> **历史设计稿（Node 时期）**：文中 Node/Telegraph 渲染与磁盘缓存方案仅为当时设计背景，已被 Go `internal/card` + 内存缓存实现取代。当前架构与测试见 [文档索引](../README.md)、[architecture.md](../architecture.md)、[testing.md](../testing.md)。

> 状态：设计稿，未落地。范围：`lib/server-card.js`、`server.js` 卡片端点/缓存、`lib/telegraph.js` 上传、`lib/telegram.js` inline、`lib/page.js` / `lib/article-page.js` 预览。
> 约束：Cloady 1GB 内存 / 0.5 CPU / Node 20，`scripts/deploy.mjs:196-210` 明确禁止 >1GB；本文只做设计，不改业务代码、不部署、不调用生产写接口。
> 测试与视觉回归的完整体系见 `docs/design/render-test-harness.md`，本文只定义渲染引擎相关的验收项。
> 行号基于 2026-11-22 审计时的工作区快照；`server.js`、`lib/telegraph.js` 正在并行修改，若行号漂移以函数名/代码片段为准。

---

## 0. 结论摘要

1. **崩溃不是单一原因，而是四个放大器叠加**：单次渲染没有像素预算（`lib/server-card.js:301-306`）× 渲染没有全局并发闸门（`server.js:140-155` 只按 id 单飞）× 超时不可取消（`server.js:101-109`）× 封面每次都重新解码整张卡片（`server.js:157-185`）。
2. 本机实测：单个 1620 长卡峰值比基线高 **377–434MB**；**4 个不同 id 同时渲染 1620 长卡时进程峰值 940MB**。真实服务启动后基线已有 170MB（Windows/Node 24 实测；Linux/Node 20 同量级），叠加后必然触发 cgroup OOM。
3. 当前 1080 路径在最坏卡片上会**静默把宽度缩到 736px**（`scale = 20000 / H`，`:302-304`），既糊又不符合“1080 兜底卡”的契约。这是比崩溃更容易被用户看见的质量缺陷。
4. PNG 编码是 1620 的主要 CPU 成本：1620×22182 需 2.6–4.3s（本机单核），0.5 CPU 下约 5–9s；JPEG q88 只需约 1/4 时间，体积小 27%。1620 密集文本 PNG 可达 9.5–12.8MB，超过浏览器入库的 8MB 上限（`public/tweet.js:1253`、`server.js:832`）。
5. 推荐架构：**worker_threads 单槽渲染服务 + 离散宽度层级（1620/1080）+ 渲染时派生封面 + 可终止的超时取消 + 内容哈希缓存**。单槽下单次渲染峰值可控在 450–600MB，4 并发时其余请求排队而不是同时分配像素。
6. 明确目标：**1620 输出宽度恒为 1620**（当 `W×H ≤ 30M` px），超出预算时降到 **1080**，永不出现 736/1051/1104/1480 这类中间宽度。

---

## 1. 现状审计

### 1.1 调用链

```
GET /api/card/:id
  └─ ensureCard(id)                       server.js:140
       ├─ cardGet: 内存 → 磁盘(base64 JSON)  server.js:282-298
       ├─ cardPending: 仅同 id 单飞         server.js:144
       └─ withTimeout(renderCardImage, 25s) server.js:101-109,146
            └─ renderServerCard(tweet, base)        lib/server-card.js:180
                 ├─ 注册 6 套字体 (17MB TTF + 5.6MB Emoji)  :186-205
                 ├─ 1080×100 测量画布 + 逐字符 wrapLines    :225-235/:101-127
                 ├─ 8 张图经 /api/img 代理下载后 loadImage  :241-258
                 ├─ 计算 H，H>20000 则整体缩小               :301-306
                 ├─ 同步绘制整张画布                          :307-560
                 └─ canvas.encode('png')                     :562
       └─ cardSet: 内存 LRU 64MB + 同步写磁盘             server.js:267-305

Telegram inline (photo 模式)
  └─ answerPhotoCard → waitForCard(ensureCard, 25s)      lib/telegram.js:210-229

Telegraph
  ├─ createTelegraphPage → uploadCardImage(cardUrl)      lib/telegraph.js:356-366
  │    └─ fetch(自身 /api/card/:id) 25s → multipart 上传 30s  :66-88
  └─ exportSrc 永远放在正文最后                            :308

Bot 页面
  └─ 无帖子图时 ensureCard 与 1200ms race，超时用头像          server.js:578-586
```

### 1.2 代码事实（审计结论的引用依据）

| # | 位置 | 事实 | 影响 |
|---|---|---|---|
| F1 | `lib/server-card.js:208` | 逻辑宽固定 1080 | 1620 只能靠整体 `ctx.scale(1.5)` |
| F2 | `lib/server-card.js:301-306` | `scale = H>20000 ? 20000/H : 1`，`canvas = W*scale × H*scale` | 宽度随高度漂移；1.5x 后高度上限变 30000px |
| F3 | `lib/server-card.js:225` | 额外创建 1080×100 测量画布 | 每请求多一个原生 surface（小） |
| F4 | `lib/server-card.js:241-258` | 8 张图 `Promise.all` 全部 decode 后持有到函数返回 | 2048² 每张 16.8MB，最坏 ~134MB 常驻 |
| F5 | `lib/server-card.js:101-127` | 逐字符 `measureText`，无宽度缓存 | 8800 字约 55ms（热） |
| F6 | `lib/server-card.js:562` | 一次性 `encode('png')`，无格式选择 | 4M–12.8MB 输出，CPU 主导 |
| F7 | `lib/server-card.js:7-12,186-205` | 6 套字体全部注册；CJK 17MB + Emoji 5.6MB | 进程基线 +25MB，首次字形栅格化 +550ms |
| F8 | `server.js:140-155` | 单飞键是 id | 不同 id 完全并行，无全局上限 |
| F9 | `server.js:101-109,146` | `Promise.race` 超时；不通知渲染器 | 超时后渲染继续跑，形成僵尸任务 |
| F10 | `server.js:157-185` | 封面 = `loadImage(整张卡)` → 再画 1080 宽 | 每次 `?cover=1` 解码 143MB bitmap，无单飞 |
| F11 | `server.js:221-249` | 磁盘缓存 base64 JSON，同步 `writeFileSync` | 6MB 图 → 8MB 字符串，阻塞事件循环；64MB 上限只统计压缩后字节 |
| F12 | `server.js:194-204` | 缓存键只有 id，`CARD_VERSION=5`，`CARD_TTL`（工作区当前 5 分钟） | 内容变化/渲染器升级无法精确失效 |
| F13 | `server.js:806-844` | GET 限流 60/min；POST 8MB；无渲染并发限流 | 预览抓取器可放大并发 |
| F14 | `public/tweet.js:519,669-672` | 浏览器 540 逻辑 ×3 = 1620 | 与服务端 1080 兜底存在分辨率断层 |
| F15 | `public/tweet.js:1249-1265` | 浏览器上传 JPEG q0.94，>8MB 直接放弃发布 | 服务端兜底与浏览器入库格式不同 |
| F16 | `lib/telegram.js:49` | 等卡片 25s | 与网关超时同量级，排队稍慢就失败 |
| F17 | `server.js:897-902` | `uncaughtException` 仅打日志 | 原生 abort/OOM 不可捕获，进程直接重启 |
| F18 | `lib/server-card.js:227-235` | `wrapLines` 的 `maxLines=300/200` 会**静默丢弃**超出部分 | 1080px 下约 29 字/行，300 行只能画约 8700 字；2.5 万字长帖会丢 2/3 正文，且与浏览器导出不一致 |

### 1.3 测量方法

- 环境：Windows 11、Node 24.13、`@napi-rs/canvas@1.1.1`、桌面多核 CPU。**绝对墙钟时间需按 0.5 CPU 折算约 ×2**；内存字节数与 CPU 配额无关，可直接类比。
- 从真实 `lib/server-card.js` 派生两个变体，避免“改代码再测”的偏差：
  - `1080`：原样。
  - `1620x15`：只把 `const factor = scale;` 改成 `scale * 1.5`（等价于 1.5x 超采样，正是历史失败方案的形状）。
  - `1620cap`：在 1.5x 基础上再乘 `sqrt(30M/(W·H))` 的像素预算（用于对比“连续缩放”与“离散层级”）。
- 每个场景跑在独立 worker 中，父线程每 20ms 采样 `process.memoryUsage().rss`（进程级，包含 worker 原生内存），记录峰值。
- 图片全部由本地 mock 服务提供（2048×1365 与 2048×2048 JPEG、400×400 PNG 头像），不访问外网。
- 场景：
  - `short`：短文本 + 头像。
  - `long`：6000 字，换行分段。
  - `long4img`：6000 字 + 4 张 2048 图。
  - `quote4img`：主贴 + 2 图，引用 + 4 图，二级引用。
  - `worst`：14000 字 + 4 图 + 9000 字引用 + 4 图 + 二级引用（接近 `maxLines` 上限）。

### 1.4 测量结果

**T1 单次渲染：延迟与峰值内存**

`cold` = 全新 worker 第一次渲染（含 canvas/字体初始化 ~60MB）；`warm` = 同 worker 第二次渲染（字形缓存已热）。峰值是两次渲染的累计高水位，因此 warm 峰值更能代表长驻进程。

| 场景 | 1080 输出 | 1620 输出 | 冷 1080 | 热 1080 | 冷 1620 | 热 1620 | 1080 峰值Δ | 1620 峰值Δ |
|---|---|---|---|---|---|---|---|---|
| short | 1080×436 | 1620×654 | 732ms | 39ms | 673ms | 88ms | +126MB | +160MB |
| long | 1080×14788 | 1620×22182 | 2324ms | 1654ms | 3814ms | 2279ms | +242MB | +377MB |
| long4img | 1080×17596 | 1620×26394 | 2129ms | 2125ms | 5327ms | 3888ms | +243MB | +434MB |
| quote4img | 1080×10098 | 1620×15147 | 2108ms | 962ms | 3377ms | 1859ms | +184MB | +320MB |
| worst | **736×20000** | **1104×30000** | 2664ms | 1507ms | 3584ms | 3526ms | +254MB | +401MB |

补充极端高度测量（1080×53290，密排文本，验证 §3.4 的 `MAX_PX_1080`）：

| 项目 | 结果 |
|---|---|
| 输出 | 1080×53290 PNG **23.5MB**，编码 3.9s |
| JPEG q90 / q85 / q80 | 17.3MB / 15.0MB / 13.4MB（仍远超 8MB） |
| 单次峰值增量 | +282MB（单次 PNG 编码） |
| 结论 | 内存安全（预算可保留 58M px），但**输出体积不可接受**，必须有 §3.4 的体积降级策略 |

要点：

- 1620 的峰值大约是 1080 的 1.6–1.8 倍，与像素面积（2.25×）同阶；**内存几乎是纯像素驱动**。
- `worst` 两个变体都**没有得到目标宽度**：1080 变体 736px（`20000/H` 缩放），1620 变体 1104px（`H` 先被压到 20000，再乘 1.5）。用户看到的是“变小变糊的卡片”。
- `1620cap`（连续预算）产出 1480/1357/1051 等中间宽度，同样破坏宽度契约，见 §3.4 的离散层级修正。

**T2 并发（同一进程，多个 worker 同时渲染）**

| 并发 | 场景 | 墙钟 | 进程峰值 | 相对基线 |
|---|---|---|---|---|
| 1 | 1620 long4img | 2.9s | 372MB | +273MB |
| 2 | 1620 long4img | 5.0s | 584MB | +459MB |
| **4** | **1620 long4img** | **9.8s** | **940MB** | **+815MB** |
| 2 | 1620 worst | 6.1s | 546MB | +421MB |
| 4 | 1620cap long4img | 6.8s | 751MB | +625MB |

**4 并发 1620 已经用掉 940MB，尚未计入真实服务的 170MB 基线、64MB 卡片缓存、64MB 代理缓存、Telegram/Telegraph 上传缓冲。1GB 下必然 OOM。** 像素预算只能把 4 并发从 940MB 压到 751MB，**不足以救场**；必须串行化。

**T3 编码成本（密集文本，真实字体与字号）**

| 尺寸 | PNG | JPEG q94 | JPEG q88 |
|---|---|---|---|
| 1080×20000 | 2147ms / 8.42MB | 560ms / 7.23MB | 620ms / 5.82MB |
| 1620×22182 | 4338ms / 9.48MB | 1020ms / 8.65MB | 896ms / 6.92MB |
| 1620×30000 | 5607ms / 12.81MB | 1217ms / 11.68MB | 1212ms / 9.34MB |

- 0.5 CPU 下 PNG 编码 1620 长卡约 **5–9s**（上表为满行密排上界；真实版式约 5.2–8.6s），是单次渲染的最大耗时项。
- JPEG q88 比 PNG 省 27% 体积、省 ~75% CPU；在本项目“深色底 + 亮字”的版式上质量可接受（文字 51px）。
- `@napi-rs/canvas@1.1.1` 的 **WebP 编码不可用**（`Get webp data from surface failed`），不要把它写进方案。
- JPEG 质量参数是 **0–100**，传 0.94 会被当成 1；浏览器 `toBlob` 才是 0–1。这个坑会导致“质量参数无效”。

**T4 封面与解码**

以 1620×22182 PNG 为源：

| 操作 | 耗时 | 峰值 |
|---|---|---|
| `loadImage` 1 次 | 0.32–1.74s（首次含 codec 初始化） | +157MB |
| `loadImage` 4 次并发 | 1.41s | **666MB** |
| 裁切 + 渐变 | 15ms | — |
| 封面 PNG / JPEG 输出 | 74ms | 202KB / 22KB |

`cardCover` 没有单飞、没有并发上限，`?cover=1` 又是公开 GET：4 个预览抓取器同时打同一张长卡即可把进程推到 666MB。这一条与渲染并发叠加，是 502 的常见触发器。

**T5 事件循环与文本测量**

| 指标 | 结果 |
|---|---|
| 冷字形绘制阻塞主线程 | 一次连续 **595–708ms**（1620 长文本，首见 CJK 字形） |
| 热字形绘制阻塞 | 41–54ms |
| PNG 编码期间最大事件循环空档 | 114–135ms（编码在 libuv 线程池，不长时间阻塞主线程） |
| `wrapLines` 8800 字 | 冷 62ms / 热 55ms，约 6.3µs/字符 |
| V8 heap 占用 | 全程 9–11MB |
| 限制 `maxOldGenerationSizeMb=128` 渲染 1620 worst | 成功，峰值 363MB |

最后一行的含义很关键：**V8 的 `resourceLimits` 管不住 Skia 原生内存**。任何“给 worker 设个 256MB 堆上限就安全”的方案都是错的。

### 1.5 根因假设（按贡献排序）

| 编号 | 根因 | 证据 | 后果 |
|---|---|---|---|
| R1 | **单次渲染无像素预算**，`H` 上限保护不住 `W×H×4` | T1：1620×30000 = 48.6M px = 194MB surface；T3 编码再要 ~150MB 暂存 | 单请求即可 +400MB |
| R2 | **无全局并发闸门**，只按 id 单飞 | T2：4 并发 940MB；`server.js:144` | 并发线性叠加 → OOM |
| R3 | **超时不可取消** | `server.js:101-109`；`renderServerCard` 没有中断点 | 超时后继续分配，形成僵尸渲染 |
| R4 | **封面重复全图解码** | T4：每次 +157MB，4 并发 666MB；`server.js:157-185` | 预览流量单独就能打爆 |
| R5 | **8 张图同时 decode 且持有到结束** | F4；每张最多 16.8MB | +134MB，且 CPU 峰值叠加 |
| R6 | **PNG 编码是 0.5 CPU 下的主要墙钟** | T3 | 单卡 5–9s；4 并发在 0.5 CPU 上串行化后 30s+，后排请求撞 25s 预算 |
| R7 | **静默宽度漂移** | T1 `worst`：736px / 1104px | 用户可见的清晰度倒退（非崩溃） |
| R8 | **同步磁盘写 + base64** | `server.js:239-249` | 每张卡阻塞 100–300ms，内存瞬时 +33% |
| R9 | **原生内存不可观测/不可回收** | T5 `maxOldGenerationSizeMb=128` 仍 363MB | 只能靠“终止线程/进程”回收 |

### 1.6 生产崩溃时间线（推演）

```
T+0.0s  若干预热抓取（Telegram chosen / OG 抓取 / 用户分享）命中 4 个不同 id
T+0.1s  4 个 renderServerCard 并行进入主线程；各自 Promise.all 下载 8 张图
T+0.5s  4 张画布同时分配：1620×26000×4 ≈ 170MB × 4
T+1.0s  同时开始 PNG 编码，libuv 线程池被占满，CPU 配额 0.5 被打满
T+8.0s  前两个完成；后两个因为 CPU 争抢仍在编码，内存继续高位
T+12s   进程 RSS 越过 1GB，cgroup OOM killer 发 SIGKILL
T+12s   Cloady 重启容器 → 所有 in-flight 请求 502 → data/ 在 --replace 下被清空
```

即使不 OOM，`CARD_TIMEOUT_MS=25s` 触发的也只是“响应提前失败”，渲染仍在跑（R3），下一波请求继续叠加。

### 1.7 已经排除的假设

- **不是 V8 堆泄漏**：全程 heap 9–11MB，GC 正常。
- **不是字体加载慢**：字体只在首次注册，约 25MB，且启动 probe 已预热（`server.js:904-911`）。
- **不是 PNG 编码阻塞事件循环**：编码在线程池，事件循环空档 < 135ms。它的问题是 CPU 与内存，不是阻塞。
- **不是图片下载超时**：`fetchBinary` 15s、8MB 上限（`lib/server-card.js:37-62`）；即便图片全失败，内存峰值仍由画布主导。
- **单纯限高 20000 不够**：1620 变体的 `H` 上限实际变成 30000，面积反而更大。

---

## 2. 候选方案

所有方案都默认包含 §2.5 的“分层缓存/降采样”组合项——它不是可选项，而是任何一个方案能否在 1GB 下稳定运行的前提。

### 2.1 方案 A：进程内渲染调度器（最小改动）

在现有主线程内加：全局信号量（并发 1）、像素预算、离散层级、封面渲染时派生、异步写盘。

- **内存**：与现状相同（单次 +250–430MB），但并发被串行化，峰值 ≈ 基线 + 单次峰值 ≈ 600MB。
- **CPU**：不变；长卡仍占满唯一的事件循环 0.6–0.7s（冷字形），健康检查/Telegram webhook 会短暂卡顿。
- **质量**：可以立刻修复 R7（宽度契约）。
- **复杂度**：低，约 150–250 行改动，1–2 天。
- **致命短板**：原生 abort / 段错误 / 不可取消的卡死仍然会杀掉整个服务；事件循环阻塞仍在。

### 2.2 方案 B：worker_threads 渲染池（推荐）

把 `renderServerCard` 及字体注册整体搬进专用 worker；主线程只做排队、超时、缓存与 HTTP。

- **内存**：worker 与主线程共享进程地址空间，总 RSS 仍是同一预算；但池大小 = 1 时峰值可预测（实测单次 +273–434MB）。原生内存可通过 `worker.terminate()` 归还——这是 R9 唯一现实的解法。
- **CPU**：绘制/编码不再占用主线程；0.5 CPU 下总吞吐不变，但主线程延迟从 0.7s 降到 <50ms。
- **质量**：与 A 相同，且可以安全开启 1620。
- **复杂度**：中，约 400–600 行（服务、协议、worker 入口、取消、重启、监控）。
- **风险**：worker 内原生崩溃 → worker 退出，主进程存活并可降级；需验证 Linux/Node 20 下 `@napi-rs/canvas` 的 worker 支持（本机 Node 24 已验证可用）。

### 2.3 方案 C：child_process 渲染进程

独立 Node 进程，`--max-old-space-size=192`，IPC 传回 Buffer。

- **内存**：独立 RSS 便于观测（仍是同一 cgroup）；崩溃/OOM 不会带走主服务；可被 SIGKILL 强行取消。
- **CPU**：多一次进程启动（冷 ~0.8–1s，常驻预热可忽略）与 IPC 拷贝（5–12MB，<30ms）。
- **质量**：同 B。
- **复杂度**：中高，约 500–700 行；需要守护/重启/握手/版本校验；无法共享主进程的图片缓存，图片要么走 HTTP 要么复制。
- **适用**：若 B 上线后仍有原生 abort 导致 worker 退出（可观测到 `worker_restarts` 飙升），再升级到 C；不建议一步到位。

### 2.4 方案 D：分片 / 流式渲染（补充手段）

按 2048px 逻辑高度分片，每片独立画布（1620×2048×4 ≈ 13MB），逐片绘制并编码，最后拼成单张 PNG。

- **内存**：峰值从 194MB surface 降到 ~40MB，是唯一能把 1620×30000 压到 100MB 以内的方案。
- **CPU**：总绘制量相同，但 PNG 需要自写 scanline 编码器（`fflate` 已在依赖里）或用多张图 + 客户端拼接；后者会改变输出契约（一张图变多张），Telegraph/OG 不接受。
- **质量**：接缝处抗锯齿需要重叠 1px，处理不好会出现横线。
- **复杂度**：高，3–5 天，且引入自研 PNG 编码的长期维护成本。
- **结论**：不作为一期方案；保留为“未来出现 >32M px 且必须保持 1620 宽”的逃生通道。

### 2.5 方案 E：分层缓存 / 降采样（必须组合）

- master 只渲染一次，尺寸由离散层级决定（1620 或 1080）。
- 封面在**同一次渲染**中从画布裁切生成（不需要解码 143MB bitmap）。
- 1080 视图/OG 缩略图从 master 按需降采样并单独缓存（小图，40–200KB）。
- 缓存键 = 内容哈希 + 渲染版本 + 层级，杜绝“内容没变却重渲”和“内容变了还命中旧图”。

没有 E，A/B/C 都只能解决“同时渲染几份”，解决不了“每次预览都重新解码整张图”。

### 2.6 取舍矩阵

| 维度 | A 进程内 | B worker（推荐） | C 子进程 | D 分片 |
|---|---|---|---|---|
| 单次渲染峰值 | +250–430MB | +250–430MB | +250–430MB | +40–80MB |
| 4 并发峰值（含排队） | ~600MB | ~600MB | ~650MB | ~350MB |
| 主线程最大阻塞 | 600–700ms | <50ms | <50ms | <50ms |
| 超时可真正取消 | 否 | 是（terminate） | 是（kill） | 是 |
| 原生崩溃隔离 | 否 | 是（worker 退出） | 是 | 是 |
| 1620 可行性（1GB） | 勉强 | 可行 | 可行 | 可行但契约变化 |
| 改动量 | S | M | L | XL |
| 运维复杂度 | 低 | 低 | 中 | 高 |
| 上线风险 | 低 | 低中 | 中 | 高 |

**推荐 B**；A 作为“如果本周就要止血”的过渡；C 作为 B 的故障升级路径；D 只记录不实施。

---

## 3. 推荐架构

### 3.1 拓扑

```
┌────────────────────────── 主线程（HTTP / 缓存 / 队列） ──────────────────────────┐
│  /api/card/:id        ensureCard()          cardCache (Map, LRU 48MB)            │
│  /api/card/:id?cover  cardGet()             coverCache (Map, LRU 8MB)            │
│  bot 页面             render-service.render(job, {deadline, signal})             │
│  Telegram/Telegraph   stats() / metrics                                          │
└───────────────────────────────┬──────────────────────────────────────────────────┘
                                │ postMessage(job) / postMessage(result, [buffer])
                    ┌───────────▼───────────┐
                    │  render worker (×1)   │  字体、Skia、layout、paint、encode
                    │  @napi-rs/canvas      │  死亡/超时 → terminate + 重启
                    └───────────────────────┘
```

- **池大小 = 1**（1GB 预算）。队列容量 8，超过直接走降级而不是无限排队。
- 不设第二个“封面 worker”：封面在同一次渲染里派生，避免再次分配像素。
- 主线程不 import `@napi-rs/canvas`。`cardCover` 的旧实现删除，`/api/card?cover=1` 只读缓存。

### 3.2 模块布局

```
lib/render/service.js      主线程门面：队列、超时、取消、重启、指标、降级
lib/render/worker.js       worker 入口：字体注册、作业循环、分阶段计时
lib/render/card.js         纯渲染实现（从 lib/server-card.js 迁移，去掉 HTTP/缓存）
lib/render/budget.js       像素预算与离散层级（纯函数，可单测）
lib/render/protocol.js     作业/结果类型与错误码（主线程与 worker 共用）
lib/server-card.js         保留为兼容导出：renderServerCard() → service.render() 的薄封装
```

约束：`lib/render/card.js` 不允许出现 `fs` 写、HTTP 服务、缓存；只接收“已取好的数据 + 取图函数”。

### 3.3 接口与协议

主线程门面：

```js
export function createRenderService({ base, concurrency = 1, queueMax = 8, workerFactory }) {
  return {
    /** @returns {Promise<RenderResult>} 永不 reject；失败返回 {ok:false, code} */
    render(job, { deadlineMs, signal } = {}),
    stats(),                     // 队列长度、活跃数、重启数、耗时直方图、RSS
    warm(),                      // 启动时渲染 probe，返回 cardReady
    async close(),
  };
}
```

作业（可结构化克隆，不含函数/类实例）：

```js
{
  jobId: 'r-1721-7',
  kind: 'card' | 'cover-only',
  id: '1790000000000000000',
  renderVersion: 6,          // 布局/绘制逻辑版本
  contentHash: 'sha1:…',     // 规范化 tweet + 层级 + 格式
  tier: 1620 | 1080,         // 由 budget.js 预先算好
  format: 'png' | 'jpeg',
  tweet: { /* 已翻译、已裁剪到 4 图 */ },
  base: 'http://127.0.0.1:8787',
  deadlineAt: 1721...,        // 绝对时间，worker 内部也检查
}
```

结果（Buffer 以 `ArrayBuffer` 转移，避免 5–12MB 拷贝）：

```js
{
  ok: true,
  buffer: ArrayBuffer,
  cover: ArrayBuffer | null,   // 1080×566 JPEG（渲染时派生）
  type: 'image/png',
  width, height,
  meta: { logicalHeight, scale, tier, layoutMs, paintMs, encodeMs, images, bytes, rssMb }
}
// 失败
{ ok: false, code: 'TIMEOUT'|'ABORTED'|'RENDER_FAILED'|'IMAGE_BUDGET'|'WORKER_CRASHED', message, retryable }
```

错误码到 HTTP 的映射：

| code | HTTP | 行为 |
|---|---|---|
| `TIMEOUT` | 504 | 立刻返回 stale/头像兜底，worker 重启 |
| `WORKER_CRASHED` | 502 | 重启 worker，重试 1 次（同 id 单飞保护），仍失败则兜底 |
| `ABORTED`（客户端断开/队列过期） | 不响应 | 释放队列位 |
| `IMAGE_BUDGET` | 200 | 降级为 1080 或无图版本，`x-card-tier: 1080` |

### 3.4 像素预算与离散层级

**硬约束**：`surfaceBytes = W × H × 4`；编码暂存按 0.8×surface 估算；图片解码另计。

```js
// lib/render/budget.js
export const TIERS = [1620, 1080];
// 1620 档：120MB surface，实测单次峰值 ≤ +400MB，覆盖 99% 以上卡片。
export const MAX_PX_1620 = 30_000_000;   // H ≤ 18518
// 1080 档：只用于 1620 放不下的极端长卡。理论上限 H≈53290（正文/引用/译文/8 图全部打满），
// 1080×53290 ≈ 57.6M px = 230MB surface；实测编码峰值约为 surface 的 1.8 倍 → 约 +450MB，
// 加 170MB 基线仍低于 700MB 的 RSS 守卫线，因此单槽下可安全渲染。
export const MAX_PX_1080 = 58_000_000;   // H ≤ 53703

export function pickTier(logicalH) {
  if (1620 * logicalH <= MAX_PX_1620) return { width: 1620, scale: 1.5 };
  if (1080 * logicalH <= MAX_PX_1080) return { width: 1080, scale: 1 };
  return { width: 1080, scale: 1, degraded: 'drop-quote-translation' }; // 理论不可达
}
```

- **宽度只允许 1620 / 1080**，`scale` 只能是 1 或 1.5，且必须整体应用（`ctx.scale(scale, scale)`），不做非整数缩放。
- 判定表（实测逻辑高度）：

| 场景 | 逻辑 H | 1620 面积 | 决策 |
|---|---|---|---|
| short | 436 | 0.7M | 1620 ✓ |
| quote4img | 10098 | 16.4M | 1620 ✓ |
| long | 14788 | 24.0M | 1620 ✓ |
| long4img | 17596 | 28.5M | 1620 ✓（贴近上限） |
| worst | 29347 | 47.5M | **1080**（31.7M ≤ 58M） |
| 理论极限（正文/译文/引用全满） | ~53290 | 86.3M | **1080 + 布局期省译文 → ~30700（33.1M）**；仍是 1080 |
- 逻辑高度上限由内容计算保证（正文 300 行、引用 200 行、各 4 张媒体）。按体积策略降级后，实际可达的最大 H ≈ 30700（1080×30700 = 33.1M px，132MB surface），所以 `MAX_PX_1080 = 58M` 只是**未来布局变化时的保险**，正常路径不会用到。
- `MAX_PX_1080` 的兜底分支（`degraded`）按构造不可达；一旦触发，保留原文与引用原文，去掉译文块，并记录 `contentHuge` 指标 + `x-card-degraded` 响应头。绝不通过缩小宽度来塞进预算。

- **输出体积预算**（实测驱动，见 §1.4）：目标 ≤ 8MB。布局阶段按逻辑高度预估并提前降级：`H > 30000` 省引用译文，`H > 40000` 再省正文译文；编码后若仍 > 8MB，改用 JPEG q88 取更小者，> 12MB 则带 `x-card-degraded: size` 返回。原文与引用原文永不删除。极端 1080×53290 实测 PNG 23.5MB、JPEG q80 仍 13.4MB，所以必须在布局期决策，不能等编码完再补救。
- 运行时还有一道 **RSS 守卫**：若 `process.memoryUsage().rss + 预计峰值 > RSS_GUARD_MB (700)`，直接跳过 1620、必要时跳过媒体图，优先保证进程存活。
- **必须删除现有 `scale = 20000/H` 的连续缩放**（`lib/server-card.js:302`）。它同时制造了 736px 与 1104px 两种不可接受的输出。

### 3.5 超时与取消

三层预算：

| 预算 | 默认 | 说明 |
|---|---|---|
| `QUEUE_DEADLINE_MS` | 15000 | 从入队到真正开始渲染的最长等待；超时直接走 stale/头像兜底，不占渲染槽 |
| `RENDER_DEADLINE_MS` | 12000（交互 GET）/ 20000（Telegram 后台） | 从 worker 开始执行计时；worker 内部在取图后、encode 前各检查一次 |
| `UV_THREADPOOL_SIZE` | 4（默认） | 编码/解码共用；0.5 CPU 下调大只会互相拖慢，不要动 |

队列分两级：交互请求（`/api/card` GET、Telegram photo inline）优先；OG 抓取与 Telegraph 后台刷新次之。同级 FIFO，避免预览抓取器饿死真实用户。

取消语义：

1. **排队中**：`signal`（HTTP `close`）或 deadline 到期 → 从队列删除，`ABORTED`，零成本。
2. **渲染中**：deadline 到期 → `worker.terminate()`（Node 会立即结束 V8 isolate 与 Skia 原生分配），标记 `TIMEOUT`，按需重启 worker。
   - 注意：`terminate()` 会结束 isolate，但已经在 libuv 线程池里执行的 PNG 编码**不会被中断**，其原生缓冲要等任务自然结束才释放。因此必须用 B6（超时后 1s 内 RSS 回落）验证；若达不到，只能升级到子进程（方案 C）用 SIGKILL 保证。
3. **重启冷却**：连续 3 次重启且间隔 <10s → 进入 30s 降级模式（只返回缓存或 1080 无图卡），避免崩溃循环。
4. 客户端主动断开**不取消**已在渲染的作业：结果仍写缓存，供后续预览复用（避免“用户滑走→缓存永远缺失”）。

`server.js:101-109` 的 `withTimeout` 必须删除，改为门面的 deadline；`ensureCard` 的 `.catch(() => null)` 保留，但错误码要透传到指标。

### 3.6 缓存版本

```js
const RENDER_VERSION = 6;                    // 布局/绘制/文案变化时 +1
const FORMAT_VERSION = 2;                    // 编码策略变化时 +1
const cacheKey = `${id}:${tier}:${format}:${contentHash}`;
const contentHash = sha1(stableStringify({
  renderVersion: RENDER_VERSION, formatVersion: FORMAT_VERSION,
  tier, format, text, translation, author, media: mediaUrls, quote: quoteTree,
  likes, retweets, replies, views, createdAt,
})).slice(0, 16);
```

- **内存**：`cardCache: Map<key, {buffer, cover, meta, at}>`，LRU 48MB（只存压缩后字节；封面另计 8MB）。
- **磁盘**：`data/cards/{id}-{hash}.{png|jpg}` + `data/cards/{id}.json` 元数据。**存原始二进制**，不再 base64 JSON；写入走串行异步队列（`fs.promises.writeFile` + `rename`），失败不影响响应。
- **清理**：启动时扫描 `data/cards`，删除 `at` 超过 24h 或版本不匹配的文件；`--replace` 清空 `data/` 后自然重建。
- **stale 兜底**：保留上一版哈希的图（最多 1 份/ id，24h），渲染失败时返回它并带 `x-card-stale: 1`。这比 404 或头像更符合“预览稳定”的目标。
- `lib/page.js:105` 的 `?v=${card.at}` 继续使用；`card.at` 改为内容哈希对应的 `at`，保证 CDN 失效正确。

### 3.7 失败降级阶梯

每个请求按顺序尝试，任何一步成功即返回：

1. 内存缓存命中（`<1ms`）。
2. 磁盘缓存命中（异步读，`<10ms`）。
3. 渲染 1620（预算允许时）。
4. 渲染 1080（预算不允许 / 1620 超时 / 1620 失败）。
5. 1080 且跳过媒体图（图片下载失败或解码预算不足时）。
6. stale 缓存（任意版本，≤24h）。
7. 头像代理图（现有 `PLACEHOLDER_IMAGE` 仅用于 1×1 占位，不要用于 OG）。

附加规则：

- 队列满（8）时不排队：直接执行 4→6。
- 连续 OOM/重启进入降级模式：只做 1080 且 `media ≤ 1`。
- 响应头统一带 `x-card-tier`、`x-card-stale`、`x-card-render-ms`，便于线上排查（现有测试已断言 `x-image-fallback` 不出现，注意不要复用该头）。
- `ensureCard` 永不 reject（现状已如此），但内部要区分“暂时失败”（5s 负缓存，现状 `CARD_FAILURE_TTL`）与“永久失败”（invalid id，不缓存）。

### 3.8 监控指标

`/api/health` 增加（不含敏感信息）：

```json
{
  "cardReady": true,
  "render": {
    "active": 1, "queued": 2, "restarts": 0, "degraded": false,
    "rssMb": 412, "p50Ms": 1800, "p95Ms": 6400,
    "lastError": null, "version": 6
  }
}
```

每次作业一行 JSON 日志：

```json
{"t":"render","jobId":"r-…","id":"…","tier":1620,"w":1620,"h":26394,
 "queueMs":12,"layoutMs":38,"paintMs":61,"encodeMs":3880,"images":4,
 "bytes":4878384,"rssMb":498,"result":"ok"}
```

告警阈值（日志 + 平台监控）：

| 指标 | 警告 | 严重 |
|---|---|---|
| 进程 RSS | >550MB | >700MB（拒绝新 1620 作业） |
| 单次渲染 `rssDelta` | >350MB | >420MB |
| 超时率（5min） | >1% | >5%（进入降级模式） |
| 队列等待 p95 | >2s | >5s |
| worker 重启 | >1/10min | >3/10min |
| 输出 `bytes` | >7MB 占比 >5% | — |

降级开关（env，便于线上止血）：

```
CARD_TIER=1620|1080|auto      默认 auto
CARD_RENDER_CONCURRENCY=1     1GB 下固定 1；>1 需要压测数据支撑
CARD_MAX_PX_1620=30000000
CARD_MAX_PX_1080=58000000
CARD_RSS_GUARD_MB=700
CARD_DEADLINE_MS=12000
CARD_RENDER_WORKER=1|0        0 时回退方案 A（进程内）
```

### 3.9 渲染器内部优化（与线程化同批落地）

1. **顺序解码 → 绘制 → 释放**（解决 R5）
   - 先用 `item.width/height` 元数据算布局高度（现状已作为 fallback，`:261-262`），再逐张 `loadImage` + `drawImage`，绘制后立即丢弃引用。峰值从 ~134MB 降到 ~17MB。
2. **字形宽度缓存**（解决 F5）
   - `Map<fontKey, Map<codepoint, width>>`，每个字号最多 4096 项；CJK 全角字符可直接用 `fontSize` 作为 advance，跳过 `measureText`。8800 字从 55ms 降到 <5ms。
3. **layout / paint 分离**
   - `layout(tweet, metrics)` 返回 `{lines, boxes, H}`；`paint(ctx, layout)` 只绘制。好处：可单测布局、无需 1080×100 测量画布、同一布局可用于 1080/1620 两档。
4. **封面在渲染时派生**（解决 R4）
   - 在 encode 前，从 master canvas 直接 `drawImage` 出 1080×566 的封面并编码 JPEG q90（~22KB），与 master 一起返回。`?cover=1` 只读缓存，**永不 `loadImage(master)`**。
5. **编码格式策略**（解决 R6）
   - `surfacePx ≤ 28M 且 media === 0` → PNG（文字最锐，实测 1.2–5.3MB）。
   - 有媒体图，或 `surfacePx > 28M` → JPEG q90（体积/CPU 最优；51px 文字可接受）。
   - 封面永远 JPEG q90。
   - 不要把 WebP 写进配置（当前版本编码直接失败）。
6. **图片预算**：最多 4 主图 + 4 引用图；若单张解码后 >12MB，先降到 `name=large`（已是）再考虑 `name=medium`；总解码像素上限 40M。
7. **字体按需注册**：CJK + 拉丁必装；Emoji/Kannada/Arabic/Cyrillic 仅在文本命中相应 Unicode 区块时注册（`\p{Script=...}` 检测），减少基线内存与首渲染开销。注意：注册是进程级一次性操作，worker 重启后需重新执行。
8. **移除同步磁盘写**（R8）：所有 `fs.*Sync` 从请求路径移出。
9. **显式处理行数上限**（解决 F18）：`layout()` 返回 `{ lines, totalLines, clipped }`。达到 300/200 行上限时先走 §3.4 的译文降级与 1080 档，仍放不下才在卡片底部追加“……全文见原帖”并在响应头标记 `x-card-degraded: clipped`。绝不静默丢行。

### 3.10 与现有调用方的兼容

- `renderServerCard(tweet, base)` 保留同名导出，内部改为 `service.render(...)` 并返回 `Buffer`，保证 `test/server-card.test.js`、`server.js` 的既有调用零改动即可跑通。
- `ensureCard` / `cardCover` 的签名不变；`cardCover` 变成纯缓存读取（`card.cover ? … : card`）。
- Telegram/Telegraph 不需要改动：`cardUrl` 与 `?cover=1` 语义不变；`uploadCardImage` 的 25s/30s 超时继续有效，但由于渲染已串行，需保证 `RENDER_DEADLINE_MS + 上传时间 < 25s`（建议 Telegraph 走后台队列，不阻塞 inline 回复）。
- `lib/telegraph.js:308` 的“导出图最后”约束不受影响。

---

## 4. 迁移阶段与验收

### 4.1 阶段总表

| 阶段 | 内容 | 产出 | 风险 | 回滚 |
|---|---|---|---|---|
| P0 止血（1–2 天） | 离散层级 + 像素预算；全局信号量 1；封面渲染时派生；异步写盘；删除连续缩放 | 1080 宽度恒为 1080；1620 可灰度；并发 4 不 OOM | 低 | `CARD_TIER=1080`、`CARD_RENDER_WORKER=0` |
| P1 隔离（2–3 天） | worker_threads 服务；字体预热；terminate 取消；作业协议与指标 | 主线程阻塞 <50ms；超时可取消 | 中 | 门面降级为进程内实现（同一接口） |
| P2 1620 放量（1 天） | `auto` 层级；缓存键换内容哈希；封面/缩略图链路切换；重建 golden | 用户可见 1620 | 中 | `CARD_TIER=1080` + 旧缓存版本 |
| P3 优化（2–3 天） | 顺序解码、字形缓存、layout/paint 分离、编码格式策略、二进制磁盘缓存 | 峰值再降 30–40%，长卡墙钟 −40% | 低 | 逐项开关 |
| P4 备选（按需） | 子进程渲染 / 分片渲染 | 极端内容逃生通道 | 高 | 不启用即回滚 |

### 4.2 P0 详细步骤

1. 新增 `lib/render/budget.js`（纯函数）并单测判定表（§3.4）。
2. `renderServerCard` 改为：`tier = pickTier(H)`；`canvas = W*scale × H*scale`；删除 `scale = 20000/H`。
3. `server.js` 增加模块级 `renderQueue`（并发 1），`ensureCard` 走队列；同 id 单飞保留在队列之前。
4. `cardCover` 改为读取渲染时生成的 `card.cover`；没有则用 master 顶图（不再解码整图）。
5. `cardDiskSave` 改 `fs.promises` + 原始二进制。
6. 灰度：`CARD_TIER=1080` 为默认，`?tier=1620` 仅内部 IP/测试可用；观察 24h 后再进入 P1。

**P0 验收**

- 最坏卡片输出宽度：1080 档 = 1080（不再是 736）。
- 4 个不同 id 并发渲染 1080 长卡：全部 200，进程峰值 ≤ 620MB，无重启。
- 单次 `?cover=1`：≤ 30ms，RSS 增量 ≤ 5MB。
- 事件循环阻塞仍存在（预期 0.6s），记录基线供 P1 对比。

### 4.3 P1 详细步骤

1. 新建 `lib/render/worker.js`，把 `lib/server-card.js` 的绘制部分原样迁入（含字体注册），导出 `handleJob(job)`。
2. 主线程 `service.render()`：入队 → `postMessage` → 计时 → 结果写缓存 → `worker.terminate()`（超时/崩溃）→ 懒重启。
3. `worker.postMessage` 结果用 transferable `ArrayBuffer`。
4. 启动时 `warm()` 渲染 probe，`cardReady` 由 worker 回报；`/api/health` 暴露 §3.8 字段。
5. 崩溃注入测试：让 worker 渲染非法尺寸（如 40000px）验证主进程存活与 `WORKER_CRASHED` 降级。

**P1 验收**

- 主线程事件循环 p99 空档 < 50ms（渲染长卡期间持续采样）。
- `/api/health` p99 < 20ms（渲染进行中）。
- 超时作业（deadline 2s）在 1s 内释放内存，`restarts+1`，后续请求正常。
- 连续 50 次渲染后 RSS 斜率 < 1MB/次。

### 4.4 P2 / P3 详细步骤

P2：

1. `CARD_TIER=auto`，按 §3.4 判定表出 1620/1080。
2. 缓存键切换到 `contentHash`，`RENDER_VERSION=6`；旧 `data/cards/*.json` 启动时清理。
3. `lib/page.js`、`lib/article-page.js` 的 OG 宽高取自实际 `card.width/height`（现状已如此，需确认 1620 时 `og:image:width` 正确）。
4. 浏览器侧 `publishCard` 与兜底格式统一（建议都用 JPEG q0.92，或都保留 PNG 并在 >7MB 时降级）。

P3：

1. 图片顺序解码/绘制；总解码像素上限。
2. 字形宽度缓存 + layout/paint 分离。
3. 编码格式策略（§3.9.5）。
4. 字体按需注册（需验证 Emoji 检测覆盖率，避免缺字）。
5. 二进制磁盘缓存与 LRU 清理。

**P2/P3 验收**：见 §4.5。

### 4.5 量化验收基准

环境定义：Cloady 1GB / 0.5 CPU / Node 20；mock 上游 + 本地图片；冷缓存（无内存/磁盘卡）。
“冷渲染”指字形缓存未命中的首次内容请求，不含 worker 启动与字体注册（启动 warm 已覆盖，约 0.8–1s）；“热渲染”指同一 worker 的第二次渲染。延迟目标 = 本机实测 ×2（0.5 CPU 折算）+ 约 20% 余量。

| # | 指标 | 1080 档 | 1620 档 |
|---|---|---|---|
| A1 | 短卡（H=436）冷渲染 p95 | ≤ 1.2s | ≤ 1.5s |
| A2 | 长文本（H=14788/22182）冷渲染 p95 | ≤ 4.0s | ≤ 7.0s |
| A3 | 长文本+4 图（H=17596/26394）冷渲染 p95 | ≤ 4.5s | ≤ 9.0s |
| A4 | 同场景热渲染（字形缓存命中）p95 | ≤ 4.5s | ≤ 8.5s |
| A5 | 单次渲染峰值增量（常规 H ≤ 30000） | ≤ 350MB | ≤ 400MB |
| A5b | 单次渲染峰值增量（极端 H > 30000，仅 1080） | ≤ 480MB（理论极限 57.6M px） | — |
| A6 | 进程峰值（渲染中，常规） | ≤ 500MB | ≤ 600MB |
| A6b | 进程峰值（极端长卡） | ≤ 700MB（RSS 守卫线） | — |
| A7 | 输出宽度 | **恒 1080** | **恒 1620**（`W·H ≤ 30M` 时） |
| A8 | 超出预算时 | — | 降为 1080（不得出现 1051/1104/1480） |
| A9 | 输出字节（99% 卡片） | ≤ 8MB | ≤ 8MB；极端内容 ≤ 12MB 且必须带 `x-card-degraded: size` |
| A10 | 文本有效像素 | 34px | 51px |
| A11 | QR（128px 逻辑，level M） | jsQR 解码成功 | 192px，解码成功 |
| A12 | 封面 `?cover=1` p95 | ≤ 30ms | ≤ 30ms |
| A13 | 封面 RSS 增量 | ≤ 5MB | ≤ 5MB |

并发与稳定性（两档共同）：

| # | 指标 | 目标 |
|---|---|---|
| B1 | 4 个不同 id 冷渲染 | 全部 2xx；最长 ≤ 20s；无重启 |
| B2 | 4 并发进程峰值 | ≤ 700MB |
| B3 | 8 并发（队列满） | 排队或降级，无 5xx（除 504 兜底） |
| B4 | 主线程事件循环 p99 空档 | < 50ms |
| B5 | `/api/health` p99 | < 20ms |
| B6 | 超时取消后 1s 内 RSS | 回落到作业前 ±50MB |
| B7 | 100 次混合渲染 soak | RSS 斜率 < 1MB/次；总增长 < 150MB |
| B8 | worker 重启率 | < 1 次/100 作业 |
| B9 | 缓存命中路径 | 内存 < 5ms；磁盘 < 20ms |
| B10 | 缓存失效正确性 | 文本/媒体/版本任一变化 → 未命中 |

降级验收：

| # | 场景 | 期望 |
|---|---|---|
| C1 | 图片上游全挂 | 仍出卡片（纯文字+头像），不 5xx |
| C2 | 渲染超时 | 返回 stale 或头像，`x-card-stale: 1` |
| C3 | worker 崩溃 | 主进程存活；重试 1 次；仍失败则兜底 |
| C4 | 连续崩溃 | 进入降级模式，只出 1080 无图卡，30s 后自动恢复 |
| C5 | `data/` 被 `--replace` 清空 | 冷渲染重建；OG 不指向 404 |

### 4.6 回滚

- P0/P2：`CARD_TIER=1080` 立即恢复旧宽度契约（但保留新调度器）。
- P1：`CARD_RENDER_WORKER=0` 切回进程内实现（同一 `service.render` 接口，代码路径已保留）。
- 缓存：`RENDER_VERSION` 回退会让旧缓存失效，重建成本可接受（冷渲染 2–8s/卡）。

---

## 5. 测试与视觉验证

测试资产与骨架见 `docs/design/render-test-harness.md`；这里只列渲染引擎必须新增/修改的部分。

### 5.1 单元测试（纯函数，无原生依赖）

- `budget.pickTier(logicalH)` 判定表：436 / 10098 / 14788 / 17596 / 18518 / 18519 / 29347 / 53290。
  - 断言宽度 ∈ {1620,1080}，`scale ∈ {1,1.5}`，面积 ≤ 对应档位上限。
  - 29347 必须落到 1080；18519 必须落到 1080；18518 必须是 1620；53290 必须是 1080 且不触发降级分支。
- `contentHash` 稳定性：字段顺序无关、媒体顺序有关、translation 变化必须变哈希。
- 布局快照：同一 fixture 的 `lines` 数组做 JSON 快照（不依赖像素），覆盖：
  - 纯中文、纯英文、混合、emoji、阿拉伯/韩/泰米尔文字；
  - 300 行上限、200 行引用上限；
  - 4 图/嵌套引用/视频时长角标。
- 降级决策表：给定 `{cache, queue, rss, tier}` 期望动作。

### 5.2 集成测试（本地 server + mock 上游）

复用 `test/mock-upstream.mjs` / `startLocalStack`，新增：

1. `GET /api/card/:id` 冷链接 → 宽度 1080（P0）或 1620（P2），高度与布局快照一致。
2. 最坏 fixture（长文本+4 图+嵌套引用）→ 宽度不为 736/1051/1104；`x-card-tier` 正确。
3. 同 id 8 并发 → 只渲染 1 次，8 个响应字节一致（现有 `edge-cases.test.js:300-315` 需扩展断言 `x-card-render-ms` 只出现一次）。
4. 不同 id 4 并发 → 全部成功，进程 `memoryUsage().rss` 峰值 < 700MB（Linux 用 `/proc/self/status` 的 `VmHWM`；测试在独立子进程内采样）。
5. `?cover=1` → 不解码 master：用注入的 worker 计数 `loadImage` 调用次数为 0。
6. 超时：`CARD_DEADLINE_MS=500` + 慢 worker mock → 返回 stale/兜底，`restarts` +1，无残留队列。
7. worker 崩溃：注入 `process.exit(1)` → 主进程 200（兜底），下次请求正常。
8. 缓存版本：改 `RENDER_VERSION` → 旧图不再命中；同内容重复请求 → 只渲染一次。

### 5.3 视觉回归

- 6 个 fixture（短/长/多图/引用/嵌套/多语言）× 2 档（1080/1620）的 golden PNG，存放在 `test/fixtures/cards/`。
- 比较策略：优先 SSIM ≥ 0.98；不同平台字体栅格化差异用 `pixelmatch` 阈值（差异像素 ≤ 0.3%）。不要要求逐字节相等。
- 每次 golden 更新必须附带：fixture 哈希、`RENDER_VERSION`、Node/`@napi-rs/canvas` 版本。
- 断言文字不被裁切：布局快照覆盖全部行；再对右边缘 8px 区域做“非背景像素比例 < 2%”检查（防越界）。
- QR 用 `jsqr` 解码（已有依赖）；1620 下 QR 为 192px，采样后仍应可解。
- 与浏览器对照：同一 fixture 分别用 `public/tweet.js` 的 540×3 渲染与服务端 1620 渲染，比较行数与换行位置；允许字体/间距差异，不允许“服务端少一行/截断”。这是当前最大的体验断层（F14）。

### 5.4 性能与内存门禁（CI 可选，nightly 必须）

- 固定 fixture（长文本+4 图）在固定机器上跑 5 次，取 p95：
  - 1080：`layout+paint ≤ 800ms`，`encode ≤ 2.5s`；
  - 1620：`layout+paint ≤ 1.2s`，`encode ≤ 4.5s`；
  - 回归 >20% 视为失败。
- 内存门禁：单次渲染峰值增量超过 §4.5 A5 即失败（Linux `VmHWM` 差值）。
- 事件循环：渲染期间主线程 p99 空档 > 50ms 失败（P1 之后）。
- soak：100 次混合渲染，RSS 斜率 > 1MB/次失败。

### 5.5 手工验收（发布前）

1. 在 1GB/0.5CPU 容器内启动，`/api/health` 显示 `cardReady: true`、`rssMb` 稳定。
2. 用 4 条真实长推（含引用/多图）同时请求 1620，观察 `rssMb` 不越过 600MB，全部出图。
3. Telegram inline：首条占位 < 1s；`-p` 照片模式短卡 < 5s、长卡 < 12s（超时走兜底）；`?cover=1` 在 30ms 内返回。
4. Telegraph 页面：导出图在正文最后、顶部预览正确、上传后 `/file/` 地址可访问。
5. 断开网络重试：图片全失败仍出文字卡片。
6. 部署 `--replace` 后：首屏 OG 抓取触发冷渲染，无 404、无超时。

---

## 附录 A：测量复现

临时脚本（`.bench-tmp/`，不进入仓库）的做法：

```js
// 1) 从真实源派生变体，避免手写渲染器
let src = fs.readFileSync('lib/server-card.js', 'utf8');
src = src.replace('const factor = scale;', 'const factor = scale * 1.5;');
fs.writeFileSync('.bench-tmp/card-1620.mjs', src);   // ../assets 与 node_modules 解析仍然有效

// 2) 每个场景一个 worker，父线程采样进程 RSS
const worker = new Worker(new URL('./worker.mjs', import.meta.url), { workerData: { variant, scenario, base } });
let peak = process.memoryUsage().rss;
const timer = setInterval(() => { peak = Math.max(peak, process.memoryUsage().rss); }, 20);

// 3) 本地图片服务，返回 2048×1365 / 2048×2048 JPEG 与 400×400 PNG
//    renderServerCard 会请求 `${base}/api/img?u=…`
```

建议正式化：`scripts/bench-render.mjs`（`--scenario --tier --json --repeat`），输出 T1/T2 同格式表格，纳入 nightly。该脚本由测试体系（`render-test-harness.md`）统一维护。

生产环境内存观测（Linux）：

```bash
grep -E 'VmHWM|VmRSS' /proc/self/status     # 峰值/当前
cat /sys/fs/cgroup/memory.peak              # cgroup v2 峰值（若可用）
```

## 附录 B：峰值内存估算模型

```
RSS_peak ≈ B_app + S + D + E + O
  B_app ≈ 170MB      # 实测：server.js 启动后（含字体、canvas、Node 运行时）
  S     = W×H×4      # 画布 surface；1620×26394 = 171MB
  D     = Σ decoded  # 图片位图；顺序解码时 ≈ 单张最大 17MB
  E     ≈ 0.6–0.8×S  # PNG 编码暂存（内容越密越高）
  O     ≤ 12MB       # 输出 Buffer
```

校验（本机实测，父进程基线 98.5MB）：

- 1620 long4img 单次渲染：`S=171MB, D≈45MB, E≈0.4×S=68MB, O=5MB`，加父进程/worker 初始化约 120MB → 约 409MB；实测增量 273MB（冷）/434MB（两次渲染累计高水位）。模型给出的是上界，适合做容量判断，不适合预测单次精确值。
- 1620×30000 纯编码：`S=194MB`，实测增量 350MB → `E ≈ 0.8×S`，这是满行密排的最坏上界。
- 4 并发 1620 long4img：实测增量 815MB ≈ `4×204MB`。**每个作业独立占用、几乎线性叠加**，所以容量规划就是 `基线 + N×单次峰值`，在 1GB 下 N 只能是 1。

## 附录 C：未决问题

1. **Node 20 / Linux 下 `@napi-rs/canvas@1.1.1` 的 worker 支持**需在目标镜像验证（本机 Node 24/Windows 正常）。若 worker 内原生模块不可用，P1 直接切方案 C。
2. **字体按需注册**需要确认 `\p{Script=}` 检测能覆盖 NotoColorEmoji 的 ZWJ 序列；建议先只做“Emoji 单独注册”，其余字体保持常驻。
3. **JPEG q90 的长时间观感**需要一次人工对比（深色底白字 + 小字号）；若不可接受，1620 长卡退回 PNG 并接受 5–10MB 输出。
4. **浏览器与服务端 1620 的统一**是否要求逐行一致？若要求，需把 `public/tweet.js` 的排版常量抽成共享模块（跨端字体差异仍会造成 1–2% 像素差）。
5. **缓存目录在 `--replace` 下清空**是既有约束；如果要跨部署保留，需要外部对象存储，超出本次范围。
