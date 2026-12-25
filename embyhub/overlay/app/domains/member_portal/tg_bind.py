"""Telegram user-bot QR account binding (WN4K overlay).

Flow:
1. A Telegram user taps 「📷 扫码绑定」 (callback ``ub_menu_scanbind``) or sends
   ``/scanbind`` in a private chat with the user bot.
2. The bot creates a short-lived one-time token, renders a QR code pointing to
   the user portal binding page (``/api/requests/tgbind/<token>`` on 10308) and
   sends it as a photo.
3. The user scans the QR code, logs in with the Emby account to bind and
   confirms on the portal page.  The portal writes the binding through
   ``user_bot_binding_service.bind_user`` (same process as the bot polling
   thread, so the in-memory binding cache is refreshed immediately) and the
   bot notifies the Telegram user.

The module is imported from the overlay ``bootstrap/routes.py`` so the bot
dispatchers are wrapped at app start-up without touching upstream ``.pyc``
modules.
"""
import fcntl
import hashlib
import html
import io
import json
import logging
import os
import re
import secrets
import sys
import threading
import time
from pathlib import Path

from fastapi import APIRouter, Request
from fastapi.responses import HTMLResponse

from app.core.config import CONFIG_DIR
from app.domains.member_portal.storage import MemberStore

logger = logging.getLogger("uvicorn")
# /api/requests/ GET is anonymously readable (auth-gate public read prefix) so
# the scanned binding page opens before login; the confirm POST stays behind
# the auth gate and additionally validates the member session in _portal_user.
router = APIRouter(prefix="/api/requests")

TOKEN_TTL = 600
_TOKEN_RE = re.compile(r"^[A-Za-z0-9_-]{20,128}$")
_SCAN_COMMANDS = ("/scanbind", "/扫码绑定", "/qrbind", "/bindqr")
_BIND_COMMANDS = ("/bind", "/绑定")
_SCAN_CALLBACK = "ub_menu_scanbind"
_BIND_CALLBACK = "ub_menu_bind"
_BIND_PASSWORD_CALLBACK = "ub_menu_bind_password"

_hooks_installed = False
_hooks_lock = threading.Lock()
_last_request = {}
_last_request_lock = threading.Lock()
_internal_ctx = threading.local()

# Buttons that mark an inline keyboard as a bot navigation / main menu so the
# scan-bind entry can be added everywhere the bot shows a menu.
_MENU_CALLBACKS = (
    "ub_menu_profile",
    "ub_menu_unbind",
    "ub_menu_checkin",
    "ub_menu_points",
    "ub_menu_shop",
    "ub_menu_library",
    "ub_menu_server",
    "ub_menu_renew",
    "ub_menu_password",
    "ub_menu_request",
    "ub_menu_myrequests",
    "ub_menu_code",
    "ub_menu_register",
    "ub_menu_bind",
)
_SCAN_BIND_BUTTON = {"text": "📷 扫码绑定", "callback_data": _SCAN_CALLBACK}


def _raw_send(chat_id, text, reply_markup=None):
    """Send a bot message without injecting the extra scan-bind button."""
    from app.bot.user_bot import user_bot_telegram_service as ts

    prev = getattr(_internal_ctx, "skip_inject", False)
    _internal_ctx.skip_inject = True
    try:
        return ts.send(chat_id, text, reply_markup)
    finally:
        _internal_ctx.skip_inject = prev


def _raw_edit(chat_id, message_id, text, reply_markup=None):
    """Edit a bot message without injecting the extra scan-bind button."""
    from app.bot.user_bot import user_bot_telegram_service as ts

    prev = getattr(_internal_ctx, "skip_inject", False)
    _internal_ctx.skip_inject = True
    try:
        return ts.edit(chat_id, message_id, text, reply_markup)
    finally:
        _internal_ctx.skip_inject = prev


