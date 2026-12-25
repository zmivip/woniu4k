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

数据卷：`woniu4k_app-data`、`woniu4k_app-backups`、`woniu4k_postgres-data`、`woniu4k_media`（默认媒体卷）。`playback/` 目录以 bind mount 方式挂载适配器二进制（仓库随附 Linux x86-64 版 `playback/bin/playback`）以及本地密钥与播放凭据。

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
- 首次登录管理端后，在「系统设置 → 对外服务门户」填写 `EMBY 公网地址`（`http://服务器IP:8097`）与 `用户社区公网地址`（`http://服务器IP:10308`），否则用户端会显示容器内地址 `http://woniu4k:8097`；如已绑定域名，填写对应的 `https://` 域名地址（见[绑定域名](#绑定域名https-反向代理)）
- 首次登录管理端后，在「系统设置 → 数据获取引擎」选择 **API 穿透**（`playback_data_mode=api`）：woniu4k 的播放记录存在 Postgres，未挂载 `PlaybackReporting.db` 时默认的「直读挂载库」读不到播放历史/排行/仪表盘数据
- 如需入库/播放事件通知，在 woniu4k 的 `.env` 设置 `WEBHOOK_URL=http://embyhub:10307/api/v1/webhook?token=<WEBHOOK_TOKEN>`（容器内网地址，绑定域名后无需改动）

`EMBY_API_KEY` 可在 woniu4k 通过 `POST /admin/keys`（管理员令牌）创建，或设置 `BOOTSTRAP_API_KEY` 后重启。

## 绑定域名（HTTPS 反向代理）

如需用域名替代 `http://服务器IP:端口`，推荐用 [Caddy](https://caddyserver.com/) 或已安装的宝塔面板（Nginx）做反向代理并自动申请 Let's Encrypt 证书（二选一，见下文 2 / 2.1）。以 `example.com` 为例，使用三个子域名分别暴露用户端、管理端和 Emby 兼容接口（各服务使用绝对路径，子域名比单域名多路径更稳妥）：

| 域名 | 反向代理到 | 用途 |
| --- | --- | --- |
| `user.example.com` | `127.0.0.1:10308` | EmbyHub 用户端（社区 / 求片 / 公告 / 统计 / 我的 → 网盘绑定） |
| `admin.example.com` | `127.0.0.1:10307` | EmbyHub 管理后台 |
| `emby.example.com` | `127.0.0.1:8097` | Emby 兼容 API 与 302 播放 |

### 1. DNS 解析

在域名服务商处添加三条 **A 记录**，记录值为服务器公网 IP：

| 主机记录 | 类型 | 记录值 |
| --- | --- | --- |
| `user` | A | `服务器公网IP` |
| `admin` | A | `服务器公网IP` |
| `emby` | A | `服务器公网IP` |

- 使用 Cloudflare 等 CDN 时，先把记录设为 **仅 DNS（灰云）**，让 Caddy 通过 80 端口完成 ACME 校验；证书签发成功后再按需开启代理。
- 等待解析生效：`dig +short user.example.com` 返回服务器公网 IP 即可继续。

### 2. 配置 Caddy 反向代理

安装 Caddy（Ubuntu / Debian）：

```bash
sudo apt update && sudo apt install -y caddy
```

编辑 `/etc/caddy/Caddyfile`（保留已有站点，按需追加）：

```caddyfile
# 用户端
http://user.example.com {
    redir https://{host}{uri} permanent
}
user.example.com {
    reverse_proxy 127.0.0.1:10308
}

# 管理后台
http://admin.example.com {
    redir https://{host}{uri} permanent
}
admin.example.com {
    reverse_proxy 127.0.0.1:10307
}

# Emby 兼容 API / 302 播放（保留 WebSocket 与流式响应）
http://emby.example.com {
    redir https://{host}{uri} permanent
}
emby.example.com {
    reverse_proxy 127.0.0.1:8097 {
        flush_interval -1
    }
}
```

校验并重载：

```bash
caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

Caddy 会自动监听 `443` 并通过 `80` 端口完成 HTTP-01 验证、自动续期证书；需在云安全组 / 防火墙放行 `80` 和 `443`（以及通过域名直接访问 10307 / 10308 / 8097 时对应端口）。

> **443 端口已被其他服务占用时**：可让 Caddy 改听 `:8443`（例如 `user.example.com:8443 { reverse_proxy 127.0.0.1:10308 }`，`http://` 块改为 `redir https://{host}:8443{uri} permanent`），80 端口仍用于 ACME 与跳转。此时浏览器、客户端及第 3 步中的所有 URL 都要带 `:8443`（如 `https://user.example.com:8443`）。更推荐将占用 443 的服务迁走，使用标准 443 端口。

### 2.1 使用宝塔面板（BT-Panel）配置反向代理

如果服务器已安装宝塔面板（自带 Nginx），可不用 Caddy，直接在宝塔里为域名建站并反向代理到本机端口。**两种方式二选一，不要同时为同一域名配置 Caddy 和宝塔反向代理，也不要同时占用 80 / 443。**

> 若服务器此前已启用 Caddy（例如 80 / 8443 由 Caddy 监听），改用宝塔前先执行 `systemctl stop caddy && systemctl disable caddy` 并确认端口已释放；若 443 被其它服务占用，可在宝塔站点域名中显式指定端口（如 `user.example.com:8443`），此时 DNS 解析不变，但访问 URL 需同步带 `:8443`。

三个子域名分别按以下步骤操作：

1. **DNS 解析**：按上文添加 A 记录，等待生效。
2. **添加站点**：宝塔面板 → 网站 → 添加站点，域名填写 `user.example.com`，PHP 版本选择「纯静态」，根目录使用默认或新建空目录。
3. **申请 SSL**：站点设置 → SSL → Let's Encrypt，勾选域名申请证书，并开启「强制 HTTPS」。
4. **添加反向代理**：站点设置 → 反向代理 → 添加反向代理，目标 URL 按用途填写：

| 域名 | 目标 URL | 说明 |
| --- | --- | --- |
| `user.example.com` | `http://127.0.0.1:10308` | 用户端 |
| `admin.example.com` | `http://127.0.0.1:10307` | 管理后台 |
| `emby.example.com` | `http://127.0.0.1:8097` | Emby 兼容 API / 302 播放 |

- 发送域名填 `$host`，缓存选择「关闭」。
- `emby.example.com` 需支持 WebSocket（Emby 客户端使用 `/embywebsocket`）：在反向代理配置或站点「配置文件」中确认包含以下设置（宝塔反向代理默认通常已开启 WebSocket 支持，可在代理设置中勾选或手动编辑）：

```nginx
location / {
    proxy_pass http://127.0.0.1:8097;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Real-IP $remote_addr;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_buffering off;
}
```

5. **放行端口**：在宝塔「安全」页面与云服务商安全组放行 `80`、`443`（或自定义端口），否则证书申请或访问会失败。
6. **更新应用公网地址**：与下一节「3. 更新应用里的公网地址」相同，把域名替换为宝塔站点绑定的域名；如使用非标准端口需在 URL 中带上端口。

宝塔注意事项：

- 宝塔面板自身的访问端口（默认 `8888` 或随机安全入口端口）只用于面板管理，不是网站端口；建议限制面板来源 IP 或关闭公网面板入口。
- 申请 Let's Encrypt 证书时，若域名开启了 Cloudflare 等 CDN 代理，请先改为「仅 DNS」或使用 DNS 验证方式。
- 同一个域名不要在 Caddy 与宝塔 Nginx 中重复配置反向代理，避免端口冲突或证书续期失败。

### 3. 更新应用里的公网地址

域名可访问后，把原来的 `http://服务器IP:端口` 替换为域名：

**woniu4k `.env`**

```bash
PUBLIC_URL=https://emby.example.com
PUBLIC_STREAM_BASE=https://emby.example.com
PORTAL_URL=https://user.example.com/
# 容器内网地址保持不变
WEBHOOK_URL=http://embyhub:10307/api/v1/webhook?token=<WEBHOOK_TOKEN>
```

修改后重新启动使环境变量生效（镜像部署用 `docker compose up -d`，源码部署用 `docker compose -f compose.source.yaml up -d`）。

**EmbyHub 对外服务门户**（管理后台「系统设置 → 对外服务门户」）

- `EMBY 公网地址`：`https://emby.example.com`
- `用户社区公网地址`：`https://user.example.com`

等价于修改 `embyhub/config/config.json` 中的：

- `emby_public_url`：JSON 数组字符串，例如 `[{"name":"极速主线路","url":"https://emby.example.com","is_main":true}]`
- `user_portal_url`：`https://user.example.com`

> 直接改 `config.json` 前必须先 `docker stop embyhub`，改完再 `docker start embyhub`；容器运行中修改会被退出时的配置保存覆盖。走管理后台页面修改则无需停容器。

**Emby 客户端与播放入口**

- 客户端服务器地址改为 `https://emby.example.com`
- 若使用 `:8443` 等非标准端口，以上所有 URL 统一补上端口
- `PUBLIC_STREAM_BASE` 决定签名播放地址的域名，改完建议实际播放一次确认 302 正常

### 4. 验证

```bash
curl -I https://user.example.com        # 用户端：200 / 302
curl -I https://admin.example.com/login # 管理后台：200
curl -I https://emby.example.com/       # 302 跳转到 PORTAL_URL
curl -s https://emby.example.com/health # 健康检查
```

最后确认用户端登录、管理后台登录、Emby 客户端连接与播放 302 跳转均正常。

### 注意事项

- **ICP 备案**：服务器位于中国大陆时，绑定 `80`/`443` 域名需先完成 ICP 备案；海外/港澳服务器一般无需备案。
- **CDN / Cloudflare 代理**：Emby 客户端使用 WebSocket（`/embywebsocket`）且播放依赖 302 直连，开启代理时需允许 WebSocket 透传并关闭 API 响应缓存，否则可能出现无法播放或连接断开。
- **HTTPS 证书**：Caddy 会自动处理续期；如证书申请失败，优先检查 DNS 是否已指向服务器、云安全组是否放行 80 端口以及域名是否开启了 CDN 代理。
- **安全建议**：不要长期用明文 HTTP 直接暴露管理后台（10307），建议通过 HTTPS 域名访问，必要时再用防火墙限制来源 IP。

## 从源码部署

```bash
git clone git@github.com:zmivip/woniu4k.git && cd woniu4k
printf 'POSTGRES_PASSWORD=%s\nADMIN_PASSWORD=%s\n' "$(openssl rand -hex 24)" "$(openssl rand -hex 24)" > .env
chmod 600 .env
docker compose -f compose.source.yaml up -d --build
```

`http://服务器IP:8097` 仅提供 Emby 兼容接口与播放 302 重定向，访问 `/` 会跳转到 EmbyHub 用户端（见上节）。管理员账号 `admin` 的初始密码为 `.env` 中的 `ADMIN_PASSWORD`（仅首次初始化时生效）。

> 播放改写与播放凭据需要 `playback/` 目录下的适配器二进制与密钥：适配器二进制 `playback/bin/playback`（Linux x86-64 预编译产物）与完整源码 `go-playback/`（18 个 Go 文件，Go 1.27）均已随仓库提供，无需额外下载；密钥与凭据（`playback/state/secret.key`、`playback/shared/*.key` 等）仍被 `.gitignore` 排除、不入库，请按 [docs/playback-member.md](docs/playback-member.md) 生成与准备后再启用。ARM64 服务器可用 `go-playback/` 源码交叉编译替换（见 [go-playback/README.md](go-playback/README.md)）。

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
- `playback/`：`bin/playback` 为随仓库提供的 Linux x86-64 播放适配器二进制；`state/`、`shared/` 存放本地密钥与播放凭据（运行数据不入库）
- `go-playback/`：播放适配器完整 Go 源码（18 个 `.go` + `go.mod`/`go.sum`，`go 1.27`，纯 Go 依赖），与 `playback/bin/playback` 同源，见 [go-playback/README.md](go-playback/README.md)
- `docs/`：部署、播放/播放凭据、后台接口、Emby 接口文档

## 开源与授权

本仓库源码使用 MIT 协议，可自由使用、修改和分发，见 [LICENSE](LICENSE)。不包含授权校验，也不会连接任何授权服务。
