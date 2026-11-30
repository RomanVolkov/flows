# Detached Session Hosts Across Daemon Restarts

## Overview

Flows currently owns each PTY host inside `flowsd`. Restarting the daemon therefore stops the harness process, even though host records and recovery code already exist. Move each host into a detached `flows-host` process so daemon and app upgrades do not stop interactive sessions.

The host process will own the harness PTY, terminal attach socket, durable screen/exit state, and process identity. `flowsd` remains the control plane and source of truth for nodes, attempts, workflows, and events. Sessions continue to use Flows' local API, so they can create nodes and launch workflows in the same store after the daemon returns.

This milestone preserves host processes and session access through daemon restarts. It does not resume a workflow DAG whose in-memory runner was interrupted by a daemon restart; that is a separate follow-up. A surviving workflow-owned harness remains an inspectable session, while its workflow run may be interrupted.

## Context (from discovery)

- **Files / components involved**:
  - Host process and terminal protocol: `cmd/flows-host/main.go`, `internal/host/host.go`, `internal/host/stream.go`, `internal/host/recover.go`
  - Session lifecycle: `internal/localapi/runs.go`, `internal/localapi/sessions.go`, `internal/localapi/server.go`, `internal/localapi/workflow_harness.go`
  - Packaging and release verification: `build/package-macos.sh`, `build/release_test.sh`, `.github/workflows/release.yml`
  - Process-level acceptance: `integration/`
- **Related patterns found**:
  - `flows-host` is already bundled in `Flows.app/Contents/MacOS/flows-host`, but currently exposes serving and attach commands without acting as the persistent host supervisor.
  - `internal/host` persists host identity, socket path, screen state, and exit receipts; `host.ReconcileAll` verifies process identity and reconciles completion outboxes.
  - `RunManager` currently stores `*host.Host` and calls it directly for stop, preview, completion, and checkout readiness. Moving hosts out of process requires a client/control interface for these operations.
  - `server.go` calls `runs.CloseHosts()` on shutdown, which stops in-process hosts. Startup also marks unfinished workflow runs interrupted; preserve live adopted session nodes without claiming that their workflow orchestration resumed.
- **Existing worktree change**: `packaging/macos/scripts/postinstall` has an unrelated uncommitted removal of the immediate `flows status` health probe. Preserve it while implementing this plan.

## Development Approach

- **testing approach**: Regular (implementation followed by unit, process-level integration, and release packaging tests)
- Complete each task fully before moving to the next.
- Make small, focused changes and preserve existing session IDs, node/attempt IDs, attach protocol behavior, and local API contracts.
- Keep launch specifications private and short-lived. Pass them to the child over a one-shot stdin pipe; do not write session credentials to disk or copy them into durable host records.
- Workflow DAG resumption after daemon restart is out of scope. Preserve the running session and expose the workflow's interrupted state clearly.
- Update this plan if implementation reveals a protocol or recovery constraint that changes the scope.

## Testing Strategy

- Unit-test host launch handoff, readiness, RPC/control protocol, process identity checks, error cleanup, and durable completion handling.
- Add process-level integration tests that start a real host, restart the daemon, verify the same host PID and socket remain live, reconnect to the terminal, and stop the host explicitly.
- Cover a host exiting while the daemon is offline and verify its durable exit is reconciled exactly once.
- Exercise an interactive session calling Flows APIs to create a node and launch a workflow after daemon restart, proving all operations still use the same graph/store.
- Run focused Go unit tests after each task and the complete relevant integration/release checks before completion.

## Progress Tracking

- Mark completed items with `[x]` immediately.
- Add newly discovered work with `➕` and blockers with `⚠️`.
- Keep the plan synchronized with implementation and test results.

## Solution Overview

