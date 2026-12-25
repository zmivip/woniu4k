"""Official 115 authentication; no credential values are returned to the UI."""
import requests

UA = "Mozilla/5.0 115Browser/35.6.0.3"


def sso_valid(result):
    return result.get("state") == 0 and bool((result.get("data") or {}).get("user_id"))


def validate_cookie(cookie):
    response = requests.get(
        "https://passportapi.115.com/app/1.0/web/1.0/check/sso",
        headers={"Cookie": cookie, "User-Agent": UA},
        timeout=12,
        allow_redirects=False,
    )
    response.raise_for_status()
    if not sso_valid(response.json()):
        raise ValueError("115 会话已失效，请重新扫码；原绑定未更改")
