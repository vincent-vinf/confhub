# ConfHub

轻量配置中心，使用 Go/Gin、React、HTTP GET 与 WebSocket。支持不可变主版本、配置级唯一可覆盖的灰度 beta、全量回退、乐观锁、多用户 JWT 登录和 namespace/group 读写授权，以及 PostgreSQL/MySQL 存储。支持 IP 区间灰度、在线客户端只读查看、标签补全和操作审计。

需求与架构见 [docs/requirements.md](docs/requirements.md) 和 [docs/architecture.md](docs/architecture.md)，接口见 [docs/backend-api.md](docs/backend-api.md)，控制台交互和验证见 [docs/frontend-implementation.md](docs/frontend-implementation.md)。[Go/Python SDK](docs/sdk.md) 支持获取、订阅、自动重连和可选离线缓存。资源限制压测方案与实测范围见 [压测指南](docs/load-testing.md)。[云边部署](docs/cloud-edge.md)支持云端权威、本地数据库镜像和断云继续服务，同步通信可选择 WebSocket 或 NATS。

## 启动

先创建可连接的空数据库。首次启动自动执行初始迁移并创建 admin；之后不会用启动密码覆盖已保存密码。

```sh
export CONFHUB_DSN='postgres://confhub:password@localhost:5432/confhub?sslmode=disable'
export CONFHUB_ADMIN_PASSWORD='initial-password'
export CONFHUB_JWT_SECRET='replace-with-a-random-secret-of-at-least-32-bytes'
make frontend-install frontend-build build
./bin/confhub --static-dir frontend/dist
```

当前数据库 schema 为 2。空数据库首次启动自动初始化；已有 schema 1 数据库请先备份，再执行下方的 `confhub migrate`，无需重建。早于完整初始迁移的试用版数据库不支持升级，不要通过 Force 或修改迁移标记复用旧表。

管理员通过“用户管理”创建账号并授予只读或读写权限，支持整个命名空间或指定分组。在线客户端查看单独授权。账号权限覆盖控制台、管理 API 和 HTTP/WebSocket 客户端配置读取。`CONFHUB_CLIENT_AUTH` 只控制 HTTP/WebSocket；业务 NATS 的读取权限完全由 Broker 的 mTLS 证书映射和按 `namespace.group` 授权的 subject ACL 决定，ConfHub 不再把应用映射为用户，也不在 NATS 路径上检查授权。[HTTPS 与客户端传输部署指南](docs/client-transport-security.md) · [多用户与权限](docs/users-permissions.md)。系统管理员可在“操作审计”查看管理操作并按用户、IP、操作、结果及时间筛选，见 [审计说明](docs/audit.md)。

也可以使用同一二进制单独执行数据库初始化：

```sh
./bin/confhub migrate
```

使用 golang-migrate 的锁、版本和 dirty 管理；dirty 状态拒绝启动，不自动 Force。服务不会创建数据库或数据库账户。

## 参数

只读部署可使用 `--read-only` 或 `CONFHUB_READ_ONLY=true`，连接外部复制的数据库副本，保留读取、订阅和只读控制台。部署及同步要求见 [只读运行模式](docs/read-only.md)。

`--read-only` 仅用于 `standalone`。云边部署中的 `edge` 已限制管理写入，同时保留本地复制、在线连接和审计写入，无需也不能再叠加该参数。

flag 优先于同名环境变量。不读取启动配置文件。轮询间隔至少 1ms，同步失败时限至少 2ms；轮询间隔不能超过失败时限的一半，以保证故障检测时限。

