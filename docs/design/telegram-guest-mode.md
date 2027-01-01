# Telegram Guest Mode 解析设计

> 状态：已实现（V1；Owner 决策 2026-12-21）。本文记录行为契约、能力开启/运维与验收矩阵。
> 范围：启用了 Guest Mode 的 bot 在非 secret 私聊/群/超级群被 `@username` 或回复其 guest 消息时，无需入群，由 bot 以 guest 身份直接返回与 inline 相同样式的 X 解析结果。V1 仅支持“回复一条纯文字消息且恰好一个受支持 X 链接，并且触发消息显式 @BOT”。
> 依赖：复用 #45 的 mention/链接/目标分类与固定错误文案（见 [telegram-reply-trigger.md](./telegram-reply-trigger.md)）；不改变 #45 member 路径，也不改变既有 inline/direct 路径。

## 1. 目标与非目标

### 1.1 目标
- 支持 `guest_message` 更新：bot 不在群/私聊时也能被 summon，按 Owner 的真实体验流程工作：先发一条 X 链接消息，再回复该消息并发送 `@ptxxbot`（仅 mention 文本），Bot 作为 guest 直接给出解析结果。
- 仅接受“触发消息显式 @BOT + 被回复消息是纯文字且恰好一个受支持 X 链接”的触发；复用 #45 的严格链接识别、目标校验与固定错误文案。
- 通过 `answerGuestQuery(guest_query_id, result)` **只回答一次**，取得 `SentGuestMessage.inline_message_id`；先发最小安全占位，再复用现有 `deliver(ctx, deliveryTarget{inlineMessageID,...})` 输出与 inline 完全相同的最终 X Rich 样式（进度、卡片、翻译、降级、失败 `#trace`）。
- 所有 guest 场景（支持、拒绝、失败、过期）禁止向 guest `chat.id` 调用 `sendMessage`/`sendRichMessage`/`sendPhoto`；拒绝路径不创建业务 trace、不调用 `Service`/`Upstream`/`Translator`/`Card`、不下载媒体。
- 保留 #45 member 路径；使用共享 `message:<chat.id>:<message_id>` 去重覆盖 member/guest 两种到达顺序，避免双回复。
- 使用独立有界 `guest` 队列（默认 2 workers / 32 容量，满由 webhook 返回 503），暴露队列深度与能力状态；启动时先以独立 `getMe` 预检 Guest Mode，未支持再通过 `setMySettings` 开启并复核，同时暴露 health/degraded 状态。Guest Mode 前提是 Bot 绑定 active 且未封禁的 Fragment 用户名，详见 §6。

### 1.2 非目标
- 不把直接 `@BOT <X link>` 作为 guest 解析入口（Owner 明确“不是把链接发给 Bot”）；guest 收到无回复或无效回复时统一返回固定错误；既有 member/direct 路径不被本文改动。
- 不扩展 `channel_post`、频道帖、跨聊天 `external_reply` 或任意平台链接解析；仅支持 #45 定义的 X 主机/路径。
- 不解析被回复目标或触发消息中的媒体/caption，不下载媒体，不删除用户消息，不写卡片/翻译/评论缓存。
- 不添加临时键盘；V1 的最终 X 样式没有回调按钮，因此不需要 `callback_query_mode`（如未来增加按钮，再按 §4.4 设计）。
- 不采用 ParseHubot 的 Pyrogram/MTProto raw 实现、无限平台/`caption` 解析、异常文本外露或无界流程（见 §7）。

## 2. 参考与现有实现证据

### 2.1 官方资料
- Telegram Guest Mode（MTProto 文档）：<https://core.telegram.org/api/bots/guest-mode>（非 secret 私聊/群/超级群可用，content protection 群除外；guest 消息通过 `guestchat_via_from` 标记）。
- `Update.guest_message`、`Message.guest_query_id`、`Message.guest_bot_caller_user`/`guest_bot_caller_chat`：<https://core.telegram.org/bots/api#update>、<https://core.telegram.org/bots/api#message>。
- `answerGuestQuery(guest_query_id, result: InlineQueryResult)` 返回 `SentGuestMessage`：<https://core.telegram.org/bots/api#answerguestquery>、<https://core.telegram.org/bots/api#sentguestmessage>。
- `getMe` 返回 `BotFullInfo`（含 `supports_guest_queries`）与 `setMySettings(supports_guest_queries)`：<https://core.telegram.org/bots/api#getme>、<https://core.telegram.org/bots/api#setmysettings>。
- `Message`/`CallbackQuery`/`editMessageText`/`editMessageMedia` 的 `inline_message_id` 与 `callback_query_mode` 契约：<https://core.telegram.org/bots/api#message>、<https://core.telegram.org/bots/api#callbackquery>、<https://core.telegram.org/bots/api#editmessagetext>、<https://core.telegram.org/bots/api#editmessagemedia>。
- 官方 Bot API 页面只列出 `guest_query_id`/`answerGuestQuery` 的字段与方法；单次回答、query 过期/失败语义需按实际 Telegram 行为验证（ParseHubot 注释称 `query_id` 单次有效、失败也消耗、提交后不可重试）。

