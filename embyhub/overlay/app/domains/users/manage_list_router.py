import datetime

from fastapi import APIRouter, Request, Response
from pydantic import BaseModel

from app.core.rate_limiter import get_client_ip
from app.core.security_utils import safe_error_message
from app.domains.member_portal.admin_credentials import read_cookie, update_cookie
from app.domains.member_portal.lifecycle import constrain_member_policy
from app.domains.member_portal.admin_status import binding_statuses
from app.domains.member_portal.provider_membership import clear_cache, membership_statuses
from app.domains.users import public_service as user_service
from app.domains.users import user_bot_dao, user_dao
from app.domains.users.auth import is_admin_user
from app.domains.users.user_logs import get_user_logs
from app.infra.db.audit_dao import create_user_audit_log
from app.infra.clients.media_server_client import media_api
from app.infra.config.media_server_settings import get_media_server_public_host


router = APIRouter()

_media_api_provider = lambda: media_api
_user_dao_provider = lambda: user_dao
_user_bot_dao_provider = lambda: user_bot_dao
_user_service_provider = lambda: user_service
_is_admin_user_provider = lambda: is_admin_user
_public_host_provider = lambda: get_media_server_public_host()
_safe_error_message_provider = lambda: safe_error_message
_datetime_provider = lambda: datetime
_check_expired_users_provider = None


def set_dependency_providers(
    *,
    media_api_provider=None,
    user_dao_provider=None,
    user_bot_dao_provider=None,
    user_service_provider=None,
    is_admin_user_provider=None,
    public_host_provider=None,
    safe_error_message_provider=None,
    datetime_provider=None,
    check_expired_users_provider=None,
):
    global _media_api_provider
    global _user_dao_provider
    global _user_bot_dao_provider
    global _user_service_provider
    global _is_admin_user_provider
    global _public_host_provider
    global _safe_error_message_provider
    global _datetime_provider
    global _check_expired_users_provider

    if media_api_provider is not None:
        _media_api_provider = media_api_provider
    if user_dao_provider is not None:
        _user_dao_provider = user_dao_provider
    if user_bot_dao_provider is not None:
        _user_bot_dao_provider = user_bot_dao_provider
    if user_service_provider is not None:
        _user_service_provider = user_service_provider
    if is_admin_user_provider is not None:
        _is_admin_user_provider = is_admin_user_provider
    if public_host_provider is not None:
        _public_host_provider = public_host_provider
    if safe_error_message_provider is not None:
        _safe_error_message_provider = safe_error_message_provider
    if datetime_provider is not None:
        _datetime_provider = datetime_provider
    if check_expired_users_provider is not None:
        _check_expired_users_provider = check_expired_users_provider


def check_expired_users():
    """检查过期用户并自动禁用(标记为过期禁用,非管理员禁用)"""
    try:
        dao = _user_dao_provider()
        media = _media_api_provider()
        dt = _datetime_provider()

        rows = dao.list_users_with_expire_date_for_check()
        if not rows: return
        now_str = dt.datetime.now().strftime("%Y-%m-%d")
        for row in rows:
            if row['expire_date'] < now_str:
                uid = row['user_id']
                try:
                    u_res = media.get(f"/Users/{uid}", timeout=5)
                    if u_res.status_code == 200:
                        user = u_res.json()
                        policy = user.get('Policy', {})
                        if (not policy.get('IsDisabled', False) or policy.get('EnableAllFolders', True)
                                or policy.get('EnabledFolders')):
                            policy['IsDisabled'] = True
                            policy = constrain_member_policy(media, uid, user, policy)
                            response = media.post(f"/Users/{uid}/Policy", json=policy)
                            if response.status_code not in (200, 204):
                                raise RuntimeError('Emby policy update failed')
                            # 标记为过期禁用(非管理员禁用)
                            try:
                                dao.set_user_admin_disabled(uid, False)
                            except Exception: pass
                except Exception as e: pass
    except Exception as e: pass


