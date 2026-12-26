# 播放改写、适配器与播放凭据

本文说明 woniu4k 的播放链路：如何把 `.strm` 中的 115 / 光鸭链接改写为带签名的播放地址、由本地适配器换取 302 直链，以及播放凭据、授权与媒体库可见规则。

旧的会员中心（`/member`、`/portal`、`/member/*`、自助注册与绑定接口）已移除；用户账号由管理员通过管理接口或 Emby 兼容接口管理，普通会员可在 EmbyHub 用户端（`10308`）「我的 → 网盘绑定」自助扫码绑定 / 解绑 115 与光鸭，写入的正是本文所述的同一批凭据文件。

## 1. 架构与数据流

```
Emby 客户端
   │  请求 /s/... 或 /gy/s/...（带 HMAC 签名与 u=<member>）
   ▼
woniu4k（:8097）
   │  进程内代理（proxyPlaybackAdapter）
   ├── /s/    → 127.0.0.1:19410（woniu4k-p115，SERVICE_MODE=p115）
   └── /gy/s/ → 127.0.0.1:19420（woniu4k-gy，SERVICE_MODE=gy）
                       │  每次请求通过播放凭据授权桥校验
                       ▼
              127.0.0.1:19409 /internal/member/authorize（woniu4k 进程内，仅回环，Bearer auth.key）
```

- 三个容器共享网络命名空间（sidecar 使用 `network_mode: "service:woniu4k"`），适配器与授权桥只监听 `127.0.0.1`，不额外暴露端口。
- **115 改写**：`front` 把 Emby 响应中 `http://172.17.0.1:9100/s?...&u=__ME__...` 的地址改写为 `PUBLIC_STREAM_BASE/s?...&u=<会员名>&mode=302&sig=HMAC(...)`；`woniu4k-p115` 验签、调授权桥、解密 115 Cookie，向 `proapi.115.com` 换取 302 直链。
- **光鸭改写**：把 `http://172.17.0.1:19120/s?...`（兼容历史主机 `101.42.104.195:19120/s...` 与 `/s/episode<id>.mkv` 形态）按 `episodes.json` 反查分享信息，改写为 `PUBLIC_STREAM_BASE/gy/s?...&sig=...&play=...&exp=...`（有效期 6 小时）；`woniu4k-gy` 验签、查白名单、调授权桥、用光鸭 token 换取 302 直链。可改写的光鸭载体主机由 `GY_STRM_HOSTS` 控制（默认 `172.17.0.1,101.42.104.195/*`），不在列表内的主机不会生成签名地址。
- **115 签名有效期**：主服务生成的 115 签名地址附带 `exp`（6 小时），`woniu4k-p115` 验签后校验过期（允许 60 秒时钟误差）；未带 `exp` 的旧签名仍被接受以兼容滚动升级。若适配器未升级而主服务已带 `exp`，旧适配器会把 `exp` 计入签名消息导致验签失败，因此升级时请先替换适配器二进制再重建主服务。
- **不回退原始地址**：托管源（`u=__ME__` 的 115 分享或光鸭载体）在改写关闭、载体不在白名单、无会员身份（如 API Key）或适配器不可用时统一返回 502「播放源暂不可用」，不再 302 到原始载体地址。
- **适配器二进制**：`playback/bin/playback` 是 `go-playback/` 的构建产物，从 GitHub Releases 下载对应架构（`playback-linux-amd64` / `playback-linux-arm64`）或由源码编译，见 [go-playback/README.md](../go-playback/README.md)。
- **授权桥**：完全运行在 woniu4k 进程内（PostgreSQL 表 `member_profile` 保存禁用状态），不依赖额外的 Python 容器或 SQLite。

## 2. 目录与密钥

