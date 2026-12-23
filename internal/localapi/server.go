package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/romanvolkov/flows/internal/builtin"
	"github.com/romanvolkov/flows/internal/engine"
	"github.com/romanvolkov/flows/internal/envvars"
	"github.com/romanvolkov/flows/internal/host"
	"github.com/romanvolkov/flows/internal/paths"
	"github.com/romanvolkov/flows/internal/schedule"
	"github.com/romanvolkov/flows/internal/store"
)

type startupRecovery struct {
	StandaloneNodes []string
	WorkflowRunIDs  []string
}

func reconcileDaemonStartup(ctx context.Context, state *store.Store, sessions *SessionManager, runs *RunManager) (host.ReconcileReport, error) {
	report, _, err := reconcileDaemonStartupWithRecovery(ctx, state, sessions, runs)
	return report, err
}

func reconcileDaemonStartupWithRecovery(ctx context.Context, state *store.Store, sessions *SessionManager, runs *RunManager) (host.ReconcileReport, startupRecovery, error) {
	previouslyActiveStandalone := make(map[string]string) // attemptID -> nodeID
	if snap, err := state.Snapshot(ctx); err == nil {
		for _, n := range snap.Nodes {
			if n.Kind == "session" && n.ParentID == nil && n.AttemptID != nil &&
				(n.Status == store.Running || n.Status == store.Ready || n.Status == store.Stopping) {
				previouslyActiveStandalone[*n.AttemptID] = n.ID
			}
		}
	}

	report, err := sessions.Reconcile(ctx)
	if err != nil {
		return report, startupRecovery{}, fmt.Errorf("reconcile sessions: %w", err)
	}
	if err := runs.ReconcileIntents(ctx); err != nil {
		return report, startupRecovery{}, fmt.Errorf("reconcile launch intents: %w", err)
	}
	standaloneLive, err := sessions.ReconcileOrphanedWorkflowHosts(ctx)
	if err != nil {
		return report, startupRecovery{}, fmt.Errorf("reconcile workflow hosts: %w", err)
	}
	interruptedWorkflows, err := state.MarkUnfinishedRunsInterruptedReporting(ctx, standaloneLive...)
	if err != nil {
		return report, startupRecovery{}, fmt.Errorf("mark interrupted workflows: %w", err)
	}

	var recovery startupRecovery
	recovery.WorkflowRunIDs = interruptedWorkflows
	if len(previouslyActiveStandalone) > 0 {
		if snap, err := state.Snapshot(ctx); err == nil {
			seen := make(map[string]bool)
			for _, n := range snap.Nodes {
				if n.AttemptID == nil || n.Status != store.Interrupted {
					continue
				}
				if origNodeID, ok := previouslyActiveStandalone[*n.AttemptID]; ok && origNodeID == n.ID && !slices.Contains(standaloneLive, *n.AttemptID) && !seen[n.ID] {
					seen[n.ID] = true
					recovery.StandaloneNodes = append(recovery.StandaloneNodes, n.ID)
				}
			}
		}
	}
	return report, recovery, nil
}

