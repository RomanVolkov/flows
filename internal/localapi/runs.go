package localapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/romanvolkov/flows/desktop/theme"
	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/harness"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/store"
	"github.com/romanvolkov/flows/internal/usage"
)

// CreateRunRequest launches an empty or prompted session root idempotently.
type CreateRunRequest struct {
	RequestID string          `json:"request_id"`
	Harness   harness.Kind    `json:"harness"`
	Prompt    string          `json:"prompt,omitempty"`
	WorkDir   string          `json:"work_dir,omitempty"`
	Profile   harness.Profile `json:"profile,omitempty"`
	Command   string          `json:"command,omitempty"`
	Args      []string        `json:"args,omitempty"`
}

// CreateRunResponse describes the committed root, attempt, and host socket.
type CreateRunResponse struct {
	RequestID  string `json:"request_id"`
	RunID      string `json:"run_id"`
	NodeID     string `json:"node_id"`
	AttemptID  string `json:"attempt_id"`
	SessionID  string `json:"session_id"`
	SocketPath string `json:"socket_path"`
	Status     string `json:"status"`
}

// LaunchIntent is persisted atomically with root/attempt creation so retries
// and daemon restarts converge on one root, one attempt, and one host.
type LaunchIntent struct {
	ManualHarness    bool            `json:"manual_harness,omitempty"`
	HasInitialPrompt bool            `json:"has_initial_prompt,omitempty"`
	ConversationID   string          `json:"conversation_id,omitempty"`
	RequestID        string          `json:"request_id"`
	RunID         string          `json:"run_id"`
	NodeID        string          `json:"node_id"`
	AttemptID     string          `json:"attempt_id"`
	SessionID     string          `json:"session_id"`
	Harness       harness.Kind    `json:"harness"`
	Prompt        string          `json:"prompt,omitempty"`
	WorkDir       string          `json:"work_dir,omitempty"`
	Profile       harness.Profile `json:"profile,omitempty"`
	Command       string          `json:"command"`
	Args          []string        `json:"args,omitempty"`
	SocketPath    string          `json:"socket_path"`
	State         string          `json:"state"` // "committed" | "started"
}

// RunManager coordinates idempotent run commits, per-attempt startup locks,
// and host adoption/launch.
type RunManager struct {
	home     paths.Home
	store    *store.Store
	sessions *SessionManager

	mu         sync.Mutex
	hosts      map[string]sessionHost
	watched    map[string]bool
	hostBinary string
	watchCtx   context.Context
}

// NewRunManager creates a RunManager backed by home, st, and sessions.
func NewRunManager(home paths.Home, st *store.Store, sessions *SessionManager) *RunManager {
	return &RunManager{
		home:     home,
		store:    st,
		sessions: sessions,
		hosts:    make(map[string]sessionHost),
		watched:  make(map[string]bool),
	}
}

// NewRunManagerWithHostBinary creates a manager using an explicit flows-host
// executable. The normal constructor resolves the binary beside flowsd or on PATH.
func NewRunManagerWithHostBinary(home paths.Home, st *store.Store, sessions *SessionManager, binary string) *RunManager {
	manager := NewRunManager(home, st, sessions)
	manager.hostBinary = binary
	return manager
}

func (m *RunManager) SetWatcherContext(ctx context.Context) {
	m.mu.Lock()
	m.watchCtx = ctx
	m.mu.Unlock()
}

func (m *RunManager) intentsDir() string {
	return filepath.Join(m.home.State, "intents")
}

func (m *RunManager) intentByRequestPath(requestID string) string {
	return filepath.Join(m.intentsDir(), "req-"+safeID(requestID)+".json")
}

func (m *RunManager) intentByAttemptPath(attemptID string) string {
	return filepath.Join(m.intentsDir(), "att-"+safeID(attemptID)+".json")
}

