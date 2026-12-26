# go-playback（播放适配器完整源码）

本目录是 woniu4k 播放适配器 `playback/bin/playback` 的完整 Go 源码（19 个非测试 `.go` 文件 + `go.mod` / `go.sum`，全部 `package main`，约 2882 行；另有 9 个 `*_test.go`、31 个测试函数），与 GitHub Releases 发布的 `playback-linux-amd64` / `playback-linux-arm64` 二进制同源：

- 来源：`wn4k-playback-20261221.tar.gz` 中的 `opt/embypulse-member-release/go-playback/`。
- 适配器二进制不入库，由 `.github/workflows/release.yml` 在推送 `v*` 标签时用 Go 1.27.0 构建 `playback-linux-amd64` / `playback-linux-arm64` 并附 `SHA256SUMS` 上传到 GitHub Release（包含 `GY_STRM_HOSTS` / `P115_CARRIER_HOSTS` 白名单支持与忽略错误处理收敛）；历史上入库二进制（已移出仓库）的 sha256 为 `dc12b62735c136e3908619e2bbd5ba976787c162da7dabccbf0a39d3baf8e3eb`（更早为 `c4428ca8e9a8112286ae647b14921d7d78098b6b58ec057401cfb15bf7b57e3e`、`630e94be32b2366107d78685a7df7592305c640495a9d853fa87c80a66d0b32e`）。
- 源码不包含任何密钥或用户凭据：所有密钥/凭据均在运行时从 `KEY_FILE`、`COOKIE_KEY_FILE`、`MEMBER_AUTH_KEY_FILE` 指向的文件读取，这些文件仍被 `.gitignore` 排除，不入库。
- 包内另一份 `opt/emby-go/`（16 个 `.go` 的旧 `peripheral` 副本，缺少 `playback_bridge.go`、`playback_errors.go` 且与 5 个文件有差异）是历史遗留版本，未收录。

## 构建

`go.mod` 要求 **Go 1.27**，依赖全部为纯 Go（`modernc.org/sqlite` 等），无需 CGO 与系统 SQLite。二进制不再入库，可从 GitHub Releases 下载 `playback-linux-amd64` / `playback-linux-arm64`，或按下面命令自行构建：

```bash
cd go-playback

# Linux x86-64（对应 Release 资产 playback-linux-amd64）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w" -o ../playback/bin/playback .

# Linux ARM64（对应 Release 资产 playback-linux-arm64）
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags "-s -w" -o ../playback/bin/playback .
```

首次构建需联网下载依赖（`GOPROXY` 默认 `https://proxy.golang.org,direct`，国内可设 `GOPROXY=https://goproxy.cn,direct`）。仓库根目录的 `Dockerfile` 只构建主服务 `woniu4k`，不编译本目录；部署时直接把 `playback/bin/playback` bind mount 到 sidecar 容器。已在 Go 1.27.0 下验证 `linux/amd64` 与 `linux/arm64` 交叉编译均可通过（`-ldflags "-s -w"` 为可选裁剪，不加也可正常运行）。

单元测试（不需要数据库，不访问外部网络；使用 `httptest` 与临时目录）：

```bash
cd go-playback && go test -count=1 ./...
```

覆盖范围：光鸭/115 载体白名单与签名改写（`gy_front_test.go`、`front_test.go`，含混合响应的 115/光鸭换链改写、缓存命中后重新校验身份）；115 Cookie 加密绑定与历史快照（`binding_test.go`）；`legacyShareResolver` 解密 Cookie、调用 mock 上游与缓存（`legacy115_test.go`）；`p115` 处理器验签/模式/302/代理与上游失败（`p115_test.go`）；授权桥 `playbackBridgeFromEnv`、`bridgeMemberGate`、`memberGate`（`bridge_test.go`）；光鸭 `authorized` 验签与绑定代次缓存失效（`gy_auth_test.go`）；本地适配器路由 `localStreamResolver`（`stream_test.go`）；旧门户会话、注册登录与 `/bind/cookie` 绑定流程（`portal_test.go`）。

## 运行模式（`SERVICE_MODE`）

同一个二进制按 `SERVICE_MODE` 启动为不同 sidecar，监听 `LISTEN_ADDR`（默认 `127.0.0.1:19200`），统一提供 `/healthz`：

