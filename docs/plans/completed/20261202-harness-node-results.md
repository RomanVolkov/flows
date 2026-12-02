# Reliable harness results between workflow nodes

## Overview

A shaped harness node succeeds when its active attempt has produced a validated output object and Flows has committed that object with the node outcome. A dependent node consuming final outputs must receive the committed values for its own branch. A completion-only node retains its existing exit-based behavior.

## Context

Flows 1.2.2 left three Codex classifiers running with no recorded output and three validators waiting. The terminal messages are paraphrases. The closest source match is the CLI's missing callback environment error, raised before an HTTP request. The receiver registers by attempt ID before host launch. The other laptop's raw error, Codex version and shell environment policy are unknown. Treat environment loss, socket reachability, and daemon restart as distinct cases.

## Development approach and testing strategy

Start with a harmless producer and consumer on the tagged build. Follow the first failing boundary. Keep the existing workflow syntax, validation, attempt authorization and outbox. Prefer repairing the existing CLI transport where supported. Consider a provider-specific result tool only when the shell path cannot deliver a scoped callback reliably. Run each task's checks before continuing.

## Implementation steps

### Task 1: Locate the failing boundary

**Files:** `cmd/flows/workflow_result.go`, `internal/harness/{claude,codex,agy}.go`, `internal/localapi/workflow_harness_test.go`.

- [x] Record provider version, launch mode, raw CLI error and exit status using a benign workflow. Distinguish missing variable names, socket connection failure, rejected authorization, invalid output and saved result. Keep token values and output bodies out of diagnostics.
- [x] From the provider's actual command tool submit an object with a required boolean and an item ID. Have a dependent local command consume both values. Capture attempt IDs, stored output and consumer invocation.
- [x] Add CLI tests for each missing variable and receiver rejection. Run the fixture with Codex, Claude and agy, recording any unavailable configuration as unverified. A direct HTTP handler call cannot establish provider compatibility.

### Task 2: Repair the demonstrated transport failure

**Files:** affected adapter under `internal/harness/`, `internal/localapi/workflow_harness.go`, and, if needed, `internal/bridge/`.

- [x] For missing callback context, deliver only the required per-attempt context to the submitting process. For socket failure, verify the supported local transport under the provider's configured sandbox. For lost receiver state, proceed to Task 4. If reproduction fails, retain diagnostics and report that the incident cause remains open.
- [x] If a dedicated result tool is needed, wire it into the actual provider launch, bind it to one attempt and route it through the existing submission handler. Verify it works with the provider's normal permissions. Never put the token in the prompt or disable global environment filtering.
- [x] Test successful submission and rejected foreign credentials, plus the missing-output host exit. Repeat the real-provider fixture on the changed build using the original launch settings.

### Task 3: Verify the producer-to-consumer commit

**Files:** `internal/localapi/workflow_{harness,runner,graph}.go`, `internal/store/workflows.go`, and their package tests.

- [x] Validate the declared fields before capture. Keep invalid submissions correctable by the active attempt. Distinguish a saved outbox receipt from the SQLite commit authorizing downstream execution.
- [x] Guard the attempt-owned finish transaction with the expected active attempt ID. Commit status and output together. Publish to the graph only after commit succeeds. Preserve the existing finish paths for skipped nodes and workflow roots.
- [x] Exercise the incident shape with three concurrent child workflows, three required array fields and distinct item markers. Assert each validator observes exactly its producer's values, and the parent advances once after all required children succeed.
- [x] Test missing fields, wrong types, duplicates, conflicting resubmissions, cancellation and commit failure. Assert zero consumer starts for an uncommitted producer and one dispatch for a committed producer despite repeated delivery. While the attempt scope is live, an identical authenticated retry returns the saved receipt and a different payload yields a conflict. After scope removal, reject submissions without changing committed output or dispatching work. Test both sides of scope removal, including a lost HTTP acknowledgment.

### Task 4: Bound failure and reconcile interrupted attempts

