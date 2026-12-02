# Diagnose the live SIWC binding failure

The two owner-reported runs on 1 December 2026 failed with the schema-1 aggregate
`account_binding_or_save_failed`. That code alone does not identify which claim,
selection, or filesystem check failed. We have not established the live cause.
No credentials or raw claims are needed for this investigation.

Patch 0006 keeps the same binding requirements and reports the first failing
check using a fixed code. It separates lock/read/save failures from identity
failures. It never prints the compared values, hashes, token lengths, claim
payloads, filenames, emails, or underlying provider/filesystem errors.

## What the current documentation establishes

OpenAI's [OSS sign-in guide](https://developers.openai.com/siwc/token-sharing-open-source/sign-in)
(section 4, checked 2 December 2026) uses the validated subject as account
identity and retains the issued client ID to distinguish registrations. It says
subject and email are not workspace identifiers. It does not document that an
SIWC ID token must carry Codex's `chatgpt_account_id` claim or establish a
Codex-to-SIWC cross-client subject mapping.

Therefore missing/different workspace claims or subjects remain plausible,
unconfirmed explanations. Do not treat approving consent with the same visible
account as cryptographic proof of the association. If the report confirms an
incompatible signed identity, keep binding blocked and investigate a supported
association mechanism or a separately scoped SIWC credential model. Do not remove
the checks or start refresh/rotation work to force a pass.

## Owner-run re-test on macOS

Run this in Terminal. It uses a new temporary directory under your home, a new
source worktree, new binaries and fresh login/qualification profiles. It does not
start a server or touch `~/routeinlet-chatgpt-pilot`. Port 1455 must be available.
Requires Go 1.26.10+, Git, Python 3, and OpenSSL. Review the code before signing in.
The branch below is the review branch; after merge, `origin main` can be used.

```sh
(
  set -eu
  cd "$HOME/routeinlet"
  git fetch origin fix/siwc-binding-diagnostics
  RETEST_ROOT="$(mktemp -d "$HOME/routeinlet-siwc-retest.XXXXXX")"
  printf 'Re-test folder (keep this path for cleanup): %s\n' "$RETEST_ROOT"
  git worktree add --detach "$RETEST_ROOT/source" FETCH_HEAD
  cd "$RETEST_ROOT/source"
  go build -buildvcs=false -o routeinlet ./cmd/routeinlet
  sh scripts/prepare-siwc-connector.sh "$RETEST_ROOT/connector"
  (
    cd "$RETEST_ROOT/connector"
    go build -buildvcs=false -o cli-proxy-api ./cmd/server
    go build -buildvcs=false -o siwc-qualify ./cmd/siwc-qualify
  )
  export CONNECTOR_BIN="$RETEST_ROOT/connector/cli-proxy-api"
  export PILOT_DIR="$RETEST_ROOT/fresh-login"
  export ROUTEINLET_CONNECTOR_KEY="$(openssl rand -hex 32)"
  ./routeinlet init-chatgpt-pilot "$PILOT_DIR"
  sh examples/chatgpt-connector.sh login
  SIWC_SOURCE="$(python3 - <<'PY'
import glob, os, sys
files = glob.glob(os.path.join(os.environ['PILOT_DIR'], 'auth', 'codex-*.json'))
if len(files) != 1:
    sys.exit('Expected exactly one fresh credential; stopped.')
print(files[0])
PY
)"
  "$RETEST_ROOT/connector/siwc-qualify" \
    -profile "$RETEST_ROOT/qualification" -credential "$SIWC_SOURCE"
  result=0
  "$RETEST_ROOT/connector/siwc-qualify" \
    -profile "$RETEST_ROOT/qualification" -signin || result=$?
  cat "$RETEST_ROOT/qualification/report.json"
  printf '\nQualification exit code: %s\n' "$result"
)
```

Complete both browser logins promptly. Do not start a connector on the temporary
fresh-login profile. It contains a duplicate of the outer credentials; remove
that temporary fresh-login directory when finished. Keep the qualification
profile private. Deleting a local credential copy does not revoke it.

Share **only `report.json`**, not terminal logs, browser/callback URLs, or auth
files. Expect `schema: 2`, `qualification_revision: binding-diagnostics-v1`, and
all four check fields. No new inference or refresh is performed. Funding remains
unverified; the report is a local observation, not signed attestation.


## Clean up after the run

After both login commands have exited and you have saved the redacted report,
paste the re-test folder path printed at the start of the run. This removes only
the duplicate fresh-login profile and temporary source worktree, including its
build output. The connector checkout and private qualification profile remain.
Do not use this on a worktree containing edits you want to keep.

```sh
(
  set -eu
  printf 'Re-test folder to clean: '
  IFS= read -r RETEST_ROOT
  case "$RETEST_ROOT" in
    "$HOME"/routeinlet-siwc-retest.??????) ;;
    *) echo 'Unexpected re-test path; nothing removed.' >&2; exit 1 ;;
  esac
  test -d "$RETEST_ROOT" && test ! -L "$RETEST_ROOT"
  cd "$HOME/routeinlet"
  git worktree remove --force "$RETEST_ROOT/source"
  rm -rf -- "$RETEST_ROOT/fresh-login"
)
```

Keep the retained qualification profile private; share only its report.json.
Removing these local files does not revoke the remote authorization.

## Fixed failure reasons

Only the first failure is reported; later checks may not have run.

| Reason | Meaning / next action |
| --- | --- |
| `binding_subject_mismatch` | Verified SIWC subject differs from the selected Codex subject. Keep association blocked; investigate supported cross-client association. |
| `binding_workspace_missing` | First binding lacks the required verified SIWC workspace claim. Keep blocked; do not substitute subject or email for workspace. |
| `binding_workspace_mismatch` | Verified workspace differs. Keep blocked and review account/workspace selection. |
| `binding_issuer_mismatch` / `binding_client_mismatch` / `binding_identity_missing` | Internal verified identity or registration is incompatible/incomplete. Stop and retain the redacted report. |
| `binding_selection_changed` | Relevant credential contents changed after selection. Stop competing processes and use a fresh isolated run. |
| `binding_selection_unreadable` | The selection could not be represented for comparison. Treat as an internal failure. |
| `credential_lock_failed` | The write lock could not be acquired. Inspect local profile permissions/lock-file type without sharing its contents. |
| `credential_read_failed` / `credential_invalid` | Locked credential could not be read privately or was no longer a valid unbound Codex credential. Recreate the isolated profile. |
| `credential_save_failed` | Identity and selection checks passed but the atomic save failed. Inspect filesystem permissions and free space. |
| `cancelled_or_timed_out` | Attempt was cancelled or timed out; not an identity mismatch. |
| `account_binding_or_save_failed` | An unrecognized internal failure was sanitized. Do not infer a claim mismatch. |

`checks.account_binding` remains an aggregate check that includes saving.
`checks.verified_grant: passed` records the verified exchange, not permission
for inference or proof of Codex account association. After a passing result,
refresh work can be planned separately; this change does not implement it.
