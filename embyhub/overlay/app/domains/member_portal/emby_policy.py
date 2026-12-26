"""Apply provider-scoped library permissions to an Emby user and verify them."""
from copy import deepcopy

from app.domains.member_portal.policy import binding_policy


def read_member_policy(media, user_id):
    response = media.get(f"/Users/{user_id}", timeout=5)
    if response.status_code != 200:
        raise RuntimeError("Cannot read Emby user")
    policy = response.json().get("Policy")
    if not isinstance(policy, dict):
        raise RuntimeError("Invalid Emby policy")
    return deepcopy(policy)


def write_member_policy(media, user_id, desired):
    response = media.post(f"/Users/{user_id}/Policy", json=desired, timeout=5)
    if response.status_code not in (200, 204):
        raise RuntimeError("Emby policy update failed")
    actual = read_member_policy(media, user_id)
    # Check every preserved field too: privilege, playback and device restrictions
    # must not be silently lost while changing library access.
    for field, value in desired.items():
        if field == "EnabledFolders":
            matches = isinstance(actual.get(field), list) and set(actual[field]) == set(value)
        else:
            matches = field in actual and actual[field] == value
        if not matches:
            raise RuntimeError(f"Emby policy read-back mismatch: {field}")
    return actual


def sync_member_policy(media, user_id, *, has_115, has_guangya, active):
    libraries_response = media.get("/Library/VirtualFolders", timeout=5)
    if libraries_response.status_code != 200:
        raise RuntimeError("Cannot read Emby libraries")
    libraries = libraries_response.json()
    current = read_member_policy(media, user_id)
    if current.get("IsAdministrator"):
        # Administrators keep unrestricted access; binding only stores
        # credentials for them and must never rewrite their policy.
        return current
    desired = binding_policy(current, libraries, has_115, has_guangya, active)
    desired["IsAdministrator"] = False
    return write_member_policy(media, user_id, desired)