func autoResumeOnStartup(ctx context.Context, socketPath string, runs *RunManager, workflows *workflowRunner, recovery startupRecovery) {
	if len(recovery.StandaloneNodes) == 0 && len(recovery.WorkflowRunIDs) == 0 {
		return
	}
	// Wait briefly until the daemon Unix socket is accepting connections so
	// workflow result callback readiness probes succeed immediately.
	if socketPath != "" {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if ctx.Err() != nil {
				return
			}
			conn, err := net.DialTimeout("unix", socketPath, 100*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	for _, nodeID := range recovery.StandaloneNodes {
		if ctx.Err() != nil {
			return
		}
		if _, err := runs.AutoResumeSession(ctx, nodeID); err != nil {
			log.Printf("flows: auto-resume session %s: %v", nodeID, err)
		}
	}
	for _, runID := range recovery.WorkflowRunIDs {
		if ctx.Err() != nil {
			return
		}
		if workflows == nil || !workflows.shouldAutoResumeRun(ctx, runID) {
			continue
		}
		if err := workflows.resumeRun(ctx, runID); err != nil {
			log.Printf("flows: auto-resume workflow %s: %v", runID, err)
		}
	}
}

func Run(ctx context.Context, home paths.Home, build string) error {
	if err := home.InitRuntime(); err != nil {
		return err
	}
	lock, err := TryLock(filepath.Join(home.Runtime, "daemon.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := home.Init(); err != nil {
		return err
	}
	if err := envvars.Load(filepath.Join(home.State, "environment-vars.json")); err != nil {
		return fmt.Errorf("load stored environment variables: %w", err)
	}
	if err := os.Setenv("FLOWS_SDK_PATH", home.SDKPath()); err != nil {
		return fmt.Errorf("set SDK path: %w", err)
	}

	state, err := store.Open(ctx, filepath.Join(home.State, "flows.db"))
	if err != nil {
		return err
	}
	defer state.Close()
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	sessions := NewSessionManager(state, home.State)
	runs := NewRunManager(home, state, sessions)
	runs.SetWatcherContext(ctx)
	_, recovery, err := reconcileDaemonStartupWithRecovery(ctx, state, sessions, runs)
	if err != nil {
		return err
	}
	defer runs.DetachHosts()

	listener, err := listen(home.Socket())
	if err != nil {
		return err
	}
	defer listener.Close()
	go runs.WatchAdoptedHosts(ctx)
	go runs.watchSessionNames(ctx)
	go runs.watchAgentActivity(ctx)
	libraryWorker := newLibraryReconciler(home)
	go libraryWorker.run(ctx)
	notifications, err := builtin.NewNotificationCenter(home.State)
	if err != nil {
		return err
	}
	watches, err := engine.OpenWatchStore(filepath.Join(home.State, "watches"))
	if err != nil {
		return err
	}
	workflows := &workflowRunner{ctx: ctx, state: state, runs: runs, notifications: notifications, watches: watches, library: libraryWorker, cancellations: make(map[string]context.CancelFunc), scheduler: schedule.NewScheduler()}
	go workflows.runSchedules()
	defer workflows.wg.Wait()
	server := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler:           handler(Version{Protocol: ProtocolVersion, Build: build}, stop, state, sessions, runs, home, libraryWorker, workflows),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	drained := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err := server.Shutdown(shutdown)
		if err != nil {
			server.Close()
		}
		drained <- err
	}()

	go autoResumeOnStartup(ctx, home.Socket(), runs, workflows, recovery)
	err = server.Serve(listener)
	stop()
	shutdownErr := <-drained
	if errors.Is(err, http.ErrServerClosed) {
		return shutdownErr
	}
	return errors.Join(err, shutdownErr)
}

func listen(path string) (*net.UnixListener, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("service socket path is occupied: %s", path)
		}
		old, dialErr := net.DialTimeout("unix", path, 350*time.Millisecond)
		if dialErr == nil {
			old.Close()
			return nil, fmt.Errorf("a listener already occupies %s", path)
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("inspect stale socket: %w", dialErr)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale socket: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func handler(version Version, shutdown context.CancelFunc, state *store.Store, sessions *SessionManager, runs *RunManager, home paths.Home, libraryWorker *libraryReconciler, workflows *workflowRunner) http.Handler {
	var harnesses harnessCache
	usageHandler := UsageHandler(state, home)
	questions := QuestionsHandler(workflows.notifications, workflows.questionActive)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > MaxBodyBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds 1 MiB")
			return
		}
		if r.ContentLength != 0 && r.URL.Path != "/v1/runs" && r.URL.Path != "/v1/workflows/run" && r.URL.Path != "/v1/workflows/retry" && r.URL.Path != "/v1/workflows/result" && r.URL.Path != "/v1/environment" && (r.URL.Path != "/v1/schedules" && r.URL.Path != "/v1/schedules/put") && !strings.HasPrefix(r.URL.Path, "/v1/library/") && !strings.HasPrefix(r.URL.Path, "/v1/settings") && !strings.HasPrefix(r.URL.Path, "/v1/questions/") {
			body := http.MaxBytesReader(w, r.Body, MaxBodyBytes)
			n, err := io.Copy(io.Discard, body)
			var tooLarge *http.MaxBytesError
			switch {
			case errors.As(err, &tooLarge):
				writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds 1 MiB")
				return
			case err != nil || n != 0:
				writeError(w, http.StatusBadRequest, "invalid_body", "this endpoint expects an empty request body")
				return
			}
		}

		switch r.URL.Path {
		case "/v1/workspace":
			if method(w, r, http.MethodGet) {
				workspace(w, r, state)
			}
		case "/v1/events":
			if method(w, r, http.MethodGet) {
				events(w, r, state, sessions)
			}
		case "/v1/version":
			if method(w, r, http.MethodGet) {
				writeJSON(w, http.StatusOK, version)
			}
		case "/v1/health":
			if method(w, r, http.MethodGet) {
				writeJSON(w, http.StatusOK, Health{Status: "ready"})
			}
		case "/v1/shutdown":
			if method(w, r, http.MethodPost) {
				writeJSON(w, http.StatusOK, Health{Status: "stopping"})
				shutdown()
			}
		case "/v1/runs":
			handleRuns(w, r, runs)
		case "/v1/notifications":
			questions(w, r)
		case "/v1/workflows/result":
			workflows.submitHarnessResult(w, r)
		case "/v1/workflows/retry":
			workflows.serveRetry(w, r)
		case "/v1/workflows", "/v1/workflows/run":
			workflows.serveHTTP(w, r)
		case "/v1/schedules", "/v1/schedules/put":
			workflows.serveSchedules(w, r)
		case "/v1/library/repair":
			handleImportRepair(w, r, runs)
		case "/v1/library":
			handleLibrary(w, r, home, libraryWorker)
		case "/v1/environment", "/v1/environment/":
			environmentVariables(w, r, filepath.Join(home.State, "environment-vars.json"))
		case "/v1/settings", "/v1/settings/validate":
			SettingsHandler(home)(w, r)
			if r.URL.Path == "/v1/settings" && r.Method == http.MethodPatch {
				harnesses.invalidate()
			}
		case "/v1/harnesses":
			if method(w, r, http.MethodGet) {
				result, err := harnesses.list(r.Context(), home)
				if err != nil {
					writeError(w, 500, "settings_error", "could not read settings or probe harnesses")
					return
				}
				writeJSON(w, 200, result)
			}
		case "/v1/usage", "/v1/usage/daily":
			usageHandler(w, r)
		case "/v1/sessions":
			handleSessions(w, r, sessions)
		default:
			if strings.HasPrefix(r.URL.Path, "/v1/environment/") {
				environmentVariables(w, r, filepath.Join(home.State, "environment-vars.json"))
				return
			}
			if strings.HasPrefix(r.URL.Path, "/v1/schedules/") {
				workflows.serveSchedules(w, r)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/v1/questions/") {
				questions(w, r)
				return
			}
			if nodeID, ok := strings.CutPrefix(r.URL.Path, "/v1/nodes/"); ok {
				for _, action := range []string{"stop", "remove", "resume", "auto-rename"} {
					if id, matched := strings.CutSuffix(nodeID, "/"+action); matched && id != "" {
						if action == "stop" {
							if r.Method == http.MethodPost && workflows.cancelNode(id) {
								writeJSON(w, http.StatusOK, map[string]string{"status": "stopping"})
							} else {
								handleNodeStop(w, r, sessions, id)
							}
						} else if action == "remove" {
							handleNodeRemove(w, r, state, sessions, id)
						} else if action == "resume" {
							handleNodeResume(w, r, runs, id)
						} else {
							handleNodeAutoRename(w, r, runs, id)
						}
						return
					}
				}
			}
			if attempt, ok := strings.CutPrefix(r.URL.Path, "/v1/preview/"); ok && runs != nil {
				if method(w, r, http.MethodGet) {
					runs.preview(w, attempt)
				}
				return
			}
			if strings.HasPrefix(r.URL.Path, "/v1/library/") {
				handleLibrary(w, r, home, libraryWorker)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/v1/sessions/") {
				handleSessions(w, r, sessions)
				return
			}
			writeError(w, http.StatusNotFound, "not_found", "unknown service endpoint")
		}
	})
}

func method(w http.ResponseWriter, r *http.Request, allowed string) bool {
	if r.Method == allowed {
		return true
	}
	w.Header().Set("Allow", allowed)
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "unsupported request method")
	return false
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, Error{Code: code, Message: message})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