| 模式 | 容器 / 端口 | 作用 | 必填环境变量 |
| --- | --- | --- | --- |
| `front` | 主服务 woniu4k 内嵌等价改写逻辑（当前 compose 不单独启动此模式） | 改写 Emby 响应中的 115 / 光鸭 STRM 播放地址为带 HMAC 签名的公网地址，并处理播放跳转 | `KEY_FILE`、`EMBY_UPSTREAM`、`PUBLIC_STREAM_BASE` |
| `p115` | `woniu4k-p115` / `127.0.0.1:19410` | 校验 `sig` 与会员授权，解密 115 Cookie，向 `proapi.115.com` 换取 302 直链 | `KEY_FILE`、`COOKIE_DIR`、`COOKIE_KEY_FILE`、`MEMBER_AUTH_URL`、`MEMBER_AUTH_KEY_FILE` |
| `gy` | `woniu4k-gy` / `127.0.0.1:19420` | 校验光鸭签名/`exp`、`episodes.json` 白名单与会员授权，用光鸭 token 换取 302 直链 | `KEY_FILE`、`GY_DIR`、`MEMBER_AUTH_URL`、`MEMBER_AUTH_KEY_FILE` |
| `portal` | 旧版独立门户（当前 compose 未启用） | SQLite 简易门户 + 旧 Cookie 路由，与现有会员中心无关 | `KEY_FILE`、`PORTAL_DB`、`COOKIE_KEY_FILE` |

`MEMBER_AUTH_URL` 仅允许 `http://127.0.0.1/internal/member/authorize`（回环地址），授权桥由主服务内置提供，Bearer 密钥为 `MEMBER_AUTH_KEY_FILE`。

## 文件职责

| 文件 | 内容 |
| --- | --- |
| `main.go` | 入口：按 `SERVICE_MODE` 装配 handler、读取 `KEY_FILE`、启动 HTTP 服务 |
| `front.go`、`front_stream.go`、`front_gy_metadata.go`、`front_playback_observe.go`、`gy_front.go` | `front` 模式：Emby 响应改写、播放转发、光鸭元数据/STRM 白名单、播放观测 |
| `p115.go`、`legacy115.go`、`cookie_routes.go` | 115 直链解析、Cookie 校验与旧 Cookie 路由 |
| `gy.go` | 光鸭客户端（登录 token 刷新、分享校验、直链获取） |
| `playback_bridge.go`、`playback_errors.go` | 会员授权桥调用与 `bridgeMemberGate`、播放错误日志 |
| `binding.go`、`membership.go` | 115 凭据绑定与 Cookie 加解密（nonce + XOR + base64，与主服务 `member.go` 兼容） |
| `emby_admin.go`、`register.go` | Emby 管理接口辅助、注册相关处理 |
| `portal.go`、`portal_routes.go` | 旧 `portal` 模式页面与路由 |

## 修改前请注意

`front` 模式识别 STRM 载体主机使用白名单，默认值与既有 STRM 数据匹配，可用环境变量覆盖，无需改代码：

- `GY_STRM_HOSTS`（`gy_front.go` 的 `isGYURL`）：光鸭 STRM 载体主机，逗号分隔，端口固定 `19120`；`host` 仅允许 `/s`，`host/*` 额外允许 `/s/<路径>`（剧集载体）。默认 `172.17.0.1,101.42.104.195/*`（Docker 网桥适配器 + 历史兼容主机）；不在列表内的 host 不会被改写为签名地址，非法条目会被忽略。
- `P115_CARRIER_HOSTS`（`front_gy_metadata.go` 的 `isVerified115URL`）：除 `EMBY_UPSTREAM` 同源外额外允许的 115 STRM 来源（`host:port` 逗号分隔），默认 `172.17.0.1:9100,127.0.0.1:9100`。
- `gy.go`：固定访问 `https://api.guangyapan.com` 与 `https://account.guangyapan.com/v1/auth/token`。
- `cookie_routes.go`：固定访问 `https://passportapi.115.com/app/1.0/web/1.0/check/sso/`。

> 主服务 `woniu4k` 进程内的播放改写（`playback_front.go`）同样读取 `GY_STRM_HOSTS`，默认值相同；当前 compose 下实际生效的是主服务这一份。
