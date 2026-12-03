# SIWC gateway text pilot

This opt-in runtime connects your app's streaming `POST /v1/chat/completions`
to standalone SIWC. The existing connector route, connector pin and working
Codex pilot are unchanged. Linux and macOS are supported for this pilot.
Refresh, automatic reauthentication, fallback and production service operation
are outside this PR. Offline tests are not evidence of a live gateway pass.

## Contract

Only `model`, `stream:true`, and nonempty `messages` are accepted. Messages have
only `role` and string `content`; roles are system, user and assistant. System
messages become developer messages in their original positions. Full history
is sent in the Responses input array. Extra parameters (including tools,
temperature, max_tokens and stream_options), nontext inputs and other roles
are rejected before any upstream request. The configured model must match.

The first admitted request performs one GET to `https://api.openai.com/v1/models`,
checks the selected slug has visibility `list`, and caches that successful
check for this session and credential. Failed checks are not cached. Every
admitted request then performs at most one
POST to `https://api.openai.com/v1/responses` with `store:false, stream:true`.
It uses the same in-memory standalone access token for both calls. There are
no proxy settings, redirects, automatic retries or alternate credentials.
The protected record is trusted as the output of the verified standalone
qualification tool, not as arbitrary unverified OAuth input. Do not edit it.

Text deltas become chat-completion chunks. A normal `stop` and `[DONE]` require
text plus a complete `response.completed` frame with status `completed`.
`response.incomplete`, `response.failed`, malformed streams and premature EOF
never get a normal stop. After text, fixed error codes are sent as SSE errors;
clients must reject an error or EOF without `[DONE]`. Before the stream starts they are JSON
errors. Validated nontext events and upstream comments produce content-free
SSE activity comments so the client knows the connection is alive. No upstream
metadata or reasoning text is exposed. Missing Content-Type is tolerated only by parsing actual SSE frames.
Response bodies, credentials and provider error messages are never logged.
Cancellation closes upstream work; it is not proof that server generation or
account consumption stopped immediately.

The catalog has a separate 30-second deadline. Inference has **no total duration
limit**: a silence watchdog starts before dispatch (including waiting for response
headers), then resets on each upstream body read. Its default is 120 seconds.
Set `ROUTEINLET_SIWC_IDLE_SECONDS` to an integer from 1 to 1800 to change it;
use the same value in both terminals. Silent thinking can trigger this local
heuristic; it is not a provider-guaranteed thinking limit. `idle_timeout` is
reported explicitly. Upstream heartbeats count as activity but never as text
or successful completion. User cancellation still cancels upstream immediately.

Connection and TLS establishment retain short timeouts. Each downstream write
and flush has a fresh 30-second deadline so an unread response cannot block
forever; there is no fixed server WriteTimeout cutting off a long answer.
The test wrapper's socket inactivity timeout is the configured silence interval
plus 60 seconds (room for catalog lookup and a gateway error). No total answer
duration is imposed by the wrapper. A 4 MiB catalog cap, a 256 KiB stream cap and
a 32 KiB event cap remain. These are local resource
limits, **not server-side output-token or spending caps**. Long outputs can
still hit the size cap. No unsupported `max_output_tokens` parameter is sent.

