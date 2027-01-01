# Inline 文本翻译（`fy`）设计

> 状态：已实现（issue #44 + #76 混合触发改版）；Owner 决策 2026-12-21。本文保留契约与验收口径，当前实现见 `go/internal/telegram/fy.go`、`go/internal/telegram/reply_trigger.go`、`go/internal/rich/rich.go` 与 `go/internal/app/workers.go`。
> 范围：Telegram inline/私聊/群组混合文本翻译（零关键字 + `fy` 兼容）、消息样式、队列/限流、测试与文档同步；不包含目标语种选择、导出卡、群组普通消息自动翻译。
> 依赖：与 #45 共享 Telegram handler 分发边界；本文文本翻译渲染/队列与 #45 保持独立，仅按同文件修改顺序合并。

## 1. 目标与非目标

### 1.1 目标
- 为没有内置翻译的 Telegram 客户端提供混合触发文本翻译（默认且固定翻译为简体中文）：inline `@bot <文本>` 直接翻译（`fy <文本>` 仍兼容）；私聊直接发送/转发的文本或媒体 caption 自动翻译；群组回复消息发送 `/fy` 或 `/fy@bot` 翻译被回复消息的 text/caption。
- 复用现有 Provider 分组回退链、失败冷却、重试/errorClass、翻译缓存/单飞、revision 隔离、trace 与 `/metrics`。
- `inline_query` 必须立即返回候选，不阻塞 Telegram inline 快速队列；真正翻译在 `chosen_inline_result` 后异步完成并编辑消息。
- 输出统一为译文可见 + 原文折叠，不带 X 导出卡。

### 1.2 非目标
- 不提供目标语种选择或其他翻译命令。
- 不自动翻译群组普通消息；群组仅在显式回复消息并发送 `/fy` 时翻译被回复消息（其余回复触发仍做 X 链接解析，见 `telegram-reply-trigger.md`）。
- 不为纯文本生成 `/api/card` 导出卡、不缓存卡片、不写磁盘。
- 不改变现有 X 链接解析、`-f/-s/-t/-T/-n/-p/-r` 语义与 trace 行为；未带 `fy` 的 inline 查询先按既有 X 解析（含 flags/纯数字 ID/article）判断，命中时始终不进入文本翻译。

## 2. 参考与现有实现证据

- Telegram Bot API `InlineQuery`：`query` 最长 256 字符、可带 `chat_type`；https://core.telegram.org/bots/api/types/inlinequery.md
- `answerInlineQuery`：每次最多 50 个结果；`cache_time` 默认 300，`is_personal` 可限制按用户缓存；https://core.telegram.org/bots/api/methods/answerinlinequery.md
- `ChosenInlineResult`：`inline_message_id` 只在消息附有 inline keyboard 时返回，且需 BotFather 开启 inline feedback；https://core.telegram.org/bots/api/types/choseninlineresult.md
- Telegram Bots FAQ 发送频率限制：单聊约 1 条/秒、群约 20 条/分钟、批量约 30 条/秒；https://core.telegram.org/bots/faq
- 现有 inline 快速路径：`go/internal/telegram/telegram.go:344-410`（立即 `answerInlineQuery`）、`:359-362`（`>=256` 截断提示）、`:1903-1909`（`cache_time:0`/`is_personal:true`）、`:372-398`（临时 URL 按钮换取 `inline_message_id`）。
- 现有 `chosen` 流程：`go/internal/telegram/telegram.go:709-739`、`:2030-2053`、`:183-250`；`go/internal/app/workers.go:16-26,66-91,181-194`（`chosen` 队列 2 worker/32；`inline_query`/`callback_query` 快速队列 4/64）。
- 现有翻译引擎：`go/internal/translate/translate.go:49-60,105-130,198-240,288-393`（500 条缓存、pending 单飞、revision 清理、固定中文 system prompt、输出校验）；`go/internal/translate/fallback.go`（Provider 顺序/冷却/重试/errorClass/fallback）；`go/internal/service/service.go:255-258`（`Service.Translator()`）。
- 现有 trace/日志：`go/internal/telegram/telegram.go:288-335`（update 入口先建 trace、日志只记 kind/长度）；Provider trace 只记 group/provider/attempt/error_class，不含原文。
- 现有 Rich Message：`go/internal/rich/rich.go:89-174`（`<details>` 折叠区、footer）、`:810-839`（`formattedLines` 转义/分段）；`go/internal/telegram/telegram.go:1247-1607`（发送降级链）。
- 现有测试与工具：`go/internal/telegram/telegram_test.go`、`progress_delivery_test.go`、`reply_comment_test.go`；`go/internal/rich/rich_test.go`；`docs/testing.md`。

