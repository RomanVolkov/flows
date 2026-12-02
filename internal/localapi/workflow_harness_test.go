package localapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/romanvolkov/flows/internal/config"
	"github.com/romanvolkov/flows/internal/harness"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/store"
	"github.com/romanvolkov/flows/internal/workflow"
)

func TestHarnessResultBridgeRejectsAndAcceptsScopedResults(t *testing.T) {
	schema, err := harnessResultSchema(workflow.PortSpec{Fields: map[string]workflow.OutputFieldSpec{
		"approved": {Type: "boolean", Required: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	outbox, err := host.NewOutbox(t.TempDir(), "attempt")
	if err != nil {
		t.Fatal(err)
	}
	scope := &harnessResultScope{token: "expected", schema: schema, outbox: outbox, result: make(chan json.RawMessage, 1)}
	runner := &workflowRunner{results: map[string]*harnessResultScope{"attempt": scope}}
	submit := func(body string, status int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/workflows/result", strings.NewReader(body))
		res := httptest.NewRecorder()
		runner.submitHarnessResult(res, req)
		if res.Code != status {
			t.Fatalf("got status %d, want %d: %s", res.Code, status, res.Body)
		}
	}
	submit(`{"attempt_id":"attempt","token":"unrelated","output":{"approved":true}}`, 403)
	submit(`{"attempt_id":"attempt","token":"expected","output":{"approved":"true"}}`, 422)
	select {
	case <-scope.result:
		t.Fatal("invalid response reached downstream")
	default:
	}
	submit(`{"attempt_id":"attempt","token":"expected","output":{"approved":true}}`, 200)
	submit(`{"attempt_id":"attempt","token":"expected","output":{"approved":false}}`, 409)
	select {
	case result := <-scope.result:
		if string(result) != `{"approved":true}` {
			t.Fatalf("wrong output %s", result)
		}
	default:
		t.Fatal("valid result did not reach downstream")
	}
	pending, err := outbox.Pending()
	if err != nil || len(pending) != 1 {
		t.Fatalf("result was not persisted: %+v %v", pending, err)
	}
}

func TestWorkflowHarnessUsesPinnedPromptAndStructuredOutput(t *testing.T) {
	home := libraryTestHome(t)
	workdir := t.TempDir()
	script := filepath.Join(workdir, "codex-fixture")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
case "$1" in
--version|--help) echo 'codex fixture'; exit 0 ;;
esac
printf '%s\n' "$@" > prompt.txt
case "$*" in
*"fail case"*) exit 7;;
esac
printf '%s\n%s\n' "$FLOWS_ATTEMPT_ID" "$FLOWS_ATTEMPT_TOKEN" > ready.tmp
mv ready.tmp ready.txt
while :; do sleep 0.05; done
`), 0700); err != nil {
		t.Fatal(err)
	}
	settings, err := config.LoadSettings(home.Settings())
	if err != nil {
		t.Fatal(err)
	}
	settings.Harnesses = map[harness.Kind]config.HarnessSettings{harness.KindCodex: {Executable: script}}
	if _, err := config.SaveSettings(home.Settings(), settings.Revision, settings); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home.Workflows(), "harness-test")
	writePackageFile(t, dir, "workflow.yaml", `schema: flows/v1
id: harness-test
version: 1.0.0
inputs:
  name: {type: string, required: true}
nodes:
  agent:
    uses: core.harness
    with:
      harness: codex
      prompt_template: prompt.md
      arguments:
        name: ${{ inputs.name }}
    outputs:
      approved: {type: boolean, required: true}
  consume:
    uses: core.command
    with:
      command: printf
      args: ['%s', '${{ nodes.agent.outputs.approved }}']
outputs:
  approved: ${{ nodes.agent.outputs.approved }}
`)
	writePackageFile(t, dir, "prompt.md", "Review {{ name }}")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	runnerCtx, cancelRunner := context.WithCancel(ctx)
	st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	worker := newLibraryReconciler(home)
	worker.reconcile(ctx)
	sessions := NewSessionManager(st, home.State)
	runs := NewRunManager(home, st, sessions)
	runs.hostBinary = buildFlowsHost(t)
	defer runs.CloseHosts()
	runner := &workflowRunner{ctx: runnerCtx, state: st, library: worker, runs: runs, cancellations: make(map[string]context.CancelFunc)}
	defer func() { cancelRunner(); runner.wg.Wait() }()
	digest := worker.snapshot().Entries[0].Digest
	start := func(id, name string) {
		t.Helper()
		req := workflowLaunchRequest{RequestID: id, WorkflowID: "harness-test", ExpectedDigest: digest, WorkDir: workdir, Inputs: map[string]any{"name": name}}
		spec, snap, err := runner.prepareLaunch(req)
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := st.CreateWorkflowRun(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		runner.start(run, spec, snap, req)
	}
	wait := func(check func() bool) {
		t.Helper()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for !check() {
			select {
			case <-ctx.Done():
				t.Fatal("harness condition timed out")
			case <-ticker.C:
			}
		}
	}
	start("ok", "the code")
	var token []byte
	wait(func() bool { token, err = os.ReadFile(filepath.Join(workdir, "ready.txt")); return err == nil })
	prompt, err := os.ReadFile(filepath.Join(workdir, "prompt.txt"))
	if err != nil || !strings.Contains(string(prompt), "Review the code") {
		t.Fatalf("rendered prompt absent: %s (%v)", prompt, err)
	}
	lines := strings.Fields(string(token))
	if len(lines) != 2 {
		t.Fatal("attempt scope was not passed into the harness")
	}
	body := fmt.Sprintf(`{"attempt_id":%q,"token":%q,"output":{"approved":true}}`, lines[0], lines[1])
	res := httptest.NewRecorder()
	runner.submitHarnessResult(res, httptest.NewRequest(http.MethodPost, "/v1/workflows/result", strings.NewReader(body)))
	if res.Code != 200 {
		t.Fatalf("result rejected: %s", res.Body)
	}
	wait(func() bool {
		run, err := st.WorkflowRunByRequest(ctx, "ok")
		return err == nil && run.Status == store.Succeeded && string(run.Outputs) == `{"approved":true}`
	})
	start("fail", "fail case")
	wait(func() bool {
		run, err := st.WorkflowRunByRequest(ctx, "fail")
		return err == nil && run.Status == store.Failed
	})
	if err := os.Remove(filepath.Join(workdir, "ready.txt")); err != nil {
		t.Fatal(err)
	}
	start("restart", "daemon restart")
	var tokenAfterRestart []byte
	wait(func() bool {
		tokenAfterRestart, err = os.ReadFile(filepath.Join(workdir, "ready.txt"))
		return err == nil
	})
	attemptID := strings.Fields(string(tokenAfterRestart))[0]
	var active host.Record
	wait(func() bool {
		for _, session := range sessions.List() {
			if session.AttemptID == attemptID {
				active, err = host.LoadRecord(filepath.Join(home.State, "hosts", session.SessionID))
				return err == nil && active.Host.PID > 0 && host.VerifyProcess(active.Host) == nil
			}
		}
		return false
	})
	if active.Host.PID == 0 || host.VerifyProcess(active.Host) != nil {
		t.Fatalf("workflow host was not live before daemon shutdown: %+v", active)
	}
	cancelRunner()
	runner.wg.Wait()
	if host.VerifyProcess(active.Host) != nil {
		t.Fatal("workflow harness host stopped during daemon shutdown")
	}
	liveAttempts := sessions.LiveAttemptIDs()
	if len(liveAttempts) != 1 || liveAttempts[0] != attemptID {
		t.Fatalf("live workflow session was not retained: %v", liveAttempts)
	}
	if err := st.MarkUnfinishedRunsInterrupted(ctx, liveAttempts...); err != nil {
		t.Fatal(err)
	}
	run, err := st.WorkflowRunByRequest(ctx, "restart")
	if err != nil || run.Status != store.Interrupted {
		t.Fatalf("workflow run after daemon recovery = %+v, %v", run, err)
	}
	view, err := st.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range view.Nodes {
		if node.AttemptID != nil && *node.AttemptID == attemptID && node.Status != store.Running {
			t.Fatalf("live workflow harness node was interrupted: %+v", node)
		}
	}
	sessionsAfterRestart := NewSessionManager(st, home.State)
	report, err := sessionsAfterRestart.Reconcile(ctx)
	if err != nil {
		t.Fatalf("reconcile workflow host after daemon restart: %v", err)
	}
	if len(report.Adopted) != 1 || report.Adopted[0].SessionID != active.SessionID {
		t.Fatalf("workflow host was not adopted after restart: %+v", report.Adopted)
	}
	watchCtx, cancelWatch := context.WithCancel(ctx)
	runsAfterRestart := NewRunManagerWithHostBinary(home, st, sessionsAfterRestart, runs.hostBinary)
	runsAfterRestart.SetWatcherContext(watchCtx)
	go runsAfterRestart.WatchAdoptedHosts(watchCtx)
	defer func() {
		cancelWatch()
		runsAfterRestart.DetachHosts()
	}()
	adopted, ok := sessionsAfterRestart.Adopted(active.SessionID)
	if !ok || adopted.Host.PID != active.Host.PID || adopted.SocketPath != active.SocketPath {
		t.Fatalf("workflow host identity changed after adoption: %+v", adopted)
	}
}

func buildFlowsCLI(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../.."))
	binary := filepath.Join(t.TempDir(), "flows")
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/flows")
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build flows cli: %v\n%s", err, output)
	}
	return binary
}

func shortSocketTestHome(t *testing.T) paths.Home {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "flows-ht-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("FLOWS_HOME", dir)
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
	return home
}

func startResultListener(t *testing.T, home paths.Home, runner *workflowRunner) {
	t.Helper()
	ln, err := net.Listen("unix", home.Socket())
	if err != nil {
		t.Fatalf("listen %s: %v", home.Socket(), err)
	}
	if err := os.Chmod(home.Socket(), 0600); err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/workflows/result" {
				runner.submitHarnessResult(w, r)
				return
			}
			writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
}

func TestWorkflowHarnessCLIProducerConsumerFixture(t *testing.T) {
	home := shortSocketTestHome(t)
	cliBin := buildFlowsCLI(t)
	workdir := t.TempDir()
	consumedFile := filepath.Join(workdir, "consumed.txt")
	cliOutFile := filepath.Join(workdir, "cli.out")
	cliErrFile := filepath.Join(workdir, "cli.err")
	cliExitFile := filepath.Join(workdir, "cli.exit")

	script := filepath.Join(workdir, "codex-cli-fixture")
	scriptBody := fmt.Sprintf(`#!/bin/sh
case "$1" in
--version) echo 'codex-fixture 1.0.0'; exit 0 ;;
--help) echo 'resume --ask-for-approval --sandbox'; exit 0 ;;
esac
printf '{"approved":true,"item_id":"item-42"}' | %q bridge result - >%q 2>%q
echo "$?" >%q
while :; do sleep 0.05; done
`, cliBin, cliOutFile, cliErrFile, cliExitFile)
	if err := os.WriteFile(script, []byte(scriptBody), 0700); err != nil {
		t.Fatal(err)
	}

	settings, err := config.LoadSettings(home.Settings())
	if err != nil {
		t.Fatal(err)
	}
	settings.Harnesses = map[harness.Kind]config.HarnessSettings{
		harness.KindCodex: {
			Executable:          script,
			CodexApprovalPolicy: "never",
			CodexSandboxMode:    "danger-full-access",
		},
	}
	if _, err := config.SaveSettings(home.Settings(), settings.Revision, settings); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(home.Workflows(), "producer-consumer")
	writePackageFile(t, dir, "workflow.yaml", fmt.Sprintf(`schema: flows/v1
id: producer-consumer
version: 1.0.0
nodes:
  producer:
    uses: core.harness
    with:
      harness: codex
      prompt: "Submit the required JSON object."
    outputs:
      approved: {type: boolean, required: true}
      item_id: {type: string, required: true}
  consumer:
    uses: core.command
    with:
      command: /bin/sh
      args: ['-c', 'printf "approved=%%s item_id=%%s\n" "$1" "$2" > %s', '--', '${{ nodes.producer.outputs.approved }}', '${{ nodes.producer.outputs.item_id }}']
outputs:
  approved: ${{ nodes.producer.outputs.approved }}
  item_id: ${{ nodes.producer.outputs.item_id }}
`, consumedFile))

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	runnerCtx, cancelRunner := context.WithCancel(ctx)
	st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	worker := newLibraryReconciler(home)
	worker.reconcile(ctx)
	sessions := NewSessionManager(st, home.State)
	runs := NewRunManager(home, st, sessions)
	runs.hostBinary = buildFlowsHost(t)
	defer runs.CloseHosts()

	runner := &workflowRunner{
		ctx:           runnerCtx,
		state:         st,
		library:       worker,
		runs:          runs,
		cancellations: make(map[string]context.CancelFunc),
		cliBinary:     cliBin,
	}
	defer func() { cancelRunner(); runner.wg.Wait() }()
	startResultListener(t, home, runner)

	digest := worker.snapshot().Entries[0].Digest
	req := workflowLaunchRequest{RequestID: "cli-fixture-1", WorkflowID: "producer-consumer", ExpectedDigest: digest, WorkDir: workdir}
	spec, snap, err := runner.prepareLaunch(req)
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := st.CreateWorkflowRun(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	runner.start(run, spec, snap, req)

	deadline := time.NewTicker(25 * time.Millisecond)
	defer deadline.Stop()
	var finalRun store.WorkflowRun
	for {
		finalRun, err = st.WorkflowRunByRequest(ctx, "cli-fixture-1")
		if err == nil && finalRun.Status == store.Succeeded {
			break
		}
		if err == nil && finalRun.Status == store.Failed {
			cliErr, _ := os.ReadFile(cliErrFile)
			t.Fatalf("workflow failed: run=%+v cliStderr=%q", finalRun, string(cliErr))
		}
		select {
		case <-ctx.Done():
			cliErr, _ := os.ReadFile(cliErrFile)
			t.Fatalf("timed out waiting for workflow: cliStderr=%q", string(cliErr))
		case <-deadline.C:
		}
	}

	var storedOut map[string]any
	if err := json.Unmarshal(finalRun.Outputs, &storedOut); err != nil {
		t.Fatalf("unmarshal run outputs: %v", err)
	}
	if storedOut["approved"] != true || storedOut["item_id"] != "item-42" {
		t.Fatalf("unexpected workflow outputs: %+v", storedOut)
	}

	var producerOutputs, attemptID string
	if err := st.DB().QueryRowContext(ctx, `SELECT COALESCE(ws.outputs_json,''), COALESCE(n.active_attempt_id,'')
		FROM workflow_steps ws JOIN nodes n ON n.id = ws.node_id
		WHERE ws.run_id = ? AND ws.step_id = 'producer'`, finalRun.RunID).Scan(&producerOutputs, &attemptID); err != nil {
		t.Fatal(err)
	}
	if attemptID == "" {
		t.Fatal("expected recorded producer attempt_id")
	}
	if producerOutputs != `{"approved":true,"item_id":"item-42"}` {
		t.Fatalf("stored producer outputs_json = %q", producerOutputs)
	}

	consumed, err := os.ReadFile(consumedFile)
	if err != nil {
		t.Fatalf("consumer did not write output file: %v", err)
	}
	if strings.TrimSpace(string(consumed)) != "approved=true item_id=item-42" {
		t.Fatalf("unexpected consumer invocation output: %q", string(consumed))
	}

	cliOut, _ := os.ReadFile(cliOutFile)
	cliExit, _ := os.ReadFile(cliExitFile)
	if strings.TrimSpace(string(cliExit)) != "0" || !strings.Contains(string(cliOut), "Workflow result saved.") {
		t.Fatalf("unexpected cli result: exit=%q stdout=%q", strings.TrimSpace(string(cliExit)), string(cliOut))
	}
}

func TestWorkflowHarnessRealProviderFixture(t *testing.T) {
	rawProviders := strings.TrimSpace(os.Getenv("FLOWS_REAL_HARNESS_TESTS"))
	if rawProviders == "" {
		t.Skip("set FLOWS_REAL_HARNESS_TESTS=codex,claude,agy to run real provider fixtures")
	}
	requested := map[harness.Kind]bool{}
	if rawProviders == "1" || strings.EqualFold(rawProviders, "all") {
		requested[harness.KindCodex] = true
		requested[harness.KindClaude] = true
		requested[harness.KindAgy] = true
	} else {
		for _, part := range strings.Split(rawProviders, ",") {
			if k := harness.Kind(strings.TrimSpace(part)); k != "" {
				requested[k] = true
			}
		}
	}

	cliBin := buildFlowsCLI(t)
	hostBin := buildFlowsHost(t)

	for _, kind := range []harness.Kind{harness.KindCodex, harness.KindClaude, harness.KindAgy} {
		if !requested[kind] {
			continue
		}
		t.Run(string(kind), func(t *testing.T) {
			adapter, err := harness.ForKind(kind)
			if err != nil {
				t.Fatal(err)
			}
			caps, err := adapter.Probe(t.Context(), "")
			if err != nil {
				t.Logf("UNVERIFIED provider=%s reason=%v", kind, err)
				t.Skipf("provider %s unavailable: %v", kind, err)
			}
			settings := config.DefaultSettings()
			prof := config.ProfileFromSettings(kind, settings)
			launchPreview, err := adapter.BuildLaunch(caps, harness.LaunchSpec{
				Profile: prof,
				WorkDir: t.TempDir(),
				Prompt:  "probe",
				CallbackEnv: map[string]string{
					"FLOWS_WORKFLOW_SOCKET": "redacted",
					"FLOWS_ATTEMPT_ID":      "redacted",
					"FLOWS_ATTEMPT_TOKEN":   "redacted",
				},
			})
			if err != nil {
				t.Fatalf("build launch preview: %v", err)
			}
			t.Logf("provider=%s version=%q launch_mode=%q", kind, caps.Version, launchPreview.LaunchMode)

			home := shortSocketTestHome(t)
			if _, err := config.SaveSettings(home.Settings(), 0, settings); err != nil {
				t.Fatal(err)
			}
			workdir := t.TempDir()
			consumedFile := filepath.Join(workdir, "consumed.txt")
			itemID := fmt.Sprintf("real-%s-01", kind)

			dir := filepath.Join(home.Workflows(), "real-provider-fixture")
			writePackageFile(t, dir, "workflow.yaml", fmt.Sprintf(`schema: flows/v1
id: real-provider-fixture
version: 1.0.0
nodes:
  producer:
    uses: core.harness
    with:
      harness: %s
      prompt: "Immediately run the bridge result command using your shell/command tool to submit the exact JSON object {\"approved\":true,\"item_id\":\"%s\"}. Do not ask questions or modify files."
    outputs:
      approved: {type: boolean, required: true}
      item_id: {type: string, required: true}
  consumer:
    uses: core.command
    with:
      command: /bin/sh
      args: ['-c', 'printf "approved=%%s item_id=%%s\n" "$1" "$2" > %s', '--', '${{ nodes.producer.outputs.approved }}', '${{ nodes.producer.outputs.item_id }}']
outputs:
  approved: ${{ nodes.producer.outputs.approved }}
  item_id: ${{ nodes.producer.outputs.item_id }}
`, kind, itemID, consumedFile))

			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			runnerCtx, cancelRunner := context.WithCancel(ctx)
			st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			worker := newLibraryReconciler(home)
			worker.reconcile(ctx)
			sessions := NewSessionManager(st, home.State)
			runs := NewRunManagerWithHostBinary(home, st, sessions, hostBin)
			defer runs.CloseHosts()

			runner := &workflowRunner{
				ctx:           runnerCtx,
				state:         st,
				library:       worker,
				runs:          runs,
				cancellations: make(map[string]context.CancelFunc),
				cliBinary:     cliBin,
			}
			defer func() { cancelRunner(); runner.wg.Wait() }()
			startResultListener(t, home, runner)

			digest := worker.snapshot().Entries[0].Digest
			req := workflowLaunchRequest{RequestID: "real-" + string(kind), WorkflowID: "real-provider-fixture", ExpectedDigest: digest, WorkDir: workdir}
			spec, snap, err := runner.prepareLaunch(req)
			if err != nil {
				t.Fatal(err)
			}
			run, _, err := st.CreateWorkflowRun(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			runner.start(run, spec, snap, req)

			readPreview := func() string {
				runs.mu.Lock()
				var previews []string
				for _, h := range runs.hosts {
					text := harness.SanitizeTerminalOutput(h.Preview())
					if text != "" {
						previews = append(previews, text)
					}
				}
				runs.mu.Unlock()
				out := strings.Join(previews, "\n---\n")
				if len(out) > 2000 {
					out = out[len(out)-2000:]
				}
				return out
			}

			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			var finalRun store.WorkflowRun
			for {
				finalRun, err = st.WorkflowRunByRequest(ctx, req.RequestID)
				if err == nil && (finalRun.Status == store.Succeeded || finalRun.Status == store.Failed) {
					break
				}
				select {
				case <-ctx.Done():
					screen := readPreview()
					t.Logf("provider=%s timeout screen:\n%s", kind, screen)
					if strings.Contains(screen, "OAuth") || strings.Contains(screen, "authenticate") || strings.Contains(screen, "login") || strings.Contains(screen, "Sign in") || strings.Contains(screen, "Select login method") || strings.Contains(screen, "Let's get started") || strings.Contains(screen, "Let'sgetstarted") || strings.Contains(screen, "Welcome to Claude Code") || strings.Contains(screen, "WelcometoClaudeCode") {
						t.Logf("UNVERIFIED provider=%s auth/config unavailable", kind)
						t.Skipf("provider %s unavailable (auth/onboarding required)", kind)
					}
					t.Fatalf("provider=%s timed out waiting for result (status=%s)", kind, finalRun.Status)
				case <-ticker.C:
				}
			}

			var producerOutputs, attemptID, stepErr string
			_ = st.DB().QueryRowContext(ctx, `SELECT COALESCE(ws.outputs_json,''), COALESCE(n.active_attempt_id,''), COALESCE(ws.error,'')
				FROM workflow_steps ws JOIN nodes n ON n.id = ws.node_id
				WHERE ws.run_id = ? AND ws.step_id = 'producer'`, finalRun.RunID).Scan(&producerOutputs, &attemptID, &stepErr)
			consumed, _ := os.ReadFile(consumedFile)

			t.Logf("provider=%s status=%s attempt_id=%s outputs=%s consumer=%q error=%q",
				kind, finalRun.Status, attemptID, producerOutputs, strings.TrimSpace(string(consumed)), stepErr)

			if finalRun.Status != store.Succeeded {
				// Inspect sanitized screen output for auth/config unavailability without leaking tokens.
				for _, s := range sessions.List() {
					if s.AttemptID == attemptID {
						snapBytes, _ := os.ReadFile(filepath.Join(home.State, "hosts", s.SessionID, "snapshot.bin"))
						text := harness.SanitizeTerminalOutput(snapBytes)
						if strings.Contains(text, "OAuth") || strings.Contains(text, "authenticate") || strings.Contains(text, "login") {
							t.Logf("UNVERIFIED provider=%s auth/config unavailable", kind)
							t.Skipf("provider %s unavailable (auth required)", kind)
						}
					}
				}
				t.Fatalf("provider=%s workflow failed: %s", kind, stepErr)
			}
			if strings.TrimSpace(string(consumed)) != fmt.Sprintf("approved=true item_id=%s", itemID) {
				t.Fatalf("provider=%s unexpected consumer output: %q", kind, string(consumed))
			}
		})
	}
}

func TestWorkflowHarnessSubmissionForeignCredentialsAndMissingOutputExit(t *testing.T) {
	home := shortSocketTestHome(t)
	cliBin := buildFlowsCLI(t)
	hostBin := buildFlowsHost(t)
	workdir := t.TempDir()
	consumedForeign := filepath.Join(workdir, "consumed-foreign.txt")
	consumedMissing := filepath.Join(workdir, "consumed-missing.txt")
	foreignErrFile := filepath.Join(workdir, "foreign.err")
	foreignExitFile := filepath.Join(workdir, "foreign.exit")
	validOutFile := filepath.Join(workdir, "valid.out")
	argvFile := filepath.Join(workdir, "codex.argv")

	script := filepath.Join(workdir, "codex-transport-fixture")
	scriptBody := fmt.Sprintf(`#!/bin/sh
case "$1" in
--version) echo 'codex-fixture 0.172.0'; exit 0 ;;
--help) echo 'resume --ask-for-approval --sandbox --no-daemon'; exit 0 ;;
esac
printf '%%s\n' "$@" > %q
case "$*" in
*"missing-output-exit"*)
  exit 0
  ;;
