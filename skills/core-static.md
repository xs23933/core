---
name: core-static
description: Core Framework 静态文件服务与可选浏览器/CDN 长缓存，含 HTML 重新验证及 immutable 使用边界
tags: [go, core-framework, static, cache-control, immutable]
---

# 静态文件与长缓存

## 触发条件

- Static、StaticFS、StaticFile、StaticFileFS
- 静态文件缓存时间、Cache-Control、immutable、前端构建资源缓存

## API

```go
app.Static(relativePath, root string, config ...core.StaticConfig)
app.StaticFS(relativePath string, fs http.FileSystem, config ...core.StaticConfig)
app.StaticFile(relativePath, filename string, config ...core.StaticConfig)
app.StaticFileFS(relativePath, filename string, fs http.FileSystem, config ...core.StaticConfig)
```

每个方法返回 `core.Router`；原有不传配置的调用保持原来的缓存行为。可选配置只读取第一项，不要传入多个配置。`Static` 禁止目录列表，`StaticFS` 是否允许目录列表由传入的文件系统决定。静态目录只服务 GET/HEAD。

```go
// 启用默认缓存：7 天；HTML/index 页面 no-cache。
app.Static("/static", "./static", core.StaticConfig{})

// 仅用于内容改变就更换 URL 的构建产物。
app.Static("/assets", "./dist/assets", core.StaticConfig{
    MaxAge: 365 * 24 * time.Hour,
    Immutable: true,
})
app.StaticFile("/", "./dist/index.html", core.StaticConfig{})
```

示例中的路径属于框架静态资源注册 API，不是业务 Handler 手动路由模板。

## 缓存规则

静态处理器结束时会提交无正文响应状态，不依赖可选 StaticConfig 或 gzip；HEAD 不发送正文，目录跳转保持 301，条件请求保持 304。不传 StaticConfig 时仍不添加 Cache-Control。默认状态修复自 v3.1.62 提供；回归命令为 `go test . -run TestStaticDefaultStatuses -count=1`。

| 情况 | 框架添加的 Cache-Control |
| --- | --- |
| 不传配置 | 不添加 |
| `StaticConfig{}`，普通成功资源 | `public, max-age=604800` |
| `MaxAge: 365 * 24 * time.Hour, Immutable: true` | `public, max-age=31536000, immutable` |
| HTML/HTM 或目录默认 index 页面 | `no-cache` |
| MaxAge 为负数或小于一秒的正数 | `no-cache` |
| 已有显式 Cache-Control | 保留已有值 |
| 重定向、4xx/5xx | 不添加 |

`MaxAge` 是 `time.Duration`，不是秒数整数；0 使用 7 天默认值，其它正数按整秒输出。HTML 识别依据响应 MIME 类型、单文件实际文件名和目录 index 路径。`no-cache` 允许存储，但每次使用前必须重新验证。

缓存规则只作用于显式配置的静态挂载和静态单文件，不能按后缀给动态 API 添加 public 缓存。若静态文件受权限保护，应通过已有中间件显式设置 `private` / `no-store`（优先于 StaticConfig），或不要启用 public 缓存。

文件的 Last-Modified、If-Modified-Since、Range 继续由标准库处理。200/206/304 采用同一缓存策略；不存在的文件不获得长缓存。HTML 不自动使用 immutable；普通资源也仅在显式 `Immutable: true` 时开启，框架不猜测 hash 文件名。

可与 [gzip 中间件](core-middleware.md) 组合。图片可以长缓存，PNG/WebP/JPEG 默认不参与 gzip。需要包装响应 writer 的中间件应在写出前安装，并在退出时恢复。

## 验证

```sh
GOCACHE=/private/tmp/core-gocache go test . -run TestStaticCache -count=1
GOCACHE=/private/tmp/core-gocache go test ./middleware/gzip -count=1
```


### ETag 中间件组合

`middleware/etag` 对 GET 的普通 200 响应正文计算 SHA-256 ETag（默认弱 tag），每次仍执行 handler，内容改变会改变 tag；优先保留 handler 的显式 validator。GET/HEAD 按弱比较支持 `If-None-Match` 列表和 `*`，命中提交无正文 304。HEAD 不用空正文生成 tag，只使用显式 validator。最多缓冲 1 MiB；超出、SSE、Flush/DoWriteHeader/Hijack 转为直通，不自动计算 tag；Range、Upgrade、非 GET/HEAD 跳过，no-store 和非 200 不生成或比较 tag。静态文件继续复用标准库 Last-Modified/If-Modified-Since 等处理。不要用于需要流式传输或敏感动态 API；用 Skip 排除，etag 不提供 public 缓存或授权策略。原 URL hash tag 已废弃，旧 tag 首次请求会重新获取内容。

静态传输优化：基础响应 writer 和静态缓存 writer 保留可选 `io.ReaderFrom` 文件复制接口；gzip 协商禁用压缩时也保留该路径。仍逐层经过当前 writer，不绕过 gzip、ETag 或其它中间件；不支持该接口时回退普通流式复制。公开 `ResponseWriter` 接口不增加方法，现有自定义 writer 无需修改。是否实际使用 sendfile 取决于协议、连接和文件系统，不能保证 TLS、HTTP/2 或封装文件系统采用零拷贝。默认缓存策略及按请求 gzip 压缩保持不变。

### 统一压缩协商

同时支持 zstd、br 与 gzip 的站点使用 `middleware/compress.New()` 替代独立压缩入口，按 q 权重选择、平局按 zstd→br→gzip；StaticConfig 缓存策略不变。禁止 identity 而静态响应因阈值、MIME、Range/no-transform 无法压缩时可能返回 406。详见 [统一响应压缩](core-middleware.md#18-统一响应压缩zstdbrotligzip)。

## 构建时预压缩

```go
app.Static("/assets", "./dist/assets", core.StaticConfig{
    Precompressed: true, Encodings: "br zstd gzip",
    MaxAge: 365 * 24 * time.Hour, Immutable: true,
})
```

- 四种 API 默认关闭预压缩。开启后按 Accept-Encoding 权重协商，同权重按 Encodings 的空格分隔顺序选取，默认如上。仅支持 br、zstd、gzip，配置重复或未知值在注册时失败。
- 构建时生成 app.js.br、app.js.zst、app.js.gz，部署时与 app.js 同步切换。原文件必须可读。副本缺失或时间早于原文件时尝试下一种编码。时间相同无法识别内容错配，构建方负责保证一致。自定义 FS 需提供可寻址文件。
- MIME 取原扩展名，长度取副本大小，Vary 合并 Accept-Encoding。有有效修改时间时按副本时间、大小和编码构造弱 ETag。Range 按原文件处理，客户端禁止原文且无可用副本时返回 406。HTML 默认重新验证。
- 仅将业务专用中间件挂载到相应 API 前缀。保留必要鉴权。静态目录可用 compress.Config.Skip 跳过动态压缩，预压缩命中无需再次编码。
