"""Read-only per-user activity log aggregation for the admin user list."""
import datetime
import json
import os
import re
from pathlib import Path

from app.core.audit_logger import AUDIT_ACTIONS
from app.core.config import CONFIG_DIR
from app.infra.clients.media_server_client import media_api
from app.infra.db.system_store import system_store

TZ = datetime.timezone(datetime.timedelta(hours=8))
LOGIN_ACTIONS = {"login", "login_failed", "logout", "password_change", "totp_enable", "totp_disable"}
MEMBERSHIP_ACTIONS = {
    "user_create", "user_delete", "user_update", "user_permission_change", "user_action",
    "tag_create", "tag_delete", "invitation_create", "invitation_use", "invitation_delete",
    "points_add", "points_deduct",
}


def _timestamp(value):
    if isinstance(value, (int, float)):
        return float(value)
    text = str(value or "").strip()
    if not text:
        return 0.0
    text = re.sub(r"(\.\d{6})\d+", r"\1", text)
    try:
        parsed = datetime.datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return 0.0
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=TZ)
    return parsed.timestamp()


def _text(value, limit):
    return re.sub(r"\s+", " ", str(value or "")).strip()[:limit]


def _entry(timestamp, category, title, detail="", actor="", source="", status="success"):
    stamp = _timestamp(timestamp)
    return {
        "timestamp": stamp,
        "time": datetime.datetime.fromtimestamp(stamp, TZ).isoformat(timespec="seconds") if stamp > 0 else "",
        "category": category,
        "title": _text(title, 80),
        "detail": _text(detail, 500),
        "actor": _text(actor, 80),
        "source": _text(source, 20),
        "status": "failed" if status == "failed" else "success",
    }


def _emby_activity(user_name):
    if len(user_name) < 2 or user_name in (".", ".."):
        return []
    try:
        response = media_api.get("/System/ActivityLog/Entries?Limit=1000", timeout=20)
    except Exception:
        return []
    if response.status_code != 200:
        return []
    try:
        body = response.json()
    except ValueError:
        return []
    if not isinstance(body, dict):
        return []
    items = body.get("Items") or []
    pattern = re.compile(r"(?<![A-Za-z0-9_-])" + re.escape(user_name) + r"(?![A-Za-z0-9_-])")
    logs = []
    for item in items:
        name = str(item.get("Name") or "")
        if not pattern.search(name):
            continue
        event_type = str(item.get("Type") or "")
        overview = _text(item.get("Overview"), 200)
        detail = name + (" " + overview if overview else "")
        status = "success"
        if event_type.startswith("playback."):
            category = "playback"
            title = "开始播放" if event_type.endswith(".start") else "停止播放" if event_type.endswith(".stop") else "播放活动"
        elif event_type == "user.authenticated":
            category, title = "login", "登录成功"
        elif event_type == "user.authenticationfailed":
            category, title, status = "login", "登录失败", "failed"
        elif event_type in ("user.policyupdated", "user.permissionchanged"):
            category, title = "membership", "权限变更"
        elif event_type == "user.created":
            category, title = "membership", "创建用户"
        elif event_type == "user.deleted":
            category, title = "membership", "删除用户"
        elif event_type == "user.passwordchanged":
            category, title = "login", "修改密码"
        else:
            category, title = "other", event_type or "活动"
        logs.append(_entry(item.get("Date"), category, title, detail, actor=user_name, source="Emby", status=status))
    return logs


def _portal_logs(user_id, user_name, limit):
    try:
        rows = system_store.fetch_all(
            """
            SELECT timestamp, datetime, user_name, action, resource_id, ip_address, details, status
            FROM audit_logs
            WHERE user_name = ? OR user_id = ? OR resource_id = ?
            ORDER BY id DESC LIMIT ?
            """,
            (user_name, user_id, user_id, limit),
        )
    except Exception:
        return []
    logs = []
    for row in rows:
        action = str(row.get("action") or "")
        if action in LOGIN_ACTIONS:
            category = "login"
        elif action in MEMBERSHIP_ACTIONS:
            category = "membership"
        else:
            category = "other"
        details = row.get("details") or ""
        if details:
            try:
                details = json.dumps(json.loads(details), ensure_ascii=False, separators=(",", ":"))
            except (TypeError, ValueError):
                details = str(details)
        parts = []
        if row.get("ip_address"):
            parts.append("IP " + str(row["ip_address"]))
        if details:
            parts.append(str(details))
        logs.append(_entry(
            row.get("timestamp") or row.get("datetime"),
            category,
            AUDIT_ACTIONS.get(action, action),
            " · ".join(parts),
            actor=row.get("user_name") or user_name,
            source="门户",
            status=row.get("status") or "success",
        ))
    return logs


def _admin_logs(user_id, user_name, limit):
    try:
        rows = system_store.fetch_all(
            """
            SELECT created_at, admin_name, action, target_count, details, ip_address
            FROM user_audit_logs
            WHERE target_user_id = ? OR target_user_name = ?
            ORDER BY id DESC LIMIT ?
            """,
            (user_id, user_name, limit),
        )
    except Exception:
        return []
    logs = []
    for row in rows:
        parts = []
        if row.get("target_count") and int(row["target_count"]) > 1:
            parts.append("数量 " + str(row["target_count"]))
        if row.get("details"):
            parts.append(str(row["details"]))
        if row.get("ip_address"):
            parts.append("IP " + str(row["ip_address"]))
        logs.append(_entry(
            row.get("created_at"),
            "membership",
            row.get("action") or "管理操作",
            " · ".join(parts),
            actor=row.get("admin_name") or "管理员",
            source="管理后台",
        ))
    return logs


