# 更新日志

## 2026-12-26 — 安全加固（按代码审核报告逐项修复）

- **托管播放不回退原始地址**（#2）：`/Videos/{id}/stream` 在改写关闭、载体不在白名单、API Key 请求或适配器不可用时，对 115（`u=__ME__`）与光鸭载体源统一返回 502「播放源暂不可用」，不再 302 暴露原始载体地址；非托管普通 STRM 行为不变。
- **DTO 不再泄露本地路径**（#3）：`/Items/{id}/Ancestors` 与合集/BoxSet 列表对普通会员改用 `viewerDTO`（删除 `Path`，`MediaSources` 走签名/网关地址）；API Key 保持完整 DTO。
- **115 签名增加有效期**（#1）：主服务生成的 115 签名地址附带 6 小时 `exp` 并参与 HMAC 消息（`...|exp`），`go-playback/p115.go` 验签后校验过期（60 秒时钟误差）；不带 `exp` 的旧签名继续兼容。升级顺序为先替换适配器二进制，再重建主服务。
- **115 载体白名单**（#12）：主服务新增 `P115_STRM_HOSTS`（默认 `172.17.0.1:9100`，`host:port` 逗号分隔，格式错误启动失败）；不在白名单的 `u=__ME__` 源视为托管但不可签名（502）。
- **CORS 收敛**（#4）：新增 `corsOriginAllowed`，仅对 `emby-local://app`、`PORTAL_URL` 来源与 `CORS_ORIGINS` 列表（`*` 显式恢复全开）下发 `Access-Control-Allow-Origin`（回显具体 Origin）；`Access-Control-Allow-Private-Network` 仅在请求携带 `Access-Control-Request-Private-Network: true` 时返回；所有响应带 `Vary: Origin`。
- **登录与令牌**（#5/#6）：登录失败同时按 IP（15 次/分钟）与账号退避（连续 5 次后 30 秒起指数退避，上限 5 分钟，成功清零）；登录令牌有效期 30 天缩短为 7 天，剩余不足 3.5 天时请求自动滑动续期；新增 `TOKEN_BIND_DEVICE=1` 可选设备绑定校验（默认关闭，未带 `DeviceId` 的请求放行）。
- **API Key 权限范围**（#11）：`api_keys` 新增 `scopes` 列（`read`/`user`/`scan`，默认 `read`；历史密钥与 `BOOTSTRAP_API_KEY` 为 `read,user,scan` 保持兼容）。`read` 仅读媒体与播放；`user` 管理用户/改密/策略/设备/会话；`scan` 刷新媒体库、合集维护与封面上传；`/System/Restart` 仅限管理员账号。管理员或 `user` 范围代设密码最短长度由 1 收紧为 6 字节。`GET/POST /admin/keys` 返回并接受 `Scopes`。
- **超时与性能**（#8/#9/#10）：播放前端访问适配器的 HTTP 客户端超时由 150 秒降至 45 秒（低于服务端 60 秒 `WriteTimeout`）；光鸭 `episodes.json` 建立 `(code,fid,size)` 索引实现 O(1) 查找，`secret.key` 按 mtime/size 缓存；数据库备份目录支持 `BACKUP_DIR` 覆盖（默认 `/app/backups`），`/admin/status` 的 `Database` 更正为 `PostgreSQL`。
- **配置与文档**：compose 两份编排、`.env.example`、`ENV_GUIDE.md`、`docs/playback-member.md`、`docs/docker-install.md` 同步新增 `P115_STRM_HOSTS`、`CORS_ORIGINS`、`TOKEN_BIND_DEVICE`、`BACKUP_DIR` 说明。
- **测试**：新增 `internal/app/security_test.go`（账号退避与 IP 限流、令牌 TTL/续期/设备绑定、API Key 范围与密码下限、CORS 白名单、托管源 502、DTO 路径隐藏、`P115_STRM_HOSTS` 解析、备份目录与状态、光鸭缓存重载）；`go-playback/p115_test.go` 增加 `exp` 过期/篡改/非法与旧签名兼容用例；更新受影响的旧断言与夹具。
- 发布 `v0.1.2`：GitHub Release 更新 `playback-linux-amd64` / `playback-linux-arm64` / `SHA256SUMS`（适配器新增签名 `exp` 校验，升级时请先替换适配器二进制再重建主服务），GHCR 同步 `0.1.2` / `0.1` 镜像标签。

## 2026-12-26 — 缩短 115 换链延迟（连接复用、缓存与预取）

