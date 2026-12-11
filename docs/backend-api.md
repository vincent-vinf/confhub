# ConfHub 后端协议 v1

所有 JSON 使用 UTF-8。配置正文不设产品级大小常量，实际可写大小由传输限制决定：HTTP 请求体 8 MiB，NATS 为 Broker 协商的 `max_payload`；版本号、修订号和流序号均为整数，但含义不同。管理接口与客户端接口共享一个 Gin HTTP 服务。

## 管理认证

`POST /api/admin/login` 提交 `{"username":"用户名","password":"…"}`，获得默认 2 小时有效的 HttpOnly、SameSite=Strict Cookie。Cookie 路径为 `/api/admin`。所有管理接口均要求此 Cookie，登录除外。

所有管理写入（包括登录）要求同源 `Origin` 或 `Referer`；命令行调用也应发送 `Origin: http://host:port`。HTTPS 代理部署设置 `--cookie-secure=true`，并保留外部 Host。后端不信任任意转发头。

- `POST /api/admin/logout`：清除浏览器 Cookie，返回 204。
- `POST /api/admin/password`：`{"old_password":"…","new_password":"…"}`。密码为 8–72 字节。修改本人密码，旧 JWT 在各实例失效，清除 Cookie 后需重新登录。

多用户与权限、用户管理接口见 [users-permissions.md](users-permissions.md)。管理请求按 namespace/group 检查读写权限，组织列表过滤不可读范围。

系统管理员通过 `GET /api/admin/audits` 查询持久化审计，支持 username/ip/action/result/from/to/before/limit。返回 `{audits:[],next_before?:string}`，审计 ID 和游标是字符串，默认每页 25 条、最大 100。被审计请求返回 X-Request-ID；审计存储无法写入时返回 503 并阻止业务处理。详情、记录范围及 pending 语义见 [audit.md](audit.md)。

## 组织与配置

| 方法 | 路径（均在 `/api/admin` 下） | 用途 |
| --- | --- | --- |
| GET / POST | `/namespaces` | 列出 / 创建命名空间，创建正文为 `{"name":"…"}` |
| DELETE | `/namespaces/:namespace` | 删除空命名空间 |
| GET / POST | `/namespaces/:namespace/groups` | 列出 / 创建分组 |
| DELETE | `/namespaces/:namespace/groups/:group` | 删除空分组 |
| GET | `/namespaces/:namespace/groups/:group/configs` | 配置列表，支持 `after` 名称游标、`limit`（默认 100，最大 200） |
| GET / PUT / DELETE | `/namespaces/:namespace/groups/:group/configs/:name` | 读取编辑状态 / 保存发布 / 永久删除 |

下文用 `CONFIG` 表示一份配置的完整管理路径。

配置列表摘要包含 `published_at`（当前全量版本的发布时间，RFC 3339）。该字段与边缘镜像中的云端发布时间一致，不随 beta 或规则编辑更新。控制台默认汇总当前命名空间下全部可读分组，在完整摘要范围排序后分页。

保存正文：

```json
{
  "expected_id": "配置身份；首次创建省略",
  "expected_revision": 7,
  "content": "port: 8080\n",
  "format": "yaml",
  "description": "可选说明",
  "target": "beta",
  "confirmed": true
}
```

target 省略或为 `global` 时全量保存，`beta` 时覆盖唯一 beta；不接受旧 `rule_id` 字段。首次创建修订号为 0。后续保存必须携带 GET 返回的 `id` 与 `revision`。全量和灰度共享配置修订号，任一并发变更都会要求重新比较、确认。全量编辑切换主历史 diff 对象不能替换这两个字段；灰度仅提供当前内容与编辑内容的 diff。

保存、规则修改、回退、提升和删除要求 `confirmed:true`；这是提交协议，正文 diff 由前端展示。创建命名空间/分组无需正文 diff。删除组织同样要求确认。

保存返回 `{"state":{…},"changed":true,"sequence":42}`。全量正文和格式均相同返回 `changed:false`、`sequence:0`，不创建版本或事件，也不修改主版本描述；仅改格式可以发布新主版本。灰度正文、格式或描述有变化则原位覆盖 beta、递增修订并写入变更事件；不新增主版本或灰度历史，仅改描述不推送客户端。

`GET CONFIG` 返回身份、修订、全量版本、版本计数、规则列表和当前全量正文与配置级唯一 beta 正文。`versions` 只包含当前全量主版本，按编号索引；主版本正文不可修改。beta 保存在 `state.beta`，可覆盖且不引用 `versions`。

