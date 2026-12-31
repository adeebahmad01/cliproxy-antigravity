# ACP Reliability and Cache Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Keep discovery workers within the configured pool cap without evicting warm conversations, and prevent unsafe full replay after native activity in empty-response recovery.

**Architecture:** Mark clients created for discovery as discovery-only, clear that marker when execution acquires or reuses the client, and retire the exact marked idle client under the pool lock when discovery releases it above the cap. Add an internal native-activity bit to ACP results, merge it through empty continuation, batch recovery, and inspection replan returns, and require it to be false at both existing full-replay gates.

**Tech Stack:** Go 1.23, `sync/atomic`, existing ACP pool/recovery code, shell-backed Go integration tests.

**Spec:** `docs/superpowers/specs/2026-12-29-acp-reliability-cache-design.md`

## Global Constraints

- Do not commit, push, or switch branches.
- Re-read and preserve the existing batch-A edits in `acp.go` around replay gating/replay markers and version/quota defaults.
- Keep changes minimal and in the existing style; do not change unrelated behavior.
- Finish with `gofmt -w *.go` and run the requested verification commands.

## Review Focus

- Multiple cold discovery accounts with `acp_max_workers=1` must leave only one pooled resident; regression: `TestACPDiscoveryDoesNotAccumulateIdleWorkers` in `acp_lru_test.go`.
- A busy older conversation worker must survive discovery of a surplus worker, while the discovery worker is retired; regression: `TestACPDiscoveryRetiresItsOwnSurplusWorker` in `acp_lru_test.go`.
- A retryable empty continuation failure with no native activity must still full-replay; regression: `TestACPEmptyRepairFailureStillReplaysWithoutNativeActivity` in `acp_repair_replay_test.go`.
- Native activity in an empty continuation followed by retryable inspection-replan failure must surface the error without full replay; regression: `TestACPEmptyContinuationNativeActivityBlocksReplanReplay` in `acp_repair_replay_test.go`.
- An execution adoption of a discovery-started client must clear discovery-only retirement eligibility; assert this through the busy worker preservation path and the marker-aware release helper.

---

### Task 1: Retire surplus discovery workers exactly

**Files:**
- Modify: `acp.go`
- Modify: `acp_exec.go`
- Test: `acp_lru_test.go`

**Interfaces:**
- Produces an internal discovery-only client marker and a discovery-specific release path used by `discoverModelsACP`.
- Normal `acquireACP`, pending-start waiters, and `reserveACPClient` clear discovery-only status when execution adopts a client.

- [ ] **Step 1: Write the failing discovery tests**

Add `TestACPDiscoveryDoesNotAccumulateIdleWorkers`: set the current config cap to `1`, discover models for several distinct account homes, and assert after each discovery that `len(acpPool.clients) == 1`.

Add `TestACPDiscoveryRetiresItsOwnSurplusWorker`: acquire and keep a worker for an older account busy, discover models for a second account with cap `1`, then assert the older worker remains pooled/alive and the discovery worker is removed and shuts down.

- [ ] **Step 2: Run the discovery tests and verify the current behavior fails**

Run: `go test -count=1 . -run 'TestACPDiscoveryDoesNotAccumulateIdleWorkers|TestACPDiscoveryRetiresItsOwnSurplusWorker'`

Expected: at least one test fails because discovery startup suppresses eviction and the discovery caller currently skips cleanup.

- [ ] **Step 3: Add discovery-only ownership and exact retirement in `acp.go`**

Add an internal atomic marker to `acpClient`. Set it for a worker started by a `noEvict` discovery startup; clear it for normal existing-client acquisition, successful normal pending-start waiters, and `reserveACPClient` session reuse. Keep discovery acquisitions from clearing it.

Implement a discovery release helper that decrements the discovery reservation and, when the marker is still set, the worker is still the exact pooled client, idle, and `len(acpPool.clients) > currentConfig().ACPMaxWorkers`, removes that exact client under `acpPool` and shuts it down after unlocking. Do not call the pool-wide trim for this path. Handle a canceled discovery startup with no remaining waiters through the same exact-retirement check when needed.

- [ ] **Step 4: Use the exact release path in `discoverModelsACP`**

For a discovery acquisition that did not reuse the already-live worker, call the discovery release helper. Preserve the existing normal release plus `trimACPAfterWork` behavior for a live pooled worker shared with execution.

