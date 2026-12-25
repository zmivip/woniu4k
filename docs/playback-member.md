# 播放改写、适配器与播放凭据部署说明

本文说明如何在 `compose.source.yaml` 部署中启用播放改写（签名 `/s`、`/gy/s` 代理）以及播放适配器所需的凭据与用户授权。旧的会员中心（`/member` 页面、自助注册、绑定/解绑接口、上游会员状态查询）已移除；用户账号统一由管理员后台或 Emby 兼容接口管理，播放凭据仍以适配器要求的文件格式保存在 `playback/` 目录中。普通会员可通过 EmbyHub 用户端（`10308`）「我的 → 网盘绑定」自助完成 115 网盘 / 光鸭网盘 扫码绑定与解绑：`embyhub/Dockerfile` 在官方镜像上叠加 `overlay/app/domains/member_portal/`（`/api/member/*`），写入的就是下文同一批文件，并在绑定/解绑后调用 `/Users/{id}/Policy` 同步该会员可见片库。

## 1. 架构概览

```
Emby 客户端
   │  请求 /s/<...> 或 /gy/s/<...>（带 HMAC 签名与 u=<member>）
   ▼
woniu4k（:8097）
   │  进程内代理（proxyPlaybackAdapter）
   ├── /s/    → 127.0.0.1:19410（playback-p115 sidecar，SERVICE_MODE=p115）
   └── /gy/s/ → 127.0.0.1:19420（playback-gy   sidecar，SERVICE_MODE=gy）
                       │  每次请求通过播放凭据授权桥校验
                       ▼
              127.0.0.1:19409 /internal/member/authorize（woniu4k 内，仅回环，Bearer auth.key）
```

- 三个容器共享网络命名空间（sidecar 使用 `network_mode: "service:woniu4k"`），因此适配器与授权桥只监听 `127.0.0.1`，不额外暴露端口。
- `playback` 适配器二进制为 `go-playback` 构建产物：Linux x86-64 预编译版 `playback/bin/playback` 已随仓库提供，完整源码在仓库 `go-playback/`（18 个 Go 文件，Go 1.27），由 `compose.source.yaml` 挂载到 sidecar 的 `/usr/local/bin/playback`；ARM64 服务器可用该源码交叉编译对应架构替换（见 [go-playback/README.md](../go-playback/README.md)）。
- 播放凭据授权完全运行在 woniu4k 进程内（PostgreSQL 表 `member_profile` 仅保存禁用状态），不依赖额外的 Python 容器或 SQLite。

## 2. 目录与密钥

部署目录（与 `compose.source.yaml` 同级）需要准备：

```bash
cd /opt/woniu4k
mkdir -p playback/bin playback/state/gy/users playback/shared/member/bindings playback/shared/cookies
# 32 字节随机密钥：播放 URL 签名 + Cookie 加密（建议同值）
openssl rand -hex 16 > playback/state/secret.key
cp playback/state/secret.key playback/shared/cookie.key
# 光鸭适配器密钥（>=16 字节）与授权桥密钥（>=32 字节）
openssl rand -hex 16 > playback/state/gy/secret.key
openssl rand -hex 32 > playback/shared/auth.key
# 光鸭白名单（可先为空对象，后续按分享条目补充）
[ -f playback/state/gy/episodes.json ] || echo '{}' > playback/state/gy/episodes.json
chmod 600 playback/state/secret.key playback/shared/cookie.key \
           playback/state/gy/secret.key playback/shared/auth.key
chmod 700 playback/shared/cookies playback/shared/member playback/shared/member/bindings playback/state/gy/users
# 适配器二进制（Linux amd64）已随仓库提供，确认可执行即可
chmod +x playback/bin/playback
```

目录与文件的字节契约（与 go-playback 兼容）：