// CommitIntent atomically commits the request ID, run root, session node,
// attempt, and durable launch intent without yet spawning the host.
func (m *RunManager) CommitIntent(ctx context.Context, req CreateRunRequest) (LaunchIntent, error) {
	if req.RequestID == "" {
		return LaunchIntent{}, fmt.Errorf("request_id is required")
	}
	if req.Harness == "" {
		req.Harness = harness.KindClaude
	}
	if err := os.MkdirAll(m.intentsDir(), 0700); err != nil {
		return LaunchIntent{}, err
	}

	// Idempotent check: if request_id already has a committed intent, return it.
	m.mu.Lock()
	if existing, err := m.loadIntent(m.intentByRequestPath(req.RequestID)); err == nil {
		m.mu.Unlock()
		return existing, nil
	}
	m.mu.Unlock()

	cmd := req.Command
	cloneDir := ""
	keepClone := false
	defer func() {
		if cloneDir != "" && !keepClone {
			_ = os.RemoveAll(cloneDir)
		}
	}()
	hasInitialPrompt := strings.TrimSpace(req.Prompt) != ""
	var launchConvID string
	if cmd == "" {
		settings, err := config.LoadSettings(m.home.Settings())
		if err != nil {
			return LaunchIntent{}, err
		}
		configured := config.ProfileFromSettings(req.Harness, settings)
		profile := config.ResolveEffectiveProfile(req.Harness, &req.Profile, nil, &configured)
		adapter, err := harness.ForKind(req.Harness)
		if err != nil {
			return LaunchIntent{}, err
		}
		caps, err := adapter.Probe(ctx, profile.Executable)
		if err != nil {
			return LaunchIntent{}, err
		}
		if req.WorkDir == "" {
			req.WorkDir = settings.DefaultDirectory
		}
		if req.WorkDir == "" {
			base := filepath.Join(m.home.State, "chats")
			if err := os.MkdirAll(base, 0700); err != nil {
				return LaunchIntent{}, err
			}
			req.WorkDir, err = os.MkdirTemp(base, "session-")
			if err != nil {
				return LaunchIntent{}, err
			}
		} else {
			if isGitRemote(req.WorkDir) {
				req.WorkDir, err = cloneRepository(ctx, m.home.State, req.WorkDir)
				if err != nil {
					return LaunchIntent{}, err
				}
				cloneDir = req.WorkDir
			} else {
				if req.WorkDir == "~" {
					req.WorkDir = m.home.Environment()["HOME"]
				} else if tail, ok := strings.CutPrefix(req.WorkDir, "~/"); ok {
					req.WorkDir = filepath.Join(m.home.Environment()["HOME"], tail)
				}
				fi, err := os.Stat(req.WorkDir)
				if err != nil {
					return LaunchIntent{}, err
				}
				if !filepath.IsAbs(req.WorkDir) || !fi.IsDir() {
					return LaunchIntent{}, errors.New("choose an absolute working directory")
				}
			}
		}
		spec := harness.LaunchSpec{HostSetsNodeEnv: true, Profile: profile, WorkDir: req.WorkDir, Prompt: req.Prompt}
		if req.Harness == harness.KindClaude && caps.SupportsSessionID {
			spec.ConversationID = newUUIDv4()
		}
		resolved, err := adapter.BuildLaunch(caps, spec)
		if err != nil {
			return LaunchIntent{}, err
		}
		cmd = resolved.Argv[0]
		req.Args = append(resolved.Argv[1:], req.Args...)
		req.Prompt = resolved.PTYPrompt
		req.Profile = profile
		launchConvID = resolved.ConversationID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, err := m.loadIntent(m.intentByRequestPath(req.RequestID)); err == nil {
		return existing, nil
	}
	runID, err := m.store.CreateRun(ctx, nil)
	if err != nil {
		return LaunchIntent{}, err
	}
	node, err := m.store.AddNode(ctx, store.NewNode{
		RunID: runID,
		Kind:  "session",
		Name:  string(req.Harness),
	})
	if err != nil {
		return LaunchIntent{}, err
	}
	att, err := m.store.StartAttempt(ctx, node.ID)
	if err != nil {
		return LaunchIntent{}, err
	}

	sessID := "sess-" + shortHex(8)
	sock := filepath.Join(m.home.Runtime, "h-"+sessID+".sock")

	intent := LaunchIntent{
		ManualHarness:    req.Command == "",
		HasInitialPrompt: hasInitialPrompt,
		ConversationID:   launchConvID,
		RequestID:        req.RequestID,
		RunID:         runID,
		NodeID:        node.ID,
		AttemptID:     att.ID,
		SessionID:     sessID,
		Harness:       req.Harness,
		Prompt:        req.Prompt,
		WorkDir:       req.WorkDir,
		Profile:       req.Profile,
		Command:       cmd,
		Args:          append([]string(nil), req.Args...),
		SocketPath:    sock,
		State:         "committed",
	}
	if err := m.saveIntent(intent); err != nil {
		return LaunchIntent{}, err
	}
	if intent.ConversationID != "" {
		m.saveConversationID(intent.AttemptID, intent.ConversationID)
	}
	keepClone = true
	return intent, nil
}

// EnsureHostStarted acquires an exclusive per-attempt startup lock and either
// adopts an already-started host for the attempt or starts a new host process.
func (m *RunManager) EnsureHostStarted(ctx context.Context, intent LaunchIntent) (CreateRunResponse, error) {
	startupCtx, cancelStartup := context.WithCancel(ctx)
	finishStartup := m.sessions.beginHostStartup(intent.AttemptID, cancelStartup)
	defer func() {
		finishStartup()
		cancelStartup()
	}()
	ctx = startupCtx
	if err := m.home.InitRuntime(); err != nil {
		return CreateRunResponse{}, err
	}
	lock, err := TryLock(filepath.Join(m.home.Runtime, "attempt-"+safeID(intent.AttemptID)+".lock"))
	if err != nil {
		return CreateRunResponse{}, err
	}
	defer lock.Close()

	// Check if already tracked in-process.
	m.mu.Lock()
	if h, ok := m.hosts[intent.AttemptID]; ok {
		m.mu.Unlock()
		m.watchHost(h)
		rec := h.Record()
		return CreateRunResponse{
			RequestID:  intent.RequestID,
			RunID:      intent.RunID,
			NodeID:     intent.NodeID,
			AttemptID:  intent.AttemptID,
			SessionID:  rec.SessionID,
			SocketPath: rec.SocketPath,
			Status:     rec.Status,
		}, nil
	}
	m.mu.Unlock()

	hostStateDir := filepath.Join(m.home.State, "hosts", intent.SessionID)
	// Check whether an earlier daemon spawned this host before registering it.
	insp, err := host.InspectHost(hostStateDir, m.home.State)
	if err != nil {
		return CreateRunResponse{}, fmt.Errorf("inspect existing session host: %w", err)
	}
	claimCreated := false
	if insp.Health == host.HealthMissing {
		claimCreated, err = claimHostStartup(hostStateDir, intent)
		if err != nil {
			return CreateRunResponse{}, err
		}
		if !claimCreated {
			insp, err = waitForClaimedHost(ctx, hostStateDir, m.home.State)
			if err != nil {
				return CreateRunResponse{}, err
			}
		}
	}
	if insp.Health != host.HealthMissing {
		if insp.Record.SessionID != intent.SessionID || insp.Record.AttemptID != intent.AttemptID {
			return CreateRunResponse{}, errors.New("existing host state does not match the committed launch intent; refusing to replace it")
		}
		switch insp.Health {
		case host.HealthLive:
			removeHostStartupClaim(hostStateDir)
			m.sessions.mu.Lock()
			m.sessions.adopted[insp.Record.SessionID] = insp.Record
			m.sessions.leases[insp.Record.AttemptID] = host.LeaseHeld
			m.sessions.mu.Unlock()
			adopted := adoptHostProcess(insp.Record, hostStateDir)
			m.mu.Lock()
			m.hosts[intent.AttemptID] = adopted
			m.mu.Unlock()
			m.watchHost(adopted)

			intent.State = "started"
			_ = m.saveIntent(intent)
			return CreateRunResponse{
				RequestID:  intent.RequestID,
				RunID:      intent.RunID,
				NodeID:     intent.NodeID,
				AttemptID:  intent.AttemptID,
				SessionID:  insp.Record.SessionID,
				SocketPath: insp.Record.SocketPath,
				Status:     insp.Record.Status,
			}, nil
		case host.HealthExited:
			removeHostStartupClaim(hostStateDir)
			m.sessions.mu.Lock()
			m.sessions.adopted[insp.Record.SessionID] = insp.Record
			m.sessions.leases[insp.Record.AttemptID] = host.LeaseReleased
			m.sessions.mu.Unlock()
			intent.State = "started"
			_ = m.saveIntent(intent)
			return CreateRunResponse{
				RequestID: intent.RequestID, RunID: intent.RunID, NodeID: intent.NodeID,
				AttemptID: intent.AttemptID, SessionID: insp.Record.SessionID,
				SocketPath: insp.Record.SocketPath, Status: insp.Record.Status,
			}, nil
		case host.HealthLost:
			_ = markHostStartupClaimLost(hostStateDir)
			return CreateRunResponse{}, fmt.Errorf("existing session host is lost (lease %s); refusing to launch a duplicate harness", insp.Lease)
		default:
			return CreateRunResponse{}, fmt.Errorf("existing session host is %s; refusing to launch a replacement", insp.Health)
		}
	}
	if err := ctx.Err(); err != nil {
		if claimCreated {
			removeHostStartupClaim(hostStateDir)
		}
		return CreateRunResponse{}, err
	}

	args := intent.Args
	if intent.ManualHarness {
		args = m.agentLaunchArgs(intent.Harness, intent.AttemptID, true, args)
	}
	var env []string
	if intent.Harness == harness.KindAgy {
		args, env = m.agyUsageLaunch(intent.AttemptID, intent.WorkDir, args, env)
	}
	if len(env) == 0 {
		env = os.Environ()
	}
	if intent.Harness == harness.KindClaude && intent.WorkDir != "" {
		if err := harness.EnsureClaudeWorkspaceTrusted(intent.WorkDir, m.home.Environment()["HOME"], env); err != nil {
			log.Printf("flows: trust claude workspace %q: %v", intent.WorkDir, err)
		}
	}
	env = setEnvironment(env, "FLOWS_NODE_ID", intent.NodeID)
	env = setEnvironment(env, "FLOWS_RUN_ID", intent.RunID)
	env = setEnvironment(env, "FLOWS_ATTEMPT_ID", intent.AttemptID)
	initialPrompt := intent.Prompt
	if initialPrompt != "" {
		initialPrompt += "\n\nFlows workflow launcher: use `flows workflow list` to discover workflows and `flows workflow run <id> --inputs-json '<json object>'` to start one. The launcher links it beneath this harness automatically."
	}
	cfg := host.Config{
		SessionID:     intent.SessionID,
		Harness:       string(intent.Harness),
		AttemptID:     intent.AttemptID,
		StateDir:      hostStateDir,
		SocketPath:    intent.SocketPath,
		WorkDir:       intent.WorkDir,
		Command:       intent.Command,
		Args:          args,
		Env:           env,
		InitialPrompt: initialPrompt,
		InitialScreen: []byte(theme.TerminalOSC()),
	}
	binary, err := m.hostBinaryPath()
	if err != nil {
		if claimCreated {
			removeHostStartupClaim(hostStateDir)
		}
		return CreateRunResponse{}, err
	}
	h, err := startHostProcess(binary, nil, cfg, nil)
	if err != nil {
		if claimCreated {
			removeHostStartupClaim(hostStateDir)
		}
		return CreateRunResponse{}, err
	}
	if intent.Harness != "" {
		initialActivity := "waiting"
		if intent.HasInitialPrompt || strings.TrimSpace(intent.Prompt) != "" {
			initialActivity = "working"
		}
		m.sessions.InitActivity(intent.AttemptID, initialActivity)
	}
	if err := h.WaitCheckoutReady(ctx); err != nil {
		h.abortStartup()
		if h.canReleaseStartupClaim() {
			removeHostStartupClaim(hostStateDir)
		}
		return CreateRunResponse{}, err
	}

	rec := h.Record()
	removeHostStartupClaim(hostStateDir)
	m.mu.Lock()
	m.hosts[intent.AttemptID] = h
	m.mu.Unlock()
	m.watchHost(h)

	m.sessions.mu.Lock()
	m.sessions.adopted[rec.SessionID] = rec
	m.sessions.leases[rec.AttemptID] = host.LeaseHeld
	m.sessions.mu.Unlock()

	intent.State = "started"
	_ = m.saveIntent(intent)

	return CreateRunResponse{
		RequestID:  intent.RequestID,
		RunID:      intent.RunID,
		NodeID:     intent.NodeID,
		AttemptID:  intent.AttemptID,
		SessionID:  rec.SessionID,
		SocketPath: rec.SocketPath,
		Status:     rec.Status,
	}, nil
}

func setEnvironment(env []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

// WatchAdoptedHosts follows sessions that survived a daemon restart. Newly
// launched sessions are followed directly through their Host.Wait result.
func (m *RunManager) WatchAdoptedHosts(ctx context.Context) {
	for _, session := range m.sessions.List() {
		rec, ok := m.sessions.Adopted(session.SessionID)
		if !ok {
			continue
		}
		m.watchAdoptedHost(ctx, rec)
	}
}

func (m *RunManager) watchHost(h sessionHost) {
	rec := h.Record()
	m.mu.Lock()
	if m.watched[rec.AttemptID] {
		m.mu.Unlock()
		return
	}
	m.watched[rec.AttemptID] = true
	ctx := m.watchCtx
	m.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		if rec := h.WaitContext(ctx); rec.SessionID != "" {
			m.completeHostExit(rec)
		}
	}()
}

func (m *RunManager) watchAdoptedHost(ctx context.Context, rec host.Record) {
	_ = ctx
	p := adoptHostProcess(rec, filepath.Join(m.home.State, "hosts", rec.SessionID))
	m.mu.Lock()
	m.hosts[rec.AttemptID] = p
	m.mu.Unlock()
	m.watchHost(p)
}

func (m *RunManager) completeHostExit(rec host.Record) {
	if rec.AttemptID == "" || rec.ExitCode == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := host.CompleteHostExit(ctx, m.store, m.home.State, rec); err == nil && m.sessions != nil {
		m.sessions.RecordExit(rec)
	}
}

// LaunchSession commits the intent and ensures the host is started or adopted.
func (m *RunManager) LaunchSession(ctx context.Context, req CreateRunRequest) (CreateRunResponse, error) {
	intent, err := m.CommitIntent(ctx, req)
	if err != nil {
		return CreateRunResponse{}, err
	}
	return m.EnsureHostStarted(ctx, intent)
}

// ResumeSession creates a new attempt on the existing node and resumes the
// harness conversation captured in the preceding attempt.
func (m *RunManager) ResumeSession(ctx context.Context, nodeID string) (CreateRunResponse, error) {
	return m.resumeSession(ctx, nodeID, "", false)
}

// AutoResumeSession restores an interrupted standalone session on daemon
// startup. If a conversation ID was captured, it resumes that exact
// conversation; if the session had no initial prompt and died before a
// conversation ID existed, it reopens a clean blank session on the same node.
func (m *RunManager) AutoResumeSession(ctx context.Context, nodeID string) (CreateRunResponse, error) {
	return m.resumeSession(ctx, nodeID, "", true)
}

func (m *RunManager) resumeSession(ctx context.Context, nodeID, prompt string, allowFreshBlank bool) (CreateRunResponse, error) {
	node, err := m.store.Node(ctx, nodeID)
	if err != nil {
		return CreateRunResponse{}, err
	}
	if node.AttemptID == nil {
		return CreateRunResponse{}, errors.New("node has no previous attempt to resume")
	}
	previous, err := m.loadIntent(m.intentByAttemptPath(*node.AttemptID))
	if err != nil {
		return CreateRunResponse{}, fmt.Errorf("load previous harness session: %w", err)
	}
	adapter, err := harness.ForKind(previous.Harness)
	if err != nil {
		return CreateRunResponse{}, err
	}
	caps, err := adapter.Probe(ctx, previous.Profile.Executable)
	if err != nil {
		return CreateRunResponse{}, err
	}
	if !caps.SupportsResume {
		return CreateRunResponse{}, fmt.Errorf("%s does not support conversation resume", previous.Harness)
	}

	m.mu.Lock()
	active := m.hosts[*node.AttemptID]
	m.mu.Unlock()
	var startedAt int64
	_ = m.store.DB().QueryRowContext(ctx, "SELECT started_at FROM node_attempts WHERE id=?", *node.AttemptID).Scan(&startedAt)

	conversationID, ok, err := m.resolveAttemptConversationID(*node.AttemptID, adapter, previous.Harness, previous.WorkDir, previous.SessionID, previous.ConversationID, active, startedAt)
	if err != nil {
		return CreateRunResponse{}, err
	}
	launchSpec := harness.LaunchSpec{
		HostSetsNodeEnv: true, Profile: previous.Profile, WorkDir: previous.WorkDir, Prompt: prompt,
	}
	if ok {
		launchSpec.ConversationID = conversationID
		launchSpec.Resume = true
	} else if allowFreshBlank && !previous.HasInitialPrompt {
		if previous.Harness == harness.KindClaude && caps.SupportsSessionID {
			launchSpec.ConversationID = newUUIDv4()
		}
	} else {
		return CreateRunResponse{}, fmt.Errorf("could not find a %s conversation ID for the previous session", previous.Harness)
	}
	resolved, err := adapter.BuildLaunch(caps, launchSpec)
	if err != nil {
		return CreateRunResponse{}, err
	}
	attempt, err := m.store.ResumeAttempt(ctx, nodeID)
	if err != nil {
		return CreateRunResponse{}, err
	}
	sessionID := "sess-" + shortHex(8)
	intent := LaunchIntent{
		ManualHarness:    previous.ManualHarness,
		HasInitialPrompt: strings.TrimSpace(prompt) != "",
		ConversationID:   resolved.ConversationID,
		RequestID:        "resume-" + attempt.ID, RunID: node.RunID, NodeID: node.ID,
		AttemptID: attempt.ID, SessionID: sessionID, Harness: previous.Harness,
		Prompt: resolved.PTYPrompt, WorkDir: previous.WorkDir, Profile: previous.Profile, Command: resolved.Argv[0],
		Args: append([]string(nil), resolved.Argv[1:]...), SocketPath: filepath.Join(m.home.Runtime, "h-"+sessionID+".sock"), State: "committed",
	}
	if err := m.saveIntent(intent); err != nil {
		_ = m.store.Transition(ctx, nodeID, store.Interrupted, nil)
		return CreateRunResponse{}, fmt.Errorf("save resumed launch: %w", err)
	}
	if intent.ConversationID != "" {
		m.saveConversationID(intent.AttemptID, intent.ConversationID)
	}
	response, err := m.EnsureHostStarted(ctx, intent)
	if err != nil {
		_ = m.store.Transition(ctx, nodeID, store.Interrupted, nil)
		return CreateRunResponse{}, err
	}
	return response, nil
}

// ReconcileIntents reconciles unfinished committed intents on daemon startup.
func (m *RunManager) ReconcileIntents(ctx context.Context) error {
	entries, err := os.ReadDir(m.intentsDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "req-") {
			continue
		}
		intent, err := m.loadIntent(filepath.Join(m.intentsDir(), entry.Name()))
		if err != nil {
			continue
		}
		if intent.State == "committed" {
			if _, err := m.EnsureHostStarted(ctx, intent); err != nil {
				continue // do not abort daemon startup if one stale intent cannot restart
			}
		}
	}
	return nil
}

