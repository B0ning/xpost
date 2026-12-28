# 配置、部署与运维

本文以当前唯一生产实现 **Go 服务（`go/`）** 为准。

## 环境变量

`internal/app`、`internal/upstream`、`internal/provider` 的时间类变量同时接受正整数（毫秒）和 Go duration 字符串（如 `25s`、`1500ms`）；空值、非法值或非正值回退默认值。`TRANSLATE_TIMEOUT` 同样支持毫秒整数或 duration 字符串，请使用正值。

### HTTP / 服务

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `PORT` | `3000` | 监听端口；`cmd/xpostd` 绑定 `:PORT`（本机用 `127.0.0.1:PORT` 访问），部署时由平台注入 |
| `BUILD` | `dev` | 构建号；仅允许字母/数字/`.`/`_`/`-` 且 ≤64 字符，非法值回退 `dev`；部署脚本注入打包内容哈希 `go-<12位>`，`BUILD_ID` 可覆盖 |
| `TRUSTED_PROXIES` | `127.0.0.0/8,::1/128` | 可信反向代理 IP/CIDR（逗号分隔）；仅 socket 对端属于此列表时解析 `X-Forwarded-For`（从右向左取首个不可信跳并校验/规范化 IP，非法头回退 socket）。直连部署不要加公网/网段；生产反代按实际代理网段配置，代理须清洗/追加 XFF |
| `VERSION` | `0.1.0` | `/api/version` 的 `version` 字段 |
| `PUBLIC_DIR` | 空 | 静态目录（需包含 `tweet.html`、`public/` 资源与 `admin/providers.html` 等管理页资源）；Docker 设为 `/app/public` |
| `PUBLIC_ASSET_BASE` | `TELEGRAM_PUBLIC_BASE`，再回退 `http://127.0.0.1:<PORT>` | 对外基址：Telegram 卡片/媒体 URL、OG 图、管理页/部署日志里的完整地址 |
| `TELEGRAM_PUBLIC_BASE` | 空（回退见上） | 公网基址；应用启动时用它设置 Telegram webhook |
| `CARD_TIMEOUT_MS` | `25000` | 单次 `/api/card/{id}` 请求的总墙钟预算（含槽位等待、解析/翻译、媒体抓取、渲染与编码） |
| `FONT_FILE` | `../assets/fonts/PingFangSC-Medium.ttf` | 卡片正文 Medium 字体；相对路径以进程工作目录为基准 |
| `FONT_FILE_SEMIBOLD` | `../assets/fonts/PingFangSC-Semibold.ttf` | 卡片用户名/标题 Semibold 字体 |
| `FONT_FILE_EMOJI` | `../assets/fonts/NotoEmoji-Regular.ttf` | 彩色 emoji 字体 |
| `FONT_FILE_FALLBACKS` | `../assets/fonts/NotoSansSC-Medium.ttf,../assets/fonts/NotoSansKR-Regular.ttf,../assets/fonts/NotoSansArabic-Regular.ttf,../assets/fonts/NotoSansThai-Regular.ttf,../assets/fonts/NotoSansDevanagari-Regular.ttf,../assets/fonts/NotoSansKannada-Regular.ttf,../assets/fonts/NotoEmoji-Regular.ttf` | 逗号分隔的多语言兜底字体链，设置后覆盖默认列表 |
| `IMAGE_PROXY_HOSTS` | `pbs.twimg.com,abs.twimg.com,video.twimg.com,twimg.com,i.ytimg.com` | 媒体代理允许的 HTTPS 主机，逗号分隔；匹配精确主机及其子域 |
| `LOG_LEVEL` | `info` | `debug`、`info`、`warn`/`warning`、`error` |
| `LOG_FORMAT` | `json` | 结构化 slog 输出格式：`json` 或 `text` |
| `TELEGRAM_BOT_TOKEN` | 空 | Bot token；缺失时 `POST /tg/webhook` 返回 `401`，应用不设置 webhook/不发送部署日志 |
| `TELEGRAM_BOT_USERNAME` | 未设置 | 可选 bot username 覆盖（可带 `@`，大小写不敏感）；未设置时通过 Bot API `getMe` 获取并进程内缓存，用于群/超级群显式 @BOT 与 `/start@bot`/`/help@bot` 识别 |
| `TELEGRAM_GUEST_QUERIES` | 未设置（开启） | Telegram Guest Mode 开关：`0`/`false`/`off`/`no`（忽略大小写/空白）关闭，其他值或未设置默认开启。关闭后忽略 guest 更新、跳过启动时的 `getMe` 预检/`setMySettings`/能力核对，`/api/health.telegramGuest` 为 `disabled` 且不降级；Go 应用启动的 `SetWebhook` 会省略 `guest_message`（部署脚本仍会写入订阅，最终以 `getWebhookInfo` 为准，guest 更新由 handler 忽略）。开启时启动在 webhook 成功后先独立 `getMe` 预检 `supports_guest_queries`（true 则直接 `enabled`，不调用 `setMySettings`）；否则调用 `setMySettings({"supports_guest_queries":true})` 并在成功后再次 `getMe` 核对；失败只告警并降级（日志记录脱敏后的 API status/description 或 outcome），不阻塞 webhook/inline/member。前提：Bot 必须绑定 active 且未封禁的 Fragment 用户名（在 fragment.com 获取/分配给 Bot，可能一次性费用），之后可在 BotFather Mini App → Bot Settings → Guest Mode 开启，或由启动 `getMe`/`setMySettings` 检测/启用；未绑定时 BotFather/setMySettings 返回错误，`/api/health.telegramGuest=failed` 且 degraded `telegram_guest_failed`（日志含脱敏 API description），不影响 inline/member/其他功能且 `ready` 不变；绑定后重启/重新部署触发启动检测（或手动开启后重启） |
| `TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN` | `6` | inline `fy` 文本翻译每 Telegram 用户（`from.id`）每分钟上限；`inline_query`/`chosen` 共享用户桶，超限不调用 Provider |
| `TELEGRAM_TEXT_TRANSLATE_WORKERS` | `2` | `fy` chosen 专用 `fyTranslate` 队列 worker 数 |
| `TELEGRAM_TEXT_TRANSLATE_QUEUE_LEN` | `32` | `fyTranslate` 队列容量；满时 `POST /tg/webhook` 返回 `503 BUSY`，不阻塞 inline/普通/chosen 队列 |
| `DEPLOY_LOG_CHAT` | 空 | 部署更新日志发送到的 Telegram chat ID；部署脚本设为 `946019147` |
| `DEPLOY_NOTES` | 空 | 本次部署更新说明；由部署脚本从 `CHANGELOG.md` 顶部 `## Unreleased` 段生成（超长按完整条目截断） |

