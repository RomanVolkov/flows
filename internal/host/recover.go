package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/romanvolkov/flows/internal/store"
	"github.com/romanvolkov/flows/internal/workflow"
)

const WorkflowResultEventID = "workflow-result"

// LeaseStatus describes whether a checkout workspace is safe to reuse.
type LeaseStatus string

const (
	LeaseHeld       LeaseStatus = "held"
	LeaseReleased   LeaseStatus = "released"
	LeaseUnresolved LeaseStatus = "unresolved"
)

// HostHealth classifies the state of a persisted host on daemon restart.
type HostHealth string

const (
	HealthMissing HostHealth = "missing"
	HealthLive    HostHealth = "live"
	HealthExited  HostHealth = "exited"
	HealthLost    HostHealth = "lost"
)

// Inspection summarizes the verified state of a persisted host directory.
type Inspection struct {
	StateDir    string
	Record      Record
	Health      HostHealth
	Lease       LeaseStatus
	LeaseReason string
	Pending     []OutboxRecord
	ExitReceipt *ExitReceipt
}

// ReconcileReport summarizes daemon startup recovery across all persisted hosts.
type ReconcileReport struct {
	Adopted     []Record
	Lost        []Record
	Completed   []string
	Interrupted []string
	Unresolved  []string
}

// InspectHost reads persisted host state, verifies host and child birth identities,
// checks for pending outbox completions, and determines checkout lease safety.
func InspectHost(stateDir, outboxRoot string) (Inspection, error) {
	rec, err := LoadRecord(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Inspection{StateDir: stateDir, Health: HealthMissing, Lease: LeaseReleased}, nil
		}
		return Inspection{StateDir: stateDir, Health: HealthLost, Lease: LeaseUnresolved, LeaseReason: err.Error()}, err
	}

	insp := Inspection{
		StateDir: stateDir,
		Record:   rec,
		Lease:    LeaseHeld,
	}

	if outboxRoot != "" && rec.AttemptID != "" {
		if ob, err := NewOutbox(outboxRoot, rec.AttemptID); err == nil {
			if pending, err := ob.Pending(); err == nil {
				insp.Pending = pending
			}
		}
	}

	if rec.Status == "exited" || rec.ExitCode != nil {
		insp.Health = HealthExited
		insp.Lease = confirmStoppedLease(rec.Child)
		return insp, nil
	}

	hostErr := VerifyProcess(rec.Host)
	childErr := VerifyProcess(rec.Child)
	socketAlive := probeProcessAPI(rec)

	if hostErr == nil && childErr == nil && socketAlive {
		insp.Health = HealthLive
		insp.Lease = LeaseHeld
		return insp, nil
	}

	// Host or child is no longer verifiable as the original live process.
	insp.Health = HealthLost
	insp.Lease, insp.LeaseReason = evaluateLostLease(rec, hostErr, childErr)
	return insp, nil
}

func probeProcessAPI(rec Record) bool {
	if rec.SocketPath == "" || rec.SessionID == "" || rec.StartNonce == "" {
		return false
	}
	client := NewProcessAPIClient(rec.SocketPath, rec.SessionID, rec.StartNonce)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	status, err := client.State(ctx)
	if err != nil || status.Protocol != ProcessProtocolVersion {
		return false
	}
	return status.Record.SessionID == rec.SessionID &&
		status.Record.Host.PID == rec.Host.PID &&
		status.Record.Host.BirthNano == rec.Host.BirthNano &&
		status.Record.Child.PID == rec.Child.PID &&
		status.Record.Child.BirthNano == rec.Child.BirthNano
}

func confirmStoppedLease(child ProcessIdentity) LeaseStatus {
	if child.PID <= 0 {
		return LeaseUnresolved
	}
	if err := VerifyProcess(child); err == nil {
		return LeaseHeld
	}
	if child.PGID > 0 {
		if err := syscall.Kill(-child.PGID, 0); err == nil || errors.Is(err, syscall.EPERM) {
			return LeaseUnresolved
		}
	}
	return LeaseReleased
}

func evaluateLostLease(rec Record, hostErr, childErr error) (LeaseStatus, string) {
	// If the original child is still alive, the lease is held/unresolved.
	if childErr == nil {
		return LeaseUnresolved, "child process still alive after host loss"
	}
	// If PID was reused (birth time changed), we cannot confirm descendants stopped.
	if hostErr != nil && isBirthMismatch(hostErr) {
		return LeaseUnresolved, "host PID reused; identity uncertain"
	}
	if isBirthMismatch(childErr) {
		return LeaseUnresolved, "child PID reused; identity uncertain"
	}
	// Check if the managed process group still has any live descendants.
	if rec.Child.PGID > 0 {
		if err := syscall.Kill(-rec.Child.PGID, 0); err == nil || errors.Is(err, syscall.EPERM) {
			return LeaseUnresolved, "managed process group still has live descendants"
		}
	}
	return LeaseReleased, ""
}

