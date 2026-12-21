# Read Frog 风格 UI/UX 对齐设计（Admin + 公网解析页）

> 状态：#48 公网解析页暗色 UI、#46 模型拉取 API 与 #47 Admin 管理页均已实现（Owner 决策 2026-12-21）。本文记录视觉/交互契约、当前实现与验收。
> 范围：Admin `/admin/providers` 的 Read Frog 风格 UX 与模型拉取入口（#47）；公网解析页 `public/` 的暗色 token/视觉层级改造（#48）；不改变现有功能契约。
> 依赖：设计文档 #43；#47 依赖 #46 API 契约；#48 与 #44/#45/#46 无代码依赖，可并行。

## 1. 参考来源、许可证与边界

- 参考仓库：`https://github.com/mengxi-ream/read-frog`（`mengxi-ream/read-frog` 跳转）。
- 固定 commit：`7951ef0baf37a5bafefe36a1546542e0b87696a4`（2026-12-20 main）。
- 许可证：**GPL-3.0**（`LICENSE` 为 GNU GPL v3；GitHub API license key `gpl-3.0`）。本仓库 `package.json` 为 MIT。
- **Clean-room 规则**：只参考布局/交互/信息层级/设计 token 思路；**不复制** Read Frog 的 TS/TSX/CSS 代码、图标、插画、logo、品牌名/文案资产；不引入 `@read-frog/*` 包或 Tailwind/React 依赖；需要图标时使用现有自制 SVG/纯文本或自行绘制。若未来要复用任何 GPL 代码，必须先做单独许可证决策。
- Read Frog 是浏览器扩展，**没有等价的公网推文解析页**；其 `src/entrypoints/options/pages/**` 的 options 页与 `src/assets/styles/theme.css` 的暗色 token 是最接近的参考；`src/assets/styles/host-theme.css` 是内容脚本 host 主题。公网解析页只借鉴设计原则，不照搬页面结构。

### 1.1 Read Frog 具体证据（commit 固定链接前缀 `https://github.com/mengxi-ream/read-frog/blob/7951ef0baf37a5bafefe36a1546542e0b87696a4/`）
- Provider 页面列表/编辑布局：`src/entrypoints/options/pages/api-providers/providers-config/index.tsx:149-170,274-305`（`EntityEditorLayout` 左列表 + 右编辑器；内置/第三方分组；虚线添加 Provider 按钮）。
- 表单分区/自动保存：`.../providers-config/provider-config-form/index.tsx:200-230`（Header/Name/Description/Connection/ProviderSpecific/TranslationModel/Chat/Assignments/Advanced；`AutosaveBoundary`）。
- API Key + 连接测试：`.../provider-config-form/api-key-field.tsx:36-50`（显示/隐藏 checkbox、获取 Key、字段旁 `ConnectionTestButton`）；`.../provider-config-form/components/connection-button.tsx:101-205`（pending/成功/慢 >3s/失败，输入变化重置旧结果）。
- 模型选择/拉取：`.../provider-config-form/translate-model-selector.tsx:24-125`（模型下拉或自定义模型输入 + 自定义模型 checkbox）；`.../provider-config-form/components/model-suggestion-button.tsx:30-145`（idle/loading/error/empty/success Combobox 搜索选择）。
- 暗色 token：`src/assets/styles/theme.css:333-443`（浅色语义层）与 `:445-530`（`.dark`：`neutral-950` 背景、`neutral-900` 卡片/popover、`muted-800`、`muted-foreground neutral-400`、`accent cornflower-550`、`brand lemon-550`、`border: oklch(1 0 0 / 10%)`、`input: oklch(1 0 0 / 15%)`、`ring neutral-500`、`elevation-strength: 8`）；`:187-208` elevation shadow 梯度；`host-theme.css:1-17` host 主题。
- 官方/文档 UX 说明：https://www.readfrog.app/zh/docs/providers/overview（选择/获取模型、测试连接、启用分配）。

