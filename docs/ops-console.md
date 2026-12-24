# 运维控制台（OPS Console）后台与文件管理主题

后台管理界面（`/` 登录后的 `body.admin-view`）自本版本起统一为「运维控制台风」：深色石板底 + 青绿强调色、等宽小号标签、52px 顶栏、216px 分组侧边栏、10px 圆角扁平面板。`/files/` 文件管理页（`file-ui`）使用同一套 `--ops-*` 令牌与明暗规则，并通过 `localStorage['woniu4k-theme']` 与后台同步主题。

## 1. 界面结构

- **顶栏**：汉堡按钮（<1000px 抽屉，≥1000px 固定侧栏）、实时日志、主题切换、用户菜单。
- **侧边栏分组**：
  - 总览：运维总览（`data-section=6`）、系统监控（`7`）、播放中心（`8`）
  - 内容：媒体库（`0`）、文件管理（`/files/`）、媒体库排序（`2`）
  - 任务：任务与日志（`9`）
  - 会员：用户（`1`）、站点与会员设置（`10`）、会员中心（`/member`）
  - 系统：媒体信息（`3`）、增强功能（`4`）、API 密钥（`5`）
- **主题实现**：`tools/admin-ui/ops-console.css` 以 `body.admin-view.admin-view` 复合选择器注入到 `woniu4k/web/index.html`，优先级整体高于旧 `fbz.css` 玻璃拟态规则；页面骨架与脚本由 `tools/admin-ui/ops_patch.py` 从 `ops_nav.js`、`ops_admin_section.js`、`ops_pages.js` 幂等注入。修改后需重新执行脚本并重建镜像（`index.html` 通过 Go `embed` 打进二进制）。

## 2. 新增后台接口（需管理员 Token）

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/admin/system` | 系统监控：CPU/内存/磁盘/数据库/进程/负载、条目/用户/媒体库计数、播放状态、会员与活动摘要、`ScanPaused`、站点信息、`ServerTime` |
| GET | `/admin/playback` | 播放中心：`LeaseSeconds=180` 内的活跃会话（含空闲秒数、租约剩余、状态 `playing/idle`）、最近续播记录（`resume_activity.updated` 纳秒归一为秒）、`Summary` 计数（活跃会话/播放中用户/续播/已看完/看到一半）、最近播放错误 |
| GET | `/admin/tasks` | 任务与日志中心：最近 80 条任务（含进度百分比、耗时、状态文本）、`Counts`、`Paused`、定时扫描计划 `Schedule`、最近 14 个备份文件、`BackupDir`、最近错误与保留策略说明 |
| GET/PUT | `/admin/site` | 站点与会员设置：读取 `ServerName/Notice/RegisterOpen/MemberCenter/RegisterEnv/PlaybackRewrite/PublicURL/DeviceLeaseSeconds/DataDir/BackupDir/Version/ServerId`；PUT 接收 `ServerName`（1–128 字符，禁 `\r\n\0<>`）、`Notice`（≤1000 rune，禁 NUL）、`RegisterOpen`（bool），事务写 `settings` 表的 `server_name`/`site_notice`/`member_register_open` |

`GET /admin/playback` 的活跃会话来自 `plays` 表 `updated > now-180` 的行；心跳超过 90 秒标记为 `idle`，超过 180 秒自动从活跃会话消失。`GET /admin/tasks` 过滤掉 `playback/login/proxy/redirect/warning` 类活动，只展示扫描、刷新、提取等后台作业。

## 3. 前端行为

- `adminSection(n)` 切换到 `7/8/9/10` 时懒加载对应页面；`systemMonitorPage/playbackCenterPage/taskCenterPage` 每 5 秒自动刷新一次（仅在当前可见、未打开 `#modal/#logs/#fm-picker` 且不在刷新中时重绘）。
- 站点与会员设置表单保存后调用 `loadServerName()` 并 toast「站点设置已保存」；`RegisterOpen` 在会员中心未启用或环境变量 `MEMBER_REGISTER=0` 时禁用开关并提示原因。
- 任务中心提供：打开实时日志、修改定时扫描计划（`scheduleDialog`）、立即全量刷新（`scanAllMedia`，二次确认）、暂停/恢复所有扫描与刷新任务（`/admin/scan`），暂停时页面顶部显示 `PAUSED` 横幅。
- 移动端（≤999px）：侧栏改为覆盖式抽屉，卡片/表格在卡片内部横向滚动，页面不产生横向溢出。

## 4. 验证

- 单测：`go test ./...`（含 `admin_ops_test.go` 的 `TestAdminSystemStatus`、`TestAdminPlaybackCenter`、`TestAdminTaskCenter`、`TestAdminSiteSettings`）。
- 端到端：`node tools/admin-ui/cdp_ops.mjs` 使用临时管理员登录，对暗/浅色与 390×844 移动端逐页采样计算样式与布局，并验证表单保存、暂停/恢复、日志弹窗及浏览页回归；输出 `tools/admin-ui/ops_verify.json` 与 `tools/admin-ui/shots/ops-*.png`。
- 主题关键值：暗色 `mainBg=rgb(7,11,16)`、`cardBg=rgb(14,22,32)`、`mainColor=rgb(230,238,246)`；浅色 `mainBg=rgb(238,242,246)`、`cardBg=rgb(255,255,255)`、`mainColor=rgb(16,32,47)`。
