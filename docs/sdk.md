# Go / Python SDK

SDK 只读取配置。需要提前在控制台发布配置，并为应用使用的账号授予对应 namespace/group 的 `config.read`。服务端默认要求客户端认证；SDK 在设置账号后自动登录、缓存短期令牌，并在 401 时重新登录一次。升级到默认 `required` 的部署前，已有的匿名客户端需要配置账号，或由运维临时设为 `optional`/`off`。

## Go

独立模块位于 `sdk/go`，要求 Go 1.23+，通过 gorilla/websocket 或 nats.go 连接，不依赖服务端内部包。当前代码尚未推送或打版本标签，可在消费项目中本地接入：

```sh
go mod edit -require=github.com/vincent-vinf/confhub/sdk/go@v0.0.0
go mod edit -replace=github.com/vincent-vinf/confhub/sdk/go=/path/to/confhub/sdk/go
go mod tidy
```

```go
package main

import (
    "context"
    "fmt"
    "time"

    confhub "github.com/vincent-vinf/confhub/sdk/go"
)

func main() {
    client, err := confhub.New(confhub.Options{
        Addresses: []string{"http://192.168.20.101:8080"},
        Tags: map[string]string{"env": "production"},
        Username: "billing",      // 与控制台用户相同；Account 是别名，二者只需设置一个
        Password: "…",
        CacheDir: "./confhub-cache", // 省略时只使用内存缓存
    })
    if err != nil { panic(err) }
    defer func() {
        ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
        defer cancel()
        if err := client.Close(ctx); err != nil { fmt.Println(err) }
    }()

    key := confhub.Key{Name: "service.yaml"} // 默认 public / DEFAULT_GROUP
    ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
    value, err := client.Get(ctx, key)
    cancel()
    if err != nil { panic(err) }
    fmt.Println(value.Content, value.Version, value.Format, value.Source)

    lifetime, stop := context.WithCancel(context.Background())
    defer stop()
    if err := client.Subscribe(lifetime, key, func(ctx context.Context, value confhub.Snapshot) {
        if value.Deleted {
            fmt.Println("配置已删除")
            return
        }
        // 应用自行解析正文并替换自己的配置；耗时操作需响应 ctx.Done()。
        fmt.Println("配置更新", value.Version)
    }); err != nil { panic(err) }
    // 应用正常运行期间保持 client 与 lifetime 存活。
    time.Sleep(time.Minute)
    if err := client.Unsubscribe(key); err != nil { panic(err) }
}
```

`Get` 的错误可用 `errors.Is` 判断 `ErrNotFound`、`ErrUnavailable`、`ErrClosed`、`ErrUnauthorized`、`ErrForbidden` 和 context 取消。`ErrForbidden` 表示账号没有该 namespace/group 的读取授权；`ErrUnauthorized` 表示账号、密码或令牌无效。不存在时返回删除快照及 `ErrNotFound`。`Stop()` 发起关闭而不等待回调退出，可在回调内调用；`Wait(ctx)` 在 context 时限内等待关闭完成，但不会主动关闭客户端。`Close(ctx)` 等价于先 `Stop()` 再 `Wait(ctx)`。回调必须响应其 context，不要在回调内等待 `Wait` 或 `Close` 完成。关闭后读取、订阅及取消订阅返回 `ErrClosed`；活动客户端重复取消同一订阅不会报错。异步缓存/回调异常通过 `client.Errors()` 的有界通道报告。

### Go 订阅选项

原有 `Subscribe(ctx, key, callback)` 保持首次通知及重复订阅拒绝行为。需要不同监听方式时使用：

```go
initial, err := client.SubscribeWithOptions(lifetime, key, confhub.SubscribeOptions{
    SkipInitial: true,     // 不通知初始状态；HTTP 读取后发生的变化仍会通知
    RequireExisting: true, // 不存在时返回 ErrNotFound
    Replace: true,         // 成功读取后替换相同配置的已有订阅
}, func(ctx context.Context, value confhub.Snapshot) {
    // 后续有效状态变化。关闭可调用 client.Stop()。
})
_ = initial
_ = err
```

客户端令牌只证明密码已通过校验；每次 HTTP 读取和 WebSocket 订阅仍按账号当前授权检查。禁用账号或修改授权通常会在数秒内生效，WebSocket 会因账号 revision 变化而断开并由 SDK 重建订阅。令牌到期也会触发重连和重新登录。使用明文 HTTP 时密码和令牌没有传输保护。

Go SDK 的 `Options.Account/Username/Password` 只适用于 HTTP/WebSocket。NATS 不发送 ConfHub 凭据，使用 Broker mTLS 证书与严格 subject ACL；授权只由 Broker 决定，ConfHub 不再映射 App 到本地用户。

此接口合并初始读取与订阅注册，不需要先调用 `Get`；多地址故障切换仍可能产生多个 HTTP 请求。返回注册时的初始快照，后续通知可能在方法返回前开始执行。若应用需要依赖返回的初始内容处理通知，应在回调中等待初始内容完成初始化。替换失败保留原订阅；成功替换会取消原回调的 context，已经进入的原回调可能继续完成。传入 context 管理整个订阅生命周期，不应使用仅供一次读取的短超时 context。