- **Architecture**: Use the existing `flows-host` executable as one detached host process per PTY session. It starts `internal/host` from a private one-shot session specification, owns the PTY and terminal socket, and persists the existing host record and completion outbox. The daemon starts hosts with a new session/process group, verifies readiness and process identity, and controls them through a private Unix-socket host API plus the existing attach stream.
- **Daemon lifecycle**: `flowsd` shutdown closes its API and watchers but does not stop adopted host processes. On startup it adopts verified live hosts, reconnects completion watchers, and reconciles exits that occurred while it was down. Explicit user Stop still signals the verified host and harness process group.
- **Workflow boundary**: A workflow started from a session continues to use the same Flows API and persistent store. A workflow already executing when `flowsd` restarts remains interrupted in this milestone; its detached harness session can remain open and inspectable. Persisting and resuming workflow-runner execution is a later plan.
- **Compatibility**: Version the host control protocol and define behavior for a daemon encountering a host from the prior app version. A currently running host keeps its loaded executable image across an app bundle replacement, but all subsequent control messages must remain compatible for the duration of that host.

## What Goes Where

- **Implementation Steps**: Go host command and protocol, daemon process supervision, host recovery semantics, process-level integration tests, and package/release checks.
- **Post-Completion**: Manually upgrade Flows while interactive and workflow-owned sessions are running; verify the user-facing session and interrupted-workflow behavior.

## Implementation Steps

### Task 1: Define the detached host launch and control contract

**Files:**
- Modify: `cmd/flows-host/main.go`
- Modify: `internal/host/host.go`, `internal/host/stream.go`
- Create: `internal/host/process.go`, `internal/host/process_test.go`

- [x] Add a versioned launch specification for `flows-host` containing only the session configuration required to start a PTY host; deliver it over a private stdin pipe rather than persisting secrets to disk.
- [x] Add a serve mode to `flows-host` that loads the one-shot specification, starts the existing host implementation, owns its lifetime, and persists exit state before exiting.
- [x] Expose the host controls currently called in-process by `RunManager` (stop/interrupt, checkout readiness, preview and screen frame, and completion state) over a private Unix-socket API; retain the existing terminal attach protocol.
- [x] Ensure launch data is only delivered through the child pipe, excluded from durable records and diagnostic output, and rejected when its protocol version is unsupported.
- [x] Write unit tests for valid/invalid launch specs, socket permissions/cleanup, control protocol success, and host startup failure.
- [x] Run `go test ./internal/host/... ./cmd/flows-host/...` - passed before Task 2.

### Task 2: Launch and control hosts as detached processes

**Files:**
- Modify: `internal/localapi/runs.go`
- Create: `internal/localapi/host_process.go`, `internal/localapi/host_process_test.go`
- Modify: `internal/localapi/workflow_harness.go`

- [x] Replace direct `*host.Host` ownership in `RunManager` with a host-process client interface that supports new and adopted processes.
- [x] Launch the bundled `flows-host` executable in a detached process group with closed standard input/output descriptors and a bounded startup/readiness handshake.
- [x] Preserve the existing launch-intent idempotency barrier: persist intent before spawn, record verified host identity after readiness, and safely reconcile a daemon crash at each boundary without starting duplicate harnesses.
- [x] Route explicit Stop, interrupt, checkout readiness, preview, and workflow-harness completion through the host client; preserve node IDs, attempt IDs, session IDs, and terminal framing.
- [x] Clean up a host only when startup fails or a user explicitly stops it; verify recorded birth identity before signaling a PID/process group.
- [x] Write tests for spawn/readiness, duplicate launch intent, process exit during startup, stale/reused PID protection, explicit stop, and host RPC errors.
- [x] Run `go test ./internal/localapi/... ./internal/host/...` before Task 3 - passed with launcher tests included.

### Task 3: Adopt live hosts and reconcile offline exits

**Files:**
- Modify: `internal/localapi/sessions.go`, `internal/localapi/runs.go`, `internal/localapi/server.go`
- Modify: `internal/host/recover.go`
- Modify: `internal/store/workflows.go`, `internal/store/workflows_test.go`

