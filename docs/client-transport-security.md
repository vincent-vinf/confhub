# 控制台 HTTPS 与业务客户端 NATS 密码认证

控制台 HTTPS、业务客户端传输和 Cloud/Edge 复制独立配置。业务 HTTP/WebSocket 由 `CONFHUB_CLIENT_HTTP` 控制，业务 NATS 由 `CONFHUB_CLIENT_NATS` 控制；两者可以同时开启，也可以只开一个。`CONFHUB_CLIENT_AUTH` 只控制 [HTTP/WebSocket 账号认证](users-permissions.md#客户端认证)；NATS 始终由 Broker 的 密码认证和 subject ACL 决定可读的配置分组，不接受 ConfHub 凭据。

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
| `CONFHUB_CLIENT_NATS_URL` | 一个或多个逗号分隔的 `nats://` Broker 地址，不允许 URL 携带凭据。 |
| `CONFHUB_CLIENT_NATS_SUBJECT` | 请求 subject 前缀，默认 `confhub.client.v2`。**必须包含站点**，例如 `confhub.client.v2.edge-01`。读取 subject 为 `<prefix>.read.<namespace>.<group>`，回复为 `confhub.reply.v2.<site>.read.<namespace>.<group>.<nonce>`；`namespace` 和 `group` 各限 `[A-Za-z0-9_-]{1,64}` 且必须各占一个 subject token。 |
| `CONFHUB_CLIENT_NATS_USER` / `CONFHUB_CLIENT_NATS_PASSWORD` | Responder 的专用 Broker 用户名和密码。仅从环境注入，不接受凭据 flags。 |

CLI 对应 `--client-http=false`、`--client-nats=true`、`--client-nats-url`、`--client-nats-subject` 等。仅开启 NATS 时，业务 responder 没有连接 Broker 或数据未就绪，`/health/ready` 返回 503，不回退到 HTTP。

使用 [Broker ACL 示例](../deploy/nats-acl.conf.example) 为 responder 和各读取角色分别配置密码与权限，不使用匿名用户，不把复制连接的权限授予业务角色。namespace/group 是最小授权单位：`edge-01` 可读 `fleet/edge-01` 和 `fleet/edge-shared`；`edge-01-agent` 只可读 `fleet/edge-01-agent`。同组用户可读组内所有配置；如需文件级隔离，另建分组。Responder 仅订阅本站请求并发布允许的分组回复；读取者仅发布授权请求并订阅同组精确回复，不使用 `_INBOX`。

**NATS 链路不加密、不验证 Broker 身份，密码及配置均为明文传输。** 仅在隔离且可信的网络使用，限制端口可达范围。Broker 侧优先保存 bcrypt 摘要，客户端使用原始密码。通过私有环境注入凭据，不放在 URL、参数、源码或日志中。撤权时更新 Broker ACL 并断开旧会话；重新读取必须得到 Broker 的实时授权结果，已交付的内容无法收回。

参考 [环境变量示例](../deploy/nats-client.conf.example) 设置地址、站点前缀和 responder 账号，私下注入密码后启动：

```sh
docker compose -f compose.yaml -f compose.https.yaml -f compose.nats.yaml up -d --build
```

NATS overlay 默认关闭 HTTP 客户端通道；只有明确设置 `CONFHUB_CLIENT_HTTP=true` 才会同时提供 HTTP。该 overlay 不启动 Broker，Broker 地址需从 ConfHub 容器可达。SDK 需配置各角色自己的 Broker 用户名和密码，以及带站点的 subject 前缀，见 [Go/Python SDK](sdk.md#nats-密码认证)。

这是 NATS v2 的不兼容原地升级：请求 subject 从每 App 的 `confhub.client.v1.get.<app>` 改为每配置分组的 `confhub.client.v2.<site>.read.<namespace>.<group>`，回复从 `_INBOX.confhub.<app>.>` 改为同组 `confhub.reply.v2.<site>.read.<namespace>.<group>.<nonce>`。切换前同时更新服务端、SDK、Broker 用户与 ACL，不要混跑 v1 客户端和 v2 responder。namespace 和 group 只来自 subject，请求正文不带这两项（`get` 为 `{"op":"get","data_id":"<name>","tags":{...}}`，`digest` 为 `{"op":"digest","data_ids":[...],"tags":{...}}`，单次最多 64 个 id，且一次只查一个 namespace/group 组合）。配置正文不再有产品级 1 MiB 上限；单条回复受 Broker 协商的 `max_payload` 限制（示例配置为 1 MiB），不再有独立的 768 KiB 常量。协议请求上限仍为 256 KiB，不支持分片。v2 失败不会回退到 v1 或 HTTP，也不会复用 v1 缓存。

## 验证

`tests/client-nats-password.sh` 启动临时 Broker，验证密码登录及分组 ACL；Cloud/Edge 复制另行验证。
