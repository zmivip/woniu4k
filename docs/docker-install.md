# Docker 安装与部署指南

本文说明如何在全新的 Linux 服务器上用 Docker 部署 woniu4k：安装 Docker、拉取 `ghcr.io/zmivip/woniu4k` 镜像、初始化 `playback/`、配置 `.env`、启动容器，并部署 EmbyHub 门户与管理后台。

> - **镜像部署（本文，推荐）**：使用 `compose.yaml` 拉取 GHCR 预构建镜像，服务器无需 Go 环境。
> - **源码部署**：使用 `compose.source.yaml` 本地构建镜像，见 [source-deploy.md](source-deploy.md)。
>
> 两者项目名、容器名、数据卷完全相同，可共用数据目录；`compose.yaml` 通过 `IMAGE_TAG` 指定镜像版本（默认 `latest`）。

## 1. 环境要求

- Linux 服务器，架构 `amd64`（x86_64）或 `arm64`（aarch64）
- Docker Engine 24+ 与 Docker Compose v2（`docker compose` 插件）
- 内存 ≥ 1 GB（建议 2 GB；woniu4k 本体常驻约 100 MB，PostgreSQL 另计）
- 磁盘：镜像约 1 GB，另留媒体与备份空间
- 放行端口：`8097/tcp`（woniu4k，可用 `HTTP_PORT` 修改）、`10307/tcp`（EmbyHub 管理端）、`10308/tcp`（EmbyHub 用户端）
- 能访问 `ghcr.io`（拉取镜像）与 Docker Hub / 镜像源（拉取 `postgres:17-bookworm`）

## 2. 安装 Docker

### 方式 A：官方脚本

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

> 拉取 Docker Hub 镜像较慢时可配置镜像加速（可选）：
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
> 镜像源可用性以实际为准，可替换为其他可用地址。

## 3. 获取部署文件

```bash
sudo mkdir -p /opt/woniu4k && sudo chown "$USER":"$USER" /opt/woniu4k
git clone git@github.com:zmivip/woniu4k.git /opt/woniu4k
cd /opt/woniu4k
```

> 如果只做镜像部署，部署目录最少需要 `compose.yaml`、`.env.example` 与整个 `playback/` 目录（其中 `playback/bin/playback` 为适配器二进制，需从 GitHub Releases 下载，其余密钥按第 4 节生成）；`embyhub/` 目录用于部署 EmbyHub。

## 4. 准备 `playback/` 目录（必做）

`compose.yaml` 固定挂载了 `./playback/` 下的密钥与适配器文件。若这些文件不存在，Docker 会把不存在的挂载点自动创建成**目录**，导致主服务或适配器容器启动失败。启动前先初始化：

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

适配器二进制 `playback/bin/playback` 不再随仓库入库，需从 GitHub Releases 下载对应架构的文件（将 `v0.1.1` 替换为最新版本号）：

```bash
curl -fL -o playback/bin/playback \
  https://github.com/zmivip/woniu4k/releases/download/v0.1.1/playback-linux-amd64
chmod +x playback/bin/playback
```

- **完整部署**（含 115 / 光鸭播放改写）：amd64 服务器下载 `playback-linux-amd64`，ARM64 服务器下载 `playback-linux-arm64`；也可用仓库内 `go-playback/` 源码交叉编译（需 Go 1.27，见 [go-playback/README.md](../go-playback/README.md)）。同一 Release 附带 `SHA256SUMS` 可校验下载文件。
- **仅主服务**（不做播放改写）：可只启动 `woniu4k` 与 `postgres`（见第 7 节），`.env` 中 `PLAYBACK_REWRITE` 留空，仍建议先完成本节目录初始化以免挂载点被建成目录。

> 密钥与凭据文件（`playback/state/`、`playback/shared/` 等）切勿提交到 Git，整个 `playback/` 已在 `.gitignore` 中排除；仓库只收录 `go-playback/` 源码（不含任何密钥），适配器二进制通过 GitHub Releases 发布。目录与文件字节契约详见 [playback-member.md](playback-member.md)。

## 5. 配置 `.env`

```bash
cp .env.example .env
chmod 600 .env
openssl rand -hex 24   # 生成 POSTGRES_PASSWORD
openssl rand -hex 24   # 生成 ADMIN_PASSWORD
```

编辑 `.env`，最少需要填写：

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

常用变量说明：

