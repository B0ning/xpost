# 配置、部署与运维

## 环境变量

### HTTP / 服务

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `PORT` | `8787` | 监听端口；部署时由平台注入 |
| `HOST` | `127.0.0.1` | 本地默认仅回环；部署设 `0.0.0.0` |
| `NODE_ENV` | 未设置 | `production` 时禁用 localhost 媒体代理白名单 |
| `BUILD_ID` | 源码哈希 | 覆盖构建 ID；正常不需要设置 |
| `RATE_LIMIT_TWEET` | `60` | `/api/tweet` 每分钟上限 |
| `RATE_LIMIT_DISABLED` | 未设置 | `1` 关闭所有限流（测试用） |
| `FULL_TIMEOUT_MS` | `2500` | 当前代码保留但未使用（历史遗留） |
| `BOT_FULL_TIMEOUT_MS` | `8000` | 机器人 HTML 请求等待完整数据的预算；卡片最多额外等 1.2s |
| `CARD_TIMEOUT_MS` | `25000` | 服务端卡片渲染总预算 |
| `CARD_FAILURE_TTL_MS` | `5000` | 卡片失败后的短期冷却 |
| `IMAGE_FETCH_TIMEOUT` | `8000` | `/api/img` 单次上游抓取超时 |

### 上游

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `FXTWITTER_BASE` | `https://api.fxtwitter.com` | FxTwitter 主接口 |
| `VXTWITTER_BASE` | `https://api.vxtwitter.com` | vxTwitter 兜底 |
| `FXTWITTER_FALLBACK_BASE` | `https://fxtwitter.dpdns.org` | FxTwitter 备用域 |
| `TWITTER_FETCH_TIMEOUT` | `6000` | 单个上游镜像请求超时（ms） |
| `VX_FALLBACK_AFTER` | `900` | 主接口等待多久后并发启动 vx hedge（ms） |
| `TWITTER_FETCH_BUDGET` | `10000` | 单次 `FetchStatus` 总预算，含 hedge/备用域/重试（ms） |
| `TWITTER_ARTICLE_BUDGET` | `15000` | 文章反查（搜索/镜像/候选验证）总预算（ms） |
| `TRANSLATE_BASE` | `https://index-translate.bilibili.com/v1` | OpenAI 兼容翻译端点 |
| `TRANSLATE_KEY` | `sk-index` | 翻译鉴权 |
| `TRANSLATE_MODEL` | `Index-Translate-35B-A3B` | 翻译模型；可选 `Index-Nailong-9B`、`Index-Translate-9B` 等 |
| `TRANSLATE_TIMEOUT` | `25000` | 翻译请求超时（ms） |

### Telegram

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `TELEGRAM_BOT_TOKEN` | 空 | Bot token；缺失时 webhook 返回 401、不启动 bot |
| `TELEGRAM_PUBLIC_BASE` | 空 | Telegram 消息里的公网基址；用于卡 URL 和 webhook 设置 |
| `PUBLIC_ASSET_BASE` | `TELEGRAM_PUBLIC_BASE` | 覆盖卡片/媒体基址；适合 CDN 或独立域名 |
| `IMGBB_API_KEY` | 空 | 导出图上传 ImgBB 的 key；缺失时回退 Uguu/Catbox |

### Provider 配置存储

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `PROVIDER_STORE_PATH` | `/data/providers.json` | AI Provider 加密配置文件路径；必须位于 `docker-compose.yml` 声明的 `/data` 持久卷内。部署脚本在无自定义值时写入该默认值 |
| `PROVIDER_CONFIG_KEY` | 无（secret） | Provider 文件 AES-256-GCM 密钥，32 字节 base64；现有应用的该变量会作为 secret 保留，本地环境提供时会注入为新应用的 secret（不打印） |
| `ALLOW_PRIVATE_AI_BASE` | 未设置 | `1` 或 `true` 时允许本地/私网 OpenAI 兼容端点（链路本地仍拒绝） |
| `ADMIN_PASSWORD` | 空 | 管理员口令；未设置或空白时 `/admin/api/*` 与除管理页外壳外的 `/admin/*` 全部返回 404。设置后可登录独立管理页 |

