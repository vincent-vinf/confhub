# ConfHub Go SDK

独立 Go 模块 `github.com/vincent-vinf/confhub/sdk/go`，Go 1.23+。

公开入口：`New(Options)`、`Get(ctx, Key)`、`Subscribe(ctx, Key, Callback)`、`Unsubscribe(Key)`、`Close(ctx)`。

安装、完整示例、缓存和回调语义见仓库 [docs/sdk.md](../../docs/sdk.md)。

## 客户端认证

服务端默认要求客户端使用控制台账号认证。设置 `Options.Username` 和 `Options.Password`（`Options.Account` 是用户名的别名）后，SDK 自动调用 `/api/client/login`，缓存短期令牌并在 401 时重新登录一次。账号必须拥有目标 namespace/group 的 `config.read`；无权限返回 `ErrForbidden`，凭证无效返回 `ErrUnauthorized`。

```go
client, err := confhub.New(confhub.Options{
    Addresses: []string{"https://confhub.example.com"},
    Username:  "billing",
    Password:  os.Getenv("CONFHUB_PASSWORD"),
})
```

这些凭据只适用于 HTTP/WebSocket；NATS 不传 ConfHub 凭据。明文 HTTP 会暴露密码和令牌；生产环境应使用 HTTPS。

## 可选 NATS 传输

> 兼容性：从 `sdk/go/v1.2.0` 起，SDK 不再自己建立 NATS 连接。原先通过
> `NATSOptions.CAFile/CertFile/KeyFile` 让 `New` 拨号的用法会直接报错，需要改用
> `ConnectNATS` 建连并传入 `Options.Conn`。HTTP/WebSocket 用法不受影响。

默认仍使用 HTTP 读取、WebSocket 订阅。设置 `Options.NATS` 后，`Addresses`
必须是显式 `tls://` NATS broker URL（不接受 URL 用户名或密码），不会回退到 HTTP 或 WebSocket。
SDK 自己不开连接：先用 `ConnectNATS` 建一条，再通过 `Options.Conn` 借给每个客户端：

```go
conn, err := confhub.ConnectNATS(ctx, []string{"tls://broker.example.com:4222"}, 2*time.Second, confhub.NATSOptions{
    CAFile:       "/etc/confhub/ca.pem",
    CertFile:     "/etc/confhub/client.pem",
    KeyFile:      "/etc/confhub/client-key.pem",
    App:          "billing",
    PollInterval: 2 * time.Second,
})
if err != nil {
    return err
}
defer conn.Close() // 连接归调用方所有，SDK 只借用、不会关闭

client, err := confhub.New(confhub.Options{
    Addresses: []string{"tls://broker.example.com:4222"},
    NATS:      &confhub.NATSOptions{App: "billing"},
    Conn:      conn,
})
```

一个进程每个 `App` 只应有一条连接：多个客户端（配置读取、watch、各子系统）共享同一条连接，`Close(ctx)` 只取消该客户端的订阅和轮询，不会关闭连接。`App` 相同即可共享；不同 `App` 需要不同连接，因为 inbox 前缀 `_INBOX.confhub.<App>` 是连接级的。

三份 PEM 文件由 `ConnectNATS` 消费，均为必填；SDK 使用提供的私有 CA 验证 broker 的证书和主机名，要求 TLS 1.2 或以上，不使用系统根证书或关闭验证。连接失败时后台重连，只拨号到显式配置的 broker。请按常规调用 `Close(ctx)` 结束该客户端的订阅；连接本身由调用方 `Close()`。

必填的 `App` 取代 `InboxPrefix`，表示配置互信组。SDK 从 `billing` 派生 `confhub.client.v1.get.billing` 和 `_INBOX.confhub.billing`；Broker 必须通过 `verify_and_map` 限制应用只发布自己的请求并订阅 `_INBOX.confhub.billing.>`（原生客户端可追加一级或两级后缀）。同组副本可以共用证书和 App 且彼此互信；不同组必须用独立证书与私钥。可选 `NATSOptions.Subject` 仍是请求前缀；须与服务端和 Broker ACL 一致。

NATS v1 不兼容旧版分帧协议，请同时升级 SDK 与服务端。单次请求最多 256 KiB，只接收一条编码 JSON 回复，大小受 Broker 协商的 `max_payload` 限制：`{"status":"ok","snapshot":{...}}`，删除仍使用现有 tombstone。其他状态为 `unauthorized`（`ErrUnauthorized`）、`forbidden`（`ErrForbidden`）、`too_large`（`ErrTooLarge`）、`bad_request`（`ErrBadRequest`）或 `unavailable`（`ErrUnavailable`）。

NATS 模式下，`Subscribe` 首先通过 `Get` 读取快照，然后每个轮询周期（默认 2 秒，最短 100 毫秒）只向 `<Subject>.digest.<App>` 请求一次**版本摘要**（key 的 sequence/revision/id），只有摘要变了的 key 才会重新 `Get` 完整配置。一次轮询最多带 64 个 key，超过则分块。它不是推送，因而可能跳过两次轮询之间发生的中间版本，包括短暂删除。只通知观察到的变化，并按常规处理删除和回调去重。broker 无响应时仍可读取已有的内存或磁盘缓存；服务端没有 digest responder（旧版本）时，SDK 会自动退回逐 key 读取。

NATS 的磁盘缓存按传输类型、broker 地址、标签、请求 subject、inbox 前缀和客户端叶证书 SHA-256 指纹隔离；证书文件路径不参与计算。已有缓存按设计可离线读取，此时不会重新检查 broker 授权。若不允许读取持久化的离线快照，请不要设置 `Options.CacheDir`（内存缓存仍会保留到进程内客户端关闭）。
