# ConfHub 关键架构

需求边界见 [requirements.md](requirements.md)。本文汇总已经逐项明确的关键架构，具体方法签名、DDL 和依赖版本在实现阶段确定。后端实现与验证状态见 [backend-implementation.md](backend-implementation.md)，独立资源限制压测见 [load-testing.md](load-testing.md)。

## 部署与认证

| 决策 | 方案 | 状态 |
| --- | --- | --- |
| 部署形态 | React 构建产物作为独立目录复制到镜像，由 Go HTTP 服务承载，不嵌入可执行文件；任意实例提供管理界面与客户端入口 | 已确认 |
| HTTP 框架 | 使用 Gin | 已确认 |
| 客户端协议 | HTTP GET 即时读取；WebSocket 单连接承载多个订阅并推送完整有效配置及版本、删除状态 | 已确认 |
| 数据库写入 | 单次事务提交主版本快照或 beta 覆盖、发布目标、乐观锁修订和持久变更日志；用事务计数行保证变更日志提交顺序 | 已确认 |
| 读取一致性 | 管理端读取共享数据库；客户端读取和推送使用有界缓存，正常运行允许传播期间短暂读到旧值 | 已确认 |
| 管理认证 | JWT + 数据库用户状态/范围授权检查，不设置会话表 | 已确认 |

前端由 Go/Gin 直接提供构建目录的静态文件，不引入第二个前端 HTTP 服务。SPA 页面回退与管理、客户端接口及 WebSocket 路由分开，不能把未知接口或缺失静态资源回退为 index.html。

管理认证使用默认有效 2 小时的 JWT，不提供刷新令牌，由 HttpOnly Cookie 携带。所有实例通过 flag/env 共享签名密钥。每个管理请求查询一致的用户状态及授权，JWT 携带用户 ID 和认证版本；禁用、启停及改密/重置密码使旧令牌失效，权限变更在下一次请求生效。退出只清除当前浏览器 Cookie。管理写入继续校验同源来源。详见 [users-permissions.md](users-permissions.md)。客户端 HTTP/WS 默认使用同一用户体系：客户端用账号密码换取短期 Bearer 令牌，每次读取按当前用户授权检查；账号禁用、改密或授权变化在约 5 秒内生效，WebSocket 会随账号 revision 或令牌到期重连。

## 数据模型

- `namespace`、`group`：配置组织结构。
- `config`：配置实例身份、业务名称、全量目标、版本计数及编辑修订。
- `config_version`：不可修改的内容快照、格式、内容摘要、描述、操作类型、时间及来源版本。
- `gray_rule`：所属配置、启用状态、顺序及 AND 条件，只保存匹配元数据。
- `config_beta`：每配置至多一份正文、格式、描述及更新时间，以配置 ID 为主键并随配置删除；不保存来源编号或编辑历史。
- `change_stream`、`change_event`：事务内递增的流序号与持久变更日志。与配置历史版本保留策略分别处理。
- `users`、`user_grants`：账号、密码摘要、启用状态、认证版本及 namespace/group 范围授权；不设置会话表。

配置版本号与编辑修订、变更日志序号是不同概念。规则排序和 beta 编辑不创建主版本，但更新编辑修订并产生变更事件。beta 无编号，有效状态使用 beta=true/version=0；变化判断包含配置身份、beta 标识、编号、规则身份、正文、格式及删除状态。流序号负责新旧顺序，修订负责并发校验。

删除后同名重建必须有新的配置实例身份。删除事件必须携带原配置实例身份与业务键；SDK 和缓存必须能区分旧配置删除与新配置创建，不能仅比较重置后的版本号。

## 已确认的数据库事务模型

针对每秒 10 次发布的第一版负载，所有有效配置变更事务先锁定共享的 `change_stream` 计数行，然后校验编辑修订、写入版本和目标、递增流序号、写入事件，并共同提交。事务持锁到提交，失败整体回滚；正文校验与 diff 在事务外完成，以缩短持锁时间。

这会串行化配置变更写事务，是为了简化跨数据库的可靠游标模型。它不串行化客户端读取、连接或回调。吞吐、锁等待与 P99 必须实测；后续若写入规模明显增长，需重新评估该取舍。