def _history_files(directory, limit):
    try:
        files = [
            path for path in directory.glob("*.json")
            if path.is_file() and not path.is_symlink() and path.stat().st_size <= 262144
        ]
        return sorted(files, key=lambda path: path.stat().st_mtime, reverse=True)[:limit]
    except OSError:
        return []


def _binding_logs(user_name):
    if not re.fullmatch(r"[A-Za-z0-9_-]{1,64}", user_name):
        return []
    root = Path(os.getenv("MEMBER_PORTAL_DATA", str(Path(CONFIG_DIR) / "member_portal")))
    gy_root = Path(os.getenv("MEMBER_GY_DIR", str(root / "gy")))
    logs = []
    for path in _history_files(root / "history" / user_name, 30):
        try:
            record = json.loads(path.read_text())
        except (OSError, ValueError):
            continue
        if record.get("provider") != "115":
            continue
        logs.append(_entry(
            record.get("created") or path.stat().st_mtime,
            "binding", "115 绑定", "已保存 115 凭据", source="绑定记录",
        ))
    for path in _history_files(gy_root / "history" / user_name, 30):
        logs.append(_entry(path.stat().st_mtime, "binding", "光鸭绑定", "已保存光鸭凭据", source="绑定记录"))
    return logs


def _playback_error_logs(user_id, user_name, limit):
    path = Path(os.getenv("PLAYBACK_ERROR_LOG", "/workspace/data/playback-errors.jsonl"))
    try:
        size = path.stat().st_size
        with path.open("rb") as stream:
            stream.seek(max(0, size - 1024 * 1024))
            lines = stream.read().decode("utf-8", "replace").splitlines()
    except OSError:
        return []
    sources = {"front": "播放前端", "p115": "115代理", "gy": "光鸭代理"}
    reasons = {
        "bad_signature": "签名无效",
        "identity_required": "缺少用户身份",
        "identity_denied": "用户身份校验失败",
        "missing_share_parameters": "缺少分享参数",
        "save_adapter_unavailable": "保存模式不可用",
        "unsupported_mode": "不支持的播放模式",
        "share_lookup_unavailable": "分享链接查询失败",
        "invalid_download_address": "下载地址无效",
        "upstream_request_error": "上游请求创建失败",
        "upstream_unavailable": "上游连接失败",
        "upstream_rejected": "上游拒绝下载",
        "play_authorization_required": "播放授权失败",
        "binding_changed": "绑定已变更",
        "cloud_listing_unavailable": "云端文件列表不可用",
        "file_requires_restore": "文件需要恢复",
        "authorization_revoked": "播放授权已失效",
        "share_unavailable": "分享资源不可用",
        "restore_unavailable": "文件恢复失败",
        "restore_task_failed": "文件恢复任务失败",
        "restored_file_listing_unavailable": "恢复后文件列表不可用",
        "restored_file_identity_ambiguous": "恢复后文件不唯一",
        "cleanup_persist_failed": "清理任务保存失败",
        "download_address_unavailable": "下载地址获取失败",
        "playback_info_unavailable": "播放信息不可用",
        "invalid_playback_info": "播放信息无效",
        "stream_unavailable": "流地址不可用",
        "stream_source_unavailable": "未找到可用流",
        "metadata_request_error": "媒体信息请求失败",
        "metadata_transport_error": "媒体信息连接失败",
        "visibility_denied": "用户无权限播放",
        "metadata_status": "媒体信息状态异常",
        "metadata_invalid": "媒体信息无效",
        "method_not_allowed": "请求方法不支持",
    }
    logs = []
    for line in reversed(lines):
        try:
            entry = json.loads(line)
        except (TypeError, ValueError):
            continue
        if not isinstance(entry, dict):
            continue
        if str(entry.get("user") or "") != user_name and str(entry.get("user_id") or "") != user_id:
            continue
        reason = str(entry.get("error") or "playback_error")
        parts = []
        if entry.get("provider"):
            parts.append("供应商 " + str(entry["provider"]))
        if entry.get("item_id"):
            parts.append("条目 " + str(entry["item_id"]))
        if entry.get("file_id"):
            parts.append("文件 " + str(entry["file_id"]))
        if entry.get("status"):
            parts.append("状态 " + str(entry["status"]))
        parts.append("原因 " + reasons.get(reason, reason))
        logs.append(_entry(
            entry.get("time"),
            "playback",
            "播放错误",
            " · ".join(parts),
            actor=entry.get("user") or user_name,
            source=sources.get(str(entry.get("source") or ""), "播放代理"),
            status="failed",
        ))
        if len(logs) >= 50:
            break
    return logs


def get_user_logs(user_id, user_name, limit=100):
    logs = []
    logs.extend(_emby_activity(user_name))
    logs.extend(_portal_logs(user_id, user_name, limit))
    logs.extend(_admin_logs(user_id, user_name, limit))
    logs.extend(_binding_logs(user_name))
    logs.extend(_playback_error_logs(user_id, user_name, limit))
    logs.sort(key=lambda item: item["timestamp"], reverse=True)
    result = []
    seen = set()
    for item in logs:
        key = (item["category"], item["title"], item["detail"], item["time"])
        if key in seen:
            continue
        seen.add(key)
        result.append(item)
        if len(result) >= limit:
            break
    return result
