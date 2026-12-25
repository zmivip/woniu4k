"""Guangya token binding validated against its official account endpoint."""
from pathlib import Path
import json
import secrets

import requests

from app.domains.member_portal.storage import MemberStore

CLIENT = "aMe-8VSlkrbQXpUR"
ENDPOINT = "https://account.guangyapan.com/v1/auth/token"
ACCOUNT = "https://account.guangyapan.com/v1/user/me"


def device_headers():
    device = secrets.token_hex(16)
    return {
        "Content-Type": "application/json",
        "Accept": "application/json",
        "User-Agent": "Mozilla/5.0",
        "X-Client-Id": CLIENT,
        "X-Client-Version": "0.0.1",
        "X-Device-Id": device,
        "X-Device-Sign": "wdi10." + device,
        "X-Device-Model": "chrome%2F147.0.0.0",
        "X-Device-Name": "PC-Chrome",
        "X-Net-Work-Type": "NONE",
        "X-OS-Version": "MacIntel",
        "X-Platform-Version": "1",
        "X-Protocol-Version": "301",
        "X-Provider-Name": "NONE",
        "X-SDK-Version": "9.0.2",
    }


def validate_guangya(record):
    if not isinstance(record, dict):
        raise ValueError("请输入光鸭授权 JSON")
    state = record.get("state") or {}
    tokens = record.get("tokens", record)
    if not isinstance(state, dict) or not isinstance(tokens, dict):
        raise ValueError("光鸭凭据格式无效")
    token = tokens.get("access_token")
    refresh = tokens.get("refresh_token", "")
    if (
        not isinstance(token, str)
        or not token
        or len(token) > 16384
        or any(c in token for c in "\r\n")
    ):
        raise ValueError("光鸭 access_token 无效")
    if not isinstance(refresh, str) or len(refresh) > 16384:
        raise ValueError("光鸭 refresh_token 无效")
    if state.get("token_endpoint", ENDPOINT) != ENDPOINT:
        raise ValueError("仅支持光鸭官方端点")
    headers = device_headers()
    supplied = state.get("headers", {})
    if not isinstance(supplied, dict):
        raise ValueError("光鸭请求头格式无效")
    allowed = {
        "x-client-version",
        "x-device-id",
        "x-device-sign",
        "x-device-model",
        "x-device-name",
        "x-net-work-type",
        "x-os-version",
        "x-platform-version",
        "x-protocol-version",
        "x-provider-name",
        "x-sdk-version",
    }
    for k, v in supplied.items():
        if (
            k.lower() in allowed
            and isinstance(v, str)
            and len(v) < 512
            and not any(c in v for c in "\r\n")
        ):
            canonical = {name.lower(): name for name in headers}.get(k.lower(), k)
            headers[canonical] = v
    headers["X-Client-Id"] = CLIENT
    response = requests.get(
        ACCOUNT,
        headers={**headers, "Authorization": "Bearer " + token},
        timeout=15,
        allow_redirects=False,
    )
    if response.status_code != 200:
        raise ValueError("光鸭授权验证失败，原绑定未更改")
    data = response.json()
    payload = data.get("data", data) if isinstance(data, dict) else None
    if not isinstance(payload, dict) or not payload.get("sub") or data.get("error"):
        raise ValueError("光鸭账号未确认")
    return {
        "generation": secrets.token_hex(16),
        "state": {"headers": headers, "client_id": CLIENT, "token_endpoint": ENDPOINT},
        "tokens": {"access_token": token, "refresh_token": refresh},
    }


def save_guangya(root, member, record, gy_dir=None):
    MemberStore.validate_name(member)
    directory = Path(gy_dir) if gy_dir else root / "gy"
    payload = json.dumps(record, ensure_ascii=False).encode()
    MemberStore.atomic(directory / "history" / member / (record["generation"] + ".json"), payload)
    MemberStore.atomic(directory / "users" / (member + ".json"), payload)