不能使用 PostgreSQL sequence 或 MySQL AUTO_INCREMENT 直接作为可靠提交水位。例如事务 A 先取得 101 尚未提交，事务 B 取得 102 并提交；消费者读到 102 后推进游标，A 再提交 101，就会遗漏 A。普通事务字段与同一计数行的提交前排他锁用于避免这种提交乱序。

## 同步与恢复

第一版 PostgreSQL 和 MySQL 均采用每实例独立的变更日志轮询，间隔通过 flag 或环境变量配置，默认 100 ms；暂不分别引入 LISTEN/NOTIFY、binlog CDC 或节点间通知。3 实例约产生每秒 30 次周期轮询查询，本地提交唤醒和批次续读可能增加查询，数据库成本需实测。数据库日志消费者必须是广播语义，每实例都处理变化，不能竞争领取一条共享队列。

本实例提交后可唤醒本地消费循环，但不能直接把消费游标跳到刚提交的序号，否则可能跳过其他配置尚未处理的变更。完整处理日志批次后才推进游标；同一配置的一批事件可合并为最新状态读取。

以下参数和策略已经确认：

- 日志默认保留 24 小时，清理时维护已清理水位；节点游标早于保留范围时，执行快照补偿而非静默跳过。
- 缓存默认以 64 MiB 字节预算限制，计入正文与共享编码结果，不预载所有历史版本；并发读取相同版本时合并加载。缓存预算不是总 RSS 上限。
- 每条连接按配置键保留最新待发送状态，正文共享；写入超时 5 秒时关闭连接，由 SDK 重连同步最终状态，避免无限积压。
- WebSocket 心跳间隔 10 秒、无响应超时 30 秒；存在健康实例且已检测断线时，恢复目标为 P99 不超过 5 秒。全部地址不可用时从约 500 ms 开始指数退避，最大 30 秒，并增加随机抖动。
- 节点连续 2 秒无法同步数据库时退出就绪状态，并关闭客户端连接；完成状态补偿后重新就绪。
- JWT 默认有效 2 小时、不提供刷新令牌；所有实例通过 flag 或环境变量共享签名密钥。退出只清除浏览器令牌；改密、重置密码和启停账号递增认证版本，各实例拒绝旧令牌。

任何方案都必须处理：

- 先建立订阅再取得一致的初始状态，或使用等价的修订校验，避免初始读取与订阅之间漏变更。
- 节点重启、数据库连接恢复及日志过期后的快照补偿。
- 配置删除后的缓存清理，以及同名重建的身份隔离。
- 每条连接的有界待发送状态与慢客户端处理，避免按客户端复制无限正文队列。
- SDK 回调阻塞、重复传输、旧响应晚到与重连后的最新状态同步。
- 只在数据库事务提交后发布变化，客户端收到的内容与目标状态保持一致。

## 已确认链路

```mermaid
flowchart LR
    UI[React 管理界面] -->|HTTP 与 JWT Cookie|A[Gin 实例 A]
    SDK[Go / Python SDK] -->|HTTP GET 与 WebSocket|B[Gin 实例 B]
    A -->|原子事务|DB[(PostgreSQL 或 MySQL)]
    B -->|状态读取|DB
    DB -->|变更日志 默认 100 ms 轮询|A
    DB -->|变更日志 默认 100 ms 轮询|B
    A --- StaticA[镜像内 React 静态目录]
    B --- StaticB[镜像内 React 静态目录]
```

图示两个实例用于说明链路，验收部署为三个实例；任意实例均提供图中完整入口。数据库保存持久状态，实例内只有可重建缓存、消费游标和连接状态。

## SDK

SDK 以原文快照和版本元数据为基础，提供获取、订阅、取消订阅及关闭，返回原文、版本、格式及在线或离线缓存来源。Go 使用 context；Python 同时提供同步接口与原生 asyncio 接口，允许异步回调，不提供框架自动注入或配置合并。

异步接口在应用 event loop 上执行异步 I/O，不能把阻塞请求直接放进协程。同步入口通过受控后台运行方式访问协议能力，跨线程调度使用 asyncio 的线程安全机制；不能在已经运行的 event loop 中调用 asyncio.run。回调调度与网络接收分开，取消订阅和关闭必须回收相关任务与连接。