### 1.2 当前实现证据
- Admin token/布局：`public/admin/providers.css`（only-dark 语义 token：`--bg/--surface-1..3/--border/--input-border/--focus-ring/--radius-*/--shadow-*`，保留 XPost 蓝；PC 双栏、`@media (max-width: 860px)` 手机单列/底部固定保存条/44px 触控）。
- Admin 行为：`public/admin/providers.js`（`renderProviderEditor` 基本信息/连接/模型/高级分区、`renderModelField`/`fetchProviderModels` 模型拉取状态机、`renderProviderTestCard` 连接测试与内联连接反馈、保存/ETag/冲突与旧响应保护）。
- 公网 token/布局：`public/style.css`（only-dark 语义 token：`#0A0A0B` 背景/分层表面/10%·16% 边框/XPost 蓝/状态色/elevation/focus-visible；PC 双栏 + sticky 侧栏/QR 卡、≤960px 单列、QR 前置、底部固定操作栏、44px 触控）；`public/tweet.html`、`public/index.html`（固定 `data-theme="dark"` / `color-scheme: only dark`）。
- 公网功能/渲染入口：`public/tweet.js:79-126`（QR canvas/card）、`:2208`（`renderTweet`）、`:2357`（`boot`）、`:1923-1941`（quick/full 加载）；导出/媒体/查看器在 `tweet.js` 与 `style.css` 内。
- 现有 E2E 契约：`test/admin-providers.e2e.mjs`（mock `/v1/chat/completions` 与 `/v1/models` 各场景、CRUD/ETag/冲突/整链/密钥只写/PC 手机布局/截图）；`test/web-review.e2e.mjs`（Go-backed `xpostd`，only-dark token、QR 暗底/标签颜色、PC/手机布局与触控）；`test/export.e2e.mjs` 为 Go 导出 E2E。

## 2. Owner 已定方向与设计原则

1. **保留 XPost 蓝**（`--primary` 继续使用 XPost 蓝系），只引入 Read Frog 风格的**暗色语义 token/表面层级/elevation/状态色/焦点环**；不采用 Read Frog 的柠檬/矢车菊品牌色作为主色。
2. **only-dark**：公网与 Admin 都不做浅色切换、不做系统主题切换、不引入 `.dark` 切换逻辑；`:root` 直接定义深色语义 token，保留 `color-scheme: only dark`。
3. 保留所有现有功能与布局契约：QR 默认展示/可解码/深底浅色/无浅色底板；PC 双栏 + sticky 侧栏；手机单列 + QR 前置 + 底部固定操作栏 + ≥44px 触控；媒体完整展示；导出预览/下载；Admin PC 双栏/手机单列/底部保存条/ETag/冲突重载/只写密钥/整链测试/无公开入口。
4. 不改变业务逻辑/接口；Admin 的模型拉取由 #46/#47 完成；公网改造不引入 React/Tailwind/外部 CDN，继续原生 HTML/CSS/JS。

## 3. 语义 Token 契约（only-dark）

建议在 `public/style.css` 与 `public/admin/providers.css` 各自定义同构的语义 token（可保留现有变量名作别名，减少一次性大改）：

| 角色 | 当前（参考） | 建议目标（only-dark） | 用途 |
| --- | --- | --- | --- |
| 页面背景 `--bg` | `#000000` | 近黑中性色（如 `#0A0A0B`，可按截图调） | 页面底层，非纯黑以避免卡片无层级 |
| 一级表面 `--surface` / `--surface-1` | `#000000` | 略亮于背景（如 `#111214`） | 主卡片/内容面板 |
| 二级表面 `--panel` / `--surface-2` | `#16181C` | 再亮一级（如 `#1A1B1E`） | 侧栏卡、浮层、代码/预览块 |
| 交互表面 `--surface-3` | — | hover/selected 状态（如 `#222327`） | 列表 hover、选中行 |
| 边框 `--divider` / `--border` | `#2F3336` | `rgba(255,255,255,0.10)`；强边框 `0.16` | 卡片/输入/分隔线 |
| 文本 `--text` | `#E7E9EA` | 高对比近白（如 `#F5F5F6`） | 主文本 |
| 次文本 `--text-2` | `#C4C8CC` | 中性浅灰（如 `#C9CBCF`） | 次信息/标签 |
| 弱文本 `--text-dim` | `#8A9199` | 中性灰（如 `#8E9298`） | 提示/meta |
| 主色 `--primary` | `#1D9BF0` | **保留 XPost 蓝**（可微调对比度；hover 稍深） | 主按钮、链接、focus、选中 |
| 状态色 | warn `#E3B341`、danger `#F4212E`、success `#00BA7C` | 统一语义 success/warn/danger（暗底可读，浅色文字配 10–15% 背景 tint） | 测试通过/失败/警告/限流 |
| Focus ring | 无统一 token | `0 0 0 3px rgba(29,155,240,0.28)` + `:focus-visible` | 键盘可访问性 |
| Radius | 12px | 8/12/16 分级（小控件 8–10、卡片 12–16） | 统一层级 |
| Elevation | 少量手写 shadow | `--shadow-sm/md/lg`（暗底使用黑色低透明度 + 顶部微高光） | 浮层/弹层/卡片深度 |
| 字体 | 系统 + PingFang | 保持现有系统字体栈；字号/行高统一 | 不引入外部字体 |

