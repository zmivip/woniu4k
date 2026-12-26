"""Member-center provider binding endpoints (115 / Guangya) for EmbyHub."""
import fcntl
import os
from contextlib import contextmanager
from datetime import date
from pathlib import Path

from fastapi import APIRouter, Request
from pydantic import BaseModel, Field

from app.core.config import CONFIG_DIR
from app.domains.member_portal import guangya_qr, qr115
from app.domains.member_portal.bindings import BindingStore
from app.domains.member_portal.emby_policy import (
    read_member_policy,
    sync_member_policy,
    write_member_policy,
)
from app.domains.member_portal.providers import validate_cookie
from app.domains.member_portal.storage import MemberStore
from app.infra.clients.media_server_client import media_api

router = APIRouter(prefix="/api/member")


def _member_root() -> Path:
    return Path(os.getenv("MEMBER_PORTAL_DATA", str(Path(CONFIG_DIR) / "member_portal")))


def _store() -> MemberStore:
    key_path = os.getenv("MEMBER_COOKIE_KEY_FILE")
    key = Path(key_path).read_bytes() if key_path else os.getenv("MEMBER_PORTAL_KEY", "").encode()
    if len(key) < 16:
        raise RuntimeError("MEMBER_PORTAL_KEY is not configured")
    return MemberStore(
        _member_root(),
        key,
        cookie_dir=os.getenv("MEMBER_COOKIE_DIR"),
        gy_dir=os.getenv("MEMBER_GY_DIR"),
    )


def _binding_store() -> BindingStore:
    return BindingStore(_member_root())


def _user(request: Request):
    user = request.session.get("req_user") or {}
    if not user.get("Id"):
        return None

    # Never trust stale session membership flags for provider writes.
    from app.domains.media_requests.media_request_dao import get_user_status_meta

    try:
        row = get_user_status_meta(str(user["Id"]))
        if row and (
            row["admin_disabled"] == 1
            or (row["expire_date"] and date.fromisoformat(row["expire_date"]) < date.today())
        ):
            return None
        response = media_api.get(f"/Users/{user['Id']}", timeout=5)
        if response.status_code != 200:
            return None
        actual = response.json()
        policy = actual.get("Policy", {})
        # Administrators may store provider bindings too (playback stays gated
        # by woniu4k's allow_admin_play switch); only disabled accounts and
        # identity mismatches are rejected here.
        if policy.get("IsDisabled") or actual.get("Name") != user.get("Name"):
            return None
    except Exception:
        return None
    return user


def _sync(user_id: str, bindings: dict, active: bool = True):
    providers = bindings.get("providers", {})
    return sync_member_policy(
        media_api,
        user_id,
        has_115="115" in providers,
        has_guangya="guangya" in providers,
        active=active,
    )


class BindingRecoveryError(RuntimeError):
    pass


