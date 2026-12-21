# 播放改写、适配器与会员系统部署说明

本文说明如何在 `compose.source.yaml` 部署中启用播放改写（签名 `/s`、`/gy/s` 代理）以及内置会员系统（注册 / 登录 / 115 Cookie 绑定 / 光鸭授权绑定 / 管理员管理）。

## 1. 架构概览

```
Emby 客户端
   │  请求 /s/<...> 或 /gy/s/<...>（带 HMAC 签名与 u=<member>）
   ▼
go-emby（:8097）
   │  进程内代理（proxyPlaybackAdapter）
   ├── /s/    → 127.0.0.1:19410（playback-p115 sidecar，SERVICE_MODE=p115）
   └── /gy/s/ → 127.0.0.1:19420（playback-gy   sidecar，SERVICE_MODE=gy）
                       │  每次请求通过会员桥校验
                       ▼
              127.0.0.1:19409 /internal/member/authorize（go-emby 内，仅回环，Bearer auth.key）
```

- 三个容器共享网络命名空间（sidecar 使用 `network_mode: "service:go-emby"`），因此适配器与会员桥只监听 `127.0.0.1`，不额外暴露端口。
- `playback` 适配器二进制来自 `go-playback` 构建产物，由 `compose.source.yaml` 挂载到 sidecar 的 `/usr/local/bin/playback`。
- 会员系统完全运行在 go-emby 进程内（PostgreSQL 表 `member_profile`），不依赖额外的 Python 容器或 SQLite。

## 2. 目录与密钥

部署目录（与 `compose.source.yaml` 同级）需要准备：

```bash
cd /opt/go-emby
mkdir -p playback/bin playback/state/gy/users playback/shared/member/bindings playback/shared/cookies
# 32 字节随机密钥：播放 URL 签名 + Cookie 加密（建议同值）
openssl rand -hex 16 > playback/state/secret.key
cp playback/state/secret.key playback/shared/cookie.key
# 光鸭适配器密钥（>=16 字节）与会员桥密钥（>=32 字节）
openssl rand -hex 16 > playback/state/gy/secret.key
openssl rand -hex 32 > playback/shared/auth.key
# 光鸭白名单（可先为空对象，后续按分享条目补充）
[ -f playback/state/gy/episodes.json ] || echo '{}' > playback/state/gy/episodes.json
chmod 600 playback/state/secret.key playback/shared/cookie.key \
           playback/state/gy/secret.key playback/shared/auth.key
chmod 700 playback/shared/cookies playback/shared/member playback/shared/member/bindings playback/state/gy/users
# 适配器二进制（Linux amd64）
install -m 0755 /path/to/go-playback/bin/playback playback/bin/playback
```

目录与文件的字节契约（与 go-playback 兼容）：

| 路径（容器内） | 宿主机路径 | 内容 |
| --- | --- | --- |
| `/app/playback/state/secret.key` | `./playback/state/secret.key` | 播放 URL HMAC 密钥（≥16 字节） |
| `/app/playback/shared/cookie.key` | `./playback/shared/cookie.key` | 115 Cookie 加密密钥（≥16 字节，建议与 secret.key 相同） |
| `/app/playback/shared/auth.key` | `./playback/shared/auth.key` | 会员桥 Bearer 密钥（≥32 字节，hex 编码后作 Bearer） |
| `/app/playback/shared/member/bindings/<member>.json` | 同左 | 绑定记录（providers 与绑定时间） |
| `/app/playback/shared/cookies/<member>.ck.enc` | 同左 | 115 Cookie 密文（XOR-SHA256 流，mode 0600） |
| `/app/playback/gy/users/<member>.json` | `./playback/state/gy/users/<member>.json` | 光鸭凭据（generation / state / tokens） |
| `/app/playback/gy/episodes.json` | `./playback/state/gy/episodes.json` | 光鸭分享白名单 |

## 3. 启用配置（`.env`）

在 `.env` 追加：

