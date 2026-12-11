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

本分支的 NATS 传输仅支持用户名和密码，替代原有的 `CAFile`、`CertFile` 和 `KeyFile`。HTTP/WebSocket 用法不变。`ConnectNATS` 只接受显式 `nats://` broker URL，不接受 URL 中的凭据；凭据通过 `NATSOptions.User` 和 `NATSOptions.Password` 传入。SDK 不读取凭据环境变量，由应用入口从部署环境读取并校验，不要把密码放在 URL、命令行、远程配置或日志中。

`New` 不拨号：先用 `ConnectNATS` 建连，再通过 `Options.Conn` 借给每个客户端。以下示例中的 `user` 和 `password` 已由应用入口读入：

```go
conn, err := confhub.ConnectNATS(ctx, []string{"nats://broker.example.com:4222"}, 2*time.Second, confhub.NATSOptions{
    User:     user,
    Password: password,
})
if err != nil {
    return err
}
defer conn.Close() // 连接归调用方所有，SDK 只借用、不会关闭

client, err := confhub.New(confhub.Options{
    NATS: &confhub.NATSOptions{Subject: "confhub.client.v2.edge-01"},
    Conn: conn,
})
```

一个进程可按 broker 身份共享连接。`New` 的 `NATS` 配置只需提供 `Subject` 和可选的 `PollInterval`；如重复传入凭据，必须与连接一致。`Addresses` 可省略；如传入，必须与 `ConnectNATS` 的 broker 列表一致。`Close(ctx)` 只取消 SDK 客户端的订阅和轮询；调用方负责关闭连接。

首连同步完成认证：缺少凭据在拨号前报错，错误凭据返回 `ErrUnauthorized`。成功首连后，断线只使用原凭据重连显式配置的 broker；轮换密码后由调用方重新建立连接。**NATS 连接不验证 broker 身份，也不加密密码或配置内容，仅用于隔离且可信的网络。**

`Subject` 是请求前缀，必须包含站点，默认 `confhub.client.v2`，部署时应设为例如 `confhub.client.v2.edge-01`。SDK 按 `Key` 拼接 `confhub.client.v2.edge-01.read.<namespace>.<group>` 并订阅同一分组的 `confhub.reply.v2.edge-01.read.<namespace>.<group>.<nonce>`，没有 `_INBOX` 前缀。namespace 和 group 各限 `[A-Za-z0-9_-]{1,64}` 且只来自 subject；请求正文不带这两项。Broker 的用户 ACL 决定可发布请求、订阅回复的分组。授权粒度为 namespace + group，不细分到单个文件；需要隔离的配置应放在不同分组。

NATS v2 不兼容 v1 的每 App subject、`_INBOX` 回复和 app→用户映射，请同时升级 SDK 与服务端。单次请求最多 256 KiB，只接收一条编码 JSON 回复，大小受 Broker 协商的 `max_payload` 限制：`{"status":"ok","snapshot":{...}}`，删除仍使用现有 tombstone。其他状态为 `unauthorized`（`ErrUnauthorized`）、`forbidden`（`ErrForbidden`）、`too_large`（`ErrTooLarge`）、`bad_request`（`ErrBadRequest`）或 `unavailable`（`ErrUnavailable`）。v2 失败不会回退到 v1 或 HTTP，也不复用 v1 缓存。

NATS 模式下，`Subscribe` 首先通过 `Get` 读取快照，然后每个轮询周期（默认 2 秒，最短 100 毫秒）对每个 namespace+group 组合发送一次**版本摘要**请求（`op: digest`，key 的 sequence/revision/id/deleted），只有 revision 变了的 key 才会重新 `Get` 完整配置。一次请求最多 64 个 key，超过则分块。它不是推送，因而可能跳过两次轮询之间发生的中间版本，包括短暂删除。只通知观察到的变化，并按常规处理删除和回调去重。服务端不支持 `digest` 操作时，SDK 会退回逐 key 读取。

NATS 每次读取都需要成功的在线回复。首连、断线重连、撤权、超时或 broker 无响应时，SDK 不会用内存或磁盘快照冒充读取成功。`Options.CacheDir` 仍可保存在线快照，按密码版 NATS v2、broker 地址、标签、请求 subject 和用户名隔离；条目按 namespace、group 和 Data ID 区分，密码不参与缓存键。HTTP/WebSocket 的缓存行为不变。