Go 服务不读取 `HOST`/`NODE_ENV`，端口由 `PORT` 控制。

### 上游抓取

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `FXTWITTER_BASE` | `https://api.fxtwitter.com` | FxTwitter 主接口 |
| `VXTWITTER_BASE` | `https://api.vxtwitter.com` | vxTwitter 镜像；依次尝试 `/i/status/{id}`、`/2/status/{id}` |
| `FXTWITTER_FALLBACK_BASE` | `https://fxtwitter.dpdns.org` | FxTwitter 备用域 |
| `ARTICLE_MIRROR_BASE` | `https://meppp.com/` | 长文章反查用的搜索镜像页 |
| `TWITTER_FETCH_TIMEOUT` | `6000`（6s） | 单个上游镜像单次请求超时；5xx 自动重试一次 |
| `VX_FALLBACK_AFTER` | `900`（900ms） | 主接口等待多久后并发启动 vxTwitter hedge |
| `TWITTER_FETCH_BUDGET` | `10000`（10s） | 单次 `FetchStatus` 总预算，覆盖主/hedge/备用域/重试及 quote 补全 |
| `TWITTER_ARTICLE_BUDGET` | `15000`（15s） | `/api/tweet` 等入口解析文章 ID 的总预算，覆盖搜索、镜像和最多 4 个候选验证 |

抓取规则：主接口返回 404 立即结束；主接口非 404 失败时同时启动 Fx 备用域和 vxTwitter；超过 `VX_FALLBACK_AFTER` 仍无结果时启动 vxTwitter hedge；先成功者获胜并取消其它任务。实际发起的每个 HTTP 请求在 `Do` 前计入 trace 的 `attempts`。

### 翻译（Provider 分组回退链 + 旧兼容）

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `TRANSLATE_BASE` | `https://index-translate.bilibili.com/v1` | 旧翻译端点；Provider 存储未启用时作为兼容单 Provider，也在 Provider 文件不存在时用于引导默认配置 |
| `TRANSLATE_KEY` | `sk-index` | 旧翻译鉴权 key；同上 |
| `TRANSLATE_MODEL` | `Index-Translate-35B-A3B` | 旧翻译模型；同上 |
| `TRANSLATE_TIMEOUT` | `45000`（45s） | 旧翻译单次请求超时，同时用于引导默认 Provider 的 `timeout_ms` |

运行时行为：

- **Provider 存储启用时**（管理员口令已配置且 Provider store 成功打开）：`translate.Translator` 从当前不可变 Provider 快照解析回退链，按 `groups[]` 顺序展开启用分组，再按组内 `provider_ids[]` 顺序展开启用 Provider；重复引用的 Provider 只在首次出现时尝试一次；禁用分组/Provider 跳过。每次翻译请求从最新快照读取（配置热更新无需重启）。
- **单 Provider 容错/回退**：每个 Provider 最多 `max_attempts` 次尝试（默认 2、上限 5），单次超时取该 Provider `timeout_ms`（1000–120000ms）与请求剩余预算的较小值。HTTP 401/403 归类 `auth` 不重试；429 归类 `rate_limited`，有 `Retry-After` 时按该等待（缺失时用约 200/500ms + 0–100ms 抖动）重试；408/5xx 归类 `server_error`、网络错误 `network`、非法/非中文/空输出 `invalid_output`、非法响应 `invalid_response` 可重试；其它 4xx 为 `client_error` 不重试；超时/取消分别为 `timeout`/`canceled`。普通重试间隔约 200ms/500ms + 0–100ms 抖动，按总预算裁剪；旧兼容单 Provider 仅在输出校验失败时重试一次。
- **Provider 冷却**：失败后该 Provider 冷却 60s，429 按 `Retry-After` 限制在 30–300s（无效/缺失则 60s）；成功清除冷却。输出校验失败（`invalid_output`）属于内容问题，不触发冷却。链排序把健康 Provider 放在冷却中的 Provider 前面；若全部冷却仍按原顺序尝试一次，避免恢复中的 Provider 被饿死。配置快照 revision 变化时清空冷却状态。
- **错误与脱敏**：全链失败返回 `all_providers_failed` 及按组/Provider 汇总的尝试摘要（仅 error_class/次数，无 URL/key/原文）；调用方按普通翻译失败降级，不会得到上游原始响应。Provider 名、Trace/失败摘要与整链测试 `output` 均按快照密钥脱敏。
- **revision 热更新一致性**：Provider revision 变化时，`Translator` 清空翻译缓存与挂起翻译并取消旧 flight，旧 revision 结果不会缓存/返回；`Service` 清空 Full 缓存与文章翻译结果、取消旧 revision 的 Full flight，调用方自动回到新 revision 重取。旧 revision 的挂起结果不会串到新配置。
- **旧兼容路径**：未配置管理员口令或 Provider 存储打开失败时，`app` 不创建 `ProviderStore`，`translate.Translator` 使用 `TRANSLATE_BASE/KEY/MODEL/TIMEOUT` 组成单个兼容 Provider（`legacy-translate`，保留校验失败重试一次的旧行为）。legacy endpoint 在发请求前复用 Provider 的 HTTPS、凭据、query/fragment、私网开关和 resolved-IP 校验；不安全配置直接失败，不发送 API key。管理员已启用但加密文件不存在时，`provider.OpenFromEnv` 会用 `TRANSLATE_*` 引导初始 Provider/Group，随后以存储内容为准。
- **Inline `fy` 文本翻译**：`@bot fy <text>` 不调用 `ShouldTranslate`，chosen 后走独立 `fyTranslate` 队列并复用同一个 `Translator`（Provider 回退/冷却/缓存/revision 隔离/脱敏保持不变）；按 `from.id` 限流（inline 预览只检查、chosen 消费，避免输入过程反复预览耗尽额度），成功无导出卡/via/#trace，失败固定提示 + #trace；不把原文或译文写入日志/trace/result id。