func isBirthMismatch(err error) bool {
	return err != nil && errors.Is(err, ErrProcessMismatch) &&
		(containsText(err.Error(), "birth time changed") || containsText(err.Error(), "pgid changed"))
}

func containsText(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && indexString(s, sub) >= 0
}

func indexString(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// ReconcileAll inspects all persisted host directories under hostsRoot,
// reconciles pending completion outbox records first, adopts live hosts,
// and marks lost/unresolved work as interrupted in the store before new work starts.
func ReconcileAll(ctx context.Context, st *store.Store, hostsRoot, outboxRoot string) (ReconcileReport, error) {
	var report ReconcileReport

	// 1. Reconcile any pending completion outbox records first (even if host dir is gone).
	if outboxRoot != "" {
		attemptsDir := filepath.Join(outboxRoot, "attempts")
		if entries, err := os.ReadDir(attemptsDir); err == nil {
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				attemptID := entry.Name()
				ob, err := NewOutbox(outboxRoot, attemptID)
				if err != nil {
					continue
				}
				pending, err := ob.Pending()
				if err != nil {
					return report, err
				}
				for _, rec := range pending {
					if rec.EventID == WorkflowResultEventID {
						accepted, err := ReconcileWorkflowResultReceipt(ctx, st, ob, attemptID, rec)
						if err != nil {
							return report, fmt.Errorf("reconcile workflow result %s/%s: %w", rec.AttemptID, rec.EventID, err)
						}
						if accepted {
							report.Completed = append(report.Completed, rec.AttemptID)
						}
						continue
					}
					status := store.Status(rec.Status)
					if status != store.Succeeded && status != store.Failed {
						status = store.Failed
					}
					if _, err := st.Complete(ctx, rec.AttemptID, rec.EventID, status, rec.Payload); err != nil {
						if !errors.Is(err, store.ErrCompletionConflict) {
							return report, fmt.Errorf("reconcile completion %s/%s: %w", rec.AttemptID, rec.EventID, err)
						}
					}
					if err := ob.MarkDelivered(rec.EventID); err != nil {
						return report, err
					}
					report.Completed = append(report.Completed, rec.AttemptID)
				}
			}
		}
	}

	// 2. Inspect persisted host directories for adoption, missed exits, or host loss.
	if hostsRoot == "" {
		return report, nil
	}
	entries, err := os.ReadDir(hostsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return report, nil
		}
		return report, err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		stateDir := filepath.Join(hostsRoot, entry.Name())
		insp, err := InspectHost(stateDir, outboxRoot)
		if err != nil && insp.Health == HealthMissing {
			continue
		}

		switch insp.Health {
		case HealthLive:
			report.Adopted = append(report.Adopted, insp.Record)

		case HealthExited:
			if insp.Record.AttemptID != "" {
				completed, err := CompleteHostExit(ctx, st, outboxRoot, insp.Record)
				if err != nil {
					return report, fmt.Errorf("reconcile exited host %s: %w", insp.Record.AttemptID, err)
				}
				if completed {
					report.Completed = append(report.Completed, insp.Record.AttemptID)
				}
			}

		case HealthLost:
			if insp.Record.SessionID != "" {
				report.Lost = append(report.Lost, insp.Record)
			}
			if insp.Lease == LeaseUnresolved && insp.Record.AttemptID != "" {
				report.Unresolved = append(report.Unresolved, insp.Record.AttemptID)
			}
			if insp.Record.AttemptID != "" {
				if err := markAttemptInterrupted(ctx, st, insp.Record.AttemptID); err == nil {
					report.Interrupted = append(report.Interrupted, insp.Record.AttemptID)
				}
			}
		}
	}
	return report, nil
}

func markAttemptInterrupted(ctx context.Context, st *store.Store, attemptID string) error {
	snap, err := st.Snapshot(ctx)
	if err != nil {
		return err
	}
	for _, node := range snap.Nodes {
		if node.AttemptID != nil && *node.AttemptID == attemptID {
			if node.Status == store.Running || node.Status == store.WaitingForInput || node.Status == store.Stopping {
				return st.Transition(ctx, node.ID, store.Interrupted, nil)
			}
		}
	}
	return nil
}