- `go-playback/legacy115.go` / `main.go`：新增 `legacyShareHTTPClient`，为 115 API 启用长连接池（`IdleConnTimeout` 5 分钟、`MaxIdleConnsPerHost` 8）与 TLS 会话缓存（115 仅支持 TLS 1.2，复用会话可省一次握手 RTT）；p115 模式启动时由 `keepLegacy115Warm` 每 30 秒轻量保活连接，避免首播重新握手；换链结果缓存由 20 秒延长到 5 分钟（仍以 CDN URL 的 `t` 过期时间减 5 秒为上限）；新增按 cache key 的并发去重（singleflight），同一分享的并发 HEAD/GET 只发起一次 115 请求；上游请求抽为 `fetch115ShareURL`。
- `internal/app/playback_front.go` / `main.go`：`/Items/{id}/PlaybackInfo` 返回签名 `/s` 地址时异步触发 `prewarm`，让本地 p115 适配器提前解析并写入缓存，隐藏首次换链等待；预热失败静默忽略，真实请求仍同步重试。
- 测试：`go-playback/legacy115_test.go` 增加并发去重与短有效期 URL 不缓存用例；`internal/app/playback_front_test.go` 增加 `prewarm` 用例。
- 发布 `v0.1.1`：GitHub Release 更新 `playback-linux-amd64` / `playback-linux-arm64` / `SHA256SUMS`，GHCR 同步 `0.1.1` / `0.1` 镜像标签。

## 2026-12-26 — 拆分 internal/store 持久层与收敛忽略错误 / any

- 新增 `internal/store` 子包：`Database` / `Transaction` 连接封装（含连接池参数）、`?` → `$n` 参数绑定、`BackupEnv`、`Placeholders` 与全部幂等 schema 迁移（base / extra / member / playbackActivity / browse / tmdb / postgres / versions / initials / user_logins，含拼音首字母函数、索引、触发器与唯一约束）；`internal/app` 通过类型别名（`Database`、`Transaction`）和薄包装调用，原 `database.go`、`sqlutil.go`、`postgres_schema.go` 及各文件内 schema 方法移除，`main.go` 的 `init()` 精简为一次 `migrateSchema(a.db)`。
- 忽略错误收敛：`_ =` 从 56 处减至 3 处有意保留（`closeQuietly` 只读关闭、`rollbackTx` 事务回滚、防账号枚举的 dummy bcrypt）；新增 `removeFile`、`removeTree`、`discardBody`、`writeBytes`、`flushResponse`、`atoiOrZero` 与响应编码日志等辅助，替换语句/临时文件关闭、临时文件清理、JSON 请求体解码、整数参数解析、响应写入、HTTP flush、fsnotify `Remove` 等处的盲目忽略。
- `any` 收敛：SQL 参数切片统一为 `Args`（`= []any`）、JSON 对象统一为 `M`（`= map[string]any`），其余仅保留数据库驱动、JSON 动态结构与通用序列化边界所需的动态类型。
- 测试：新增 `internal/store/store_test.go`（`Bind` / `Placeholders` / `BackupEnv`）；`gofmt`、`go vet`、`errcheck -ignoretests` 0 告警，`go test -count=1 ./...` 全过（`internal/app` 89.6s、`internal/store`、`internal/licensesdk`），`go-playback` 测试通过。

## 2026-12-26 — Postgres 备份恢复演练与文档

- 完成 Postgres 备份恢复演练：在 `woniu4k` 容器内用 `pg_dump --format=custom --no-owner --no-acl` 生成数据库备份（329,737 字节），`pg_restore` 还原到临时 `postgres:17-bookworm` 容器成功；表 / 索引 / 约束计数（27 / 78 / 52）与 27 张表逐表行内容 MD5 完全一致，`users` 行数一致。
- [docs/docker-install.md](docs/docker-install.md) 第 10 节补充「数据库备份」「恢复演练（不影响线上）」「从备份正式恢复」三步流程与核对脚本，并更新管理员播放开关 FAQ。

## 2026-12-26 — 补齐 go-playback 单元测试

