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

## 当前边界与未解决项

- **#172**：已共享 `translate.ValidateProviderOutput`；Admin response 分类和独立状态回归通过。
- **#173/#174/#175**：已覆盖术语重复/虚构拒绝、代码结构保护占位符和日文汉字/中文元数据语料。
- **#193**：已限制全冷却为单个有界 recovery probe，并暴露固定计数。
- **#219/#220/#221**：已增加 Admin operation start/finish、私有编号 UI 和 ProviderStore bootstrap/load/save 固定阶段事件。
- **#165/#215**：已增加 2 MiB 翻译缓存字节上限、`CacheStats` 以及 hit/join 诊断字段；stale 仍由现有 revision 清理路径表示。
- **#162**：Translator 复用 HTTP client/Transport，并固定 `MaxIdleConns=16`、`MaxIdleConnsPerHost=3`、`IdleConnTimeout=30s`；取消、redirect 和 DNS/IP 策略保持。
- #203 私有查询平台验收、#204 网页联通、部署和 issue 状态不在本工作树处理。

## 后续 checkpoint 工作树内补充

在提交 `6a5cdd0f9d2dccf7f08a303f63cbbeb4f86f5079` 之后，本工作树又补齐并验证：

- #172：`admin` 单 Provider 解析结果现在调用 `translate.ValidateProviderOutput`，共享空输出、prompt echo、术语和中文输出判定。
- #173/#174/#175：严格保护 inline code/fenced code；新增 `XPOST_PROTECTED_n` 占位符按序恢复，重复/重排/缺失均拒绝；增加日文汉字标题与中文元数据语料。
- #193：全 Provider 冷却时只发一个有界 recovery probe，并记录 `RecoveryProbes`；不创建队列。
- #219/#220：Admin 每个请求发 server-owned `X-Admin-Operation-ID`，结构化记录 start/finish；页面显示失败响应中的私有操作编号。
- #221：ProviderStore bootstrap/load/save 成功阶段记录固定 `provider_store` event/stage/source/revision 字段，凭据、路径和正文不进入日志。
- #165/#215：翻译缓存暴露有界 `CacheStats`（entries/bytes/hits/misses/evictions），使用 2 MiB 字节上限并记录 hit/join；revision 清空缓存字节计数。

补充检查通过：

```text
node --check public/admin/providers.js
go test -race ./internal/provider ./internal/translate ./internal/admin ./internal/logging ./internal/clientip
```