@router.get("/api/manage/users")
def api_manage_users(request: Request, refresh: bool = False):
    # 🔒 安全检查：必须管理员
    if not _is_admin_user_provider()(request): return {"status": "error", "message": "需要管理员权限"}

    if _check_expired_users_provider is None:
        check_expired_users()
    else:
        _check_expired_users_provider()()

    # 如果请求强制刷新,清除缓存
    service = _user_service_provider()
    if refresh:
        service.invalidate_emby_users_cache()

    public_host = _public_host_provider()
    if public_host.endswith('/'): public_host = public_host[:-1]

    try:
        # 🔥 使用缓存的用户列表
        emby_users = service.get_emby_users_cached()
        if emby_users is None:
            return {"status": "error", "message": "媒体服务器无法连接"}
        meta_rows = _user_dao_provider().list_all_user_meta()
        meta_map = {r['user_id']: dict(r) for r in meta_rows} if meta_rows else {}

        # 查询 TG 绑定关系 (emby_user_id -> tg_user_id)
        tg_bindings = {}
        try:
            rows = _user_bot_dao_provider().list_emby_tg_user_bindings()
            tg_bindings = {row["emby_user_id"]: row["tg_user_id"] for row in rows if row["emby_user_id"]}
        except:
            pass

        provider_statuses = binding_statuses(emby_users)
        try:
            memberships = membership_statuses(emby_users, provider_statuses, refresh=refresh)
        except Exception:
            memberships = {}
        final_list = []
        for u in emby_users:
            uid = u['Id']
            meta = meta_map.get(uid, {})
            policy = u.get('Policy', {})
            remark = meta.get('remark', '')

            # 检查是否置顶(备注以 [PINNED] 开头)
            is_pinned = remark.startswith('[PINNED]') if remark else False
            # 显示时移除 [PINNED] 标记
            display_remark = remark[8:] if is_pinned else remark

            final_list.append({
                "ProviderBindings": provider_statuses[str(uid)],
                "ProviderMembership": memberships.get(str(uid), {}),
                "Id": uid, "Name": u['Name'], "LastLoginDate": u.get('LastLoginDate'),
                "IsDisabled": policy.get('IsDisabled', False), "IsAdmin": policy.get('IsAdministrator', False),
                "AdminDisabled": bool(meta.get('admin_disabled', 0)),  # 管理员禁用标记
                "ExpireDate": meta.get('expire_date'), "Note": meta.get('note'), "PrimaryImageTag": u.get('PrimaryImageTag'),
                "EnableAllFolders": policy.get('EnableAllFolders', True),
                "EnabledFolders": policy.get('EnabledFolders', []), "ExcludedSubFolders": policy.get('ExcludedSubFolders', []),
                "EnableDownloading": policy.get('EnableContentDownloading', True),
                "EnableVideoTranscoding": policy.get('EnableVideoPlaybackTranscoding', True),
                "EnableAudioTranscoding": policy.get('EnableAudioPlaybackTranscoding', True),
                "MaxParentalRating": policy.get('MaxParentalRating'),
                "MaxConcurrent": meta.get('max_concurrent'),
                "IsVIP": bool(meta.get('is_vip', 0)),
                "Remark": display_remark,
                "Pinned": is_pinned,  # 置顶标记
                "AllowRoutes": meta.get('allow_routes', ''),
                "BlockRoutes": meta.get('block_routes', ''),
                "TgUserId": tg_bindings.get(uid),  # TG 用户 ID
                # 🔥 求片权限
                "req_free": meta.get('req_free', 0),
                "req_free_count": meta.get('req_free_count', -1),
                # 🔥 用户标签
                "tags": meta.get('tags', '')
            })
        return {"status": "success", "data": final_list, "emby_url": public_host}
    except Exception as e: return {"status": "error", "message": _safe_error_message_provider()(e)}


@router.get("/api/manage/users/membership")
def api_manage_users_membership(request: Request):
    if not _is_admin_user_provider()(request): return {"status": "error", "message": "需要管理员权限"}
    try:
        emby_users = _user_service_provider().get_emby_users_cached()
        if emby_users is None:
            return {"status": "error", "message": "媒体服务器无法连接"}
        provider_statuses = binding_statuses(emby_users)
        return {"status": "success", "data": membership_statuses(emby_users, provider_statuses)}
    except Exception as e:
        return {"status": "error", "message": _safe_error_message_provider()(e)}


@router.get("/api/manage/users/logs")
def api_manage_users_logs(request: Request, user_id: str = ""):
    if not _is_admin_user_provider()(request): return {"status": "error", "message": "需要管理员权限"}
    user_id = user_id.strip()
    if not user_id:
        return {"status": "error", "message": "缺少用户 ID"}
    try:
        users = _user_service_provider().get_emby_users_cached() or []
        user = next((item for item in users if str(item.get("Id")) == user_id), None)
        if user is None:
            return {"status": "error", "message": "用户不存在"}
        return {"status": "success", "data": get_user_logs(user_id, str(user.get("Name", "")))}
    except Exception as e:
        return {"status": "error", "message": _safe_error_message_provider()(e)}


def _user_by_id(user_id):
    users = _user_service_provider().get_emby_users_cached() or []
    return next((item for item in users if str(item.get("Id")) == str(user_id)), None)


def _audit_ck(request, action, user, details):
    admin = request.session.get("user", {})
    try:
        create_user_audit_log(
            admin_id=str(admin.get("id") or admin.get("Id") or ""),
            admin_name=str(admin.get("name") or admin.get("Name") or admin.get("username") or "管理员"),
            action=action,
            target_user_id=str(user.get("Id", "")),
            target_user_name=str(user.get("Name", "")),
            details=details,
            ip_address=get_client_ip(request),
            created_at=datetime.datetime.now().isoformat(),
        )
    except Exception:
        pass


class UserCKModel(BaseModel):
    user_id: str
    cookie: str


@router.get("/api/manage/users/ck")
def api_manage_user_ck(request: Request, response: Response, user_id: str = ""):
    if not _is_admin_user_provider()(request): return {"status": "error", "message": "需要管理员权限"}
    user = _user_by_id(user_id.strip())
    if user is None:
        return {"status": "error", "message": "用户不存在"}
    try:
        data = read_cookie(str(user.get("Name", "")))
        data["user_id"] = str(user.get("Id", ""))
        _audit_ck(request, "查看用户CK", user, "查看 115 CK")
        response.headers["Cache-Control"] = "no-store"
        return {"status": "success", "data": data}
    except ValueError as e:
        return {"status": "error", "message": str(e)}
    except Exception:
        return {"status": "error", "message": "读取 CK 失败"}


@router.post("/api/manage/users/ck")
def api_update_user_ck(data: UserCKModel, request: Request, response: Response):
    if not _is_admin_user_provider()(request): return {"status": "error", "message": "需要管理员权限"}
    user = _user_by_id(data.user_id.strip())
    if user is None:
        return {"status": "error", "message": "用户不存在"}
    try:
        result = update_cookie(str(user.get("Id", "")), str(user.get("Name", "")), data.cookie)
        clear_cache()
        _audit_ck(request, "修改用户CK", user, "更新 115 CK")
        response.headers["Cache-Control"] = "no-store"
        return {"status": "success", "message": "CK 已更新", "data": result}
    except ValueError as e:
        return {"status": "error", "message": str(e)}
    except Exception:
        return {"status": "error", "message": "CK 更新失败，请检查 CK 或 Emby 权限"}