| 变量 | 说明 |
| --- | --- |
| `POSTGRES_PASSWORD` | 数据库密码，必填，建议只用字母数字 |
| `ADMIN_PASSWORD` | `admin` 账号初始密码（12–72 字节），**仅在空数据库首次启动时生效** |
| `HTTP_PORT` | 对外端口，默认 `8097` |
| `MEDIA_PATH` | 媒体目录，默认 `media` 数据卷；可设为宿主机路径（如 `MEDIA_PATH=/data/media`，挂载到容器 `/media`） |
| `PLAYBACK_REWRITE` | `1` 启用 STRM 链接改写；留空关闭 |
| `PUBLIC_STREAM_BASE` | 客户端可访问的 woniu4k 地址（`http://IP:8097` 或 `https://域名`），签名播放地址基于它生成 |
| `PORTAL_URL` | `/` 跳转的 EmbyHub 用户端地址，如 `http://服务器IP:10308/`；留空按请求主机名 + `:10308` 推导 |
| `WEBHOOK_URL` | 可选：出站 Webhook 地址，同网络下可填 `http://embyhub:10307/api/v1/webhook?token=xxx`；留空关闭 |
| `WEBHOOK_TOKEN` | 可选：同时以 `X-Webhook-Token` 请求头发送 |
| `IMAGE_TAG` | 固定镜像版本，如 `2026.12.24-180320`；默认 `latest` |

完整变量说明见 [ENV_GUIDE.md](../ENV_GUIDE.md)。

## 6. 拉取镜像

`ghcr.io/zmivip/woniu4k` 已设为**公开包**，可直接拉取，无需登录：

```bash
docker compose pull
```

指定版本：

```bash
IMAGE_TAG=2026.12.24-180320 docker compose pull
```

若后续在 GitHub 包设置里改回 Private，需要先用有 `read:packages` 权限的 PAT 登录后拉取：

```bash
echo '你的PAT' | docker login ghcr.io -u zmivip --password-stdin
docker compose pull
docker logout ghcr.io   # 可选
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

访问 `http://服务器IP:8097/` 会 302 跳转到 EmbyHub 用户端（默认 `http://服务器IP:10308/`，可用 `PORTAL_URL` 指定）。woniu4k 自身不提供 Web 页面，只提供 Emby 兼容 API、管理 API 与播放 302 跳转；`/files/`、`/webplayer/`、`/member` 等旧路径返回 404。

### 部署 EmbyHub（用户端与管理后台）

```bash
cd /opt/woniu4k/embyhub
cp .env.example .env && chmod 600 .env
```

填写 `.env`：

- `EMBY_HOST=http://woniu4k:8097`（默认）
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

## 8. 首次使用配置清单

1. **填写 EmbyHub 对外服务门户**：登录管理端 `10307` →「系统设置 → 对外服务门户」，填写 `EMBY 公网地址`（`http://服务器IP:8097` 或域名）与 `用户社区公网地址`（`http://服务器IP:10308` 或域名）。未填写时用户端「访问节点」会显示容器内地址 `http://woniu4k:8097`。
2. **选择数据获取引擎**：管理端「系统设置 → 数据获取引擎」选择 **API 穿透**（`playback_data_mode=api`）。woniu4k 的播放记录存在 PostgreSQL，未挂载 `PlaybackReporting.db` 时，默认的「直读挂载库」读不到播放历史 / 排行 / 仪表盘数据。
3. **创建媒体库并扫描**：通过管理员令牌调用 `POST /admin/libraries` 等管理接口添加目录（容器内 `/media/...`，接口见 [ops-console.md](ops-console.md)）并扫描入库。普通用户可见库规则要求库名以 `115-` 或 `光鸭-` 开头，例如 `115-电影`；管理员不受限。
4. **创建普通用户并绑定网盘**：普通用户可在 EmbyHub 用户端「我的 → 网盘绑定」自助扫码绑定 / 解绑 115 网盘与光鸭网盘；绑定结果写入 `playback/shared` 与 `playback/state/gy`，与播放 sidecar 共用，并自动同步可见媒体库。**管理员账号不能播放**，请用普通用户账号登录 Emby 客户端播放。
5. **事件通知（可选）**：在 `/opt/woniu4k/.env` 设置 `WEBHOOK_URL=http://embyhub:10307/api/v1/webhook?token=<WEBHOOK_TOKEN>`，然后 `docker compose up -d` 使配置生效。
6. **使用域名（可选）**：推荐通过 HTTPS 域名访问，并把 `PUBLIC_STREAM_BASE` 设为 `https://emby.example.com`，见 [domain.md](domain.md)。