```bash
# 启用播放改写（留空或 0 则关闭；关闭时适配器仍可运行但不改写 STRM 链接）
PLAYBACK_REWRITE=1
# 签名播放地址的公网入口（Emby 客户端能访问到的 go-emby 地址）
PUBLIC_STREAM_BASE=http://154.23.160.58:8097
# 首次部署时允许会员自助注册（之后可在后台“用户 → 注册设置”切换）
MEMBER_REGISTER=1
```

然后：

```bash
docker compose -f compose.source.yaml up -d --build
```

`go-emby` 服务会构建新镜像；`playback-p115` 与 `playback-gy` 复用同一镜像标签（`pull_policy: never`）并覆盖入口为 `/usr/local/bin/playback`。

### 环境变量一览

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `PLAYBACK_REWRITE` | 关 | `1/true/on` 启用播放改写与会员桥 |
| `PUBLIC_STREAM_BASE` | 无 | 签名 URL 的公开基址（`scheme://host[:port]`，不带路径） |
| `STREAM_KEY_FILE` | 无 | 播放签名密钥文件（≥16 字节） |
| `GY_DIR` | 无 | 光鸭目录：`secret.key`、`episodes.json`、`users/` |
| `P115_LOCAL_URL` | 无 | p115 适配器地址（`http://127.0.0.1:19410`） |
| `GY_LOCAL_URL` | 无 | 光鸭适配器地址（`http://127.0.0.1:19420`） |
| `MEMBER_AUTH_LISTEN` | 空（不启用） | 会员桥监听地址，必须为回环地址（`127.0.0.1:19409`） |
| `MEMBER_AUTH_KEY_FILE` | 无 | 会员桥共享密钥（≥32 字节） |
| `MEMBER_PORTAL_DATA` | `MEDIA_INFO_ROOT/member` | 绑定记录目录 |
| `MEMBER_COOKIE_DIR` | `<dataDir>/cookies` | 115 Cookie 密文目录 |
| `MEMBER_GY_DIR` | `<dataDir>/gy` | 光鸭目录（应与 `GY_DIR` 一致） |
| `MEMBER_COOKIE_KEY_FILE` | 回退 `STREAM_KEY_FILE` | 115 Cookie 加密密钥文件 |
| `MEMBER_REGISTER` | 开 | 初始注册开关（`0/false/off/no` 关闭） |

> 只有 `PLAYBACK_REWRITE` 启用时才会创建 `playback` 前端；相关目录/密钥缺失会启动失败。至少需要 `PUBLIC_STREAM_BASE`、`STREAM_KEY_FILE`（真实存在且 ≥16 字节）。
> 会员系统（`member_profile` 表、`/member` 页面）始终可用，但 115/光鸭绑定函数在未配置对应目录/密钥时会报错。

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

## 5. 会员系统使用

### 会员端（`/member` 或 `/portal`）

- 注册：`POST /member/register`，JSON `{ "Name", "Password", "Qq" }`；用户名为 2–24 位字母/数字/下划线/汉字/连字符；密码 6–72 位。注册是否开放由后台“注册设置”或 `MEMBER_REGISTER` 控制。
- 页面登录使用 Emby 登录接口（`POST /Users/AuthenticateByName` 或 `POST /Users/Authenticate`），获得 `AccessToken` 后访问会员接口；过期或禁用账号登录返回 403 并给出原因。
- 会员接口（均需 `X-Emby-Token` / `Authorization` 登录态）：
  - `GET /member/profile`：账号、到期时间、禁用、QQ、绑定状态与上游会员状态 `Providers.115` / `Providers.guangya`（不返回任何凭据值）。
  - `POST /member/bind/115/cookie`：`{ "Cookie", "Member"? }`，粘贴 115 Cookie（需含 `UID`/`CID`/`SEID`），先远端校验再加密落盘。
  - `POST /member/bind/115/qr` → `{ "Token", "ExpiresIn", "Content", "Image" }`；轮询 `POST /member/bind/115/qr/status` `{ "Token" }` 完成扫码绑定。
  - `POST /member/bind/guangya/credential`：`{ "Record", "Member"? }`（粘贴 `go-playback` 格式凭据 JSON）。
  - `POST /member/bind/guangya/qr` → `{ "Token", "AuthorizationUrl", "UserCode", "ExpiresIn", "Interval", "Image" }`；轮询 `POST /member/bind/guangya/qr/status` `{ "Token" }` 完成设备码授权。
  - `POST /member/unbind`：`{ "Provider": "115"|"guangya", "Member"? }`。
  - 普通会员只能操作自己；管理员可通过 `Member` 字段为指定非管理员账号绑定/解绑。
