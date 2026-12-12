# 夹具与断言

用例应直接体现触发条件和预期差异。复杂结构掩盖意图时，用带合理默认值的 Builder。跨包领域对象与临时 SQLite、Git 夹具放入 `internal/testkit`，单包辅助函数放在测试文件或 `helpers_test.go`。按职责和可读性决定是否拆分。

例如，验证同一模型下思考签名与工具输入的透传，可复用 [消息构造器](../../../../internal/testkit/message.go)。示例中的 `spec` 是用例选定的 `model.ModelSpec`。

```go
input := []model.Message{
    testkit.AssistantMsg(spec, model.StopReasonToolUse,
        testkit.ThinkingBlock("plan", "sig_1"),
        testkit.ToolUseBlock("call|1", "read", "{\"path\":\"a.go\"}"),
    ),
}
```

- 原样透传用例使用 `wantUnchanged` 标识，在调用前深拷贝输入作为期望，避免结果与期望共享可变数据。分别检查输出正确性和输入是否遭到修改。
- 多个用例共用的 JSON 往返、枚举集合、幂等性和输入不变性断言用 `t.Helper()` 封装。JSON 往返可复用 `testkit.AssertJSONRoundtrip`。
- 每项行为选择最直接的断言。JSON 契约检查结构和字段语义，避免用字符串包含判断。计费和汇总用例覆盖非有限浮点值、不等权重和不同顺序。
