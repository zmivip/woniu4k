"""Provider ceiling for legacy member policy writers and library visibility."""
import os
from datetime import date
from pathlib import Path

from app.core.config import CONFIG_DIR
from app.domains.member_portal.bindings import BindingStore
from app.domains.member_portal.policy import binding_policy
from app.domains.media_requests import media_request_dao
from app.domains.users import user_dao


def constrain_member_policy(media, user_id, user, policy, *, libraries=None, restore=False):
    """Keep requested restrictions, but never grant beyond current provider bindings.

    A metadata/binding/library read failure propagates: callers must not write an
    unconstrained fallback policy. Administrator accounts retain legacy behavior.
    """
    if user.get('Policy', {}).get('IsAdministrator'):
        return dict(policy)
    # Revocation must still work if provider storage or library discovery is down.
    if policy.get('IsDisabled'):
        return binding_policy(policy, [], False, False, False)
    root = Path(os.getenv('MEMBER_PORTAL_DATA', str(Path(CONFIG_DIR) / 'member_portal')))
    providers = BindingStore(root).get(user['Name'])['providers']
    row = media_request_dao.get_user_status_meta(str(user_id))
    active = not policy.get('IsDisabled', False)
    if row:
        active = active and not row['admin_disabled'] and not (
            row['expire_date'] and date.fromisoformat(row['expire_date']) < date.today())
    if libraries is None:
        response = media.get('/Library/VirtualFolders', timeout=5)
        if response.status_code != 200:
            raise RuntimeError('Cannot read Emby libraries')
        libraries = response.json()
    result = binding_policy(policy, libraries, '115' in providers, 'guangya' in providers, active)
    if restore:
        settings = user_dao.get_user_library_settings(str(user_id))
        if settings:
            allowed = settings['admin_enabled_folders']
            hidden = set((settings['hidden_libraries'] or '').split(','))
            result['EnabledFolders'] = [g for g in result['EnabledFolders']
                if (not allowed or g in allowed.split(',')) and g not in hidden]
    if not restore and not policy.get('EnableAllFolders', True):
        requested = set(policy.get('EnabledFolders', []))
        result['EnabledFolders'] = [g for g in result['EnabledFolders'] if g in requested]
    return result
