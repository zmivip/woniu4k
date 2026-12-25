"""115 / Guangya netdisk QR binding for the Telegram user bot (WN4K overlay).

The bot drives the exact same member-portal binding endpoints used by the web
「我的 → 网盘绑定」 card (``member_portal.router``: ``create_qr`` / ``check_qr`` and
``create_guangya_qr`` / ``check_guangya_qr`` / ``unbind_provider``) through a
synthetic request whose session carries the TG-bound Emby user (``req_user``).
That keeps the existing member lock, credential encryption, binding rollback and
Emby library policy sync untouched.

Flow:
1. A bound bot user opens 「☁️ 网盘绑定管理」 in the main menu and taps
   「📷 扫码绑定115」 / 「📷 扫码绑定光鸭」.
2. The bot asks the portal backend for a QR code and sends it as a photo.
3. A background thread polls the portal status endpoint; on success the portal
   writes the encrypted credential + binding record, syncs Emby library policy,
   and the bot notifies the Telegram user with the refreshed main menu.
"""
import base64
import html
import json
import logging
import threading
import time

from app.domains.member_portal import router as member_router

logger = logging.getLogger("uvicorn")

CB_PANEL = "ub_menu_netdisk"
CB_MANUAL115 = "ub_menu_manual115"
CB_MANUALGY = "ub_menu_manualgy"
CB_BIND115 = "ub_menu_bind115"
CB_BINDGY = "ub_menu_bindgy"
CB_UNBIND115 = "ub_menu_unbind115"
CB_UNBINDGY = "ub_menu_unbindgy"
CB_UNBIND115_YES = "ub_unbind115_yes"
CB_UNBINDGY_YES = "ub_unbindgy_yes"
CB_MY_REQUESTS = "ub_menu_myrequests"

_PROVIDERS = {
    "115": {
        "label": "115 网盘",
        "short": "115",
        "bind_cb": CB_BIND115,
        "unbind_cb": CB_UNBIND115,
        "unbind_yes_cb": CB_UNBIND115_YES,
    },
    "guangya": {
        "label": "光鸭网盘",
        "short": "光鸭",
        "bind_cb": CB_BINDGY,
        "unbind_cb": CB_UNBINDGY,
        "unbind_yes_cb": CB_UNBINDGY_YES,
    },
}

_CALLBACKS = {
    CB_PANEL,
    CB_MANUAL115,
    CB_MANUALGY,
    CB_BIND115,
    CB_BINDGY,
    CB_UNBIND115,
    CB_UNBINDGY,
    CB_UNBIND115_YES,
    CB_UNBINDGY_YES,
}

_hooks_installed = False
_hooks_lock = threading.Lock()
_pollers = {}
_pollers_lock = threading.Lock()
_pending = {}
_pending_lock = threading.Lock()
_MANUAL_TIMEOUT = 300


class _BotRequest:
    """Minimal Request stand-in accepted by member_portal.router helpers."""

    def __init__(self, emby_user_id, emby_name):
        self.session = {"req_user": {"Id": str(emby_user_id), "Name": str(emby_name)}}


def _menu_rows():
    return [
        [
            {"text": "☁️ 网盘绑定管理", "callback_data": CB_PANEL},
        ],
    ]


def _tg_fields(from_user: dict):
    from_user = from_user or {}
    return from_user.get("id"), from_user.get("username") or ""


def _get_binding(tg_user_id):
    from app.bot.user_bot import user_bot_binding_service as binding_service

    try:
        binding = binding_service.get_binding(str(tg_user_id))
    except Exception:
        binding = None
    if not binding:
        return None
    emby_user_id = binding.get("emby_user_id")
    emby_username = binding.get("emby_username")
    if not emby_user_id or not emby_username:
        return None
    return {"id": str(emby_user_id), "name": str(emby_username)}


def _menu_binding(binding: dict) -> dict:
    return {"emby_user_id": binding["id"], "emby_username": binding["name"]}


