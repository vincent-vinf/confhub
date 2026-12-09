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
        app="myapp",
    )
    async with AsyncClient(["tls://broker.example.org:4222"], nats=options) as client:
        key = Key("service.yaml")
        print((await client.get(key)).content)
        await client.subscribe(key, lambda value: print(value.deleted, value.content))
        # 保持上下文打开以接收后续变更。
```

传入 `nats=` 后，`addresses` 仅接受不含用户信息的 `tls://` broker URL；不再使用 HTTP 或 WebSocket，也不会回退到 HTTP。不传 `nats=` 时，原 HTTP/WS 行为不变。`Client` 同样接受 `nats=`。

NATS 要求客户端证书和私钥、PEM 格式的私有 CA、服务器证书及主机名验证，最低 TLS 1.2。必填的 `app` 取代 `inbox_prefix`，表示配置互信组。SDK 从 `myapp` 派生 `confhub.client.v1.get.myapp` 和 `_INBOX.confhub.myapp`；Broker 必须通过 `verify_and_map` 限制应用只发布自己的请求并订阅 `_INBOX.confhub.myapp.>`（原生客户端可追加一级或两级后缀）。同组副本可以共用证书和 App 且彼此互信；不同组必须用独立证书与私钥。可选 `subject` 仍是请求前缀；须与服务端和 Broker ACL 一致。

NATS v1 不兼容旧版分帧协议，请同时升级 SDK 与服务端。单次请求最多 256 KiB，只接收一条编码 JSON 回复，大小受 Broker 协商的 `max_payload` 限制：`{"status":"ok","snapshot":{...}}`，删除仍使用现有 tombstone。其他状态为 `unauthorized`（`Unauthorized`）、`forbidden`（`Forbidden`）、`too_large`（`TooLarge`）、`bad_request`（`BadRequest`）或 `unavailable`（`Unavailable`）。

订阅通过 NATS 定期获取当前快照（`poll_interval` 默认 2 秒，最小 0.1 秒），去重并报告变更和删除；轮询不会重放两次请求之间的每个版本。Get 和轮询共用原有的缓存及版本检查，broker 不可用时可以读取上次缓存的配置。NATS 磁盘缓存按传输类型、broker、路由标签、请求 subject、inbox 前缀和客户端叶证书的 SHA-256 指纹隔离；移动证书文件不影响缓存，换证会切换缓存命名空间。退出上下文或调用 `close()` 会停止轮询并关闭连接。