- 新增 8 个测试文件、25 个测试函数（合计 9 个文件、31 个测试函数，约 1655 行）：`binding_test.go`（Cookie XOR/加密绑定/历史快照与失败不改旧绑定）、`legacy115_test.go`（解密绑定、mock 115 上游、缓存与错误路径）、`p115_test.go`（验签、模式、302/代理、Range 透传、上游失败映射）、`front_test.go`（115/光鸭混合响应换链改写、签名互验、缓存命中后重校验会员状态）、`gy_auth_test.go`（光鸭 `authorized` 验签/过期/授权、绑定代次缓存失效）、`stream_test.go`（`localStreamResolver` 路由与跨源/回环校验）、`bridge_test.go`（授权桥配置校验、`bridgeMemberGate`、`memberGate`）、`portal_test.go`（旧门户会话、注册登录、`/bind/cookie` 绑定流程与管理员路由）。
- 全部测试仅使用 `httptest` 与临时目录，不依赖数据库或外网；`gofmt`、`go vet`、`errcheck`、`go test -count=1 ./...` 均通过。

## 2026-12-26 — 管理员播放开关

- 新增管理员播放开关（默认仍禁止管理员播放）：环境变量 `ALLOW_ADMIN_PLAY=1/true/yes/on`（优先）或设置项 `allow_admin_play`（`PUT /admin/site {"AllowAdminPlay": true}`，`GET /admin/site` 返回当前值）；开启后管理员通过适配器授权桥仍需绑定对应网盘凭据。
- EmbyHub 会员模块允许管理员账号绑定 115/光鸭凭据（`router.py` 不再因 `IsAdministrator` 拒绝），且 `sync_member_policy` 对管理员跳过策略改写，保留管理员不受限的媒体库权限。
- compose 两份编排透传 `ALLOW_ADMIN_PLAY`，`.env.example`、`ENV_GUIDE.md`、`docs/ops-console.md`、`docs/source-deploy.md`、`README.md` 同步说明；补充 Go 单测覆盖开关默认值、设置项与 `ALLOW_ADMIN_PLAY` 行为。

## 2026-12-26 — 版本发布、二进制移出仓库与 gofmt 检查

- 发布流程：新增 `.github/workflows/release.yml`，推送 `v*` 标签时用 Go 1.27 构建 `playback-linux-amd64` / `playback-linux-arm64`（附 `SHA256SUMS`）并自动创建 GitHub Release；`docker-image.yml` 在标签推送时追加 semver 镜像标签（`X.Y.Z`、`X.Y`，首个 Release 为 `0.1.0` / `0.1`），`latest` 与日期标签仅在默认分支更新。
- 适配器二进制 `playback/bin/playback` 移出 Git 跟踪（`.gitignore` 忽略整个 `playback/`），改由 GitHub Releases 分发；文档（README、`docs/docker-install.md`、`docs/playback-member.md`、`docs/source-deploy.md`、`ENV_GUIDE.md`、`go-playback/README.md`）更新为「Releases 下载或源码编译」。
- gofmt：格式化 11 个 Go 文件，`publish.yml` 新增 `Check gofmt` 步骤（`gofmt -l .` 非空即失败）。

## 2026-12-26 — 主服务拆分 internal/app、CI 纳入 errcheck、收敛 EmbyHub overlay

- 主服务拆包：根目录 95 个 `*.go` 迁入 `internal/app/`（`package app`），根 `main.go` 仅保留 `//go:embed web/*` 与 `app.Run(assets)`；`internal/app` 通过 `fs.FS` 接收嵌入资源，测试由 `assets_test.go` 的 `TestMain` 挂载 `os.DirFS("../..")`。构建命令不变（`go build -o woniu4k .`）。
- CI（`publish.yml`）新增 `errcheck -ignoretests ./...` 步骤，覆盖主服务与 `go-playback` 两个模块（`errcheck@v1.30.0`）。
- 删除用户时一并清理残留会员文件：115/光鸭绑定、`qr-115`/`qr-guangya` 扫码会话、`locks/<member>.lock` 与 `history/<member>/` 目录（补充 `member_test.go` 断言）。
- EmbyHub overlay 收敛：`templates/layout.html` 与 `templates/login.html` 不再整文件覆盖，改为 `embyhub/Dockerfile` 构建期 `sed` 品牌替换并带构建断言；新增 [docs/embyhub-overlay.md](docs/embyhub-overlay.md) 说明三类 overlay 改动、覆盖文件清单、升级上游核对步骤与回滚方法。

## 2026-12-26 — 收敛忽略错误处理（errcheck 清零）

