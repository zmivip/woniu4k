"""Admin notification bot (``wwwniu2_bot``) usability overlay (WN4K).

The upstream notification bot only answers a fixed command list and never
handles ``/start`` — pressing Telegram's "开始/Start" button therefore gets no
reply at all (the message is dropped, or published to ``bot.admin_message``
which has no consumer). This overlay:

* registers ``/start`` in the bot command menu (``setMyCommands``), and
* answers ``/start`` from admin chats with a short WN4K welcome + help menu.

All failures fall back to the original upstream ``handle_message`` so the
notification pipeline is never broken.
"""
import logging
import threading

logger = logging.getLogger("uvicorn")

_hooks_lock = threading.Lock()
_hooks_installed = False

START_COMMAND = {"command": "start", "description": "🚀 开始 / 使用说明"}

WELCOME_HEADER = (
    "🐌 <b>WN4K 管理端通知机器人</b>\n\n"
    "你好！我是管理端通知机器人，负责推送播放、入库与系统告警，"
    "同时支持以下指令："
)
WELCOME_FOOTER = "💡 发送 /help 可随时重新查看本菜单。"


def _is_start_command(text) -> bool:
    raw = str(text or "").strip()
    if not raw.startswith("/"):
        return False
    head = raw.split(None, 1)[0]
    if "@" in head:
        head = head.split("@", 1)[0]
    return head.lower() == "/start"


def _welcome_text() -> str:
    try:
        from app.bot.notification_bot import notification_bot_info_command_service as info

        help_text = str(getattr(info, "HELP_MESSAGE", "") or "").strip()
    except Exception:
        help_text = ""
    if help_text:
        return f"{WELCOME_HEADER}\n\n{help_text}\n\n{WELCOME_FOOTER}"
    return (
        f"{WELCOME_HEADER}\n\n"
        "/stats /weekly /monthly /yearly - 数据报表\n"
        "/now /latest /recent /search /calendar - 媒体库与状态\n"
        "/check /emby_restart /whois /help - 系统管理\n\n"
        f"{WELCOME_FOOTER}"
    )


def _register_start_command() -> None:
    try:
        from app.bot.notification_bot import (
            notification_bot_command_registration_service as cmd_reg,
        )

        commands = getattr(cmd_reg, "BOT_COMMANDS", None)
        if isinstance(commands, list) and not any(
            isinstance(c, dict) and str(c.get("command", "")).lower() == "start"
            for c in commands
        ):
            commands.insert(0, dict(START_COMMAND))
    except Exception as exc:
        logger.warning("[notify-bot] 注册 /start 菜单失败: %s", exc)


def install_bot_hooks() -> None:
    """Wrap the notification-bot message dispatcher (idempotent)."""
    global _hooks_installed
    with _hooks_lock:
        if _hooks_installed:
            return
        try:
            from app.bot.notification_bot import (
                notification_bot_message_dispatch_service as dispatch,
            )
            import app.bot.notification_bot.bot_service  # noqa: F401
        except Exception as exc:
            logger.warning("[notify-bot] 通知机器人模块不可用，跳过 /start 钩子: %s", exc)
            return

        _register_start_command()

        original = dispatch.handle_message
        if not getattr(original, "__wn4k_notify_start__", False):

            def handle_message(bot, text, cid, platform="tg", _original=original):
                if _is_start_command(text):
                    try:
                        if dispatch.is_admin(cid, platform):
                            bot.send_message(cid, _welcome_text(), platform=platform)
                            return None
                    except Exception as exc:
                        logger.warning("[notify-bot] 处理 /start 失败: %s", exc)
                return _original(bot, text, cid, platform)

            handle_message.__wn4k_notify_start__ = True
            dispatch.handle_message = handle_message

        _hooks_installed = True
        logger.info("[notify-bot] 通知机器人 /start 欢迎钩子已安装")
