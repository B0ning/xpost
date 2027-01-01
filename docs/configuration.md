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
| `PUBLIC_ASSET_BASE` | `TELEGRAM_PUBLIC_BASE`，再回退 `http://127.0.0.1:<PORT>` | 对外基址：Telegram 卡片/媒体 URL、OG 图与管理页的公网地址 |
| `TELEGRAM_PUBLIC_BASE` | 空（回退见上） | 公网基址；用于 webhook 公开地址；仅非托管模式由 Go 启动时设置 |
| `CARD_TIMEOUT_MS` | `25000` | 单次 `/api/card/{id}` 请求的总墙钟预算（含槽位等待、解析/翻译、媒体抓取、渲染与编码） |
| `FONT_FILE` | `../assets/fonts/PingFangSC-Medium.ttf` | 卡片正文 Medium 字体；相对路径以进程工作目录为基准 |
| `FONT_FILE_SEMIBOLD` | `../assets/fonts/PingFangSC-Semibold.ttf` | 卡片用户名/标题 Semibold 字体 |
| `FONT_FILE_EMOJI` | `../assets/fonts/NotoEmoji-Regular.ttf` | 彩色 emoji 字体 |
| `FONT_FILE_FALLBACKS` | `../assets/fonts/NotoSansSC-Medium.ttf,../assets/fonts/NotoSansKR-Regular.ttf,../assets/fonts/NotoSansArabic-Regular.ttf,../assets/fonts/NotoSansThai-Regular.ttf,../assets/fonts/NotoSansDevanagari-Regular.ttf,../assets/fonts/NotoSansKannada-Regular.ttf,../assets/fonts/NotoEmoji-Regular.ttf` | 逗号分隔的多语言兜底字体链，设置后覆盖默认列表 |
| `IMAGE_PROXY_HOSTS` | `pbs.twimg.com,abs.twimg.com,video.twimg.com,twimg.com,.twimg.com,i.ytimg.com` | 逗号分隔 HTTPS 媒体规则，含精确主机、显式子域后缀及可选路径前缀；详见 [媒体代理](http-api.md#媒体代理)。 |
| `LOG_LEVEL` | `info` | `debug`、`info`、`warn`/`warning`、`error` |
| `LOG_FORMAT` | `json` | 结构化 slog 输出格式：`json` 或 `text` |
| `TELEGRAM_BOT_TOKEN` | 空 | Bot token；缺失时 `POST /tg/webhook` 返回 `401`，应用不设置 webhook |
| `TELEGRAM_BOT_USERNAME` | 未设置 | 可选 bot username 覆盖（可带 `@`，大小写不敏感）；未设置时通过 Bot API `getMe` 获取并进程内缓存，用于群/超级群显式 @BOT 与 `/start@bot`/`/help@bot` 识别 |
| `TELEGRAM_WEBHOOK_MANAGED` | 未设置 | `1` 由发布脚本独占 Telegram 配置写操作；Go 只读采样。生产须验收 `webhookManaged:true`。 |
| `TELEGRAM_GUEST_QUERIES` | 开启 | `0`/`false`/`off`/`no`（忽略大小写/空白）禁用 Guest Mode：不订阅或处理 `guest_message`，不尝试开启能力，不因此降级。 |
| `TELEGRAM_TEXT_TRANSLATE_USER_PER_MIN` | `6` | inline `fy` 文本翻译每 Telegram 用户（`from.id`）每分钟上限；`inline_query`/`chosen` 共享用户桶，超限不调用 Provider |
| `TELEGRAM_PRIVATE_AUTO_TRANSLATE` | `1` | 设为 `0` 关闭私聊中无命令的普通文本/媒体 caption 自动翻译；显式 inline `fy`、群/私聊回复 `/fy` 和 X 链接解析仍启用 |
| `TELEGRAM_TEXT_TRANSLATE_WORKERS` | `2` | `fy` chosen 专用 `fyTranslate` 队列 worker 数 |
| `TELEGRAM_TEXT_TRANSLATE_QUEUE_LEN` | `32` | `fyTranslate` 队列容量；满时 `POST /tg/webhook` 返回 `503 BUSY`，不阻塞 inline/普通/chosen 队列 |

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

### Telegram 自动翻译的数据边界

私聊中直接发送、转发或媒体 caption 的普通文本会按当前 Provider 回退链发送给部署者配置的第三方翻译 Provider；inline `fy` 和回复 `/fy` 也使用同一链。各 Provider 的处理与留存按相应服务条款。X 链接、纯数字 ID 和带解析参数的消息优先走 X 解析，不会因为这个开关改成翻译。Provider 只收到待翻译文本和固定翻译提示，服务不会把 Telegram 聊天 ID、用户名、消息链接或原始更新作为翻译正文附加发送；翻译缓存、单飞结果、失败冷却和 trace 事件只保留在进程内存，重启清空。需要禁止私聊的隐式触发时设置 `TELEGRAM_PRIVATE_AUTO_TRANSLATE=0`；显式 `fy`、`/fy` 和 X 解析保持可用。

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
- **Inline `fy` 文本翻译**：`@bot fy <text>` 不调用 `ShouldTranslate`，chosen 后走独立 `fyTranslate` 队列并复用同一个 `Translator`（Provider 回退/冷却/缓存/revision 隔离/脱敏保持不变）；按 `from.id` 限流（inline 预览只检查、chosen 消费，避免输入过程反复预览耗尽额度），成功无导出卡/#trace，失败固定提示 + #trace；不把原文或译文写入日志/trace/result id。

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

### 管理 API（`/admin/*`）

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ADMIN_PASSWORD` | 无 | 管理员密码（唯一来源）。为空或仅空白时管理页外壳可加载但 `/admin/api/*` 与其他 `/admin/*` 返回 404，且不会打开 Provider 存储；设置后可登录管理页并访问 API |

管理员密码、登录会话、CSRF、Origin 校验、限流、管理页和 Provider API 细节见 [http-api.md](./http-api.md#管理页与管理-apiadmin)。密码不会写入日志（已注册到日志脱敏器），也不提供内置默认值。

### 部署脚本（Cloady）

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CLOADY_TOKEN` | 无（必填） | Cloady personal API token；通过受保护的执行环境注入。 |
| `CLOADY_API` | `https://cloady.com/api` | Cloady API 基址；必须是 HTTPS，且 origin 默认只能是 `https://cloady.com` |
| `CLOADY_API_ALLOWLIST` | 空 | 可选的逗号分隔 HTTPS origin allowlist，用于明确授权的自托管 Cloady API；不接受 HTTP、userinfo、query 或 fragment |
| `CLOADY_APP` | `xpost` | 应用名 |
| `CLOADY_ENV` | `production` | 环境 |
| `CLOADY_REGION` | `jpn1` | 区域；生产示例使用 `usw1` |
| `CLOADY_PORT` | `3000` | 应用端口；同时注入 `PORT` |
| `CLOADY_WORKSPACE` | 单一工作区时可省略 | 工作区 slug；多于一个时必须显式指定。 |
| `CLOADY_CPU` | 现有值或 `1` | `scale.cpu` 单位是半 vCPU：`1` = 0.5 vCPU（免费层上限） |
| `CLOADY_MEMORY` | 现有值或 `1` | `scale.memory`（GB）；`>1` 需要 Cloady 支付方式，脚本会在删除旧应用前中止 |
| `CLOADY_PUBLIC_BASE` | 空（使用本次部署新端点） | `TELEGRAM_PUBLIC_BASE` 和 `PUBLIC_ASSET_BASE` 的覆盖值；应只在证书有效的稳定域名上设置 |
| `CLOADY_REPLACE` | 未设置 | `1` 等价于 `--replace`；重建须显式 `CLOADY_CONFIRM_SINGLE_WRITER=1`。 |
| `CLOADY_REVIEWED_COMMIT` | 无 | 已审核合并到 `origin/main` 的待发布提交。 |
| `CLOADY_LAST_RELEASE_COMMIT` | 无 | 仅在旧应用没有 `XPOST_LAST_RELEASE_COMMIT` 时引导基线；先独立核实旧产物。 |
| `CLOADY_DRY_RUN` | 未设置 | `1` 等价于 `--dry-run`；走发布预检，不变更远端。 |
| `CLOADY_PROVIDER_BACKUP_FILE` | 空 | 显式指定本地加密 `providers.json` 备份（可带 `.bak`）用于新卷恢复 |
| `CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP` | 未设置 | `1` 或 `true` 时允许旧卷没有 Provider 文件并继续首次部署；默认 fail closed |
| `CLOADY_PRESERVE_PROVIDER_VOLUME_WITHOUT_BACKUP` | 未设置 | 仅显式 `1` 且平台对备份对象明确返回 404 时，允许 `update-in-place` 发布；要求旧健康 `ready=true`/`source=file`、revision 与 providerCount 至少为 1，部署后核对 revision 不降且 providerCount/configuredKeyCount 精确一致；403/5xx/传输失败仍拒绝，默认 fail closed |
| `CLOADY_DROP_PENDING_UPDATES` | 未设置 | `1` 或 `true` 时设置 webhook 会丢弃待处理更新；默认 `false`，不丢更新 |
| `CLOADY_TG_LOG_CHAT` | 无内置默认接收者 | 经授权且已允许 Bot 私信的 Telegram 用户 ID；不能是群或频道。 |
| `BUILD_ID` | 空 | 覆盖 Go 打包内容哈希构建号 |

部署打包只读取仓库内普通文件；符号链接、junction/reparse point、非普通文件和仓库外 realpath 会直接中止。ProviderStore 备份使用 HTTPS S3 endpoint，Cloady API 请求禁止跨 origin 重定向。

## Token 与密钥

- Cloady token 形如 `cldy_` + 48 位十六进制；只显示一次，勿提交仓库或打印到日志。
- `TELEGRAM_BOT_TOKEN`、`PROVIDER_CONFIG_KEY`、管理员密码均属于 secret；Go 日志会脱敏已注册 secret、`/bot<token>` URL 片段和 `Bearer ...`。
- Telegram webhook secret 不单独配置：由 `sha256(TELEGRAM_BOT_TOKEN)` 计算；`setWebhook` 与 Go webhook 校验使用同一算法。
- Provider API 对客户端只返回 `hasApiKey`，从不返回 `api_key`；校验错误会移除提交/已存 key。

## 部署

正式发布、只读预检、持久卷备份、手动回退与通知恢复见[运维手册](operations.md)。

## 运维

最近诊断、受权日志搜索与常见故障分流见[运维手册](operations.md)。缓存/并发边界见[架构](architecture.md#缓存与持久化)，公开状态码见 [HTTP API](http-api.md)。

## Admin UI 设计（#47，已实现）

Admin 管理页无新增环境变量；only-dark 语义 token/样式、分区编辑、连接/模型内联反馈与模型拉取状态机、E2E 验收见 `docs/design/ui-read-frog-alignment.md`、`docs/design/provider-model-list.md` 与 `docs/testing.md`。

## 安全边界

- 媒体代理只允许 HTTPS 且主机在 `IMAGE_PROXY_HOSTS`（精确或子域）；重定向上限 4 次且必须保持 HTTPS 与白名单主机；图片最大 8 MiB、类型白名单（PNG/JPEG/GIF/WebP/AVIF）；失败返回 502/504 且 `no-store`，不返回占位图。
- 安全边界：`POST /api/card/{id}` 已关闭（禁止未鉴权写共享 Web/OG 缓存）；图片解码前统一限制单边 ≤20000、总像素 ≤32MP；`/api/health` 只输出脱敏摘要并带 `Cache-Control: no-store`；Provider 客户端拨号自行解析 DNS 并拒绝 loopback/private/link-local/multicast/IPv6 映射（`ALLOW_PRIVATE_AI_BASE=1` 仅放开私有/回环）；上游镜像仅允许同源重定向、JSON 类型与 8 MiB；`TRUSTED_PROXIES` 控制 XFF 信任。
- `/tg/webhook`：未配置 token 或 secret 不匹配返回 401；最多读取 1 MiB 请求体；队列满返回 503；更新在独立 worker 中执行并做 panic 捕获。
- `/admin/*`：管理员环境变量为空时 `/admin/providers` 只返回无数据的登录壳，`/admin/api/*` 与其他 `/admin/*` 返回 404；管理页不发公开导航入口，带 `noindex,nofollow`、`X-Frame-Options: DENY`、`nosniff`、Referrer-Policy 与 CSP。API 会话内存存储最多 32 个/12h；Cookie `Path=/admin`、`HttpOnly`、`SameSite=Strict`，HTTPS 时 `Secure`；写操作要求 CSRF header + 同源 Origin/Referer；API 响应带 `Cache-Control: no-store`、CSP、`nosniff`、`noindex`，不输出 CORS 头；请求体 ≤64 KiB。
- Provider 配置仅通过 `provider.ProviderStore` 访问；API 响应与页面不包含已保存 key；日志脱敏已注册密钥；管理页 E2E 检查浏览器 URL/请求/响应/页面文本/日志均不泄露 API key 或上游原始响应。翻译链每次请求使用 Provider 快照，旧 revision 挂起请求会被取消/丢弃，防止结果串版本。
- HTML/OG 输出均经过转义；静态文件限制在 `PUBLIC_DIR` 内；Telegram token/Provider key 仅通过环境变量或平台 secret 注入。