**Files:** `internal/localapi/server.go`, `internal/localapi/workflow_harness.go`, `internal/store/workflows.go`, `internal/host/recover.go`, `internal/localapi/sessions.go`, `internal/store/completion.go` and the existing inspector.

- [x] Check callback readiness through the actual submission transport before assigning work where the provider supports it. Bound startup failure. Surface a pending required result for a live session, with an explicit cancel/retry path. Avoid putting a short universal timeout on legitimate interactive work.
- [x] During startup, SessionManager.Reconcile calls host.ReconcileAll before MarkUnfinishedRunsInterrupted. Route workflow-result receipts to workflow-aware completion before generic Store.Complete can consume and mark them delivered. Reuse the attempt guard and commit from Task 3. Verify receipt identity and payload against the pinned output contract. Record a terminal disposition for a stale attempt, and leave a receipt pending on a transient database failure. Reconcile the active attempt, durable result, committed node state and host identity before blanket interruption. Replay capture-before-commit for the matching attempt. Treat commit-before-delivery-mark as already committed. Reject stale tokens and conflicting results.
- [x] In both host-exit paths (`internal/host/recover.go` for a host already exited at startup and `internal/localapi/runs.go` for a host exiting after adoption), resolve the attempt’s pinned output declaration before recording success. For shaped steps, reconcile a verified receipt through workflow-aware completion. If no required result exists, finish with an explicit missing-output or interrupted outcome and keep dependents from starting. Preserve exit-based success for completion-only steps.
- [x] Test a zero exit immediately before adoption and immediately after adoption, with no receipt. In each case assert the shaped attempt cannot succeed, its outputs remain absent and its consumer never starts. Run a completion-only control for both timings and assert it succeeds.
- [x] The current graph runner is in memory. Where its continuation cannot be reconstructed, record an explicit interrupted workflow, identify the affected step and offer an explicit new workflow run using the original pinned definition and inputs, with new run and attempt IDs. Implement retry as a launch-by-prior-run-ID operation in `internal/localapi/workflows.go`. Load the stored launch snapshot, inputs and original working directory from the prior run through `internal/store/workflows.go`. Verify the pinned digest and required artifacts, then use the existing create/start path with a fresh request ID for the retry, reusing that ID on redelivery. Bypass current-library resolution for this pinned launch. If the original snapshot or its required artifacts are unavailable, report what is missing and require explicit selection of another version. Show that this repeats the whole run, including successful steps with side effects. Step-level resume after restart would require graph reconstruction and is deferred. Keep live standalone chat adoption intact.
- [x] Change the installed workflow after interrupting a run. Verify retry uses the original snapshot, inputs and working directory, issues fresh attempt IDs, and creates one new run even if the request is repeated. Remove a required pinned artifact and verify the UI requires explicit version selection before launching anything.
- [x] Test restart before submission, after capture and after commit, a late result after retry, and a live host with no receiver. Verify no stranded running attempt, no cross-attempt completion and no automatic repeat of downstream side effects. Exercise the actual startup ordering and assert workflow_steps.outputs_json, node/attempt status and outbox disposition after each crash window. Add an inspector test for the displayed recovery action.

## Review decisions

The review identified generic outbox replay as a separate path that could record success without writing workflow outputs. Task 4 now routes workflow results before that replay. Tasks 3 and 4 also define duplicate handling after scope removal and whole-run retry after restart. Milestone-triggered edges may start early by design. Acceptance below concerns dependencies that consume final outputs.

## Acceptance and limits

Run the focused Go packages with the race detector and the relevant inspector UI tests. Repeat the producer/consumer fixture through each real harness and the three-item fan-out with Codex. Record versions, provider results, commit and dispatch counts, and interruption outcomes. A provider with missing live evidence remains unverified. The incident's terminal text is never a substitute for an accepted output. Exactly-once external side effects across a crash require consumer-specific idempotency and are outside this result-delivery guarantee.