esac
# 1. Try submitting with foreign token (must be rejected with 403).
printf '{"approved":false,"item_id":"foreign"}' | FLOWS_ATTEMPT_TOKEN="foreign-token-secret" %q bridge result - 2>%q
echo "$?" > %q
# 2. Submit with real scoped credentials (must succeed).
printf '{"approved":true,"item_id":"valid-01"}' | %q bridge result - > %q
while :; do sleep 0.05; done
`, argvFile, cliBin, foreignErrFile, foreignExitFile, cliBin, validOutFile)
	if err := os.WriteFile(script, []byte(scriptBody), 0700); err != nil {
		t.Fatal(err)
	}

	settings, err := config.LoadSettings(home.Settings())
	if err != nil {
		t.Fatal(err)
	}
	settings.Harnesses = map[harness.Kind]config.HarnessSettings{
		harness.KindCodex: {
			Executable:          script,
			CodexApprovalPolicy: "never",
			CodexSandboxMode:    "danger-full-access",
		},
	}
	if _, err := config.SaveSettings(home.Settings(), settings.Revision, settings); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(home.Workflows(), "transport-check")
	writePackageFile(t, dir, "workflow.yaml", `schema: flows/v1
id: transport-check
version: 1.0.0
inputs:
  mode: {type: string, required: true}
  out_file: {type: string, required: true}
