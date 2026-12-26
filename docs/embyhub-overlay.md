# EmbyHub 自建镜像与 overlay 说明

`embyhub/Dockerfile` 基于官方 `abson2/embyhub:2.7` 镜像叠加，不重装依赖、不重编译上游代码。官方镜像里的 `app/` 只发布 `.pyc`（无 `.py` 源码），模板与静态资源为原文件，因此 overlay 分三类：

| 类型 | 位置 | 说明 |
| --- | --- | --- |
| **新增模块**（低耦合） | `overlay/app/domains/member_portal/` | 115 / 光鸭绑定、二维码、策略同步、通知机器人钩子、管理端会员状态与生命周期；上游无同名模块，只通过 `routes.py` 注册 |
| **整文件覆盖**（需随上游升级核对） | `overlay/app/bootstrap/routes.py`、`user_portal.py`、`overlay/app/domains/system/views.py`、`overlay/app/domains/users/{manage_list,update,batch,library_update,library_visibility}_router.py`、`overlay/app/domains/media_requests/registration_router.py`、`overlay/templates/users.html` | 官方只提供 `.pyc`，无法做行级补丁，只能提供同名 `.py` 覆盖；构建时删除同名 `.pyc` 防止旧字节码生效 |
| **构建期补丁**（低耦合） | `Dockerfile` 的 `sed` / `overlay/tools/patch_bot_template.py` | 对官方模板做 WN4K 品牌替换、把 `request/member_bindings.html` include 进 `request/tab_profile.html`、修复 `bot.html` 敏感字段回填；不再整文件覆盖 `layout.html` / `login.html` |

## 覆盖文件清单

- `app/bootstrap/routes.py`：注册 `member_portal.router`，并调用 `netdisk_bind` / `welcome_status` / `notify_bot_hooks` / `notify_bot_admin_tools` 的 `install_bot_hooks`。
- `app/bootstrap/user_portal.py`：用户端白名单放行 `/api/member/`。
- `app/domains/users/*`：管理员用户中心增量（绑定/会员徽标、日志、CK 弹窗接口、会员策略上限约束）。
- `app/domains/media_requests/registration_router.py`：注册时接入会员策略。
- `app/domains/system/views.py`：403 页与 PWA manifest 的 WN4K 品牌。
- `templates/users.html`：用户列表绑定徽标、日志/CK 弹窗。

## 模板与静态资源

- `overlay/templates/request/member_bindings.html`：新增「我的 → 网盘绑定」卡片，构建时被 include 到上游 `tab_profile.html` 首行。
- `overlay/static/img/{logo-app.png,favicon.png,logo-app-2.png}`：WN4K 品牌图。
- `layout.html`、`login.html` 以及管理端 / 用户端其它模板的 WN4K 品牌文字、logo 版本号全部由 `Dockerfile` 的 `sed` 在上游原文件上完成；构建末尾的 `grep` 断言会检查替换结果。

## 升级上游 EmbyHub 时的核对步骤

1. 修改 `embyhub/Dockerfile` 的 `FROM` 标签，重新构建：`cd /opt/woniu4k/embyhub && docker compose build`。
2. 构建阶段自带断言，任一项失败会直接报错：
   - 被覆盖模块的 `.pyc` 已删除且 `.py` 存在；
   - `routes.py` 含 `member_portal.router` 与四个 `install_bot_hooks` 调用；
   - `user_portal.py` 含 `"/api/member/"`；
   - `manage_list_router.py` 含 `constrain_member_policy` / `ProviderBindings` / `/api/manage/users/ck`；
   - `users.html` 含 `user-ck-modal`，`tab_profile.html` 含 `member_bindings.html`；
   - 管理端与用户端模板中不再出现 `EmbyHub` 品牌文字。
3. 若断言失败，按报错定位到对应的 `overlay/` 文件，与上游新版本对齐后再构建。
4. 启动后验证：`docker ps` 中 `embyhub` healthy，`:10307/login` 与 `:10308/` 返回 200，`/api/member/bindings` 可用。
5. 回滚：`docker tag woniu4k-embyhub:2.7 woniu4k-embyhub:rollback` 后重新 `up -d`。
