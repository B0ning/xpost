# 回复 @BOT 触发 X 链接检测设计

> 状态：已实现（issue #45）；Owner 决策 2026-12-21。本文记录行为契约与验收矩阵。
> 范围：Telegram 群/超级群/私聊中，用户回复某条消息并 @BOT 触发 X 帖子解析；非支持内容固定错误与严格拦截。
> Guest Mode（bot 无需入群）已实现，见 [telegram-guest-mode.md](./telegram-guest-mode.md)；本文只定义 #45 member 路径，Guest Mode 复用本文 mention/受支持 X 链接/分类与固定文案，不改变本文行为。
> 依赖：设计文档 #43；与 #44 仅按同文件修改顺序合并；与 #46–#48 无代码依赖。

## 1. 目标与非目标

### 1.1 目标
- 用户回复某条消息并显式 `@bot`（群/超级群必须；私聊可省略）时，检测被回复消息中**恰好一个**当前支持的 X 链接。
- 命中受支持链接时，复用现有 `Service`/`deliver` 完整解析与推文翻译流程（导出卡、折叠区、进度、trace、降级链），不新造一套 X 解析。
- 非 X、空文本、多个链接、媒体/caption、相册、转发、频道、服务消息、机器人消息等作为回复触发或被回复目标时统一返回固定错误，**不进行任何解析/下载/上游/翻译/缓存/业务 trace**。
- 保留现有非机器人目标的直接消息 X 解析、flags 与队列行为；机器人富文本消息不再进入 `repliedRichMessage`/`commentOnDelivery`，按 §3.2/§4.3 触发范围处理。

### 1.2 非目标
- 不自动翻译任意普通文本（普通文本翻译只走 `fy`，见 `telegram-inline-fy.md`）；如后续要支持回复文本翻译，必须显式语法并另立设计。
- 不扩展 `channel_post`/频道帖更新；不支持跨聊天 `external_reply` 的完整解析。
- 机器人消息（含本 bot 已送达的富文本消息）统一按固定错误处理；不解析其 HTML、不删除用户消息。
- 不把固定错误做成带链接/trace/原文的诊断消息。

## 2. 参考与现有实现证据

- Telegram Bot API `Message`：`text`、`entities`、`caption`、`caption_entities`、`media_group_id`、`reply_to_message`、`external_reply`、`forward_origin`、`sender_chat`、`is_automatic_forward` 及媒体/服务字段；https://core.telegram.org/bots/api/types/message.md
- Telegram `MessageEntity`：`mention`、`text_mention`、`bot_command`、`url`、`text_link`，offset/length 使用 UTF-16 code units；https://core.telegram.org/bots/api/types/messageentity.md
- Bot FAQ（隐私模式接收范围）：默认隐私模式只收到明确命令、通过 bot 的 inline 消息、以及 implicitly/explicitly meant for this bot 的回复；bot 管理员/关闭隐私模式收到全部消息；https://core.telegram.org/bots/faq#what-messages-will-my-bot-get
- Bot Features Privacy Mode：默认开启；关闭后需重新加群；https://core.telegram.org/bots/features#privacy-mode
- `setWebhook.allowed_updates`：https://core.telegram.org/bots/api/methods/setwebhook.md
- 现有 webhook/队列：`go/internal/app/app.go:1565-1601`（1 MiB、立即 200、队列满 503）、`go/internal/app/workers.go:16-26,66-91,181-194`（普通 4/64、快速 4/64、chosen 2/32、240s deadline/panic guard）、`go/internal/app/app.go:1624-1630`（仅识别 4 类 update）。
- 现有 `allowed_updates`：Go 应用启动的 `SetWebhook` 默认与 `scripts/deploy.mjs` 均包含 `message, inline_query, callback_query, chosen_inline_result, guest_message`（`guest_message` 用于 Guest Mode；`TELEGRAM_GUEST_QUERIES` 关闭时 Go 应用启动的 `SetWebhook` 省略，部署脚本当前始终包含，最终订阅以 `getWebhookInfo` 为准）；仍不含 `channel_post`。
- 现有消息处理：`go/internal/telegram/telegram.go:740-835`（`from.is_bot` 忽略；`text`/`caption` 合并；`chat_id:message_id` 10 分钟去重；`/start`/`/help`；其余直接 `Resolve`）；`:838-847,853-918`（`repliedRichMessage`/`commentOnDelivery`，本设计在触发范围内对机器人消息改为统一固定错误）；`:972-981`（`isHelpCommand` 当前不匹配 `/start@bot`）；`:1997-2028`（去重实现）。
- 现有弱链接判断：`go/internal/telegram/telegram.go:1808-1812`（子串 `x.com/`/`twitter.com/`）、`go/internal/service/service.go:165-178`（`Resolve` 正则不校验主机）；本设计必须新增统一主机/路径校验，不直接复用。
- 现有 trace 提前创建：`go/internal/telegram/telegram.go:288-335`（`Handle` 先 `ensureTrace` + `logUpdateDetail`）；`go/internal/telegram/bot_audit.go:51-130`（Bot API 调用日志/审计）；`go/internal/trace/trace.go:178-195`（无 trace 时仍计 untraced seq）。

