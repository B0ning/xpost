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
- `--replace` 会先读取现有应用的变量（secret 会 reveal）和自定义域名，然后删除旧应用、上传新包、创建同名应用，再恢复变量和域名。
- 删除重建会清空容器内 `data/`：导出卡缓存会丢失；它是可重建数据。
- 域名恢复不会重新申请证书。
- 创建新应用后，部署脚本把 `TELEGRAM_PUBLIC_BASE` 设为 `CLOADY_PUBLIC_BASE` 或本次新端点，然后重启 `app` 服务并等待 `startedAt` 变化，确保卡片 URL 和 webhook 使用新地址。
- 如果应用来源是 git，`npm run deploy` 会自动原地 redeploy，无需 `--replace`；但当前项目不是这条路径。

### 部署脚本做了什么

1. 计算源码 `build`：`server.js`、`lib/*`、`public/*`、`package.json`、`package-lock.json`、`NotoSansSC.ttf` 的 sha256 前 12 位。
2. 打包 `server.js`、`lib/`、`public/`、`assets/`、`package.json`、`package-lock.json`。
3. 上传 zip，创建/重建应用，启动命令 `node server.js`。
4. 注入 `HOST=0.0.0.0`、`PORT`、`NODE_ENV=production`。
5. 创建后写入 `TELEGRAM_PUBLIC_BASE`；如果本地有 `TELEGRAM_BOT_TOKEN`，同时写入 bot token。
6. 重启 `app` 服务，等待 `/api/version` 的 `startedAt` 变化；恢复自定义域名。
7. 如果本地有 bot token，设置 webhook（`allowed_updates: inline_query, callback_query, chosen_inline_result, message`）；最后轮询 `/api/version` 校验 build。

部署中止条件：

- 缺少 `CLOADY_TOKEN`。
- 目标是 upload 来源但没有 `--replace`。
- 目标应用和本地环境都没有 `TELEGRAM_BOT_TOKEN`。
- 8 分钟内未达到 `running`。
- 线上 `build` 不匹配。

### 部署后验证

```bash
curl -s https://<domain>/api/health
curl -s https://<domain>/api/version
```

期望：

- `/api/health`：`ok: true`，`cardReady` 最终为 `true`。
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