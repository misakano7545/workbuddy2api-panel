提交风格 `fix(scope): 中文短句`（scope 用 panel/proxypool/upstream/scheduler 这类包名），正文写根因与反向代价，不写 Co-Authored-By 尾注。
§
测试只跑改动涉及的包，并验证修复前 RED、修复后 GRN；全量 `go test ./...` 交给 CI，本地绿不等于 CI 绿。
§
同一个事实的错误码必须全仓一致（例如 413 一律 `payload_too_large`），`error.type` 不改。
§
按字节切字符串必须走 `logfmt.Truncate`，否则中文会被切成乱码。
§
`reqlog` 的 `e.OK` 是 outcome 的派生量（`internal/server/logging.go`）：`outcome=interrupted` 会让 ok 自动变 false，面板成功率下降是有意的。
§
新增对外配置项要写进 `config.example.json`（`TestConfigExampleIsValid` 守着），但那是本仓禁改文件：不要自己改，在 PR 正文里写明「需要在 config.example.json 补哪几个键」，由人补。
§
版本号是上海时间 `v2026.M.D.HHMM`，标签、Release、二进制同一个号；`appVersion` 由 tag 推导，不要手改。
§
`docs/` 被 `.gitignore` 忽略，写进 `docs/*.md` 的内容不会出现在 `git status` 里，报告要放别处。
§
AutoBot 自产的提交只推 `autobot/*` 分支，绝不 push main、不 merge、不打 tag、不 release、不 deploy。
§
本仓没有多密钥/按人计量能力（只有一把管理员 api_key），不要提案多租户改造。