## 3. 触发语义（Owner 已拍板）

### 3.1 群/超级群
- **必须**显式 `@botusername`（通过 `entities` 的 `mention`/`text_mention` 或 bot_command 后缀识别）；不依赖硬编码 `@ptxxbot`。
- 未显式 @BOT 的消息不进入回复触发检测；如果消息本身含 X 链接/纯 ID，保持现有直接解析路径（向后兼容）。
- 带 @BOT 的回复若目标不支持：返回固定错误（见 §5）。

### 3.2 私聊
- 回复消息时可以**省略 @BOT**：被回复目标命中恰好一个受支持 X 链接纯文本时直接触发解析。
- 私聊回复（无论是否 @BOT）目标不支持（非 X/空/多链接/媒体/caption/转发/机器人等）：返回统一固定错误（符合 Owner“私聊可省略 @BOT、不支持统一固定错误”的决策）。
- 机器人消息（包括机器人已送达富文本消息、`rich_message` 字段）同样按不支持目标返回固定错误，不解析其 HTML。
- 私聊中 @BOT 但不是回复消息、也不是既有帮助/链接命令：忽略（不新增噪音提示）。

### 3.3 触发与优先级顺序
1. 忽略 `from.is_bot` 的 update。
2. 既有 `/start`/`/help`（含 `/start@bot`、`/help@bot`）返回说明。
3. 显式 @BOT 回复（群必须；私聊可选）：进入新回复检测（§4）；不支持 -> 固定错误。
4. 私聊无 @BOT 回复：若目标恰好一个受支持 X 链接 -> 解析；否则返回统一固定错误。
5. 非回复消息：保持现有直接链接/纯 ID 解析；不因本设计改变。
6. 私聊/群中非回复且无链接：忽略；仅作为回复触发或被回复目标的服务消息按 §4.3 统一固定错误，其他非回复 service update 忽略。

## 4. 内容分类与受支持链接

### 4.1 消息类型矩阵
| 对象 | 允许进入解析 | 拒绝（固定错误/不处理） |
| --- | --- | --- |
| 触发消息本身 | 纯文本，含 @BOT（群必须；私聊可省略）；可仅包含 mention | 带媒体字段、仅 caption/caption_entities、媒体组、服务消息、频道/匿名/转发触发 → 统一固定错误（见 §4.3） |
| 被回复目标 | 同一聊天/线程的 `reply_to_message`；纯文本（`text` 非空、无媒体/无 caption）；非转发/非频道/非匿名/非服务/非机器人消息；恰好一个受支持 X 链接 | 任意媒体：`photo/video/animation/audio/voice/document/video_note/sticker/live_photo/paid_media/story/widget`；`caption`/`caption_entities`（即使含 X 链接）；`media_group_id`（相册）；`poll/location/venue/contact/dice/checklist/game`；空文本/仅空白；无 X 链接/仅不支持域；多个 X 链接；`external_reply`；`forward_origin`/`sender_chat`/`is_automatic_forward`；`reply_to_message.from.is_bot`；服务字段；机器人富文本消息 |