声明格式支持 `text/json/yaml/toml/xml/properties/ini`。发布前服务器校验语法，不展开应用占位符或转换正文。名称为 1–128 字节，不能包含斜杠或首尾空白。

## 批量删除与移动

- `POST /api/admin/configs/batch-delete`：正文为 `{"configs":[{"key":{"namespace":"public","group":"DEFAULT_GROUP","name":"app.yaml"},"expected_id":"UUID","expected_revision":7}],"confirmed":true}`。
- `POST /api/admin/configs/batch-move`：同上，额外传入目标 `namespace` 和 `group`，如 `"namespace":"production","group":"apps"`。目标组织必须已存在。
- 每批 1–200 份配置，不接受重复键。所有配置的身份与修订在同一事务内校验；任何配置不存在、并发变更或目标名称冲突均整批回滚，不产生部分写入或通知。成功返回 `{"count":2,"sequence":42}`。
- 移动保留配置名称、身份、历史版本、当前全量、唯一 beta 及规则，修订号增加 1，不产生新版本。原键写入删除事件，目标键写入有效状态变更事件，在同一事务中提交。既有客户端订阅仍指向原键，需要使用新的 namespace/group；订阅目标键的客户端会收到当前内容。
- 目标与来源相同返回 400；目标已有同名配置返回 409，不覆盖、不合并；不存在的来源或目标分组返回 404。删除会清除配置及全部历史、beta 和灰度规则。
- 控制台支持当前页多选与全选，选中后在列表上方出现批量操作栏；切换筛选条件、页码或刷新时清空选择。移动弹窗联动选择目标命名空间和分组，删除要求二次确认。

## Nacos ZIP 导入导出

仅支持新版 `group/dataId` + `.metadata.yml` ZIP。只交换当前全量正文、格式和描述，名称与正文原样保留；不交换历史、beta 或规则。完整约束见 [功能规格](nacos-import-export-spec.md)。

- `GET /api/admin/configs/export?namespace=public&group=DEFAULT_GROUP&search=app`：读取当前分组中名称包含 search 的所有分页（不区分大小写、按字面匹配）。重复 `name=app.yaml&name=other` 可导出选中项；选中项已不存在则失败。返回 `application/zip`，附件名为 `nacos_config_export_时间.zip`。要求目标分组 `config.read`；只读与 edge 实例也可导出。
- 省略或留空 `group` 时导出命名空间下所有可读分组，保留 ZIP 内各 Group。跨分组勾选使用 URL 编码的 `keys` JSON 数组，例如 `[{"namespace":"public","group":"apps","name":"app.yaml"}]`，不能与 `name` 混用；每个键必须属于目标命名空间及指定分组（若有），逐项检查权限与存在性，失败不生成归档。所有分组的数据在同一个数据库快照内读取，项数及解压总量按整包计算。
- `POST /api/admin/configs/import/preview`：multipart 字段 `file`、`namespace` 和 `policy`（`ABORT` 默认 / `SKIP` / `OVERWRITE`）。目标 namespace 必须存在，所有包内 group 都要求 `config.write`；仅系统管理员能自动创建缺失分组。返回 `{namespace,policy,digest,entries:[{group,name,expected_id,expected_revision,action,error?}],missing_groups:[],can_import}`。action 为 create/conflict/skip/overwrite/unchanged/error；无正文。同名冲突、逐项格式错误或无权自动创建的缺失分组，预览仍返回全部条目的处理结果，can_import 为 false；error 提供逐项原因。包内任一目标没有写权限则整次预览返回 403，不查询无权限配置状态。
- `POST /api/admin/configs/import`：同一个 multipart ZIP，附上 `plan`（完整预览结果的 JSON 字符串）和 `confirmed=true`。重新解析文件、核对指纹与目标、重新授权，然后在一个事务内保存版本、组织及事件；成功后通知客户端。可跨实例提交，无服务端草稿状态。
- 成功返回 `{created,updated,skipped,unchanged,sequence}`。正文和格式均不变时不产生新版本，description 也不更新；覆盖保留 beta/规则。全部跳过或不变不产生事件。待写项的身份/修订变化或新名称被抢占返回 409，整包未提交，必须重新预览；普通保存的并发保护同样适用。
- 提交格式错误、ZIP 结构或大小不合法返回 400；无权限/只读导入返回 403；不存在的目标返回 404。所有导入策略都不会因校验、权限、并发或写入失败而部分提交。
- 上限：1,000 项、解压总量（含 metadata）64 MiB、ZIP 8 MiB；上传请求仍受全局 8 MiB 限制，因此 multipart 开销会减少实际 ZIP 可用大小。超过限制整体失败，不截断。
- 审计动作 `config.export`、`config.import.preview`、`config.import`，只记录操作范围与统计，不记录正文或 ZIP；只读模式仍不写审计。

