# Isolated SIWC sign-in qualification

This milestone checks whether a real SIWC grant can be associated with a fresh
Codex login using the signed identity checks from PR #6. It does **not** establish
inference compatibility, refresh safety, included funding, or hosted/shared-owner
support. The existing pilot remains a separate experiment.

`siwc-qualify` is a standalone executable built from the patched connector. It
has two explicit operations: initialize a new profile locally, then sign in.
It never starts the gateway or connector API, lists models, dispatches inference,
or refreshes tokens. Only the fixed OpenAI authorization/token/JWKS services and
a loopback OAuth callback are involved in sign-in. No store, proxy, `.env`, or
managed deployment settings are loaded by this executable.

## Build

Requires Go 1.26.10+, Git, Python 3 and OpenSSL on macOS or Linux. Run from the
RouteInlet checkout. The preparation directory must not already exist.

```sh
go build -buildvcs=false -o routeinlet ./cmd/routeinlet
sh scripts/prepare-siwc-connector.sh "$HOME/routeinlet-siwc-qualification-build"
(
  cd "$HOME/routeinlet-siwc-qualification-build" &&
  go build -buildvcs=false -o cli-proxy-api ./cmd/server &&
  go build -buildvcs=false -o siwc-qualify ./cmd/siwc-qualify
)
```

The script applies patches 0001–0008 to the pinned connector commit. Keep that
prepared checkout with the binaries. Do not replace the working pilot binary.

## Obtain a fresh login and initialize the test profile

The block runs in a subshell so your existing pilot environment variables remain
unchanged. Both new directories must be absent. This first login is the existing
Codex flow; it is not the SIWC qualification result.

```sh
(
  set -eu
  export CONNECTOR_BIN="$HOME/routeinlet-siwc-qualification-build/cli-proxy-api"
  export PILOT_DIR="$HOME/routeinlet-siwc-fresh-login"
  export ROUTEINLET_CONNECTOR_KEY="$(openssl rand -hex 32)"
  ./routeinlet init-chatgpt-pilot "$PILOT_DIR"
  sh examples/chatgpt-connector.sh login
  SIWC_SOURCE="$(python3 - <<'PY'
import glob, os, sys
paths = glob.glob(os.path.join(os.environ['PILOT_DIR'], 'auth', 'codex-*.json'))
if len(paths) != 1:
    sys.exit('Expected exactly one new Codex credential; initialization stopped.')
print(paths[0])
PY
)"
  "$HOME/routeinlet-siwc-qualification-build/siwc-qualify" \
    -profile "$HOME/routeinlet-siwc-qualification" -credential "$SIWC_SOURCE"
)
```

Initialization makes no network requests. It reads a private regular credential
file, rejects an existing SIWC binding, copies only the required outer credential
fields, and writes a new profile with private directory/file permissions. It
refuses existing destination directories, symlinked source files, and destinations
inside the source auth directory. The source credential is never modified; its
path, email and other unneeded metadata are not retained in the profile.

The initial `report.json` says `not_run`. Local initialization is not verification
of the credential signature or account association.

Initialization leaves two copies of the same Codex credentials, including the
refresh token. Never start the connector on `~/routeinlet-siwc-fresh-login`;
keep it inactive throughout qualification. Once qualification is finished,
delete that temporary fresh-login directory, retaining the qualification profile
privately if needed. Deleting the local copy does not revoke the credentials.
Do not delete or change your separate working pilot.

## Run the SIWC sign-in check

Run this immediately after the fresh login and initialization. The copied Codex
ID token must still be valid; this tool never refreshes it. If it expires, obtain
a fresh isolated login and initialize a new qualification profile using two new
directory names. Expiry can produce `outer_identity_unverified`, although that
code also covers other identity-verification failures.

This command performs real authorization. Open its printed URL in a browser on
**the same computer**, review the requested consent and sign in with the intended
account. Keep the terminal open. Port `127.0.0.1:1455` must be available; another
login attempt using that port must finish first.

```sh
"$HOME/routeinlet-siwc-qualification-build/siwc-qualify" \
  -profile "$HOME/routeinlet-siwc-qualification" -signin
```

The command verifies the selected outer ID token before presenting the SIWC URL.
It uses a fresh state, nonce and PKCE challenge, requires an issued client ID,
verifies the token response and direct-use scope through the existing verifier,
and compares the signed subject/workspace claims. A final check under the
credential write lock rejects changed selections before saving.

Successful binding only updates `auth/credential.json` in this test profile.
No inference follows. An ordinary failure leaves that credential unchanged.
The profile contains real secrets: never commit or share its `auth` directory.
The authorization URL is printed for browser use but is not stored in the report.