def _answer_callback(cq_id: str) -> None:
    if not cq_id:
        return
    try:
        from app.bot.user_bot import user_bot_telegram_service

        user_bot_telegram_service.tg_api("answerCallbackQuery", {"callback_query_id": cq_id})
    except Exception:
        pass


def _bound_providers(req) -> list:
    try:
        res = member_router.get_bindings(req)
        if isinstance(res, dict) and res.get("status") == "success":
            providers = (res.get("data") or {}).get("providers") or []
            return [str(p) for p in providers]
    except Exception:
        pass
    return []


def _decode_data_url(image) -> bytes:
    if isinstance(image, str) and image.startswith("data:") and "," in image:
        try:
            return base64.b64decode(image.split(",", 1)[1])
        except Exception:
            return b""
    return b""


def _send_qr_photo(chat_id, png: bytes, caption: str, markup: dict) -> bool:
    if not png:
        return False
    try:
        from app.bot.user_bot.user_bot_service import get_user_bot_token

        token = (get_user_bot_token() or "").strip()
        if not token:
            return False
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
            files={"photo": ("wn4k-netdisk-qr.png", png, "image/png")},
            proxies=get_safe_proxies(),
            timeout=15,
        )
        if response is not None and getattr(response, "status_code", 0) == 200:
            try:
                return bool((response.json() or {}).get("ok"))
            except Exception:
                return False
    except Exception as exc:
        logger.warning("[netdisk] 发送网盘二维码图片失败: %s", exc)
    return False


