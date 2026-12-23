package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const workflowUnknownOutcome = "The daemon stopped while this operation was running. Its outcome is unknown."

var ErrAttemptMismatch = errors.New("active attempt mismatch")

type WorkflowRun struct {
	RequestID string          `json:"request_id"`
	RunID     string          `json:"run_id"`
	NodeID    string          `json:"node_id"`
	Status    Status          `json:"status"`
	Outputs   json.RawMessage `json:"outputs,omitempty"`
}

// StoredWorkflowRun holds the persisted launch snapshot, inputs, and original
// working directory needed for pinned whole-run retry after interruption.
type StoredWorkflowRun struct {
	RunID          string          `json:"run_id"`
	RootNodeID     string          `json:"root_node_id"`
	WorkflowID     string          `json:"workflow_id"`
	Digest         string          `json:"workflow_digest"`
	SnapshotDigest string          `json:"snapshot_digest"`
	PackageDir     string          `json:"package_dir"`
	WorkDir        string          `json:"work_dir"`
	ParentNodeID   string          `json:"parent_node_id,omitempty"`
	Inputs         json.RawMessage `json:"inputs"`
	Snapshot       json.RawMessage `json:"snapshot"`
	Status         Status          `json:"status"`
	Error          string          `json:"error,omitempty"`
}

// WorkflowStepRecord links an attempt ID to its workflow step metadata and
// pinned workflow launch snapshot.
type WorkflowStepRecord struct {
	RunID        string
	NodeID       string
	AttemptID    string
	StepKey      string
	StepID       string
	NodeType     string
	SnapshotJSON json.RawMessage
}

type WorkflowStep struct {
	Key                                          string
	Label                                        string
	Item                                         json.RawMessage
	Iteration                                    int
	NodeID, StepID, Kind                         string
	ToolID, CacheKey, BinaryDigest, InvocationID string
}

type WorkflowEdge struct {
	From, To, Milestone string
}

type NewWorkflowRun struct {
	RequestID, WorkflowID, Digest, SnapshotDigest, PackageDir, WorkDir string
	ParentNodeID                                                       string
	Inputs, Snapshot                                                   json.RawMessage
	Steps                                                              []WorkflowStep
	Edges                                                              []WorkflowEdge
}

func (s *Store) WorkflowRunByRequest(ctx context.Context, requestID string) (WorkflowRun, error) {
	return workflowRunByRequest(ctx, s.db, requestID)
}

func (s *Store) LoadWorkflowRun(ctx context.Context, runID string) (StoredWorkflowRun, error) {
	var run StoredWorkflowRun
	var inputs, snapshot string
	err := s.db.QueryRowContext(ctx, `
		SELECT w.run_id, w.root_node_id, w.workflow_id, w.workflow_digest, d.digest,
		       w.package_dir, w.work_dir, COALESCE(w.parent_node_id, ''),
		       w.inputs_json, w.snapshot_json, n.status, w.error
		FROM workflow_runs w
		JOIN definition_revisions d ON d.id = w.definition_revision_id
		JOIN nodes n ON n.id = w.root_node_id
		WHERE w.run_id = ?
	`, runID).Scan(
		&run.RunID, &run.RootNodeID, &run.WorkflowID, &run.Digest, &run.SnapshotDigest,
		&run.PackageDir, &run.WorkDir, &run.ParentNodeID,
		&inputs, &snapshot, &run.Status, &run.Error,
	)
	run.Inputs = json.RawMessage(inputs)
	run.Snapshot = json.RawMessage(snapshot)
	return run, err
}

func (s *Store) WorkflowStepForAttempt(ctx context.Context, attemptID string) (WorkflowStepRecord, error) {
	var rec WorkflowStepRecord
	var snapshot string
	err := s.db.QueryRowContext(ctx, `
		SELECT ws.run_id, ws.node_id, a.id, ws.step_key, ws.step_id, ws.node_type, wr.snapshot_json
		FROM node_attempts a
		JOIN workflow_steps ws ON ws.node_id = a.node_id
		JOIN workflow_runs wr ON wr.run_id = ws.run_id
		WHERE a.id = ?
	`, attemptID).Scan(&rec.RunID, &rec.NodeID, &rec.AttemptID, &rec.StepKey, &rec.StepID, &rec.NodeType, &snapshot)
	rec.SnapshotJSON = json.RawMessage(snapshot)
	return rec, err
}

