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

账号必须拥有目标 namespace/group 的 `config.read`；无权限抛出 `Forbidden`，凭证无效抛出 `Unauthorized`。凭证同时适用于 HTTP/WebSocket 和 NATS。NATS 仍使用 Broker mTLS 保护传输，但用户授权由服务端按账号检查；NATS 请求会携带账号密码。明文 HTTP 会暴露密码和令牌；生产环境应使用 HTTPS。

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
        inbox_prefix="_INBOX.myapp",
    )
    async with AsyncClient(["tls://broker.example.org:4222"], nats=options) as client:
        key = Key("service.yaml")
        print((await client.get(key)).content)
        await client.subscribe(key, lambda value: print(value.deleted, value.content))
        # 保持上下文打开以接收后续变更。
```

传入 `nats=` 后，`addresses` 仅接受不含用户信息的 `tls://` broker URL；不再使用 HTTP 或 WebSocket，也不会回退到 HTTP。不传 `nats=` 时，原 HTTP/WS 行为不变。`Client` 同样接受 `nats=`。

NATS 要求客户端证书和私钥、PEM 格式的私有 CA、服务器证书及主机名验证，最低 TLS 1.2。配置由 `inbox_prefix` 区分应用，格式为 `_INBOX.<token>`，其中单个 token 只允许 ASCII 字母、数字、`_` 和 `-`，最多 152 字节（完整回复 subject 含唯一后缀，最多 192 字节）。Broker 权限应只允许应用发布到 `<subject>.<token>` 并订阅自己的 `<inbox_prefix>.*`，例如 `confhub.client.v1.get.billing` 和 `_INBOX.billing.*`，不应授予其他应用的请求或 inbox 权限。`subject` 是请求前缀，默认为 `confhub.client.v1.get`，可改为最多 128 字节的字面前缀：每个由 `.` 分隔的 token 只允许 ASCII 字母、数字、`_` 和 `-`，且不能以 `_INBOX.` 开头。

每次 Get 使用独立的回复 subject。`C`（后续还有数据）和 `F`（最后一帧）在标记字节后携带 4 字节无符号大端偏移量，再跟 JSON 数据片段；偏移量必须等于已接收的数据长度。每帧（含标记和偏移量）最多 32 KiB，拼接后的 JSON 最多 8 MiB。`E` 是一个单字节错误帧。

订阅通过 NATS 定期获取当前快照（`poll_interval` 默认 2 秒，最小 0.1 秒），去重并报告变更和删除；轮询不会重放两次请求之间的每个版本。Get 和轮询共用原有的缓存及版本检查，broker 不可用时可以读取上次缓存的配置。NATS 磁盘缓存按传输类型、broker、路由标签、请求 subject、inbox 前缀和客户端叶证书的 SHA-256 指纹隔离；移动证书文件不影响缓存，换证会切换缓存命名空间。退出上下文或调用 `close()` 会停止轮询并关闭连接。