## 3. 语法契约

`InlineQuery.query` 进入 `handleInline` 前是 Telegram 去掉 `@bot` 后的文本；`fy` 规则：

| 输入 | 行为 |
| --- | --- |
| `fy hello world` / `FY Hello` | 触发；大小写不敏感；正文 = 首尾 trim 后的 `hello world` / `Hello` |
| `fy\nline1\nline2` / `fy  a   b  ` | 触发；保留内部空白与换行，仅 trim 首尾空白 |
| `fy`、`fy   `、空 query | 不调用 Provider；返回固定用法提示候选（说明 X 链接可带 `-T`/`-P` 等参数解析，或直接输入任意文本翻译；`fy ` 仍兼容） |
| 无 `fy` 的 `Hello world`、`fyodor`、`fylight` | 非有效 X 查询：按文本自动翻译，作为翻译候选（仅 trim 外层空白，保留内部空白/换行） |
| `-T https://x.com/...`、`-P https://...`、`-fst https://...`、`-t 123456`、`https://x.com/... -p` | 先经 `parseInlineTarget`/`splitQueryFlags` 命中 X 查询：走原卡片候选渠道，不进入文本翻译 |
| `fy -f 123456`、`fy -T https://...` | 显式 `fy` 作为文本翻译，`-f`/`-T` 是待翻译内容，不解析为 X flag/卡片 |
| 整个 query 长度 `>=256`（含 `fy ` 或无前缀） | 按 Telegram 截断处理：返回缩短提示候选（说明可私聊发送/转发或回复 `/fy`），不调用 Provider、不静默截断 |
| 私聊文本/转发/媒体 caption | 非 `/start`/`/help` 且非有效 X 查询（`directMessageQuery` 复用 flags 解析）时自动翻译；有效 X 查询仍解析卡片 |
| 群组消息 | 普通消息不自动翻译；仅显式回复消息并发送 `/fy`（或 `/fy@botusername`，大小写不敏感且匹配本 Bot）时翻译被回复消息的 text/caption；无文本/caption 回复简短提示；非回复 `/fy` 忽略 |

实现建议：解析函数独立于 `parseInlineTarget`/`splitQueryFlags`，接收**原始** `inline["query"]`（不要先做会折叠空白的 `splitQueryFlags`）；判断 `(?i)^fy(?:\s+|$)` 边界。空文本提示候选只包含静态文本，不创建翻译任务。

## 4. 执行流程与队列

```mermaid
sequenceDiagram
  participant U as Telegram Client
  participant W as Webhook fast queue
  participant Q as queueFor router
  participant C as chosen queue (X, 2/32)
  participant F as translate queue (fyTranslate)
  participant T as Translator
  participant TG as Bot API
  U->>W: inline_query "fy text"
  W->>TG: answerInlineQuery(placeholder + temp keyboard)
  U->>Q: chosen_inline_result (query, inline_message_id)
  Q->>F: fy prefix/result_id -> fyTranslate
  Q-->>C: non-fy chosen -> chosen 2/32
  F->>T: Translate(ctx, source)
  T-->>F: translation / classified error
  F->>TG: editMessageText(rich final, empty reply_markup)
```

