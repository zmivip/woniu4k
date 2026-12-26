# 环境变量与配置说明

woniu4k 通过 `compose.yaml`（镜像部署）或 `compose.source.yaml`（源码构建）部署，两者读取部署目录下的 `.env`（权限 `chmod 600`）。`.env` 含密码与密钥，请勿提交到 Git。

首次部署最小配置：

```bash
printf 'POSTGRES_PASSWORD=%s\nADMIN_PASSWORD=%s\n' \
  "$(openssl rand -hex 24)" "$(openssl rand -hex 24)" > .env
chmod 600 .env
```

> 启动前请先按 [docs/playback-member.md](docs/playback-member.md#2-目录与密钥) 初始化 `playback/` 目录与密钥；否则 Docker 会把不存在的挂载点创建成目录导致启动失败。

## 1. 基础配置（`.env`）

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `POSTGRES_PASSWORD` | PostgreSQL 密码（必填，会拼入数据库连接串，请使用字母数字） | 无 |
| `ADMIN_PASSWORD` | 首次初始化时的 `admin` 密码（12–72 字节，仅空用户库首次生效） | 无 |
| `HTTP_PORT` | Web 访问端口 | `8097` |
| `TZ` | 时区 | `Asia/Shanghai` |
| `PUID` / `PGID` | 容器运行 UID/GID | `0` / `0` |
| `MEDIA_PATH` | 宿主机媒体目录或卷（可设为 `/data/media` 挂载到容器 `/media`） | `media` 卷 |
| `MEDIA_ROOTS` | 容器内允许访问的媒体根目录，多个用冒号分隔 | `/media` |
| `APP_DATA_PATH` / `APP_BACKUP_PATH` | 应用数据与备份目录或卷 | `app-data` / `app-backups` |
| `PUBLIC_URL` | 站点公网地址（可选） | 空 |
| `PORTAL_URL` | `/` 跳转地址：woniu4k 不再内置页面，`/` 会 302 跳转到该地址，一般填 EmbyHub 用户端如 `http://服务器IP:10308/`；留空按请求主机名 + `:10308` 推导 | 空 |
| `BOOTSTRAP_API_KEY` | 初始 API Key（可选，供 EmbyHub 对接） | 空 |
| `WONIU4K_INSTANCE_ID` | 实例标识（可选，保留兼容） | 空 |
| `IMAGE_TAG` | 镜像版本标签（`compose.yaml` 使用），如 `2026.12.24-180320` | `latest` |
| `WONIU4K_MEM_LIMIT` | woniu4k 容器 `mem_limit` 硬上限 | `256m` |
| `GOMEMLIMIT` | Go 运行时软内存上限 | `200MiB` |

## 2. 播放改写与播放凭据（`.env`）

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `PLAYBACK_REWRITE` | 设为 `1` 启用 STRM 播放链接改写与签名地址；留空关闭 | 空 |
| `PUBLIC_STREAM_BASE` | 客户端可访问的公网入口（`scheme://host[:port]`，不带路径），签名播放地址基于它生成，如 `http://服务器IP:8097` 或 `https://emby.example.com` | 空 |
| `ALLOW_ADMIN_PLAY` | 管理员播放开关：`1`/`true`/`yes`/`on` 允许管理员播放（管理员仍需绑定网盘凭据）；留空时沿用设置项 `allow_admin_play`（默认禁止），非空的其他值（如 `0`）强制禁止并覆盖设置项 | 空（默认禁止） |
| `GY_STRM_HOSTS` | 光鸭 STRM 载体主机白名单（逗号分隔，端口固定 `19120`）：`host` 仅允许 `/s`，`host/*` 额外允许 `/s/<路径>`（剧集载体）；格式错误会导致启动失败；同时透传给 `woniu4k-gy` sidecar | `172.17.0.1,101.42.104.195/*` |
| `P115_CARRIER_HOSTS` | 仅 `woniu4k-p115` sidecar 读取：115 STRM 载体主机白名单（`host:port` 逗号分隔）；非法条目会被忽略 | `172.17.0.1:9100,127.0.0.1:9100` |
| `P115_STRM_HOSTS` | 主服务改写 115 STRM（`u=__ME__`）时的载体主机白名单（`host:port` 逗号分隔）；不在列表内的载体不会生成签名地址，格式错误会导致启动失败 | `172.17.0.1:9100` |
| `CORS_ORIGINS` | 浏览器跨域允许的 Origin（逗号分隔）；留空时仅允许 `emby-local://app` 与 `PORTAL_URL` 的来源；`*` 显式恢复任意 Origin | 空 |
| `TOKEN_BIND_DEVICE` | 设为 `1`/`true` 时登录令牌绑定设备：请求携带的 `DeviceId` 与登录设备不一致即拒绝（未携带 DeviceId 的请求放行） | 空（关闭） |
| `BACKUP_DIR` | 数据库备份文件目录（`/admin/backup` 与定时备份写入位置）；默认容器内 `/app/backups` | `/app/backups` |

播放改写详细原理、密钥文件与媒体库可见规则见 [docs/playback-member.md](docs/playback-member.md)。

### 2.1 登录、令牌与 API Key 安全默认值

- 登录令牌有效期 7 天；剩余不足 3.5 天时在请求中自动滑动续期。可选 `TOKEN_BIND_DEVICE=1` 绑定登录设备。
- 登录失败同时按 IP（每分钟 15 次）与账号退避：同一账号连续失败 5 次后按 30 秒起指数退避（上限 5 分钟），登录成功清零。
- API Key 新增 `scopes` 权限范围（`read`、`user`、`scan` 逗号分隔）：创建时 `POST /admin/keys` 可传 `{"Name":"...","Scopes":"read,user,scan"}`，留空默认 `read`；历史密钥与 `BOOTSTRAP_API_KEY` 默认 `read,user,scan` 保持兼容。`read` 仅可读取媒体与播放；`user` 允许用户管理（创建/改密/策略/设备/会话）；`scan` 允许刷新媒体库、合集维护与封面上传。`/System/Restart` 仅限管理员账号。
- 管理员或 `user` 范围 API Key 代设他人密码时最短 6 字节（原 1 字节已收紧）。
- CORS 默认只对 `emby-local://app` 与 `PORTAL_URL` 来源下发跨域头，不再对所有来源返回 `Access-Control-Allow-Origin: *`；`Access-Control-Allow-Private-Network` 仅在请求携带 `Access-Control-Request-Private-Network: true` 时返回。
- 115 签名播放地址附带 6 小时有效期 `exp`，适配器 `go-playback` 验签后校验过期（无 `exp` 的旧签名仍兼容）。

## 3. 出站 Webhook（`.env`）

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `WEBHOOK_URL` | 出站 Webhook 地址，同 Docker 网络下可填 `http://embyhub:10307/api/v1/webhook?token=<WEBHOOK_TOKEN>`；留空关闭。推送 `LibraryChanged`、`PlaybackStart`、`PlaybackStop` 事件 | 空 |
| `WEBHOOK_TOKEN` | 以 `X-Webhook-Token` 请求头发送（可选） | 空 |

## 4. 按需 TMDB 元数据（`.env`）

配置 `TMDB_API_KEY` 后启用：仅在打开条目详情页，或列表 / 海报墙缺少本地海报、剧集缩略图时按需请求 TMDB。本地 NFO 与本地图片始终优先，只补缺失字段，不做全库批量刮削。元数据缓存在 PostgreSQL（`tmdb_cache` / `tmdb_items`），图片缓存在 `$MEDIA_INFO_ROOT/tmdb-cache/img`（默认位于 `app-data` 卷内）。

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `TMDB_API_KEY` | TMDB v3 API Key 或 v4 Read Access Token（`eyJ` 开头）；留空关闭 | 空 |
| `TMDB_LANG` | 元数据语言 | `zh-CN` |
| `TMDB_CACHE_DAYS` | 元数据缓存有效期（天） | `30` |
| `TMDB_IMAGE_DAYS` | 图片磁盘缓存有效期（天） | `90` |
| `TMDB_CACHE_MAX_MB` | 图片缓存目录上限（MB），超出按最旧文件清理到 90% | `512` |
| `TMDB_MAX_CONCURRENCY` | 发往 TMDB 的最大并发请求数（上限 8） | `3` |
| `TMDB_TIMEOUT_MS` | 详情页同步等待上限（毫秒），超时后后台继续 | `5000` |
| `TMDB_LIST_BUDGET_MS` | 列表页整页等待上限（毫秒） | `2500` |
| `TMDB_API_BASE` / `TMDB_IMAGE_BASE` | 自定义 TMDB API / 图片地址（反代或测试用） | 官方地址 |

运维接口：`GET /admin/tmdb` 查看缓存统计（需管理员或 API Key）；`DELETE /admin/tmdb` 清理过期缓存与图片，`DELETE /admin/tmdb?Mode=all` 清空全部 TMDB 缓存；定时任务 `tmdb-cleanup` 每 6 小时自动清理。

## 5. 旧配置兼容（`.env`）

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `XIAOYA_USERNAME` / `XIAOYA_PASSWORD` | 小雅兼容旧配置（可选） | `dav` / 空 |

## 6. Compose 内部固定变量

以下变量由 `compose.yaml` / `compose.source.yaml` 内部固定，一般无需修改：

| 变量 | 说明 |
| --- | --- |
| `DATABASE_URL` | PostgreSQL 连接串（`postgres://emby:${POSTGRES_PASSWORD}@postgres:5432/emby?sslmode=disable`） |
| `MEDIA_INFO_ROOT` | 应用数据根目录（`/app/data`） |
| `STREAM_KEY_FILE` | 播放签名密钥文件（`/app/playback/state/secret.key`） |
| `GY_DIR` | 光鸭数据目录（`/app/playback/gy`） |
| `P115_LOCAL_URL` / `GY_LOCAL_URL` | 适配器回环地址（`http://127.0.0.1:19410` / `http://127.0.0.1:19420`） |
| `MEMBER_AUTH_LISTEN` | 播放凭据授权桥监听地址（`127.0.0.1:19409`） |
| `MEMBER_AUTH_KEY_FILE` | 授权桥鉴权密钥（`/app/playback/shared/auth.key`） |
| `MEMBER_PORTAL_DATA` / `MEMBER_COOKIE_DIR` / `MEMBER_GY_DIR` | 绑定记录、115 Cookie 与光鸭凭据目录（`/app/playback/shared/member`、`/app/playback/shared/cookies`、`/app/playback/gy`） |
| `MEMBER_COOKIE_KEY_FILE` | 115 Cookie 加密密钥（`/app/playback/shared/cookie.key`） |

适配器 sidecar（`woniu4k-p115`、`woniu4k-gy`）使用 `SERVICE_MODE`、`LISTEN_ADDR`、`KEY_FILE`、`COOKIE_DIR`、`COOKIE_KEY_FILE`、`GY_DIR`、`MEMBER_AUTH_URL`、`MEMBER_AUTH_KEY_FILE` 等变量，均由 compose 固定，详见 [go-playback/README.md](go-playback/README.md)。

## 7. EmbyHub 环境变量（`embyhub/.env`）

EmbyHub 由 `embyhub/docker-compose.yml` 单独部署，复制 `embyhub/.env.example` 为 `embyhub/.env` 后填写：

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `IMAGE_TAG` | EmbyHub 自建镜像标签（基于 `abson2/embyhub:2.7` 叠加 overlay） | `2.7` |
| `EMBY_HOST` | woniu4k 地址（同一 Docker 网络内用容器名） | `http://woniu4k:8097` |
| `EMBY_API_KEY` | woniu4k 的 API 密钥（`POST /admin/keys` 创建或 `BOOTSTRAP_API_KEY`） | 无 |
| `SECRET_KEY` | EmbyHub 会话密钥，必填 `openssl rand -hex 32`（留空每次重启登录失效） | 无 |
| `WEBHOOK_TOKEN` | Emby Webhook 回调令牌（`openssl rand -hex 16`），同时写入 woniu4k 的 `WEBHOOK_URL` | 空 |
| `TZ` | 时区 | `Asia/Shanghai` |

端口：`10307` 管理端、`10308` 用户端；网盘绑定与通知机器人相关配置在管理后台页面中设置。

## 8. 说明

- 数据库名与用户名均为 `emby`，仅用于 PostgreSQL 连接，属于内部命名，不影响对外接口。
- 播放适配器二进制从 GitHub Releases 下载（`playback-linux-amd64` / `playback-linux-arm64`）或由 `go-playback/`（Go 1.27）源码编译；密钥与播放凭据放在 `playback/state/`、`playback/shared/`，整个 `playback/` 均不入库，准备方式见 [docs/playback-member.md](docs/playback-member.md)。
- 普通用户可见媒体库按名称前缀限制：`115-`（需绑定 115）、`光鸭-`（需绑定光鸭）；管理员不受限。
- 播放仅做 302 直连，不做视频转码。