- 两个页面可共享视觉语义，但**不强行合并 CSS 文件**（Admin 独立页面 CSP/资源路径保持现状）；通过同名 token 与统一组件样式约定保持一致。
- 不复制 Read Frog 的 `.dark` 双主题实现或 `--rf-*` 品牌命名；使用 XPost 自己的命名（如 `--xp-*` 或现有 `--bg/--surface...` 扩展），并保留兼容别名直到样式迁移完成。

## 4. Admin 管理页（issue #47）改造

### 4.1 视觉/布局
- 保留 PC 双栏（左分组/Provider 树 + 生效顺序，右编辑区）与手机单列 + 底部固定保存条；不改现有 `data-testid`、路由、认证/安全头、无公开入口。
- 引入上述暗色语义 token/elevation/焦点环/状态色；卡片/表单/按钮/徽标/测试结果统一层级；保持 XPost 蓝主按钮。
- 编辑器按逻辑分区呈现：基本信息（名称/启用）、连接（Base URL/API Key）、模型（输入/拉取/选择）、高级（超时/尝试次数/Temperature）、测试。可参考 Read Frog 的分区信息架构，但保留现有显式保存/ETag/冲突模型（不改成自动保存）。
- API Key 字段保留只写语义（已配置/留空保留/清除按钮）；不把已保存 key 写入 DOM。

### 4.2 模型拉取 UX（依赖 #46）
- 模型字段旁增加 `拉取模型` 按钮（已实现）：
  - idle → loading（禁用 + `拉取中…`）→ error（红色内联提示 + `重试`）→ empty（`未返回模型` + 重试）→ success（可搜索 Combobox/可访问列表，选中写回 `provider.model` 并标记 dirty）。
  - 当前 Provider（含新 Provider、密钥草稿/清除）可直接用表单草稿 Base URL、未保存 API Key、超时拉取/测试，不要求先保存；测试通过后再保存。连接字段变更后旧模型/测试结果失效，key 不出服务端。
  - 切换 Provider、丢弃/重载、保存、退出登录时清空模型列表并递增请求 token；响应按 token/Provider/会话 CSRF 校验，旧响应不得覆盖新 Provider。
  - 保留手动输入/自定义模型模式；不因拉取失败阻止保存已有模型；本地 Admin `429 RATE_LIMITED` 按 `Retry-After` 显示等待秒数，上游 429 展示“上游限流”，不展示上游 body/key。
- 单 Provider 测试展示连接测试的 pending/成功/失败内联状态，连接字段变更会清除旧结果；保持现有 `/providers/{id}/test` 语义与旧 E2E 兼容；错误只展示分类/错误码，不展示上游 body/key。

### 4.3 验收（#47，已实现）
- `go test` 回归（Admin/Provider/App）；`node --check scripts/deploy.mjs scripts/deploy-lib.mjs scripts/verify.mjs`。
- `test/admin-providers.e2e.mjs` 已扩展 mock `GET /v1/models`：成功/空/401/429/5xx/畸形/超时、未保存草稿直接拉取/测试/再保存、loading/重试/搜索选择/手动输入/连接字段失效/本地 429 Retry-After/旧响应丢弃/无 key 或上游正文泄漏；现有 CRUD/ETag/冲突/链测/布局/手机触控全部保持。
- 截图更新：`test-results/admin-providers/desktop-1440.png`、`mobile-390.png`（PC 含展开的模型选择器）；检查 PC 1440 双栏无横向溢出、手机 390 单列/44px 触控/底部固定保存条。
- 文档同步：`docs/http-api.md`、`docs/configuration.md`、`docs/testing.md`、`docs/architecture.md`、`README.md`、`SPEC.md`。

## 5. 公网解析页（issue #48）改造

### 5.1 范围与视觉
- 页面：`public/index.html`、`public/tweet.html`、`public/player.html`、`public/style.css`、`public/tweet.js`（仅样式/渲染 class 相关）。
- 用 §3 token 替换硬编码纯黑/边框/蓝的分散值：卡片/引用/父帖/链接卡/文章/投票/社区笔记/媒体 chip/视频遮罩/查看器/导出 overlay/二维码卡/操作按钮/输入框统一层级与 focus-visible。
- 借鉴 Read Frog：中性分层背景、10% 边框、状态色 tint、elevation、清晰 section 间距/按钮层级；**不照搬** extension options 的导航/表单结构；不加入浅色模式。
- 保留 XPost 蓝作为链接/主操作/选中/翻译标签色；可调整中性表面和边框，但需保持既有语义标签顺序/可读对比。
- 首页保留现有居中输入布局（手机输入区自动增高/完整显示链接/按钮独立居中）；解析页保留 PC 双栏/QR sticky/媒体完整展示/移动 QR 前置/底部固定操作栏/44px 触控；导出/查看器/二维码功能不变。

