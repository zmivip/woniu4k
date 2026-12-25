"""Official Guangya device flow. Caller MUST hold the shared member flock.

State is root-only, per-member and durable across workers/restarts. Exchange
results survive binding rollback; only a successful policy commit consumes them.
No upstream tokens or device codes are returned or logged.
"""
import base64
import hashlib
import io
import json
import secrets
import time
from urllib.parse import parse_qsl, urlencode, urlsplit, urlunsplit

import qrcode
import requests

from app.domains.member_portal.guangya import CLIENT, ENDPOINT, device_headers
from app.domains.member_portal.storage import MemberStore

DEVICE_ENDPOINT = "https://account.guangyapan.com/v1/auth/device/code"


def _path(root, member):
    MemberStore.validate_name(member)
    return root / "qr-guangya" / (member + ".json")


def _load(root, member):
    try:
        return json.loads(_path(root, member).read_bytes())
    except FileNotFoundError:
        return {}


def _save(root, member, state):
    MemberStore.atomic(_path(root, member), json.dumps(state).encode())


def _get(root, member, user_id, token):
    state = _load(root, member)
    digest = hashlib.sha256(token.encode()).hexdigest()
    if (
        not state.get("digest")
        or not secrets.compare_digest(state["digest"], digest)
        or state.get("user_id") != str(user_id)
        or state.get("expires", 0) <= time.time()
    ):
        raise ValueError("二维码已失效，请重新生成")
    return state


def invalidate(root, member):
    state = _load(root, member)
    if state:
        _save(root, member, {"created": state.get("created", 0)})


def _url(data):
    uri = data.get("verification_uri_complete") or data.get("verification_uri")
    if not isinstance(uri, str) or len(uri) > 8192 or any(ord(c) < 32 for c in uri):
        raise ValueError("光鸭授权地址无效")
    parsed = urlsplit(uri)
    if (
        parsed.scheme != "https"
        or not parsed.hostname
        or not (
            parsed.hostname == "guangyapan.com" or parsed.hostname.endswith(".guangyapan.com")
        )
        or parsed.username
        or parsed.password
        or parsed.port not in (None, 443)
    ):
        raise ValueError("光鸭授权地址无效")
    if not data.get("verification_uri_complete"):
        code = data.get("user_code")
        if not isinstance(code, str) or not code or len(code) > 512:
            raise ValueError("光鸭授权码无效")
        query = [(k, v) for k, v in parse_qsl(parsed.query, keep_blank_values=True) if k != "user_code"]
        uri = urlunsplit(parsed._replace(query=urlencode(query + [("user_code", code)])))
    return uri


def _data(response):
    if response.status_code >= 500 or response.status_code not in (200, 400, 401, 403):
        raise ValueError("光鸭服务暂不可用，请稍后重试")
    data = response.json()
    if not isinstance(data, dict):
        raise ValueError("光鸭响应无效，请稍后重试")
    return data


def start_qr(root, member, user_id):
    old = _load(root, member)
    now = time.time()
    if now - old.get("created", 0) < 15:
        raise ValueError("请求较频繁，请稍后重试")
    headers = device_headers()
    # Persist the throttle before upstream I/O, including failed requests.
    _save(root, member, {**old, "created": now})
    data = _data(
        requests.post(
            DEVICE_ENDPOINT,
            headers=headers,
            json={"scope": "user", "client_id": CLIENT},
            timeout=15,
            allow_redirects=False,
        )
    )
    code = data.get("device_code")
    if not isinstance(code, str) or not code or len(code) > 16384 or data.get("error"):
        raise ValueError("无法获取光鸭授权码，请稍后重试")
    uri = _url(data)
    expires = max(1, min(int(data.get("expires_in") or 120), 600))
    interval = max(2, min(int(data.get("interval") or 5), 30))
    token = secrets.token_urlsafe(32)
    image = io.BytesIO()
    qrcode.make(uri).save(image, format="PNG")
    _save(
        root,
        member,
        {
            "created": now,
            "digest": hashlib.sha256(token.encode()).hexdigest(),
            "user_id": str(user_id),
            "expires": now + expires,
            "interval": interval,
            "next": 0,
            "headers": headers,
            "code": code,
        },
    )
    return {
        "token": token,
        "image": "data:image/png;base64," + base64.b64encode(image.getvalue()).decode(),
        "authorization_url": uri,
        "expires_in": expires,
        "interval": interval,
    }


def poll_qr(root, member, user_id, token):
    state = _get(root, member, user_id, token)
    if state.get("done"):
        return "bound", None
    if state.get("record"):
        return "authorized", state["record"]
    if state["next"] > time.time():
        return "pending", None
    state["next"] = time.time() + state["interval"]
    _save(root, member, state)
    data = _data(
        requests.post(
            ENDPOINT,
            headers=state["headers"],
            json={
                "grant_type": "urn:ietf:params:oauth:grant-type:device_code",
                "device_code": state["code"],
                "client_id": CLIENT,
            },
            timeout=15,
            allow_redirects=False,
        )
    )
    error = data.get("error")
    if error in ("authorization_pending", "slow_down"):
        if error == "slow_down":
            state["interval"] = min(60, state["interval"] + 5)
            state["next"] = time.time() + state["interval"]
            _save(root, member, state)
        return "pending", None
    if error in ("access_denied", "expired_token", "invalid_grant"):
        invalidate(root, member)
        raise ValueError("授权已取消或过期，请重新扫码")
    if error or not data.get("access_token"):
        raise ValueError("光鸭授权暂未确认，请稍后重试")
    # Save immediately, BEFORE me validation and transaction/policy writes.
    state["record"] = {
        "state": {"headers": state["headers"], "client_id": CLIENT, "token_endpoint": ENDPOINT},
        "tokens": {
            "access_token": data["access_token"],
            "refresh_token": data.get("refresh_token", ""),
        },
    }
    state.pop("code", None)
    _save(root, member, state)
    return "authorized", state["record"]


def consume(root, member, user_id, token):
    state = _get(root, member, user_id, token)
    _save(
        root,
        member,
        {
            k: v
            for k, v in dict(state, done=True).items()
            if k not in ("record", "code", "headers")
        },
    )