内存与磁盘缓存按配置业务键、服务集群及标签上下文区分。重连和订阅重建后以当前权威快照补偿；旧连接、旧查询或旧标签上下文的晚到响应不能覆盖新状态。明确删除后移除缓存，同名重建使用新配置实例身份。

## 前端

使用 React、TypeScript、Vite 与 CodeMirror 6。语言扩展按需加载，保存确认和版本列表使用 merge/diff 扩展，明确配置只读对比视图。JSON、YAML 格式化接入专门 formatter，不把语法高亮或缩进误当作校验与格式化。

普通编辑、灰度编辑与全量回退均展示正文 diff 和影响范围后确认。普通编辑可选择主历史作为比较对象，灰度保存只对比当前 beta 与编辑内容。全量回退固定比较当前全量与选定回退来源，diff 两侧标明版本，不提供比较对象切换。确认提交原始编辑基准。普通编辑切换对比对象不改变发布目标或乐观锁条件；冲突后保留输入，要求重新对比和确认。回退冲突重新读取最新全量时保持原回退来源。

## 数据库访问与迁移

应用常规读写采用 GORM 及其 PostgreSQL/MySQL 方言驱动。模型映射现有表，CRUD、批量写入、Upsert、行锁、参数绑定和常见约束错误转换由 GORM 处理；数据库时钟与二进制标签前缀匹配集中在 `internal/storage/dialect.go`。迁移继续使用 `github.com/golang-migrate/migrate/v4`，分别维护 PostgreSQL 和 MySQL 的版本化 SQL 来源；不调用 GORM AutoMigrate。

存储行模型与业务模型分离，显式指定表名、复合主键、非自增编号及微秒时间字段，避免 ORM 约定改变现有数据含义。零值更新使用 map 或明确字段。跨表变更仍显式开启事务，保持读已提交写入、可重复读快照和全局序号行锁；关闭 GORM 默认写入事务，避免重复包装单条写入。业务池继续由 `database/sql` 管理，迁移使用独立池。ORM 不输出查询日志，防止配置正文和密码散落到日志中。

首次初始化在已有可连接的空数据库上通过 migrate 创建表，再初始化 admin 和默认组织；启用用户同步的 Edge 不初始化本地 admin。不自动创建数据库、数据库账号或数据库权限。完整初始 schema 1 可显式升级到 schema 2，不提供更早试用版数据库的升级路径。所有执行者连接同一实际写库，使用官方驱动的 session 锁；多个独立可写 MySQL 节点不能视为共享锁。

使用独立迁移连接或连接池，避免 migrate.Close 关闭仍供业务使用的共享池。锁等待失败或迁移失败时不给出就绪状态；官方默认 schema_migrations 保存 version 和 dirty，不提供逐文件 checksum。dirty 表示未完成迁移，不能自动 Force 清除；先确认实际数据库状态并修复。MySQL 多条 DDL 可能部分完成，migrate 不会令其变为可整体事务回滚。

迁移 SQL 可以通过 iofs 接入 fs.FS；若选择嵌入，仅嵌入迁移 SQL，与 React 不嵌入二进制的要求分别处理。具体迁移来源及依赖版本在实现时固定。

## 后台维护

日志和历史清理由各实例尝试取得数据库短期租约后分批执行，不固定维护主实例。任务可重试，短事务仅保留最近 N 个主版本及全量目标；beta 独立保存，不保护来源主历史。清理与发布共享事务锁，避免删除正被读取的回退或首次 beta 复制来源。历史数量允许短暂超额，完成后满足策略。

## Docker Compose 与后续验证

提供同一应用镜像的单实例及多实例 Compose 部署方式，并分别支持 PostgreSQL、MySQL 后端。多实例共享数据库和 JWT 签名密钥；只为数据库配置持久卷，实例缓存和消费游标可重建。客户端可配置多个服务地址，不强制部署额外负载均衡组件；数据库自身高可用仍由部署环境提供，单个 Compose 数据库容器不代表数据库高可用。

后续验证环境也使用 Docker Compose。保留基线为每个服务节点 4 vCPU、1 GiB 可用内存，数据库 4 vCPU、8 GiB、SSD，节点间 1 Gbps、RTT 不超过 1 ms；数据库与负载生成器独立部署。Compose 本身不能保证跨主机网络规格。资源限制、隔离压测脚本及实测范围见 [load-testing.md](load-testing.md)。

