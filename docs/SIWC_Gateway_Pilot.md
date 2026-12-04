# SIWC gateway text pilot

This opt-in runtime connects your app's streaming `POST /v1/chat/completions`
to standalone SIWC. The existing connector route, connector pin and working
Codex pilot are unchanged. Linux and macOS are supported for this pilot.
The login refreshes automatically and several requests can run at once.
Reauthorization, paid fallback and background service operation are not
included. Offline tests are not evidence of a live gateway pass.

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
It uses the current standalone access token for both calls. There are
no proxy settings, redirects, automatic retries or alternate credentials.
The protected record is trusted as the output of the verified standalone
qualification tool, not as arbitrary unverified OAuth input. Do not edit it.
The gateway itself rewrites only its rotating token fields (see below).

Text deltas become chat-completion chunks. A normal `stop` and `[DONE]` require
text plus a complete `response.completed` frame with status `completed`.
`response.incomplete`, `response.failed`, malformed streams and premature EOF
never get a normal stop. After text, fixed error codes are sent as SSE errors;
clients must reject an error or EOF without `[DONE]`. Before the stream starts they are JSON
errors with a real HTTP status. Validated nontext events and upstream comments
produce content-free SSE activity comments so the client knows the connection
is alive, but only after 5 seconds without text: OpenAI reports an exhausted plan
as HTTP 200 followed by an in-stream error, and holding activity briefly lets that
error still reach the client as a plain HTTP 429 `plan_usage_limit_reached`
(403, 503 or 400 for the other mapped codes, 504 for `idle_timeout`, 502
otherwise). Silence is still measured on every upstream read. No upstream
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

## Sign in with `routeinlet login`

`routeinlet login NEW_PROFILE` signs in without building the patched connector.
It follows OpenAI's [Registration and sign-in](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)
for open-source tools:

1. Creates a new private profile (`0700`); an existing directory is refused and
   never modified. Generates a host ID, a fresh `state`, `nonce` and PKCE verifier.
2. Listens on `127.0.0.1:1455` (refusing a port already in use, including a
   wildcard listener) and prints the authorization URL with
   `client_id=dynamic_agent_client`, `agent_name_hint=RouteInlet`,
   `ext_agent_host_id`, the identity and plan scopes, `resource`, `state`,
   `nonce` and an S256 challenge.
3. Accepts only a callback with the matching `state` (others get 400 and are
   ignored). `error` stops the attempt; a missing or placeholder client ID is
   rejected.
4. Exchanges the code with the issued client ID, `code_verifier`, the same
   `redirect_uri` and `resource`. No client secret.
5. Verifies the ID token with the standard library: RS256 signature against
   `https://auth.openai.com/.well-known/jwks.json` (no redirects, 2048-bit
   minimum), issuer, audience equal to the issued client ID, `azp`, expiry,
   issued-at and not-before within 5 seconds, subject, nonce and `at_hash`.
   Then requires the `chatgpt.tokens.use.direct` and `resource.invoke` scopes.
6. Saves the record atomically and `0600` in the format `start-siwc` reads:
   identity, issued client ID, host ID, ID token, tokens, scopes and expiry.
   Email is not stored.

Any failure (including cancellation or the 5-minute timeout) removes the new
profile and reports one fixed code: `new_profile_directory_required`,
`callback_port_unavailable`, `signin_cancelled_or_timed_out`,
`consent_not_completed`, `issued_registration_missing`, `token_exchange_failed`,
`id_token_invalid`, `plan_usage_not_granted` or `credential_save_failed`.
Reauthorizing an existing registration is not included: sign in to a new
profile instead. Each new sign-in can create a registration you may later
disconnect in ChatGPT settings.

## Owner confirmation and expiry

`start-siwc PROFILE` reads only the private standalone profile and binds
127.0.0.1:8788. It never starts CLIProxyAPI or reads a Codex profile. A foreground
terminal confirmation is mandatory, within five minutes of the prompt. Reload
Settings > Usage on the **same personal account** used for this profile and
verify the saved global app credit-use switch is OFF. Workspace/Business or
uncertain account selection is unsupported. Keep the switch OFF for the entire
session; stop the gateway before changing it. App percentage and automatic
reload controls are not substitutes for the global app credit-use switch.

The confirmation is asked once per start. The gateway then runs until Ctrl-C
(or SIGTERM), which stops accepting requests and waits for active answers to
finish. There is no session time limit or request count. Up to
`ROUTEINLET_SIWC_MAX_CONCURRENT` requests (1–32, default 4) run at once; more
are rejected immediately with 429 `siwc_concurrency_limit`, not queued. Invalid
app requests are rejected before any upstream call. Restarting requires another
confirmation. This is owner evidence, not a machine-verified billing control.

### Login refresh