def _inject_scan_bind_button(reply_markup):
    """Add 「📷 扫码绑定」 to bot menu keyboards (idempotent, keeps layout)."""
    if not isinstance(reply_markup, dict):
        return reply_markup
    rows = reply_markup.get("inline_keyboard")
    if not isinstance(rows, list) or not rows:
        return reply_markup
    has_scan = False
    is_menu = False
    for row in rows:
        if not isinstance(row, list):
            continue
        for button in row:
            if not isinstance(button, dict):
                continue
            data = button.get("callback_data")
            if data == _SCAN_CALLBACK:
                has_scan = True
            elif data in _MENU_CALLBACKS:
                is_menu = True
            if data == "ub_back_menu" and "主菜单" in str(button.get("text") or ""):
                is_menu = True
    if has_scan or not is_menu:
        return reply_markup
    new_rows = [list(row) if isinstance(row, list) else row for row in rows]
    new_rows.insert(0, [dict(_SCAN_BIND_BUTTON)])
    new_markup = dict(reply_markup)
    new_markup["inline_keyboard"] = new_rows
    return new_markup


# --------------------------------------------------------------------------
# Token store (shared MEMBER_PORTAL_DATA volume, hashed token file names)
# --------------------------------------------------------------------------

def _token_dir() -> Path:
    root = Path(os.getenv("MEMBER_PORTAL_DATA", str(Path(CONFIG_DIR) / "member_portal")))
    return root / "tg_bind"


def _token_hash(token: str) -> str:
    return hashlib.sha256(token.encode("utf-8")).hexdigest()


def _token_path(token: str) -> Path:
    return _token_dir() / (_token_hash(token) + ".json")


def _write_record(record: dict) -> None:
    path = _token_dir() / (record["token_hash"] + ".json")
    MemberStore.atomic(path, json.dumps(record, ensure_ascii=False).encode("utf-8"))


def _read_record(path: Path) -> dict:
    data = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(data, dict) or not data.get("tg_user_id"):
        raise ValueError("Invalid token record")
    return data


def _purge_expired(now: float) -> None:
    directory = _token_dir()
    if not directory.exists():
        return
    cutoff = now - 86400
    for path in directory.glob("*.json"):
        try:
            record = _read_record(path)
            expires = float(record.get("expires") or 0)
            used_at = float(record.get("used_at") or 0)
            if expires < cutoff or (record.get("used") and used_at and used_at < cutoff):
                path.unlink(missing_ok=True)
        except Exception:
            try:
                if path.stat().st_mtime < cutoff:
                    path.unlink(missing_ok=True)
            except Exception:
                pass


def _drop_tokens_for_user(tg_user_id: str) -> None:
    directory = _token_dir()
    if not directory.exists():
        return
    for path in directory.glob("*.json"):
        try:
            record = _read_record(path)
            if str(record.get("tg_user_id")) == tg_user_id and not record.get("used"):
                path.unlink(missing_ok=True)
        except Exception:
            continue


def _portal_base_url() -> str:
    override = (os.getenv("TGBIND_PUBLIC_BASE") or "").strip().rstrip("/")
    if override:
        return override
    try:
        from app.infra.config.request_portal_settings import get_user_portal_url

        url = (get_user_portal_url() or "").strip().rstrip("/")
        if url:
            return url
    except Exception:
        pass
    try:
        from app.infra.config.user_bot_settings import get_user_bot_portal_url

        url = (get_user_bot_portal_url() or "").strip().rstrip("/")
        if url:
            return url
    except Exception:
        pass
    return "http://127.0.0.1:10308"


def _qr_png(text: str) -> bytes:
    import qrcode

    qr = qrcode.QRCode(
        error_correction=qrcode.constants.ERROR_CORRECT_M,
        box_size=10,
        border=2,
    )
    qr.add_data(text)
    qr.make(fit=True)
    image = qr.make_image(fill_color="black", back_color="white")
    buffer = io.BytesIO()
    image.save(buffer, format="PNG")
    return buffer.getvalue()


def create_token(tg_user_id, chat_id, tg_username="", tg_display_name="") -> dict:
    tg_user_id = str(tg_user_id)
    now = time.time()
    _purge_expired(now)
    _drop_tokens_for_user(tg_user_id)
    token = secrets.token_urlsafe(32)
    record = {
        "token_hash": _token_hash(token),
        "tg_user_id": tg_user_id,
        "chat_id": chat_id,
        "tg_username": (tg_username or "")[:64],
        "tg_display_name": (tg_display_name or "")[:128],
        "created": now,
        "expires": now + TOKEN_TTL,
        "used": False,
    }
    _write_record(record)
    url = f"{_portal_base_url()}/api/requests/tgbind/{token}"
    return {
        "token": token,
        "url": url,
        "png": _qr_png(url),
        "expires_in": TOKEN_TTL,
        "tg_user_id": tg_user_id,
    }


