# Owner-run standalone SIWC inference probe

This is one local personal-plan experiment, not gateway integration. It does not modify the Codex pilot, refresh a token, change account settings, or import a standalone credential into CLIProxyAPI.

## Funding evidence and limits

OpenAI's [personal-plan app usage guide](https://help.openai.com/en/articles/20001542-using-your-chatgpt-plan-in-other-apps-and-sites), checked 3 December 2026, documents a separate opt-in for app credit use. The preference applies across participating apps. Without that opt-in, apps stop at plan limits. An app's 100% limit is not itself credit permission. Business workspaces have different controls and are excluded from this pilot.

The owner's screenshot shows the app credit-use switch off; it is historical evidence only. Immediately before each test, the owner must reload Settings > Usage on the same personal account selected in the fresh SIWC login and check the saved switch is OFF. Do not proceed if account/workspace selection is uncertain, the switch is absent, the change is unsaved, or another session might change it during the run. Do not enable credits to recover from a limit error.

The code cannot read or independently verify this setting or the browser account. It accepts a fresh interactive owner confirmation of the documented provider control, not a paid-risk override. Reports use funding:documented_credit_block_owner_confirmed and billing_attribution:unverified. This is not machine-verified included-only billing. No previous screenshot or report unlocks the probe. If machine verification is required, do not run it.

The global preference covers the selected personal account's participating registrations, so the four similarly named rows do not need to be matched by public client IDs for this gate. Never publish IDs, token records or authorization URLs. For cleanup, use connection details privately and do not disconnect an ambiguous registration.

## What it does

The standalone qualification artifact is trusted local output from the verified OAuth exchange. The probe checks its kind, private permissions, required scopes and expiry; it does not establish a new identity association. It performs one authenticated GET /v1/models, then at most one POST /v1/responses for the explicit model if listed. No silent model substitution, tools, redirect following, proxy inheritance, retries, refresh or paid fallback.

A permanent .inference-attempted marker is created before discovery. Failures, cancellation, uncertain delivery and crashes consume that attempt. Do not remove this marker or repeat dispatch from the same profile. Expiry or funding failures before the marker make no network calls.

The fixed prompt asks for Hello, world! The request uses stream:true and store:false. Success requires text plus response.completed with completed status. Local limits are 30 seconds for the entire network phase, 4 MiB for the model catalog, 256 KiB total stream data, and 32 KiB per event/line. These protect the client, not the provider's generation or charge. max_output_tokens is unsupported on this SIWC route and is omitted. Partial output and cancellation are not success.

## Run after review and merge

Requires macOS or Linux, Python 3.9+, Go 1.26.10+, Git and available loopback port 1455. First review PR CI. Build before sign-in; do not reuse yesterday's expired token. The commands create a new profile and therefore may create a new registration. They do not start the connector server.

```sh
(
  set -eu
  cd "$HOME/routeinlet"
  git fetch origin main
  RUN_ROOT="$(mktemp -d "$HOME/routeinlet-siwc-inference.XXXXXX")"
  printf 'Keep this folder path: %s\n' "$RUN_ROOT"
  git worktree add --detach "$RUN_ROOT/source" FETCH_HEAD
  cd "$RUN_ROOT/source"
  sh scripts/prepare-siwc-connector.sh "$RUN_ROOT/connector"
  (
    cd "$RUN_ROOT/connector"
    go build -buildvcs=false -o siwc-standalone-qualify ./cmd/siwc-standalone-qualify
  )
  "$RUN_ROOT/connector/siwc-standalone-qualify" -profile "$RUN_ROOT/profile" -init
  "$RUN_ROOT/connector/siwc-standalone-qualify" -profile "$RUN_ROOT/profile" -signin
  python3 examples/siwc_inference_probe.py --profile "$RUN_ROOT/profile" --model gpt-6.1-sol
)
```

Select the intended personal account in the browser. At the probe prompt, reload its Usage settings and verify the saved credit-use switch is OFF. Keep it OFF throughout the attempt. The explicit test model is gpt-6.1-sol; if unavailable, the probe stops without inference. No alternative is selected automatically.

