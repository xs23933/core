---
name: core-websocket
description: 使用 Core Framework websocket 子包实现连接管理、按用户推送、广播、多主题订阅、心跳和退出清理
tags: [go, core-framework, websocket, realtime]
---

# Core WebSocket 技能

## 触发条件

- "WebSocket 聊天"
- "实时推送"
- "ws 广播"
- "连接管理"
- "按用户发送消息"
- "WebSocket 单播"
- "主题订阅与页面切换"

## 1. 基本接入

```go
import (
    "github.com/xs23933/core/v3"
    ws "github.com/xs23933/core/v3/websocket"
)

app := core.New()

app.GET("/ws", ws.New().
    OnConnect(func(conn *ws.Conn) {
        conn.Send([]byte("Welcome to WebSocket"))
    }).
    OnMessage(func(conn *ws.Conn, mt ws.MessageType, msg []byte) {
        conn.SendWithType(mt, msg)
    }).
    OnClose(func(conn *ws.Conn) {
        core.Info("websocket closed")
    }).
    Handler())
```

## 2. 按用户推送

框架内置 `websocket.UserManager`，用于维护 `user_id -> []*Conn` 的关系。默认实例是 `websocket.DefaultUserManager`。

```go
app.GET("/ws", func(c core.Ctx) error {
    userID := c.Query("user_id")
    if userID == "" {
        return c.SendStatus(401, "missing user_id")
    }

    return ws.New().
        OnConnect(func(conn *ws.Conn) {
            ws.DefaultUserManager.Add(userID, conn)
        }).
        OnMessage(func(conn *ws.Conn, mt ws.MessageType, msg []byte) {
            // 处理客户端消息
        }).
        Handler()(c)
})

ok := ws.DefaultUserManager.SendToUser("1001", []byte(`{"type":"notice","data":"hello"}`))
if !ok {
    core.Warn("websocket user offline: %s", "1001")
}
```

### UserManager API

| 方法 | 说明 |
| ---- | ---- |
| `ws.NewUserManager()` | 创建独立用户连接管理器 |
| `ws.DefaultUserManager` | 全局默认用户连接管理器 |
| `Add(userID, conn)` | 将连接绑定到用户 |
| `Remove(conn)` | 移除连接 |
| `SendToUser(userID, data)` | 给某个用户的所有在线连接发送消息 |
| `SendToUsers(userIDs, data)` | 给多个用户发送消息，并自动去重连接 |
| `Online(userID)` | 判断用户是否在线 |
| `Count(userID)` | 获取用户在线连接数 |

`UserManager` 使用分片锁和发送快照。每个管理器内，同一连接绑定新用户会解除旧用户关系。连接关闭会自动退出实际加入的默认和自定义管理器。示例中的查询参数仅供本机演示，真实用户 ID 须取自已验证身份。

## 3. 连接上下文

- 建连后立即提取 `user_id`、`room_id` 并绑定到连接对象。
- 不要在 goroutine 中直接复用 `core.Ctx`。
- `OnConnect` 只有 `*websocket.Conn`，如果需要请求参数，必须在外层 Handler 中先从 `core.Ctx` 提取，再通过闭包传入。

## 4. 有界连接、心跳与清理

敏感/设备通道先用 Handler 鉴权，再调用 Core 的升级和生命周期能力：

```go
options := ws.Options{
    Subprotocols: []string{"example.v1"}, RequireSubprotocol: true,
    CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" },
    ReadLimit: 512 << 10, ReadTimeout: 60 * time.Second,
    WriteTimeout: 10 * time.Second, HandshakeTimeout: 10 * time.Second,
}
return ws.New().WithOptions(options).
    OnConnect(func(conn *ws.Conn) {
        // Context 来自请求标准上下文，关闭时取消；不要捕获 core.Ctx。
        ctx := conn.Context()
        _ = ctx
    }).
    OnMessage(func(conn *ws.Conn, mt ws.MessageType, data []byte) {
        if !conn.TrySendWithType(mt, data) { return }
    }).
    OnClose(func(conn *ws.Conn) { /* 清理业务会话 */ }).Handler()(c)
```

示例另外需要 `net/http` 和 `time`。Options 零值保持旧默认：任意 Origin、可无子协议、消息大小与网络等待不受限。业务必须按实际通道设置边界，不能以框架默认替代认证。RequireSubprotocol 没有匹配（含配置为空）会拒绝升级；ReadLimit 按完整消息含分片累计，超限不进入回调。ReadTimeout 在消息开始与 pong 时刷新，WriteTimeout 同时用于普通消息和 ping。

TrySend/TrySendWithType 复制输入，仅确认入队，不能作为实际网络送达、设备持久化或业务 ACK。队满返回 false 并关闭连接。Close 幂等取消 Conn.Context、移除默认管理器连接、释放批量与排队缓冲区；读写退出后 OnClose 只调用一次。回调收到的字节切片为池缓存，只可在回调内使用，异步保留必须复制。配置及回调应在注册 Handler 前完成，不在请求中修改共享 WS。