def load_token(token: str) -> dict:
    if not token or not _TOKEN_RE.match(token):
        raise ValueError("二维码无效，请在 Telegram 机器人中重新获取")
    path = _token_path(token)
    try:
        record = _read_record(path)
    except FileNotFoundError:
        raise ValueError("二维码已失效，请在 Telegram 机器人中重新获取") from None
    except Exception:
        raise ValueError("二维码数据异常，请在 Telegram 机器人中重新获取") from None
    if record.get("token_hash") != _token_hash(token):
        raise ValueError("二维码无效，请在 Telegram 机器人中重新获取")
    if record.get("used"):
        raise ValueError("二维码已使用，请在 Telegram 机器人中重新获取")
    if float(record.get("expires") or 0) <= time.time():
        raise ValueError("二维码已过期，请在 Telegram 机器人中重新获取")
    return record


def bind_info(token: str) -> dict:
    record = load_token(token)
    return {
        "tg_user_id": record["tg_user_id"],
        "tg_username": record.get("tg_username") or "",
        "tg_display_name": record.get("tg_display_name") or "Telegram 用户",
        "expires_in": max(0, int(float(record["expires"]) - time.time())),
    }


def _lock_for(token: str):
    directory = _token_dir()
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd = os.open(directory / (_token_hash(token) + ".lock"), os.O_CREAT | os.O_RDWR, 0o600)
    return os.fdopen(fd, "a+b")


def confirm_bind(token: str, emby_user_id: str, emby_username: str) -> dict:
    from app.bot.user_bot import user_bot_binding_service as binding_service

    emby_user_id = str(emby_user_id)
    emby_username = str(emby_username)
    with _lock_for(token) as lock_stream:
        fcntl.flock(lock_stream, fcntl.LOCK_EX)
        try:
            record = load_token(token)
            tg_user_id = str(record["tg_user_id"])
            tg_username = record.get("tg_username") or ""
            tg_display_name = record.get("tg_display_name") or ""

            try:
                if binding_service.is_blacklisted(tg_user_id):
                    raise ValueError("该 Telegram 用户已被限制绑定，请联系管理员")
            except ValueError:
                raise
            except Exception:
                pass

            existing = None
            try:
                existing = binding_service.get_binding(tg_user_id)
            except Exception:
                existing = None
            if existing and str(existing.get("emby_user_id")) != emby_user_id:
                raise ValueError(
                    "该 Telegram 用户已绑定其他 Emby 账号（"
                    + str(existing.get("emby_username") or "未知账号")
                    + "），请先在机器人中发送 /unbind 解绑后再试"
                )

            try:
                binding_service.bind_user(
                    tg_user_id,
                    emby_user_id,
                    emby_username,
                    "",
                    tg_username,
                    tg_display_name,
                )
            except Exception as exc:
                logger.warning("[tgbind] bind_user 调用异常: %s", exc)

            # bind_user swallows internal errors; verify the persisted binding and
            # fall back to the DAO directly if needed.
            got = None
            try:
                got = binding_service.get_binding(tg_user_id)
            except Exception:
                got = None
            if not got or str(got.get("emby_user_id")) != emby_user_id:
                from app.domains.users import user_bot_dao

                user_bot_dao.bind_user(
                    tg_user_id,
                    emby_user_id,
                    emby_username,
                    "",
                    tg_username,
                    tg_display_name,
                )
                try:
                    cache = binding_service._binding_cache_provider()
                    cache_lock = binding_service._cache_lock_provider()
                    with cache_lock:
                        cache.pop(tg_user_id, None)
                    got = binding_service.get_binding(tg_user_id)
                except Exception:
                    got = None
                if not got or str(got.get("emby_user_id")) != emby_user_id:
                    raise RuntimeError("绑定写入失败")

            now = time.time()
            record.update(
                {
                    "used": True,
                    "used_at": now,
                    "emby_user_id": emby_user_id,
                    "emby_username": emby_username,
                }
            )
            _write_record(record)
            return record
        finally:
            fcntl.flock(lock_stream, fcntl.LOCK_UN)


