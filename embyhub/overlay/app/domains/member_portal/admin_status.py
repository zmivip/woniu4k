"""Read-only, credential-free binding summaries for administrator user lists."""
import json
import os
from collections import Counter
from pathlib import Path

from app.core.config import CONFIG_DIR

PROVIDERS = ('115', 'guangya')


def binding_statuses(users):
    """Join the existing name-keyed store to current Emby IDs in one snapshot.

    Scan each directory once; never decrypt/read credential files or history.
    A binding record plus its active credential file means locally bound, not
    a claim that the provider's remote session is still valid.
    """
    root = Path(os.getenv('MEMBER_PORTAL_DATA', str(Path(CONFIG_DIR) / 'member_portal')))
    directories = {
        '115': (Path(os.getenv('MEMBER_COOKIE_DIR', str(root / 'users'))), '.ck.enc'),
        'guangya': (Path(os.getenv('MEMBER_GY_DIR', str(root / 'gy'))) / 'users', '.json'),
    }
    credentials = {}
    for provider, (directory, suffix) in directories.items():
        try:
            credentials[provider] = {entry.name[:-len(suffix)] for entry in directory.iterdir()
                                     if entry.name.endswith(suffix) and not entry.is_symlink() and entry.is_file()}
        except FileNotFoundError:
            credentials[provider] = set()
        except OSError:
            credentials[provider] = None
    records = {}
    try:
        for path in (root / 'bindings').iterdir():
            if path.suffix != '.json':
                continue
            try:
                if path.is_symlink() or path.stat().st_size > 65536:
                    raise ValueError('Invalid binding record')
                data = json.loads(path.read_text())
                if data.get('member') != path.stem or not isinstance(data.get('providers'), dict):
                    raise ValueError('Invalid binding record')
                records[path.stem] = set(data['providers'])
            except (OSError, ValueError, TypeError, AttributeError):
                records[path.stem] = None
    except FileNotFoundError:
        pass
    except OSError:
        return {str(u['Id']): {p: 'unknown' for p in PROVIDERS} for u in users}
    counts = Counter(u.get('Name') for u in users)
    result = {}
    for user in users:
        name = user.get('Name')
        providers = records.get(name, set())
        result[str(user['Id'])] = {
            p: ('unknown' if counts[name] != 1 or providers is None or credentials[p] is None
                else 'bound' if p in providers and name in credentials[p] else 'unbound')
            for p in PROVIDERS
        }
    return result