| 路径（容器内） | 宿主机路径 | 内容 |
| --- | --- | --- |
| `/app/playback/state/secret.key` | `./playback/state/secret.key` | 播放 URL HMAC 密钥（≥16 字节） |
| `/app/playback/shared/cookie.key` | `./playback/shared/cookie.key` | 115 Cookie 加密密钥（≥16 字节，建议与 secret.key 相同） |
| `/app/playback/shared/auth.key` | `./playback/shared/auth.key` | 授权桥 Bearer 密钥（≥32 字节，hex 编码后作 Bearer） |
| `/app/playback/shared/member/bindings/<member>.json` | 同左 | 绑定记录（`member` 与 `providers`） |
| `/app/playback/shared/cookies/<member>.ck.enc` | 同左 | 115 Cookie 密文（XOR-SHA256 流，mode 0600） |
| `/app/playback/gy/users/<member>.json` | `./playback/state/gy/users/<member>.json` | 光鸭凭据（generation / state / tokens） |
| `/app/playback/gy/episodes.json` | `./playback/state/gy/episodes.json` | 光鸭分享白名单 |

绑定记录示例（`bindings/<member>.json`）：

```json
{
  "member": "111111",
  "providers": {
    "115": { "bound_at": 1795841008 },
    "guangya": { "bound_at": 1795841008 }
  }
}
```

`providers` 中存在对应键且凭据文件存在，才会通过授权桥与库可见性判定。

## 3. 启用配置（`.env`）

在 `.env` 追加：

```bash
# 启用播放改写（留空或 0 则关闭；关闭时适配器仍可运行但不改写 STRM 链接）
PLAYBACK_REWRITE=1
# 签名播放地址的公网入口（Emby 客户端能访问到的 woniu4k 地址）
PUBLIC_STREAM_BASE=http://154.23.160.58:8097
```

然后：

```bash
docker compose -f compose.source.yaml up -d --build
```

`woniu4k` 服务会构建新镜像；`playback-p115` 与 `playback-gy` 复用同一镜像标签（`pull_policy: never`）并覆盖入口为 `/usr/local/bin/playback`。

### 环境变量一览

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `PLAYBACK_REWRITE` | 关 | `1/true/on` 启用播放改写与授权桥 |
| `PUBLIC_STREAM_BASE` | 无 | 签名 URL 的公开基址（`scheme://host[:port]`，不带路径） |
| `STREAM_KEY_FILE` | 无 | 播放签名密钥文件（≥16 字节） |
| `GY_DIR` | 无 | 光鸭目录：`secret.key`、`episodes.json`、`users/` |
| `P115_LOCAL_URL` | 无 | p115 适配器地址（`http://127.0.0.1:19410`） |
| `GY_LOCAL_URL` | 无 | 光鸭适配器地址（`http://127.0.0.1:19420`） |
| `MEMBER_AUTH_LISTEN` | 空（不启用） | 授权桥监听地址，必须为回环地址（`127.0.0.1:19409`） |
| `MEMBER_AUTH_KEY_FILE` | 无 | 授权桥共享密钥（≥32 字节） |
| `MEMBER_PORTAL_DATA` | `MEDIA_INFO_ROOT/member` | 绑定记录目录 |
| `MEMBER_COOKIE_DIR` | `<dataDir>/cookies` | 115 Cookie 密文目录 |
| `MEMBER_GY_DIR` | `<dataDir>/gy` | 光鸭目录（应与 `GY_DIR` 一致） |
| `MEMBER_COOKIE_KEY_FILE` | 回退 `STREAM_KEY_FILE` | 115 Cookie 加密密钥文件 |

> 只有 `PLAYBACK_REWRITE` 启用时才会创建 `playback` 前端；相关目录/密钥缺失会启动失败。至少需要 `PUBLIC_STREAM_BASE`、`STREAM_KEY_FILE`（真实存在且 ≥16 字节）。
> `MEMBER_*` 变量名沿用适配器约定，用于定位凭据文件与授权桥，不再对应独立会员中心。

## 4. 反向代理（可选）

`PUBLIC_STREAM_BASE` 使用 IP:8097 时无需反代。若使用域名，需要把整个站点（至少 `/s`、`/gy/s` 以及 Emby 接口）指向 `127.0.0.1:8097`。Caddy 示例（独立端口，不影响现有 `tv.tvemby.cc.cd:8443` → fbz）：