# --------------------------------------------------------------------------
# Portal endpoints (allowed by user portal whitelist via /api/member/)
# --------------------------------------------------------------------------

def _portal_user(request: Request):
    try:
        from app.domains.member_portal.router import _user

        return _user(request)
    except Exception:
        return None


@router.get("/tgbind/{token}", response_class=HTMLResponse)
def tgbind_page(token: str, request: Request):
    from app.core.config import templates

    page_error = ""
    try:
        bind_info(token)
    except ValueError as exc:
        page_error = str(exc)
    return templates.TemplateResponse(
        request,
        "tgbind.html",
        {"request": request, "token": token, "page_error": page_error},
    )


@router.get("/tgbind/{token}/info")
def tgbind_info(token: str, request: Request):
    try:
        record = load_token(token)
    except ValueError as exc:
        return {"status": "error", "message": str(exc)}
    data = {
        "logged_in": False,
        "tg": {
            "display_name": record.get("tg_display_name") or "Telegram 用户",
            "username": record.get("tg_username") or "",
        },
        "expires_in": max(0, int(float(record["expires"]) - time.time())),
    }
    user = _portal_user(request)
    if user:
        data["logged_in"] = True
        data["emby"] = {"id": str(user.get("Id")), "name": str(user.get("Name"))}
        try:
            from app.bot.user_bot import user_bot_binding_service as binding_service

            existing = binding_service.get_binding(record["tg_user_id"])
            if existing:
                data["existing"] = {
                    "emby_username": existing.get("emby_username") or "",
                    "same": str(existing.get("emby_user_id")) == str(user.get("Id")),
                }
        except Exception:
            pass
    return {"status": "success", "data": data}


@router.post("/tgbind/{token}/confirm")
def tgbind_confirm(token: str, request: Request):
    user = _portal_user(request)
    if not user:
        return {"status": "error", "message": "请先登录要绑定的 Emby 账号", "login_required": True}
    try:
        record = confirm_bind(token, str(user["Id"]), str(user["Name"]))
    except ValueError as exc:
        return {"status": "error", "message": str(exc)}
    except Exception as exc:
        logger.warning("[tgbind] 绑定失败: %s", exc)
        return {"status": "error", "message": "绑定失败，请稍后重试或联系管理员"}
    threading.Thread(
        target=_notify_bound,
        args=(record,),
        daemon=True,
        name="tgbind-notify",
    ).start()
    return {
        "status": "success",
        "message": "绑定成功",
        "data": {
            "emby_username": record.get("emby_username") or str(user["Name"]),
            "tg_display_name": record.get("tg_display_name") or "Telegram 用户",
            "tg_username": record.get("tg_username") or "",
        },
    }


# --------------------------------------------------------------------------
# Bot notifications and hooks
# --------------------------------------------------------------------------

def _tg_fields(from_user: dict):
    from_user = from_user or {}
    tg_user_id = from_user.get("id")
    tg_username = from_user.get("username") or ""
    first_name = from_user.get("first_name") or ""
    last_name = from_user.get("last_name") or ""
    display = (first_name + (" " + last_name if last_name else "")).strip() or "用户"
    return tg_user_id, tg_username, display


def _notify_bound(record: dict) -> None:
    try:
        from app.bot.user_bot import user_bot_binding_service as binding_service
        from app.bot.user_bot import user_bot_menu_service, user_bot_telegram_service

        chat_id = record.get("chat_id")
        if chat_id is None:
            return
        binding = None
        try:
            binding = binding_service.get_binding(record["tg_user_id"])
        except Exception:
            binding = None
        username = html.escape(str(record.get("emby_username") or ""))
        text = (
            "✅ <b>扫码绑定成功！</b>\n\n"
            f"👤 Emby 账号：<b>{username}</b>\n\n"
            "发送 /menu 打开主菜单"
        )
        markup = user_bot_menu_service.main_menu_keyboard(binding)
        _raw_send(chat_id, text, markup)
    except Exception as exc:
        logger.warning("[tgbind] 通知 Telegram 绑定结果失败: %s", exc)


