# Standalone SIWC qualification

The owner-run 2 December 2026 diagnostic reported `binding_subject_mismatch`:
Codex and SIWC each verified, but their signed subjects differed. This proves
that the attempted association failed, not why the provider issued different
subjects. Workspace and baseline checks were not reached. The existing binding
path remains fail-closed and unchanged.

This separate experiment establishes an SIWC registration on its own verified
issuer, subject, and issued client ID. It does not read, import, compare, or
modify any Codex credential. It cannot establish that the two sign-ins represent
the same person or workspace. A pass here is **not** a pass for Codex binding.

## Scope and storage

`siwc-standalone-qualify` has exactly two explicit operations: `-init` and
`-signin`. Initialization is local. Sign-in performs one authorization-code
exchange using the existing signature/issuer/audience/nonce/time/azp/at_hash
verifier and checks the granted direct-use scope. It uses the existing loopback
callback validation. No server, .env, stores, proxy configuration, model listing,
inference, refresh worker, or reauthorization is started.

The private `auth/registration.credential` record retains the verified identity,
issued client ID, host ID, tokens, scopes, and expiry. It has an explicit
qualification kind, no Codex type/account binding, and no `.json` extension for
connector credential discovery. Do not rename/import it into a connector. The opt-in
[SIWC gateway text pilot](SIWC_Gateway_Pilot.md) is the only gateway integration
for this record; it requires its own owner confirmation and rewrites only the
rotating token fields when it refreshes the login.

Directories are private (0700), files private (0600). A complete credential is
published atomically without replacing an existing target. The implementation
uses a same-directory hard link; filesystems that do not support this operation
fail closed. Reports contain fixed codes/statuses, versions and a timestamp,
never identity values or tokens. The auth directory remains secret.

Each profile allows only one sign-in attempt. The permanent `.signin-attempted`
marker rejects concurrent attempts and reuse after failure, cancellation, crash,
or success. Do not delete it to retry. Create a new profile instead. New attempts
may create additional provider registrations; review/disconnect unwanted test
registrations in your ChatGPT settings. Local cleanup does not revoke them.
A report-write failure is not a pass even if the credential was saved.

## Owner-run test on macOS

Requires Go 1.26.10+, Git, Python 3 (for the preparation tooling), and an available
loopback port 1455. Review the PR and CI first. This block builds everything
before login, creates an isolated worktree/profile, and needs **one** browser
sign-in. No fresh Codex login is involved. After merge, replace the fetch branch
with `main`.

```sh
(
  set -eu
  cd "$HOME/routeinlet"
  git fetch origin main
  RUN_ROOT="$(mktemp -d "$HOME/routeinlet-siwc-standalone.XXXXXX")"
  printf 'Keep this test folder path: %s\n' "$RUN_ROOT"
  git worktree add --detach "$RUN_ROOT/source" FETCH_HEAD
  cd "$RUN_ROOT/source"
  sh scripts/prepare-siwc-connector.sh "$RUN_ROOT/connector"
  (
    cd "$RUN_ROOT/connector"
    go build -buildvcs=false -o siwc-standalone-qualify ./cmd/siwc-standalone-qualify
  )
  "$RUN_ROOT/connector/siwc-standalone-qualify" -profile "$RUN_ROOT/profile" -init
  result=0
  "$RUN_ROOT/connector/siwc-standalone-qualify" -profile "$RUN_ROOT/profile" -signin || result=$?
  cat "$RUN_ROOT/profile/report.json"
  printf '\nQualification exit code: %s\n' "$result"
)
```

Open the printed URL on this Mac, select your intended account and review the
consent. Share **only `report.json`**, not terminal logs, authorization/callback
URLs or the credential record. Keep the working pilot untouched.

Expected report: `qualification_kind: standalone_siwc`, revision `standalone-v1`,
and checks for `registration_callback`, `verified_grant`, `credential_saved`.
A successful `standalone_signin_qualified` records a verified, saved standalone
registration. Reports always state:

- `codex_association: not_attempted`
- `workspace_association: not_established`
- `inference: not_run`, `funding: unverified`, `refresh: not_tested`
- `consent_ui: not_observed` (the tool cannot inspect the browser UI)

A valid subject without a Codex workspace claim can pass this **standalone**
experiment. It still cannot pass the original cross-credential binding check.
Neither a signed claim nor granted scope alone proves included-only funding.

On `token_exchange_scope_or_identity_failed`, registration/callback failure,
`credential_save_failed`, or cancellation, stop and retain the redacted report.
Do not bypass validation, edit identity fields, or substitute email matching.
The next milestone depends on owner review of the live report; no refresh or
inference work is included here.

## Cleanup

After the process exits, the source worktree can be removed while retaining the
private profile and report. Paste only the test folder path printed above.

```sh
(
  set -eu
  printf 'Standalone test folder to clean: '
  IFS= read -r RUN_ROOT
  case "$RUN_ROOT" in
    "$HOME"/routeinlet-siwc-standalone.??????) ;;
    *) echo 'Unexpected path; nothing removed.' >&2; exit 1 ;;
  esac
  test -d "$RUN_ROOT" && test ! -L "$RUN_ROOT"
  cd "$HOME/routeinlet"
  git worktree remove --force "$RUN_ROOT/source"
)
```

This removes source/build output in that worktree, so do not use it if you have
made edits there that you want to keep. The profile and connector remain private
under the test folder. There is no duplicated Codex credential to remove.

## Recorded outcome and next milestone

The [2 December standalone report](pilot-results/2026-12-02-standalone-siwc.json) passed. The [inference funding decision](SIWC_Inference_Decision.md) records the documented credit-use control and the fresh owner check required by the [isolated inference probe](SIWC_Inference_Probe.md).
