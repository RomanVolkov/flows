package localapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/harness"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/store"
	"github.com/romanvolkov/flows/internal/workflow"
)

func TestWorkflowHarnessCallbackReadinessAndPendingResultDetail(t *testing.T) {
	t.Run("fails fast when callback socket has no listener", func(t *testing.T) {
		home := shortSocketTestHome(t)
		workdir := t.TempDir()
		ranMarker := filepath.Join(workdir, "host-ran.txt")
		script := filepath.Join(workdir, "codex-should-not-run")
		if err := os.WriteFile(script, []byte(fmt.Sprintf(`#!/bin/sh
case "$1" in
--version) echo 'codex-fixture 0.172.0'; exit 0 ;;
--help) echo 'resume --ask-for-approval --sandbox --no-daemon'; exit 0 ;;
esac
echo "ran" > %q
`, ranMarker)), 0700); err != nil {
			t.Fatal(err)
		}
		settings, err := config.LoadSettings(home.Settings())
		if err != nil {
			t.Fatal(err)
		}
		settings.Harnesses = map[harness.Kind]config.HarnessSettings{
			harness.KindCodex: {Executable: script, CodexApprovalPolicy: "never", CodexSandboxMode: "danger-full-access"},
		}
		if _, err := config.SaveSettings(home.Settings(), settings.Revision, settings); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(home.Workflows(), "readiness-check")
		writePackageFile(t, dir, "workflow.yaml", `schema: flows/v1
id: readiness-check
version: 1.0.0
nodes:
  producer:
    uses: core.harness
    with:
      harness: codex
      prompt: "hello"
    outputs:
      approved: {type: boolean, required: true}
`)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		runnerCtx, cancelRunner := context.WithCancel(ctx)
		st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		worker := newLibraryReconciler(home)
		worker.reconcile(ctx)
		sessions := NewSessionManager(st, home.State)
		runs := NewRunManagerWithHostBinary(home, st, sessions, buildFlowsHost(t))
		defer runs.CloseHosts()
		runner := &workflowRunner{ctx: runnerCtx, state: st, library: worker, runs: runs, cancellations: make(map[string]context.CancelFunc)}
		defer func() { cancelRunner(); runner.wg.Wait() }()

		// Intentionally do NOT start result listener on home.Socket().
		digest := worker.snapshot().Entries[0].Digest
		req := workflowLaunchRequest{RequestID: "no-listener", WorkflowID: "readiness-check", ExpectedDigest: digest, WorkDir: workdir}
		spec, snap, err := runner.prepareLaunch(req)
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := st.CreateWorkflowRun(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		runner.start(run, spec, snap, req)

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			cur, err := st.WorkflowRunByRequest(ctx, "no-listener")
			if err == nil && cur.Status == store.Failed {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("timed out waiting for readiness failure")
			case <-ticker.C:
			}
		}
		if _, err := os.Stat(ranMarker); !os.IsNotExist(err) {
			t.Fatal("harness host launched despite failed callback readiness check")
		}
		var stepErr string
		if err := st.DB().QueryRowContext(ctx, `SELECT error FROM workflow_steps WHERE run_id=? AND step_id='producer'`, run.RunID).Scan(&stepErr); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stepErr, "callback transport is not ready") {
			t.Fatalf("unexpected readiness error: %q", stepErr)
		}
	})

	t.Run("fails fast on codex sandbox that blocks local socket", func(t *testing.T) {
		home := shortSocketTestHome(t)
		workdir := t.TempDir()
		script := filepath.Join(workdir, "codex-sandbox")
		if err := os.WriteFile(script, []byte(`#!/bin/sh
case "$1" in
--version) echo 'codex-fixture 0.172.0'; exit 0 ;;
--help) echo 'resume --ask-for-approval --sandbox --no-daemon'; exit 0 ;;
esac
exit 0
`), 0700); err != nil {
			t.Fatal(err)
		}
		settings, err := config.LoadSettings(home.Settings())
		if err != nil {
			t.Fatal(err)
		}
		settings.Harnesses = map[harness.Kind]config.HarnessSettings{
			harness.KindCodex: {Executable: script, CodexApprovalPolicy: "never", CodexSandboxMode: "read-only"},
		}
		if _, err := config.SaveSettings(home.Settings(), settings.Revision, settings); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(home.Workflows(), "sandbox-check")
		writePackageFile(t, dir, "workflow.yaml", `schema: flows/v1
id: sandbox-check
version: 1.0.0
nodes:
  producer:
    uses: core.harness
    with:
      harness: codex
      prompt: "hello"
    outputs:
      approved: {type: boolean, required: true}
`)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		runnerCtx, cancelRunner := context.WithCancel(ctx)
		st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		worker := newLibraryReconciler(home)
		worker.reconcile(ctx)
		sessions := NewSessionManager(st, home.State)
		runs := NewRunManagerWithHostBinary(home, st, sessions, buildFlowsHost(t))
		defer runs.CloseHosts()
		runner := &workflowRunner{ctx: runnerCtx, state: st, library: worker, runs: runs, cancellations: make(map[string]context.CancelFunc)}
		defer func() { cancelRunner(); runner.wg.Wait() }()
		startResultListener(t, home, runner)

		digest := worker.snapshot().Entries[0].Digest
		req := workflowLaunchRequest{RequestID: "bad-sandbox", WorkflowID: "sandbox-check", ExpectedDigest: digest, WorkDir: workdir}
		spec, snap, err := runner.prepareLaunch(req)
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := st.CreateWorkflowRun(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		runner.start(run, spec, snap, req)

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			cur, err := st.WorkflowRunByRequest(ctx, "bad-sandbox")
			if err == nil && cur.Status == store.Failed {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("timed out waiting for sandbox failure")
			case <-ticker.C:
			}
		}
		var stepErr string
		if err := st.DB().QueryRowContext(ctx, `SELECT error FROM workflow_steps WHERE run_id=? AND step_id='producer'`, run.RunID).Scan(&stepErr); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stepErr, "blocks local workflow result socket") {
			t.Fatalf("unexpected sandbox error: %q", stepErr)
		}
	})

	t.Run("surfaces pending required result for live session and supports cancel", func(t *testing.T) {
		home := shortSocketTestHome(t)
		workdir := t.TempDir()
		readyFile := filepath.Join(workdir, "live.ready")
		script := filepath.Join(workdir, "codex-live")
		if err := os.WriteFile(script, []byte(fmt.Sprintf(`#!/bin/sh
case "$1" in
--version) echo 'codex-fixture 0.172.0'; exit 0 ;;
--help) echo 'resume --ask-for-approval --sandbox --no-daemon'; exit 0 ;;
esac
echo ok > %q
while :; do sleep 0.05; done
`, readyFile)), 0700); err != nil {
			t.Fatal(err)
		}
		settings, err := config.LoadSettings(home.Settings())
		if err != nil {
			t.Fatal(err)
		}
		settings.Harnesses = map[harness.Kind]config.HarnessSettings{
			harness.KindCodex: {Executable: script, CodexApprovalPolicy: "never", CodexSandboxMode: "danger-full-access"},
		}
		if _, err := config.SaveSettings(home.Settings(), settings.Revision, settings); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(home.Workflows(), "pending-detail")
		writePackageFile(t, dir, "workflow.yaml", `schema: flows/v1
id: pending-detail
version: 1.0.0
nodes:
  producer:
    uses: core.harness
    with:
      harness: codex
      prompt: "work interactively"
    outputs:
      approved: {type: boolean, required: true}
`)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		runnerCtx, cancelRunner := context.WithCancel(ctx)
		st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		worker := newLibraryReconciler(home)
		worker.reconcile(ctx)
		sessions := NewSessionManager(st, home.State)
		runs := NewRunManagerWithHostBinary(home, st, sessions, buildFlowsHost(t))
		defer runs.CloseHosts()
		runner := &workflowRunner{ctx: runnerCtx, state: st, library: worker, runs: runs, cancellations: make(map[string]context.CancelFunc)}
		defer func() { cancelRunner(); runner.wg.Wait() }()
		startResultListener(t, home, runner)

		digest := worker.snapshot().Entries[0].Digest
		req := workflowLaunchRequest{RequestID: "pending-live", WorkflowID: "pending-detail", ExpectedDigest: digest, WorkDir: workdir}
		spec, snap, err := runner.prepareLaunch(req)
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := st.CreateWorkflowRun(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		runner.start(run, spec, snap, req)

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		var producerNodeID string
		for {
			view, err := st.Snapshot(ctx)
			if err == nil {
				for _, n := range view.Nodes {
					if n.RunID == run.RunID && n.Kind == "session" && n.Status == store.Running && n.Detail == pendingWorkflowResultDetail {
						producerNodeID = n.ID
						break
					}
				}
			}
			if producerNodeID != "" {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("timed out waiting for pending required result detail")
			case <-ticker.C:
			}
		}

		// Explicit cancel path terminates the pending workflow cleanly.
		if !runner.cancelNode(producerNodeID) {
			t.Fatal("expected cancelNode to cancel live pending session")
		}
		for {
			cur, err := st.WorkflowRunByRequest(ctx, "pending-live")
			if err == nil && cur.Status == store.Cancelled {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("timed out waiting for cancellation")
			case <-ticker.C:
			}
		}
	})
}