1. `handleInline` 按 `textTranslateQuerySource` 判定：显式 `fy` 命中文本翻译；否则有效 X 查询走原卡片渠道；其余文本进入翻译。文本翻译**不调用** `Translator`，立即构造占位 Article 结果并 `answerInlineQuery`。保持 `cache_time:0`、`is_personal:true`。
2. 占位消息附临时 inline keyboard（无业务副作用的按钮，例如 `callback_data` 固定 noop）以取得 `inline_message_id`；首次内容编辑继续携带空 `reply_markup` 一并清除，不单独调用 `editMessageReplyMarkup`（沿用 `telegram.go:1280-1290` 约束）。若 BotFather 未开启 inline feedback，`chosen_inline_result` 不会到达，需在运维文档中列为前提。
3. `chosen_inline_result` 重新从 `chosen["query"]` 解析源文本（校验 hash/长度/边界）：有 `fy` 前缀则去掉前缀，无前缀则整段 trim 且必须是无效 X 查询；hash 仍绑定 source，伪造 hash/串 query 拒绝；不要把原文写入 trace/log/result id；result id 使用独立前缀（如 `xpost-t<trace>`），`chosenTarget` 增加文本类型分支。
4. **入队前路由**：`go/internal/app/workers.go` 的 `queueFor` 在 `chosen_inline_result` 分支按 `IsTextTranslateChosen`（`result_id` 以 `xpost-t` 开头，或 `query` 以 `fy` 开头）识别文本翻译，直接投递独立 `fyTranslate` 队列（2 workers/32 容量，可配置）；不得先进入现有 `chosen` 2/32 队列再二次转发。仅非文本翻译 chosen 进入现有 `chosen` 队列。`fyTranslate` 满时沿用 webhook 503 重试语义，不阻塞 inline/普通/chosen 队列。
5. 调用 `h.svc.Translator().Translate(ctx, source)`：
   - 复用 Provider 回退/冷却/重试/errorClass、500 条缓存、pending 单飞、revision 清理；不调用 `ShouldTranslate` 跳过显式 `fy`。
   - 不重试输出校验以外的逻辑；Provider 层按既有规则重试。
   - revision 变更由 `Translator` 现有逻辑取消旧 pending/清缓存；旧结果不写回新版本。
6. 成功：将占位消息编辑为最终 Rich Message（清空键盘）；失败：编辑为固定错误 + 可选 `#trace`（见 §5）。
7. 不写 `deliveries` 评论映射、不写卡片缓存、不调用 `Service.Resolve/Base/Full`。

### 4.1 限流与队列参数
- 需要**简单可配置**的 per-user 限制，避免自由文本翻译滥用 Provider 额度：
  - `TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN`（默认 `6`，按 Telegram `from.id`；`inline_query`/`chosen` 共享用户桶）。
  - 超限：`inline_query` 返回固定限流提示候选（不调用 Provider）；`chosen` 返回固定限流错误（可带 `#trace`）。不缓存失败结果。
- 队列：**必须使用独立 `fyTranslate` 队列**（2 workers / 32 容量，可配置；不增加无界 goroutine）；`queueFor` 在做 chosen 分支路由时先识别 `fy` 并直接入 `fyTranslate`，禁止路由到现有普通/`chosen` 队列，禁止先进入 `chosen` 2/32 再二次转发。`fyTranslate` 队列满时 webhook 返回 503；`handleUpdate` 仍受 240s deadline 与 panic guard 约束；Provider 单次超时/总预算由现有 `Translator`/Provider 配置决定。
- Telegram Bot API 429：沿用 `rateLimitWait`/`isNotModified`/`editInlineRich` 重试与预算；不要把 Telegram 429 误当 Provider 失败。

## 5. 输出样式与错误

### 5.1 成功样式（固定）
- **不带导出卡**（不请求 `/api/card`）。
- 样式按原文估算显示行数切换（硬换行 + 自动换行；每行约 22 个全角/汉字或 44 个半角字符保守估计，≤5 行走 C、>5 行走 B）：
  - **短原文 ≤5 行 → 样式 C（双语完整展开）**：`<p><b>译文</b></p>` + 译文段落 + `<hr/>` + `<p><b>原文</b></p>` + 原文段落；译文/原文标签保留，不折叠。5 行时约 5 行译文 + 5 行原文 + 2 行标签 ≈ 12 行，不显著拉长聊天气泡。
  - **长原文 >5 行 → 样式 B**：译文段落直接显示（无“译文”标签）；原文放入 `<details><summary>原文（<源语言>）</summary>原文</details>`。`<源语言>` 由 whatlanggo v1.0.1 + 脚本/短文本回退按原文检测，使用语言本地写法（English/日本語/한국어/Français/Deutsch/Español/Русский/中文 等）；完全无法判定时 summary 为 `原文`。
