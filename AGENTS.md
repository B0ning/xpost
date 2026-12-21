# 工作区规则

- 本项目唯一开发目录：`D:\Project\XPOST`。所有代码、脚本、测试与临时产物都放在仓库内；临时文件放 `.local/`（已 gitignore）。
- 禁止在父目录 `D:\Project` 下直接新建任何文件或目录；旧工作树、一次性调试目录、过期构建产物、临时日志用完即清理。
- 清理前确认无未提交改动与引用；不要触碰无关项目（如 `Bot-rs` 及其 worktree）。
- 验证：`cd go && go test -count=1 ./...`；前端 `npm test`；部署与运维见 `README.md`、`DEPLOY_NOTES.md`、`docs/`。