- 媒体判定优先于文本；不要使用 `text` 为空就回退 `caption` 的旧逻辑处理回复触发（`telegram.go:754-757`）。
- 媒体组：Telegram 相册每条 item 是独立 `message`；若带 @BOT，按 `chat_id:media_group_id` 去重只回一次固定错误；绝不调用 `getFile`、下载媒体或请求媒体 URL。
- 触发消息自身带媒体/caption 且属于回复触发（@BOT 或私聊回复）：按不支持固定错误处理；非回复且无 @BOT 则忽略。

### 4.2 受支持 X 链接定义
新增统一提取器（建议新文件 `go/internal/telegram/link.go` 或共享包，不直接改旧 `looksLikeTweetLink` 语义）：
- 来源：`message.text` 中 URL + `message.entities` 中 `url`、`text_link`（`text_link.url`；`url` 实体按 UTF-16 offset/length 从 text 切片提取）。只检查被回复目标的 `text`，不检查媒体 caption。
- 主机：`x.com`、`www.x.com`、`mobile.x.com`、`twitter.com`、`www.twitter.com`、`mobile.twitter.com`（大小写不敏感；端口必须为空或 443；拒绝 userinfo/query 中的无关目标）。是否允许 `fxtwitter`/`vxtwitter` 等镜像域名由 Owner 后续确认；本版不纳入。
- 路径：`/<user>/status/<digits>`、`/i/status/<digits>`、`/i/article/<digits>`（仅保留现有 `Resolve` 可解析路径）；剥离 `?s=20` 等 tracking 参数用于内部解析，但来源链接保留用户原文/规范链接以现有 `sourceLink` 逻辑为准。
- 数量：**恰好 1 个受支持 X 链接**才解析；0 个、多个、仅不支持域均按不支持目标固定错误。相同链接重复出现按多个还是去重？建议按规范化 URL 去重后仍为 1 个才解析；不同链接直接拒绝。
- 解析结果：status 直接复用现有 `deliver`/`deliveryTarget`；article 复用现有 `Resolve`/article 流程；默认视图（含现有推文翻译），不解析触发消息里的 `-f/-s/-t/-n/-p/-r`（回复触发不带 flags；如需 flags 另设计）。
- 受支持链接解析失败（404/超时/上游失败）：走现有 `failure`/`deliver` 错误（带 trace 便于诊断），与“目标不受支持”的固定错误区分。

### 4.3 转发/频道/机器人/服务消息
- 被回复目标带 `forward_origin`、`is_automatic_forward`、`sender_chat`（匿名管理员/频道身份）或 `external_reply`：一律固定错误，不解析。
- 被回复目标 `from.is_bot`（包括本 bot 和其他 bot）或 `rich_message` 字段：统一固定错误，不解析、不处理。
- 作为回复触发或被回复目标的服务消息（`new_chat_members`/`left_chat_member`/`pinned_message` 等，含无文本/媒体者）：统一固定错误（不解析/不下载/不调用上游）；其他非回复 service update 忽略。
- 不扩展 `allowed_updates` 的 `channel_post`；频道帖本身不会进入当前 handler。

## 5. 固定错误与“无处理”契约

### 5.1 固定错误文案（Owner 决策：统一）
推荐实现为单一常量，所有不支持场景返回同一文案：

> `暂不支持该消息。请回复一条包含单个 X 链接的纯文字消息，并 @我。`

- 固定错误只使用上述单一常量；不为私聊另设文案，不因省略 @BOT 改变文案。
- 不包含用户原文、链接、媒体信息或 `#trace`；通过 `sendMessage` 回复触发消息，`link_preview_options.is_disabled=true`（现有 `sendMessageMode` 已禁用预览，`telegram.go:1727-1740`）。
- 固定错误只发送一次；同 update/message 重试靠最小去重抑制（允许）；媒体组只回一次。
- 受支持链接解析失败仍用现有失败消息（含链接/trace），不属于固定错误。