当前验证口径：`/metrics` 会暴露 Provider 尝试/成功/失败/fallback/冷却跳过与按 `error_class` 的失败指标；`/admin/api/chain/test` 会以当前 Provider 快照执行真实链路测试。

### Provider 配置存储

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `PROVIDER_STORE_PATH` | `/data/providers.json` | 加密 Provider 配置文件路径；Cloady 部署必须在 `/data/` 持久卷内，部署脚本无自定义值时写入默认值 |
| `PROVIDER_CONFIG_KEY` | 无（secret） | 32 字节 base64 的 AES-256-GCM 密钥；缺失/非法时 store 初始化失败（应用仍启动、admin 显示 `STORE_KEY_MISSING`，Provider API/链路测试返回 503，翻译走旧兼容路径）。`--replace` 保留现有应用 secret，本地环境提供时会注入新应用 |
| `ALLOW_PRIVATE_AI_BASE` | 未设置 | `1` 或 `true` 时允许本地/私网 Provider 端点（http/https）；链路本地、组播、未指定地址始终拒绝 |

规则与限制：

- Provider 文件使用 AES-256-GCM 加密，原子写入并维护同目录 `.bak`；文件权限随部署卷管理，内容不写日志。
- 配置上限：20 个 Provider、10 个 Group、文档 ≤64 KiB；ID 为 1–64 位字母/数字/`_`/`-`；名称 1–100 字且唯一；模型 1–200 字；API key ≤4096 字节；`timeout_ms` 1000–120000；`max_attempts` 1–5；`temperature` 0–2。公网 Base URL 必须 HTTPS，禁止 userinfo/query/fragment，重定向最多 4 次且必须同源。
- 仅当管理员环境变量已设置时才会打开 Provider 存储。文件不存在时用旧 `TRANSLATE_BASE/KEY/MODEL/TIMEOUT` 引导出默认 Provider（ID `legacy-translate`、默认 Group `legacy`，`max_attempts=2`、`temperature=0.4`）；文件一旦存在，存储内容优先于 `TRANSLATE_*`。
- Provider 模型列表拉取（#46 API，#47 UI）：`POST /admin/api/providers/{id}/models` 读取已保存 Provider 的 BaseURL/APIKey，在服务端请求 OpenAI-compatible `<base_url>/models`；使用 `ALLOW_PRIVATE_AI_BASE` 等既有 SSRF/重定向策略，超时取 Provider `timeout_ms` 与内部 8s 上限的较小值，响应最多读取 1 MiB；不重试、不修改 ProviderStore schema/revision、不落盘、不写翻译缓存或模型缓存。与单 Provider 测试/整链测试共享 Admin 测试限流（10/IP/分钟、30 全局/分钟，本地限流 `429 RATE_LIMITED`/`rate_limit` + `Retry-After`）；上游 429 映射为本地 `502 MODELS_FETCH_FAILED` + `rate_limited`。
- Provider 翻译和模型列表请求使用经目标 DNS/IP 校验的直连 transport，不读取 `HTTP_PROXY`/`HTTPS_PROXY`；依赖环境代理出网的部署需为服务配置允许的直接出网路径。显式 `ALLOW_PRIVATE_AI_BASE=1` 仍仅放宽普通私网地址，link-local、组播、未指定及 IPv4-mapped IPv6 地址始终拒绝。

### AI Provider 管理页