def _scan_bind_text(tg_display_name: str, tg_username: str) -> str:
    display = html.escape(tg_display_name or "用户")
    handle = (" @" + html.escape(tg_username)) if tg_username else ""
    return (
        "📷 <b>扫码绑定账号</b>\n\n"
        "请用手机扫描二维码，登录你要绑定的 Emby 账号并点击确认。\n\n"
        f"👤 将绑定到 Telegram：<b>{display}</b>{handle}\n"
        f"⏳ 二维码 {TOKEN_TTL // 60} 分钟内有效，仅可使用一次。\n"
        "⚠️ 请勿将二维码转发给他人"
    )


def _start_scan_bind(chat_id, tg_user_id, tg_username, tg_display_name, edit_msg_id=None) -> None:
    from app.bot.user_bot import user_bot_binding_service as binding_service
    from app.bot.user_bot import user_bot_telegram_service

    tg_user_id_str = str(tg_user_id)
    try:
        if binding_service.is_blacklisted(tg_user_id_str):
            _raw_send(
                chat_id, "🚫 你已被限制使用本机器人，无法绑定账号。如需帮助请联系管理员。"
            )
            return
    except Exception:
        pass

    existing = None
    try:
        existing = binding_service.get_binding(tg_user_id_str)
    except Exception:
        existing = None
    if existing:
        name = html.escape(str(existing.get("emby_username") or "未知账号"))
        text = (
            f"⚠️ 当前已绑定 Emby 账号 <b>{name}</b>。\n\n"
            "如需更换绑定，请先发送 /unbind 解绑后再扫码绑定。"
        )
        markup = {
            "inline_keyboard": [
                [{"text": "🔓 解绑账号", "callback_data": "ub_menu_unbind"}],
                [{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}],
            ]
        }
        if edit_msg_id is not None:
            _raw_edit(chat_id, edit_msg_id, text, markup)
        else:
            _raw_send(chat_id, text, markup)
        return

    now = time.time()
    with _last_request_lock:
        last = _last_request.get(tg_user_id_str, 0)
        if now - last < 2:
            return
        _last_request[tg_user_id_str] = now

    try:
        created = create_token(tg_user_id_str, chat_id, tg_username, tg_display_name)
    except Exception as exc:
        logger.warning("[tgbind] 生成绑定二维码失败: %s", exc)
        _raw_send(chat_id, "❌ 生成绑定二维码失败，请稍后重试。")
        return

    url = created["url"]
    caption = _scan_bind_text(tg_display_name, tg_username)
    markup = {
        "inline_keyboard": [
            [{"text": "🔗 无法扫码？在浏览器打开", "url": url}],
            [{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}],
        ]
    }

    sent = False
    try:
        from app.bot.user_bot.user_bot_service import get_user_bot_token

        token = (get_user_bot_token() or "").strip()
        if token:
            from app.infra.clients.telegram_client import telegram_client
            from app.utils.proxy_helper import get_safe_proxies

            response = telegram_client.send_photo(
                token,
                data={
                    "chat_id": chat_id,
                    "caption": caption,
                    "parse_mode": "HTML",
                    "reply_markup": json.dumps(markup, ensure_ascii=False),
                },
                files={"photo": ("wn4k-tgbind.png", created["png"], "image/png")},
                proxies=get_safe_proxies(),
                timeout=15,
            )
            if response is not None and getattr(response, "status_code", 0) == 200:
                try:
                    sent = bool((response.json() or {}).get("ok"))
                except Exception:
                    sent = False
    except Exception as exc:
        logger.warning("[tgbind] 发送二维码图片失败，回退为文字链接: %s", exc)

    if not sent:
        _raw_send(
            chat_id,
            caption + f"\n\n🔗 打开绑定页面：\n{url}",
            markup,
        )

    if edit_msg_id is not None:
        try:
            _raw_edit(
                chat_id,
                edit_msg_id,
                "📷 <b>扫码绑定</b>\n\n已发送绑定二维码，请扫描上方图片并在手机上确认。",
                {"inline_keyboard": [[{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}]]},
            )
        except Exception:
            pass