### 5.2 兼容与测试风险
- 现有 E2E 精确断言：`test/web-review.e2e.mjs:478-520`（QR 暗底比例/无浅色底板、译文/原文标签顺序与颜色 `rgb(227,179,65)`/`rgb(29,155,240)`）、`:565-623`（手机 QR 位置/操作栏 fixed/触控 ≥44/导出 overlay）；改色/改布局必须**有意更新断言并保存新截图**，不能无说明放宽。
- `test/web-review.e2e.mjs` 已迁移为构建并启动 Go `xpostd`（配合 `test/mock-upstream.mjs` 假上游）并校验 `/api/version` 构建号，验收对应当前生产实现。
- 导出功能继续由 `test/export.e2e.mjs`（Go）覆盖；不改变导出卡逻辑（服务端卡/浏览器 Canvas 导出不在本 UI 改版范围）。
- 截图更新：`test-results/web-review/desktop-300-qr-labels-actions.png`、`mobile-300-qr-labels-actions.png`、`desktop-media-9.png`、`mobile-media-9.png`（以及新增的首页/暗色 token 截图，若 E2E 生成）。

### 5.3 验收（#48）
- `node test/web-review.e2e.mjs`（Go-backed 版本）+ `node test/export.e2e.mjs`；必要时 `npm run verify`。
- 检查 PC 1440 与手机 390：无横向溢出、QR 可解码、标签/顺序/语义色正确、媒体列数完整、查看器/导出/复制/重试行为不回归、触控 ≥44px、only-dark。
- 视觉检查：无纯黑大片导致卡片不可辨、边框对比适度、focus 可见、按钮层级清晰、状态色可读；截图纳入验收记录。
- 文档同步：`README.md` 主题说明、`SPEC.md` UI/测试约束、`docs/testing.md` 截图/E2E、`docs/architecture.md` 静态 UI 边界（如适用）。

## 6. 依赖、共享文件与 issue 对应

| Issue | 范围 | 依赖 | 主要共享文件/验收 |
| --- | --- | --- | --- |
| #43 | 本设计文档 + 现有 docs 同步 | 无 | `docs/design/*`、README/SPEC/docs；无代码 |
| #44 | Inline `fy` + 文本翻译渲染/队列 | #43 | `go/internal/telegram/*`、`go/internal/rich/*`、`go/internal/app/workers.go`；见 `telegram-inline-fy.md` |
| #45 | 回复 @BOT X 检测 + 类型拦截 + 固定错误 | #43；建议 #44 后 | `go/internal/telegram/*`、`go/internal/app/app.go`/`workers.go`、fixture；见 `telegram-reply-trigger.md` |
| #46 | Admin 模型拉取 API | #43 | `go/internal/admin/*`、`go/internal/provider/*`、`docs/http-api.md`；见 `provider-model-list.md` |
| #47 | Admin Read Frog 风格 UX + 模型拉取 UI/E2E | #43、#46 | `public/admin/{providers.html,providers.css,providers.js}`、`test/admin-providers.e2e.mjs`、`docs/testing.md` |
| #48 | 公网解析页 Read Frog 风格暗色 UI + Go-backed E2E | #43 | `public/{style.css,tweet.html,tweet.js,index.html,player.html}`、`test/web-review.e2e.mjs`、`docs/testing.md` |

- #44/#45 与 #46–#48 无代码依赖；#47 已消费 #46 API 契约/实现；#48 已与其余并行完成。
- 所有 issue 合并前必须同步更新各自文档章节与测试/截图；不改变 #43 约定的安全/无公开入口/密钥只写/only-dark 边界。

## 7. 已落实的视觉细节
- 中性背景使用 `#0A0A0B`、表面 `#111214`/`#1A1B1E`/`#222327`、10%/16% 白色边框与输入边框；保留 XPost 蓝 `#1D9BF0` 作为主按钮/链接/焦点/选中色。
- 状态色继续使用 warn `#E3B341`、success `#00BA7C`、danger `#F4212E` 配 12% 背景 tint；统一 8/12/16/18 圆角与 sm/md/lg 阴影/focus-visible 焦点环。
- 公网“译文/原文”标签保持现有语义色与顺序（现有 `web-review.e2e.mjs` 断言不变）。
- Admin 保留独立测试卡（兼容旧 E2E）并在连接分区增加内联连接状态；模型分区包含手动输入、拉取按钮、内联状态与可搜索模型列表。