### AI Provider 管理页

- 地址：`<PUBLIC_BASE>/admin/providers`（独立页面，不挂解析页/首页导航，`<meta name="robots" content="noindex,nofollow">`）。页面本身可公开加载登录壳，但不含任何 Provider 数据；所有 `/admin/api/*` 读取、写入、测试与退出操作都需要管理员会话与 CSRF token。
- 登录：`POST /admin/api/login`（JSON 口令，会话 12 小时，Cookie `Path=/admin; HttpOnly; SameSite=Strict`）；单 IP 5 次/5 分钟、全局 20 次/5 分钟的登录限流，超限返回 429 与 `Retry-After`。未配置 `ADMIN_PASSWORD` 时页面显示未启用提示，API 返回 404。
- Provider/分组：按整份配置 GET/PUT `/admin/api/providers`（ETag / `If-Match` / `expectedRevision` 冲突检测），页面支持 Provider 新增/编辑/复制/删除/启停、分组 CRUD、组内与分组排序（PC 与手机均提供上下按钮）；密钥只写不读，已配置显示“已配置”，留空保留，替换写入新值，清除需明确点击清除按钮。
- 测试：`POST /admin/api/providers/{id}/test` 使用已保存 Provider 配置；`POST /admin/api/chain/test` 使用当前 Provider 快照按整链回退引擎执行测试并返回逐 attempt 脱敏摘要（见下节）；Provider 存储不可用或未启用时返回持久化错误（未注入 ChainTester 时返回 `CHAIN_TESTER_UNAVAILABLE`），页面会给出友好提示。错误摘要不包含密钥或上游原始响应。
- 部署完成消息（`DEPLOY_NOTES` 发送的更新日志）会附带完整的 `<PUBLIC_BASE>/admin/providers` 地址；即使未配置 `ADMIN_PASSWORD` 也会保留该地址并注明返回 404。

### 管理 API 与链路测试

- 启用管理后台（管理员密码已配置）且 Provider 存储可用时，`POST /admin/api/chain/test` 使用当前存储快照，按 `groups[]` → 组内 `provider_ids[]` 顺序执行一次翻译链路测试，返回逐 attempt 的 provider、成功状态、延迟、脱敏 `category` 与 `errorClass`；该测试使用独立临时引擎，不写入翻译缓存或生产 provider 冷却状态。
- Provider 存储不可用或未启用时，链路测试不可用（持久化错误或 `CHAIN_TESTER_UNAVAILABLE`），公共路由保持可用；结果不包含 API key、URL query、上游响应正文或未脱敏数据。

### 部署脚本（Cloady）

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CLOADY_TOKEN` | 无（必填） | Cloady personal API token，建议 `deploy` scope |
| `CLOADY_API` | `https://cloady.com/api` | API 基址 |
| `CLOADY_APP` | `xpost` | 应用名 |
| `CLOADY_ENV` | `production` | 环境 |
| `CLOADY_REGION` | `jpn1` | 区域 |
| `CLOADY_PORT` | `8787` | 应用端口 |
| `CLOADY_WORKSPACE` | 第一个 workspace | 工作区 slug |
| `CLOADY_CPU` | 现有值或 `1`（映射为 0.5 vCPU，免费层上限） | CPU 规格 |
| `CLOADY_MEMORY` | 现有值或 `1` | 内存规格（平台单位） |
| `CLOADY_PUBLIC_BASE` | 空（使用本次部署的新端点） | bot 的公网基址；填有有效证书的稳定域名时才应覆盖 |
| `CLOADY_REPLACE` | 未设置 | `1` 等价于 `--replace` |
| `CLOADY_DRY_RUN` | 未设置 | `1` 等价于 `--dry-run`：只读打印迁移计划后退出 |
| `CLOADY_PROVIDER_BACKUP_FILE` | 空 | 显式指定本地加密 `providers.json` 备份用于新卷恢复（失败重试/回滚） |
| `CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP` | 未设置 | `1` 或 `true` 时允许旧卷没有 `providers.json` 而继续首次部署；默认 fail closed 不删除旧应用 |

## Token 与密钥