@contextmanager
def _member_lock(member):
    MemberStore.validate_name(member)
    directory = _member_root() / "locks"
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd = os.open(directory / (member + ".lock"), os.O_CREAT | os.O_RDWR, 0o600)
    with os.fdopen(fd, "a+b") as stream:
        fcntl.flock(stream, fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(stream, fcntl.LOCK_UN)
    # Never unlink lock files: waiters must keep using the same inode.


@contextmanager
def _binding_transaction(request, member):
    with _member_lock(member):
        # Authentication must be refreshed after waiting for another worker.
        user = _user(request)
        if not user or str(user.get("Name")) != member:
            raise ValueError("请登录有效账号")
        store = _store()
        paths = (
            store._path(member),
            store.gy_dir / "users" / (member + ".json"),
            _binding_store()._path(member),
        )
        before = {path: path.read_bytes() if path.exists() else None for path in paths}
        old_policy = read_member_policy(media_api, str(user["Id"]))
        try:
            yield user
        except Exception:
            failures = []
            for path, payload in before.items():
                try:
                    if payload is None:
                        path.unlink(missing_ok=True)
                    else:
                        MemberStore.atomic(path, payload)
                except Exception:
                    failures.append("本地凭据或绑定记录")
            # A policy write can have succeeded even when its response/read-back failed.
            try:
                write_member_policy(media_api, str(user["Id"]), old_policy)
            except Exception:
                failures.append("Emby 权限")
            if failures:
                raise BindingRecoveryError(
                    "操作失败，恢复失败：" + "、".join(sorted(set(failures))) + "，请联系管理员核查"
                ) from None
            raise


class CookieModel(BaseModel):
    cookie: str


class ProviderModel(BaseModel):
    provider: str
    account: str = ""


@router.get("/bindings")
def get_bindings(request: Request):
    user = _user(request)
    if not user:
        return {"status": "error", "message": "请先登录"}
    record = _binding_store().get(str(user["Name"]))
    return {"status": "success", "data": {"providers": sorted(record["providers"])}}


@router.post("/115/cookie")
def bind_115_cookie(data: CookieModel, request: Request):
    user = _user(request)
    if not user:
        return {"status": "error", "message": "请先登录"}
    try:
        member = _store().validate_name(str(user["Name"]))
        with _binding_transaction(request, member) as user:
            qr115.invalidate(_member_root(), member)
            validate_cookie(data.cookie)
            _store().save_cookie(member, data.cookie)
            record = _binding_store().set_provider(member, "115", account="cookie")
            _sync(str(user["Id"]), record)
            return {"status": "success", "message": "115 已绑定"}
    except BindingRecoveryError as exc:
        return {"status": "error", "message": str(exc)}
    except ValueError as exc:
        return {"status": "error", "message": str(exc)}
    except Exception:
        return {"status": "error", "message": "115 绑定失败，权限未确认"}


@router.post("/unbind")
def unbind_provider(data: ProviderModel, request: Request):
    user = _user(request)
    if not user:
        return {"status": "error", "message": "请先登录"}
    if data.provider not in ("115", "guangya"):
        return {"status": "error", "message": "不支持的供应商"}
    try:
        member = _store().validate_name(str(user["Name"]))
        with _binding_transaction(request, member) as user:
            if data.provider == "115":
                qr115.invalidate(_member_root(), member)
            if data.provider == "guangya":
                guangya_qr.invalidate(_member_root(), member)
            _store().unbind(member, data.provider)
            record = _binding_store().remove_provider(member, data.provider)
            _sync(str(user["Id"]), record)
            return {"status": "success", "message": "已解绑并回收权限"}
    except BindingRecoveryError as exc:
        return {"status": "error", "message": str(exc)}
    except ValueError as exc:
        return {"status": "error", "message": str(exc)}
    except Exception:
        return {"status": "error", "message": "解绑失败，未确认权限状态"}


class QRModel(BaseModel):
    token: str = Field(min_length=1, max_length=256)


@router.post("/115/qr")
def create_qr(request: Request):
    user = _user(request)
    if not user:
        return {"status": "error", "message": "请登录有效账号"}
    try:
        member = _store().validate_name(str(user["Name"]))
        with _member_lock(member):
            user = _user(request)
            if not user or str(user.get("Name")) != member:
                raise ValueError("请登录有效账号")
            return {
                "status": "success",
                "data": qr115.start_qr(_member_root(), member, str(user["Id"])),
            }
    except ValueError as exc:
        return {"status": "error", "message": str(exc)}
    except Exception:
        return {"status": "error", "message": "生成二维码失败，请稍后重试"}


@router.post("/115/qr/status")
def check_qr(data: QRModel, request: Request):
    user = _user(request)
    if not user:
        return {"status": "error", "message": "请登录有效账号"}
    try:
        member = _store().validate_name(str(user["Name"]))
        with _binding_transaction(request, member) as user:
            status, cookie = qr115.poll_qr(_member_root(), member, str(user["Id"]), data.token)
            if cookie:
                validate_cookie(cookie)
                _store().save_cookie(member, cookie)
                record = _binding_store().set_provider(member, "115", account="qr")
                _sync(str(user["Id"]), record)
                qr115.consume(_member_root(), member, str(user["Id"]), data.token)
                status = "bound"
            return {"status": "success", "data": {"status": status, "bound": status == "bound"}}
    except BindingRecoveryError as exc:
        return {"status": "error", "message": str(exc)}
    except ValueError as exc:
        return {"status": "error", "message": str(exc)}
    except Exception:
        return {"status": "error", "message": "扫码状态暂未确认，请稍后重试"}


class GuangyaModel(BaseModel):
    credential: dict


@router.post("/guangya/credential")
def bind_guangya(data: GuangyaModel, request: Request):
    from app.domains.member_portal.guangya import save_guangya, validate_guangya

    user = _user(request)
    if not user:
        return {"status": "error", "message": "请登录有效账号"}
    try:
        member = _store().validate_name(str(user["Name"]))
        with _binding_transaction(request, member) as user:
            guangya_qr.invalidate(_member_root(), member)
            record = validate_guangya(data.credential)
            save_guangya(_member_root(), member, record, gy_dir=os.getenv("MEMBER_GY_DIR"))
            bindings = _binding_store().set_provider(member, "guangya", account="oauth")
            _sync(str(user["Id"]), bindings)
            return {"status": "success", "message": "光鸭已绑定"}
    except BindingRecoveryError as exc:
        return {"status": "error", "message": str(exc)}
    except ValueError as exc:
        return {"status": "error", "message": str(exc)}
    except Exception:
        return {"status": "error", "message": "光鸭绑定失败，权限未确认"}


@router.post("/guangya/qr")
def create_guangya_qr(request: Request):
    user = _user(request)
    if not user:
        return {"status": "error", "message": "请登录有效账号"}
    try:
        member = _store().validate_name(str(user["Name"]))
        with _member_lock(member):
            user = _user(request)
            if not user or str(user.get("Name")) != member:
                raise ValueError("请登录有效账号")
            data = guangya_qr.start_qr(_member_root(), member, str(user["Id"]))
            return {"status": "success", "data": data}
    except ValueError as exc:
        return {"status": "error", "message": str(exc)}
    except Exception:
        return {"status": "error", "message": "生成光鸭二维码失败，请稍后重试"}


@router.post("/guangya/qr/status")
def check_guangya_qr(data: QRModel, request: Request):
    from app.domains.member_portal.guangya import save_guangya, validate_guangya

    user = _user(request)
    if not user:
        return {"status": "error", "message": "请登录有效账号"}
    try:
        member = _store().validate_name(str(user["Name"]))
        with _binding_transaction(request, member) as user:
            status, credential = guangya_qr.poll_qr(
                _member_root(), member, str(user["Id"]), data.token
            )
            if credential:
                record = validate_guangya(credential)
                save_guangya(_member_root(), member, record, gy_dir=os.getenv("MEMBER_GY_DIR"))
                bindings = _binding_store().set_provider(member, "guangya", account="qr")
                _sync(str(user["Id"]), bindings)
                guangya_qr.consume(_member_root(), member, str(user["Id"]), data.token)
                status = "bound"
            return {"status": "success", "data": {"status": status, "bound": status == "bound"}}
    except BindingRecoveryError as exc:
        return {"status": "error", "message": str(exc), "retryable": True}
    except ValueError as exc:
        return {
            "status": "error",
            "message": str(exc),
            "retryable": "失效" not in str(exc) and "重新扫码" not in str(exc),
        }
    except Exception:
        return {
            "status": "error",
            "message": "绑定暂未确认，系统将自动重试；也可稍后再次扫码",
            "retryable": True,
        }