## 9. 升级与回滚

```bash
cd /opt/woniu4k
docker compose pull
docker compose up -d
```

- 默认跟踪 `latest`；生产环境建议在 `.env` 中固定 `IMAGE_TAG=<版本标签>`（GHCR 每次构建会生成 `YYYY.MM.DD-HHmmss` 与 `sha-<短提交>` 标签）。
- 升级前可调用 `POST /admin/backup` 备份，或备份 `woniu4k_postgres-data` 卷与 `playback/` 目录。
- 回滚：把 `IMAGE_TAG` 改回旧标签，再执行 `docker compose up -d`。

## 10. 备份、迁移与卸载

- 数据卷：`woniu4k_app-data`（应用数据）、`woniu4k_app-backups`（备份）、`woniu4k_postgres-data`（数据库）、`woniu4k_media`（默认媒体卷）；以及部署目录下的 `playback/`（密钥与播放凭据）。
- 停止服务（保留数据）：`docker compose down`。**不要**加 `-v`，否则会删除数据卷。
- 迁移服务器：复制部署目录（含 `.env`、`playback/`、`embyhub/.env`、`embyhub/config/`、`embyhub/data/`）并导出数据卷；若需保留现有会员的网盘绑定，必须完整复制 `playback/state/` 与 `playback/shared/` 下的密钥和凭据文件（仅换服务器且重新绑定则无需复制）。

### 10.1 数据库备份

运行镜像自带 PostgreSQL 17 客户端（`pg_dump` / `pg_restore` / `psql`），备份文件写入 `BACKUP_DIR`（默认 `/app/backups`，即 `woniu4k_app-backups` 卷，容器内见 `/admin/tasks` 的 `BackupDir` 与最近 14 个文件）：

- 触发一次备份：调用 `POST /admin/backup`（管理员 Token），或手动执行：

```bash
docker exec woniu4k sh -c 'pg_dump --format=custom --no-owner --no-acl "$DATABASE_URL" > /app/backups/manual-$(date -u +%Y%m%dT%H%M%SZ).dump'
```

- 备份为 custom 格式单文件（`.partial` 写完后原子改名），并同时保留 `playback/` 下的密钥与凭据另行复制。

### 10.2 恢复演练（不影响线上）

用临时 PostgreSQL 容器验证备份可完整还原，全程不触碰线上数据库：

```bash
# 1) 取最新备份并拷给临时库
DUMP=$(docker exec woniu4k sh -c 'ls -t /app/backups/emby-*.dump | head -1')
docker run -d --name woniu4k-restore-drill \
  -e POSTGRES_USER=emby -e POSTGRES_PASSWORD=drillpass -e POSTGRES_DB=emby \
  postgres:17-bookworm
# 等临时库就绪（pg_isready 首次可能返回 rejecting connections，重试即可）
docker exec woniu4k-restore-drill pg_isready -U emby
docker cp "woniu4k:$DUMP" /var/tmp/drill-restore.dump
docker cp /var/tmp/drill-restore.dump woniu4k-restore-drill:/tmp/drill.dump
docker exec woniu4k-restore-drill pg_restore --no-owner --no-acl -U emby -d emby /tmp/drill.dump

# 2) 核对：对象计数 + 逐表行内容哈希，源库与还原库应完全一致
cat > /var/tmp/drill_verify.sql <<'SQL'
DO $$
DECLARE
  r record;
  n bigint;
  h text;
BEGIN
  SELECT count(*) INTO n FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE';
  RAISE NOTICE 'TABLES %', n;
  SELECT count(*) INTO n FROM pg_indexes WHERE schemaname='public';
  RAISE NOTICE 'INDEXES %', n;
  SELECT count(*) INTO n FROM pg_constraint c JOIN pg_namespace ns ON ns.oid=c.connamespace WHERE ns.nspname='public';
  RAISE NOTICE 'CONSTRAINTS %', n;
  FOR r IN SELECT tablename FROM pg_tables WHERE schemaname='public' ORDER BY tablename LOOP
    EXECUTE format('SELECT md5(coalesce(string_agg(x::text, ''|'' ORDER BY x::text), '''')) FROM %I x', r.tablename) INTO h;
    RAISE NOTICE 'TABLE % %', r.tablename, h;
  END LOOP;
END $$;
SQL
for db in woniu4k-postgres woniu4k-restore-drill; do
  docker exec -i "$db" psql -q -U emby -d emby -f - < /var/tmp/drill_verify.sql 2>&1 \
    | sed -e 's/^psql:<stdin>:[0-9]*: NOTICE:  //' \
    | grep -E '^(TABLES|INDEXES|CONSTRAINTS|TABLE) ' | sort > "/var/tmp/${db}.verify"
done
diff -u /var/tmp/woniu4k-postgres.verify /var/tmp/woniu4k-restore-drill.verify && echo DRILL_MATCH_OK

# 3) 清理临时资源
docker rm -f woniu4k-restore-drill
rm -f /var/tmp/drill-restore.dump /var/tmp/drill_verify.sql \
  /var/tmp/woniu4k-postgres.verify /var/tmp/woniu4k-restore-drill.verify
```