- Cloady token 形如 `cldy_` + 48 位十六进制；只在创建时显示一次。
- 本地可放在 `.cloady-token`（已被 `.gitignore` 忽略），或通过环境变量传入。
- `TELEGRAM_BOT_TOKEN` 属于 secret，不要提交到仓库。
- webhook secret 不是额外配置：由 `sha256(TELEGRAM_BOT_TOKEN)` 计算，`setWebhook` 与 `server.js` 校验使用同一算法。

## 部署

### 当前方式

```bash
CLOADY_TOKEN=$(cat .cloady-token) npm run deploy -- --replace
```

自定义域名 `https://fixx.cc.cd` 已恢复，但证书状态可能是 `pending`；证书未生效前，bot 的公网基址使用本次部署的 `*.cloady.io` 端点（TLS 有效）。可通过 Cloady 的 `/domains/certs` 查看状态。

说明：

- 当前应用来源是 **upload**，所以更新必须 `--replace`。
- `--replace` 会先读取现有应用的变量（secret 会 reveal）和自定义域名；Go 部署还会在删除前只读查询旧卷并导出加密 provider 配置。旧应用没有 `PROVIDER_STORE_PATH` 变量时按默认 `/data/providers.json` 读取；本地 env 自定义路径只用于重建后的新应用。
- Cloady API/文档事实：卷、服务与数据在创建时固定，`DELETE /apps/{app}` 会永久删除数据/卷；`DeployAppBody` 没有附加卷字段；备份 API 只能恢复**当前**应用的卷，不能跨重建恢复；卷凭据 API `GET /keys?volume=<name>&kind=volume|service` 提供 S3/SFTP 访问。
- 因此 Go 上传包带 `docker-compose.yml`，在新应用创建时声明 `xpost-provider-data:/data`；脚本在删除前用 S3 读取旧持久卷（或旧服务文件系统 `data/`）的 `providers.json`/`.bak`，写入本地 `data/provider-backups/<app>/`（已忽略、0600，内容不打印），新应用创建并运行后上传到新 `/data` 卷、读回校验摘要，再重启并做最终可读校验。
- 旧卷没有找到 `providers.json` 时默认 fail closed、不删除旧应用；确认首次部署需显式设置 `CLOADY_ALLOW_EMPTY_PROVIDER_BACKUP=1` 或提供 `CLOADY_PROVIDER_BACKUP_FILE`。此后 `PROVIDER_STORE_PATH` 下的文件在每次 `--replace` 中保留。
- 删除重建仍会清空容器内可重建缓存（导出卡缓存等）；只有 `/data` 持久卷和脚本恢复的 provider 文件会保留。
- 域名恢复不会重新申请证书。
- 创建新应用后，部署脚本把 `TELEGRAM_PUBLIC_BASE` 设为 `CLOADY_PUBLIC_BASE` 或本次新端点，然后重启 `app` 服务并等待 `startedAt` 变化，确保卡片 URL 和 webhook 使用新地址。
- 如果应用来源是 git，`npm run deploy` 会自动原地 redeploy，无需 `--replace`；但当前项目不是这条路径。
- 只读演练：`CLOADY_TOKEN=$(cat .cloady-token) CLOADY_APP=xpost CLOADY_RUNTIME=go CLOADY_PORT=3000 CLOADY_REGION=usw1 node scripts/deploy.mjs --replace --dry-run`。不会上传/删除/创建任何资源。
- 失败回滚：删除前检查（卷匹配、S3 读取、路径校验）失败时旧应用不动；删除后创建/恢复失败时本地加密备份保留，修好后可用 `CLOADY_PROVIDER_BACKUP_FILE=data/provider-backups/<app>/providers.json` 重新执行 `--replace`。

### 部署脚本做了什么

