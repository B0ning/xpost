# goal-admin 管理批次交接

基线：`ops/reviewed-integration=f87111a44c7bee464fe2477305320e07b59296af`
工作树：`fix/reviewed-admin`
范围：`go/internal/provider`、`translate`、`admin`、`logging`、`clientip`；未改 `app` trace、启动、发布或管理外业务职责。

## 本 checkpoint 已实现

- **#150**：Provider fallback 冷却写入改为携带 `providerRevision` 的 entry；旧 revision 的成功/失败不能清除或写入当前冷却；revision 只向前同步。
- **#156**：保存和 Admin 草稿探测共用 `provider.ResolveAPIKey`。同 origin（scheme/host/effective port）改路径保留 key；origin 变化必须显式提供新 key 或空值清除。更新了模型拉取/单体测试的旧断言。
- **#162（部分）**：Translator 按私有/公网策略缓存 `http.Client`，复用 Transport 连接池；现有 redirect、DNS/IP SSRF 和取消策略保持。未增加新的无界队列；明确 idle pool 上限的独立验收仍待后续。
- **#167**：Admin 的 `X-Forwarded-Proto` 仅在 socket peer 命中 `TrustedProxies` 时生效；新增 `clientip.TrustedPeer`，直连 TLS 仍生效。
- **日志安全**：Bot start/finish 的固定事件字段从原始 slog Record 识别，密钥恰好覆盖原始消息时仍保留 `event/stage/call_id`；新增 `parent_trace_id` server-context API，并将 `x-media-trace-link` 视作敏感属性。
- **#218（契约接入点）**：新增 `translate.WithUnit` / `translate.UnitInfo` 与固定 `UnitStandalone/Main/Parent/Quote/Article`。index 约定：main=0，parent/quote 为深度，article block 为 0-based，title=-2、preview=-1。主控负责 service 入口接线。

## 检查

通过：

```text
gotmp=goal-admin/.local/go-tmp
go test ./internal/provider ./internal/translate ./internal/admin ./internal/logging ./internal/clientip
go test -race ./internal/provider ./internal/translate ./internal/admin ./internal/logging ./internal/clientip
```

新增/更新窄断言覆盖：Provider origin key retention；Admin origin-change rejection；trusted socket peer；translation unit context；Bot message-secret collision。

第一次 race 调用未进入编译：进程继承的 `TMP/TEMP` 指向已删除的 `goal-trace` 临时目录；改为当前 goal-admin `.local/go-tmp` 后 race 全绿。

## 未在本 checkpoint 实现或未独立验收

- **#172**：Admin 单体探测尚未完全复用生产 `translate` output validator；现有分类/限时测试仍在基线。
- **#173/#174/#175**：基线已有术语/URL/不可信 source 保护；本 checkpoint 未扩大语言语料或 Markdown 结构契约。
- **#193**：冷却恢复探测与独立探测配额未新增。
- **#219/#220/#221**：Admin 私有 operation ID、探测 mode UI 展示、ProviderStore 启动/保存阶段事件未新增；避免提交未验证的管理协议改动。
- **#165/#215**：翻译缓存字节预算和 cache/join/stale 诊断未新增。
- **#162**：连接复用已完成，idle pool 数值预算未单独固定。
- #203 私有查询平台验收、#204 网页联通、部署和 issue 状态不在本工作树处理。