func TestWorkflowHarnessZeroExitBeforeAndAfterAdoption(t *testing.T) {
	hostBin := buildFlowsHost(t)

	setupStepRun := func(t *testing.T, shaped bool) (string, *store.Store, string, string, string, string) {
		t.Helper()
		home := shortSocketTestHome(t)
		ctx := t.Context()
		st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })

		consumerLog := filepath.Join(t.TempDir(), "consumer.log")
		port := workflow.PortSpec{CompletionOnly: true}
		if shaped {
			port = workflow.PortSpec{
				Fields: map[string]workflow.OutputFieldSpec{
					"approved": {Type: "boolean", Required: true},
				},
			}
		}
		snap := workflow.LaunchSnapshot{
			Compiled: &workflow.CompiledWorkflow{
				Definition: &workflow.Definition{
					ID:        "exit-timing",
					Version:   "1.0.0",
					NodeOrder: []string{"producer", "consumer"},
					Nodes: map[string]workflow.NodeSpec{
						"producer": {ID: "producer", Uses: "core.harness"},
						"consumer": {ID: "consumer", Uses: "core.command", Needs: []string{"producer"}},
					},
				},
				Ports: map[string]workflow.PortSpec{
					"producer": port,
					"consumer": {CompletionOnly: true},
				},
			},
		}
		snapBytes, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		spec := store.NewWorkflowRun{
			RequestID:      fmt.Sprintf("exit-%v", shaped),
			WorkflowID:     "exit-timing",
			Digest:         "pkg-digest",
			SnapshotDigest: fmt.Sprintf("%x", sha256.Sum256(snapBytes)),
			WorkDir:        t.TempDir(),
			Inputs:         []byte("{}"),
			Snapshot:       snapBytes,
			Steps: []store.WorkflowStep{
				{NodeID: "node-prod", StepID: "producer", Key: "producer", Kind: "session", InvocationID: "inv-1"},
				{NodeID: "node-cons", StepID: "consumer", Key: "consumer", Kind: "tool", InvocationID: "inv-2"},
			},
			Edges: []store.WorkflowEdge{{From: "producer", To: "consumer"}},
		}
		run, _, err := st.CreateWorkflowRun(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.StartAttempt(ctx, run.NodeID); err != nil {
			t.Fatal(err)
		}
		att, err := st.StartAttempt(ctx, "node-prod")
		if err != nil {
			t.Fatal(err)
		}
		return home.State, st, run.RunID, "node-prod", att.ID, consumerLog
	}

	// 1. Zero exit BEFORE adoption (host.ReconcileAll / SessionManager.Reconcile)
	for _, shaped := range []bool{true, false} {
		name := "before_adoption_completion_only"
		if shaped {
			name = "before_adoption_shaped"
		}
		t.Run(name, func(t *testing.T) {
			stateDir, st, _, prodNodeID, attID, consumerLog := setupStepRun(t, shaped)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			sessID := "sess-before-" + attID[:6]
			hostStateDir := filepath.Join(stateDir, "hosts", sessID)
			sockDir, err := os.MkdirTemp("/tmp", "flows-ex-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
			cfg := host.Config{
				SessionID:  sessID,
				Harness:    "codex",
				AttemptID:  attID,
				StateDir:   hostStateDir,
				SocketPath: filepath.Join(sockDir, "h.sock"),
				WorkDir:    t.TempDir(),
				Command:    "/bin/sh",
				Args:       []string{"-c", "exit 0"},
			}
			p, err := startHostProcess(hostBin, nil, cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			rec := p.WaitContext(ctx)
			_ = p.Close()
			if rec.ExitCode == nil || *rec.ExitCode != 0 {
				t.Fatalf("expected zero host exit, got %+v", rec)
			}

			sessions := NewSessionManager(st, stateDir)
			if _, err := sessions.Reconcile(ctx); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			node, err := st.Node(ctx, prodNodeID)
			if err != nil {
				t.Fatal(err)
			}
			var outputsJSON sql.NullString
			if err := st.DB().QueryRowContext(ctx, `SELECT outputs_json FROM workflow_steps WHERE node_id=?`, prodNodeID).Scan(&outputsJSON); err != nil {
				t.Fatal(err)
			}
			if shaped {
				if node.Status == store.Succeeded {
					t.Fatalf("shaped attempt succeeded on zero exit without receipt: %+v", node)
				}
				if node.Status != store.Failed {
					t.Fatalf("shaped attempt status = %s, want failed", node.Status)
				}
				if outputsJSON.Valid && outputsJSON.String != "" {
					t.Fatalf("shaped attempt wrote outputs without receipt: %q", outputsJSON.String)
				}
				if _, err := os.Stat(consumerLog); !os.IsNotExist(err) {
					t.Fatal("consumer started for shaped attempt without receipt")
				}
				consNode, err := st.Node(ctx, "node-cons")
				if err != nil || consNode.Status != store.WaitingForDependencies {
					t.Fatalf("consumer node status = %+v, want waiting_for_dependencies", consNode)
				}
			} else {
				if node.Status != store.Succeeded {
					t.Fatalf("completion-only control status = %s, want succeeded", node.Status)
				}
			}
		})
	}

	// 2. Zero exit AFTER adoption (WatchAdoptedHosts -> runs.completeHostExit)
	for _, shaped := range []bool{true, false} {
		name := "after_adoption_completion_only"
		if shaped {
			name = "after_adoption_shaped"
		}
		t.Run(name, func(t *testing.T) {
			home := shortSocketTestHome(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			port := workflow.PortSpec{CompletionOnly: true}
			if shaped {
				port = workflow.PortSpec{Fields: map[string]workflow.OutputFieldSpec{
					"approved": {Type: "boolean", Required: true},
				}}
			}
			snap := workflow.LaunchSnapshot{
				Compiled: &workflow.CompiledWorkflow{
					Definition: &workflow.Definition{
						ID:        "exit-after-adopt",
						Version:   "1.0.0",
						NodeOrder: []string{"producer", "consumer"},
						Nodes: map[string]workflow.NodeSpec{
							"producer": {ID: "producer", Uses: "core.harness"},
							"consumer": {ID: "consumer", Uses: "core.command", Needs: []string{"producer"}},
						},
					},
					Ports: map[string]workflow.PortSpec{
						"producer": port,
						"consumer": {CompletionOnly: true},
					},
				},
			}
			snapBytes, _ := json.Marshal(snap)
			spec := store.NewWorkflowRun{
				RequestID:      name,
				WorkflowID:     "exit-after-adopt",
				Digest:         "pkg-digest",
				SnapshotDigest: fmt.Sprintf("%x", sha256.Sum256(snapBytes)),
				WorkDir:        t.TempDir(),
				Inputs:         []byte("{}"),
				Snapshot:       snapBytes,
				Steps: []store.WorkflowStep{
					{NodeID: "node-prod", StepID: "producer", Key: "producer", Kind: "session", InvocationID: "inv-1"},
					{NodeID: "node-cons", StepID: "consumer", Key: "consumer", Kind: "tool", InvocationID: "inv-2"},
				},
				Edges: []store.WorkflowEdge{{From: "producer", To: "consumer"}},
			}
			run, _, err := st.CreateWorkflowRun(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.StartAttempt(ctx, run.NodeID); err != nil {
				t.Fatal(err)
			}
			att, err := st.StartAttempt(ctx, "node-prod")
			if err != nil {
				t.Fatal(err)
			}

			releaseFile := filepath.Join(t.TempDir(), "release-exit")
			sessID := "sess-after-" + att.ID[:6]
			hostStateDir := filepath.Join(home.State, "hosts", sessID)
			cfg := host.Config{
				SessionID:  sessID,
				Harness:    "codex",
				AttemptID:  att.ID,
				StateDir:   hostStateDir,
				SocketPath: filepath.Join(home.Runtime, "h-"+sessID+".sock"),
				WorkDir:    t.TempDir(),
				Command:    "/bin/sh",
				Args:       []string{"-c", fmt.Sprintf("while [ ! -f %q ]; do sleep 0.02; done; exit 0", releaseFile)},
			}
			p, err := startHostProcess(hostBin, nil, cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.WaitCheckoutReady(ctx); err != nil {
				t.Fatal(err)
			}
			_ = p.Close()

			// Adopt live host via SessionManager.Reconcile + WatchAdoptedHosts
			sessions := NewSessionManager(st, home.State)
			report, err := sessions.Reconcile(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(report.Adopted) != 1 {
				t.Fatalf("expected 1 adopted host, got %+v", report)
			}
			watchCtx, cancelWatch := context.WithCancel(ctx)
			runs := NewRunManagerWithHostBinary(home, st, sessions, hostBin)
			runs.SetWatcherContext(watchCtx)
			runs.WatchAdoptedHosts(watchCtx)
			defer func() { cancelWatch(); runs.DetachHosts() }()

			// Trigger zero exit immediately AFTER adoption.
			if err := os.WriteFile(releaseFile, []byte("go"), 0600); err != nil {
				t.Fatal(err)
			}

			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			var finalNode store.Node
			for {
				finalNode, err = st.Node(ctx, "node-prod")
				if err == nil && finalNode.Status != store.Running {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatalf("timed out waiting for post-adoption exit completion: %+v", finalNode)
				case <-ticker.C:
				}
			}

			var outputsJSON sql.NullString
			if err := st.DB().QueryRowContext(ctx, `SELECT outputs_json FROM workflow_steps WHERE node_id='node-prod'`).Scan(&outputsJSON); err != nil {
				t.Fatal(err)
			}
			if shaped {
				if finalNode.Status != store.Failed {
					t.Fatalf("shaped post-adoption exit status = %s, want failed", finalNode.Status)
				}
				if outputsJSON.Valid && outputsJSON.String != "" {
					t.Fatalf("shaped post-adoption exit wrote outputs: %q", outputsJSON.String)
				}
				consNode, err := st.Node(ctx, "node-cons")
				if err != nil || consNode.Status != store.WaitingForDependencies {
					t.Fatalf("consumer status = %+v, want waiting_for_dependencies", consNode)
				}
			} else {
				if finalNode.Status != store.Succeeded {
					t.Fatalf("completion-only post-adoption control status = %s, want succeeded", finalNode.Status)
				}
			}
		})
	}
}

func TestWorkflowHarnessRestartCrashWindowsAndStandaloneAdoption(t *testing.T) {
	hostBin := buildFlowsHost(t)
	home := shortSocketTestHome(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	makeSnap := func(wfID string) []byte {
		snap := workflow.LaunchSnapshot{
			Compiled: &workflow.CompiledWorkflow{
				Definition: &workflow.Definition{
					ID:        wfID,
					Version:   "1.0.0",
					NodeOrder: []string{"producer", "consumer"},
					Nodes: map[string]workflow.NodeSpec{
						"producer": {ID: "producer", Uses: "core.harness"},
						"consumer": {ID: "consumer", Uses: "core.command", Needs: []string{"producer"}},
					},
				},
				Ports: map[string]workflow.PortSpec{
					"producer": {Fields: map[string]workflow.OutputFieldSpec{
						"approved": {Type: "boolean", Required: true},
						"item_id":  {Type: "string", Required: true},
					}},
					"consumer": {CompletionOnly: true},
				},
			},
		}
		b, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	createWorkflowWithActiveAttempt := func(reqID, wfID, prodNodeID, consNodeID string) (store.WorkflowRun, store.Attempt) {
		snapBytes := makeSnap(wfID)
		spec := store.NewWorkflowRun{
			RequestID:      reqID,
			WorkflowID:     wfID,
			Digest:         "pkg-" + wfID,
			SnapshotDigest: fmt.Sprintf("%x", sha256.Sum256(snapBytes)),
			WorkDir:        t.TempDir(),
			Inputs:         []byte("{}"),
			Snapshot:       snapBytes,
			Steps: []store.WorkflowStep{
				{NodeID: prodNodeID, StepID: "producer", Key: "producer", Kind: "session", InvocationID: "inv-" + prodNodeID},
				{NodeID: consNodeID, StepID: "consumer", Key: "consumer", Kind: "tool", InvocationID: "inv-" + consNodeID},
			},
			Edges: []store.WorkflowEdge{{From: "producer", To: "consumer"}},
		}
		run, _, err := st.CreateWorkflowRun(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.StartAttempt(ctx, run.NodeID); err != nil {
			t.Fatal(err)
		}
		att, err := st.StartAttempt(ctx, prodNodeID)
		if err != nil {
			t.Fatal(err)
		}
		return run, att
	}

	startSleepHost := func(sessID, attID string) host.Record {
		cfg := host.Config{
			SessionID:  sessID,
			Harness:    "codex",
			AttemptID:  attID,
			StateDir:   filepath.Join(home.State, "hosts", sessID),
			SocketPath: filepath.Join(home.Runtime, "h-"+sessID+".sock"),
			WorkDir:    t.TempDir(),
			Command:    "/bin/sh",
			Args:       []string{"-c", "while :; do sleep 0.05; done"},
		}
		p, err := startHostProcess(hostBin, nil, cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.WaitCheckoutReady(ctx); err != nil {
			t.Fatal(err)
		}
		rec := p.Record()
		_ = p.Close()
		return rec
	}

	// Window 1: Restart BEFORE submission with a live workflow host (no receiver after restart).
	runBefore, attBefore := createWorkflowWithActiveAttempt("win-before", "wf-before", "prod-before", "cons-before")
	recBefore := startSleepHost("sess-win-before", attBefore.ID)

	// Window 2: Restart AFTER outbox capture and BEFORE SQLite commit.
	runCapture, attCapture := createWorkflowWithActiveAttempt("win-capture", "wf-capture", "prod-capture", "cons-capture")
	obCapture, err := host.NewOutbox(home.State, attCapture.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := obCapture.Capture(host.WorkflowResultEventID, string(store.Succeeded), []byte(`{"approved":true,"item_id":"cap-1"}`), nil); err != nil {
		t.Fatal(err)
	}

	// Window 3: Restart AFTER SQLite commit and BEFORE outbox MarkDelivered.
	runCommit, attCommit := createWorkflowWithActiveAttempt("win-commit", "wf-commit", "prod-commit", "cons-commit")
	obCommit, err := host.NewOutbox(home.State, attCommit.ID)
	if err != nil {
		t.Fatal(err)
	}
	commitPayload := []byte(`{"approved":true,"item_id":"com-1"}`)
	if _, err := obCommit.Capture(host.WorkflowResultEventID, string(store.Succeeded), commitPayload, nil); err != nil {
		t.Fatal(err)
	}
	if disp, err := st.CompleteWorkflowAttempt(ctx, attCommit.ID, host.WorkflowResultEventID, store.Succeeded, commitPayload, ""); err != nil || disp.Outcome != "accepted" {
		t.Fatalf("pre-crash commit failed: %+v %v", disp, err)
	}

	// Window 4: Stale attempt receipt + invalid-payload receipt.
	_, attStale := createWorkflowWithActiveAttempt("win-stale", "wf-stale", "prod-stale", "cons-stale")
	if err := st.Transition(ctx, "prod-stale", store.Interrupted, nil); err != nil {
		t.Fatal(err)
	}
	obStale, err := host.NewOutbox(home.State, attStale.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := obStale.Capture(host.WorkflowResultEventID, string(store.Succeeded), []byte(`{"approved":true,"item_id":"stale-1"}`), nil); err != nil {
		t.Fatal(err)
	}

	_, attInvalid := createWorkflowWithActiveAttempt("win-invalid", "wf-invalid", "prod-invalid", "cons-invalid")
	obInvalid, err := host.NewOutbox(home.State, attInvalid.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := obInvalid.Capture(host.WorkflowResultEventID, string(store.Succeeded), []byte(`{"approved":"wrong-type"}`), nil); err != nil {
		t.Fatal(err)
	}

	// Window 5: Standalone live chat session must stay adopted and running across restart.
	chatRunID, err := st.CreateRun(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	chatNode, err := st.AddNode(ctx, store.NewNode{RunID: chatRunID, Kind: "session", Name: "standalone-chat"})
	if err != nil {
		t.Fatal(err)
	}
	chatAtt, err := st.StartAttempt(ctx, chatNode.ID)
	if err != nil {
		t.Fatal(err)
	}
	recChat := startSleepHost("sess-standalone", chatAtt.ID)
	t.Cleanup(func() { stopHostRecord(context.Background(), recChat) })

	// Exercise the ACTUAL daemon startup reconciliation ordering!
	sessions := NewSessionManager(st, home.State)
	runs := NewRunManagerWithHostBinary(home, st, sessions, hostBin)
	runs.SetWatcherContext(ctx)
	if _, err := reconcileDaemonStartup(ctx, st, sessions, runs); err != nil {
		t.Fatalf("reconcileDaemonStartup: %v", err)
	}

	// Assert Window 1 (before submission / live host with no receiver): no stranded running attempt!
	if host.VerifyProcess(recBefore.Child) == nil {
		t.Fatal("orphaned workflow host child is still running after startup reconciliation")
	}
	prodBefore, err := st.Node(ctx, "prod-before")
	if err != nil || prodBefore.Status != store.Interrupted {
		t.Fatalf("prod-before status = %+v, want interrupted", prodBefore)
	}
	wfBefore, err := st.LoadWorkflowRun(ctx, runBefore.RunID)
	if err != nil || wfBefore.Status != store.Interrupted || !strings.Contains(wfBefore.Error, "producer") {
		t.Fatalf("wf-before = %+v, want interrupted identifying producer", wfBefore)
	}
	var beforeOut sql.NullString
	_ = st.DB().QueryRowContext(ctx, `SELECT outputs_json FROM workflow_steps WHERE node_id='prod-before'`).Scan(&beforeOut)
	if beforeOut.Valid && beforeOut.String != "" {
		t.Fatalf("prod-before wrote outputs_json: %q", beforeOut.String)
	}

	// Assert Window 2 (capture-before-commit): replayed into SQLite with outputs, outbox delivered, consumer NOT auto-dispatched!
	prodCapture, err := st.Node(ctx, "prod-capture")
	if err != nil || prodCapture.Status != store.Succeeded {
		t.Fatalf("prod-capture status = %+v, want succeeded", prodCapture)
	}
	var capOut string
	if err := st.DB().QueryRowContext(ctx, `SELECT outputs_json FROM workflow_steps WHERE node_id='prod-capture'`).Scan(&capOut); err != nil {
		t.Fatal(err)
	}
	if capOut != `{"approved":true,"item_id":"cap-1"}` {
		t.Fatalf("prod-capture outputs_json = %q", capOut)
	}
	var capDisp string
	if err := st.DB().QueryRowContext(ctx, `SELECT disposition FROM completion_dispositions WHERE attempt_id=? AND event_id=?`, attCapture.ID, host.WorkflowResultEventID).Scan(&capDisp); err != nil || capDisp != "accepted" {
		t.Fatalf("capture disposition = %q (%v), want accepted", capDisp, err)
	}
	if pending, _ := obCapture.Pending(); len(pending) != 0 {
		t.Fatalf("capture outbox still pending: %+v", pending)
	}
	wfCapture, err := st.LoadWorkflowRun(ctx, runCapture.RunID)
	if err != nil || wfCapture.Status != store.Interrupted {
		t.Fatalf("wf-capture status = %+v, want interrupted (no automatic continuation)", wfCapture)
	}
	consCapture, err := st.Node(ctx, "cons-capture")
	if err != nil || consCapture.Status != store.Interrupted {
		t.Fatalf("cons-capture status = %+v, want interrupted (never ran)", consCapture)
	}

	// Assert Window 3 (commit-before-delivery-mark): already committed, outputs preserved, outbox delivered!
	prodCommit, err := st.Node(ctx, "prod-commit")
	if err != nil || prodCommit.Status != store.Succeeded {
		t.Fatalf("prod-commit status = %+v, want succeeded", prodCommit)
	}
	var comOut string
	if err := st.DB().QueryRowContext(ctx, `SELECT outputs_json FROM workflow_steps WHERE node_id='prod-commit'`).Scan(&comOut); err != nil {
		t.Fatal(err)
	}
	if comOut != string(commitPayload) {
		t.Fatalf("prod-commit outputs_json = %q", comOut)
	}
	if pending, _ := obCommit.Pending(); len(pending) != 0 {
		t.Fatalf("commit outbox still pending: %+v", pending)
	}
	_ = runCommit

	// Assert Window 4 (stale & invalid receipts): durable rejected disposition, no outputs written, outbox delivered!
	var staleDisp, staleReason string
	if err := st.DB().QueryRowContext(ctx, `SELECT disposition, COALESCE(reason,'') FROM completion_dispositions WHERE attempt_id=? AND event_id=?`, attStale.ID, host.WorkflowResultEventID).Scan(&staleDisp, &staleReason); err != nil || staleDisp != "rejected" || staleReason != "attempt_no_longer_active" {
		t.Fatalf("stale disposition = (%q, %q, %v)", staleDisp, staleReason, err)
	}
	if pending, _ := obStale.Pending(); len(pending) != 0 {
		t.Fatalf("stale outbox still pending: %+v", pending)
	}
	var staleOut sql.NullString
	_ = st.DB().QueryRowContext(ctx, `SELECT outputs_json FROM workflow_steps WHERE node_id='prod-stale'`).Scan(&staleOut)
	if staleOut.Valid && staleOut.String != "" {
		t.Fatalf("stale attempt wrote outputs_json: %q", staleOut.String)
	}

	var invDisp, invReason string
	if err := st.DB().QueryRowContext(ctx, `SELECT disposition, COALESCE(reason,'') FROM completion_dispositions WHERE attempt_id=? AND event_id=?`, attInvalid.ID, host.WorkflowResultEventID).Scan(&invDisp, &invReason); err != nil || invDisp != "rejected" || invReason != "invalid_payload" {
		t.Fatalf("invalid disposition = (%q, %q, %v)", invDisp, invReason, err)
	}
	prodInvalid, err := st.Node(ctx, "prod-invalid")
	if err != nil || prodInvalid.Status == store.Succeeded {
		t.Fatalf("invalid payload attempt must not succeed: %+v", prodInvalid)
	}

	// Assert Window 5 (standalone chat): stays adopted and Running!
	chatAfter, err := st.Node(ctx, chatNode.ID)
	if err != nil || chatAfter.Status != store.Running {
		t.Fatalf("standalone chat status = %+v, want running", chatAfter)
	}
	if _, ok := sessions.Adopted(recChat.SessionID); !ok {
		t.Fatal("standalone chat host was not kept adopted")
	}

	// Assert Window 6 (transient DB failure leaves outbox receipt pending!).
	closedHome := shortSocketTestHome(t)
	closedStore, err := store.Open(ctx, filepath.Join(closedHome.State, "closed.db"))
	if err != nil {
		t.Fatal(err)
	}
	obTransient, err := host.NewOutbox(closedHome.State, "att-transient")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := obTransient.Capture(host.WorkflowResultEventID, string(store.Succeeded), []byte(`{"approved":true}`), nil); err != nil {
		t.Fatal(err)
	}
	_ = closedStore.Close()
	pendingRecs, _ := obTransient.Pending()
	if _, err := host.ReconcileWorkflowResultReceipt(ctx, closedStore, obTransient, "att-transient", pendingRecs[0]); err == nil {
		t.Fatal("expected transient DB error on closed store")
	}
	if stillPending, err := obTransient.Pending(); err != nil || len(stillPending) != 1 {
		t.Fatalf("receipt was not left pending on transient DB error: %+v (%v)", stillPending, err)
	}
}

func TestWorkflowHarnessRetryUsesPinnedSnapshotAndRejectsMissingArtifact(t *testing.T) {
	home := shortSocketTestHome(t)
	cliBin := buildFlowsCLI(t)
	hostBin := buildFlowsHost(t)
	origWorkDir := filepath.Join(t.TempDir(), "orig-workdir")
	if err := os.MkdirAll(origWorkDir, 0700); err != nil {
		t.Fatal(err)
	}
	promptCapture := filepath.Join(t.TempDir(), "captured-prompt.txt")
	workdirCapture := filepath.Join(t.TempDir(), "captured-workdir.txt")
	attemptLog := filepath.Join(t.TempDir(), "attempts.log")
	readyFile := filepath.Join(t.TempDir(), "ready.txt")

	script := filepath.Join(t.TempDir(), "codex-retry-fixture")
	scriptBody := fmt.Sprintf(`#!/bin/sh
case "$1" in
--version) echo 'codex-fixture 0.172.0'; exit 0 ;;
--help) echo 'resume --ask-for-approval --sandbox --no-daemon'; exit 0 ;;
esac
pwd > %q
printf '%%s\n' "$@" > %q
echo "$FLOWS_ATTEMPT_ID" >> %q
printf '%%s\n%%s\n' "$FLOWS_ATTEMPT_ID" "$FLOWS_ATTEMPT_TOKEN" > %q.tmp
mv %q.tmp %q
while :; do sleep 0.05; done
`, workdirCapture, promptCapture, attemptLog, readyFile, readyFile, readyFile)
	if err := os.WriteFile(script, []byte(scriptBody), 0700); err != nil {
		t.Fatal(err)
	}

	settings, err := config.LoadSettings(home.Settings())
	if err != nil {
		t.Fatal(err)
	}
	settings.Harnesses = map[harness.Kind]config.HarnessSettings{
		harness.KindCodex: {Executable: script, CodexApprovalPolicy: "never", CodexSandboxMode: "danger-full-access"},
	}
	if _, err := config.SaveSettings(home.Settings(), settings.Revision, settings); err != nil {
		t.Fatal(err)
	}

	wfDir := filepath.Join(home.Workflows(), "pinned-retry")
	writePackageFile(t, wfDir, "workflow.yaml", `schema: flows/v1
id: pinned-retry
version: 1.0.0
inputs:
  ticket: {type: string, required: true}
nodes:
  producer:
    uses: core.harness
    with:
      harness: codex
      prompt_template: prompt.md
      arguments:
        ticket: ${{ inputs.ticket }}
    outputs:
      approved: {type: boolean, required: true}
outputs:
  approved: ${{ nodes.producer.outputs.approved }}
`)
	writePackageFile(t, wfDir, "prompt.md", "ORIGINAL-V1-PROMPT ticket={{ ticket }}")

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	runnerCtx, cancelRunner := context.WithCancel(ctx)
	st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	worker := newLibraryReconciler(home)
	worker.reconcile(ctx)
	sessions := NewSessionManager(st, home.State)
	runs := NewRunManagerWithHostBinary(home, st, sessions, hostBin)
	defer runs.CloseHosts()
	runner := &workflowRunner{
		ctx:           runnerCtx,
		state:         st,
		library:       worker,
		runs:          runs,
		cancellations: make(map[string]context.CancelFunc),
		cliBinary:     cliBin,
	}
	defer func() { cancelRunner(); runner.wg.Wait() }()
	startResultListener(t, home, runner)

	// 1. Launch original run and simulate daemon interruption before submission.
	digestV1 := worker.snapshot().Entries[0].Digest
	reqV1 := workflowLaunchRequest{
		RequestID:      "orig-run-1",
		WorkflowID:     "pinned-retry",
		ExpectedDigest: digestV1,
		WorkDir:        origWorkDir,
		Inputs:         map[string]any{"ticket": "PROJ-77"},
	}
	specV1, snapV1, err := runner.prepareLaunch(reqV1)
	if err != nil {
		t.Fatal(err)
	}
	origRun, _, err := st.CreateWorkflowRun(ctx, specV1)
	if err != nil {
		t.Fatal(err)
	}
	runner.start(origRun, specV1, snapV1, reqV1)

	waitReady := func() (string, string) {
		t.Helper()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			if raw, err := os.ReadFile(readyFile); err == nil {
				parts := strings.Fields(string(raw))
				if len(parts) == 2 {
					return parts[0], parts[1]
				}
			}
			select {
			case <-ctx.Done():
				t.Fatal("timed out waiting for harness ready")
			case <-ticker.C:
			}
		}
	}
	origAttID, origTok := waitReady()

	// Stop runner to simulate restart, then reconcile startup so origRun is interrupted.
	cancelRunner()
	runner.wg.Wait()
	if _, err := reconcileDaemonStartup(ctx, st, sessions, runs); err != nil {
		t.Fatal(err)
	}
	interruptedRun, err := st.LoadWorkflowRun(ctx, origRun.RunID)
	if err != nil || interruptedRun.Status != store.Interrupted {
		t.Fatalf("origRun after interruption = %+v (%v)", interruptedRun, err)
	}

	// 2. Change the installed workflow on disk to v2.0.0 and reconcile the library!
	writePackageFile(t, wfDir, "workflow.yaml", `schema: flows/v1
id: pinned-retry
version: 2.0.0
inputs:
  ticket: {type: string, required: true}
nodes:
  producer:
    uses: core.harness
    with:
      harness: codex
      prompt_template: prompt.md
      arguments:
        ticket: ${{ inputs.ticket }}
    outputs:
      approved: {type: boolean, required: true}
outputs:
  approved: ${{ nodes.producer.outputs.approved }}
`)
	writePackageFile(t, wfDir, "prompt.md", "CHANGED-V2-PROMPT ticket={{ ticket }}")
	worker.reconcile(ctx)
	if worker.snapshot().Entries[0].Digest == digestV1 {
		t.Fatal("expected installed workflow digest to change")
	}

	// Start a fresh runner (post-restart daemon) and remove ready file.
	_ = os.Remove(readyFile)
	runnerCtx2, cancelRunner2 := context.WithCancel(ctx)
	runner2 := &workflowRunner{
		ctx:           runnerCtx2,
		state:         st,
		library:       worker,
		runs:          runs,
		cancellations: make(map[string]context.CancelFunc),
		cliBinary:     cliBin,
	}
	defer func() { cancelRunner2(); runner2.wg.Wait() }()
	// Re-bind result listener to runner2.
	_ = os.Remove(home.Socket())
	startResultListener(t, home, runner2)

	// 3. Call POST /v1/workflows/retry TWICE with the same request_id -> must create ONE new run!
	retryBody := fmt.Sprintf(`{"request_id":"retry-req-1","prior_run_id":%q}`, origRun.RunID)
	res1 := httptest.NewRecorder()
	runner2.serveRetry(res1, httptest.NewRequest(http.MethodPost, "/v1/workflows/retry", strings.NewReader(retryBody)))
	if res1.Code != http.StatusOK {
		t.Fatalf("first retry status = %d: %s", res1.Code, res1.Body)
	}
	var retryRun1 store.WorkflowRun
	if err := json.Unmarshal(res1.Body.Bytes(), &retryRun1); err != nil {
		t.Fatal(err)
	}
	if retryRun1.RunID == origRun.RunID || retryRun1.NodeID == origRun.NodeID {
		t.Fatalf("retry reused original IDs: orig=%+v retry=%+v", origRun, retryRun1)
	}

	res2 := httptest.NewRecorder()
	runner2.serveRetry(res2, httptest.NewRequest(http.MethodPost, "/v1/workflows/retry", strings.NewReader(retryBody)))
	if res2.Code != http.StatusOK {
		t.Fatalf("duplicate retry status = %d: %s", res2.Code, res2.Body)
	}
	var retryRun2 store.WorkflowRun
	if err := json.Unmarshal(res2.Body.Bytes(), &retryRun2); err != nil {
		t.Fatal(err)
	}
	if retryRun2.RunID != retryRun1.RunID {
		t.Fatalf("repeated retry created duplicate run: %s vs %s", retryRun1.RunID, retryRun2.RunID)
	}

	// Verify the retry run used ORIGINAL pinned prompt, ORIGINAL inputs, ORIGINAL working dir, and FRESH attempt ID!
	retryAttID, retryTok := waitReady()
	if retryAttID == origAttID {
		t.Fatalf("retry reused original attempt ID %s", origAttID)
	}
	capturedPrompt, _ := os.ReadFile(promptCapture)
	if !strings.Contains(string(capturedPrompt), "ORIGINAL-V1-PROMPT ticket=PROJ-77") || strings.Contains(string(capturedPrompt), "CHANGED-V2-PROMPT") {
		t.Fatalf("retry did not use original pinned snapshot/inputs: %q", string(capturedPrompt))
	}
	capturedWD, _ := os.ReadFile(workdirCapture)
	evalOrig, _ := filepath.EvalSymlinks(origWorkDir)
	evalCaptured, _ := filepath.EvalSymlinks(strings.TrimSpace(string(capturedWD)))
	if evalCaptured != evalOrig {
		t.Fatalf("retry work_dir = %q, want %q", evalCaptured, evalOrig)
	}

	// 4. Send a LATE result for the OLD attempt -> must be rejected without affecting the new retry attempt!
	lateBody := fmt.Sprintf(`{"attempt_id":%q,"token":%q,"output":{"approved":false}}`, origAttID, origTok)
	lateRes := httptest.NewRecorder()
	runner2.submitHarnessResult(lateRes, httptest.NewRequest(http.MethodPost, "/v1/workflows/result", strings.NewReader(lateBody)))
	if lateRes.Code != http.StatusForbidden {
		t.Fatalf("late result for old attempt status = %d, want 403", lateRes.Code)
	}

	// Submit valid result for the NEW retry attempt -> succeeds!
	validBody := fmt.Sprintf(`{"attempt_id":%q,"token":%q,"output":{"approved":true}}`, retryAttID, retryTok)
	validRes := httptest.NewRecorder()
	runner2.submitHarnessResult(validRes, httptest.NewRequest(http.MethodPost, "/v1/workflows/result", strings.NewReader(validBody)))
	if validRes.Code != http.StatusOK {
		t.Fatalf("retry attempt submission status = %d: %s", validRes.Code, validRes.Body)
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		cur, err := st.WorkflowRunByRequest(ctx, "retry-req-1")
		if err == nil && cur.Status == store.Succeeded {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for retry run to succeed")
		case <-ticker.C:
		}
	}

	// 5. Remove a required pinned artifact (original working directory) -> retry returns 409 requiring explicit version selection!
	if err := os.RemoveAll(origWorkDir); err != nil {
		t.Fatal(err)
	}
	missingBody := fmt.Sprintf(`{"request_id":"retry-req-missing","prior_run_id":%q}`, origRun.RunID)
	missingRes := httptest.NewRecorder()
	runner2.serveRetry(missingRes, httptest.NewRequest(http.MethodPost, "/v1/workflows/retry", strings.NewReader(missingBody)))
	if missingRes.Code != http.StatusConflict {
		t.Fatalf("missing artifact retry status = %d, want 409 (%s)", missingRes.Code, missingRes.Body)
	}
	var errPayload struct {
		Code                     string   `json:"code"`
		Message                  string   `json:"message"`
		Missing                  []string `json:"missing"`
		RequiresVersionSelection bool     `json:"requires_version_selection"`
	}
	if err := json.Unmarshal(missingRes.Body.Bytes(), &errPayload); err != nil {
		t.Fatal(err)
	}
	if errPayload.Code != "pinned_artifacts_unavailable" || !errPayload.RequiresVersionSelection || len(errPayload.Missing) == 0 {
		t.Fatalf("unexpected missing artifact response: %+v", errPayload)
	}
	if _, err := st.WorkflowRunByRequest(ctx, "retry-req-missing"); err == nil {
		t.Fatal("retry created a run despite missing pinned artifact")
	}
}
