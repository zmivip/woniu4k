# Docker 安装与部署指南

本文说明如何在一台全新的 Linux 服务器上用 Docker 部署 woniu4k：从安装 Docker 引擎，到拉取 `ghcr.io/zmivip/woniu4k` 镜像、配置 `.env`、启动 4 个容器，并部署 EmbyHub 门户与管理后台，完成首次使用。

> 两种部署方式：
> - **镜像部署（本文，推荐）**：使用 `compose.yaml`，直接拉取 GHCR 预构建镜像，服务器无需 Go 环境。
> - **源码部署**：使用 `compose.source.yaml`，本地 `docker compose -f compose.source.yaml up -d --build` 构建镜像，见 [README](../README.md#从源码部署)。
>
> 两者项目名、容器名、数据卷完全相同，可以共用数据目录；`compose.yaml` 通过 `IMAGE_TAG` 指定镜像版本（默认 `latest`）。

## 1. 环境要求

- Linux 服务器，架构 `amd64`（x86_64）或 `arm64`（aarch64）
- Docker Engine 24+ 与 Docker Compose v2（`docker compose` 插件）
- 内存 ≥ 1 GB（建议 2 GB；程序本体常驻约 100 MB，PostgreSQL 另计）
- 磁盘：镜像约 1 GB（压缩后更小），另留媒体与备份空间
- 放行端口：`8097/tcp`（woniu4k，可用 `HTTP_PORT` 修改）、`10307/tcp`（EmbyHub 管理端）、`10308/tcp`（EmbyHub 用户端）
- 能访问 `ghcr.io`（拉取镜像）和 Docker Hub / 镜像源（拉取 `postgres:17-bookworm`）

## 2. 安装 Docker

### 方式 A：官方脚本（最简单）

```bash
curl -fsSL https://get.docker.com | sh
# 国内网络可改用阿里云镜像源：
# curl -fsSL https://get.docker.com | sh -s -- --mirror Aliyun
sudo systemctl enable --now docker
```

### 方式 B：Ubuntu / Debian 手动安装（apt 官方源）

```bash
sudo apt-get update
sudo apt-get install -y ca-certificates curl gnupg
sudo install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg | sudo gpg --dearmor -o /etc/apt/keyrings/docker.gpg
sudo chmod a+r /etc/apt/keyrings/docker.gpg
echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo "${UBUNTU_CODENAME:-$VERSION_CODENAME}") stable" | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
sudo apt-get update
sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
sudo systemctl enable --now docker
```

### 验证安装

```bash
docker --version
docker compose version
docker run --rm hello-world
```

> 如果拉取 Docker Hub 镜像很慢，可配置镜像加速（可选）：
>
> ```bash
> sudo tee /etc/docker/daemon.json >/dev/null <<'EOF'
> {
>   "registry-mirrors": ["https://docker.1ms.run"]
> }
> EOF
> sudo systemctl restart docker
> ```
>
> 镜像源可用性请以实际为准，可替换为其他可用加速地址。

## 3. 获取部署文件

```bash
sudo mkdir -p /opt/woniu4k && sudo chown "$USER":"$USER" /opt/woniu4k
git clone git@github.com:zmivip/woniu4k.git /opt/woniu4k
cd /opt/woniu4k
```

> 仓库为私有仓库，需有权限的 SSH Key 或 GitHub 凭据。若只做镜像部署，最少只需要部署目录中的 `compose.yaml` 与 `.env.example` 两个文件（可 `scp` 上传），但播放改写/播放凭据所需的 `playback/` 目录仍需按下一步准备。

## 4. 准备 `playback/` 目录（必做）

`compose.yaml` 固定挂载了 `./playback/` 下的密钥与适配器文件。如果这些文件不存在，Docker 会把不存在的挂载点自动创建成**目录**，导致适配器容器或主服务启动失败。因此启动前先初始化：

```bash
cd /opt/woniu4k
mkdir -p playback/bin playback/state/gy/users \
         playback/shared/member/bindings playback/shared/cookies

# 32 字节随机密钥：播放 URL 签名 + 115 Cookie 加密（建议同值）
openssl rand -hex 16 > playback/state/secret.key
cp playback/state/secret.key playback/shared/cookie.key

# 光鸭适配器密钥（>=16 字节）与授权桥密钥（>=32 字节）
openssl rand -hex 16 > playback/state/gy/secret.key
openssl rand -hex 32 > playback/shared/auth.key

# 光鸭分享白名单（可先为空对象，后续补充）
[ -f playback/state/gy/episodes.json ] || echo '{}' > playback/state/gy/episodes.json

chmod 600 playback/state/secret.key playback/shared/cookie.key \
          playback/state/gy/secret.key playback/shared/auth.key
chmod 700 playback/shared/cookies playback/shared/member \
          playback/shared/member/bindings playback/state/gy/users
```

适配器二进制 `playback/bin/playback` 已随仓库提供（Linux x86-64 预编译产物），全新克隆后确认文件存在且可执行即可，无需额外拷贝：

```bash
# 仅在使用播放改写 / 115 / 光鸭 适配器时需要
chmod +x playback/bin/playback   # 若权限丢失
```

- **完整部署**（含 115 / 光鸭 播放改写）：直接使用仓库内的 `playback/bin/playback`；ARM64 服务器可用仓库内的 `go-playback/` 源码交叉编译对应架构二进制替换（`CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build`，需 Go 1.27，见 [go-playback/README.md](../go-playback/README.md)）。
- **仅主服务**（不做播放改写）：不启动两个适配器容器即可，先执行上面的目录与密钥初始化，然后第 7 步用 `docker compose up -d woniu4k postgres` 启动，`.env` 中 `PLAYBACK_REWRITE` 留空。

> 密钥与凭据文件（`playback/state/`、`playback/shared/` 等）切勿提交到 Git，已在 `.gitignore` 中排除；随仓库入库的是 `playback/bin/playback` 二进制与 `go-playback/` 源码（源码本身不含任何密钥，均在运行时从上述文件读取）。目录与文件字节契约详见 [playback-member.md](playback-member.md)。

## 5. 配置 `.env`

```bash
cp .env.example .env
chmod 600 .env
# 生成随机密码（填入 .env 的 POSTGRES_PASSWORD 与 ADMIN_PASSWORD）
openssl rand -hex 24
openssl rand -hex 24
```

编辑 `.env`，最少需要填：

```bash
POSTGRES_PASSWORD=字母数字随机串        # 必填，会拼进数据库连接串
ADMIN_PASSWORD=至少12位的随机串         # 必填，首次初始化 admin 密码
HTTP_PORT=8097
TZ=Asia/Shanghai

# 可选：宿主机影视目录（默认用 media 数据卷）
# MEDIA_PATH=/data/media

# 播放改写
PLAYBACK_REWRITE=1
PUBLIC_STREAM_BASE=http://服务器公网IP:8097
```

| 变量 | 说明 |
| --- | --- |
| `POSTGRES_PASSWORD` | 数据库密码，必填，建议只用字母数字 |
| `ADMIN_PASSWORD` | `admin` 账号初始密码（12–72 字节），**仅在空数据库首次启动时生效** |
| `HTTP_PORT` | 对外端口，默认 `8097` |
| `MEDIA_PATH` | 媒体目录，默认 `media` 数据卷；设为宿主机路径即可（如 `MEDIA_PATH=/data/media`，compose 会挂载到容器 `/media`） |
| `PLAYBACK_REWRITE` | `1` 启用 STRM 链接改写；留空关闭 |
| `PUBLIC_STREAM_BASE` | 客户端可访问的 woniu4k 地址（`http://IP:8097` 或 `https://域名`），签名播放地址基于它生成 |
| `WEBHOOK_URL` | 可选：出站 Webhook 地址，同网络下可填 `http://embyhub:10307/api/v1/webhook?token=xxx`；留空关闭 |
| `WEBHOOK_TOKEN` | 可选：同时以 `X-Webhook-Token` 请求头发送 |
| `PORTAL_URL` | 可选：`/` 跳转的 EmbyHub 用户端地址，如 `http://服务器IP:10308/`；留空按请求主机名 + `:10308` 推导 |
| `IMAGE_TAG` | 固定镜像版本，如 `2026.12.24-180320`；默认 `latest` |

完整变量说明见 [ENV_GUIDE.md](../ENV_GUIDE.md)。

## 6. 拉取镜像

`ghcr.io/zmivip/woniu4k` 已设为**公开包**，可直接拉取，无需登录：

```bash
docker compose pull
```

若后续在 GitHub 包设置里改回 Private，则需要用 `zmivip` 账号生成 PAT 登录后再拉取：

1. GitHub → Settings → Developer settings → Personal access tokens
   - Classic：勾选 `read:packages`
   - 或 Fine-grained：Resource owner 选 `zmivip`，Permissions → `Packages` 设为 Read-only
2. 在服务器登录并拉取：

```bash
echo '你的PAT' | docker login ghcr.io -u zmivip --password-stdin
docker compose pull
docker logout ghcr.io   # 可选；登出后本地已有镜像仍可运行，但再次 pull 需重新登录
```

也可以直接指定版本：

```bash
IMAGE_TAG=2026.12.24-180320 docker compose pull
```

## 7. 启动与验证

```bash
cd /opt/woniu4k
docker compose up -d
# 仅主服务 + 数据库（不启用播放改写）：
# docker compose up -d woniu4k postgres
```

验证：

```bash
docker compose ps
# 期望：woniu4k、woniu4k-postgres、woniu4k-p115、woniu4k-gy 均为 running / healthy

curl -s http://127.0.0.1:8097/health
# 期望：{"status":"ok"}，启用播放改写时附带 playback 状态

# 适配器探活（完整部署时）
docker compose exec woniu4k sh -c \
  'wget -qO- http://127.0.0.1:19410/healthz; wget -qO- http://127.0.0.1:19420/healthz'
# 期望：{"ok":true}
```

浏览器访问 `http://服务器IP:8097` 会 302 跳转到 EmbyHub 用户端（默认 `http://服务器IP:10308/`，可用 `PORTAL_URL` 指定）。woniu4k 自身不再内置 Web 页面，仅提供 Emby 兼容 API、管理 API 与播放 302 重定向；`/files/`、`/webplayer/` 等内置页面路径返回 404。

### 部署 EmbyHub（门户与管理后台）

```bash
cd /opt/woniu4k/embyhub
cp .env.example .env && chmod 600 .env
```

填写 `.env`：

- `EMBY_HOST=http://woniu4k:8097`（已在 compose 中默认）
- `EMBY_API_KEY=`：woniu4k 的 API 密钥（用管理员令牌 `POST /admin/keys` 创建，或设置 `BOOTSTRAP_API_KEY`）
- `SECRET_KEY=`：`openssl rand -hex 32`
- `WEBHOOK_TOKEN=`：`openssl rand -hex 16`

```bash
docker compose build     # 基于 abson2/embyhub:2.7 叠加 embyhub/overlay（会员网盘绑定）
docker compose up -d
docker compose ps        # embyhub 应为 running / healthy
```

- 用户端：`http://服务器IP:10308/`（社区 / 求片 / 公告 / 统计 / 我的 → 网盘绑定）
- 管理端：`http://服务器IP:10307/`（用 woniu4k 管理员账号密码登录）
- 网盘绑定：用户端「我的」页顶部「网盘绑定」卡片支持 115 网盘 / 光鸭网盘 扫码绑定与解绑，绑定结果写入 `playback/shared`（`bindings`、`cookies`）与 `playback/state/gy`，与播放 sidecar 共用同一批凭据文件，并自动同步该会员可见的片库（`115-` / `光鸭-` 前缀库）
- 首次登录管理端后，在「系统设置 → 对外服务门户」填写 `EMBY 公网地址`（`http://服务器IP:8097`）与 `用户社区公网地址`（`http://服务器IP:10308`），否则用户端「访问节点」会显示容器内地址 `http://woniu4k:8097`
- 首次登录管理端后，在「系统设置 → 数据获取引擎」选择 **API 穿透**（`playback_data_mode=api`）：woniu4k 的播放记录存在 Postgres，没有挂载 `PlaybackReporting.db`，保持默认的「直读挂载库」会导致播放历史 / 排行 / 仪表盘统计读不到真实数据
- 事件通知（可选）：在 `/opt/woniu4k/.env` 设置 `WEBHOOK_URL=http://embyhub:10307/api/v1/webhook?token=<WEBHOOK_TOKEN>`，再 `docker compose up -d` 重建 woniu4k

## 8. 首次使用要点

1. **建媒体库**：通过管理员令牌调用 `POST /admin/libraries` 等管理接口添加目录（容器内 `/media/...`），扫描入库。普通用户可见库规则要求库名以 `115-`（绑定 115 后可见）或 `光鸭-`（绑定光鸭后可见）开头，例如 `115-电影`；管理员不受限。
2. **管理员不能播放**：播放只放行非管理员、未被禁用且已绑定有效凭据的普通用户。请用普通用户账号登录 Emby 客户端播放。
3. **播放凭据**：115 Cookie（含 `UID`/`CID`/`SEID`）与光鸭凭据按适配器格式放在 `playback/` 目录，详见 [playback-member.md](playback-member.md)；普通会员可在 EmbyHub 用户端「我的 → 网盘绑定」自助扫码绑定/解绑（需先绑定才可播放对应前缀的片库），旧会员中心 `/member` 已下线。
4. **播放方式**：仅 302 直连媒体源，不做转码 / HLS，请使用客户端直接播放。
5. **公网访问**：直接用 `IP:8097` 是明文 HTTP；如用域名，建议在前面加 HTTPS 反代，并把 `PUBLIC_STREAM_BASE` 设为 `https://你的域名`（反代需覆盖整个站点，至少 `/s`、`/gy/s` 与 Emby 接口）。

## 9. 升级与回滚

```bash
cd /opt/woniu4k
docker compose pull
docker compose up -d
```

- 默认跟踪 `latest`；生产环境建议在 `.env` 中固定 `IMAGE_TAG=<版本标签>`（GHCR 每次构建会生成 `YYYY.MM.DD-HHmmss` 与 `sha-<短提交>` 标签）。
- 升级前可先调用 `POST /admin/backup` 做一次数据备份，或备份 `woniu4k_postgres-data` 卷与 `playback/` 目录。
- 回滚：把 `IMAGE_TAG` 改回旧标签，再 `docker compose up -d`。

## 10. 备份、迁移与卸载

- 数据卷：`woniu4k_app-data`（应用数据）、`woniu4k_app-backups`（备份）、`woniu4k_postgres-data`（数据库）、`woniu4k_media`（默认媒体卷）；以及部署目录下的 `playback/`（密钥与播放凭据）。
- 停止服务（保留数据）：`docker compose down`。**不要**加 `-v`，否则会删除数据卷。
- 迁移服务器：复制部署目录（含 `.env`、`playback/`、`embyhub/.env`、`embyhub/config/`、`embyhub/data/`）并导出数据卷，或使用 `/admin/backup` 备份恢复。

## 11. 常见问题

| 现象 | 处理 |
| --- | --- |
| `docker compose pull` 报 `denied` / `unauthorized` | 包被改回私有：先 `docker login ghcr.io -u zmivip`（PAT 需 `read:packages`），或检查网络/镜像加速 |
| 端口被占用 | 修改 `.env` 的 `HTTP_PORT`，或停掉占用 `8097` 的进程 |
| `playback-p115` / `playback-gy` 反复重启 | 检查 `playback/bin/playback` 是否存在且可执行（`ls -l playback/bin/playback`），以及 `secret.key` 是否 ≥16 字节 |
| 启动报密钥/目录错误 | 回到第 4 步补齐 `playback/state/secret.key`、`playback/shared/auth.key`、`playback/shared/cookie.key` 等文件，并确认没有把文件路径创建成目录 |
| 普通用户看不到媒体库 | 库名必须以 `115-` 或 `光鸭-` 开头，且该用户已绑定对应凭据、未被禁用 |
| 管理员登录后无法播放 | 设计如此，请用普通用户账号播放 |
| 拉取 `postgres:17-bookworm` 失败 | 配置 Docker 镜像加速（第 2 节），或先 `docker pull postgres:17-bookworm` 重试 |
| 需要查看日志 | `docker compose logs -f woniu4k`（或 `woniu4k-p115`、`woniu4k-gy`、`woniu4k-postgres`） |

## 12. 相关文档

- [README](../README.md)：功能、架构与源码部署
- [ENV_GUIDE.md](../ENV_GUIDE.md)：环境变量逐项说明
- [playback-member.md](playback-member.md)：播放改写、适配器与播放凭据
- [ops-console.md](ops-console.md)：后台管理接口（`/admin/*`）说明