## Module 与 Interface

遵循 codebase-design 的小 Interface 原则；以下是行为分工，包名和方法签名在实现时确定。

- **配置管理 Module**：通过小 Interface 提供变更、历史查询与有效配置解析，内部集中处理语法校验、无变化判断、乐观锁、回退、版本引用和事务提交。
- **存储模块**：公开 `Store` 接口封装业务事务，内部使用 GORM 的 PostgreSQL、MySQL 方言驱动，并集中少量数据库专用表达式。避免为每张表建立仅转发 CRUD 的浅 Module。
- **灰度解析 Module**：以配置状态和标签为输入，返回命中规则与有效版本；同一份规则计算用于管理端试算和客户端读取。
- **订阅同步 Module**：Interface 暴露订阅、退订和状态同步，内部集中处理缓存更新、配置身份、修订排序、连接背压与恢复。
- **SDK Module**：通过获取、订阅与关闭等小 Interface，封装地址切换、重连、缓存、删除与回调调度。

全量回退仅接受主历史 source_version；灰度转全量读取事务内唯一 beta，生成下一个主版本并保留规则。第一条规则的 source_version 是一次性主历史复制输入，后续规则只接受匹配元数据，不写正文或绑定目标。删除最后一条规则在同一事务删除 beta，停用则保留。

前端只完成编辑与确认交互，服务端必须重新校验格式、目标身份和乐观锁条件。切换 diff 对比对象不能替换编辑基准或绕过服务端并发校验。

## 已核实的事实与来源