Contract references checked 3 December 2026:
- [Models and inference](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference)
- [Preview limitations](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations)
- [Personal-plan app credit controls](https://help.openai.com/en/articles/20001542-using-your-chatgpt-plan-in-other-apps-and-sites)

## Owner confirmation and expiry

`start-siwc PROFILE` reads only the private standalone profile and binds
127.0.0.1:8788. It never starts CLIProxyAPI or reads a Codex profile. A foreground
terminal confirmation is mandatory, within five minutes of the prompt. Reload
Settings > Usage on the **same personal account** used for this profile and
verify the saved global app credit-use switch is OFF. Workspace/Business or
uncertain account selection is unsupported. Keep the switch OFF for the entire
session; stop the gateway before changing it. App percentage and automatic
reload controls are not substitutes for the global app credit-use switch.

The confirmation permits at most **three admitted attempts in 15 minutes**,
serialized one at a time. Each attempt consumes a slot even if its catalog
check, transport or inference fails. Invalid app requests do not consume slots.
Restarting requires another interactive confirmation. This is an owner-run
session budget, not a durable quota or a machine-verified billing control.
At 15 minutes, the server stops accepting connections and new requests, then
waits for the active answer to finish (or hit silence/size/cancellation limits).
The foreground process stays alive during this drain; keep the saved credit
switch OFF until it exits. Expiry during the catalog check prevents the
inference POST; an inference already dispatched can finish.
A busy request is rejected, not queued. No automatic retry is appropriate.

Expiry is checked at startup, admission and again before inference, with a
90-second admission margin. Since answer duration is unbounded, this margin
is not a promise that the token remains valid for the entire stream; a provider
rejection is surfaced without refreshing or retrying. Expired/expiring tokens fail closed. The token is never
refreshed, rewritten or reread during this session. Obtain a new standalone
sign-in in a new directory when necessary. `Gateway-Billing-Source: unknown`
remains honest; `Gateway-Funding-Evidence` records only owner-confirmed control,
not independently established request-level billing attribution.

## Owner-run verification

Review and merge first. Leave the existing pilot running if desired: it uses
8787, while this pilot uses 8788. Do not use an old consumed inference profile.
In terminal 1, paste this block. It builds before signing in and creates a new
isolated profile. Browser sign-in remains entirely on your Mac.

```sh
(
  set -eu
  umask 077
  cd "$HOME/routeinlet"
  git fetch origin main
  RUN_ROOT="$(mktemp -d "$HOME/routeinlet-siwc-gateway.XXXXXX")"
  printf 'Keep this folder path for terminal 2: %s\n' "$RUN_ROOT"
  git worktree add --detach "$RUN_ROOT/source" FETCH_HEAD
  cd "$RUN_ROOT/source"
  go build -buildvcs=false -o routeinlet ./cmd/routeinlet
  sh scripts/prepare-siwc-connector.sh "$RUN_ROOT/connector"
  (
    cd "$RUN_ROOT/connector"
    go build -buildvcs=false -o siwc-standalone-qualify ./cmd/siwc-standalone-qualify
  )
  "$RUN_ROOT/connector/siwc-standalone-qualify" -profile "$RUN_ROOT/profile" -init
  "$RUN_ROOT/connector/siwc-standalone-qualify" -profile "$RUN_ROOT/profile" -signin
  openssl rand -hex 32 > "$RUN_ROOT/gateway.key"
  export ROUTEINLET_KEY="$(cat "$RUN_ROOT/gateway.key")"
  export ROUTEINLET_MODEL=gpt-6.1-sol
  export ROUTEINLET_SIWC_IDLE_SECONDS=120
  ./routeinlet start-siwc "$RUN_ROOT/profile"
)
```

At the interactive prompt, after verifying the account and saved switch, type
exactly this line (not `hi`, not a blank line):

```text
PERSONAL ACCOUNT: SAVED APP CREDIT USE IS OFF
```

Once it says the gateway is listening, in terminal 2:

```sh
(
  set -eu
  printf 'Paste the folder path printed in terminal 1: '
  IFS= read -r RUN_ROOT
  case "$RUN_ROOT" in
    "$HOME"/routeinlet-siwc-gateway.??????) ;;
    *) echo 'Unexpected test folder'; exit 1 ;;
  esac
  export ROUTEINLET_KEY="$(cat "$RUN_ROOT/gateway.key")"
  export ROUTEINLET_MODEL=gpt-6.1-sol
  export ROUTEINLET_SIWC_IDLE_SECONDS=120
  python3 "$RUN_ROOT/source/examples/siwc_gateway_probe.py" \
    --report "$RUN_ROOT/profile/gateway-report.json"
)
```

This runs the existing probe's two-turn history and incremental long-output
checks: three POSTs total, with no retries. Share **only gateway-report.json**.
A pass does not prove refresh, long-lived operation or billing attribution.
A failed schema-2 report identifies `stage` (`turn1`, `turn2`, `long_output`,
or `setup`) and, when available, an explicitly allowlisted `gateway_error`.
Unknown codes become `gateway_error`; exception text and response contents are
never copied. Successful reports use stage `completed`. `idle_timeout_seconds`
records the local setting. A failure needs review; do not loop the probe or automatically restart. The
wrapper claims its report path before dispatch and refuses to overwrite it.
If it is interrupted before writing, an empty report is not a pass.

Stop terminal 1 with Ctrl-C after the test. Review/disconnect unwanted test app
registrations in ChatGPT settings; deleting local files does not revoke them.
After stopping, optionally remove the detached source worktree:

```sh
git -C "$HOME/routeinlet" worktree remove --force "$RUN_ROOT/source"
```

Set RUN_ROOT to the recorded test folder in your current shell first. Retain
only reports you need; the profile and gateway.key are secrets, never commit
or share them. Never remove the working `routeinlet-chatgpt-pilot` directory.

## Recorded outcome

The owner ran gateway commit `e4b363e` locally on 3 December 2026 with a fresh standalone sign-in on a personal account, credit use confirmed OFF, and the default 120-second silence timeout. The existing probe passed through `start-siwc`: exact-format first turn, second-turn recall from history, and incremental long output. The [redacted report](pilot-results/2026-12-03-siwc-gateway.json) records `result: passed` and `stage: completed`, with `billing_attribution: unverified` and `refresh: not_run`. This is one owner-run session, not long-lived operation, refresh behavior or request-level billing attribution.