`diff` 无输出并打印 `DRILL_MATCH_OK` 表示表 / 索引 / 约束数量与全部表的行内容哈希一致；同时可用 `docker exec woniu4k-restore-drill psql -U emby -d emby -c 'SELECT count(*) FROM users'` 快速核对账号数。

### 10.3 从备份正式恢复

1. 停掉主服务（保留 Postgres 容器）：`docker compose stop woniu4k woniu4k-gy woniu4k-p115 embyhub`。
2. 先对现有库做一份保护性备份，再使用 `pg_restore --clean --if-exists --no-owner --no-acl` 覆盖还原：
   ```bash
   docker cp /path/to/emby-<时间戳>.dump woniu4k-postgres:/tmp/restore.dump
   docker exec woniu4k-postgres pg_restore --clean --if-exists --no-owner --no-acl -U emby -d emby /tmp/restore.dump
   docker exec woniu4k-postgres rm -f /tmp/restore.dump
   ```
3. 启动服务并验证：`docker compose up -d` → `curl -fsS http://127.0.0.1:8097/health` → 用普通用户登录确认媒体库与播放记录正常。
4. 备份只含数据库；`playback/` 的密钥与会员网盘凭据須从部署目录备份或同步恢复。

## 11. 常见问题

| 现象 | 处理 |
| --- | --- |
| `docker compose pull` 报 `denied` / `unauthorized` | 镜像包被改回私有：先 `docker login ghcr.io -u zmivip`（PAT 需 `read:packages`），或检查网络 / 镜像加速 |
| 端口被占用 | 修改 `.env` 的 `HTTP_PORT`，或停掉占用 `8097` 的进程 |
| `woniu4k-p115` / `woniu4k-gy` 反复重启 | 检查 `playback/bin/playback` 是否存在且可执行（`ls -l playback/bin/playback`），以及 `secret.key` 是否 ≥16 字节 |
| 启动报密钥 / 目录错误 | 回到第 4 节补齐 `playback/state/secret.key`、`playback/shared/auth.key`、`playback/shared/cookie.key` 等文件，并确认没有把文件路径创建成目录 |
| 普通用户看不到媒体库 | 库名必须以 `115-` 或 `光鸭-` 开头，且该用户已绑定对应凭据、未被禁用 |
| 管理员登录后无法播放 | 默认禁止；如需允许，设置 `ALLOW_ADMIN_PLAY=1` 或在管理端开启「允许管理员播放」并在 EmbyHub 绑定网盘凭据 |
| 用户端显示 `http://woniu4k:8097` | 在管理端「系统设置 → 对外服务门户」填写公网地址 |
| 播放历史 / 统计为空 | 在管理端「系统设置 → 数据获取引擎」选择 **API 穿透** |
| 拉取 `postgres:17-bookworm` 失败 | 配置 Docker 镜像加速（第 2 节），或先 `docker pull postgres:17-bookworm` 重试 |
| 容器显示 `unhealthy` 且 `docker exec` 报错 | 检查宿主机 `/tmp` 是否已满（tmpfs 较小会写失败），清理后健康检查会自动恢复 |
| 查看日志 | `docker compose logs -f woniu4k`（或 `woniu4k-p115`、`woniu4k-gy`、`woniu4k-postgres`）；EmbyHub 在 `embyhub/` 下执行 `docker compose logs -f` |

## 12. 相关文档

- [README](../README.md)：项目简介、特性与文档导航
- [domain.md](domain.md)：绑定域名（Caddy / 宝塔）
- [source-deploy.md](source-deploy.md)：从源码部署
- [playback-member.md](playback-member.md)：播放改写、适配器与播放凭据
- [ops-console.md](ops-console.md)：后台管理接口说明
- [ENV_GUIDE.md](../ENV_GUIDE.md)：环境变量逐项说明
