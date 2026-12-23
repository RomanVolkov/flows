package localapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/harness"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/store"
)

func TestConversationIDCaptureAndCleanupPreservesResumeData(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("FLOWS_HOME", filepath.Join(homeDir, "flows"))
	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	sm := NewSessionManager(nil, home.State)
	rm := &RunManager{home: home, sessions: sm}

	// Save state.json + conversation.id + workflow-harness.json for an exited attempt.
	actDir := rm.agentActivityDir("att-done")
	if err := os.MkdirAll(actDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(actDir, "state.json"), []byte(`{"state":"waiting","at":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	rm.saveConversationID("att-done", "conv-claude-123")
	rm.saveWorkflowHarnessMeta("att-done", workflowHarnessMeta{
		Harness:        harness.KindClaude,
		WorkDir:        homeDir,
		SessionID:      "sess-1",
		ConversationID: "conv-claude-123",
	})

	rm.cleanupAgentActivityDirs()
	if _, err := os.Stat(filepath.Join(actDir, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("expected transient state.json to be cleaned up, err=%v", err)
	}
	if got := rm.loadConversationID("att-done"); got != "conv-claude-123" {
		t.Fatalf("conversation.id was not preserved across cleanup: got %q", got)
	}
	if meta, ok := rm.loadWorkflowHarnessMeta("att-done"); !ok || meta.WorkDir != homeDir {
		t.Fatalf("workflow-harness.json was not preserved: ok=%v meta=%+v", ok, meta)
	}

	// agy conversation ID resolution reads the agy-usage marker file directly.
	agyDir := agyUsageDir(home, "att-agy")
	if err := os.MkdirAll(agyDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "agy-conv-999"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	agyAdapter, err := harness.ForKind(harness.KindAgy)
	if err != nil {
		t.Fatal(err)
	}
	gotAgy, ok, err := rm.resolveAttemptConversationID("att-agy", agyAdapter, harness.KindAgy, homeDir, "", "", nil, 0)
	if err != nil || !ok || gotAgy != "agy-conv-999" {
		t.Fatalf("resolveAttemptConversationID(agy) = (%q, %v, %v), want agy-conv-999", gotAgy, ok, err)
	}
}

func TestAutoResumeStandaloneSessionOnStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	// Use short /tmp path so Unix socket path stays under 104 bytes on macOS.
	root, err := os.MkdirTemp("/tmp", "flows-ar-sess-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	homeDir := filepath.Join(root, "h")
	workDir := filepath.Join(root, "w")
	binDir := filepath.Join(root, "b")
	for _, d := range []string{homeDir, workDir, binDir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	argvLog := filepath.Join(root, "claude-argv.log")
	fakeClaude := filepath.Join(binDir, "claude")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "2.0.0"
  exit 0
fi
if [ "$1" = "--help" ]; then
  echo "Usage: claude --permission-mode --resume --session-id --mcp-config"
  exit 0
fi
printf '%%s\n' "$*" >> %q
exec sleep 30
`, argvLog)
	if err := os.WriteFile(fakeClaude, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", homeDir)
	t.Setenv("FLOWS_HOME", filepath.Join(root, "f"))
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitRuntime(); err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultSettings()
	settings.AutoRename = false
	if _, err := config.SaveSettings(home.Settings(), 0, settings); err != nil {
		t.Fatal(err)
	}

	hostBin := buildFlowsHost(t)
	dbPath := filepath.Join(home.State, "flows.db")
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Create an old already-interrupted standalone node that must NOT be auto-resumed.
	staleRunID, err := st.CreateRun(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	staleNode, err := st.AddNode(ctx, store.NewNode{RunID: staleRunID, Kind: "session", Name: "stale"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartAttempt(ctx, staleNode.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.Transition(ctx, staleNode.ID, store.Interrupted, nil); err != nil {
		t.Fatal(err)
	}

	// Launch a live standalone Claude session under daemon 1.
	daemonCtx1, stopDaemon1 := context.WithCancel(ctx)
	sess1 := NewSessionManager(st, home.State)
	runs1 := NewRunManagerWithHostBinary(home, st, sess1, hostBin)
	runs1.SetWatcherContext(daemonCtx1)
	launched, err := runs1.LaunchSession(daemonCtx1, CreateRunRequest{
		RequestID: "req-auto-resume-1",
		Harness:   harness.KindClaude,
		WorkDir:   workDir,
		Prompt:    "hello",
	})
	if err != nil {
		t.Fatalf("LaunchSession: %v", err)
	}
	origConvID := runs1.loadConversationID(launched.AttemptID)
	if origConvID == "" {
		t.Fatal("expected initial Claude launch to persist UUID conversation.id")
	}

	// Simulate full shutdown: stop daemon 1 (detaching its watchers), then kill the host process.
	liveList := sess1.List()
	if len(liveList) != 1 || liveList[0].Host.PID <= 0 {
		t.Fatalf("expected 1 live host, got %+v", liveList)
	}
	stopDaemon1()
	runs1.DetachHosts()
	_ = syscall.Kill(liveList[0].Host.PID, syscall.SIGKILL)
	if liveList[0].Child.PID > 0 {
		_ = syscall.Kill(liveList[0].Child.PID, syscall.SIGKILL)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(liveList[0].Host.PID, 0); err != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Fresh daemon startup: reconcile + auto-resume.
	sess2 := NewSessionManager(st, home.State)
	runs2 := NewRunManagerWithHostBinary(home, st, sess2, hostBin)
	runs2.SetWatcherContext(ctx)
	t.Cleanup(func() { runs2.CloseHosts() })

	_, recovery, err := reconcileDaemonStartupWithRecovery(ctx, st, sess2, runs2)
	if err != nil {
		t.Fatalf("reconcileDaemonStartupWithRecovery: %v", err)
	}
	if len(recovery.StandaloneNodes) != 1 || recovery.StandaloneNodes[0] != launched.NodeID {
		t.Fatalf("StandaloneNodes = %v, want [%s]", recovery.StandaloneNodes, launched.NodeID)
	}

	autoResumeOnStartup(ctx, "", runs2, nil, recovery)

	// Verify active node is running again on attempt #2 and stale node stayed interrupted.
	nodeAfter, err := st.Node(ctx, launched.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if nodeAfter.Status != store.Running || nodeAfter.AttemptID == nil || *nodeAfter.AttemptID == launched.AttemptID {
		t.Fatalf("resumed node = %+v, want running on new attempt", nodeAfter)
	}
	staleAfter, err := st.Node(ctx, staleNode.ID)
	if err != nil {
		t.Fatal(err)
	}
	if staleAfter.Status != store.Interrupted {
		t.Fatalf("stale node status = %s, want interrupted", staleAfter.Status)
	}

	// Verify the second Claude invocation received --resume <origConvID>.
	waitForFileContains(t, argvLog, "--resume "+origConvID, 5*time.Second)
	// And the new attempt also carries forward the same conversation ID for subsequent restarts.
	if got := runs2.loadConversationID(*nodeAfter.AttemptID); got != origConvID {
		t.Fatalf("resumed attempt conversation.id = %q, want %q", got, origConvID)
	}
}

func TestAutoResumeWorkflowCheckpointSendsContinue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	root, err := os.MkdirTemp("/tmp", "flows-ar-wf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	homeDir := filepath.Join(root, "h")
	workDir := filepath.Join(root, "w")
	binDir := filepath.Join(root, "b")
	for _, d := range []string{homeDir, workDir, binDir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	step1Log := filepath.Join(root, "step1.log")
	step3Log := filepath.Join(root, "step3.log")
	claudeArgvLog := filepath.Join(root, "wf-claude-argv.log")
	claudeStarted := filepath.Join(root, "wf-claude-started")
	fakeClaude := filepath.Join(binDir, "claude")

	// First run (no --resume): write marker and block until killed.
	// Resumed run (--resume ... continue): log argv and exit 0 immediately!
	claudeScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "2.0.0"
  exit 0
fi
if [ "$1" = "--help" ]; then
  echo "Usage: claude --permission-mode --resume --session-id --mcp-config"
  exit 0
fi
printf '%%s\n' "$*" >> %q
case " $* " in
  *" --resume "*)
    exit 0
    ;;
  *)
    touch %q
    exec sleep 30
    ;;
esac
`, claudeArgvLog, claudeStarted)
	if err := os.WriteFile(fakeClaude, []byte(claudeScript), 0700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", homeDir)
	t.Setenv("FLOWS_HOME", filepath.Join(root, "f"))
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitRuntime(); err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultSettings()
	settings.DefaultHarness = harness.KindClaude
	if _, err := config.SaveSettings(home.Settings(), 0, settings); err != nil {
		t.Fatal(err)
	}

	wfDir := filepath.Join(home.Workflows(), "checkpoint-wf")
	wfYAML := fmt.Sprintf(`schema: flows/v1
id: checkpoint-wf
version: 1.0.0
nodes:
  prep:
    uses: core.command
    with:
      command: /bin/sh
      args: ["-c", "echo ran >> %s"]
  agent:
    uses: core.harness
    needs: [prep]
    with:
      harness: claude
      prompt: "do work"
  finish:
    uses: core.command
    needs: [agent]
    with:
      command: /bin/sh
      args: ["-c", "echo done >> %s"]
`, step1Log, step3Log)
	if err := os.MkdirAll(wfDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "workflow.yaml"), []byte(wfYAML), 0600); err != nil {
		t.Fatal(err)
	}

	hostBin := buildFlowsHost(t)
	st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	libWorker := newLibraryReconciler(home)
	libWorker.reconcile(ctx)
	var digest string
	for _, e := range libWorker.snapshot().Entries {
		if e.ID == "checkpoint-wf" {
			digest = e.Digest
		}
	}
	if digest == "" {
		t.Fatalf("checkpoint-wf not ready in library: %+v", libWorker.snapshot().Entries)
	}

	// Run 1: start workflow and wait until prep succeeds and agent is live.
	runnerCtx1, cancelRunner1 := context.WithCancel(ctx)
	sess1 := NewSessionManager(st, home.State)
	runs1 := NewRunManagerWithHostBinary(home, st, sess1, hostBin)
	runs1.SetWatcherContext(runnerCtx1)
	wf1 := &workflowRunner{
		ctx:           runnerCtx1,
		state:         st,
		runs:          runs1,
		library:       libWorker,
		cancellations: make(map[string]context.CancelFunc),
	}
	req := workflowLaunchRequest{
		RequestID:      "req-wf-checkpoint",
		WorkflowID:     "checkpoint-wf",
		ExpectedDigest: digest,
		WorkDir:        workDir,
	}
	spec, snap, err := wf1.prepareLaunch(req)
	if err != nil {
		t.Fatalf("prepareLaunch: %v", err)
	}
	run, _, err := st.CreateWorkflowRun(ctx, spec)
	if err != nil {
		t.Fatalf("CreateWorkflowRun: %v", err)
	}
	wf1.start(run, spec, snap, req)

	// Wait until the agent step started.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(claudeStarted); err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, err := os.Stat(claudeStarted); err != nil {
		t.Fatalf("agent step never started: %v", err)
	}

	// Find agent attempt's persisted conversation ID before killing everything.
	stepsBefore, err := st.LoadWorkflowSteps(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var origAgentConvID string
	for _, s := range stepsBefore {
		if s.StepID == "agent" {
			origAgentConvID = runs1.loadConversationID(s.AttemptID)
		}
	}
	if origAgentConvID == "" {
		t.Fatalf("expected workflow agent step to persist Claude conversation ID, steps=%+v", stepsBefore)
	}

	// Simulate full shutdown: cancel runner and kill all hosts.
	cancelRunner1()
	wf1.wg.Wait()
	for _, s := range sess1.List() {
		if s.Host.PID > 0 {
			_ = syscall.Kill(s.Host.PID, syscall.SIGKILL)
		}
		if s.Child.PID > 0 {
			_ = syscall.Kill(s.Child.PID, syscall.SIGKILL)
		}
	}
	time.Sleep(150 * time.Millisecond)

	// Daemon restart: reconcile + auto-resume workflow from checkpoint!
	sess2 := NewSessionManager(st, home.State)
	runs2 := NewRunManagerWithHostBinary(home, st, sess2, hostBin)
	runs2.SetWatcherContext(ctx)
	t.Cleanup(func() { runs2.CloseHosts() })
	wf2 := &workflowRunner{
		ctx:           ctx,
		state:         st,
		runs:          runs2,
		library:       libWorker,
		cancellations: make(map[string]context.CancelFunc),
	}

	_, recovery, err := reconcileDaemonStartupWithRecovery(ctx, st, sess2, runs2)
	if err != nil {
		t.Fatalf("reconcileDaemonStartupWithRecovery: %v", err)
	}
	if len(recovery.WorkflowRunIDs) != 1 || recovery.WorkflowRunIDs[0] != run.RunID {
		t.Fatalf("WorkflowRunIDs = %v, want [%s]", recovery.WorkflowRunIDs, run.RunID)
	}

	autoResumeOnStartup(ctx, "", runs2, wf2, recovery)
	wf2.wg.Wait()

	// Verify workflow finished succeeded, prep ran only ONCE, agent resumed with --resume <id> + continue, and finish ran!
	finalRun, err := st.LoadWorkflowRun(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if finalRun.Status != store.Succeeded {
		raw, _ := json.Marshal(finalRun)
		t.Fatalf("expected resumed workflow to succeed, got %s", raw)
	}
	prepRaw, err := os.ReadFile(step1Log)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(prepRaw)), "\n"); len(lines) != 1 {
		t.Fatalf("expected prep step to run exactly once (skipped on resume), ran %d times: %q", len(lines), string(prepRaw))
	}
	finishRaw, err := os.ReadFile(step3Log)
	if err != nil || !strings.Contains(string(finishRaw), "done") {
		t.Fatalf("expected finish step to run after resumed agent step, raw=%q err=%v", string(finishRaw), err)
	}
	argvRaw, err := os.ReadFile(claudeArgvLog)
	if err != nil {
		t.Fatal(err)
	}
	wantNeedle := "--resume " + origAgentConvID + " continue"
	if !strings.Contains(string(argvRaw), wantNeedle) {
		t.Fatalf("expected resumed agent invocation to contain %q, got:\n%s", wantNeedle, string(argvRaw))
	}
}

func waitForFileContains(t *testing.T, path, needle string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), needle) {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	raw, _ := os.ReadFile(path)
	t.Fatalf("timed out waiting for %q in %s; got:\n%s", needle, path, string(raw))
}
