# 控制台 HTTPS 与业务客户端 NATS mTLS

客户端账号认证与传输方式解耦：`CONFHUB_CLIENT_AUTH` 同时控制 HTTP/WebSocket 和 NATS 请求，NATS 请求携带账号密码，由 ConfHub 按当前用户授权检查，不依赖 Broker subject ACL。HTTP/WebSocket 的账号认证见 [users-permissions.md](users-permissions.md#客户端认证)。

控制台 HTTPS、业务客户端传输和 Cloud/Edge 复制是独立设置。业务 HTTP/WebSocket 由 `CONFHUB_CLIENT_HTTP` 控制，NATS 由 `CONFHUB_CLIENT_NATS` 控制；两者可以同时开启，也可以只开一个。**HTTPS/mTLS 只保护传输，不替代账号认证；匿名读取是否允许由 `CONFHUB_CLIENT_AUTH` 控制。**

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
| `CONFHUB_CLIENT_NATS` | 默认 `false`；设为 `true` 启动业务读取 responder。账号认证由 `CONFHUB_CLIENT_AUTH` 单独控制。 |
| `CONFHUB_CLIENT_NATS_URL` | 一个或多个逗号分隔的 `tls://` Broker 地址。 |
| `CONFHUB_CLIENT_NATS_SUBJECT` | 请求 subject 前缀，默认 `confhub.client.v1.get`。SDK 会追加应用标识，例如 `confhub.client.v1.get.example_app`。不同环境或独立边缘用不同前缀或不同 Broker/NATS 账号。 |
| `CONFHUB_CLIENT_NATS_CA_FILE` | 用于验证 Broker 证书和主机名的 PEM CA。 |
| `CONFHUB_CLIENT_NATS_CERT_FILE` / `CONFHUB_CLIENT_NATS_KEY_FILE` | ConfHub responder 用来建立 mTLS 的客户端证书和私钥。不要使用 HTTPS 控制台或应用自己的私钥。 |

客户端连接 NATS 时仍应使用 mTLS；Broker 可用 `verify: true` 要求并校验证书，但不需要把证书映射成 NATS 用户，也不需要配置 subject ACL。ConfHub 在每次请求中读取 `username`/`password` 并按当前用户 `config.read` 授权；未认证返回 `A`，无权限返回 `D`，其他不可用返回 `E`。如果同时启用 HTTP 和 NATS，两者使用同一认证模式。

CLI 对应 `--client-http=false`、`--client-nats=true`、`--client-nats-url` 等。仅开启 NATS 时，业务 responder 没有连接 Broker 或数据未就绪，`/health/ready` 返回 503，不回退到 HTTP。

**Broker 的 transport 安全与业务授权分离**：示例 [`deploy/nats-client.conf.example`](../deploy/nats-client.conf.example) 使用 `verify: true` 要求客户端证书，但没有 `authorization`/subject ACL。任何由该 CA 签发的证书都可以发布或订阅任意 subject，因此 Broker 应只暴露在可信网络；需要 defense-in-depth 时可参考 [`deploy/nats-acl.conf.example`](../deploy/nats-acl.conf.example) 配置额外 ACL，但它不再决定 ConfHub 用户能读取哪些配置。Broker 证书需要包含客户端拨号用的 DNS/IP（SAN）。

NATS 请求中的用户名密码会经过 mTLS 加密，但不要在不信任的网络上使用明文或不受控的 Broker。ConfHub 仅在请求 subject 和回复 inbox 的应用标识一致时回复；这可以防止正常客户端误收其他应用的回复，但不再作为跨应用数据隔离边界。需要应用间隔离时，应使用独立 ConfHub 部署/数据库，或在 Broker 上额外配置 ACL。

如已运行 Broker，在 `.env` 设置 `CONFHUB_CLIENT_NATS_URL=tls://nats.example.internal:4222`，在 `./data/nats-confhub/` 放入 responder 的 `ca.crt`、`client.crt` 和 `client.key`（容器 UID 10001 可读私钥，不对其他用户放开），再启动：

```sh
docker compose -f compose.yaml -f compose.https.yaml -f compose.nats.yaml up -d --build
```

NATS overlay 默认关闭 HTTP 客户端通道；只有明确设置 `CONFHUB_CLIENT_HTTP=true` 才会同时提供 HTTP。该 overlay 不启动 Broker，Broker 地址需从 ConfHub 容器可达。客户端的账号密码通过 SDK 的 `Username/Password` 传入，同时仍需配置 Broker 的 CA、客户端证书和私钥，见 [Go/Python SDK](sdk.md#nats-mtls)。

**权限边界：** `CONFHUB_CLIENT_AUTH=required` 时，NATS 请求没有账号或密码错误返回 `A`，账号没有目标 namespace/group 的 `config.read` 返回 `D`。`optional` 允许匿名请求，但一旦携带账号就必须通过校验；`off` 不校验也不过滤。撤销账号、修改密码或授权后，NATS 请求会在账号快照缓存周期内生效；已发给客户端的配置及其磁盘缓存不会因撤销而擦除。

## 验证

`tests/client-nats-mtls.sh` 使用 Docker、OpenSSL 和 Go，启动真实 NATS Broker，验证 mTLS、分帧大快照、删除标记和跨应用 reply inbox 防伪造。Broker ACL 是可选 defense-in-depth，不再作为 ConfHub 用户授权来源。
