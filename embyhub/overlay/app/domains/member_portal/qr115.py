"""Durable 115 QR flow. Callers hold the shared member flock."""
import base64
import hashlib
import io
import json
import secrets
import time

import qrcode
import requests

from app.domains.member_portal import providers
from app.domains.member_portal.storage import MemberStore


def _path(root, member):
    MemberStore.validate_name(member)
    return root / "qr-115" / (member + ".json")


def _load(root, member):
    try:
        return json.loads(_path(root, member).read_bytes())
    except FileNotFoundError:
        return {}


def _save(root, member, state):
    MemberStore.atomic(_path(root, member), json.dumps(state).encode())


def _keystream_xor(key, nonce, data):
    result = bytearray()
    for i in range(0, len(data), 32):
        block = hashlib.sha256(key + nonce + (i // 32).to_bytes(8, "big")).digest()
        result.extend(a ^ b for a, b in zip(data[i:i + 32], block))
    return bytes(result)


def _seal(token, text):
    # Keyed by the browser-held QR token, so the state file alone never holds a
    # plaintext 115 cookie (e.g. if a member is deleted before consume()).
    key = hashlib.sha256(token.encode()).digest()
    nonce = secrets.token_bytes(8)
    return base64.b64encode(nonce + _keystream_xor(key, nonce, text.encode())).decode()


def _open(token, sealed):
    key = hashlib.sha256(token.encode()).digest()
    raw = base64.b64decode(sealed)
    return _keystream_xor(key, raw[:8], raw[8:]).decode()


def invalidate(root, member):
    old = _load(root, member)
    if old:
        _save(root, member, {"created": old.get("created", 0)})


def _get(root, member, user_id, token):
    state = _load(root, member)
    if (
        state.get("user_id") != str(user_id)
        or state.get("expires", 0) <= time.time()
        or not secrets.compare_digest(
            state.get("digest", ""), hashlib.sha256(token.encode()).hexdigest()
        )
    ):
        raise ValueError("二维码已失效，请重新生成")
    return state


def start_qr(root, member, user_id):
    now = time.time()
    old = _load(root, member)
    if now - old.get("created", 0) < 15:
        raise ValueError("请求较频繁，请稍后重试")
    _save(root, member, {"created": now})
    response = providers.requests.get(
        "https://qrcodeapi.115.com/api/1.0/web/1.0/token/",
        headers={"User-Agent": providers.UA},
        timeout=12,
        allow_redirects=False,
    )
    response.raise_for_status()
    data = response.json().get("data") or {}
    if not all(data.get(k) for k in ("uid", "time", "sign", "qrcode")):
        raise ValueError("暂未获取二维码")
    token = secrets.token_urlsafe(32)
    _save(
        root,
        member,
        {
            "created": now,
            "expires": now + 300,
            "user_id": str(user_id),
            "digest": hashlib.sha256(token.encode()).hexdigest(),
            "data": data,
            "next": 0,
        },
    )
    image = io.BytesIO()
    qrcode.make(data["qrcode"]).save(image, format="PNG")
    return {
        "token": token,
        "image": "data:image/png;base64," + base64.b64encode(image.getvalue()).decode(),
        "expires_in": 300,
        "interval": 3,
    }


def poll_qr(root, member, user_id, token):
    state = _get(root, member, user_id, token)
    if state.get("done"):
        return "bound", None
    if state.get("cookie_enc"):
        return "authorized", _open(token, state["cookie_enc"])
    if state["next"] > time.time():
        return "pending", None
    state["next"] = time.time() + 2
    _save(root, member, state)
    data = state["data"]
    try:
        # 115 get/status long-polls (~30s) and answers with empty data when the
        # QR state has not changed; a read timeout simply means "still pending".
        response = providers.requests.get(
            "https://qrcodeapi.115.com/get/status/",
            params={k: data[k] for k in ("uid", "time", "sign")},
            headers={"User-Agent": providers.UA},
            timeout=5,
            allow_redirects=False,
        )
    except requests.exceptions.Timeout:
        return "pending", None
    response.raise_for_status()
    status = (response.json().get("data") or {}).get("status")
    if status in (-1, -2):
        invalidate(root, member)
        raise ValueError("二维码已取消或失效，请重新生成")
    if status != 2:
        return "pending", None
    response = providers.requests.post(
        "https://passportapi.115.com/app/1.0/tv/1.0/login/qrcode/",
        data={"app": "tv", "account": data["uid"]},
        headers={"User-Agent": providers.UA},
        timeout=12,
        allow_redirects=False,
    )
    response.raise_for_status()
    cookies = (response.json().get("data") or {}).get("cookie") or response.cookies.get_dict()
    if not isinstance(cookies, dict) or not all(cookies.get(k) for k in ("UID", "CID", "SEID")):
        raise ValueError("凭据兑换失败，请重新扫码")
    state["cookie_enc"] = _seal(token, "; ".join(str(k) + "=" + str(v) for k, v in cookies.items()))
    state.pop("data", None)
    state.pop("cookie", None)
    _save(root, member, state)
    return "authorized", _open(token, state["cookie_enc"])


def consume(root, member, user_id, token):
    state = _get(root, member, user_id, token)
    _save(
        root,
        member,
        {
            k: v
            for k, v in dict(state, done=True).items()
            if k not in ("cookie", "cookie_enc", "data")
        },
    )
