# ACP Reliability and Cache Design

## Intent

Keep ACP discovery within `acp_max_workers` without evicting warm conversation residents, and prevent full transcript replay after any native tool activity occurred during an empty-response recovery chain.

## Goals

- Retire an idle, discovery-only worker itself when it is the surplus worker.
- Preserve a discovery-started worker once an execution path adopts it, including when the execution path retains a conversation on it.
- Preserve full replay for an empty continuation failure when no native activity occurred.
- Block full replay when the continuation or a later inspection replan observed native tool activity, even if the later replan failure result is empty.
- Add focused regression tests for both behaviors.

## Non-goals

- Change normal LRU eviction policy for execution workers.
- Change tool repair or inspection policy beyond carrying the existing native-activity fact through recovery.
- Change public response JSON or configuration semantics.

## Constraints

- Keep the existing pooled-worker and recovery designs.
- Do not revert the replay-gating, replay-marker, version-default, or quota-ceiling edits already present on this branch.
- Keep changes minimal and format all Go files with `gofmt`.

## Approach

Discovery-started pooled clients receive an internal discovery-only marker. Normal execution acquisition and session reuse clear that marker. Discovery release decrements its reservation and removes the exact marked client under the pool lock only when it is idle, still pooled, and the configured cap is exceeded; shutdown happens after unlocking. This avoids a pool-wide trim selecting an older conversation worker.

Recovery results carry an internal native-activity bit derived from native tool-call/update completion metadata. Empty-response continuation, batch recovery, and inspection replan helpers merge the bit into every success and error result. Both full-replay gates require the bit to be false, while no-activity retryable failures retain the existing replay path.

## Verification

Run focused regression tests, `gofmt -l *.go`, `go vet ./...`, the requested c-shared build, and the full non-cached package test. The known clean-HEAD failure in `TestSearchHookCommandCapturesInputIntoSpool` is the only test failure to exempt.