- 授权桥：`GET /internal/member/authorize?member=<name>&provider=<115|guangya>`（仅回环监听，`Authorization: Bearer <hex(auth.key)>`），仅当账号存在、未禁用、未过期、且（若为普通会员）已有对应绑定记录时返回 `{"allowed":true}`。

### 会员可见库规则（按绑定前缀）

普通会员的媒体库可见范围按绑定情况收窄（对应原 Python `policy.py::binding_policy`）：

| 账号类型 | 可见媒体库 |
| --- | --- |
| 管理员、首位管理员、API key | 全部（`Policy.EnableAllFolders=true`） |
| 未绑定任何凭据的普通会员 | 无 |
| 已绑定 115 | 库名以 `115-` 开头的媒体库 |
| 已绑定光鸭 | 库名以 `光鸭-` 开头的媒体库 |
| 两者都绑定 | 上述两类库的并集 |
| 已到期或被禁用 | 无（同时登录/令牌校验返回 401/403） |

- 过滤覆盖：库列表（`/Library/VirtualFolders`、`/Library/MediaFolders`、`/Users/{id}/Views`、根节点 `ChildCount` 与 `Configuration.OrderedViews`）、`/Items`（含 `ParentId`、递归、搜索、`/Items/Counts`）、详情、`/Items/{id}/Similar`、`/Items/{id}/PlaybackInfo`、`/Videos/{id}/Stream`、图片（`/Items/{id}/Images/*`）、演员（`/Persons`）、类型（`/Genres`、`/Items/Filters*`）、推荐种子、多版本 `MediaSources`、`/Sessions/Playing*` 上报。
- 不可见库还原本为 404（媒体/图片/播放源），播放进度上报为 403。
- `GET /Users/Me`（及用户 DTO）的 `Policy.EnableAllFolders=false`、`Policy.EnabledFolders` 为允许的库 ID 列表。
- 库名前缀必须完整匹配（如 `115-`、`光鸭-`）；`1150-` 之类不会命中。媒体库改名后即时生效。

### 上游会员状态（115 / 光鸭）

`/member/profile` 与后台用户列表附带各绑定提供方的会员状态（对应原 Python `provider_membership.py`），不暴露任何 Cookie/Token：

- 115：`GET https://passportapi.115.com/app/1.0/web/26.0/user/base_info`（使用该会员的 115 Cookie），`state==1` 时按 `vip_info.level_name`/`vip` 判定：`原石用户/非会员/普通用户` → `non_vip`，其余 → `vip`（附 `level`、`expire`；`errno` 40101032/40101035 或 HTTP 401/403 → `expired`）。
- 光鸭：`POST https://api.guangyapan.com/assets/v1/get_assets`（`dt: 4`，Bearer token，带设备头与 `X-Client-Id`）；401/403 时用 `refresh_token` 向官方 token 端点换新并重试一次，失败 → `expired`；`vipStatus`/`svipStatus`：2 → `vip`（附东八区日期 `expire`）、3 → `expired`、0/1 → `non_vip`，`code != 0` → `unknown`。
- 状态值：`vip`、`non_vip`、`expired`、`unknown`（查询失败/上游异常）、`checking`（已排队刷新）、`unbound`（未绑定）。
- 缓存：内存缓存 6 小时（`memberStatusTTL`）；未命中时接口先返回 `checking` 并异步刷新（并发上限 8，按会员+提供方去重）。`GET /admin/users?refresh=1`（后台“刷新会员状态”按钮）会清空状态缓存后重新查询。
- 状态仅作展示与运维参考，不参与播放授权判定；缓存为进程内，重启后清空。

