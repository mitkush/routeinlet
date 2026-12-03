import contextlib
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import siwc_gateway_probe as gateway_probe


class GatewayReportTest(unittest.TestCase):
    def test_fixed_reports_and_no_repeat(self):
        for error in (None, ValueError('secret upstream body')):
            with self.subTest(error=bool(error)), tempfile.TemporaryDirectory() as root:
                report = Path(root) / 'report.json'
                with mock.patch('sys.argv', ['probe', '--report', str(report)]), \
                     mock.patch.object(gateway_probe.probe, 'main', side_effect=error) as run, \
                     mock.patch.dict(os.environ, {}), contextlib.redirect_stdout(io.StringIO()):
                    code = gateway_probe.main()
                    self.assertEqual(code, 1 if error else 0)
                    self.assertEqual(os.environ['ROUTEINLET_URL'], 'http://127.0.0.1:8788')
                    self.assertNotIn('secret', report.read_text())
                    self.assertEqual(json.loads(report.read_text())['result'], 'failed' if error else 'passed')
                    self.assertEqual(report.stat().st_mode & 0o777, 0o600)
                    with self.assertRaises(FileExistsError):
                        gateway_probe.main()
                    run.assert_called_once()