### 5.2 严格不处理与当前架构改造点
拒绝路径必须保证：
- 不调用 `Service.Resolve/Base/Full`、`Upstream`、`Translator`、`Card`、`Invalidate`、缓存写入、`deliveries`/评论状态、卡片缓存、翻译缓存。
- 不创建 `/api/trace/{id}` 业务 trace 条目（`ensureTrace` 不能在拒绝路径提前执行）；不写 trace 事件。
- 允许：最小 update/message 去重（有界内存，防止 webhook 重试/媒体组刷屏）、传输层日志、队列/更新计数；不发送进度占位、不删除用户消息、不下载媒体。

实现要求：
- `Handle` 目前在最前面 `ensureTrace`（`telegram.go:289`）并 `logUpdateDetail`（`:302`）；需要把消息分类预检放在 `ensureTrace` 前，或在 `Handle` 中先判断是否需要 trace，拒绝路径直接调用无 recorder 的轻量 `sendMessage`（`requestResult` 仍会写 Bot API 审计日志，这是允许的传输日志；如 Owner 要求连 Bot API 日志也无，则需增加 silent 发送模式并明确变更可观测性契约）。
- `handleMessage` 现有 `begin(messageKey)` 在分类前（`:761-766`）；保留最小去重，但拒绝路径不要写其他业务状态。
- `isHelpCommand` 修复 `/start@bot`/`/help@bot` 匹配，并更新 `helpText` 说明 member 私聊/群回复 @BOT、Guest Mode 与 `fy`。
- 新增 `getMe` 获取 bot username/id（可缓存于 `Handler`，启动/首次需要时调用；允许可选 `TELEGRAM_BOT_USERNAME` 覆盖用于测试/预览），不要硬编码 `@ptxxbot`。`mention`/`text_mention`/`bot_command` 统一经 UTF-16 entity 解析；命令后缀大小写不敏感。
- 消息解析必须检查媒体/服务/转发字段，不能只读 `text`/`caption`；建议新增纯函数 `classifyMessage` 返回 `{allowed, reason}`，单测覆盖矩阵。

## 6. 群隐私模式与运维文档

- 默认隐私模式下，群 bot 只收到明确命令/回复/提及（官方 FAQ/Features 引用见 §2）；本功能要求显式 @BOT 是必要的，不能假设 bot 能看到所有群消息。
- 真实群验收必须测试：默认隐私模式、bot 管理员、关闭隐私模式（需重新加群）；如果“回复别的用户消息 + @BOT”在特定客户端/隐私配置下未送达，文档给出操作说明（设为管理员或按 BotFather 关闭隐私模式并重新加群），但**不要求**默认关闭隐私。
- `allowed_updates` 在本版 member 路径不需要新增类别（`message` 已包含回复）；Guest Mode 额外订阅 `guest_message`（Go 应用启动的 `SetWebhook` 在 `TELEGRAM_GUEST_QUERIES` 关闭时省略，部署脚本当前始终包含，最终订阅以 `getWebhookInfo` 为准）；若未来支持频道需同时改 Go `SetWebhook` 和 `scripts/deploy.mjs`，本版不做。
- `README.md`、`SPEC.md`、`docs/configuration.md`、`docs/http-api.md`、`docs/testing.md` 同步记录用法、隐私前提与限制。

## 7. 测试与验收（issue #45）