func (m *RunManager) resolveAttemptConversationID(attemptID string, adapter harness.Adapter, kind harness.Kind, workDir, sessionID, recordedID string, active sessionHost, startedAt int64) (string, bool, error) {
	if id := strings.TrimSpace(recordedID); id != "" {
		return id, true, nil
	}
	if id := m.loadConversationID(attemptID); id != "" {
		return id, true, nil
	}
	if kind == harness.KindAgy {
		if id := m.agyConversationID(attemptID); id != "" {
			return id, true, nil
		}
	}
	if active != nil {
		if id, _, ok := adapter.ParseConversationRef(active.Preview()); ok {
			return id, true, nil
		}
	}
	if sessionID != "" {
		snapPath := filepath.Join(m.home.State, "hosts", sessionID, "snapshot.bin")
		if screen, err := os.ReadFile(snapPath); err == nil {
			if id, _, ok := adapter.ParseConversationRef(screen); ok {
				return id, true, nil
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false, fmt.Errorf("read previous session screen: %w", err)
		}

		screenPath := filepath.Join(m.home.State, "hosts", sessionID, "screen.json")
		if rawFrame, err := os.ReadFile(screenPath); err == nil {
			if id, _, ok := adapter.ParseConversationRef(extractScreenJSONText(rawFrame)); ok {
				return id, true, nil
			}
		}
	}
	if id, ok := usage.FindConversationID(m.home.Environment()["HOME"], string(kind), workDir, startedAt); ok {
		return id, true, nil
	}
	return "", false, nil
}

func extractScreenJSONText(raw []byte) []byte {
	var frame struct {
		Lines []struct {
			Cells []struct {
				T string `json:"t"`
			} `json:"cells"`
		} `json:"lines"`
	}
	if json.Unmarshal(raw, &frame) != nil {
		return nil
	}
	var out strings.Builder
	for _, line := range frame.Lines {
		for _, cell := range line.Cells {
			out.WriteString(cell.T)
		}
		out.WriteByte('\n')
	}
	return []byte(out.String())
}

// CloseHosts explicitly stops all session hosts owned by RunManager.
func (m *RunManager) CloseHosts() {
	m.mu.Lock()
	hosts := make([]sessionHost, 0, len(m.hosts))
	for id, h := range m.hosts {
		hosts = append(hosts, h)
		delete(m.hosts, id)
	}
	m.mu.Unlock()
	for _, h := range hosts {
		_ = h.RequestStop(500 * time.Millisecond)
		_ = h.Close()
	}
}

// DetachHosts closes daemon-side control clients while leaving the detached
// session host processes alive for the next daemon instance to adopt.
func (m *RunManager) DetachHosts() {
	m.mu.Lock()
	hosts := make([]sessionHost, 0, len(m.hosts))
	for id, h := range m.hosts {
		hosts = append(hosts, h)
		delete(m.hosts, id)
	}
	m.mu.Unlock()
	for _, h := range hosts {
		_ = h.Close()
	}
}

func (m *RunManager) saveIntent(intent LaunchIntent) error {
	data, err := json.MarshalIndent(intent, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(m.intentByRequestPath(intent.RequestID), data); err != nil {
		return err
	}
	return writeAtomic(m.intentByAttemptPath(intent.AttemptID), data)
}

func writeAtomic(dst string, data []byte) error {
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func (m *RunManager) loadIntent(path string) (LaunchIntent, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return LaunchIntent{}, err
	}
	var intent LaunchIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return LaunchIntent{}, err
	}
	return intent, nil
}

func handleRuns(w http.ResponseWriter, r *http.Request, runs *RunManager) {
	if !method(w, r, http.MethodPost) {
		return
	}
	if runs == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "run manager not configured")
		return
	}
	var req CreateRunRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "invalid run request JSON")
		return
	}
	resp, err := runs.LaunchSession(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "launch_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func handleNodeResume(w http.ResponseWriter, r *http.Request, runs *RunManager, nodeID string) {
	if !method(w, r, http.MethodPost) {
		return
	}
	if runs == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "run manager not configured")
		return
	}
	response, err := runs.ResumeSession(r.Context(), nodeID)
	if err != nil {
		writeError(w, http.StatusConflict, "resume_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func safeID(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}

func shortHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// preview returns the live replay buffer or the final persisted screen for an attempt.
func (m *RunManager) preview(w http.ResponseWriter, attempt string) {
	if attempt == "" || safeID(attempt) != attempt {
		writeError(w, 404, "not_found", "Unknown attempt")
		return
	}
	m.mu.Lock()
	h := m.hosts[attempt]
	m.mu.Unlock()
	var data []byte
	var frame []byte
	var record host.Record
	var err error
	if h != nil {
		data = h.Preview()
		frame = h.PreviewFrame()
		record = h.Record()
	} else {
		var intent LaunchIntent
		intent, err = m.loadIntent(m.intentByAttemptPath(attempt))
		if err == nil {
			stateDir := filepath.Join(m.home.State, "hosts", intent.SessionID)
			data, err = os.ReadFile(filepath.Join(stateDir, "snapshot.bin"))
			frame, _ = os.ReadFile(filepath.Join(stateDir, "screen.json"))
			record, _ = host.LoadRecord(stateDir)
		}
	}
	if len(frame) == 0 && len(data) > 0 {
		frame, _ = host.RenderReplayFrame(data, record.Cols, record.Rows)
	}
	if errors.Is(err, os.ErrNotExist) && len(frame) == 0 {
		writeJSON(w, 200, map[string]string{"screen": ""})
		return
	}
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		writeError(w, 500, "preview_failed", "Could not read the session preview")
		return
	}
	writeJSON(w, 200, map[string][]byte{"screen": data, "frame": frame})
}