nodes:
  producer:
    uses: core.harness
    with:
      harness: codex
      prompt: "mode=${{ inputs.mode }}"
    outputs:
      approved: {type: boolean, required: true}
      item_id: {type: string, required: true}
  consumer:
    uses: core.command
    with:
      command: /bin/sh
      args: ['-c', 'printf "approved=%s item_id=%s\n" "$1" "$2" > "$3"', '--', '${{ nodes.producer.outputs.approved }}', '${{ nodes.producer.outputs.item_id }}', '${{ inputs.out_file }}']
outputs:
  approved: ${{ nodes.producer.outputs.approved }}
  item_id: ${{ nodes.producer.outputs.item_id }}
`)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	runnerCtx, cancelRunner := context.WithCancel(ctx)
	st, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	worker := newLibraryReconciler(home)
	worker.reconcile(ctx)
	sessions := NewSessionManager(st, home.State)
	runs := NewRunManagerWithHostBinary(home, st, sessions, hostBin)
	defer runs.CloseHosts()

	runner := &workflowRunner{
		ctx:           runnerCtx,
		state:         st,
		library:       worker,
		runs:          runs,
		cancellations: make(map[string]context.CancelFunc),
		cliBinary:     cliBin,
	}
	defer func() { cancelRunner(); runner.wg.Wait() }()
	startResultListener(t, home, runner)

	digest := worker.snapshot().Entries[0].Digest
	launch := func(reqID, mode, outFile string) store.WorkflowRun {
		t.Helper()
		req := workflowLaunchRequest{
			RequestID:      reqID,
			WorkflowID:     "transport-check",
			ExpectedDigest: digest,
			WorkDir:        workdir,
			Inputs:         map[string]any{"mode": mode, "out_file": outFile},
		}
		spec, snap, err := runner.prepareLaunch(req)
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := st.CreateWorkflowRun(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		runner.start(run, spec, snap, req)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			cur, err := st.WorkflowRunByRequest(ctx, reqID)
			if err == nil && (cur.Status == store.Succeeded || cur.Status == store.Failed) {
				return cur
			}
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", reqID)
			case <-ticker.C:
			}
		}
	}

	// Case 1 & 2: Foreign token rejected, then valid scoped submission succeeds.
	okRun := launch("transport-valid", "valid", consumedForeign)
	if okRun.Status != store.Succeeded {
		t.Fatalf("expected valid run to succeed, got %+v", okRun)
	}
	argvBytes, _ := os.ReadFile(argvFile)
	if !strings.Contains(string(argvBytes), "--no-daemon") {
		t.Fatalf("expected --no-daemon in launched codex argv: %q", string(argvBytes))
	}
	foreignExit, _ := os.ReadFile(foreignExitFile)
	foreignErr, _ := os.ReadFile(foreignErrFile)
	if strings.TrimSpace(string(foreignExit)) != "1" || !strings.Contains(string(foreignErr), "authorization rejected (invalid_attempt)") {
		t.Fatalf("expected foreign credential rejection, got exit=%q err=%q", strings.TrimSpace(string(foreignExit)), string(foreignErr))
	}
	if strings.Contains(string(foreignErr), "foreign-token-secret") {
		t.Fatalf("foreign token leaked in CLI stderr: %q", string(foreignErr))
	}
	validOut, _ := os.ReadFile(validOutFile)
	if !strings.Contains(string(validOut), "Workflow result saved.") {
		t.Fatalf("expected valid submission stdout, got %q", string(validOut))
	}
	consumed, err := os.ReadFile(consumedForeign)
	if err != nil || strings.TrimSpace(string(consumed)) != "approved=true item_id=valid-01" {
		t.Fatalf("unexpected consumer output: %q (%v)", string(consumed), err)
	}

	// Case 3: Host exits 0 without submitting required output -> workflow fails, consumer never runs.
	failRun := launch("transport-missing-output", "missing-output-exit", consumedMissing)
	if failRun.Status != store.Failed {
		t.Fatalf("expected missing-output zero exit to fail workflow, got %+v", failRun)
	}
	if _, err := os.Stat(consumedMissing); !os.IsNotExist(err) {
		t.Fatalf("consumer ran despite missing producer output: err=%v", err)
	}
	var stepErr string
	if err := st.DB().QueryRowContext(ctx, `SELECT error FROM workflow_steps WHERE run_id=? AND step_id='producer'`, failRun.RunID).Scan(&stepErr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stepErr, "without submitting its required outputs") {
		t.Fatalf("unexpected missing-output error: %q", stepErr)
	}
}
