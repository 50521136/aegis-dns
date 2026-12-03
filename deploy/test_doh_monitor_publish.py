import json
from datetime import datetime, timedelta, timezone
from pathlib import Path
import tempfile
import unittest

from doh_monitor_publish import snapshot


class PublishSnapshotTest(unittest.TestCase):
    def test_deduplicates_orders_and_keeps_only_monitor_fields(self):
        t = datetime(2026, 12, 3, 10, 0, tzinfo=timezone.utc)
        with tempfile.TemporaryDirectory() as directory:
            data = Path(directory)
            row = {'time': t.isoformat(), 'hk': [{'name': 'www.example.com', 'status': 'ok',
                   'stage': 'dns_answer', 'total_ms': 30, 'peer': '123.1.2.3'}],
                   'external': {'JP': {'status': 'unknown', 'stage': 'probe_provider', 'detail': 'internal'}}}
            old = row | {'time': (t - timedelta(hours=25)).isoformat()}
            newer = row | {'time': (t + timedelta(minutes=3)).isoformat()}
            (data / 'probe-2026-12-03.jsonl').write_text('\n'.join(map(json.dumps, [newer, old, row, newer])) + '\n{')
            out = snapshot(data, t + timedelta(minutes=4))['samples']
        self.assertEqual([r['time'] for r in out], [t.isoformat(), newer['time']])
        dns, path = out[0]['checks']
        self.assertEqual((dns['scope'], path['scope']), ('dns', 'path'))
        self.assertEqual(dns['total_ms'], 30)
        self.assertNotIn('peer', dns)
        self.assertNotIn('detail', path)