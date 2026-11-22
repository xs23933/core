---
name: core-nsq
description: Core 框架 NSQ 消息队列封装，Producer/Consumer 一站式使用
tags: [go, core-framework, nsq, message-queue]
---

# Core NSQ 封装

`InitNSQ` 成功后，后续 `NewNSQConsumer`（含 Builder）默认继承该次 `nsq.auth_secret`。`NSQConsumerConfig.AuthSecret` 非空时显式覆盖；凭据在消费者创建时确定，已有消费者不受后续初始化影响。默认凭据受锁保护，`CloseNSQ` 清空默认值；未配置认证时保持原行为。lookupd 发现和直连使用同一配置，go-nsq 在 IDENTIFY 返回 `auth_required` 后发送 AUTH。不得在日志记录凭据。

## 概述

Core 框架内置 NSQ 封装，基于 `github.com/nsqio/go-nsq`，提供：
- 自动初始化 Producer（从 config.yaml 读取配置）
- Consumer 封装（支持 lookupd/nsqd 直连、并发处理、优雅关闭）
- JSON 消息自动序列化/反序列化
- 链式 Builder 创建 Consumer
- 全局快捷函数发布消息

## 配置

```yaml
nsq:
  nsqd: "127.0.0.1:4150"
  lookupd: "127.0.0.1:4161"       # 可选，Consumer 用
  max_in_flight: 200               # 可选
  default_requeue_delay_sec: 90    # 可选，秒
  max_attempts: 5                  # 可选
  client_id: "my-service"          # 可选
  auth_secret: ""                  # 可选
```

> `core.New(cfg)` 自动初始化 Producer，应用退出自动关闭。

## Producer

### 获取 Producer

```go
// 全局 Producer（core.New 自动创建）
p := core.NProducer()
```

### 发布消息

```go
ctx := context.Background()

// 字节消息
_ = p.Publish("order_events", []byte("hello"))

// 字符串消息
_ = p.PublishString("order_events", "hello")

// JSON 消息（sonic 自动序列化）
type Order struct { ID string `json:"id"` }
_ = p.PublishJSON("order_events", Order{ID: "123"})

// 延迟发布
_ = p.DeferredPublish("order_events", 5*time.Second, []byte("delayed"))
_ = p.DeferredPublishJSON("order_events", 5*time.Second, Order{ID: "456"})

// 批量发布
_ = p.MultiPublish("order_events", [][]byte{
    []byte("msg1"), []byte("msg2"),
})
```

### 全局快捷函数（无需获取 Producer 实例）

```go
_ = core.NSQPublish("topic", []byte("msg"))
_ = core.NSQPublishJSON("topic", Order{ID: "123"})
_ = core.NSQPublishString("topic", "msg")
_ = core.NSQDeferredPublish("topic", 5*time.Second, []byte("msg"))
_ = core.NSQDeferredPublishJSON("topic", 5*time.Second, Order{ID: "123"})
```

## Consumer

### 方式一：直接创建

```go
consumer, err := core.NewNSQConsumer(core.NSQConsumerConfig{
    Topic:       "order_events",
    Channel:     "worker",
    Lookupds:    []string{"127.0.0.1:4161"},  // 推荐：通过 lookupd 自动发现
    Concurrency: 5,
    MaxInFlight: 200,
    MaxAttempts: 5,
    MaxBackoff:  2 * time.Minute,
})
if err != nil {
    log.Fatal(err)
}

// 阻塞运行（直到 Stop 或连接断开）
err = consumer.Start(func(msg *nsq.Message) error {
    // 返回 nil → FIN（确认）
    // 返回 error → REQ（重新入队，自动退避重试）
    fmt.Println(string(msg.Body))
    return nil
})
```

### 方式二：Builder 链式创建

