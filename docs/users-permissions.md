# 多用户与管理权限

权限覆盖控制台、`/api/admin` 管理 API 以及客户端配置读取。HTTP/WebSocket 使用与本控制台相同的用户、启停状态和授权，没有单独的应用账号或角色体系；NATS 业务读取改由 Broker 的证书映射和 subject ACL 授权，不经过这些账号。`CONFHUB_CLIENT_AUTH` 只控制 HTTP/WebSocket 是否允许匿名；NATS 始终要求证书映射和 ACL 读取授权。

## 授权模型

用户包含不可变用户名、启用状态、系统管理员标记、客户端查看权限和配置范围授权。不提供公开注册、自定义角色、用户组或单份配置授权。

| 权限 | 操作 | 范围 |
| --- | --- | --- |
| config.read | 列表、全量/beta 正文、规则、历史、diff、匹配模拟 | 授权的 namespace/group |
| config.write | 创建、保存发布、beta 编辑、规则变更、回退、转全量、删除和移动；包含读取 | 授权的 namespace/group |
| clients.read | 全部在线连接、订阅信息、标签名和值补全 | 全局，可单独授予普通用户 |
| organization.manage | 创建/删除 namespace/group，仍只删除空组织 | 系统管理员 |
| audit.read | 全部管理操作审计、筛选及详情 | 系统管理员 |
| users.manage | 创建、更新权限、启停、重置密码和删除用户 | 系统管理员 |
| 本人账号 | 当前用户信息、本人改密和退出 | 已登录用户 |

配置授权用 `{namespace,group,access}` 表示，access 为 read/write。空 namespace 和空 group 表示全部空间；指定 namespace、空 group 表示该空间所有现有及未来分组；两者均指定表示一个分组。namespace 为空时 group 必须为空。名字按精确字符串匹配，`*` 没有通配语义。同一范围不接受重复授权，最多 200 条；多个范围取并集，默认拒绝。

例如：

```json
{
  "enabled": true,
  "system_admin": false,
  "clients_read": false,
  "grants": [
    {"namespace":"dev","group":"","access":"write"},
    {"namespace":"prod","group":"apps","access":"read"}
  ]
}
```

组织和配置列表只返回可读范围。批量删除检查全部来源；移动检查全部来源与目标的写权限，任一项拒绝则不执行任何变更。匹配模拟为只读 POST，不按 HTTP 方法粗略区分权限。

客户端连接可能包含多个范围的订阅，标签属于连接，因此 clients.read 单独授予全局权限。无此权限仍可手动输入灰度标签，内置标签名仍可建议，不能读取在线标签值。

系统管理员拥有全部权限。初始化的 admin 禁止删除、禁用或降级，保证始终有可用管理员；可以修改其密码。其他管理员由已有管理员创建，不可修改用户名。授权按 namespace/group 名字绑定，删除组织不删除授权，重建同名组织会继续匹配原授权。

## 客户端认证

`CONFHUB_CLIENT_AUTH` 控制 HTTP/WebSocket 读取：

| 值 | 行为 |
| --- | --- |
| required（默认） | 未携带有效 Bearer 令牌的 `/api/client/config` 和 `/api/client/watch` 返回 401 |
| optional | 携带令牌时按账号授权过滤；匿名读取保留旧行为，不能作为安全边界 |
| off | 不校验也不过滤，仅用于已有网关鉴权或兼容迁移 |

升级注意：该设置默认从旧版的匿名读取改为 `required`。升级前已部署的匿名 SDK/脚本需要先配置账号，或由运维显式设为 `optional`/`off`。该开关不适用于 NATS。

客户端先用控制台账号登录：

```http
POST /api/client/login
Content-Type: application/json

{"account":"reader","username":"reader","password":"…"}
```

`account` 是 `username` 的别名，两者都提供时必须相同；SDK 通常只设置其中一个。成功返回 `token`、`expires_in` 和 `username`。令牌为 HS256 JWT，带 `kind=client` 和 `auth_version`，有效期由 `CONFHUB_CLIENT_TOKEN_EXPIRY`（默认 1 小时）决定并带 ±10% 抖动；它不能访问 `/api/admin`。之后在 HTTP 请求和 WebSocket 握手带上 `Authorization: Bearer <token>`。

NATS 不调用 HTTP 登录接口，也不在请求中传用户名、密码或令牌。Broker 的密码认证和 subject ACL 是 NATS 业务读取的唯一授权来源：Broker 用户的 ACL 对应一个或多个配置分组，读取 subject 中的 namespace/group 必须落在 ACL 允许范围内。ConfHub 不再把 App 映射到本地用户，也不在 NATS 路径检查用户的启停状态或 `config.read` 授权；这些账号机制仍适用于 HTTP/WebSocket。NATS 未获 ACL 允许时由 Broker 拒绝（SDK 映射为 `unauthorized`/`forbidden`），服务端不再返回用户维度的 `unauthorized`/`forbidden`。

