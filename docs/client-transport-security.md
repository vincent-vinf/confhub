# 控制台 HTTPS 与业务客户端 NATS mTLS

业务 NATS 传输不携带控制台账号，按客户端证书和 Broker subject ACL 授权。启用 `CONFHUB_CLIENT_NATS=true` 时必须同时设置 `CONFHUB_CLIENT_AUTH=off`；服务端会拒绝同时启用 HTTP/WS 账号认证和 NATS 业务传输，避免出现一条绕过账号授权的读取路径。HTTP/WebSocket 的账号认证见 [users-permissions.md](users-permissions.md#客户端认证)。

控制台 HTTPS、业务客户端传输和 Cloud/Edge 复制是独立设置。服务监听 HTTP，业务客户端默认使用 HTTP 拉取和 WebSocket 订阅并要求账号认证，业务 NATS 关闭。**HTTPS 只保护传输，不替代账号认证；匿名读取是否允许由 `CONFHUB_CLIENT_AUTH` 控制。**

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

HTTPS overlay 为实例挂载同一个仅服务容器可访问的证书卷，并切换本地健康检查。不要删除卷来执行正常重启。MySQL/只读模板也可作为第一个 `-f` 文件。仅启用 HTTPS 的部署仍应通过防火墙或网关限制管理端口可达范围。

## 业务客户端 NATS

| 环境变量 | 用途 |
| --- | --- |
| `CONFHUB_CLIENT_HTTP` | 默认 `true`；设为 `false` 后，`/api/client/config` 和 `/api/client/watch` 都返回 404；管理 API 和复制不受影响。 |
| `CONFHUB_CLIENT_NATS` | 默认 `false`；设为 `true` 启动业务读取 responder。 |
| `CONFHUB_CLIENT_NATS_URL` | 一个或多个逗号分隔的 `tls://` Broker 地址。 |
| `CONFHUB_CLIENT_NATS_SUBJECT` | 请求 subject 前缀，默认 `confhub.client.v1.get`。SDK 会追加应用标识，例如 `confhub.client.v1.get.example_app`。不同环境或独立边缘用不同前缀或不同 Broker/NATS 账号。 |
| `CONFHUB_CLIENT_NATS_CA_FILE` | 用于验证 Broker 证书和主机名的 PEM CA。 |
| `CONFHUB_CLIENT_NATS_CERT_FILE` / `CONFHUB_CLIENT_NATS_KEY_FILE` | ConfHub responder 用来连接 Broker 的客户端证书和私钥。不要使用 HTTPS 控制台或应用自己的私钥。 |

CLI 对应 `--client-http=false`、`--client-nats=true`、`--client-nats-url` 等。仅开启 NATS 时，业务 responder 没有连接 Broker 或数据未就绪，`/health/ready` 返回 503，不回退到 HTTP。

**Broker 必须要求并验证客户端证书**，推荐使用专用 CA，并用 `verify_and_map: true` 将每个客户端证书映射到单独的 NATS 用户。参见 [`deploy/nats-client.conf.example`](../deploy/nats-client.conf.example)。Broker 证书需要包含拨号用的 DNS/IP（SAN），客户端证书需要有 `clientAuth` 用途以及与示例授权规则匹配的 email SAN。每个应用使用独立证书、私钥和应用标识 `<app>`；只允许对应的 NATS 用户发布 `<前缀>.<app>` 和订阅自己的 `_INBOX.<app>.*`。**不要给应用通配请求发布权限**，否则它可以冒充其他应用。ConfHub 仅在请求 subject 和回复 inbox 的应用标识一致时回复。不要给应用发布 inbox、订阅请求 subject、订阅其他应用 inbox 或访问云边复制 subject 的权限。若使用 NATS 集群，所有可拨号节点都必须实施同样的 mTLS 和授权策略。

如已运行合规的 Broker，在 `.env` 设置 `CONFHUB_CLIENT_NATS_URL=tls://nats.example.internal:4222`，在 `./data/nats-confhub/` 放入 responder 的 `ca.crt`、`client.crt` 和 `client.key`（容器 UID 10001 可读私钥，不对其他用户放开），再启动：

```sh
docker compose -f compose.yaml -f compose.https.yaml -f compose.nats.yaml up -d --build
```

NATS overlay 默认关闭 HTTP 客户端通道；只有明确设置 `CONFHUB_CLIENT_HTTP=true` 才会同时提供 HTTP。该 overlay 不启动 Broker，Broker 地址需从 ConfHub 容器可达。配置客户端时使用各自应用的证书，见 [Go/Python SDK](sdk.md#nats-mtls)。

**权限边界：** Broker 可以限制哪些应用可用此配置读取通道，但 subject 权限不会检查请求体里的命名空间或配置键。持有其应用请求 subject 权限的应用能读取该 responder 可见的配置；管理端的命名空间授权不适用于业务 NATS。如果不同应用之间也需要配置数据隔离，请使用不同配置部署和 NATS 账号/subject，或引入服务端逐配置授权。撤销 Broker 权限也不会擦除已经发给客户端的配置或其磁盘缓存。

## 验证

`tests/client-nats-mtls.sh` 使用 Docker、OpenSSL 和 Go，启动真实 NATS Broker，验证已授权应用能读取分帧的大快照和删除标记，未提供证书、使用未映射的证书、不信任 Broker CA，或尝试跨应用订阅 inbox 时被拒绝，并验证伪造其他应用 reply inbox 的请求不会得到回复。