def _qr_caption(provider: str, binding: dict, already_bound: bool, expires: int) -> str:
    info = _PROVIDERS[provider]
    name = html.escape(binding["name"])
    minutes = max(1, int(expires) // 60)
    if provider == "115":
        text = (
            "📷 <b>扫码绑定 115 网盘</b>\n\n"
            "请使用 <b>115 App</b> 扫描二维码，并在手机上确认登录。\n\n"
            f"👤 Emby 账号：<b>{name}</b>\n"
            f"⏳ 二维码 {minutes} 分钟内有效，仅可使用一次。\n"
            "⚠️ 请使用你自己的 115 账号扫码；相同设备类型的新登录可能使旧会话失效。"
        )
    else:
        text = (
            "📷 <b>扫码绑定光鸭网盘</b>\n\n"
            "请用手机扫描二维码，并在光鸭官方页面登录确认授权。\n\n"
            f"👤 Emby 账号：<b>{name}</b>\n"
            f"⏳ 二维码 {minutes} 分钟内有效。"
        )
    if already_bound:
        text += f"\n\nℹ️ 当前已绑定{info['label']}，本次扫码成功后将覆盖旧授权。"
    return text


def _notify_success(chat_id, provider: str, binding: dict) -> None:
    try:
        from app.bot.user_bot import user_bot_menu_service, user_bot_telegram_service

        info = _PROVIDERS[provider]
        name = html.escape(binding["name"])
        text = (
            f"✅ <b>{info['label']}绑定成功！</b>\n\n"
            f"👤 Emby 账号：<b>{name}</b>\n\n"
            "片库权限已自动同步。\n发送 /menu 打开主菜单"
        )
        markup = user_bot_menu_service.main_menu_keyboard(_menu_binding(binding))
        user_bot_telegram_service.send(chat_id, text, markup)
    except Exception as exc:
        logger.warning("[netdisk] 通知网盘绑定成功失败: %s", exc)


def _notify_failure(chat_id, provider: str, message: str) -> None:
    try:
        from app.bot.user_bot import user_bot_telegram_service

        info = _PROVIDERS[provider]
        text = f"❌ <b>{info['label']}绑定失败</b>\n\n{html.escape(str(message or '请稍后重试'))}"
        markup = {
            "inline_keyboard": [
                [{"text": f"📷 重新扫码绑定{info['short']}", "callback_data": info["bind_cb"]}],
                [{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}],
            ]
        }
        user_bot_telegram_service.send(chat_id, text, markup)
    except Exception as exc:
        logger.warning("[netdisk] 通知网盘绑定失败消息异常: %s", exc)


def _stop_poller(user_key: str, provider: str) -> None:
    with _pollers_lock:
        event = _pollers.pop((user_key, provider), None)
    if event is not None:
        event.set()


def _start_poller(user_key, provider, chat_id, binding, token, interval, expires) -> None:
    stop = threading.Event()
    with _pollers_lock:
        old = _pollers.pop((user_key, provider), None)
        _pollers[(user_key, provider)] = stop
    if old is not None:
        old.set()
    thread = threading.Thread(
        target=_poll_loop,
        args=(stop, user_key, provider, chat_id, dict(binding), token, float(interval), int(expires)),
        daemon=True,
        name=f"netdisk-bind-{provider}",
    )
    thread.start()


def _finish_poller(stop, user_key, provider) -> None:
    with _pollers_lock:
        if _pollers.get((user_key, provider)) is stop:
            _pollers.pop((user_key, provider), None)


def _poll_loop(stop, user_key, provider, chat_id, binding, token, interval, expires) -> None:
    deadline = time.time() + max(30, expires)
    req = _BotRequest(binding["id"], binding["name"])
    if provider == "115":
        check = lambda tok: member_router.check_qr(member_router.QRModel(token=tok), req)
    else:
        check = lambda tok: member_router.check_guangya_qr(member_router.QRModel(token=tok), req)
    wait = max(2.0, interval)
    while not stop.is_set() and time.time() < deadline:
        try:
            res = check(token)
        except Exception as exc:
            logger.warning("[netdisk] 轮询%s绑定状态异常: %s", provider, exc)
            res = {"status": "error", "message": "绑定暂未确认，请稍后重试", "retryable": True}
        if isinstance(res, dict) and res.get("status") == "success":
            data = res.get("data") or {}
            if data.get("bound"):
                _finish_poller(stop, user_key, provider)
                _notify_success(chat_id, provider, binding)
                return
        else:
            msg = str((res or {}).get("message") or "绑定失败，请稍后重试")
            retryable = (res or {}).get("retryable")
            if provider == "115":
                # check_qr only returns transient "扫码状态暂未确认，请稍后重试";
                # expiry / cancel / invalid cookie are terminal ValueError results.
                retryable = bool(retryable) or "暂未确认" in msg
            if not retryable:
                _finish_poller(stop, user_key, provider)
                _notify_failure(chat_id, provider, msg)
                return
        if stop.wait(wait):
            return
    if not stop.is_set():
        _finish_poller(stop, user_key, provider)
        _notify_failure(chat_id, provider, "二维码已过期，请重新点击「扫码绑定」获取新的二维码。")


def _edit_or_send(chat_id, msg_id, text, markup):
    from app.bot.user_bot import user_bot_telegram_service

    try:
        if msg_id is not None:
            user_bot_telegram_service.edit(chat_id, msg_id, text, markup)
        else:
            user_bot_telegram_service.send(chat_id, text, markup)
    except Exception:
        try:
            user_bot_telegram_service.send(chat_id, text, markup)
        except Exception:
            pass


def _start_bind(chat_id, tg_user_id, msg_id, provider: str) -> None:
    from app.bot.user_bot import user_bot_telegram_service

    info = _PROVIDERS[provider]
    binding = _get_binding(tg_user_id)
    if not binding:
        _edit_or_send(
            chat_id,
            msg_id,
            "❌ 请先绑定 Emby 账号后再绑定网盘。",
            {
                "inline_keyboard": [
                    [{"text": "📝 绑定账号", "callback_data": "ub_menu_bind"}],
                    [{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}],
                ]
            },
        )
        return

    req = _BotRequest(binding["id"], binding["name"])
    already_bound = provider in _bound_providers(req)
    _stop_poller(str(tg_user_id), provider)

    try:
        if provider == "115":
            res = member_router.create_qr(req)
        else:
            res = member_router.create_guangya_qr(req)
    except Exception as exc:
        logger.warning("[netdisk] 生成%s二维码异常: %s", provider, exc)
        res = {"status": "error", "message": "生成二维码失败，请稍后重试"}

    if not isinstance(res, dict) or res.get("status") != "success":
        message = str((res or {}).get("message") or "生成二维码失败，请稍后重试")
        _edit_or_send(
            chat_id,
            msg_id,
            f"❌ <b>扫码绑定{info['label']}</b>\n\n{html.escape(message)}",
            {
                "inline_keyboard": [
                    [{"text": f"📷 重新尝试绑定{info['short']}", "callback_data": info["bind_cb"]}],
                    [{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}],
                ]
            },
        )
        return

    data = res.get("data") or {}
    token = str(data.get("token") or "")
    png = _decode_data_url(data.get("image"))
    expires = int(data.get("expires_in") or 300)
    interval = max(3, int(data.get("interval") or 3))
    caption = _qr_caption(provider, binding, already_bound, expires)

    rows = []
    auth_url = data.get("authorization_url")
    if provider == "guangya" and auth_url:
        rows.append([{"text": "🔗 打开光鸭授权页面", "url": auth_url}])
    if already_bound:
        rows.append([{"text": f"🔓 解绑{info['label']}", "callback_data": info["unbind_cb"]}])
    rows.append([{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}])
    markup = {"inline_keyboard": rows}

    sent = _send_qr_photo(chat_id, png, caption, markup)
    if not sent:
        fallback = caption + "\n\n（二维码图片发送失败，请稍后重新点击按钮，或前往网页用户中心「我的 → 网盘绑定」操作。）"
        if provider == "guangya" and auth_url:
            fallback += f"\n🔗 {auth_url}"
        try:
            user_bot_telegram_service.send(chat_id, fallback, markup)
        except Exception:
            pass

    _edit_or_send(
        chat_id,
        msg_id,
        f"📷 <b>扫码绑定{info['label']}</b>\n\n已发送绑定二维码，请在手机上扫码确认。",
        {"inline_keyboard": [[{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}]]},
    )

    if token:
        _start_poller(str(tg_user_id), provider, chat_id, binding, token, interval, expires)


def _unbind_confirm(chat_id, msg_id, provider: str) -> None:
    info = _PROVIDERS[provider]
    text = (
        f"⚠️ <b>确认解绑{info['label']}？</b>\n\n"
        "解绑后将删除该网盘的授权凭据，并回收对应的片库播放权限。"
    )
    markup = {
        "inline_keyboard": [
            [{"text": "✅ 确认解绑", "callback_data": info["unbind_yes_cb"]}],
            [{"text": "❌ 取消", "callback_data": "ub_back_menu"}],
        ]
    }
    _edit_or_send(chat_id, msg_id, text, markup)


def _unbind_do(chat_id, tg_user_id, msg_id, provider: str) -> None:
    from app.bot.user_bot import user_bot_menu_service

    info = _PROVIDERS[provider]
    binding = _get_binding(tg_user_id)
    if not binding:
        _edit_or_send(
            chat_id,
            msg_id,
            "❌ 请先绑定 Emby 账号。",
            {"inline_keyboard": [[{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}]]},
        )
        return
    _stop_poller(str(tg_user_id), provider)
    req = _BotRequest(binding["id"], binding["name"])
    try:
        res = member_router.unbind_provider(member_router.ProviderModel(provider=provider), req)
    except Exception as exc:
        logger.warning("[netdisk] 解绑%s异常: %s", provider, exc)
        res = {"status": "error", "message": "解绑失败，请稍后重试"}

    if isinstance(res, dict) and res.get("status") == "success":
        text = f"✅ <b>{info['label']}已解绑</b>\n\n{html.escape(str(res.get('message') or '已解绑并回收权限'))}"
    else:
        text = f"❌ <b>{info['label']}解绑失败</b>\n\n{html.escape(str((res or {}).get('message') or '解绑失败，请稍后重试'))}"
    try:
        markup = user_bot_menu_service.main_menu_keyboard(_menu_binding(binding))
    except Exception:
        markup = {"inline_keyboard": [[{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}]]}
    _edit_or_send(chat_id, msg_id, text, markup)


def _show_panel(chat_id, tg_user_id, msg_id) -> None:
    binding = _get_binding(tg_user_id)
    if not binding:
        _edit_or_send(
            chat_id,
            msg_id,
            "❌ 请先绑定 Emby 账号后再管理网盘。",
            {
                "inline_keyboard": [
                    [{"text": "📝 绑定账号", "callback_data": "ub_menu_bind"}],
                    [{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}],
                ]
            },
        )
        return
    req = _BotRequest(binding["id"], binding["name"])
    providers = _bound_providers(req)

    def mark(provider):
        return "✅ 已绑定" if provider in providers else "未绑定"

    text = (
        "☁️ <b>网盘绑定管理</b>\n\n"
        f"👤 Emby 账号：<b>{html.escape(binding['name'])}</b>\n"
        f"• 115 网盘：{mark('115')}\n"
        f"• 光鸭网盘：{mark('guangya')}\n\n"
        "请选择需要操作的功能："
    )
    rows = [
        [
            {"text": "📷 扫码绑定115", "callback_data": CB_BIND115},
            {"text": "📷 扫码绑定光鸭", "callback_data": CB_BINDGY},
        ],
        [
            {"text": "⌨️ 手动绑定115", "callback_data": CB_MANUAL115},
            {"text": "⌨️ 手动绑定光鸭", "callback_data": CB_MANUALGY},
        ],
    ]
    unbind_row = []
    if "115" in providers:
        unbind_row.append({"text": "🔓 解绑115", "callback_data": CB_UNBIND115})
    if "guangya" in providers:
        unbind_row.append({"text": "🔓 解绑光鸭", "callback_data": CB_UNBINDGY})
    if unbind_row:
        rows.append(unbind_row)
    rows.append([{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}])
    _edit_or_send(chat_id, msg_id, text, {"inline_keyboard": rows})


def _ask_manual(chat_id, tg_user_id, msg_id, provider: str) -> None:
    info = _PROVIDERS[provider]
    binding = _get_binding(tg_user_id)
    if not binding:
        _edit_or_send(
            chat_id,
            msg_id,
            "❌ 请先绑定 Emby 账号后再绑定网盘。",
            {
                "inline_keyboard": [
                    [{"text": "📝 绑定账号", "callback_data": "ub_menu_bind"}],
                    [{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}],
                ]
            },
        )
        return
    with _pending_lock:
        _pending[str(tg_user_id)] = {"provider": provider, "binding": dict(binding), "ts": time.time()}
    if provider == "115":
        text = (
            "⌨️ <b>手动绑定 115 网盘</b>\n\n"
            "请在下一条消息中直接发送你的 <b>115 Cookie</b>（需包含 UID、CID、SEID）。\n"
            "例如：<code>UID=…; CID=…; SEID=…;</code>\n\n"
            "⚠️ 为保护账号安全，绑定完成后建议撤回该消息；发送 /cancel 取消。"
        )
    else:
        text = (
            "⌨️ <b>手动绑定光鸭网盘</b>\n\n"
            "请在下一条消息中直接发送<b>光鸭授权 JSON</b>，例如：\n"
            '<code>{"tokens":{"access_token":"…","refresh_token":"…"}}</code>\n\n'
            "⚠️ 为保护账号安全，绑定完成后建议撤回该消息；发送 /cancel 取消。"
        )
    markup = {"inline_keyboard": [[{"text": "🔙 返回网盘管理", "callback_data": CB_PANEL}]]}
    _edit_or_send(chat_id, msg_id, text, markup)


def _handle_pending_message(msg) -> bool:
    """Consume the next private message as manual 115 cookie / Guangya JSON input."""
    from app.bot.user_bot import user_bot_menu_service, user_bot_telegram_service

    msg = msg or {}
    chat = msg.get("chat") or {}
    if chat.get("type") not in (None, "private"):
        return False
    tg_user_id, _ = _tg_fields(msg.get("from") or {})
    chat_id = chat.get("id")
    if tg_user_id is None or chat_id is None:
        return False
    key = str(tg_user_id)
    with _pending_lock:
        pending = _pending.get(key)
        if not pending:
            return False
        if time.time() - float(pending.get("ts") or 0) > _MANUAL_TIMEOUT:
            _pending.pop(key, None)
            return False

    text = str(msg.get("text") or "").strip()
    if text in ("/cancel", "/取消"):
        with _pending_lock:
            _pending.pop(key, None)
        try:
            user_bot_telegram_service.send(
                chat_id,
                "已取消手动绑定。",
                {"inline_keyboard": [[{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}]]},
            )
        except Exception:
            pass
        return True
    if not text or text.startswith("/"):
        return False

    provider = pending["provider"]
    binding = pending["binding"]
    info = _PROVIDERS[provider]
    req = _BotRequest(binding["id"], binding["name"])
    result = None
    if provider == "115":
        with _pending_lock:
            _pending.pop(key, None)
        try:
            result = member_router.bind_115_cookie(member_router.CookieModel(cookie=text), req)
        except Exception as exc:
            logger.warning("[netdisk] 手动绑定 115 异常: %s", exc)
            result = {"status": "error", "message": "115 绑定失败，请稍后重试"}
    else:
        try:
            credential = json.loads(text)
        except Exception:
            credential = None
        if not isinstance(credential, dict):
            try:
                user_bot_telegram_service.send(
                    chat_id,
                    "❌ 光鸭授权 JSON 格式无效，请重新发送完整的授权 JSON，或发送 /cancel 取消。",
                    {"inline_keyboard": [[{"text": "🔙 返回网盘管理", "callback_data": CB_PANEL}]]},
                )
            except Exception:
                pass
            return True
        with _pending_lock:
            _pending.pop(key, None)
        try:
            result = member_router.bind_guangya(member_router.GuangyaModel(credential=credential), req)
        except Exception as exc:
            logger.warning("[netdisk] 手动绑定光鸭异常: %s", exc)
            result = {"status": "error", "message": "光鸭绑定失败，请稍后重试"}

    if isinstance(result, dict) and result.get("status") == "success":
        _stop_poller(key, provider)
        out = (
            f"✅ <b>{info['label']}绑定成功！</b>\n\n"
            f"👤 Emby 账号：<b>{html.escape(binding['name'])}</b>\n\n"
            "片库权限已自动同步。\n发送 /menu 打开主菜单"
        )
        try:
            markup = user_bot_menu_service.main_menu_keyboard(_menu_binding(binding))
        except Exception:
            markup = {"inline_keyboard": [[{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}]]}
    else:
        message = str((result or {}).get("message") or "绑定失败，请稍后重试")
        out = f"❌ <b>{info['label']}绑定失败</b>\n\n{html.escape(message)}"
        markup = {
            "inline_keyboard": [
                [{"text": "☁️ 返回网盘管理", "callback_data": CB_PANEL}],
                [{"text": "🔙 返回菜单", "callback_data": "ub_back_menu"}],
            ]
        }
    try:
        user_bot_telegram_service.send(chat_id, out, markup)
    except Exception:
        pass
    return True


def _handle_callback(cq: dict, data: str) -> bool:
    cq = cq or {}
    _answer_callback(str(cq.get("id") or ""))
    message = cq.get("message") or {}
    chat_id = (message.get("chat") or {}).get("id")
    msg_id = message.get("message_id")
    tg_user_id, _ = _tg_fields(cq.get("from") or {})
    if chat_id is None or tg_user_id is None:
        return True

    if data not in (CB_MANUAL115, CB_MANUALGY):
        with _pending_lock:
            _pending.pop(str(tg_user_id), None)

    if data == CB_BIND115:
        _start_bind(chat_id, tg_user_id, msg_id, "115")
    elif data == CB_BINDGY:
        _start_bind(chat_id, tg_user_id, msg_id, "guangya")
    elif data == CB_PANEL:
        _show_panel(chat_id, tg_user_id, msg_id)
    elif data == CB_MANUAL115:
        _ask_manual(chat_id, tg_user_id, msg_id, "115")
    elif data == CB_MANUALGY:
        _ask_manual(chat_id, tg_user_id, msg_id, "guangya")
    elif data == CB_UNBIND115:
        _unbind_confirm(chat_id, msg_id, "115")
    elif data == CB_UNBINDGY:
        _unbind_confirm(chat_id, msg_id, "guangya")
    elif data == CB_UNBIND115_YES:
        _unbind_do(chat_id, tg_user_id, msg_id, "115")
    elif data == CB_UNBINDGY_YES:
        _unbind_do(chat_id, tg_user_id, msg_id, "guangya")
    return True


def install_bot_hooks() -> None:
    """Wrap the user-bot menu and callback dispatcher without touching upstream pyc."""
    global _hooks_installed
    with _hooks_lock:
        if _hooks_installed:
            return
        try:
            from app.bot.user_bot import (
                user_bot_callback_dispatcher_service,
                user_bot_menu_service,
                user_bot_message_dispatcher_service,
            )
            import app.bot.user_bot.user_bot_service  # noqa: F401  (wires dependency providers)
        except Exception as exc:
            logger.warning("[netdisk] 用户机器人模块不可用，跳过网盘绑定钩子: %s", exc)
            return

        original_menu = user_bot_menu_service.main_menu_keyboard
        if not getattr(original_menu, "__wn4k_netdisk__", False):

            def main_menu_keyboard(binding=None, _original=original_menu):
                keyboard = _original(binding)
                try:
                    if isinstance(keyboard, dict):
                        rows = keyboard.get("inline_keyboard")
                        if isinstance(rows, list):
                            # Remove the 「📋 我的求片」 entry from the main menu (button only).
                            cleaned = []
                            for row in rows:
                                if isinstance(row, list):
                                    row = [
                                        button
                                        for button in row
                                        if not (
                                            isinstance(button, dict)
                                            and (
                                                button.get("callback_data") == CB_MY_REQUESTS
                                                or "我的求片" in str(button.get("text") or "")
                                            )
                                        )
                                    ]
                                    if not row:
                                        continue
                                cleaned.append(row)
                            rows = cleaned
                            keyboard["inline_keyboard"] = rows
                            if binding and not any(
                                isinstance(row, list)
                                and any(
                                    isinstance(button, dict)
                                    and button.get("callback_data") == CB_PANEL
                                    for button in row
                                )
                                for row in rows
                            ):
                                index = 0
                                for extra in _menu_rows():
                                    rows.insert(index, [dict(button) for button in extra])
                                    index += 1
                except Exception:
                    pass
                return keyboard

            main_menu_keyboard.__wn4k_netdisk__ = True
            user_bot_menu_service.main_menu_keyboard = main_menu_keyboard

        original_callback = user_bot_callback_dispatcher_service.handle_callback
        if not getattr(original_callback, "__wn4k_netdisk__", False):

            def handle_callback(cq, _original=original_callback):
                try:
                    data = str((cq or {}).get("data") or "")
                except Exception:
                    data = ""
                if data in _CALLBACKS:
                    try:
                        return _handle_callback(cq, data)
                    except Exception as exc:
                        logger.warning("[netdisk] 处理网盘绑定回调失败: %s", exc)
                        return True
                return _original(cq)

            handle_callback.__wn4k_netdisk__ = True
            user_bot_callback_dispatcher_service.handle_callback = handle_callback

        original_message = user_bot_message_dispatcher_service.handle_message
        if not getattr(original_message, "__wn4k_netdisk__", False):

            def handle_message(msg, _original=original_message):
                try:
                    if _handle_pending_message(msg):
                        return True
                except Exception as exc:
                    logger.warning("[netdisk] 处理手动绑定输入失败: %s", exc)
                return _original(msg)

            handle_message.__wn4k_netdisk__ = True
            user_bot_message_dispatcher_service.handle_message = handle_message

        _hooks_installed = True
        logger.info("[netdisk] 用户机器人网盘扫码绑定钩子已安装")
