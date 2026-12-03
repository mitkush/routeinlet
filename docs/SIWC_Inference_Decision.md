# SIWC inference qualification: funding decision

Status: provider credit-use control documented; owner-verified personal-account pilot proposed. Updated 3 December 2026.

## Evidence already obtained

The [owner-run standalone result](pilot-results/2026-12-02-standalone-siwc.json) passed registration callback, verified grant and credential saving. This is owner-supplied evidence, not a test reproduced in CI. It establishes neither Codex/workspace association nor included-only funding. The working Codex pilot and upstream pin remain unchanged.

## Contract reviewed

Official documentation reviewed on 2 December 2026:

- [Models and inference](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference): use the account's OAuth bearer token with GET /v1/models and POST https://api.openai.com/v1/responses. The catalog uses a models array and model slugs. Select one explicit available slug; never substitute another model silently. HTTP requests require stream:true, store:false and array-form input. Only response.completed is success; partial text, HTTP 200, response.failed, response.incomplete and premature EOF are not success.
- [Preview limitations](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations): max_output_tokens is unsupported. Client byte/event/deadline limits and cancellation cannot promise a server-side token or spending ceiling.
- [Token reference](https://developers.openai.com/siwc/token-sharing-open-source/token-reference): access tokens have a documented one-hour lifetime. Use saved expiry, not report time, to decide whether a credential is usable.
- [Errors and recovery](https://developers.openai.com/siwc/token-sharing-open-source/errors-and-recovery): usage errors do not silently switch billing paths. This does not establish that credit consumption is impossible within the ChatGPT path.
- [UI/UX guidelines](https://developers.openai.com/siwc/ui-ux-guidelines): eligible usage may use the ChatGPT plan or credits balance.
- [Accounts and sessions](https://developers.openai.com/siwc/token-sharing-open-source/profiles-and-sessions): users can review app usage and plan/credit limits in ChatGPT settings. These documents do not establish request-ID lookup in that UI.

## Accepted evidence and current decision

To enable an included-only probe, a reviewed provider contract must establish either:

1. The specific SIWC route and grant cannot consume paid credits; or
2. A provider-enforced setting or request control prevents paid-credit consumption, with documented semantics and a way to establish that it applies to this exact registration and request.

Condition 2 now has documented provider semantics: the [personal-plan usage guide](https://help.openai.com/en/articles/20001542-using-your-chatgpt-plan-in-other-apps-and-sites), checked 3 December 2026, describes a saved app credit-use opt-in applying across participating apps. Without that opt-in, apps stop at plan limits. This is separate from automatic reload. The owner's screenshot showed the switch OFF, but historical screenshots do not establish current state.

The [isolated probe](SIWC_Inference_Probe.md) requires a fresh interactive owner check of the saved OFF setting on the same personal account used for the new SIWC login. Business workspaces and uncertain account selection are excluded. This is manual evidence of a documented provider control, not machine verification or a paid-risk override. The report distinguishes documented_credit_block_owner_confirmed from billing_attribution:unverified. If independent machine verification is required, live inference remains blocked; no setting-inspection API has been established.

Permission scope, a successful OAuth exchange, model availability, zero credit balance, disabled auto-reload, a short prompt and before/after screenshots do not by themselves satisfy these conditions. A generic no-billing-fallback statement is also insufficient when the selected path can use credits.

An owner-authorized potentially-paid experiment would require a separately reviewed scope change and explicit authorization. It would retain funding:potentially_paid, never included-only. No such authorization is assumed here.

## Requirements for the later implementation

The probe and any later runtime integration must observe these requirements:

- Read only the isolated standalone credential; never read or modify the working Codex pilot. Do not refresh, rotate, reauthorize, or import this artifact into the connector.
- Validate private profile, credential kind and granted scopes. Reject missing/malformed expiry separately from access_token_expired; require enough remaining validity for the full request deadline plus clock margin. Do not infer current authorization from expiry alone.
- Build before obtaining a fresh standalone sign-in in a new folder, then probe promptly. Existing qualification folders remain one-attempt; never remove their marker to retry.
- Keep model discovery separate from the single inference POST. Verify the explicit model against the authenticated catalog, and report model_unavailable without inference if absent.
- Use a fixed small text prompt, no tools, no retries, no redirects, no proxy inheritance, no paid fallback, and no automatic second request after uncertain delivery.
- Bound response/event sizes and elapsed time. Cancellation or reaching a local limit is not successful completion and is not proof of bounded provider usage.
- Keep credential, transport, completion and funding outcomes separate. Preserve fixed redacted failure reasons. Keep any bounded, validated provider request ID in private diagnostics, not public result fixtures; never log raw headers, tokens or response error bodies.
- Before/after usage observations are optional corroboration, not a funding gate. Do not claim request-level attribution from aggregate counters.
- Test expiry and margin boundaries, unknown funding (zero network calls), invalid credentials, unavailable model (zero inference calls), non-200 admission, in-stream failure, EOF without completion, oversized events, cancellation, single dispatch and redaction using fake transports.
- Run offline checks on Linux and macOS. Any live test is performed by the owner on their Mac; request only a redacted report.
- Explain how to disconnect unwanted test registrations in ChatGPT settings. Local directory cleanup does not revoke registrations.

## Exit criteria for this PR

PR #10 preserved the successful redacted evidence and kept inference disabled. The follow-up adds the provider documentation and an explicitly owner-run isolated probe. It does not add unattended dispatch or claim request-level billing verification. Merging does not execute the probe. The owner must complete the fresh same-account saved-setting check before each attempt.