- 按 `errcheck` 清单（主服务 183 处、`go-playback` 40 处）全面收敛被忽略的 error：写操作与数据库写入失败记录日志，只读资源关闭、事务回滚、HTTP 响应写入改为显式忽略或统一辅助函数。
- 主服务新增 `errs.go`：`closeQuietly(io.Closer)`、`rollbackTx(*Transaction)`、`(a *App) logExec(op, sql, args...)`、`(a *App) settingValue(key)`；`go-playback` 新增 `go-playback/errs.go`（`closeQuietly`、`logErr`）。
- 设置项读取统一走 `settingValue`（`sql.ErrNoRows` 不记日志）；事务 defer 回滚统一走 `rollbackTx`（`sql.ErrTxDone` 视为正常）；批量清理类写入统一走 `logExec`。
- `go-playback` 的 `playback/bin/playback` 用 Go 1.27.0 重编（sha256 `dc12b62735c136e3908619e2bbd5ba976787c162da7dabccbf0a39d3baf8e3eb`）。
- 启动期 `log.Fatal`（`must`、管理员密码校验、授权配置、监听失败等）保留为 fail-fast。

## 2026-12-26 — SQL 参数化、载体白名单配置化与错误处理收敛

- SQL 构造加固：新增 `placeholders(n)` 统一生成 `IN (...)` 占位符；`/Items?SortBy=Resume` 分页排序中的用户 ID 改为绑定参数（原为字符串拼接）；演员筛选列名改为常量映射；`versionGrouping()` 注明为闭集表达式并补充测试。
- 光鸭 / 115 STRM 载体主机白名单改为可配置：主服务与 `go-playback` 读取 `GY_STRM_HOSTS`（默认 `172.17.0.1,101.42.104.195/*`），`go-playback` 额外支持 `P115_CARRIER_HOSTS`（默认 `172.17.0.1:9100,127.0.0.1:9100`）；主服务对非法配置在启动时报错，`MEMBER_AUTH_LISTEN` 回环校验前移到配置加载阶段，不再在启动协程中 `log.Fatalf`。
- 错误处理：退出登录令牌删除失败返回 500 并记录日志；播放进度 / 续播记录写入失败记录日志；启动时重置扫描状态失败记录日志。
- 新增测试：`sqlutil_test.go`（占位符、载体白名单默认值与自定义/非法配置）、`TestVersionGroupingClosedSet`、`TestResumeOrderPaginationParameterized`、`TestIsGYURLCarrierEnvOverride`、`TestP115CarrierHostsEnvOverride`。

## 2026-12-26 — 修复公开审计 CI、补充适配器单测

- 修复 `scripts/check-public.py` 误报：将协议白名单地址、测试夹具 IP、115Browser UA 版本号等加入带原因的显式允许清单，并放行仅读取凭据的 `admin_credentials.py`，审计结果由 10 条降为 0 条。
- CI（`publish.yml`）新增 `go vet ./...` 步骤与 `go-playback` 独立模块单测步骤。
- 新增 `go-playback/gy_front_test.go`：覆盖 `isGYURL` 白名单判定、光鸭签名改写（`sig`/`exp`/`play`）、`/s/episode<id>.mkv` 载体与未知分享拒绝。

## 2026-12-25 — 文档重构与播放适配器源码入库

- 文档分层重写：`README.md` 精简为项目概览、快速开始与文档导航；新增 `docs/domain.md`（绑定域名：Caddy / 宝塔）与 `docs/source-deploy.md`（源码部署与二进制编译）；重写 `docs/docker-install.md`、`docs/playback-member.md`、`docs/ops-console.md` 与 `ENV_GUIDE.md`；删除过时的占位文件 `docs/emby-api.md`、`VALIDATION.md`。
- 收录播放适配器完整源码 `go-playback/`（18 个 Go 文件 + `go.mod`/`go.sum`，Go 1.27），并补充 `playback/bin/playback` 二进制与双架构交叉编译说明。
- 同步更新 `compose.yaml` 头部说明（GHCR 公开镜像无需登录）。

## 2026-12-24 — 移除内置门户/后台页面，改用 EmbyHub

- 删除内置 Web 门户与管理后台：移除 `web/index.html`（含内嵌 `gp-player`）、`web/webplayer/`、`file-ui/` 及构建产物，删除 `files.go`、`files_web.go`。
- 路由调整：`/`、`/web`、`/web/index.html`、`/web/dashboard.html`、`/index.html` 改为 302 跳转到 `PORTAL_URL`（默认同主机 `:10308`）；`/files`、`/files/*`、`/api/files*`、`/webplayer/*` 返回 404；保留 `/web/strings/*`、`/web/manifest.json` 供 Emby 客户端兼容。
- 保留全部 Emby 兼容 API、播放 302 重定向、播放改写/凭据授权桥与 `/admin/*` JSON 管理接口。
- 新增 `embyhub/` 部署编排（`abson2/embyhub:2.7`，端口 `10307` 管理端 / `10308` 用户端，加入 `woniu4k_default` 网络对接 `http://woniu4k:8097`）。
- `Dockerfile` 移除 Node 前端构建阶段与 `FILE_MANAGER_ROOT`；CI 移除 file-ui 构建步骤；更新 compose、`.env.example`、README、ENV_GUIDE 与 docs。

