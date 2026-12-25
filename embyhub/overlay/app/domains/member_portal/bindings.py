"""Provider binding state shared with woniu4k (bindings/<member>.json)."""
import json
import os
import secrets
import time
from pathlib import Path

from app.domains.member_portal.storage import MemberStore


class BindingStore:
    def __init__(self, root):
        self.root = Path(root)

    def _path(self, member):
        MemberStore.validate_name(member)
        return self.root / "bindings" / (member + ".json")

    def get(self, member):
        path = self._path(member)
        if not path.exists():
            return {"member": member, "providers": {}}
        data = json.loads(path.read_text())
        if data.get("member") != member or not isinstance(data.get("providers"), dict):
            raise ValueError("Invalid binding record")
        return data

    def set_provider(self, member, provider, **metadata):
        if provider not in ("115", "guangya"):
            raise ValueError("Unknown provider")
        record = self.get(member)
        record["providers"][provider] = {"bound_at": int(time.time()), **metadata}
        self._write(member, record)
        return record

    def remove_provider(self, member, provider):
        record = self.get(member)
        record["providers"].pop(provider, None)
        self._write(member, record)
        return record

    def _write(self, member, record):
        path = self._path(member)
        path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        temp = path.with_name("." + path.name + "." + secrets.token_hex(6))
        try:
            fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, "w") as stream:
                json.dump(record, stream, ensure_ascii=False, separators=(",", ":"))
                stream.flush()
                os.fsync(stream.fileno())
            os.replace(temp, path)
        finally:
            temp.unlink(missing_ok=True)
