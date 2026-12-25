"""Admin management tools for the WN4K notification bot (``wwwniu2_bot``).

Ported from EmbyTGBot's admin toolkit onto EmbyHub's existing data model:

* ``/generate_codes``  batch-generate register / renew codes (``天数 数量`` e.g. ``30 5``)
* ``/codes``           paginated inventory of unused codes
* ``/clear_codes``     clear all unused codes (inline confirmation)
* ``/add_user``        admin-assisted registration (code + username/password)
* ``/users``           paginated valid member accounts with expiry / remaining days
* ``/change_expiry``   add / subtract days from a user's expiry (``30`` / ``-7``)
* ``/devices``         paginated login sessions (device, client, IP)
* ``/online``          real-time count of sessions currently playing

The overlay wraps ``notification_bot_message_dispatch_service.handle_message``
and ``notification_bot_callback_dispatcher_service.handle_callback`` — upstream
``.pyc`` modules stay untouched. Conversation state is kept in memory per admin
chat with a TTL, so multi-step inputs work without upstream FSM support.
"""
import datetime as dt
import html
import logging
import re
import secrets
import threading
import time

logger = logging.getLogger("uvicorn")

_CB_PREFIX = "ntfa:"
_PAGE_SIZE = 10
_STATE_TTL = 600
_MAX_COUNT = 50
_MAX_DAYS = 3650
_NO_MARKUP = {"inline_keyboard": []}

_hooks_lock = threading.Lock()
_hooks_installed = False

_states = {}
_states_lock = threading.Lock()

_COMMANDS = [
    ("generate_codes", "🎟️ 生成注册码/续期码"),
    ("codes", "📦 查询注册码库存"),
    ("clear_codes", "🧹 清空注册码库存"),
    ("add_user", "👤 新增注册账号"),
    ("users", "📅 查询有效账号"),
    ("change_expiry", "⏳ 修改用户到期时间"),
    ("devices", "📱 查询登录设备/IP"),
    ("online", "▶️ 在线播放人数"),
]
_COMMAND_NAMES = {name for name, _ in _COMMANDS}

_NAME_RE = re.compile(r"^[A-Za-z0-9_\-\u4e00-\u9fa5.@]+$")


# --------------------------------------------------------------------------- #
# Small helpers
# --------------------------------------------------------------------------- #
def _e(value) -> str:
    return html.escape(str(value if value is not None else ""))


def _row_get(row, key, default=None):
    try:
        if row is None:
            return default
        if isinstance(row, dict):
            value = row.get(key, default)
        else:
            try:
                value = row[key]
            except (KeyError, IndexError):
                return default
        return default if value is None else value
    except Exception:
        return default


def _today() -> dt.date:
    return dt.date.today()


def _parse_date(expire_date):
    text = str(expire_date or "").strip()
    if not text:
        return None
    try:
        return dt.date.fromisoformat(text[:10])
    except ValueError:
        return None


def _days_label(days) -> str:
    try:
        value = int(days)
    except (TypeError, ValueError):
        return "永久"
    if value <= 0 or value >= 36500:
        return "永久"
    return f"{value} 天"


def _remaining_text(expire_date) -> str:
    day = _parse_date(expire_date)
    if day is None:
        return "♾️ 永久有效"
    remaining = (day - _today()).days
    if remaining > 0:
        return f"🟢 剩余 {remaining} 天"
    if remaining == 0:
        return "🟡 今天到期（剩余 0 天）"
    return f"🔴 已过期 {abs(remaining)} 天"


def _expire_text(expire_date) -> str:
    if not expire_date:
        return "永久有效"
    return str(expire_date)[:10]


def _send(bot, cid, text, markup=None) -> None:
    try:
        bot.send_message(cid, text, reply_markup=markup, platform="tg")
    except Exception as exc:
        logger.warning("[notify-admin] 发送消息失败: %s", exc)


def _edit_or_send(bot, cid, mid, text, markup=None) -> None:
    if mid is not None:
        try:
            bot.edit_message(cid, mid, text, reply_markup=markup, platform="tg")
            return
        except Exception as exc:
            logger.debug("[notify-admin] 编辑消息失败，回退为发送: %s", exc)
    _send(bot, cid, text, None if markup is _NO_MARKUP else markup)


def _page_keyboard(prefix: str, page: int, total_pages: int):
    if total_pages <= 1:
        return None
    row = []
    if page > 0:
        row.append({"text": "◀️ 上一页", "callback_data": f"{_CB_PREFIX}{prefix}:{page - 1}"})
    row.append({"text": f"{page + 1}/{total_pages}", "callback_data": f"{_CB_PREFIX}noop"})
    if page < total_pages - 1:
        row.append({"text": "下一页 ▶️", "callback_data": f"{_CB_PREFIX}{prefix}:{page + 1}"})
    return {"inline_keyboard": [row]}


def _state_get(cid):
    now = time.time()
    with _states_lock:
        state = _states.get(str(cid))
        if not state:
            return None
        if now - float(state.get("ts") or 0) > _STATE_TTL:
            _states.pop(str(cid), None)
            return None
        return dict(state)


def _state_set(cid, **fields) -> None:
    with _states_lock:
        payload = dict(fields)
        payload["ts"] = time.time()
        _states[str(cid)] = payload


def _state_clear(cid) -> None:
    with _states_lock:
        _states.pop(str(cid), None)


def _parse_command(text):
    raw = str(text or "").strip()
    if not raw.startswith("/"):
        return None, ""
    parts = raw.split(None, 1)
    head = parts[0][1:]
    if "@" in head:
        head = head.split("@", 1)[0]
    arg = parts[1].strip() if len(parts) > 1 else ""
    return head.lower(), arg


