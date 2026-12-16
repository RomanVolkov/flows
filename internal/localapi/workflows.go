package localapi

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/romanvolkov/flows/internal/library"
	"github.com/romanvolkov/flows/internal/store"
	"github.com/romanvolkov/flows/internal/workflow"
)

type workflowLaunchRequest struct {
	RequestID      string         `json:"request_id"`
	WorkflowID     string         `json:"workflow_id"`
	ExpectedDigest string         `json:"expected_digest"`
	WorkDir        string         `json:"work_dir"`
	ParentNodeID   string         `json:"parent_node_id,omitempty"`
	Inputs         map[string]any `json:"inputs"`
}

type workflowRetryRequest struct {
	RequestID  string `json:"request_id"`
	PriorRunID string `json:"prior_run_id"`
}

type workflowSummary struct {
	library.IndexEntry
	Description string                `json:"description,omitempty"`
	Form        workflow.WorkflowForm `json:"form"`
}

func (r *workflowRunner) serveHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/v1/workflows" {
		if !method(w, req, http.MethodGet) {
			return
		}
		r.library.syncFromDisk()
		r.library.mu.RLock()
		entries := r.library.index.Entries
		prepared := r.library.prepared
		preparing := r.library.lastScan == nil
		r.library.mu.RUnlock()
		workflows := make([]workflowSummary, 0)
		for _, entry := range entries {
			preparing = preparing || entry.Status == "preparing"
			if entry.Kind != library.KindWorkflow || entry.Status != "ready" {
				continue
			}
			if snapshot := prepared[entry.ID]; snapshot != nil {
				def := snapshot.Compiled.Definition
				workflows = append(workflows, workflowSummary{
					IndexEntry: entry, Description: def.Description, Form: workflow.NewWorkflowForm(def, ""),
				})
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"workflows": workflows, "preparing": preparing})
		return
	}
	if !method(w, req, http.MethodPost) {
		return
	}
	var input workflowLaunchRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, req.Body, MaxBodyBytes))
	if err := decoder.Decode(&input); err != nil || input.RequestID == "" || input.WorkflowID == "" || input.ExpectedDigest == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "request_id, workflow_id, and expected_digest are required")
		return
	}
	ctx := req.Context()
	if existing, err := r.state.WorkflowRunByRequest(ctx, input.RequestID); err == nil {
		writeJSON(w, http.StatusOK, existing)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "lookup_failed", err.Error())
		return
	}
	spec, compiled, err := r.prepareLaunch(input)
	if err != nil {
		if errors.Is(err, errStaleWorkflow) {
			r.library.trigger()
			writeError(w, http.StatusConflict, "workflow_changed", err.Error())
		} else {
			writeError(w, http.StatusUnprocessableEntity, "invalid_workflow_run", err.Error())
		}
		return
	}
	if input.ParentNodeID != "" {
		parent, err := r.state.Node(ctx, input.ParentNodeID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && parent.Kind != "session") {
			writeError(w, http.StatusUnprocessableEntity, "invalid_workflow_parent", "parent_node_id must identify an existing harness session")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "parent_lookup_failed", err.Error())
			return
		}
	}
	run, created, err := r.state.CreateWorkflowRun(ctx, spec)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "launch_failed", err.Error())
		return
	}
	if created {
		r.start(run, spec, compiled, input)
	}
	writeJSON(w, http.StatusOK, run)
}