def _bind_choice_markup() -> dict:
    return {
        "inline_keyboard": [
            [{"text": "📷 扫码绑定（推荐）", "callback_data": _SCAN_CALLBACK}],
            [{"text": "⌨️ 用户名密码绑定", "callback_data": _BIND_PASSWORD_CALLBACK}],
            [{"text": "🔙 返回", "callback_data": "ub_back_menu"}],
        ]
    }


def _handle_bind_callback(cq: dict) -> bool:
    from app.bot.user_bot import user_bot_telegram_service

    cq_id = str((cq or {}).get("id") or "")
    if cq_id:
        try:
            user_bot_telegram_service.tg_api("answerCallbackQuery", {"callback_query_id": cq_id})
        except Exception:
            pass

    data = str((cq or {}).get("data") or "")
    message = (cq or {}).get("message") or {}
    chat = message.get("chat") or {}
    chat_id = chat.get("id")
    msg_id = message.get("message_id")
    tg_user_id, tg_username, display = _tg_fields((cq or {}).get("from") or {})
    if chat_id is None or tg_user_id is None:
        return True

    if data == _BIND_CALLBACK:
        text = (
            "📝 <b>绑定账号</b>\n\n请选择绑定方式：\n\n"
            "📷 <b>扫码绑定</b>（推荐）\n用手机扫描二维码并登录 Emby 账号确认即可\n\n"
            "⌨️ <b>用户名密码绑定</b>\n发送 <code>/bind 用户名 密码</code>"
        )
        try:
            _raw_edit(chat_id, msg_id, text, _bind_choice_markup())
        except Exception:
            pass
        return True

    if data == _BIND_PASSWORD_CALLBACK:
        text = (
            "📝 <b>绑定账号</b>\n\n请发送命令（用户名和密码用空格隔开）：\n"
            "<code>/bind 用户名 密码</code>\n\n⚠️ 密码仅用于验证身份，不会被存储"
        )
        markup = {"inline_keyboard": [[{"text": "🔙 返回", "callback_data": "ub_back_menu"}]]}
        try:
            _raw_edit(chat_id, msg_id, text, markup)
        except Exception:
            pass
        return True

    _start_scan_bind(chat_id, tg_user_id, tg_username, display, edit_msg_id=msg_id)
    return True


def _handle_message(msg: dict, original_handler) -> bool:
    try:
        text = str((msg or {}).get("text") or "").strip()
        if not text.startswith("/"):
            return original_handler(msg)
        chat = (msg or {}).get("chat") or {}
        chat_type = chat.get("type") or "private"
        chat_id = chat.get("id")
        tg_user_id, tg_username, display = _tg_fields((msg or {}).get("from") or {})
        parts = text.split()
        command = parts[0].split("@", 1)[0].lower()

        if command in _SCAN_COMMANDS:
            if chat_type != "private":
                try:
                    _raw_send(chat_id, "🔒 请私聊机器人发送 /scanbind 进行扫码绑定。")
                except Exception:
                    pass
                return True
            if tg_user_id is None or chat_id is None:
                return True
            _start_scan_bind(chat_id, tg_user_id, tg_username, display)
            return True

        if command in _BIND_COMMANDS and len(parts) == 1:
            if chat_type != "private":
                return original_handler(msg)
            if tg_user_id is None or chat_id is None:
                return True

            try:
                _raw_send(
                    chat_id,
                    "📝 <b>绑定账号</b>\n\n请选择绑定方式：",
                    _bind_choice_markup(),
                )
            except Exception:
                pass
            return True
    except Exception as exc:
        logger.warning("[tgbind] 拦截消息处理失败，交回原处理器: %s", exc)
    return original_handler(msg)


