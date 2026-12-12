# 测试层次与隔离

测试默认不依赖 Docker、外网或付费模型。所有临时数据和数据库都放在 `t.TempDir()`，不访问日常或开发运行目录。测试不依赖执行顺序，使用 `CGO_ENABLED=1 go test -race -shuffle=on` 检查竞态和隔离。

| 测试对象 | 验证方式 |
| --- | --- |
| 纯函数、协议、计费、枚举与配置 | 在包内 `*_test.go` 测试。`pkg/*` 优先外部黑盒包，错误链用 `errors.Is` 和 `errors.As`。隔离的纯单测用 `t.Parallel()` |
| SQLite 事务与持久化 | 临时目录启动真实 `modernc.org/sqlite` WAL 库，验证事务、幂等去重、崩溃三态恢复和乐观版本锁，不使用 `sqlmock` |
| 并发与取消 | 使用真实 goroutine 和 `sync.WaitGroup` 等同步手段，验证冲突、取消和资源释放 |
| HTTP/SSE | 使用 `httptest.Server` 或 `ReplayProvider` 覆盖分片、断流、429 和 5xx。HTTP 响应及时关闭 `resp.Body` |
| 多实现接口 | 在 `internal/testkit/contract/` 共享契约断言。Provider 与 ReplayProvider 复用流式和取消断言，MemoryStore、Executor 按共同语义组织 |
| 主循环、服务闭环和 Pack 生命周期 | 在 `internal/e2e/` 用 `//go:build e2e`、真实 `eri serve`、临时 Git 仓和零费用 ReplayProvider，通过 `task test:e2e` 验证 |

`*_test.go`（含外部黑盒包）和 `internal/e2e` 可使用 `internal/testkit`。生产代码不可导入测试夹具。分层统计口径与排除范围见 [checkcoverage](../../../../scripts/checkcoverage/)。
