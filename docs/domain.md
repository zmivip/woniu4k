# 绑定域名（HTTPS 反向代理）

如需用域名替代 `http://服务器IP:端口`，推荐用 [Caddy](https://caddyserver.com/) 或宝塔面板（Nginx）做 HTTPS 反向代理，并自动申请 Let's Encrypt 证书。两种方式**二选一**，不要为同一域名同时配置。

以 `example.com` 为例，使用三个子域名分别暴露用户端、管理端和 Emby 兼容接口（各服务使用绝对路径，子域名比单域名多路径更稳妥）：

| 域名 | 反向代理到 | 用途 |
| --- | --- | --- |
| `user.example.com` | `127.0.0.1:10308` | EmbyHub 用户端（社区 / 求片 / 公告 / 统计 / 我的 → 网盘绑定） |
| `admin.example.com` | `127.0.0.1:10307` | EmbyHub 管理后台 |
| `emby.example.com` | `127.0.0.1:8097` | Emby 兼容 API 与 302 播放 |

## 1. DNS 解析

在域名服务商处添加三条 **A 记录**，记录值为服务器公网 IP：

| 主机记录 | 类型 | 记录值 |
| --- | --- | --- |
| `user` | A | `服务器公网IP` |
| `admin` | A | `服务器公网IP` |
| `emby` | A | `服务器公网IP` |

- 使用 Cloudflare 等 CDN 时，先把记录设为 **仅 DNS（灰云）**，让证书申请走 80 端口完成 HTTP-01 校验；证书签发成功后再按需开启代理。
- 等待解析生效：`dig +short user.example.com` 返回服务器公网 IP 即可继续。

## 2. 反向代理配置

### 2.1 Caddy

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

Caddy 自动监听 `443`、通过 `80` 端口完成 HTTP-01 验证并续期证书；需在云安全组 / 防火墙放行 `80` 和 `443`。

> **443 端口已被其他服务占用时**：可让 Caddy 改听 `:8443`（例如 `user.example.com:8443 { reverse_proxy 127.0.0.1:10308 }`，`http://` 块改为 `redir https://{host}:8443{uri} permanent`），80 端口仍用于 ACME 与跳转。此时浏览器、客户端及下文所有 URL 都需要带 `:8443`。更推荐把占用 443 的服务迁走，使用标准 443 端口。

### 2.2 宝塔面板（BT-Panel）

如果服务器已安装宝塔面板（自带 Nginx），可不用 Caddy，直接在宝塔中建站并反向代理。**不要在同一台服务器上让 Caddy 与宝塔同时监听 80 / 443。**

> 若此前已启用 Caddy，改用宝塔前先执行 `systemctl stop caddy && systemctl disable caddy` 并确认端口已释放；若 443 被其他服务占用，可在宝塔站点域名中显式指定端口（如 `user.example.com:8443`），此时访问 URL 需同步带 `:8443`。

三个子域名分别按以下步骤操作：

1. **DNS 解析**：按第 1 节添加 A 记录，等待生效。
2. **添加站点**：宝塔面板 → 网站 → 添加站点，域名填写子域名，PHP 版本选择「纯静态」，根目录使用默认或新建空目录。
3. **申请 SSL**：站点设置 → SSL → Let's Encrypt，勾选域名申请证书，并开启「强制 HTTPS」。
4. **添加反向代理**：站点设置 → 反向代理 → 添加反向代理，目标 URL 按用途填写：

| 域名 | 目标 URL | 说明 |
| --- | --- | --- |
| `user.example.com` | `http://127.0.0.1:10308` | 用户端 |
| `admin.example.com` | `http://127.0.0.1:10307` | 管理后台 |
| `emby.example.com` | `http://127.0.0.1:8097` | Emby 兼容 API / 302 播放 |

- 发送域名填 `$host`，缓存选择「关闭」。
- `emby.example.com` 需支持 WebSocket（Emby 客户端使用 `/embywebsocket`）并关闭缓冲：在站点「配置文件」中确认反向代理包含以下设置（宝塔默认通常已开启 WebSocket，可在代理设置中勾选或手动编辑）：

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

5. **放行端口**：在宝塔「安全」页面与云服务商安全组放行 `80`、`443`（或自定义端口）。
6. **更新应用公网地址**：按第 3 节把应用内的地址替换为宝塔站点绑定的域名；非标准端口需带端口。

宝塔注意事项：

- 宝塔面板自身端口（默认 `8888` 或随机安全入口端口）只用于面板管理，不是网站端口；建议限制面板来源 IP 或关闭公网入口。
- 域名开启 Cloudflare 等 CDN 代理时，申请证书前先改为「仅 DNS」或改用 DNS 验证。
- 同一域名不要在 Caddy 与宝塔 Nginx 中重复配置，避免端口冲突或证书续期失败。

## 3. 更新应用里的公网地址

域名可访问后，把原来的 `http://服务器IP:端口` 替换为域名。

### 3.1 woniu4k（`.env`）

```bash
PUBLIC_URL=https://emby.example.com
PUBLIC_STREAM_BASE=https://emby.example.com
PORTAL_URL=https://user.example.com/
# 容器内网地址保持不变
WEBHOOK_URL=http://embyhub:10307/api/v1/webhook?token=<WEBHOOK_TOKEN>
```

修改后重新启动使环境变量生效：镜像部署执行 `docker compose up -d`，源码部署执行 `docker compose -f compose.source.yaml up -d`。

### 3.2 EmbyHub（管理后台「系统设置 → 对外服务门户」）

- `EMBY 公网地址`：`https://emby.example.com`
- `用户社区公网地址`：`https://user.example.com`

等价于修改 `embyhub/config/config.json` 中的：

- `emby_public_url`：JSON 数组字符串，例如 `[{"name":"极速主线路","url":"https://emby.example.com","is_main":true}]`
- `user_portal_url`：`https://user.example.com`

> 直接改 `config.json` 前必须先 `docker stop embyhub`，改完再 `docker start embyhub`；容器运行中修改会被退出时的配置保存覆盖。通过管理后台页面修改则无需停容器。

### 3.3 Emby 客户端与播放

- 客户端服务器地址改为 `https://emby.example.com`
- 使用 `:8443` 等非标准端口时，以上所有 URL 统一补上端口
- `PUBLIC_STREAM_BASE` 决定签名播放地址的域名，修改后建议实际播放一次确认 302 正常

## 4. 验证

```bash
curl -I https://user.example.com         # 用户端：200 / 302
curl -I https://admin.example.com/login  # 管理后台：200
curl -I https://emby.example.com/        # 302 跳转到 PORTAL_URL
curl -s https://emby.example.com/health  # 健康检查
```

最后确认用户端登录、管理后台登录、Emby 客户端连接与播放 302 跳转均正常。

## 5. 注意事项

- **ICP 备案**：服务器位于中国大陆时，绑定 80 / 443 域名需先完成 ICP 备案；海外或港澳服务器一般无需备案。
- **CDN / Cloudflare 代理**：Emby 客户端使用 WebSocket（`/embywebsocket`），播放依赖 302 直连，开启代理时需允许 WebSocket 透传并关闭 API 响应缓存，否则可能无法播放或连接断开。
- **HTTPS 证书**：Caddy 自动续期；证书申请失败时优先检查 DNS 是否指向服务器、安全组是否放行 80 端口、域名是否开启了 CDN 代理。
- **安全建议**：不要长期用明文 HTTP 直接暴露管理后台（10307），建议通过 HTTPS 域名访问，必要时用防火墙限制来源 IP。