OpenAI access tokens last one hour; refresh tokens last 30 days and are replaced
on every refresh ([Token reference](https://developers.openai.com/siwc/token-sharing-open-source/token-reference),
[Refreshing tokens](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions#refreshing-tokens)).
Before a request, and at startup, the gateway refreshes when less than five
minutes remain, honoring any provider `earliest_refresh_at`. It sends
`grant_type=refresh_token`, the issued client ID, the saved refresh token and
`resource=https://api.openai.com/v1` to `https://auth.openai.com/api/accounts/oauth/token`,
with no scope. An expired access token at startup is refreshed instead of failing.

- Refreshes are serialized inside the process and across processes by a lock
  file in the profile's `auth` directory. Before refreshing, the gateway rereads
  the saved credential and adopts a rotation made by another process.
- On success, the access token, replacement refresh token, expiry, scopes and
  `earliest_refresh_at` are written together, atomically and `0600`. Identity,
  issued client ID, host ID and the original ID token are kept unchanged; a
  refreshed ID token is not treated as identity evidence. A rotation is saved
  even if the plan scope disappeared, which then reports `scope_missing`.
- `invalid_grant`, `invalid_refresh_token`, `token_expired`, `refresh_token_expired`,
  `refresh_token_invalidated` and `refresh_token_reused` mean the login is
  unusable: every request then returns 401 `siwc_signin_required`.
  `invalid_client` returns `siwc_client_invalid`. This state is saved as
  `auth/.signin-required`, so requests waiting for the refresh lock, other
  processes and restarts never send the dead token again; `start-siwc` refuses
  to start on such a profile. Every request checks this file first, so a
  gateway already running on the same profile stops using the token set at
  once, even if its access token has not expired. Sign in again into a new profile.
- A marker file records a refresh in flight. If the outcome is unknown, the
  marker stays and the refresh token is **never replayed**, including after a
  restart, because a replay can revoke the whole session. Unknown means: a
  connection lost after sending, a malformed success, **any 5xx** (it can arrive
  after the server already rotated the token) and any 4xx other than the
  dead-token codes above. Requests continue while the current access token is
  usable, then report `refresh_outcome_unknown`. Sign in again. A rare server
  error can therefore require a new sign-in; this is deliberate.
- Only a refresh that never reached the server (DNS or connection failure) is
  retried on a later request; a still-usable token keeps working meanwhile.
- `earliest_refresh_at` is never violated. Inside the five-minute window a
  usable token waits quietly; an expiring, expired or rejected token reports
  `refresh_too_early` without sending a refresh.
- When OpenAI rejects an access token with 401, that request fails without a
  retry and the next request refreshes first.

### Plan usage errors

Documented plan-usage codes become fixed gateway codes, before or inside the
stream ([Errors and recovery](https://developers.openai.com/siwc/token-sharing-open-source/errors-and-recovery)).
Provider messages and bodies are never forwarded.

| OpenAI code | Gateway code | HTTP |
| --- | --- | --- |
| `subscription_sharing_usage_limit_exceeded` | `plan_usage_limit_reached` | 429 |
| `subscription_sharing_user_not_eligible` | `plan_usage_not_eligible` | 403 |
| `subscription_sharing_usage_unavailable`, `subscription_sharing_user_unavailable` | `plan_usage_temporarily_unavailable` | 503 |
| `subscription_sharing_unsupported_capability` | `plan_route_unsupported_request` | 400 |
| `subscription_sharing_route_not_supported` | `plan_route_not_supported` | 403 |
| `subscription_sharing_invalid_user` | `siwc_login_rejected` | 401 |
| `chatpass_v2_scope_not_authorized`, `chatpass_v2_invalid_authorization_context` | `siwc_permission_rejected` | 403 |

A provider `Retry-After` given in whole seconds is passed through; dates are
dropped. No reset time is inferred. Inside a stream, mapped codes arrive as an
SSE error without `[DONE]`. Other failures keep `siwc_request_rejected` or
`response_failed`.

`Gateway-Billing-Source: unknown` remains honest; `Gateway-Funding-Evidence`
records only owner-confirmed control, not request-level billing attribution.

## Owner-run verification

Review and merge first. Leave the existing pilot running if desired: it uses
8787, while this pilot uses 8788. In terminal 1, paste this block. It builds,
signs in with `routeinlet login` into a new isolated profile (no connector build)
and starts the gateway. Browser sign-in remains entirely on your Mac.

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
  ./routeinlet login "$RUN_ROOT/profile"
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

## Recorded refresh outcome

On 3 December 2026 the owner started the PR #15 gateway on the profile from the earlier gateway test. Its one-hour access token had expired; the refresh token was still valid. The gateway refreshed at startup (11:54:37 UTC) with no new sign-in, saved a new access token valid for about an hour together with the replacement refresh token and `earliest_refresh_at`, kept the file `0600` and left no in-flight marker. The existing probe then passed through the refreshed login. The [redacted record](pilot-results/2026-12-03-siwc-gateway-refresh.json) holds only statuses and timestamps. The probe report's former `refresh: not_run` label was a fixed wrapper value; it now reads `not_observed_by_probe`.

## Recorded login outcome

On 3 December 2026 the owner built the PR #16 branch, ran `routeinlet login` into a new profile on a personal account (credit use confirmed OFF), then `start-siwc` on that profile. No connector was built. The saved record has kind `routeinlet_siwc_login`, an issued client ID, a `urn:uuid` host ID, the plan scope and no email, with `0700`/`0700`/`0600` modes. The existing probe then passed history and incremental streaming. The [redacted record](pilot-results/2026-12-03-siwc-login.json) contains only statuses and timestamps.

## Recorded plan-limit outcome

On 3 December 2026 the owner signed in with `routeinlet login` on a personal account whose five-hour plan limit was exhausted (credit use confirmed OFF) and sent one request. OpenAI accepted it with HTTP 200, sent three nontext events, then an in-stream limit error. The gateway translated it to `plan_usage_limit_reached` with no `[DONE]`, and no answer or credit use followed. Because the activity comments had already committed a 200, the client saw `HTTP 200` plus an SSE error. The 5-second activity hold described above was added afterwards. Re-run on the same account with commit `06edc67`, the same request returned a plain `HTTP 429` with `{"error":{"code":"plan_usage_limit_reached"}}` and no stream. The [redacted record](pilot-results/2026-12-03-siwc-plan-limit.json) contains only statuses.