## 2026-12-24 — 移除旧会员中心，补齐 EmbyHub 统计接口

- 删除旧会员中心：`/member`、`/portal`、`/member/*`、`/admin/members/*` 路由与 `web/member.html` 页面，移除自助注册、115/光鸭绑定与上游会员状态查询；`/admin/users` 不再返回 `Member` 字段，`/admin/site` 不再包含注册开关。
- 保留播放适配器所需的凭据文件、授权桥与禁用状态（`member_profile.disabled`，可通过 `PUT /Users/{id}/Policy` 或后台用户权限设置），禁用后立即撤销令牌并阻止登录、播放与库可见性。
- 新增持久化播放历史表 `playbackactivity`，播放开始写入、进度/结束时更新 `playduration`。
- 实现 `POST /user_usage_stats/submit_custom_query`：将 EmbyHub 的 SQLite 风格只读 SQL 翻译为 PostgreSQL 查询并返回 `columns/results`。
- 实现 `GET /System/ActivityLog/Entries`：支持 `StartIndex/Limit/MinDate/HasUserId`，返回 Emby 风格活动日志 DTO。
- 更新 compose、`.env.example`、README、ENV_GUIDE 与部署文档，移除 `MEMBER_REGISTER`。

## 2026-12-22 — 运维控制台后台与文件管理主题

- 后台管理界面重做为「运维控制台风」：深色石板底 + 青绿强调色、分组侧栏、52px 顶栏与 10px 扁平面板，并同步修复配色、导航布局、组件表格与移动端溢出问题。
- 新增四个后台页面：系统监控仪表盘、播放中心、任务与日志中心、站点与会员设置。
- 新增管理员接口 `GET /admin/system`、`GET /admin/playback`、`GET /admin/tasks`、`GET/PUT /admin/site` 及对应单元测试。
- `/files/` 文件管理页切换为同一套运维控制台令牌，并与后台共享 `woniu4k-theme` 主题偏好。
- 文档新增 `docs/ops-console.md`。

## 2026-12-05 — 源码以 MIT 协议开源

- 新增 LICENSE（MIT），适用于本仓库源码。
- 源码构建版的 `internal/licensesdk` 改为空实现：不连接授权服务、不校验授权码、不读取机器标识。
- 新增 `compose.source.yaml`，用于从本仓库源码构建并部署，项目名和数据卷独立于官方镜像部署。
- README 说明官方预构建镜像不由本仓库构建，授权行为不变。
- 从公共仓库移除 `publish.sh`。

## 2026-09-13 — 客户端兼容与构建更新

- 修复 GitHub Runner 测试用户对 `/media` 夹具目录无写权限导致的流水线失败；仅在临时 CI 主机准备目录。
- 同步 iOS 表单登录、客户端服务端地址及缩略图兼容修复，并加入回归测试。
- 同步媒体目录访问范围、分页和管理接口修复。
- 将多语言 JSON 资源纳入二进制嵌入和 Docker 构建白名单。
- 保留 Linux x64（amd64）和 ARM64（aarch64）独立二进制、SHA256 校验与多架构镜像流水线。
- 保留授权地址环境变量覆盖及默认地址，补充默认地址和 TLS 配置测试。
- 加强部署环境文件、凭据和修复备份排除；发布内容不包含生产配置、密钥、证书、数据库或日志。

## 2026-09-13 — 初始发布

- 同步最新网关播放、错误日志及管理页面修复。
- 发布 Linux amd64（x64）和 arm64（aarch64）镜像，Compose 自动选择主机架构。
- 前端、Go 编译和运行环境分阶段构建；仅将二进制复制到运行镜像。
- CI 使用两个原生架构构建节点，完整数据库测试通过后才发布统一镜像标签。
- CI 同时导出两种架构的二进制和 SHA256 校验文件。
- 授权地址、密码及密钥通过 .env 注入，移除私有地址和证书；兼容授权服务器免费模式。
- 构建上下文采用白名单，提交检查排除密钥、真实公网 IP、数据库、备份和迭代产物。
- 用户完成首次配置后，可通过 `docker compose pull && docker compose up -d` 更新。