## 历史、回退与灰度

| 方法 | 路径 | 正文 / 参数 |
| --- | --- | --- |
| GET | `CONFIG/versions` | `before` 为排他版本游标，`limit` 默认 100，最大 100；仅返回主历史元数据及当前全量标识 |
| GET | `CONFIG/versions/:version` | 返回包含正文的单份历史版本 |
| POST | `CONFIG/rollback` | `expected_id/expected_revision/source_version/confirmed`，仅全量，禁止 `rule_id` |
| POST | `CONFIG/promote` | `expected_id/expected_revision/confirmed`，读取唯一 beta 发布为全量，禁止 `rule_id` 和非零 `source_version` |
| PUT | `CONFIG/rules` | `expected_id/expected_revision/confirmed/rules/source_version`，原子替换整个有序列表；source_version 仅首次创建 beta 必填 |
| POST | `CONFIG/simulate` | `{"tags":{"env":"gray"}}`，返回命中规则与有效配置 |

规则列表更新的输入结构（仅元数据，不接受 `target_version` 或 `beta`）：

```json
{
  "id": "客户端生成的唯一规则 ID，最多 36 字节",
  "name": "规则名称",
  "enabled": true,
  "conditions": [{"tag":"env","operator":"in","values":["gray","staging"]}]
}
```

列表先后顺序就是匹配顺序；规则内部使用 AND。`eq` 只接受一个值，`in` 接受值集合，`ip_range` 接受两个有序的完整 IP 地址；缺失标签不匹配。规则最多 100 条，每条最多 32 个条件。停用规则保留共享 beta，重新开启继续使用。新增、排序、停用和删除都通过替换列表完成。删除一条规则后继续匹配后面的规则。

首次创建规则时提交顶层 `source_version`（正整数），服务端在同一事务内复制该保留主版本的正文及格式。缺少来源返回 400，不存在返回 404；已有 beta 时不得提交非零来源。规则仅有元数据，配置读取额外返回顶层：

```json
"beta": {
  "content": "port: 8081\n",
  "format": "yaml",
  "description": "灰度说明",
  "updated_at": "2026-10-10T12:00:00Z"
}
```

名称固定 beta，无创建来源编号。所有规则共享它，删除最后一条规则清除 beta；后续新增重新选择复制来源。beta 不占主历史配额，清理来源主历史不影响内容。

回退仅复制主历史正文生成下一个主版本，自动描述来源。灰度转全量读取唯一 beta，生成下一个主版本，保留规则和 beta；全量编辑不改变 beta。转全量主版本的 action 为 promote、source_version 内部为 0（JSON 可省略），界面来源显示 beta。正文与格式均相同时不产生重复主版本。

## 客户端读取

以下 HTTP 拉取与 WebSocket 订阅默认启用，可通过 `CONFHUB_CLIENT_HTTP=false` 关闭，并使用独立的 [业务 NATS mTLS](client-transport-security.md) 通道。NATS 请求 subject 为 `confhub.client.v2.<site>.read.<namespace>.<group>`，站点包含在 `CONFHUB_CLIENT_NATS_SUBJECT` 前缀中，例如 `confhub.client.v2.edge-01`；`namespace` 和 `group` 各限 `[A-Za-z0-9_-]{1,64}`，且只来自 subject，不在请求正文中。`get` 正文为 `{"op":"get","data_id":"<name>","tags":{...}}`，`digest` 为 `{"op":"digest","data_ids":[...],"tags":{...}}`（最多 64 个 id，一次只查一个 namespace/group 组合）。请求最多 256 KiB，不传 ConfHub 凭据。读取授权完全由 Broker 的证书映射和 subject ACL 决定；ConfHub 不再映射 App 到本地用户，也不在 NATS 路径检查 `config.read`。