For access_token_expired or access_token_expiring, obtain a new isolated sign-in after the build is ready. Do not refresh or edit expiry. For an attempted or uncertain inference, retain the report and review it before another experiment.

Share only the printed JSON or profile/inference-report.json. The separate inference-diagnostic.json is private and may contain a provider request ID for support. Never share registration.credential, login URLs or terminal dumps. Request IDs do not guarantee lookup in the usage UI. Before/after usage observations are supporting evidence, not per-request billing proof.

If writing a report fails, the exit is unsuccessful even if the request completed. Never retry automatically based on a missing report: the permanent attempt marker remains authoritative.

## Cleanup

Disconnect unwanted test registrations through Settings > Security and login > Login connections > Sign in with ChatGPT when that control is available. Signing out or deleting local files does not disconnect the provider registration. Identify the intended test connection privately before removing it.

To remove the temporary source worktree after the process exits, while keeping the profile and report:

```sh
(
  set -eu
  printf 'Inference test folder to clean: '
  IFS= read -r RUN_ROOT
  case "$RUN_ROOT" in
    "$HOME"/routeinlet-siwc-inference.??????) ;;
    *) echo 'Unexpected path; stopped.' >&2; exit 1 ;;
  esac
  test -d "$RUN_ROOT" && test ! -L "$RUN_ROOT"
  git -C "$HOME/routeinlet" worktree remove "$RUN_ROOT/source"
)
```

Do not commit the screenshots, private profile, diagnostics or credentials. No live inference was performed while implementing this probe.

## Catalog failures

`catalog_too_large` means the bounded catalog read exceeded 4 MiB. `catalog_format_invalid` means invalid JSON/encoding or a top-level value without a `models` list. Both stop before inference. The private diagnostic records only `catalog_bytes_read` for this check, never catalog text, instruction fields or model entries. At the limit this count is 4 MiB + 1, a lower bound on the response size, not the total payload length. The stream's 256 KiB limit is unchanged.

The owner's 3 December `catalog_invalid` result remains ambiguous. The pinned connector's embedded Codex catalog is 803,969 bytes for 12 models, making the old 256 KiB ceiling a plausible cause; it does not prove the shape or size of that live response. Keep the consumed profile and its reports. After review, use the fresh-profile command above rather than deleting an attempt marker. No account, billing or funding conclusion follows from this parser failure.

## Response format labels

The owner's second 3 December run (a different personal account, credit use confirmed OFF) passed the catalog and model check. `POST /v1/responses` returned HTTP 200, then the probe stopped with `stream_content_type_invalid` before reading the body. The response's `Content-Type` was not recorded, so the cause is unknown. That run counts as `inference: attempted` and its profile is consumed.

The public report now records two fixed labels after an HTTP 200 inference response:

- `content_type`: the lowercased media type without parameters, `missing` when absent, or `unrecognized` when it is not a plain `type/subtype` token. Header text is never echoed otherwise.
- `body_shape`: the first non-blank body line classified as `sse_fields` (`data:`, `event:`, `id:`, `retry:` or a `:` comment), `json_object`, `empty` or `other`. The line itself is never stored.

An SSE-shaped body is parsed even under an unexpected label. Success still requires output text plus `response.completed` with `completed` status, within the same 30-second, 256 KiB and 32 KiB limits. Any other shape under a non-SSE label stops with `stream_content_type_invalid` and no retry.

## Recorded outcome

The owner's third 3 December run used probe commit `f28456b`, the same personal account as the second run and credit use confirmed OFF. It passed. `POST /v1/responses` returned HTTP 200 with no `Content-Type` header (`content_type: missing`) and an SSE body (`body_shape: sse_fields`). The stream ended with `response.completed`. The [redacted report](pilot-results/2026-12-03-siwc-inference.json) records `funding: documented_credit_block_owner_confirmed` and `billing_attribution: unverified`. This is one owner-run request, not machine-verified billing, refresh behavior or gateway integration.