### 管理员端（后台 `/` 的“用户”页）

- 用户列表显示会员状态（到期/禁用/115/光鸭绑定）以及 115/光鸭上游会员状态 chip（`Member.Providers`，颜色区分 `vip/non_vip/expired/checking/unknown`），头部“刷新会员状态”调用 `GET /admin/users?refresh=1`。
- 行菜单“会员设置”：到期时间（按日期选择，当日 23:59:59 生效；清空为不过期）、禁用开关、QQ。
- 行菜单“解绑115 / 解绑光鸭”：清除对应绑定与凭据文件（禁用账号时同时撤销 token 与播放记录，并阻止播放与会员桥授权）。
- 用户页头部“注册设置”：切换会员自助注册开关（`GET/PUT /admin/members/settings`，body `{"RegisterOpen":bool}`）。
- 概览页“播放改写 / 播放适配器”展示 `GET /admin/status` 的 `PlaybackRewrite`：`Enabled`、`PublicStreamBase`、适配器 `Configured/Healthy` 等；`/health` 在启用时附带 `playback` 状态。
- 创建/编辑用户的 `POST/PUT /admin/users` 支持 `ExpireAt`（Unix 秒，0 为不过期）、`Disabled`、`Qq`。
- 后台“运维控制台”新增系统监控、播放中心、任务与日志、站点与会员设置四页及 `/admin/system`、`/admin/playback`、`/admin/tasks`、`GET/PUT /admin/site` 接口，详见 [ops-console.md](ops-console.md)。

### 改名迁移

管理员修改用户名成功后，`bindings/<旧名>.json`、`cookies/<旧名>.ck.enc`、`gy/users/<旧名>.json` 会自动迁移到新用户名。

## 6. 验证清单

```bash
# 1. 三个容器均在运行
docker compose -f compose.source.yaml ps
docker logs --tail 20 go-emby-playback-p115
docker logs --tail 20 go-emby-playback-gy

# 2. go-emby 健康与播放状态
curl -s http://127.0.0.1:8097/health
# 期望 playback.P115.Healthy=true、playback.Guangya.Healthy=true（已配置时）

# 3. 适配器探活
docker compose -f compose.source.yaml exec go-emby sh -c \
  'wget -qO- http://127.0.0.1:19410/healthz; wget -qO- http://127.0.0.1:19420/healthz'

# 4. 会员页面
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8097/member

# 5. 会员库可见性与上游状态（需先登录获取 token）
#    GET /Users/Me 中 Policy.EnableAllFolders=false、EnabledFolders 仅含绑定前缀对应的库 ID
#    GET /admin/users?refresh=1 返回每个会员的 Member.Providers（不含凭据原文）
```

## 7. 安全与运维提示

- `playback/` 目录含密钥与明文/密文凭据写入路径，务必 0700/0600 并排除在版本库之外（`.gitignore` 已忽略 `playback/` 与 `*.key`）。
- 会员桥仅允许回环地址，缺失/密钥不足 32 字节时 go-emby 会拒绝启用。
- 115 Cookie 采用 `base64(nonce8 || XOR(sha256(cookieKey || nonce || counter_BE8)))` 加密存储；解绑/禁用不会保留旧文件。
- 播放地址签名带 `u`（会员名）与有效期，适配器每次请求实时校验会员状态（到期/禁用即时生效，不依赖缓存）。
- 会员可见库按 `115-`/`光鸭-` 库名前缀限制，属于展示面收敛；适配器与 `/s`、`/gy/s` 播放授权仍独立校验绑定与到期/禁用状态。
- 上游会员状态查询会携带该会员凭据访问 115/光鸭官方接口，结果只在内存缓存 6 小时且不落盘、不回显凭据。
- 公网使用 IP:8097 为明文 HTTP；建议改为 HTTPS 域名反代后再设 `PUBLIC_STREAM_BASE=https://...`。