## 5. 广播与分组

- 全局广播沿用 DefaultManager。端点隔离用 `ws.New().WithManager(ws.NewManager())`，仅按需订阅用 `ws.New().WithManager(nil)`。显式 Add 加入其它管理器时，每个管理器独立清理。
- 单用户多连接使用 UserManager。多对多分组按端点共享 `topics := ws.NewSubscriptionManager[K]()`，首次成功订阅自动关联连接。不要为每个主题创建管理器。
- K 选择可比较且自身相等的整数、字符串或结构体，避免 NaN 及包含不可比较动态值的接口。必须使用构造函数。入口限制客户端提交的主题和数量，禁止把任意客户端主题当作业务权限。
- [可运行示例](../example/websocket/subscriptions/main.go)演示公开主题、切换、暂停和按主题发送。[真实连接测试](../websocket/subscription_manager_test.go)覆盖元数据读取、按连接筛选及释放。

| 接口 | 语义 |
| --- | --- |
| `Subscribe(c, keys...) (bool, error)` | 增量加入，重复键幂等。布尔值表示是否变化，关闭后返回 net.ErrClosed。 |
| `Replace(c, keys...) (bool, error)` | 替换当前管理器中的集合，仅维护差集。空集合取消全部，返回语义同上。 |
| `Unsubscribe(c, keys...) bool`、`Remove(c) bool` | 取消指定主题或当前管理器内全部主题，返回是否实际删除，不关闭连接。 |
| `HasSubscribers(keys...) bool`、`Count(key) int` | 本机任意命中、单主题连接数。不能据此停止跨节点发布、可靠交付或权限失效。 |
| `Match(keys...) []*Conn` | 逐主题采样并集，返回独立、无序、去重的候选快照；空参数无匹配。 |
| `SendToTopics(data, keys...) SendResult` | 使用 TrySend 发送同一文本，Matched 为去重连接数，Queued 和 Failed 为入队结果。无匹配时三项均为零。 |

同一连接的变更串行，主题分片独立。重叠进行的多主题读取可能看见变更的中间状态。操作返回后新发起的匹配反映最新关系，已取得的快照、已入队消息不会被追溯撤回。差异化投递先 Match，在锁外通过 `ws.GetMeta[T](conn)` 取业务上下文，复核当前授权并按连接生成正文。SetMeta 复用 atomic.Value，存放一致具体类型的非 nil 值，内部可变字段的同步由业务负责。关闭取消 Context 不代表清理已结束，OnClose 时各索引已释放。

订阅索引没有定时器和后台任务。单键查询平均 O(1)，多键匹配按键数与命中关系数计，Replace 按原集合和新集合规模计。批量传输另用 EnableBatch 和 SendBatchWithType，同类型消息按换行连接为一帧，混合类型分开发送。MaxSize 按条数，MaxDelay 从首条开始，直接 Send 不参与。队列满时关闭，Close 释放尚未写出的消息。协议须支持上述分隔格式，业务状态合并由调用方处理。

## 6. 生成代码时避免

- 不要在读循环里直接做重 CPU/IO 任务。
- 不要在业务复制 upgrader、读写循环或用旁路连接绕过 Core Options。
- 连接仍在线但用户退出页面时，主动 Replace 或 Remove，关闭时由框架统一清理。
- 不要在项目里重复实现用户连接 map；优先使用 `websocket.DefaultUserManager` 或 `websocket.NewUserManager()`。

## 7. 标准消息压缩

在 Options 设置 `EnableCompression: true`（默认false）开启 RFC7692 permessage-deflate 协商；仅双方支持时发送压缩消息，未协商客户端仍正常使用。配置 ReadLimit 限制解压后的消息大小，OnMessage 收到解压后的原始正文，Text/Binary 类型不变。默认读写循环逐条结束消息；框架回调按完整消息交付，并非无限消息中的分片回调。

WebSocket 通过 Sec-WebSocket-Extensions 协商，不使用 HTTP Accept-Encoding 或 gzip/br/zstd Content-Encoding；统一 compress 中间件对 Upgrade/CONNECT 直接放行。不要把 HTTP 压缩 writer 套在升级后的字节流上，也不要把 permessage-deflate 称作 gzip 或 Brotli。

## Gateway内网工作负载TLS

HTTP反代同样复用托管工作负载身份：启用后实例`http_addr`必须为HTTPS，Gateway以自身证书访问并按路由ServiceName校验目标逻辑身份，拒绝明文或不可用身份；不使用环境HTTP代理。内部listener使用`app.WorkloadServerTLSConfig()`配合`tls.NewListener`，专用客户端使用`app.WorkloadClientTLSConfig(target)`；应用继续校验调用方身份和方法授权。Transport按目标服务复用并在退役/关闭时清理。WebSocket升级/子协议/双向帧和SSE流式Flush沿用ReverseProxy；浏览器到Gateway的TLS/WSS单独配置。隔离Unix测试覆盖真实代理、错误目标拒绝、SSE分段及WebSocket双向通信，不代表生产轮换验收。
