"""Best-effort provider membership status for the admin user list.

Only status and expiry are returned to the UI; cookies and tokens never leave
this process. Provider endpoints can change, so an unavailable or ambiguous
response is reported as unknown instead of being treated as a negative result.
"""
import base64
import datetime
import json
import os
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import requests

from app.domains.member_portal.guangya import CLIENT, ENDPOINT, device_headers
from app.domains.member_portal.storage import MemberStore

UA_115 = "Mozilla/5.0 115Browser/35.6.0.3"
BASE_INFO_115 = "https://passportapi.115.com/app/1.0/web/26.0/user/base_info"
NON_VIP_115 = {"原石用户", "非会员", "普通用户"}
ASSETS_GUANGYA = "https://api.guangyapan.com/assets/v1/get_assets"
PROVIDERS = ("115", "guangya")
CACHE_TTL = 6 * 60 * 60
_cache = {}
_cache_lock = threading.RLock()
_executor = ThreadPoolExecutor(max_workers=8, thread_name_prefix="membership")
_pending = set()
_pending_lock = threading.Lock()


def _root():
    return Path(os.getenv("MEMBER_PORTAL_DATA", "/workspace/config/member_portal"))


def _cookie_dir():
    return Path(os.getenv("MEMBER_COOKIE_DIR", str(_root() / "users")))


def _gy_dir():
    return Path(os.getenv("MEMBER_GY_DIR", str(_root() / "gy")))


def _key():
    path = os.getenv("MEMBER_COOKIE_KEY_FILE")
    if path:
        return Path(path).read_bytes()
    return os.getenv("MEMBER_PORTAL_KEY", "").encode()


def _safe_member(member):
    return bool(member) and member not in (".", "..") and not any(c in member for c in "/\\\x00")


def _cached(member, provider, refresh=False):
    if refresh:
        return None
    with _cache_lock:
        item = _cache.get((member, provider))
    if not item or time.time() - item["checked_at"] >= CACHE_TTL:
        return None
    return item


def _store(member, provider, value):
    value = dict(value)
    value["checked_at"] = time.time()
    with _cache_lock:
        _cache[(member, provider)] = value
    return value


def clear_cache():
    with _cache_lock:
        _cache.clear()


def _queue(member, provider):
    if _cached(member, provider) is not None:
        return
    key = (member, provider)
    with _pending_lock:
        if key in _pending:
            return
        _pending.add(key)
    _executor.submit(_run_queued, member, provider, key)


def _run_queued(member, provider, key):
    try:
        _one(member, provider)
    finally:
        with _pending_lock:
            _pending.discard(key)


def _load_cookie(member):
    if not _safe_member(member):
        return ""
    path = _cookie_dir() / (member + ".ck.enc")
    if not path.is_file() or path.is_symlink() or path.stat().st_size > 131072:
        return ""
    raw = base64.b64decode(path.read_bytes(), validate=True)
    if len(raw) < 9:
        raise ValueError("Invalid credential file")
    key = _key()
    if len(key) < 16:
        raise ValueError("Credential key unavailable")
    return MemberStore(_root(), key, cookie_dir=_cookie_dir(), gy_dir=_gy_dir())._crypt(raw[:8], raw[8:]).decode()


def _load_guangya(member):
    if not _safe_member(member):
        return None
    path = _gy_dir() / "users" / (member + ".json")
    if not path.is_file() or path.is_symlink() or path.stat().st_size > 262144:
        return None
    record = json.loads(path.read_text())
    state = record.get("state") or {}
    tokens = record.get("tokens", record)
    if not isinstance(state, dict) or not isinstance(tokens, dict):
        return None
    token = tokens.get("access_token")
    if not isinstance(token, str) or not token or len(token) > 16384:
        return None
    headers = device_headers()
    supplied = state.get("headers", {})
    allowed = {
        "x-client-version", "x-device-id", "x-device-sign", "x-device-model",
        "x-device-name", "x-net-work-type", "x-os-version", "x-platform-version",
        "x-protocol-version", "x-provider-name", "x-sdk-version",
    }
    if isinstance(supplied, dict):
        canonical = {name.lower(): name for name in headers}
        for key, value in supplied.items():
            if key.lower() in allowed and isinstance(value, str) and "\r" not in value and "\n" not in value:
                headers[canonical.get(key.lower(), key)] = value
    headers["X-Client-Id"] = CLIENT
    refresh = tokens.get("refresh_token")
    if not isinstance(refresh, str) or len(refresh) > 16384:
        refresh = ""
    return headers, token, refresh