HTTP 的每次读取和每个 WebSocket 订阅都检查该用户当前快照的 `config.read` 授权；无权读取统一返回 403，不会返回配置内容。账号快照有约 5 秒进程内缓存，因此禁用账号、重置密码或修改授权通常在一个缓存周期内生效，无需重新登录。WebSocket 连接还会在令牌到期或账号 revision 变化时关闭，SDK 会重新登录并按新权限重建订阅。客户端令牌只证明密码已通过校验，不能替代 HTTPS：令牌和密码在明文 HTTP 上都会被窃听。

客户端读取不提供管理端的 namespace/group/配置列表接口；应用必须知道自己要读取的键，或通过自身配置获得这些键。SDK 的本地磁盘缓存可能保存此前已授权的快照；服务器不可达时会按既有缓存语义离线读取，若这不符合要求，请不要启用 `CacheDir`/`cache_dir`。

边缘模式（`CONFHUB_ROLE=edge`）始终禁止管理写入。Cloud 和所有 Edge 同时设置 `CONFHUB_REPLICATION_USERS=true` 后，Cloud 是唯一的账号写入端。Edge 使用云端同步的 UUID、用户名、密码摘要、启停状态、修订和授权做本地认证与授权，不需要预置用户。这些账号与授权只影响 HTTP/WebSocket；NATS 在各站点由独立的证书映射和分组 subject ACL 授权，不随用户同步变化。JWT 签名密钥不参与同步，各站点分别签发会话。

启用用户同步时，Edge 的 HTTP/WebSocket 客户端认证默认 `required`；显式 `optional` 或 `off` 仍允许匿名，不能依赖用户权限阻止匿名访问。首次用户快照前 Edge 不接受旧的本地凭据。快照完成后，短暂断连仍按最后同步的权限服务，因此 Cloud 的禁用/撤权须等边缘重新同步（客户端授权还有约 5 秒的进程内缓存），不是全站即时撤销。未启用同步时，Edge 保留原有本地账号及默认 `optional`。安全与升级步骤见 [云边部署](cloud-edge.md#同步云端用户)。

## 认证及一致性

继续使用默认 2 小时的 HS256 JWT、HttpOnly/SameSite=Strict Cookie 和同源写入检查，无刷新令牌及会话表。JWT sub 为用户 ID，并携带 auth_version。每个管理请求从数据库事务内读取一致的用户及授权快照，禁用用户或版本不符返回 401，无权限返回 403。

权限更新在事务提交后，各实例下一次请求使用新权限；已开始的请求使用其进入鉴权时的快照。本人改密、管理员重置密码和启停用户会递增 auth_version，旧令牌在所有实例失效，重新启用不会恢复旧令牌。本人改密后清除 Cookie，要求重新登录；普通权限变更无需重新登录。退出仅清除本浏览器 Cookie。

用户资料有内部 revision；更新、重置密码和删除携带 expected_revision，并发冲突返回 409。授权替换和账号更新在同一事务提交，不向前端展示 revision。密码为 8–72 字节，使用 bcrypt；用户名为 1–64 个 ASCII 字母、数字、下划线、点或连字符，首字符必须是字母或数字，区分大小写。

控制台登录时获取当前身份，之后每 15 秒以及窗口恢复焦点时刷新；权限变化会刷新组织和配置查询。前端隐藏未授权入口，后端独立检查直接请求。

## 管理 API

路径均以 `/api/admin` 为前缀，用户操作要求同源请求。

| 方法 | 路径 | 正文及响应 |
| --- | --- | --- |
| GET | /me | 当前 User，仅需登录 |
| GET | /users | `after` 用户名游标，limit 默认 25、最大 100；返回 User 数组 |
| POST | /users | username/password 及 enabled/system_admin/clients_read/grants；返回 User |
| PUT | /users/:id | enabled/system_admin/clients_read/grants、expected_revision、confirmed:true；返回 User |
| POST | /users/:id/password | password、expected_revision、confirmed:true；返回 changed:true |
| DELETE | /users/:id | expected_revision、confirmed:true；返回 deleted:true |

User 返回 id、username、enabled、system_admin、clients_read、revision、grants；不返回密码摘要或认证版本。PUT 原子替换全部账号属性与授权，省略布尔值为 false、省略 grants 为清空授权。POST 创建时同样默认禁用且无授权；控制台默认启用、配置权限为空，由管理员选择授权。上述用户管理接口仅系统管理员可调用。

## 数据库升级

初始迁移创建 `users` / `user_grants`；schema 2 增加用户同步水位与镜像就绪标记。首次启动使用配置的初始密码创建 admin，重复启动不会覆盖已保存密码；启用用户同步的 Edge 不创建本地 admin。现有 schema 1 数据库先备份，再运行 `confhub migrate`。

此前试用版数据库不提供升级兼容，需使用空数据库重建。PostgreSQL/MySQL 均提供 migrate 文件；集成验证只使用 PostgreSQL。