- 地址：`<PUBLIC_BASE>/admin/providers`（文件 `public/admin/providers.html`，资源 `/admin/providers.css`、`/admin/providers.js`）。独立页面，不挂首页/解析页导航，`<meta name="robots" content="noindex,nofollow">`；页面响应带 `Cache-Control: no-cache`、`X-Robots-Tag: noindex, nofollow`、`X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer` 和管理页专用 CSP（`default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'`）。仅接受 GET/HEAD；资源文件同样带 `noindex,nofollow` 与 `no-cache`。页面本身可公开加载登录壳，但不含任何 Provider 数据；所有 `/admin/api/*` 读取、写入、测试与退出操作都需要管理员会话与 CSRF token。
- 未配置管理员环境变量 `ADMIN_PASSWORD` 时：管理页外壳仍可加载（200），但只显示登录壳和“管理功能未启用（未配置管理员口令）”提示，不含任何 Provider 数据；`/admin/api/*` 与除管理页/资源外的 `/admin/*` 返回 404，Provider 存储不会打开；翻译走旧 `TRANSLATE_*` 兼容路径。
- 登录：配置 `ADMIN_PASSWORD` 后通过页面登录（`POST /admin/api/login`，JSON 口令，会话 12 小时，Cookie `Path=/admin; HttpOnly; SameSite=Strict`，HTTPS 时 `Secure`）；单 IP 5 次/5 分钟、全局 20 次/5 分钟的登录限流，超限页面提示等待时间。页面不显示/不返回已保存 API Key：已配置显示“已配置/只写不读”，留空保留，输入新值替换，清除需点击明确的“清除已保存密钥”按钮。
- 页面功能：only-dark 语义 token/层级（保留 XPost 蓝，Read Frog clean-room 参考）PC 双栏（左侧分组/Provider 树与“当前生效顺序（草稿）”，右侧编辑/测试区）、手机单列与底部固定保存栏/≥44px 触控；Provider 编辑区分基本信息/连接/模型/高级/测试，含新增/编辑/复制/删除/启停；分组新增/编辑/删除/启停；分组排序与组内 Provider 排序均用上下按钮（不依赖拖拽）；`GET/PUT /admin/api/providers` 使用 ETag/`If-Match`/`expectedRevision`（保存冲突 412 时显示冲突横幅并提供“重新加载”）；退出登录会清空页面内存中的配置、模型列表与草稿。
- 模型拉取 UI：模型字段旁“拉取模型”按钮调用 `POST /admin/api/providers/{id}/models`，直接使用当前表单的 Base URL、未保存 API Key 与超时（缺省字段回退已保存值；新增 Provider 未保存也可用），不再要求先保存；状态含 idle/loading/error+重试/empty（`未返回模型`）+重试/success（可搜索列表选择并保留手动输入）；切换 Provider/重载/保存/退出/编辑连接字段会清空列表并丢弃旧响应；本地 429 按 `Retry-After` 提示，不展示密钥或上游正文。
- 测试：`POST /admin/api/providers/{id}/test` 使用当前表单草稿或已保存的 Base URL/API Key/Model/Timeout 发一次测试请求（未保存也可测试），页面显示通过/失败分类、延迟与模型及连接区行内状态，连接字段变更清除旧结果；不显示密钥或上游原始响应。`POST /admin/api/chain/test` 使用当前 Provider 快照按真实回退引擎执行整链测试，返回逐 attempt 的 group/provider、成功状态、延迟、脱敏 `category` 与 `errorClass`，页面显示整体结果、输出和逐 attempt 列表。测试使用隔离临时引擎，不写入翻译缓存或生产 Provider 冷却状态；Provider 存储不可用或未启用时返回持久化错误（未注入 ChainTester 时返回 `CHAIN_TESTER_UNAVAILABLE`），页面会给出友好提示；`PUBLIC_DIR` 缺少 `admin/providers.html` 时页面路由返回 404。错误摘要不包含密钥或上游原始响应。
- 部署完成消息（`DEPLOY_NOTES` 发送的更新日志）始终附带完整的 `<PUBLIC_BASE>/admin/providers` 地址；即使未配置 `ADMIN_PASSWORD` 也会保留该地址并注明“未配置管理员环境变量时返回 404”。注意 Go 的 `/api/health.deployLog` 仅暴露发送状态，不包含消息正文。

