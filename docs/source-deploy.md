# 从源码构建与部署

本文说明如何用仓库源码构建并运行 woniu4k（`compose.source.yaml`），以及单独编译二进制或播放适配器。

## 1. 环境要求

- Linux 服务器（`amd64` / `arm64`），已安装 Docker Engine 24+ 与 Docker Compose v2
- 首次构建需联网拉取基础镜像（`golang:1.26-bookworm`、`postgres:17-bookworm`）与 Go 模块依赖
- 其余环境要求（内存、磁盘、端口）与镜像部署相同，见 [docker-install.md](docker-install.md#1-环境要求)

## 2. 一键构建部署

```bash
git clone git@github.com:zmivip/woniu4k.git /opt/woniu4k && cd /opt/woniu4k
printf 'POSTGRES_PASSWORD=%s\nADMIN_PASSWORD=%s\n' \
  "$(openssl rand -hex 24)" "$(openssl rand -hex 24)" > .env
chmod 600 .env
```

启用播放改写时，按 [playback-member.md](playback-member.md#2-目录与密钥) 初始化 `playback/` 目录与密钥，并在 `.env` 中设置：

```bash
PLAYBACK_REWRITE=1
PUBLIC_STREAM_BASE=http://服务器IP:8097
```

构建并启动：

```bash
docker compose -f compose.source.yaml up -d --build
```

- `compose.source.yaml` 与 `compose.yaml` 的项目名、容器名、数据卷完全一致，可共用数据目录。
- 主服务镜像由 `Dockerfile` 多阶段构建：`golang:1.26-bookworm` 编译（`CGO_ENABLED=0`，`-trimpath -ldflags "-s -w"`），运行时基于 `postgres:17-bookworm`。
- `woniu4k-p115` 与 `woniu4k-gy` 复用主镜像并覆盖入口为 `/usr/local/bin/playback`，二进制来自挂载的 `playback/bin/playback`（从 GitHub Releases 下载或由 `go-playback/` 编译）。
- 验证方式与镜像部署相同，见 [docker-install.md](docker-install.md#7-启动与验证)。

部署 EmbyHub 用户端与管理后台：

```bash
cd embyhub
cp .env.example .env && chmod 600 .env   # 填写 EMBY_API_KEY / SECRET_KEY / WEBHOOK_TOKEN
docker compose build && docker compose up -d
```

## 3. 单独编译二进制（可选）

### 3.1 主服务 woniu4k

需要 Go 1.26+：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o woniu4k .
# ARM64：
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o woniu4k-arm64 .
```

### 3.2 播放适配器 playback

适配器二进制通过 GitHub Releases 发布（`playback-linux-amd64` / `playback-linux-arm64`，推送 `v*` 标签时由 CI 构建），完整源码在 `go-playback/`（19 个 Go 文件，需 Go 1.27，纯 Go 依赖）。需要修改源码、其他架构或自行构建时：

```bash
cd go-playback
# amd64（对应 Release 资产 playback-linux-amd64）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o ../playback/bin/playback .
# ARM64（对应 Release 资产 playback-linux-arm64）
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o ../playback/bin/playback .
```

运行模式、环境变量与载体主机白名单（`GY_STRM_HOSTS` / `P115_CARRIER_HOSTS`）见 [go-playback/README.md](../go-playback/README.md)。

## 4. 测试

```bash
go test ./...
```

部分依赖真实 PostgreSQL 或媒体夹具的测试在无对应环境时会跳过或需先准备环境变量，按测试输出为准。

## 5. 使用提示

- **管理员播放开关**：默认管理员账号不能播放（只有非管理员、未被禁用且已绑定有效凭据的普通用户才能播放）；需要时可在 `.env` 设置 `ALLOW_ADMIN_PLAY=1`，或调用 `PUT /admin/site` 传入 `{"AllowAdminPlay": true}`，管理员也需先绑定网盘凭据。普通用户请用普通账号登录 Emby 客户端。
- **媒体库命名**：普通用户只能看到 `115-` 或 `光鸭-` 前缀的媒体库，建库时请按此命名（例如 `115-电影`）。
- **播放凭据**：115 Cookie 与光鸭凭据按适配器格式保存在 `playback/` 目录（见 [playback-member.md](playback-member.md)），普通会员在 EmbyHub 用户端「我的 → 网盘绑定」自助扫码绑定，不再提供 `/member` 自助页面。
- **仅 302 直连播放**：不支持视频转码或 HLS，客户端 / 播放器请使用直接播放。
- **域名与 HTTPS**：见 [domain.md](domain.md)。

## 6. 相关文档

- [README](../README.md)：项目简介与文档导航
- [docker-install.md](docker-install.md)：Docker 镜像部署完整步骤
- [playback-member.md](playback-member.md)：播放改写、适配器与播放凭据
- [ENV_GUIDE.md](../ENV_GUIDE.md)：环境变量说明
