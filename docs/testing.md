# 测试

## 命令

```bash
cd go && go test ./...        # 单元 + 集成（推荐，当前生产栈）
npm test                      # 旧 Node 参考实现的测试，仅保留作回归参考
npm run test:e2e              # 浏览器导出图 E2E（需要 Chrome/Edge）
node test/web-review.e2e.mjs  # 网页端审查 E2E：PC/手机布局、二维码、完整媒体与标签
```

Go 测试不访问外网：上游、翻译、媒体都用本地注入或 mock。`npm test` / `npm run test:e2e` / `node test/web-review.e2e.mjs` 针对 `public/` 与遗留 `server.js`，在迁移完成前保留。网页端审查 E2E 的截图保存在 `test-results/web-review/`。

## Go 测试文件

| 包 | 覆盖范围 |
| --- | --- |
| `internal/app` | 路由、卡片缓存/并发、媒体代理、OG、webhook 队列/限流、metrics、health |
| `internal/rich` | Rich HTML 语法、引用层级、文章预算/teaser、统计/标签、媒体与链接卡 |
| `internal/card` | Canvas 导出卡、字体、嵌套引用、封面裁剪 |
| `internal/service` | 推文缓存/单飞、引用链、父帖链、文章反查 |
| `internal/telegram` | inline/chosen/私聊、进度、降级链、命令与评论 |
| `internal/upstream` | FxTwitter/vxTwitter 归一化、超时、重试、404 |
| `internal/translate` | 翻译调用、超时、失败重试、回显检测 |
| `internal/textutil` | CJK/Latin 空格、UAX #14 断行 |

## 新增测试约定

- 默认不访问外网；上游行为先用 `httptest` 或注入 client。
- 测试要能捕获用户可见回归：例如「显示更多」预算、文章 via 指向、封面 16:9、队列满 503。
- 涉及 Telegram 的测试优先注入假 `request`，不要调用真实 Bot API。
- 卡片测试使用 1×1 PNG 或 mock 图片，避免下载真实媒体。
- 队列/并发测试用容量 1 的通道和假 handler，验证拒绝与计数，不依赖睡眠。
