import contextlib
import io
import json
import os
from pathlib import Path
import socket
import tempfile
import unittest
from unittest import mock
import urllib.error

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

    def test_failure_stage_and_allowlisted_gateway_code(self):
        for failure_stage in ('turn1', 'turn2', 'long_output'):
            for supplied, expected in [('idle_timeout', 'idle_timeout'),
                                       ('secret_account_identifier', 'gateway_error')]:
                with self.subTest(stage=failure_stage, code=expected), tempfile.TemporaryDirectory() as root:
                    report = Path(root) / 'report.json'
                    calls, reference = [], []

                    def turn(messages, **kwargs):
                        stage = ('turn1', 'turn2', 'long_output')[len(calls)]
                        calls.append(stage)
                        if stage == failure_stage:
                            raise gateway_probe.probe.GatewayError(supplied)
                        if stage == 'turn1':
                            reference.append(messages[1]['content'].split()[3].rstrip('.'))
                            return 'OK'
                        return reference[0]

                    with mock.patch('sys.argv', ['probe', '--report', str(report)]), \
                         mock.patch.object(gateway_probe.probe, 'turn', side_effect=turn), \
                         mock.patch.dict(os.environ, {}, clear=True), \
                         contextlib.redirect_stdout(io.StringIO()):
                        self.assertEqual(gateway_probe.main(), 1)
                    result = json.loads(report.read_text())
                    self.assertEqual(result['stage'], failure_stage)
                    self.assertEqual(result['gateway_error'], expected)
                    self.assertNotIn('secret_account_identifier', report.read_text())
                    self.assertEqual(calls[-1], failure_stage)

    def test_client_timeout_and_closed_stream_labels(self):
        cases = [(socket.timeout('secret'), 'client_timeout'),
                 (TimeoutError('secret'), 'client_timeout'),
                 (urllib.error.URLError(socket.timeout('secret')), 'client_timeout'),
                 (urllib.error.URLError(ConnectionRefusedError('secret')), 'client_transport_error'),
                 (gateway_probe.probe.ProbeFailure('stream_closed_before_done'), 'stream_closed_before_done')]
        for error, reason in cases:
            with self.subTest(error=type(error).__name__, reason=reason), tempfile.TemporaryDirectory() as root:
                report = Path(root) / 'report.json'

                def run(on_stage=None, timeout=None):
                    on_stage('long_output')
                    raise error

                with mock.patch('sys.argv', ['probe', '--report', str(report)]), \
                     mock.patch.object(gateway_probe.probe, 'main', side_effect=run), \
                     mock.patch.dict(os.environ, {}, clear=True), \
                     contextlib.redirect_stdout(io.StringIO()):
                    self.assertEqual(gateway_probe.main(), 1)
                result = json.loads(report.read_text())
                self.assertEqual((result['stage'], result['reason']), ('long_output', reason))
                self.assertNotIn('secret', report.read_text())