| flag | 环境变量（前缀 `CONFHUB_`） | 默认值 |
| --- | --- | --- |
| `--listen` | `LISTEN` | `:8080` |
| `--database` | `DATABASE` | `postgres`（或 `mysql`） |
| `--dsn` | `DSN` | 必填；MySQL 使用 `user:password@tcp(host:3306)/database` |
| `--admin-password` | `ADMIN_PASSWORD` | 首次初始化必填，8–72 字节 |
| `--jwt-secret` | `JWT_SECRET` | 服务启动必填，至少 32 字节，所有实例相同 |
| `--jwt-expiry` | `JWT_EXPIRY` | `2h` |
| `--cookie-secure` | `COOKIE_SECURE` | `false`，HTTPS 部署设置 true |
| `--read-only` | `READ_ONLY` | `false`，启用后禁止数据库写入 |
| `--static-dir` | `STATIC_DIR` | `/app/frontend` |
| `--poll-interval` | `POLL_INTERVAL` | `1s`，配置通知与云端复制水位共用 |
| `--sync-failure-timeout` | `SYNC_FAILURE_TIMEOUT` | `10s` |
| `--cache-bytes` | `CACHE_BYTES` | `67108864`（64 MiB） |
| `--history-limit` | `HISTORY_LIMIT` | `100`，仅主历史；beta 独立保留 |
| `--cleanup-interval` | `CLEANUP_INTERVAL` | `1m`，每次最多清理 256 条历史/事件 |
| `--event-retention` | `EVENT_RETENTION` | `24h` |

## Docker Compose

```sh
cp .env.example .env
# 编辑 .env，替换数据库密码、admin 初始密码和 JWT 密钥。
# 每个值可分别用 openssl rand -hex 32 生成。
docker compose up -d --build
# 三个应用实例，共享同一数据库和 JWT 密钥：
docker compose --profile ha up -d --build
```

Compose 自动读取根目录 `.env`，并将其中的应用参数传入各实例；已导出的同名环境变量优先于 `.env` 中用于 Compose 插值的值。数据库类型和 DSN 由所选 Compose 文件生成。真实 `.env` 已被 Git 和 Docker 构建上下文忽略，只提交 `.env.example`。

如需启用控制台 HTTPS，叠加 `-f compose.yaml -f compose.https.yaml`；如需只允许 NATS mTLS 客户端读配置，再叠加 `-f compose.nats.yaml`。先按[部署指南](docs/client-transport-security.md)配置专用业务 Broker 账号、按配置分组授权的严格 ACL 和证书。此通道与 Cloud/Edge NATS 复制隔离。

默认每个应用容器限制 1 vCPU/1 GiB，数据库限制 1 vCPU/2 GiB，Go 内存软目标为 768 MiB；可通过 `.env` 的 `CONFHUB_APP_CPUS/APP_MEMORY/APP_GO_MEMORY/DB_CPUS/DB_MEMORY` 调整，重建容器后生效。

默认端口 8080、8081、8082，可通过 `CONFHUB_PORT/PORT2/PORT3` 修改。数据库通过本地目录挂载持久化：PostgreSQL 使用 `./data/postgres`，MySQL 使用 `./data/mysql`，启动时自动创建目录；`data/` 已被 Git 和 Docker 构建上下文忽略。已有命名卷的数据需先迁移到对应目录，不会自动复制。单个数据库容器不提供数据库 HA。默认 PostgreSQL 镜像为 `registry.cn-hangzhou.aliyuncs.com/bodesi/postgres:17`。模板将数据库密码放入 DSN，使用不包含 URI 保留字符的密码；自定义密码可调整模板中的 DSN 并进行 URI 编码。

MySQL 使用 `docker compose -f compose.mysql.yaml …`，在 `.env` 中额外设置 `CONFHUB_DB_ROOT_PASSWORD`。本阶段按用户要求只运行 PostgreSQL 集成测试，MySQL 迁移/适配器尚未通过真实 MySQL 测试。

Docker 多阶段构建使用 Node 24 构建 React，将产物复制到镜像的 `/app/frontend`，由 Go 服务读取，未嵌入二进制。无需提前在本机生成 `frontend/dist`；运行时无需 Node 或第二个前端 HTTP 服务。

## 控制台开发

使用 Node 24 和 npm；依赖版本固定在 `frontend/package-lock.json`。