### 2.2 当前实现（本仓库）
- 更新入口与分发：`go/internal/telegram/telegram.go` 的 `Handle` 在 `update_id` 去重后优先处理 `raw["guest_message"]`（`DisableGuestQueries` 时直接忽略）；guest 分支在 `ensureTrace`/`logUpdateDetail` 前完成分类与拒绝处理。`update_id` 去重与 guest/member 共享触发去重共同覆盖重试与双路径到达。
- 队列与 webhook：`go/internal/app/workers.go` 定义独立 `guest` 队列（2 workers / 32 容量）并在 `queueFor` 路由 `guest_message`；`app.go` 的 `updateKind`/webhook 按类型入队，满队列返回 503；`/api/health` 暴露 `guestQueue` 与 `telegramGuest`，`/metrics` 暴露 `xpost_guest_queue_depth`。
- Guest handler：`go/internal/telegram/guest.go` 复用 #45 的 mention/链接/目标分类与固定错误，实现共享触发去重、单次 `answerGuestQuery` 纯文本占位/固定错误、`deliver` inline 复用与 guest 禁止 chat-id 发送；`EnableGuestQueries`/`GuestQueriesSupported` 封装启动能力调用。
- 能力与健康：`go/internal/app/app.go` 的 `configureTelegram` 在 `SetWebhook` 成功后先以独立 `getMe` 预检 Guest Mode（true 直接 `enabled`），否则启用并复核，保存 `unknown/enabled/failed/disabled` 状态；Go 应用启动时 `telegram.go` 的 `SetWebhook` 默认包含 `guest_message`（opt-out 时省略），`scripts/deploy.mjs` 当前始终包含；最终订阅以 `getWebhookInfo` 为准。
- 审计与测试：`bot_audit.go` 对 `guest_query_id`/`answerGuestQuery`/`inline_message_id` 仅记 HMAC 指纹与分类；fake Bot API、触发/拒绝矩阵、单次 answer/过期、共享去重、能力启用/核对/opt-out 覆盖见 `guest_test.go`、`guest_enable_test.go` 与 `app/guest_enable_test.go`。

## 3. 触发语义与内容边界（V1）

### 3.1 `guest_message` 输入
- Telegram 在非 secret 私聊/群/超级群被 `@username` 或回复其 guest 消息时下发 `guest_message`；content protection 群不触发；bot 不需要是成员。
- 只处理 `raw["guest_message"]` 为 `Message` 的更新；必须有非空 `Message.guest_query_id`（String）且 `from.is_bot` 不是 true；缺失 `guest_query_id` 或 bot 自身更新直接忽略，不调用任何 Bot API。
- `guest_message.chat` 是 summon 发生的私聊/群/超级群；私聊/群/超级群都按相同触发规则处理。
- 可参考字段：`chat.type`、`from`、`sender_chat`、`text`/`entities`、`reply_to_message`、`external_reply`、`message_thread_id`、`media_group_id`、`guest_bot_caller_*`（Bot API 定义；真实 payload 形状需 smoke 核对）。
- `update_id` 仍由 `Handle` 去重（`telegram.go:284-291`）；跨 member/guest 的触发去重见 §5.1。

### 3.2 唯一支持的触发
以下条件必须全部满足才进入解析：
1. 触发消息是普通纯文本消息（无媒体/caption/媒体组/服务字段/转发/频道/匿名 `sender_chat`/`external_reply`/`via_bot`/`guest_bot_caller_user`/`guest_bot_caller_chat`/`rich_message`），且显式 `@BOT`（`mention`/`text_mention`/`bot_command` 后缀，大小写不敏感，复用 `mention.go:152+`；不硬编码 `@ptxxbot`）。
2. 存在同一聊天/线程的 `reply_to_message`；被回复目标必须是纯文字（`text` 非空、无 media/caption/media_group/转发/频道/匿名/服务/机器人/guest bot/`rich_message`），且恰好一个 #45 支持的 X 链接（`link.go:169`；支持的主机/路径/去重规则与 `telegram-reply-trigger.md` §4.2 完全一致）。
3. 被回复目标不是 bot 自己的 guest 消息（检查 `reply_to_message.from.is_bot`、`via_bot`、`guest_bot_caller_user`、`guest_bot_caller_chat`、`rich_message`，并拒绝 `reply_to_message.guest_query_id` 非空的目标），不解析其 HTML、不递归触发。
4. 触发消息 `sender_chat` 非空（匿名管理员/频道身份）时，V1 与 #45 保持一致：拒绝（固定错误），不进入解析；不新增匿名管理员解析路径。
5. 不支持直接 `@BOT <X link>`（无回复）：guest V1 返回固定错误，不作为 guest 解析入口；触发消息自身即使带 X 链接也不提取。