```go
consumer, err := core.NewNSQConsumerBuilder("order_events", "worker").
    WithLookupd("127.0.0.1:4161").
    WithConcurrency(5).
    WithMaxInFlight(200).
    WithMaxAttempts(5).
    Build()

// 构建并异步启动
consumer, err := core.NewNSQConsumerBuilder("order_events", "worker").
    WithNSQD("127.0.0.1:4150").
    WithConcurrency(10).
    BuildAndStart(func(msg *nsq.Message) error {
        return nil
    })
```

### 方式三：异步启动

```go
consumer, _ := core.NewNSQConsumer(core.NSQConsumerConfig{
    Topic:    "order_events",
    Channel:  "worker",
    Lookupds: []string{"127.0.0.1:4161"},
})

// 异步启动，不阻塞
_ = consumer.StartAsync(func(msg *nsq.Message) error {
    return nil
})

// 主逻辑继续...
```

### 停止消费者

```go
consumer.Stop()  // 优雅停止
```

### 消费者统计

```go
stats := consumer.Stats()
fmt.Printf("messages: %d, connections: %d\n", stats.MessagesReceived, stats.Connections)
```

### 动态调整

```go
// 调整最大在途消息数
consumer.ChangeMaxInFlight(500)

// 判断是否饥饿（可用于背压控制）
if consumer.IsStarved() {
    // 暂停处理或降低速率
}
```

## JSON 消息处理

### 解析 JSON 消息

```go
type Order struct {
    ID     string  `json:"id"`
    Amount float64 `json:"amount"`
}

consumer.Start(func(msg *nsq.Message) error {
    // 方式一：解析到变量
    var order Order
    if err := core.NSQDecodeJSON(msg, &order); err != nil {
        Erro("invalid message: %v", err)
        return nil // 不重试，直接 FIN
    }

    // 方式二：泛型解析
    order, err := core.NSQParse[Order](msg)
    if err != nil {
        return nil
    }

    fmt.Println(order.ID, order.Amount)
    return nil
})
```

## 带超时的消息处理

```go
// 为每条消息创建带超时的 context
handler := core.NSQHandlerWithTimeout(30*time.Second,
    func(ctx context.Context, msg *nsq.Message) error {
        // 如果处理超时，context 会自动取消
        result, err := doSlowWork(ctx, string(msg.Body))
        if err != nil {
            return err // REQ 重试
        }
        return nil // FIN
    },
)

consumer.Start(handler)
```

## 完整示例：订单事件处理

```go
func main() {
    cfg := core.LoadConfigFile("config.yaml")
    app := core.New(cfg)

    // Producer 已自动初始化，直接发布
    _ = core.NSQPublishJSON("order_events", map[string]any{
        "type":     "created",
        "order_id": "123",
    })

    // 启动消费者
    go func() {
        consumer, _ := core.NewNSQConsumer(core.NSQConsumerConfig{
            Topic:       "order_events",
            Channel:     "worker",
            Lookupds:    []string{"127.0.0.1:4161"},
            Concurrency: 10,
            MaxInFlight: 200,
        })

        _ = consumer.Start(func(msg *nsq.Message) error {
            var event map[string]any
            if err := core.NSQDecodeJSON(msg, &event); err != nil {
                Erro("bad message: %v", err)
                return nil // 不重试
            }
            return processOrder(event) // 失败自动重试
        })
    }()

    app.Run()
}
```

## NSQConsumerConfig 参数

| 参数 | 类型 | 默认值 | 说明 |
|------|------|--------|------|
| Topic | string | 必填 | Topic 名称 |
| Channel | string | 必填 | Channel 名称（同 Channel 的 Consumer 竞争消费）|
| NSQDs | []string | 无 | nsqd 直连地址（如 `["127.0.0.1:4150"]`）|
| Lookupds | []string | 无 | nsqlookupd 地址（推荐，自动发现 nsqd）|
| Concurrency | int | 1 | 并发处理协程数 |
| MaxInFlight | int | 200 | 最大在途消息数 |
| MaxAttempts | uint16 | 5 | 最大重试次数（超限后丢弃）|
| MaxBackoff | time.Duration | 2m | 最大退避时间 |
| MsgTimeout | time.Duration | 服务端默认 | 消息处理超时 |