```sh
make frontend-install
# 先按启动步骤运行 Go 后端；开发时 Vite 将 API 和健康检查代理到它：
npm --prefix frontend run dev
# 后端不是默认 8080 时：
CONFHUB_DEV_BACKEND=http://127.0.0.1:8081 npm --prefix frontend run dev
```

浏览器访问 `http://127.0.0.1:5173`。同源认证代理保留浏览器 Host，不开启 `changeOrigin`。登录凭据保存在 HttpOnly Cookie 中；localStorage 只保存主题偏好。

控制台包含配置列表、内容编辑、发布前 diff/确认、主历史查看/比较/全量回退、灰度规则及标签试算、在线客户端、命名空间/分组管理和密码修改。每个配置只有一份 beta：第一条规则创建时选择主版本复制，后续规则共享它；历史列表顶部可直接进入 beta 编辑。修改原位覆盖，不保存历史、不提供回退；停用规则保留 beta，删除最后一条规则清除 beta，转全量生成下一个主版本并保留规则。支持明暗主题、移动导航、JSON/YAML 可撤销格式化，以及七种配置格式高亮。

## 测试

范围与验收标准见 [测试计划](docs/testing-plan.md)，执行方式及验证记录见 [测试运行指南](docs/testing.md)。现已提供 Go 程序配合两种 SDK 测试运行中系统，以及隔离 PostgreSQL/三实例、并发、故障和覆盖率检查入口。黑盒场景包含多用户权限、审计筛选和批量移动/删除。

```sh
# 需先安装 sdk/python[dev]、frontend 依赖及 Chromium：
make test-unit       # 业务规则、启动参数及两种 SDK 单元测试
make test-cloud-edge # 独立云/边两套 Compose；WebSocket/NATS、SDK 和故障恢复
make test-full       # 隔离环境中的完整回归，含覆盖率门槛
make test-fuzz       # 两组各 5 秒的 fuzz
```

测试运行器不读取真实 `.env` 或写入 `data/`，报告位于被 Git 忽略的 `test-results/`。运行中系统使用 `make test-system`，通过环境变量传入实例地址和密码，仅修改本次创建的独立 namespace 和临时用户，审计记录按系统策略保留；详细用法见运行指南。

```sh
make test-unit
# PostgreSQL 集成测试使用独立临时 schema，要求测试账户具有 CREATE SCHEMA 权限：
export CONFHUB_TEST_POSTGRES_DSN='postgres://confhub:password@127.0.0.1:15432/confhub?sslmode=disable'
make test-integration
make test-race
make vet
# 前端：
make frontend-check
npm --prefix frontend run format:check
npm --prefix frontend exec playwright install --with-deps chromium
make frontend-e2e
```

race 检查要求 CGO 和 C 编译器，`make test-race` 会显式启用 CGO；完整测试已在上述 Go 1.25 构建镜像中验证。

`make test` 执行全部测试；未设置测试 DSN 时数据库测试明确 skip。`make test-integration` 和 `make test-race` 要求 DSN 存在，防止误把跳过集成测试当作通过。测试数据库 DSN 使用 PostgreSQL URL 格式。

测试覆盖主版本保存、唯一 beta 原位覆盖、多规则共享与来源选择、全量回退、并发冲突、删除重建、组织约束、主历史清理不影响 beta、日志清理，以及 HTTP 认证/确认和 WebSocket 跨实例同步、数据库故障和日志缺口补偿。独立资源限制压测使用 `make load-test`，方案、参数与实测结果见 [压测指南](docs/load-testing.md)。

前端端到端测试需要 Docker、Go、Node 和 Chromium，自动构建前端及 Go 服务，使用指定 PostgreSQL 17 镜像创建临时数据库，在 `127.0.0.1:18080` 测试真实 HTTP/数据库流程。数据库使用随机宿主端口，正常退出时删除测试容器；测试报告、截图及失败 trace 保存在被 Git 忽略的 `frontend/playwright-report` 和 `frontend/test-results`。Linux 截图环境需安装中文字体（例如 `fonts-noto-cjk`）。