- 若 `strings.TrimSpace(translation) == strings.TrimSpace(source)`，只显示一份文本，不加标签、不折叠。
- 无源链接；**成功不显示 `#trace`**；不使用切换原文按钮（`<details>` 原生展开即可）。
- 转义/分段复用 `rich.formattedLines` 风格（HTML 转义、CJK 空格、保留段落/换行）。渲染前同时限制 rune 数与 HTML 字节（沿用 `maxRichBytes`/`maxRichChars` 思路）；超限截断并标注，不发送超限 Rich；C/B 样式与预算/截断逻辑保持一致。
- Rich 被 Telegram 拒绝（400 结构/体积）时降级为普通 `sendMessage`/`editMessageText` 文本：短原文为 `译文：` + 译文 + `原文：` + 原文，长原文为 译文 + `原文（<源语言>）：` + 原文（无法判定语言时 `原文：`）；清空键盘；不要卡在进度占位。
- 标题/description 建议：占位 Article title `翻译为中文`，description `发送后自动翻译为中文`；不显示正文预览以免泄露内容到 inline 列表截图。

### 5.2 失败样式
- Provider 全链失败、超时、校验失败、限流：编辑消息为固定可读错误，例如 `翻译失败，请稍后重试。`；保留可诊断 `#trace`（如 `#ABCD1234`），不包含 Provider 原文/key/URL/用户原文。
- 超长/空文本/截断：inline ≥256 字符返回 `文本超过 Telegram inline 256 字符上限，请缩短后重试；也可以私聊发送、转发消息，或回复某条消息发送 /fy 翻译。`（空 query 用用法提示，不静默截断）。私聊/群组 `/fy` 输入上限 text ≤4096 / caption ≤1024 rune，超限给简短提示；被回复消息无文本/caption 回复简短提示。
- 私聊/群组投递：翻译前按 `from.id` 通过共享 `fyLimiter` 限流（超限/Translator 不可用给简短脱敏 `sendMessage` 回复）；成功后先 `sendRich` 12% 占位（回复触发消息），完成后 `editChatRich` 写最终译文并清空键盘，rich 被拒（400）降级 `editChatText` 纯文本；翻译失败用固定错误 + `#trace`（不含原文/链接/key），消息级 `begin/end` 与 `update_id` 去重。
- 不返回纯色/占位图；失败不写翻译缓存。

## 6. 可观测性、隐私与安全

- 复用 `translate` 的 Provider attempt trace（`group_id/.../error_class/duration_ms/outcome/fallback`），不含原文/key；新增可选固定 stage 指标（`inline_text`）时只用固定 label。
- `logUpdateDetail` 只记录 query 长度；新代码不得把 `source`/`translation` 写入日志、trace detail、result id 或错误文案。
- `Translator` 缓存是进程内存（最多 500 条、按 trim 后文本键、重启清空）；自由文本会与推文翻译共享缓存，设计接受此行为并记录风险；不落盘。
- 限流计数为进程内存、有界淘汰；重启清空。
- 不暴露 Provider key；所有错误走现有分类/脱敏路径。

## 7. 测试与验收（issue #44）