## NSQ vs Redis Stream vs Pub/Sub 选择

| 特性 | NSQ | Redis Stream | Redis Pub/Sub |
|------|-----|-------------|---------------|
| 持久化 | ✅ 磁盘 | ✅ 内存 | ❌ |
| 消费者组 | ✅ Channel | ✅ Consumer Group | ❌ |
| 消息回溯 | ❌ | ✅ | ❌ |
| 至少一次投递 | ✅ | ✅ | ❌ |
| 延迟消息 | ✅ DeferredPublish | ❌ 原生不支持 | ❌ |
| 水平扩展 | ✅ 轻量 | ✅ | ✅ |
| 适用场景 | 高吞吐消息队列 | 事件溯源/审计 | 实时广播 |

## 注意事项

1. **Lookupds vs NSQDs**：生产环境推荐 Lookupds（自动发现节点），开发环境可用 NSQDs 直连
2. **handler 返回值**：`nil` = FIN，`error` = REQ（自动退避重试），超过 MaxAttempts 后丢弃
3. **不可恢复错误**：如消息格式错误，应返回 `nil`（FIN）避免无限重试
4. **Consumer 生命周期**：`Start` 阻塞运行，`StartAsync` 异步运行，`Stop` 优雅关闭
5. **应用关闭时**：所有 Consumer 自动通过 `CloseNSQ()` 清理

## NSQ 持久化业务重试策略

`NSQConsumerConfig.DisableMaxAttempts=true` 显式关闭 go-nsq 的次数耗尽自动 FIN，将其 `MaxAttempts` 设为 0。默认 false 保持旧行为：未指定或 0 的 `MaxAttempts` 使用 5；正值为有限次数。金融 Outbox/Inbox 等要求故障恢复的消费者应显式启用此项，避免在调用业务 Handler 之前因次数耗尽丢失重试。

该选项不改变 Handler 语义：nil 仍 FIN，error 仍 REQ。只有业务已持久化完成或持久化隔离处理后才能返回 nil；仍在处理的 Inbox 锁、取消、超时和暂态故障须返回 error。格式错误的 poison 消息也不能只靠次数耗尽丢弃，调用方须选择持久隔离及诊断或继续有界退避重试。此项不提供 DLQ、持久化 Inbox 或业务幂等；父 context 和原命令键恢复仍由调用方负责。


## 实例归属

多应用使用 `app.NProducer()` 和 `app.NewNSQConsumer(conf)`；consumer 继承该 app 的认证，
不受其他应用后续初始化影响。包级 NewNSQConsumer/Builder 在创建时捕获当时默认 producer 的 app 归属，
显式 AuthSecret 继续优先；独立 InitNSQ 创建的消费者仍由全局 CloseNSQ 管理。
Core 退出只停止其绑定的消费者和 producer；在用户 hook/模块 Stop 前发出消费者停止信号，
再等待 transport 及框架跟踪的在途业务 handler 完成，最后释放业务依赖。未启动的 consumer 也可安全关闭；
不能只把 go-nsq 的 StopChan（可能由30秒兜底关闭）当成业务完成。Stop 后或重复启动 consumer 返回 error。
ShutdownWithTimeout 只限制调用等待，不强杀 handler；不响应取消的 handler 会推迟依赖释放。
不要在实例 OnShutdown 中调用全局 CloseNSQ。配置了 NSQ 却初始化失败会阻止 ready，New 签名不变。

## 有限自动投递与原消息保留