1. 计算源码 `build`：Go 用打包内容哈希；Node 用相关文件 sha256 前 12 位。Go 包包含 `Dockerfile`、`docker-compose.yml`、`go/`、`public/` 与字体。
2. 上传 zip，创建/重建应用；Go 由 compose 声明 `/data` 持久卷。
3. 旧应用存在时读取变量（secret reveal）与域名；Go 另在删除前备份旧卷里的加密 `providers.json`/`.bak` 到本地。
4. 创建新应用后（Go）等待 `/data` 持久卷就绪、恢复 provider 文件并读回校验；写入 `PROVIDER_STORE_PATH`（无自定义时 `/data/providers.json`）、`TELEGRAM_PUBLIC_BASE` 等变量。
5. 重启 `app` 服务，等待 `/api/version` 的 `startedAt` 变化；恢复自定义域名。
6. 如果本地有 bot token，设置 webhook（`allowed_updates: inline_query, callback_query, chosen_inline_result, message`）；轮询 `/api/version` 校验 build。
7. Go 最终通过 Cloady 卷凭据读回 `providers.json`/`.bak` 校验存在、可读与摘要一致（不打印内容，无旧文件时校验持久卷存在）。

部署中止条件：

- 缺少 `CLOADY_TOKEN`。
- 目标是 upload 来源但没有 `--replace`。
- 目标应用和本地环境都没有 `TELEGRAM_BOT_TOKEN`。
- Go 的 `PROVIDER_STORE_PATH` 不在 `/data/` 持久卷内，或旧应用没有匹配卷导致无法确认 provider 配置安全。
- 8 分钟内未达到 `running`。
- 线上 `build` 不匹配。

### 部署后验证

```bash
curl -s https://<domain>/api/health
curl -s https://<domain>/api/version
```

期望：

- `/api/health`：`ok: true`（存活探针始终成功），`cardReady`/`ready` 最终为 `true`，`degraded` 为 `false`；带 `degradedReasons` 列出卡片/webhook/部署日志降级原因。
- `/api/version`：`build` 与部署日志一致。

Telegram 侧：

```bash
curl -s "https://api.telegram.org/bot<TELEGRAM_BOT_TOKEN>/getWebhookInfo"
```

确认 `url` 指向 `/tg/webhook`，`allowed_updates` 包含 `inline_query`、`callback_query` 和 `chosen_inline_result`。

## 运维

### 日志

- `server.js` 启动时打印端口；卡片预热结果 `[card] renderer ready/unavailable`。
- Telegram 流程打印 `[telegram] chosen <id> -> <url>`、`prefill failed`、`chosen edit skipped`。
- 进程级异常打印 `[xpost] uncaught` / `[xpost] unhandled rejection`。
- 部署脚本打印每一步状态、上传 ID、域名恢复和 build 校验。

### 清缓存

| 目标 | 操作 |
| --- | --- |
| 内存推文/翻译/卡片/限流 | 重启进程 |
| 磁盘导出卡 | 删除 `data/cards/` |
| 浏览器脚本/样式 | 重新部署会改变 `__BUILD__` 查询参数；`tweet.js/style.css` 本身 `no-cache` |

### 常见故障

| 现象 | 排查 |
| --- | --- |
| Cloady `401 unauthorized` | token 过期/撤销；重新创建 deploy token |
| Cloady `403 forbidden` | token scope 或工作区角色不足 |
| 线上 build 不匹配 | 上传包与本地源码不一致；检查 `BUILD_ID`、部署是否用了旧包 |
| 机器人无回复 | `TELEGRAM_BOT_TOKEN`、`TELEGRAM_PUBLIC_BASE`、webhook secret |
| chosen 后不编辑 | webhook `allowed_updates` 缺少 `chosen_inline_result` |
| 导出图 404 | `cardReady=false`、canvas 字体缺失、`CARD_TIMEOUT_MS` 过小、上游图片不可达 |
| 429 | 触发限流；检查 `RATE_LIMIT_TWEET` 或客户端重试策略 |
| 媒体代理 403 | 非 twimg 域名；`allowedMediaUrl()` 拒绝 |

## 安全边界

- 媒体代理只允许 twimg 域名；本地开发例外仅限 `NODE_ENV !== production`。
- `/api/card` 上传限制 8MB、只接受 PNG/JPEG。
- webhook 必须带正确 secret；请求体限制 1MB。
- Telegram token 只放环境变量或平台 secret，不进仓库。
- 所有 HTML 输出经过 `escapeHtml`。