Read the redacted result:

```sh
cat "$HOME/routeinlet-siwc-qualification/report.json"
```

Exit codes: `0` for successful initialization or sign-in, `1` for a failed
operation, `2` for invalid command usage. Check `result` to distinguish
`not_run`, `in_progress`, `passed` and `failed`. A report-write failure is an
operation failure even if the isolated credential was already saved; it must
not be treated as qualification success.

## Interpret the report

| Field/check | Meaning |
| --- | --- |
| `outer_identity` | Existing Codex ID token passed signature, audience, time and account checks. |
| `registration_callback` | Callback supplied an issued client ID rather than the dynamic placeholder; grant verification separately authenticates that audience. |
| `verified_grant` | Token exchange, required direct-use scope, and signed ID-token verification all passed. |
| `account_binding` | Signed identity matched the selected account, the selection stayed unchanged, and the isolated credential was saved. |
| `consent_ui: not_observed` | The program cannot observe what the browser displayed; granted scope is the machine-checkable evidence. |
| `inference: not_run` | No model listing or inference was attempted. |
| `funding: unverified` | No claim about included allowance or paid credits. |
| `refresh: not_tested` | Token refresh and rotation qualification remain separate work. |

The report includes only fixed statuses/reason codes, a UTC timestamp, schema
version and connector revision. It contains no email, account/subject/client ID,
credential path, authorization URL, OAuth code, token, nonce, or provider error
body. `report.json` may be shared for review; raw credentials must stay private.
A report is a local observation, not a signed attestation or proof against local
file tampering.

| Failure reason | Next action |
| --- | --- |
| `new_profile_directory_required` | Choose a new directory; initialization never overwrites a profile. |
| `fresh_codex_login_required` | Use a fresh Codex-only login. Already-bound profiles cannot qualify first binding again. |
| `outer_identity_unverified` | Obtain a fresh isolated Codex login. If it still fails, required signed claims may be unsupported. |
| `callback_unavailable` | Check the callback port and retry after the conflicting login ends. |
| `cancelled_or_timed_out` | Sign-in was cancelled or exceeded five minutes. Retry in the same unbound profile. |
| `consent_not_completed` | The provider returned an authorization error; review the browser outcome and retry. |
| `callback_state_mismatch` / `issued_registration_missing` | Start a fresh attempt; do not reuse an earlier callback or edit registration fields. |
| `token_exchange_scope_or_identity_failed` | Exchange, direct-use scope, or signed token verification failed. The report intentionally does not include provider response bodies. |
| `account_binding_or_save_failed` | Signed subject/workspace claims differed or were absent, the selected credential changed, or saving failed. Inspect profile access and retain the failed result for review. |
| `signin_busy_or_interrupted` | Another attempt owns `.signin-active`, or a killed process left it behind. Finish the active attempt; after a crash use a new profile rather than deleting the marker blindly. |

A normal Ctrl-C, SIGTERM (`kill`), or timeout closes the callback listener and releases the active
marker. A hard crash can leave an `in_progress` report; that is not a pass.
After success, retain the profile as evidence rather than signing in again.

Missing/different cross-client identity claims must remain a qualification
failure. Do not remove the comparison or substitute email matching to make a
live check pass. If the provider does not expose compatible claims, the next
step is a supported association mechanism or a separate SIWC credential model.

## Offline validation and next work

```sh
cd "$HOME/routeinlet-siwc-qualification-build"
go test -race ./internal/auth/codex ./cmd/siwc-qualify \
  -run 'Qualification|UsageCannot|InitializationDoesNot' -count=10 -timeout=5m
```

Tests use signed synthetic tokens and mocked network transports, plus a local
callback server. They cover rejected signatures/expiry/scope/nonce/account
claims, stale selection, cancellation, concurrent attempts, private files,
source preservation, redaction and unexpected network destinations. CI runs
these checks on Linux and macOS. No real sign-in is performed by CI.

A live `passed` result qualifies sign-in and the observed account association
only. Next comes refresh identity/rotation safety, then a separately authorized
streaming and funding qualification run.

## Diagnose a failed account binding

Schema 2 adds `qualification_revision: binding-diagnostics-v1` and separate
fixed reason codes for binding, lock, read, and save failures. See
[the isolated re-test commands and reason table](SIWC_Binding_Diagnostics.md).
The four checks, including `verified_grant`, are always present. Do not infer
a specific identity mismatch from a schema-1 aggregate failure.

For a deliberately separate SIWC identity, see [standalone qualification](SIWC_Standalone_Qualification.md).
That result does not qualify or repair Codex-to-SIWC binding.
