# Core v3：任务速查

本文件是入口；[完整参考](AI_CONTEXT_REFERENCE.md) 按主题查阅，不要求全文加载。
8k 的 HTTP 任务直接使用 [自包含任务包](context/handler-8k.md)；加载方法见 [上下文说明](context/README.md)。

## 下游业务默认写法

- 装配：`cmd/main.go → internal/app`；调用：`handler/grpc → services → dao → models`。
- Handler 嵌入 `core.Handler`，`Init()` 设置 `h.Prefix("/api/v1/users")`。
- 业务方法如 `func (h *UserHandler) Get_id(c core.Ctx) error`，路由为 `GET /api/v1/users/:id`。
- app 先创建 DAO/Service，再 `core.RegHandle(handler.NewUserHandler(svc))`。这是进程级登记，适合单 Core；多实例用 RegHandleFactory + Prepare，见 Handler skill。
- `c.Params("id")` 取路径；`c.Query("q", "")` 取 query；`c.ReadBody(&req)` 后 `c.Validate(&req)`，两步都检查错误。
- `result, err := h.service.Get(c.Ctx(), c.Params("id"))`，将 context 传给 DAO/RPC/HTTP。
- `return c.ToJSON(result, err)` 写统一 JSON；它不会根据 err 自动设置 HTTP 状态。错误分支先 `c.Status(code)`，内部错误记录日志后只返回通用信息。
- Service 接收 context.Context，控制事务、授权和业务规则；DAO 使用注入的 DB.WithContext(ctx)，结果转换为 DTO/VO。
- Ctx 在请求结束后会复用；异步任务先提取值，按任务生命周期选择 context。HTTP Ctx 的标准 context 是 Ctx()/Context()。

## 任务导航

| 任务 | 读取 |
| --- | --- |
| 静态预压缩、HTTPS 与 HTTP/3 | [静态文件](skills/core-static.md)、[动态证书](skills/core-certificates.md) |
| HTTP/自动路由 | [Handler](skills/core-handler.md)、[Ctx](skills/core-ctx.md) |
| 目录/装配/迁移 | [架构](skills/core-architecture.md) |
| 业务/事务 | [Service](skills/core-service.md)、[模型](skills/core-model.md) |
| 分页/条件 | [分页](skills/core-page.md) |
| 测试 | [测试](skills/core-test.md)、[标准 HTTP 验收](example/standard/internal/app/http_test.go) |
| WebSocket | [连接与分组](skills/core-websocket.md)。多主题使用 NewSubscriptionManager、Replace 和 Match，投递前由业务授权。 |
| 枚举与位掩码 | [core-gen](skills/core-gen.md) 使用 `corectl gen enums --check` 检查，`masks` 显式分配 0..63 位。 |
| 其它能力 | [主题索引](skills/README.md) |

框架内部及底层测试可显式注册路由；下游业务默认使用自动 Handler。
实现与文档冲突时先读当前实现、测试，再同步文档，不猜测 API。

NSQ 有限自动处理且不丢消息使用 `NSQConsumerConfig.MaxDeliveryAttempts`；超限暂停整个消费者并保留原消息，见 [NSQ](skills/core-nsq.md#有限自动投递与原消息保留)。

专项授权后可经私有运维入口使用 `NSQConsumer.RecoverDelivery` 有限恢复原 handler；调用方验证当前进程代次及订阅范围，预算/截止到期继续暂停，同键不充值，不改原消息次数。

完成原消息及依赖核验后，私有运维入口可显式调用 `NSQConsumer.ResumeDelivery(commandKey)` 恢复正常准入；只清暂停且保留原次数保护，同键不重复解除后续暂停，拒绝活动恢复预算或已停止实例。详见 [NSQ正常恢复合同](skills/core-nsq.md#修复后的正常准入恢复)。

数据库主从：`dsn` 主库 + `replicas` 命名从库列表自动读写分离（MySQL/MariaDB/PostgreSQL）；
`read_policy: primary` 默认读主库，用 `db.Clauses(core.ReadReplica)` 选择从库。自动分流模式强一致读取显式 `db.Clauses(dbresolver.Write)`，事务使用 GORM Transaction 并传递 tx。
手动关闭使用 `core.CloseDB(db)` 回收所有池。配置与故障边界见 [Model](skills/core-model.md#一主多从与读写分离)。

外部 HTTP 使用 `fetch`；需要有限正文或原文证明时用 `MaxResponseBytes`、`DecodeGzip`、`Transport` 和 `FollowRedirects`，配置与默认边界见 [Fetch](skills/core-fetch.md)。

HTTP 反代可通过 `X-Core-Instance-ID` 指定当前路由所属服务的已就绪实例；实例由现有 etcd watch 动态增删，不需要重新发布路由。指定实例缺失返回503，连接失败不切换到其它实例；不传此头沿用原负载均衡与只读重试。该头只选择可信注册实例，不接受主机地址，也不代替业务授权。