客户端订阅 `confhub.reply.v2.<site>.read.<namespace>.<group>.<nonce>` 这条精确回复 subject，不使用 `_INBOX` 前缀。回复是单条 JSON 消息，不分片，完整编码回复受 Broker 协商的 `max_payload` 限制。成功为 `{"status":"ok","snapshot":{...}}`，删除仍使用快照中的现有 tombstone。`digest` 成功为 `{"status":"ok","entries":[{sequence,revision,id,deleted},...]}`，只返回元数据，不传输正文。其他状态为 `unauthorized`（无有效身份）、`forbidden`（无读取权限）、`too_large`（回复超过 Broker 上限）、`bad_request`（请求无效）、`unavailable`（服务不可用）。NATS SDK 订阅默认每 2 秒轮询：Go SDK 先请求版本摘要，只为 revisions 变化的 key 重新读取；Python SDK 逐 key 读取。都不使用 WebSocket。v2 失败不会回退到 v1 或 HTTP。

`POST /api/client/login` 使用控制台用户登录并返回短期客户端令牌：

```json
{"account":"reader","username":"reader","password":"…"}
```

成功返回 `{"token":"…","expires_in":3600,"username":"reader"}`。`account` 与 `username` 是别名，同时提供时必须相同。`CONFHUB_CLIENT_AUTH` 只控制 HTTP/WebSocket；standalone/cloud 默认 `required`，此时登录后的 `GET /api/client/config` 和 WebSocket 握手需带 `Authorization: Bearer <token>`；`optional` 对携带凭据的请求按账号授权，匿名请求保留旧行为；`off` 不校验。NATS 不受此开关影响，其授权只由 Broker ACL 决定，不涉及账号或令牌。客户端令牌带 `kind=client`，不能用于 `/api/admin`。详见 [users-permissions.md](users-permissions.md#客户端认证)。

`GET /api/client/config?namespace=public&group=DEFAULT_GROUP&name=service&tags=…`

`namespace/group` 省略时采用 `public/DEFAULT_GROUP`。`tags` 为 URL 编码的 JSON 字符串映射，如 `{"sys.ip":"10.0.0.1","sys.hostname":"node-a","env":"gray"}`。客户端标签仅用于路由；内置标签由 SDK 采集，连接来源地址不等同于 `sys.ip`。已认证账号必须拥有目标 namespace/group 的 `config.read`，否则返回 403。

有效状态结构：

```json
{
  "sequence": 42,
  "id": "配置实例 UUID",
  "key": {"namespace":"public","group":"DEFAULT_GROUP","name":"service"},
  "revision": 7,
  "version": 0,
  "beta": true,
  "content": "port: 8080\n",
  "format": "yaml",
  "rule_id": "命中时返回",
  "deleted": false
}
```

不存在时 HTTP 404 返回 `deleted:true`、业务键与读取水位。身份和流序号抵御晚到结果；灰度使用 `beta:true/version:0`、非空 rule_id，全量使用 `beta:false/version:N`（N 为正整数）。同名 beta 原位编辑仍根据正文、格式等变化通知；同名配置重建从主版本 1 开始。HTTP/推送可在正常传播窗口内暂时读取旧缓存。

## WebSocket

连接 `/api/client/watch?tags=…`，同一连接固定使用此标签上下文，订阅数量不设置固定上限。启用客户端认证时在握手中携带 `Authorization: Bearer <token>`，每个 subscription 都检查 `config.read`；无权限关闭连接（1008）。携带浏览器 Origin 时必须同源。令牌到期或账号 revision 变化会关闭连接，客户端需重新登录并重建订阅。

```json
{"op":"subscribe","key":{"namespace":"public","group":"DEFAULT_GROUP","name":"service"}}
```

注册订阅后立即推送当前有效状态；不存在也明确推送删除状态。消息直接使用上述有效状态结构，没有额外 envelope。后续配置身份、有效版本、beta 标识、命中规则、正文、格式或存在状态改变时推送完整正文；配置级修订变化但有效内容未受影响时不推送。连续变更允许合并为最终状态，每个配置最多保留一个待发送快照。

```json
{"op":"unsubscribe","key":{"namespace":"public","group":"DEFAULT_GROUP","name":"service"}}
```

重复 subscribe 不新增订阅；unsubscribe 不要求配置仍存在。非法操作或非法标签关闭连接。协议使用 WebSocket Ping/Pong，每 10 秒 Ping、30 秒未响应关闭；客户端需持续读取并响应协议心跳。写入超过 5 秒关闭慢连接。

断线后客户端重新建立全部订阅，以首次快照补偿；服务端不重放每个历史版本。明确删除应清除客户端缓存，连接失败保留最后成功配置。SDK 的缓存与重连实现和用法见 [sdk.md](sdk.md)。

## 健康、错误与静态目录

- `/health/live`：进程响应返回 200。
- `/health/ready`：数据库同步正常返回 200，否则 503；启动同步尚未完成时为 503。若业务客户端仅启用 NATS，responder 未接入 Broker 时也返回 503。
- 管理端 400：校验、缺少确认、组织非空；401：认证失败；403：来源不符或权限不足；404：不存在；409：乐观锁冲突；500：内部故障。
- 客户端同步不可用返回 503。连续数据库同步失败默认 2 秒后关闭已有会话，恢复时重建缓存和消费水位。
- React 静态目录通过 flag/env 提供；页面路由可回退到 index.html，配置详情页中的 `.json`/`.yaml` 等名称同样支持直接访问与刷新。未知 API 和缺失资源返回 404。应用镜像在构建阶段生成并复制 React 页面，由 Go 直接提供。

## 数据库模型边界

数据库迁移已合并为完整初始 schema 1，支持空数据库首次启动初始化或显式执行 `confhub migrate`。此前试用版数据库不提供升级兼容，需使用空数据库重建。

## 在线客户端（只读管理接口）

- `GET /api/admin/clients?after=<连接ID>&limit=25`：要求已登录且拥有 clients.read（或系统管理员），返回 `{clients:[],next_after?:string}`。按连接 ID 游标分页，limit 1–100。连接 ID 每次重连重新生成，不代表机器身份。
- 每个客户端包含 `id/instance_id/source_address/connected_at/refreshed_at/tags/subscriptions`。`subscriptions` 项包含 `key/id/version/revision/beta/rule_id/deleted/sent`，没有配置正文。`sent:false` 表示尚未成功发送；`sent:true` 表示最近一次成功的 WebSocket 写入，不代表应用确认。beta 显示为 beta，规则 ID 仅说明首条匹配条件。
- 在线客户端筛选参数可组合，作用于所有有效实例的完整连接集合，再按游标分页：
  - `search`：主机名、`sys.ip`、远端地址、连接 ID 或实例 ID，忽略大小写的字面子串匹配，最多 512 字节。
  - `namespace`、`group`：订阅键精确匹配，各最多 255 字节；`name`：配置名称忽略大小写的字面子串匹配，最多 255 字节。
  - `status`：`main`（已发送全量）、`beta`（已发送灰度）、`waiting`（等待发送）、`deleted`（已删除或不存在）、`unsubscribed`（暂无订阅）；省略表示不限。订阅键与状态必须命中同一条订阅；暂无订阅与任何订阅键条件组合均不匹配。
  - `tag`：标签名称精确匹配，最多 128 字节。省略 `tag_value` 时匹配该标签任意值；提供 `tag_value` 时精确匹配（大小写、空白、特殊字符均保留，最多 512 字节），`tag_value=` 匹配空字符串。只有 `tag_value` 而无 `tag`、非法状态或超长字段返回 400。
  - 例：`GET /api/admin/clients?namespace=public&group=DEFAULT_GROUP&name=app&status=beta&tag=env&tag_value=canary&limit=25`。
- `GET /api/admin/client-tags?tag=<标签名>&prefix=<前缀>`：返回所有有效实例中对应标签的去重值。省略 tag 返回标签名，始终包含符合前缀的 `sys.ip/sys.hostname`。大小写、空字符串和尾部空格保持字符串语义；prefix 为字面前缀（`%/_` 不是通配符），最多 100 条。继续输入前缀可发现初始列表之外的值。
- 在线仅指成功升级的 WebSocket 连接，包含暂未订阅的连接；HTTP GET 不记录。标签由客户端传入，远端地址单独展示。
- 实例每 5 秒同步连接快照，仅写入变化连接，数据库时钟租约 20 秒。正常断连下次同步移除；异常节点过期即不再查询到，每分钟分批清理。网页自动刷新默认关闭；开启后每 5 秒读取，正常断连约 10 秒内从页面移除。关闭时需手动刷新以更新列表。没有远程断开、修改标签等管理操作。

IP 区间条件示例：

```json
{"tag":"sys.ip","operator":"ip_range","values":["192.168.2.1","192.168.2.5"]}
```

包含两个端点，按 IP 地址数值比较；支持 IPv4/IPv6，同族且无 zone，起始不得大于结束。使用完整地址，缺失标签或非 IP 值不命中；可用于其他保存 IP 的标签。IPv4 映射 IPv6 地址统一按 IPv4 比较。保存、HTTP GET、WebSocket 和路由模拟使用同一解析逻辑。
