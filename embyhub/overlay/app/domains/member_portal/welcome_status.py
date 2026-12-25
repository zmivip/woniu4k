"""Rich status card for the Telegram user bot ``/start`` greeting (WN4K overlay).

Adds an account / netdisk / registration summary to the existing welcome text:

    🆔 用户ID | 123456789
    📊 当前状态 | 已绑定
    🍒 115绑定 | ✅ 已绑定
    🥝 光鸭绑定 | ❌ 未绑定
    ®️ 注册状态 | 开放中
    🎟 总注册限制 | 0（不限）
    👥 已注册人数 | 4
    🎫 可注册席位 | 不限

All values are read defensively from the existing bot / member-portal providers;
any failure falls back to the original upstream ``cmd_start`` implementation.
"""
import html
import logging
import threading

from app.domains.member_portal import netdisk_bind

logger = logging.getLogger("uvicorn")

_hooks_lock = threading.Lock()
_hooks_installed = False

WARNING_LINE = "⚠️ 请先绑定网盘 会员CK 才能播放，未绑定点击播放会被拒绝！"


def _safe(fn, default=None):
    try:
        return fn()
    except Exception:
        return default


def _escape(value) -> str:
    return html.escape(str(value if value is not None else ""))


def _registration_info():
    """Return (open_text, limit_text, count_text, seats_text)."""
    from app.infra.config import user_bot_settings as settings

    open_enabled = bool(_safe(settings.is_user_bot_open_reg_enabled, False))
    max_reg = int(_safe(settings.get_user_bot_max_reg, 0) or 0)
    reg_quota = int(_safe(settings.get_user_bot_reg_quota, 0) or 0)
    batch_used = int(_safe(settings.get_user_bot_registration_batch_used, 0) or 0)

    count = 0
    try:
        from app.bot.user_bot import user_bot_registration_quota_service as quota_service

        count = int(quota_service.get_cached_user_count_for_api() or 0)
    except Exception:
        count = 0

    limit = reg_quota if reg_quota > 0 else max_reg
    if limit > 0:
        if reg_quota > 0:
            used = batch_used
        else:
            used = count
        seats = max(0, limit - used)
        limit_text = str(limit)
        seats_text = str(seats)
    else:
        limit_text = "0（不限）"
        seats_text = "不限"

    return ("开放中" if open_enabled else "已关闭"), limit_text, str(count), seats_text


def _netdisk_status(binding):
    """Return (has_115, has_guangya) for the bound Emby account."""
    if not binding:
        return False, False
    try:
        req = netdisk_bind._BotRequest(binding.get("emby_user_id"), binding.get("emby_username"))
        providers = netdisk_bind._bound_providers(req)
    except Exception:
        providers = []
    return ("115" in providers, "guangya" in providers)


def _status_block(tg_user_id, binding) -> str:
    open_text, limit_text, count_text, seats_text = _registration_info()
    has_115, has_gy = _netdisk_status(binding)
    lines = [
        f"🆔 用户ID | {_escape(tg_user_id)}",
        f"📊 当前状态 | {'已绑定' if binding else '未注册'}",
        f"🍒 115绑定 | {'✅ 已绑定' if has_115 else '❌ 未绑定'}",
        f"🥝 光鸭绑定 | {'✅ 已绑定' if has_gy else '❌ 未绑定'}",
        f"®️ 注册状态 | {open_text}",
        f"🎟 总注册限制 | {limit_text}",
        f"👥 已注册人数 | {count_text}",
        f"🎫 可注册席位 | {seats_text}",
    ]
    return "\n".join(lines)


def _build_welcome(tg_user_id, tg_name, binding) -> str:
    card = _status_block(tg_user_id, binding)
    if binding:
        name = _escape(binding.get("emby_username") or tg_name or "")
        return (
            f"👋 欢迎回来，<b>{name}</b>！\n"
            f"{WARNING_LINE}\n\n"
            f"{card}\n\n"
            "🎬 蜗牛emby 用户自助服务\n"
            "请选择你需要的服务："
        )
    name = _escape(tg_name or "")
    return (
        f"👋 你好 <b>{name}</b>！\n"
        f"{WARNING_LINE}\n\n"
        f"{card}\n\n"
        "🎬 这是 <b>蜗牛emby</b> 用户自助服务机器人\n\n"
        "你还没有绑定账号，请先完成绑定或注册："
    )


def _wrap_cmd_start(original):
    def cmd_start(chat_id, tg_user_id, tg_name="", _original=original):
        from app.bot.user_bot import user_bot_basic_commands_service as basic

        try:
            basic._record_bot_user_provider()(tg_user_id, tg_name)
        except Exception as exc:
            logger.warning("[welcome] 记录机器人用户失败: %s", exc)

        binding = None
        try:
            binding = basic._get_binding_provider()(tg_user_id)
        except Exception as exc:
            logger.warning("[welcome] 读取绑定信息失败: %s", exc)

        try:
            text = _build_welcome(tg_user_id, tg_name, binding)
        except Exception as exc:
            logger.warning("[welcome] 构建欢迎状态卡失败，回退原 /start: %s", exc)
            return _original(chat_id, tg_user_id, tg_name)

        markup = None
        try:
            markup = basic._main_menu_keyboard_provider()(binding)
        except Exception as exc:
            logger.warning("[welcome] 构建主菜单失败: %s", exc)

        send = basic._send_provider()
        try:
            if markup is None:
                send(chat_id, text)
            else:
                send(chat_id, text, reply_markup=markup)
        except Exception:
            try:
                send(chat_id, text)
            except Exception as exc:
                logger.warning("[welcome] 发送 /start 消息失败: %s", exc)

    return cmd_start


def install_bot_hooks() -> None:
    """Wrap the user-bot ``/start`` handler without touching upstream pyc."""
    global _hooks_installed
    with _hooks_lock:
        if _hooks_installed:
            return
        try:
            from app.bot.user_bot import user_bot_basic_commands_service as basic
            import app.bot.user_bot.user_bot_service  # noqa: F401  (wires dependency providers)
        except Exception as exc:
            logger.warning("[welcome] 用户机器人模块不可用，跳过 /start 状态卡钩子: %s", exc)
            return

        original = basic.cmd_start
        if not getattr(original, "__wn4k_welcome__", False):
            wrapped = _wrap_cmd_start(original)
            wrapped.__wn4k_welcome__ = True
            basic.cmd_start = wrapped

        _hooks_installed = True
        logger.info("[welcome] 用户机器人 /start 状态卡钩子已安装")