满足条件后，以被回复目标的链接构造 `deliveryTarget`：`kind`/`id`/`link` 来自 #45 的 `supportedXLink`；默认视图（含推文翻译），不解析触发消息的 `-f/-s/-t/-n/-p/-r`（guest 无 flags）。

### 3.3 消息类型矩阵与拒绝文本

| 对象 | 允许进入解析 | 拒绝（guest answer 固定错误） |
| --- | --- | --- |
| 触发消息本身 | 纯文本 + 显式 @BOT（mention/text_mention/bot_command 后缀） | 直接 `@BOT <link>`/无回复、无 @BOT（含仅回复 bot guest 消息）、空文本/仅空白、媒体/caption/caption_entities、媒体组、转发、频道、匿名 `sender_chat`、服务消息、`external_reply`、`via_bot`/`guest_bot_caller_user`/`guest_bot_caller_chat`、`rich_message` |
| 被回复目标 | 同一聊天/线程的 `reply_to_message`；纯文本；恰好一个受支持 X 链接 | 任意媒体（photo/video/animation/audio/voice/document/video_note/sticker/live_photo/paid_media/story/widget）；caption/caption_entities（即使含链接）；media_group_id 相册；poll/location/venue/contact/dice/checklist/game；空文本；0/多链接/不支持域/路径；forward_origin/forward_*/is_automatic_forward/sender_chat；服务字段；`external_reply`；`from.is_bot`/`via_bot`/`guest_bot_caller_user`/`guest_bot_caller_chat`/`rich_message`/guest 消息 |

- `guest_message` 更新自身 `from.is_bot=true` 或 `guest_query_id` 为空：忽略（§3.1）；触发消息/被回复目标带 bot、`via_bot`、`guest_bot_caller_*`、`rich_message` 或 guest 消息目标：固定错误。

- 拒绝路径使用唯一固定文案（与 #45 一致）：

> `暂不支持该消息。请回复一条包含单个 X 链接的纯文字消息，并 @我。`

- 固定错误通过 **`answerGuestQuery` 的纯文本 `InlineQueryResultArticle`** 返回（`input_message_content.message_text`，`link_preview_options.is_disabled=true`），不包含原文、链接、`#trace`；不 `sendMessage`/`sendRichMessage`/`sendPhoto` 到 guest `chat.id`。
- 每个有效 `guest_query_id` 只尝试一次 `answerGuestQuery`；拒绝路径不创建业务 trace、不写 trace 事件；不调用 `Service`/`Upstream`/`Translator`/`Card`/缓存/下载媒体。允许最小去重、队列/更新计数、传输层 Bot API 审计日志（见 §5）。
- `from.is_bot` 为 true、`guest_query_id` 为空、重复 update/已处理触发：忽略，不产生任何 guest answer。

### 3.4 与 #45 member 路径的关系
- #45 member 路径原样保留：`message` 的群/私聊回复触发（`telegram.go:293-303`、`reply_trigger.go:280-344`）、既有 inline/direct/help 路径不受影响。
- 共享触发去重覆盖两种到达顺序（见 §5.1）；真实 Telegram 在 bot 同时为群成员时是否同时推送 `message` 与 `guest_message` 需 smoke 核对；无论顺序只允许一个路径响应。
- 匿名 `sender_chat`、bot/guest bot 目标、固定错误文案、mention 识别与支持链接规则与 #45 对齐；不要在 guest 中另造一套宽松解析。

## 4. `answerGuestQuery`、占位与 `deliver` 流程

```mermaid
sequenceDiagram
  participant TG as Telegram
  participant W as /tg/webhook
  participant Q as guest queue (2/32)
  participant H as guest handler
  participant API as Bot API
  participant D as deliver / Service / Rich
  TG->>W: guest_message
  W->>Q: queueFor(guest_message)
  alt queue full
    W-->>TG: 503 BUSY
  else accepted
    Q->>H: Handle(guest_message)
    H->>H: classify before trace
    alt unsupported
      H->>API: answerGuestQuery(plain fixed error)
    else supported reply + one X link
      H->>API: answerGuestQuery(minimal plain placeholder)
      API-->>H: SentGuestMessage.inline_message_id
      H->>D: deliver(ctx, deliveryTarget{inlineMessageID,...})
      D->>API: editMessageText / editMessageMedia (inline_message_id)
    end
  end
```