- [x] On daemon startup, verify each persisted host's process birth identity and socket, adopt live hosts, and reconnect watchers without launching a replacement process.
- [x] On daemon shutdown, cancel API/event watchers and release daemon-owned resources without sending a stop signal to detached hosts.
- [x] Reconcile durable exit receipts and outbox completions exactly once when a host exits while `flowsd` is unavailable.
- [x] Update interruption recovery so a live adopted session node is not marked interrupted; still mark non-resumable in-flight workflow steps and workflow-run orchestration interrupted with an accurate explanation.
- [x] Keep lost, unverifiable, and stale hosts visible with safe lease semantics; never signal a process solely because its PID matches a stale record.
- [x] Write tests for adoption across daemon instances, offline host completion, lost host handling, workflow-run interruption alongside a live host session, and exactly-once completion.
- [x] Run `go test ./internal/host/... ./internal/store/... ./internal/localapi/...` before Task 4 - passed.

### Task 4: Prove cross-restart session and Flows API interoperability

**Files:**
- Create: `integration/detached_host_restart_test.go`
- Modify: `integration/` test helpers as needed
- Modify: `internal/localapi/server_test.go` if shared daemon lifecycle coverage belongs there

- [x] Add an integration scenario that starts a session through the daemon and records the host PID, session ID, and attach socket.
- [x] Stop and restart only the daemon; verify the same host process and socket remain available, terminal output continues, the session preview reconnects, and it can be explicitly stopped.
- [x] From a surviving session, invoke Flows to create a new session and start a workflow after daemon restart; verify both use the same daemon, store and workspace. Verify workflow harness steps run as detached session hosts.
- [x] Restart the daemon during a workflow-owned harness step; verify the harness session remains inspectable while the workflow run is reported interrupted and is not falsely resumed.
- [x] Cover the crash-before-host-record startup boundary with a durable claim and duplicate-launch refusal; verify host completion is reconciled while offline without duplicate completion.
- [x] Run `go test ./integration/...` before Task 5 - passed.

### Task 5: Verify app packaging and document lifecycle behavior

**Files:**
- Modify: `build/package-macos.sh`, `build/release_test.sh`, `.github/workflows/release.yml` only if verification needs adjustment
- Modify: `README.md` or `ARCHITECTURE.md` only where lifecycle documentation exists

- [x] Ensure the packaged `flows-host` binary supports the new serve/control protocol and is discoverable by `flowsd` at the installed app path.
- [x] Extend release verification to check the packaged host executable and exercise a host start/stop/readiness path without depending on an installed harness.
- [x] Verify upgrade compatibility for a new daemon controlling a host launched by the previous app version; document the minimum supported host protocol and fallback for incompatible hosts.
- [x] Run `make desktop-check integration package VERSION=<test-version>` and `sh build/release_test.sh` - passed.
- [x] Verify lifecycle behavior through daemon restart, detached host adoption, terminal preview continuity, explicit stop and lost-host recovery tests. A full OS reboot remains a release QA check.
- [x] Update the architecture documentation with the daemon/host ownership boundary and the separate workflow-resumption limitation.

## Technical Details

- Keep host sockets and durable host records under the user's Flows runtime/state directories with restrictive permissions. Pass launch specifications through a private one-shot pipe rather than writing credentials to disk.
- The host record remains the durable identity source (`HostID`, session and attempt IDs, PID/PGID birth identity, socket path, stream sequence, status, and exit receipt).
- The daemon must not hold an OS process wait channel as the only completion source. The host writes durable completion state independently; daemon watchers are advisory and can be reconnected after restart.
- Starting a new workflow or node from a live session continues through the normal Flows CLI/local API. A brief daemon restart may cause a request to wait/retry, but does not create another store or workspace.
- Workflow runner goroutines, schedules, and in-flight tool side effects remain daemon-owned in this scope. Their persistence/resumption and exactly-once semantics require a separate design.

## Post-Completion

**Manual verification**:

- Upgrade Flows while a standalone chat session and a workflow-owned harness session are active.
- Confirm both terminal sessions remain attachable; confirm the workflow graph reports interruption and does not silently continue with missing orchestration.
- From a surviving session, create a node and start a workflow after the daemon is available again.
- Confirm explicit Stop terminates the intended host and does not affect a reused PID or another session.
- Confirm rebooting the machine results in a clear interrupted/lost session state rather than a false live state.