默认传输通过 WebSocket 推送及重连后的当前快照恢复状态，不执行 HTTP 定时轮询。每个订阅只有一个回调执行线程，网络连接与订阅取消由 SDK 统一管理。这些新增接口与选项当前仅用于 Go SDK，Python 接口保持原有行为。

## Python

代码位于 `sdk/python`，要求 Python 3.10+，网络依赖为 aiohttp：

```sh
python -m pip install ./sdk/python
# 开发与验证：
uv venv sdk/python/.venv
uv pip install --python sdk/python/.venv/bin/python -e './sdk/python[dev]'
```

同步接口：

```python
from confhub import Client, Forbidden, Key, NotFound, Unauthorized, Unavailable

def changed(value):
    if value.deleted:
        print("配置已删除")
    else:
        print("配置更新", value.version, value.content)

with Client(
    ["http://192.168.20.101:8080"],
    tags={"env": "production"},
    username="billing",       # account= 是等价的别名
    password="…",
    cache_dir="./confhub-cache",
) as client:
    key = Key("service.yaml")
    value = client.get(key)
    print(value.content, value.version, value.format, value.source)
    client.subscribe(key, changed)
    input("按 Enter 停止订阅\n")
    client.unsubscribe(key)
```

原生 asyncio 接口：

```python
import asyncio
from confhub import AsyncClient, Forbidden, Key, Unauthorized

async def changed(value):
    if value.deleted:
        print("配置已删除")
    else:
        print("配置更新", value.version)

async def main():
    async with AsyncClient(
        ["http://192.168.20.101:8080", "http://192.168.20.102:8080"],
        tags={"env": "production"},
        account="billing",        # 与 username= 二选一；都提供时必须相同
        password="…",
        cache_dir="./confhub-cache",
    ) as client:
        key = Key("service.yaml", namespace="public", group="DEFAULT_GROUP")
        value = await client.get(key)
        print(value.content)
        await client.subscribe(key, changed)
        await asyncio.sleep(60)
        await client.unsubscribe(key)

asyncio.run(main())
```

异步客户端在首次使用的 event loop 上运行。同步入口拥有独立后台 event loop，不调用 `asyncio.run`，可在已有 event loop 的程序中构造；若在协程内调用同步方法，使用 `asyncio.to_thread`，避免阻塞应用线程。同步和异步回调都支持：同步回调在工作线程执行，异步回调在 SDK event loop 执行。回调与网络接收独立，异步回调应使用异步 I/O，同步回调应及时返回。关闭会取消回调任务；已经执行中的同步函数无法被 Python 强制终止。

Python 不存在时抛出 `NotFound`（带 `snapshot`），无服务器且无缓存抛出 `Unavailable`，关闭后抛出 `Closed`。账号密码错误抛出 `Unauthorized`，没有目标 namespace/group 的读取授权抛出 `Forbidden`。`Client` 和 `AsyncClient` 都接受 `account`、`username`、`password` 关键字参数；配置了凭证但 Broker/服务器不可达时，仍按原有规则尝试内存或磁盘缓存。异步缓存/回调异常可从 `AsyncClient.errors` 获取。

## NATS mTLS

服务端和 Broker 配置见 [部署指南](client-transport-security.md)。NATS 请求 subject 为 `<Subject>.read.<namespace>.<group>`，回复为 `confhub.reply.v2.<site>.read.<namespace>.<group>.<nonce>`，没有 `_INBOX` 前缀。选用 NATS 时，SDK 的地址改为 `tls://` Broker 地址，必须提供 CA、客户端证书与私钥，以及**带站点**的 `Subject` / `subject`（默认 `confhub.client.v2`，应设为如 `confhub.client.v2.edge-01`）。namespace 和 group 来自 `Key`，各限 `[A-Za-z0-9_-]{1,64}`；证书能读哪些分组由 Broker ACL 决定，添加分组就是添加访问。Go SDK 的订阅每个轮询周期对每个 namespace+group 组合请求一次版本摘要（单次最多 64 个 id），只有 revision 变化的 key 才重新读取；服务端尚未提供 digest responder 时自动退回逐 key 读取。摘要只返回 sequence/revision/id/deleted 元数据。Python SDK 逐 key 轮询。证书校验失败不会改用 HTTP；无网络时原有离线缓存策略仍适用。v2 失败不会回退到 v1 或 HTTP，也不复用 v1 缓存。

```go
// SDK 不开连接：一个进程每张客户端证书建一条，所有客户端借用同一条。
conn, err := confhub.ConnectNATS(ctx, []string{"tls://nats.example.internal:4222"}, 2*time.Second, confhub.NATSOptions{
    CAFile: "/run/certs/ca.crt", CertFile: "/run/certs/app.crt", KeyFile: "/run/certs/app.key",
    Subject: "confhub.client.v2.edge-01",
})
if err != nil {
    return err
}
defer conn.Close()

client, err := confhub.New(confhub.Options{
    Addresses: []string{"tls://nats.example.internal:4222"},
    NATS:      &confhub.NATSOptions{Subject: "confhub.client.v2.edge-01"},
    Conn:      conn,
})
```