### 4.1 单次回答与占位选择
- 只调用一次 `answerGuestQuery(guest_query_id, result)`；`result` 是**单个** `InlineQueryResult` 对象（不是 `answerInlineQuery` 的 `results` 数组），payload 无 `chat_id`、无 `reply_parameters`、无业务内容预览。
- **V1 占位采用最小纯文本 `InlineQueryResultArticle`**（安全优先）：`type:"article"`、静态/id 不泄露内容的 `id`、静态 title/description、`input_message_content.message_text` 为固定“正在解析…”文本、`link_preview_options.is_disabled=true`；不带 `rich_message`、不带临时 `reply_markup`。原因：guest query 只允许一次 answer，若首个 rich payload 被 Telegram 拒绝，无法安全地用同一 `guest_query_id` 再发一次 plain；纯文本占位把首次失败面降到最低。随后 `deliver` 的进度 runner 会通过 `editInlineRich` 更新为现有 Rich progress，并在最终输出完整 Rich 样式（`telegram.go:1150-1203,1663-1669`）。
- **失败不重试**：`answerGuestQuery` 返回错误/超时/400（query 过期或已消耗）时只记录日志/指标，不重发、不第二次 answer、不向 guest `chat.id` 发送任何消息；若响应无 `inline_message_id`，同样记录并结束。不能把 query 过期误当成可编辑错误。
- 单次 answer 成功后，`inline_message_id` 指向 guest 消息，后续可多次 `editMessageText`/`editMessageMedia`（Bot API `inline_message_id` 契约）；只有编辑阶段失败时才走 `deliver` 的 inline 失败降级，不再 answer。
- 拒绝路径同样只 answer 一次固定错误；不创建占位、不创建 trace、不调用解析服务。

### 4.2 `deliver` 复用与最终样式
- 成功占位后调用：
  `deliver(ctx, deliveryTarget{inlineMessageID: sent.InlineMessageID, kind: link.kind, id: link.id, link: link.link})`
  `chatID`/`messageID` 保持为空；目标没有 flags、comment、photo/refresh 扩展（默认视图）。
- 复用路径：
  - inline 进度：`telegram.go:1190-1203`（`editInlineRich`）；
  - 最终 Rich：`telegram.go:1063-1070`、`:1663-1669`（`editMessageText` + `rich_message` + `inline_message_id` + 空 `reply_markup`）；
  - 照片/卡片：`telegram.go:1671-1681`（`editMessageMedia` + `inline_message_id`；Bot API 对 inline 编辑允许已上传文件或 URL，禁止新上传，真实 smoke 覆盖卡片/相册）；
  - 失败：`telegram.go:1760-1785`（`failure` 走 `editInlineRich`，带现有源链接与 `#trace` 规则）；
  - 解析/翻译/上游/卡片完全复用 `Service`/`deliver`，最终 X Rich 样式与 inline 完全一致。
- `deliver` 的 `inlineMessageID` 分支会带空 `reply_markup`（`editInlineRich`/`editPhoto`），guest 无临时键盘，空 markup 无害；不单独调用 `editMessageReplyMarkup`（沿用 `telegram.go:1186-1200` 的并发编辑约束）。
- **guest 禁止 chat-id 发送**：`deliver` 的所有调用目标必须只有 `inlineMessageID`；不得调用 `deliverMessageQuery`（它会 `sendRich` 到 `chatID`，`telegram.go:780-830`）、`sendMessage`/`sendRichMessage`/`sendPhoto` 到 guest `chat.id`。即使 `deliver` 最终失败，也只能编辑已存在的 inline 消息，不可向 `guest chat.id` 补发。
- 追踪：拒绝/answer 失败不创建业务 trace；成功 answer 后由 `deliver` 的 `ensureTrace` 创建/绑定 trace，失败消息按现有格式带 `#trace`（不泄露原文/链接/裸 guest id）。`answerGuestQuery` 的传输审计只记方法/结果/指纹（见 §5.4）。

### 4.3 回调按钮
- V1 现有 X 最终样式没有回调按钮，所以 guest 流程不要求键盘/回调，也无需修改 `callback_query_mode`；`editInlineRich` 发送空 `reply_markup` 是清理/无键盘语义。
- 若未来给 guest 最终消息增加按钮：必须在 `setMySettings` 设置 `callback_query_mode="inline"`（或让 `handleCallback` 同时接受 `message`），因为现有 `handleCallback` 在缺少 `inline_message_id` 时直接忽略（`telegram.go:646-650`）；届时另加交互契约与测试，不纳入 V1。

## 5. 去重、队列、可观测性与安全

### 5.1 去重
- **共享触发去重**：在 guest/member 任何分支执行前，用 `message:<chat.id>:<message_id>` 作为触发键（复用现有 `handleMessage` 的 key，`telegram.go:752-757`，并让 `rejectUnsupportedReply` 的 `reply_trigger.go:323-328` 与其一致）；`guest_message` 与 `message` 无论谁先到，第二个被抑制，避免双回复。若 `chat.id`/`message_id` 缺失，退化为 `guest:<guest_query_id>`（不记录裸 id）。
- 继续保留 `Handle` 的 `update_id` 去重（`telegram.go:284-291`）；`guest_query_id` 另在 answer 前做过期/重复保护：同一 query id 只允许进入一次 `answerGuestQuery`。
- 拒绝路径的去重键与成功路径共享同一触发键；媒体组/重复 update 不重复 answer；去重只保存有界内存（沿用 `begin/end`，`telegram.go:1886-1918`）。

