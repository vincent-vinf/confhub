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
import os

from confhub import AsyncClient, Key, NATSOptions


async def watch() -> None:
    options = NATSOptions(
        user=os.environ["CONFHUB_NATS_USER"],
        password=os.environ["CONFHUB_NATS_PASSWORD"],
        subject=os.environ["CONFHUB_NATS_SUBJECT"],
    )
    key = Key(
        "service.yaml",
        namespace=os.environ["CONFHUB_NAMESPACE"],
        group=os.environ["CONFHUB_GROUP"],
    )
    async with AsyncClient([os.environ["CONFHUB_NATS_URL"]], nats=options) as client:
        print((await client.get(key)).content)
        await client.subscribe(key, lambda value: print(value.deleted, value.content))
        # 保持上下文打开以接收后续变更。
```

`Client` 和 `AsyncClient` 都接受 `nats=`；不传时，原 HTTP/WS 行为不变。NATS 模式只接受不含用户信息的 `nats://` 和 `tls://` broker URL，不使用 HTTP 或 WebSocket。

- **认证：** `NATSOptions()` 或同时传入 `user="", password=""` 均不发送用户名或密码。若需密码认证，必须同时传入非空的 `user` 和 `password`；SDK 在首连和重连时发送这对凭据，即使 broker 未声明要求认证。是否允许匿名或对凭据做校验由 broker 决定；Fleet 部署仍须提供其配置的凭据。NATS 用户名和密码由应用从环境变量或其他安全来源读取，SDK 不自动读取，也不能从远程配置取得首连密码。
- **TLS：** 使用 `tls://broker.example.org:4222`，或保留 `nats://` 并传入 `NATSOptions(tls=True)`。默认使用系统信任根并校验 broker 的证书及主机名；可用 `ca_file="broker-ca.pem"` 指定信任根。可同时提供 `cert_file="client.pem"` 和 `key_file="client.key"` 以使用 mTLS（私钥须无需口令）。指定 CA 文件或客户端证书也会启用 TLS。
- **连接模式：** 只有传入 `tls=True` 或 TLS 文件时才允许混用 `tls://` 和 `nats://`。一旦启用 TLS，所有显式配置的地址（包括 `nats://`）都要求 TLS，验证失败不会降级为明文。只使用 `nats://` 且未启用 TLS 时为明文；`tls=False` 也可以显式指定明文，但不能与 `tls://` 或证书选项同时使用。明文客户端会拒绝要求 TLS 的 broker，不会自行升级。重连和故障切换不使用 broker 通告的地址。

**明文只在隔离且可信的网络使用：** 明文 NATS 无法验证 broker 身份，密码和配置内容均以明文传输。不要在 URL、命令行、日志或远程配置中放置密码。

`subject` 是请求前缀，默认 `confhub.client.v2`，Fleet 部署时应包含站点，例如 `confhub.client.v2.edge-01`。SDK 按 `Key` 拼接 `confhub.client.v2.edge-01.read.<namespace>.<group>` 并订阅同一分组的 `confhub.reply.v2.edge-01.read.<namespace>.<group>.<nonce>`，没有 `_INBOX` 前缀。namespace 和 group 各限 `[A-Za-z0-9_-]{1,64}` 且只来自 subject；请求正文不带这两项。Broker 按用户配置 ACL，客户端只能发布已授权分组的请求、订阅相应分组的回复。需要不同访问权限的文件必须放在不同的组。

NATS v2 不兼容 v1 的每 App subject、`_INBOX` 回复和 app→用户映射，请同时升级 SDK 与服务端。单次请求最多 256 KiB，只接收一条编码 JSON 回复，大小受 Broker 协商的 `max_payload` 限制：`{"status":"ok","snapshot":{...}}`，删除仍使用现有 tombstone。其他状态为 `unauthorized`（`Unauthorized`）、`forbidden`（`Forbidden`）、`too_large`（`TooLarge`）、`bad_request`（`BadRequest`）或 `unavailable`（`Unavailable`）。v2 失败不会回退到 v1 或 HTTP，也不复用 v1 缓存。

订阅通过 NATS 定期逐 key 获取当前快照（`poll_interval` 默认 2 秒，最小 0.1 秒），去重并报告变更和删除；轮询不会重放两次请求之间的每个版本。每次读取（包括订阅首读及轮询）都需要 broker 授权并收到有效回复；错密、撤权、超时或无法确认权限时不会返回旧的内存或磁盘快照。NATS 仍会检查在线快照的版本并可保存磁盘快照；磁盘缓存按 broker 地址集、路由标签、请求 subject、用户名（或匿名）、明文/TLS 模式及客户端证书隔离，条目按 namespace/group/Data ID 隔离，不复用 v1 缓存。密码不参与缓存键或文件名，轮换密码不改变缓存域。退出上下文或调用 `close()` 会停止轮询并关闭连接。