```sh
python -m pip install './sdk/python[nats]'
```

```python
from confhub import Client, NATSOptions

with Client(
    ["tls://nats.example.internal:4222"],
    nats=NATSOptions(
        ca_file="/run/certs/ca.crt", cert_file="/run/certs/app.crt",
        key_file="/run/certs/app.key", subject="confhub.client.v2.edge-01",
    ),
) as client:
    ...
```

`AsyncClient` 使用同样的 `nats=` 参数。`Get`/`get()` 直接请求 NATS；`Subscribe`/`subscribe()` 按周期逐 key 通过 NATS 重新读取已订阅的键并通知变化（默认 2 秒，可通过 `PollInterval` / `poll_interval` 调整），不使用 WebSocket，也不保证捕获每个中间版本。NATS 订阅不会作为 WebSocket 连接出现在管理控制台的在线客户端列表。

`Subject` / `subject` 配置请求前缀，须与服务端、Broker ACL 中的站点一致。NATS v2 与 v1 的每 App subject、`_INBOX` 回复和 app→用户映射不兼容。请求最多 256 KiB，回复为一条编码 JSON，大小受 Broker 协商的 `max_payload` 限制；`ok` 携带快照（包括现有删除 tombstone）。`too_large` 对应 Go `ErrTooLarge` / Python `TooLarge`，`bad_request` 对应 `ErrBadRequest` / `BadRequest`；完整状态见 [API](backend-api.md#客户端读取)。明确的认证或授权拒绝、超限和无效请求不会回退到缓存；Broker 不可达时仍按原离线缓存策略处理。

## 共同语义

- 原文保持不变，返回实例 ID、配置键、流序号、编辑修订、版本、格式、命中规则和删除状态。来源 `online` / `memory` / `disk` 表示当前读取来自服务端或离线缓存。
- 自动采集 `sys.ip` 和 `sys.hostname`，可在 `Tags` / `tags` 显式覆盖。多网卡、容器和 NAT 场景建议指定希望参与灰度路由的地址。
- 同一客户端标签固定。切换标签请建立新客户端；缓存按规范化后的服务地址集合、标签及完整配置键隔离。地址应指向共享同一数据库的集群。
- 每个客户端的订阅数量不设置固定上限，每个配置只有一个回调。默认 WebSocket 模式首次订阅推送当前状态，重连后重新注册全部订阅；同一客户端最多一条有效 WebSocket 连接，新增或取消订阅会重建连接。
- 默认 WebSocket 模式故障先切换地址；全部失败后约 500ms 起指数退避，加随机抖动，最大 30s，并使用服务端 Ping/Pong 检测断线。每个地址的 HTTP/握手时限默认为 2s。
- 回调在有效版本、配置身份、命中规则、正文、格式或存在状态变化时触发。同名 beta 更新也触发回调；仅配置修订变化但当前客户端有效状态不变时不通知。快速变更或慢回调可能合并中间状态；保证收敛到最新状态，不提供每个历史版本的事件队列。
- 按流序号及实例身份抵御晚到 HTTP/旧连接结果。beta 使用 `beta=true/version=0`，全量使用 `beta=false/version:N`；rule_id 仅表示匹配规则。beta 标识会保存到磁盘缓存，离线读取仍能识别。版本号不用于单独判断内容变化。明确删除立即清除正文及磁盘文件，保留内存删除水位；重建后的主版本 1 使用新身份。服务端和 Go/Python SDK 必须一同升级。
- 获取总是先访问服务端，连接失败才回退缓存；明确的删除不会回退旧正文。首次启动断网且无缓存明确报错。返回的磁盘快照也建立排序水位，晚到的较旧在线查询不能覆盖它。
- 磁盘缓存可选，文件权限 0600，目录权限 0700，使用临时文件加原子替换。SDK 不解析、合并或注入应用配置，也不加密缓存；缓存目录应由应用自身管理。
- 同一缓存目录和地址/标签组合由一个活跃客户端管理；多个进程或客户端应各自使用独立缓存目录，避免彼此覆盖缓存文件。

## 测试

开发依赖安装后，可从仓库根目录运行 `make sdk-test sdk-check` 和 `make sdk-integration`。

```sh
cd sdk/go && go test -race ./... && go vet ./...
cd ../python
.venv/bin/python -m unittest discover -s tests -v
.venv/bin/mypy src/confhub
.venv/bin/ruff check src tests
```

单独运行时，真实服务测试会明确 skip。以下命令创建临时 PostgreSQL 与两个 ConfHub 进程，不读真实 `.env`、不写 `data/`，并在退出时清理：

```sh
python3 sdk/test-integration.py
# SDK 与服务端完整测试、race、vet：
python3 sdk/test-integration.py --full
```

已增加 Go SDK 的资源限制压测，方案与实测范围见 [load-testing.md](load-testing.md)；SDK 尚未发布到包索引或远程版本标签。
