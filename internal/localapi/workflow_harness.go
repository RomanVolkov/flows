package localapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/romanvolkov/flows/desktop/theme"
	"github.com/romanvolkov/flows/internal/bridge"
	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/harness"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/store"
	"github.com/romanvolkov/flows/internal/workflow"
)

type harnessResultScope struct {
	token    string
	schema   json.RawMessage
	outbox   *host.Outbox
	result   chan json.RawMessage
	accepted json.RawMessage
	receipt  host.LocalReceipt
}

type harnessResultReceipt struct {
	Status    string `json:"status"`
	State     string `json:"state"`
	AttemptID string `json:"attempt_id"`
	EventID   string `json:"event_id"`
	Digest    string `json:"digest"`
	SavedAt   int64  `json:"saved_at"`
}

func isShapedHarnessPort(port workflow.PortSpec) bool {
	return workflow.IsShapedPort(port)
}

func (r *workflowRunner) submitHarnessResult(w http.ResponseWriter, req *http.Request) {
	if !method(w, req, http.MethodPost) {
		return
	}
	var result struct {
		AttemptID string          `json:"attempt_id"`
		Token     string          `json:"token"`
		Output    json.RawMessage `json:"output"`
		Probe     bool            `json:"probe,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, MaxBodyBytes)).Decode(&result); err != nil {
		writeError(w, 400, "invalid_result", "expected an attempt ID and JSON result")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	scope := r.results[result.AttemptID]
	if scope == nil || subtle.ConstantTimeCompare([]byte(scope.token), []byte(result.Token)) != 1 {
		writeError(w, 403, "invalid_attempt", "result is outside the active attempt")
		return
	}
	if result.Probe {
		writeJSON(w, 200, map[string]string{"status": "ready"})
		return
	}
	var output map[string]any
	if err := json.Unmarshal(result.Output, &output); err != nil || output == nil {
		writeError(w, 422, "invalid_result", "expected a JSON object")
		return
	}
	if len(scope.schema) > 0 {
		if err := bridge.ValidateResultPayload(scope.schema, result.Output); err != nil {
			writeError(w, 422, "invalid_result", err.Error())
			return
		}
	}
	normalized, _ := json.Marshal(output)
	if len(scope.accepted) > 0 && string(scope.accepted) != string(normalized) {
		writeError(w, 409, "result_already_submitted", "the attempt has already submitted a result")
		return
	}
	if len(scope.accepted) == 0 {
		receipt, err := scope.outbox.Capture("workflow-result", string(store.Succeeded), normalized, nil)
		if err != nil {
			writeError(w, 500, "result_save_failed", err.Error())
			return
		}
		scope.accepted = normalized
		scope.receipt = receipt
		scope.result <- normalized
	}
	writeJSON(w, 200, harnessResultReceipt{
		Status:    "saved",
		State:     "saved_locally",
		AttemptID: scope.receipt.AttemptID,
		EventID:   scope.receipt.EventID,
		Digest:    scope.receipt.Digest,
		SavedAt:   scope.receipt.SavedAt,
	})
}

func harnessResultSchema(port workflow.PortSpec) (json.RawMessage, error) {
	return workflow.PortResultSchema(port)
}

func checkCallbackReadiness(ctx context.Context, socket, attemptID, token string) error {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	body, err := json.Marshal(map[string]any{
		"attempt_id": attemptID,
		"token":      token,
		"probe":      true,
	})
	if err != nil {
		return err
	}
	dialer := net.Dialer{Timeout: time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
	}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Transport: transport}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, "http://flows.local/v1/workflows/result", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("workflow result callback transport is not ready (%s): %w", socket, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("workflow result callback readiness check failed with HTTP %d", resp.StatusCode)
	}
	return nil
}

const pendingWorkflowResultDetail = "Awaiting required workflow result submission."

func (r *workflowRunner) executeHarness(ctx context.Context, spec store.NewWorkflowRun, step store.WorkflowStep,
	attempt store.Attempt, snapshot *workflow.LaunchSnapshot, with map[string]any, prevAttemptID string) (map[string]any, error) {
	startupCtx, cancelStartup := context.WithTimeout(ctx, 15*time.Second)
	defer cancelStartup()

	settings, err := config.LoadSettings(r.library.home.Settings())
	if err != nil {
		return nil, err
	}
	kind, _ := with["harness"].(string)
	if kind == "" {
		kind = string(settings.DefaultHarness)
	}
	adapter, err := harness.ForKind(harness.Kind(kind))
	if err != nil {
		return nil, err
	}
	configured := config.ProfileFromSettings(adapter.Kind(), settings)
	profile := config.ResolveEffectiveProfile(adapter.Kind(), nil, nil, &configured)
	caps, err := adapter.Probe(startupCtx, profile.Executable)
	if err != nil {
		return nil, err
	}
	prompt, _ := with["prompt"].(string)
	if name, _ := with["prompt_template"].(string); name != "" {
		template, ok := snapshot.Templates[filepath.Clean(name)]
		if !ok {
			return nil, fmt.Errorf("prompt template %q was not pinned", name)
		}
		args, _ := with["arguments"].(map[string]any)
		rendered, err := workflow.RenderPrompt(name, template, args, nil)
		if err != nil {
			return nil, err
		}
		prompt = rendered.Text
	}
	port := snapshot.Compiled.Ports[step.StepID]
	var scope *harnessResultScope
	callbackEnv := map[string]string{}
	var resultCommand string
	if isShapedHarnessPort(port) {
		if !caps.SupportsCallbackEnv {
			return nil, fmt.Errorf("harness %s does not support workflow result callbacks", adapter.Kind())
		}
		if adapter.Kind() == harness.KindCodex && profile.CodexSandboxMode != "" && profile.CodexSandboxMode != "danger-full-access" {
			return nil, fmt.Errorf("codex sandbox mode %q blocks local workflow result socket connections; use danger-full-access for shaped workflow steps", profile.CodexSandboxMode)
		}
		schema, err := harnessResultSchema(port)
		if err != nil {
			return nil, err
		}
		outbox, err := host.NewOutbox(r.library.home.State, attempt.ID)
		if err != nil {
			return nil, err
		}
		scope = &harnessResultScope{token: rand.Text(), schema: schema, outbox: outbox, result: make(chan json.RawMessage, 1)}
		callbackEnv["FLOWS_ATTEMPT_ID"] = attempt.ID
		callbackEnv["FLOWS_ATTEMPT_TOKEN"] = scope.token
		callbackEnv["FLOWS_WORKFLOW_SOCKET"] = r.library.home.Socket()
		resultCommand = r.cliPath()
		if resultCommand != "flows" {
			resultCommand = "'" + strings.ReplaceAll(resultCommand, "'", "'\"'\"'") + "'"
		}
		prompt += "\n\nSubmit the final result as a JSON object using `" + resultCommand + " bridge result <file>` or pipe it to `" + resultCommand + " bridge result -`. The result schema is:\n" + string(schema)
		r.mu.Lock()
		if r.results == nil {
			r.results = make(map[string]*harnessResultScope)
		}
		r.results[attempt.ID] = scope
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			delete(r.results, attempt.ID)
			r.mu.Unlock()
		}()
		if err := checkCallbackReadiness(startupCtx, callbackEnv["FLOWS_WORKFLOW_SOCKET"], attempt.ID, scope.token); err != nil {
			return nil, err
		}
	}

	dir := spec.WorkDir
	if dir == "" {
		dir, _ = with["working_dir"].(string)
	}
	var prevMeta workflowHarnessMeta
	var hasPrevMeta bool
	if prevAttemptID != "" {
		prevMeta, hasPrevMeta = r.runs.loadWorkflowHarnessMeta(prevAttemptID)
		if dir == "" && hasPrevMeta && prevMeta.WorkDir != "" {
			dir = prevMeta.WorkDir
		}
	}
	if dir == "" {
		base := filepath.Join(r.library.home.State, "chats")
		if err := os.MkdirAll(base, 0700); err != nil {
			return nil, err
		}
		dir, err = os.MkdirTemp(base, "workflow-")
		if err != nil {
			return nil, err
		}
	}
	launchSpec := harness.LaunchSpec{Profile: profile, Prompt: prompt, WorkDir: dir, CallbackEnv: callbackEnv}
	if prevAttemptID != "" && caps.SupportsResume {
		var startedAt int64
		_ = r.state.DB().QueryRowContext(startupCtx, "SELECT started_at FROM node_attempts WHERE id=?", prevAttemptID).Scan(&startedAt)
		prevConvID, ok, _ := r.runs.resolveAttemptConversationID(prevAttemptID, adapter, adapter.Kind(), dir, prevMeta.SessionID, prevMeta.ConversationID, nil, startedAt)
		if ok {
			launchSpec.Resume = true
			launchSpec.ConversationID = prevConvID
			resumePrompt := "continue"
			if scope != nil {
				resumePrompt += "\n\nWhen finished, submit the final result as a JSON object using `" + resultCommand + " bridge result <file>` or pipe it to `" + resultCommand + " bridge result -`."
			}
			launchSpec.Prompt = resumePrompt
		}
	}
	if !launchSpec.Resume && adapter.Kind() == harness.KindClaude && caps.SupportsSessionID {
		launchSpec.ConversationID = newUUIDv4()
	}
	launch, err := adapter.BuildLaunch(caps, launchSpec)
	if err != nil {
		return nil, err
	}
	if launch.ConversationID != "" {
		r.runs.saveConversationID(attempt.ID, launch.ConversationID)
	}
	h, err := r.runs.startWorkflowHost(startupCtx, attempt.ID, adapter.Kind(), launch)
	if err != nil {
		return nil, err
	}
	if scope != nil {
		_ = r.state.SetWorkflowStepDetail(ctx, step.NodeID, pendingWorkflowResultDetail)
	}
	exit := make(chan host.Record, 1)
	go func() { exit <- h.Wait() }()
	defer func() {
		if r.ctx != nil && r.ctx.Err() != nil {
			// The daemon is shutting down. Leave the detached host alive so the
			// next daemon can adopt the session even though this workflow runner
			// itself is not resumable yet.
			_ = h.Close()
			return
		}
		_ = h.RequestStop(800 * time.Millisecond)
		r.runs.sessions.RecordExit(h.Wait())
	}()
	var result <-chan json.RawMessage
	if scope != nil {
		result = scope.result
	}
	readResult := func(raw json.RawMessage) (map[string]any, error) {
		var outputs map[string]any
		err := json.Unmarshal(raw, &outputs)
		return outputs, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case output := <-result:
		return readResult(output)
	case rec := <-exit:
		if rec.ExitCode == nil || *rec.ExitCode != 0 {
			return nil, fmt.Errorf("harness exited unsuccessfully (signal %s)", rec.ExitSignal)
		}
		if scope == nil {
			return map[string]any{}, nil
		}
		select {
		case output := <-result:
			return readResult(output)
		default:
			return nil, fmt.Errorf("harness exited without submitting its required outputs")
		}
	}
}

// The workflow runner owns completion of these hosts because their output must
// commit with the step outcome before a downstream node can start.
func (m *RunManager) startWorkflowHost(ctx context.Context, attemptID string, kind harness.Kind, launch harness.ResolvedLaunch) (sessionHost, error) {
	startupCtx, cancelStartup := context.WithCancel(ctx)
	finishStartup := m.sessions.beginHostStartup(attemptID, cancelStartup)
	defer func() {
		finishStartup()
		cancelStartup()
	}()
	ctx = startupCtx
	id := "sess-" + shortHex(8)
	m.saveWorkflowHarnessMeta(attemptID, workflowHarnessMeta{
		Harness:        kind,
		WorkDir:        launch.WorkDir,
		SessionID:      id,
		ConversationID: launch.ConversationID,
	})
	hostStateDir := filepath.Join(m.home.State, "hosts", id)
	args, env := launch.Argv[1:], launch.Env
	args = m.agentLaunchArgs(kind, attemptID, false, args)
	if kind == harness.KindAgy {
		args, env = m.agyUsageLaunch(attemptID, launch.WorkDir, args, env)
	}
	if kind == harness.KindClaude && launch.WorkDir != "" {
		if err := harness.EnsureClaudeWorkspaceTrusted(launch.WorkDir, m.home.Environment()["HOME"], env); err != nil {
			log.Printf("flows: trust claude workspace %q: %v", launch.WorkDir, err)
		}
	}
	cfg := host.Config{
		SessionID: id, Harness: string(kind), AttemptID: attemptID, StateDir: hostStateDir,
		SocketPath: filepath.Join(m.home.Runtime, "h-"+id+".sock"), WorkDir: launch.WorkDir,
		Command: launch.Argv[0], Args: args, Env: env, InitialPrompt: launch.PTYPrompt,
		InitialScreen: []byte(theme.TerminalOSC()),
	}
	binary, err := m.hostBinaryPath()
	if err != nil {
		return nil, err
	}
	insp, err := host.InspectHost(hostStateDir, m.home.State)
	if err != nil {
		return nil, fmt.Errorf("inspect existing workflow host: %w", err)
	}
	claimCreated := false
	if insp.Health == host.HealthMissing {
		claimIntent := LaunchIntent{SessionID: id, AttemptID: attemptID}
		claimCreated, err = claimHostStartup(hostStateDir, claimIntent)
		if err != nil {
			return nil, err
		}
		if !claimCreated {
			insp, err = waitForClaimedHost(ctx, hostStateDir, m.home.State)
			if err != nil {
				return nil, err
			}
		}
	}
	if insp.Health != host.HealthMissing {
		if insp.Record.SessionID != id || insp.Record.AttemptID != attemptID {
			return nil, errors.New("existing workflow host does not match the attempt")
		}
		switch insp.Health {
		case host.HealthLive:
			removeHostStartupClaim(hostStateDir)
			adopted := adoptHostProcess(insp.Record, hostStateDir)
			m.mu.Lock()
			m.hosts[attemptID] = adopted
			m.mu.Unlock()
			m.sessions.mu.Lock()
			m.sessions.adopted[id] = insp.Record
			m.sessions.leases[attemptID] = host.LeaseHeld
			m.sessions.mu.Unlock()
			return adopted, nil
		case host.HealthExited:
			removeHostStartupClaim(hostStateDir)
			return nil, errors.New("workflow harness exited before the daemon adopted its session")
		default:
			return nil, fmt.Errorf("workflow host is %s with lease %s", insp.Health, insp.Lease)
		}
	}
	if err := ctx.Err(); err != nil {
		if claimCreated {
			removeHostStartupClaim(hostStateDir)
		}
		return nil, err
	}
	h, err := startHostProcess(binary, nil, cfg, nil)
	if err != nil {
		if claimCreated {
			removeHostStartupClaim(hostStateDir)
		}
		return nil, err
	}
	m.sessions.InitActivity(attemptID, "working")
	if err := h.WaitCheckoutReady(ctx); err != nil {
		h.abortStartup()
		if h.canReleaseStartupClaim() {
			removeHostStartupClaim(hostStateDir)
		}
		return nil, err
	}
	removeHostStartupClaim(hostStateDir)
	m.mu.Lock()
	m.hosts[attemptID] = h
	m.mu.Unlock()
	rec := h.Record()
	m.sessions.mu.Lock()
	m.sessions.adopted[id] = rec
	m.sessions.leases[attemptID] = host.LeaseHeld
	m.sessions.mu.Unlock()
	return h, nil
}