# --------------------------------------------------------------------------- #
# Data access wrappers
# --------------------------------------------------------------------------- #
def _is_code_unused(row) -> bool:
    try:
        status = int(_row_get(row, "status", 0) or 0)
        used = int(_row_get(row, "used_count", 0) or 0)
        max_uses = int(_row_get(row, "max_uses", 1) or 1)
    except (TypeError, ValueError):
        return False
    return status != 1 and used < max_uses


def _unused_codes():
    from app.domains.system import invitation_dao

    rows = list(invitation_dao.list_admin_invitations("all") or [])
    unused = [r for r in rows if _is_code_unused(r)]
    unused.sort(key=lambda r: str(_row_get(r, "created_at", "") or ""), reverse=True)
    return unused


def _get_code_row(code):
    from app.domains.system import invitation_dao

    return invitation_dao.get_invitation_by_code(code)


def _validate_username(name: str):
    if len(name) < 3 or len(name) > 16:
        return "用户名长度需为 3–16 个字符"
    if not _NAME_RE.fullmatch(name) or ".." in name or name.startswith("."):
        return "用户名只能包含字母、数字、中文、下划线、连字符、@ 和 ."
    try:
        from app.domains.member_portal.storage import MemberStore

        MemberStore.validate_name(name)
    except Exception:
        return "用户名格式无效，请更换一个用户名"
    return None


def _load_emby_users():
    from app.infra.clients.media_server_client import media_api

    data = media_api.get("/Users", timeout=8).json()
    return data if isinstance(data, list) else []


def _load_sessions():
    from app.infra.clients.media_server_client import media_api

    data = media_api.get("/Sessions", timeout=8).json()
    return data if isinstance(data, list) else []


# --------------------------------------------------------------------------- #
# Renderers
# --------------------------------------------------------------------------- #
def _render_codes(bot, cid, mid, page=0) -> None:
    try:
        unused = _unused_codes()
    except Exception as exc:
        logger.warning("[notify-admin] 读取注册码库存失败: %s", exc)
        text = "❌ 读取注册码库存失败，请稍后重试。"
        if mid is not None:
            _edit_or_send(bot, cid, mid, text, _NO_MARKUP)
        else:
            _send(bot, cid, text)
        return

    total = len(unused)
    if total == 0:
        text = (
            "📦 <b>注册码库存</b>\n\n"
            "当前没有未使用的注册码。\n"
            "发送 /generate_codes 可批量生成。"
        )
        if mid is not None:
            _edit_or_send(bot, cid, mid, text, _NO_MARKUP)
        else:
            _send(bot, cid, text)
        return

    total_pages = (total + _PAGE_SIZE - 1) // _PAGE_SIZE
    try:
        page = int(page or 0)
    except (TypeError, ValueError):
        page = 0
    page = max(0, min(page, total_pages - 1))
    chunk = unused[page * _PAGE_SIZE:(page + 1) * _PAGE_SIZE]

    lines = [
        f"📦 <b>注册码库存</b>（未使用 <b>{total}</b> 个）",
        f"第 {page + 1}/{total_pages} 页",
        "",
    ]
    for row in chunk:
        code = _e(_row_get(row, "code", ""))
        ctype = str(_row_get(row, "type", "") or "register")
        type_label = "续期码" if ctype == "renew" else "注册码"
        days_label = _days_label(_row_get(row, "days", 30))
        lines.append(f"• <code>{code}</code> · {type_label} · 有效期 {days_label}")

    markup = _page_keyboard("codes", page, total_pages)
    text = "\n".join(lines)
    if mid is not None:
        _edit_or_send(bot, cid, mid, text, markup if markup else _NO_MARKUP)
    else:
        _send(bot, cid, text, markup)


def _collect_members():
    from app.domains.users import user_dao

    users = _load_emby_users()
    meta_map = {}
    try:
        for meta in user_dao.list_all_user_meta() or []:
            if isinstance(meta, dict):
                meta_map[str(meta.get("user_id") or "")] = meta
    except Exception as exc:
        logger.warning("[notify-admin] 读取用户元数据失败: %s", exc)

    members = []
    for user in users:
        if not isinstance(user, dict):
            continue
        policy = user.get("Policy") or {}
        if policy.get("IsAdministrator"):
            continue
        uid = str(user.get("Id") or "")
        meta = meta_map.get(uid) or {}
        members.append(
            {
                "id": uid,
                "name": str(user.get("Name") or ""),
                "expire": meta.get("expire_date") or None,
                "disabled": bool(policy.get("IsDisabled")) or bool(meta.get("admin_disabled")),
            }
        )
    members.sort(key=lambda item: item["name"].lower())
    return members


