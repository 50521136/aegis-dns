#!/usr/bin/env python3
"""Publish the sanitized last 24 hours from the external DoH collector."""

import argparse
from datetime import datetime, timedelta, timezone
import hashlib
import ipaddress
import json
from pathlib import Path
import re
import subprocess
import tempfile
from urllib.parse import urlsplit


def snapshot(directory, now):
    selected = {}
    days = sorted({(now - timedelta(days=1)).date(), now.date()})
    for day in days:
        path = directory / f'probe-{day.isoformat()}.jsonl'
        if not path.is_file():
            continue
        with path.open() as lines:
            for line in lines:
                try:
                    row = json.loads(line)
                    timestamp = datetime.fromisoformat(row['time']).astimezone(timezone.utc)
                except (ValueError, TypeError, KeyError):
                    continue
                if now - timedelta(days=1) <= timestamp <= now:
                    selected[timestamp] = row
    samples = []
    for timestamp in sorted(selected)[-512:]:
        row = selected[timestamp]
        checks = []
        for check in row['hk']:
            name = check['name']
            ident = 'hk-' + hashlib.sha256(name.encode()).hexdigest()[:16]
            checks.append(convert(ident, f'香港 · {name}', 'dns', check))
        for country, check in sorted(row['external'].items()):
            checks.append(convert(country.lower(), {'JP': '东京', 'SG': '新加坡'}.get(country, country), 'path', check))
        samples.append({'time': timestamp.isoformat(), 'checks': checks})
    return {'samples': samples}


def convert(ident, label, scope, check):
    return {'id': ident, 'label': label, 'scope': scope, 'status': check['status'], 'stage': check['stage'],
            **{field: check.get(field) for field in ('tcp_ms', 'tls_ms', 'doh_ms', 'total_ms')}}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--data-dir', required=True, type=Path)
    parser.add_argument('--url', required=True)
    parser.add_argument('--origin', type=ipaddress.IPv4Address)
    parser.add_argument('--key-file', required=True, type=Path)
    parser.add_argument('--ca-file', type=Path)
    args = parser.parse_args()
    url = urlsplit(args.url)
    if (url.scheme != 'https' or not url.hostname or url.username or url.password or url.query or url.fragment
            or url.path != '/api/v1/monitor/doh'):
        parser.error('expected a direct HTTPS DoH monitor upload URL')
    key = args.key_file.read_text().strip()
    if not re.fullmatch(r'[A-Za-z0-9_-]{40,128}', key):
        parser.error('invalid key file')
    body = snapshot(args.data_dir, datetime.now(timezone.utc))
    if not body['samples']:
        parser.error('no monitor samples to upload')
    with tempfile.NamedTemporaryFile(prefix='aegis-doh-', mode='w', encoding='utf-8') as payload:
        json.dump(body, payload, ensure_ascii=False, separators=(',', ':'), allow_nan=False)
        payload.flush()
        cmd = ['/usr/bin/curl', '-q', '--noproxy', '*', '--silent', '--show-error', '--proto', '=https',
               '--config', '-', '--connect-timeout', '5', '--max-time', '15', '--request', 'PUT',
               '--header', 'Content-Type: application/json', '--data-binary', '@' + payload.name,
               '--output', '/dev/null', '--write-out', '%{http_code}']
        if args.origin:
            cmd += ['--resolve', f'{url.hostname}:{url.port or 443}:{args.origin}']
        if args.ca_file:
            cmd += ['--cacert', str(args.ca_file)]
        result = subprocess.run([*cmd, '--url', args.url], input=f'header = "Authorization: Bearer {key}"\n',
                                text=True, stdout=subprocess.PIPE, check=False)
        if result.returncode or result.stdout != '204':
            raise SystemExit(f'DoH monitor upload failed (curl {result.returncode}, HTTP {result.stdout})')


if __name__ == '__main__':
    main()