### 5.2 队列
- 新增独立有界 `guest` 队列，默认 **2 workers / 32 容量**（沿用 `workers.go:16-29` 的常量/配置风格，不与其他队列混用；满时 `queue.submit` 失败，`/tg/webhook` 返回 `503 BUSY` + `Retry-After: 1`，沿用 `app.go:1617-1622`）。
- `updateKind` 增加 `guest_message`（`app.go:1648-1655`）；`queueFor` 在 `chosen_inline_result` 等分支前/后明确将 `guest_message` 路由到 `guest` 队列（`workers.go:191-207`），不落入默认 `updates` 4/64，也不复用 `chosen`/`fyTranslate`/`fastUpdates`。
- worker 继承现有 `handleUpdate` 的 240s deadline 与 panic guard（`workers.go:94-125`）；`Handle` 中先做无 trace 分类，再对支持路径 `answerGuestQuery` 占位；answer 在 worker 内首先执行，后续 `deliver` 受同一 deadline 约束。
- `/api/health` 暴露 `guestQueue` 深度与 Guest Mode 能力状态 `telegramGuest`（`unknown`/`enabled`/`failed`/`disabled`）及降级原因 `telegram_guest_failed`/`telegram_guest_disabled`；`/metrics` 暴露 `xpost_guest_queue_depth`（固定 gauge）。

### 5.3 预 trace 分类与无处理契约
- `Handle` 的 `guest_message` 分支必须在 `ensureTrace`/`logUpdateDetail` 前完成 `from.is_bot`、`guest_query_id`、触发分类；拒绝路径只执行共享去重、传输日志与一次 `answerGuestQuery` 固定错误。
- 拒绝路径必须满足：Service/Upstream/Translator/Card/缓存/下载调用次数为 0；无 trace store 新条目；无媒体 `getFile`/下载；不写 `deliveries`/评论/卡片/翻译缓存；不删除用户消息。
- 允许：最小去重、队列/更新计数、Bot API 传输日志/审计（fingerprint，见 §5.4）；`answerGuestQuery` 的审计不算业务 trace。
- 支持路径在分类成功后才进入 trace/deliver；trace 只记录 kind/长度/error class 等摘要，不记录原文、链接、裸 `guest_query_id` 或 chat id。

### 5.4 限流、隐私与审计
- V1 不为 guest 解析新增独立 per-user 限流；webhook 队列 503、现有 queue/worker 边界与 Telegram 429 负责背压。未来如加配额，限流 actor 键：普通群用户/私聊用户 `from.id`；若将来允许匿名管理员则用 `sender_chat.id`（V1 拒绝匿名）；缺失时 fallback `chat.id`，并带 `user:`/`sender_chat:`/`chat:` 前缀，禁止沿用 `fy.go:102-109` 的 `"anonymous"` 合并桶。
- `TELEGRAM_BOT_USERNAME` 覆盖或 `getMe` 缓存用于 mention 匹配（见 #45）；不硬编码 `@ptxxbot`。匿名 `sender_chat` V1 拒绝，与 #45 的 `reply_trigger.go:166-180` 一致。
- `bot_audit.go:46-58` 的 `botTarget` 增加 `guest_query_id` 的 HMAC 指纹（如 `botFingerprint("guest", id, "")`），不记录裸 id；`botClassification` (`:128-152`) 增加 `answerGuestQuery` 分类（按 `result.input_message_content` 识别 placeholder/最终/错误文本），`botCall.finish` 在返回 `inline_message_id` 时更新指纹目标；日志只记固定摘要/结果，不记原文或第三方内容。
- 隐私：guest 不需要 bot 入群，但 content protection 群不会产生 guest 事件；真实客户端/隐私群/匿名管理员的边界只在 smoke 验证，不在单元中假装已测。

## 6. 能力开启、运维与文档