def _render_users(bot, cid, mid, page=0) -> None:
    try:
        members = _collect_members()
    except Exception as exc:
        logger.warning("[notify-admin] 读取用户列表失败: %s", exc)
        text = "❌ 读取账号列表失败，请稍后重试。"
        if mid is not None:
            _edit_or_send(bot, cid, mid, text, _NO_MARKUP)
        else:
            _send(bot, cid, text)
        return

    total = len(members)
    if total == 0:
        text = "📅 <b>有效账号列表</b>\n\n当前没有会员账号。"
        if mid is not None:
            _edit_or_send(bot, cid, mid, text, _NO_MARKUP)
        else:
            _send(bot, cid, text)
        return

    total_pages = (total + _PAGE_SIZE - 1) // _PAGE_SIZE
    try:
        page = int(page or 0)
    except (TypeError, ValueError):
        page = 0
    page = max(0, min(page, total_pages - 1))
    chunk = members[page * _PAGE_SIZE:(page + 1) * _PAGE_SIZE]

    lines = [
        f"📅 <b>有效账号列表</b>（共 <b>{total}</b> 个）",
        f"第 {page + 1}/{total_pages} 页",
        "",
    ]
    for member in chunk:
        name = _e(member["name"])
        disabled = " · ⛔ 已禁用" if member["disabled"] else ""
        lines.append(f"👤 <b>{name}</b>{disabled}")
        if member["expire"]:
            lines.append(f"   📅 到期：{_expire_text(member['expire'])} · {_remaining_text(member['expire'])}")
        else:
            lines.append("   📅 到期：♾️ 永久有效")

    markup = _page_keyboard("users", page, total_pages)
    text = "\n".join(lines)
    if mid is not None:
        _edit_or_send(bot, cid, mid, text, markup if markup else _NO_MARKUP)
    else:
        _send(bot, cid, text, markup)


def _render_devices(bot, cid, mid, page=0) -> None:
    try:
        sessions = _load_sessions()
    except Exception as exc:
        logger.warning("[notify-admin] 读取登录设备失败: %s", exc)
        text = "❌ 读取登录设备失败，请稍后重试。"
        if mid is not None:
            _edit_or_send(bot, cid, mid, text, _NO_MARKUP)
        else:
            _send(bot, cid, text)
        return

    total = len(sessions)
    if total == 0:
        text = "📱 <b>登录设备 / IP</b>\n\n当前没有在线会话（0 个）。"
        if mid is not None:
            _edit_or_send(bot, cid, mid, text, _NO_MARKUP)
        else:
            _send(bot, cid, text)
        return

    total_pages = (total + _PAGE_SIZE - 1) // _PAGE_SIZE
    try:
        page = int(page or 0)
    except (TypeError, ValueError):
        page = 0
    page = max(0, min(page, total_pages - 1))
    chunk = sessions[page * _PAGE_SIZE:(page + 1) * _PAGE_SIZE]

    lines = [
        f"📱 <b>登录设备 / IP</b>（当前会话 <b>{total}</b> 个）",
        f"第 {page + 1}/{total_pages} 页",
        "",
    ]
    for session in chunk:
        if not isinstance(session, dict):
            continue
        user = _e(session.get("UserName") or "未知用户")
        device = _e(session.get("DeviceName") or "未知设备")
        client = _e(session.get("Client") or "未知客户端")
        device_type = _e(session.get("DeviceType") or "-")
        ip = _e(session.get("RemoteEndPoint") or "-")
        playing = bool(session.get("NowPlayingItem"))
        lines.append(f"👤 <b>{user}</b> · {device}")
        lines.append(f"   🖥 客户端：{client}（{device_type}）")
        lines.append(f"   🌐 IP：<code>{ip}</code> · {'▶️ 播放中' if playing else '⏸ 空闲'}")

    markup = _page_keyboard("devices", page, total_pages)
    text = "\n".join(lines)
    if mid is not None:
        _edit_or_send(bot, cid, mid, text, markup if markup else _NO_MARKUP)
    else:
        _send(bot, cid, text, markup)


# --------------------------------------------------------------------------- #
# Commands
# --------------------------------------------------------------------------- #
def _cmd_codes(bot, cid, arg="") -> None:
    _render_codes(bot, cid, None, 0)


def _cmd_users(bot, cid, arg="") -> None:
    _render_users(bot, cid, None, 0)


def _cmd_devices(bot, cid, arg="") -> None:
    _render_devices(bot, cid, None, 0)


def _cmd_online(bot, cid, arg="") -> None:
    try:
        sessions = _load_sessions()
    except Exception as exc:
        logger.warning("[notify-admin] 读取在线播放失败: %s", exc)
        _send(bot, cid, "❌ 读取在线播放状态失败，请稍后重试。")
        return

    playing = [
        s for s in sessions
        if isinstance(s, dict) and s.get("NowPlayingItem")
    ]
    lines = ["▶️ <b>在线播放人数</b>", ""]
    if playing:
        lines.append(f"当前正在播放：<b>{len(playing)}</b> 人")
        lines.append("")
        for session in playing:
            item = session.get("NowPlayingItem") or {}
            item_name = str(item.get("Name") or "未知媒体")
            series = str(item.get("SeriesName") or "").strip()
            if series and series != item_name:
                item_name = f"{series} - {item_name}"
            user = _e(session.get("UserName") or "未知用户")
            device = _e(session.get("DeviceName") or "未知设备")
            client = _e(session.get("Client") or "")
            suffix = f" · {client}" if client else ""
            lines.append(f"• <b>{user}</b>：{_e(item_name)}（{device}{suffix}）")
    else:
        lines.append("当前没有用户正在播放。")
        lines.append(f"在线会话总数：{len(sessions)}")
    _send(bot, cid, "\n".join(lines))


def _parse_days_count(arg):
    match = re.fullmatch(r"\s*(\d{1,5})(?:\s+(\d{1,3}))?\s*", str(arg or ""))
    if not match:
        return None, "格式不正确，请输入「天数 数量」，例如：<code>30 5</code>"
    days = int(match.group(1))
    count = int(match.group(2) or 1)
    if days < 1 or days > _MAX_DAYS:
        return None, f"天数需在 1–{_MAX_DAYS} 之间"
    if count < 1 or count > _MAX_COUNT:
        return None, f"数量需在 1–{_MAX_COUNT} 之间"
    return (days, count), None


