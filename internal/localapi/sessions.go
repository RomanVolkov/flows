package localapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/store"
)

// SessionSummary describes an adopted or tracked session in the daemon.
type SessionSummary struct {
	SessionID   string               `json:"session_id"`
	AttemptID   string               `json:"attempt_id"`
	StartNonce  string               `json:"start_nonce"`
	SocketPath  string               `json:"socket_path"`
	StreamSeq   uint64               `json:"stream_seq"`
	Status      string               `json:"status"`
	LeaseStatus host.LeaseStatus     `json:"lease_status"`
	Host        host.ProcessIdentity `json:"host"`
	Child       host.ProcessIdentity `json:"child"`
	Command     string               `json:"command"`
	WorkDir     string               `json:"work_dir"`
	Activity    string               `json:"activity,omitempty"`
	WaitingTurn uint64               `json:"waiting_turn,omitempty"`
}

type sessionActivity struct {
	State       string
	WaitingTurn uint64
	SignalAt    int64
}

// SessionManager tracks adopted hosts, checkout leases, and stop acknowledgements.
type SessionManager struct {
	store      *store.Store
	hostsRoot  string
	outboxRoot string

	mu              sync.Mutex
	adopted         map[string]host.Record
	leases          map[string]host.LeaseStatus
	starting        map[string]hostStartup
	activity        map[string]sessionActivity
	activityChanged chan struct{}
}

type hostStartup struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewSessionManager creates a SessionManager rooted at stateDir.
func NewSessionManager(st *store.Store, stateDir string) *SessionManager {
	return &SessionManager{
		store:           st,
		hostsRoot:       filepath.Join(stateDir, "hosts"),
		outboxRoot:      stateDir,
		adopted:         make(map[string]host.Record),
		leases:          make(map[string]host.LeaseStatus),
		starting:        make(map[string]hostStartup),
		activity:        make(map[string]sessionActivity),
		activityChanged: make(chan struct{}),
	}
}

// ActivityChanges returns a channel that closes whenever any live session's
// working/waiting activity changes.
func (m *SessionManager) ActivityChanges() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activityChanged == nil {
		m.activityChanged = make(chan struct{})
	}
	return m.activityChanged
}

func (m *SessionManager) notifyActivityLocked() {
	if m.activityChanged != nil {
		close(m.activityChanged)
	}
	m.activityChanged = make(chan struct{})
}

