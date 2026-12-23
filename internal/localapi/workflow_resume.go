package localapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/romanvolkov/flows/internal/store"
	"github.com/romanvolkov/flows/internal/workflow"
)

// workflowResumeState holds persisted step statuses and outputs from an
// interrupted workflow run so resumeRun can skip completed steps and resume
// interrupted harness steps in place.
type workflowResumeState struct {
	byNodeID map[string]store.StoredWorkflowStep
	byParent map[string]map[string]store.StoredWorkflowStep
}

func newWorkflowResumeState(steps []store.StoredWorkflowStep) *workflowResumeState {
	state := &workflowResumeState{
		byNodeID: make(map[string]store.StoredWorkflowStep, len(steps)),
		byParent: make(map[string]map[string]store.StoredWorkflowStep),
	}
	for _, s := range steps {
		state.byNodeID[s.NodeID] = s
		if state.byParent[s.ParentNodeID] == nil {
			state.byParent[s.ParentNodeID] = make(map[string]store.StoredWorkflowStep)
		}
		state.byParent[s.ParentNodeID][s.Key] = s
	}
	return state
}

func decodeStoredOutputs(raw json.RawMessage) map[string]any {
	out := make(map[string]any)
	if len(raw) == 0 {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	return out
}

func decodeStoredFanOutItems(out map[string]any) ([]map[string]any, bool) {
	raw, ok := out["items"]
	if !ok || raw == nil {
		return nil, false
	}
	if rows, ok := raw.([]map[string]any); ok {
		return rows, true
	}
	slice, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	rows := make([]map[string]any, 0, len(slice))
	for _, entry := range slice {
		if m, ok := entry.(map[string]any); ok {
			rows = append(rows, m)
		}
	}
	return rows, true
}

// shouldAutoResumeRun reports whether an interrupted workflow run is safe to
// resume automatically on daemon startup: every interrupted in-flight step
// must be a resumable agent session, wait, or watch (never a tool step whose
// in-flight side effects are unknown).
func (r *workflowRunner) shouldAutoResumeRun(ctx context.Context, runID string) bool {
	steps, err := r.state.LoadWorkflowSteps(ctx, runID)
	if err != nil || len(steps) == 0 {
		return false
	}
	hasResumableInFlight := false
	for _, s := range steps {
		if s.Status != store.Interrupted || s.AttemptID == "" {
			continue
		}
		switch s.Kind {
		case "session", "watch", "group":
			if s.Kind == "session" || s.Kind == "watch" {
				hasResumableInFlight = true
			}
		default:
			// A tool/command step was actively running when the daemon died,
			// so its side effects are unknown; leave the run interrupted.
			return false
		}
	}
	return hasResumableInFlight
}

// resumeRun reopens an interrupted workflow run in place, keeping completed
// steps and their outputs, resuming interrupted harness conversations with
// "continue", and executing the remaining DAG steps.
func (r *workflowRunner) resumeRun(ctx context.Context, runID string) error {
	stored, err := r.state.LoadWorkflowRun(ctx, runID)
	if err != nil {
		return err
	}
	if stored.Status != store.Interrupted {
		return fmt.Errorf("workflow run %s is %s, not interrupted", runID, stored.Status)
	}
	var snapshot workflow.LaunchSnapshot
	if err := json.Unmarshal(stored.Snapshot, &snapshot); err != nil {
		return fmt.Errorf("decode workflow snapshot: %w", err)
	}
	if missing := r.verifyPinnedSnapshotArtifacts(&snapshot, stored.WorkDir); len(missing) > 0 {
		return fmt.Errorf("cannot resume workflow %s: missing pinned artifacts (%s)", stored.WorkflowID, strings.Join(missing, ", "))
	}
	var rawInputs map[string]any
	if len(stored.Inputs) > 0 {
		if err := json.Unmarshal(stored.Inputs, &rawInputs); err != nil {
			return fmt.Errorf("decode workflow inputs: %w", err)
		}
	}
	storedSteps, err := r.state.LoadWorkflowSteps(ctx, runID)
	if err != nil {
		return err
	}
	resume := newWorkflowResumeState(storedSteps)

	// Reconstruct top-level steps in definition order using their existing node IDs.
	topByKey := resume.byParent[stored.RootNodeID]
	def := snapshot.Compiled.Definition
	steps := make([]store.WorkflowStep, 0, len(def.NodeOrder))
	for _, id := range def.NodeOrder {
		if existing, ok := topByKey[id]; ok {
			steps = append(steps, existing.WorkflowStep)
		} else {
			return fmt.Errorf("interrupted workflow run %s is missing top-level step %q", runID, id)
		}
	}

	run, err := r.state.ReopenInterruptedWorkflowRun(ctx, runID)
	if err != nil {
		return err
	}
	spec := store.NewWorkflowRun{
		WorkflowID:     stored.WorkflowID,
		Digest:         stored.Digest,
		SnapshotDigest: stored.SnapshotDigest,
		PackageDir:     stored.PackageDir,
		WorkDir:        stored.WorkDir,
		ParentNodeID:   stored.ParentNodeID,
		Inputs:         stored.Inputs,
		Snapshot:       stored.Snapshot,
		Steps:          steps,
		Edges:          graphEdges(&snapshot),
	}
	req := workflowLaunchRequest{
		WorkflowID: stored.WorkflowID,
		WorkDir:    stored.WorkDir,
		Inputs:     rawInputs,
	}

	r.startResumed(run, spec, &snapshot, req, resume)
	return nil
}

func (r *workflowRunner) startResumed(run store.WorkflowRun, spec store.NewWorkflowRun, snapshot *workflow.LaunchSnapshot, req workflowLaunchRequest, resume *workflowResumeState) {
	ctx, cancel := context.WithCancel(r.ctx)
	r.mu.Lock()
	r.wg.Add(1)
	for _, step := range spec.Steps {
		r.cancellations[step.NodeID] = cancel
	}
	if resume != nil {
		for nodeID := range resume.byNodeID {
			r.cancellations[nodeID] = cancel
		}
	}
	r.cancellations[run.NodeID] = cancel
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		defer cancel()
		defer func() {
			r.mu.Lock()
			delete(r.cancellations, run.NodeID)
			for _, step := range spec.Steps {
				delete(r.cancellations, step.NodeID)
			}
			if resume != nil {
				for nodeID := range resume.byNodeID {
					delete(r.cancellations, nodeID)
				}
			}
			r.mu.Unlock()
		}()
		r.executeResumed(ctx, run, spec, snapshot, req, resume)
	}()
}

func (r *workflowRunner) executeResumed(ctx context.Context, run store.WorkflowRun, spec store.NewWorkflowRun, snapshot *workflow.LaunchSnapshot, req workflowLaunchRequest, resume *workflowResumeState) {
	inputs, err := workflow.ResolveInputs(snapshot.Compiled.Definition, req.Inputs)
	var output map[string]any
	if err == nil {
		output, err = r.executeGraph(ctx, run, spec, snapshot, spec.Steps, spec.Edges, inputs, resume)
	}
	status := store.Succeeded
	if r.ctx.Err() != nil {
		return
	}
	saveCtx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
	defer cancel()
	message := ""
	if err != nil {
		status = store.Failed
		message = err.Error()
	}
	if ctx.Err() != nil {
		status = store.Cancelled
	}
	_ = r.state.FinishWorkflowNode(saveCtx, run.NodeID, status, output, message)
}