### 7.1 Go 单测（`go/internal/telegram`、`go/internal/app`）
- Mention/username：`getMe` 缓存；`mention`/`text_mention`/`bot_command`（大小写/`@bot` 后缀）；假阳性（`@bot2`、URL/邮箱中的子串）；无 @BOT 群消息不触发。
- 触发矩阵 fixture（真实 Telegram Update 结构，放 `testdata/telegram/` 或测试内 map）：
  - 群 @BOT 回复纯文本 + 单个 status/article 链接 → 进入 `deliver`，进度/最终 Rich、导出卡、翻译；source link/footer 正确。
  - 群无 @BOT 回复同一目标 → 忽略；私聊无 @BOT 回复同一目标 → 解析；私聊显式 @BOT 不支持目标 → 固定错误；私聊无 @BOT 不支持目标 → 固定错误。
  - 0/2 个 X 链接、仅不支持域、仅纯文本、空文本、图片/视频/语音/文件/贴纸/投票/位置/caption（含 X 链接）/媒体组/转发/频道/匿名/作为回复触发或被回复目标的服务消息/`external_reply`/机器人消息/富文本消息 → 固定错误，断言 Service/Upstream/Translator/Card 调用次数为 0、无 trace store 新条目、无下载/缓存。
  - 媒体组多次 update 只回一次固定错误；同 `update_id`/message 重试去重。
  - 群内无 @BOT 回复机器人消息/已送达富文本 → 忽略，不发送固定错误；私聊无 @BOT，或群/私聊任意显式 @BOT 回复机器人消息/已送达富文本 → 固定错误，不解析 HTML、不调用 `repliedRichMessage`/`commentOnDelivery`。
  - 作为回复触发或被回复目标的服务消息 → 固定错误；其他非回复 service update → 忽略（不发送固定错误）。
- 队列/截止：拒绝路径快速完成；支持路径仍受 240s/队列满 503 约束；与 #44 共存时 `fy` inline/回复触发互不污染。
- 真实/线上 smoke：默认隐私群、管理员、关闭隐私；`/api/trace` 与日志无原文/key 泄漏。

### 7.2 命令
- `cd go && go test -count=1 ./internal/telegram ./internal/app ./internal/service ./internal/rich`
- `go test -race -count=1 ./internal/telegram ./internal/trace`
- 全量门禁按 `docs/testing.md`；真实 Telegram 无法本机直连时明确标注仅单元/fixture 验证，线上补 smoke。

## 8. 依赖、共享文件与后续 issue

- 依赖 #43 设计文档；与 #44 仅按同文件修改顺序合并（两者都改 `telegram.go`，可复用 handler 分发与测试工具；#45 不复用文本翻译渲染/队列）。与 #46（Admin API）、#47（Admin UI）、#48（公网 UI）无代码依赖。
- 共享文件：
  - `go/internal/telegram/telegram.go`（建议新增 `reply_trigger.go`/`mention.go`/`link.go` 减少冲突）、`telegram_test.go`/新测试 fixture。
  - `go/internal/app/app.go`/`workers.go`（仅在需要更新预检/队列/配置注入时）。
  - `go/internal/service/service.go`（仅如抽取统一链接解析 helper；不得改变现有 Resolve 兼容行为）。
  - `docs/architecture.md`、`docs/http-api.md`、`docs/configuration.md`、`docs/testing.md`、`README.md`、`SPEC.md`。
- 与 #44 的接口：仅共享 `telegram.go` handler 分发，不复用 `fy` 文本翻译队列/渲染；仅按同文件修改顺序合并。
- 与 #46–#48 独立，可并行；文档冲突由 #43 约定章节归属。
- Guest Mode：见 [telegram-guest-mode.md](./telegram-guest-mode.md)；复用本文 mention、受支持 X 链接与目标分类，但使用独立 guest handler/队列/单次 `answerGuestQuery`，不改变本文 #45 member 路径。

## 9. 待 Owner 确认/实现细节
- 受支持域名是否包含 `mobile.`/`www.`、是否允许镜像域名（本文建议仅 x.com/twitter.com 及 www/mobile；镜像不支持）。
- 多个相同链接去重后视为 1 个还是直接拒绝（本文建议规范化去重后恰好 1 个才解析）。
- 拒绝路径是否允许最小 update/message 去重与传输层日志（本文建议允许；业务 trace/缓存/上游禁止）。
- 是否对 @BOT 回复解析增加 per-user 限流（本文建议复用队列/Telegram 429；如需配额，使用 #44 的用户桶并在实现前确认默认值）。