// InitActivity seeds a newly started session's activity state without
// incrementing its unread waiting turn.
func (m *SessionManager) InitActivity(attemptID, state string) {
	if attemptID == "" || (state != "working" && state != "waiting") {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activity == nil {
		m.activity = make(map[string]sessionActivity)
	}
	if _, exists := m.activity[attemptID]; exists {
		return
	}
	m.activity[attemptID] = sessionActivity{State: state}
	m.notifyActivityLocked()
}

// UpdateActivity updates a live session's working/waiting state from a hook,
// transcript, or PTY input signal. Transitioning into "waiting" (or receiving
// a newer waiting signal) increments WaitingTurn so the UI can show an unread dot.
func (m *SessionManager) UpdateActivity(attemptID, state string, signalAt int64) {
	if attemptID == "" || (state != "working" && state != "waiting") {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activity == nil {
		m.activity = make(map[string]sessionActivity)
	}
	prev, exists := m.activity[attemptID]
	if exists && signalAt > 0 && signalAt < prev.SignalAt {
		return
	}
	if exists && prev.State == state && (signalAt == 0 || signalAt == prev.SignalAt) {
		return
	}
	next := prev
	next.State = state
	if signalAt > 0 {
		next.SignalAt = signalAt
	}
	if state == "waiting" {
		if !exists || prev.State != "waiting" || (signalAt > prev.SignalAt && prev.SignalAt > 0) {
			next.WaitingTurn = prev.WaitingTurn + 1
		}
	}
	m.activity[attemptID] = next
	if !exists || prev.State != next.State || prev.WaitingTurn != next.WaitingTurn {
		m.notifyActivityLocked()
	}
}

// ClearActivity removes live activity tracking for an exited attempt.
func (m *SessionManager) ClearActivity(attemptID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.activity[attemptID]; ok {
		delete(m.activity, attemptID)
		m.notifyActivityLocked()
	}
}

func (m *SessionManager) beginHostStartup(attemptID string, cancel context.CancelFunc) func() {
	entry := hostStartup{cancel: cancel, done: make(chan struct{})}
	m.mu.Lock()
	m.starting[attemptID] = entry
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		if current, ok := m.starting[attemptID]; ok && current.done == entry.done {
			delete(m.starting, attemptID)
			close(entry.done)
		}
		m.mu.Unlock()
	}
}

func (m *SessionManager) cancelHostStartup(ctx context.Context, attemptID string) error {
	m.mu.Lock()
	entry, ok := m.starting[attemptID]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	entry.cancel()
	select {
	case <-entry.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Reconcile adopts surviving hosts, reconciles pending completion records, and
// records interruptions before new work starts.
func (m *SessionManager) Reconcile(ctx context.Context) (host.ReconcileReport, error) {
	claimedLost, err := m.reconcileStartupClaims(ctx)
	if err != nil {
		return host.ReconcileReport{}, err
	}
	report, err := host.ReconcileAll(ctx, m.store, m.hostsRoot, m.outboxRoot)
	if err != nil {
		return report, err
	}
	report.Lost = append(report.Lost, claimedLost...)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range report.Adopted {
		m.adopted[rec.SessionID] = rec
		m.leases[rec.AttemptID] = host.LeaseHeld
	}
	for _, rec := range report.Lost {
		rec.Status = "lost"
		m.adopted[rec.SessionID] = rec
		m.leases[rec.AttemptID] = host.LeaseReleased
	if _, ok := m.activity[rec.AttemptID]; ok {
		delete(m.activity, rec.AttemptID)
		m.notifyActivityLocked()
	}
	}
	for _, attemptID := range report.Unresolved {
		m.leases[attemptID] = host.LeaseUnresolved
	}
	for _, rec := range claimedLost {
		m.adopted[rec.SessionID] = rec
		m.leases[rec.AttemptID] = host.LeaseUnresolved
	}
	return report, nil
}

func (m *SessionManager) reconcileStartupClaims(ctx context.Context) ([]host.Record, error) {
	entries, err := os.ReadDir(m.hostsRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lost []host.Record
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		stateDir := filepath.Join(m.hostsRoot, entry.Name())
		claim, err := readHostStartupClaim(stateDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			// A torn/unsupported claim cannot identify a process. Keep daemon
			// startup available and let host reconciliation handle any record.
			continue
		}
		insp, err := waitForClaimedHost(ctx, stateDir, m.outboxRoot)
		if err == nil && insp.Health != host.HealthMissing && insp.Record.HostID != "" {
			removeHostStartupClaim(stateDir)
			continue // ReconcileAll below adopts, completes or records the durable host.
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		_ = markHostStartupClaimLost(stateDir)
		rec := host.Record{SessionID: claim.SessionID, AttemptID: claim.AttemptID, Status: "lost"}
		lost = append(lost, rec)
		if snap, snapErr := m.store.Snapshot(ctx); snapErr == nil {
			for _, node := range snap.Nodes {
				if node.AttemptID != nil && *node.AttemptID == claim.AttemptID &&
					(node.Status == store.Running || node.Status == store.WaitingForInput || node.Status == store.Stopping) {
					_ = m.store.Transition(ctx, node.ID, store.Interrupted, nil)
				}
			}
		}
	}
	return lost, nil
}

// Adopted returns the adopted host record for sessionID if present and still verified.
func (m *SessionManager) Adopted(sessionID string) (host.Record, bool) {
	m.mu.Lock()
	expected, ok := m.adopted[sessionID]
	m.mu.Unlock()
	if !ok {
		return host.Record{}, false
	}
	insp, err := host.InspectHost(filepath.Join(m.hostsRoot, sessionID), m.outboxRoot)
	if err != nil || insp.Health != host.HealthLive || insp.Record.SessionID != sessionID ||
		insp.Record.AttemptID != expected.AttemptID || insp.Record.HostID != expected.HostID || insp.Record.StartNonce != expected.StartNonce {
		return host.Record{}, false
	}
	return insp.Record, true
}

// LeaseForAttempt returns the checkout lease status for an attempt.
func (m *SessionManager) LeaseForAttempt(attemptID string) host.LeaseStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if status, ok := m.leases[attemptID]; ok {
		return status
	}
	return host.LeaseReleased
}

// LiveAttemptIDs returns only attempts whose persisted host and child identities
// still match. This lets workflow recovery preserve their session nodes.
func (m *SessionManager) LiveAttemptIDs() []string {
	m.mu.Lock()
	records := make([]host.Record, 0, len(m.adopted))
	for _, rec := range m.adopted {
		records = append(records, rec)
	}
	m.mu.Unlock()

	ids := make([]string, 0, len(records))
	for _, rec := range records {
		if rec.AttemptID == "" {
			continue
		}
		if live, ok := m.Adopted(rec.SessionID); ok && live.AttemptID == rec.AttemptID {
			ids = append(ids, rec.AttemptID)
		}
	}
	return ids
}

// ReconcileOrphanedWorkflowHosts stops adopted live hosts whose workflow runner
// and result receiver were lost across daemon restart, returning the remaining
// live standalone chat attempt IDs that should stay running across recovery.
func (m *SessionManager) ReconcileOrphanedWorkflowHosts(ctx context.Context) ([]string, error) {
	m.mu.Lock()
	records := make([]host.Record, 0, len(m.adopted))
	for _, rec := range m.adopted {
		records = append(records, rec)
	}
	m.mu.Unlock()

	standaloneLive := make([]string, 0, len(records))
	for _, rec := range records {
		if rec.AttemptID == "" {
			continue
		}
		live, ok := m.Adopted(rec.SessionID)
		if !ok || live.AttemptID != rec.AttemptID {
			continue
		}
		step, err := m.store.WorkflowStepForAttempt(ctx, live.AttemptID)
		if errors.Is(err, sql.ErrNoRows) {
			standaloneLive = append(standaloneLive, live.AttemptID)
			continue
		}
		if err != nil {
			return nil, err
		}
		// Workflow step hosts have no in-memory graph runner or result receiver
		// after a daemon restart. Stop the orphaned host cleanly so no stranded
		// running attempt or unreceivable submission remains.
		node, nodeErr := m.store.Node(ctx, step.NodeID)
		if nodeErr == nil && node.AttemptID != nil && *node.AttemptID == live.AttemptID &&
			(node.Status == store.Running || node.Status == store.WaitingForInput || node.Status == store.Stopping) {
			_ = m.store.SetWorkflowStepDetail(ctx, step.NodeID, "daemon restarted; workflow step has no active result receiver")
		}
		stopHostRecord(ctx, live)
		live.Status = "exited"
		m.RecordExit(live)
	}
	return standaloneLive, nil
}

func stopHostRecord(ctx context.Context, rec host.Record) {
	stopped := false
	if host.VerifyProcess(rec.Host) == nil {
		client := host.NewProcessAPIClient(rec.SocketPath, rec.SessionID, rec.StartNonce)
		stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := client.Command(stopCtx, host.ControlRequest{Action: "stop", GraceMS: 800})
		cancel()
		client.Close()
		stopped = err == nil
	}
	if !stopped && host.VerifyProcess(rec.Child) == nil {
		_ = syscall.Kill(-rec.Child.PGID, syscall.SIGTERM)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && host.VerifyProcess(rec.Child) == nil {
			time.Sleep(25 * time.Millisecond)
		}
		if host.VerifyProcess(rec.Child) == nil {
			_ = syscall.Kill(-rec.Child.PGID, syscall.SIGKILL)
		}
	}
}

// List returns summaries for all adopted sessions.
func (m *SessionManager) List() []SessionSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SessionSummary, 0, len(m.adopted))
	for _, rec := range m.adopted {
		lease := m.leases[rec.AttemptID]
		if lease == "" {
			lease = host.LeaseHeld
		}
		act := m.activity[rec.AttemptID]
		out = append(out, SessionSummary{
			SessionID:   rec.SessionID,
			AttemptID:   rec.AttemptID,
			StartNonce:  rec.StartNonce,
			SocketPath:  rec.SocketPath,
			StreamSeq:   rec.StreamSeq,
			Status:      rec.Status,
			LeaseStatus: lease,
			Host:        rec.Host,
			Child:       rec.Child,
			Command:     rec.Command,
			WorkDir:     rec.WorkDir,
			Activity:    act.State,
			WaitingTurn: act.WaitingTurn,
		})
	}
	return out
}

// RecordExit refreshes the daemon's view after a host writes its durable exit record.
func (m *SessionManager) RecordExit(rec host.Record) {
	m.mu.Lock()
	if _, ok := m.adopted[rec.SessionID]; ok {
		m.adopted[rec.SessionID] = rec
	}
	m.leases[rec.AttemptID] = host.LeaseReleased
	if _, ok := m.activity[rec.AttemptID]; ok {
		delete(m.activity, rec.AttemptID)
		m.notifyActivityLocked()
	}
	m.mu.Unlock()
}

// AcknowledgeStop moves a node through Stopping to Cancelled after verifying
// host/child stop. Repeated acknowledgements for the same attempt are idempotent.
func (m *SessionManager) AcknowledgeStop(ctx context.Context, nodeID, attemptID string) error {
	node, err := m.store.Node(ctx, nodeID)
	if err != nil {
		return err
	}
	if node.Status == store.Cancelled {
		// Repeated stop acknowledgement is idempotent.
		m.releaseLease(attemptID)
		return nil
	}
	if node.Status == store.Running || node.Status == store.WaitingForInput {
		if err := m.store.Transition(ctx, nodeID, store.Stopping, nil); err != nil {
			return err
		}
	}
	if err := m.cancelHostStartup(ctx, attemptID); err != nil {
		return fmt.Errorf("wait for session startup to stop: %w", err)
	}

	// Verify whether the host/child is still running; if live, request stop.
	m.mu.Lock()
	var rec host.Record
	var found bool
	for _, r := range m.adopted {
		if r.AttemptID == attemptID {
			rec = r
			found = true
			break
		}
	}
	m.mu.Unlock()

	if found {
		stopped := false
		if host.VerifyProcess(rec.Host) == nil {
			client := host.NewProcessAPIClient(rec.SocketPath, rec.SessionID, rec.StartNonce)
			stopCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, stopErr := client.Command(stopCtx, host.ControlRequest{Action: "stop", GraceMS: 1500})
			cancel()
			client.Close()
			stopped = stopErr == nil
		}
		if !stopped && host.VerifyProcess(rec.Child) == nil {
			// Fall back to the verified child process group if the host control
			// socket is unavailable, for example after a host crash.
			_ = syscall.Kill(-rec.Child.PGID, syscall.SIGTERM)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if host.VerifyProcess(rec.Child) != nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if host.VerifyProcess(rec.Child) == nil {
			if err := syscall.Kill(-rec.Child.PGID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return fmt.Errorf("force stop verified session child: %w", err)
			}
			deadline = time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && host.VerifyProcess(rec.Child) == nil {
				time.Sleep(25 * time.Millisecond)
			}
			if host.VerifyProcess(rec.Child) == nil {
				return errors.New("verified session child did not stop after SIGKILL")
			}
		}
	}

	if err := m.store.Transition(ctx, nodeID, store.Cancelled, nil); err != nil {
		if errors.Is(err, store.ErrTransition) {
			latest, readErr := m.store.Node(ctx, nodeID)
			if readErr == nil && latest.Status == store.Cancelled {
				m.releaseLease(attemptID)
				return nil
			}
		}
		return err
	}
	m.releaseLease(attemptID)
	return nil
}

func (m *SessionManager) releaseLease(attemptID string) {
	if attemptID == "" {
		return
	}
	m.mu.Lock()
	m.leases[attemptID] = host.LeaseReleased
	m.mu.Unlock()
}

func handleSessions(w http.ResponseWriter, r *http.Request, mgr *SessionManager) {
	if mgr == nil {
		writeJSON(w, http.StatusOK, []SessionSummary{})
		return
	}
	if r.URL.Path == "/v1/sessions" {
		if method(w, r, http.MethodGet) {
			writeJSON(w, http.StatusOK, mgr.List())
		}
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/v1/sessions/")
	sessionID, action, hasAction := strings.Cut(trimmed, "/")
	if !hasAction || sessionID == "" {
		writeError(w, http.StatusNotFound, "not_found", "unknown session endpoint")
		return
	}
	switch action {
	case "stop":
		if !method(w, r, http.MethodPost) {
			return
		}
		rec, ok := mgr.Adopted(sessionID)
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", "session not found")
			return
		}
		snap, err := mgr.store.Snapshot(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "store_error", err.Error())
			return
		}
		var nodeID string
		for _, n := range snap.Nodes {
			if n.AttemptID != nil && *n.AttemptID == rec.AttemptID {
				nodeID = n.ID
				break
			}
		}
		if nodeID == "" {
			writeError(w, http.StatusNotFound, "not_found", "active node for session not found")
			return
		}
		if err := mgr.AcknowledgeStop(r.Context(), nodeID, rec.AttemptID); err != nil {
			writeError(w, http.StatusConflict, "stop_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown session action")
	}
}

// handleNodeStop stops the active attempt for a node. The node is the stable
// user-facing target; session summaries may be absent while a host is being
// reconciled, so clients should not have to discover a session ID first.
func handleNodeStop(w http.ResponseWriter, r *http.Request, mgr *SessionManager, nodeID string) {
	if !method(w, r, http.MethodPost) {
		return
	}
	if mgr == nil {
		writeError(w, http.StatusServiceUnavailable, "sessions_unavailable", "session manager is unavailable")
		return
	}
	node, err := mgr.store.Node(r.Context(), nodeID)
	if err != nil {
		writeError(w, http.StatusNotFound, "node_not_found", "node not found")
		return
	}
	if node.AttemptID == nil {
		writeError(w, http.StatusConflict, "no_active_attempt", "node has no active attempt")
		return
	}
	if node.Status != store.Running && node.Status != store.WaitingForInput {
		writeError(w, http.StatusConflict, "node_not_running", "node is not running")
		return
	}
	if err := mgr.AcknowledgeStop(r.Context(), nodeID, *node.AttemptID); err != nil {
		writeError(w, http.StatusConflict, "stop_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

func handleNodeRemove(w http.ResponseWriter, r *http.Request, state *store.Store, mgr *SessionManager, nodeID string) {
	if !method(w, r, http.MethodPost) {
		return
	}
	view, err := state.Snapshot(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "snapshot_failed", "could not read workspace")
		return
	}
	nodes := make(map[string]store.Node, len(view.Nodes))
	children := make(map[string][]string)
	for _, node := range view.Nodes {
		nodes[node.ID] = node
		if node.ParentID != nil {
			children[*node.ParentID] = append(children[*node.ParentID], node.ID)
		}
	}
	if _, ok := nodes[nodeID]; !ok {
		writeError(w, http.StatusNotFound, "node_not_found", "node not found")
		return
	}
	var subtree []store.Node
	var visit func(string)
	visit = func(id string) {
		for _, child := range children[id] {
			visit(child)
		}
		subtree = append(subtree, nodes[id])
	}
	visit(nodeID)
	for _, node := range subtree { // descendants first, so parent cancellation follows its children
		if node.Status != store.Running && node.Status != store.WaitingForInput && node.Status != store.Stopping {
			continue
		}
		if node.AttemptID == nil {
			writeError(w, http.StatusConflict, "active_attempt_missing", "cannot safely remove an active node without its attempt record")
			return
		}
		if mgr == nil {
			writeError(w, http.StatusServiceUnavailable, "sessions_unavailable", "cannot safely stop active sessions")
			return
		}
		if err := mgr.AcknowledgeStop(r.Context(), node.ID, *node.AttemptID); err != nil {
			writeError(w, http.StatusConflict, "stop_failed", err.Error())
			return
		}
	}
	removed, err := state.RemoveSubtree(r.Context(), nodeID)
	if err != nil {
		if errors.Is(err, store.ErrNodeActive) {
			writeError(w, http.StatusConflict, "node_active", err.Error())
		} else if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "node_not_found", "node not found")
		} else {
			writeError(w, http.StatusConflict, "remove_failed", err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string][]string{"removed": removed})
}