- [ ] **Step 5: Run the discovery tests and verify they pass**

Run: `go test -count=1 . -run 'TestACPDiscoveryDoesNotAccumulateIdleWorkers|TestACPDiscoveryRetiresItsOwnSurplusWorker'`

Expected: PASS, with the busy older worker alive and the exact surplus discovery worker retired.

### Task 2: Preserve native activity through recovery and replay gating

**Files:**
- Modify: `agy.go`
- Modify: `acp_completion.go`
- Modify: `acp.go`
- Modify: `acp_repair.go`
- Modify: `acp_replan.go`
- Test: `acp_repair_replay_test.go`

**Interfaces:**
- Produces an internal `agyResult.nativeActivity` signal and an `acpCompletion` helper for native tool activity.
- Recovery helpers return results with that signal preserved across successful continuation, retryable repair errors, replan errors, and terminal fallback results.

- [ ] **Step 1: Write the failing replay tests**

Add `TestACPEmptyRepairFailureStillReplaysWithoutNativeActivity`: use the existing failing repair fake with an initially empty reply and a retryable continuation worker exit; assert the later full replay succeeds and the prompt log contains three prompts.

Add a dedicated shell-backed fake and `TestACPEmptyContinuationNativeActivityBlocksReplanReplay`: return an empty initial turn, then a continuation with a native `tool_call_update` plus malformed read-only tool markup, then exit during inspection replan, and return a sentinel response only if a full replay occurs. Stream the request with recovery enabled; assert a terminal error, no sentinel response, and only three prompts.

- [ ] **Step 2: Run the replay tests and verify the native-activity case fails**

Run: `go test -count=1 . -run 'TestACPEmptyRepairFailureStillReplaysWithoutNativeActivity|TestACPEmptyContinuationNativeActivityBlocksReplanReplay'`

Expected: the no-activity test passes on the existing behavior, while the native-activity test fails because the current replay gate replays after the replan error loses the earlier completion metadata.

- [ ] **Step 3: Add the internal activity signal**

Add an unexported `nativeActivity` field to `agyResult` and an `acpCompletion.nativeActivity()` helper returning true for native tool-call or tool-call-update activity. Populate the result signal after ACP turns complete without changing public JSON.

- [ ] **Step 4: Thread the signal through recovery helpers**

In `repairACPEmpty`, `continueRejectedACP`, `recoverACPBatch`, and `replanMixedACP`, merge the incoming result signal with each returned turn’s completion signal before every success or error return. In particular, preserve it on retryable `acpRepairReplayError` returns and on terminal results created after a failed replan.

- [ ] **Step 5: Gate full replay on the chain-wide signal in `acp.go`**

Require `!result.nativeActivity` in both existing full-replay eligibility checks, leaving the no-activity repair replay path unchanged.

- [ ] **Step 6: Run the replay tests and verify both paths pass**

Run: `go test -count=1 . -run 'TestACPEmptyRepairFailureStillReplaysWithoutNativeActivity|TestACPEmptyContinuationNativeActivityBlocksReplanReplay'`

Expected: PASS; the empty no-activity path replays, and the native-activity path surfaces the retryable error without replaying the original prompt.

### Task 3: Format and verify the complete change

**Files:**
- Modify: only the Go files listed above and the two focused test files.

- [ ] **Step 1: Format all Go files**

Run: `gofmt -w *.go`

- [ ] **Step 2: Check formatting**

Run: `gofmt -l *.go`

Expected: no output.

- [ ] **Step 3: Run static analysis and build**

Run: `go vet ./...`

Expected: clean exit.

Run: `CGO_ENABLED=1 go build -buildmode=c-shared -o /tmp/ca-review-b.so .`

Expected: successful build.

- [ ] **Step 4: Run the full package tests**

Run: `CGO_ENABLED=1 go test -count=1 .`

Expected: all tests pass except the known clean-HEAD failure `TestSearchHookCommandCapturesInputIntoSpool`, which is explicitly exempted by the task.

- [ ] **Step 5: Inspect the final diff**

Run: `git diff --check && git diff -- acp.go acp_exec.go acp_repair.go acp_replan.go acp_completion.go agy.go acp_lru_test.go acp_repair_replay_test.go`

Expected: only the requested behavior and focused tests are changed; existing batch-A edits remain intact.
