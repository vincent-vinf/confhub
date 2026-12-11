# 控制台 HTTPS 与业务客户端 NATS mTLS

控制台 HTTPS、业务客户端传输和 Cloud/Edge 复制独立配置。业务 HTTP/WebSocket 由 `CONFHUB_CLIENT_HTTP` 控制，业务 NATS 由 `CONFHUB_CLIENT_NATS` 控制；两者可以同时开启，也可以只开一个。`CONFHUB_CLIENT_AUTH` 只控制 [HTTP/WebSocket 账号认证](users-permissions.md#客户端认证)；NATS 始终由 Broker 的 mTLS 证书映射和 subject ACL 决定可读的配置分组，不接受 ConfHub 凭据。

## 控制台 HTTPS

`CONFHUB_HTTPS=true`（或 `--https`）会将同一个监听端口切换为 HTTPS，不另开明文端口。管理会话 Cookie 自动加 `Secure`。如果仍启用业务 HTTP，SDK 现在应使用 `https://`，WebSocket 使用 `wss://`。云边复制若选择 WebSocket，需同步更新边缘的上游地址为 `wss://`，并在边缘信任上游证书。

- 默认在 `CONFHUB_HTTPS_DIR`（容器内 `/app/tls`）自动生成并持久化自签名证书。`console.crt` 是可分发的公开证书，`console.pem` 包含私钥，禁止复制到客户端。`CONFHUB_HTTPS_HOSTS` 是生成时的逗号分隔 SAN，默认 `localhost,127.0.0.1,::1`；应在首次启动前包含用户实际访问的域名。重启不会重新生成；SAN 变更、到期或疑似泄露时需要受控更换。
- 正式环境可同时设置 `CONFHUB_HTTPS_CERT_FILE` 和 `CONFHUB_HTTPS_KEY_FILE`，读取挂载的证书链和私钥，而不是自动生成。自签名方案必须在浏览器或客户端中通过可信渠道导入公开证书，不要跳过验证。

使用默认 PostgreSQL Compose：

```sh
docker compose -f compose.yaml -f compose.https.yaml up -d --build
docker compose -f compose.yaml -f compose.https.yaml cp app:/app/tls/console.crt ./console.crt
curl --cacert ./console.crt https://localhost:8080/health/ready
```

如需使用 8443，在 `.env` 设置 `CONFHUB_PORT=8443`；HTTPS overlay 复用该宿主端口，不需要另开明文端口。

HTTPS overlay 为实例挂载同一个仅服务容器可访问的证书卷，并切换本地健康检查。不要删除卷来执行正常重启。MySQL/只读模板也可作为第一个 `-f` 文件。仅启用 HTTPS 的部署仍应通过防火墙或网关限制管理端口可达范围。

## 业务客户端 NATS

| 环境变量 | 用途 |
| --- | --- |
| `CONFHUB_CLIENT_HTTP` | 默认 `true`；设为 `false` 后，`/api/client/config` 和 `/api/client/watch` 都返回 404；管理 API 和复制不受影响。 |
| `CONFHUB_CLIENT_NATS` | 默认 `false`；设为 `true` 启动业务读取 responder。 |
| `CONFHUB_CLIENT_NATS_URL` | 一个或多个逗号分隔的 `tls://` Broker 地址。 |
| `CONFHUB_CLIENT_NATS_SUBJECT` | 请求 subject 前缀，默认 `confhub.client.v2`。**必须包含站点**，例如 `confhub.client.v2.edge-01`。读取 subject 为 `<prefix>.read.<namespace>.<group>`，回复为 `confhub.reply.v2.<site>.read.<namespace>.<group>.<nonce>`；`namespace` 和 `group` 各限 `[A-Za-z0-9_-]{1,64}` 且必须各占一个 subject token。 |
| `CONFHUB_CLIENT_NATS_CA_FILE` | 用于验证 Broker 证书和主机名的 PEM CA。 |
| `CONFHUB_CLIENT_NATS_CERT_FILE` / `CONFHUB_CLIENT_NATS_KEY_FILE` | ConfHub responder 用来建立 mTLS 的客户端证书和私钥。不要使用 HTTPS 控制台或应用自己的私钥。 |

CLI 对应 `--client-http=false`、`--client-nats=true`、`--client-nats-url`、`--client-nats-subject` 等。仅开启 NATS 时，业务 responder 没有连接 Broker 或数据未就绪，`/health/ready` 返回 503，不回退到 HTTP。

使用 [`deploy/nats-acl.conf.example`](../deploy/nats-acl.conf.example) 配置专用业务 Broker，或使用隔离的专用 NATS 账号并施加等价的严格 ACL。不要复用已有宽权限账号、导入/导出这些业务 subject，或与 Cloud/Edge 复制通道混用。Broker 必须通过 `verify_and_map: true` 校验并映射客户端证书；示例用户对应证书的 email SAN，Broker 证书的 SAN 必须覆盖客户端拨号用的 DNS/IP。

一个配置分组（group）是 NATS 读取的授权单位。一张客户端证书对应 ACL 中的一个用户，并映射到一个或多个分组；分组列表就是该证书可读的全部范围。主站证书（例如 fleet/cloud 或 fleet/edge-01）可以读取其 ACL 列出的多个分组，例如 `fleet.edge-01` 与 `fleet.edge-shared`；agent 证书只能读取自己的 agent 分组，例如 `fleet.edge-01-agent`。增加可读分组只需在 ACL 中增加对应 subject，删掉它即撤销该分组的读取。

同组即互信：同一分组的多个 agent 共用一套证书和私钥，彼此可以读取组内任何配置，也能订阅同组回复，无法在组内做文件级隔离。需要文件级保密时必须拆分成分组，并为每组签发独立证书。回复 subject 固定在请求所在分组的回复前缀内（`confhub.reply.v2.<site>.read.<namespace>.<group>.<nonce>`），所以 agent 证书连其他分组的回复都无法订阅。responder 使用主站证书，以 `confhub.client.v2.<site>.read.*.*` 队列订阅接收请求，并只能向 ACL 允许的分组回复前缀发布回复；客户端只发布自己的 `<prefix>.read.<namespace>.<group>` 并订阅同一个分组的精确回复 subject。协议中没有 `_INBOX` subject。

每次读取的授权完全由 Broker 的证书映射和 subject ACL 决定：ConfHub 不再把 App 映射为本地用户，也不在 NATS 路径上检查 `config.read`。账号、客户端令牌和 `config.read` 授权仍适用于 HTTP/WebSocket，但不会参与 NATS 读取。NATS 不传 ConfHub 用户名、密码或令牌，`CONFHUB_CLIENT_AUTH=optional/off` 也不放行未授权的 NATS 读取。撤销读取需要修改并重新加载 Broker ACL；已经交付的配置和离线缓存不会因撤销授权而擦除。

在 `.env` 设置 `CONFHUB_CLIENT_NATS_URL=tls://nats.example.internal:4222` 和带站点的 `CONFHUB_CLIENT_NATS_SUBJECT=confhub.client.v2.edge-01`，在 `./data/nats-confhub/` 放入 responder 的 `ca.crt`、`client.crt` 和 `client.key`（容器 UID 10001 可读私钥，不对其他用户放开），再启动：

```sh
docker compose -f compose.yaml -f compose.https.yaml -f compose.nats.yaml up -d --build
```

NATS overlay 默认关闭 HTTP 客户端通道；只有明确设置 `CONFHUB_CLIENT_HTTP=true` 才会同时提供 HTTP。该 overlay 不启动 Broker，Broker 地址需从 ConfHub 容器可达。SDK 需配置 Broker CA、客户端证书与私钥，以及带站点的 subject 前缀，见 [Go/Python SDK](sdk.md#nats-mtls)。

这是 NATS v2 的不兼容原地升级：请求 subject 从每 App 的 `confhub.client.v1.get.<app>` 改为每配置分组的 `confhub.client.v2.<site>.read.<namespace>.<group>`，回复从 `_INBOX.confhub.<app>.>` 改为同组 `confhub.reply.v2.<site>.read.<namespace>.<group>.<nonce>`。切换前同时更新服务端、SDK、证书映射与 ACL，不要混跑 v1 客户端和 v2 responder。namespace 和 group 只来自 subject，请求正文不带这两项（`get` 为 `{"op":"get","data_id":"<name>","tags":{...}}`，`digest` 为 `{"op":"digest","data_ids":[...],"tags":{...}}`，单次最多 64 个 id，且一次只查一个 namespace/group 组合）。配置正文不再有产品级 1 MiB 上限；单条回复受 Broker 协商的 `max_payload` 限制（示例配置为 1 MiB），不再有独立的 768 KiB 常量。协议请求上限仍为 256 KiB，不支持分片。v2 失败不会回退到 v1 或 HTTP，也不会复用 v1 缓存。

## 验证

`tests/client-nats-mtls.sh` 是使用 Docker、OpenSSL 和 Go 的业务 NATS 验证入口，使用严格 ACL 示例启动临时 Broker。验证应覆盖证书映射、同组读取、跨组发布/订阅拒绝、单消息大小上限及删除标记。Cloud/Edge 复制另行验证。
