"""Owner-run Claude text pilot. Requires Python 3 and a running RouteInlet."""
import io
import json
import os
import secrets
import time
import urllib.error
import urllib.request
from http.client import HTTPException


# Only locally defined codes may leave a response through the report wrapper.
GATEWAY_CODES = frozenset("""
invalid_json duplicate_field unsupported_field model_unavailable stream_required
invalid_history unsupported_role text_required method_not_allowed invalid_gateway_key
json_required body_too_large invalid_body request_id_unavailable
funding_confirmation_expired access_token_expired access_token_expiring
siwc_request_in_progress siwc_session_exhausted catalog_transport_error
catalog_timeout catalog_rejected catalog_too_large catalog_format_invalid
request_cancelled idle_timeout siwc_transport_error siwc_request_rejected
response_limit_reached stream_invalid response_failed response_refused
response_incomplete completion_invalid stream_read_error stream_incomplete
siwc_concurrency_limit siwc_signin_required siwc_client_invalid scope_missing
siwc_login_rejected siwc_permission_rejected refresh_unavailable refresh_rejected
refresh_outcome_unknown refresh_lock_failed refresh_marker_failed refresh_persist_failed
refresh_credential_unreadable refresh_token_missing refresh_too_early plan_usage_limit_reached
plan_usage_not_eligible plan_usage_temporarily_unavailable plan_route_unsupported_request
plan_route_not_supported
""".split())


class GatewayError(ValueError):
    def __init__(self, value):
        self.code = value if isinstance(value, str) and value in GATEWAY_CODES else 'gateway_error'
        super().__init__(self.code)


class ProbeFailure(ValueError):
    pass


def gateway_code(item):
    if not isinstance(item, dict) or not isinstance(item.get('error'), dict):
        return None
    return item['error'].get('code')


def events(response):
    """Dispatch complete SSE data events. A blank line completes the event."""
    fields = []
    with io.TextIOWrapper(response, encoding="utf-8-sig", newline=None) as lines:
        for line in lines:
            line = line.rstrip("\n")
            if not line:
                if fields:
                    yield "\n".join(fields)
                    fields.clear()
                continue
            field, _, value = line.partition(":")
            if field == "data":
                fields.append(value[1:] if value.startswith(" ") else value)


def check_arrivals(chars, arrivals):
    # Only non-whitespace text participates. Headers, keepalives, finish
    # events, and a delayed [DONE] cannot make a buffered answer pass.
    span = arrivals[-1] - arrivals[0] if arrivals else 0
    print(f"Long-output timing: {chars} characters, {len(arrivals)} text events, "
          f"{span:.3f}s from first to last text.")
    if len(arrivals) >= 3:
        print(f"Text arrival offsets (seconds): first 0.000, "
              f"middle {arrivals[len(arrivals) // 2] - arrivals[0]:.3f}, last {span:.3f}")
    if chars < 1000:
        raise ProbeFailure("long_output_too_short")
    if not any(t - arrivals[0] >= 0.1 and arrivals[-1] - t >= 0.1 for t in arrivals[1:-1]):
        raise ProbeFailure("incremental_delivery_inconclusive")


def turn(messages, measure_stream=False, timeout=130):
    model = os.environ["ROUTEINLET_MODEL"]
    payload = {"model": model, "messages": messages, "stream": True}
    request = urllib.request.Request(
        os.environ.get("ROUTEINLET_URL", "http://127.0.0.1:8787") + "/v1/chat/completions",
        data=json.dumps(payload).encode(),
        headers={"Authorization": "Bearer " + os.environ["ROUTEINLET_KEY"],
                 "Content-Type": "application/json"},
    )
    fragments = []
    models = set()
    arrivals = []
    finished = False
    try:
        response = urllib.request.urlopen(request, timeout=timeout)
    except urllib.error.HTTPError as exc:
        try:
            code = gateway_code(json.loads(exc.read(4096)))
        except (ValueError, OSError):
            code = None
        finally:
            exc.close()
        raise GatewayError(code) from None
    with response:
        print("request", response.headers["Gateway-Request-Id"],
              "funding", response.headers["Gateway-Billing-Source"])
        for data in events(response):
            if data == "[DONE]":
                if not finished or not fragments:
                    raise ValueError("stream terminated without text or a normal stop")
                answer = "".join(fragments)
                print("reported models", sorted(models), "text deltas", len(fragments))
                if measure_stream:
                    check_arrivals(len(answer.strip()), arrivals)
                return answer
            chunk = json.loads(data)
            if "error" in chunk:
                raise GatewayError(gateway_code(chunk))
            if chunk.get("model"):
                models.add(chunk["model"])
            choices = chunk.get("choices", [])
            if len(choices) > 1:
                raise ValueError("unexpected extra choice in single-answer fixture")
            for choice in choices:
                if choice.get("index", 0) != 0:
                    raise ValueError("unexpected extra choice in single-answer fixture")
                reason = choice.get("finish_reason")
                if reason == "length":
                    raise ValueError("truncated output (finish_reason=length)")
                if reason == "content_filter":
                    raise ValueError("filtered output (finish_reason=content_filter)")
                if reason is not None and reason != "stop":
                    raise ValueError(f"unexpected finish_reason={reason!r}")
                text = choice.get("delta", {}).get("content")
                if text:
                    if finished:
                        raise ValueError("text arrived after finish_reason=stop")
                    fragments.append(text)
                    if measure_stream and text.strip():
                        arrivals.append(time.monotonic())
                if reason == "stop":
                    finished = True
    raise ProbeFailure("stream_closed_before_done")


def main(on_stage=None, timeout=130):
    stage = on_stage or (lambda value: None)
    reference = secrets.token_hex(6)
    history = [
        {"role": "system", "content": "Follow the requested answer format exactly."},
        {"role": "user", "content": f"My reference is {reference}. Reply only with OK."},
    ]
    stage("turn1")
    first = turn(history, timeout=timeout)
    if first.strip() != "OK":
        raise ProbeFailure("answer_format_failed")
    history.extend([{"role": "assistant", "content": first},
                    {"role": "user", "content": "Reply only with my reference."}])
    stage("turn2")
    if turn(history, timeout=timeout).strip() != reference:
        raise ProbeFailure("history_check_failed")
    print("Two-turn history passed.")
    stage("long_output")
    turn([{"role": "user", "content": "Write a 400-word guide to growing tomatoes "
           "from seed. Cover planting, watering, and transplanting."}], measure_stream=True, timeout=timeout)
    print("Incremental text observed at the application. Verify included usage separately.")


if __name__ == "__main__":
    try:
        main()
    except urllib.error.HTTPError as exc:
        raise SystemExit(f"HTTP {exc.code}: {exc.read(1024).decode(errors='replace')}") from None
    except (HTTPException, OSError, ValueError) as exc:
        raise SystemExit(f"Probe failed: {exc}") from None
