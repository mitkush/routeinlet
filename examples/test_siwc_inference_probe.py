import datetime as dt
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import siwc_inference_probe as p


class Response(io.BytesIO):
    status = 200
    content_type = 'text/event-stream'
    def getheader(self, name, default=None):
        headers = {'Content-Type': self.content_type, 'x-request-id': 'req_test'}
        return headers.get(name) if headers.get(name) is not None else default


def events(*items):
    return b''.join(b'data: ' + json.dumps(i).encode() + b'\n\n' for i in items)


GOOD = events({'type': 'response.output_text.delta', 'delta': 'Hello'},
              {'type': 'response.completed', 'response': {'status': 'completed'}})


class ProbeTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        (self.root / 'auth').mkdir(mode=0o700)
        self.write(p.MARKER, 'routeinlet-standalone-siwc-v1\n')
        self.data = dict(schema=1, kind='routeinlet_standalone_siwc_qualification',
                         issuer='https://auth.openai.com', subject='test-subject', client_id='test-client',
                         access_token='SECRET_TEST_TOKEN', scopes=['resource.invoke', 'chatgpt.tokens.use.direct'],
                         expires_at=(dt.datetime.now(dt.timezone.utc) + dt.timedelta(hours=1)).isoformat())
        self.save()
        self.calls = []
        self.body = GOOD
        self.catalog = {'models': [{'slug': 'test-model', 'visibility': 'list'}]}
        self.status = 200
        self.catalog_raw = None
        self.content_type = 'text/event-stream'

    def write(self, name, text):
        path = self.root / name
        path.write_text(text)
        path.chmod(0o600)

    def save(self):
        self.write('auth/registration.credential', json.dumps(self.data))

    def run_probe(self, answer=p.CONFIRM):
        owner = self
        class Fake:
            def __init__(self, token):
                self.token = token
            def request(self, method, path, body=None):
                owner.calls.append((method, path, body))
                catalog_bytes = owner.catalog_raw if owner.catalog_raw is not None else json.dumps(owner.catalog).encode()
                response = Response(catalog_bytes if method == 'GET' else owner.body)
                if method == 'POST':
                    response.status = owner.status
                    response.content_type = owner.content_type
                return response
            def close(self):
                pass
        return p.run(self.root, 'test-model', lambda: answer, Fake)

    def test_success_and_single_dispatch(self):
        before = (self.root / 'auth/registration.credential').read_bytes()
        report, diag = self.run_probe()
        self.assertEqual(report['result'], 'passed')
        self.assertEqual(report['billing_attribution'], 'unverified')
        self.assertEqual(diag, {'provider_request_id': 'req_test',
                                'catalog_bytes_read': len(json.dumps(self.catalog).encode())})
        self.assertEqual([c[0] for c in self.calls], ['GET', 'POST'])
        self.assertEqual(set(self.calls[1][2]), {'model', 'input', 'store', 'stream'})
        self.assertEqual((self.root / 'auth/registration.credential').read_bytes(), before)
        self.assertNotIn('SECRET', json.dumps(report))
        self.assertEqual(self.run_probe()[0]['reason'], 'new_profile_required')
        self.assertEqual(len(self.calls), 2)

    def test_no_funding_evidence_no_network(self):
        self.assertEqual(self.run_probe('')[0]['reason'], 'funding_unverified')
        self.assertFalse(self.calls)

    def test_expiry(self):
        for value, reason in [('invalid', 'access_token_expiry_invalid'),
                              ('2000-01-01T00:00:00Z', 'access_token_expired')]:
            self.data['expires_at'] = value
            self.save()
            self.assertEqual(self.run_probe()[0]['reason'], reason)
        self.assertFalse(self.calls)

    def test_expiry_margin(self):
        with patch.object(p.time, 'time', return_value=1000):
            for seconds, reason in [(0, 'access_token_expired'), (90, 'access_token_expiring')]:
                with self.assertRaisesRegex(p.Stop, reason):
                    p.expiry({'expires_at': dt.datetime.fromtimestamp(1000 + seconds, dt.timezone.utc).isoformat()})
            p.expiry({'expires_at': dt.datetime.fromtimestamp(1091, dt.timezone.utc).isoformat()})

    def test_private_and_symlink(self):
        path = self.root / 'auth/registration.credential'
        path.chmod(0o644)
        self.assertEqual(self.run_probe()[0]['reason'], 'private_profile_required')
        path.rename(self.root / 'target')
        path.symlink_to(self.root / 'target')
        self.assertEqual(self.run_probe()[0]['reason'], 'private_profile_required')
        self.assertFalse(self.calls)

    def test_missing_scope(self):
        self.data['scopes'] = []
        self.save()
        self.assertEqual(self.run_probe()[0]['reason'], 'scope_missing')
        self.assertFalse(self.calls)

    def test_missing_model(self):
        self.catalog = {'models': []}
        self.assertEqual(self.run_probe()[0]['reason'], 'model_unavailable')
        self.assertEqual(len(self.calls), 1)

    def test_admission_error_no_retry_or_body_leak(self):
        self.status = 403
        self.body = b'SECRET_TEST_TOKEN'
        report, _ = self.run_probe()
        self.assertEqual(report['reason'], 'inference_http_error')
        self.assertNotIn('SECRET', json.dumps(report))
        self.assertEqual(len(self.calls), 2)

    def test_stream_failures(self):
        for body, reason in [(b'', 'stream_incomplete'),
                             (events({'type': 'response.failed'}), 'response_failed'),
                             (events({'type': 'response.incomplete'}), 'response_failed'),
                             (b'data: nope\n\n', 'stream_invalid'),
                             (b'x' * (p.EVENT_LIMIT + 1), 'response_limit_reached'),
                             (events({'type': 'response.completed', 'response': {'status': 'completed'}}), 'completion_invalid')]:
            with self.subTest(reason=reason), self.assertRaisesRegex(p.Stop, reason):
                p.stream(Response(body))

    def fresh_attempt(self):
        # Independent fake attempts, never production retry guidance.
        (self.root / '.inference-attempted').unlink()
        self.calls.clear()

    def test_sse_body_accepted_under_any_label(self):
        for header, label in [('text/event-stream; charset=utf-8', 'text/event-stream'),
                              ('TEXT/EVENT-STREAM', 'text/event-stream'),
                              (None, 'missing'),
                              ('application/octet-stream', 'application/octet-stream'),
                              ('application/json', 'application/json')]:
            with self.subTest(header=header):
                self.content_type = header
                self.body = b'\n\nevent: response.output_text.delta\n' + GOOD
                report, _ = self.run_probe()
                self.assertEqual(report['result'], 'passed')
                self.assertEqual((report['content_type'], report['body_shape']), (label, 'sse_fields'))
                self.assertEqual([c[0] for c in self.calls], ['GET', 'POST'])
                self.fresh_attempt()

    def test_non_sse_body_rejected_with_fixed_labels(self):
        for header, body, label, shape in [
                ('application/json', b'{"token": "SECRET_TEST_TOKEN"}', 'application/json', 'json_object'),
                ('application/json', b'{"x": "' + b'S' * (p.EVENT_LIMIT * 2) + b'"}', 'application/json', 'json_object'),
                ('text/html', b'<html>SECRET_TEST_TOKEN', 'text/html', 'other'),
                (None, b'', 'missing', 'empty'),
                ('SECRET_TEST_TOKEN header text', b'{}', 'unrecognized', 'json_object')]:
            with self.subTest(label=label, shape=shape):
                self.content_type = header
                self.body = body
                report, diagnostic = self.run_probe()
                self.assertEqual(report['reason'], 'stream_content_type_invalid')
                self.assertEqual(report['inference'], 'attempted')
                self.assertEqual((report['content_type'], report['body_shape']), (label, shape))
                self.assertNotIn('SECRET', json.dumps([report, diagnostic]))
                self.assertEqual(len(self.calls), 2)
                self.fresh_attempt()

    def test_unlabelled_sse_still_requires_completion(self):
        self.content_type = 'application/octet-stream'
        for body, reason in [(events({'type': 'response.output_text.delta', 'delta': 'Hi'}), 'stream_incomplete'),
                             (events({'type': 'response.failed'}), 'response_failed')]:
            with self.subTest(reason=reason):
                self.body = body
                report, _ = self.run_probe()
                self.assertEqual(report['reason'], reason)
                self.assertEqual(report['result'], 'failed')
                self.fresh_attempt()

    def test_cancel_and_timeout_redacted(self):
        for error, reason in [(KeyboardInterrupt(), 'cancelled'), (TimeoutError('SECRET'), 'deadline_exceeded')]:
            def confirm():
                raise error
            report, _ = p.run(self.root, 'test-model', confirm)
            self.assertEqual(report['reason'], reason)
            self.assertNotIn('SECRET', json.dumps(report))

    def test_transport_fixed_origin_no_redirect(self):
        with patch.object(p.http.client, 'HTTPSConnection') as conn:
            transport = p.Transport('test-token')
            transport.request('GET', '/v1/models')
            conn.assert_called_once_with('api.openai.com', timeout=30)
            self.assertEqual(conn.return_value.request.call_count, 1)

    def test_concurrent_attempts(self):
        from concurrent.futures import ThreadPoolExecutor
        with ThreadPoolExecutor(max_workers=2) as pool:
            reports = list(pool.map(lambda _: self.run_probe()[0], range(2)))
        self.assertEqual(sorted(r['reason'] for r in reports), ['inference_completed', 'new_profile_required'])
        self.assertEqual(len(self.calls), 2)

    def test_total_stream_limit(self):
        with self.assertRaisesRegex(p.Stop, 'response_limit_reached'):
            p.stream(Response(b': keepalive\n\n' * p.LIMIT))

    def test_noninteractive_cli_never_uses_network(self):
        import subprocess
        import sys
        proc = subprocess.run([sys.executable, str(Path(p.__file__)), '--profile', str(self.root),
                               '--model', 'test-model'], input='', capture_output=True, text=True, timeout=5)
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(json.loads(proc.stdout)['reason'], 'funding_unverified')
        self.assertFalse((self.root / '.inference-attempted').exists())
        self.assertEqual((self.root / 'inference-report.json').stat().st_mode & 0o777, 0o600)

    def test_large_valid_catalog(self):
        self.catalog['models'][0]['base_instructions'] = 'x' * 804000
        report, diagnostic = self.run_probe()
        self.assertEqual(report['result'], 'passed')
        self.assertGreater(diagnostic['catalog_bytes_read'], p.LIMIT)
        self.assertEqual(len(self.calls), 2)

    def test_catalog_exact_limit(self):
        raw = json.dumps(self.catalog).encode()
        self.catalog_raw = raw + b' ' * (p.CATALOG_LIMIT - len(raw))
        report, diagnostic = self.run_probe()
        self.assertEqual(report['result'], 'passed')
        self.assertEqual(diagnostic['catalog_bytes_read'], p.CATALOG_LIMIT)

    def test_oversized_catalog_no_inference(self):
        self.catalog_raw = b'x' * (p.CATALOG_LIMIT + 100)
        report, diagnostic = self.run_probe()
        self.assertEqual(report['reason'], 'catalog_too_large')
        self.assertEqual(report['inference'], 'not_run')
        self.assertEqual(diagnostic, {'catalog_bytes_read': p.CATALOG_LIMIT + 1})
        self.assertEqual(len(self.calls), 1)

    def test_invalid_catalog_formats_no_inference(self):
        for raw in (b'not-json SECRET', b'\\xff', b'[]', b'{}',
                    b'{"models": {}}', b'{"models": null}',
                    b'[' * 2000 + b'0' + b']' * 2000):
            with self.subTest(raw_length=len(raw)):
                self.catalog_raw = raw
                report, diagnostic = self.run_probe()
                self.assertEqual(report['reason'], 'catalog_format_invalid')
                self.assertEqual(report['inference'], 'not_run')
                self.assertEqual(diagnostic, {'catalog_bytes_read': len(raw)})
                self.assertNotIn('SECRET', json.dumps([report, diagnostic]))
                self.assertEqual(len(self.calls), 1)
                # Independent fake attempts, never production retry guidance.
                (self.root / '.inference-attempted').unlink()
                self.calls.clear()


if __name__ == '__main__':
    unittest.main()
