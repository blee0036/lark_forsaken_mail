# 实现 Review

## 结论

上一轮的 P1 已关闭。本轮未发现新的阻断性问题。

广播卡片确认现在完整覆盖了三类重复场景：

- `claimInFlight` 明确返回“正在处理中”，不会误报已过期，也不会二次启动广播。
- `claimMissing` 通过只读 `GetBroadcast(request_id)` 查询持久化任务；存在任务时回放 `pending/running/done/failed/interrupted` 的既有回执，不重复发送。
- 真正未知的 `request_id` 仍只返回“确认已失效”，且查询不会创建任务。

这使连续双击、不同 `event_id` 的平台重投，以及服务重启后点击旧确认卡都能回执正确状态，符合需求 13.3 和 13.13。

## 修复复核

- [internal/lark/broadcast.go:169](D:/git-project/lark_forsaken_mail/internal/lark/broadcast.go:169) 对 `claimInFlight` 和 `claimMissing` 分开处理；前者不会查询可能尚未落库的 job，后者进入只读回放。
- [internal/lark/broadcast.go:203](D:/git-project/lark_forsaken_mail/internal/lark/broadcast.go:203) 的 `replayBroadcastStatus` 仅查询已持久化的 `broadcast_job`，存在时经 `broadcastReceipt` 返回完整计数和安全摘要；不存在才报告过期，后端查询失败则返回可重试错误。
- [internal/io/broadcast.go:100](D:/git-project/lark_forsaken_mail/internal/io/broadcast.go:100) 新增带独立短超时的只读 `GetBroadcast`，不使用 `bcCtx`，因此不会因广播关停取消而把正常状态查询伪装为失败。
- 新增的 Lark 层测试覆盖首次确认后的再次确认、无内存 pending 的旧卡回放、确认进行中和未知 ID 的只读性，并断言不会创建第二个 job 或产生二次发送。

## 验证结果

- `go build ./...`：通过。
- `go test ./... -count=1`：通过。
- `go vet ./...`：通过。
- `go test -race ./... -count=1`：通过全部包，使用 WinGet 安装的 WinLibs GCC 和 `CGO_ENABLED=1`。
- `go test ./internal/lark -run 'Broadcast|Card|Cancel|RequestID' -count=30`：通过。
- `cloudflare_worker_script` 下 `npm test`：16 项全部通过。

残余测试缺口：自动化测试验证了 SDK v3.9.9 的响应结构和 mock 路径；正式上线前仍应在真实飞书/Lark 租户手工点一次卡片导航、表单与广播确认，确认应用权限和平台回调配置与文档一致。
