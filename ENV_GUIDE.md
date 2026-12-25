# 环境变量与配置说明

woniu4k 通过 `compose.yaml`（拉取 GHCR 镜像）或 `compose.source.yaml`（源码构建）部署，两者都读取部署目录的 `.env`（`chmod 600 .env`）。`.env` 含密码和密钥，请勿提交到 Git 仓库。

首次部署最小配置：

```bash
printf 'POSTGRES_PASSWORD=%s\nADMIN_PASSWORD=%s\n' "$(openssl rand -hex 24)" "$(openssl rand -hex 24)" > .env
chmod 600 .env
docker compose -f compose.source.yaml up -d --build
```

## 基础配置

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `HTTP_PORT` | Web 访问端口 | `8097` |
| `TZ` | 时区 | `Asia/Shanghai` |
| `PUID` / `PGID` | 容器运行 UID/GID | `0` / `0` |
| `POSTGRES_PASSWORD` | PostgreSQL 密码（必填，会拼入数据库连接串，请使用字母数字） | 无 |
| `ADMIN_PASSWORD` | 首次初始化时的管理员密码（12–72 字节，仅空用户库首次生效） | 无 |
| `PUBLIC_URL` | 站点公网地址（可选） | 空 |
| `PORTAL_URL` | 门户跳转地址：woniu4k 内置页面已移除，`/` 会 302 跳转到该地址，一般填 EmbyHub 用户端 `http://服务器IP:10308/`；留空按请求主机名 + `:10308` 推导 | 空 |
| `BOOTSTRAP_API_KEY` | 初始 API Key（可选） | 空 |
| `WONIU4K_INSTANCE_ID` | 实例标识（可选，保留兼容） | 空 |
| `MEDIA_ROOTS` | 容器内允许访问的媒体根目录，多个用冒号分隔 | `/media` |
| `MEDIA_PATH` | 宿主机媒体目录或卷（可改为 `/你的影视目录:/media:rw`） | `media` 卷 |
| `APP_DATA_PATH` / `APP_BACKUP_PATH` | 应用数据与备份目录或卷 | `app-data` / `app-backups` 卷 |

## 播放改写与播放凭据

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `PLAYBACK_REWRITE` | 设为 `1` 启用 STRM 播放链接改写与签名地址；留空关闭 | 空 |
| `PUBLIC_STREAM_BASE` | 客户端可访问的公网入口，签名播放地址基于它生成，如 `http://服务器IP:8097` | 空 |
| `WEBHOOK_URL` | 可选：出站 Webhook 地址，同网络下可填 `http://embyhub:10307/api/v1/webhook?token=xxx`；留空关闭 | 空 |
| `WEBHOOK_TOKEN` | 可选：同时以 `X-Webhook-Token` 请求头发送 | 空 |

以下变量由 `compose.source.yaml` 内部固定，一般无需修改：

| 变量 | 说明 |
| --- | --- |
| `DATABASE_URL` | PostgreSQL 连接串（默认 `postgres://emby:${POSTGRES_PASSWORD}@postgres:5432/emby`） |
| `MEDIA_INFO_ROOT` | 应用数据根目录（`/app/data`） |
| `STREAM_KEY_FILE` | 播放签名密钥文件（`/app/playback/state/secret.key`） |
| `GY_DIR` | 光鸭数据目录（`/app/playback/gy`） |
| `P115_LOCAL_URL` / `GY_LOCAL_URL` | 适配器回环地址（`http://127.0.0.1:19410` / `:19420`） |
| `MEMBER_AUTH_LISTEN` | 播放凭据授权桥监听地址（`127.0.0.1:19409`） |
| `MEMBER_AUTH_KEY_FILE` | 授权桥鉴权密钥（`/app/playback/shared/auth.key`） |
| `MEMBER_PORTAL_DATA` / `MEMBER_COOKIE_DIR` / `MEMBER_GY_DIR` | 绑定记录、115 Cookie 与光鸭凭据目录 |
| `MEMBER_COOKIE_KEY_FILE` | 115 Cookie 加密密钥（`/app/playback/shared/cookie.key`） |
| `XIAOYA_USERNAME` / `XIAOYA_PASSWORD` | 小雅兼容旧配置（可选） |

## EmbyHub（门户与管理后台）

EmbyHub 由 `embyhub/docker-compose.yml` 单独部署，读取 `embyhub/.env`（见 `embyhub/.env.example`）：

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `IMAGE_TAG` | EmbyHub 镜像版本 | `2.7` |
| `EMBY_HOST` | woniu4k 地址（同一 Docker 网络内用容器名） | `http://woniu4k:8097` |
| `EMBY_API_KEY` | woniu4k 的 API 密钥（`POST /admin/keys` 创建或 `BOOTSTRAP_API_KEY`） | 无 |
| `SECRET_KEY` | EmbyHub 会话密钥，必填 `openssl rand -hex 32` | 无 |
| `WEBHOOK_TOKEN` | Emby Webhook 回调令牌（`openssl rand -hex 16`），同时写入 woniu4k 的 `WEBHOOK_URL` | 空 |

端口：`10307` 管理端、`10308` 用户端。woniu4k 不再内置 Web 页面，`/` 跳转到 `PORTAL_URL`（默认同主机 `:10308`）。

## 说明

- 数据库名和用户名为 `emby`，仅用于 PostgreSQL 连接，属于内部命名，不影响对外接口。
- 播放适配器二进制与密钥放在 `playback/` 目录（`playback/bin/playback`、`playback/state/secret.key`、`playback/shared/*.key` 等），该目录不入库，准备方式见 [docs/playback-member.md](docs/playback-member.md)。
- 普通用户可见媒体库按名称前缀限制：`115-`（需绑定 115）、`光鸭-`（需绑定光鸭）；管理员不受限。
- 播放仅做 302 直连，不做视频转码。