```
emby.example.com:8443 {
    reverse_proxy 127.0.0.1:8097 {
        flush_interval -1
    }
}
```

并设置 `PUBLIC_STREAM_BASE=https://emby.example.com:8443`。

## 5. 用户与播放凭据

### 账号管理

- 账号由管理员通过 Emby 兼容接口或管理接口创建/修改：`POST /admin/users`、`PUT /admin/users`、`POST /Users/New`、`PUT /Users/{id}/Policy`、`POST /admin/user-identity` 等（内置后台页面已移除，门户与管理后台由 EmbyHub 提供）。
- 已移除旧会员中心相关路由：`/member`、`/portal`、`/member/*`、`/admin/members/unbind`、`/admin/members/settings` 均返回 404；`/admin/users` 不再返回 `Member` 字段，`/admin/site` 不再包含注册开关。
- 禁用账号：调用 `PUT /admin/users` 或 `PUT /Users/{id}/Policy` 设置 `Disabled`/`IsDisabled=true`（内部写入 `member_profile.disabled`）。禁用后立即撤销该用户的 token 与播放记录，登录、鉴权、播放授权与库可见性全部被拒绝；取消禁用后恢复。
- 管理员、首位管理员与 API key 不受播放与库可见性限制。

### 凭据文件

- 115：`cookies/<member>.ck.enc` 为 `base64(nonce8 || XOR(sha256(cookieKey || nonce || counter_BE8)))` 加密的 Cookie 字符串（需含 `UID`/`CID`/`SEID`）；`cookieKey` 读取 `MEMBER_COOKIE_KEY_FILE`（回退 `STREAM_KEY_FILE`）。
- 光鸭：`gy/users/<member>.json` 为 `go-playback` 凭据 JSON（`generation` / `state` / `tokens`）。
- 授权桥：`GET /internal/member/authorize?member=<name>&provider=<115|guangya>`（仅回环监听，`Authorization: Bearer <hex(auth.key)>`）。仅当账号存在且非管理员、未被禁用、允许播放、绑定记录中 `member` 匹配且包含对应 provider、对应凭据为普通文件时返回 `{"allowed":true}`。
- 用户名修改后，`bindings/<旧名>.json`、`cookies/<旧名>.ck.enc`、`gy/users/<旧名>.json` 会自动迁移到新用户名；删除用户会清理这些文件。

### 媒体库可见规则（按绑定前缀）

普通用户的媒体库可见范围按绑定情况收窄：

| 账号类型 | 可见媒体库 |
| --- | --- |
| 管理员、首位管理员、API key | 全部（`Policy.EnableAllFolders=true`） |
| 未绑定任何凭据的普通用户 | 无 |
| 已绑定 115 | 库名以 `115-` 开头的媒体库 |
| 已绑定光鸭 | 库名以 `光鸭-` 开头的媒体库 |
| 两者都绑定 | 上述两类库的并集 |
| 被禁用 | 无（同时登录/令牌校验返回 401/403） |

- 过滤覆盖：库列表（`/Library/VirtualFolders`、`/Library/MediaFolders`、`/Users/{id}/Views`、根节点 `ChildCount` 与 `Configuration.OrderedViews`）、`/Items`（含 `ParentId`、递归、搜索、`/Items/Counts`）、详情、`/Items/{id}/Similar`、`/Items/{id}/PlaybackInfo`、`/Videos/{id}/Stream`、图片（`/Items/{id}/Images/*`）、演员（`/Persons`）、类型（`/Genres`、`/Items/Filters*`）、推荐种子、多版本 `MediaSources`、`/Sessions/Playing*` 上报。
- 不可见库还原本为 404（媒体/图片/播放源），播放进度上报为 403。
- `GET /Users/Me`（及用户 DTO）的 `Policy.EnableAllFolders=false`、`Policy.EnabledFolders` 为允许的库 ID 列表。
- 库名前缀必须完整匹配（如 `115-`、`光鸭-`）；`1150-` 之类不会命中。媒体库改名后即时生效。
- 兼容 Emby 的 `POST /Users/{id}/Policy` 写入的 `user_folder_policy` 只能在上述规则基础上进一步收窄，不能放宽。