### 管理 API（`/admin/*`）

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ADMIN_PASSWORD` | 无 | 管理员密码（唯一来源）。为空或仅空白时管理页外壳可加载但 `/admin/api/*` 与其他 `/admin/*` 返回 404，且不会打开 Provider 存储；设置后可登录管理页并访问 API |

管理员密码、登录会话、CSRF、Origin 校验、限流、管理页和 Provider API 细节见 [http-api.md](./http-api.md#管理页与管理-apiadmin)。密码不会写入日志（已注册到日志脱敏器），也不提供内置默认值。

### 部署脚本（Cloady）

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CLOADY_TOKEN` | 无（必填） | Cloady personal API token，建议 `deploy` scope；也可放 `.cloady-token`（已忽略） |
| `CLOADY_API` | `https://cloady.com/api` | Cloady API 基址；必须是 HTTPS，且 origin 默认只能是 `https://cloady.com` |
| `CLOADY_API_ALLOWLIST` | 空 | 可选的逗号分隔 HTTPS origin allowlist，用于明确授权的自托管 Cloady API；不接受 HTTP、userinfo、query 或 fragment |
| `CLOADY_APP` | `xpost` | 应用名 |
| `CLOADY_ENV` | `production` | 环境 |
| `CLOADY_REGION` | `jpn1` | 区域；生产示例使用 `usw1` |
| `CLOADY_PORT` | `3000` | 应用端口；同时注入 `PORT` |
| `CLOADY_WORKSPACE` | 第一个 workspace | 工作区 slug |
| `CLOADY_CPU` | 现有值或 `1` | `scale.cpu` 单位是半 vCPU：`1` = 0.5 vCPU（免费层上限） |
| `CLOADY_MEMORY` | 现有值或 `1` | `scale.memory`（GB）；`>1` 需要 Cloady 支付方式，脚本会在删除旧应用前中止 |
| `CLOADY_PUBLIC_BASE` | 空（使用本次部署新端点） | `TELEGRAM_PUBLIC_BASE` 和 `PUBLIC_ASSET_BASE` 的覆盖值；应只在证书有效的稳定域名上设置 |
| `CLOADY_REPLACE` | 未设置 | `1` 等价于 `--replace` |
| `CLOADY_DRY_RUN` | 未设置 | `1` 等价于 `--dry-run`：只读打印迁移计划后退出 |
| `CLOADY_PROVIDER_BACKUP_FILE` | 空 | 显式指定本地加密 `providers.json` 备份（可带 `.bak`）用于新卷恢复 |
| `CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP` | 未设置 | `1` 或 `true` 时允许旧卷没有 Provider 文件并继续首次部署；默认 fail closed |
| `CLOADY_DROP_PENDING_UPDATES` | 未设置 | `1` 或 `true` 时设置 webhook 会丢弃待处理更新；默认 `false`，不丢更新 |
| `CLOADY_TG_LOG_CHAT` | `946019147` | 部署脚本发送负责人部署日志的 chat ID |
| `CLOADY_CHANGELOG` | 空 | `CHANGELOG.md` 顶部 `## Unreleased` 段为空时的内联更新说明后备 |
| `BUILD_ID` | 空 | 覆盖 Go 打包内容哈希构建号 |

部署打包只读取仓库内普通文件；符号链接、junction/reparse point、非普通文件和仓库外 realpath 会直接中止。ProviderStore 备份使用 HTTPS S3 endpoint，Cloady API 请求禁止跨 origin 重定向。

## Token 与密钥

- Cloady token 形如 `cldy_` + 48 位十六进制；只显示一次，勿提交仓库或打印到日志。
- `TELEGRAM_BOT_TOKEN`、`PROVIDER_CONFIG_KEY`、管理员密码均属于 secret；Go 日志会脱敏已注册 secret、`/bot<token>` URL 片段和 `Bearer ...`。
- Telegram webhook secret 不单独配置：由 `sha256(TELEGRAM_BOT_TOKEN)` 计算；`setWebhook` 与 Go webhook 校验使用同一算法。
- Provider API 对客户端只返回 `hasApiKey`，从不返回 `api_key`；校验错误会移除提交/已存 key。

## 部署

### 当前方式（Go，upload 来源需 `--replace`）

```bash
CLOADY_TOKEN=$(cat .cloady-token) \
CLOADY_APP=xpost CLOADY_PORT=3000 CLOADY_REGION=usw1 \
node scripts/deploy.mjs --replace
```

- 当前应用来源是 **upload**，更新必须 `--replace`；git 来源会自动原地 redeploy。变更操作前以 `data/deploy.lock/` 锁目录获取单写锁；已有锁一律阻塞，需确认没有部署进程后人工清理陈旧锁（旧版遗留锁可能是同名文件），避免两个替换流程竞态；失败退出时自动释放，且只清理本进程所有者文件。
- 打包内容：`Dockerfile`、`docker-compose.yml`、`go/`、`public/`（含 `public/admin/`）及 `assets/fonts/` 使用的字体；Go 入口 `/xpostd`，Docker 多阶段构建后为 distroless。
- 根 Dockerfile 固定设置 `PORT=3000`、`PUBLIC_DIR=/app/public`、两条 PingFang 路径、`FONT_FILE_EMOJI` 和 `FONT_FILE_FALLBACKS`；构建阶段创建归属 `65532:65532` 的 `/data` 并复制到 distroless nonroot 镜像；`docker-compose.yml` 声明 `xpost-provider-data:/data` 持久卷。应用启动（`NewFileStore`）会对 Provider store 父目录做临时文件写入校验，不可写时以 `ProviderStoreErr` 暴露，不会等到保存才失败。
- 部署脚本需要先在仓库根安装 Node 依赖（`npm install`，用于 `fflate` 等）；脚本注入 `PORT`、`BUILD`、`PUBLIC_DIR`、字体变量、`FONT_FILE_FALLBACKS`、`DEPLOY_LOG_CHAT`、`DEPLOY_NOTES`，随后写入 `TELEGRAM_PUBLIC_BASE`、`PUBLIC_ASSET_BASE`、`PROVIDER_STORE_PATH` 和 `TELEGRAM_BOT_TOKEN`（若本地提供；本地轮换 token 优先于旧应用变量，并用于后续 `setWebhook`/部署日志）。
- `--replace` 会保留已有应用的 provider 配置、Bot token、自定义域名及非契约变量（包含已有管理员密码变量），不重新申请证书；新端点先作为公网基址，重启后生效。
- 应用启动后发送的部署更新日志包含公网地址、完整的 `<PUBLIC_BASE>/admin/providers` 管理页地址与 build；未配置管理员环境变量时管理页地址后附“未配置管理员环境变量时返回 404”说明。

### Provider 持久卷迁移（`--replace`）

- 旧应用存在时，脚本先读取现有变量（secret 会 reveal）与自定义域名，并在删除前备份旧卷中的加密 `providers.json`/`.bak`。
- 旧应用的 `PROVIDER_STORE_PATH` 已有值时优先使用，否则用 `/data/providers.json`（不受本地新路径覆盖影响）；本地环境变量只决定重建后的新路径。
- 备份通过 Cloady 卷凭据（S3）读取，保存到本地 `data/provider-backups/<app>/`（已忽略、目录 0700、文件 0600、内容不打印）；新应用创建并等待 `/data` 持久卷就绪后恢复到新 `PROVIDER_STORE_PATH`，读回校验 sha256。
- 旧卷没有任何 Provider 文件时默认 fail closed、不删除旧应用；首次部署确认可设置 `CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP=1` 或提供 `CLOADY_PROVIDER_BACKUP_FILE`。
- 删除后创建/恢复失败时本地备份保留，可用 `CLOADY_PROVIDER_BACKUP_FILE=data/provider-backups/<app>/providers.json` 重新执行 `--replace`；部署锁在异常退出/信号时自动释放。
- 删除重建会清空容器内可重建缓存（翻译/推文/卡片等全在内存）；持久卷中的 Provider 配置与脚本恢复的数据保留。

### 部署流程与中止条件

1. 计算构建号（打包文件内容 sha256 前 12 位，`BUILD_ID` 可覆盖）。
2. 上传 zip；已有应用按来源决定原地部署或 `--replace` 删除重建。
3. 删除前读取变量/域名（并备份 Provider 卷）；创建新应用并等待运行（`/data` 持久卷就绪）。
4. 恢复 Provider 文件、写入 `PROVIDER_STORE_PATH`、`TELEGRAM_PUBLIC_BASE`、`PUBLIC_ASSET_BASE`、刷新本地 bot token；等待变量生效并重启 app，必要时再重启一次。
5. 恢复自定义域名（不申请证书）；设置 Telegram webhook（`allowed_updates` 为 `message, inline_query, callback_query, chosen_inline_result, guest_message`；部署脚本当前始终包含 `guest_message`，Go 应用启动的 `SetWebhook` 在 `TELEGRAM_GUEST_QUERIES` 关闭时省略它，最终以 `getWebhookInfo` 为准，默认不丢 pending updates），再轮询 `/api/version` 校验 `startedAt`/`build`。应用启动在 `SetWebhook` 成功后先以独立 `getMe` 预检 `supports_guest_queries`（true 则直接 `enabled`，不调用 `setMySettings`），未支持时再调用 `setMySettings({"supports_guest_queries": true})` 并在成功后再次 `getMe` 核对。Guest Mode 需 Bot 绑定 active 且未封禁的 Fragment 用户名（fragment.com 获取/分配给 Bot，可能一次性费用）；未绑定时 setMySettings/BotFather 返回错误并记录 telegramGuest=failed，但不阻塞部署；绑定后重启/重新部署触发启动检测（或手动开启后重启）。
6. 最终通过 Cloady 卷凭据读回校验 Provider 文件存在/可读/sha256 一致；发送/等待负责人部署日志（包含管理页完整地址）。

中止条件包括：缺少 `CLOADY_TOKEN`；upload 来源无 `--replace`；目标应用和本地均没有 `TELEGRAM_BOT_TOKEN`；内存 `>1`；`PROVIDER_STORE_PATH` 不在 `/data/` 内或旧卷没有匹配挂载导致无法确认备份安全；旧卷无 Provider 文件且未显式允许空备份；8 分钟内未 running；`build` 不匹配或 Provider 恢复/校验失败。

### 只读演练

```bash
CLOADY_TOKEN=$(cat .cloady-token) CLOADY_APP=xpost \
  CLOADY_PORT=3000 CLOADY_REGION=usw1 node scripts/deploy.mjs --replace --dry-run
```

只读查询 workspace、变量、卷与迁移计划，不上传、不删除、不创建资源；Provider 路径非法或缺少 compose 卷时退出 2。

### 部署后验证

```bash
curl -s https://<domain>/api/health
curl -s https://<domain>/api/version
```

- `/api/health`：`ok:true`（存活探针始终 200）、`ready`/`cardReady` 最终为 `true`、`degraded:false`；`telegramWebhook` 应无 `set failed` 且 `last_error=none`；`telegramGuest` 开启时应为 `enabled`（启动失败为 `failed` 并出现 `telegram_guest_failed`，例如 Bot 未绑定 active 且未封禁的 Fragment 用户名导致 setMySettings 400；`getMe.supports_guest_queries=false` 为 `disabled` 并出现 `telegram_guest_disabled`，显式关闭为 `disabled` 且不降级）；`deployLog` 为 `sent` 或 `skipped`；队列深度（含 `guestQueue`）正常。
- `/api/version`：`build` 与部署输出一致，`startedAt` 在最近一次重启后更新。
- `<PUBLIC_BASE>/admin/providers`：返回 200 登录壳（`noindex,nofollow`）；配置管理员口令后完成登录、Provider 列表与单 Provider 测试；未配置口令时页面提示未启用且 `/admin/api/*` 为 404；整链测试使用当前 Provider 快照执行回退链并返回逐 attempt 结果（Provider 存储未就绪时提示存储错误）。
- Telegram：

```bash
curl -s "https://api.telegram.org/bot<TELEGRAM_BOT_TOKEN>/getWebhookInfo"
```

确认 `url` 指向 `<publicBase>/tg/webhook`，`allowed_updates` 含 `inline_query`、`callback_query`、`chosen_inline_result`、`message`；若设置 `TELEGRAM_GUEST_QUERIES=0`，Go 应用启动的 `SetWebhook` 会省略 `guest_message`（部署脚本当前仍会写入，最终以实际 `getWebhookInfo` 为准）。也可直接调用 `getMe` 核对 `supports_guest_queries`。

## 运维

### 日志

- Go 使用 `log/slog` 单进程日志，stdout 每行一条 JSON（`LOG_FORMAT=text` 时文本）。`LOG_LEVEL` 控制级别。
- 带追踪上下文的日志包含 `trace_id`，与 Telegram 消息 footer 的 `#<8位追踪码>` 和 `/api/trace/{id}` 对应。
- HTTP 访问日志仅记录 `method`、`path`、`status`、`duration_ms`（仅 `/api/*` 和 `/tg/webhook`），不记录 query；Telegram 日志不记录正文/链接。
- 日志脱敏：已注册 secret（管理员密码、Provider key 等）、`/bot<token>` 片段和 `Bearer ...`；翻译 Provider 尝试日志只记录组/Provider 名、attempt、`error_class`/`error_detail`（如 `http_status=503`、`validation=not_chinese`、`invalid_response`、`timeout`、`canceled`、`network`）、耗时、outcome/fallback，不含正文或密钥；输出校验拒绝额外记录 `translate output rejected`（`code`/`source_runes`/`output_runes`/`han`/`need_han`/`urls`）及 `translate` 事件 `output_rejected`。`fy` 翻译失败/限流/编辑失败等日志与 trace 只带 `lane`/`reason`/`error_class` 等固定标签。管理页 Provider 保存/测试/模型拉取成功记录 `provider_id`/`revision`/`model_count`/`duration_ms`，草稿校验失败记录 `provider_id`/`code`/`category`/`problem_count`，均不含 Base URL 或 API key。

### 缓存与清理

| 目标 | 位置/操作 |
| --- | --- |
| 推文 Base/Full、翻译、文章反查、卡片/封面/链接面板、失败冷却、限流桶、Telegram 去重 | 全部进程内存；重启进程/重新部署即清空 |
| Provider 加密配置 | `PROVIDER_STORE_PATH`（默认 `/data/providers.json`，含 `.bak`）；重启保留，需通过备份/卷管理 |
| 本地部署记录 | `data/domains.json`、`data/provider-backups/<app>/`（均已忽略）；不属于服务运行缓存 |
| 浏览器脚本/样式 | HTML 中的 `__BUILD__` 占位符和静态 `no-cache` 响应；重新部署后自然刷新 |
| 导出卡（服务端） | 仅内存缓存（30 分钟 TTL），不落磁盘 |

### 常见故障

| 现象 | 排查 |
| --- | --- |
| Cloady `401`/`403` | token 过期/撤销，或 workspace 角色/scope 不足 |
| 线上 build 不匹配 | 上传包与本地源码不一致；检查 `BUILD_ID`、部署是否用了旧包/旧端点 |
| 机器人无回复 | `TELEGRAM_BOT_TOKEN`、`TELEGRAM_PUBLIC_BASE`、webhook secret、健康检查的 `telegramWebhook` 状态 |
| 群回复 @BOT 无反应（Bot 在群内） | 群/超级群回复必须显式 @BOT（且被回复消息须为纯文字并含恰好一个受支持 X 链接）；默认隐私模式仅接收明确命令/回复/提及，必要时将 bot 设为管理员或按 BotFather 关闭隐私模式并重新加群；确认 `TELEGRAM_BOT_USERNAME` 或 `getMe` 可用 |
| 群回复 @BOT 无反应（Bot 不在群内 / Guest Mode） | 前提：Bot 必须绑定 active 且未封禁的 Fragment 用户名（在 fragment.com 获取/分配给 Bot，可能一次性费用）；绑定后在 BotFather Mini App → Bot Settings → Guest Mode 开启，或重启/重新部署触发启动 `getMe`/`setMySettings` 检测（手动开启后也需重启）。未绑定时 BotFather 与启动 `setMySettings` 返回错误“Guest Mode requires an active, unbanned Fragment username assigned to this bot.”，`/api/health.telegramGuest=failed` 且 degraded 原因 `telegram_guest_failed`（日志含脱敏 API `status`/`description`），但不影响 inline/member/其他功能且 `ready` 不变。启动会先以独立 `getMe` 预检 `supports_guest_queries`（已开启时直接 `enabled`，不再调用 `setMySettings`），未开启才调用 `setMySettings` 并在成功后复核；查看 `/api/health.telegramGuest`（`enabled` 正常，`failed` 查看 `telegram_guest_failed` 与启动告警中的脱敏 API `status`/`description`，`disabled` 检查 `TELEGRAM_GUEST_QUERIES` 或 `getMe.supports_guest_queries`）。替代方案：inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。`getWebhookInfo.allowed_updates` 必须含 `guest_message`；内容保护（content protection）群不会产生 guest 事件；触发消息必须显式 @BOT，且被回复消息为同聊天纯文字并恰好一个受支持 X 链接；能力核对独立于 `TELEGRAM_BOT_USERNAME`；`answerGuestQuery` 过期/失败不会重试，也不会 fallback 到 `sendMessage` |
| chosen 后不编辑 | webhook `allowed_updates` 缺少 `chosen_inline_result`；查看 `/api/trace/{id}` 的 `bot.call` |
| 翻译走旧 `TRANSLATE_*` 而非管理页配置 | 未配置管理员口令或 `PROVIDER_CONFIG_KEY`/store 打开失败；查看 `/admin/api/session` 的 `persistence` 与 `/api/health` |
| 翻译全部失败（`all_providers_failed`） | 查看 `/api/trace/{id}` 中 `translate` 事件的 attempts/`error_class`/`error_detail`/fallback（`output_rejected` 显示校验拒绝的固定 `code` 与计数），或管理页“整链测试”；检查启用分组/Provider、密钥、Base URL、冷却与超时 |
| inline `fy`/X 选中后不编辑 | BotFather 开启 inline 模式（`/setinline`）与 inline feedback（`/setinlinefeedback`），否则收不到 `chosen_inline_result`；确认 `fyTranslate`/chosen 队列未满并查看 `/api/trace/{id}` |
| 配置保存后旧译文/旧 Full 仍出现 | 确认 Provider revision 已递增；设计上 revision 变更会清空/取消旧 flight，结果不缓存旧版本 |
| `/api/card` 404/502/503/504 | 404=推文不存在/不可见；502=渲染或上游失败；503=客户端取消；504=`CARD_TIMEOUT_MS` 预算耗尽或槽位等待超时；先看 `cardReady`/字体路径与日志 |
| `/api/tweet` 429 | `/api/tweet` 每 IP 令牌桶 60 桶、120/分钟；客户端按 `Retry-After` 退避；Go 没有全局关闭限流的开关 |
| `POST /api/card` 返回 404 | 公开卡片上传已关闭；卡片只由服务端 `/api/card/{id}` GET/HEAD 渲染 |
| 媒体代理 403/502/504 | 非 HTTPS 或主机不在 `IMAGE_PROXY_HOSTS`；上游失败/类型不符（502）；上游超时（504）；`Cache-Control: no-store` |
| `/admin/providers` 提示未启用 / API 404 | 未设置 `ADMIN_PASSWORD`；管理页外壳可加载但 `/admin/api/*` 返回 404；设置后需重启/重新部署 |
| `/admin/api/*` 返回 401/403/503 | 未登录/会话过期；CSRF/Origin 失败；Provider store 初始化错误（`STORE_KEY_MISSING`/`STORE_CORRUPT`）或保存/测试限流 429 |
| `/admin/api/providers/{id}/models` 失败 | 按错误 category 排查：`auth`（上游 401/403）、`rate_limited`（上游 429）、`timeout`（504，检查 Provider `timeout_ms`）、`network`（连接/重定向拒绝）、`invalid_response`（畸形 JSON/超 1 MiB）；确认已保存 BaseURL/APIKey、`ALLOW_PRIVATE_AI_BASE` 与 Provider 存在；本地限流 429 按 `Retry-After` 重试 |
| `/admin/providers` 返回 404 | `PUBLIC_DIR` 缺少 `admin/providers.html`（静态资源未随包上传） |
| 管理页保存后提示版本冲突 | 其他会话已写入新 revision；点击页面“重新加载”获取最新配置后重试 |

Telegram 运维前提：BotFather 开启 inline 模式（`/setinline`）与 inline feedback（`/setinlinefeedback`）；群/超级群回复触发必须显式 @BOT。Bot 在群内时默认隐私模式仅接收明确命令/回复/提及，必要时可将 bot 设为管理员或关闭隐私模式并重新加群；Bot 不在群内时需开启 Guest Mode（前提：Bot 必须绑定 active 且未封禁的 Fragment 用户名，在 fragment.com 获取/分配给 Bot，可能一次性费用；绑定后在 BotFather Mini App → Bot Settings → Guest Mode 开启，或启动时由 `getMe`/`setMySettings` 检测/启用，启动先独立 `getMe` 预检，已开启则跳过 `setMySettings`；未绑定时返回错误、`telegramGuest=failed`/`telegram_guest_failed`，不影响 inline/member/其他功能且 `ready` 不变；绑定后重启/重新部署触发检测），此时无需入群，但内容保护（content protection）群不会产生 guest 事件。替代方案：inline 模式（任意聊天 `@bot <X链接>` 选结果，无需入群）或把 Bot 拉进群并关闭隐私模式/设为管理员后用 member 回复触发。`TELEGRAM_GUEST_QUERIES=0/false/off/no` 可显式关闭 Guest Mode；`getMe` 能力核对不受 `TELEGRAM_BOT_USERNAME` 覆盖影响。

公网解析页 only-dark 改版（#48 已实现）不新增环境变量；详见 `docs/design/ui-read-frog-alignment.md` 与 `docs/testing.md`。

## Admin UI 设计（#47，已实现）

Admin 管理页无新增环境变量；only-dark 语义 token/样式、分区编辑、连接/模型内联反馈与模型拉取状态机、E2E 验收见 `docs/design/ui-read-frog-alignment.md`、`docs/design/provider-model-list.md` 与 `docs/testing.md`。

## 安全边界

- 媒体代理只允许 HTTPS 且主机在 `IMAGE_PROXY_HOSTS`（精确或子域）；重定向上限 4 次且必须保持 HTTPS 与白名单主机；图片最大 8 MiB、类型白名单（PNG/JPEG/GIF/WebP/AVIF）；失败返回 502/504 且 `no-store`，不返回占位图。
- 安全边界：`POST /api/card/{id}` 已关闭（禁止未鉴权写共享 Web/OG 缓存）；图片解码前统一限制单边 ≤20000、总像素 ≤32MP；`/api/health` 只输出脱敏摘要并带 `Cache-Control: no-store`；Provider 客户端拨号自行解析 DNS 并拒绝 loopback/private/link-local/multicast/IPv6 映射（`ALLOW_PRIVATE_AI_BASE=1` 仅放开私有/回环）；上游镜像仅允许同源重定向、JSON 类型与 8 MiB；`TRUSTED_PROXIES` 控制 XFF 信任。
- `/tg/webhook`：未配置 token 或 secret 不匹配返回 401；最多读取 1 MiB 请求体；队列满返回 503；更新在独立 worker 中执行并做 panic 捕获。
- `/admin/*`：管理员环境变量为空时 `/admin/providers` 只返回无数据的登录壳，`/admin/api/*` 与其他 `/admin/*` 返回 404；管理页不发公开导航入口，带 `noindex,nofollow`、`X-Frame-Options: DENY`、`nosniff`、Referrer-Policy 与 CSP。API 会话内存存储最多 32 个/12h；Cookie `Path=/admin`、`HttpOnly`、`SameSite=Strict`，HTTPS 时 `Secure`；写操作要求 CSRF header + 同源 Origin/Referer；API 响应带 `Cache-Control: no-store`、CSP、`nosniff`、`noindex`，不输出 CORS 头；请求体 ≤64 KiB。
- Provider 配置仅通过 `provider.ProviderStore` 访问；API 响应与页面不包含已保存 key；日志脱敏已注册密钥；管理页 E2E 检查浏览器 URL/请求/响应/页面文本/日志均不泄露 API key 或上游原始响应。翻译链每次请求使用 Provider 快照，旧 revision 挂起请求会被取消/丢弃，防止结果串版本。
- HTML/OG 输出均经过转义；静态文件限制在 `PUBLIC_DIR` 内；Telegram token/Provider key 仅通过环境变量或平台 secret 注入。