def _send_gen_confirm(bot, cid, days, count) -> None:
    _state_set(cid, step="gen_confirm", days=days, count=count)
    text = (
        "🎟️ <b>确认生成</b>\n\n"
        f"有效期：<b>{days}</b> 天\n"
        f"数量：<b>{count}</b> 个\n\n"
        "请选择要生成的码类型："
    )
    markup = {
        "inline_keyboard": [
            [
                {"text": "🎟️ 生成注册码", "callback_data": f"{_CB_PREFIX}gen:register"},
                {"text": "🔄 生成续期码", "callback_data": f"{_CB_PREFIX}gen:renew"},
            ],
            [{"text": "❌ 取消", "callback_data": f"{_CB_PREFIX}gen:cancel"}],
        ]
    }
    _send(bot, cid, text, markup)


def _cmd_generate_codes(bot, cid, arg="") -> None:
    if str(arg or "").strip():
        parsed, error = _parse_days_count(arg)
        if error:
            _state_set(cid, step="gen_input")
            _send(
                bot,
                cid,
                "🎟️ <b>批量生成注册码 / 续期码</b>\n\n"
                f"❌ {error}\n\n"
                "请重新输入「天数 数量」，例如：<code>30 5</code>\n"
                "发送 /cancel 取消。",
            )
            return
        _send_gen_confirm(bot, cid, parsed[0], parsed[1])
        return
    _state_set(cid, step="gen_input")
    _send(
        bot,
        cid,
        "🎟️ <b>批量生成注册码 / 续期码</b>\n\n"
        "请输入「天数 数量」，例如：\n"
        "<code>30 5</code> = 30 天有效期 × 5 个\n\n"
        "发送 /cancel 取消。",
    )


def _new_unique_codes(count: int):
    from app.domains.system import invitation_dao

    existing = set()
    try:
        for row in invitation_dao.list_admin_invitations("all") or []:
            existing.add(str(_row_get(row, "code", "") or "").lower())
    except Exception:
        pass
    codes = []
    attempts = 0
    while len(codes) < count and attempts < count * 20 + 50:
        attempts += 1
        candidate = secrets.token_hex(4)
        if candidate in existing or candidate in codes:
            continue
        codes.append(candidate)
    if len(codes) < count:
        raise RuntimeError("生成注册码失败，请稍后重试")
    return codes


def _do_generate(bot, cid, mid, code_type: str) -> None:
    state = _state_get(cid)
    if not state or state.get("step") != "gen_confirm":
        _edit_or_send(
            bot, cid, mid,
            "⚠️ 操作已过期，请重新发送 /generate_codes。",
            _NO_MARKUP,
        )
        return
    days = int(state.get("days") or 0)
    count = int(state.get("count") or 0)
    _state_clear(cid)

    from app.domains.system import invitation_dao

    try:
        codes = _new_unique_codes(count)
        invitation_dao.create_invitation_codes(
            codes=codes,
            days=days,
            created_at=dt.datetime.now().isoformat(),
            template_user_id=None,
            code_type="renew" if code_type == "renew" else "register",
            routes="",
            route_mode="block",
            req_free=0,
            req_free_count=-1,
        )
    except Exception as exc:
        logger.warning("[notify-admin] 生成注册码失败: %s", exc)
        _edit_or_send(
            bot, cid, mid,
            "❌ 生成失败，请稍后重试。",
            _NO_MARKUP,
        )
        return

    type_label = "续期码" if code_type == "renew" else "注册码"
    lines = [
        f"✅ <b>已生成 {len(codes)} 个{type_label}</b>",
        f"有效期：{days} 天",
        "",
    ]
    lines.extend(f"<code>{code}</code>" for code in codes)
    lines.extend(["", "发送 /codes 查看库存。"])
    _edit_or_send(bot, cid, mid, "\n".join(lines), _NO_MARKUP)


def _cmd_clear_codes(bot, cid, arg="") -> None:
    try:
        unused = _unused_codes()
    except Exception as exc:
        logger.warning("[notify-admin] 读取库存失败: %s", exc)
        _send(bot, cid, "❌ 读取注册码库存失败，请稍后重试。")
        return
    if not unused:
        _send(bot, cid, "📦 当前没有未使用的注册码库存，无需清理。")
        return
    renew = sum(
        1 for row in unused
        if str(_row_get(row, "type", "") or "register") == "renew"
    )
    register = len(unused) - renew
    text = (
        "🧹 <b>清空注册码库存</b>\n\n"
        f"将删除全部未使用的码：<b>{len(unused)}</b> 个\n"
        f"• 注册码：{register} 个\n"
        f"• 续期码：{renew} 个\n\n"
        "⚠️ 此操作不可恢复（已使用的记录会保留）。"
    )
    markup = {
        "inline_keyboard": [
            [
                {"text": "🗑️ 确认清空", "callback_data": f"{_CB_PREFIX}clear:confirm"},
                {"text": "❌ 取消", "callback_data": f"{_CB_PREFIX}clear:cancel"},
            ]
        ]
    }
    _send(bot, cid, text, markup)


def _do_clear_codes(bot, cid, mid) -> None:
    from app.domains.system import invitation_dao

    try:
        unused = _unused_codes()
        codes = [
            str(_row_get(row, "code", "") or "")
            for row in unused
            if _row_get(row, "code", "")
        ]
        if not codes:
            _edit_or_send(bot, cid, mid, "📦 库存已为空，没有需要清理的注册码。", _NO_MARKUP)
            return
        invitation_dao.delete_invitation_codes(codes)
        _edit_or_send(
            bot, cid, mid,
            f"✅ <b>已清空 {len(codes)} 个未使用的注册码</b>",
            _NO_MARKUP,
        )
    except Exception as exc:
        logger.warning("[notify-admin] 清空注册码库存失败: %s", exc)
        _edit_or_send(bot, cid, mid, "❌ 清空失败，请稍后重试。", _NO_MARKUP)