- **前提（Telegram 2026-12-05 起）**：Guest Mode 要求 Bot 绑定一个 active 且未封禁的 Fragment 用户名（在 fragment.com 获取/分配给 Bot，可能需要一次性费用）。绑定后可在 BotFather Mini App → Bot Settings → Guest Mode 开启，或启动时由 `getMe`/`setMySettings` 检测/启用。未绑定时 BotFather 与启动 `setMySettings` 会返回错误“Guest Mode requires an active, unbanned Fragment username assigned to this bot.”（生产 400 即此原因），`/api/health` 显示 `telegramGuest=failed` + degraded `telegram_guest_failed`（日志含脱敏 API description），但不影响 inline/member/其他功能且 `ready` 不变。绑定后需重启/重新部署触发启动检测（或在 BotFather 手动开启后重启）。替代方案：inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。不要绕过该前提。
- **开启**：`app.configureTelegram` 在 `SetWebhook` 成功后调用 `configureGuestQueries`（仅 token 存在且未 opt-out 时）。先执行 `GuestQueriesSupported(ctx)` 独立 `getMe` 预检：返回 `true` 时直接保存 `telegramGuest=enabled` 并结束，不调用 `setMySettings`（兼容已经通过 BotFather Mini App → Bot Settings → Guest Mode 开启的 bot）；返回 `false` 或 `getMe` 失败（失败先记告警）时，才经 `EnableGuestQueries(ctx)` 调用 `setMySettings({"supports_guest_queries": true})`（幂等；前提是 Bot 已绑定 active 且未封禁的 Fragment 用户名；BotFather Mini App → Bot Settings → Guest Mode 是官方入口，`setMySettings` 作为启动兜底）。`setMySettings` 失败记录告警（附脱敏错误摘要）并保存 `telegramGuest=failed` + degraded reason `telegram_guest_failed`，不阻塞既有 webhook、inline、member 或普通消息路径，也不改变 `ready`。
- **核对与失败日志**：`GuestQueriesSupported(ctx)` 以独立 `getMe`（`trace.WithoutRecorder`、5s 超时）读取 `BotFullInfo.supports_guest_queries`，不经 mention username 缓存，也不受 `TELEGRAM_BOT_USERNAME` 覆盖影响。预检失败后仍会尝试 `setMySettings`；`setMySettings` 成功后先置 `enabled` 并再次 `GuestQueriesSupported`：`true` 保持 enabled；`false` 保存 `telegramGuest=disabled` 并增加 degraded reason `telegram_guest_disabled`；再次 `getMe` 失败只写告警并保留 `enabled`（预检失败但 `setMySettings` 成功、随后 `getMe` 不可用时同样保持 `enabled`）。失败日志只记录脱敏摘要：Telegram API 错误记录 `api_error status=<status> description=<sanitized>`，其他错误记录 `outcome=<...>`；token、URL 被移除/替换，不记录裸 query id 或用户内容。若 `setMySettings` 返回 400（例如未绑定 Fragment 用户名）或失败，先在 fragment.com 获取/分配给 Bot 一个 active 且未封禁的 Fragment 用户名（可能一次性费用），然后在 BotFather Mini App → Bot Settings → Guest Mode 开启，或绑定后重启/重新部署触发启动 `getMe`/`setMySettings` 检测（手动开启后也需重启）；下次启动的 `getMe` 预检会直接识别并跳过 `setMySettings`。未绑定时可使用 inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。
- **opt-out**：`TELEGRAM_GUEST_QUERIES=0/false/off/no`（忽略大小写与空白）映射为 `app.Config.TelegramGuestDisabled`/`telegram.Config.DisableGuestQueries`；默认与零值保持开启。关闭时 `Handle` 忽略 `guest_message`、Go 应用启动的 `SetWebhook` 省略 `guest_message`、`configureTelegram` 跳过 `setMySettings`/`getMe`，health 为 `telegramGuest=disabled` 且不降级。
- **allowed_updates**：Go 应用启动的 `SetWebhook` 默认包含 `guest_message`，opt-out 时省略；`scripts/deploy.mjs` 当前始终包含 `guest_message`（不按 `TELEGRAM_GUEST_QUERIES` 省略），且部署脚本在 app 重启后也会 `setWebhook`，因此 opt-out 时最终订阅以 `getWebhookInfo` 为准（可能仍含 `guest_message`，但 `Handle` 会忽略 guest 更新）。保留 `drop_pending_updates=false` 语义，部署后核对 `getWebhookInfo.allowed_updates`。
- **部署与灰度**：handler/队列与能力开启在同一构建中，启动顺序固定为先 `SetWebhook` 成功，再独立 `getMe` 预检并按需 `setMySettings`，因此旧版本不会提前收到 `guest_message`。如需灰度，先设置 `TELEGRAM_GUEST_QUERIES=0` 部署关闭态（Go 应用启动会跳过启用；即使部署脚本仍写入 `guest_message`，`Handle` 也会忽略），确认 handler 可用后再移除该变量重启启用。
- **health/metrics**：`/api/health` 暴露 `telegramGuest`、`guestQueue` 与降级原因 `telegram_guest_failed`/`telegram_guest_disabled`；`ready` 仍只由卡片渲染器决定；`/metrics` 暴露 `xpost_guest_queue_depth`（固定 gauge）。
- **帮助/文档**：`helpText` 已说明群内回复纯文字单 X 链接消息并 @BOT（Guest Mode 需已开启且 Bot 已绑定 Fragment 用户名，开启时 Bot 无需入群）与固定错误，保留 member 私聊/群说明和 inline `fy` 帮助；README、SPEC、http-api、configuration、architecture、testing、docs/README 与本设计文档同步记录 Fragment 用户名前提、未绑定失败与替代方案、无需入群、content protection 限制、单次 answer 后编辑、固定错误、no-chat-send 与 `CHANGELOG.md` 用户更新说明。

