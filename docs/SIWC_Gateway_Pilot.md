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

Each admitted request performs one GET to `https://api.openai.com/v1/models`,
checks the selected slug has visibility `list`, and then performs at most one
POST to `https://api.openai.com/v1/responses` with `store:false, stream:true`.
It uses the same in-memory standalone access token for both calls. There are
no proxy settings, redirects, automatic retries or alternate credentials.
The protected record is trusted as the output of the verified standalone
qualification tool, not as arbitrary unverified OAuth input. Do not edit it.

Text deltas become chat-completion chunks. A normal `stop` and `[DONE]` require
text plus a complete `response.completed` frame with status `completed`.
`response.incomplete`, `response.failed`, malformed streams and premature EOF
never get a normal stop. After text, fixed error codes are sent as SSE errors;
clients must reject an error or EOF without `[DONE]`. Before text they are JSON
errors. Missing Content-Type is tolerated only by parsing actual SSE frames.
Response bodies, credentials and provider error messages are never logged.
Cancellation closes upstream work; it is not proof that server generation or
account consumption stopped immediately.

A request has a 30-second total deadline across catalog and inference, a 4 MiB
catalog cap, a 256 KiB stream cap and a 32 KiB event cap. These are local resource
limits, **not server-side output-token or spending caps**. Long outputs can fail
these bounds. No unsupported `max_output_tokens` parameter is sent.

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
The server closes after 15 minutes; admission requires 30 seconds left.
A busy request is rejected, not queued. No automatic retry is appropriate.

Expiry is checked at startup, admission and again before inference, with a
90-second margin. Expired/expiring tokens fail closed. The token is never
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
  python3 "$RUN_ROOT/source/examples/siwc_gateway_probe.py" \
    --report "$RUN_ROOT/profile/gateway-report.json"
)
```

This runs the existing probe's two-turn history and incremental long-output
checks: three POSTs total, with no retries. Share **only gateway-report.json**.
A pass does not prove refresh, long-lived operation or billing attribution.
A failure needs review; do not loop the probe or automatically restart. The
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
