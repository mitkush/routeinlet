"""One owner-run SIWC request; no refresh, retries, or connector dependency."""
import argparse
import datetime as dt
import http.client
import json
import os
from pathlib import Path
import re
import signal
import socket
import stat
import time

HOST = 'api.openai.com'
DEADLINE = 30
LIMIT = 262144
CATALOG_LIMIT = 4 * 1024 * 1024
EVENT_LIMIT = 32768
MARKER = '.routeinlet-standalone-siwc'
CONFIRM = 'PERSONAL ACCOUNT: SAVED APP CREDIT USE IS OFF'


class Stop(Exception):
    pass


def private(path, directory=False):
    info = path.lstat()
    valid = stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode)
    if not valid or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise Stop('private_profile_required')


def read_private(path):
    private(path)
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, 'rb') as f:
        info = os.fstat(f.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise Stop('private_profile_required')
        data = f.read(LIMIT + 1)
    if len(data) > LIMIT:
        raise Stop('credential_invalid')
    return data


def expiry(record):
    try:
        value = dt.datetime.fromisoformat(record['expires_at'].replace('Z', '+00:00'))
        if value.tzinfo is None:
            raise ValueError()
        remaining = value.timestamp() - time.time()
    except (KeyError, ValueError, TypeError, AttributeError):
        raise Stop('access_token_expiry_invalid') from None
    if remaining <= 0:
        raise Stop('access_token_expired')
    if remaining <= DEADLINE + 60:
        raise Stop('access_token_expiring')


def credential(root):
    private(root, True)
    private(root / 'auth', True)
    if read_private(root / MARKER) != b'routeinlet-standalone-siwc-v1\n':
        raise Stop('standalone_profile_required')
    data = json.loads(read_private(root / 'auth/registration.credential'))
    if not isinstance(data, dict) or data.get('kind') != 'routeinlet_standalone_siwc_qualification' or data.get('schema') != 1:
        raise Stop('credential_invalid')
    if data.get('issuer') != 'https://auth.openai.com':
        raise Stop('credential_invalid')
    for key in ('subject', 'client_id', 'access_token'):
        if not isinstance(data.get(key), str) or not data[key] or any(ord(c) < 33 or ord(c) > 126 for c in data[key]):
            raise Stop('credential_invalid')
    if data['client_id'] == 'dynamic_agent_client':
        raise Stop('credential_invalid')
    scopes = data.get('scopes')
    if not isinstance(scopes, list) or not all(isinstance(s, str) for s in scopes) or not {'resource.invoke', 'chatgpt.tokens.use.direct'} <= set(scopes):
        raise Stop('scope_missing')
    expiry(data)
    return data


class Transport:
    """Fixed HTTPS origin, certificate validation, no proxy/redirect/retry support."""
    def __init__(self, token):
        self.token = token
        self.connection = None

    def request(self, method, path, body=None):
        self.close()
        self.connection = http.client.HTTPSConnection(HOST, timeout=DEADLINE)
        headers = {'Authorization': 'Bearer ' + self.token, 'Accept-Encoding': 'identity'}
        if body is not None:
            headers['Content-Type'] = 'application/json'
            body = json.dumps(body).encode()
        self.connection.request(method, path, body, headers)
        return self.connection.getresponse()

    def close(self):
        if self.connection:
            self.connection.close()


def media_type(value):
    """Public, parameter-free media type; never echo arbitrary header text."""
    value = (value or '').split(';')[0].strip().lower()
    if not value:
        return 'missing'
    return value if re.fullmatch(r'[a-z0-9.+-]{1,40}/[a-z0-9.+-]{1,60}', value) else 'unrecognized'


def body_shape(line):
    """Fixed label for the first non-blank body line; the line itself is never stored."""
    if not line:
        return 'empty'
    if re.match(rb'(data|event|id|retry)?:', line):
        return 'sse_fields'
    return 'json_object' if line.startswith(b'{') else 'other'


def stream(response, report=None, declared_sse=True):
    report = {} if report is None else report
    total, event, text_seen, shape = 0, [], False, None
    while True:
        line = response.readline(EVENT_LIMIT + 1)
        total += len(line)
        if shape is None and (not line or line.strip()):
            # Classify before size limits so a large non-stream body is still labelled.
            shape = report['body_shape'] = body_shape(line.lstrip())
            if not declared_sse and shape != 'sse_fields':
                raise Stop('stream_content_type_invalid')
        if total > LIMIT or len(line) > EVENT_LIMIT:
            raise Stop('response_limit_reached')
        if not line:
            raise Stop('stream_incomplete')
        line = line.rstrip(b'\r\n')
        if line.startswith(b'data:'):
            event.append(line[5:].lstrip(b' '))
            if sum(map(len, event)) > EVENT_LIMIT:
                raise Stop('response_limit_reached')
        elif not line and event:
            try:
                item = json.loads(b'\n'.join(event))
            except (ValueError, UnicodeError):
                raise Stop('stream_invalid') from None
            event = []
            if not isinstance(item, dict):
                raise Stop('stream_invalid')
            kind = item.get('type')
            if kind in ('error', 'response.failed', 'response.incomplete'):
                raise Stop('response_failed')
            if kind == 'response.output_text.delta' and isinstance(item.get('delta'), str) and item['delta']:
                text_seen = True
            if kind == 'response.completed':
                if not isinstance(item.get('response'), dict) or item['response'].get('status') != 'completed' or not text_seen:
                    raise Stop('completion_invalid')
                return


def run(root, model, confirm, factory=Transport):
    report = {'schema': 1, 'qualification_kind': 'standalone_siwc_inference',
              'result': 'failed', 'reason': 'not_started', 'inference': 'not_run',
              'funding': 'unverified', 'billing_attribution': 'unverified',
              'refresh': 'not_run', 'recorded_at': dt.datetime.now(dt.timezone.utc).isoformat()}
    transport = None
    diagnostic = {}
    try:
        data = credential(root)
        if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]{0,79}', model):
            raise Stop('model_invalid')
        # No stored assertion or command-line bypass: fresh, interactive owner check.
        started = time.monotonic()
        if confirm() != CONFIRM or time.monotonic() - started > 300:
            raise Stop('funding_unverified')
        expiry(data)
        report['funding'] = 'documented_credit_block_owner_confirmed'
        report['model'] = model
        # Permanent one-attempt marker covers discovery, uncertain delivery and crashes.
        try:
            fd = os.open(root / '.inference-attempted', os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            os.close(fd)
        except FileExistsError:
            raise Stop('new_profile_required') from None
        transport = factory(data['access_token'])
        response = transport.request('GET', '/v1/models')
        if response.status != 200:
            raise Stop('catalog_http_error')
        raw = response.read(CATALOG_LIMIT + 1)
        # Observed bytes, not necessarily the full response size: the read is bounded.
        diagnostic['catalog_bytes_read'] = len(raw)
        if len(raw) > CATALOG_LIMIT:
            raise Stop('catalog_too_large')
        try:
            catalog = json.loads(raw)
        except (ValueError, UnicodeError, RecursionError):
            raise Stop('catalog_format_invalid') from None
        if not isinstance(catalog, dict) or not isinstance(catalog.get('models'), list):
            raise Stop('catalog_format_invalid')
        if not any(isinstance(m, dict) and m.get('slug') == model and m.get('visibility') == 'list' for m in catalog['models']):
            raise Stop('model_unavailable')
        expiry(data)
        report['inference'] = 'attempted'
        response = transport.request('POST', '/v1/responses', {
            'model': model, 'input': [{'role': 'user', 'content': 'Say exactly: Hello, world!'}],
            'store': False, 'stream': True})
        report['http_status'] = response.status
        request_id = response.getheader('x-request-id') or response.getheader('openai-request-id')
        if request_id and re.fullmatch(r'[A-Za-z0-9_-]{1,128}', request_id):
            diagnostic['provider_request_id'] = request_id
        if response.status != 200:
            raise Stop('inference_http_error')
        report['content_type'] = media_type(response.getheader('Content-Type', ''))
        # An SSE-shaped body is parsed even under an unexpected label; completion
        # still requires text plus response.completed within the same limits.
        stream(response, report, report['content_type'] == 'text/event-stream')
        report.update(result='passed', reason='inference_completed', inference='completed')
    except Stop as exc:
        report['reason'] = str(exc)
    except (KeyboardInterrupt, SystemExit):
        report['reason'] = 'cancelled'
    except (TimeoutError, socket.timeout):
        report['reason'] = 'deadline_exceeded'
    except Exception:
        # Never print transport exception text, credential contents or remote bodies.
        report['reason'] = 'local_or_transport_error'
    finally:
        if transport:
            transport.close()
    return report, diagnostic


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--profile', required=True)
    parser.add_argument('--model', required=True)
    args = parser.parse_args()
    root = Path(os.path.abspath(args.profile))

    def confirm():
        if not os.isatty(0):
            return ''
        print('On the SAME personal ChatGPT account used for this fresh sign-in, reload Settings > Usage.')
        print('Verify the SAVED app credit-use switch is OFF. Do not change it during this run.')
        print('Business/workspace accounts and uncertain account selection are not supported. Stop if unsure.')
        print('This permits one model-list GET and at most one inference POST; no refresh or retries.')
        return input('Type exactly: ' + CONFIRM + '\n> ')

    def deadline(*_):
        raise TimeoutError()

    def cancelled(*_):
        raise KeyboardInterrupt()

    # Unix-only pilot: wall-clock alarm also bounds DNS, TLS and slow trickle reads.
    signal.signal(signal.SIGALRM, deadline)
    signal.signal(signal.SIGTERM, cancelled)
    def timed_confirm():
        answer = confirm()
        signal.setitimer(signal.ITIMER_REAL, DEADLINE)
        return answer
    report, diagnostic = run(root, args.model, timed_confirm)
    signal.setitimer(signal.ITIMER_REAL, 0)
    try:
        private(root, True)
        for name, content in [('inference-report.json', report), ('inference-diagnostic.json', diagnostic)]:
            fd = os.open(root / name, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, 'w') as f:
                json.dump(content, f, sort_keys=True)
                f.write('\n')
    except Exception:
        report.update(result='failed', reason='report_write_failed')
    print(json.dumps(report, sort_keys=True))
    return 0 if report['result'] == 'passed' else 1


if __name__ == '__main__':
    raise SystemExit(main())
