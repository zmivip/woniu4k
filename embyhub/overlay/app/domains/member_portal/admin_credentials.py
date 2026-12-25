"""Admin-only 115 credential read and replacement with binding rollback."""
from contextlib import contextmanager
from datetime import date
import fcntl
import os
from pathlib import Path

from app.core.config import CONFIG_DIR
from app.domains.member_portal import qr115
from app.domains.member_portal.bindings import BindingStore
from app.domains.member_portal.emby_policy import read_member_policy, sync_member_policy, write_member_policy
from app.domains.member_portal.providers import validate_cookie
from app.domains.member_portal.storage import MemberStore
from app.domains.media_requests.media_request_dao import get_user_status_meta
from app.infra.clients.media_server_client import media_api


def _root():
    return Path(os.getenv("MEMBER_PORTAL_DATA", str(Path(CONFIG_DIR) / "member_portal")))


def _store():
    path = os.getenv("MEMBER_COOKIE_KEY_FILE")
    key = Path(path).read_bytes() if path else os.getenv("MEMBER_PORTAL_KEY", "").encode()
    if len(key) < 16:
        raise RuntimeError("MEMBER_PORTAL_KEY is not configured")
    return MemberStore(
        _root(),
        key,
        cookie_dir=os.getenv("MEMBER_COOKIE_DIR"),
        gy_dir=os.getenv("MEMBER_GY_DIR"),
    )


def _bindings():
    return BindingStore(_root())


def _member(name):
    try:
        return MemberStore.validate_name(name)
    except ValueError:
        raise ValueError("用户名不符合会员中心命名规则，无法管理 CK") from None


@contextmanager
def _member_lock(member):
    directory = _root() / "locks"
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd = os.open(directory / (member + ".lock"), os.O_CREAT | os.O_RDWR, 0o600)
    with os.fdopen(fd, "a+b") as stream:
        fcntl.flock(stream, fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(stream, fcntl.LOCK_UN)


def _active(user_id, policy):
    active = not policy.get("IsDisabled", False)
    row = get_user_status_meta(str(user_id))
    if row:
        active = active and not row["admin_disabled"]
        if row["expire_date"]:
            try:
                active = active and date.fromisoformat(row["expire_date"]) >= date.today()
            except ValueError:
                active = False
    return active


def read_cookie(name):
    member = _member(name)
    cookie = _store().load_cookie(member)
    record = _bindings().get(member)
    providers = record.get("providers", {})
    return {
        "member": member,
        "cookie": cookie,
        "bound": "115" in providers,
        "account": (providers.get("115") or {}).get("account", ""),
    }


def update_cookie(user_id, name, cookie):
    member = _member(name)
    cookie = cookie.strip()
    if not cookie:
        raise ValueError("CK 不能为空")
    if len(cookie) > 65536 or any(char in cookie for char in "\r\n\x00"):
        raise ValueError("CK 格式无效")
    validate_cookie(cookie)

    store = _store()
    bindings = _bindings()
    cookie_path = store._path(member)
    binding_path = bindings._path(member)
    with _member_lock(member):
        old_cookie = cookie_path.read_bytes() if cookie_path.exists() else None
        old_binding = binding_path.read_bytes() if binding_path.exists() else None
        old_policy = read_member_policy(media_api, str(user_id))
        try:
            qr115.invalidate(_root(), member)
            store.save_cookie(member, cookie)
            record = bindings.set_provider(member, "115", account="admin")
            active = _active(user_id, old_policy)
            sync_member_policy(
                media_api,
                str(user_id),
                has_115=True,
                has_guangya="guangya" in record.get("providers", {}),
                active=active,
            )
        except Exception:
            recovery_failed = False
            try:
                if old_cookie is None:
                    cookie_path.unlink(missing_ok=True)
                else:
                    MemberStore.atomic(cookie_path, old_cookie)
            except Exception:
                recovery_failed = True
            try:
                if old_binding is None:
                    binding_path.unlink(missing_ok=True)
                else:
                    MemberStore.atomic(binding_path, old_binding)
            except Exception:
                recovery_failed = True
            try:
                write_member_policy(media_api, str(user_id), old_policy)
            except Exception:
                recovery_failed = True
            if recovery_failed:
                raise RuntimeError("CK 修改失败，回滚未完全成功，请联系管理员") from None
            raise
        return {"member": member, "bound": True, "active": active}
