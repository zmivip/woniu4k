#!/usr/bin/env python3
"""Check tracked files without printing secret values. Not a substitute for review."""
import ipaddress
import pathlib
import re
import subprocess
import sys

root = pathlib.Path(__file__).resolve().parent.parent
files = subprocess.check_output(['git', 'ls-files', '-z'], cwd=root).decode().split('\0')
problems = []
ip_pattern = re.compile(r'(?<![\w.])(?:\d{1,3}\.){3}\d{1,3}(?![\w.])')
patterns = [
    re.compile(r'gh[pousr]_[A-Za-z0-9]{30,}'),
    re.compile(r'github_pat_[A-Za-z0-9_]{30,}'),
    re.compile(r'-----BEGIN (?:[A-Z]+ )*PRIVATE KEY-----'),
    re.compile(r'https?://[^\s/@]+:[^\s/@]+@'),
]

# Tracked files whose names contain "credentials" but only read/replace credentials.
ALLOWED_CREDENTIAL_NAMED = {
    'embyhub/overlay/app/domains/member_portal/admin_credentials.py',
}

# Intentional public IP literals: protocol whitelist hosts, test fixtures, UA/version strings.
ALLOWED_IP_LITERALS = {
    ('internal/app/admin_ops_test.go', '4.8.0.80'): 'Emby version string in test fixture',
    ('internal/app/emby_stats_test.go', '1.2.3.4'): 'test fixture client IP',
    ('internal/app/emby_stats_test.go', '5.6.7.8'): 'test fixture client IP',
    ('embyhub/overlay/app/domains/member_portal/provider_membership.py', '35.6.0.3'): '115Browser UA version',
    ('embyhub/overlay/app/domains/member_portal/providers.py', '35.6.0.3'): '115Browser UA version',
    ('CHANGELOG.md', '101.42.104.195'): 'legacy Guangya STRM carrier host whitelist (documented default)',
    ('docs/playback-member.md', '101.42.104.195'): 'legacy Guangya STRM carrier host whitelist (documented)',
    ('ENV_GUIDE.md', '101.42.104.195'): 'legacy Guangya STRM carrier host whitelist (documented default)',
    ('go-playback/README.md', '101.42.104.195'): 'legacy Guangya STRM carrier host whitelist (documented)',
    ('go-playback/gy_front.go', '101.42.104.195'): 'legacy Guangya STRM carrier host whitelist',
    ('go-playback/gy_front_test.go', '101.42.104.195'): 'test for legacy Guangya STRM carrier host',
    ('internal/app/playback_front.go', '101.42.104.195'): 'legacy Guangya STRM carrier host whitelist',
    ('internal/app/playback_front_test.go', '101.42.104.195'): 'test for legacy Guangya STRM carrier host',
    ('internal/app/sqlutil_test.go', '101.42.104.195'): 'test for legacy Guangya STRM carrier host',
}

for name in filter(None, files):
    p = root / name
    if not p.is_file():
        continue
    if (p.name.startswith('.env') and p.name != '.env.example') or p.name.endswith('.env') or (
        'credentials' in p.name.lower() and name not in ALLOWED_CREDENTIAL_NAMED
    ) or '.key.' in p.name or any(
        part in {'secrets', 'data', 'backups', 'node_modules', '.cache'} for part in p.parts
    ) or p.suffix in {'.key', '.pem', '.crt', '.p12', '.pfx', '.dump', '.db', '.log', '.bak', '.zip', '.gz'}:
        problems.append((name, 'excluded file type/path'))
    raw = p.read_bytes()
    if b'\x00' in raw:
        continue  # binary payloads (e.g. playback/bin/playback) are built from audited source
    content = raw.decode(errors='replace')
    for pattern in patterns:
        if pattern.search(content):
            problems.append((name, 'possible credential'))
    ip_content = re.sub(r'"Version":\s*"[0-9.]+"', '"Version":""', content)
    if name == 'scripts/check-public.py':
        continue  # the allowlist above intentionally contains these literals
    for value in ip_pattern.findall(ip_content):
        try:
            address = ipaddress.ip_address(value)
        except ValueError:
            continue
        if address.is_global and (name, value) not in ALLOWED_IP_LITERALS:
            problems.append((name, 'public IP literal'))
for name, reason in sorted(set(problems)):
    print(f'{name}: {reason}')
print(f'Public-file audit: {len(list(filter(None, files)))} files, {len(set(problems))} findings')
sys.exit(bool(problems))