## 7. ParseHubot 参考与不照搬项

参考 `github.com/z-mio/parse_hub_bot` 的 `plugins/parse/guest.py`（MIT，仅借鉴流程，不复制 Pyrogram/MTProto 代码）：<https://github.com/z-mio/parse_hub_bot/blob/main/plugins/parse/guest.py>。
- **可借鉴**：`call_guest_parse` 先校验 `message.guest_query_id`；`_GuestResponder.answer` 的 `self.answered` 单次回答 guard；提交前准备纯文本 fallback；`_resolve_query` 的“mention 后读 reply”顺序；`_GuestReporter` 不发送状态消息。
- **不照搬**：raw `messages.SetBotGuestChatResult`/Pyrogram 客户端（本实现走 Bot API HTTP `answerGuestQuery`）；任意平台解析；`message.text or message.caption` 接受 caption；无回复的直接链接也解析；一次提交最终媒体结果而不复用 `deliver`/现有 Rich 样式；`_error_result` 直接外露异常文本；无严格 X 单链接/媒体拒绝、无共享 dedup、无独立队列、无 trace/审计与限流边界。ParseHubot 的媒体预上传/张数上限也不照搬到现有 URL rich 渲染。

## 8. 测试与验收

### 8.1 Go / fake Bot API 单元与集成矩阵

fake 需扩展 `telegram_test.go:30-58`（或 `roundTripFake`）对 `answerGuestQuery` 返回 `{"ok":true,"result":{"inline_message_id":"guest-ms-1"}}`；`guest_message` fixture 至少含 `update_id`、`guest_query_id`、`chat`、`message_id`、`from`、`text`/`entities`、`reply_to_message`。参考 `reply_trigger_test.go:24-70,112-165,377-440` 的测试环境与 trace sink。

| 范围 | 必测断言 |
| --- | --- |
| 路由/队列 | `updateKind` 识别 `guest_message`；`queueFor` 路由到独立 `guest` 队列；满队列 webhook 返回 503（`app.go:1617-1622`）；health/metrics 含 guest 队列深度；member 队列不被占用。 |
| 触发成功 | 群/私聊 `guest_message` 显式 @BOT + 同聊天纯文本 `reply_to_message` 单个 status/article 链接 → `answerGuestQuery` 一次（单对象 `result`、纯文本最小安全占位 `message_text` + 禁用 preview、无 `chat_id`/无 rich 占位/无临时键盘）→ 用返回 `inline_message_id` 调 `editMessageText`/`editMessageMedia` 输出 Rich/卡片/相册/翻译；最终样式与 inline 一致，失败带 `#trace`。 |
| 触发拒绝 | 无回复、直接 `@BOT <link>`、仅 @BOT、无 @BOT（含仅回复 bot guest 消息）、空文本/空白、0/2 链接、不支持域/路径、媒体/caption/caption_entities/相册/投票/位置/转发/频道/匿名 `sender_chat`/服务/`external_reply`/目标或触发 `via_bot`/`guest_bot_caller_*`/`rich_message` → 一次 guest answer 固定常量（无链接/#trace、禁用 preview）；`from.is_bot` 自身 update 则忽略；断言 `sendMessage`/`sendRichMessage`/`sendPhoto` 调用 0、Service/Upstream/Translator/Card/下载 0、无 trace store 新条目、无缓存写入。 |
| 单次 answer/过期 | `answerGuestQuery` 400/超时/query 过期/无 `inline_message_id`：只调用 1 次，不重试、不二次 answer、不 fallback 到 `sendMessage`/`sendRichMessage`；仍无 guest chat 发送；更新重试由 `update_id` 去重。 |
| `deliver` inline 复用 | 目标只有 `inlineMessageID`；`editInlineRich`/`editPhoto` 接收 `inline_message_id` 且带空 `reply_markup`；占位后用现有进度/最终/失败降级；不调用 `deliverMessageQuery`、不调用 `sendMessage` 到 guest `chat.id`。 |
| 共享去重 | guest 先到/member 先到两种顺序均只响应一次；同一 `update_id`/`guest_query_id` 重复抑制；媒体组/重复 fixture 不重复 answer。 |
| member 回归 | #45 群/私聊回复触发、直接链接、flags、帮助、`repliedRichMessage`/`commentOnDelivery` 不再进入、拒绝路径固定错误与 0 trace 全部保持通过；`getMe`/`TELEGRAM_BOT_USERNAME` mention 识别回归。 |
| 能力/运维（#59/#63） | fake `getMe` 返回 `supports_guest_queries:true/false`；启动先 `getMe` 预检（true 跳过 `setMySettings`），否则 `setMySettings(supports_guest_queries:true)` 幂等并在成功后再次 `getMe` 核对；`setMySettings` 400/失败日志含脱敏 `status`/`description` 且不含 token/URL；失败不阻塞 webhook/inline/member，health 出现 guest degraded 状态；`TELEGRAM_GUEST_QUERIES=0` 跳过启用；`SetWebhook` payload `allowed_updates` 含 `guest_message`；`scripts/deploy.mjs` 同步；`bot_audit` 对 `answerGuestQuery`/guest query id 仅记指纹/分类，不含裸 id/原文。 |
| no chat send 总约束 | 对所有 guest 成功/拒绝/失败/过期测试，扫描 fake 的所有调用：不得存在 `sendMessage`/`sendRichMessage`/`sendPhoto` 且 payload 带 guest `chat.id`；允许的方法仅 `answerGuestQuery`、`editMessageText`、`editMessageMedia`（无按钮 V1）。 |

