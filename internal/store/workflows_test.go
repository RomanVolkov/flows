package store

import (
	"database/sql"
	"errors"
	"testing"
)

func TestWorkflowRunTransactionAndInterruption(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	spec := NewWorkflowRun{RequestID: "request", WorkflowID: "external", Digest: "package", SnapshotDigest: "snapshot", Inputs: []byte("{}"), Snapshot: []byte("{}"),
		Steps: []WorkflowStep{{NodeID: "step", StepID: "invoke", Kind: "tool", ToolID: "tool", CacheKey: "build", BinaryDigest: "binary", InvocationID: "call"}}}
	broken := spec
	broken.Edges = []WorkflowEdge{{From: "missing", To: "invoke"}}
	if _, _, err := s.CreateWorkflowRun(ctx, broken); err == nil {
		t.Fatal("invalid edge did not roll back run")
	}
	if _, err := s.WorkflowRunByRequest(ctx, spec.RequestID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("run survived rollback: %v", err)
	}
	run, created, err := s.CreateWorkflowRun(ctx, spec)
	if err != nil || !created {
		t.Fatalf("run not created: %v", err)
	}
	duplicate, created, err := s.CreateWorkflowRun(ctx, spec)
	if err != nil || created || duplicate.RunID != run.RunID {
		t.Fatalf("idempotency failed: %+v %v", duplicate, err)
	}
	if got := scalar[string](t, s.db, "SELECT pinned_cache_key FROM workflow_steps WHERE node_id=?", "step"); got != "build" {
		t.Fatalf("pinned build = %q", got)
	}
	if _, err := s.StartAttempt(ctx, "step"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkWorkflowStepInFlight(ctx, "step"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUnfinishedRunsInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range view.Nodes {
		if node.Status != Interrupted || (node.ID == "step" && node.Detail == "") {
			t.Fatalf("wrong interruption state: %+v", node)
		}
	}
	if _, err := s.RemoveSubtree(ctx, run.NodeID); err != nil {
		t.Fatal(err)
	}
	if got := scalar[int](t, s.db, "SELECT count(*) FROM workflow_steps"); got != 0 {
		t.Fatalf("%d workflow steps remain", got)
	}
	if got := scalar[int](t, s.db, "SELECT count(*) FROM workflow_runs"); got != 0 {
		t.Fatalf("%d workflow runs remain", got)
	}
}

func TestWorkflowRootCanLinkToHarnessAcrossRuns(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	parentRun, err := s.CreateRun(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	harness, err := s.AddNode(ctx, NewNode{RunID: parentRun, Kind: "session", Name: "Claude"})
	if err != nil {
		t.Fatal(err)
	}
	for _, requestID := range []string{"child-one", "child-two"} {
		spec := NewWorkflowRun{RequestID: requestID, WorkflowID: "external", Digest: "package", SnapshotDigest: requestID,
			Inputs: []byte("{}"), Snapshot: []byte("{}"), ParentNodeID: harness.ID}
		if _, created, err := s.CreateWorkflowRun(ctx, spec); err != nil || !created {
			t.Fatalf("create linked workflow %s: created=%v err=%v", requestID, created, err)
		}
	}
	view, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	children := 0
	for _, node := range view.Nodes {
		if node.Kind == "group" && node.ParentID != nil && *node.ParentID == harness.ID {
			children++
		}
	}
	if children != 2 {
		t.Fatalf("linked workflow roots = %d, want 2: %+v", children, view.Nodes)
	}
	if _, err := s.RemoveSubtree(ctx, harness.ID); err != nil {
		t.Fatal(err)
	}
	if got := scalar[int](t, s.db, "SELECT count(*) FROM nodes WHERE kind='group'"); got != 0 {
		t.Fatalf("linked workflow roots remain after deleting harness: %d", got)
	}
}

func TestWorkflowStepOutputsAppearInWorkspaceSnapshot(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	spec := NewWorkflowRun{RequestID: "output-request", WorkflowID: "external", Digest: "package", SnapshotDigest: "snapshot", Inputs: []byte("{}"), Snapshot: []byte("{}"),
		Steps: []WorkflowStep{{NodeID: "output-step", StepID: "lookup", Kind: "tool", ToolID: "tool", InvocationID: "call"}}}
	if _, _, err := s.CreateWorkflowRun(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "output-step"); err != nil {
		t.Fatal(err)
	}
	outputs := map[string]any{"summary": "Fetched ticket PROJ-42", "url": "https://example.test/PROJ-42"}
	if err := s.FinishWorkflowNode(ctx, "output-step", Succeeded, outputs, ""); err != nil {
		t.Fatal(err)
	}
	view, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range view.Nodes {
		if node.ID == "output-step" && string(node.Outputs) == `{"summary":"Fetched ticket PROJ-42","url":"https://example.test/PROJ-42"}` {
			return
		}
	}
	t.Fatalf("tool outputs not present in snapshot: %+v", view.Nodes)
}

func TestMarkUnfinishedRunsInterruptedPreservesLiveSessionAttempts(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	spec := NewWorkflowRun{RequestID: "live-session-request", WorkflowID: "external", Digest: "package", SnapshotDigest: "snapshot", Inputs: []byte("{}"), Snapshot: []byte("{}"),
		Steps: []WorkflowStep{{NodeID: "live-step", StepID: "invoke", Kind: "session", InvocationID: "call"}}}
	if _, _, err := s.CreateWorkflowRun(ctx, spec); err != nil {
		t.Fatal(err)
	}
	attempt, err := s.StartAttempt(ctx, "live-step")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUnfinishedRunsInterrupted(ctx, attempt.ID); err != nil {
		t.Fatal(err)
	}
	view, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range view.Nodes {
		if node.ID == "live-step" && node.Status != Running {
			t.Fatalf("live session node was interrupted: %+v", node)
		}
	}
	run, err := s.WorkflowRunByRequest(ctx, spec.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != Interrupted {
		t.Fatalf("workflow orchestration status = %q, want interrupted", run.Status)
	}
}

func TestFinishWorkflowAttemptGuardsActiveAttemptAndCommitsAtomically(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	spec := NewWorkflowRun{
		RequestID: "attempt-guard", WorkflowID: "external", Digest: "pkg", SnapshotDigest: "snap",
		Inputs: []byte("{}"), Snapshot: []byte("{}"),
		Steps: []WorkflowStep{
			{NodeID: "step-1", StepID: "produce", Kind: "session", InvocationID: "call-1"},
			{NodeID: "step-2", StepID: "skip-me", Kind: "tool", InvocationID: "call-2"},
		},
	}
	run, _, err := s.CreateWorkflowRun(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	att1, err := s.StartAttempt(ctx, "step-1")
	if err != nil {
		t.Fatal(err)
	}

	// Empty or wrong attempt ID is rejected without touching node or outputs.
	if err := s.FinishWorkflowAttempt(ctx, "step-1", "", Succeeded, map[string]any{"ok": true}, ""); !errors.Is(err, ErrAttemptMismatch) {
		t.Fatalf("empty attempt id err = %v, want ErrAttemptMismatch", err)
	}
	if err := s.FinishWorkflowAttempt(ctx, "step-1", "foreign-attempt", Succeeded, map[string]any{"ok": true}, ""); !errors.Is(err, ErrAttemptMismatch) {
		t.Fatalf("foreign attempt id err = %v, want ErrAttemptMismatch", err)
	}
	node, err := s.Node(ctx, "step-1")
	if err != nil || node.Status != Running {
		t.Fatalf("node mutated after rejected finish: %+v %v", node, err)
	}
	if got := scalar[int](t, s.db, "SELECT count(*) FROM workflow_steps WHERE node_id='step-1' AND outputs_json IS NOT NULL"); got != 0 {
		t.Fatalf("outputs written on rejected finish")
	}

	// Matching active attempt commits status, attempt, and outputs together.
	if err := s.FinishWorkflowAttempt(ctx, "step-1", att1.ID, Succeeded, map[string]any{"approved": true}, ""); err != nil {
		t.Fatal(err)
	}
	node, err = s.Node(ctx, "step-1")
	if err != nil || node.Status != Succeeded {
		t.Fatalf("node after finish = %+v, %v", node, err)
	}
	if got := scalar[string](t, s.db, "SELECT outputs_json FROM workflow_steps WHERE node_id='step-1'"); got != `{"approved":true}` {
		t.Fatalf("outputs_json = %q", got)
	}
	if got := scalar[string](t, s.db, "SELECT status FROM node_attempts WHERE id=?", att1.ID); got != string(Succeeded) {
		t.Fatalf("attempt status = %q", got)
	}

	// Re-finishing an already terminal step fails.
	if err := s.FinishWorkflowAttempt(ctx, "step-1", att1.ID, Failed, nil, "late"); !errors.Is(err, ErrTransition) {
		t.Fatalf("second finish err = %v, want ErrTransition", err)
	}

	// Skipped nodes and workflow roots preserve FinishWorkflowNode path.
	if err := s.FinishWorkflowNode(ctx, "step-2", Skipped, nil, ""); err != nil {
		t.Fatalf("skip node: %v", err)
	}
	if _, err := s.StartAttempt(ctx, run.NodeID); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishWorkflowNode(ctx, run.NodeID, Succeeded, map[string]any{"approved": true}, ""); err != nil {
		t.Fatalf("finish root: %v", err)
	}
}

func TestCompleteWorkflowAttemptIdempotentConflictAndStaleRejection(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	spec := NewWorkflowRun{
		RequestID: "complete-guard", WorkflowID: "external", Digest: "pkg", SnapshotDigest: "snap",
		Inputs: []byte("{}"), Snapshot: []byte("{}"),
		Steps: []WorkflowStep{
			{NodeID: "step-live", StepID: "live", Kind: "session", InvocationID: "call-1"},
			{NodeID: "step-stale", StepID: "stale", Kind: "session", InvocationID: "call-2"},
		},
	}
	if _, _, err := s.CreateWorkflowRun(ctx, spec); err != nil {
		t.Fatal(err)
	}
	attLive, err := s.StartAttempt(ctx, "step-live")
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"approved":true,"items":["a"]}`)
	disp, err := s.CompleteWorkflowAttempt(ctx, attLive.ID, "workflow-result", Succeeded, payload, "")
	if err != nil || disp.Outcome != "accepted" {
		t.Fatalf("first completion = %+v, %v", disp, err)
	}
	if got := scalar[string](t, s.db, "SELECT outputs_json FROM workflow_steps WHERE node_id='step-live'"); got != string(payload) {
		t.Fatalf("outputs_json = %q", got)
	}

	// Identical replay returns accepted without error.
	replay, err := s.CompleteWorkflowAttempt(ctx, attLive.ID, "workflow-result", Succeeded, payload, "")
	if err != nil || replay.Outcome != "accepted" {
		t.Fatalf("idempotent replay = %+v, %v", replay, err)
	}

	// Conflicting payload on same event_id returns ErrCompletionConflict without changing outputs.
	if _, err := s.CompleteWorkflowAttempt(ctx, attLive.ID, "workflow-result", Succeeded, []byte(`{"approved":false}`), ""); !errors.Is(err, ErrCompletionConflict) {
		t.Fatalf("conflicting replay err = %v, want ErrCompletionConflict", err)
	}
	if got := scalar[string](t, s.db, "SELECT outputs_json FROM workflow_steps WHERE node_id='step-live'"); got != string(payload) {
		t.Fatalf("outputs mutated after conflict: %q", got)
	}

	// Stale (interrupted/replaced) attempt gets durable rejection without changing outputs or newer attempt.
	attStale, err := s.StartAttempt(ctx, "step-stale")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Transition(ctx, "step-stale", Interrupted, nil); err != nil {
		t.Fatal(err)
	}
	attNew, err := s.ResumeAttempt(ctx, "step-stale")
	if err != nil {
		t.Fatal(err)
	}
	staleDisp, err := s.CompleteWorkflowAttempt(ctx, attStale.ID, "workflow-result", Succeeded, []byte(`{"approved":true}`), "")
	if err != nil || staleDisp.Outcome != "rejected" || staleDisp.Reason != "attempt_no_longer_active" {
		t.Fatalf("stale completion = %+v, %v", staleDisp, err)
	}
	node, err := s.Node(ctx, "step-stale")
	if err != nil || node.Status != Running || node.AttemptID == nil || *node.AttemptID != attNew.ID {
		t.Fatalf("newer attempt disturbed by stale completion: %+v %v", node, err)
	}
	if got := scalar[int](t, s.db, "SELECT count(*) FROM workflow_steps WHERE node_id='step-stale' AND outputs_json IS NOT NULL"); got != 0 {
		t.Fatalf("stale completion wrote outputs")
	}
}