- [PostgreSQL NOTIFY](https://www.postgresql.org/docs/current/sql-notify.html)：提交后交付；默认载荷小于 8000 字节；不能替代持久变更日志。
- [PostgreSQL LISTEN](https://www.postgresql.org/docs/current/sql-listen.html)：监听属于数据库 session；先完成 LISTEN，再查询当前状态以避免建立监听竞态。
- [PostgreSQL sequence](https://www.postgresql.org/docs/current/functions-sequence.html) 与 [MySQL AUTO_INCREMENT](https://dev.mysql.com/doc/refman/8.4/en/innodb-auto-increment-handling.html)：分配不等同于事务提交顺序，回滚会造成空洞。
- [PostgreSQL 锁](https://www.postgresql.org/docs/current/explicit-locking.html) 与 [MySQL 锁定读](https://dev.mysql.com/doc/refman/8.4/en/innodb-locking-reads.html)：事务锁可保护计数行；SKIP LOCKED 队列竞争不等同于每实例广播。
- [MySQL 复制实现](https://dev.mysql.com/doc/refman/8.4/en/replication-implementation.html)：binlog CDC 属于复制协议方案，涉及日志、权限和位点管理，不是普通 SQL 通知接口。
- [SSE 标准](https://html.spec.whatwg.org/multipage/server-sent-events.html) 与 [WebSocket RFC 6455](https://www.rfc-editor.org/rfc/rfc6455)：两者都可携带多个配置的事件；SSE 单向，WebSocket 提供同连接双向消息。两者本身都不保证断线期间的配置历史重放。
- [JWT RFC 7519](https://www.rfc-editor.org/rfc/rfc7519#section-4.1.4)：包含 exp 的令牌在到期后不得接受；本应用应要求过期声明。纯 JWT 不提供自动撤销语义。
- [OAuth Token Revocation RFC 7009](https://www.rfc-editor.org/rfc/rfc7009#section-3)：说明自包含令牌的即时撤销需要额外状态或后端交互，作为纯 JWT 的限制参考。
- [Gin 静态文件](https://gin-gonic.com/en/docs/rendering/serving-static-files/) 与 [Static 方法](https://pkg.go.dev/github.com/gin-gonic/gin#RouterGroup.Static)：可直接服务镜像内构建目录，无需另一个前端服务器；文件服务的 404 与 SPA 页面回退需要区分。
- [CodeMirror EditorView](https://codemirror.net/docs/ref/#view.EditorView)、[merge 扩展](https://codemirror.net/docs/ref/#merge)、[语言映射](https://github.com/codemirror/language-data/blob/main/src/language-data.ts)：有 DOM 编辑器、diff 及所需语言高亮机制；React 生命周期集成和完整格式化需另行实现。
- [MySQL Atomic DDL](https://dev.mysql.com/doc/refman/8.4/en/atomic-ddl.html) 与 [隐式提交](https://dev.mysql.com/doc/refman/8.4/en/implicit-commit.html)：单条原子 DDL 不等于多条迁移语句可共同事务回滚。
- [PostgreSQL Advisory Lock](https://www.postgresql.org/docs/current/functions-admin.html#FUNCTIONS-ADVISORY-LOCKS) 与 [MySQL GET_LOCK](https://docs.oracle.com/cd/E17952_01/mysql-8.0-en/locking-functions.html)：session 锁必须使用固定连接；MySQL 命名锁只作用于同一 mysqld，迁移者须连接同一实际写节点。
- [golang-migrate](https://github.com/golang-migrate/migrate)、[执行与 Force 源码](https://github.com/golang-migrate/migrate/blob/master/migrate.go)、[PostgreSQL 驱动](https://github.com/golang-migrate/migrate/blob/master/database/postgres/postgres.go)、[MySQL 驱动](https://github.com/golang-migrate/migrate/blob/master/database/mysql/mysql.go)：提供迁移锁及 version/dirty 管理，Force 不修复 schema，驱动关闭可能关闭其连接池。
- [iofs 示例](https://github.com/golang-migrate/migrate/blob/master/source/iofs/example_test.go)：接收 fs.FS，可用于 SQL 来源；不能把 iofs URL 直接当作受支持的来源 URL。
- [asyncio 多线程](https://docs.python.org/3/library/asyncio-dev.html#concurrency-and-multithreading)、[task 调度](https://docs.python.org/3/library/asyncio-task.html)、[Runner](https://docs.python.org/3/library/asyncio-runner.html)：跨线程提交需线程安全调度，已有 event loop 内不能调用 asyncio.run。

P99 不超过 300 ms 的目标范围是数据库事务提交到目标 SDK 获得新内容，包含跨实例传播和 SDK 调度，而不是仅测通知到达。压测使用发布请求开始到 SDK 回调的保守上界，实际档位与结果见 [load-testing.md](load-testing.md)。

## 在线连接展示与标签建议

`syncer.Session` 在成功升级后生成连接 ID，记录连接时间和远端地址；写入成功后记录每个订阅的已发送元数据。`Hub.Clients` 复制标签和订阅，不复制配置正文；取消订阅清除已发送状态，关闭会话移除连接。显示的版本是服务器已发送状态，客户端没有应用确认协议。

独立 presence worker 每 5 秒收集节点快照并使用数据库时钟续期 20 秒租约。`client_instances` 保存实例 lease，`connected_clients` 保存不含正文的 JSON 和 fingerprint，`client_tags` 提供按名称和值检索的索引。无变化只写 heartbeat，连接变化才在一个独立事务内更新记录和标签，断连删除。没有使用配置 mutation 锁、版本号或 change stream；展示失败不会中断配置发布与推送。过期实例查询不可见，每分钟最多清理 32 个实例并级联删除其临时记录。

任意管理实例读取共享表即可分页列出全部有效节点的客户端，建议查询独立于客户端分页并按前缀去重限制为 100 项。标签名和值由客户端声明，仅用于灰度匹配和展示；以连接 ID 区分相同主机名的多个连接，source_address 与 sys.ip 分开。

初始 schema 1 包含连接展示表、配置级 config_beta、users/user_grants、audit_logs 及云边复制表。schema 2 为用户管理事务维护独立的最后变更水位；当用户水位超过边缘游标，复制在配置记录前附带完整用户快照。Edge 在复制租约保护下，用同一事务更新用户表和复制游标；仅配置变更的增量不传密码摘要。

审计通过 Gin 全局中间件显式分类管理操作，共享 audit_logs 保存身份与对象快照。请求先写入 pending、已认证请求再持久化操作身份，然后执行原业务事务，最后条件更新为成功/失败；未完成记录保留 pending。审计写入前置失败阻止处理，后置失败保留业务响应并输出请求 ID。无 SDK/列表轮询审计，不复制正文，查询仅系统管理员可用。审计与业务事务非原子，保留策略和字段见 [audit.md](audit.md)。