命令：
- `cd go && go test -count=1 ./internal/telegram ./internal/app ./internal/service ./internal/rich`
- `go test -race -count=1 ./internal/telegram ./internal/trace`
- 文档/脚本检查：`git diff --check`、`node --check scripts/deploy.mjs scripts/deploy-lib.mjs scripts/verify.mjs`；最终按 `docs/testing.md` 跑 `npm run verify`（Chrome/Edge 不可用时显式 `SKIP_E2E=1`，不可默认跳过）。

### 8.2 真实 Telegram smoke（需线上执行，不得用 fake 结果代替）
1. bot 不在目标群/超级群时，回复含单个 x.com/twitter.com status/article 链接的纯文本消息并发送 `@bot`（仅 mention）：收到 `guest_message`，先出现占位，再出现与 inline 相同的进度/最终 Rich；bot 无需入群。
2. bot 在群内且被同样 @：确认 `message`/`guest_message` 是否同时到达；两种顺序都只出现一次结果，member 路径不回归。
3. 私聊（非 secret）、普通群、超级群、content protection 群（不触发）、默认隐私模式/管理员/关闭隐私模式；匿名管理员 `sender_chat` 被拒绝且无解析。
4. 拒绝矩阵 smoke：直接 `@BOT <link>`、仅 @BOT、无链接、多链接、媒体/caption/相册/转发/频道/服务/机器人/机器人 guest 消息/自身 guest 消息回复 → 只出现固定错误，不出现 chat-id 误发送或私聊串话。
5. `answerGuestQuery` 过期/失败场景（等待过期/重复触发/网络失败）：不重试、不二次 answer、不向 `chat.id` fallback；观察日志/health/metrics。
6. 最终样式：图片/视频/GIF/相册/导出卡/翻译/`-f` 默认视图继承、长文章、失败 `#trace`；确认此前 Bot API 对 inline `editMessageText` rich 媒体限制不会破坏卡片/媒体（必要时用已上传 URL 或纯文本降级并记录）。
7. 能力：Bot 已绑定 active 且未封禁的 Fragment 用户名；BotFather Mini App → Bot Settings → Guest Mode 开关；`setMySettings({supports_guest_queries:true})` 幂等；`getMe` 返回 `supports_guest_queries`；webhook `getWebhookInfo.allowed_updates` 含 `guest_message`；绑定后重启/部署触发检测且仍生效；已有 webhook 迁移无丢失。
8. 回调：V1 无按钮；若未来加按钮，验证 `callback_query_mode=inline` 下 callback 带 `inline_message_id`；当前不把它算作 V1 验收。

## 9. 模块归属

- 契约与索引：本文档（行为契约/运维/验收）、[telegram-reply-trigger.md](./telegram-reply-trigger.md) 的 Guest Mode 交叉引用、`docs/README.md` 设计索引。
- handler 与队列：`go/internal/telegram/guest.go`（分类/单次 `answerGuestQuery`/能力方法）、`telegram.go`（`Handle`/`SetWebhook`/`helpText`）、`reply_trigger.go`/`mention.go`/`link.go`、`bot_audit.go`；`go/internal/app/workers.go`/`app.go`（独立 guest 队列、更新路由、health/config）。
- 能力与运维：`go/internal/telegram/guest.go` 的 `EnableGuestQueries`/`GuestQueriesSupported`、`go/internal/app/app.go` 的 `configureTelegram`/`health`、`scripts/deploy.mjs` 的 `allowed_updates`、`README.md`/`SPEC.md`/`docs/{http-api,configuration,testing,architecture,README}.md` 同步与 `CHANGELOG.md`。
- 与 #44/#45 的关系：只复用 #45 的 mention/链接/目标分类与固定文案，不改 member 路径；队列/health/metrics 模式参考 #44，但 guest 独立队列，不复用 `fyTranslate`/`chosen`/默认 `updates`。
- 与 #46–#48 无代码依赖。