func derefInt(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

func outboxRecordDigest(status string, payload []byte) string {
	hasher := sha256.New()
	hasher.Write([]byte(status + "\x00"))
	hasher.Write(payload)
	return hex.EncodeToString(hasher.Sum(nil))
}

func compactJSONPayload(payload []byte) []byte {
	if len(payload) == 0 {
		return payload
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, payload); err == nil {
		return buf.Bytes()
	}
	return payload
}

func outboxRecordDigestMatches(rec OutboxRecord) bool {
	if rec.Digest == "" {
		return true
	}
	if outboxRecordDigest(rec.Status, rec.Payload) == rec.Digest {
		return true
	}
	compact := compactJSONPayload(rec.Payload)
	return outboxRecordDigest(rec.Status, compact) == rec.Digest
}

// ReconcileWorkflowResultReceipt routes a durable workflow-result outbox receipt
// through workflow-aware verification and attempt-guarded commit before generic
// completion replay can consume it. Transient DB errors return an error without
// marking the outbox delivered so the receipt remains pending.
func ReconcileWorkflowResultReceipt(ctx context.Context, st *store.Store, ob *Outbox, expectedAttemptID string, rec OutboxRecord) (bool, error) {
	status := store.Status(rec.Status)
	if status != store.Succeeded && status != store.Failed {
		status = store.Failed
	}
	payload := compactJSONPayload(rec.Payload)
	if rec.AttemptID == "" || rec.AttemptID != expectedAttemptID {
		if expectedAttemptID != "" {
			if _, err := st.RejectWorkflowAttemptCompletion(ctx, expectedAttemptID, rec.EventID, status, payload, "receipt_identity_mismatch"); err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, store.ErrCompletionConflict) {
				return false, err
			}
		}
		if ob != nil {
			if err := ob.MarkDelivered(rec.EventID); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if !outboxRecordDigestMatches(rec) {
		if _, err := st.RejectWorkflowAttemptCompletion(ctx, rec.AttemptID, rec.EventID, status, payload, "receipt_digest_mismatch"); err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, store.ErrCompletionConflict) {
			return false, err
		}
		if ob != nil {
			if err := ob.MarkDelivered(rec.EventID); err != nil {
				return false, err
			}
		}
		return false, nil
	}

	step, err := st.WorkflowStepForAttempt(ctx, rec.AttemptID)
	if errors.Is(err, sql.ErrNoRows) {
		if _, rejErr := st.RejectWorkflowAttemptCompletion(ctx, rec.AttemptID, rec.EventID, status, payload, "unknown_workflow_attempt"); rejErr != nil && !errors.Is(rejErr, sql.ErrNoRows) && !errors.Is(rejErr, store.ErrCompletionConflict) {
			return false, rejErr
		}
		if ob != nil {
			if err := ob.MarkDelivered(rec.EventID); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}

	var snapshot workflow.LaunchSnapshot
	if err := json.Unmarshal(step.SnapshotJSON, &snapshot); err != nil {
		if _, rejErr := st.RejectWorkflowAttemptCompletion(ctx, rec.AttemptID, rec.EventID, status, payload, "invalid_pinned_snapshot"); rejErr != nil && !errors.Is(rejErr, store.ErrCompletionConflict) {
			return false, rejErr
		}
		if ob != nil {
			if err := ob.MarkDelivered(rec.EventID); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	port, found := workflow.ResolveStepPort(&snapshot, step.StepKey, step.StepID)
	if !found {
		if _, rejErr := st.RejectWorkflowAttemptCompletion(ctx, rec.AttemptID, rec.EventID, status, payload, "missing_output_contract"); rejErr != nil && !errors.Is(rejErr, store.ErrCompletionConflict) {
			return false, rejErr
		}
		if ob != nil {
			if err := ob.MarkDelivered(rec.EventID); err != nil {
				return false, err
			}
		}
		return false, nil
	}

	if status == store.Succeeded && workflow.IsShapedPort(port) {
		schema, err := workflow.PortResultSchema(port)
		if err != nil || workflow.ValidateResultPayload(schema, payload) != nil {
			if _, rejErr := st.RejectWorkflowAttemptCompletion(ctx, rec.AttemptID, rec.EventID, status, payload, "invalid_payload"); rejErr != nil && !errors.Is(rejErr, store.ErrCompletionConflict) {
				return false, rejErr
			}
			if ob != nil {
				if err := ob.MarkDelivered(rec.EventID); err != nil {
					return false, err
				}
			}
			return false, nil
		}
	}

	disp, err := st.CompleteWorkflowAttempt(ctx, rec.AttemptID, rec.EventID, status, payload, "")
	if errors.Is(err, store.ErrCompletionConflict) {
		if ob != nil {
			if markErr := ob.MarkDelivered(rec.EventID); markErr != nil {
				return false, markErr
			}
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ob != nil {
		if err := ob.MarkDelivered(rec.EventID); err != nil {
			return false, err
		}
	}
	return disp.Outcome == "accepted", nil
}

// CompleteHostExit resolves whether an exited host belongs to a shaped workflow
// step, a completion-only workflow step, or a standalone session before
// committing its terminal status.
func CompleteHostExit(ctx context.Context, st *store.Store, outboxRoot string, rec Record) (bool, error) {
	if rec.AttemptID == "" {
		return false, nil
	}
	exitCode := derefInt(rec.ExitCode)
	eventID := "host-exit-" + rec.StartNonce
	exitPayload := []byte(fmt.Sprintf(`{"exit_code":%d,"signal":%q}`, exitCode, rec.ExitSignal))

	step, err := st.WorkflowStepForAttempt(ctx, rec.AttemptID)
	if errors.Is(err, sql.ErrNoRows) {
		// Standalone session: preserve existing exit-based completion.
		status := store.Succeeded
		if rec.ExitCode != nil && *rec.ExitCode != 0 {
			status = store.Failed
		}
		disp, err := st.Complete(ctx, rec.AttemptID, eventID, status, exitPayload)
		if err != nil {
			if errors.Is(err, store.ErrCompletionConflict) {
				return false, nil
			}
			return false, err
		}
		return disp.Outcome == "accepted", nil
	}
	if err != nil {
		return false, err
	}

	var snapshot workflow.LaunchSnapshot
	shaped := true
	if json.Unmarshal(step.SnapshotJSON, &snapshot) == nil {
		if port, ok := workflow.ResolveStepPort(&snapshot, step.StepKey, step.StepID); ok {
			shaped = workflow.IsShapedPort(port)
		}
	}

	if shaped {
		// First try reconciling any pending durable workflow-result receipt.
		if outboxRoot != "" {
			if ob, obErr := NewOutbox(outboxRoot, rec.AttemptID); obErr == nil {
				pending, pendErr := ob.Pending()
				if pendErr != nil {
					return false, pendErr
				}
				for _, pendingRec := range pending {
					if pendingRec.EventID != WorkflowResultEventID {
						continue
					}
					accepted, recErr := ReconcileWorkflowResultReceipt(ctx, st, ob, rec.AttemptID, pendingRec)
					if recErr != nil {
						return false, recErr
					}
					if accepted {
						return true, nil
					}
				}
			}
		}

		// Check if the step was already committed (e.g. from an earlier receipt).
		node, nodeErr := st.Node(ctx, step.NodeID)
		if nodeErr != nil {
			return false, nodeErr
		}
		if node.AttemptID == nil || *node.AttemptID != rec.AttemptID ||
			(node.Status != store.Running && node.Status != store.WaitingForInput && node.Status != store.Stopping) {
			return false, nil
		}

		msg := "harness exited without submitting its required outputs"
		if rec.ExitCode == nil || *rec.ExitCode != 0 {
			msg = fmt.Sprintf("harness exited unsuccessfully (code %d, signal %s)", exitCode, rec.ExitSignal)
		}
		disp, err := st.CompleteWorkflowAttempt(ctx, rec.AttemptID, eventID, store.Failed, exitPayload, msg)
		if errors.Is(err, store.ErrCompletionConflict) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return disp.Outcome == "accepted", nil
	}

	// Completion-only workflow step: preserve exit-based success.
	if rec.ExitCode == nil || *rec.ExitCode != 0 {
		msg := fmt.Sprintf("harness exited unsuccessfully (code %d, signal %s)", exitCode, rec.ExitSignal)
		disp, err := st.CompleteWorkflowAttempt(ctx, rec.AttemptID, eventID, store.Failed, exitPayload, msg)
		if errors.Is(err, store.ErrCompletionConflict) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return disp.Outcome == "accepted", nil
	}
	disp, err := st.CompleteWorkflowAttempt(ctx, rec.AttemptID, eventID, store.Succeeded, []byte("{}"), "")
	if errors.Is(err, store.ErrCompletionConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return disp.Outcome == "accepted", nil
}
