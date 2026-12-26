# 后台管理接口（`/admin/*`）

woniu4k 不提供内置 Web 后台页面与文件管理页面（`web/index.html`、`web/webplayer/`、`file-ui/` 已移除）。门户、用户社区与管理后台由 EmbyHub 提供（见 [docker-install.md](docker-install.md#部署-embyhub用户端与管理后台)，用户端 `10308`、管理端 `10307`）；woniu4k 仅保留 Emby 兼容 API、播放 302 重定向与下列 JSON 管理接口。

- 管理接口需管理员 Token（`X-Emby-Token` 或 `Authorization` 请求头）或 API Key。
- `/`、`/web`、`/web/index.html`、`/index.html` 会 302 跳转到 `PORTAL_URL`（默认同主机 `:10308`）。
- `/files/`、`/api/files*`、`/webplayer/*`、`/member`、`/portal` 返回 404。

## 1. 用户与权限

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET/POST/PUT/DELETE | `/admin/users` | 用户列表、创建、修改（改名 / 改密 / 设备数 / 禁用）、删除 |
| POST | `/admin/user-identity` | 用户身份相关操作 |

- 用户 DTO 顶层 `Disabled` 与 `Policy.IsDisabled` 一致，禁用后立即撤销令牌并阻止登录、播放与库可见性。
- 新建用户勾选禁用时写入 `member_profile.disabled=1`。

## 2. 媒体库与扫描

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET/POST/PUT/DELETE | `/admin/libraries` | 媒体库增删改查 |
| GET/PUT | `/admin/library-folders` | 媒体库目录与可见范围 |
| POST | `/admin/directories` / `/admin/order` / `/admin/cover` | 目录浏览、排序、封面 |
| POST | `/admin/scan` / `/admin/scan-all` / `/admin/scan-control` | 单库扫描、全量扫描、暂停 / 恢复 |
| GET/PUT | `/admin/scan-schedule` | 定时扫描计划 |
| GET/PUT | `/admin/media-info` / `/admin/media-item` | 媒体信息与条目管理 |
| POST | `/admin/media-info/restore` | 媒体信息恢复 |
| GET/PUT | `/admin/enhancements` | 增强功能设置 |
| GET/DELETE | `/admin/tmdb` | TMDB 缓存统计 / 清理（`?Mode=all` 清空全部） |

## 3. 运维与站点

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/admin/status` | 总览状态（含 `PlaybackRewrite`、适配器健康） |
| GET | `/admin/system` | 系统监控：CPU / 内存 / 磁盘 / 数据库 / 进程 / 负载、条目 / 用户 / 媒体库计数、播放状态、活动摘要、`ScanPaused`、站点信息、`ServerTime` |
| GET | `/admin/playback` | 播放中心：`LeaseSeconds=180` 内的活跃会话（含空闲秒数、租约剩余、状态 `playing/idle`）、最近续播记录、`Summary` 计数、最近播放错误 |
| GET | `/admin/tasks` | 任务与日志中心：最近 80 条任务、`Counts`、`Paused`、定时扫描计划 `Schedule`、最近 14 个备份文件、`BackupDir`、最近错误 |
| GET/PUT | `/admin/site` | 站点设置：`ServerName/Notice/PlaybackRewrite/AllowAdminPlay/PublicURL/DeviceLeaseSeconds/DataDir/BackupDir/Version/ServerId`；PUT 接收 `ServerName`（1–128 字符，禁 `\r\n\0<>`）、`Notice`（≤1000 rune，禁 NUL）、`AllowAdminPlay`（布尔，管理员播放开关，默认 `false`，环境变量 `ALLOW_ADMIN_PLAY` 优先） |
| GET | `/admin/logs` | 实时日志与错误记录 |
| POST | `/admin/backup` | 数据备份 |
| GET/POST/DELETE | `/admin/keys`（及 `/auth/keys`） | API 密钥管理（EmbyHub 对接用） |

说明：

- `GET /admin/playback` 的活跃会话来自 `plays` 表 `updated > now-180` 的行；心跳超过 90 秒标记为 `idle`，超过 180 秒自动从活跃会话消失。
- `GET /admin/tasks` 过滤掉 `playback/login/proxy/redirect/warning` 类活动，只展示扫描、刷新、提取等后台作业。

## 4. EmbyHub 对接相关接口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/user_usage_stats/submit_custom_query` | EmbyHub 播放统计查询（只读 SQL 翻译为 PostgreSQL），详见 [playback-member.md](playback-member.md#embyhub-兼容接口) |
| GET | `/System/ActivityLog/Entries` | 活动日志（内存，重启清空） |
| GET | `/health` | 健康检查（启用播放改写时附带 `playback` 状态） |

## 5. 验证

- 单测：`go test ./...`（含 `admin_ops_test.go` 的 `TestAdminSystemStatus`、`TestAdminPlaybackCenter`、`TestAdminTaskCenter`、`TestAdminSiteSettings`，以及 `member_test.go` 的用户禁用相关用例）。
- 内置页面与文件管理已移除：`/files/`、`/api/files`、`/webplayer/*` 返回 404；`/` 返回 302 指向 `PORTAL_URL`。
