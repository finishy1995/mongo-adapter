# mongo-adapter

- Go 1.24+。在仓库根目录执行 `go build ./...`，命令行入口在 `main.go`。
- `network/` 用 gnet 拆帧，半包留存，粘包逐帧消费。`protocol/` 负责 BSON、握手、命令转发和回包。保留命令字段顺序和请求对应的 `responseTo`。
- `plugins/` 通过 `protocol.Hook` 接收请求完成事件。回调在连接事件循环中执行，避免阻塞和保留请求正文。
- 测试用驱动的内存模拟上游和 `127.0.0.1:0`，不要连接现有数据库。修改全局客户端、暴露地址或日志的测试要恢复原值，不能并行运行。
- 修改后运行 `gofmt`、`go vet ./...` 和 `go test -race -cover ./...`。改解码器时可追加 `go test ./protocol -run='^$' -fuzz=FuzzDecodeCommand -fuzztime=20s`。
- 参数或兼容范围变更时同步更新 [README](README.md)。只声明实际验证过的客户端和上游环境。
- 每次实现完成且测试通过后，自动将本次任务相关的代码、测试和文档提交到本地 Git。不要夹带无关改动。未经用户明确要求，不执行 `git push`。
