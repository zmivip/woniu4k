"""Patch admin bot.html so saved sensitive fields stay visibly filled (WN4K overlay).

Upstream ``setSensitiveInput`` clears config-sourced sensitive inputs whenever the
API returns a masked value (``9145****abcd``) and only shows a placeholder.
After clicking "保存配置" the page re-fetches settings, so the Telegram Bot Token
(and WeCom secrets) appear empty again — users think the Telegram channel config
was not kept. The backend already ignores payloads containing ``****``
(``should_update_sensitive_bot_setting``), so we backfill the masked value into
the password input instead: it renders as dots, survives save/reload, and is
still ignored on save unless the user types a new value.
"""
from pathlib import Path

TEMPLATE = Path("/workspace/templates/bot.html")

OLD = """                        if (value && value.includes('****')) {
                            // 脱敏值，显示占位符
                            el.value = '';  
                            el.placeholder = placeholder;
                        } else {
                            el.value = value || '';  
                        }"""

NEW = """                        if (value && value.includes('****')) {
                            // 脱敏值回填（密码框显示为圆点）；保存时后端识别 **** 自动忽略，避免保存后看起来像被清空
                            el.value = value;
                            el.placeholder = '••••••••（已设置，留空保持不变）';
                        } else {
                            el.value = value || '';
                            el.placeholder = '未设置';
                        }"""


def main() -> None:
    src = TEMPLATE.read_text(encoding="utf-8")
    if NEW in src:
        print("bot.html sensitive-field patch already applied")
        return
    if OLD not in src:
        raise SystemExit("bot.html sensitive-field patch target not found")
    TEMPLATE.write_text(src.replace(OLD, NEW, 1), encoding="utf-8")
    print("bot.html sensitive-field patch applied")


if __name__ == "__main__":
    main()
