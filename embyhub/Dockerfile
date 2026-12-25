# 自建 EmbyHub 镜像：官方 2.7 运行时 + 会员中心增量层
#
# 基于已部署的 abson2/embyhub:2.7 镜像叠加，不重装依赖、不重新编译上游代码：
#   - overlay/app/domains/member_portal/  115 / 光鸭 扫码绑定与管理员会员中心后端
#   - overlay/app/bootstrap/routes.py     注册 member_portal 路由
#   - overlay/app/bootstrap/user_portal.py 用户端白名单放行 /api/member/
#   - overlay/templates/request/member_bindings.html  「我的」页绑定卡片
#   - overlay/app/domains/users/*         管理员用户中心：绑定/会员状态、日志、CK、策略上限约束
#   - overlay/app/domains/media_requests/registration_router.py 注册接入会员策略
#   - overlay/templates/users.html        管理员用户列表：绑定徽标、日志/CK 弹窗
# 构建时把卡片 include 进「我的」页 tab_profile.html，并删除被覆盖模块的旧 .pyc。
#
# 会员凭据与 woniu4k 播放 sidecar 共用同一批文件（bindings / cookies / gy），
# 由 docker-compose.yml 挂载并注入 MEMBER_* 环境变量。
FROM abson2/embyhub:2.7

COPY overlay/app/ /workspace/app/
COPY overlay/templates/ /workspace/templates/

RUN rm -f /workspace/app/bootstrap/routes.pyc \
          /workspace/app/bootstrap/user_portal.pyc \
          /workspace/app/domains/users/manage_list_router.pyc \
          /workspace/app/domains/users/update_router.pyc \
          /workspace/app/domains/users/batch_router.pyc \
          /workspace/app/domains/users/library_update_router.pyc \
          /workspace/app/domains/users/library_visibility_router.pyc \
          /workspace/app/domains/media_requests/registration_router.pyc && \
    sed -i "1i {% include 'request/member_bindings.html' %}" /workspace/templates/request/tab_profile.html && \
    test -f /workspace/app/domains/member_portal/router.py && \
    test -f /workspace/app/domains/member_portal/lifecycle.py && \
    test -f /workspace/app/domains/users/user_logs.py && \
    grep -q '"/api/member/"' /workspace/app/bootstrap/user_portal.py && \
    grep -q 'member_portal.router' /workspace/app/bootstrap/routes.py && \
    grep -q 'member_bindings.html' /workspace/templates/request/tab_profile.html && \
    grep -q 'constrain_member_policy' /workspace/app/domains/users/manage_list_router.py && \
    grep -q 'ProviderBindings' /workspace/app/domains/users/manage_list_router.py && \
    grep -q '/api/manage/users/ck' /workspace/app/domains/users/manage_list_router.py && \
    grep -q 'user-ck-modal' /workspace/templates/users.html && \
    echo "member portal overlay verified"