def _cmd_add_user(bot, cid, arg="") -> None:
    _state_set(cid, step="add_code")
    _send(
        bot,
        cid,
        "👤 <b>新增注册账号</b>（第 1/2 步）\n\n"
        "请输入注册码：\n"
        "发送 /cancel 取消。",
    )


def _cmd_change_expiry(bot, cid, arg="") -> None:
    _state_set(cid, step="expiry_user")
    _send(
        bot,
        cid,
        "⏳ <b>修改用户到期时间</b>（第 1/3 步）\n\n"
        "请输入要修改的用户名：\n"
        "发送 /cancel 取消。",
    )


def _create_member_account(username: str, password: str, code: str, days):
    """Create the Emby account and persist its metadata; returns (uid, expire_date)."""
    from app.domains.member_portal.emby_policy import sync_member_policy
    from app.domains.media_requests.media_request_dao import restore_invitation_code
    from app.infra.clients.media_server_client import media_api

    uid = None
    try:
        create_res = media_api.post("/Users/New", json={"Name": username}, timeout=10)
        if getattr(create_res, "status_code", 0) not in (200, 201):
            raise RuntimeError("Emby 创建用户失败")
        new_user = create_res.json() or {}
        uid = str(new_user.get("Id") or "")
        if not uid:
            raise RuntimeError("Emby 未返回用户 ID")

        pw_res = media_api.post(
            f"/Users/{uid}/Password", json={"NewPw": password}, timeout=5
        )
        if getattr(pw_res, "status_code", 0) not in (200, 204):
            raise RuntimeError("设置密码失败")
        verify = media_api.authenticate_by_name(username, password, timeout=8)
        if getattr(verify, "status_code", 0) != 200:
            raise RuntimeError("密码校验失败")

        try:
            info = media_api.get(f"/Users/{uid}", timeout=5).json() or {}
            policy = info.get("Policy") or {}
            policy["IsDisabled"] = False
            policy["IsAdministrator"] = False
            media_api.post(f"/Users/{uid}/Policy", json=policy, timeout=5)
        except Exception:
            pass

        try:
            sync_member_policy(
                media_api, uid, has_115=False, has_guangya=False, active=True
            )
        except Exception as exc:
            logger.warning("[notify-admin] 同步会员策略失败: %s", exc)

        expire_date = None
        if days is not None and 0 < int(days) < 36500:
            expire_date = (
                _today() + dt.timedelta(days=int(days))
            ).strftime("%Y-%m-%d")

        from app.domains.media_requests.media_request_dao import save_registered_user_meta

        save_registered_user_meta(uid, expire_date, "", "", 0, -1, None)
        try:
            from app.domains.users import public_service as user_service

            user_service.invalidate_emby_users_cache()
        except Exception:
            pass
        return uid, expire_date
    except Exception:
        if uid:
            try:
                media_api.delete(f"/Users/{uid}", timeout=8)
            except Exception:
                pass
        try:
            restore_invitation_code(code)
        except Exception:
            pass
        raise


# --------------------------------------------------------------------------- #
# Multi-step input handlers
# --------------------------------------------------------------------------- #
def _handle_gen_input(bot, cid, raw) -> bool:
    parsed, error = _parse_days_count(raw)
    if error:
        _send(bot, cid, f"❌ {error}\n\n请重新输入「天数 数量」，例如：<code>30 5</code>\n发送 /cancel 取消。")
        return True
    _send_gen_confirm(bot, cid, parsed[0], parsed[1])
    return True


def _handle_add_code(bot, cid, raw) -> bool:
    code = raw.strip().lower()
    try:
        row = _get_code_row(code)
    except Exception as exc:
        logger.warning("[notify-admin] 查询注册码失败: %s", exc)
        _send(bot, cid, "❌ 查询注册码失败，请稍后重试。")
        return True
    if not row:
        _send(bot, cid, "❌ 注册码不存在，请重新输入注册码，或发送 /cancel 取消。")
        return True
    ctype = str(_row_get(row, "type", "") or "register")
    if ctype == "renew":
        _send(bot, cid, "❌ 这是续期码，不能用于新增账号。请重新输入注册码，或发送 /cancel 取消。")
        return True
    if not _is_code_unused(row):
        _send(bot, cid, "❌ 该注册码已使用或已失效。请重新输入注册码，或发送 /cancel 取消。")
        return True
    days = _row_get(row, "days", 30)
    try:
        days = int(days)
    except (TypeError, ValueError):
        days = 30
    _state_set(cid, step="add_credentials", code=code, days=days)
    _send(
        bot,
        cid,
        f"✅ 注册码有效：<code>{_e(code)}</code>（有效期 {_days_label(days)}）\n\n"
        "请输入要创建的账号和密码，格式：\n"
        "<code>用户名 密码</code>\n"
        "例如：<code>alice Abc12345</code>\n\n"
        "• 用户名 3–16 位字母、数字、下划线、连字符或中文\n"
        "• 密码至少 8 位，需包含大写字母或数字\n"
        "发送 /cancel 取消。",
    )
    return True