`NSQConsumerConfig.MaxDeliveryAttempts` 非零时，用 broker 的原消息 `Attempts` 限制业务处理次数（等于上限仍允许处理）。它强制底层 `MaxAttempts=0`，超限消息在调用业务 handler 前以原身份 REQ，并将本消费者 RDY 调整为 0；不会 FIN、清空队列、重新发布或生成新命令。`DeliveryState()` 提供 topic/channel/paused/attempts/limit 的脱敏快照，`DeliveryPaused()` 可检查暂停状态；普通 `ChangeMaxInFlight` 不能解除暂停。

暂停覆盖本消费者整个订阅，同订阅健康消息也会等待；已经接纳的并发 handler 允许完成。多实例必须全部配置相同边界。原文保留依赖 broker 的持久化与运维保留策略，该机制不是单消息耐久隔离或业务 ACK，也不证明业务失败。重启不重置 broker Attempts，超限原消息仍触发保护；禁止通过换消息 ID、清 channel 或重置资金命令恢复。运维须先确认原执行结果、修复依赖及核对各 owner 原幂等／ACK 事实，再经受控有限恢复验证原消息处理，完成后显式恢复正常准入；资金结果未知只能查询原尝试或人工核对，不得再次发送付款。

该字段为 0 时保持原默认行为；`DisableMaxAttempts=true` 单独使用仍表示无限重试，不会自动启用暂停保护。

暂停实例仍可能保持 NSQ 连接，不能只用 `client_count=0` 判断消费健康；应对 `DeliveryState().Paused` 独立告警。broker 的原消息次数是否跨重启保留以实际 NSQ 版本及持久化事实为准，本机制不承诺 broker 故障后的全生命周期精确预算。

### 专项授权的有限恢复

`consumer.RecoverDelivery(commandKey, budget, deadline)` 仅供已验证的私有运维入口使用；调用方必须校验当前进程代次及精确 topic/channel。仅已启动且暂停的有界消费者可接受授权，每次1至1000000次原 handler 准入、最长15分钟，每消费者当前进程最多128个不同授权。默认行为、原 MaxDeliveryAttempts 与 broker Attempts 不变；恢复调用原 handler，成功、重复和失败都在准入前扣额度，不复制业务流程。到预算或截止即 RDY0，额外在途仅 REQ，已准入处理可完成。原并发及在途配置不增加。

同键同预算/绝对截止时间返回原授权状态，不补额度；同键换正文冲突，尚有活动授权时拒绝新键，禁止自动续期。运维须留存命令及实际状态，重启后必须以新代次重新确认，不可重放旧代次授权。`DeliveryState().Recovery` 提供当前窗口预算、已用数与截止，原 paused/健康异常保留，窗口结束不自动转正常；缺失记录不能因恢复而FIN。源 Outbox 的独立预算不会被此 API 解除。

`app.NSQDeliveryPaused()` 只读取本应用消费者的内存暂停状态。内置 `/health` 在暂停时返回 503；`monitor.StatsHandler` 同样返回 503 并附带 `nsq_delivery_paused:true`，正常响应保持原格式。可复用服务不可用告警，不能仅依赖 NSQ 连接数判断健康。

### 修复后的正常准入恢复

`consumer.ResumeDelivery(commandKey)` 仅用于依赖和原消息结果已核验后的显式恢复；调用方必须验证当前进程代次及精确 topic/channel。它只清除暂停标记并恢复原 `MaxInFlight`，不增加次数预算、不修改 broker 消息、`Attempts` 或 `MaxDeliveryAttempts`。原超限消息再次到达仍触发原保护；不能用它绕过原消息处理。

仅已启动、仍暂停且没有活动有限恢复窗口的有界消费者接受新命令；停止后拒绝。同键返回首次成功结果而不再次清暂停，因而后续再次超限不能被旧命令重放解除。与有限恢复共用命令键语义，跨操作复用键冲突；当前进程最多128个不同正常恢复回执，不持久化也不继承到新代次。没有自动恢复、自动续期或对外HTTP入口，调用方需保留授权与脱敏操作证据。
