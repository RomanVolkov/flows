package localapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/store"
)

func buildFlowsHost(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../.."))
	binary := filepath.Join(t.TempDir(), "flows-host")
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/flows-host")
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build flows-host: %v\n%s", err, output)
	}
	return binary
}

func testHostSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "flows-host-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "host.sock")
}

func TestDetachedHostLaunchControlAndAdoption(t *testing.T) {
	binary := buildFlowsHost(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cfg := host.Config{
		SessionID: "sess-detached", AttemptID: "att-detached", Harness: "codex",
		StateDir: t.TempDir(), SocketPath: testHostSocket(t),
		Command: "/bin/sh", Args: []string{"-c", "stty -echo; echo DETACHED_READY; exec /bin/sleep 30"},
	}
	process, err := startHostProcess(binary, nil, cfg, nil)
	if err != nil {
		t.Fatalf("startHostProcess: %v", err)
	}
	defer func() {
		_ = process.RequestStop(200 * time.Millisecond)
		_ = process.Close()
	}()
	if err := process.WaitCheckoutReady(ctx); err != nil {
		t.Fatalf("WaitCheckoutReady: %v", err)
	}
	first := process.Record()
	if first.Host.PID == os.Getpid() || first.Host.PID <= 0 || first.Host.PGID != first.Host.PID {
		t.Fatalf("host is not a detached process: parent=%d host=%+v", os.Getpid(), first.Host)
	}
	if err := host.VerifyProcess(first.Host); err != nil {
		t.Fatalf("VerifyProcess(host): %v", err)
	}
	if replay := process.Preview(); !bytes.Contains(replay, []byte("DETACHED_READY")) {
		t.Fatalf("preview replay does not contain terminal output: %q", replay)
	}

	// Closing one daemon-side client must leave the session host available to a
	// newly constructed client, as it will be after a daemon restart.
	if err := process.Close(); err != nil {
		t.Fatalf("Close client: %v", err)
	}
	if err := host.VerifyProcess(first.Host); err != nil {
		t.Fatalf("closing client stopped the host: %v", err)
	}
	adopted := adoptHostProcess(first, cfg.StateDir)
	if err := adopted.WaitCheckoutReady(ctx); err != nil {
		t.Fatalf("adopted WaitCheckoutReady: %v", err)
	}
	if got := adopted.Record().Host; got.PID != first.Host.PID || got.BirthNano != first.Host.BirthNano {
		t.Fatalf("adoption changed host identity: got %+v, want %+v", got, first.Host)
	}
	if err := adopted.RequestStop(200 * time.Millisecond); err != nil {
		t.Fatalf("stop adopted host: %v", err)
	}
	result := adopted.Wait()
	if result.Status != "exited" || result.ExitCode == nil {
		t.Fatalf("host stop did not persist its exit: %+v", result)
	}
}

func TestDetachedHostStartupFailureIsReportedAndReaped(t *testing.T) {
	binary := buildFlowsHost(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cfg := host.Config{
		SessionID: "sess-start-failure", AttemptID: "att-start-failure",
		StateDir: t.TempDir(), SocketPath: testHostSocket(t),
		Command: "/flows/nonexistent-harness-binary",
	}
	process, err := startHostProcess(binary, nil, cfg, nil)
	if err != nil {
		t.Fatalf("startHostProcess: %v", err)
	}
	if err := process.WaitCheckoutReady(ctx); err == nil || !strings.Contains(err.Error(), "flows-host exited") {
		t.Fatalf("WaitCheckoutReady error = %v, want host process exit", err)
	}
	select {
	case <-process.processDone():
	case <-ctx.Done():
		t.Fatal("failed host process was not reaped")
	}
}

func TestAbortHostStartupReapsAnUnresponsiveChild(t *testing.T) {
	cfg := host.Config{
		SessionID: "sess-hung-start", AttemptID: "att-hung-start",
		StateDir: t.TempDir(), SocketPath: testHostSocket(t),
		Command: "/bin/cat",
	}
	process, err := startHostProcess("/bin/sh", []string{"-c", "cat >/dev/null; exec /bin/sleep 30"}, cfg, nil)
	if err != nil {
		t.Fatalf("startHostProcess: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if err := process.WaitCheckoutReady(ctx); err == nil {
		t.Fatal("WaitCheckoutReady unexpectedly succeeded")
	}
	process.abortStartup()
	select {
	case <-process.processDone():
	case <-time.After(2 * time.Second):
		t.Fatal("unresponsive host process was not reaped")
	}
}

func TestHostExitWatcherCanDetachWithoutStoppingHost(t *testing.T) {
	binary := buildFlowsHost(t)
	cfg := host.Config{
		SessionID: "sess-watcher-cancel", AttemptID: "att-watcher-cancel",
		StateDir: t.TempDir(), SocketPath: testHostSocket(t),
		Command: "/bin/sleep", Args: []string{"30"},
	}
	process, err := startHostProcess(binary, nil, cfg, nil)
	if err != nil {
		t.Fatalf("startHostProcess: %v", err)
	}
	defer func() {
		_ = process.RequestStop(200 * time.Millisecond)
		_ = process.Close()
	}()
	readyCtx, cancelReady := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancelReady()
	if err := process.WaitCheckoutReady(readyCtx); err != nil {
		t.Fatalf("WaitCheckoutReady: %v", err)
	}
	identity := process.Record().Host
	watchCtx, cancelWatch := context.WithCancel(t.Context())
	cancelWatch()
	if result := process.WaitContext(watchCtx); result.SessionID != "" {
		t.Fatalf("cancelled watcher returned a completion: %+v", result)
	}
	if err := host.VerifyProcess(identity); err != nil {
		t.Fatalf("cancelled watcher stopped detached host: %v", err)
	}
}

func TestEnsureHostStartedDoesNotDuplicateLostHost(t *testing.T) {
	home := libraryTestHome(t)
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(t.Context(), filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	sessions := NewSessionManager(state, home.State)
	binary := buildFlowsHost(t)
	sessionID := "sess-lost-launch"
	stateDir := filepath.Join(home.State, "hosts", sessionID)
	process, err := startHostProcess(binary, nil, host.Config{
		SessionID: sessionID, AttemptID: "att-lost-launch", StateDir: stateDir,
		SocketPath: filepath.Join(home.Runtime, "lost-launch.sock"), Command: "/bin/sleep", Args: []string{"30"},
	}, nil)
	if err != nil {
		t.Fatalf("start existing host: %v", err)
	}
	defer func() {
		_ = process.RequestStop(200 * time.Millisecond)
		_ = process.Close()
	}()
	readyCtx, cancelReady := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancelReady()
	if err := process.WaitCheckoutReady(readyCtx); err != nil {
		t.Fatalf("WaitCheckoutReady: %v", err)
	}
	original := process.Record()
	mutated := original
	mutated.Host.BirthNano++
	encoded, err := json.Marshal(mutated)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "host.json"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	manager := NewRunManagerWithHostBinary(home, state, sessions, binary)
	intent := LaunchIntent{
		RequestID: "lost-launch", RunID: "run-lost-launch", NodeID: "node-lost-launch",
		AttemptID: original.AttemptID, SessionID: original.SessionID, Command: "/bin/sleep",
		Args: []string{"30"}, SocketPath: original.SocketPath, State: "committed",
	}
	if _, err := manager.EnsureHostStarted(t.Context(), intent); err == nil || !strings.Contains(err.Error(), "refusing to launch a duplicate harness") {
		t.Fatalf("EnsureHostStarted error = %v, want refusal for lost existing host", err)
	}
	if err := host.VerifyProcess(original.Host); err != nil {
		t.Fatalf("existing host was signaled or replaced: %v", err)
	}
	record, err := host.LoadRecord(stateDir)
	if err != nil || record.Host.BirthNano != mutated.Host.BirthNano {
		t.Fatalf("existing host record was replaced: %+v, %v", record.Host, err)
	}
}

func TestEnsureHostStartedDoesNotRestartRecordedExit(t *testing.T) {
	home := libraryTestHome(t)
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(t.Context(), filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	binary := buildFlowsHost(t)
	sessionID := "sess-exited-launch"
	stateDir := filepath.Join(home.State, "hosts", sessionID)
	process, err := startHostProcess(binary, nil, host.Config{
		SessionID: sessionID, AttemptID: "att-exited-launch", StateDir: stateDir,
		SocketPath: filepath.Join(home.Runtime, "exited-launch.sock"), Command: "/bin/sh", Args: []string{"-c", "sleep 0.2"},
	}, nil)
	if err != nil {
		t.Fatalf("start completed host: %v", err)
	}
	readyCtx, cancelReady := context.WithTimeout(t.Context(), 5*time.Second)
	if err := process.WaitCheckoutReady(readyCtx); err != nil {
		cancelReady()
		t.Fatalf("WaitCheckoutReady: %v", err)
	}
	cancelReady()
	exited := process.Wait()
	_ = process.Close()
	if exited.Status != "exited" || exited.ExitCode == nil || exited.SessionID != sessionID {
		t.Fatalf("host did not persist its short-lived exit: %+v", exited)
	}
	manager := NewRunManagerWithHostBinary(home, state, NewSessionManager(state, home.State), binary)
	intent := LaunchIntent{
		RequestID: "exited-launch", RunID: "run-exited-launch", NodeID: "node-exited-launch",
		AttemptID: exited.AttemptID, SessionID: exited.SessionID, Command: "/bin/true",
		SocketPath: exited.SocketPath, State: "committed",
	}
	response, err := manager.EnsureHostStarted(t.Context(), intent)
	if err != nil {
		t.Fatalf("EnsureHostStarted for completed host: %v", err)
	}
	if response.Status != "exited" || response.SessionID != sessionID {
		t.Fatalf("completed host was replaced: %+v", response)
	}
	record, err := host.LoadRecord(stateDir)
	if err != nil || record.StartNonce != exited.StartNonce || record.Status != "exited" {
		t.Fatalf("completed host record changed: %+v, %v", record, err)
	}
}

func TestEnsureHostStartedWaitsForExistingStartupClaim(t *testing.T) {
	home := libraryTestHome(t)
	state, err := store.Open(t.Context(), filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	intent := LaunchIntent{
		RequestID: "claimed-launch", RunID: "run-claimed-launch", NodeID: "node-claimed-launch",
		AttemptID: "att-claimed-launch", SessionID: "sess-claimed-launch", Command: "/bin/sleep",
		Args: []string{"30"}, SocketPath: filepath.Join(home.Runtime, "claimed-launch.sock"), State: "committed",
	}
	stateDir := filepath.Join(home.State, "hosts", intent.SessionID)
	if created, err := claimHostStartup(stateDir, intent); err != nil || !created {
		t.Fatalf("create startup claim: created=%v error=%v", created, err)
	}
	manager := NewRunManagerWithHostBinary(home, state, NewSessionManager(state, home.State), buildFlowsHost(t))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := manager.EnsureHostStarted(ctx, intent); err == nil || !strings.Contains(err.Error(), "startup claim") {
		t.Fatalf("EnsureHostStarted error = %v, want pending startup claim", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "host.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale startup claim caused a second host record: %v", err)
	}
}