def _handle_add_credentials(bot, cid, state, raw) -> bool:
    parts = raw.split(None, 1)
    if len(parts) < 2:
        _send(
            bot, cid,
            "❌ 格式不正确，请按「用户名 密码」输入，例如：<code>alice Abc12345</code>\n"
            "发送 /cancel 取消。",
        )
        return True
    username = parts[0].strip()
    password = parts[1].strip()
    name_error = _validate_username(username)
    if name_error:
        _send(bot, cid, f"❌ {name_error}\n\n请重新输入「用户名 密码」，或发送 /cancel 取消。")
        return True
    from app.core.security import validate_password_strength

    pw_ok, pw_error = validate_password_strength(password)
    if not pw_ok:
        _send(bot, cid, f"❌ {pw_error}\n\n请重新输入「用户名 密码」，或发送 /cancel 取消。")
        return True
    try:
        users = _load_emby_users()
    except Exception as exc:
        logger.warning("[notify-admin] 检查用户名失败: %s", exc)
        _send(bot, cid, "❌ 检查用户名失败，请稍后重试，或发送 /cancel 取消。")
        return True
    if any(
        str((u or {}).get("Name") or "").lower() == username.lower()
        for u in users if isinstance(u, dict)
    ):
        _send(
            bot, cid,
            f"❌ 用户名 <b>{_e(username)}</b> 已存在。\n\n请更换用户名后重新输入「用户名 密码」，或发送 /cancel 取消。",
        )
        return True

    code = str(state.get("code") or "")
    days = state.get("days", 30)
    _state_clear(cid)

    from app.domains.media_requests.media_request_dao import claim_registration_invitation

    try:
        invite, claim_error = claim_registration_invitation(code, username)
    except Exception as exc:
        logger.warning("[notify-admin] 占用注册码失败: %s", exc)
        _send(bot, cid, "❌ 占用注册码失败，请稍后重试。")
        return True
    if claim_error:
        _send(bot, cid, f"❌ {_e(claim_error)}")
        return True

    invite_days = _row_get(invite, "days", days)
    try:
        invite_days = int(invite_days) if invite_days is not None else int(days)
    except (TypeError, ValueError):
        invite_days = 30
    routes = str(_row_get(invite, "routes", "") or "")
    route_mode = str(_row_get(invite, "route_mode", "") or "block")
    req_free = _row_get(invite, "req_free", 0)
    req_free_count = _row_get(invite, "req_free_count", -1)

    try:
        uid, expire_date = _create_member_account(username, password, code, invite_days)
    except Exception as exc:
        logger.warning("[notify-admin] 创建账号失败: %s", exc)
        _send(bot, cid, "❌ 创建账号失败，注册码已回滚，请稍后重试。")
        return True

    # Preserve invitation route / request-free metadata (usually empty).
    if routes or req_free or req_free_count != -1:
        try:
            from app.domains.users import user_dao

            fields = {}
            if routes:
                if route_mode == "allow":
                    fields["allow_routes"] = routes
                else:
                    fields["block_routes"] = routes
            if req_free:
                fields["req_free"] = req_free
            if req_free_count != -1:
                fields["req_free_count"] = req_free_count
            if fields:
                user_dao.upsert_user_meta_fields(
                    uid, fields, dt.datetime.now().isoformat()
                )
        except Exception as exc:
            logger.warning("[notify-admin] 保存注册码附加策略失败: %s", exc)

    days_text = _days_label(invite_days)
    expire_line = (
        f"📅 到期时间：{expire_date}（{_remaining_text(expire_date)}）"
        if expire_date else "📅 到期时间：永久有效"
    )
    _send(
        bot,
        cid,
        "✅ <b>账号创建成功</b>\n\n"
        f"👤 用户名：<code>{_e(username)}</code>\n"
        "🔑 密码：已设置为输入值\n"
        f"{expire_line}\n"
        f"📦 有效期：{days_text}\n"
        f"🎟️ 使用注册码：<code>{_e(code)}</code>",
    )
    return True


def _handle_expiry_user(bot, cid, raw) -> bool:
    username = raw.strip()
    if not username:
        _send(bot, cid, "❌ 用户名不能为空，请重新输入用户名，或发送 /cancel 取消。")
        return True
    try:
        users = _load_emby_users()
    except Exception as exc:
        logger.warning("[notify-admin] 查询用户失败: %s", exc)
        _send(bot, cid, "❌ 查询用户失败，请稍后重试，或发送 /cancel 取消。")
        return True
    target = None
    for user in users:
        if not isinstance(user, dict):
            continue
        if str(user.get("Name") or "").lower() == username.lower():
            target = user
            break
    if not target:
        _send(bot, cid, f"❌ 用户 <b>{_e(username)}</b> 不存在，请重新输入用户名，或发送 /cancel 取消。")
        return True
    uid = str(target.get("Id") or "")
    real_name = str(target.get("Name") or username)
    old_expire = None
    try:
        from app.domains.users import user_dao

        meta = user_dao.get_user_meta(uid) or {}
        if isinstance(meta, dict):
            old_expire = meta.get("expire_date") or None
        else:
            try:
                old_expire = meta["expire_date"] or None
            except Exception:
                old_expire = None
    except Exception as exc:
        logger.warning("[notify-admin] 读取用户到期时间失败: %s", exc)

    _state_set(cid, step="expiry_days", user_id=uid, username=real_name, old_expire=old_expire)
    _send(
        bot,
        cid,
        "⏳ <b>修改用户到期时间</b>（第 2/3 步）\n\n"
        f"👤 用户：<b>{_e(real_name)}</b>\n"
        f"📅 当前到期：{_e(_expire_text(old_expire))}（{_remaining_text(old_expire)}）\n\n"
        "请输入要增加或减少的天数：\n"
        "• 增加：<code>30</code>\n"
        "• 减少：<code>-7</code>\n\n"
        "发送 /cancel 取消。",
    )
    return True


