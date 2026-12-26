# woniu4k

**woniu4k 是一个用 Go 编写的轻量级 Emby 兼容媒体服务器**，支持免全库刮削、按需 TMDB 元数据、低内存占用、302 直连播放，以及 115 网盘 / 光鸭网盘播放源与播放凭据管理。门户与管理后台由 [EmbyHub](https://github.com/Abson2/embyhub) 提供。

本仓库源码以 **MIT 协议**开源（见 [LICENSE](LICENSE)），支持 **Linux amd64** 与 **ARM64 / aarch64**。

## 核心特性

- **Emby 兼容接口**：媒体库扫描、条目浏览、搜索、海报墙、外挂字幕、用户与播放权限、播放进度与设备管理，Infuse 等 Emby 客户端可直接连接；不依赖 Emby 程序运行。
- **免全库刮削**：本地 NFO 与本地图片始终优先；配置 `TMDB_API_KEY` 后，仅在打开详情页或缺少图片时按需补全简介、演员、年份、海报与剧集缩略图，元数据与图片均有有界缓存，不做全库批量刮削。
- **直连播放**：播放时只做 302 重定向到媒体源，由客户端直连 CDN，不做转码或 HLS；服务本体内存占用通常在 100 MB 以内（不含 PostgreSQL）。
- **115 / 光鸭播放源**：按需改写 `.strm` 中的网盘链接为带 HMAC 签名的播放地址，经本地适配器换取 302 直链；支持按会员绑定情况限制可见媒体库。
- **播放凭据与会员自助绑定**：EmbyHub 用户端「我的 → 网盘绑定」支持 115 / 光鸭扫码绑定与解绑，凭据与播放适配器共用同一套文件。
- **独立门户与管理后台**：EmbyHub 提供用户社区（求片 / 公告 / 统计）、管理后台与 Telegram 通知机器人；woniu4k 的 `/` 自动 302 跳转到用户端。

## 架构

`compose.yaml`（镜像部署）与 `compose.source.yaml`（源码构建）会启动 4 个 woniu4k 容器；EmbyHub 由 `embyhub/docker-compose.yml` 单独启动并加入同一 Docker 网络。

| 容器 | 端口 | 作用 |
| --- | --- | --- |
| `woniu4k` | `8097` | Go 主服务：Emby 兼容接口、管理 API、播放改写与 302 跳转（不提供 Web 页面） |
| `woniu4k-postgres` | 内部 | PostgreSQL 17 数据库 |
| `woniu4k-p115` | 内部 `127.0.0.1:19410` | 115 播放适配器（与主服务共享网络命名空间） |
| `woniu4k-gy` | 内部 `127.0.0.1:19420` | 光鸭播放适配器（与主服务共享网络命名空间） |
| `embyhub` | `10307` / `10308` | 管理后台 / 用户社区（由 `embyhub/` 独立编排） |

持久化数据：Docker 数据卷 `woniu4k_app-data`、`woniu4k_app-backups`、`woniu4k_postgres-data`、`woniu4k_media`（默认媒体卷），以及部署目录下的 `playback/`（适配器二进制、密钥与播放凭据）和 `embyhub/{config,data}/`。

## 快速开始（Docker 镜像部署）

```bash
git clone git@github.com:zmivip/woniu4k.git /opt/woniu4k && cd /opt/woniu4k

# 1. 准备 playback/ 目录与密钥
mkdir -p playback/state/gy/users playback/shared/member/bindings playback/shared/cookies
openssl rand -hex 16 > playback/state/secret.key
cp playback/state/secret.key playback/shared/cookie.key
openssl rand -hex 16 > playback/state/gy/secret.key
openssl rand -hex 32 > playback/shared/auth.key
[ -f playback/state/gy/episodes.json ] || echo '{}' > playback/state/gy/episodes.json
chmod 600 playback/state/secret.key playback/shared/cookie.key \
          playback/state/gy/secret.key playback/shared/auth.key
chmod 700 playback/shared/cookies playback/shared/member \
          playback/shared/member/bindings playback/state/gy/users

# 2. 配置 .env（填写 POSTGRES_PASSWORD、ADMIN_PASSWORD 等）
cp .env.example .env && chmod 600 .env

# 3. 启动 woniu4k
docker compose pull && docker compose up -d

# 4. 启动 EmbyHub（门户与管理后台）
cd embyhub && cp .env.example .env && chmod 600 .env
docker compose build && docker compose up -d
```

- 镜像 `ghcr.io/zmivip/woniu4k:latest` 为 GHCR 公开包，无需 `docker login`；可用 `IMAGE_TAG` 固定版本。
- 全新服务器从安装 Docker、初始化 `playback/`、配置 `.env` 到启动验证的完整步骤，见 **[docs/docker-install.md](docs/docker-install.md)**。
- 启动后访问：用户端 `http://服务器IP:10308/`，管理端 `http://服务器IP:10307/`（用 woniu4k 的 `admin` 账号与 `ADMIN_PASSWORD` 登录），Emby 客户端连接 `http://服务器IP:8097`。
- 首次登录管理端后，请在「系统设置 → 对外服务门户」填写 Emby 公网地址与用户社区公网地址，并在「系统设置 → 数据获取引擎」选择 **API 穿透**（见 [docs/docker-install.md](docs/docker-install.md#8-首次使用配置清单)）。
- 生产环境建议通过 HTTPS 域名访问，见 [docs/domain.md](docs/domain.md)。

## 使用须知

- **管理员播放开关**：默认管理员不能播放（只有非管理员、未被禁用且已绑定对应网盘凭据的普通用户才能播放）。需要时可设置 `.env` 的 `ALLOW_ADMIN_PLAY=1`，或调用 `PUT /admin/site` 传入 `{"AllowAdminPlay": true}` 开启；开启后管理员同样需要在用户端绑定网盘凭据才能播放。
- **媒体库命名**：普通用户只能看到名称以 `115-`（需绑定 115）或 `光鸭-`（需绑定光鸭）开头的媒体库，例如 `115-电影`；管理员不受限。
- **播放方式**：仅 302 直连媒体源，不支持转码或 HLS，请使用客户端直接播放。
- **密钥与凭据不入库**：`playback/state/`、`playback/shared/`、`.env`、`embyhub/config/` 均已被 `.gitignore` 排除，请妥善备份，不要提交到 Git。
- **适配器二进制不入库**：播放适配器 `playback/bin/playback` 从 GitHub Releases 下载（`playback-linux-amd64` / `playback-linux-arm64` 与 `SHA256SUMS`），也可由 `go-playback/`（Go 1.27 源码）自行编译，见 [go-playback/README.md](go-playback/README.md)。

## 文档导航

| 文档 | 内容 |
| --- | --- |
| [docs/docker-install.md](docs/docker-install.md) | 全新服务器 Docker 部署：安装、初始化、启动、EmbyHub、升级、备份、FAQ |
| [docs/domain.md](docs/domain.md) | 绑定域名：DNS、Caddy / 宝塔反向代理、更新公网地址、验证 |
| [docs/source-deploy.md](docs/source-deploy.md) | 从源码构建与部署、单独编译二进制、启用播放改写 |
| [docs/playback-member.md](docs/playback-member.md) | 播放改写原理、密钥与文件契约、凭据授权、媒体库可见规则 |
| [docs/ops-console.md](docs/ops-console.md) | `/admin/*` 管理接口说明（用户、媒体库、播放中心、任务日志等） |
| [ENV_GUIDE.md](ENV_GUIDE.md) | 环境变量逐项说明（woniu4k、TMDB、播放、EmbyHub） |
| [go-playback/README.md](go-playback/README.md) | 播放适配器源码结构、运行模式、编译命令与载体主机白名单 |
| [docs/embyhub-overlay.md](docs/embyhub-overlay.md) | EmbyHub 自建镜像的 overlay 增量层：三类改动、覆盖文件清单、升级上游核对与回滚 |
| [CHANGELOG.md](CHANGELOG.md) | 版本更新日志 |

## 目录结构

| 路径 | 说明 |
| --- | --- |
| `main.go` | 程序入口：`//go:embed web/*` 嵌入静态资源并调用 `internal/app.Run` |
| `internal/app/*.go` | woniu4k 主服务 Go 源码（Emby 兼容接口、扫描、播放改写、会员策略、管理接口） |
| `internal/store/*.go` | 持久层子包：PostgreSQL 连接封装、`?` 到 `$n` 参数绑定、备份环境变量与全部 schema 迁移 |
| `web/strings/` | Emby 客户端多语言字符串与 `manifest.json`（嵌入二进制） |
| `internal/licensesdk/` | 授权校验空实现（开源版不连接授权服务） |
| `Dockerfile` | 主服务镜像构建文件（仅构建 `woniu4k` 镜像） |
| `compose.yaml` / `compose.source.yaml` | 镜像部署 / 源码构建编排 |
| `playback/bin/playback` | 播放适配器二进制（从 GitHub Releases 下载或自行编译，不入库） |
| `playback/state/`、`playback/shared/` | 本地密钥与播放凭据（运行数据，不入库） |
| `go-playback/` | 播放适配器完整 Go 源码与构建说明 |
| `embyhub/` | EmbyHub 门户/管理后台编排与增量层（`Dockerfile`、`docker-compose.yml`、`overlay/`） |
| `docs/`、`ENV_GUIDE.md`、`CHANGELOG.md` | 项目文档 |

## 开源与授权

本仓库源码使用 MIT 协议，可自由使用、修改和分发，见 [LICENSE](LICENSE)。不包含授权校验，也不会连接任何授权服务。
