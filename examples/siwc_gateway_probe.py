"""Owner-run three-request gateway check. Share only the fixed-status report."""
import argparse
import contextlib
import datetime as dt
import io
import json
import os

import probe


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--report', required=True)
    args = parser.parse_args()
    # Claim the report before any request, so accidental reruns do not dispatch.
    fd = os.open(args.report, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    report = {
        'schema': 1, 'qualification_kind': 'siwc_gateway_text',
        'result': 'failed', 'reason': 'gateway_probe_failed',
        'billing_attribution': 'unverified', 'refresh': 'not_run',
        'recorded_at': dt.datetime.now(dt.timezone.utc).isoformat(),
    }
    os.environ['ROUTEINLET_URL'] = 'http://127.0.0.1:8788'
    try:
        # Suppress request IDs, model output and arbitrary transport exceptions.
        with contextlib.redirect_stdout(io.StringIO()):
            probe.main()
        report.update(result='passed', reason='history_and_incremental_stream_passed')
    except (Exception, KeyboardInterrupt):
        pass
    finally:
        with os.fdopen(fd, 'w') as out:
            json.dump(report, out, sort_keys=True)
            out.write('\n')
    print(json.dumps(report, sort_keys=True))
    return 0 if report['result'] == 'passed' else 1


if __name__ == '__main__':
    raise SystemExit(main())
