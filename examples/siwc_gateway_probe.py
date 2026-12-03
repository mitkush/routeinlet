"""Owner-run three-request gateway check. Share only the fixed-status report."""
import argparse
import contextlib
import datetime as dt
import io
import json
import os
import socket
import urllib.error

import probe

# socket.timeout only became an alias of TimeoutError in Python 3.10.
TIMEOUTS = (TimeoutError, socket.timeout)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--report', required=True)
    args = parser.parse_args()
    # Claim the report before any request, so accidental reruns do not dispatch.
    fd = os.open(args.report, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    report = {
        'schema': 2, 'qualification_kind': 'siwc_gateway_text',
        'stage': 'setup', 'result': 'failed', 'reason': 'gateway_probe_failed',
        'billing_attribution': 'unverified', 'refresh': 'not_observed_by_probe',
        'recorded_at': dt.datetime.now(dt.timezone.utc).isoformat(),
    }
    os.environ['ROUTEINLET_URL'] = 'http://127.0.0.1:8788'
    def stage(value):
        if value in ('turn1', 'turn2', 'long_output'):
            report['stage'] = value

    try:
        # Match the gateway setting; leave room for the initial catalog and
        # for receiving the gateway's fixed idle_timeout error before this
        # client's own socket timeout. Neither is a total stream lifetime.
        idle = int(os.environ.get('ROUTEINLET_SIWC_IDLE_SECONDS', '120'))
        if not 1 <= idle <= 1800:
            raise probe.ProbeFailure('idle_setting_invalid')
        report['idle_timeout_seconds'] = idle
        # Suppress request IDs, model output and arbitrary transport exceptions.
        with contextlib.redirect_stdout(io.StringIO()):
            probe.main(on_stage=stage, timeout=idle + 60)
        report.update(result='passed', stage='completed', reason='history_and_incremental_stream_passed')
    except probe.GatewayError as exc:
        report['reason'] = 'gateway_rejected_or_interrupted'
        report['gateway_error'] = exc.code
    except probe.ProbeFailure as exc:
        allowed = {'answer_format_failed', 'history_check_failed',
                   'long_output_too_short', 'incremental_delivery_inconclusive',
                   'idle_setting_invalid', 'stream_closed_before_done'}
        report['reason'] = str(exc) if str(exc) in allowed else 'gateway_probe_failed'
    except urllib.error.URLError as exc:
        report['reason'] = 'client_timeout' if isinstance(exc.reason, TIMEOUTS) else 'client_transport_error'
    except TIMEOUTS:
        report['reason'] = 'client_timeout'
    except KeyboardInterrupt:
        report['reason'] = 'cancelled'
    except Exception:
        pass
    finally:
        with os.fdopen(fd, 'w') as out:
            json.dump(report, out, sort_keys=True)
            out.write('\n')
    print(json.dumps(report, sort_keys=True))
    return 0 if report['result'] == 'passed' else 1


if __name__ == '__main__':
    raise SystemExit(main())
