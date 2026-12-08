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

凭证同时适用于 HTTP/WebSocket 和 NATS。NATS 仍使用 Broker mTLS 保护传输，但用户授权由服务端按账号检查；NATS 请求会携带账号密码。明文 HTTP 会暴露密码和令牌；生产环境应使用 HTTPS。

## 可选 NATS 传输

默认仍使用 HTTP 读取、WebSocket 订阅。设置 `Options.NATS` 后，`Addresses`
必须是显式 `tls://` NATS broker URL（不接受 URL 用户名或密码），不会回退到 HTTP 或 WebSocket：

```go
client, err := confhub.New(confhub.Options{
    Addresses: []string{"tls://broker.example.com:4222"},
    NATS: &confhub.NATSOptions{
        CAFile:      "/etc/confhub/ca.pem",
        CertFile:    "/etc/confhub/client.pem",
        KeyFile:     "/etc/confhub/client-key.pem",
        InboxPrefix: "_INBOX.billing",
        PollInterval: 2 * time.Second,
    },
})
```

三份 PEM 文件均为必填；SDK 使用提供的私有 CA 验证 broker 的证书和主机名，要求 TLS 1.2 或以上，不使用系统根证书或关闭验证。连接失败时后台重连，只拨号到显式配置的 broker。请按常规调用 `Close(ctx)` 结束连接和订阅。

例如应用 `billing` 的 broker ACL 只应允许发布 `confhub.client.v1.get.billing`，并订阅自己的 `_INBOX.billing.*`。SDK 将应用标识追加到 `NATSOptions.Subject` 所配置的前缀；前缀须与服务端一致。自定义前缀最长 128 字节，由 `.` 分隔的字母、数字、`_` 或 `-` token 组成，不能以 `_INBOX.` 开头。`InboxPrefix` 必填，格式为 `_INBOX.<token>`，其中 token 只能包含字母、数字、`_` 和 `-`；不同应用应使用不同 token。每次读取使用 `_INBOX.<token>.<唯一 token>` 回复，完整 subject 最长 192 字节。SDK 与服务端须使用相同的分帧协议：`C` 和 `F` 后是 4 字节大端偏移量，再跟 JSON 字节，每帧最多 32 KiB。偏移量不连续时拒绝该回复。

NATS 模式下，`Subscribe` 首先通过 `Get` 读取快照，然后为每个已订阅键轮询当前快照（默认 2 秒，最短 100 毫秒）。它不是推送，因而可能跳过两次轮询之间发生的中间版本，包括短暂删除。只通知观察到的变化，并按常规处理删除和回调去重。broker 无响应时仍可读取已有的内存或磁盘缓存。

NATS 的磁盘缓存按传输类型、broker 地址、标签、请求 subject、inbox 前缀和客户端叶证书 SHA-256 指纹隔离；证书文件路径不参与计算。已有缓存按设计可离线读取，此时不会重新检查 broker 授权。若不允许读取持久化的离线快照，请不要设置 `Options.CacheDir`（内存缓存仍会保留到进程内客户端关闭）。