def install_bot_hooks() -> None:
    """Wrap the user-bot dispatchers and menu without modifying upstream pyc files."""
    global _hooks_installed
    with _hooks_lock:
        if _hooks_installed:
            return
        try:
            from app.bot.user_bot import (
                user_bot_callback_dispatcher_service,
                user_bot_menu_service,
                user_bot_message_dispatcher_service,
                user_bot_telegram_service,
            )
            import app.bot.user_bot.user_bot_service  # noqa: F401  (wires dependency providers)
        except Exception as exc:
            logger.warning("[tgbind] 用户机器人模块不可用，跳过扫码绑定钩子: %s", exc)
            return

        # Inject 「📷 扫码绑定」 into every bot navigation keyboard (main menu,
        # /start, /help, profile, checkin, points, shop, requests, ...).
        original_send = user_bot_telegram_service.send
        if not getattr(original_send, "__wn4k_scan_bind__", False):

            def send(chat_id, text, reply_markup=None, _original=original_send):
                if not getattr(_internal_ctx, "skip_inject", False):
                    reply_markup = _inject_scan_bind_button(reply_markup)
                return _original(chat_id, text, reply_markup)

            send.__wn4k_scan_bind__ = True
            user_bot_telegram_service.send = send

        original_edit = user_bot_telegram_service.edit
        if not getattr(original_edit, "__wn4k_scan_bind__", False):

            def edit(chat_id, message_id, text, reply_markup=None, _original=original_edit):
                if not getattr(_internal_ctx, "skip_inject", False):
                    reply_markup = _inject_scan_bind_button(reply_markup)
                return _original(chat_id, message_id, text, reply_markup)

            edit.__wn4k_scan_bind__ = True
            user_bot_telegram_service.edit = edit

        original_reply = getattr(user_bot_telegram_service, "reply", None)
        if callable(original_reply) and not getattr(original_reply, "__wn4k_scan_bind__", False):

            def reply(chat_id, text, reply_markup=None, msg_id=None, _original=original_reply):
                if not getattr(_internal_ctx, "skip_inject", False):
                    reply_markup = _inject_scan_bind_button(reply_markup)
                return _original(chat_id, text, reply_markup, msg_id)

            reply.__wn4k_scan_bind__ = True
            user_bot_telegram_service.reply = reply

        original_menu = user_bot_menu_service.main_menu_keyboard
        if not getattr(original_menu, "__wn4k_scan_bind__", False):

            def main_menu_keyboard(binding=None, _original=original_menu):
                keyboard = _original(binding)
                try:
                    if not binding and isinstance(keyboard, dict):
                        rows = keyboard.get("inline_keyboard")
                        if isinstance(rows, list) and not any(
                            isinstance(row, list)
                            and any(
                                isinstance(button, dict)
                                and button.get("callback_data") == _SCAN_CALLBACK
                                for button in row
                            )
                            for row in rows
                        ):
                            rows.insert(
                                0,
                                [{"text": "📷 扫码绑定", "callback_data": _SCAN_CALLBACK}],
                            )
                except Exception:
                    pass
                return keyboard

            main_menu_keyboard.__wn4k_scan_bind__ = True
            user_bot_menu_service.main_menu_keyboard = main_menu_keyboard

        original_callback = user_bot_callback_dispatcher_service.handle_callback
        if not getattr(original_callback, "__wn4k_scan_bind__", False):

            def handle_callback(cq, _original=original_callback):
                try:
                    data = str((cq or {}).get("data") or "")
                except Exception:
                    data = ""
                if data in (_SCAN_CALLBACK, _BIND_CALLBACK, _BIND_PASSWORD_CALLBACK):
                    try:
                        return _handle_bind_callback(cq)
                    except Exception as exc:
                        logger.warning("[tgbind] 处理绑定回调失败: %s", exc)
                        return True
                return _original(cq)

            handle_callback.__wn4k_scan_bind__ = True
            user_bot_callback_dispatcher_service.handle_callback = handle_callback

        original_message = user_bot_message_dispatcher_service.handle_message
        if not getattr(original_message, "__wn4k_scan_bind__", False):

            def handle_message(msg, _original=original_message):
                return _handle_message(msg, _original)

            handle_message.__wn4k_scan_bind__ = True
            user_bot_message_dispatcher_service.handle_message = handle_message

        # Providers captured at import time point to the original menu function;
        # rebind every loaded user-bot module to the wrapped menu.
        for name, module in list(sys.modules.items()):
            if not name.startswith("app.bot.user_bot") or module is None:
                continue
            if hasattr(module, "_main_menu_keyboard_provider"):
                try:
                    setattr(
                        module,
                        "_main_menu_keyboard_provider",
                        lambda: user_bot_menu_service.main_menu_keyboard,
                    )
                except Exception:
                    pass

        _hooks_installed = True
        logger.info("[tgbind] 用户机器人扫码绑定钩子已安装")
