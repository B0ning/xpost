# 运维手册

## 授权诊断

1. 请用户从解析页复制诊断号，或从 Telegram 消息复制 `#` 后的追踪码，并附 UTC 时间、使用入口与可见症状。私下交给有该应用日志权限的维护者，或经授权访问同一日志源的 AI。不要提交正文、聊天身份、原始链接、凭据、continuation 或媒体句柄。
2. 在已授权的 Cloady 应用日志或其受控导出中，先选正确的环境、实例、时间窗和 build，再按 `trace_id` **精确等值**搜索（去掉显示用的 `#`）。可用 `request_id` 分出 quick 与 Full HTTP 调用、`operation_id` 定位后台工作。不要尝试用公开 HTTP 路由查询日志；诊断号本身不授予权限。
3. 下载日志仅进受控工作区。对已有授权的 JSONL 导出，可按结构化字段查询：

   ```bash
   jq -c --arg id "$TRACE_ID" 'select(.trace_id == $id or .parent_trace_id == $id) | {time,build,event,stage,outcome,error_code,status,duration_ms,trace_id,request_id,operation_id,call_id,parent_trace_id,media_link,media_result,media_attempts}' approved-logs.jsonl
   ```

   平台如果无法搜 JSON 字段，先在授权时间窗内导出，再执行上述筛选；不公开原始日志、不以用户内容检索。只在必要时分享脱敏的诊断结论。

### 事件矩阵与分流

| 结构化事件 / 阶段 | 优先查什么 | 常见解释或下一步 |
| --- | --- | --- |
| `http_request` / `parse_quick`、`parse_full` | `status`、`outcome`、`error_code`、`duration_ms`、`request_id` | quick `initial` 只是首屏；Full `PARSE_PARTIAL` 可在 HTTP 200 出现。499 为取消、504 为超时、404 为不存在或不可见、502 为上游失败；304 是条件请求命中，不是错误。 |
| `parse_enrichment` / `background_full` | `operation_id`、`outcome`、`error_code`、`trace_retention` | `skipped`/`BUSY` 表示后台没有容量；页面仍可请求 Full。成功终态可能只在 debug。 |
| `http_request` / 媒体 | `media_result`、`media_admitted`、`media_attempts`、`media_fallback`、`upstream_status`、`media_bytes` | 先看准入、上游和响应写入，再查可选 `parent_trace_id`/`media_link`。媒体有自己的 trace；没有关联不代表没播放或没请求，也不证明 CDN 行为。 |
| `http_request` / 卡片、管理、webhook 等 | `path` 路由模板、`status`、`error_code` | 503 `BUSY` 先看对应槽位/队列；卡片超时看渲染器就绪和媒体；管理请求诊断只在授权日志内。 |
| `http_request` / quick→Full continuation | `continuation_outcome`、`continuation_reason` | `rejected` 表示携带了无效、过期或签名不匹配的 continuation；不记录原始 token 或 URL。`continued` 表示 Full 复用了已校验的 quick trace。 |
| `trace_lineage` / `resolve` | `reason`、`outcome`、`trace_retention` | `binding_missing`/`actor_mismatch`/`target_mismatch`/`message_mismatch`/`comment_mismatch`/`expired` 等表示 callback/chosen 没有复用原 trace，而是建立新 trace；拒绝不会修改原绑定。 |
| `telegram_guest` / `reject`、`answer` | `reason`、`outcome`、`error_code`、`bot_result` | 拒绝只返回固定错误并保持一次性回答；`GUEST_ANSWER_FAILED` 表示拒绝提示未被 Telegram 接受，不能用重试补发。 |
| `telegram_api` / `bot_start`、`bot_finish` | 同 trace 下用 `call_id` 配对，检查 `method`、`kind`、`outcome` | 分开占位、进度、最终编辑与重试。超时、连接中断或没有终态，不能证明 Telegram 没收到，也不能推断客户端呈现顺序。 |
| `telegram_update` / `enqueue`、`dequeue`、`worker`、`queue` | `operation_id`、`queue`、`kind`、`queue_wait_ms`、`outcome`、`error_code` | 关联 webhook 已接受、队列等待、完成/忽略/重放/超时/取消/异常/停机丢弃；HTTP 200 只表示入队接受，不表示 Telegram 投递成功。 |
| `telegram_delivery` / `terminal`、`error_notice` | `trace_id`、`flags`、`variant`、`attempts`、`fallback`、`fallback_reason`、`error_notice`、`outcome`、`error_code` | `accepted` 表示 Bot API 编辑/发送被接受，`error_notified` 表示错误提示已确认，`delivery_unknown` 表示结果未确认，`superseded` 表示被更新投递取代；客户端最终是否显示仍不可由 Bot API 推断。 |
| `trace_event` / 上游、`translate` 等 | `stage`、`trace_retention`；另查结构化上游/Provider 安全摘要 | debug 镜像只给阶段，不输出私有 detail。上游 `attempts` 按实际请求计（含 hedge、备用、重试）；翻译按 `error_class`、安全 `error_detail`、回退与冷却判断，必要时在管理员界面跑整链测试。 |
| `release.*`（Node 发布工具） | `run_id`、`stage`、`build`、`outcome` | 与本机发布状态和线上产物身份核对；不要以健康探针或单条日志代替发布回执。 |
| `process.*` / `bind.finish`、`exit`、`shutdown.finish` | `error_class`、`addr`、`error` | 启动或退出失败会记录固定错误类与原因；`PROCESS_BIND_FAILED` 优先检查端口/地址，`PROCESS_SERVE_FAILED` 检查监听异常，`PROCESS_SHUTDOWN_FAILED` 检查组件关闭超时或错误。 |