部署目录（与 `compose.yaml` / `compose.source.yaml` 同级）需要准备：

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
# 适配器二进制从 GitHub Releases 下载后确认可执行（或由 go-playback/ 自行编译）
chmod +x playback/bin/playback
```

文件契约：

| 容器内路径 | 宿主机路径 | 内容 |
| --- | --- | --- |
| `/app/playback/state/secret.key` | `./playback/state/secret.key` | 播放 URL HMAC 密钥（≥16 字节） |
| `/app/playback/shared/cookie.key` | `./playback/shared/cookie.key` | 115 Cookie 加密密钥（≥16 字节，建议与 `secret.key` 相同） |
| `/app/playback/shared/auth.key` | `./playback/shared/auth.key` | 授权桥 Bearer 密钥（≥32 字节，hex 编码后作为 Bearer） |
| `/app/playback/shared/member/bindings/<member>.json` | 同左 | 绑定记录（`member` 与 `providers`） |
| `/app/playback/shared/cookies/<member>.ck.enc` | 同左 | 115 Cookie 密文（mode 0600） |
| `/app/playback/gy/users/<member>.json` | `./playback/state/gy/users/<member>.json` | 光鸭凭据（`generation` / `state` / `tokens`） |
| `/app/playback/gy/episodes.json` | `./playback/state/gy/episodes.json` | 光鸭分享白名单（JSON 对象） |
| `/app/playback/gy/secret.key` | `./playback/state/gy/secret.key` | 光鸭签名密钥（≥16 字节） |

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

`providers` 中存在对应键且凭据文件为普通文件时，才会通过授权桥与媒体库可见性判定。

> `playback/` 目录整体不入库（`.gitignore` 已忽略 `playback/*`），包含适配器二进制、密钥与凭据文件，请自行备份；适配器二进制从 GitHub Releases 下载或由源码编译，密钥与凭据请勿提交到 Git。迁移服务器若要保留现有绑定，必须完整复制 `playback/state/` 与 `playback/shared/`（连同数据库与 EmbyHub 配置）。

## 3. 启用配置（`.env`）

```bash
# 启用播放改写（留空或 0 关闭；关闭时适配器仍可运行但不改写 STRM 链接）
PLAYBACK_REWRITE=1
# 签名播放地址的公网入口（Emby 客户端能访问到的 woniu4k 地址，不带路径）
PUBLIC_STREAM_BASE=http://服务器IP:8097
```

修改后重启：

```bash
docker compose up -d                     # 镜像部署
docker compose -f compose.source.yaml up -d   # 源码部署
```

### 环境变量一览

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `PLAYBACK_REWRITE` | 关 | `1/true/on` 启用播放改写与授权桥 |
| `PUBLIC_STREAM_BASE` | 无 | 签名 URL 的公网基址（`scheme://host[:port]`，不带路径） |
| `STREAM_KEY_FILE` | 无 | 播放签名密钥文件（≥16 字节），compose 固定为 `/app/playback/state/secret.key` |
| `GY_DIR` | 无 | 光鸭数据目录（`secret.key`、`episodes.json`、`users/`），compose 固定为 `/app/playback/gy` |
| `GY_STRM_HOSTS` | `172.17.0.1,101.42.104.195/*` | 光鸭 STRM 载体主机白名单（逗号分隔，端口固定 `19120`）；`host` 仅允许 `/s`，`host/*` 额外允许 `/s/<路径>`；格式错误会导致启动失败。主服务与 `woniu4k-gy` sidecar 共用 |
| `P115_CARRIER_HOSTS` | `172.17.0.1:9100,127.0.0.1:9100` | 仅 `woniu4k-p115` sidecar（`go-playback`）读取：除 `EMBY_UPSTREAM` 同源外额外允许的 115 STRM 来源（`host:port` 逗号分隔）；非法条目会被忽略 |
| `P115_STRM_HOSTS` | `172.17.0.1:9100` | 主服务改写 115 STRM（`u=__ME__`）时的载体主机白名单（`host:port` 逗号分隔）；不在列表内的载体视为不可签名（返回 502，不回退原始地址）；格式错误会导致启动失败 |
| `P115_LOCAL_URL` | 无 | 115 适配器地址（`http://127.0.0.1:19410`） |
| `GY_LOCAL_URL` | 无 | 光鸭适配器地址（`http://127.0.0.1:19420`） |
| `MEMBER_AUTH_LISTEN` | 空（不启用） | 授权桥监听地址，必须为回环地址（`127.0.0.1:19409`） |
| `MEMBER_AUTH_KEY_FILE` | 无 | 授权桥共享密钥（≥32 字节） |
| `MEMBER_PORTAL_DATA` | `MEDIA_INFO_ROOT/member` | 绑定记录目录 |
| `MEMBER_COOKIE_DIR` | `<dataDir>/cookies` | 115 Cookie 密文目录 |
| `MEMBER_GY_DIR` | `<dataDir>/gy` | 光鸭目录（应与 `GY_DIR` 一致） |
| `MEMBER_COOKIE_KEY_FILE` | 回退 `STREAM_KEY_FILE` | 115 Cookie 加密密钥文件 |

> 只有 `PLAYBACK_REWRITE` 启用时才会创建播放前端；相关目录 / 密钥缺失会导致启动失败（至少需要 `PUBLIC_STREAM_BASE` 与真实存在且 ≥16 字节的签名密钥）。`MEMBER_*` 变量名沿用适配器约定，用于定位凭据文件与授权桥，不对应独立会员中心。

## 4. 用户、凭据与授权

### 账号管理

- 账号由管理员通过 Emby 兼容接口或管理接口创建 / 修改：`POST /admin/users`、`PUT /admin/users`、`POST /Users/New`、`PUT /Users/{id}/Policy`、`POST /admin/user-identity` 等。
- 已移除旧会员中心路由：`/member`、`/portal`、`/member/*`、`/admin/members/unbind`、`/admin/members/settings` 均返回 404；`/admin/users` 不再返回 `Member` 字段，`/admin/site` 不再包含注册开关。
- 禁用账号：调用 `PUT /admin/users` 或 `PUT /Users/{id}/Policy` 设置 `Disabled` / `IsDisabled=true`（内部写入 `member_profile.disabled`）。禁用后立即撤销该用户的 token，登录、鉴权、播放授权与库可见性全部被拒绝；取消禁用后恢复。
- 管理员、首位管理员与 API Key 不受播放与库可见性限制（且管理员不能播放）。

### 凭据文件

- **115**：`cookies/<member>.ck.enc` 为 `base64(nonce8 || XOR(sha256(cookieKey || nonce || counter_BE8)))` 加密的 Cookie 字符串（需含 `UID` / `CID` / `SEID`）；`cookieKey` 读取 `MEMBER_COOKIE_KEY_FILE`（回退 `STREAM_KEY_FILE`）。
- **光鸭**：`gy/users/<member>.json` 为适配器凭据 JSON（`generation` / `state` / `tokens`）。
- **授权桥**：`GET /internal/member/authorize?member=<name>&provider=<115|guangya>`（仅回环监听，`Authorization: Bearer <hex(auth.key)>`）。仅当账号存在且非管理员、未被禁用、允许播放、绑定记录中 `member` 匹配且包含对应 provider、对应凭据为普通文件时返回 `{"allowed":true}`。
- 用户名修改后，`bindings/<旧名>.json`、`cookies/<旧名>.ck.enc`、`gy/users/<旧名>.json` 会自动迁移到新用户名；删除用户会清理这些文件。

### 媒体库可见规则

普通用户的媒体库可见范围按绑定情况收窄：

| 账号类型 | 可见媒体库 |
| --- | --- |
| 管理员、首位管理员、API Key | 全部（`Policy.EnableAllFolders=true`） |
| 未绑定任何凭据的普通用户 | 无 |
| 已绑定 115 | 名称以 `115-` 开头的媒体库 |
| 已绑定光鸭 | 名称以 `光鸭-` 开头的媒体库 |
| 两者都绑定 | 上述两类库的并集 |
| 被禁用 | 无（登录 / 令牌校验返回 401 / 403） |

- 过滤覆盖：库列表（`/Library/VirtualFolders`、`/Library/MediaFolders`、`/Users/{id}/Views`、根节点 `ChildCount` 与 `Configuration.OrderedViews`）、`/Items`（含 `ParentId`、递归、搜索、`/Items/Counts`）、详情、`/Items/{id}/Similar`、`/Items/{id}/PlaybackInfo`、`/Videos/{id}/Stream`、图片（`/Items/{id}/Images/*`）、演员（`/Persons`）、类型（`/Genres`、`/Items/Filters*`）、推荐种子、多版本 `MediaSources`、`/Sessions/Playing*` 上报。
- 不可见库的内容（媒体 / 图片 / 播放源）返回 404，播放进度上报返回 403。
- `GET /Users/Me`（及用户 DTO）的 `Policy.EnableAllFolders=false`、`Policy.EnabledFolders` 为允许的库 ID 列表。
- 库名前缀必须完整匹配（如 `115-`、`光鸭-`）；`1150-` 之类不会命中。媒体库改名后即时生效。
- `POST /Users/{id}/Policy` 写入的 `user_folder_policy` 只能在上述规则基础上进一步收窄，不能放宽。

### 后台与运维接口

- 用户禁用状态与播放权限通过 `/admin/users`、`PUT /Users/{id}/Policy` 读写。
- 播放改写 / 适配器状态由 `GET /admin/status` 的 `PlaybackRewrite` 返回：`Enabled`、`PublicStreamBase`、适配器 `Configured/Healthy` 等；`/health` 在启用时附带 `playback` 状态。
- 系统监控、播放中心、任务与日志、站点设置接口为 `/admin/system`、`/admin/playback`、`/admin/tasks`、`GET/PUT /admin/site`，详见 [ops-console.md](ops-console.md)。

### EmbyHub 兼容接口

- `POST /user_usage_stats/submit_custom_query`：接收 EmbyHub 的 `{"CustomQueryString": "..."}`（SQLite 风格只读 SQL，仅允许查询 `PlaybackActivity`），服务端翻译为 PostgreSQL 查询后返回 `{"columns":[...],"results":[[...]]}`，列名保留 EmbyHub 期望的 CamelCase 别名。支持 `SELECT *`、`rowid`、`COUNT/SUM/COALESCE`、`GROUP BY`（自动补齐 SQLite 宽松分组列）、`LIKE`、`IN`、`date('now',...)`、`date(col)`、`strftime` 等形态；拒绝写语句、多语句、注释、`?` 占位符与非 `PlaybackActivity` 表。
- 播放历史持久化在 PostgreSQL 表 `playbackactivity`（`logPlayback` 写入，播放进度 / 结束时更新 `playduration`）。
- `GET /System/ActivityLog/Entries`：返回 `{"Items":[{Id,Name,Overview,ShortOverview,Type,ItemId,Date,UserId,Severity}],"TotalRecordCount":n}`，支持 `StartIndex`、`Limit`（≤1000）、`MinDate`、`HasUserId`，数据来自内存活动日志（重启清空）。

## 5. 验证清单

```bash
# 1. 容器运行状态
docker compose ps
docker logs --tail 20 woniu4k-p115
docker logs --tail 20 woniu4k-gy

# 2. woniu4k 健康与播放状态
curl -s http://127.0.0.1:8097/health
# 期望 playback.P115.Healthy=true、playback.Guangya.Healthy=true（已配置时）

# 3. 适配器探活
docker compose exec woniu4k sh -c \
  'wget -qO- http://127.0.0.1:19410/healthz; wget -qO- http://127.0.0.1:19420/healthz'

# 4. 旧会员中心已下线（期望 404）
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8097/member

# 5. 库可见性（需先登录获取 token）
#    GET /Users/Me 中 Policy.EnableAllFolders=false、EnabledFolders 仅含绑定前缀对应的库 ID
```

## 6. 安全与运维提示

- `playback/` 目录包含适配器二进制、密钥与凭据文件，务必设为 `0700/0600` 并排除在版本库之外（`.gitignore` 已忽略整个 `playback/*`）；二进制从 GitHub Releases 下载或由源码编译。
- 授权桥仅允许回环地址，密钥缺失或不足 32 字节时 woniu4k 会拒绝启用。
- 播放地址签名包含 `u`（用户名）与有效期，适配器每次请求实时校验账号状态（禁用即时生效，不依赖缓存）。
- 媒体库可见性按 `115-` / `光鸭-` 前缀限制属于展示面收敛；`/s`、`/gy/s` 播放授权仍独立校验绑定与禁用状态。
- 公网直接使用 `IP:8097` 为明文 HTTP；建议改为 HTTPS 域名反代后再设置 `PUBLIC_STREAM_BASE=https://...`，见 [domain.md](domain.md)。
- 光鸭载体主机白名单通过 `GY_STRM_HOSTS` 显式配置，默认只认 Docker 网桥适配器与历史兼容主机；更换 STRM 来源主机时改 `.env` 并重启即可，无需重新编译。
