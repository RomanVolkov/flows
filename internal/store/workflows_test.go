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
