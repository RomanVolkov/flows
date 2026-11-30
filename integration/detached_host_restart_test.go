package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/romanvolkov/flows/internal/client"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/localapi"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/store"
)

func TestDetachedHostSurvivesDaemonRestart(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "flows-detached-restart-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("FLOWS_HOME", filepath.Join(root, "home"))
	home, err := paths.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repo := filepath.Clean(filepath.Join(filepath.Dir(source), ".."))
	hostBinary := filepath.Join(root, "flows-host")
	buildCtx, buildCancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer buildCancel()
	build := exec.CommandContext(buildCtx, "go", "build", "-o", hostBinary, "./cmd/flows-host")
	build.Dir = repo
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build flows-host: %v\n%s", err, output)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	startDaemon := func() (context.CancelFunc, <-chan error) {
		daemonCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- localapi.Run(daemonCtx, home, "integration") }()
		return stop, done
	}
	eventually := func(check func() bool) {
		t.Helper()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for !check() {
			select {
			case <-ctx.Done():
				t.Fatal("condition was not met before deadline")
			case <-ticker.C:
			}
		}
	}
	stopDaemon, done := startDaemon()
	api := client.New(home.Socket())
	t.Cleanup(api.Close)
	daemonStopped := false
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Second)
		var current []localapi.SessionSummary
		if err := api.JSON(cleanupCtx, http.MethodGet, "/v1/sessions", "", &current); err == nil {
			for _, session := range current {
				_ = api.JSON(cleanupCtx, http.MethodPost, "/v1/sessions/"+session.SessionID+"/stop", "", &map[string]string{})
			}
		}
		cleanupCancel()
		if !daemonStopped {
			stopDaemon()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
			}
		}
		stopRecordedHosts(filepath.Join(home.State, "hosts"))
	}()
	eventually(func() bool { _, err := api.Health(ctx); return err == nil })
	workflowDir := filepath.Join(root, "restart-workflow")
	if err := os.MkdirAll(workflowDir, 0700); err != nil {
		t.Fatal(err)
	}
	workflowYAML := "schema: flows/v1\nid: restart-fixture\nversion: 1.0.0\nnodes:\n  check:\n    uses: core.command\n    with:\n      command: /bin/sh\n      args: [-c, 'echo workflow-ok']\n"
	if err := os.WriteFile(filepath.Join(workflowDir, "workflow.yaml"), []byte(workflowYAML), 0600); err != nil {
		t.Fatal(err)
	}
	importBody, _ := json.Marshal(map[string]any{"directory": workflowDir, "allow_overwrite": true})
	if err := api.JSON(ctx, http.MethodPost, "/v1/library/import", string(importBody), &map[string]any{}); err != nil {
		t.Fatal(err)
	}
	var workflowDigest string
	eventually(func() bool {
		var result struct {
			Workflows []struct{ ID, Digest string }
		}
		if err := api.JSON(ctx, http.MethodGet, "/v1/workflows", "", &result); err != nil {
			return false
		}
		for _, workflow := range result.Workflows {
			if workflow.ID == "restart-fixture" {
				workflowDigest = workflow.Digest
				return workflowDigest != ""
			}
		}
		return false
	})
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		t.Fatal(err)
	}
	triggerPath := filepath.Join(root, "restart-trigger")
	childReceipt := filepath.Join(root, "child-run.json")
	workflowReceipt := filepath.Join(root, "workflow-run.json")
	childRequest, err := json.Marshal(map[string]any{
		"request_id": "from-surviving-session", "harness": "codex", "work_dir": workDir,
		"command": "/bin/sh", "args": []string{"-c", "echo CHILD_SESSION; exec /bin/sleep 30"},
	})
	if err != nil {
		t.Fatal(err)
	}
	workflowRequest, err := json.Marshal(map[string]any{
		"request_id": "from-surviving-session-workflow", "workflow_id": "restart-fixture",
		"expected_digest": workflowDigest, "work_dir": workDir, "inputs": map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	script := "stty -echo; echo DETACHED_MARKER; while [ ! -f " + shellQuote(triggerPath) + " ]; do sleep 0.1; done; " +
		"until /usr/bin/curl --fail --silent --show-error --unix-socket " + shellQuote(home.Socket()) + " -H 'Content-Type: application/json' --data-binary " + shellQuote(string(childRequest)) +
		" http://localhost/v1/runs > " + shellQuote(childReceipt) + "; do sleep 0.1; done; until /usr/bin/curl --fail --silent --show-error --unix-socket " + shellQuote(home.Socket()) +
		" -H 'Content-Type: application/json' --data-binary " + shellQuote(string(workflowRequest)) + " http://localhost/v1/workflows/run > " + shellQuote(workflowReceipt) +
		"; do sleep 0.1; done; echo AFTER_RESTART_REQUESTS; while IFS= read -r line; do echo INPUT:$line; done"
	parentRequest, err := json.Marshal(map[string]any{
		"request_id": "detached-restart", "harness": "codex", "work_dir": workDir,
		"command": "/bin/sh", "args": []string{"-c", script},
	})
	if err != nil {
		t.Fatal(err)
	}
	var launched localapi.CreateRunResponse
	if err := api.JSON(ctx, http.MethodPost, "/v1/runs", string(parentRequest), &launched); err != nil {
		t.Fatal(err)
	}
	var duplicate localapi.CreateRunResponse
	if err := api.JSON(ctx, http.MethodPost, "/v1/runs", string(parentRequest), &duplicate); err != nil {
		t.Fatal(err)
	}
	if duplicate.AttemptID != launched.AttemptID || duplicate.SessionID != launched.SessionID {
		t.Fatalf("duplicate launch created a second session: first=%+v duplicate=%+v", launched, duplicate)
	}
	stateDir := filepath.Join(home.State, "hosts", launched.SessionID)
	eventually(func() bool {
		rec, err := host.LoadRecord(stateDir)
		return err == nil && rec.Host.PID > 0 && host.VerifyProcess(rec.Host) == nil
	})
	before, err := host.LoadRecord(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	eventually(func() bool {
		return strings.Contains(string(apiPreview(t, ctx, api, launched.AttemptID)), "DETACHED_MARKER")
	})
	stopDaemon()
	if err := <-done; err != nil {
		t.Fatalf("stop daemon: %v", err)
	}
	daemonStopped = true
	stopDaemon, done = startDaemon()
	daemonStopped = false
	eventually(func() bool { _, err := api.Health(ctx); return err == nil })
	after, err := host.LoadRecord(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if after.Host.PID != before.Host.PID || after.Host.BirthNano != before.Host.BirthNano || host.VerifyProcess(after.Host) != nil {
		t.Fatalf("daemon restart replaced or lost host identity: before=%+v after=%+v", before.Host, after.Host)
	}
	var sessions []localapi.SessionSummary
	if err := api.JSON(ctx, http.MethodGet, "/v1/sessions", "", &sessions); err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != launched.SessionID {
		t.Fatalf("surviving host was not adopted: %+v", sessions)
	}
	if err := os.WriteFile(triggerPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var child localapi.CreateRunResponse
	eventually(func() bool {
		data, err := os.ReadFile(childReceipt)
		return err == nil && json.Unmarshal(data, &child) == nil && child.SessionID != ""
	})
	var workflowRun store.WorkflowRun
	eventually(func() bool {
		data, err := os.ReadFile(workflowReceipt)
		return err == nil && json.Unmarshal(data, &workflowRun) == nil && workflowRun.RunID != ""
	})
	workflowBody := string(workflowRequest)
	eventually(func() bool {
		if err := api.JSON(ctx, http.MethodPost, "/v1/workflows/run", workflowBody, &workflowRun); err != nil {
			return false
		}
		return workflowRun.Status == store.Succeeded
	})
	if !strings.Contains(string(apiPreview(t, ctx, api, launched.AttemptID)), "AFTER_RESTART_REQUESTS") {
		t.Fatal("terminal output did not continue after daemon restart")
	}
	attachCtx, cancelAttach := context.WithTimeout(ctx, 5*time.Second)
	defer cancelAttach()
	terminal, err := host.DialAttach(attachCtx, after.SocketPath, after.SessionID, host.AttachOptions{ClientID: "restart-reattach", Nonce: after.StartNonce})
	if err != nil {
		t.Fatalf("reattach terminal after daemon restart: %v", err)
	}
	defer terminal.Close()
	if err := terminal.WriteInput(attachCtx, []byte("INPUT_FROM_REATTACHED_CLIENT\n")); err != nil {
		t.Fatalf("send input after daemon restart: %v", err)
	}
	var terminalOutput bytes.Buffer
	for !strings.Contains(terminalOutput.String(), "INPUT:INPUT_FROM_REATTACHED_CLIENT") {
		frame, err := terminal.ReadFrame(attachCtx)
		if err != nil {
			t.Fatalf("read terminal after daemon restart: %v", err)
		}
		if frame.Kind == host.FrameOutput {
			terminalOutput.Write(frame.Payload)
		}
	}
	eventually(func() bool {
		var current []localapi.SessionSummary
		if err := api.JSON(ctx, http.MethodGet, "/v1/sessions", "", &current); err != nil {
			return false
		}
		return len(current) == 2
	})
	for _, sessionID := range []string{launched.SessionID, child.SessionID} {
		if err := api.JSON(ctx, http.MethodPost, "/v1/sessions/"+sessionID+"/stop", "", &map[string]string{}); err != nil {
			t.Fatalf("stop %s: %v", sessionID, err)
		}
	}
	eventually(func() bool { return host.VerifyProcess(before.Host) != nil })
	stopDaemon()
	if err := <-done; err != nil {
		t.Fatalf("stop daemon after test: %v", err)
	}
	daemonStopped = true
}

func apiPreview(t *testing.T, ctx context.Context, api *client.Client, attemptID string) []byte {
	t.Helper()
	var result struct {
		Screen []byte `json:"screen"`
	}
	if err := api.JSON(ctx, http.MethodGet, "/v1/preview/"+attemptID, "", &result); err != nil {
		t.Fatalf("read session preview: %v", err)
	}
	return result.Screen
}

func stopRecordedHosts(hostsRoot string) {
	entries, err := os.ReadDir(hostsRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		rec, err := host.LoadRecord(filepath.Join(hostsRoot, entry.Name()))
		if err != nil {
			continue
		}
		if host.VerifyProcess(rec.Child) == nil {
			_ = syscall.Kill(-rec.Child.PGID, syscall.SIGTERM)
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) && host.VerifyProcess(rec.Child) == nil {
				time.Sleep(20 * time.Millisecond)
			}
			if host.VerifyProcess(rec.Child) == nil {
				_ = syscall.Kill(-rec.Child.PGID, syscall.SIGKILL)
			}
		}
		if host.VerifyProcess(rec.Host) == nil {
			_ = syscall.Kill(-rec.Host.PGID, syscall.SIGTERM)
		}
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