func (r *workflowRunner) serveRetry(w http.ResponseWriter, req *http.Request) {
	if !method(w, req, http.MethodPost) {
		return
	}
	var input workflowRetryRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, req.Body, MaxBodyBytes))
	if err := decoder.Decode(&input); err != nil || input.RequestID == "" || input.PriorRunID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "request_id and prior_run_id are required")
		return
	}
	ctx := req.Context()
	if existing, err := r.state.WorkflowRunByRequest(ctx, input.RequestID); err == nil {
		writeJSON(w, http.StatusOK, existing)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "lookup_failed", err.Error())
		return
	}

	prior, err := r.state.LoadWorkflowRun(ctx, input.PriorRunID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "workflow_run_not_found", "prior workflow run was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "lookup_failed", err.Error())
		return
	}

	var missing []string
	if len(prior.Snapshot) == 0 {
		missing = append(missing, "pinned launch snapshot")
	} else if actual := fmt.Sprintf("%x", sha256.Sum256(prior.Snapshot)); !strings.EqualFold(actual, prior.SnapshotDigest) {
		missing = append(missing, "pinned launch snapshot digest mismatch")
	}

	var snapshot workflow.LaunchSnapshot
	if len(missing) == 0 {
		if err := json.Unmarshal(prior.Snapshot, &snapshot); err != nil || snapshot.Compiled == nil || snapshot.Compiled.Definition == nil || snapshot.Compiled.Definition.ID == "" {
			missing = append(missing, "pinned launch snapshot payload")
		}
	}
	if len(missing) == 0 {
		missing = append(missing, r.verifyPinnedSnapshotArtifacts(&snapshot, prior.WorkDir)...)
	}

	var rawInputs map[string]any
	if len(missing) == 0 {
		if err := json.Unmarshal(prior.Inputs, &rawInputs); err != nil {
			missing = append(missing, "prior workflow inputs")
		} else if _, err := workflow.ResolveInputs(snapshot.Compiled.Definition, rawInputs); err != nil {
			missing = append(missing, "prior workflow inputs: "+err.Error())
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		missing = slices.Compact(missing)
		writeJSON(w, http.StatusConflict, map[string]any{
			"code":                       "pinned_artifacts_unavailable",
			"message":                    fmt.Sprintf("Cannot retry pinned workflow %s because required artifacts are unavailable (%s). Select another workflow version to launch a new run.", prior.WorkflowID, strings.Join(missing, ", ")),
			"workflow_id":                prior.WorkflowID,
			"missing":                    missing,
			"requires_version_selection": true,
		})
		return
	}

	parentNodeID := prior.ParentNodeID
	if parentNodeID != "" {
		if parent, err := r.state.Node(ctx, parentNodeID); err != nil || parent.Kind != "session" {
			parentNodeID = ""
		}
	}

	spec := store.NewWorkflowRun{
		RequestID:      input.RequestID,
		WorkflowID:     prior.WorkflowID,
		Digest:         prior.Digest,
		SnapshotDigest: prior.SnapshotDigest,
		PackageDir:     prior.PackageDir,
		WorkDir:        prior.WorkDir,
		ParentNodeID:   parentNodeID,
		Inputs:         prior.Inputs,
		Snapshot:       prior.Snapshot,
		Steps:          graphSteps(&snapshot, ""),
		Edges:          graphEdges(&snapshot),
	}
	run, created, err := r.state.CreateWorkflowRun(ctx, spec)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "launch_failed", err.Error())
		return
	}
	if created {
		launchReq := workflowLaunchRequest{
			RequestID:      input.RequestID,
			WorkflowID:     prior.WorkflowID,
			ExpectedDigest: prior.Digest,
			WorkDir:        prior.WorkDir,
			ParentNodeID:   parentNodeID,
			Inputs:         rawInputs,
		}
		r.start(run, spec, &snapshot, launchReq)
	}
	writeJSON(w, http.StatusOK, run)
}

func (r *workflowRunner) verifyPinnedSnapshotArtifacts(snapshot *workflow.LaunchSnapshot, workDir string) []string {
	var missing []string
	if workDir != "" {
		if info, err := os.Stat(workDir); err != nil || !info.IsDir() || !filepath.IsAbs(workDir) {
			missing = append(missing, "working directory "+workDir)
		}
	}
	var walk func(*workflow.LaunchSnapshot)
	walk = func(snap *workflow.LaunchSnapshot) {
		if snap == nil {
			return
		}
		if snap.Compiled == nil || snap.Compiled.Definition == nil {
			missing = append(missing, "pinned workflow definition")
			return
		}
		for _, op := range sortedKeys(snap.ToolBuilds) {
			pin := snap.ToolBuilds[op]
			if pin.ToolID == "" || pin.CacheKey == "" || pin.BinaryDigest == "" {
				missing = append(missing, fmt.Sprintf("pinned tool build for %s", op))
				continue
			}
			binaryPath := filepath.Join(r.library.home.State, "builds", pin.ToolID, pin.CacheKey, "plugin")
			data, err := os.ReadFile(binaryPath)
			if err != nil {
				missing = append(missing, fmt.Sprintf("pinned tool build %s (%s)", pin.ToolID, pin.CacheKey))
				continue
			}
			if !strings.EqualFold(fmt.Sprintf("%x", sha256.Sum256(data)), pin.BinaryDigest) {
				missing = append(missing, fmt.Sprintf("pinned tool digest mismatch for %s (%s)", pin.ToolID, pin.CacheKey))
			}
		}
		for _, id := range snap.Compiled.Definition.NodeOrder {
			node := snap.Compiled.Definition.Nodes[id]
			if node.Uses == "core.harness" {
				if name, _ := node.With["prompt_template"].(string); name != "" {
					if _, ok := snap.Templates[filepath.Clean(name)]; !ok {
						missing = append(missing, fmt.Sprintf("pinned prompt template %s", name))
					}
				}
			}
			if node.Workflow != "" {
				child := snap.ChildSnapshots[node.Workflow]
				if child == nil {
					missing = append(missing, fmt.Sprintf("pinned nested workflow %s", node.Workflow))
					continue
				}
				walk(child)
			}
		}
	}
	walk(snapshot)
	return missing
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