def _query_115(member):
    cookie = _load_cookie(member)
    if not cookie:
        return {"status": "unknown"}
    response = requests.get(
        BASE_INFO_115,
        params={"_t": int(time.time() * 1000)},
        headers={
            "Cookie": cookie,
            "User-Agent": UA_115,
            "Referer": "https://115.com/",
            "Accept": "application/json, text/plain, */*",
        },
        timeout=10,
        allow_redirects=False,
    )
    if response.status_code in (401, 403):
        return {"status": "expired"}
    if response.status_code != 200:
        return {"status": "unknown"}
    try:
        body = response.json()
    except ValueError:
        return {"status": "unknown"}
    if not isinstance(body, dict):
        return {"status": "unknown"}
    if body.get("state") != 1:
        if body.get("errno") in (40101032, 40101035):
            return {"status": "expired"}
        return {"status": "unknown"}
    data = body.get("data")
    if not isinstance(data, dict):
        return {"status": "unknown"}
    vip_info = data.get("vip_info")
    if not isinstance(vip_info, dict):
        vip_info = {}
    level = str(vip_info.get("level_name") or data.get("vip") or "").strip()
    if not level:
        return {"status": "unknown"}
    if level in NON_VIP_115:
        return {"status": "non_vip", "level": level}
    result = {"status": "vip", "level": level}
    expire = str(vip_info.get("expire_date") or "").strip()
    if expire:
        result["expire"] = expire
    return result


def _guangya_assets(headers, token):
    response = requests.post(
        ASSETS_GUANGYA,
        headers={**headers, "Authorization": "Bearer " + token, "dt": "4"},
        json={},
        timeout=10,
        allow_redirects=False,
    )
    if response.status_code != 200:
        return response.status_code, None
    try:
        body = response.json()
    except ValueError:
        return response.status_code, None
    return response.status_code, body


def _refresh_guangya(headers, refresh):
    if not refresh:
        return None
    response = requests.post(
        ENDPOINT,
        headers=headers,
        json={"grant_type": "refresh_token", "refresh_token": refresh, "client_id": CLIENT},
        timeout=10,
        allow_redirects=False,
    )
    if response.status_code != 200:
        return None
    try:
        body = response.json()
    except ValueError:
        return None
    token = body.get("access_token") if isinstance(body, dict) else None
    return token if isinstance(token, str) and token else None


def _guangya_expire(data):
    timestamp = data.get("vipExpireTime")
    if not isinstance(timestamp, (int, float)) or timestamp <= 0:
        return ""
    timezone = datetime.timezone(datetime.timedelta(hours=8))
    return datetime.datetime.fromtimestamp(timestamp, timezone).strftime("%Y-%m-%d")


def _query_guangya(member):
    loaded = _load_guangya(member)
    if loaded is None:
        return {"status": "unknown"}
    headers, token, refresh = loaded
    http_status, body = _guangya_assets(headers, token)
    if http_status in (401, 403):
        token = _refresh_guangya(headers, refresh)
        if not token:
            return {"status": "expired"}
        http_status, body = _guangya_assets(headers, token)
        if http_status in (401, 403):
            return {"status": "expired"}
    if http_status != 200 or not isinstance(body, dict):
        return {"status": "unknown"}
    if body.get("code") not in (0, None):
        return {"status": "unknown"}
    data = body.get("data")
    if not isinstance(data, dict):
        return {"status": "unknown"}
    statuses = (data.get("vipStatus"), data.get("svipStatus"))
    if 2 in statuses:
        status = "vip"
    elif 3 in statuses:
        status = "expired"
    elif 0 in statuses or 1 in statuses:
        return {"status": "non_vip"}
    else:
        return {"status": "unknown"}
    result = {"status": status}
    expire = _guangya_expire(data)
    if expire:
        result["expire"] = expire
    return result


def _one(member, provider, refresh=False):
    cached = _cached(member, provider, refresh)
    if cached:
        return cached
    try:
        value = _query_115(member) if provider == "115" else _query_guangya(member)
    except Exception:
        value = {"status": "unknown"}
    return _store(member, provider, value)


def membership_statuses(users, bindings, refresh=False):
    if refresh:
        clear_cache()
    names = {str(user.get("Id", "")): str(user.get("Name", "")) for user in users}
    for user in users:
        name = str(user.get("Name", ""))
        uid = str(user.get("Id", ""))
        if not name or not uid or not bindings.get(uid):
            continue
        for provider in PROVIDERS:
            if bindings[uid].get(provider) == "bound":
                _queue(name, provider)
    result = {}
    for user in users:
        uid = str(user.get("Id", ""))
        binding = bindings.get(uid, {})
        result[uid] = {}
        for provider in PROVIDERS:
            state = binding.get(provider)
            if state == "bound":
                result[uid][provider] = _cached(names.get(uid, ""), provider) or {"status": "checking"}
            else:
                result[uid][provider] = {"status": "unknown" if state == "unknown" else "unbound"}
    return result
