# woniu4k

**woniu4k 是一个用 Go 编写的轻量级 Emby 兼容媒体服务器，主打免全库刮削、低内存占用、直连播放，以及 115 / 光鸭播放源与会员管理。**

- **不依赖 Emby 程序**：媒体扫描、条目索引、用户/权限、播放签名、302 跳转、管理后台和会员中心全部由本程序自己实现；对外提供 Emby 兼容接口，Infuse 等 Emby 客户端可直接连接。
- **免全库刮削**：媒体库扫描入库后，配置 TMDB 即可按需加载海报墙、演员、剧情简介和剧集缩略图。
- **大库也省内存**：Go 服务本身内存占用通常在 100 MB 以内（不含 PostgreSQL），实际随媒体库、配置和负载变化。
- **直连播放**：播放时 302 重定向到媒体源由客户端直连，不做视频转码；内置 Web 播放器。
- **播放源改写与会员体系**：支持 115 / 光鸭适配器、会员中心、按绑定前缀限制会员可见媒体库。

本仓库源码以 **MIT 协议**开源，见 [LICENSE](LICENSE)。

支持 **Linux x64 / amd64** 和 **ARM64 / aarch64**。

## 功能介绍

- Emby 兼容接口，可连接常用 Emby 客户端
- Web 媒体库、海报墙、影视详情与 Web 播放器
- 媒体库全量扫描、增量刷新、定时扫描与目录管理
- NFO、本地海报及媒体元数据读取，TMDB 元数据与刮削管理
- 外挂字幕增强
- 用户、播放权限与同时播放设备数管理
- 会员中心（`/member`）：会员注册、115 Cookie 绑定、光鸭凭据绑定、到期/禁用、改密
- 播放改写：`.strm` 中 115 / 光鸭链接改写为带 HMAC 签名的 `/s`、`/gy/s` 地址，经本地适配器换取 302 直连 CDN
- 会员可见库规则：普通会员只能看到名称以 `115-`（需绑定 115）或 `光鸭-`（需绑定光鸭）开头的媒体库；管理员不受限
- 运维控制台后台：总览、媒体库、系统监控、播放中心、任务与日志、站点设置、用户管理、数据备份
- 文件管理
- 实时日志与错误记录
- Docker Compose 部署（4 容器）

## 架构

`compose.yaml`（镜像部署）与 `compose.source.yaml`（源码构建）都会启动 4 个容器：

| 容器 | 作用 |
| --- | --- |
| `woniu4k` | Go 主服务，提供 Emby 兼容接口、Web 后台/会员中心与播放签名，端口 `8097` |
| `woniu4k-postgres` | PostgreSQL 17 数据库 |
| `woniu4k-p115` | 115 播放适配器，监听主容器网络命名空间内的 `127.0.0.1:19410` |
| `woniu4k-gy` | 光鸭播放适配器，监听 `127.0.0.1:19420` |

数据卷：`woniu4k_app-data`、`woniu4k_app-backups`、`woniu4k_postgres-data`、`woniu4k_media`（默认媒体卷）。`playback/` 目录以 bind mount 方式挂载密钥、凭据与适配器二进制。

## Docker 部署（预构建镜像）

```bash
git clone git@github.com:zmivip/woniu4k.git && cd woniu4k
cp .env.example .env && chmod 600 .env   # 填写 POSTGRES_PASSWORD / ADMIN_PASSWORD 等
docker compose pull && docker compose up -d
```

`compose.yaml` 使用 `ghcr.io/zmivip/woniu4k:${IMAGE_TAG:-latest}`，服务器无需 Go / Node 环境；私有镜像需先 `docker login ghcr.io -u zmivip`。全新服务器从安装 Docker、准备 `playback/`、配置 `.env` 到启动验证的完整步骤见 [docs/docker-install.md](docs/docker-install.md)。

## 从源码部署

```bash
git clone git@github.com:zmivip/woniu4k.git && cd woniu4k
printf 'POSTGRES_PASSWORD=%s\nADMIN_PASSWORD=%s\n' "$(openssl rand -hex 24)" "$(openssl rand -hex 24)" > .env
chmod 600 .env
docker compose -f compose.source.yaml up -d --build
```

访问 `http://服务器IP:8097`，用户名 `admin`，密码为 `.env` 中的 `ADMIN_PASSWORD`（仅首次初始化时生效）。

> 播放改写与会员系统需要 `playback/` 目录下的适配器二进制与密钥（`playback/bin/playback`、`playback/state/secret.key`、`playback/shared/*.key` 等）。该目录被 `.gitignore` 排除，不在仓库中，请按 [docs/playback-member.md](docs/playback-member.md) 准备后再启用。

### 启用播放改写与会员系统（`.env` 示例）

```bash
PLAYBACK_REWRITE=1
PUBLIC_STREAM_BASE=http://你的服务器IP:8097
MEMBER_REGISTER=1
```

- `PLAYBACK_REWRITE=1`：启用 STRM 播放链接改写与签名地址
- `PUBLIC_STREAM_BASE`：客户端可访问的公网入口，签名播放地址会基于它生成
- `MEMBER_REGISTER=1`：允许会员在 `/member` 自助注册（之后可在后台切换）

### 使用提示

- **管理员账号不能播放**：播放只放行非管理员、未被禁用且已绑定有效凭据的会员，请用会员账号登录主站或 `/member` 播放。
- **会员媒体库命名**：普通会员只能看到 `115-` 或 `光鸭-` 前缀的媒体库，建库时请按此命名（例如 `115-电影`）。
- **115 Cookie 会过期**：过期后到 `/member` 重新绑定即可。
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
| `PLAYBACK_REWRITE` | 启用播放链接改写 | 空（关闭） |
| `PUBLIC_STREAM_BASE` | 签名播放地址的公网入口 | 空 |
| `MEMBER_REGISTER` | 允许会员自助注册 | 空（关闭） |
| `WEBHOOK_URL` | 出站 Webhook 地址（EmbyHub 等），留空关闭 | 空 |
| `WEBHOOK_TOKEN` | 出站 Webhook 的 `X-Webhook-Token` 请求头（可选） | 空 |

完整说明见 [ENV_GUIDE.md](ENV_GUIDE.md)、[docs/playback-member.md](docs/playback-member.md)、[docs/ops-console.md](docs/ops-console.md)。

## 目录结构

- `main.go`、`browsing.go`、`scanner.go`、`compat.go`、`playback_front.go`、`member.go`、`member_policy.go`、`admin_ops.go` 等：Go 后端源码
- `web/`：内置页面（后台 `index.html`、会员中心 `member.html`、Web 播放器 `webplayer/`）
- `file-ui/`：文件管理前端（Vue + Vite）源码
- `playback/`：播放适配器二进制、密钥与会员凭据（本地运行数据，不入库）
- `docs/`：播放/会员、运维控制台、Emby 接口文档

## 开源与授权

本仓库源码使用 MIT 协议，可自由使用、修改和分发，见 [LICENSE](LICENSE)。不包含授权校验，也不会连接任何授权服务。
