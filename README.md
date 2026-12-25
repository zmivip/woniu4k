# woniu4k

**woniu4k 是一个用 Go 编写的轻量级 Emby 兼容媒体服务器，主打免全库刮削、低内存占用、直连播放，以及 115 / 光鸭播放源与播放凭据管理。**

- **不依赖 Emby 程序**：媒体扫描、条目索引、用户/权限、播放签名与 302 跳转全部由本程序自己实现；对外提供 Emby 兼容接口，Infuse 等 Emby 客户端可直接连接。门户与管理后台使用 [EmbyHub](https://github.com/Abson2/embyhub)。
- **免全库刮削**：媒体库扫描入库后，配置 `TMDB_API_KEY` 即可按需加载海报墙、演员、剧情简介和剧集缩略图；本地 NFO 与本地图片始终优先，TMDB 只补缺失字段，元数据与图片均有有界缓存，不做全库批量刮削（详见 [ENV_GUIDE.md](ENV_GUIDE.md)）。
- **大库也省内存**：Go 服务本身内存占用通常在 100 MB 以内（不含 PostgreSQL），实际随媒体库、配置和负载变化。
- **直连播放**：播放时 302 重定向到媒体源由客户端直连，不做视频转码。
- **播放源改写与播放凭据**：支持 115 / 光鸭适配器与授权桥，按绑定前缀限制普通用户可见媒体库。

本仓库源码以 **MIT 协议**开源，见 [LICENSE](LICENSE)。

支持 **Linux x64 / amd64** 和 **ARM64 / aarch64**。

## 功能介绍

- Emby 兼容接口，可连接常用 Emby 客户端
- 媒体库全量扫描、增量刷新、定时扫描与目录管理
- NFO、本地海报及媒体元数据读取；可选按需 TMDB 元数据补全（本地优先、有界缓存、缓存清理任务与管理接口 `/admin/tmdb`）
- 外挂字幕增强
- 用户、播放权限与同时播放设备数管理
- 用户管理：创建/改名/改密、播放权限、设备数、禁用账号
- 播放改写：`.strm` 中 115 / 光鸭链接改写为带 HMAC 签名的 `/s`、`/gy/s` 地址，经本地适配器换取 302 直连 CDN
- 媒体库可见规则：普通用户只能看到名称以 `115-`（需绑定 115）或 `光鸭-`（需绑定光鸭）开头的媒体库；管理员不受限
- 门户与管理后台由 EmbyHub 提供：用户端（社区/求片/公告/统计）`10308`、管理端 `10307`；woniu4k 的 `/` 自动 302 跳转到 EmbyHub 用户端
- 实时日志与错误记录
- Docker Compose 部署（woniu4k 4 容器 + EmbyHub 1 容器）

## 架构

`compose.yaml`（镜像部署）与 `compose.source.yaml`（源码构建）都会启动 4 个 woniu4k 容器，EmbyHub 由 `embyhub/docker-compose.yml` 单独启动：

| 容器 | 作用 |
| --- | --- |
| `woniu4k` | Go 主服务，提供 Emby 兼容接口、管理 API 与播放签名，端口 `8097`（不含 Web 页面） |
| `woniu4k-postgres` | PostgreSQL 17 数据库 |
| `woniu4k-p115` | 115 播放适配器，监听主容器网络命名空间内的 `127.0.0.1:19410` |
| `woniu4k-gy` | 光鸭播放适配器，监听 `127.0.0.1:19420` |
| `embyhub` | 由 `embyhub/docker-compose.yml` 单独启动：门户（`10308`）与管理后台（`10307`），通过 Emby 兼容接口与 API Key 对接 `woniu4k:8097` |

数据卷：`woniu4k_app-data`、`woniu4k_app-backups`、`woniu4k_postgres-data`、`woniu4k_media`（默认媒体卷）。`playback/` 目录以 bind mount 方式挂载密钥、凭据与适配器二进制。

## Docker 部署（预构建镜像）

```bash
git clone git@github.com:zmivip/woniu4k.git && cd woniu4k
cp .env.example .env && chmod 600 .env   # 填写 POSTGRES_PASSWORD / ADMIN_PASSWORD 等
docker compose pull && docker compose up -d
```

`compose.yaml` 使用 `ghcr.io/zmivip/woniu4k:${IMAGE_TAG:-latest}`（GHCR 公开镜像，无需 `docker login` 即可拉取），服务器无需 Go 环境。全新服务器从安装 Docker、准备 `playback/`、配置 `.env` 到启动验证的完整步骤见 [docs/docker-install.md](docs/docker-install.md)。

### 门户与管理后台（EmbyHub）

woniu4k 不再内置 Web 页面，门户与管理后台由 EmbyHub 提供（独立编排，加入 `woniu4k_default` 网络）：

```bash
cd embyhub
cp .env.example .env && chmod 600 .env   # 填写 EMBY_API_KEY / SECRET_KEY / WEBHOOK_TOKEN
docker compose build && docker compose up -d
```

`embyhub/Dockerfile` 基于 `abson2/embyhub:2.7` 叠加 `overlay/` 增量层，在用户端「我的」页增加 **网盘绑定**（115 网盘 / 光鸭网盘 扫码绑定、解绑），绑定凭据写入 `playback/shared`（`bindings`、`cookies`、`cookie.key`）与 `playback/state/gy`，与播放 sidecar 共用同一批文件，绑定/解绑后自动同步该会员的 Emby 库权限。

- 用户端：`http://服务器IP:10308/`（社区 / 求片 / 公告 / 统计 / 我的 → 网盘绑定）
- 管理端：`http://服务器IP:10307/`（用 woniu4k 管理员账号密码登录）
- woniu4k 的 `http://服务器IP:8097/` 会 302 跳转到 `PORTAL_URL`（默认同主机 `:10308`）
- 首次登录管理端后，在「系统设置 → 对外服务门户」填写 `EMBY 公网地址`（`http://服务器IP:8097`）与 `用户社区公网地址`（`http://服务器IP:10308`），否则用户端会显示容器内地址 `http://woniu4k:8097`
- 首次登录管理端后，在「系统设置 → 数据获取引擎」选择 **API 穿透**（`playback_data_mode=api`）：woniu4k 的播放记录存在 Postgres，未挂载 `PlaybackReporting.db` 时默认的「直读挂载库」读不到播放历史/排行/仪表盘数据
- 如需入库/播放事件通知，在 woniu4k 的 `.env` 设置 `WEBHOOK_URL=http://embyhub:10307/api/v1/webhook?token=<WEBHOOK_TOKEN>`

`EMBY_API_KEY` 可在 woniu4k 通过 `POST /admin/keys`（管理员令牌）创建，或设置 `BOOTSTRAP_API_KEY` 后重启。

## 从源码部署

```bash
git clone git@github.com:zmivip/woniu4k.git && cd woniu4k
printf 'POSTGRES_PASSWORD=%s\nADMIN_PASSWORD=%s\n' "$(openssl rand -hex 24)" "$(openssl rand -hex 24)" > .env
chmod 600 .env
docker compose -f compose.source.yaml up -d --build
```

`http://服务器IP:8097` 仅提供 Emby 兼容接口与播放 302 重定向，访问 `/` 会跳转到 EmbyHub 用户端（见上节）。管理员账号 `admin` 的初始密码为 `.env` 中的 `ADMIN_PASSWORD`（仅首次初始化时生效）。

> 播放改写与播放凭据需要 `playback/` 目录下的适配器二进制与密钥（`playback/bin/playback`、`playback/state/secret.key`、`playback/shared/*.key` 等）。该目录被 `.gitignore` 排除，不在仓库中，请按 [docs/playback-member.md](docs/playback-member.md) 准备后再启用。

### 启用播放改写（`.env` 示例）

```bash
PLAYBACK_REWRITE=1
PUBLIC_STREAM_BASE=http://你的服务器IP:8097
```

- `PLAYBACK_REWRITE=1`：启用 STRM 播放链接改写与签名地址
- `PUBLIC_STREAM_BASE`：客户端可访问的公网入口，签名播放地址会基于它生成

### 使用提示

- **管理员账号不能播放**：播放只放行非管理员、未被禁用且已绑定有效凭据的普通用户，请用普通用户账号登录 Emby 客户端播放。
- **媒体库命名**：普通用户只能看到 `115-` 或 `光鸭-` 前缀的媒体库，建库时请按此命名（例如 `115-电影`）。
- **凭据文件**：115 Cookie 与光鸭凭据按适配器格式保存在 `playback/` 目录（见 [docs/playback-member.md](docs/playback-member.md)），不再提供 `/member` 自助绑定页面。
- **仅 302 直连播放**：不支持视频转码或 HLS，客户端/播放器请使用直接播放。

## 配置说明

常用环境变量：

| 配置 | 说明 | 默认值 |
| --- | --- | --- |
| `HTTP_PORT` | Web 访问端口 | `8097` |
| `PUID` / `PGID` | 容器运行 UID/GID | `0/0` |
| `MEDIA_PATH` | 宿主机媒体目录或卷 | `media` 卷 |
| `APP_DATA_PATH` / `APP_BACKUP_PATH` | 应用数据与备份目录或卷 | `app-data` / `app-backups` 卷 |
| `MEDIA_ROOTS` | 容器内允许访问的媒体根目录 | `/media` |
| `PUBLIC_URL` | 站点公网地址（可选） | 空 |
| `PORTAL_URL` | `/` 跳转的 EmbyHub 用户端地址（留空按请求主机名 + `:10308` 推导） | 空 |
| `PLAYBACK_REWRITE` | 启用播放链接改写 | 空（关闭） |
| `PUBLIC_STREAM_BASE` | 签名播放地址的公网入口 | 空 |
| `WEBHOOK_URL` | 出站 Webhook 地址（EmbyHub 等），留空关闭 | 空 |
| `WEBHOOK_TOKEN` | 出站 Webhook 的 `X-Webhook-Token` 请求头（可选） | 空 |

完整说明见 [ENV_GUIDE.md](ENV_GUIDE.md)、[docs/playback-member.md](docs/playback-member.md)、[docs/ops-console.md](docs/ops-console.md)。

## 目录结构

- `main.go`、`browsing.go`、`scanner.go`、`compat.go`、`playback_front.go`、`member.go`、`member_policy.go`、`admin_ops.go` 等：Go 后端源码
- `web/strings/`：Emby 客户端多语言字符串（嵌入二进制，供 Emby 客户端兼容接口使用）
- `embyhub/`：EmbyHub 门户/管理后台部署编排（`Dockerfile`、`docker-compose.yml`、`.env.example`、`overlay/` 会员网盘绑定增量层）
- `playback/`：播放适配器二进制、密钥与播放凭据（本地运行数据，不入库）
- `docs/`：部署、播放/播放凭据、后台接口、Emby 接口文档

## 开源与授权

本仓库源码使用 MIT 协议，可自由使用、修改和分发，见 [LICENSE](LICENSE)。不包含授权校验，也不会连接任何授权服务。