Go stdout 默认结构化 JSON（`LOG_FORMAT` 可选 text，`LOG_LEVEL` 默认 info）。字段包括 `event`、`stage`；适用时含 `outcome`、`error_code`、`duration_ms` 和关联 ID。不是每条都有所有字段。服务器使用固定路由标签，不记录请求查询、私有正文或凭据；诊断中的凭据与敏感字段须脱敏。部分高频拒绝有分类型采样，debug 未开启也不会有对应事件；缺失日志不是行为发生或未发生的证明。请先核实日志窗口、级别、实例和轮转，再说明证据不足的边界。

进程内追踪最多保留最近 400 条，每条最多 128 个事件；覆盖或重启丢失，不能据此断言平台仍有历史。stdout 的平台留存、轮转和导出权限由当时的工作区配置决定，本项目不承诺 Cloady 保留期限。需要跨重启或跨事故复核时，经授权按组织留存策略及时导出必要结构化记录；不得将诊断源公开。

## 正式发布

- 只从审核合并后的 `origin/main` 发布，显式提供 `CLOADY_REVIEWED_COMMIT`，经私密执行环境注入 [Cloady 变量与凭据](configuration.md#部署脚本cloady)。运行 `node scripts/deploy.mjs --dry-run` 走同一套上线前检查、不改远端；计划确认后运行 `node scripts/deploy.mjs`。Dry-run 的成功不能代替实际发布时的提交授权和平台验收。
- 同一工作区、应用、环境、区域一次只允许一个写入者。发布锁、`pending.json`、`receipt.json` 与 Provider 备份位于 Git common-dir 下的 `xpost-release/<target>/`；保留这些记录，保护其访问权限。共享 worktree 使用同一锁；不同克隆或操作者仍需外部协调，不能靠本地锁互斥。发现未完成发布，先核对平台状态和记录，不删锁或回执后盲目重跑。
- upload 默认原地更新，保留当前应用及 Provider 卷；Git 来源须核对仓库和主分支。`--replace` 是显式重建，不是常规发布：仅当已核实上次成功提交、线上身份、精确可恢复的旧产物和卷备份，并确认没有其它写入者时才设置 `CLOADY_CONFIRM_SINGLE_WRITER=1`。现网没记录基线时，先从授权的发布证据独立核实上次成功提交，再显式提供 `CLOADY_LAST_RELEASE_COMMIT`；不要把当前 HEAD、当前日期或任意旧 tag 当基线。
- 对照部署预期，验收 `/api/version` 的 `deploymentId`、`build`、`artifactDigest`、`sourceCommit`；`startedAt` 只能说明进程启动时间，不能替代产物身份。检查 `/api/health` 的 `ready`/`cardReady`、`degradedReasons`、队列与 ProviderStore 安全摘要；启用 Provider 时核对 store 就绪、revision 与预期。健康接口不披露密钥。
- Cloady 正式发布须验收 `webhookManaged:true`。用 `/api/health.telegramHealth` 的 webhook/guest `state` 和 `sampledAt` 区分当前状态与尚未采样。托管模式下，脚本负责 `setWebhook` 和所需的 `setMySettings`；Go 启动及每分钟状态采样只做只读观察，HTTP 健康探针不会发 Telegram 配置调用。通过授权 Telegram 检查核对 webhook URL、待处理更新、错误、`allowed_updates` 与 Guest 能力；公开健康接口不返回原始 webhook URL。默认为保留待处理更新。显式禁用 Guest 时不因此降级；需要 Guest 时，Bot 必须已获分配 active、未封禁的 Fragment 用户名。自管模式的 Go 启动配置另见[环境变量](configuration.md#http--服务)。

### Provider 备份与手动回退

ProviderStore 持久数据是 `/data` 卷上的加密 `providers.json` 与可能存在的 `.bak`；文件、对应 `PROVIDER_CONFIG_KEY` 与旧产物缺一不可。原地发布不以备份覆盖现有卷。重建前保存并验证加密文件与摘要，恢复后核对持久卷及 ProviderStore 就绪。使用 `node scripts/deploy.mjs --verify-provider-backup`，从受保护环境提供 `CLOADY_PROVIDER_BACKUP_FILE`（指向加密文件；可有相邻 `.bak`）和对应 `PROVIDER_CONFIG_KEY`；不在命令历史、日志或票据中披露密钥或明文配置。
仅在平台卷明确报告备份对象不存在（HTTP 404）、且明确批准一次性原地发布时，可设置 `CLOADY_PRESERVE_PROVIDER_VOLUME_WITHOUT_BACKUP=1`：该例外只适用于 `update-in-place`，要求旧健康显示 `source=file`、`ready=true`、revision 和 providerCount 至少为 1，且平台明确返回对象不存在（HTTP 404）、没有任何备份对象；发布后必须保持 `ready/source=file`，revision 不低于旧值，且 `providerCount/configuredKeyCount` 与发布前精确一致。重建、Git 发布或健康信息不完整时始终拒绝；403、5xx、传输失败或响应损坏仍会阻断发布，必须先修复卷凭据或服务；该例外不替代离线备份，失败回退仍需旧产物与平台卷保留。

发布脚本**故意不自动回退**。失败时先区分上传、切换、配置、数据恢复、验收及通知阶段，核实运行中的产物和卷；通知失败不等于运行失败。停下其他写入者，从发布记录确认旧产物及备份与钥匙的配对，通过获授权的平台操作恢复精确旧产物；仅在确需恢复数据、确认没有活跃写入者时恢复已核验的加密备份。重新验收版本、健康、Webhook 与 ProviderStore，再处置未完成发布记录。无法核实旧产物或可读备份时停止，不试探性删除或重建应用。

### 私信追加与续跑

只有通过验收的 Node 发布流程发送负责人私信；正常的 Go 进程启动、滚动重启与健康探针都不会发更新。私信只报告相对上次成功提交的变更；远端基线键为 `XPOST_LAST_RELEASE_COMMIT`。`CLOADY_TG_LOG_CHAT` 指定经授权的私聊用户（不能是群或频道）；不在公开日志发布私信正文。

本地 pending 与 receipt、远端 `XPOST_RELEASE_NOTICE_STATE=<run_id>:pending|sent` 共同用于核对。若产物已验收而通知未完成，保持相同目标与私聊接收者，运行 `node scripts/deploy.mjs --resume-notice`，不要再部署一次。已确认发送的回执不会重发；若发送因超时/进程中断而结果未知，先到授权私聊按发布 ID 核对。确已发送，提供 `CLOADY_CONFIRMED_NOTICE_MESSAGE_ID`；仅在人工确认未发送时设 `CLOADY_CONFIRM_NOTICE_NOT_SENT=1`。无法确认则保持未决，不重发。
