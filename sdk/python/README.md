# ConfHub Python SDK

Python 3.10+。提供 `Client` 和 `AsyncClient`，支持配置获取、订阅、重连、多地址故障切换和可选磁盘缓存。

```sh
python -m pip install ./sdk/python
```

```python
from confhub import Client, Key

with Client(["http://localhost:8080"]) as client:
    value = client.get(Key("service.yaml"))
    print(value.content)
```

完整示例与回调、缓存语义见仓库 [docs/sdk.md](../../docs/sdk.md)。

## 客户端认证

服务端默认要求客户端使用控制台账号认证。给 `Client` 或 `AsyncClient` 传入 `username=` 和 `password=`（`account=` 是用户名的别名）即可；SDK 自动登录、缓存短期令牌并在 401 时重新登录一次。

```python
import os

from confhub import Client, Key

with Client(
    ["https://confhub.example.com"],
    username="billing",
    password=os.environ["CONFHUB_PASSWORD"],
) as client:
    print(client.get(Key("service.yaml")).content)
```

账号必须拥有目标 namespace/group 的 `config.read`；无权限抛出 `Forbidden`，凭证无效抛出 `Unauthorized`。这些凭据只适用于 HTTP/WebSocket；NATS 不传 ConfHub 凭据。明文 HTTP 会暴露密码和令牌；生产环境应使用 HTTPS。

## 可选 NATS 业务配置传输

```sh
python -m pip install './sdk/python[nats]'
```

```python
from confhub import AsyncClient, Key, NATSOptions


async def watch() -> None:
    options = NATSOptions(
        ca_file="/etc/confhub/private-ca.pem",
        cert_file="/etc/confhub/myapp-cert.pem",
        key_file="/etc/confhub/myapp-key.pem",
        subject="confhub.client.v2.edge-01",
    )
    async with AsyncClient(["tls://broker.example.org:4222"], nats=options) as client:
        key = Key("service.yaml")
        print((await client.get(key)).content)
        await client.subscribe(key, lambda value: print(value.deleted, value.content))
        # 保持上下文打开以接收后续变更。
```

传入 `nats=` 后，`addresses` 仅接受不含用户信息的 `tls://` broker URL；不再使用 HTTP 或 WebSocket，也不会回退到 HTTP。不传 `nats=` 时，原 HTTP/WS 行为不变。`Client` 同样接受 `nats=`。

NATS 要求客户端证书和私钥、PEM 格式的私有 CA、服务器证书及主机名验证，最低 TLS 1.2。`subject` 是请求前缀，必须包含站点，默认 `confhub.client.v2`，部署时应设为例如 `confhub.client.v2.edge-01`。SDK 按 `Key` 拼接 `confhub.client.v2.edge-01.read.<namespace>.<group>` 并订阅同一分组的 `confhub.reply.v2.edge-01.read.<namespace>.<group>.<nonce>`，没有 `_INBOX` 前缀。namespace 和 group 各限 `[A-Za-z0-9_-]{1,64}` 且只来自 subject；请求正文不带这两项。Broker 必须通过 `verify_and_map` 将证书映射到一个或多个分组，客户端只能发布已授权分组的请求并订阅这些分组的回复。增加分组就是在 ACL 中增加对应 subject；同组即互信，需要文件级保密时必须拆分分组并另发证书。

NATS v2 不兼容 v1 的每 App subject、`_INBOX` 回复和 app→用户映射，请同时升级 SDK 与服务端。单次请求最多 256 KiB，只接收一条编码 JSON 回复，大小受 Broker 协商的 `max_payload` 限制：`{"status":"ok","snapshot":{...}}`，删除仍使用现有 tombstone。其他状态为 `unauthorized`（`Unauthorized`）、`forbidden`（`Forbidden`）、`too_large`（`TooLarge`）、`bad_request`（`BadRequest`）或 `unavailable`（`Unavailable`）。v2 失败不会回退到 v1 或 HTTP，也不复用 v1 缓存。

订阅通过 NATS 定期逐 key 获取当前快照（`poll_interval` 默认 2 秒，最小 0.1 秒），去重并报告变更和删除；轮询不会重放两次请求之间的每个版本。Get 和轮询共用原有的缓存及版本检查，broker 不可用时可以读取上次缓存的配置。NATS 磁盘缓存按传输类型、broker、路由标签、请求 subject 和客户端叶证书的 SHA-256 指纹隔离；移动证书文件不影响缓存，换证会切换缓存命名空间。退出上下文或调用 `close()` 会停止轮询并关闭连接。