func (s *Store) SetWorkflowStepDetail(ctx context.Context, nodeID, detail string) error {
	return s.write(ctx, func(tx *writeTx) error {
		node, err := readNode(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_steps SET error=?, updated_at=? WHERE node_id=?", detail, tx.now, nodeID); err != nil {
			return err
		}
		node.Detail = detail
		return tx.event(ctx, node.RunID, &node.ID, node.AttemptID, "node_status_changed", node)
	})
}

func workflowRunByRequest(ctx context.Context, db queryer, requestID string) (WorkflowRun, error) {
	var run WorkflowRun
	var outputs sql.NullString
	err := db.QueryRowContext(ctx, `SELECT r.request_id,w.run_id,w.root_node_id,n.status,w.outputs_json
		FROM workflow_runs w JOIN run_roots r ON w.run_id=r.id JOIN nodes n ON n.id=w.root_node_id WHERE r.request_id=?`, requestID).
		Scan(&run.RequestID, &run.RunID, &run.NodeID, &run.Status, &outputs)
	run.Outputs = json.RawMessage(outputs.String)
	return run, err
}

func (s *Store) CreateWorkflowRun(ctx context.Context, spec NewWorkflowRun) (WorkflowRun, bool, error) {
	var run WorkflowRun
	created := false
	err := s.write(ctx, func(tx *writeTx) error {
		var err error
		run, err = workflowRunByRequest(ctx, tx, spec.RequestID)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO definition_revisions(id,definition_id,digest,compiled_json,created_at)
			VALUES(?,?,?,?,?) ON CONFLICT(definition_id,digest) DO NOTHING`, rand.Text(), spec.WorkflowID,
			spec.SnapshotDigest, string(spec.Snapshot), tx.now); err != nil {
			return err
		}
		var revision string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM definition_revisions WHERE definition_id=? AND digest=?", spec.WorkflowID, spec.SnapshotDigest).Scan(&revision); err != nil {
			return err
		}
		if spec.ParentNodeID != "" {
			var kind string
			if err := tx.QueryRowContext(ctx, "SELECT kind FROM nodes WHERE id=?", spec.ParentNodeID).Scan(&kind); err != nil {
				return fmt.Errorf("workflow parent node %q: %w", spec.ParentNodeID, err)
			}
			if kind != "session" {
				return fmt.Errorf("workflow parent node %q is not a harness session", spec.ParentNodeID)
			}
		}
		run = WorkflowRun{RequestID: spec.RequestID, RunID: rand.Text(), NodeID: rand.Text(), Status: Ready}
		if _, err := tx.ExecContext(ctx, "INSERT INTO run_roots(id,definition_revision_id,request_id,created_at) VALUES(?,?,?,?)", run.RunID, revision, spec.RequestID, tx.now); err != nil {
			return err
		}
		if err := tx.event(ctx, run.RunID, nil, nil, "run_created", struct{}{}); err != nil {
			return err
		}
		root := Node{ID: run.NodeID, RunID: run.RunID, Kind: "group", Name: spec.WorkflowID, Status: Ready}
		root.CreatedAt, root.UpdatedAt = tx.now, tx.now
		if _, err := tx.ExecContext(ctx, `INSERT INTO nodes(id,run_id,kind,name,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`,
			root.ID, root.RunID, root.Kind, root.Name, root.Status, tx.now, tx.now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_runs(run_id,root_node_id,definition_revision_id,workflow_id,workflow_digest,package_dir,work_dir,inputs_json,snapshot_json,status,created_at,updated_at,parent_node_id)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, run.RunID, run.NodeID, revision, spec.WorkflowID, spec.Digest, spec.PackageDir, spec.WorkDir,
			string(spec.Inputs), string(spec.Snapshot), run.Status, tx.now, tx.now, nullableString(spec.ParentNodeID)); err != nil {
			return err
		}
		if spec.ParentNodeID != "" {
			root.ParentID = &spec.ParentNodeID
		}
		if err := tx.event(ctx, run.RunID, &root.ID, nil, "node_added", root); err != nil {
			return err
		}
		if err := tx.addWorkflowSteps(ctx, run.RunID, run.NodeID, spec.Steps, spec.Edges); err != nil {
			return err
		}
		created = true
		return tx.advanceGraph(ctx, run.RunID)
	})
	return run, created && err == nil, err
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *Store) AddWorkflowSteps(ctx context.Context, runID, parent string, steps []WorkflowStep, edges []WorkflowEdge) error {
	return s.write(ctx, func(tx *writeTx) error {
		if err := tx.addWorkflowSteps(ctx, runID, parent, steps, edges); err != nil {
			return err
		}
		return tx.advanceGraph(ctx, runID)
	})
}

func nullableJSON(data json.RawMessage) any {
	if len(data) == 0 {
		return nil
	}
	return string(data)
}

func (tx *writeTx) addWorkflowSteps(ctx context.Context, runID, parent string, steps []WorkflowStep, edges []WorkflowEdge) error {
	waiting := make(map[string]string)
	for _, edge := range edges {
		waiting[edge.To] = edge.From
	}
	for _, step := range steps {
		if step.Key == "" {
			step.Key = step.StepID
		}
		if step.Label == "" {
			step.Label = step.StepID
		}
		node := Node{ID: step.NodeID, RunID: runID, ParentID: &parent, Kind: step.Kind, Name: step.Label, Status: Ready}
		if dep := waiting[step.StepID]; dep != "" {
			node.Status, node.Wait = WaitingForDependencies, &WaitReason{Kind: "edge", Ref: dep}
		}
		if err := tx.insertWorkflowNode(ctx, node); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_steps(node_id,run_id,parent_node_id,step_key,step_id,node_type,pinned_tool_id,pinned_cache_key,pinned_binary_digest,invocation_id,item_json,iteration,created_at,updated_at)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, node.ID, runID, parent, step.Key, step.StepID, step.Kind, step.ToolID,
			step.CacheKey, step.BinaryDigest, step.InvocationID, nullableJSON(step.Item), step.Iteration, tx.now, tx.now); err != nil {
			return err
		}
	}
	ids := make(map[string]string, len(steps))
	for _, step := range steps {
		ids[step.StepID] = step.NodeID
	}
	for _, dependency := range edges {
		edge := Edge{ID: rand.Text(), RunID: runID, FromID: ids[dependency.From], ToID: ids[dependency.To], Milestone: dependency.Milestone}
		if _, err := tx.ExecContext(ctx, "INSERT INTO edges(id,run_id,from_id,to_id,milestone) VALUES(?,?,?,?,?)", edge.ID, runID, edge.FromID, edge.ToID, edge.Milestone); err != nil {
			return err
		}
		if err := tx.event(ctx, runID, &edge.ToID, nil, "edge_added", edge); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) RecordWorkflowMilestone(ctx context.Context, nodeID, attemptID, name string) error {
	return s.write(ctx, func(tx *writeTx) error {
		node, err := readNode(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if node.Status != Running || node.AttemptID == nil || *node.AttemptID != attemptID {
			return ErrTransition
		}
		result, err := tx.ExecContext(ctx, "INSERT INTO milestones(attempt_id,name,reached_at) VALUES(?,?,?) ON CONFLICT DO NOTHING", attemptID, name, tx.now)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err == nil && count == 0 {
			return nil
		}
		return tx.event(ctx, node.RunID, &nodeID, &attemptID, "milestone_reached", map[string]string{"name": name})
	})
}

func (s *Store) WorkflowMilestoneReached(ctx context.Context, nodeID, name string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM milestones m JOIN nodes n ON n.active_attempt_id=m.attempt_id
		WHERE n.id=? AND m.name=?)`, nodeID, name).Scan(&exists)
	return exists, err
}

func (tx *writeTx) insertWorkflowNode(ctx context.Context, node Node) error {
	node.CreatedAt, node.UpdatedAt = tx.now, tx.now
	var kind, ref *string
	if node.Wait != nil {
		kind, ref = &node.Wait.Kind, &node.Wait.Ref
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO nodes(id,run_id,parent_id,kind,name,status,wait_kind,wait_ref,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, node.ID, node.RunID, node.ParentID, node.Kind, node.Name, node.Status, kind, ref, tx.now, tx.now); err != nil {
		return err
	}
	return tx.event(ctx, node.RunID, &node.ID, nil, "node_added", node)
}

func (s *Store) MarkWorkflowStepInFlight(ctx context.Context, id string) error {
	return s.write(ctx, func(tx *writeTx) error {
		_, err := tx.ExecContext(ctx, "UPDATE workflow_steps SET in_flight_unknown=1,updated_at=? WHERE node_id=?", tx.now, id)
		return err
	})
}

func (s *Store) FinishWorkflowNode(ctx context.Context, nodeID string, status Status, outputs map[string]any, message string) error {
	var data json.RawMessage
	if outputs != nil {
		var err error
		data, err = json.Marshal(outputs)
		if err != nil {
			return err
		}
	}
	return s.write(ctx, func(tx *writeTx) error {
		node, err := readNode(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if node.Status != Running && node.Status != Stopping && node.Status != WaitingForInput && !(status == Cancelled || status == Skipped) {
			return fmt.Errorf("%w: workflow node %s from %s", ErrTransition, nodeID, node.Status)
		}
		if err := tx.updateNode(ctx, &node, status, nil); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_steps SET outputs_json=?,error=?,in_flight_unknown=0,updated_at=? WHERE node_id=?", nullableJSON(data), message, tx.now, nodeID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_runs SET outputs_json=?,status=?,error=?,updated_at=? WHERE root_node_id=?", nullableJSON(data), status, message, tx.now, nodeID); err != nil {
			return err
		}
		node.Detail = message
		node.Outputs = data
		return tx.event(ctx, node.RunID, &node.ID, node.AttemptID, "node_status_changed", node)
	})
}

// FinishWorkflowAttempt commits status and outputs for an attempt-owned workflow
// step only when expectedAttemptID matches the node's current active attempt.
func (s *Store) FinishWorkflowAttempt(ctx context.Context, nodeID, expectedAttemptID string, status Status, outputs map[string]any, message string) error {
	if expectedAttemptID == "" {
		return fmt.Errorf("%w: expected attempt ID is required", ErrAttemptMismatch)
	}
	var data json.RawMessage
	if status == Succeeded && outputs != nil {
		var err error
		data, err = json.Marshal(outputs)
		if err != nil {
			return err
		}
	}
	return s.write(ctx, func(tx *writeTx) error {
		node, err := readNode(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		return tx.finishWorkflowAttempt(ctx, &node, expectedAttemptID, status, data, message)
	})
}

// CompleteWorkflowAttempt atomically records a completion disposition and, when
// the attempt is still active, commits node status, attempt status, and step
// outputs together in a single SQLite transaction.
func (s *Store) CompleteWorkflowAttempt(ctx context.Context, attemptID, eventID string, status Status, payload []byte, message string) (Disposition, error) {
	if attemptID == "" || eventID == "" || (status != Succeeded && status != Failed && status != Interrupted && status != Cancelled) {
		return Disposition{}, fmt.Errorf("invalid workflow completion event")
	}
	hasher := sha256.New()
	hasher.Write([]byte(string(status) + "\x00"))
	hasher.Write(payload)
	digest := hex.EncodeToString(hasher.Sum(nil))
	outcome := Disposition{AttemptID: attemptID, EventID: eventID}

	err := s.write(ctx, func(tx *writeTx) error {
		var previousDigest string
		err := tx.QueryRowContext(ctx, `
			SELECT payload_digest, disposition, COALESCE(reason, ''), created_at
			FROM completion_dispositions WHERE attempt_id=? AND event_id=?
		`, attemptID, eventID).Scan(&previousDigest, &outcome.Outcome, &outcome.Reason, &outcome.CreatedAt)
		if err == nil {
			if previousDigest != digest {
				return ErrCompletionConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		var nodeID string
		if err := tx.QueryRowContext(ctx, "SELECT node_id FROM node_attempts WHERE id=?", attemptID).Scan(&nodeID); err != nil {
			return err
		}
		node, err := readNode(ctx, tx, nodeID)
		if err != nil {
			return err
		}

		outcome.CreatedAt = tx.now
		outcome.Outcome = "rejected"
		outcome.Reason = "attempt_no_longer_active"
		if node.AttemptID != nil && *node.AttemptID == attemptID &&
			(node.Status == Running || node.Status == WaitingForInput || node.Status == Stopping) {
			var outputsJSON json.RawMessage
			if status == Succeeded && len(payload) > 0 {
				outputsJSON = append(json.RawMessage(nil), payload...)
			}
			if err := tx.finishWorkflowAttempt(ctx, &node, attemptID, status, outputsJSON, message); err != nil {
				return err
			}
			outcome.Outcome, outcome.Reason = "accepted", ""
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO completion_dispositions(attempt_id, event_id, payload_digest, disposition, reason, created_at)
			VALUES (?, ?, ?, ?, NULLIF(?, ''), ?)
		`, attemptID, eventID, digest, outcome.Outcome, outcome.Reason, tx.now); err != nil {
			return err
		}
		data := struct {
			Disposition Disposition `json:"disposition"`
			Node        Node        `json:"node"`
		}{outcome, node}
		return tx.event(ctx, node.RunID, &nodeID, &attemptID, "completion_recorded", data)
	})
	if err != nil {
		return Disposition{}, err
	}
	return outcome, nil
}

func (tx *writeTx) finishWorkflowAttempt(ctx context.Context, node *Node, expectedAttemptID string, status Status, outputsJSON json.RawMessage, message string) error {
	if node.AttemptID == nil || *node.AttemptID != expectedAttemptID {
		return fmt.Errorf("%w: node %s expected attempt %s", ErrAttemptMismatch, node.ID, expectedAttemptID)
	}
	if node.Status != Running && node.Status != Stopping && node.Status != WaitingForInput {
		return fmt.Errorf("%w: workflow node %s from %s", ErrTransition, node.ID, node.Status)
	}
	if err := tx.updateNode(ctx, node, status, nil); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workflow_steps SET outputs_json=?,error=?,in_flight_unknown=0,updated_at=? WHERE node_id=?", nullableJSON(outputsJSON), message, tx.now, node.ID); err != nil {
		return err
	}
	node.Detail = message
	node.Outputs = outputsJSON
	return tx.event(ctx, node.RunID, &node.ID, node.AttemptID, "node_status_changed", *node)
}

// RejectWorkflowAttemptCompletion records a durable rejected disposition for a
// receipt that failed verification without modifying node status or outputs.
func (s *Store) RejectWorkflowAttemptCompletion(ctx context.Context, attemptID, eventID string, status Status, payload []byte, reason string) (Disposition, error) {
	if attemptID == "" || eventID == "" {
		return Disposition{}, fmt.Errorf("invalid workflow completion rejection")
	}
	if reason == "" {
		reason = "invalid_payload"
	}
	hasher := sha256.New()
	hasher.Write([]byte(string(status) + "\x00"))
	hasher.Write(payload)
	digest := hex.EncodeToString(hasher.Sum(nil))
	outcome := Disposition{AttemptID: attemptID, EventID: eventID}

	err := s.write(ctx, func(tx *writeTx) error {
		var previousDigest string
		err := tx.QueryRowContext(ctx, `
			SELECT payload_digest, disposition, COALESCE(reason, ''), created_at
			FROM completion_dispositions WHERE attempt_id=? AND event_id=?
		`, attemptID, eventID).Scan(&previousDigest, &outcome.Outcome, &outcome.Reason, &outcome.CreatedAt)
		if err == nil {
			if previousDigest != digest {
				return ErrCompletionConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var nodeID string
		if err := tx.QueryRowContext(ctx, "SELECT node_id FROM node_attempts WHERE id=?", attemptID).Scan(&nodeID); err != nil {
			return err
		}
		node, err := readNode(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		outcome.Outcome = "rejected"
		outcome.Reason = reason
		outcome.CreatedAt = tx.now
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO completion_dispositions(attempt_id, event_id, payload_digest, disposition, reason, created_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, attemptID, eventID, digest, outcome.Outcome, outcome.Reason, tx.now); err != nil {
			return err
		}
		data := struct {
			Disposition Disposition `json:"disposition"`
			Node        Node        `json:"node"`
		}{outcome, node}
		return tx.event(ctx, node.RunID, &nodeID, &attemptID, "completion_recorded", data)
	})
	if err != nil {
		return Disposition{}, err
	}
	return outcome, nil
}

// StoredWorkflowStep holds a persisted workflow step's static metadata alongside
// its current node status, active attempt ID, and saved outputs for checkpoint resume.
type StoredWorkflowStep struct {
	WorkflowStep
	ParentNodeID string
	Status       Status
	AttemptID    string
	Outputs      json.RawMessage
}

func (s *Store) LoadWorkflowSteps(ctx context.Context, runID string) ([]StoredWorkflowStep, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ws.node_id, COALESCE(ws.parent_node_id, ''), ws.step_key, ws.step_id, ws.node_type,
		       COALESCE(ws.item_json, ''), ws.iteration,
		       ws.pinned_tool_id, ws.pinned_cache_key, ws.pinned_binary_digest, ws.invocation_id,
		       COALESCE(ws.outputs_json, ''), n.status, COALESCE(n.active_attempt_id, ''), n.name
		FROM workflow_steps ws
		JOIN nodes n ON n.id = ws.node_id
		WHERE ws.run_id = ?
		ORDER BY ws.created_at ASC, ws.rowid ASC
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredWorkflowStep
	for rows.Next() {
		var st StoredWorkflowStep
		var item, outputs, status string
		if err := rows.Scan(
			&st.NodeID, &st.ParentNodeID, &st.Key, &st.StepID, &st.Kind,
			&item, &st.Iteration,
			&st.ToolID, &st.CacheKey, &st.BinaryDigest, &st.InvocationID,
			&outputs, &status, &st.AttemptID, &st.Label,
		); err != nil {
			return nil, err
		}
		st.Status = Status(status)
		if item != "" {
			st.Item = json.RawMessage(item)
		}
		if outputs != "" {
			st.Outputs = json.RawMessage(outputs)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ReopenInterruptedWorkflowRun transitions an interrupted workflow run back to
// running in place while preserving completed steps and prior attempt IDs.
func (s *Store) ReopenInterruptedWorkflowRun(ctx context.Context, runID string) (WorkflowRun, error) {
	var run WorkflowRun
	err := s.write(ctx, func(tx *writeTx) error {
		var rootID, status string
		if err := tx.QueryRowContext(ctx, "SELECT root_node_id, status FROM workflow_runs WHERE run_id=?", runID).Scan(&rootID, &status); err != nil {
			return err
		}
		if Status(status) != Interrupted {
			return fmt.Errorf("%w: reopen workflow run from %s", ErrTransition, status)
		}
		root, err := readNode(ctx, tx, rootID)
		if err != nil {
			return err
		}
		attempt := Attempt{ID: rand.Text(), NodeID: rootID, Status: Running, StartedAt: tx.now}
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO node_attempts(id, node_id, number, status, started_at)
			VALUES (?, ?, (SELECT COALESCE(MAX(number), 0)+1 FROM node_attempts WHERE node_id=?), ?, ?)
			RETURNING number
		`, attempt.ID, rootID, rootID, attempt.Status, attempt.StartedAt).Scan(&attempt.Number); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE nodes SET status=?, active_attempt_id=?, wait_kind=NULL, wait_ref=NULL, wait_until=NULL, updated_at=? WHERE id=?
		`, Running, attempt.ID, tx.now, rootID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE workflow_runs SET status='running', error='', updated_at=? WHERE run_id=?
		`, tx.now, runID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE workflow_steps SET error='', in_flight_unknown=0, updated_at=?
			WHERE run_id=? AND node_id IN (SELECT id FROM nodes WHERE run_id=? AND status='interrupted')
		`, tx.now, runID, runID); err != nil {
			return err
		}
		root.Status = Running
		root.AttemptID = &attempt.ID
		root.Detail = ""
		root.UpdatedAt = tx.now
		if err := tx.event(ctx, runID, &root.ID, &attempt.ID, "attempt_resumed", attempt); err != nil {
			return err
		}
		if err := tx.event(ctx, runID, &root.ID, &attempt.ID, "node_status_changed", root); err != nil {
			return err
		}
		run = WorkflowRun{RunID: runID, NodeID: rootID, Status: Running}
		return nil
	})
	if err != nil {
		return WorkflowRun{}, err
	}
	return run, nil
}

func (s *Store) MarkUnfinishedRunsInterrupted(ctx context.Context, liveAttempts ...string) error {
	_, err := s.MarkUnfinishedRunsInterruptedReporting(ctx, liveAttempts...)
	return err
}

func (s *Store) MarkUnfinishedRunsInterruptedReporting(ctx context.Context, liveAttempts ...string) ([]string, error) {
	live := make(map[string]struct{}, len(liveAttempts))
	for _, attemptID := range liveAttempts {
		if attemptID != "" {
			live[attemptID] = struct{}{}
		}
	}
	var interruptedRunIDs []string
	err := s.write(ctx, func(tx *writeTx) error {
		unfinishedRuns, err := collect(ctx, tx.Tx, "SELECT run_id, root_node_id FROM workflow_runs WHERE status IN ('ready','running')", func(row scanner) (struct{ runID, rootID string }, error) {
			var r struct{ runID, rootID string }
			err := row.Scan(&r.runID, &r.rootID)
			return r, err
		})
		if err != nil {
			return err
		}
		nodes, err := collect(ctx, tx.Tx, "SELECT "+nodeColumns+" FROM nodes WHERE run_id IN (SELECT run_id FROM workflow_runs WHERE status IN ('ready','running')) AND status IN ('ready','running','waiting_for_dependencies','stopping','waiting_for_input')", scanNode)
		if err != nil {
			return err
		}
		affectedByRun := make(map[string][]string)
		rootByRun := make(map[string]string, len(unfinishedRuns))
		for _, r := range unfinishedRuns {
			rootByRun[r.runID] = r.rootID
			interruptedRunIDs = append(interruptedRunIDs, r.runID)
		}
		for _, node := range nodes {
			if node.AttemptID != nil {
				if _, ok := live[*node.AttemptID]; ok {
					continue
				}
			}
			var stepKey, stepErr string
			var unknown bool
			err := tx.QueryRowContext(ctx, "SELECT step_key, error, in_flight_unknown FROM workflow_steps WHERE node_id=?", node.ID).Scan(&stepKey, &stepErr, &unknown)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			isStep := err == nil
			if isStep && (node.Status == Running || node.Status == WaitingForInput || node.Status == Stopping || node.Status == Ready) {
				label := stepKey
				if label == "" {
					label = node.Name
				}
				affectedByRun[node.RunID] = append(affectedByRun[node.RunID], label)
			}
			if isStep {
				if unknown && stepErr == "" {
					node.Detail = workflowUnknownOutcome
				} else if stepErr != "" {
					node.Detail = stepErr
				} else if node.Status == Running || node.Status == WaitingForInput || node.Status == Stopping {
					node.Detail = workflowUnknownOutcome
				}
				if node.Detail != stepErr {
					if _, err := tx.ExecContext(ctx, "UPDATE workflow_steps SET error=?, updated_at=? WHERE node_id=?", node.Detail, tx.now, node.ID); err != nil {
						return err
					}
				}
			}
			if err := tx.updateNode(ctx, &node, Interrupted, nil); err != nil {
				return err
			}
			if node.ID == rootByRun[node.RunID] {
				continue // emit root event after computing affected steps message below
			}
			if err := tx.event(ctx, node.RunID, &node.ID, node.AttemptID, "node_status_changed", node); err != nil {
				return err
			}
		}
		for _, r := range unfinishedRuns {
			steps := affectedByRun[r.runID]
			slices.Sort(steps)
			steps = slices.Compact(steps)
			msg := "daemon restarted before the workflow finished"
			if len(steps) == 1 {
				msg = fmt.Sprintf("daemon restarted before the workflow finished (affected step: %s)", steps[0])
			} else if len(steps) > 1 {
				msg = fmt.Sprintf("daemon restarted before the workflow finished (affected steps: %s)", strings.Join(steps, ", "))
			}
			if _, err := tx.ExecContext(ctx, "UPDATE workflow_runs SET status='interrupted',error=?,updated_at=? WHERE run_id=?", msg, tx.now, r.runID); err != nil {
				return err
			}
			if root, err := readNode(ctx, tx, r.rootID); err == nil {
				root.Detail = msg
				if err := tx.event(ctx, root.RunID, &root.ID, root.AttemptID, "node_status_changed", root); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return interruptedRunIDs, err
}