def _handle_expiry_days(bot, cid, state, raw) -> bool:
    text = raw.strip()
    if not re.fullmatch(r"[+-]?\d{1,5}", text):
        _send(bot, cid, "❌ 格式不正确，请输入整数天数，例如：<code>30</code> 或 <code>-7</code>\n发送 /cancel 取消。")
        return True
    delta = int(text)
    if delta == 0:
        _send(bot, cid, "❌ 天数不能为 0，请输入如 <code>30</code> 或 <code>-7</code>。")
        return True
    if abs(delta) > _MAX_DAYS:
        _send(bot, cid, f"❌ 单次修改天数不能超过 {_MAX_DAYS} 天。")
        return True
    old_expire = state.get("old_expire")
    old_day = _parse_date(old_expire)
    if old_day is None:
        _state_clear(cid)
        _send(bot, cid, "⚠️ 该账号当前为永久有效，无法按天数增减到期时间。")
        return True

    new_day = old_day + dt.timedelta(days=delta)
    new_expire = new_day.strftime("%Y-%m-%d")
    uid = str(state.get("user_id") or "")
    username = str(state.get("username") or "")
    _state_set(
        cid,
        step="expiry_confirm",
        user_id=uid,
        username=username,
        old_expire=str(old_expire)[:10],
        new_expire=new_expire,
        delta=delta,
    )
    sign = "+" if delta > 0 else ""
    text_out = (
        "⚠️ <b>确认修改到期时间</b>（第 3/3 步）\n\n"
        f"👤 用户：<b>{_e(username)}</b>\n"
        f"📅 原到期：{_e(str(old_expire)[:10])}（{_remaining_text(old_expire)}）\n"
        f"➡️ 新到期：<b>{new_expire}</b>（{_remaining_text(new_expire)}）\n"
        f"🔧 调整：{sign}{delta} 天"
    )
    markup = {
        "inline_keyboard": [
            [
                {"text": "✅ 确认修改", "callback_data": f"{_CB_PREFIX}expiry:confirm"},
                {"text": "❌ 取消", "callback_data": f"{_CB_PREFIX}expiry:cancel"},
            ]
        ]
    }
    _send(bot, cid, text_out, markup)
    return True


def _handle_state_input(bot, cid, state, raw) -> bool:
    step = state.get("step")
    if step == "gen_input":
        return _handle_gen_input(bot, cid, raw)
    if step == "add_code":
        return _handle_add_code(bot, cid, raw)
    if step == "add_credentials":
        return _handle_add_credentials(bot, cid, state, raw)
    if step == "expiry_user":
        return _handle_expiry_user(bot, cid, raw)
    if step == "expiry_days":
        return _handle_expiry_days(bot, cid, state, raw)
    _state_clear(cid)
    return False


# --------------------------------------------------------------------------- #
# Callback handler
# --------------------------------------------------------------------------- #
def _answer_callback(cq) -> None:
    try:
        from app.bot.notification_bot import (
            notification_bot_callback_dispatcher_service as cbdisp,
        )

        token = cbdisp.get_notify_tg_bot_token()
        proxies = cbdisp.get_safe_proxies()
        cbdisp._answer_callback(token, (cq or {}).get("id"), proxies)
    except Exception as exc:
        logger.debug("[notify-admin] answerCallbackQuery 失败: %s", exc)


def _do_expiry_update(bot, cid, mid) -> None:
    state = _state_get(cid)
    if not state or state.get("step") != "expiry_confirm":
        _edit_or_send(bot, cid, mid, "⚠️ 操作已过期，请重新发送 /change_expiry。", _NO_MARKUP)
        return
    uid = str(state.get("user_id") or "")
    username = str(state.get("username") or "")
    old_expire = str(state.get("old_expire") or "")
    new_expire = str(state.get("new_expire") or "")
    _state_clear(cid)
    try:
        from app.domains.users import user_dao

        user_dao.upsert_user_meta_fields(
            uid, {"expire_date": new_expire}, dt.datetime.now().isoformat()
        )
    except Exception as exc:
        logger.warning("[notify-admin] 修改到期时间失败: %s", exc)
        _edit_or_send(bot, cid, mid, "❌ 修改到期时间失败，请稍后重试。", _NO_MARKUP)
        return
    _edit_or_send(
        bot, cid, mid,
        "✅ <b>到期时间已修改</b>\n\n"
        f"👤 用户：<b>{_e(username)}</b>\n"
        f"📅 {old_expire} ➡️ <b>{new_expire}</b>\n"
        f"⏳ 当前状态：{_remaining_text(new_expire)}",
        _NO_MARKUP,
    )