### 后台与运维接口

- 用户禁用状态与播放权限通过 `/admin/users`、`PUT /Users/{id}/Policy` 读写；内置后台页面已移除，门户与管理后台由 EmbyHub 提供。
- 播放改写 / 播放适配器状态由 `GET /admin/status` 的 `PlaybackRewrite` 返回：`Enabled`、`PublicStreamBase`、适配器 `Configured/Healthy` 等；`/health` 在启用时附带 `playback` 状态。
- 系统监控、播放中心、任务与日志、站点设置接口为 `/admin/system`、`/admin/playback`、`/admin/tasks`、`GET/PUT /admin/site`，详见 [ops-console.md](ops-console.md)。

### EmbyHub 兼容接口

- `POST /user_usage_stats/submit_custom_query`：接收 EmbyHub 的 `{"CustomQueryString": "..."}`（SQLite 风格只读 SQL，仅允许查询 `PlaybackActivity`），服务端翻译为 PostgreSQL 查询后返回 `{"columns":[...],"results":[[...]]}`，列名保留 EmbyHub 期望的 CamelCase 别名。支持 `SELECT *`、`rowid`、`COUNT/SUM/COALESCE`、`GROUP BY`（自动补齐 SQLite 宽松分组列）、`LIKE`、`IN`、`date('now',...)`、`date(col)`、`strftime` 等形态；拒绝写语句、多语句、注释、`?` 占位符与非 `PlaybackActivity` 表。
- 播放历史持久化在 PostgreSQL 表 `playbackactivity`（`logPlayback` 写入，播放进度/结束时更新 `playduration`）。
- `GET /System/ActivityLog/Entries`：返回 `{"Items":[{Id,Name,Overview,ShortOverview,Type,ItemId,Date,UserId,Severity}],"TotalRecordCount":n}`，支持 `StartIndex`、`Limit`（≤1000）、`MinDate`、`HasUserId`，数据来自内存活动日志（重启清空）。

## 6. 验证清单

```bash
# 1. 三个容器均在运行
docker compose -f compose.source.yaml ps
docker logs --tail 20 woniu4k-p115
docker logs --tail 20 woniu4k-gy

# 2. woniu4k 健康与播放状态
curl -s http://127.0.0.1:8097/health
# 期望 playback.P115.Healthy=true、playback.Guangya.Healthy=true（已配置时）

# 3. 适配器探活
docker compose -f compose.source.yaml exec woniu4k sh -c \
  'wget -qO- http://127.0.0.1:19410/healthz; wget -qO- http://127.0.0.1:19420/healthz'

# 4. 旧会员中心已下线（期望 404）
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8097/member

# 5. 库可见性（需先登录获取 token）
#    GET /Users/Me 中 Policy.EnableAllFolders=false、EnabledFolders 仅含绑定前缀对应的库 ID
```

## 7. 安全与运维提示

- `playback/` 目录含密钥与明文/密文凭据写入路径，务必 0700/0600 并排除在版本库之外（`.gitignore` 已忽略 `playback/` 与 `*.key`）。
- 授权桥仅允许回环地址，缺失/密钥不足 32 字节时 woniu4k 会拒绝启用。
- 115 Cookie 采用 `base64(nonce8 || XOR(sha256(cookieKey || nonce || counter_BE8)))` 加密存储。
- 播放地址签名带 `u`（用户名）与有效期，适配器每次请求实时校验账号状态（禁用即时生效，不依赖缓存）。
- 媒体库可见性按 `115-`/`光鸭-` 库名前缀限制，属于展示面收敛；适配器与 `/s`、`/gy/s` 播放授权仍独立校验绑定与禁用状态。
- 公网使用 IP:8097 为明文 HTTP；建议改为 HTTPS 域名反代后再设 `PUBLIC_STREAM_BASE=https://...`。
