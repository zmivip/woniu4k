"""Credential persistence for the member-center provider bindings.

The active credential format follows the woniu4k Go nonce/XOR/base64 contract
(see docs/playback-member.md), so files written here are read by the woniu4k
playback sidecars without any conversion. Only encrypted credentials are stored.
"""
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import time

# Mirrors woniu4k memberNamePattern: ^[A-Za-z0-9_\p{Han}@.-]{2,24}$
_NAME_RE = re.compile(r"[A-Za-z0-9_\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff@.-]{2,24}")


class MemberStore:
    def __init__(self, root, key, cookie_dir=None, gy_dir=None):
        self.root = Path(root)
        self.cookie_dir = Path(cookie_dir) if cookie_dir else self.root / "users"
        self.gy_dir = Path(gy_dir) if gy_dir else self.root / "gy"
        if not key:
            raise ValueError("Credential key required")
        self.key = key

    @staticmethod
    def validate_name(name):
        if (
            not isinstance(name, str)
            or not _NAME_RE.fullmatch(name)
            or ".." in name
            or name.startswith(".")
            or name.lower() in ("default", "__me__")
        ):
            raise ValueError("会员名不合法，暂不支持网盘绑定")
        return name

    def _path(self, name):
        return self.cookie_dir / (self.validate_name(name) + ".ck.enc")

    @staticmethod
    def atomic(path, data):
        path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        temporary = path.with_name("." + path.name + "." + secrets.token_hex(8))
        try:
            fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, "wb") as stream:
                stream.write(data)
                stream.flush()
                os.fsync(stream.fileno())
            os.replace(temporary, path)
        finally:
            temporary.unlink(missing_ok=True)

    def _crypt(self, nonce, data):
        result = bytearray()
        for i in range(0, len(data), 32):
            block = hashlib.sha256(self.key + nonce + (i // 32).to_bytes(8, "big")).digest()
            result.extend(a ^ b for a, b in zip(data[i:i + 32], block))
        return bytes(result)

    def save_cookie(self, name, cookie):
        target = self._path(name)
        if not isinstance(cookie, str) or len(cookie) > 65536 or any(c in cookie for c in "\r\n\x00"):
            raise ValueError("Invalid Cookie")
        pairs = dict(part.strip().split("=", 1) for part in cookie.split(";") if "=" in part)
        if not all(pairs.get(k) for k in ("UID", "CID", "SEID")):
            raise ValueError("Incomplete Cookie")
        # Encrypted history retains credential provenance without plaintext at rest.
        history = self.root / "history" / name / (str(time.time_ns()) + "-" + secrets.token_hex(4) + ".json")
        nonce = secrets.token_bytes(8)
        encrypted = base64.b64encode(nonce + self._crypt(nonce, cookie.encode()))
        history_payload = json.dumps(
            {"provider": "115", "credential": encrypted.decode(), "created": time.time()},
            ensure_ascii=False,
        ).encode()
        self.atomic(history, history_payload)
        self.atomic(target, encrypted)

    def load_cookie(self, name):
        path = self._path(name)
        if not path.exists():
            return ""
        if path.is_symlink() or path.stat().st_size > 131072:
            raise ValueError("Invalid credential file")
        raw = base64.b64decode(path.read_bytes(), validate=True)
        if len(raw) < 9:
            raise ValueError("Invalid credential file")
        return self._crypt(raw[:8], raw[8:]).decode()

    def unbind(self, name, provider):
        self.validate_name(name)
        if provider == "115":
            self._path(name).unlink(missing_ok=True)
        elif provider == "guangya":
            (self.gy_dir / "users" / (name + ".json")).unlink(missing_ok=True)
        else:
            raise ValueError("Unknown provider")