def _handle_callback(bot, cq) -> bool:
    from app.bot.notification_bot import notification_bot_message_dispatch_service as dispatch

    cq = cq or {}
    data = str(cq.get("data") or "")
    message = cq.get("message") or {}
    chat = message.get("chat") or {}
    cid = chat.get("id")
    mid = message.get("message_id")
    if cid is None:
        return True
    if not dispatch.is_admin(cid, "tg"):
        logger.warning("[notify-admin] 拒绝非管理员回调: cid=%s", cid)
        return True

    action = data[len(_CB_PREFIX):]
    if action == "noop":
        return True
    if action.startswith("codes:"):
        _render_codes(bot, cid, mid, action.split(":", 1)[1])
        return True
    if action.startswith("users:"):
        _render_users(bot, cid, mid, action.split(":", 1)[1])
        return True
    if action.startswith("devices:"):
        _render_devices(bot, cid, mid, action.split(":", 1)[1])
        return True
    if action in ("gen:register", "gen:renew"):
        code_type = "renew" if action.endswith("renew") else "register"
        _do_generate(bot, cid, mid, code_type)
        return True
    if action == "gen:cancel":
        _state_clear(cid)
        _edit_or_send(bot, cid, mid, "✅ 已取消生成操作。", _NO_MARKUP)
        return True
    if action == "clear:confirm":
        _do_clear_codes(bot, cid, mid)
        return True
    if action == "clear:cancel":
        _edit_or_send(bot, cid, mid, "✅ 已取消清空操作。", _NO_MARKUP)
        return True
    if action == "expiry:confirm":
        _do_expiry_update(bot, cid, mid)
        return True
    if action == "expiry:cancel":
        _state_clear(cid)
        _edit_or_send(bot, cid, mid, "✅ 已取消修改到期时间。", _NO_MARKUP)
        return True
    return True


# --------------------------------------------------------------------------- #
# Registration / hook installation
# --------------------------------------------------------------------------- #
def _register_commands_and_help() -> None:
    try:
        from app.bot.notification_bot import (
            notification_bot_command_registration_service as cmd_reg,
        )

        commands = getattr(cmd_reg, "BOT_COMMANDS", None)
        if isinstance(commands, list):
            existing = {
                str(c.get("command", "")).lower()
                for c in commands
                if isinstance(c, dict)
            }
            for name, description in _COMMANDS:
                if name not in existing:
                    commands.append({"command": name, "description": description})
    except Exception as exc:
        logger.warning("[notify-admin] 注册管理指令菜单失败: %s", exc)

    try:
        from app.bot.notification_bot import notification_bot_info_command_service as info

        current = str(getattr(info, "HELP_MESSAGE", "") or "")
        if "管理员工具" not in current:
            lines = ["", "", "🛠️ <b>管理员工具</b>"]
            lines.extend(f"/{name} - {desc}" for name, desc in _COMMANDS)
            updated = current.replace("EmbyHub 智能助理指南", "WN4K 智能助理指南")
            updated = updated.rstrip() + "\n" + "\n".join(lines)
            info.HELP_MESSAGE = updated
    except Exception as exc:
        logger.warning("[notify-admin] 扩展帮助菜单失败: %s", exc)


def install_bot_hooks() -> None:
    """Wrap notification-bot message & callback dispatch (idempotent)."""
    global _hooks_installed
    with _hooks_lock:
        if _hooks_installed:
            return
        try:
            from app.bot.notification_bot import (
                notification_bot_callback_dispatcher_service as cbdisp,
                notification_bot_message_dispatch_service as dispatch,
            )
            import app.bot.notification_bot.bot_service  # noqa: F401
        except Exception as exc:
            logger.warning("[notify-admin] 通知机器人模块不可用，跳过管理工具钩子: %s", exc)
            return

        _register_commands_and_help()

        cmd_handlers = {
            "generate_codes": _cmd_generate_codes,
            "codes": _cmd_codes,
            "clear_codes": _cmd_clear_codes,
            "add_user": _cmd_add_user,
            "users": _cmd_users,
            "change_expiry": _cmd_change_expiry,
            "devices": _cmd_devices,
            "online": _cmd_online,
        }

        def _dispatch_admin_input(bot, text, cid, platform="tg") -> bool:
            raw = str(text or "").strip()
            cmd, arg = _parse_command(raw)
            if cmd == "cancel":
                _state_clear(cid)
                _send(bot, cid, "✅ 已取消当前操作。")
                return True
            handler = cmd_handlers.get(cmd) if cmd else None
            if handler is not None:
                _state_clear(cid)
                handler(bot, cid, arg)
                return True
            state = _state_get(cid)
            if state:
                if raw.startswith("/"):
                    _state_clear(cid)
                    return False
                return _handle_state_input(bot, cid, state, raw)
            return False

        original_message = dispatch.handle_message
        if not getattr(original_message, "__wn4k_notify_admin_tools__", False):

            def handle_message(bot, text, cid, platform="tg", _original=original_message):
                if platform == "tg":
                    try:
                        if dispatch.is_admin(cid, platform):
                            if _dispatch_admin_input(bot, text, cid, platform):
                                return None
                    except Exception as exc:
                        logger.warning("[notify-admin] 处理管理机器人消息失败: %s", exc)
                        try:
                            _send(bot, cid, "❌ 处理失败，请稍后重试。")
                        except Exception:
                            pass
                        return None
                return _original(bot, text, cid, platform)

            handle_message.__wn4k_notify_admin_tools__ = True
            dispatch.handle_message = handle_message

        original_callback = cbdisp.handle_callback
        if not getattr(original_callback, "__wn4k_notify_admin_tools__", False):

            def handle_callback(bot, cq, _original=original_callback):
                try:
                    data = str((cq or {}).get("data") or "")
                except Exception:
                    data = ""
                if data.startswith(_CB_PREFIX):
                    _answer_callback(cq)
                    try:
                        _handle_callback(bot, cq)
                    except Exception as exc:
                        logger.warning("[notify-admin] 处理管理机器人回调失败: %s", exc)
                    return None
                return _original(bot, cq)

            handle_callback.__wn4k_notify_admin_tools__ = True
            cbdisp.handle_callback = handle_callback

        _hooks_installed = True
        logger.info("[notify-admin] 通知机器人管理工具钩子已安装（8 项）")