### 7.1 Go 单测（`go/internal/telegram`、`go/internal/rich`、`go/internal/app`）
- 语法表：大小写、空白/换行、空 query/空 `fy`、`fyodor`（新行为自动翻译）、`fy -f`、`fy -T https://...`、无 `fy` 的 X 参数查询优先走卡片、长度 255/256/257、截断提示引导私聊/转发/`/fy` 且不调用 Translator；无前缀 chosen 成功与伪造 hash 拒绝；私聊文本/转发/caption 自动翻译（占位→编辑/样式 C/B/限流/失败/plain 降级/去重/X 查询仍走卡片/help 不翻译）；群组回复 `/fy`、`/fy@bot`、caption、空目标提示、非回复与 `/fy@other` 忽略。
- `handleInline`：立即 `answerInlineQuery`，断言 Translator 调用次数为 0；占位带临时键盘；`cache_time:0`/`is_personal:true`。
- `handleChosen`：正确解析源文本并调用 Translator 一次；短原文最终 `editMessageText` 为样式 C（`<p><b>译文</b></p>` + 译文 + `<hr/>` + `<p><b>原文</b></p>` + 原文），长原文为样式 B（`<details><summary>原文（<源语言>）</summary>`），清空键盘；成功无 #trace；原文=译文只显示一份；Rich 拒绝时降级纯文本（短 `译文：`/`原文：`，长 `原文（<源语言>）：`）。
- 翻译失败/超时/全链失败：固定错误、无原文/key、可选 #trace；不写缓存。
- 限流：per-user 超限不调用 Provider；重启/不同用户桶隔离；配置默认值测试。
- 队列隔离：分别填满 `chosen` 队列与 `fyTranslate` 队列，验证均不阻塞对方（`chosen` 2/32 满时 `fy` chosen 仍能通过 `queueFor` 路由并完成；`fyTranslate` 满时 X chosen 仍能入队/处理且 `fy` webhook 返回 503）；同时验证慢 `fy` 不阻塞 inline/fast 队列；翻译队列取消/240s deadline；revision 变更旧结果丢弃（复用 Translator 测试）。
- 回归：现有 X inline/链接/flags/chosen/callback/进度/去重测试全部保持通过；`telegram_test.go`、`progress_delivery_test.go`、`reply_comment_test.go`。

### 7.2 手工/真实客户端验收（线上或测试 bot）
- `@bot fy Hello world` 选中后按样式 C 展开译文与原文双标签；长原文选中后按样式 B 显示译文 + 折叠标题“原文（源语言）”（无法判定时为“原文”）；无卡片、无 #trace。
- 空 `fy`、256 字符截断、Provider 失败、限流提示、BotFather inline feedback 关闭时的行为符合文档。
- 检查 `/api/trace/{id}` 与日志无原文/key 泄漏。

### 7.3 命令
- `cd go && go test -count=1 ./internal/telegram ./internal/rich ./internal/app ./internal/translate`
- `go test -race -count=1 ./internal/telegram ./internal/trace`
- 全量门禁按 `docs/testing.md`：`npm run verify`（或 `SKIP_E2E=1 npm run verify` 仅显式跳过浏览器）。
- 文档同步：`docs/http-api.md`、`docs/architecture.md`、`docs/configuration.md`、`docs/testing.md`、`README.md`、`SPEC.md` 的“当前功能设计”状态标记为已实现行为。

## 8. 依赖、共享文件与后续 issue

- 本 issue 依赖 #43 设计文档定稿；无其他实现依赖。
- 共享文件/冲突点：
  - `go/internal/telegram/telegram.go`（建议新增 `fy.go`/`text_translate.go`，仅最小修改 handler 分发）；`telegram_test.go`/新测试文件。
  - `go/internal/rich/rich.go`（新增通用文本翻译渲染 helper，避免复用推文 BuildWith 造成耦合）。
  - `go/internal/app/workers.go`、`app.go`（`queueFor` 在 chosen 分支前置识别 `fy` 并直接路由到独立 `fyTranslate` 队列、配置注入）、`workers_test.go`。
  - `docs/architecture.md`、`docs/http-api.md`、`docs/configuration.md`、`docs/testing.md`、`README.md`、`SPEC.md`。
- 与 #45 的顺序：两者都触碰 `telegram.go`，仅按同文件修改顺序合并；#45 不复用本文文本翻译渲染/队列。
- 与 #46/#47/#48 无代码依赖，可并行；文档 PR 只改各自章节减少冲突。

## 9. 待 Owner 确认/可调参数
- 限流默认值（建议用户 6/min）与是否额外加全局上限；实现前可调整但必须可配置。
- `fy` 空文本/截断提示文案最终措辞（当前给出建议值）。
- 成功消息是否保留可见 `#trace`：本文按 Owner 决策采用成功不显示、失败显示；若后续改变需同步测试。
